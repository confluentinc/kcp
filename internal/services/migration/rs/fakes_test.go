package rs

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/gateway/gatewaytest"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/confluentinc/kcp/internal/services/migration/rs/rstest"
	"github.com/fatih/color"
	"github.com/stretchr/testify/require"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

func testPolicy() Policy { return Policy{PollInterval: time.Millisecond} }

func planFixture() *migplan.Result { return rstest.Plan("a", "b") }

// everyStep is canonicalWorkflow's events, in order.
var everyStep = []string{
	EventInitialize, EventWaitForLags, EventFence, EventPauseOffsetSync, EventVerifyFence, EventCopyOffsets,
	EventReverse, EventAwaitSettled, EventSwitch, EventRestoreOffsetSync, EventAwaitMirrors,
}

// everyStateBeforeTheLast is every state a full run passes through before mirrored, in order.
var everyStateBeforeTheLast = []string{
	StateInitialized, StateLagsOK, StateFenced, StateOffsetSyncPaused, StateFenceVerified, StateOffsetsCopied,
	StateReversed, StateSettled, StateSwitched, StateOffsetSyncRestored,
}

// world is everything the state machine reads and writes besides the gateway. Besides the rstest.Link and
// rstest.Gateway entries, log holds "gather", "unfence:<side>:<topics>" (ReadyToUnfence),
// "settled:<side>:<topics>" (Settled) and "mirrors:<side>:<topics>" (MirrorsActive).
type world struct {
	log            *rstest.CallLog
	source, target *rstest.Link
	plan           *reconcile.Plan
	gatherErr      error
	unfence        func(ctx context.Context, onto reconcile.Side, topics []string) (reconcile.Report, error)
	settled        func(ctx context.Context, onto reconcile.Side, topics []string) (reconcile.Report, []string, error)
	mirrors        func(ctx context.Context, onto reconcile.Side, topics []string) (reconcile.Report, []string, error)
	// rendered receives a verify_fence refusal.
	rendered bytes.Buffer
	// offsetSync is the input's declared baseline: kcp copies offsets when set.
	offsetSync *reconcile.OffsetSyncBaseline
	// sourceGroups and targetGroups are each cluster's consumer groups.
	sourceGroups, targetGroups *fakeGroups
}

// newWorld is a world planFixture runs through to the end in: a and b caught up on the target's copy, every
// check passing, and the re-gather behind the fence finding the same run.
func newWorld() *world {
	log := &rstest.CallLog{}
	return &world{
		log:          log,
		source:       &rstest.Link{Side: reconcile.SideSource, Log: log},
		target:       &rstest.Link{Side: reconcile.SideTarget, Log: log, Lists: []rstest.ListResult{{Mirrors: rstest.MirrorsWithLag(0, "a", "b")}}},
		plan:         rstest.Fresh(planFixture()),
		sourceGroups: &fakeGroups{side: reconcile.SideSource, log: log, topics: []string{"a", "b"}},
		targetGroups: &fakeGroups{side: reconcile.SideTarget, log: log, topics: []string{"a", "b"}},
	}
}

func (w *world) gateway() *gatewaytest.Fake { return rstest.Gateway(w.log, 7) }

func testInput() reconcile.ReversibleInput {
	return reconcile.ReversibleInput{
		Topics:          []string{"a", "b"},
		Route:           "migration-route",
		LinkName:        "rev-link",
		SourceDomain:    "cp",
		TargetDomain:    "cc",
		WritableOn:      "cc",
		SourceClusterID: "src-id",
		TargetClusterID: "lkc-tgt",
	}
}

