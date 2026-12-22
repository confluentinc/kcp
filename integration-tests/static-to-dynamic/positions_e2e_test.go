//go:build e2e

package statictodynamic

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/confluentinc/kcp/integration-tests/lib"
	"github.com/stretchr/testify/require"
)

// Read-position correctness with continuous clients, in the suite's gateway
// mode, across each transition of a destination-coordinated migration. Every
// test runs kafka-verifiable-producer (acks=all) and kafka-verifiable-consumer
// groups through the gateway, one manual-commit and one auto-commit group
// (defaultPosGroups) unless it says otherwise, and reads the clients' logs
// with the shared checker (integration-tests/lib).

// TestPositions_S2DDestination_NoLossBoundedReread: across a destination-mode
// conversion every acknowledged record is read at least once; every re-read
// is a fence-onset or switch re-read (none unexplained), at most one
// max.poll.records per member for the manual-commit group and at most the
// fence backlog for the auto-commit group; and no partition's reads skip
// ahead.
func TestPositions_S2DDestination_NoLossBoundedReread(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	e.mirrorTopics(t, ctx, e.topic(1), e.topic(2))
	groups := e.defaultPosGroups("pn")
	w := lib.StartWatcher(ctx, 500*time.Millisecond, e.destCoordProbe)
	run := e.startPosRun(t, e.workDir(t), sourceCluster, groups...)
	time.Sleep(runBefore)

	conv := e.convertDestination(t, ctx, "pn-s2d", nil)
	for _, g := range groups {
		e.waitGroupState(t, destCluster, g.group, "Stable", len(g.members), rejoinWait)
	}
	run.finish(t)
	win := w.Stop()
	b := transitionBounds(win, conv.fenceConfirmedMs, conv.convertConfirmedMs)
	results, logs := e.checkAll(t, run, "checker.txt", win, b, false)
	requireBoundedReReads(t, results, logs, win, b)
	requireNoGaps(t, logs)
	t.Logf("\nRESULT: no acknowledged record lost across the conversion; every re-read explained and bounded; no skip ahead.")
}

// TestPositions_S2DDestination_ResumesAtCommittedOffset: immediately after
// sync_offsets (the run held there) each group's committed offset on the
// destination equals the source's, partition by partition. After the groups
// rejoin on the destination, the first offset each reads per partition is
// not below that committed offset minus the re-read window
// (max.poll.records), and is far above the log start: it never restarted
// from earliest.
func TestPositions_S2DDestination_ResumesAtCommittedOffset(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	e.mirrorTopics(t, ctx, e.topic(1), e.topic(2))
	groups := e.defaultPosGroups("pc")
	w := lib.StartWatcher(ctx, 500*time.Millisecond, e.destCoordProbe)
	run := e.startPosRun(t, e.workDir(t), sourceCluster, groups...)
	time.Sleep(runBefore)

	synced := map[string]map[string]map[int32]int64{}
	e.convertDestination(t, ctx, "pc-s2d", func() {
		for _, g := range groups {
			src := e.committedValuesOn(t, sourceCluster, g.group)
			dst := e.committedValuesOn(t, destCluster, g.group)
			requireOffsetsEqual(t, src, dst, "group "+g.group+" right after sync_offsets")
			synced[g.group] = dst
		}
	})
	for _, g := range groups {
		e.waitGroupState(t, destCluster, g.group, "Stable", len(g.members), rejoinWait)
	}
	run.finish(t)
	win := w.Stop()
	require.Positive(t, win.SwitchDoneMs, "the watcher must see the converted route")

	const window = int64(posMaxPollRecords)
	for _, gl := range run.parse(t) {
		first := lib.FirstReadsAfter(gl.consumers, gl.g.topic, win.SwitchDoneMs)
		for p, c := range synced[gl.g.group][gl.g.topic] {
			require.Greaterf(t, c, 2*window,
				"group %s %s[%d]: the committed offset %d is too close to the log start for the check to tell a resume from a restart",
				gl.g.group, gl.g.topic, p, c)
			f, ok := first[p]
			require.Truef(t, ok, "group %s read nothing from %s[%d] after the conversion", gl.g.group, gl.g.topic, p)
			require.GreaterOrEqualf(t, f.Offset, c-window,
				"group %s %s[%d]: first read after rejoining was offset %d, below the committed %d minus the re-read window %d",
				gl.g.group, gl.g.topic, p, f.Offset, c, window)
			t.Logf("group %s %s[%d]: committed %d at sync, first read after rejoin %d (%s)", gl.g.group, gl.g.topic, p, c, f.Offset, f.Member)
		}
	}
	t.Logf("\nRESULT: the destination held the source's offsets at sync, and the groups resumed from them, not from earliest.")
}

