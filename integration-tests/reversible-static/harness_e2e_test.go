//go:build e2e

package reversiblestatic

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/confluentinc/kcp/integration-tests/e2ekit"
	routeconversion "github.com/confluentinc/kcp/integration-tests/route-conversion"
	"github.com/confluentinc/kcp/internal/client"
	"github.com/confluentinc/kcp/internal/manifest"
	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/require"
)

// noRow is a topic's status on a copy of the link with no row for it: on a
// never-reversed link the source copy has none.
const noRow = "none"

// offsetSyncInterval is the link's consumer.offset.sync.ms (create-link.py).
const offsetSyncInterval = 5 * time.Second

// rowSettleTimeout bounds a wait for mirror rows. A reversal takes seconds; the
// margin covers one waiting on a group to leave the side it enters.
const rowSettleTimeout = 3 * time.Minute

// reset puts the environment back in the state setup.sh leaves, before every
// test: offset sync on with the * filter on both copies of the link, every link
// topic writable on the source with an ACTIVE mirror on the destination, the
// route static on the source domain and unfenced with a fresh configId
// hot-reloaded on every pod, and no consumer group on either cluster.
func (e *env) reset(t *testing.T, ctx context.Context) {
	t.Helper()
	e.restoreOffsetSync(t, ctx)
	e.restoreLink(t, ctx)
	e.ReplaceRoute(t, ctx, StaticRouteOn(e.liveRoute(t, ctx), e.domains.Source, e.domains.SourceID))
	e.requireRoute(t, ctx, sourceSide, false)
	if e.kafka(sourceSide).DeleteAllGroups(t) > 0 {
		// A sync already reading a source group can re-create it on the
		// destination after the destination's sweep, so the sweep waits out one
		// sync interval.
		time.Sleep(offsetSyncInterval + 2*time.Second)
	}
	e.kafka(destSide).DeleteAllGroups(t)
	e.kafka(sourceSide).RequireNoGroups(t)
	e.kafka(destSide).RequireNoGroups(t)
}

// restoreLink waits for every link topic's rows to leave any PENDING_ state,
// reverses back on the source copy every topic writable on the destination,
// and waits until every topic is writable on the source again. A topic in any
// other state (writable on both, paused) is not something a reset can repair.
func (e *env) restoreLink(t *testing.T, ctx context.Context) {
	t.Helper()
	src, dst := e.pollRows(t, e.everyTopic(func(s, d string) bool { return !pending(s) && !pending(d) }),
		"every link topic's rows must settle before the reset")
	var back []string
	for _, tp := range e.linkTopics() {
		s, d := rowOf(src, tp), rowOf(dst, tp)
		switch {
		case writableOn(sourceSide, s, d):
		case writableOn(destSide, s, d):
			back = append(back, tp)
		default:
			t.Fatalf("%s: source row %s, destination row %s; the reset cannot repair this, so tear down and set up again", tp, s, d)
		}
	}
	if len(back) > 0 {
		resp, err := e.linkSvc.ReverseAndStartMirrorTopics(ctx, e.linkConfig(sourceSide), back)
		require.NoErrorf(t, err, "reverse %v back on the source copy", back)
		require.Emptyf(t, resp.Failed(), "reverse %v back on the source copy", back)
	}
	e.pollRows(t, e.everyTopic(func(s, d string) bool { return writableOn(sourceSide, s, d) }),
		"every link topic must be writable on the source again")
}

// restoreOffsetSync turns offset sync back on for any copy a test or a failed
// kcp run left paused, and requires the * filter create-link.py stores on both.
func (e *env) restoreOffsetSync(t *testing.T, ctx context.Context) {
	t.Helper()
	for _, side := range []string{sourceSide, destSide} {
		cfg := e.linkConfigs(t, side)
		require.Emptyf(t, reconcile.GroupFilterProblem(cfg[manifest.LinkConfigOffsetGroupFilters]),
			"the %s copy must still have create-link.py's * filter; tear down and set up again", side)
		if cfg[manifest.LinkConfigOffsetSyncEnable] != "true" {
			e.setOffsetSync(t, ctx, side, true)
		}
	}
}

func (e *env) setOffsetSync(t *testing.T, ctx context.Context, side string, on bool) {
	t.Helper()
	require.NoErrorf(t, e.linkSvc.AlterConfigs(ctx, e.linkConfig(side), []clusterlink.ConfigAlteration{
		{Name: manifest.LinkConfigOffsetSyncEnable, Value: fmt.Sprint(on), Operation: clusterlink.OperationSet},
	}), "set offset sync to %t on the %s copy", on, side)
}