func (w *world) deps() Dependencies {
	in := testInput()
	in.OffsetSync = w.offsetSync
	return Dependencies{
		Input: in,
		Gather: func(context.Context) (*reconcile.Plan, error) {
			w.log.Record("gather")
			return w.plan, w.gatherErr
		},
		ReadyToUnfence: func(ctx context.Context, onto reconcile.Side, topics []string) (reconcile.Report, error) {
			w.log.Record("unfence:" + string(onto) + ":" + strings.Join(topics, ","))
			if w.unfence != nil {
				return w.unfence(ctx, onto, topics)
			}
			return reconcile.Report{}, nil
		},
		Settled: func(ctx context.Context, onto reconcile.Side, topics []string) (reconcile.Report, []string, error) {
			w.log.Record("settled:" + string(onto) + ":" + strings.Join(topics, ","))
			if w.settled != nil {
				return w.settled(ctx, onto, topics)
			}
			return reconcile.Report{}, nil, nil
		},
		MirrorsActive: func(ctx context.Context, onto reconcile.Side, topics []string) (reconcile.Report, []string, error) {
			w.log.Record("mirrors:" + string(onto) + ":" + strings.Join(topics, ","))
			if w.mirrors != nil {
				return w.mirrors(ctx, onto, topics)
			}
			return reconcile.Report{}, nil, nil
		},
		SourceLink:   LinkCopy{Client: w.source, Config: clusterlink.Config{RestEndpoint: "http://source", ClusterID: in.SourceClusterID, LinkName: in.LinkName}},
		TargetLink:   LinkCopy{Client: w.target, Config: clusterlink.Config{RestEndpoint: "http://target", ClusterID: in.TargetClusterID, LinkName: in.LinkName}},
		Out:          &w.rendered,
		SourceGroups: w.sourceGroups.groupSide(),
		TargetGroups: w.targetGroups.groupSide(),
	}
}

// testRun is a real orchestrator and its actions over the fake world and gateway, with the terminal output
// (stdout and stderr, uncoloured) captured in out.
type testRun struct {
	w      *world
	orch   *RSOrchestrator
	a      *RSActions
	config *migrun.MigrationConfig
	out    *bytes.Buffer
}

func newRun(t *testing.T, w *world, gw *gatewaytest.Fake) *testRun {
	t.Helper()
	noColor := color.NoColor
	color.NoColor = true
	t.Cleanup(func() { color.NoColor = noColor })
	a := NewRSActions(gateway.NewTransitionerFactory(gw), w.deps())
	var out bytes.Buffer
	a.reporter = &reporter{out: &out, err: &out}
	config := &migrun.MigrationConfig{MigrationId: "rs-1", K8sNamespace: "confluent", InitialCrName: "gateway-initial"}
	return &testRun{w: w, orch: NewRSOrchestrator(config, a), a: a, config: config, out: &out}
}

func (r *testRun) execute(ctx context.Context, res *migplan.Result) error {
	return r.orch.Execute(ctx, res, testPolicy())
}

func (r *testRun) state() string { return r.orch.fsm.Current() }

// at initializes the actions from res and applies the fence (skipped when an earlier run's is on the route), then
// clears the call log and the output: where a test of a later step starts.
func (r *testRun) at(t *testing.T, res *migplan.Result) {
	t.Helper()
	require.NoError(t, r.a.Initialize(context.Background(), r.config, res))
	require.NoError(t, r.a.Fence(context.Background(), r.config))
	r.w.log.Reset()
	r.out.Reset()
}

// fencedAtStart is planFixture on a route an earlier run fenced.
func fencedAtStart(w *world) *migplan.Result {
	res := planFixture()
	res.FencedAtStart = true
	w.plan = rstest.Fresh(res)
	return res
}

// allSwitchOnly is a rerun after an earlier run reversed every topic and stopped before the switch.
func allSwitchOnly(w *world) *migplan.Result {
	res := planFixture()
	res.FencedAtStart, res.RollbackAllowed = true, false
	res.Reversal.Reverse, res.Reversal.SwitchOnly = nil, []string{"a", "b"}
	w.plan = rstest.Fresh(res)
	return res
}

// resumeInFlight is a rerun after an earlier run submitted the reversal of a and b, which is still settling.
func resumeInFlight(w *world) *migplan.Result {
	res := planFixture()
	res.FencedAtStart, res.RollbackAllowed = true, false
	res.AwaitStopped = []string{"a", "b"}
	res.Reversal.Reverse, res.Reversal.AwaitStopped = nil, []string{"a", "b"}
	w.plan = rstest.Fresh(res)
	return res
}

