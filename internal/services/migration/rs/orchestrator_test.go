package rs

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/gateway/gatewaytest"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/killpoint"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/confluentinc/kcp/internal/services/migration/rs/rstest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

func assertInOrder(t *testing.T, out string, lines ...string) {
	t.Helper()
	at := 0
	for _, l := range lines {
		i := strings.Index(out[at:], l)
		require.GreaterOrEqual(t, i, 0, "%q in order in:\n%s", l, out)
		at += i + len(l)
	}
}

func TestExecute_HappyPath(t *testing.T) {
	w := newWorld()
	gw := w.gateway()
	waits := trackPodWaits(gw)
	run := newRun(t, w, gw)

	require.NoError(t, run.execute(context.Background(), planFixture()))

	assert.Equal(t, StateMirrored, run.state())
	assert.Equal(t, []string{
		"list:target",
		"patch:fence",
		"gather",
		"validate:target:a,b",
		"verify-unchanged",
		"reverse:target:a,b",
		"settled:target:a,b",
		"verify-unchanged",
		"unfence:target:a,b",
		"patch:route",
		"mirrors:target:a,b",
	}, w.log.Entries())
	assertInOrder(t, run.out.String(),
		"Initializing reversible static migration...",
		"Waiting for mirror lag...",
		"Fencing route...",
		"Verifying fence...",
		"Reversing mirror topics...",
		"Waiting for the reversal to settle...",
		"Switching route...",
		"Confirming the mirrors back (post-migration; clients are not affected)...",
		"[OK] Clients are migrated: every topic is writable on the target cluster (lkc-tgt), and the gateway routes clients to cc",
		"[OK] All 2 topic(s) are ACTIVE mirrors on the source cluster (src-id): the link can reverse them back",
		"Reversible static migration complete!",
	)
	got := waits()
	require.Len(t, got, 2)
	assert.Equal(t, map[k8stypes.UID]struct{}{"pre-1": {}, "fenced-1": {}}, got[1], "the switch does not restore the start-of-run route")
}

func TestExecute_RerunsRunToSwitched(t *testing.T) {
	tests := []struct {
		name string
		res  func(*world) *migplan.Result
		want []string
	}{
		{
			name: "an earlier run's fence is not applied again",
			res:  fencedAtStart,
			want: []string{"list:target", "gather", "validate:target:a,b", "verify-unchanged", "reverse:target:a,b",
				"settled:target:a,b", "verify-unchanged", "unfence:target:a,b", "patch:route", "mirrors:target:a,b"},
		},
		{
			name: "every topic already reversed goes straight to the switch, which still checks them",
			res:  allSwitchOnly,
			want: []string{"gather", "verify-unchanged", "unfence:target:a,b", "patch:route", "mirrors:target:a,b"},
		},
		{
			name: "a back-out reverses on the source's copy and switches onto the source",
			res:  backOutToSource,
			want: []string{"list:source", "gather", "validate:source:a,b", "verify-unchanged", "reverse:source:a,b",
				"settled:source:a,b", "verify-unchanged", "unfence:source:a,b", "patch:route", "mirrors:source:a,b"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld()
			res := tt.res(w)
			run := newRun(t, w, w.gateway())

			require.NoError(t, run.execute(context.Background(), res))

			assert.Equal(t, StateMirrored, run.state())
			assert.Equal(t, tt.want, w.log.Entries())
		})
	}
}

func TestExecute_BackOutPastTheLineNamesTheOtherSide(t *testing.T) {
	t.Setenv(killpoint.FailEnvVar, EventAwaitSettled)
	w := newWorld()
	res := backOutToSource(w)
	run := newRun(t, w, w.gateway())

	require.Error(t, run.execute(context.Background(), res))

	assert.Empty(t, w.log.Filter("patch:", "unfence:"))
	assert.Contains(t, run.out.String(), `[WARN] reverse-and-start was submitted, so kcp keeps the fence and does not undo it. `+
		`Re-run the same command to finish the migration, or set writableOn to "cc" and re-run to move back`)
}

