//go:build e2e

package reversiblestatic

import (
	"context"
	"testing"
	"time"

	"github.com/confluentinc/kcp/integration-tests/e2ekit"
	"github.com/confluentinc/kcp/internal/manifest"
	"github.com/confluentinc/kcp/internal/services/migration/rs"
	"github.com/stretchr/testify/require"
)

// requirePaused asserts kcp has offset sync off on both copies and every other
// link config as before: the stored * filter survives the pause.
func (e *env) requirePaused(t *testing.T, before linkSnapshot) {
	t.Helper()
	now := e.snapshotLink(t)
	for _, side := range []string{sourceSide, destSide} {
		require.Equalf(t, "false", now[side][manifest.LinkConfigOffsetSyncEnable], "kcp must have paused the %s copy's offset sync", side)
		want, got := map[string]string{}, map[string]string{}
		for k, v := range before[side] {
			if k != manifest.LinkConfigOffsetSyncEnable {
				want[k] = v
			}
		}
		for k, v := range now[side] {
			if k != manifest.LinkConfigOffsetSyncEnable {
				got[k] = v
			}
		}
		require.Equalf(t, want, got, "the pause must change nothing on the %s copy but offset sync", side)
	}
}

// commitWhilePaused, run while kcp is held after offset_sync_paused, commits
// new offsets for prefix's seed groups on side and waits two sync intervals:
// with sync paused the link cannot carry them, so only kcp's copy can.
func (e *env) commitWhilePaused(t *testing.T, before linkSnapshot, side, prefix string, base int64) []seed {
	t.Helper()
	e.requirePaused(t, before)
	seeds := e.seedGroups(t, side, e.defaultSeeds(prefix, base)...)
	time.Sleep(2 * offsetSyncInterval)
	return seeds
}

// TestSyncPaused_Baseline is TestReversible_Baseline with each flip's offsets
// checked exactly. Each flip is held after offset_sync_paused to commit new offsets on
// the side left, which only kcp can carry: they must land on the side entered
// exactly. Between the flips, offsets committed on the destination must reach
// the source, so the restore brought the * filter's sync back. Both copies'
// link configs end as they started.
func TestSyncPaused_Baseline(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	before := e.snapshotLink(t)
	e.seedGroups(t, sourceSide, e.defaultSeeds("kcp-base", 0)...)
	toDest, id := e.writeManifestWith(t, "kcp-baseline", e.domains.Dest, bothEnabled)

	var moved []seed
	out, err := e.ExecuteHeld(t, "kcp-run-1-forward.log", toDest, rs.StateOffsetSyncPaused, func() {
		moved = e.commitWhilePaused(t, before, sourceSide, "kcp-base", 10)
	})
	migration.RequireCompleted(t, out, err, id)
	e.requireWorld(t, ctx, world{destSide, false, destSide})
	e.requireSeedOffsets(t, destSide, moved)
	e.requireSeedOffsets(t, sourceSide, moved)
	e.requireLinkAsBefore(t, before, "after the forward flip")

	resumed := e.seedGroups(t, destSide, e.defaultSeeds("kcp-base", 20)...)
	e.requireOffsetsCarried(t, sourceSide, destSide, resumed)

	toSource, backID := e.writeManifestWith(t, "kcp-baseline-back", e.domains.Source, bothEnabled)
	var back []seed
	out, err = e.ExecuteHeld(t, "kcp-run-2-back.log", toSource, rs.StateOffsetSyncPaused, func() {
		back = e.commitWhilePaused(t, before, destSide, "kcp-base", 30)
	})
	migration.RequireCompleted(t, out, err, backID)
	e.requireWorld(t, ctx, world{sourceSide, false, sourceSide})
	e.requireSeedOffsets(t, sourceSide, back)
	e.requireLinkAsBefore(t, before, "after the flip back")
}

// TestSyncPaused_FailAt fails one step of a run toward the destination with
// offset sync paused. A rollback (before the line) also restores offset sync;
// a kept fence (past the line, or a failed switch) keeps it paused for the
// re-run; a failed restore leaves the route switched and says so. A plain
// re-run then finishes, with the offsets carried and the link as it started.
func TestSyncPaused_FailAt(t *testing.T) {
	for _, c := range []struct {
		name   string
		step   string
		after  world
		paused bool // offset sync is left paused for the re-run
		says   string
	}{
		{"verify-fence", rs.EventVerifyFence, world{sourceSide, false, sourceSide}, false, ""},
		{"copy-offsets", rs.EventCopyOffsets, world{sourceSide, false, sourceSide}, false, ""},
		{"await-settled", rs.EventAwaitSettled, world{sourceSide, true, reversing}, true, ""},
		{"switch", rs.EventSwitch, world{sourceSide, true, writableOnDest}, true, "Switch failed — keeping the fence"},
		{"restore-offset-sync", rs.EventRestoreOffsetSync, world{destSide, false, writableOnDest}, true, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			ctx := context.Background()
			e.reset(t, ctx)
			before := e.snapshotLink(t)
			seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("kcp-fail-"+c.name, 0)...)
			mani, id := e.writeManifestWith(t, "kcp-fail-at-"+c.name, e.domains.Dest, bothEnabled)

			out, err := e.Execute(t, "kcp-run-1-fails.log", mani, e2ekit.FailAt(c.step), nil)
			requireFailedAt(t, out, err, c.step)
			if c.says != "" {
				require.Contains(t, out, c.says)
			}
			if c.step == rs.EventRestoreOffsetSync {
				require.Contains(t, out, rs.OffsetSyncRestoreWarning(e.domains.Dest))
			}
			e.requireWorld(t, ctx, c.after)
			if c.paused {
				e.requirePaused(t, before)
			} else {
				e.requireLinkAsBefore(t, before, "after the rollback")
			}

			out, err = e.Execute(t, "kcp-run-2-rerun.log", mani, nil, nil)
			migration.RequireCompleted(t, out, err, id)
			e.requireEndState(t, ctx, seeds)
			e.requireLinkAsBefore(t, before, "after the re-run")
		})
	}
}

// TestSyncPaused_DeclaredDisabledStaysOff: the source copy starts with offset
// sync off and is declared disabled. kcp copies the offsets on the flip and
// never turns that copy's sync on; the destination copy is paused and restored.
func TestSyncPaused_DeclaredDisabledStaysOff(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	e.setOffsetSync(t, ctx, sourceSide, false)
	t.Cleanup(func() { e.setOffsetSync(t, context.Background(), sourceSide, true) })
	before := e.snapshotLink(t)
	seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("kcp-disabled", 0)...)
	mani, id := e.writeManifestWith(t, "kcp-disabled", e.domains.Dest, &offsetSyncBaseline{"disabled", "enabled"})

	out, err := e.Execute(t, "kcp-run-1-forward.log", mani, nil, nil)
	migration.RequireCompleted(t, out, err, id)
	require.NotContains(t, out, "set back to true on the source cluster")
	e.requireEndState(t, ctx, seeds)
	e.requireLinkAsBefore(t, before, "after the flip")
}
