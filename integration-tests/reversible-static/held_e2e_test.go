//go:build e2e

package reversiblestatic

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/services/migration/rs"
	"github.com/stretchr/testify/require"
)

// Each test holds a run toward the destination after a state with the
// test-only hold seam (KCP_TEST_HOLD_AFTER), changes the live world while kcp
// waits, and releases it.

// TestHeld_GroupJoinsEnteredSideRefusesVerify: while the run is held after its
// fence, a consumer joins an in-scope group directly on the destination, the
// side being entered. verify_fence's fresh plan refuses the split brain and the
// run rolls back: the fence comes off and nothing is reversed. Once the
// consumer has left, a re-run completes.
func TestHeld_GroupJoinsEnteredSideRefusesVerify(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	topics := e.linkTopics()
	seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("held-group", 0)...)
	group := seeds[1].group
	mani, id := e.writeManifest(t, "held-group", e.domains.Dest)
	e.snapshot(t, ctx, "before", "BEFORE (expect the route static on the source, every topic writable on the source)", seeds)

	dir := e.workDir(t)
	var c *consoleConsumer
	out, err := e.executeHeld(t, "kcp-run-1-held-then-group-joins.log", mani, rs.StateFenced, func() {
		e.requireFenced(t, ctx, e.domains.Source, "held after the fence")
		c = e.startConsoleConsumer(t, dir, "dest", e.destBootstrap, e.destClientConfig(t, dir), group, e.topic(3))
		e.waitGroupState(t, destSide, group, "Stable", 2*time.Minute)
	}, nil)
	requireFailedAt(t, out, err, rs.EventVerifyFence)
	require.Contains(t, out, fmt.Sprintf("consumer group(s) %s (Stable) have members on %s, the side being entered", group, e.clusterLabel(destSide)),
		"the refusal must name the group live on the destination")
	require.Contains(t, out, "Reversible migration check failed after the fence — the fence was removed")
	require.Contains(t, out, unfencedLine)
	require.NotRegexp(t, `reverse-and-start accepted for \d+ topics`, out, "a refused verify_fence must not reverse anything")
	e.snapshot(t, ctx, "after-rollback", "AFTER the rollback (expect the route static on the source and unfenced, every topic writable on the source)", seeds)
	e.requireStaticOn(t, ctx, e.domains.Source, "the refused verify_fence must remove the fence")
	e.requireWritableOn(t, sourceSide, topics...)

	c.stop(t)
	e.waitGroupState(t, destSide, group, "Empty", 2*time.Minute)
	out, err = e.execute(t, "kcp-run-2-rerun.log", mani, nil, nil)
	requireCompleted(t, out, err, id)
	e.snapshot(t, ctx, "after", "AFTER the re-run (expect the route static on the destination, every topic writable on the destination)", seeds)
	e.requireEndState(t, ctx, seeds, "after the re-run")
	t.Logf("\nRESULT: a group joining the destination while the run was held after its fence made verify_fence refuse and roll back; once it left, a re-run finished the migration.")
}

// TestHeld_CRChangedBeforeReverseStopsWithNoWrite: while the run is held after
// fence_verified, spec.configId changes on the gateway CR. The check before the
// reverse-and-start sees a CR kcp did not write and stops with no gateway write:
// the fence stays, nothing is reversed, and the CR's generation is still the
// change's.
func TestHeld_CRChangedBeforeReverseStopsWithNoWrite(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	topics := e.linkTopics()
	seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("held-cr", 0)...)
	mani, _ := e.writeManifest(t, "held-cr", e.domains.Dest)
	e.snapshot(t, ctx, "before", "BEFORE (expect the route static on the source, every topic writable on the source)", seeds)

	var bumped int64
	out, err := e.executeHeld(t, "kcp-run-1-held-then-cr-changed.log", mani, rs.StateFenceVerified, func() {
		e.requireFenced(t, ctx, e.domains.Source, "held after fence_verified")
		bumped = e.bumpGatewayGeneration(t, ctx)
	}, nil)
	require.Error(t, err, "the run must exit non-zero: the CR changed under it")
	require.Contains(t, out, "changed since kcp last knew it", "the run must name the CR change")
	require.Contains(t, out, "Stopping with no gateway write — fence applied, nothing reversed")
	require.Contains(t, out, fmt.Sprintf(failedDuringLine, stepDescriptions[rs.EventReverse]))
	require.NotContains(t, out, unfencedLine, "the run must not roll the fence back with a write")
	require.NotContains(t, out, "the fence was removed", "the run must not roll the fence back with a write")
	require.NotRegexp(t, `reverse-and-start accepted for \d+ topics`, out, "the run must stop before any reverse-and-start")

	e.snapshot(t, ctx, "after-stop", "AFTER the stop (expect fenced on the source, every topic writable on the source)", seeds)
	require.Equal(t, bumped, e.crGeneration(t, ctx), "kcp must write nothing to the gateway CR after the change: metadata.generation is still the change's")
	e.requireFenced(t, ctx, e.domains.Source, "a stop on a changed CR keeps kcp's fence")
	e.requireWritableOn(t, sourceSide, topics...)
	e.requireSeedOffsets(t, sourceSide, seeds)
	t.Logf("\nRESULT: the CR changed while the run was held after fence_verified; kcp stopped with no gateway write (generation %d), the fence up and nothing reversed.", bumped)
}