// backOutToSource is a forward run turned around part way: the route is fenced on cp (the source), the side being
// made writable again, and the topics are reversed back onto it on the source's copy.
func backOutToSource(w *world) *migplan.Result {
	res := planFixture()
	res.FencedAtStart, res.RollbackAllowed = true, false
	res.SwitchoverYAML = rstest.RouteOnCP
	res.Reversal.Sides = reconcile.Sides{
		Writable: reconcile.SideSource, Mirror: reconcile.SideTarget,
		WritableDomain: "cp", MirrorDomain: "cc",
		Bound: reconcile.SideSource, Fenced: true, BackOut: true, Moving: true,
	}
	res.Reversal.ReverseOn = reconcile.SideSource
	w.source.Lists = []rstest.ListResult{{Mirrors: rstest.MirrorsWithLag(0, "a", "b")}}
	w.plan = rstest.Fresh(res)
	return res
}

// notSettled is the unfence check refusing topics as still reversing onto the target.
func notSettled(topics ...string) reconcile.Report {
	problems := make([]string, 0, len(topics))
	for _, t := range topics {
		problems = append(problems, t+" is not settled writable on the target cluster (lkc-tgt): its reversal onto that cluster has not finished")
	}
	return reconcile.Report{Preconditions: []reconcile.PreconditionResult{
		{Name: "both copies of the link exist", OK: true},
		{Name: reconcile.RsUnfenceCheckName, Detail: strings.Join(problems, "; ")},
	}}
}

// reversingOntoTarget is the unfence facts with topics mid-reversal onto the target, for the real settle check.
func reversingOntoTarget(topics ...string) reconcile.ReversibleFacts {
	rows := func(s reconcile.RowStatus) map[string]reconcile.MirrorRow {
		out := map[string]reconcile.MirrorRow{}
		for _, t := range topics {
			out[t] = reconcile.MirrorRow{Status: s}
		}
		return out
	}
	return reconcile.ReversibleFacts{
		SourceTopics: topics, TargetTopics: topics,
		SourceLink: reconcile.LinkCopy{Found: true, Rows: rows(reconcile.RowPendingMirror)},
		TargetLink: reconcile.LinkCopy{Found: true, Rows: rows(reconcile.RowPendingStopped)},
	}
}

func refuseA(context.Context, reconcile.Side, []string) (reconcile.Report, error) {
	return notSettled("a"), nil
}

func readError(context.Context, reconcile.Side, []string) (reconcile.Report, error) {
	return reconcile.Report{}, errors.New("listing mirror topics: connection refused")
}

// changedCR is the refusal a guarded write or check returns once the CR moved.
func changedCR(expected, observed int64) *gateway.GenerationChangedError {
	return &gateway.GenerationChangedError{Namespace: "confluent", Gateway: "gateway-initial", Expected: expected, Observed: observed}
}

// failingPatch makes the n-th (1-based) route patch fail with err, logged as "patch-failed".
func failingPatch(w *world, gw *gatewaytest.Fake, n int, err error) {
	patch := gw.PatchRouteGenFn
	patches := 0
	gw.PatchRouteGenFn = func(ctx context.Context, ns, name string, rp gateway.RoutePatch, configID string, expected int64) (gateway.PatchResult, error) {
		patches++
		if patches == n {
			w.log.Record("patch-failed")
			return gateway.PatchResult{}, err
		}
		return patch(ctx, ns, name, rp, configID, expected)
	}
}

// failingAccept fails the n-th (1-based) gateway acceptance wait.
func failingAccept(gw *gatewaytest.Fake, n int) {
	accepts := 0
	gw.WaitForGatewayAcceptedFn = func(context.Context, string, string, time.Duration, time.Duration) error {
		accepts++
		if accepts == n {
			return errors.New("gateway spec not accepted")
		}
		return nil
	}
}

// generationReads makes the i-th gateway generation read return gens[i], the last once they run out.
func generationReads(w *world, gw *gatewaytest.Fake, gens ...int64) {
	reads := 0
	gw.GetGatewayGenerationFn = func(context.Context, string, string) (int64, error) {
		w.log.Record("verify-unchanged")
		i := min(reads, len(gens)-1)
		reads++
		return gens[i], nil
	}
}

// trackPodWaits makes the gateway roll its pods and returns the pods each patch waited on. The fence's roll adds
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
		return waits
	}
}