func TestHandleStepFailure_BeforeTheLineRollsBack(t *testing.T) {
	tests := []struct {
		name     string
		edit     func(w *world, gw *gatewaytest.Fake)
		wantErr  error
		wantLog  []string
		wantWarn string
	}{
		{
			name: "verify_fence refuses",
			edit: func(w *world, _ *gatewaytest.Fake) {
				w.plan.Reversal.Reverse, w.plan.Reversal.AwaitStopped = []string{"a"}, []string{"b"}
			},
			wantErr:  ErrVerifyRefused,
			wantLog:  []string{"list:target", "patch:fence", "gather", "unfence:source:a,b", "patch:route"},
			wantWarn: "Reversible migration check failed after the fence — the fence was removed",
		},
		{
			name: "the gateway read before the first reverse-and-start fails",
			edit: func(w *world, gw *gatewaytest.Fake) {
				gw.GetGatewayGenerationFn = func(context.Context, string, string) (int64, error) {
					w.log.Record("verify-unchanged")
					return 0, errors.New("the API server is unavailable")
				}
			},
			wantLog:  []string{"list:target", "patch:fence", "gather", "validate:target:a,b", "verify-unchanged", "unfence:source:a,b", "patch:route"},
			wantWarn: "Reversing mirror topics failed — the fence was removed",
		},
		{
			name:     "a copy of the link breaks after verify_fence",
			edit:     func(w *world, _ *gatewaytest.Fake) { w.target.LinkError = "UNRESOLVABLE_BOOTSTRAP_ERROR" },
			wantLog:  []string{"list:target", "patch:fence", "gather", "validate:target:a,b", "unfence:source:a,b", "patch:route"},
			wantWarn: "Reversing mirror topics failed — the fence was removed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld()
			gw := w.gateway()
			waits := trackPodWaits(gw)
			tt.edit(w, gw)
			run := newRun(t, w, gw)

			err := run.execute(context.Background(), planFixture())

			require.Error(t, err)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
			}
			assert.False(t, run.a.ReverseSubmitted())
			assert.Equal(t, tt.wantLog, w.log.Entries())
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
	w := newWorld()
	res := fencedAtStart(w)
	run := newRun(t, w, w.gateway())

	require.Error(t, run.execute(context.Background(), res))

	assert.Equal(t, []string{"list:target", "unfence:source:a,b", "patch:route"}, w.log.Entries())
	assert.Equal(t, StateLagsOK, run.state(), "no FSM edge: the gateway alone is put right")
}

func TestHandleStepFailure_NotFencedAtStartFenceFailureLiftsNothing(t *testing.T) {
	t.Setenv(killpoint.FailEnvVar, EventFence)
	w := newWorld()
	run := newRun(t, w, w.gateway())

	require.Error(t, run.execute(context.Background(), planFixture()))

	assert.Equal(t, []string{"list:target"}, w.log.Entries())
}

func TestHandleStepFailure_FenceUnconfirmedRollsBackIfAllowed(t *testing.T) {
	w := newWorld()
	gw := w.gateway()
	failingAccept(gw, 1)
	run := newRun(t, w, gw)

	err := run.execute(context.Background(), planFixture())

	require.ErrorIs(t, err, migrun.ErrFenceUnconfirmed)
	assert.Equal(t, []string{"list:target", "patch:fence", "unfence:source:a,b", "patch:route"}, w.log.Entries())
	assert.Equal(t, StateLagsOK, run.state())
}

func TestHandleStepFailure_GatewayChangedDuringRollbackStopsWithNoWrite(t *testing.T) {
	tests := []struct {
		name    string
		failAt  string
		res     func(*world) *migplan.Result
		edit    func(w *world, gw *gatewaytest.Fake)
		stopped string
		wantLog []string
	}{
		{
			name:    "abort_fence",
			failAt:  EventVerifyFence,
			res:     func(*world) *migplan.Result { return planFixture() },
			edit:    func(w *world, gw *gatewaytest.Fake) { failingPatch(w, gw, 2, changedCR(8, 9)) },
			stopped: "fence applied, not verified",
			wantLog: []string{"list:target", "patch:fence", "unfence:source:a,b", "patch-failed"},
		},
		{
			name:    "the direct unfence of an earlier run's fence",
			failAt:  EventFence,
			res:     fencedAtStart,
			edit:    func(w *world, gw *gatewaytest.Fake) { failingPatch(w, gw, 1, changedCR(7, 8)) },
			stopped: "an earlier run's fence applied",
			wantLog: []string{"list:target", "unfence:source:a,b", "patch-failed"},
		},
		{
			name: "removing an unconfirmed fence",
			res:  func(*world) *migplan.Result { return planFixture() },
			edit: func(w *world, gw *gatewaytest.Fake) {
				failingAccept(gw, 1)
				failingPatch(w, gw, 2, changedCR(8, 9))
			},
			stopped: gateway.UnconfirmedFenceStopped,
			wantLog: []string{"list:target", "patch:fence", "unfence:source:a,b", "patch-failed"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.failAt != "" {
				t.Setenv(killpoint.FailEnvVar, tt.failAt)
			}
			w := newWorld()
			res := tt.res(w)
			gw := w.gateway()
			tt.edit(w, gw)
			run := newRun(t, w, gw)

			err := run.execute(context.Background(), res)

			require.ErrorIs(t, err, gateway.ErrGatewayChanged)
			assert.Contains(t, err.Error(), "kcp made no further gateway write")
			assert.Equal(t, tt.wantLog, w.log.Entries())
			out := run.out.String()
			assert.Contains(t, out, "Stopping with no gateway write — "+tt.stopped+".")
			assert.Contains(t, out, "Inspect the gateway:\n   kubectl -n confluent get gateway gateway-initial -o yaml")
		})
	}
}

func TestHandleStepFailure_RollbackPatchFailedSaysInspect(t *testing.T) {
	for _, tt := range []struct {
		name      string
		unconfirm bool
		want      string
	}{
		{
			name: "abort_fence",
			want: "; additionally, removing the fence failed: failed to apply unfenced gateway CR: admission webhook denied the patch; the route may still block every topic, so inspect the gateway before re-running",
		},
		{
			name:      "removing an unconfirmed fence",
			unconfirm: true,
			want:      "; additionally, removing the fence failed: failed to apply unfenced gateway CR: admission webhook denied the patch; the gateway may still hold the fenced route on some pods, so inspect it before re-running",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld()
			gw := w.gateway()
			if tt.unconfirm {
				failingAccept(gw, 1)
			} else {
				t.Setenv(killpoint.FailEnvVar, EventVerifyFence)
			}
			failingPatch(w, gw, 2, errors.New("admission webhook denied the patch"))
			run := newRun(t, w, gw)

			err := run.execute(context.Background(), planFixture())

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestHandleStepFailure_RollbackForbiddenKeepsFence(t *testing.T) {
	tests := []struct {
		name     string
		failAt   string
		res      func(*world) *migplan.Result
		edit     func(gw *gatewaytest.Fake)
		wantLog  []string
		wantWarn string
	}{
		{
			name:    "this run's fence",
			failAt:  EventVerifyFence,
			res:     func(*world) *migplan.Result { return planFixture() },
			wantLog: []string{"list:target", "patch:fence"},
			wantWarn: "[WARN] Verifying fence failed — keeping the fence: reconcile did not allow a rollback for this run " +
				"(a back-out, or a topic already reversed or reversing at the start). Resolve the failure, then re-run",
		},
		{
			name:     "an earlier run's fence",
			failAt:   EventFence,
			res:      fencedAtStart,
			wantLog:  []string{"list:target"},
			wantWarn: "[WARN] Fencing route failed — keeping the fence: " + RollbackForbiddenReason,
		},
		{
			name:     "an unconfirmed fence",
			res:      func(*world) *migplan.Result { return planFixture() },
			edit:     func(gw *gatewaytest.Fake) { failingAccept(gw, 1) },
			wantLog:  []string{"list:target", "patch:fence"},
			wantWarn: "[WARN] " + gateway.FenceKeptWarning(RollbackForbiddenReason),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.failAt != "" {
				t.Setenv(killpoint.FailEnvVar, tt.failAt)
			}
			w := newWorld()
			res := tt.res(w)
			res.RollbackAllowed = false
			gw := w.gateway()
			if tt.edit != nil {
				tt.edit(gw)
			}
			run := newRun(t, w, gw)

			require.Error(t, run.execute(context.Background(), res))

			assert.Equal(t, tt.wantLog, w.log.Entries(), "no unfence check and no unfence")
			assert.Contains(t, run.out.String(), tt.wantWarn)
		})
	}
}

func TestHandleStepFailure_UnfenceRefusedKeepsFence(t *testing.T) {
	refusal := "; kcp kept the fence: " + ErrNotReadyToUnfence.Error() + ", the source cluster (src-id):\n" +
		reconcile.RsUnfenceCheckName + ": a is not settled writable"
	readFailure := "; kcp kept the fence: " + ErrNotReadyToUnfence.Error() +
		", the source cluster (src-id): reading the topics failed: listing mirror topics: connection refused"
	tests := []struct {
		name      string
		failAt    string
		res       func(*world) *migplan.Result
		unfence   func(context.Context, reconcile.Side, []string) (reconcile.Report, error)
		unconfirm bool
		wantLog   []string
		wantState string
		want      string
	}{
		{
			name: "abort_fence: the check refuses", failAt: EventVerifyFence, unfence: refuseA,
			wantLog: []string{"list:target", "patch:fence", "unfence:source:a,b"}, wantState: StateOffsetSyncPaused, want: refusal,
		},
		{
			name: "abort_fence: the check fails to read", failAt: EventVerifyFence, unfence: readError,
			wantLog: []string{"list:target", "patch:fence", "unfence:source:a,b"}, wantState: StateOffsetSyncPaused, want: readFailure,
		},
		{
			name: "an earlier run's fence", failAt: EventFence, res: fencedAtStart, unfence: refuseA,
			wantLog: []string{"list:target", "unfence:source:a,b"}, wantState: StateLagsOK, want: refusal,
		},
		{
			name: "an unconfirmed fence", unconfirm: true, unfence: readError,
			wantLog: []string{"list:target", "patch:fence", "unfence:source:a,b"}, wantState: StateLagsOK, want: readFailure,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.failAt != "" {
				t.Setenv(killpoint.FailEnvVar, tt.failAt)
			}
			w := newWorld()
			res := planFixture()
			if tt.res != nil {
				res = tt.res(w)
			}
			w.unfence = tt.unfence
			gw := w.gateway()
			if tt.unconfirm {
				failingAccept(gw, 1)
			}
			run := newRun(t, w, gw)

			err := run.execute(context.Background(), res)

			require.ErrorIs(t, err, ErrNotReadyToUnfence)
			assert.Contains(t, err.Error(), tt.want)
			assert.Equal(t, tt.wantLog, w.log.Entries(), "no unfence patch")
			assert.Equal(t, tt.wantState, run.state())
		})
	}
}

func TestHandleStepFailure_PastTheLineKeepsFence(t *testing.T) {
	tests := []struct {
		name          string
		env           string
		res           func(*world) *migplan.Result
		edit          func(w *world, cancel context.CancelFunc)
		wantSubmitted bool
		wantState     string
		wantErr       error
	}{
		{
			name: "submitted: a topic refused on every attempt",
			edit: func(w *world, _ context.CancelFunc) {
				w.target.Reverse = refusing("b", "mirror topic is not in a reversible state", -1)
			},
			wantSubmitted: true, wantState: StateFenceVerified,
		},
		{
			name: "submitted: the answer to reverse-and-start is lost",
			edit: func(w *world, _ context.CancelFunc) {
				w.target.Reverse = func(_ context.Context, topics []string, o clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error) {
					if o.ValidateOnly {
						return rstest.AcceptAll(topics), nil
					}
					return nil, errors.New("connection reset by peer")
				}
			},
			wantSubmitted: true, wantState: StateFenceVerified,
		},
		{
			name:          "submitted: the reverse_accepted kill point",
			env:           killpoint.AfterReverseAccepted,
			wantSubmitted: true, wantState: StateFenceVerified,
		},
		{
			name: "submitted: a settle read error",
			edit: func(w *world, _ context.CancelFunc) {
				w.settled = func(context.Context, reconcile.Side, []string) (reconcile.Report, []string, error) {
					return reconcile.Report{}, nil, errors.New("describing topics: 500")
				}
			},
			wantSubmitted: true, wantState: StateReversed,
		},
		{
			name: "submitted: a link copy gone while settling",
			edit: func(w *world, _ context.CancelFunc) {
				w.settled = func(_ context.Context, onto reconcile.Side, topics []string) (reconcile.Report, []string, error) {
					f := reversingOntoTarget(topics...)
					f.SourceLink = reconcile.LinkCopy{}
					report, unsettled := reconcile.CheckSettled(testInput(), onto, f, topics)
					return report, unsettled, nil
				}
			},
			wantSubmitted: true, wantState: StateReversed,
		},
		{
			name: "submitted: cancelled in the settle wait",
			edit: func(w *world, cancel context.CancelFunc) {
				w.settled = func(ctx context.Context, _ reconcile.Side, _ []string) (reconcile.Report, []string, error) {
					cancel()
					return reconcile.Report{}, nil, ctx.Err()
				}
			},
			wantSubmitted: true, wantState: StateReversed, wantErr: context.Canceled,
		},
		{
			name: "inherited from an earlier run: a settle read error",
			res:  resumeInFlight,
			edit: func(w *world, _ context.CancelFunc) {
				w.settled = func(context.Context, reconcile.Side, []string) (reconcile.Report, []string, error) {
					return reconcile.Report{}, nil, errors.New("describing topics: 500")
				}
			},
			wantState: StateReversed,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.env != "" {
				t.Setenv(killpoint.EnvVar, tt.env)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w := newWorld()
			res := planFixture()
			if tt.res != nil {
				res = tt.res(w)
			}
			if tt.edit != nil {
				tt.edit(w, cancel)
			}
			run := newRun(t, w, w.gateway())

			err := run.execute(ctx, res)

			require.Error(t, err)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
			}
			assert.Equal(t, tt.wantSubmitted, run.a.ReverseSubmitted())
			assert.Equal(t, tt.wantState, run.state())
			assert.Empty(t, w.log.Filter("unfence:", "patch:route"), "no unfence check and no unfence")
			assert.Contains(t, run.out.String(), "[WARN] "+PastLineRemediation("cp"))
		})
	}
}

func TestHandleStepFailure_CancelledBeforeTheLineKeepsFence(t *testing.T) {
	cancelOnList := func(w *world, cancel context.CancelFunc, _ *gatewaytest.Fake) {
		w.target.List = func(ctx context.Context, _ clusterlink.Config) ([]clusterlink.MirrorTopic, error) {
			cancel()
			return nil, ctx.Err()
		}
	}
	tests := []struct {
		name      string
		res       func(*world) *migplan.Result
		edit      func(w *world, cancel context.CancelFunc, gw *gatewaytest.Fake)
		wantErr   error
		wantLog   []string
		wantState string
		wantWarn  string
	}{
		{
			name: "this run's fence",
			edit: func(w *world, cancel context.CancelFunc, _ *gatewaytest.Fake) {
				w.target.Reverse = func(ctx context.Context, _ []string, _ clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error) {
					cancel()
					return nil, ctx.Err()
				}
			},
			wantErr:   context.Canceled,
			wantLog:   []string{"list:target", "patch:fence", "gather", "validate:target:a,b"},
			wantState: StateOffsetSyncPaused,
			wantWarn:  "[WARN] " + cancelledKeepsFence + "\n",
		},
		{
			name:      "an earlier run's fence",
			res:       fencedAtStart,
			edit:      cancelOnList,
			wantErr:   context.Canceled,
			wantLog:   []string{"list:target"},
			wantState: StateInitialized,
			wantWarn:  "[WARN] " + cancelledKeepsFence + "\n",
		},
		{
			name:      "no fence on the route",
			edit:      cancelOnList,
			wantErr:   context.Canceled,
			wantLog:   []string{"list:target"},
			wantState: StateInitialized,
		},
		{
			name: "a fence left unconfirmed by the cancel",
			edit: func(_ *world, cancel context.CancelFunc, gw *gatewaytest.Fake) {
				gw.WaitForGatewayAcceptedFn = func(context.Context, string, string, time.Duration, time.Duration) error {
					cancel()
					return context.Canceled
				}
			},
			wantErr:   migrun.ErrFenceUnconfirmed,
			wantLog:   []string{"list:target", "patch:fence"},
			wantState: StateLagsOK,
			wantWarn:  "[WARN] " + gateway.FenceKeptWarning(cancelledReason) + "\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w := newWorld()
			res := planFixture()
			if tt.res != nil {
				res = tt.res(w)
			}
			gw := w.gateway()
			tt.edit(w, cancel, gw)
			run := newRun(t, w, gw)

			err := run.execute(ctx, res)

			require.Error(t, err)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
			}
			assert.Equal(t, tt.wantLog, w.log.Entries(), "no unfence on a dead context")
			assert.Equal(t, tt.wantState, run.state())
			if tt.wantWarn != "" {
				assert.Contains(t, run.out.String(), tt.wantWarn)
			} else {
				assert.NotContains(t, run.out.String(), "[WARN]")
			}
		})
	}
}