// TestPositions_RestartAfterEachStage: two single-member groups, one
// manual-commit and one auto-commit, each with its producer, run through the
// gateway while the migration goes s2d (destination) -> TBM (one batch) ->
// d2s (direct). After each stage each group's member is stopped, the group's
// committed offset on the destination is read, records pile up past it, and a
// new member starts: it resumes at the committed offset exactly, neither at
// earliest nor at latest.
func TestPositions_RestartAfterEachStage(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	topics := []string{e.topic(1), e.topic(2)}
	e.mirrorTopics(t, ctx, topics...)
	dir := e.workDir(t)
	groups := []posGroup{
		{group: "pr-restart-manual", topic: topics[0], members: []string{"m0"}},
		{group: "pr-restart-auto", topic: topics[1], members: []string{"m0"}, autoCommit: true},
	}
	run := e.startPosRun(t, dir, sourceCluster, groups...)
	time.Sleep(runBefore)

	restart := func(stage string, data cluster, n int) {
		t.Helper()
		for _, g := range groups {
			cur := run.consumers[g.group][len(run.consumers[g.group])-1]
			cur.stop(t)
			e.waitGroupState(t, destCluster, g.group, "Empty", 0, 2*time.Minute)
		}
		committed := map[string]map[int32]int64{}
		for _, g := range groups {
			committed[g.group] = e.committedValuesOn(t, destCluster, g.group)[g.topic]
			require.NotEmptyf(t, committed[g.group], "%s: group %s must have committed offsets on the destination", stage, g.group)
		}
		time.Sleep(10 * time.Second) // records pile up past the committed offsets
		hwm := map[string]map[int32]int64{}
		next := map[string]*clientProc{}
		member := fmt.Sprintf("m%d", n)
		for _, g := range groups {
			hwm[g.group] = e.hwms(t, data, g.topic)
			next[g.group] = run.startMember(t, e, g, member)
		}
		// Wait until each restarted member has read every partition that has
		// records past its committed offset, up to rejoinWait: how long a
		// member takes to rejoin depends on the gateway (rolling pods are
		// slower than a hot reload), and a fixed sleep made the check flaky.
		deadline := time.Now().Add(rejoinWait)
		for time.Now().Before(deadline) {
			pending := 0
			for _, g := range groups {
				first := lib.FirstReadsAfter([]lib.ConsumerLog{parseConsumer(t, next[g.group], member)}, g.topic, 0)
				for p, c := range committed[g.group] {
					if hwm[g.group][p] > c {
						if _, ok := first[p]; !ok {
							pending++
						}
					}
				}
			}
			if pending == 0 {
				break
			}
			time.Sleep(2 * time.Second)
		}
		for _, g := range groups {
			cl := parseConsumer(t, next[g.group], member)
			first := lib.FirstReadsAfter([]lib.ConsumerLog{cl}, g.topic, 0)
			behind := 0
			for p, c := range committed[g.group] {
				if hwm[g.group][p] <= c {
					continue // nothing new on this partition to tell committed from latest
				}
				behind++
				f, ok := first[p]
				require.Truef(t, ok, "%s: group %s's restarted member read nothing from %s[%d]", stage, g.group, g.topic, p)
				require.Equalf(t, c, f.Offset, "%s: group %s: %s[%d] must resume at the committed offset %d (log end was %d at restart)",
					stage, g.group, g.topic, p, c, hwm[g.group][p])
				require.NotZerof(t, f.Offset, "%s: group %s: %s[%d] restarted from earliest", stage, g.group, g.topic, p)
			}
			require.Positivef(t, behind, "%s: group %s: no partition had records past the committed offset, so the restart proved nothing", stage, g.group)
			t.Logf("%s: group %s's restarted member resumed at %v", stage, g.group, committed[g.group])
		}
	}

	e.convertDestination(t, ctx, "pr-s2d", nil)
	for _, g := range groups {
		e.waitGroupState(t, destCluster, g.group, "Stable", 1, rejoinWait)
	}
	restart("after s2d", sourceCluster, 1) // every topic still routed to the source

	e.tbmBatch(t, ctx, "pr-tbm", topics...)
	time.Sleep(advanceFor)
	restart("after the TBM promote", destCluster, 2)

	e.d2sDirect(t, ctx, "pr-d2s")
	time.Sleep(advanceFor)
	restart("after d2s", destCluster, 3)
	run.stopAll(t)
	t.Logf("\nRESULT: after every stage a restarted member of each group, manual and auto commit, resumed at its group's committed offset.")
}

