//go:build e2e

package statictodynamic

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/confluentinc/kcp/integration-tests/lib"
	"github.com/confluentinc/kcp/internal/services/migration/s2d"
	"github.com/stretchr/testify/require"
)

// The destination-mode conversion (spec.staticToDynamicConversion with
// consumerGroupCoordination: destination), in the suite's gateway mode: kcp
// fences the static route, verifies the fence, copies every in-scope source
// group's committed offsets to the destination, and converts to the dynamic
// route coordinating groups on the destination.

// TestDestinationCoordination_CopiesOffsets: a 2-member classic group on a
// topic mirrored on the link, with a producer, runs through the gateway
// across a destination-mode conversion. Held after offsets_synced, the
// group's offsets on the destination equal the source's (the fence is up, so
// the source's are the fence-time offsets); the converted route coordinates
// on the target domain; the group rejoins on the destination, Stable with
// both members, and its destination offsets advance; no acknowledged record is
// missed; and a second run is nothing to do.
func TestDestinationCoordination_CopiesOffsets(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	e.mirrorTopics(t, ctx, e.topic(1))
	dir := e.workDir(t)
	g := posGroup{group: "dc-copy", topic: e.topic(1), members: []string{"a", "b"}}
	w := lib.StartWatcher(ctx, 500*time.Millisecond, e.destCoordProbe)
	run := e.startPosRun(t, dir, sourceCluster, g)
	time.Sleep(runBefore)

	var atFence map[string]map[int32]int64
	res := e.convertDestination(t, ctx, "dc-copy", func() {
		require.True(t, RouteFenced(e.liveRoute(t, ctx)), "held after offsets_synced, kcp's fence must be on the static route")
		atFence = e.committedValuesOn(t, sourceCluster, g.group)
		requireOffsetsEqual(t, atFence, e.committedValuesOn(t, destCluster, g.group),
			"held after offsets_synced, the destination's offsets must equal the source's at fence time")
		t.Logf("synced offsets for %s: %v", g.group, atFence)
	})
	require.Contains(t, res.out, fmt.Sprintf(syncedLine, len(atFence[g.topic]), 1), "kcp must report the partitions it synced")

	// The group's coordinator moved: it rejoins on the destination and commits there.
	e.waitGroupState(t, destCluster, g.group, "Stable", len(g.members), rejoinWait)
	rejoined := e.committedValuesOn(t, destCluster, g.group)
	time.Sleep(advanceFor)
	require.True(t, AnyOffsetAdvanced(rejoined, e.committedValuesOn(t, destCluster, g.group)),
		"group %s: no destination offset advanced after it rejoined there; the consumers did not resume", g.group)
	require.Equal(t, atFence, e.committedValuesOn(t, sourceCluster, g.group),
		"after the conversion the group must commit on the destination only; its source offsets must stay at the fence-time values")

	run.finish(t)
	win := w.Stop()
	e.checkAll(t, run, "checker.txt", win, transitionBounds(win, res.fenceConfirmedMs, res.convertConfirmedMs), false)

	specBefore := e.readSpec(t, ctx)
	mani, id := e.writeDestManifest(t, "dc-copy", detectPolicies())
	out, err := e.execute(t, "kcp-rerun.log", mani)
	requireNothingToDo(t, out, err, id)
	require.Equal(t, specBefore, e.readSpec(t, ctx), "a nothing-to-do run must not touch the gateway CR")
	t.Logf("\nRESULT: the group's offsets were copied at fence time, it resumed on the destination, and a re-run found nothing to do.")
}

// TestDestinationCoordination_RefusesOffLinkGroup: a source group with a
// commit on a topic that is not mirrored on the link would have its commits
// refused once coordination moves (the destination holds no copy of that
// topic). The dry run refuses, naming the group and the topic, and nothing
// changes; a group committing only on the mirrored topic is not named.
func TestDestinationCoordination_RefusesOffLinkGroup(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	e.mirrorTopics(t, ctx, e.topic(1))
	offLink, onLink := "dc-offlink", "dc-onlink"
	e.seedGroup(t, sourceCluster, offLink, offsets{e.topic(2): {0: {Offset: 5}}})
	e.seedGroup(t, sourceCluster, onLink, offsets{e.topic(1): {0: {Offset: 3}}})

	mani, _ := e.writeDestManifest(t, "dc-offlink", "")
	specBefore := e.readSpec(t, ctx)
	out, err := e.dryRun(t, "kcp-dry-run.log", mani)
	require.Error(t, err, "a refused dry run must exit non-zero")
	require.Contains(t, out, refusedLine)
	require.Contains(t, out, offLink+" ("+e.topic(2)+")", "the refusal must name the group and its unmirrored topic")
	require.Contains(t, out, offLinkRefusal)
	require.Contains(t, out, "mirror the topic on the cluster link", "the refusal must give the mirror fix")
	require.Contains(t, out, "retire the group", "the refusal must give the retire fix")
	require.Contains(t, out, "delete the group or its offsets on those topics", "the retire fix must say stopping alone is not enough")
	require.NotContains(t, out, onLink+" (", "a group committing only on mirrored topics must not be named")
	require.Equal(t, specBefore, e.readSpec(t, ctx), "a dry run must not touch the gateway CR")
	require.Empty(t, e.committedOffsets(t, destCluster, onLink), "a refused dry run copies nothing")
	t.Logf("\nRESULT: a group committing on an unmirrored topic refused the destination-mode conversion, named with its topic.")
}

