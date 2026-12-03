package rs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSameRun_Table(t *testing.T) {
	base := func() reconcile.Reversal {
		return reconcile.Reversal{
			Sides:        reconcile.Sides{Writable: reconcile.SideTarget, Bound: reconcile.SideSource},
			ReverseOn:    reconcile.SideTarget,
			Reverse:      []string{"a", "b"},
			AwaitStopped: []string{"c"},
			SwitchOnly:   []string{"d"},
		}
	}
	tests := []struct {
		name string
		edit func(orig, fresh *reconcile.Reversal)
		want []string
	}{
		{name: "identical", edit: func(_, _ *reconcile.Reversal) {}},
		{name: "await-stopped to switch-only is allowed", edit: func(_, f *reconcile.Reversal) {
			f.AwaitStopped, f.SwitchOnly = nil, []string{"c", "d"}
		}},
		{name: "migratable to await-stopped", edit: func(_, f *reconcile.Reversal) {
			f.Reverse, f.AwaitStopped = []string{"a"}, []string{"b", "c"}
		}, want: []string{"b was migratable and is now await-stopped"}},
		{name: "migratable to switch-only", edit: func(_, f *reconcile.Reversal) {
			f.Reverse, f.SwitchOnly = []string{"b"}, []string{"a", "d"}
		}, want: []string{"a was migratable and is now switch-only"}},
		{name: "switch-only to await-stopped", edit: func(_, f *reconcile.Reversal) {
			f.AwaitStopped, f.SwitchOnly = []string{"c", "d"}, nil
		}, want: []string{"d was switch-only and is now await-stopped"}},
		{name: "a topic added", edit: func(_, f *reconcile.Reversal) {
			f.Reverse = []string{"a", "b", "e"}
		}, want: []string{"e is new to the run"}},
		{name: "a topic removed", edit: func(_, f *reconcile.Reversal) {
			f.Reverse = []string{"a"}
		}, want: []string{"b is no longer in the run"}},
		{name: "writable changed", edit: func(_, f *reconcile.Reversal) {
			f.Sides.Writable = reconcile.SideSource
		}, want: []string{"writable side changed from target to source"}},
		{name: "bound changed", edit: func(_, f *reconcile.Reversal) {
			f.Sides.Bound = reconcile.SideTarget
		}, want: []string{"route bound side changed from source to target"}},
		{name: "every problem, sides first then topics in order", edit: func(_, f *reconcile.Reversal) {
			f.Sides.Writable, f.Sides.Bound = reconcile.SideSource, reconcile.SideTarget
			f.Reverse, f.AwaitStopped, f.SwitchOnly = []string{"e"}, []string{"a"}, []string{"c"}
		}, want: []string{
			"writable side changed from target to source",
			"route bound side changed from source to target",
			"a was migratable and is now await-stopped",
			"b is no longer in the run",
			"d is no longer in the run",
			"e is new to the run",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig, fresh := base(), base()
			tt.edit(&orig, &fresh)

			assert.Equal(t, tt.want, sameRun(orig, fresh))
		})
	}
}

// freshPlan is the plan the gather after the fence returns when nothing moved: planFixture's reversal, now
// fenced, at the generation the fence patch left (7, then 8).
func freshPlan() *reconcile.Plan {
	r := *planFixture().Reversal
	r.Sides.Fenced = true
	return &reconcile.Plan{
		Report: reconcile.Report{
			Preconditions: []reconcile.PreconditionResult{{Name: "route is static", OK: true}},
			Migratable:    []reconcile.TopicVerdict{{Topic: "a", Verdict: reconcile.Migratable}, {Topic: "b", Verdict: reconcile.Migratable}},
		},
		GatewayGeneration: 8,
		Mode:              reconcile.ModeReversibleStatic,
		Reversal:          &r,
	}
}

// fencedActions is a run initialized from planFixture and fenced on a gateway at generation 7, with the call
// log cleared.
func fencedActions(t *testing.T, w *world) (*RSActions, *migrun.MigrationConfig) {
	t.Helper()
	ctx := context.Background()
	a := newActions(w, w.recordingGateway(7))
	config := testConfig()
	require.NoError(t, a.Initialize(ctx, config, planFixture()))
	require.NoError(t, a.Fence(ctx, config))
	w.mu.Lock()
	w.calls = nil
	w.mu.Unlock()
	return a, config
}

func reverseResponse(t *testing.T, body string) *clusterlink.ReverseMirrorTopicsResponse {
	t.Helper()
	var resp clusterlink.ReverseMirrorTopicsResponse
	require.NoError(t, json.Unmarshal([]byte(body), &resp))
	return &resp
}