// TestPositions_TBMPromote_DestinationCoordination: the groups join on the
// destination-coordinated route after the conversion, then a batch promotes
// their topics under them. Coordination does not move, so the promote itself
// re-reads nothing: a group whose members did not rebalance across it reads
// no record twice. A member that loses its gateway connections while the
// gateway applies the switch (a hot reload cuts them) does rebalance, and
// then re-reads at most the records it had polled but not yet committed: one
// max.poll.records per member for a manual-commit group, the fence backlog for
// an auto-commit one. That rebalance can come long after the switch, when the
// member's session times out, so it is looked for up to the run's last ack.
// Across the promote there is no skip ahead, and the committed offsets never
// go backwards (sampled every 2s). A commit on the destination beyond the
// mirror's end offset at promote time is accepted (spec 7.6 (d)): the harness
// commits it directly, as an admin commit, for its own group.
func TestPositions_TBMPromote_DestinationCoordination(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	topics := []string{e.topic(1), e.topic(2)}
	e.mirrorTopics(t, ctx, topics...)
	e.convertDestination(t, ctx, "pt-s2d", nil)
	groups := e.defaultPosGroups("pt")
	run := e.startPosRun(t, e.workDir(t), destCluster, groups...)
	time.Sleep(runBefore)

	mirrorEnd := e.hwms(t, destCluster, e.topic(1))
	live := e.committedValuesOn(t, destCluster, groups[0].group)[e.topic(1)]
	for p, end := range mirrorEnd {
		t.Logf("%s[%d] at promote time: mirror end %d, live group's committed %d (beyond the end: %v)", e.topic(1), p, end, live[p], live[p] > end)
	}
	e.commitBeyond(t, destCluster, "pt-beyond", e.topic(1), 0, mirrorEnd[0]+50)

	samp := e.startSampler(t, destCluster, 2*time.Second, groups[0].group, groups[1].group)
	w := lib.StartWatcher(ctx, 500*time.Millisecond, e.tbmProbe(topics...))
	startMs := time.Now().UnixMilli()
	_, switched := e.tbmBatch(t, ctx, "pt-tbm", topics...)
	time.Sleep(advanceFor)
	samp.requireMonotonic(t, "across the promote")
	run.finish(t)
	win := w.Stop()
	bounds := transitionBounds(win, 0, switched)
	results, logs := e.checkAll(t, run, "checker.txt", win, bounds, false)
	for i, r := range results {
		// A member cut off by the gateway change rebalances once its session
		// times out, which can be long after the switch, so look for
		// rebalances up to the run's last ack, not up to a fixed delay.
		rebalanced := rebalancedSince(logs[i], startMs)
		if len(rebalanced) == 0 {
			require.Emptyf(t, r.Duplicates, "group %s: no member rebalanced, so the promote must cause no re-read (%d)", r.Group, len(r.Duplicates))
			continue
		}
		t.Logf("group %s: members rebalanced across the promote %v; re-reads by member %v", r.Group, rebalanced, lib.ReReadsByMember(r))
	}
	requireBoundedReReads(t, results, logs, win, bounds)
	requireNoGaps(t, logs)
	t.Logf("\nRESULT: the promote caused no re-read and no gap, committed offsets were monotonic, and a commit past the mirror's end was accepted.")
}

