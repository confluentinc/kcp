//go:build e2e

package reversiblestatic

import (
	"context"
	"fmt"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestReversible_Baseline is the control for every other test: an
// uninterrupted round trip. The dry run plans the reversal and changes
// nothing; a run toward the destination reverses every topic onto it and
// switches the route there; a re-run finds nothing to do and leaves the gateway
// CR untouched; and a run with writableOn set back to the source reverses every
// topic back and switches the route home. After each flip the seeded groups'
// offsets on the side entered equal those on the side left, and the route's
// staged auth for both domains survives.
func TestReversible_Baseline(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	topics := e.linkTopics()
	security := e.liveRoute(t, ctx)["security"]
	require.NotEmpty(t, security, "the route must carry the staged auth for both domains")
	seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("base", 0)...)
	toDest, id := e.writeManifest(t, "baseline", e.domains.Dest)
	e.snapshot(t, ctx, "before", "BEFORE (expect the route static on the source, every topic writable on the source)", seeds)

	specBefore := e.readSpec(t, ctx)
	out, err := e.dryRun(t, "kcp-run-1-dry-run.log", toDest)
	require.NoError(t, err, "the dry run must produce a plan")
	require.Contains(t, out, fmt.Sprintf("Reversible migration plan · route %q: %s → %s", e.route, e.domains.Source, e.domains.Dest))
	require.Contains(t, out, fmt.Sprintf("Reversal runs on the target copy of the link (%s)", e.domains.Dest))
	for _, tp := range topics {
		require.Regexpf(t, regexp.MustCompile(`(?m)^\s+\+\s+`+regexp.QuoteMeta(tp)+`\s+ready$`), out, "%s must read ready", tp)
	}
	require.Contains(t, out, fmt.Sprintf("Plan: %d to migrate, 0 unchanged  (plan ready)", len(topics)))
	require.Equal(t, specBefore, e.readSpec(t, ctx), "a dry run must not touch the gateway CR")
	e.requireStaticOn(t, ctx, e.domains.Source, "after the dry run")
	e.requireWritableOn(t, sourceSide, topics...)

	out, err = e.execute(t, "kcp-run-2-execute.log", toDest, nil, nil)
	e.snapshot(t, ctx, "after-forward", "AFTER the forward flip (expect the route static on the destination, every topic writable on the destination)", seeds)
	requireCompleted(t, out, err, id)
	e.requireStaticOn(t, ctx, e.domains.Dest, "after the forward flip")
	e.requireWritableOn(t, destSide, topics...)
	e.requireOffsetsCarried(t, destSide, sourceSide, seeds)
	e.requireSeedOffsets(t, sourceSide, seeds)
	require.Equal(t, security, e.liveRoute(t, ctx)["security"], "the forward flip must keep the route's staged auth")

	specBefore = e.readSpec(t, ctx)
	out, err = e.execute(t, "kcp-run-3-rerun.log", toDest, nil, nil)
	requireNothingToDo(t, out, err, id)
	require.Equal(t, specBefore, e.readSpec(t, ctx), "a nothing-to-do run must not touch the gateway CR")
	e.requireWritableOn(t, destSide, topics...)

	// New commits on the destination, so the flip back has offsets of its own to carry.
	moved := e.seedGroups(t, destSide, e.defaultSeeds("base", 20)...)
	e.requireSeedOffsets(t, destSide, moved)
	toSource, backID := e.writeManifest(t, "baseline-back", e.domains.Source)
	out, err = e.execute(t, "kcp-run-4-execute-back.log", toSource, nil, nil)
	e.snapshot(t, ctx, "after", "AFTER the flip back (expect the route static on the source, every topic writable on the source)", moved)
	requireCompleted(t, out, err, backID)
	e.requireStaticOn(t, ctx, e.domains.Source, "after the flip back")
	e.requireWritableOn(t, sourceSide, topics...)
	e.requireOffsetsCarried(t, sourceSide, destSide, moved)
	e.requireSeedOffsets(t, sourceSide, moved)
	require.Equal(t, security, e.liveRoute(t, ctx)["security"], "the flip back must keep the route's staged auth")
	t.Logf("\nRESULT: the route moved to the destination and back, every topic was reversed each way, the seeded offsets followed, and a re-run found nothing to do.")
}
