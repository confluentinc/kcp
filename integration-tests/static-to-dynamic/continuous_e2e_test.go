//go:build e2e

package statictodynamic

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	routeconversion "github.com/confluentinc/kcp/integration-tests/route-conversion"
	"github.com/stretchr/testify/require"
)

// The continuous-client timings (task brief).
const (
	runBefore = 30 * time.Second // clients run before the conversion
	runAfter  = 60 * time.Second // clients run after kcp returns
	drainFor  = 30 * time.Second // consumers drain after the producer stops
)

// TestContinuousClients_Conversion (AC22): a 2-member classic group and a
// producer on one topic run through the gateway across the conversion (which
// rolls the gateway pods). Every acknowledged record is consumed; nothing
// lands on the destination (a plain topic of the same name is created there,
// so a record routed to it would move its high-water marks); the group's
// committed offsets stay on the source, never move backwards, and none appear
// on the destination. Duplicates are reported, not asserted: a rebalance can
// re-deliver records consumed but not yet committed.
func TestContinuousClients_Conversion(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	before := e.liveRoute(t, ctx)
	dir := e.workDir(t)
	topic := e.topic(1)
	group := "s2d-ct"
	members := []string{"a", "b"}

	e.createDestTopic(t, topic, 3)
	hwmBefore := e.destHWMs(t, topic)

	props := e.gatewayClientProps(t, dir)
	var consumers []*clientProc
	for _, m := range members {
		consumers = append(consumers, e.startConsumer(t, dir, props, group, topic, m))
	}
	for _, c := range consumers {
		c.waitForLine(t, `"name":"partitions_assigned"`, 3*time.Minute)
	}
	e.waitGroupState(t, sourceCluster, group, "Stable", len(members), 2*time.Minute)
	// Unique per run: the consumers read from earliest, so the seeded records
	// (and any an earlier run left) are told apart by their prefix.
	prefix := int(time.Now().Unix()%1_000_000) * 10
	producer := e.startProducer(t, dir, topic, prefix)
	producer.waitForLine(t, `"name":"producer_send_success"`, 2*time.Minute)
	time.Sleep(runBefore)
	srcBefore := e.committedOffsets(t, sourceCluster, group)
	require.NotEmpty(t, srcBefore, "the group must have committed offsets on the source before the conversion")

	mani, id := e.writeManifest(t, "continuous", "")
	out, err := e.execute(t, "kcp-run-1-execute.log", mani)
	requireCompleted(t, out, err, id)
	// Clients must make progress after this instant, not just before it.
	executeDoneMs := time.Now().UnixMilli()
	e.requireCanonicalDynamic(t, ctx, before)

	time.Sleep(runAfter)
	producer.stop(t)
	time.Sleep(drainFor)
	for _, c := range consumers {
		c.stop(t)
	}

	require.Equal(t, hwmBefore, e.destHWMs(t, topic), "no record may land on the destination topic")
	srcAfter := e.committedOffsets(t, sourceCluster, group)
	for tp, parts := range srcBefore {
		for p, o := range parts {
			require.GreaterOrEqualf(t, srcAfter[tp][p].Offset, o.Offset,
				"group %s %s[%d]: the committed offset on the source went backwards (reset)", group, tp, p)
		}
	}
	require.True(t, AnyOffsetAdvanced(committedValues(srcBefore), committedValues(srcAfter)),
		"group %s: no source partition's committed offset advanced past its pre-conversion value; the consumers did not recover", group)
	require.Empty(t, e.committedOffsets(t, destCluster, group), "the group must commit on the source only")
	e.checkDelivery(t, producer, consumers, members, fmt.Sprint(prefix), executeDoneMs)
	t.Logf("\nRESULT: clients through the gateway missed nothing across the conversion, and nothing reached the destination.")
}

// committedValues reduces committed offsets to their numeric values.
func committedValues(o offsets) map[string]map[int32]int64 {
	out := map[string]map[int32]int64{}
	for tp, parts := range o {
		out[tp] = map[int32]int64{}
		for p, c := range parts {
			out[tp][p] = c.Offset
		}
	}
	return out
}

// checkDelivery parses the client logs, fails on any acknowledged record no
// consumer read, fails unless a record acknowledged after executeDoneMs was
// consumed (the clients recovered), and reports duplicates; the verdict is saved as delivery.txt.
func (e *env) checkDelivery(t *testing.T, producer *clientProc, consumers []*clientProc, members []string, prefix string, executeDoneMs int64) {
	t.Helper()
	f, err := os.Open(producer.logPath)
	require.NoError(t, err)
	pl, err := routeconversion.ParseProducerLog(f)
	_ = f.Close()
	require.NoError(t, err)

	consumed := map[string]int{}
	revocations, failedCommits := 0, 0
	for i, c := range consumers {
		f, err := os.Open(c.logPath)
		require.NoError(t, err)
		cl, err := routeconversion.ParseConsumerLog(members[i], f)
		_ = f.Close()
		require.NoError(t, err)
		revocations += cl.Revocations
		failedCommits += cl.FailedCommits
		for _, r := range cl.Records {
			if strings.HasPrefix(r.Value, prefix+".") {
				consumed[r.Value]++
			}
		}
	}
	var missing, dups []string
	for v := range pl.Acked {
		if consumed[v] == 0 {
			missing = append(missing, v)
		}
	}
	for v, n := range consumed {
		if n > 1 {
			dups = append(dups, v)
		}
	}
	sort.Strings(missing)
	sort.Strings(dups)
	verdict := fmt.Sprintf("acked=%d sendErrors=%d consumedUnique=%d missingAcked=%d duplicated=%d revocations=%d failedCommits=%d\n",
		len(pl.Acked), len(pl.SendErrors), len(consumed), len(missing), len(dups), revocations, failedCommits)
	if len(missing) > 0 {
		verdict += fmt.Sprintf("missing: %v\n", missing)
	}
	if len(dups) > 0 {
		verdict += fmt.Sprintf("duplicated (reported, not asserted): %v\n", dups)
	}
	t.Logf("\nDELIVERY ▸ %s", verdict)
	e.saveReport(t, "delivery.txt", verdict)
	require.NotEmpty(t, pl.Acked, "the producer must have records acknowledged")
	require.Emptyf(t, missing, "%d acknowledged record(s) were never consumed", len(missing))
	require.Positivef(t, AckedAndConsumedAfter(pl.Acked, consumed, executeDoneMs),
		"no record acknowledged after the conversion was consumed: the clients did not recover through the converted route")
}
