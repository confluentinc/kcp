//go:build e2e

package statictodynamic

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/confluentinc/kcp/integration-tests/lib"
	"github.com/confluentinc/kcp/internal/services/migration/d2s"
	"github.com/stretchr/testify/require"
)

// A whole migration on one route with consumer groups coordinated on the
// destination, in the suite's gateway mode: the destination-mode conversion
// (s2d), one topic-based migration batch (TBM), then the dynamic-to-static
// conversion (d2s), which finds coordination already on the destination and
// switches directly: no fence, no offset copy, no consumer rejoin.

// destOnlyTopic is a topic created on the destination only (never on the
// source, never mirrored). It carries the suite's prefix so the reset
// deletes it.
func (e *env) destOnlyTopic() string { return e.topicPrefix + "dest-only" }

// TestLifecycle_DestinationCoordination drives the lifecycle with clients
// running through the gateway the whole time: a 2-member manual-commit group
// and a 1-member auto-commit group, each with a producer. After the
// conversion the groups are Stable on the destination. The batch promotes
// both topics and routes them to the destination. A group on a topic created
// on the destination only, routed there by hand, commits successfully: with
// coordination on the source its commits would be refused (driver 2). The
// direct switch never fences the route (a watcher polls the CR throughout),
// prints no fence, verify or sync step, copies no offset (a group seeded on
// the source after the conversion has none on the destination), and the
// groups keep their members (same member ids, no rebalance event, no failed
// commit). Across it all no acknowledged record is missed and no partition
// is skipped; a re-run of the d2s manifest is nothing to do.
func TestLifecycle_DestinationCoordination(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	topics := []string{e.topic(1), e.topic(2)}
	e.mirrorTopics(t, ctx, topics...)
	dir := e.workDir(t)
	groups := e.defaultPosGroups("lc")
	s2dWatch := lib.StartWatcher(ctx, 500*time.Millisecond, e.destCoordProbe)
	run := e.startPosRun(t, dir, sourceCluster, groups...)
	time.Sleep(runBefore)

	// 1. s2d, destination mode.
	conv := e.convertDestination(t, ctx, "lc-s2d", nil)
	require.Contains(t, conv.out, syncedPrefix, "the conversion must report the offsets it synced")
	for _, g := range groups {
		e.waitGroupState(t, destCluster, g.group, "Stable", len(g.members), rejoinWait)
	}
	s2dWin := s2dWatch.Stop()
	time.Sleep(advanceFor)

	// 2. One TBM batch over both topics.
	e.tbmBatch(t, ctx, "lc-tbm", topics...)
	time.Sleep(advanceFor)

	// A topic on the destination only, routed there: a group commits on it.
	destOnly := e.destOnlyTopic()
	e.createDestTopic(t, destOnly, 1)
	e.replaceRoute(t, ctx, WithTopicsRoutedTo(e.liveRoute(t, ctx), e.domains.Dest, destOnly))
	e.waitSettled(t, ctx)
	doGroup := posGroup{group: "lc-dest-only", topic: destOnly, members: []string{"a"}}
	doRun := e.startPosRun(t, dir, destCluster, doGroup)
	destGroups := e.groupClient(t, destCluster)
	// The condition runs off the test goroutine, so it reads without require.
	require.Eventuallyf(t, func() bool {
		o, err := destGroups.CommittedOffsets(ctx, doGroup.group)
		return err == nil && o[destOnly][0].Offset > 0
	}, 2*time.Minute, 2*time.Second, "group %s must commit on the destination-only topic %s", doGroup.group, destOnly)
	doEndMs := time.Now().UnixMilli() // before the clients stop: a commit failing on shutdown is not the topic's
	doRun.stopAll(t)
	doLogs := doRun.parse(t)
	require.Empty(t, lib.CommitErrorsBetween(doLogs[0].consumers, 0, doEndMs), "every commit on the destination-only topic must succeed")
	require.Empty(t, e.committedOffsets(t, sourceCluster, doGroup.group), "the group must have no offsets on the source")

	// 3. d2s: direct, with the clients still running.
	sourceOnly := "lc-source-only"
	e.seedGroup(t, sourceCluster, sourceOnly, offsets{e.topic(1): {0: {Offset: 3}}})
	idsBefore := map[string][]string{}
	for _, g := range groups {
		idsBefore[g.group] = e.memberIDs(t, destCluster, g.group)
		require.Lenf(t, idsBefore[g.group], len(g.members), "group %s must be Stable on the destination before the switch", g.group)
	}
	d2sWatch := lib.StartWatcher(ctx, 500*time.Millisecond, e.d2sProbe)
	samp := e.startSampler(t, destCluster, 2*time.Second, groups[0].group, groups[1].group)
	d2sStartMs := time.Now().UnixMilli()
	out, _ := e.d2sDirect(t, ctx, "lc-d2s")
	time.Sleep(advanceFor)
	d2sWin := d2sWatch.Stop()
	samp.requireMonotonic(t, "across the direct switch")
	require.Zero(t, d2sWin.FenceOnsetMs, "the watcher must never see a fence on the route during a direct switch")
	require.Positive(t, d2sWin.SwitchDoneMs, "the watcher must see the route static")
	require.Empty(t, e.committedOffsets(t, destCluster, sourceOnly), "a direct switch writes no offsets to the destination")
	require.NotContains(t, out, sourceOnly, "a direct switch looks at no consumer group")
	for _, g := range groups {
		e.waitGroupState(t, destCluster, g.group, "Stable", len(g.members), rejoinWait)
		// A gateway that rolls its pods cuts connections, and a member kept
		// away past its session timeout rejoins: accepted there (see rolling).
		if !e.rolling() {
			require.Equalf(t, idsBefore[g.group], e.memberIDs(t, destCluster, g.group),
				"group %s: the members must keep their ids across a direct switch (a new id is a rejoin)", g.group)
		}
	}

	d2sEndMs := time.Now().UnixMilli() // before the clients stop: shutdown rebalances are not the switch's
	run.finish(t)
	// The checker holds only the s2d windows (its fence onset and its
	// convert): it classifies re-reads around the s2d conversion alone, and
	// its "acknowledged after the switch" count is after the s2d convert. The
	// TBM promote and the direct d2s switch have no window here. Across the
	// whole run it still fails on any acknowledged record never read; the
	// later stages are covered by the gap check below, the rebalance and
	// commit-error checks over the d2s window and the member-id check above. No
	// re-read bound is asserted in this test.
	_, logs := e.checkAll(t, run, "checker.txt", s2dWin, transitionBounds(s2dWin, conv.fenceConfirmedMs, conv.convertConfirmedMs), false)
	requireNoGaps(t, logs)
	for _, gl := range logs {
		if e.rolling() {
			continue // members may rejoin and fail a commit while the pods roll; no loss is still checked above
		}
		require.Emptyf(t, lib.RebalanceEventsBetween(gl.consumers, d2sStartMs, d2sEndMs),
			"group %s: no member may rebalance across a direct switch", gl.g.group)
		require.Emptyf(t, lib.CommitErrorsBetween(gl.consumers, d2sStartMs, d2sEndMs),
			"group %s: no commit may fail across a direct switch", gl.g.group)
	}

	mani, id := e.writeD2SManifest(t, "lc-d2s", "")
	out, err := e.execute(t, "kcp-d2s-rerun.log", mani)
	require.NoError(t, err)
	require.Contains(t, out, "Route conversion completed: "+id+" — nothing to do: the route is already static on its target domain")
	t.Logf("\nRESULT: s2d (destination) -> TBM -> d2s (direct): groups moved once, at the start; the close-out moved nothing.")
}

