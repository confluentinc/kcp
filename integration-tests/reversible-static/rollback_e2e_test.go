//go:build e2e

package reversiblestatic

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/confluentinc/kcp/internal/services/migration/killpoint"
	"github.com/confluentinc/kcp/internal/services/migration/rs"
	"github.com/stretchr/testify/require"
)

// Each test fails one step with the test-only failure hook (KCP_TEST_FAIL_AT)
// and checks the compensation the rs orchestrator's handleStepFailure takes.
// Before the line (the first reverse-and-start submitted) the fence comes off,
// by abort_fence or by a direct unfence of an earlier run's fence. Past the
// line, and on a failed switch, the fence stays. A plain re-run then finishes.

// requireHookFailedAt asserts a run failed at step through the failure hook.
func requireHookFailedAt(t *testing.T, out string, err error, step string) {
	t.Helper()
	requireFailedAt(t, out, err, step)
	require.Contains(t, out, killpoint.FailEnvVar+"="+step, "the failure must be the hook's")
}

// rollbackLine is what a rollback that removed the fence after step failed
// prints.
func rollbackLine(step string) string {
	desc := stepDescriptions[step]
	return strings.ToUpper(desc[:1]) + desc[1:] + " failed — the fence was removed"
}

// runUnfencingRollback fails step on a plain run toward the destination and
// expects the fence to come off, nothing reversed, and a plain re-run to
// finish.
func runUnfencingRollback(t *testing.T, name, step string) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	topics := e.linkTopics()
	seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("rollback-"+name, 0)...)
	mani, id := e.writeManifest(t, "rollback-"+name, e.domains.Dest)
	e.snapshot(t, ctx, "before", "BEFORE (expect the route static on the source, every topic writable on the source)", seeds)

	out, err := e.execute(t, "kcp-run-1-fails.log", mani, failAt(step), nil)
	requireHookFailedAt(t, out, err, step)
	require.Contains(t, out, fenceAppliedLine, "the run must have fenced before the failure")
	require.Contains(t, out, rollbackLine(step))
	require.Contains(t, out, unfencedLine)
	require.NotRegexp(t, `reverse-and-start accepted for \d+ topics`, out, "nothing may be reversed before the rollback")
	e.snapshot(t, ctx, "after-rollback", "AFTER the rollback (expect the route static on the source and unfenced, every topic writable on the source)", seeds)
	e.requireStaticOn(t, ctx, e.domains.Source, "after the rollback")
	e.requireWritableOn(t, sourceSide, topics...)

	out, err = e.execute(t, "kcp-run-2-rerun.log", mani, nil, nil)
	requireCompleted(t, out, err, id)
	e.snapshot(t, ctx, "after", "AFTER the re-run (expect the route static on the destination, every topic writable on the destination)", seeds)
	e.requireEndState(t, ctx, seeds, "after the re-run")
	t.Logf("\nRESULT: %s failed before the line, the fence came off with every topic still writable on the source, and a plain re-run finished the migration.", step)
}

func TestRollback_FailAtVerifyFence(t *testing.T) {
	runUnfencingRollback(t, "verify", rs.EventVerifyFence)
}

// The failure hook fires before the reverse step's body, so no
// reverse-and-start is submitted and the run is still before the line.
func TestRollback_FailAtReverseBeforeSubmit(t *testing.T) {
	runUnfencingRollback(t, "reverse", rs.EventReverse)
}

// Run 1 is interrupted after the fence; run 2 fails at its own fence step,
// before it has fenced anything, so there is no abort_fence edge: the earlier
// run's fence is removed directly. Run 3 completes.
func TestRollback_FailAtFenceOnRerunRemovesEarlierFence(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	topics := e.linkTopics()
	seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("rollback-refence", 0)...)
	mani, id := e.writeManifest(t, "rollback-refence", e.domains.Dest)
	e.snapshot(t, ctx, "before", "BEFORE (expect the route static on the source, every topic writable on the source)", seeds)

	out, err := e.execute(t, "kcp-run-1-interrupted.log", mani, cancelAfter(rs.StateFenced), nil)
	requireInterrupted(t, out, err)
	e.requireFenced(t, ctx, e.domains.Source, "interrupted after the fence step")
	e.requireWritableOn(t, sourceSide, topics...)

	out, err = e.execute(t, "kcp-run-2-fails.log", mani, failAt(rs.EventFence), nil)
	requireHookFailedAt(t, out, err, rs.EventFence)
	require.NotContains(t, out, fenceAppliedLine, "run 2 must fail before it fences")
	require.Contains(t, out, rollbackLine(rs.EventFence))
	require.Contains(t, out, unfencedLine)
	e.snapshot(t, ctx, "after-rollback", "AFTER run 2's rollback (expect the earlier fence gone, every topic writable on the source)", seeds)
	e.requireStaticOn(t, ctx, e.domains.Source, "the earlier run's fence must be removed")
	e.requireWritableOn(t, sourceSide, topics...)

	out, err = e.execute(t, "kcp-run-3-rerun.log", mani, nil, nil)
	requireCompleted(t, out, err, id)
	e.snapshot(t, ctx, "after", "AFTER run 3 (expect the route static on the destination, every topic writable on the destination)", seeds)
	e.requireEndState(t, ctx, seeds, "after run 3")
	t.Logf("\nRESULT: a re-run failing at its fence step removed the earlier run's fence, and run 3 finished the migration.")
}

