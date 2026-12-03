//go:build e2e

package reversiblestatic

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/IBM/sarama"
	routeconversion "github.com/confluentinc/kcp/integration-tests/route-conversion"
	"github.com/confluentinc/kcp/internal/client"
	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/migration/rs"
	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

// Lines kcp prints that the tests assert on (cmd/migration/cutover/execute,
// internal/services/migration/rs, internal/services/migplan).
const (
	killPointLine     = "kill-point"
	completedLine     = "Migration completed: %s"
	nothingToDoSuffix = " — nothing to do: no topic in it still needs migrating"
	failedDuringLine  = "failed during %s"
)

// stepDescriptions is each rs workflow step's description, as a failed step
// names it in "failed during <description>".
var stepDescriptions = map[string]string{
	rs.EventInitialize:   "initializing reversible static migration",
	rs.EventWaitForLags:  "waiting for mirror lag",
	rs.EventFence:        "fencing route",
	rs.EventVerifyFence:  "verifying fence",
	rs.EventReverse:      "reversing mirror topics",
	rs.EventAwaitSettled: "waiting for the reversal to settle",
	rs.EventSwitch:       "switching route",
}

// noRow is mirrorRow's answer for a copy of the link that has no row for the
// topic: on a never-reversed link the source copy has none.
const noRow = "none"

// offsetSyncInterval is the link's consumer.offset.sync.ms (create-link.py).
const offsetSyncInterval = 5 * time.Second

// rowSettleTimeout bounds a wait for mirror rows. A reversal takes seconds; the
// margin covers one waiting on a group to leave the side it enters.
const rowSettleTimeout = 3 * time.Minute

// reset puts the environment back in the state setup.sh leaves, before every
// test: every link topic writable on the source with an ACTIVE mirror on the
// destination (reversed back and settled where an earlier test left it
// reversed), the route static on the source domain and unfenced with a fresh
// configId hot-reloaded on every pod, and no consumer group on either cluster.
func (e *env) reset(t *testing.T, ctx context.Context) {
	t.Helper()
	e.restoreLink(t, ctx)
	e.replaceRoute(t, ctx, StaticRouteOn(e.liveRoute(t, ctx), e.domains.Source, e.domains.SourceID))
	e.requireStaticOn(t, ctx, e.domains.Source, "after the reset")
	if e.deleteAllGroups(t, sourceSide) > 0 {
		// A sync already reading a source group can re-create it on the
		// destination after the destination's sweep, so the sweep waits out one
		// sync interval.
		time.Sleep(offsetSyncInterval + 2*time.Second)
	}
	e.deleteAllGroups(t, destSide)
	e.requireNoGroups(t, sourceSide)
	e.requireNoGroups(t, destSide)
	t.Logf("RESET: %v writable on the source, route %q static on %s and unfenced, no consumer groups", e.linkTopics(), e.route, e.domains.Source)
}

// restoreLink waits for every link topic's rows to leave any PENDING_ state,
// reverses back on the source copy every topic writable on the destination,
// and waits until every topic is writable on the source again. A topic in any
// other state (writable on both, paused) is not something a reset can repair.
func (e *env) restoreLink(t *testing.T, ctx context.Context) {
	t.Helper()
	settled := func(src, dst map[string]string) bool {
		for _, tp := range e.linkTopics() {
			if pending(rowOf(src, tp)) || pending(rowOf(dst, tp)) {
				return false
			}
		}
		return true
	}
	src, dst := e.pollRows(t, ctx, settled, "every link topic's rows must settle before the reset")

	var back []string
	for _, tp := range e.linkTopics() {
		s, d := rowOf(src, tp), rowOf(dst, tp)
		switch {
		case d == clusterlink.MirrorStatusActive && (s == clusterlink.MirrorStatusStopped || s == noRow):
		case s == clusterlink.MirrorStatusActive && d == clusterlink.MirrorStatusStopped:
			back = append(back, tp)
		default:
			t.Fatalf("%s: source row %s, destination row %s; the reset cannot repair this, so tear down and set up again", tp, s, d)
		}
	}
	if len(back) > 0 {
		resp, err := e.linkSvc.ReverseAndStartMirrorTopics(ctx, e.linkConfig(sourceSide), back)
		require.NoErrorf(t, err, "reverse %v back on the source copy", back)
		require.Emptyf(t, resp.Failed(), "reverse %v back on the source copy", back)
		t.Logf("RESET: reverse-and-start %v on the source copy", back)
	}
	e.pollRows(t, ctx, func(src, dst map[string]string) bool {
		for _, tp := range e.linkTopics() {
			if !writableOn(sourceSide, rowOf(src, tp), rowOf(dst, tp)) {
				return false
			}
		}
		return true
	}, "every link topic must be writable on the source again")
}