func TestVerifyFence_Table(t *testing.T) {
	tests := []struct {
		name       string
		setup      func(t *testing.T, w *world, a *RSActions)
		wantRefuse bool
		wantErr    []string
		wantOut    []string
		wantCalls  []string
		check      func(t *testing.T, err error)
	}{
		{
			name:      "gather error is plain",
			setup:     func(_ *testing.T, w *world, _ *RSActions) { w.gatherErr = errors.New("source unreachable") },
			wantErr:   []string{"re-reading the migration after the fence: source unreachable"},
			wantCalls: []string{"gather"},
		},
		{
			name:      "no plan is plain",
			setup:     func(_ *testing.T, w *world, _ *RSActions) { w.plan = nil },
			wantErr:   []string{"re-reading the migration after the fence: the gatherer returned no plan"},
			wantCalls: []string{"gather"},
		},
		{
			name:      "generation moved stops",
			setup:     func(_ *testing.T, w *world, _ *RSActions) { w.plan.GatewayGeneration = 9 },
			wantCalls: []string{"gather"},
			check: func(t *testing.T, err error) {
				assert.ErrorIs(t, err, gateway.ErrGatewayChanged)
			},
		},
		{
			name: "fresh plan refused",
			setup: func(_ *testing.T, w *world, _ *RSActions) {
				w.plan.Report.Preconditions = append(w.plan.Report.Preconditions,
					reconcile.PreconditionResult{Name: "link healthy on the target copy", Detail: "link_error is AUTHENTICATION_ERROR"})
				w.plan.Reversal = nil
			},
			wantRefuse: true,
			wantErr:    []string{"link healthy on the target copy: link_error is AUTHENTICATION_ERROR"},
			wantOut: []string{
				`Reversible migration plan · route "migration-route" → cc`,
				"[FAIL] link healthy on the target copy — link_error is AUTHENTICATION_ERROR",
			},
			wantCalls: []string{"gather"},
		},
		{
			name:       "fresh plan not refused but without its reversal",
			setup:      func(_ *testing.T, w *world, _ *RSActions) { w.plan.Reversal = nil },
			wantRefuse: true,
			wantErr:    []string{"kcp's fence is still on the route: the route no longer carries kcp's fence"},
			wantOut:    []string{"[FAIL] kcp's fence is still on the route — the route no longer carries kcp's fence"},
			wantCalls:  []string{"gather"},
		},
		{
			name:       "fence gone",
			setup:      func(_ *testing.T, w *world, _ *RSActions) { w.plan.Reversal.Sides.Fenced = false },
			wantRefuse: true,
			wantErr:    []string{"kcp's fence is still on the route: the route no longer carries kcp's fence"},
			wantOut: []string{
				`Reversible migration plan · route "migration-route": cp → cc`,
				"[FAIL] kcp's fence is still on the route — the route no longer carries kcp's fence",
			},
			wantCalls: []string{"gather"},
		},
		{
			name: "not the same run",
			setup: func(_ *testing.T, w *world, _ *RSActions) {
				w.plan.Reversal.Reverse = []string{"a"}
				w.plan.Reversal.AwaitStopped = []string{"b"}
			},
			wantRefuse: true,
			wantErr:    []string{"the route and topics are as planned: b was migratable and is now await-stopped"},
			wantOut:    []string{"[FAIL] the route and topics are as planned — b was migratable and is now await-stopped"},
			wantCalls:  []string{"gather"},
		},
		{
			name: "validate-only refuses a topic",
			setup: func(t *testing.T, w *world, _ *RSActions) {
				w.target.reverse = func(context.Context, []string, clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error) {
					return reverseResponse(t, `{"data":[{"mirror_topic_name":"a"},{"mirror_topic_name":"b","error_code":40002,"error_message":"topic b has active producers"}]}`), nil
				}
			},
			wantRefuse: true,
			wantErr:    []string{"reverse-and-start would be accepted: b: topic b has active producers"},
			wantOut:    []string{"[FAIL] reverse-and-start would be accepted — b: topic b has active producers"},
			wantCalls:  []string{"gather", "validate:target:a,b"},
		},
		{
			name: "nil validate response",
			setup: func(_ *testing.T, w *world, _ *RSActions) {
				w.target.reverse = func(context.Context, []string, clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error) {
					return nil, nil
				}
			},
			wantErr:   []string{"validating reverse-and-start on the target cluster (lkc-tgt): no response"},
			wantCalls: []string{"gather", "validate:target:a,b"},
		},
		{
			name: "validate response omits a topic",
			setup: func(t *testing.T, w *world, _ *RSActions) {
				w.target.reverse = func(context.Context, []string, clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error) {
					return reverseResponse(t, `{"data":[{"mirror_topic_name":"b","error_code":null,"error_message":null}]}`), nil
				}
			},
			wantRefuse: true,
			wantErr:    []string{"reverse-and-start would be accepted: a: no answer from the cluster"},
			wantOut:    []string{"[FAIL] reverse-and-start would be accepted — a: no answer from the cluster"},
			wantCalls:  []string{"gather", "validate:target:a,b"},
		},
		{
			name: "validate response omits one topic and refuses another",
			setup: func(t *testing.T, w *world, _ *RSActions) {
				w.target.reverse = func(context.Context, []string, clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error) {
					return reverseResponse(t, `{"data":[{"mirror_topic_name":"a","error_code":40002,"error_message":"topic a has active producers"}]}`), nil
				}
			},
			wantRefuse: true,
			wantErr:    []string{"reverse-and-start would be accepted: a: topic a has active producers; b: no answer from the cluster"},
			wantCalls:  []string{"gather", "validate:target:a,b"},
		},
		{
			name: "validate-only transport error is plain",
			setup: func(_ *testing.T, w *world, _ *RSActions) {
				w.target.reverse = func(context.Context, []string, clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error) {
					return nil, errors.New("connection refused")
				}
			},
			wantErr:   []string{"validating reverse-and-start on the target cluster (lkc-tgt): connection refused"},
			wantCalls: []string{"gather", "validate:target:a,b"},
		},
		{
			name: "nothing to reverse sends no validate request",
			setup: func(_ *testing.T, w *world, a *RSActions) {
				w.plan.Reversal.Reverse, w.plan.Reversal.SwitchOnly = nil, []string{"a", "b"}
				a.reversal.Reverse, a.reversal.SwitchOnly = nil, []string{"a", "b"}
			},
			wantCalls: []string{"gather"},
		},
		{
			name:      "happy path",
			wantCalls: []string{"gather", "validate:target:a,b"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			w := newWorld()
			w.plan = freshPlan()
			a, config := fencedActions(t, w)
			if tt.setup != nil {
				tt.setup(t, w, a)
			}
			r, stdout := capturingReporter(t)
			a.reporter = r
			var out bytes.Buffer
			a.deps.Out = &out

			err := a.VerifyFence(ctx, config)

			assert.Equal(t, tt.wantCalls, w.callLog())
			if tt.wantErr == nil && tt.check == nil {
				require.NoError(t, err)
				assert.Equal(t, "   [OK] Fence verified: the plan still holds\n", stdout.String())
				assert.Empty(t, out.String())
				return
			}
			require.Error(t, err)
			assert.NotContains(t, stdout.String(), "Fence verified")
			if tt.wantRefuse {
				assert.ErrorIs(t, err, ErrVerifyRefused)
			} else {
				assert.NotErrorIs(t, err, ErrVerifyRefused)
				assert.Empty(t, out.String(), "a stop or a read error renders no report")
			}
			for _, want := range tt.wantErr {
				assert.Contains(t, err.Error(), want)
			}
			for _, want := range tt.wantOut {
				assert.Contains(t, out.String(), want)
			}
			if tt.check != nil {
				tt.check(t, err)
			}
		})
	}
}

