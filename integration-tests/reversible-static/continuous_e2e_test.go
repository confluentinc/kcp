//go:build e2e

package reversiblestatic

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	routeconversion "github.com/confluentinc/kcp/integration-tests/route-conversion"
	"github.com/stretchr/testify/require"
)

// Under steady writes the sampled mirror_lags may never read 0 on every
// partition at once, so a lag threshold of 0 could wait forever; the reversal
// drains the mirrors to 0 behind the fence anyway.
var continuousLagThreshold = []string{"--lag-threshold", "1000"}

const (
	continuousGroup = "rs-continuous"
	warmUp          = 10 * time.Second // the clients run before the first flip
	runAfterSwitch  = 30 * time.Second // the clients run after each switch
	drainFor        = 20 * time.Second // the consumers drain after the producers stop
	switchSeenBy    = 30 * time.Second // the watcher must see the switch this soon after kcp returns
	// rejoinWait covers a rejoin whose first JoinGroup a gateway pod loses right
	// after a hot reload: the client retries after max.poll.interval.ms + 5 s.
	rejoinWait = 2 * time.Minute
	// advanceFor is the least time between the two reads of the side entered's
	// offsets that must show the group committing there.
	advanceFor = 10 * time.Second
)

var continuousMembers = []string{"a", "b"}

// flipWatcher polls the gateway CR every 500 ms during one flip and records
// when it first sees kcp's fence on the route (fence onset) and when it first
// sees the route static on the domain entered and unfenced (switch done). The
// checker's windows are built from these times; the client tools log in the
// same pod's clock.
type flipWatcher struct {
	mu         sync.Mutex
	fenceOnset time.Time
	switchDone time.Time
	cancel     context.CancelFunc
	done       chan struct{}
}