// directUnconfirmablePolicies is a d2s policies block under which, on a
// gateway with hot reload off, the switch patch lands but its confirmation
// times out: kcp runs no smoke test there, writes the patch, and the
// operator-acceptance wait (bounded by rolloutTimeout) expires first, with
// Landed true (as TestRollback_UnconfirmedConvertRestoresStaticRoute relies on).
const directUnconfirmablePolicies = "    policies:\n      rolloutTimeout: 1s\n      hotReloadTimeout: 1s\n"

// TestDirect_UnconfirmedSwitchRestoresDynamic (rollout mode only): the direct
// switch's static route reaches the gateway CR but is never confirmed, so kcp
// restores the start-of-run dynamic route whole (R13a): the run fails naming
// the unconfirmed switch, the live route is the start-of-run dynamic route
// again, and once the gateway settles a plain re-run switches directly.
//
// The failure-injection hook (killpoint.FailEnvVar=switch) fails the switch in
// place of its action, so the patch never reaches the CR and nothing is
// restored: that path is TestDirect_FailedSwitchLeavesDynamic in the
// route-conversion suite. A landed-but-unconfirmed switch needs the short
// gateway timeouts above, which only a gateway with hot reload off honours
// before confirmation: with hot reload on, kcp's smoke test runs first under
// the same budget, and the switch reloads in place (no roll), so no timeout
// separates a passing smoke test from an unconfirmed switch. The hot-reload
// path is covered by the d2s unit tests (direct_test.go).
func TestDirect_UnconfirmedSwitchRestoresDynamic(t *testing.T) {
	e := newEnv(t)
	if e.mode != "rollout" {
		t.Skipf("rollout mode only (GATEWAY_MODE=rollout): see the test's comment; this run is %s", e.mode)
	}
	ctx := context.Background()
	e.reset(t, ctx)
	topics := []string{e.topic(1), e.topic(2)}
	e.mirrorTopics(t, ctx, topics...)
	e.convertDestination(t, ctx, "du-s2d", nil)
	e.tbmBatch(t, ctx, "du-tbm", topics...)
	e.waitSettled(t, ctx)
	before := e.liveRoute(t, ctx)

	mani, _ := e.writeD2SManifest(t, "du-d2s-unconfirmed", directUnconfirmablePolicies)
	out, err := e.execute(t, "kcp-d2s-unconfirmed.log", mani)
	require.Error(t, err, "an unconfirmed switch must fail the run")
	require.Contains(t, out, d2s.ErrDirectSwitchUnconfirmed.Error(), "the failure must name the unconfirmed switch")
	require.Contains(t, out, directSwitchRestore, "kcp must announce the restore of the dynamic route")
	requireDirectOutput(t, out)
	switch {
	case strings.Contains(out, directRestored):
		t.Logf("kcp confirmed the restore of the dynamic route within its budget")
	case strings.Contains(out, directRestoreFailed):
		t.Logf("kcp could not confirm the restore within its budget and reported it (the restore patch still landed)")
	default:
		require.Failf(t, "kcp reported neither outcome of the restore", "want %q or %q in the output", directRestored, directRestoreFailed)
	}
	live := e.liveRoute(t, ctx)
	require.Truef(t, EquivalentRoutes(before, live), "the restored route must be the start-of-run dynamic route (was %v, now %v)", before, live)
	require.Equal(t, e.domains.Dest, CoordinationGroup(live))

	e.waitSettled(t, ctx)
	e.d2sDirect(t, ctx, "du-d2s-rerun")
	t.Logf("\nRESULT: the unconfirmed static route was replaced by the dynamic route, and a plain re-run switched directly.")
}