func TestHandleStepFailure_SwitchUnconfirmedWarnsOnly(t *testing.T) {
	w := newWorld()
	gw := w.gateway()
	failingAccept(gw, 2)
	run := newRun(t, w, gw)

	err := run.execute(context.Background(), planFixture())

	require.ErrorIs(t, err, migrun.ErrSwitchUnconfirmed)
	assert.Equal(t, []string{"patch:fence", "patch:route"}, w.log.Filter("patch:"), "no rollback")
	assert.Contains(t, run.out.String(), gateway.SwitchUnconfirmedWarning("the route on cc", "the fenced route"))
	assert.Equal(t, StateSettled, run.state())
}

func TestHandleStepFailure_SwitchFailedKeepsFence(t *testing.T) {
	tests := []struct {
		name string
		edit func(w *world, gw *gatewaytest.Fake)
		want string
	}{
		{
			name: "the switch patch fails",
			edit: func(w *world, gw *gatewaytest.Fake) {
				failingPatch(w, gw, 2, errors.New("admission webhook denied the patch"))
			},
			want: "admission webhook denied the patch",
		},
		{
			name: "the unfence check refuses",
			edit: func(w *world, _ *gatewaytest.Fake) { w.unfence = refuseA },
			want: ErrNotReadyToUnfence.Error() + ", the target cluster (lkc-tgt):\n" + reconcile.RsUnfenceCheckName + ": a is not settled",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld()
			gw := w.gateway()
			tt.edit(w, gw)
			run := newRun(t, w, gw)

			err := run.execute(context.Background(), planFixture())

			require.Error(t, err)
			assert.NotErrorIs(t, err, migrun.ErrSwitchUnconfirmed)
			assert.Equal(t, []string{"patch:fence"}, w.log.Filter("patch:"), "no rollback")
			out := run.out.String()
			assert.Contains(t, out, "Switch failed — keeping the fence: ")
			assert.Contains(t, out, tt.want)
			assert.NotContains(t, out, "transition canceled")
			assert.Equal(t, StateSettled, run.state())
		})
	}
}

