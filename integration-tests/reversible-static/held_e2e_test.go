//go:build e2e

package reversiblestatic

import (
	"context"
	"testing"
	"time"

	"github.com/confluentinc/kcp/integration-tests/e2ekit"
	"github.com/confluentinc/kcp/internal/services/migration/rs"
	"github.com/stretchr/testify/require"
)

// TestHeld_GroupJoinsEnteredSideRefusesVerify: while the run is held after its
// fence, a consumer joins an in-scope group directly on the destination, the
// side being entered. verify_fence refuses and the run rolls back; once the
// consumer has left, a re-run completes.
func TestHeld_GroupJoinsEnteredSideRefusesVerify(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("held-group", 0)...)
	group := seeds[1].group
	mani, id := e.writeManifest(t, "held-group", e.domains.Dest)

	var c *e2ekit.Client
	out, err := e.ExecuteHeld(t, "kcp-run-1-held-then-group-joins.log", mani, rs.StateFenced, func() {
		props := e2ekit.DestClientProps(t, e.saslUser, e.saslPassword, destTruststore, destTruststorePasswordFile)
		c = e2ekit.StartConsumer(t, e.WorkDir(t), e.destBootstrap, props, "classic", group, e.topic(3), "dest", false)
		e.kafka(destSide).WaitGroupState(t, group, "Stable", 1, 2*time.Minute)
	})
	requireFailedAt(t, out, err, rs.EventVerifyFence)
	require.Contains(t, out, group, "the refusal must name the group live on the destination")
	e.requireWorld(t, ctx, world{sourceSide, false, sourceSide})

	c.Stop(t)
	e.kafka(destSide).WaitGroupState(t, group, "Empty", 0, 2*time.Minute)
	out, err = e.Execute(t, "kcp-run-2-rerun.log", mani, nil, nil)
	migration.RequireCompleted(t, out, err, id)
	e.requireEndState(t, ctx, seeds)
}

// TestHeld_CRChangedBeforeReverseStopsWithNoWrite: while the run is held after
// fence_verified, spec.configId changes on the gateway CR. The run stops before
// any reverse-and-start with no gateway write: the CR's generation is still the
// change's and the fence stays.
func TestHeld_CRChangedBeforeReverseStopsWithNoWrite(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("held-cr", 0)...)
	mani, _ := e.writeManifest(t, "held-cr", e.domains.Dest)

	var bumped int64
	out, err := e.ExecuteHeld(t, "kcp-run-1-held-then-cr-changed.log", mani, rs.StateFenceVerified, func() {
		bumped = e.BumpGeneration(t, ctx)
	})
	requireFailedAt(t, out, err, rs.EventReverse)
	gen, _ := e.Generations(t, ctx)
	require.Equal(t, bumped, gen, "kcp must write nothing to the gateway CR after the change")
	e.requireWorld(t, ctx, world{sourceSide, true, sourceSide})
	e.requireSeedOffsets(t, sourceSide, seeds)
}