// TestDestinationCoordination_ResumeAfterFence: run 1 is killed right after
// its fence lands (killpoint), leaving kcp's own fence on the static route.
// Run 2 recognises that fence as its own (not a foreign fence), verifies it,
// copies the offsets and converts; a third run is nothing to do.
func TestDestinationCoordination_ResumeAfterFence(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	e.mirrorTopics(t, ctx, e.topic(1), e.topic(2))
	before := e.liveRoute(t, ctx)
	security := before["security"]
	seeds := map[string]offsets{
		"dc-resume-a": {e.topic(1): {0: {Offset: 3, Metadata: "dc-resume-meta-p0"}, 1: {Offset: 4}, 2: {Offset: 5}}},
		"dc-resume-b": {e.topic(2): {0: {Offset: 7}}},
	}
	for g, o := range seeds {
		e.seedGroup(t, sourceCluster, g, o)
	}
	mani, id := e.writeDestManifest(t, "dc-resume", "")

	out, err := e.executeWith(t, "kcp-run-1-interrupted.log", mani, cancelAfter(s2d.StateFenced), nil)
	require.Error(t, err, "the interrupted run must exit non-zero")
	require.Contains(t, out, killPointLine, "the non-zero exit must be the kill point firing, not a real failure")
	live := e.liveRoute(t, ctx)
	require.True(t, RouteFenced(live), "run 1 must leave kcp's fence on the route")
	require.True(t, StaticOn(live, e.domains.Source, e.domains.SourceID), "run 1 must leave the route static on the source")
	for g := range seeds {
		require.Emptyf(t, e.committedOffsets(t, destCluster, g), "run 1 stopped before sync_offsets: %s must have no destination offsets", g)
	}
	// The fence's roll (or reload) must be over before run 2 reads the pods.
	e.waitSettled(t, ctx)

	out, err = e.execute(t, "kcp-run-2-resume.log", mani)
	requireCompleted(t, out, err, id)
	require.NotContains(t, out, refusedLine, "run 2 must treat kcp's own fence as a resumable start")
	e.requireDestCoordinated(t, ctx, before)
	require.True(t, jsonEqual(security, e.liveRoute(t, ctx)["security"]))
	for g, o := range seeds {
		got := e.committedOffsets(t, destCluster, g)
		for tp, parts := range o {
			for p, c := range parts {
				require.Equalf(t, c.Offset, got[tp][p].Offset, "%s %s[%d] offset", g, tp, p)
				require.Equalf(t, c.Metadata, got[tp][p].Metadata, "%s %s[%d] metadata", g, tp, p)
			}
		}
	}

	e.waitSettled(t, ctx)
	out, err = e.execute(t, "kcp-run-3-rerun.log", mani)
	requireNothingToDo(t, out, err, id)
	t.Logf("\nRESULT: a run killed after its fence was resumed from kcp's own fence and finished the conversion.")
}