func TestExecute_CancelAfterEachState(t *testing.T) {
	for _, state := range everyStateBeforeTheLast {
		t.Run(state, func(t *testing.T) {
			t.Setenv(killpoint.EnvVar, state)
			w := newWorld()
			run := newRun(t, w, w.gateway())

			err := run.execute(context.Background(), planFixture())

			require.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, state, run.state())
			assert.Empty(t, w.log.Filter("unfence:source"), "no compensation")
			assert.NotContains(t, run.out.String(), "[WARN]")
		})
	}
}

func TestExecute_MissingDependenciesFailBeforeAnyStep(t *testing.T) {
	t.Run("none", func(t *testing.T) {
		o := NewRSOrchestrator(&migrun.MigrationConfig{}, NewRSActions(nil, Dependencies{}))

		err := o.Execute(context.Background(), planFixture(), testPolicy())

		require.EqualError(t, err, "the reversible static migration is missing dependencies: "+
			"Input.Route, Gather, ReadyToUnfence, Settled, MirrorsActive, SourceLink.Client, SourceLink.Config, TargetLink.Client, TargetLink.Config, GatewayService")
		assert.Equal(t, StateUninitialized, o.fsm.Current())
	})
	t.Run("a link config without its link name", func(t *testing.T) {
		w := newWorld()
		run := newRun(t, w, w.gateway())
		run.a.deps.SourceLink.Config.LinkName = ""

		err := run.execute(context.Background(), planFixture())

		require.EqualError(t, err, "the reversible static migration is missing dependencies: SourceLink.Config")
		assert.Empty(t, w.log.Entries())
	})
}