func TestVerifyFence_AwaitStoppedFinishingIsTheSameRun(t *testing.T) {
	ctx := context.Background()
	w := newWorld()
	w.plan = freshPlan()
	w.plan.Reversal.Reverse = []string{"a"}
	w.plan.Reversal.SwitchOnly = []string{"b"}
	a, config := fencedActions(t, w)
	a.reversal.Reverse = []string{"a"}
	a.reversal.AwaitStopped = []string{"b"}
	config.MigrateTopics = []string{"a", "b"}

	require.NoError(t, a.VerifyFence(ctx, config))

	assert.Equal(t, []string{"gather", "validate:target:a"}, w.callLog())
	assert.Equal(t, []string{"a", "b"}, config.MigrateTopics, "MigrateTopics stays the original plan's")
}

func TestVerifyFence_ValidatesOnTheReverseOnCopy(t *testing.T) {
	ctx := context.Background()
	w := newWorld()
	w.plan = freshPlan()
	w.plan.Reversal.ReverseOn = reconcile.SideSource
	w.plan.Reversal.Sides.Writable = reconcile.SideSource
	a, config := fencedActions(t, w)
	a.reversal.ReverseOn = reconcile.SideSource
	a.reversal.Sides.Writable = reconcile.SideSource

	require.NoError(t, a.VerifyFence(ctx, config))

	require.Empty(t, w.target.reverseCalls)
	require.Len(t, w.source.reverseCalls, 1)
	call := w.source.reverseCalls[0]
	assert.True(t, call.opts.ValidateOnly)
	assert.Nil(t, call.opts.BeforeResend)
	assert.Equal(t, []string{"a", "b"}, call.topics)
	assert.Equal(t, "http://source", call.cfg.RestEndpoint)
}