// TestPositions_D2SDirect_NoRejoinNoReread: the groups run on the route after
// the conversion and the batch, then the direct switch converts it to static
// on the destination. Across the switch: no re-read (none switch-class, none
// at all), no UNKNOWN_MEMBER_ID commit failure, no rejoin (the members keep
// their ids, log no rebalance), no acknowledged record lost, and committed
// offsets never go backwards.
//
// On a gateway that rolls its pods the switch also cuts the clients'
// connections, so a member can be kept away from its coordinator past its
// session timeout, rejoin under a new id and re-read from its last commit. That
// is accepted gateway behaviour, so there the test asserts only what must still
// hold: the groups settle Stable again, no acknowledged record is lost, the
// committed offsets never go backwards, and the re-reads are bounded.
func TestPositions_D2SDirect_NoRejoinNoReread(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	topics := []string{e.topic(1), e.topic(2)}
	e.mirrorTopics(t, ctx, topics...)
	e.convertDestination(t, ctx, "pd-s2d", nil)
	e.tbmBatch(t, ctx, "pd-tbm", topics...)
	e.waitSettled(t, ctx)
	groups := e.defaultPosGroups("pd")
	run := e.startPosRun(t, e.workDir(t), destCluster, groups...)
	time.Sleep(runBefore)

	ids := map[string][]string{}
	for _, g := range groups {
		ids[g.group] = e.memberIDs(t, destCluster, g.group)
	}
	samp := e.startSampler(t, destCluster, 2*time.Second, groups[0].group, groups[1].group)
	w := lib.StartWatcher(ctx, 500*time.Millisecond, e.d2sProbe)
	startMs := time.Now().UnixMilli()
	_, switched := e.d2sDirect(t, ctx, "pd-d2s")
	time.Sleep(advanceFor)
	samp.requireMonotonic(t, "across the direct switch")
	for _, g := range groups {
		e.waitGroupState(t, destCluster, g.group, "Stable", len(g.members), rejoinWait)
		if !e.rolling() {
			require.Equalf(t, ids[g.group], e.memberIDs(t, destCluster, g.group), "group %s: a member got a new id, so it rejoined", g.group)
		}
	}
	endMs := time.Now().UnixMilli() // before the clients stop: shutdown rebalances are not the switch's
	run.finish(t)
	win := w.Stop()
	require.Zero(t, win.FenceOnsetMs, "a direct switch must never fence the route")
	results, logs := e.checkAll(t, run, "checker.txt", win, transitionBounds(win, 0, switched), true)
	if e.rolling() {
		t.Logf("rolling gateway: members may rejoin across the switch; checking only no loss and bounded re-reads")
		requireRollingReReadsBounded(t, results, logs, startMs)
		requireNoGaps(t, logs)
		t.Logf("\nRESULT: the direct switch lost no record and its re-reads were bounded, with monotonic committed offsets.")
		return
	}
	for i, r := range results {
		require.Zerof(t, r.ByClass[lib.DupSwitch], "group %s: %d switch re-read(s) across a direct switch", r.Group, r.ByClass[lib.DupSwitch])
		require.Emptyf(t, r.Duplicates, "group %s: %d re-read(s) across a direct switch", r.Group, len(r.Duplicates))
		for _, ce := range lib.CommitErrorsBetween(logs[i].consumers, startMs, endMs) {
			require.Falsef(t, lib.IsUnknownMember(ce), "group %s: UNKNOWN_MEMBER_ID at %d: %s", r.Group, ce.TimestampMs, ce.Error)
		}
		require.Emptyf(t, lib.RebalanceEventsBetween(logs[i].consumers, startMs, endMs), "group %s: a member rebalanced across a direct switch", r.Group)
	}
	requireNoGaps(t, logs)
	t.Logf("\nRESULT: the direct switch caused no rejoin, no re-read and no loss, with monotonic committed offsets.")
}

// TestDataPlane_ReachesDestinationAfterSwitch proves where records go, not
// only what the gateway CR says, after each switch of the route:
//
//   - after the s2d convert, every topic is still routed to the source, so a
//     record produced through the route lands on the source (the mirror then
//     copies it to the destination, so "absent from the destination" cannot
//     hold here); a consumer through the route reads it, and its group's
//     commit lands on the destination, not the source: the coordination
//     traffic reaches the destination;
//   - after the TBM promote, the topic is routed to the destination: a record
//     produced through the route is on the destination at the producer's
//     acknowledged offset (the promoted mirror no longer copies from the
//     source), and a consumer through the route reads it;
//   - after the d2s switch, a record produced through the route is on the
//     destination topic and absent from the source, and a consumer through the
//     route reads it.
func TestDataPlane_ReachesDestinationAfterSwitch(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	topic := e.topic(1)
	e.mirrorTopics(t, ctx, topic)
	dir := e.workDir(t)
	props := e.posProps(t, dir)

	e.convertDestination(t, ctx, "dp-s2d", nil)
	rec := e.produceOne(t, dir, topic, "dp-s2d")
	_, srcOffset, onSource := e.findValue(t, sourceCluster, topic, rec.Value)
	require.Truef(t, onSource, "after the convert, %s produced through the route must be on the source", rec.Value)
	require.Equal(t, rec.Offset, srcOffset, "the producer's ack must be the source's offset")
	c := startPosConsumer(t, dir, e.gatewayBootstrap, props, "dp-s2d-reader", topic, "a", false)
	c.waitForLine(t, fmt.Sprintf(`"value":%q`, rec.Value), 3*time.Minute)
	c.waitForLine(t, `"name":"offsets_committed"`, time.Minute)
	c.stop(t)
	require.NotEmpty(t, e.committedOffsets(t, destCluster, "dp-s2d-reader"), "the reader's commits must land on the destination")
	require.Empty(t, e.committedOffsets(t, sourceCluster, "dp-s2d-reader"), "the reader must not commit on the source")

	e.tbmBatch(t, ctx, "dp-tbm", topic)
	e.waitSettled(t, ctx)
	rec = e.produceOne(t, dir, topic, "dp-tbm")
	p, off, onDest := e.findValue(t, destCluster, topic, rec.Value)
	require.Truef(t, onDest, "after the TBM promote, %s produced through the route must be on the destination", rec.Value)
	require.Equal(t, rec.Partition, p)
	require.Equal(t, rec.Offset, off, "after the TBM promote, the producer's ack must be the destination's offset")
	c = startPosConsumer(t, dir, e.gatewayBootstrap, props, "dp-tbm-reader", topic, "a", false)
	c.waitForLine(t, fmt.Sprintf(`"value":%q`, rec.Value), 3*time.Minute)
	c.stop(t)

	e.d2sDirect(t, ctx, "dp-d2s")
	e.waitSettled(t, ctx)
	rec = e.produceOne(t, dir, topic, "dp-d2s")
	p, off, onDest = e.findValue(t, destCluster, topic, rec.Value)
	require.Truef(t, onDest, "after the switch, %s produced through the route must be on the destination", rec.Value)
	require.Equal(t, rec.Partition, p)
	require.Equal(t, rec.Offset, off, "the producer's ack must be the destination's offset")
	_, _, onSource = e.findValue(t, sourceCluster, topic, rec.Value)
	require.Falsef(t, onSource, "after the switch, %s must not be on the source", rec.Value)
	c = startPosConsumer(t, dir, e.gatewayBootstrap, props, "dp-d2s-reader", topic, "a", false)
	c.waitForLine(t, fmt.Sprintf(`"value":%q`, rec.Value), 3*time.Minute)
	c.stop(t)
	t.Logf("\nRESULT: after the convert the coordination traffic reached the destination; after the switch the records did too.")
}