// The settle wait fails after the reverse-and-start was accepted: past the
// line, the run keeps the fence and says how to finish or move back. A plain
// re-run finishes.
func TestPastLine_FailAtSettleKeepsFence(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	topics := e.linkTopics()
	seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("pastline-settle", 0)...)
	mani, id := e.writeManifest(t, "pastline-settle", e.domains.Dest)
	e.snapshot(t, ctx, "before", "BEFORE (expect the route static on the source, every topic writable on the source)", seeds)

	out, err := e.execute(t, "kcp-run-1-fails.log", mani, failAt(rs.EventAwaitSettled), nil)
	requireHookFailedAt(t, out, err, rs.EventAwaitSettled)
	require.Contains(t, out, fmt.Sprintf(acceptedLine, len(topics)))
	require.Contains(t, out, e.pastLineRemediation())
	require.NotContains(t, out, unfencedLine, "past the line the run must not unfence")
	require.NotContains(t, out, "the fence was removed")
	e.snapshot(t, ctx, "after-failure", "AFTER the failed settle wait (expect fenced on the source, every topic reversing or reversed onto the destination)", seeds)
	e.requireFenced(t, ctx, e.domains.Source, "a failure past the line keeps the fence")
	e.requireReversingOrReversedOnto(t, destSide, topics...)

	out, err = e.execute(t, "kcp-run-2-rerun.log", mani, nil, nil)
	requireCompleted(t, out, err, id)
	require.Contains(t, out, nothingToReverse)
	requireResumedTopics(t, out, topics)
	e.snapshot(t, ctx, "after", "AFTER the re-run (expect the route static on the destination, every topic writable on the destination)", seeds)
	e.requireEndState(t, ctx, seeds, "after the re-run")
	t.Logf("\nRESULT: the settle wait failed past the line, the fence stayed with the remediation printed, and a plain re-run finished the migration.")
}

// A failed switch keeps the fence: every topic is already writable on the
// destination, and a re-run only switches.
func TestPastLine_FailAtSwitchKeepsFence(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	topics := e.linkTopics()
	seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("pastline-switch", 0)...)
	mani, id := e.writeManifest(t, "pastline-switch", e.domains.Dest)
	e.snapshot(t, ctx, "before", "BEFORE (expect the route static on the source, every topic writable on the source)", seeds)

	out, err := e.execute(t, "kcp-run-1-fails.log", mani, failAt(rs.EventSwitch), nil)
	requireHookFailedAt(t, out, err, rs.EventSwitch)
	require.Contains(t, out, "Switch failed — keeping the fence: ")
	require.NotContains(t, out, unfencedLine, "a failed switch must not unfence")
	require.NotContains(t, out, "Route switched to")
	e.snapshot(t, ctx, "after-failure", "AFTER the failed switch (expect fenced on the source, every topic writable on the destination)", seeds)
	e.requireFenced(t, ctx, e.domains.Source, "a failed switch keeps the fence")
	e.requireWritableOn(t, destSide, topics...)

	out, err = e.execute(t, "kcp-run-2-rerun.log", mani, nil, nil)
	requireCompleted(t, out, err, id)
	require.Contains(t, out, nothingToReverse)
	for _, tp := range topics {
		require.Regexpf(t, switchOnlyTopic(tp), out, "%s must read switch (resume)", tp)
	}
	e.snapshot(t, ctx, "after", "AFTER the re-run (expect the route static on the destination, every topic writable on the destination)", seeds)
	e.requireEndState(t, ctx, seeds, "after the re-run")
	t.Logf("\nRESULT: the failed switch kept the fence, and a plain re-run switched the route.")
}
