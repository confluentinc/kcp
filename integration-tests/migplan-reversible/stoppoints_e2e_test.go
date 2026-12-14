//go:build e2e

package migplan_reversible_e2e

import (
	"sort"
	"testing"

	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stopPoint is one world a reversible run leaves when it stops part way: the
// side it was moving clients to, the gateway route and the link state.
type stopPoint struct {
	name       string
	writableOn string
	gateway    string
	setup      func(t *testing.T)
	refuses    string
	output     string
	want       stopWant
}

type stopWant struct {
	reverseOn                                            reconcile.Side
	reverse, awaitStopped, switchOnly                    []string
	backOut, fencedAtStart, rollbackAllowed, nothingToDo bool
}

func assertTopics(t *testing.T, want, got []string, what string) {
	t.Helper()
	if len(want) == 0 {
		assert.Empty(t, got, what)
		return
	}
	assert.Equal(t, want, got, what)
}

// The plan at every point a run can stop, flipping toward cc or backing out to
// cp. Each entry must resume from where the run stopped and never redo a
// reversal it finished.
func TestReversibleStopPointsLive(t *testing.T) {
	const (
		unfenced = "gateway-bound-cp.yaml"
		fenced   = "gateway-bound-cp-fenced.yaml"
		onCC     = "gateway-bound-cc.yaml"
	)
	both := []string{"rev.a", "rev.b"}
	stopPoints := []stopPoint{
		{
			name: "forward/not started", writableOn: "cc", gateway: unfenced,
			want: stopWant{reverseOn: reconcile.SideTarget, reverse: both, rollbackAllowed: true},
		},
		{
			name: "forward/fenced, nothing reversed", writableOn: "cc", gateway: fenced,
			want: stopWant{reverseOn: reconcile.SideTarget, reverse: both, fencedAtStart: true, rollbackAllowed: true},
		},
		{
			// cp-server holds the rows in transitional states for about 7 s,
			// far longer than a reconcile takes.
			name: "forward/fenced, rev.a in flight", writableOn: "cc", gateway: fenced,
			setup: func(t *testing.T) { startReversal(t, false, "rev.a") },
			want: stopWant{reverseOn: reconcile.SideTarget, reverse: []string{"rev.b"}, awaitStopped: []string{"rev.a"},
				fencedAtStart: true},
		},
		{
			name: "forward/fenced, rev.a reversed", writableOn: "cc", gateway: fenced,
			setup: func(t *testing.T) { reverseAndSettle(t, false, "rev.a") },
			want: stopWant{reverseOn: reconcile.SideTarget, reverse: []string{"rev.b"}, switchOnly: []string{"rev.a"},
				fencedAtStart: true},
		},
		{
			name: "forward/fenced, both reversed", writableOn: "cc", gateway: fenced,
			setup: func(t *testing.T) { reverseAndSettle(t, false, both...) },
			want:  stopWant{switchOnly: both, fencedAtStart: true},
		},
		{
			name: "forward/finished, rerun", writableOn: "cc", gateway: onCC,
			setup: func(t *testing.T) { reverseAndSettle(t, false, both...) },
			want:  stopWant{nothingToDo: true},
		},
		{
			// Nothing to reverse, but the fence still has to come off.
			name: "back-out/fenced, nothing reversed", writableOn: "cp", gateway: fenced,
			want: stopWant{switchOnly: both, backOut: true, fencedAtStart: true},
		},
		{
			name: "back-out/rev.a in flight", writableOn: "cp", gateway: fenced,
			setup:   func(t *testing.T) { startReversal(t, false, "rev.a") },
			refuses: "rev.a is mid-reversal toward the target cluster",
		},
		{
			name: "back-out/rev.a reversed", writableOn: "cp", gateway: fenced,
			setup:  func(t *testing.T) { reverseAndSettle(t, false, "rev.a") },
			output: "Back-out: the route stays on cp",
			want: stopWant{reverseOn: reconcile.SideSource, reverse: []string{"rev.a"}, switchOnly: []string{"rev.b"},
				backOut: true, fencedAtStart: true},
		},
		{
			name: "back-out/both reversed", writableOn: "cp", gateway: fenced,
			setup: func(t *testing.T) { reverseAndSettle(t, false, both...) },
			want:  stopWant{reverseOn: reconcile.SideSource, reverse: both, backOut: true, fencedAtStart: true},
		},
		{
			// rev.a is back on cp, rev.b still on cc. The cleanups unwind in
			// reverse order.
			name: "back-out/stopped after rev.a went back", writableOn: "cp", gateway: fenced,
			setup: func(t *testing.T) {
				reverseAndSettle(t, false, both...)
				reverseAndSettle(t, true, "rev.a")
			},
			want: stopWant{reverseOn: reconcile.SideSource, reverse: []string{"rev.b"}, switchOnly: []string{"rev.a"},
				backOut: true, fencedAtStart: true},
		},
	}

	for _, sp := range stopPoints {
		t.Run(sp.name, func(t *testing.T) {
			for _, topic := range both {
				require.Equal(t, "ACTIVE", mirrorStatus(t, destREST, destClusterID, topic),
					"%s target row is not at the baseline: a previous entry leaked link state", topic)
			}
			if sp.setup != nil {
				sp.setup(t)
			}
			res, out := reconcileWith(t, loadManifest(t, writableOn(sp.writableOn)), "testdata/"+sp.gateway)

			if sp.refuses != "" {
				requireRefusedWith(t, res, sp.refuses)
				return
			}
			if sp.want.nothingToDo {
				require.False(t, res.Refused, "refused: %v", res.Reasons)
				assert.True(t, res.NothingToDo)
				require.NotNil(t, res.Reversal)
				assert.Empty(t, res.Reversal.Reverse)
				assert.Empty(t, res.Reversal.AwaitStopped)
				assert.Empty(t, res.Reversal.SwitchOnly)
				return
			}

			rev := requirePlan(t, res)
			assert.False(t, res.NothingToDo, "nothing to do")
			if len(sp.want.reverse) > 0 {
				assert.Equal(t, sp.want.reverseOn, rev.ReverseOn, "reverse on")
			}
			assertTopics(t, sp.want.reverse, rev.Reverse, "reverse")
			assertTopics(t, sp.want.awaitStopped, rev.AwaitStopped, "await stopped")
			assertTopics(t, sp.want.switchOnly, rev.SwitchOnly, "switch only")
			assertTopics(t, sp.want.awaitStopped, res.AwaitStopped, "artifacts await stopped")
			migrate := append(append(append([]string(nil), sp.want.reverse...), sp.want.awaitStopped...), sp.want.switchOnly...)
			sort.Strings(migrate)
			assertTopics(t, migrate, res.MigrateTopics, "artifacts migrate topics")
			assert.Equal(t, sp.want.backOut, rev.Sides.BackOut, "back-out")
			assert.Equal(t, sp.want.fencedAtStart, res.FencedAtStart, "fenced at start")
			assert.Equal(t, sp.want.rollbackAllowed, res.RollbackAllowed, "rollback allowed")
			if sp.output != "" {
				assert.Contains(t, out, sp.output)
			}
		})
	}
}
