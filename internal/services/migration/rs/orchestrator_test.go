package rs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/gateway/gatewaytest"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/killpoint"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

// testRun is a real orchestrator over the fake world and gateway, with its terminal output captured.
type testRun struct {
	orch   *RSOrchestrator
	config *migrun.MigrationConfig
	out    *bytes.Buffer
}

func newTestRun(t *testing.T, w *world, gw *gatewaytest.Fake) *testRun {
	t.Helper()
	a := NewRSActions(fakeTransitioner(gw), w.deps())
	r, out := capturingReporter(t)
	a.reporter = r
	config := testConfig()
	return &testRun{orch: NewRSOrchestrator(config, a), config: config, out: out}
}

func (r *testRun) execute(ctx context.Context, res *migplan.Result) error {
	return r.orch.Execute(ctx, res, testPolicy())
}

func (r *testRun) state() string { return r.orch.fsm.Current() }

// readyWorld is a world planFixture runs through to the end in: a and b caught up on the target's copy, and the
// gather after the fence finding the same run, fenced, at the generation the fence patch left.
func readyWorld() *world {
	w := newWorld()
	w.target.lists = []listResult{{mirrors: mirrorsWithLag(0, "a", "b")}}
	w.plan = freshPlan()
	return w
}

// fencedAtStart is planFixture on a route an earlier run fenced: the gather finds it at the plan's generation.
func fencedAtStart(w *world) *migplan.Result {
	res := planFixture()
	res.FencedAtStart = true
	w.plan.GatewayGeneration = 7
	return res
}

// allSwitchOnly is a rerun after an earlier run reversed every topic and stopped before the switch.
func allSwitchOnly(w *world) *migplan.Result {
	res := fencedAtStart(w)
	res.RollbackAllowed = false
	res.Reversal.Reverse, res.Reversal.SwitchOnly = nil, []string{"a", "b"}
	w.plan.Reversal.Reverse, w.plan.Reversal.SwitchOnly = nil, []string{"a", "b"}
	return res
}

// backOut is a run turned around part way: the route is fenced on the side being made writable again, and the
// topics are reversed back onto it.
func backOut(w *world) *migplan.Result {
	res := fencedAtStart(w)
	res.RollbackAllowed = false
	res.Reversal.Sides.Bound = reconcile.SideTarget
	res.Reversal.Sides.Fenced = true
	res.Reversal.Sides.BackOut = true
	r := *res.Reversal
	w.plan.Reversal = &r
	return res
}

// resumeInFlight is a rerun after an earlier run submitted the reversal of a and b, which is still settling.
func resumeInFlight(w *world) *migplan.Result {
	res := fencedAtStart(w)
	res.RollbackAllowed = false
	res.Reversal.Reverse, res.Reversal.AwaitStopped = nil, []string{"a", "b"}
	w.plan.Reversal.Reverse, w.plan.Reversal.AwaitStopped = nil, []string{"a", "b"}
	return res
}

// changedOnPatch makes the n-th (1-based) route patch find the CR moved on by someone else. The refused patch is
// logged as "patch-refused", not "patch:".
func changedOnPatch(w *world, gw *gatewaytest.Fake, n int) {
	patch := gw.PatchRouteGenFn
	var mu sync.Mutex
	patches := 0
	gw.PatchRouteGenFn = func(ctx context.Context, ns, name string, rp gateway.RoutePatch, configID string, expected int64) (gateway.PatchResult, error) {
		mu.Lock()
		patches++
		this := patches
		mu.Unlock()
		if this == n {
			w.record("patch-refused")
			return gateway.PatchResult{}, changedCR(expected, expected+1)
		}
		return patch(ctx, ns, name, rp, configID, expected)
	}
}

// trackPodWaits makes the gateway roll its pods and records the pods each patch waits on. The fence's roll adds
// fenced-1, so a patch with RestoresStart waits on fenced-1 alone.
func trackPodWaits(gw *gatewaytest.Fake) func() []map[k8stypes.UID]struct{} {
	var mu sync.Mutex
	captures := []map[k8stypes.UID]struct{}{{"pre-1": {}}, {"pre-1": {}, "fenced-1": {}}}
	reads := 0
	var waits []map[k8stypes.UID]struct{}
	gw.GetGatewayPodUIDsFn = func(context.Context, string, string) (map[k8stypes.UID]struct{}, error) {
		mu.Lock()
		defer mu.Unlock()
		i := min(reads, len(captures)-1)
		reads++
		return captures[i], nil
	}
	gw.WaitForGatewayPodsFn = func(_ context.Context, _, _ string, initial map[k8stypes.UID]struct{}, _ int64, _, _ time.Duration, _ func(gateway.PodRolloutProgress)) error {
		mu.Lock()
		defer mu.Unlock()
		waits = append(waits, initial)
		return nil
	}
	return func() []map[k8stypes.UID]struct{} {
		mu.Lock()
		defer mu.Unlock()
		return append([]map[k8stypes.UID]struct{}(nil), waits...)
	}
}

// failingAccept fails the n-th (1-based) gateway acceptance wait.
func failingAccept(gw *gatewaytest.Fake, n int) {
	var mu sync.Mutex
	accepts := 0
	gw.WaitForGatewayAcceptedFn = func(context.Context, string, string, time.Duration, time.Duration) error {
		mu.Lock()
		defer mu.Unlock()
		accepts++
		if accepts == n {
			return errors.New("gateway spec not accepted")
		}
		return nil
	}
}