// produceOneAttempts bounds produceOne's retries. A record sent in the moments
// after a gateway change can be refused (NotLeaderOrFollowerException) while
// the brokers' metadata through the route settles; the refused send wrote
// nothing, so a fresh producer is a fresh attempt, not a duplicate.
const produceOneAttempts = 6

// produceOne produces one record through the gateway on topic with a fresh
// value prefix and returns its acknowledgement. A send that ends with no ack
// is retried with a new producer, up to produceOneAttempts times.
func (e *env) produceOne(t *testing.T, dir, topic, name string) lib.ProducedRecord {
	t.Helper()
	props := dir + "/producer-" + name + ".properties"
	require.NoError(t, os.WriteFile(props, []byte(fmt.Sprintf(
		"security.protocol=SSL\nssl.truststore.location=%s\nssl.truststore.password=%s\nacks=all\n",
		gatewayTruststore, gatewayTruststorePassword)), 0o600))
	var lastErrs any
	for attempt := 1; attempt <= produceOneAttempts; attempt++ {
		prefix := int(time.Now().UnixNano() % 1_000_000_000)
		p := startClient(t, dir, fmt.Sprintf("producer-%s-%d", name, attempt), "kafka-verifiable-producer",
			"--bootstrap-server", e.gatewayBootstrap, "--producer.config", props, "--topic", topic,
			"--max-messages", "1", "--value-prefix", fmt.Sprint(prefix))
		select {
		case err := <-p.done:
			p.stopped = true
			require.NoErrorf(t, err, "%s must exit cleanly after its one record (see %s)", p.name, p.errPath)
		case <-time.After(3 * time.Minute):
			t.Fatalf("%s did not finish producing one record within 3m (see %s)", p.name, p.errPath)
		}
		f, err := os.Open(p.logPath)
		require.NoError(t, err)
		pl, err := lib.ParseProducerLog(f)
		_ = f.Close()
		require.NoError(t, err)
		if len(pl.Acked) == 1 {
			for _, r := range pl.Acked {
				return r
			}
		}
		require.Emptyf(t, pl.Acked, "%s must have at most one acknowledged record", p.name)
		lastErrs = pl.SendErrors
		t.Logf("%s: attempt %d of %d was not acknowledged (%v); retrying", p.name, attempt, produceOneAttempts, pl.SendErrors)
		time.Sleep(10 * time.Second)
	}
	t.Fatalf("%s: no acknowledged record after %d attempts (last send errors: %v)", name, produceOneAttempts, lastErrs)
	return lib.ProducedRecord{}
}

// parseConsumer parses one consumer process's log.
func parseConsumer(t *testing.T, c *clientProc, member string) lib.ConsumerLog {
	t.Helper()
	f, err := os.Open(c.logPath)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	cl, err := lib.ParseConsumerLog(member, f)
	require.NoError(t, err)
	return cl
}
