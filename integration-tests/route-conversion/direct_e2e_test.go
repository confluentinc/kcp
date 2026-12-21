//go:build e2e

package routeconversion

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/confluentinc/kcp/integration-tests/e2ekit"
	"github.com/confluentinc/kcp/integration-tests/lib"
	"github.com/confluentinc/kcp/internal/services/migration/d2s"
	"github.com/stretchr/testify/require"
)

// The direct dynamic-to-static conversion: a post-TBM route that already
// coordinates consumer groups on the destination (left by a destination-mode
// static-to-dynamic conversion) is switched to static on the destination with
// no fence, no fence verification and no offset copy, and its consumers keep
// their membership. This suite's gateway runs with hot reload on; the same
// mode on a gateway with hot reload off, reached through a real s2d and TBM,
// is in the static-to-dynamic suite (lifecycle_e2e_test.go,
// positions_e2e_test.go), which runs in both gateway modes.

// Step banners kcp prints per d2s step (stepHeaders in d2s/orchestrator.go):
// a step that never ran printed none. kcp's spans are not exported in this
// suite, so these stand in for the "no fence span" check.
const (
	directFenceHeader   = "Fencing route..."
	directVerifyHeader  = "Verifying fence..."
	directSyncHeader    = "Syncing committed offsets..."
	directSwitchHeader  = "Switching route to static..."
	directSwitchNotLand = "Switch failed — the static route never reached the Gateway CR, so the route is unchanged and still dynamic"
	directRestoredLine  = "Dynamic route restored"
)

// useDestinationCoordination rewrites the reset's post-TBM route with
// coordination on the destination and returns it as the live CR holds it.
func (e *env) useDestinationCoordination(t *testing.T, ctx context.Context) map[string]any {
	t.Helper()
	e.ReplaceRoute(t, ctx, PostTBMRouteOn(e.liveRoute(t, ctx), e.domains, e.linkTopics(t, ctx), e.domains.Dest))
	live := e.liveRoute(t, ctx)
	require.Equal(t, e.domains.Dest, CoordinationGroup(live), "the route must coordinate groups on the destination")
	return live
}

// requireDirect asserts a run took the direct workflow: it switched, and
// never fenced, verified a fence or synced offsets.
func requireDirect(t *testing.T, out string) {
	t.Helper()
	require.Contains(t, out, directSwitchHeader)
	for _, h := range []string{directFenceHeader, directVerifyHeader, directSyncHeader, fenceAppliedLine} {
		require.NotContainsf(t, out, h, "a direct conversion must not print %q", h)
	}
}