func readError(context.Context, reconcile.Side, []string) (reconcile.Report, error) {
	return reconcile.Report{}, errors.New("listing mirror topics: connection refused")
}

func stepFor(t *testing.T, event string) WorkflowStep {
	t.Helper()
	for _, s := range canonicalWorkflow {
		if s.Event == event {
			return s
		}
	}
	t.Fatalf("no workflow step for %s", event)
	return WorkflowStep{}
}

func assertInOrder(t *testing.T, out string, lines ...string) {
	t.Helper()
	at := 0
	for _, l := range lines {
		i := strings.Index(out[at:], l)
		require.GreaterOrEqual(t, i, 0, "%q in order in:\n%s", l, out)
		at += i + len(l)
	}
}

func TestExecute_HappyPathStepOrder(t *testing.T) {
	w := readyWorld()
	run := newTestRun(t, w, w.recordingGateway(7))

	require.NoError(t, run.execute(context.Background(), planFixture()))

	assert.Equal(t, StateSwitched, run.state())
	assert.Equal(t, []string{
		"list:target",
		"patch:fence",
		"gather",
		"validate:target:a,b",
		"verify-unchanged",
		"reverse:target:a,b",
		"unfence:target:a,b",
		"verify-unchanged",
		"unfence:target:a,b",
		"patch:route",
	}, w.callLog())
	assertInOrder(t, run.out.String(),
		"Initializing reversible static migration...",
		"Waiting for mirror lag...",
		"Fencing route...",
		"Verifying fence...",
		"Reversing mirror topics...",
		"Waiting for the reversal to settle...",
		"Switching route...",
		"Reversible static migration complete!",
	)
	assert.Equal(t, 7, strings.Count(run.out.String(), "Done\n"))
}

func TestExecute_AllSwitchOnlySkipsToSwitch(t *testing.T) {
	w := readyWorld()
	res := allSwitchOnly(w)
	run := newTestRun(t, w, w.recordingGateway(7))

	require.NoError(t, run.execute(context.Background(), res))

	assert.Equal(t, StateSwitched, run.state())
	assert.Equal(t, []string{"gather", "verify-unchanged", "unfence:target:a,b", "patch:route"}, w.callLog(),
		"no lag read, no reversal and no settle wait; the switch still checks the topics first")
	out := run.out.String()
	assert.Contains(t, out, "No topics to reverse; skipping the lag wait")
	assert.Contains(t, out, "Nothing left to reverse")
	assert.Contains(t, out, "Nothing reversing; skipping the settle wait")
}

func TestExecute_FencedAtStartSkipsFence(t *testing.T) {
	w := readyWorld()
	res := fencedAtStart(w)
	run := newTestRun(t, w, w.recordingGateway(7))

	require.NoError(t, run.execute(context.Background(), res))

	assert.Equal(t, StateSwitched, run.state())
	assert.Equal(t, []string{
		"list:target",
		"gather",
		"validate:target:a,b",
		"verify-unchanged",
		"reverse:target:a,b",
		"unfence:target:a,b",
		"verify-unchanged",
		"unfence:target:a,b",
		"patch:route",
	}, w.callLog())
	assert.Contains(t, run.out.String(), "Route already carries kcp's fence from an earlier run")
}

func TestExecute_BackOut(t *testing.T) {
	t.Run("reverses back and switches onto the same side", func(t *testing.T) {
		w := readyWorld()
		res := backOut(w)
		run := newTestRun(t, w, w.recordingGateway(7))

		require.NoError(t, run.execute(context.Background(), res))

		assert.Equal(t, StateSwitched, run.state())
		assert.Equal(t, []string{
			"list:target",
			"gather",
			"validate:target:a,b",
			"verify-unchanged",
			"reverse:target:a,b",
			"unfence:target:a,b",
			"verify-unchanged",
			"unfence:target:a,b",
			"patch:route",
		}, w.callLog())
	})

	t.Run("a failure at verify_fence keeps the fence", func(t *testing.T) {
		t.Setenv(killpoint.FailEnvVar, EventVerifyFence)
		w := readyWorld()
		res := backOut(w)
		run := newTestRun(t, w, w.recordingGateway(7))

		err := run.execute(context.Background(), res)

		require.Error(t, err)
		assert.Contains(t, err.Error(), killpoint.FailEnvVar)
		assert.Equal(t, []string{"list:target"}, w.callLog(), "no unfence check and no patch")
		assert.Contains(t, run.out.String(), "Verifying fence failed — keeping the fence: "+RollbackForbiddenReason)
		assert.Equal(t, StateFenced, run.state())
	})

	t.Run("a failure past the line names the other side to move back to", func(t *testing.T) {
		t.Setenv(killpoint.FailEnvVar, EventAwaitSettled)
		w := readyWorld()
		res := backOut(w)
		run := newTestRun(t, w, w.recordingGateway(7))

		require.Error(t, run.execute(context.Background(), res))

		assert.Contains(t, run.out.String(), `set writableOn to "cp" and re-run to move back`)
		assert.Empty(t, filtered(w.callLog(), "patch:", "unfence:"), "no unfence check and no patch: the route was fenced at the start")
	})
}