// linkConfigs is side's copy's link configs, name to value.
func (e *env) linkConfigs(t *testing.T, side string) map[string]string {
	t.Helper()
	cfg, err := e.linkSvc.ListConfigs(t.Context(), e.linkConfig(side))
	require.NoErrorf(t, err, "read the %s copy's link configs", side)
	return cfg
}

// linkSnapshot is both copies' link configs.
type linkSnapshot map[string]map[string]string

func (e *env) snapshotLink(t *testing.T) linkSnapshot {
	t.Helper()
	return linkSnapshot{sourceSide: e.linkConfigs(t, sourceSide), destSide: e.linkConfigs(t, destSide)}
}

// requireLinkAsBefore asserts every config on both copies equals before. The
// link applies a config change within a moment of the REST answer, so the read
// is retried for a few seconds.
func (e *env) requireLinkAsBefore(t *testing.T, before linkSnapshot, what string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	now := e.snapshotLink(t)
	for fmt.Sprint(now) != fmt.Sprint(before) && time.Now().Before(deadline) {
		time.Sleep(time.Second)
		now = e.snapshotLink(t)
	}
	require.Equalf(t, before, now, "%s: both copies' link configs must be as before", what)
}

func pending(status string) bool { return strings.HasPrefix(status, "PENDING_") }

func rowOf(rows map[string]string, topic string) string {
	if s, ok := rows[topic]; ok {
		return s
	}
	return noRow
}

// writableOn reports whether a topic with these rows is writable on side and
// mirrored, ACTIVE, on the other.
func writableOn(side, src, dst string) bool {
	if side == sourceSide {
		return (src == clusterlink.MirrorStatusStopped || src == noRow) && dst == clusterlink.MirrorStatusActive
	}
	return dst == clusterlink.MirrorStatusStopped && src == clusterlink.MirrorStatusActive
}

// linkConfig addresses side's copy of the link over side's REST API: the
// source's needs no credential, the destination's takes the SASL credential as
// HTTP basic auth, as in setup.sh.
func (e *env) linkConfig(side string) clusterlink.Config {
	if side == sourceSide {
		return clusterlink.Config{RestEndpoint: e.sourceREST, ClusterID: e.sourceClusterID, LinkName: e.linkName, Auth: clusterlink.NoHeaderAuth{}}
	}
	return clusterlink.Config{RestEndpoint: e.destREST, ClusterID: e.destClusterID, LinkName: e.linkName,
		APIKey: e.saslUser, APISecret: e.saslPassword}
}

// readRows is side's copy's mirror rows, status by topic.
func (e *env) readRows(ctx context.Context, side string) (map[string]string, error) {
	ms, err := e.linkSvc.ListMirrorTopics(ctx, e.linkConfig(side))
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, m := range ms {
		out[m.MirrorTopicName] = m.MirrorStatus
	}
	return out, nil
}

// pollRows reads both copies' rows every 2 s until done accepts them (nil
// accepts the first read) or rowSettleTimeout passes, and returns them. A read
// error, which the link REST API answers now and then, counts as not yet.
func (e *env) pollRows(t *testing.T, done func(src, dst map[string]string) bool, what string) (src, dst map[string]string) {
	t.Helper()
	var lastErr error
	deadline := time.Now().Add(rowSettleTimeout)
	for {
		var err error
		if src, err = e.readRows(t.Context(), sourceSide); err == nil {
			dst, err = e.readRows(t.Context(), destSide)
		}
		if err != nil {
			lastErr = err
		} else if done == nil || done(src, dst) {
			return src, dst
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: not reached within %s; last rows source %v, destination %v; last read error: %v", what, rowSettleTimeout, src, dst, lastErr)
		}
		time.Sleep(2 * time.Second)
	}
}

// everyTopic accepts rows when ok holds for every link topic's pair of rows.
func (e *env) everyTopic(ok func(src, dst string) bool) func(src, dst map[string]string) bool {
	return func(src, dst map[string]string) bool {
		for _, tp := range e.linkTopics() {
			if !ok(rowOf(src, tp), rowOf(dst, tp)) {
				return false
			}
		}
		return true
	}
}

// requireWritableOn asserts every topic is writable on side and mirrored,
// ACTIVE, on the other.
func (e *env) requireWritableOn(t *testing.T, side string, topics ...string) {
	t.Helper()
	src, dst := e.pollRows(t, nil, "read the mirror rows")
	for _, tp := range topics {
		s, d := rowOf(src, tp), rowOf(dst, tp)
		require.Truef(t, writableOn(side, s, d), "%s must be writable on the %s with an ACTIVE mirror on the other side; source row %s, destination row %s", tp, side, s, d)
	}
}

