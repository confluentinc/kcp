//go:build e2e

package routeconversion

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/confluentinc/kcp/integration-tests/e2ekit"
	"github.com/confluentinc/kcp/integration-tests/lib"
	"github.com/confluentinc/kcp/internal/services/migration/d2s"
	"github.com/stretchr/testify/require"
)

// The continuous-client timings of the spec (2.5).
const (
	runBefore    = 30 * time.Second // clients run before the conversion
	runAfter     = 60 * time.Second // clients run after the switch
	drainFor     = 40 * time.Second // consumers drain after the producers stop
	switchSeenBy = 30 * time.Second // the watcher must see the switch this soon after kcp returns
)

// groupSpec is one consumer group of a client run.
type groupSpec struct {
	group      string
	topic      string
	members    []string
	autoCommit bool
}

// clientRun is the producers and consumers of one continuous-client test.
type clientRun struct {
	dir       string
	specs     []groupSpec
	prefixes  map[string]int // topic -> producer value prefix
	producers []*e2ekit.Client
	consumers map[string][]*e2ekit.Client // group -> members
}

// startClientRun starts, through the gateway: ct-manual (2 members, commit
// after every batch) on the first link topic and ct-auto (1 member,
// auto-commit) on the second, waits for both groups to be Stable on the source
// (group coordination is pinned there), then one producer per topic.
func (e *env) startClientRun(t *testing.T, dir string) *clientRun {
	t.Helper()
	run := &clientRun{dir: dir, prefixes: map[string]int{}, consumers: map[string][]*e2ekit.Client{}, specs: []groupSpec{
		{group: "ct-manual", topic: e.topic(1), members: []string{"a", "b"}},
		{group: "ct-auto", topic: e.topic(2), members: []string{"a"}, autoCommit: true},
	}}
	t.Cleanup(func() { run.stopAll(t) })
	props := e2ekit.GatewayConsumerProps(t, dir, gatewayTruststore)
	for _, s := range run.specs {
		for _, m := range s.members {
			c := e2ekit.StartConsumer(t, dir, e.gatewayBootstrap, props, "classic", s.group, s.topic, m, s.autoCommit)
			run.consumers[s.group] = append(run.consumers[s.group], c)
		}
	}
	for _, s := range run.specs {
		for _, c := range run.consumers[s.group] {
			e.waitAssigned(t, s, c)
		}
		e.waitGroupState(t, sourceCluster, s.group, "Stable", len(s.members), 2*time.Minute)
	}
	// Unique per test: the consumers read from earliest, so records earlier
	// tests left on the topic are told apart by their prefix.
	base := int(time.Now().Unix()%1_000_000) * 10
	for i, s := range run.specs {
		run.prefixes[s.topic] = base + i + 1
		run.producers = append(run.producers, e2ekit.StartProducer(t, dir, e.gatewayBootstrap, gatewayTruststore, s.topic, run.prefixes[s.topic]))
	}
	for _, p := range run.producers {
		p.WaitForLine(t, `"name":"producer_send_success"`, 2*time.Minute)
	}
	return run
}

func (r *clientRun) stopProducers(t *testing.T) {
	for _, p := range r.producers {
		p.Stop(t)
	}
}

func (r *clientRun) stopConsumers(t *testing.T) {
	for _, cs := range r.consumers {
		for _, c := range cs {
			c.Stop(t)
		}
	}
}

func (r *clientRun) stopAll(t *testing.T) {
	r.stopProducers(t)
	r.stopConsumers(t)
}

// rejoinWait bounds how long a group takes to be Stable on the destination
// after the switch. It covers a rejoin whose first JoinGroup a gateway pod
// loses right after a hot reload: the client retries after its JoinGroup
// timeout (max.poll.interval.ms + 5s, 65s with gatewayClientProps).
const rejoinWait = 2 * time.Minute

// advanceFor is the least time the clients run between the two destination
// offset reads requireMovedToDestination compares.
const advanceFor = 20 * time.Second

// finishClientRun waits for the watcher to see the switch and checks that
// coordination moved (requireMovedToDestination), lets the clients run on,
// stops the producers, lets the consumers drain, stops them, and returns the
// watcher's windows.
func (e *env) finishClientRun(t *testing.T, w *watcher, run *clientRun) lib.Windows {
	t.Helper()
	require.Eventually(t, func() bool { return w.windows().SwitchDoneMs > 0 }, switchSeenBy, 500*time.Millisecond,
		"the watcher must see the route static")
	switched := time.Now()
	frozen := map[string]offsets{}
	rejoined := map[string]map[string]map[int32]destOffset{}
	for _, s := range run.specs {
		frozen[s.group] = e.sourceOffsets(t, s.group)
	}
	for _, s := range run.specs {
		e.waitGroupState(t, destCluster, s.group, "Stable", len(s.members), rejoinWait)
		rejoined[s.group] = e.destOffsets(t, s.group)
	}
	time.Sleep(max(runAfter-time.Since(switched), advanceFor))
	for _, s := range run.specs {
		e.requireMovedToDestination(t, s.group, frozen[s.group], rejoined[s.group])
	}
	run.stopProducers(t)
	time.Sleep(drainFor)
	run.stopConsumers(t)
	return w.stop()
}