func TestHandleStepFailure_PreLineRollsBack(t *testing.T) {
	tests := []struct {
		name      string
		failAt    string
		edit      func(w *world, gw *gatewaytest.Fake)
		wantCalls []string
		wantWarn  string
		wantErr   error
	}{
		{
			name:      "verify_fence failure hook",
			failAt:    EventVerifyFence,
			wantCalls: []string{"list:target", "patch:fence", "unfence:source:a,b", "patch:route"},
			wantWarn:  "Verifying fence failed — the fence was removed",
		},
		{
			name: "verify_fence refusal",
			edit: func(w *world, _ *gatewaytest.Fake) {
				w.plan.Reversal.Reverse, w.plan.Reversal.AwaitStopped = []string{"a"}, []string{"b"}
			},
			wantCalls: []string{"list:target", "patch:fence", "gather", "unfence:source:a,b", "patch:route"},
			wantWarn:  "Reversible migration check failed after the fence — the fence was removed",
			wantErr:   ErrVerifyRefused,
		},
		{
			name:      "reverse failure hook",
			failAt:    EventReverse,
			wantCalls: []string{"list:target", "patch:fence", "gather", "validate:target:a,b", "unfence:source:a,b", "patch:route"},
			wantWarn:  "Reversing mirror topics failed — the fence was removed",
		},
		{
			name: "the gateway check before the first reverse-and-start fails to read",
			edit: func(w *world, gw *gatewaytest.Fake) {
				gw.GetGatewayGenerationFn = func(context.Context, string, string) (int64, error) {
					w.record("verify-unchanged")
					return 0, errors.New("the API server is unavailable")
				}
			},
			wantCalls: []string{"list:target", "patch:fence", "gather", "validate:target:a,b", "verify-unchanged", "unfence:source:a,b", "patch:route"},
			wantWarn:  "Reversing mirror topics failed — the fence was removed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.failAt != "" {
				t.Setenv(killpoint.FailEnvVar, tt.failAt)
			}
			w := readyWorld()
			gw := w.recordingGateway(7)
			waits := trackPodWaits(gw)
			if tt.edit != nil {
				tt.edit(w, gw)
			}
			run := newTestRun(t, w, gw)

			err := run.execute(context.Background(), planFixture())

			require.Error(t, err)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
			}
			assert.False(t, run.orch.actions.ReverseSubmitted())
			assert.Equal(t, tt.wantCalls, w.callLog())
			assert.Equal(t, []unfenceCall{{onto: reconcile.SideSource, topics: []string{"a", "b"}}}, w.unfenceCalls,
				"the rollback checks the side the route is bound to")
			got := waits()
			require.Len(t, got, 2)
			assert.Equal(t, map[k8stypes.UID]struct{}{"fenced-1": {}}, got[1], "the rollback patch carries RestoresStart")
			assert.Contains(t, run.out.String(), tt.wantWarn)
			assert.Equal(t, StateInitialized, run.state())
		})
	}
}

func TestHandleStepFailure_EarlierRunsFenceRemovedDirectly(t *testing.T) {
	t.Setenv(killpoint.FailEnvVar, EventFence)
	w := readyWorld()
	res := fencedAtStart(w)
	run := newTestRun(t, w, w.recordingGateway(7))

	err := run.execute(context.Background(), res)

	require.Error(t, err)
	assert.Equal(t, []string{"list:target", "unfence:source:a,b", "patch:route"}, w.callLog())
	assert.Contains(t, run.out.String(), "Fencing route failed — the fence was removed")
	assert.Equal(t, StateLagsOK, run.state(), "no FSM edge: the gateway alone is put right")
}

func TestHandleStepFailure_EarlierRunsFenceRollbackForbiddenKeepsFence(t *testing.T) {
	t.Setenv(killpoint.FailEnvVar, EventFence)
	w := readyWorld()
	res := fencedAtStart(w)
	res.RollbackAllowed = false
	run := newTestRun(t, w, w.recordingGateway(7))

	require.Error(t, run.execute(context.Background(), res))

	assert.Equal(t, []string{"list:target"}, w.callLog(), "no unfence check and no unfence")
	assert.Contains(t, run.out.String(), "Fencing route failed — keeping the fence: "+RollbackForbiddenReason)
	assert.Equal(t, StateLagsOK, run.state())
}

func TestHandleStepFailure_EarlierRunsFenceUnfenceRefusedKeepsFence(t *testing.T) {
	t.Setenv(killpoint.FailEnvVar, EventFence)
	w := readyWorld()
	w.unfence = aNotSettled
	res := fencedAtStart(w)
	run := newTestRun(t, w, w.recordingGateway(7))

	err := run.execute(context.Background(), res)

	require.ErrorIs(t, err, ErrNotReadyToUnfence)
	assert.Contains(t, err.Error(), "; kcp kept the fence because the topics could not be confirmed writable on the source cluster (src-id): ")
	assert.NotContains(t, err.Error(), "removing the fence failed")
	assert.Equal(t, []string{"list:target", "unfence:source:a,b"}, w.callLog(), "no unfence patch")
	assert.NotContains(t, run.out.String(), "the fence was removed")
}