func TestExecute_RefusedPlanStaysUninitialized(t *testing.T) {
	w := newWorld()
	run := newRun(t, w, w.gateway())
	res := planFixture()
	res.Refused, res.Reasons = true, []string{"a: no mirror row"}

	err := run.execute(context.Background(), res)

	require.ErrorContains(t, err, "a: no mirror row")
	assert.Equal(t, StateUninitialized, run.state())
	assert.Empty(t, w.log.Entries())
}

func TestStoppedAt(t *testing.T) {
	for _, tt := range []struct {
		state                           string
		fencedAtStart, reverseSubmitted bool
		want                            string
	}{
		{StateLagsOK, false, false, "no fence applied"},
		{StateLagsOK, true, false, "an earlier run's fence applied"},
		{StateFenced, false, false, "fence applied, not verified"},
		{StateOffsetSyncPaused, false, false, "fence applied, not verified"},
		{StateFenceVerified, false, false, "fence applied, nothing reversed"},
		{StateFenceVerified, false, true, "fence applied, reversal submitted, not finished"},
		{StateReversed, false, true, "fence applied, reversal accepted, not settled"},
		{StateSettled, false, true, "fence applied, topics reversed, route not switched"},
		{StateSwitched, false, true, "route switched, mirrors back not confirmed"},
		{StateOffsetSyncRestored, false, true, "route switched, mirrors back not confirmed"},
		{StateMirrored, false, true, "route switched, mirrors back confirmed"},
		{"some_future_state", false, false, "run stopped at state some_future_state"},
	} {
		assert.Equal(t, tt.want, stoppedAt(tt.state, tt.fencedAtStart, tt.reverseSubmitted), "%+v", tt)
	}
}