func pending(status string) bool { return strings.HasPrefix(status, "PENDING_") }

func rowOf(rows map[string]string, topic string) string {
	if s, ok := rows[topic]; ok {
		return s
	}
	return noRow
}

// writableOn reports whether a topic with these rows is writable on side and
// mirrored, ACTIVE, on the other. On a never-reversed link the source copy has
// no row for a topic writable on the source.
func writableOn(side, src, dst string) bool {
	if side == sourceSide {
		return (src == clusterlink.MirrorStatusStopped || src == noRow) && dst == clusterlink.MirrorStatusActive
	}
	return dst == clusterlink.MirrorStatusStopped && src == clusterlink.MirrorStatusActive
}

// --- Link ---

// linkConfig addresses side's copy of the link over side's REST API: the
// source's needs no credential, the destination's takes the SASL credential
// (pod-spec env) as HTTP basic auth, as in setup.sh.
func (e *env) linkConfig(side string) clusterlink.Config {
	if side == sourceSide {
		return clusterlink.Config{RestEndpoint: e.sourceREST, ClusterID: e.sourceClusterID, LinkName: e.linkName, Auth: clusterlink.NoHeaderAuth{}}
	}
	return clusterlink.Config{RestEndpoint: e.destREST, ClusterID: e.destClusterID, LinkName: e.linkName,
		APIKey: e.saslUser, APISecret: e.saslPassword}
}