func TestHandleStepFailure_GatewayChangedDuringRollbackStopsWithNoWrite(t *testing.T) {
	tests := []struct {
		name      string
		failAt    string
		res       func(w *world) *migplan.Result
		edit      func(w *world, gw *gatewaytest.Fake)
		stopped   string
		wantCalls []string
	}{
		{
			name:      "abort_fence",
			failAt:    EventVerifyFence,
			res:       func(*world) *migplan.Result { return planFixture() },
			edit:      func(w *world, gw *gatewaytest.Fake) { changedOnPatch(w, gw, 2) },
			stopped:   stoppedAt(StateFenced, false, false),
			wantCalls: []string{"list:target", "patch:fence", "unfence:source:a,b", "patch-refused"},
		},
		{
			name:      "the direct unfence of an earlier run's fence",
			failAt:    EventFence,
			res:       fencedAtStart,
			edit:      func(w *world, gw *gatewaytest.Fake) { changedOnPatch(w, gw, 1) },
			stopped:   stoppedAt(StateLagsOK, true, false),
			wantCalls: []string{"list:target", "unfence:source:a,b", "patch-refused"},
		},
		{
			name: "removing an unconfirmed fence",
			res:  func(*world) *migplan.Result { return planFixture() },
			edit: func(w *world, gw *gatewaytest.Fake) {
				failingAccept(gw, 1)
				changedOnPatch(w, gw, 2)
			},
			stopped:   gateway.UnconfirmedFenceStopped,
			wantCalls: []string{"list:target", "patch:fence", "unfence:source:a,b", "patch-refused"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.failAt != "" {
				t.Setenv(killpoint.FailEnvVar, tt.failAt)
			}
			w := readyWorld()
			res := tt.res(w)
			gw := w.recordingGateway(7)
			tt.edit(w, gw)
			run := newTestRun(t, w, gw)

			err := run.execute(context.Background(), res)

			require.ErrorIs(t, err, gateway.ErrGatewayChanged)
			assert.Contains(t, err.Error(), "kcp made no further gateway write")
			assert.Equal(t, tt.wantCalls, w.callLog())
			out := run.out.String()
			assert.Contains(t, out, "Stopping with no gateway write — "+tt.stopped+".")
			assert.Contains(t, out, "Inspect the gateway:\n   kubectl -n confluent get gateway gateway-initial -o yaml")
			assert.NotContains(t, out, "the fence was removed")
			assert.NotContains(t, out, "Fence removed")
			assert.NotContains(t, out, "reverse-and-start was submitted")
		})
	}
}

func TestHandleStepFailure_RollbackPatchFailedSaysInspect(t *testing.T) {
	t.Setenv(killpoint.FailEnvVar, EventVerifyFence)
	w := readyWorld()
	gw := w.recordingGateway(7)
	patch := gw.PatchRouteGenFn
	patches := 0
	gw.PatchRouteGenFn = func(ctx context.Context, ns, name string, rp gateway.RoutePatch, configID string, expected int64) (gateway.PatchResult, error) {
		patches++
		if patches == 2 {
			return gateway.PatchResult{}, errors.New("admission webhook denied the patch")
		}
		return patch(ctx, ns, name, rp, configID, expected)
	}
	run := newTestRun(t, w, gw)

	err := run.execute(context.Background(), planFixture())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "; additionally, removing the fence failed: ")
	assert.Contains(t, err.Error(), "admission webhook denied the patch")
	assert.Contains(t, err.Error(), "the route may still block every topic, so inspect the gateway before re-running")
	assert.NotContains(t, err.Error(), "kcp kept the fence because")
}

func TestHandleStepFailure_NotFencedAtStartFenceFailureLiftsNothing(t *testing.T) {
	t.Setenv(killpoint.FailEnvVar, EventFence)
	w := readyWorld()
	run := newTestRun(t, w, w.recordingGateway(7))

	require.Error(t, run.execute(context.Background(), planFixture()))

	assert.Equal(t, []string{"list:target"}, w.callLog())
	assert.NotContains(t, run.out.String(), "fence was removed")
}

func TestHandleStepFailure_RollbackForbiddenKeepsFence(t *testing.T) {
	t.Setenv(killpoint.FailEnvVar, EventVerifyFence)
	w := readyWorld()
	res := planFixture()
	res.RollbackAllowed = false
	run := newTestRun(t, w, w.recordingGateway(7))

	require.Error(t, run.execute(context.Background(), res))

	assert.Equal(t, []string{"list:target", "patch:fence"}, w.callLog(), "no unfence check and no unfence")
	assert.Contains(t, run.out.String(), "Verifying fence failed — keeping the fence: "+RollbackForbiddenReason)
	assert.Equal(t, StateFenced, run.state())
}

func TestHandleStepFailure_UnfenceRefusedKeepsFence(t *testing.T) {
	for name, tt := range map[string]struct {
		unfence func(context.Context, reconcile.Side, []string) (reconcile.Report, error)
		want    string
		wantIs  error
	}{
		"the check refuses": {
			unfence: aNotSettled,
			want:    "the topics are not settled writable on the cluster the route would point at, the source cluster (src-id)",
			wantIs:  ErrNotReadyToUnfence,
		},
		"the check fails to read": {
			unfence: readError,
			want:    "checking the topics before unfencing: listing mirror topics: connection refused",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(killpoint.FailEnvVar, EventVerifyFence)
			w := readyWorld()
			w.unfence = tt.unfence
			run := newTestRun(t, w, w.recordingGateway(7))

			err := run.execute(context.Background(), planFixture())

			require.Error(t, err)
			assert.Contains(t, err.Error(), killpoint.FailEnvVar, "the step's own failure")
			assert.Contains(t, err.Error(), tt.want, "the unfence's failure")
			assert.Contains(t, err.Error(), "; kcp kept the fence because the topics could not be confirmed writable on the source cluster (src-id): "+tt.want)
			assert.NotContains(t, err.Error(), "removing the fence failed")
			if tt.wantIs != nil {
				assert.ErrorIs(t, err, tt.wantIs)
			}
			assert.Equal(t, []string{"list:target", "patch:fence", "unfence:source:a,b"}, w.callLog(), "no unfence patch")
			assert.NotContains(t, run.out.String(), "the fence was removed")
			assert.Equal(t, StateFenced, run.state(), "abort_fence was cancelled, so the run stays fenced")
		})
	}
}

