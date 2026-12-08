package rs

import (
	"context"
	"fmt"
	"testing"

	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/gateway/gatewaytest"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migration/rs/rstest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every guard that finds the gateway CR moved since kcp last wrote it stops the run with no further gateway write,
// says where it stopped, and past the line says why it keeps the fence.
func TestGeneration_ChangedStopsWithNoWrite(t *testing.T) {
	tests := []struct {
		name          string
		res           func(*world) *migplan.Result
		batch         int
		edit          func(w *world, gw *gatewaytest.Fake)
		stopped       string
		wantPatches   []string
		wantReversed  [][]string
		wantSubmitted bool
		pastLine      bool
		wantState     string
	}{
		{
			name:        "the re-gather behind the fence",
			edit:        func(w *world, _ *gatewaytest.Fake) { w.plan.GatewayGeneration = 9 },
			stopped:     "fence applied, not verified",
			wantPatches: []string{"patch:fence"},
			wantState:   StateOffsetSyncPaused,
		},
		{
			name:        "before the first reverse-and-start",
			edit:        func(w *world, gw *gatewaytest.Fake) { generationReads(w, gw, 9) },
			stopped:     "fence applied, nothing reversed",
			wantPatches: []string{"patch:fence"},
			wantState:   StateOffsetsCopied,
		},
		{
			name:          "between batches",
			batch:         1,
			edit:          func(w *world, gw *gatewaytest.Fake) { generationReads(w, gw, 8, 9) },
			stopped:       "fence applied, reversal submitted, not finished",
			wantPatches:   []string{"patch:fence"},
			wantReversed:  [][]string{{"a"}},
			wantSubmitted: true, pastLine: true,
			wantState: StateOffsetsCopied,
		},
		{
			name: "before a reverse-and-start is sent again after a lost answer",
			edit: func(w *world, gw *gatewaytest.Fake) {
				generationReads(w, gw, 8, 9)
				w.target.Reverse = func(ctx context.Context, topics []string, o clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error) {
					if o.ValidateOnly {
						return rstest.AcceptAll(topics), nil
					}
					return nil, fmt.Errorf("answer lost, not resending: %w", o.BeforeResend(ctx))
				}
			},
			stopped:       "fence applied, reversal submitted, not finished",
			wantPatches:   []string{"patch:fence"},
			wantReversed:  [][]string{{"a", "b"}},
			wantSubmitted: true, pastLine: true,
			wantState: StateOffsetsCopied,
		},
		{
			name:          "before the switch",
			edit:          func(w *world, gw *gatewaytest.Fake) { generationReads(w, gw, 8, 9) },
			stopped:       "fence applied, topics reversed, route not switched",
			wantPatches:   []string{"patch:fence"},
			wantReversed:  [][]string{{"a", "b"}},
			wantSubmitted: true, pastLine: true,
			wantState: StateSettled,
		},
		{
			name:      "before the switch, with the reversal inherited from an earlier run",
			res:       resumeInFlight,
			edit:      func(w *world, gw *gatewaytest.Fake) { generationReads(w, gw, 9) },
			stopped:   "fence applied, topics reversed, route not switched",
			pastLine:  true,
			wantState: StateSettled,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld()
			res := planFixture()
			if tt.res != nil {
				res = tt.res(w)
			}
			gw := w.gateway()
			tt.edit(w, gw)
			run := newRun(t, w, gw)
			p := testPolicy()
			p.ReverseBatchSize = tt.batch

			err := run.orch.Execute(context.Background(), res, p)

			require.ErrorIs(t, err, gateway.ErrGatewayChanged)
			assert.Equal(t, tt.wantPatches, w.log.Filter("patch"), "no gateway write after the fence")
			assert.Empty(t, w.log.Filter("unfence:source"), "no unfence check")
			assert.Equal(t, tt.wantReversed, w.target.Reversed())
			assert.Equal(t, tt.wantSubmitted, run.a.ReverseSubmitted())
			assert.Equal(t, tt.wantState, run.state())
			out := run.out.String()
			assert.Contains(t, out, "Stopping with no gateway write — "+tt.stopped+".")
			assert.Contains(t, out, "Inspect the gateway:\n   kubectl -n confluent get gateway gateway-initial -o yaml")
			if tt.pastLine {
				assert.Contains(t, out, "[WARN] "+PastLineRemediation("cp"))
			} else {
				assert.NotContains(t, out, PastLineRemediation("cp"))
			}
		})
	}
}