// TestDestinationCoordination_RolloutFenceConfirmedOnEveryPod (rollout mode
// only): on a gateway that rolls its pods for every change, kcp moves past
// the fence only once every pod serves the fenced route. Held after fenced,
// the deployment has rolled, every gateway pod is new since the run started
// and Ready; and across the whole conversion no acknowledged record is lost,
// those acknowledged after the fence landed on the CR included.
func TestDestinationCoordination_RolloutFenceConfirmedOnEveryPod(t *testing.T) {
	e := newEnv(t)
	if e.mode != "rollout" {
		t.Skipf("rollout mode only (GATEWAY_MODE=rollout); this run is %s", e.mode)
	}
	ctx := context.Background()
	e.reset(t, ctx)
	e.mirrorTopics(t, ctx, e.topic(1))
	dir := e.workDir(t)
	g := posGroup{group: "dc-rollout", topic: e.topic(1), members: []string{"a", "b"}}
	w := lib.StartWatcher(ctx, 500*time.Millisecond, e.destCoordProbe)
	run := e.startPosRun(t, dir, sourceCluster, g)
	time.Sleep(runBefore)

	before := e.liveRoute(t, ctx)
	podsBefore := e.gatewayPodUIDs(t, ctx)
	genBefore := e.deploymentGeneration(t, ctx)
	mani, id := e.writeDestManifest(t, "dc-rollout", detectPolicies())
	lt := newLineTimes(verifyHeader)
	out, err := e.executeHeldAt(t, "kcp-run.log", mani, s2d.StateFenced, func() {
		require.True(t, RouteFenced(e.liveRoute(t, ctx)), "held after fenced, kcp's fence must be on the route")
		require.Greater(t, e.deploymentGeneration(t, ctx), genBefore, "the fence must have rolled the gateway pods")
		settled, why, serr := e.gatewaySettled(ctx, kubeClient(t))
		require.NoError(t, serr)
		require.Truef(t, settled, "kcp confirmed the fence, so the roll must be complete with every pod Ready: %s", why)
		for uid := range e.gatewayPodUIDs(t, ctx) {
			require.Falsef(t, podsBefore[uid], "pod %s predates the fence: kcp moved on before every pod served the fenced route", uid)
		}
	}, lt.onLine)
	done := time.Now().UnixMilli()
	requireCompleted(t, out, err, id)
	e.requireDestCoordinated(t, ctx, before)

	run.finish(t)
	win := w.Stop()
	require.Positive(t, win.FenceOnsetMs, "the watcher must have seen the fence")
	_, logs := e.checkAll(t, run, "checker.txt", win, transitionBounds(win, lt.at(verifyHeader), done), false)
	for _, gl := range logs {
		consumed := map[string]bool{}
		for _, c := range gl.consumers {
			for _, r := range c.Records {
				consumed[r.Value] = true
			}
		}
		var lost []string
		for _, p := range gl.producers {
			for v, rec := range p.Acked {
				if strings.HasPrefix(v, gl.prefix+".") && rec.TimestampMs >= win.FenceOnsetMs && !consumed[v] {
					lost = append(lost, v)
				}
			}
		}
		require.Emptyf(t, lost, "group %s: %d record(s) acknowledged after the fence landed were never read", gl.g.group, len(lost))
	}
	t.Logf("\nRESULT: kcp moved past the fence only with every pod rolled, and no record acknowledged after the fence was lost.")
}

// TestDestinationCoordination_LiveMembersAbortsToUnfencedStatic: a member of
// an in-scope group joins it directly on the destination after verify_fence
// passed (the run is held after fence_verified). sync_offsets' commit is
// refused (the group has live members), kcp names the group, removes its
// fence (abort_fence) and leaves the start-of-run static route, unfenced,
// with the group's source offsets untouched.
func TestDestinationCoordination_LiveMembersAbortsToUnfencedStatic(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	e.mirrorTopics(t, ctx, e.topic(1))
	security := e.liveRoute(t, ctx)["security"]
	group := "dc-live"
	seeded := offsets{e.topic(1): {0: {Offset: 3}, 1: {Offset: 4}, 2: {Offset: 5}}}
	e.seedGroup(t, sourceCluster, group, seeded)
	mani, _ := e.writeDestManifest(t, "dc-live", "")
	dir := e.workDir(t)

	out, err := e.executeHeldAt(t, "kcp-run.log", mani, s2d.StateFenceVerified, func() {
		c := startPosConsumer(t, dir, e.destBootstrap, e.destClientProps(t), group, e.topic(1), "dest", false)
		t.Cleanup(func() { c.stop(t) })
		e.waitGroupState(t, destCluster, group, "Stable", 1, 2*time.Minute)
		t.Logf("group %s has a live member on the destination; releasing kcp into sync_offsets", group)
	}, nil)
	require.Error(t, err, "sync_offsets must fail on a group with live members")
	require.Contains(t, out, fmt.Sprintf(liveMembersError, group))
	require.Contains(t, out, syncFailedRollback)
	require.Contains(t, out, gatewayUnfencedLine)
	e.requireStaticOnSource(t, ctx, security, "after abort_fence")
	require.Equal(t, committedValues(seeded), e.committedValuesOn(t, sourceCluster, group), "the source offsets must be untouched")
	t.Logf("\nRESULT: live members on the destination failed sync_offsets, and kcp put back the unfenced static route.")
}