func TestHandleStepFailure_PastLineKeepsFence(t *testing.T) {
	tests := []struct {
		name   string
		env    map[string]string
		policy func(*Policy)
		edit   func(t *testing.T, w *world)
	}{
		{
			// Request 1 is verify_fence's validate-only request.
			name: "a topic refused on every attempt",
			edit: func(t *testing.T, w *world) {
				w.target.reverse = refusing(t, "b", "mirror topic is not in a reversible state", func(n int) bool { return n > 1 })
			},
		},
		{
			name: "a settle read error",
			edit: func(_ *testing.T, w *world) { w.unfence = readError },
		},
		{
			name: "the await_settled failure hook",
			env:  map[string]string{killpoint.FailEnvVar: EventAwaitSettled},
		},
		{
			name:   "a batch settle read error",
			policy: func(p *Policy) { p.ReverseBatchSize = 1 },
			edit:   func(_ *testing.T, w *world) { w.batchSettled = readError },
		},
		{
			name: "the reverse_accepted kill point",
			env:  map[string]string{killpoint.EnvVar: killpoint.AfterReverseAccepted},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			w := readyWorld()
			if tt.edit != nil {
				tt.edit(t, w)
			}
			p := testPolicy()
			if tt.policy != nil {
				tt.policy(&p)
			}
			run := newTestRun(t, w, w.recordingGateway(7))

			err := run.orch.Execute(context.Background(), planFixture(), p)

			require.Error(t, err)
			assert.True(t, run.orch.actions.ReverseSubmitted())
			assert.Empty(t, filtered(w.callLog(), "unfence:source"), "no unfence check onto the bound side")
			assert.Equal(t, []string{"patch:fence"}, filtered(w.callLog(), "patch:"), "no unfence")
			out := run.out.String()
			assert.Contains(t, out, pastLineRemediation(planFixture().Reversal.Sides))
			assert.NotContains(t, out, "the fence was removed")
		})
	}
}

func TestHandleStepFailure_ResumePastLineKeepsFence(t *testing.T) {
	tests := []struct {
		name string
		res  func(w *world) *migplan.Result
		env  string
		edit func(w *world, cancel context.CancelFunc)
	}{
		{
			name: "an earlier run's reversal in flight: a settle read error",
			res:  resumeInFlight,
			edit: func(w *world, _ context.CancelFunc) { w.unfence = readError },
		},
		{
			name: "an earlier run's reversal in flight: cancelled in the settle wait",
			res:  resumeInFlight,
			edit: func(w *world, cancel context.CancelFunc) {
				w.unfence = func(ctx context.Context, _ reconcile.Side, _ []string) (reconcile.Report, error) {
					cancel()
					return reconcile.Report{}, ctx.Err()
				}
			},
		},
		{
			name: "an earlier run's reversal in flight: the await_settled failure hook",
			res:  resumeInFlight,
			env:  EventAwaitSettled,
		},
		{
			name: "every topic already reversed: the await_settled failure hook",
			res:  allSwitchOnly,
			env:  EventAwaitSettled,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.env != "" {
				t.Setenv(killpoint.FailEnvVar, tt.env)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w := readyWorld()
			res := tt.res(w)
			if tt.edit != nil {
				tt.edit(w, cancel)
			}
			run := newTestRun(t, w, w.recordingGateway(7))

			require.Error(t, run.execute(ctx, res))

			assert.False(t, run.orch.actions.ReverseSubmitted(), "this run sent no reverse-and-start")
			assert.Equal(t, StateReversed, run.state())
			assert.Empty(t, filtered(w.callLog(), "patch:"), "no patch")
			for _, c := range w.unfenceCalls {
				assert.Equal(t, reconcile.SideTarget, c.onto, "the settle reads only: no unfence check onto the bound side")
			}
			if tt.edit == nil {
				assert.Empty(t, filtered(w.callLog(), "unfence:"), "no unfence check")
			}
			out := run.out.String()
			assert.Contains(t, out, pastLineRemediation(res.Reversal.Sides))
			assert.NotContains(t, out, "Run cancelled")
			assert.NotContains(t, out, "the fence was removed")
		})
	}
}

func TestHandleStepFailure_UnconfirmedFencePastLineKeepsFence(t *testing.T) {
	ctx := context.Background()
	w := readyWorld()
	run := newTestRun(t, w, w.recordingGateway(7))
	require.NoError(t, run.orch.actions.Initialize(ctx, run.config, planFixture()))
	run.orch.fsm.SetState(StateFenceVerified)
	run.orch.actions.reverseSubmitted = true

	err := run.orch.handleStepFailure(ctx, stepFor(t, EventReverse), fmt.Errorf("x: %w", migrun.ErrFenceUnconfirmed))

	require.ErrorIs(t, err, migrun.ErrFenceUnconfirmed)
	assert.Empty(t, w.callLog(), "no unfence check and no patch")
	assert.Contains(t, run.out.String(), pastLineRemediation(planFixture().Reversal.Sides))
	assert.NotContains(t, run.out.String(), "attempting to remove it")
}

