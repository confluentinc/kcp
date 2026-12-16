//go:build e2e

package reversiblestatic

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/confluentinc/kcp/integration-tests/e2ekit"
	routeconversion "github.com/confluentinc/kcp/integration-tests/route-conversion"
	"github.com/confluentinc/kcp/internal/manifest"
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
)

var continuousMembers = []string{"a", "b"}

// flipWatcher polls the gateway CR every 500 ms during one flip and records
// when it first sees kcp's fence on the route and when it first sees the route
// static on the domain entered and unfenced: the checker's windows. The client
// tools log in the same pod's clock.
type flipWatcher struct {
	mu     sync.Mutex
	win    routeconversion.Windows
	cancel context.CancelFunc
	done   chan struct{}
}

func (e *env) startFlipWatcher(ctx context.Context, domain string) *flipWatcher {
	ctx, cancel := context.WithCancel(ctx)
	w := &flipWatcher{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(w.done)
		tick := time.NewTicker(500 * time.Millisecond)
		defer tick.Stop()
		for {
			if raw, err := e.Svc.GetGatewayYAML(ctx, e.Namespace, e.GatewayName); err == nil {
				r := routeconversion.FindRoute(raw, e.RouteName)
				now := time.Now().UnixMilli()
				w.mu.Lock()
				if w.win.FenceOnsetMs == 0 && HasStaticFence(r) {
					w.win.FenceOnsetMs = now
				}
				if w.win.SwitchDoneMs == 0 && routeconversion.StaticOn(r, domain, e.bootstrapID(domain)) && Unfenced(r) {
					w.win.SwitchDoneMs = now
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

func (w *flipWatcher) windows() routeconversion.Windows {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.win
}

func (w *flipWatcher) stop() routeconversion.Windows {
	w.cancel()
	<-w.done
	return w.windows()
}

// runFlip runs a migration that makes every topic writable on to with the
// clients running, checks the world it leaves and that the group is Stable on
// to, lets the clients run on, and returns the watcher's windows. With decl's
// pause set, kcp pauses the link's offset sync for each flip.
func (e *env) runFlip(t *testing.T, ctx context.Context, name, to string, decl *offsetSyncDecl) routeconversion.Windows {
	t.Helper()
	domain := e.domainOf(to)
	mani, id := e.writeManifestWith(t, "continuous-"+name, domain, decl)
	w := e.startFlipWatcher(ctx, domain)
	out, err := e.Execute(t, "kcp-run-"+name+".log", mani, nil, nil, continuousLagThreshold...)
	migration.RequireCompleted(t, out, err, id)
	if decl == nil || !decl.pause {
		require.Contains(t, out, "Offset-sync pause not requested — nothing to pause")
		require.NotContains(t, out, manifest.LinkConfigOffsetSyncEnable+" set to", "without pause kcp must not write the link's offset sync")
		require.NotContains(t, out, manifest.LinkConfigOffsetSyncEnable+" set back to", "without pause kcp must not write the link's offset sync")
	} else {
		require.Contains(t, out, manifest.LinkConfigOffsetSyncEnable+" set to false on")
	}
	require.Eventually(t, func() bool { return w.windows().SwitchDoneMs > 0 }, switchSeenBy, 500*time.Millisecond,
		"the watcher must see the route static on %s and unfenced", domain)
	win := w.stop()
	e.requireWorld(t, ctx, world{to, false, to})
	e.kafka(to).WaitGroupState(t, continuousGroup, "Stable", len(continuousMembers), rejoinWait)
	time.Sleep(runAfterSwitch)
	return win
}

// checkRoundTrip runs the checker on the group once per flip (each flip's
// windows classify the re-reads around its own fence and switch; re-reads are
// never failed), and checks every producer had records acknowledged after each
// switch and no send error.
func (e *env) checkRoundTrip(t *testing.T, producers map[string]*e2ekit.Client, prefixes map[string]int, consumers []*e2ekit.Client, flips []routeconversion.Windows) {
	t.Helper()
	parseProducer := func(p *e2ekit.Client) routeconversion.ProducerLog {
		f, err := os.Open(p.LogPath)
		require.NoError(t, err)
		defer func() { _ = f.Close() }()
		pl, err := routeconversion.ParseProducerLog(f)
		require.NoError(t, err)
		return pl
	}
	var cls []routeconversion.ConsumerLog
	for i, c := range consumers {
		f, err := os.Open(c.LogPath)
		require.NoError(t, err)
		cl, err := routeconversion.ParseConsumerLog(continuousMembers[i], f)
		_ = f.Close()
		require.NoError(t, err)
		cls = append(cls, cl)
	}

	topic := e.topic(1)
	var report strings.Builder
	var results []routeconversion.GroupResult
	for _, win := range flips {
		res := routeconversion.Check(routeconversion.CheckInput{
			Group: continuousGroup, Topic: topic, ValuePrefix: fmt.Sprint(prefixes[topic]),
			Producers: []routeconversion.ProducerLog{parseProducer(producers[topic])}, Consumers: cls,
			Windows: win, Bounds: routeconversion.DefaultBounds(),
		})
		results = append(results, res)
		report.WriteString(res.String())
	}
	e.SaveReport(t, "checker.txt", report.String())
	for i, r := range results {
		require.Truef(t, r.OK(), "flip %d, group %s: %s", i+1, r.Group, strings.Join(r.Failures, "; "))
	}

	for _, tp := range e.linkTopics() {
		pl := parseProducer(producers[tp])
		prefix := fmt.Sprint(prefixes[tp]) + "."
		var betweenSwitches, afterSecond, sendErrors int
		for val, rec := range pl.Acked {
			switch {
			case !strings.HasPrefix(val, prefix):
			case rec.TimestampMs > flips[1].SwitchDoneMs:
				afterSecond++
			case rec.TimestampMs > flips[0].SwitchDoneMs && rec.TimestampMs < flips[1].FenceOnsetMs:
				betweenSwitches++
			}
		}
		for val := range pl.SendErrors {
			if strings.HasPrefix(val, prefix) {
				sendErrors++
			}
		}
		require.Zerof(t, sendErrors, "%s: a producer with unbounded retries must have no send error", tp)
		require.Positivef(t, betweenSwitches, "%s: no record acknowledged between switch 1 and fence 2", tp)
		require.Positivef(t, afterSecond, "%s: no record acknowledged after switch 2", tp)
	}
}

// TestContinuousClients_RoundTrip: a producer per link topic and a group of 2
// consumers on rs-topic-001 run through the gateway across a flip to the
// destination and a flip back, with kcp pausing the link's offset sync for
// each. The group must miss nothing across either flip and the link must end as
// it started.
func TestContinuousClients_RoundTrip(t *testing.T) { roundTrip(t, "", pausedBothEnabled) }

// TestNoPause_ContinuousClients_RoundTrip is the same round trip with offset
// sync on both copies and no consumerOffsetSync declared: kcp never changes the
// link's config, and the reversal's own final offset sync carries the offsets.
func TestNoPause_ContinuousClients_RoundTrip(t *testing.T) { roundTrip(t, "nopause-", nil) }

func roundTrip(t *testing.T, prefix string, decl *offsetSyncDecl) {
	t.Helper()
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	before := e.snapshotLink(t)
	dir := e.WorkDir(t)
	topic := e.topic(1)

	props := e2ekit.GatewayConsumerProps(t, dir, gatewayTruststore)
	var consumers []*e2ekit.Client
	for _, m := range continuousMembers {
		consumers = append(consumers, e2ekit.StartConsumer(t, dir, e.gatewayBootstrap, props, "classic", continuousGroup, topic, m, false))
	}
	for _, c := range consumers {
		c.WaitForLine(t, `"name":"partitions_assigned"`, 3*time.Minute)
	}
	e.kafka(sourceSide).WaitGroupState(t, continuousGroup, "Stable", len(continuousMembers), 2*time.Minute)

	// Unique per run: the consumers read from earliest, so records earlier runs
	// left on the topic are told apart by their prefix.
	base := int(time.Now().Unix()%1_000_000) * 10
	producers, prefixes := map[string]*e2ekit.Client{}, map[string]int{}
	for i, tp := range e.linkTopics() {
		prefixes[tp] = base + i + 1
		producers[tp] = e2ekit.StartProducer(t, dir, e.gatewayBootstrap, gatewayTruststore, tp, prefixes[tp])
	}
	for _, p := range producers {
		p.WaitForLine(t, `"name":"producer_send_success"`, 2*time.Minute)
	}
	time.Sleep(warmUp)

	forward := e.runFlip(t, ctx, prefix+"forward", destSide, decl)
	back := e.runFlip(t, ctx, prefix+"back", sourceSide, decl)

	for _, p := range producers {
		p.Stop(t)
	}
	time.Sleep(drainFor)
	for _, c := range consumers {
		c.Stop(t)
	}
	e.checkRoundTrip(t, producers, prefixes, consumers, []routeconversion.Windows{forward, back})
	e.requireLinkAsBefore(t, before, "after the round trip")
}
