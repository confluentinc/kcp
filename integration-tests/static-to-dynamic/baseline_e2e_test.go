//go:build e2e

package statictodynamic

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestConversion_Baseline is the control for every other test: an
// uninterrupted conversion of the static-on-source route. The dry run reports a
// feasible plan, with the staged auth Secrets confirmed to exist (the runner may
// read Secrets, so the check runs rather than being skipped), and writes
// nothing; execute converts the route to kcp's starting dynamic route, keeping
// every key it doesn't own; a dynamicMigration dry run on the converted route
// passes every check; and a re-run finds nothing to do and leaves the gateway CR
// untouched.
func TestConversion_Baseline(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	before := e.liveRoute(t, ctx)
	mani, id := e.writeManifest(t, "baseline", "")

	specBefore := e.readSpec(t, ctx)
	out, err := e.dryRun(t, "kcp-run-1-dry-run.log", mani)
	require.NoError(t, err, "the dry run must produce a plan")
	require.Contains(t, out, fmt.Sprintf(planHeader, e.route, e.domains.Dest))
	require.Contains(t, out, feasibleFooter)
	require.Contains(t, out, fmt.Sprintf(dryRunDone, id))
	require.NotContains(t, out, "[FAIL]", "a feasible plan fails no check")
	require.Contains(t, out, stagedSecretsCheck, "the plan must report the staged auth Secret check")
	require.NotContains(t, out, secretCheckSkipped, "the runner can read Secrets, so the check must run, not be skipped")
	require.Equal(t, specBefore, e.readSpec(t, ctx), "a dry run must not touch the gateway CR")

	rollsBefore := e.deploymentGeneration(t, ctx)
	out, err = e.execute(t, "kcp-run-2-execute.log", mani)
	requireCompleted(t, out, err, id)
	e.requireCanonicalDynamic(t, ctx, before)
	// The conversion rolls the gateway pods whether hot reload is on or
	// off (the route starts binding the destination, so CFK mounts its
	// swap-auth secret), and kcp confirmed it through that roll.
	require.Greaterf(t, e.deploymentGeneration(t, ctx), rollsBefore,
		"the conversion must roll the gateway pods (%s mode)", e.mode)

	// The converted route is the start of a topic-based migration: reconciled
	// as dynamicMigration over a mirrored topic, it passes every check.
	topic := e.topic(1)
	e.addMirror(t, ctx, topic)
	t.Cleanup(func() { e.deleteDestTopics(t) })
	tbm, _ := e.writeDynamicManifest(t, "baseline-tbm", topic)
	out, err = e.dryRun(t, "kcp-run-3-tbm-dry-run.log", tbm)
	require.NoError(t, err, "a dynamicMigration dry run on the converted route must produce a plan")
	require.NotContains(t, out, "[FAIL]", "a dynamicMigration dry run on the converted route must fail no check")
	require.Contains(t, out, "Plan: 1 to migrate", "the mirrored topic must be ready to migrate")

	specBefore = e.readSpec(t, ctx)
	out, err = e.execute(t, "kcp-run-4-rerun.log", mani)
	requireNothingToDo(t, out, err, id)
	require.Equal(t, specBefore, e.readSpec(t, ctx), "a nothing-to-do run must not touch the gateway CR")
	t.Logf("\nRESULT: the route converted to kcp's starting dynamic route, a dynamicMigration dry run accepted it, and a re-run found nothing to do.")
}