func TestHandleStepFailure_CancelledPastLineKeepsFence(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := readyWorld()
	w.unfence = func(ctx context.Context, _ reconcile.Side, _ []string) (reconcile.Report, error) {
		cancel()
		return reconcile.Report{}, ctx.Err()
	}
	run := newTestRun(t, w, w.recordingGateway(7))

	err := run.execute(ctx, planFixture())

	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, []string{"unfence:target:a,b"}, filtered(w.callLog(), "unfence:"), "the settle read only: no unfence check")
	assert.Equal(t, []string{"patch:fence"}, filtered(w.callLog(), "patch:"), "no unfence")
	assert.Contains(t, run.out.String(), pastLineRemediation(planFixture().Reversal.Sides))
	assert.Equal(t, StateReversed, run.state())
}

const cancelledKeepsFenceWarning = "Run cancelled — keeping the fence (every topic on the route is blocked). Re-run the same command to continue"

func TestHandleStepFailure_CancelledBeforeTheLineKeepsTheFence(t *testing.T) {
	t.Run("this run's fence", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w := readyWorld()
		run := newTestRun(t, w, w.recordingGateway(7))
		run.orch.actions.deps.Gather = func(context.Context) (*reconcile.Plan, error) {
			w.record("gather")
			cancel()
			return nil, context.Canceled
		}

		require.Error(t, run.execute(ctx, planFixture()))

		assert.Equal(t, []string{"list:target", "patch:fence", "gather"}, w.callLog(), "no unfence on a dead context")
		out := run.out.String()
		assert.Contains(t, out, "[WARN] "+cancelledKeepsFenceWarning)
		assert.NotContains(t, out, "fence was removed")
		assert.NotContains(t, out, "reverse-and-start was submitted")
		assert.Equal(t, StateFenced, run.state())
	})

	t.Run("an earlier run's fence", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w := readyWorld()
		res := fencedAtStart(w)
		w.target.list = func(ctx context.Context, _ clusterlink.Config) ([]clusterlink.MirrorTopic, error) {
			cancel()
			return nil, ctx.Err()
		}
		run := newTestRun(t, w, w.recordingGateway(7))

		require.ErrorIs(t, run.execute(ctx, res), context.Canceled)

		assert.Equal(t, []string{"list:target"}, w.callLog(), "no unfence on a dead context")
		out := run.out.String()
		assert.Contains(t, out, "[WARN] "+cancelledKeepsFenceWarning)
		assert.NotContains(t, out, "fence was removed")
		assert.Equal(t, StateInitialized, run.state())
	})

	t.Run("no fence on the route", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w := readyWorld()
		w.target.list = func(ctx context.Context, _ clusterlink.Config) ([]clusterlink.MirrorTopic, error) {
			cancel()
			return nil, ctx.Err()
		}
		run := newTestRun(t, w, w.recordingGateway(7))

		require.ErrorIs(t, run.execute(ctx, planFixture()), context.Canceled)

		assert.Equal(t, []string{"list:target"}, w.callLog())
		assert.NotContains(t, run.out.String(), "[WARN]")
	})
}

func TestHandleStepFailure_FenceUnconfirmedOnACancelKeepsFence(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := readyWorld()
	gw := w.recordingGateway(7)
	gw.WaitForGatewayAcceptedFn = func(context.Context, string, string, time.Duration, time.Duration) error {
		cancel()
		return context.Canceled
	}
	run := newTestRun(t, w, gw)

	err := run.execute(ctx, planFixture())

	require.ErrorIs(t, err, migrun.ErrFenceUnconfirmed)
	assert.Equal(t, []string{"list:target", "patch:fence"}, w.callLog(), "no unfence check and no patch")
	out := run.out.String()
	assert.Contains(t, out, "[WARN] Fence could not be confirmed on every gateway pod — keeping the fence: the run was cancelled. Re-run the same command to continue\n")
	assert.NotContains(t, out, "attempting to remove it")
}

func TestHandleStepFailure_SwitchUnconfirmedWarnsOnly(t *testing.T) {
	w := readyWorld()
	gw := w.recordingGateway(7)
	failingAccept(gw, 2)
	run := newTestRun(t, w, gw)

	err := run.execute(context.Background(), planFixture())

	require.ErrorIs(t, err, migrun.ErrSwitchUnconfirmed)
	assert.Equal(t, []string{"patch:fence", "patch:route"}, filtered(w.callLog(), "patch:"), "no rollback")
	assert.Empty(t, filtered(w.callLog(), "unfence:source"))
	out := run.out.String()
	assert.Contains(t, out, gateway.SwitchUnconfirmedWarning("the route on cc", "the fenced route"))
	assert.NotContains(t, out, "reverse-and-start was submitted")
	assert.Equal(t, StateSettled, run.state())
}

