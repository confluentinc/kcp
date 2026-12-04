package rs

import (
	"context"
	"errors"
	"testing"

	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/rs/rstest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSameRun(t *testing.T) {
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
		edit func(fresh *reconcile.Reversal)
		want []string
	}{
		{name: "identical", edit: func(*reconcile.Reversal) {}},
		{name: "await-stopped to switch-only is allowed", edit: func(f *reconcile.Reversal) {
			f.AwaitStopped, f.SwitchOnly = nil, []string{"c", "d"}
		}},
		{name: "migratable to await-stopped", edit: func(f *reconcile.Reversal) {
			f.Reverse, f.AwaitStopped = []string{"a"}, []string{"b", "c"}
		}, want: []string{"b was migratable and is now await-stopped"}},
		{name: "switch-only to await-stopped", edit: func(f *reconcile.Reversal) {
			f.AwaitStopped, f.SwitchOnly = []string{"c", "d"}, nil
		}, want: []string{"d was switch-only and is now await-stopped"}},
		{name: "every problem, sides first then topics in order", edit: func(f *reconcile.Reversal) {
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
			fresh := base()
			tt.edit(&fresh)

			assert.Equal(t, tt.want, sameRun(base(), fresh))
		})
	}
}

func TestVerifyFence(t *testing.T) {
	validateAnswers := func(resp *clusterlink.ReverseMirrorTopicsResponse, err error) func(w *world) {
		return func(w *world) {
			w.target.Reverse = func(context.Context, []string, clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error) {
				return resp, err
			}
		}
	}
	tests := []struct {
		name       string
		res        func(*world) *migplan.Result
		edit       func(w *world)
		wantRefuse bool
		wantErr    string
		wantReport string
		wantLog    []string
	}{
		{
			name:    "the plan still holds",
			wantLog: []string{"gather", "validate:target:a,b"},
		},
		{
			name:    "nothing left to reverse sends no validate-only request",
			res:     allSwitchOnly,
			wantLog: []string{"gather"},
		},
		{
			name:    "a gather error is a plain error",
			edit:    func(w *world) { w.gatherErr = errors.New("source unreachable") },
			wantErr: "re-reading the migration after the fence: source unreachable",
			wantLog: []string{"gather"},
		},
		{
			name: "the fresh plan refuses",
			edit: func(w *world) {
				w.plan.Report.Preconditions = append(w.plan.Report.Preconditions,
					reconcile.PreconditionResult{Name: "link healthy on the target copy", Detail: "link_error is AUTHENTICATION_ERROR"})
				w.plan.Reversal = nil
			},
			wantRefuse: true,
			wantErr:    "link healthy on the target copy: link_error is AUTHENTICATION_ERROR",
			wantReport: "[FAIL] link healthy on the target copy — link_error is AUTHENTICATION_ERROR",
			wantLog:    []string{"gather"},
		},
		{
			name:       "the fence is gone",
			edit:       func(w *world) { w.plan.Reversal.Sides.Fenced = false },
			wantRefuse: true,
			wantErr:    "kcp's fence is still on the route: the route no longer carries kcp's fence",
			wantLog:    []string{"gather"},
		},
		{
			name:       "not the same run",
			edit:       func(w *world) { w.plan.Reversal.Reverse, w.plan.Reversal.AwaitStopped = []string{"a"}, []string{"b"} },
			wantRefuse: true,
			wantErr:    "the route and topics are as planned: b was migratable and is now await-stopped",
			wantLog:    []string{"gather"},
		},
		{
			name:       "the validate-only request refuses one topic and leaves another out",
			edit:       validateAnswers(rstest.Answer(nil, map[string]string{"a": "topic a has active producers"}), nil),
			wantRefuse: true,
			wantErr:    "reverse-and-start would be accepted: a: topic a has active producers; b: no answer from the cluster",
			wantLog:    []string{"gather", "validate:target:a,b"},
		},
		{
			name:    "a validate-only transport error is a plain error",
			edit:    validateAnswers(nil, errors.New("connection refused")),
			wantErr: "validating reverse-and-start on the target cluster (lkc-tgt): connection refused",
			wantLog: []string{"gather", "validate:target:a,b"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld()
			run := newRun(t, w, w.gateway())
			res := planFixture()
			if tt.res != nil {
				res = tt.res(w)
			}
			run.at(t, res)
			if tt.edit != nil {
				tt.edit(w)
			}

			err := run.a.VerifyFence(context.Background(), run.config)

			assert.Equal(t, tt.wantLog, w.log.Entries())
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
			if tt.wantRefuse {
				assert.ErrorIs(t, err, ErrVerifyRefused)
				assert.Contains(t, w.rendered.String(), tt.wantReport)
			} else {
				assert.NotErrorIs(t, err, ErrVerifyRefused)
				assert.Empty(t, w.rendered.String(), "a read error renders no report")
			}
		})
	}
}