// requireMovedToDestination asserts that group's coordination moved with the
// switch, which the clients' own logs cannot show (a group left coordinating
// on the source would miss and re-read nothing): its source offsets have not
// moved since the switch (frozen); on the destination, where it is already
// Stable, every partition is at or past its frozen source offset, and at least
// one has advanced since the group rejoined there.
func (e *env) requireMovedToDestination(t *testing.T, group string, frozen offsets, rejoined map[string]map[int32]destOffset) {
	t.Helper()
	require.NotEmptyf(t, frozen, "group %s must have committed offsets on the source before the switch", group)
	now := e.sourceOffsets(t, group)
	dst := e.destOffsets(t, group)
	advanced := false
	for topic, parts := range frozen {
		for p, o := range parts {
			require.Equalf(t, o.Offset, now[topic][p].Offset,
				"group %s %s[%d]: the source offset moved after the switch, so the group still commits there", group, topic, p)
			d, ok := dst[topic][p]
			require.Truef(t, ok, "group %s %s[%d]: no committed offset on the destination", group, topic, p)
			require.GreaterOrEqualf(t, d.Offset, o.Offset,
				"group %s %s[%d]: destination offset is behind the source's at the switch", group, topic, p)
			if d.Offset > rejoined[topic][p].Offset {
				advanced = true
			}
		}
	}
	require.Truef(t, advanced, "group %s: no destination offset advanced in %s after it rejoined there", group, advanceFor)
	t.Logf("group %s: Stable on the destination, source offsets frozen, destination offsets advancing", group)
}

// checkClientRun parses every client log, runs the checker per group, saves
// the verdicts as checker.txt and fails the test on any failing group.
func (e *env) checkClientRun(t *testing.T, run *clientRun, win lib.Windows) {
	t.Helper()
	var report strings.Builder
	var results []lib.GroupResult
	bounds := lib.DefaultBounds()
	for _, s := range run.specs {
		in := lib.CheckInput{Group: s.group, Topic: s.topic, ValuePrefix: fmt.Sprint(run.prefixes[s.topic]),
			Windows: win, Bounds: bounds}
		for _, p := range run.producers {
			if p.Name != "producer-"+s.topic {
				continue
			}
			f, err := os.Open(p.LogPath)
			require.NoError(t, err)
			pl, err := lib.ParseProducerLog(f)
			_ = f.Close()
			require.NoError(t, err)
			in.Producers = append(in.Producers, pl)
		}
		for i, c := range run.consumers[s.group] {
			f, err := os.Open(c.LogPath)
			require.NoError(t, err)
			cl, err := lib.ParseConsumerLog(s.members[i], f)
			_ = f.Close()
			require.NoError(t, err)
			in.Consumers = append(in.Consumers, cl)
		}
		res := lib.Check(in)
		results = append(results, res)
		report.WriteString(res.String())
	}
	t.Logf("\n%s", report.String())
	e.SaveReport(t, "checker.txt", report.String())
	for _, r := range results {
		require.Truef(t, r.OK(), "group %s: %s", r.Group, strings.Join(r.Failures, "; "))
	}
}

// Clients run through the gateway across an uninterrupted conversion: their
// groups move to the destination and no acknowledged record is missed.
func TestContinuousClients_Conversion(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	security := e.liveRoute(t, ctx)["security"]
	dir := e.WorkDir(t)
	w := e.startWatcher(ctx)
	run := e.startClientRun(t, dir)
	time.Sleep(runBefore)

	mani, id := e.writeManifest(t, "continuous", minDetect)
	out, err := e.Execute(t, "kcp-run-1-execute.log", mani, nil, nil)
	conversion.RequireCompleted(t, out, err, id)
	win := e.finishClientRun(t, w, run)
	e.requireConvertedRoute(t, ctx, security)
	e.checkClientRun(t, run, win)
	t.Logf("\nRESULT: clients through the gateway missed nothing across the conversion.")
}

// The same, with run 1 interrupted after offsets_synced while the clients keep
// running: run 2 finishes, and the fence-onset window is run 1's.
func TestContinuousClients_ResumeAfterOffsetsSynced(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	security := e.liveRoute(t, ctx)["security"]
	dir := e.WorkDir(t)
	w := e.startWatcher(ctx)
	run := e.startClientRun(t, dir)
	time.Sleep(runBefore)

	mani, id := e.writeManifest(t, "continuous-resume", minDetect)
	out, err := e.Execute(t, "kcp-run-1-interrupted.log", mani, e2ekit.CancelAfter(d2s.StateOffsetsSynced), nil)
	e2ekit.RequireInterrupted(t, out, err)
	e.requireFenced(t, ctx, "interrupted after sync_offsets")
	out, err = e.Execute(t, "kcp-run-2-resume.log", mani, nil, nil)
	conversion.RequireCompleted(t, out, err, id)
	win := e.finishClientRun(t, w, run)
	e.requireConvertedRoute(t, ctx, security)
	e.checkClientRun(t, run, win)
	t.Logf("\nRESULT: clients missed nothing across an interrupted-then-resumed conversion.")
}

// waitAssigned waits for a member's first assignment. On a timeout it logs the
// group's state and members on the source before failing, so a stalled join can
// be diagnosed from the report.
func (e *env) waitAssigned(t *testing.T, s groupSpec, c *e2ekit.Client) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	for {
		if raw, err := os.ReadFile(c.LogPath); err == nil && strings.Contains(string(raw), `"name":"partitions_assigned"`) {
			return
		}
		if time.Now().After(deadline) {
			ds, err := e.groupClient(t, sourceCluster).DescribeGroups([]string{s.group})
			if err != nil {
				t.Logf("group %s on the source could not be described: %v", s.group, err)
			}
			for _, d := range ds {
				t.Logf("group %s on the source: state %s, %d member(s): %+v", s.group, d.State, len(d.Members), d.Members)
			}
			t.Fatalf("%s never logged partitions_assigned within 3m (see %s)", c.Name, c.ErrPath)
		}
		time.Sleep(time.Second)
	}
}