// requireWritableOnDest asserts every topic is writable on the destination and
// read-only on the source, which is an ACTIVE mirror or still becoming one.
func (e *env) requireWritableOnDest(t *testing.T, topics ...string) {
	t.Helper()
	src, dst := e.pollRows(t, nil, "read the mirror rows")
	for _, tp := range topics {
		s, d := rowOf(src, tp), rowOf(dst, tp)
		require.Truef(t, d == clusterlink.MirrorStatusStopped && (s == clusterlink.MirrorStatusActive || s == clusterlink.MirrorStatusPendingMirror),
			"%s must be writable on the destination with the source ACTIVE or PENDING_MIRROR; source row %s, destination row %s", tp, s, d)
	}
}

// awaitMirrorsBack waits until the source is an ACTIVE mirror of every topic
// writable on the destination: until then the link cannot reverse them back.
func (e *env) awaitMirrorsBack(t *testing.T) {
	t.Helper()
	e.pollRows(t, e.everyTopic(func(s, d string) bool { return writableOn(destSide, s, d) }),
		"the source must become an ACTIVE mirror of every topic")
}

// requireReversingOntoDest asserts every topic has left the source: its rows
// are mid-reversal, or it is already writable on the destination.
func (e *env) requireReversingOntoDest(t *testing.T, topics ...string) {
	t.Helper()
	src, dst := e.pollRows(t, nil, "read the mirror rows")
	for _, tp := range topics {
		s, d := rowOf(src, tp), rowOf(dst, tp)
		require.Falsef(t, writableOn(sourceSide, s, d), "%s must no longer be writable on the source; source row %s, destination row %s", tp, s, d)
		require.Truef(t, writableOn(destSide, s, d) || pending(s) || pending(d),
			"%s must be reversing toward or writable on the destination; source row %s, destination row %s", tp, s, d)
	}
}

func (e *env) liveRoute(t *testing.T, ctx context.Context) map[string]any {
	t.Helper()
	r := routeconversion.FindRoute(e.ReadCR(t, ctx), e.RouteName)
	require.NotNilf(t, r, "route %q must exist in the gateway CR", e.RouteName)
	return r
}

// requireRoute asserts the route is static on side's domain and carries kcp's
// fence, or none.
func (e *env) requireRoute(t *testing.T, ctx context.Context, side string, fenced bool) {
	t.Helper()
	r, domain := e.liveRoute(t, ctx), e.domainOf(side)
	require.Truef(t, routeconversion.StaticOn(r, domain, e.bootstrapID(domain)), "the route must be static on %s; mode %v, streamingDomain %v", domain, r["mode"], r["streamingDomain"])
	if fenced {
		require.Truef(t, HasStaticFence(r), "the route must carry kcp's fence; fence %v", r["fence"])
	} else {
		require.Truef(t, Unfenced(r), "the route must be unfenced; fence %v", r["fence"])
	}
}

// reversing is world.topicsOn for topics moving from the source onto the
// destination.
const reversing = "reversing"

// writableOnDest is world.topicsOn for topics writable on the destination
// whose source copy may still be becoming a mirror: kcp switches once the
// destination is writable and only then waits for the mirrors back.
const writableOnDest = "writable on the destination"

// world is where a run leaves things: the route static on routeOn's domain,
// fenced or not, and every link topic writable on topicsOn (or reversing).
type world struct {
	routeOn  string
	fenced   bool
	topicsOn string
}

func (e *env) requireWorld(t *testing.T, ctx context.Context, w world) {
	t.Helper()
	e.requireRoute(t, ctx, w.routeOn, w.fenced)
	switch w.topicsOn {
	case reversing:
		e.requireReversingOntoDest(t, e.linkTopics()...)
		return
	case writableOnDest:
		e.requireWritableOnDest(t, e.linkTopics()...)
		return
	}
	e.requireWritableOn(t, w.topicsOn, e.linkTopics()...)
}

// requireEndState asserts the end state of a forward flip: the route static on
// the destination and unfenced, every topic writable there, and the seeds'
// offsets carried there.
func (e *env) requireEndState(t *testing.T, ctx context.Context, seeds []seed) {
	t.Helper()
	e.requireWorld(t, ctx, world{destSide, false, destSide})
	e.requireOffsetsCarried(t, destSide, sourceSide, seeds)
}