// TestDirect_SwitchMovesNoGroup: with a 2-member classic group and a producer
// running through the gateway (the group Stable on the destination), the
// conversion switches directly. The watcher never sees kcp's conversion fence;
// kcp prints no fence, verify or sync step; groups seeded on the source get
// no offsets on the destination; the route is static on the destination with
// its security unchanged; the group keeps its member ids, logs no rebalance and
// no failed commit after the run starts, and re-reads nothing; no
// acknowledged record is missed; a re-run is nothing to do.
func TestDirect_SwitchMovesNoGroup(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	security := e.liveRoute(t, ctx)["security"]
	e.useDestinationCoordination(t, ctx)
	seeds := e.seedGroups(t, e.defaultSeeds("direct")...)
	dir := e.WorkDir(t)

	group, topic := "direct-ct", e.topic(1)
	members := []string{"a", "b"}
	props := e2ekit.GatewayConsumerProps(t, dir, gatewayTruststore)
	var consumers []*e2ekit.Client
	for _, m := range members {
		consumers = append(consumers, e2ekit.StartConsumer(t, dir, e.gatewayBootstrap, props, "classic", group, topic, m, false))
	}
	for _, c := range consumers {
		c.WaitForLine(t, `"name":"partitions_assigned"`, 3*time.Minute)
	}
	e.waitGroupState(t, destCluster, group, "Stable", len(members), 2*time.Minute)
	prefix := int(time.Now().Unix()%1_000_000) * 10
	producer := e2ekit.StartProducer(t, dir, e.gatewayBootstrap, gatewayTruststore, topic, prefix)
	producer.WaitForLine(t, `"name":"producer_send_success"`, 2*time.Minute)
	time.Sleep(runBefore)
	ids := e.destMemberIDs(t, group)

	w := e.startWatcher(ctx)
	startMs := time.Now().UnixMilli()
	mani, id := e.writeManifest(t, "direct", 0)
	out, err := e.Execute(t, "kcp-run-1-execute.log", mani, nil, nil)
	conversion.RequireCompleted(t, out, err, id)
	requireDirect(t, out)
	e.requireConvertedRoute(t, ctx, security)
	e.requireNoDestOffsets(t, seeds, "a direct conversion")

	require.Eventually(t, func() bool { return w.windows().SwitchDoneMs > 0 }, switchSeenBy, 500*time.Millisecond,
		"the watcher must see the route static")
	time.Sleep(runAfter)
	e.waitGroupState(t, destCluster, group, "Stable", len(members), rejoinWait)
	require.Equal(t, ids, e.destMemberIDs(t, group), "a member got a new id across the direct switch, so it rejoined")
	endMs := time.Now().UnixMilli() // before any client stops: shutdown rebalances are not the switch's
	producer.Stop(t)
	time.Sleep(drainFor)
	for _, c := range consumers {
		c.Stop(t)
	}
	win := w.stop()
	require.Zero(t, win.FenceOnsetMs, "the watcher must never see kcp's conversion fence during a direct conversion")

	in := lib.CheckInput{Group: group, Topic: topic, ValuePrefix: fmt.Sprint(prefix), Windows: win, Bounds: lib.DefaultBounds(), FenceAbsent: true}
	f, err := os.Open(producer.LogPath)
	require.NoError(t, err)
	pl, err := lib.ParseProducerLog(f)
	_ = f.Close()
	require.NoError(t, err)
	in.Producers = append(in.Producers, pl)
	for i, c := range consumers {
		f, err := os.Open(c.LogPath)
		require.NoError(t, err)
		cl, err := lib.ParseConsumerLog(members[i], f)
		_ = f.Close()
		require.NoError(t, err)
		in.Consumers = append(in.Consumers, cl)
	}
	res := lib.Check(in)
	t.Logf("\n%s", res.String())
	e.SaveReport(t, "checker.txt", res.String())
	require.Truef(t, res.OK(), "group %s: %s", group, strings.Join(res.Failures, "; "))
	require.Empty(t, res.Duplicates, "a direct switch must cause no re-read")
	require.Empty(t, lib.RebalanceEventsBetween(in.Consumers, startMs, endMs), "no member may rebalance across a direct switch")
	require.Empty(t, lib.CommitErrorsBetween(in.Consumers, startMs, endMs), "no commit may fail across a direct switch")
	require.Empty(t, lib.Gaps(in.Consumers, topic), "no partition may be skipped")

	out, err = e.Execute(t, "kcp-run-2-rerun.log", mani, nil, nil)
	conversion.RequireNothingToDo(t, out, err, id)
	t.Logf("\nRESULT: the direct conversion fenced nothing, copied nothing, and the group kept its membership.")
}

// TestDirect_FailedSwitchLeavesDynamic: the switch fails through the failure
// hook (killpoint.FailEnvVar=switch), which fails it in place of its action,
// so the static route never reaches the gateway CR. kcp says so, restores
// nothing (there is nothing to restore), leaves the route exactly as it was,
// dynamic and coordinating on the destination, and a plain re-run switches
// directly. The landed-but-unconfirmed switch, which kcp answers by restoring
// the dynamic route, is TestDirect_UnconfirmedSwitchRestoresDynamic in the
// static-to-dynamic suite (rollout mode).
func TestDirect_FailedSwitchLeavesDynamic(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	security := e.liveRoute(t, ctx)["security"]
	before := e.useDestinationCoordination(t, ctx)
	mani, id := e.writeManifest(t, "direct-fail", 0)

	out, err := e.Execute(t, "kcp-run-1-fails.log", mani, e2ekit.FailAt(d2s.EventSwitch), nil)
	requireFailedAt(t, out, err, d2s.EventSwitch)
	requireDirect(t, out)
	require.Contains(t, out, directSwitchNotLand)
	require.NotContains(t, out, directRestoredLine, "a switch that never landed restores nothing")
	require.True(t, jsonEqual(before, e.liveRoute(t, ctx)), "the route must be exactly as before the run")

	out, err = e.Execute(t, "kcp-run-2-rerun.log", mani, nil, nil)
	conversion.RequireCompleted(t, out, err, id)
	requireDirect(t, out)
	e.requireConvertedRoute(t, ctx, security)
	t.Logf("\nRESULT: a switch that never reached the CR left the dynamic route as it was, and a re-run switched directly.")
}

// destMemberIDs is the member ids of group on the destination (classic
// DescribeGroups). A member keeps its id while it stays in the group; one the
// coordinator forgot (UNKNOWN_MEMBER_ID) rejoins with a new id. Kafka's
// DescribeGroups reports no generation, so the ids are the rejoin signal.
func (e *env) destMemberIDs(t *testing.T, group string) []string {
	t.Helper()
	ds, err := e.groupClient(t, destCluster).DescribeGroups([]string{group})
	require.NoErrorf(t, err, "describe %s on the destination", group)
	var ids []string
	for _, d := range ds {
		for id := range d.Members {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}