// tryRows is side's copy's mirror rows, status by topic, without the
// assertion, for polls.
func (e *env) tryRows(ctx context.Context, side string) (map[string]string, error) {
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

// One-shot row reads retry a failed read this many times, this far apart, so a
// transient link REST 500 does not fail the test.
const (
	rowReadAttempts = 5
	rowReadBackoff  = 2 * time.Second
)

// rows is side's copy's mirror rows, retried a few times on a read error.
func (e *env) rows(t *testing.T, ctx context.Context, side string) map[string]string {
	t.Helper()
	var err error
	for attempt := 1; attempt <= rowReadAttempts; attempt++ {
		var rows map[string]string
		if rows, err = e.tryRows(ctx, side); err == nil {
			return rows
		}
		if attempt < rowReadAttempts {
			t.Logf("list the %s copy's mirror rows (attempt %d/%d) failed, retrying in %s: %v", side, attempt, rowReadAttempts, rowReadBackoff, err)
			time.Sleep(rowReadBackoff)
		}
	}
	require.NoErrorf(t, err, "list the %s copy's mirror rows (%d attempts)", side, rowReadAttempts)
	return nil
}

// mirrorRow is topic's row on side's copy of the link: its mirror_status, or
// "none" when that copy has no row for it.
func (e *env) mirrorRow(t *testing.T, side, topic string) string {
	t.Helper()
	return rowOf(e.rows(t, context.Background(), side), topic)
}

// pollRows reads both copies' rows every 2 s until done accepts them or
// rowSettleTimeout passes, and returns the accepted rows. A read error counts
// as "not yet".
func (e *env) pollRows(t *testing.T, ctx context.Context, done func(src, dst map[string]string) bool, what string) (map[string]string, map[string]string) {
	t.Helper()
	var lastErr error
	var lastSrc, lastDst map[string]string
	deadline := time.Now().Add(rowSettleTimeout)
	for {
		src, err := e.tryRows(ctx, sourceSide)
		var dst map[string]string
		if err == nil {
			dst, err = e.tryRows(ctx, destSide)
		}
		if err != nil {
			lastErr = err
			t.Logf("poll (%s): transient link read error, retrying: %v", what, err)
		} else {
			lastSrc, lastDst = src, dst
			if done(src, dst) {
				return src, dst
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: not reached within %s; last rows source %v, destination %v; last read error: %v", what, rowSettleTimeout, lastSrc, lastDst, lastErr)
		}
		time.Sleep(2 * time.Second)
	}
}

// requireWritableOn asserts every topic is writable on side and mirrored,
// ACTIVE, on the other.
func (e *env) requireWritableOn(t *testing.T, side string, topics ...string) {
	t.Helper()
	ctx := context.Background()
	src, dst := e.rows(t, ctx, sourceSide), e.rows(t, ctx, destSide)
	for _, tp := range topics {
		s, d := rowOf(src, tp), rowOf(dst, tp)
		require.Truef(t, writableOn(side, s, d), "%s must be writable on the %s with an ACTIVE mirror on the other side; source row %s, destination row %s", tp, side, s, d)
	}
}

// --- Gateway ---

// readCR fetches the live Gateway CR as YAML.
func (e *env) readCR(t *testing.T, ctx context.Context) []byte {
	t.Helper()
	raw, err := e.svc.GetGatewayYAML(ctx, e.namespace, e.gateway)
	require.NoError(t, err, "read the gateway CR")
	return raw
}

// readSpec is the live Gateway CR's spec, re-encoded: what a nothing-to-do run
// must leave untouched (status and metadata move on their own).
func (e *env) readSpec(t *testing.T, ctx context.Context) string {
	t.Helper()
	var obj map[string]any
	require.NoError(t, yaml.Unmarshal(e.readCR(t, ctx), &obj))
	spec, err := yaml.Marshal(obj["spec"])
	require.NoError(t, err)
	return string(spec)
}

// liveRoute is the suite's route as the live CR holds it.
func (e *env) liveRoute(t *testing.T, ctx context.Context) map[string]any {
	t.Helper()
	r := routeconversion.FindRoute(e.readCR(t, ctx), e.route)
	require.NotNilf(t, r, "route %q must exist in the gateway CR", e.route)
	return r
}

// replaceRoute writes route as the whole of the suite's route with a fresh
// configId, then waits for the operator to accept it and for every gateway pod
// to report that configId, whether CFK hot-reloads the pods or rolls them.
func (e *env) replaceRoute(t *testing.T, ctx context.Context, route map[string]any) {
	t.Helper()
	id, err := gateway.NewConfigID()
	require.NoError(t, err)
	baseline, err := e.svc.GetGatewayDeploymentGeneration(ctx, e.namespace, e.gateway)
	require.NoError(t, err, "read the gateway deployment generation")
	stored, err := e.svc.PatchGatewayRoute(ctx, e.namespace, e.gateway, gateway.RoutePatch{RouteName: e.route, Value: route}, id, 0)
	require.NoError(t, err, "patch route %q", e.route)
	require.Equal(t, id, stored.ConfigID, "the gateway CR must store the configId sent")
	require.NoError(t, e.svc.WaitForGatewayAccepted(ctx, e.namespace, e.gateway, 2*time.Second, 3*time.Minute),
		"the operator must accept the patched route")
	require.NoError(t, e.svc.WaitForGatewayConfigID(ctx, e.namespace, e.gateway, gateway.ConfigWaitOptions{
		ConfigID: id, PollInterval: time.Second, HotReloadTimeout: 2 * time.Minute,
		BaselineDeploymentGeneration: baseline, RollTimeout: 10 * time.Minute,
	}), "every gateway pod must hot-reload configId %s", id)
}

// crGeneration is the live Gateway CR's metadata.generation.
func (e *env) crGeneration(t *testing.T, ctx context.Context) int64 {
	t.Helper()
	var cr struct {
		Metadata struct {
			Generation *int64 `yaml:"generation"`
		} `yaml:"metadata"`
	}
	require.NoError(t, yaml.Unmarshal(e.readCR(t, ctx), &cr), "parse the gateway CR")
	require.NotNil(t, cr.Metadata.Generation, "the gateway CR must carry metadata.generation")
	return *cr.Metadata.Generation
}

// bumpGatewayGeneration changes the gateway CR's spec out from under kcp, as an
// operator's edit would: it JSON-patches spec.configId to a fresh value, which
// raises metadata.generation. Returns the new generation. The next test's reset
// writes a fresh configId, so nothing needs undoing.
func (e *env) bumpGatewayGeneration(t *testing.T, ctx context.Context) int64 {
	t.Helper()
	before := e.crGeneration(t, ctx)
	cfg, err := gateway.RESTConfig("")
	require.NoError(t, err, "build the in-cluster config")
	dc, err := dynamic.NewForConfig(cfg)
	require.NoError(t, err, "build the dynamic client")
	gvr := schema.GroupVersionResource{Group: gateway.GatewayGroup, Version: gateway.GatewayVersion, Resource: gateway.GatewayResourcePlural}
	value := fmt.Sprintf("e2e-bump-%d", time.Now().UnixNano())
	patch := fmt.Sprintf(`[{"op":"add","path":"/spec/configId","value":%q}]`, value)
	_, err = dc.Resource(gvr).Namespace(e.namespace).Patch(ctx, e.gateway, k8stypes.JSONPatchType, []byte(patch), metav1.PatchOptions{})
	require.NoError(t, err, "patch spec.configId on the gateway CR")
	after := e.crGeneration(t, ctx)
	require.Greaterf(t, after, before, "patching spec.configId must raise metadata.generation (was %d)", before)
	t.Logf("\nGATEWAY CR CHANGED: spec.configId set to %s, metadata.generation %d -> %d", value, before, after)
	return after
}

// fenceByHand puts kcp's fence on the live route, as a run interrupted after
// its fence step would leave it.
func (e *env) fenceByHand(t *testing.T, ctx context.Context) {
	t.Helper()
	e.replaceRoute(t, ctx, WithStaticFence(e.liveRoute(t, ctx)))
	require.True(t, HasStaticFence(e.liveRoute(t, ctx)), "the route must now carry kcp's fence")
}

func (e *env) bootstrapID(domain string) string {
	if domain == e.domains.Source {
		return e.domains.SourceID
	}
	return e.domains.DestID
}

// requireStaticOn asserts the route is static on domain and unfenced.
func (e *env) requireStaticOn(t *testing.T, ctx context.Context, domain, why string) {
	t.Helper()
	r := e.liveRoute(t, ctx)
	require.Truef(t, routeconversion.StaticOn(r, domain, e.bootstrapID(domain)), "%s: the route must be static on %s; mode %v, streamingDomain %v", why, domain, r["mode"], r["streamingDomain"])
	require.Truef(t, Unfenced(r), "%s: the route must be unfenced; fence %v", why, r["fence"])
}

// requireFenced asserts the route is static on domain and carries kcp's fence.
func (e *env) requireFenced(t *testing.T, ctx context.Context, domain, why string) {
	t.Helper()
	r := e.liveRoute(t, ctx)
	require.Truef(t, routeconversion.StaticOn(r, domain, e.bootstrapID(domain)), "%s: the route must be static on %s; mode %v, streamingDomain %v", why, domain, r["mode"], r["streamingDomain"])
	require.Truef(t, HasStaticFence(r), "%s: the route must carry kcp's fence; fence %v", why, r["fence"])
}

// --- Consumer groups ---

func (e *env) bootstrap(side string) string {
	if side == sourceSide {
		return e.sourceBootstrap
	}
	return e.destBootstrap
}

// groupClient is kcp's own consumer-group client for side, closed when the test
// ends.
func (e *env) groupClient(t *testing.T, side string) *client.ConsumerGroupClient {
	t.Helper()
	opt := client.WithUnauthenticatedPlaintextAuth()
	if side == destSide {
		opt = client.WithSASLPlainAuth(e.saslUser, e.saslPassword, "", true)
	}
	gc, err := client.NewConsumerGroupClient([]string{e.bootstrap(side)}, "", opt)
	require.NoErrorf(t, err, "connect a consumer-group client to the %s", side)
	t.Cleanup(func() { _ = gc.Close() })
	return gc
}

// admin is a plain sarama admin for what kcp's client doesn't do: delete
// groups. Closed when the test ends.
func (e *env) admin(t *testing.T, side string) sarama.ClusterAdmin {
	t.Helper()
	cfg := sarama.NewConfig()
	cfg.Version = sarama.V3_8_0_0
	cfg.ClientID = "kcp-reversible-static-e2e"
	if side == destSide {
		cfg.Net.SASL.Enable = true
		cfg.Net.SASL.Mechanism = sarama.SASLTypePlaintext
		cfg.Net.SASL.User = e.saslUser
		cfg.Net.SASL.Password = e.saslPassword
		cfg.Net.TLS.Enable = true
		// The destination's certificate is signed by setup's throwaway CA.
		cfg.Net.TLS.Config = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // test-only cluster
	}
	a, err := sarama.NewClusterAdmin([]string{e.bootstrap(side)}, cfg)
	require.NoErrorf(t, err, "connect an admin client to the %s", side)
	t.Cleanup(func() { _ = a.Close() })
	return a
}

// offsets is one group's committed offsets: topic -> partition -> offset.
type offsets map[string]map[int32]client.CommittedOffset

// seed is a consumer group whose offsets the harness commits directly, with no
// live members.
type seed struct {
	group   string
	offsets offsets
}

// seedGroups commits each seed's offsets on side.
func (e *env) seedGroups(t *testing.T, side string, seeds ...seed) []seed {
	t.Helper()
	gc := e.groupClient(t, side)
	for _, s := range seeds {
		require.NoErrorf(t, gc.CommitGroupOffsets(t.Context(), s.group, s.offsets), "seed group %s on the %s", s.group, side)
	}
	return seeds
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

// groupOffsets reads one group's committed offsets on side, as
// topic -> partition -> offset.
func (e *env) groupOffsets(t *testing.T, side, group string) map[string]map[int32]int64 {
	t.Helper()
	gc := e.groupClient(t, side)
	var got map[string]map[int32]client.CommittedOffset
	err := retryWhileCoordinatorLoads(func() error {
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

// coordinatorLoadWait bounds how long an offset read waits for a group
// coordinator that is moving or still loading __consumer_offsets.
const coordinatorLoadWait = 60 * time.Second

func coordinatorLoading(err error) bool {
	return errors.Is(err, sarama.ErrOffsetsLoadInProgress) ||
		errors.Is(err, sarama.ErrNotCoordinatorForConsumer) ||
		errors.Is(err, sarama.ErrConsumerCoordinatorNotAvailable)
}

func retryWhileCoordinatorLoads(read func() error) error {
	deadline := time.Now().Add(coordinatorLoadWait)
	for {
		err := read()
		if err == nil || !coordinatorLoading(err) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(2 * time.Second)
	}
}

// requireSeedOffsets asserts each seed's committed offsets on side are exactly
// its own.
func (e *env) requireSeedOffsets(t *testing.T, side string, seeds []seed) {
	t.Helper()
	for _, s := range seeds {
		want := map[string]map[int32]int64{}
		for topic, parts := range s.offsets {
			want[topic] = map[int32]int64{}
			for p, c := range parts {
				want[topic][p] = c.Offset
			}
		}
		require.Equalf(t, want, e.groupOffsets(t, side, s.group), "%s's committed offsets on the %s", s.group, side)
	}
}

// requireOffsetsCarried asserts each seed's committed offsets on the side
// entered equal its offsets on the side left. The link's offset sync carries
// them, so the check waits up to a few sync intervals for them to match.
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

// deleteAllGroups deletes every consumer group on side and returns how many it
// found. A group whose members are still leaving is retried until the deadline.
func (e *env) deleteAllGroups(t *testing.T, side string) int {
	t.Helper()
	listing, err := e.groupClient(t, side).ListGroupsAllBrokers(t.Context())
	require.NoErrorf(t, err, "list the %s's groups", side)
	admin := e.admin(t, side)
	deadline := time.Now().Add(90 * time.Second)
	for _, l := range listing {
		for {
			err := admin.DeleteConsumerGroup(l.GroupID)
			if err == nil || errors.Is(err, sarama.ErrGroupIDNotFound) {
				break
			}
			if errors.Is(err, sarama.ErrNonEmptyGroup) && time.Now().Before(deadline) {
				time.Sleep(2 * time.Second)
				continue
			}
			require.NoErrorf(t, err, "delete group %s on the %s", l.GroupID, side)
		}
	}
	return len(listing)
}

// requireNoGroups asserts side has no consumer group.
func (e *env) requireNoGroups(t *testing.T, side string) {
	t.Helper()
	after, err := e.groupClient(t, side).ListGroupsAllBrokers(t.Context())
	require.NoErrorf(t, err, "list the %s's groups", side)
	var left []string
	for _, l := range after {
		left = append(left, l.GroupID)
	}
	sort.Strings(left)
	require.Emptyf(t, left, "every group on the %s must be gone", side)
}

// waitGroupState waits until side lists group in state (for example "Stable"
// or "Empty").
func (e *env) waitGroupState(t *testing.T, side, group, state string, timeout time.Duration) {
	t.Helper()
	gc := e.groupClient(t, side)
	last := "not listed"
	deadline := time.Now().Add(timeout)
	for {
		listing, err := gc.ListGroupsAllBrokers(t.Context())
		if err != nil {
			last = err.Error()
		}
		for _, l := range listing {
			if l.GroupID != group {
				continue
			}
			if strings.EqualFold(l.State, state) {
				t.Logf("group %s is %s on the %s", group, l.State, side)
				return
			}
			last = "listed as " + l.State
		}
		if time.Now().After(deadline) {
			t.Fatalf("group %s must be %s on the %s within %s; last seen: %s", group, state, side, timeout, last)
		}
		time.Sleep(time.Second)
	}
}

// --- Clients ---

// consoleConsumer is a kafka-console-consumer run in the runner pod as a member
// of one group.
type consoleConsumer struct {
	cmd  *exec.Cmd
	done chan struct{}
}

// startConsoleConsumer starts a kafka-console-consumer member of group on topic
// against bootstrap with the client properties at props, logging to
// consumer-<name>.log in dir. It reads from the group's committed offsets and
// commits as it goes. The test's end kills it if it is still running.
func (e *env) startConsoleConsumer(t *testing.T, dir, name, bootstrap, props, group, topic string) *consoleConsumer {
	t.Helper()
	logPath := filepath.Join(dir, "consumer-"+name+".log")
	f, err := os.Create(logPath)
	require.NoError(t, err, "create the consumer log")
	cmd := exec.Command("kafka-console-consumer", "--bootstrap-server", bootstrap, "--consumer.config", props,
		"--topic", topic, "--group", group, "--property", "print.key=true")
	cmd.Env = os.Environ()
	cmd.Stdout, cmd.Stderr = f, f
	if err := cmd.Start(); err != nil {
		_ = f.Close()
		require.NoErrorf(t, err, "start the %s consumer", name)
	}
	c := &consoleConsumer{cmd: cmd, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		_ = f.Close()
		close(c.done)
	}()
	t.Cleanup(func() { c.kill(t) })
	t.Logf("CONSUMER %s started: group %s on %s via %s (log %s)", name, group, topic, bootstrap, logPath)
	return c
}

// stop ends the consumer with SIGTERM: it closes and leaves its group.
func (c *consoleConsumer) stop(t *testing.T) {
	t.Helper()
	c.end(t, syscall.SIGTERM)
}

// kill ends the consumer with SIGKILL: it sends no leave, so its membership
// stays until the session times out.
func (c *consoleConsumer) kill(t *testing.T) {
	t.Helper()
	c.end(t, syscall.SIGKILL)
}

func (c *consoleConsumer) end(t *testing.T, sig syscall.Signal) {
	t.Helper()
	select {
	case <-c.done:
		return
	default:
	}
	_ = c.cmd.Process.Signal(sig)
	select {
	case <-c.done:
	case <-time.After(30 * time.Second):
		_ = c.cmd.Process.Kill()
		<-c.done
	}
}

// destClientConfig writes the properties a Kafka CLI client needs to reach the
// destination directly into dir. The SASL credential is resolved from the pod's
// env and the truststore password from its mounted file when the client starts,
// so neither is on an argv or in the file.
func (e *env) destClientConfig(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "dest-client.properties")
	props := "config.providers=env,file\n" +
		"config.providers.env.class=org.apache.kafka.common.config.provider.EnvVarConfigProvider\n" +
		"config.providers.file.class=org.apache.kafka.common.config.provider.FileConfigProvider\n" +
		"security.protocol=SASL_SSL\nsasl.mechanism=PLAIN\n" +
		"sasl.jaas.config=org.apache.kafka.common.security.plain.PlainLoginModule required " +
		"username=\"${env:KCP_RS_DEST_SASL_USER}\" password=\"${env:KCP_RS_DEST_SASL_PASSWORD}\";\n" +
		"ssl.truststore.location=" + destTruststore + "\n" +
		"ssl.truststore.password=${file:" + destTruststorePasswordFile + ":jksPassword}\n" +
		"ssl.endpoint.identification.algorithm=\n"
	require.NoError(t, os.WriteFile(path, []byte(props), 0o644))
	return path
}

// --- Run outcomes ---

// requireCompleted asserts a run finished the migration in this run (not a
// nothing-to-do re-run).
func requireCompleted(t *testing.T, out string, err error, id string) {
	t.Helper()
	require.NoError(t, err, "the migration must complete")
	require.Contains(t, out, fmt.Sprintf(completedLine, id))
	require.NotContains(t, out, nothingToDoSuffix, "a run with work left must not report nothing to do")
}

// requireNothingToDo asserts a run found the migration already finished.
func requireNothingToDo(t *testing.T, out string, err error, id string) {
	t.Helper()
	require.NoError(t, err, "a re-run of a finished migration must succeed")
	require.Contains(t, out, fmt.Sprintf(completedLine, id)+nothingToDoSuffix)
}

// requireInterrupted asserts a run stopped at its kill point.
func requireInterrupted(t *testing.T, out string, err error) {
	t.Helper()
	require.Error(t, err, "the interrupted run must exit non-zero")
	require.Contains(t, out, killPointLine, "the non-zero exit must be the kill point firing, not a real failure")
}

// requireFailedAt asserts a run exited non-zero with step (an rs event) as the
// step that failed.
func requireFailedAt(t *testing.T, out string, err error, step string) {
	t.Helper()
	desc, ok := stepDescriptions[step]
	require.Truef(t, ok, "%q is not an rs workflow step", step)
	require.Errorf(t, err, "the run must fail at %s", step)
	require.Containsf(t, out, fmt.Sprintf(failedDuringLine, desc), "the failure must be the %s step's", step)
}

// --- Evidence ---

// snapshot saves <name>.md in the test's folder and logs the same picture: the
// route as the live CR holds it, every link topic's row on both copies of the
// link, and the seeds' offsets on both clusters. Returns the rows it recorded.
func (e *env) snapshot(t *testing.T, ctx context.Context, name, title string, seeds []seed) (src, dst map[string]string) {
	t.Helper()
	routeYAML, err := yaml.Marshal(e.liveRoute(t, ctx))
	require.NoError(t, err)
	src, dst = e.rows(t, ctx, sourceSide), e.rows(t, ctx, destSide)

	var md strings.Builder
	fmt.Fprintf(&md, "# %s\n\n`%s` · captured %s\n\n", title, t.Name(), time.Now().UTC().Format(time.RFC3339))
	fmt.Fprintf(&md, "## Gateway route `%s`\n\n```yaml\n%s\n```\n\n", e.route, strings.TrimRight(string(routeYAML), "\n"))
	md.WriteString("## Mirror rows\n\n| Topic | Source copy | Destination copy |\n|---|---|---|\n")
	for _, tp := range e.linkTopics() {
		fmt.Fprintf(&md, "| `%s` | %s | %s |\n", tp, rowOf(src, tp), rowOf(dst, tp))
	}
	md.WriteString("\n## Committed offsets\n\n| Group | Topic | Partition | Source | Destination |\n|---|---|---|---|---|\n")
	for _, s := range seeds {
		so, do := e.groupOffsets(t, sourceSide, s.group), e.groupOffsets(t, destSide, s.group)
		topics := map[string]map[int32]bool{}
		for _, side := range []map[string]map[int32]int64{so, do} {
			for topic, parts := range side {
				if topics[topic] == nil {
					topics[topic] = map[int32]bool{}
				}
				for p := range parts {
					topics[topic][p] = true
				}
			}
		}
		names := make([]string, 0, len(topics))
		for topic := range topics {
			names = append(names, topic)
		}
		sort.Strings(names)
		for _, topic := range names {
			parts := make([]int32, 0, len(topics[topic]))
			for p := range topics[topic] {
				parts = append(parts, p)
			}
			sort.Slice(parts, func(i, j int) bool { return parts[i] < parts[j] })
			for _, p := range parts {
				fmt.Fprintf(&md, "| `%s` | `%s` | %d | %s | %s |\n", s.group, topic, p, offsetCell(so, topic, p), offsetCell(do, topic, p))
			}
		}
	}
	t.Logf("\n===== WORLD STATE: %s\n%s", title, md.String())
	e.saveReport(t, name+".md", md.String())
	return src, dst
}

func offsetCell(o map[string]map[int32]int64, topic string, p int32) string {
	if v, ok := o[topic][p]; ok {
		return fmt.Sprint(v)
	}
	return "-"
}
