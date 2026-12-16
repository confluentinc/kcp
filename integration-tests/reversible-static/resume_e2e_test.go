//go:build e2e

package reversiblestatic

import (
	"context"
	"strings"
	"testing"

	"github.com/confluentinc/kcp/integration-tests/e2ekit"
	"github.com/confluentinc/kcp/internal/services/migration/rs"
	"github.com/stretchr/testify/require"
)

// TestStopAndRerun leaves run 1 toward the destination in each live state a
// stopped run can leave, checks that state, and re-runs: run 2 sends only the
// reverse-and-start run 1 did not, and ends in the baseline's end state with the
// link as it started. Every run pauses offset sync (writeManifest declares
// pause). A failure before the line rolls back and restores sync; an abrupt
// exit keeps the fence, with sync still on if it came before pause_offset_sync;
// a failure past the line and a failed switch keep the fence and leave sync
// paused for the re-run; a failed restore leaves the route switched.
//
// One row per state: a failure and an abrupt exit that leave the same state
// differ only in what kcp prints, which the rs unit tests pin.
func TestStopAndRerun(t *testing.T) {
	for _, c := range []struct {
		name        string
		earlier     *e2ekit.Seam // an earlier run, interrupted
		run1        *e2ekit.Seam
		failsAt     string // the step run 1 fails at; "" when it exits abruptly
		after       world
		paused      bool // run 1 leaves offset sync paused
		says        func(e *env) string
		run2Accepts int // reverse-and-start requests run 2 sends
	}{
		{name: "fail-at-verify-fence", run1: e2ekit.FailAt(rs.EventVerifyFence), failsAt: rs.EventVerifyFence,
			after: world{sourceSide, false, sourceSide}, run2Accepts: 1},
		// Run 1 fails before its own fence lands, so the earlier run's fence is
		// removed directly, not along abort_fence.
		{name: "fail-at-fence-on-rerun", earlier: e2ekit.CancelAfter(rs.StateFenced), run1: e2ekit.FailAt(rs.EventFence), failsAt: rs.EventFence,
			after: world{sourceSide, false, sourceSide}, run2Accepts: 1},
		// The re-run starts fenced with sync still on, so it waits for lags behind
		// the fence and drains and pauses sync itself.
		{name: "stop-after-fenced", run1: e2ekit.CancelAfter(rs.StateFenced),
			after: world{sourceSide, true, sourceSide}, run2Accepts: 1},
		{name: "stop-after-fence-verified", run1: e2ekit.CancelAfter(rs.StateFenceVerified),
			after: world{sourceSide, true, sourceSide}, paused: true, run2Accepts: 1},
		{name: "fail-at-await-settled", run1: e2ekit.FailAt(rs.EventAwaitSettled), failsAt: rs.EventAwaitSettled,
			after: world{sourceSide, true, reversing}, paused: true,
			says: func(e *env) string { return rs.PastLineRemediation(e.domains.Source) }},
		{name: "fail-at-switch", run1: e2ekit.FailAt(rs.EventSwitch), failsAt: rs.EventSwitch,
			after: world{sourceSide, true, writableOnDest}, paused: true,
			says: func(*env) string { return "Switch failed — keeping the fence" }},
		{name: "fail-at-restore-offset-sync", run1: e2ekit.FailAt(rs.EventRestoreOffsetSync), failsAt: rs.EventRestoreOffsetSync,
			after: world{destSide, false, writableOnDest}, paused: true,
			says: func(e *env) string { return rs.OffsetSyncRestoreWarning(e.domains.Dest) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			ctx := context.Background()
			e.reset(t, ctx)
			before := e.snapshotLink(t)
			seeds := e.seedGroups(t, sourceSide, e.defaultSeeds(c.name, 0)...)
			mani, id := e.writeManifest(t, c.name, e.domains.Dest)

			if c.earlier != nil {
				out, err := e.Execute(t, "kcp-run-0-interrupted.log", mani, c.earlier, nil)
				e2ekit.RequireInterrupted(t, out, err)
				e.requireRoute(t, ctx, sourceSide, true)
			}
			out, err := e.Execute(t, "kcp-run-1-stopped.log", mani, c.run1, nil)
			if c.failsAt != "" {
				requireFailedAt(t, out, err, c.failsAt)
			} else {
				e2ekit.RequireInterrupted(t, out, err)
			}
			if c.says != nil {
				require.Contains(t, out, c.says(e))
			}
			e.requireWorld(t, ctx, c.after)
			if c.paused {
				e.requirePaused(t, before)
			} else {
				e.requireLinkAsBefore(t, before, "after run 1")
			}

			out, err = e.Execute(t, "kcp-run-2-rerun.log", mani, nil, nil)
			migration.RequireCompleted(t, out, err, id)
			if c.after.routeOn == destSide {
				require.NotContains(t, out, "Fencing route...", "a switched route is not fenced again")
			}
			require.Equal(t, c.run2Accepts, strings.Count(out, "Reverse-and-start accepted for"), "reverse-and-start requests sent by run 2")
			e.requireEndState(t, ctx, seeds)
			e.requireLinkAsBefore(t, before, "after the re-run")
		})
	}
}
