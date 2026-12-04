//go:build e2e

package reversiblestatic

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestReversible_Baseline is the control for every other test: a flip to the
// destination, a re-run with nothing to do, and a flip back by changing
// writableOn. Each flip carries the groups' offsets to the side entered and
// keeps the route's staged auth for both domains.
func TestReversible_Baseline(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	security := e.liveRoute(t, ctx)["security"]
	require.NotEmpty(t, security, "the route must carry the staged auth for both domains")
	seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("base", 0)...)
	toDest, id := e.writeManifest(t, "baseline", e.domains.Dest)

	out, err := e.Execute(t, "kcp-run-1-forward.log", toDest, nil, nil)
	migration.RequireCompleted(t, out, err, id)
	e.requireEndState(t, ctx, seeds)
	e.requireSeedOffsets(t, sourceSide, seeds)
	require.Equal(t, security, e.liveRoute(t, ctx)["security"], "the forward flip must keep the route's staged auth")

	gen, _ := e.Generations(t, ctx)
	out, err = e.Execute(t, "kcp-run-2-rerun.log", toDest, nil, nil)
	migration.RequireNothingToDo(t, out, err, id)
	after, _ := e.Generations(t, ctx)
	require.Equal(t, gen, after, "a nothing-to-do run must not write the gateway CR")

	// New commits on the destination, so the flip back has offsets of its own to carry.
	moved := e.seedGroups(t, destSide, e.defaultSeeds("base", 20)...)
	toSource, backID := e.writeManifest(t, "baseline-back", e.domains.Source)
	out, err = e.Execute(t, "kcp-run-3-back.log", toSource, nil, nil)
	migration.RequireCompleted(t, out, err, backID)
	e.requireWorld(t, ctx, world{sourceSide, false, sourceSide})
	e.requireOffsetsCarried(t, sourceSide, destSide, moved)
	e.requireSeedOffsets(t, sourceSide, moved)
	require.Equal(t, security, e.liveRoute(t, ctx)["security"], "the flip back must keep the route's staged auth")
}