// logWorld logs the route and both copies' rows, without failing on a read error.
func (e *env) logWorld(t *testing.T) {
	ctx := context.Background()
	var b strings.Builder
	if raw, err := e.Svc.GetGatewayYAML(ctx, e.Namespace, e.GatewayName); err != nil {
		fmt.Fprintf(&b, "gateway CR: %v\n", err)
	} else {
		y, _ := yaml.Marshal(routeconversion.FindRoute(raw, e.RouteName))
		fmt.Fprintf(&b, "route %s:\n%s\n", e.RouteName, y)
	}
	for _, side := range []string{sourceSide, destSide} {
		rows, err := e.readRows(ctx, side)
		fmt.Fprintf(&b, "%s copy's mirror rows: %v (read error: %v)\n", side, rows, err)
	}
	t.Logf("\n===== WORLD AT FAILURE\n%s", b.String())
}

// offsets is one group's committed offsets: topic -> partition -> offset.
type offsets map[string]map[int32]client.CommittedOffset

// seed is a consumer group whose offsets the harness commits directly, with no
// live members.
type seed struct {
	group   string
	offsets offsets
}

func (e *env) seedGroups(t *testing.T, side string, seeds ...seed) []seed {
	t.Helper()
	gc := e.kafka(side).GroupClient(t)
	for _, s := range seeds {
		require.NoErrorf(t, gc.CommitGroupOffsets(t.Context(), s.group, s.offsets), "seed group %s on the %s", s.group, side)
	}
	// The link carries offsets, and kcp pauses its sync at the fence with no
	// drain, so a seed must reach the other side before a run starts.
	other := destSide
	if side == destSide {
		other = sourceSide
	}
	for _, s := range seeds {
		want := s.committed()
		require.Eventuallyf(t, func() bool { return fmt.Sprint(e.groupOffsets(t, other, s.group)) == fmt.Sprint(want) },
			6*offsetSyncInterval, time.Second, "the link must carry seed %s from the %s to the %s", s.group, side, other)
	}
	return seeds
}

// committed is the seed's offsets as groupOffsets reads them back.
func (s seed) committed() map[string]map[int32]int64 {
	want := map[string]map[int32]int64{}
	for topic, parts := range s.offsets {
		want[topic] = map[int32]int64{}
		for p, c := range parts {
			want[topic][p] = c.Offset
		}
	}
	return want
}

// defaultSeeds are two groups on link topics: one on rs-topic-001's three
// partitions, one on rs-topic-003, each offset base+n. The offsets sit below
// the records setup.sh wrote to every partition for any base below 50.
func (e *env) defaultSeeds(prefix string, base int64) []seed {
	return []seed{
		{group: prefix + "-a", offsets: offsets{e.topic(1): {
			0: {Offset: base + 3}, 1: {Offset: base + 4}, 2: {Offset: base + 5},
		}}},
		{group: prefix + "-b", offsets: offsets{e.topic(3): {0: {Offset: base + 7}}}},
	}
}

// groupOffsets reads one group's committed offsets on side.
func (e *env) groupOffsets(t *testing.T, side, group string) map[string]map[int32]int64 {
	t.Helper()
	gc := e.kafka(side).GroupClient(t)
	var got map[string]map[int32]client.CommittedOffset
	err := e2ekit.RetryWhileCoordinatorLoads(func() error {
		var err error
		got, err = gc.CommittedOffsets(t.Context(), group)
		return err
	})
	require.NoErrorf(t, err, "read %s's offsets on the %s", group, side)
	out := map[string]map[int32]int64{}
	for topic, parts := range got {
		out[topic] = map[int32]int64{}
		for p, c := range parts {
			out[topic][p] = c.Offset
		}
	}
	return out
}

// requireSeedOffsets asserts each seed's committed offsets on side are exactly
// its own.
func (e *env) requireSeedOffsets(t *testing.T, side string, seeds []seed) {
	t.Helper()
	for _, s := range seeds {
		require.Equalf(t, s.committed(), e.groupOffsets(t, side, s.group), "%s's committed offsets on the %s", s.group, side)
	}
}

// requireOffsetsCarried asserts each seed's committed offsets on the side
// entered equal its offsets on the side left. The link carried them before
// the fence (seedGroups waits for that); the check still waits up to a few
// sync intervals, because a restored sync can briefly move them.
func (e *env) requireOffsetsCarried(t *testing.T, entered, left string, seeds []seed) {
	t.Helper()
	for _, s := range seeds {
		want := e.groupOffsets(t, left, s.group)
		require.NotEmptyf(t, want, "%s must have offsets on the %s", s.group, left)
		var got map[string]map[int32]int64
		deadline := time.Now().Add(30 * time.Second)
		for {
			got = e.groupOffsets(t, entered, s.group)
			if fmt.Sprint(got) == fmt.Sprint(want) || time.Now().After(deadline) {
				break
			}
			time.Sleep(2 * time.Second)
		}
		require.Equalf(t, want, got, "%s's committed offsets on the %s (entered) must equal those on the %s (left)", s.group, entered, left)
	}
}