func TestHandleStepFailure_SwitchFailedKeepsFence(t *testing.T) {
	tests := []struct {
		name string
		env  string
		edit func(w *world, gw *gatewaytest.Fake)
		want string
	}{
		{
			name: "the switch patch fails",
			edit: func(w *world, gw *gatewaytest.Fake) {
				patch := gw.PatchRouteGenFn
				patches := 0
				gw.PatchRouteGenFn = func(ctx context.Context, ns, name string, rp gateway.RoutePatch, configID string, expected int64) (gateway.PatchResult, error) {
					patches++
					if patches == 2 {
						w.record("patch:route")
						return gateway.PatchResult{}, errors.New("admission webhook denied the patch")
					}
					return patch(ctx, ns, name, rp, configID, expected)
				}
			},
			want: "admission webhook denied the patch",
		},
		{
			name: "the unfence check refuses",
			edit: func(w *world, _ *gatewaytest.Fake) {
				checks := 0
				w.unfence = func(context.Context, reconcile.Side, []string) (reconcile.Report, error) {
					checks++
					if checks == 2 {
						return notSettled("a"), nil
					}
					return reconcile.Report{}, nil
				}
			},
			want: "the topics are not settled writable on the cluster the route would point at",
		},
		{
			name: "the failure hook",
			env:  EventSwitch,
			want: killpoint.FailEnvVar,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.env != "" {
				t.Setenv(killpoint.FailEnvVar, tt.env)
			}
			w := readyWorld()
			gw := w.recordingGateway(7)
			if tt.edit != nil {
				tt.edit(w, gw)
			}
			run := newTestRun(t, w, gw)

			err := run.execute(context.Background(), planFixture())

			require.Error(t, err)
			assert.NotErrorIs(t, err, migrun.ErrSwitchUnconfirmed)
			assert.Empty(t, filtered(w.callLog(), "unfence:source"), "no rollback")
			assert.Contains(t, run.out.String(), "Switch failed — keeping the fence: ")
			assert.Contains(t, run.out.String(), tt.want)
			assert.Contains(t, run.out.String(), ". Resolve the failure, then re-run the same command to finish the switch\n")
			assert.NotContains(t, run.out.String(), "transition canceled")
			assert.Equal(t, StateSettled, run.state())
		})
	}
}

func TestHandleStepFailure_FenceUnconfirmedRollsBackIfAllowed(t *testing.T) {
	t.Run("allowed", func(t *testing.T) {
		w := readyWorld()
		gw := w.recordingGateway(7)
		failingAccept(gw, 1)
		run := newTestRun(t, w, gw)

		err := run.execute(context.Background(), planFixture())

		require.ErrorIs(t, err, migrun.ErrFenceUnconfirmed)
		assert.Equal(t, []string{"list:target", "patch:fence", "unfence:source:a,b", "patch:route"}, w.callLog())
		out := run.out.String()
		assert.Contains(t, out, "Fence could not be confirmed on every gateway pod — attempting to remove it")
		assert.Contains(t, out, "Fence removed")
		assert.Equal(t, StateLagsOK, run.state())
	})

	t.Run("forbidden", func(t *testing.T) {
		w := readyWorld()
		gw := w.recordingGateway(7)
		failingAccept(gw, 1)
		res := planFixture()
		res.RollbackAllowed = false
		run := newTestRun(t, w, gw)

		err := run.execute(context.Background(), res)

		require.ErrorIs(t, err, migrun.ErrFenceUnconfirmed)
		assert.Equal(t, []string{"list:target", "patch:fence"}, w.callLog())
		assert.Contains(t, run.out.String(), gateway.FenceKeptWarning(RollbackForbiddenReason))
	})

	for name, tt := range map[string]struct {
		unfence func(context.Context, reconcile.Side, []string) (reconcile.Report, error)
		want    string
		wantIs  error
	}{
		"the unfence check refuses": {
			unfence: aNotSettled,
			want:    "the topics are not settled writable on the cluster the route would point at",
			wantIs:  ErrNotReadyToUnfence,
		},
		"the unfence check fails to read": {
			unfence: readError,
			want:    "checking the topics before unfencing: listing mirror topics: connection refused",
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := readyWorld()
			w.unfence = tt.unfence
			gw := w.recordingGateway(7)
			failingAccept(gw, 1)
			run := newTestRun(t, w, gw)

			err := run.execute(context.Background(), planFixture())

			require.ErrorIs(t, err, migrun.ErrFenceUnconfirmed)
			if tt.wantIs != nil {
				require.ErrorIs(t, err, tt.wantIs)
			}
			assert.Contains(t, err.Error(), "; kcp kept the fence because the topics could not be confirmed writable on the source cluster (src-id): "+tt.want)
			assert.NotContains(t, err.Error(), "additionally")
			assert.Equal(t, []string{"list:target", "patch:fence", "unfence:source:a,b"}, w.callLog(), "no unfence patch")
			assert.NotContains(t, run.out.String(), "Fence removed")
		})
	}

	t.Run("the unfence patch fails", func(t *testing.T) {
		w := readyWorld()
		gw := w.recordingGateway(7)
		failingAccept(gw, 1)
		patch := gw.PatchRouteGenFn
		patches := 0
		gw.PatchRouteGenFn = func(ctx context.Context, ns, name string, rp gateway.RoutePatch, configID string, expected int64) (gateway.PatchResult, error) {
			patches++
			if patches == 2 {
				return gateway.PatchResult{}, errors.New("admission webhook denied the patch")
			}
			return patch(ctx, ns, name, rp, configID, expected)
		}
		run := newTestRun(t, w, gw)

		err := run.execute(context.Background(), planFixture())

		require.ErrorIs(t, err, migrun.ErrFenceUnconfirmed)
		assert.Contains(t, err.Error(), "; additionally, removing the fence failed: ")
		assert.Contains(t, err.Error(), "the gateway may still hold the fenced route on some pods, so inspect it before re-running")
		assert.NotContains(t, err.Error(), "kcp kept the fence because")
	})
}

func TestExecute_HoldAfterWaitsForTheRelease(t *testing.T) {
	file := filepath.Join(t.TempDir(), "release")
	t.Setenv(killpoint.HoldEnvVar, StateFenced)
	t.Setenv(killpoint.HoldFileEnvVar, file)
	w := readyWorld()
	run := newTestRun(t, w, w.recordingGateway(7))

	done := make(chan error, 1)
	go func() { done <- run.execute(context.Background(), planFixture()) }()

	require.Eventually(t, func() bool {
		_, err := os.Stat(file + ".held")
		return err == nil
	}, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, []string{"list:target", "patch:fence"}, w.callLog(), "held right after the fence")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the run did not carry on after the release")
	}
	assert.Equal(t, StateSwitched, run.state())
}

