//go:build e2e

package reversiblestatic

import (
	"context"
	"strings"
	"testing"

	"github.com/confluentinc/kcp/integration-tests/e2ekit"
	"github.com/confluentinc/kcp/internal/services/migration/killpoint"
	"github.com/confluentinc/kcp/internal/services/migration/rs"
	"github.com/stretchr/testify/require"
)

// TestResume_After stops run 1 toward the destination after each stop point,
// checks the world it leaves, and re-runs: run 2 reverses only what run 1 did
// not and ends in the baseline's end state.
func TestResume_After(t *testing.T) {
	for _, c := range []struct {
		stop        string
		afterRun1   world
		run2Accepts int // reverse-and-start requests run 2 sends
	}{
		{rs.StateLagsOK, world{sourceSide, false, sourceSide}, 1},
		{rs.StateFenceVerified, world{sourceSide, true, sourceSide}, 1},
		{killpoint.AfterReverseAccepted, world{sourceSide, true, reversing}, 0},
		{rs.StateSettled, world{sourceSide, true, writableOnDest}, 0},
		{rs.StateSwitched, world{destSide, false, writableOnDest}, 0},
	} {
		t.Run(c.stop, func(t *testing.T) {
			e := newEnv(t)
			ctx := context.Background()
			e.reset(t, ctx)
			name := "resume-" + strings.ReplaceAll(c.stop, "_", "-")
			seeds := e.seedGroups(t, sourceSide, e.defaultSeeds(name, 0)...)
			mani, id := e.writeManifest(t, name, e.domains.Dest)

			out, err := e.Execute(t, "kcp-run-1-interrupted.log", mani, e2ekit.CancelAfter(c.stop), nil)
			e2ekit.RequireInterrupted(t, out, err)
			e.requireWorld(t, ctx, c.afterRun1)

			out, err = e.Execute(t, "kcp-run-2-resume.log", mani, nil, nil)
			switch {
			case c.stop != rs.StateSwitched:
				migration.RequireCompleted(t, out, err, id)
			case strings.Contains(out, "Only the wait for the mirrors back"):
				// Run 1 stopped before its mirrors back were ACTIVE: run 2 only waits for them.
				migration.RequireCompleted(t, out, err, id)
				require.NotContains(t, out, "Fencing route...", "a switched route is not fenced again")
			default:
				migration.RequireNothingToDo(t, out, err, id)
			}
			require.Equal(t, c.run2Accepts, strings.Count(out, "Reverse-and-start accepted for"), "reverse-and-start requests sent by run 2")
			e.requireEndState(t, ctx, seeds)
		})
	}
}
