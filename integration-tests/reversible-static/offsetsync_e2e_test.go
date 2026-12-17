//go:build e2e

package reversiblestatic

import (
	"context"
	"testing"
	"time"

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

// commitNow commits seeds on side without waiting for the link to sync them.
func (e *env) commitNow(t *testing.T, side string, seeds []seed) []seed {
	t.Helper()
	gc := e.kafka(side).GroupClient(t)
	for _, s := range seeds {
		require.NoErrorf(t, gc.CommitGroupOffsets(t.Context(), s.group, s.offsets), "commit group %s on the %s", s.group, side)
	}
	return seeds
}

// TestSyncPaused_DrainCarriesCommitsMadeAfterTheFence: offsets committed on
// the source while kcp holds the fence, before pause_offset_sync, reach the
// destination because the drain leaves the link's offset sync on for two sync
// intervals before kcp pauses it.
func TestSyncPaused_DrainCarriesCommitsMadeAfterTheFence(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	before := e.snapshotLink(t)
	e.seedGroups(t, sourceSide, e.defaultSeeds("drain-base", 0)...)
	mani, id := e.writeManifestWith(t, "drain", e.domains.Dest,
		&offsetSyncDecl{pause: true, source: "enabled", target: "enabled", drain: 2*offsetSyncInterval + 2*time.Second})

	var moved []seed
	out, err := e.ExecuteHeld(t, "kcp-run-1-forward.log", mani, rs.StateFenced, func() {
		moved = e.commitNow(t, sourceSide, e.defaultSeeds("drain-base", 10))
	})
	migration.RequireCompleted(t, out, err, id)
	require.Contains(t, out, "Draining consumer offset sync for")
	e.requireWorld(t, ctx, world{destSide, false, destSide})
	e.requireSeedOffsets(t, destSide, moved)
	e.requireLinkAsBefore(t, before, "after the flip")
}

// TestSyncPaused_DeclaredDisabledStaysOff: the source copy starts with offset
// sync off and is declared disabled. The destination copy carries the offsets
// into the destination; kcp never turns the source copy's sync on, and pauses
// and restores the destination copy.
func TestSyncPaused_DeclaredDisabledStaysOff(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	e.setOffsetSync(t, ctx, sourceSide, false)
	t.Cleanup(func() { e.setOffsetSync(t, context.Background(), sourceSide, true) })
	before := e.snapshotLink(t)
	seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("sync-disabled", 0)...)
	mani, id := e.writeManifestWith(t, "sync-disabled", e.domains.Dest, &offsetSyncDecl{pause: true, source: "disabled", target: "enabled"})

	out, err := e.Execute(t, "kcp-run-1-forward.log", mani, nil, nil)
	migration.RequireCompleted(t, out, err, id)
	require.NotContains(t, out, "set back to true on the source cluster")
	e.requireEndState(t, ctx, seeds)
	e.requireLinkAsBefore(t, before, "after the flip")
}

// TestSyncPaused_RoundTripLinkEndsAsItStarted: a flip to the destination and
// back with pause declared. Each flip is held after offset_sync_paused to check
// that the pause changed nothing but offset sync; the link carries each flip's
// offsets to the side entered, and both copies' link configs end as they
// started.
func TestSyncPaused_RoundTripLinkEndsAsItStarted(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	before := e.snapshotLink(t)

	seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("paused-rt", 0)...)
	toDest, id := e.writeManifestWith(t, "paused-rt", e.domains.Dest, pausedBothEnabled)
	out, err := e.ExecuteHeld(t, "kcp-run-1-forward.log", toDest, rs.StateOffsetSyncPaused, func() { e.requirePaused(t, before) })
	migration.RequireCompleted(t, out, err, id)
	e.requireEndState(t, ctx, seeds)
	e.requireLinkAsBefore(t, before, "after the forward flip")

	back := e.seedGroups(t, destSide, e.defaultSeeds("paused-rt", 20)...)
	toSource, backID := e.writeManifestWith(t, "paused-rt-back", e.domains.Source, pausedBothEnabled)
	out, err = e.ExecuteHeld(t, "kcp-run-2-back.log", toSource, rs.StateOffsetSyncPaused, func() { e.requirePaused(t, before) })
	migration.RequireCompleted(t, out, err, backID)
	e.requireWorld(t, ctx, world{sourceSide, false, sourceSide})
	e.requireOffsetsCarried(t, sourceSide, destSide, back)
	e.requireLinkAsBefore(t, before, "after the flip back")
}