func (e *env) startFlipWatcher(ctx context.Context, to string) *flipWatcher {
	ctx, cancel := context.WithCancel(ctx)
	w := &flipWatcher{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(w.done)
		tick := time.NewTicker(500 * time.Millisecond)
		defer tick.Stop()
		for {
			if raw, err := e.svc.GetGatewayYAML(ctx, e.namespace, e.gateway); err == nil {
				r := routeconversion.FindRoute(raw, e.route)
				now := time.Now()
				w.mu.Lock()
				if w.fenceOnset.IsZero() && HasStaticFence(r) {
					w.fenceOnset = now
				}
				if w.switchDone.IsZero() && routeconversion.StaticOn(r, to, e.bootstrapID(to)) && Unfenced(r) {
					w.switchDone = now
				}
				w.mu.Unlock()
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	return w
}

// windows is what the watcher has seen so far, in Unix milliseconds (0 = not
// yet).
func (w *flipWatcher) windows() routeconversion.Windows {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out routeconversion.Windows
	if !w.fenceOnset.IsZero() {
		out.FenceOnsetMs = w.fenceOnset.UnixMilli()
	}
	if !w.switchDone.IsZero() {
		out.SwitchDoneMs = w.switchDone.UnixMilli()
	}
	return out
}

func (w *flipWatcher) stop() routeconversion.Windows {
	w.cancel()
	<-w.done
	return w.windows()
}

// flip is one completed kcp run of the round trip.
type flip struct {
	name     string
	from, to string // sides
	win      routeconversion.Windows
	// fenceApplied and switchApplied are the kcp.log timestamps (whole seconds)
	// of the run's first "Fenced gateway CR applied" and its "Route switched"
	// line: each is logged once the CR patch is written.
	fenceApplied, switchApplied time.Time
}

// kcpLogTime is the layout of kcp.log's timestamp prefix.
const kcpLogTime = "2006/01/02 15:04:05"

// fenceWindowFromLog finds the first fence-applied and the switch-applied line
// toward domain in a run's kcp.log and returns their timestamps.
func fenceWindowFromLog(t *testing.T, kcpLog, domain string) (fenced, switched time.Time) {
	t.Helper()
	switchLine := fmt.Sprintf(switchedLine, domain)
	sc := bufio.NewScanner(strings.NewReader(kcpLog))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if len(line) < len(kcpLogTime) {
			continue
		}
		var at *time.Time
		switch {
		case fenced.IsZero() && strings.Contains(line, fenceAppliedLine):
			at = &fenced
		case switched.IsZero() && strings.Contains(line, switchLine):
			at = &switched
		default:
			continue
		}
		ts, err := time.ParseInLocation(kcpLogTime, line[:len(kcpLogTime)], time.Local)
		require.NoErrorf(t, err, "parse the kcp.log timestamp of %q", line)
		*at = ts
	}
	require.NoError(t, sc.Err())
	require.Falsef(t, fenced.IsZero(), "kcp.log must hold %q", fenceAppliedLine)
	require.Falsef(t, switched.IsZero(), "kcp.log must hold %q", switchLine)
	return fenced, switched
}

// waitGroupMembers waits until side's coordinator describes group as Stable
// with n members.
func (e *env) waitGroupMembers(t *testing.T, side, group string, n int, timeout time.Duration) {
	t.Helper()
	gc := e.groupClient(t, side)
	last := "not described"
	deadline := time.Now().Add(timeout)
	for {
		ds, err := gc.DescribeGroups([]string{group})
		if err != nil {
			last = err.Error()
		}
		for _, d := range ds {
			if d.GroupId != group {
				continue
			}
			if d.State == "Stable" && len(d.Members) == n {
				t.Logf("group %s is Stable on the %s with %d members", group, side, n)
				return
			}
			last = fmt.Sprintf("%s with %d member(s)", d.State, len(d.Members))
		}
		if time.Now().After(deadline) {
			t.Fatalf("group %s must be Stable on the %s with %d members within %s; last seen: %s", group, side, n, timeout, last)
		}
		time.Sleep(time.Second)
	}
}

// requireAdvanced asserts at least one of group's committed offsets on side
// moved past since: the group commits there.
func requireAdvanced(t *testing.T, side, group string, since, now map[string]map[int32]int64) {
	t.Helper()
	for topic, parts := range now {
		for p, o := range parts {
			if old, ok := since[topic][p]; !ok || o > old {
				t.Logf("group %s commits on the %s: %s[%d] %d -> %d", group, side, topic, p, since[topic][p], o)
				return
			}
		}
	}
	require.Failf(t, "the group must commit on the side entered", "group %s: no committed offset on the %s advanced in %s (before %v, after %v)", group, side, advanceFor, since, now)
}

// runFlip runs a migration that makes every topic writable on to, with the
// clients running, and checks the world it leaves: the route static on to's
// domain and unfenced, every topic writable there, and the group Stable on to
// with both members, gone from the side left, and committing on to. It returns
// once the clients have run runAfterSwitch past the switch.
func (e *env) runFlip(t *testing.T, ctx context.Context, name, from, to string) flip {
	t.Helper()
	domain := e.domainOf(to)
	mani, id := e.writeManifest(t, "continuous-"+name, domain)
	w := e.startFlipWatcher(ctx, domain)
	out, kcpLog, err := e.executeLogged(t, "kcp-run-"+name+".log", mani, nil, continuousLagThreshold)
	requireCompleted(t, out, err, id)
	require.Eventually(t, func() bool { return w.windows().SwitchDoneMs > 0 }, switchSeenBy, 500*time.Millisecond,
		"the watcher must see the route static on %s and unfenced", domain)
	switched := time.Now()
	f := flip{name: name, from: from, to: to, win: w.stop()}
	f.fenceApplied, f.switchApplied = fenceWindowFromLog(t, kcpLog, domain)

	e.requireStaticOn(t, ctx, domain, "after the "+name+" flip")
	e.requireWritableOn(t, to, e.linkTopics()...)
	e.waitGroupMembers(t, to, continuousGroup, len(continuousMembers), rejoinWait)
	e.waitGroupState(t, from, continuousGroup, "Empty", rejoinWait)
	entered := e.groupOffsets(t, to, continuousGroup)
	time.Sleep(max(runAfterSwitch-time.Since(switched), advanceFor))
	requireAdvanced(t, to, continuousGroup, entered, e.groupOffsets(t, to, continuousGroup))
	return f
}

// roundTripReReads gives each re-read to the latest flip whose fence-onset
// window had opened by its first read, and classifies it by that flip's
// windows. One flip's switch window (60 s) can reach past the next flip's
// fence, so the first flip that explains a re-read is not always its own.
func roundTripReReads(results []routeconversion.GroupResult) string {
	fenceBefore := routeconversion.DefaultBounds().FenceBefore.Milliseconds()
	byFlip := make([]map[string]routeconversion.Duplicate, len(results))
	var values []string
	for i, r := range results {
		byFlip[i] = map[string]routeconversion.Duplicate{}
		for _, d := range r.Duplicates {
			byFlip[i][d.Value] = d
			if i == 0 {
				values = append(values, d.Value)
			}
		}
	}
	counts := map[string]int{}
	for _, v := range values {
		first := byFlip[0][v].Reads[0].TimestampMs
		owner := 0
		for i := range results {
			if first >= results[i].Windows.FenceOnsetMs-fenceBefore {
				owner = i
			}
		}
		d := byFlip[owner][v]
		key := string(d.Class)
		if d.Class != routeconversion.DupUnexplained {
			key = fmt.Sprintf("flip %d %s", owner+1, d.Class)
		}
		counts[key]++
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	fmt.Fprintf(&b, "== re-reads across the round trip (counted, never failed): %d, each classified by the flip that explains it\n", len(values))
	for _, k := range keys {
		fmt.Fprintf(&b, "   %s: %d\n", k, counts[k])
	}
	return b.String()
}

// producerVerdict is one producer's traffic across the round trip.
type producerVerdict struct {
	topic                        string
	acked, sendErrors            int
	betweenSwitches, afterSecond int
}

// checkRoundTrip parses every client log, runs the checker on the group once
// per flip (each flip's windows classify the re-reads around its own fence and
// switch; the missed-record check is the same), checks every producer had
// records acknowledged after each switch and no send error, saves the verdicts
// with each flip's fence duration as checker.txt, and fails on any failure.
func (e *env) checkRoundTrip(t *testing.T, producers map[string]*clientProc, prefixes map[string]int, consumers []*clientProc, flips []flip) {
	t.Helper()
	require.Len(t, flips, 2)
	parseProducer := func(p *clientProc) routeconversion.ProducerLog {
		f, err := os.Open(p.logPath)
		require.NoError(t, err)
		defer func() { _ = f.Close() }()
		pl, err := routeconversion.ParseProducerLog(f)
		require.NoError(t, err)
		return pl
	}
	var cls []routeconversion.ConsumerLog
	for i, c := range consumers {
		f, err := os.Open(c.logPath)
		require.NoError(t, err)
		cl, err := routeconversion.ParseConsumerLog(continuousMembers[i], f)
		_ = f.Close()
		require.NoError(t, err)
		cls = append(cls, cl)
	}

	var report strings.Builder
	report.WriteString("== fence duration per flip (kcp.log, whole seconds: first \"Fenced gateway CR applied\" to \"Route switched to ... and fence removed\")\n")
	for i, f := range flips {
		watched := time.Duration(f.win.SwitchDoneMs-f.win.FenceOnsetMs) * time.Millisecond
		fmt.Fprintf(&report, "   flip %d (%s: %s -> %s): fence %s (applied %s, switch applied %s); the CR watcher saw it for %s\n",
			i+1, f.name, e.domainOf(f.from), e.domainOf(f.to), f.switchApplied.Sub(f.fenceApplied),
			f.fenceApplied.Format(time.TimeOnly), f.switchApplied.Format(time.TimeOnly), watched)
	}

	topic := e.topic(1)
	groupProducer := parseProducer(producers[topic])
	var results []routeconversion.GroupResult
	for i, f := range flips {
		res := routeconversion.Check(routeconversion.CheckInput{
			Group: continuousGroup, Topic: topic, ValuePrefix: fmt.Sprint(prefixes[topic]),
			Producers: []routeconversion.ProducerLog{groupProducer}, Consumers: cls,
			Windows: f.win, Bounds: routeconversion.DefaultBounds(),
		})
		results = append(results, res)
		fmt.Fprintf(&report, "\n-- flip %d (%s), re-reads classified around this flip's fence and switch (the other flip's read as unexplained here)\n%s", i+1, f.name, res.String())
	}
	report.WriteString("\n" + roundTripReReads(results))

	var verdicts []producerVerdict
	report.WriteString("\n== producers (records acknowledged after each switch; any send error fails)\n")
	for _, tp := range e.linkTopics() {
		pl := parseProducer(producers[tp])
		prefix := fmt.Sprint(prefixes[tp]) + "."
		v := producerVerdict{topic: tp}
		for val, rec := range pl.Acked {
			if !strings.HasPrefix(val, prefix) {
				continue
			}
			v.acked++
			switch {
			case rec.TimestampMs > flips[1].win.SwitchDoneMs:
				v.afterSecond++
			case rec.TimestampMs > flips[0].win.SwitchDoneMs && rec.TimestampMs < flips[1].win.FenceOnsetMs:
				v.betweenSwitches++
			}
		}
		for val := range pl.SendErrors {
			if strings.HasPrefix(val, prefix) {
				v.sendErrors++
			}
		}
		verdicts = append(verdicts, v)
		fmt.Fprintf(&report, "   %s: %d acked (%d after switch 1 and before fence 2, %d after switch 2), %d send errors\n",
			tp, v.acked, v.betweenSwitches, v.afterSecond, v.sendErrors)
	}

	t.Logf("\n%s", report.String())
	e.saveReport(t, "checker.txt", report.String())
	for i, r := range results {
		require.Truef(t, r.OK(), "flip %d, group %s: %s", i+1, r.Group, strings.Join(r.Failures, "; "))
	}
	for _, v := range verdicts {
		require.Zerof(t, v.sendErrors, "%s: a producer with unbounded retries must have no send error", v.topic)
		require.Positivef(t, v.betweenSwitches, "%s: no record acknowledged between switch 1 and fence 2", v.topic)
		require.Positivef(t, v.afterSecond, "%s: no record acknowledged after switch 2", v.topic)
	}
}

// TestContinuousClients_RoundTrip: a producer per link topic and a group of 2
// consumers on rs-topic-001 run through the gateway across a flip to the
// destination and a flip back, every kcp run with --lag-threshold 1000. After
// each flip the group is Stable on the side entered and commits there, every
// producer has records acknowledged after each switch, and no acknowledged
// record is missed; re-reads are counted, never failed.
func TestContinuousClients_RoundTrip(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	dir := e.workDir(t)
	topic := e.topic(1)

	props := gatewayConsumerProps(t, dir)
	var consumers []*clientProc
	for _, m := range continuousMembers {
		consumers = append(consumers, e.startConsumer(t, dir, props, continuousGroup, topic, m))
	}
	for _, c := range consumers {
		c.waitForLine(t, `"name":"partitions_assigned"`, 3*time.Minute)
	}
	e.waitGroupMembers(t, sourceSide, continuousGroup, len(continuousMembers), 2*time.Minute)

	// Unique per run: the consumers read from earliest, so records earlier runs
	// left on the topic are told apart by their prefix.
	base := int(time.Now().Unix()%1_000_000) * 10
	producers, prefixes := map[string]*clientProc{}, map[string]int{}
	for i, tp := range e.linkTopics() {
		prefixes[tp] = base + i + 1
		producers[tp] = e.startProducer(t, dir, tp, prefixes[tp])
	}
	for _, p := range producers {
		p.waitForLine(t, `"name":"producer_send_success"`, 2*time.Minute)
	}
	e.snapshot(t, ctx, "before", "BEFORE (expect the route static on the source, every topic writable on the source, the clients running)", nil)
	time.Sleep(warmUp)

	forward := e.runFlip(t, ctx, "forward", sourceSide, destSide)
	e.snapshot(t, ctx, "after-forward", "AFTER the forward flip (expect the route static on the destination, every topic writable on the destination)", nil)
	back := e.runFlip(t, ctx, "back", destSide, sourceSide)
	e.snapshot(t, ctx, "after", "AFTER the flip back (expect the route static on the source, every topic writable on the source)", nil)

	for _, p := range producers {
		p.stop(t)
	}
	time.Sleep(drainFor)
	for _, c := range consumers {
		c.stop(t)
	}
	e.checkRoundTrip(t, producers, prefixes, consumers, []flip{forward, back})
	t.Logf("\nRESULT: clients through the gateway missed nothing across a flip to the destination and back, and wrote after each switch.")
}