func TestExecute_CancelAfterEachState(t *testing.T) {
	for _, state := range []string{StateInitialized, StateLagsOK, StateFenced, StateFenceVerified, StateReversed, StateSettled, StateSwitched} {
		t.Run(state, func(t *testing.T) {
			t.Setenv(killpoint.EnvVar, state)
			w := readyWorld()
			run := newTestRun(t, w, w.recordingGateway(7))

			err := run.execute(context.Background(), planFixture())

			require.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, state, run.state())
			assert.Empty(t, filtered(w.callLog(), "unfence:source"), "no compensation")
			if state != StateSwitched {
				assert.Empty(t, filtered(w.callLog(), "patch:route"), "no unfence and no switch")
			}
			assert.NotContains(t, run.out.String(), "[WARN]")
		})
	}
}

func TestExecute_MissingDependenciesFailBeforeAnyStep(t *testing.T) {
	w := readyWorld()
	deps := w.deps()
	deps.Gather = nil
	a := NewRSActions(fakeTransitioner(w.recordingGateway(7)), deps)
	a.reporter = quietReporter()
	o := NewRSOrchestrator(testConfig(), a)

	err := o.Execute(context.Background(), planFixture(), testPolicy())

	require.ErrorContains(t, err, "Gather")
	assert.Equal(t, StateUninitialized, o.fsm.Current())
	assert.Empty(t, w.callLog())
}

func TestExecute_RefusedPlanStaysUninitialized(t *testing.T) {
	w := readyWorld()
	run := newTestRun(t, w, w.recordingGateway(7))
	res := planFixture()
	res.Refused, res.Reasons = true, []string{"a: no mirror row"}

	err := run.execute(context.Background(), res)

	require.ErrorContains(t, err, "a: no mirror row")
	assert.Equal(t, StateUninitialized, run.state())
	assert.Empty(t, w.callLog())
}

func TestAbortFenceEdge(t *testing.T) {
	w := readyWorld()
	run := newTestRun(t, w, w.recordingGateway(7))
	for _, s := range []string{StateFenced, StateFenceVerified} {
		run.orch.fsm.SetState(s)
		assert.True(t, run.orch.fsm.Can(EventAbortFence), "abort_fence from %s", s)
	}
	for _, s := range []string{StateUninitialized, StateInitialized, StateLagsOK, StateReversed, StateSettled, StateSwitched} {
		run.orch.fsm.SetState(s)
		assert.False(t, run.orch.fsm.Can(EventAbortFence), "no abort_fence from %s", s)
	}
}

func TestRollbackReason(t *testing.T) {
	verify, reverse := stepFor(t, EventVerifyFence), stepFor(t, EventReverse)

	assert.Equal(t, "Reversible migration check failed after the fence", rollbackReason(verify, fmt.Errorf("%w: y", ErrVerifyRefused)))
	assert.Equal(t, "Verifying fence failed", rollbackReason(verify, errors.New("timeout")))
	assert.Equal(t, "Reversing mirror topics failed", rollbackReason(reverse, errors.New("boom")))
}

func TestPastLineRemediation(t *testing.T) {
	forward := planFixture().Reversal.Sides
	back := forward
	back.Bound, back.BackOut, back.Fenced = reconcile.SideTarget, true, true

	want := `reverse-and-start was submitted, so kcp keeps the fence and does not undo it. Re-run the same command to finish the migration, or set writableOn to "cp" and re-run to move back`
	assert.Equal(t, want, pastLineRemediation(forward), "a forward run moves back to the side the route is bound to")
	assert.Equal(t, want, pastLineRemediation(back), "a back-out moves back to the other side, not the one it is bound to")
	assert.Equal(t, want, PastLineRemediation("cp"))
}

func TestRollbackForbiddenReason(t *testing.T) {
	assert.Equal(t, "reconcile did not allow a rollback for this run (a back-out, or a topic already reversed or reversing at the start). Resolve the failure, then re-run", RollbackForbiddenReason)
}

func TestStoppedAt_Table(t *testing.T) {
	tests := []struct {
		state            string
		fencedAtStart    bool
		reverseSubmitted bool
		want             string
	}{
		{StateUninitialized, false, false, "no fence applied"},
		{StateInitialized, false, false, "no fence applied"},
		{StateLagsOK, false, false, "no fence applied"},
		{StateUninitialized, true, false, "an earlier run's fence applied"},
		{StateInitialized, true, false, "an earlier run's fence applied"},
		{StateLagsOK, true, false, "an earlier run's fence applied"},
		{StateFenced, false, false, "fence applied, not verified"},
		{StateFenced, true, false, "fence applied, not verified"},
		{StateFenceVerified, false, false, "fence applied, nothing reversed"},
		{StateFenceVerified, true, true, "fence applied, reversal submitted, not finished"},
		{StateReversed, false, true, "fence applied, reversal accepted, not settled"},
		{StateSettled, false, true, "fence applied, topics reversed, route not switched"},
		{StateSwitched, false, true, "route switched"},
		{"some_future_state", false, false, "run stopped at state some_future_state"},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s/%v/%v", tt.state, tt.fencedAtStart, tt.reverseSubmitted), func(t *testing.T) {
			assert.Equal(t, tt.want, stoppedAt(tt.state, tt.fencedAtStart, tt.reverseSubmitted))
		})
	}
}
