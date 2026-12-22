//go:build e2e

package statictodynamic

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/IBM/sarama"
	"github.com/confluentinc/kcp/integration-tests/lib"
	"github.com/confluentinc/kcp/internal/client"
	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/migration/killpoint"
	"github.com/confluentinc/kcp/internal/services/migration/s2d"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

// The harness for the destination-coordination tests (coordination_e2e_test.go,
// lifecycle_e2e_test.go, positions_e2e_test.go): the kcp seams, the three
// manifests of a migration's lifecycle on one route (staticToDynamicConversion
// with consumerGroupCoordination: destination, dynamicMigration,
// dynamicToStaticConversion), clients through the gateway and directly on the
// destination, and the cluster-side reads the assertions rely on.

// Lines kcp prints that the destination-coordination tests assert on
// (internal/services/migration/s2d, d2s and tbm, groupsync,
// cmd/migration/cutover/execute, internal/services/migplan/reconcile).
const (
	killPointLine        = "kill-point"
	fenceHeader          = "Fencing route..."
	verifyHeader         = "Verifying fence..."
	syncHeader           = "Syncing committed offsets..."
	convertHeader        = "Converting route to dynamic..."
	switchHeader         = "Switching route to static..."
	syncedLine           = "Synced %d committed offset(s) for %d consumer group(s) to the destination"
	syncedPrefix         = "Synced "
	gatewayUnfencedLine  = "Gateway unfenced — traffic restored to pre-fence state"
	syncFailedRollback   = "Syncing committed offsets failed — attempting to remove the fence"
	liveMembersError     = "consumer group %s has live members on the destination; stop them, then rerun"
	offLinkRefusal       = "have committed offsets on topics that are not mirrored on the cluster link"
	migrationCompleted   = "Migration completed: %s"
	directSwitchRestore  = "the static route reached the Gateway CR but was not confirmed on every Gateway pod — restoring the dynamic route"
	directRestored       = "Dynamic route restored — traffic unchanged, consumer groups still coordinate on the destination"
	directRestoreFailed  = "additionally, restoring the dynamic route failed"
	destCoordinationLine = "consumerGroupCoordination: destination"
)

// In-pod paths s2d-runner.yaml mounts for a client that talks to the
// destination directly.
const (
	destTruststore         = "/etc/s2d-dest-tls/truststore.jks"
	destTruststorePassword = "/etc/s2d-dest-tls/jksPassword.txt"
)

// Client timings for the destination-coordination tests.
const (
	// rejoinWait bounds how long a group takes to be Stable on its new
	// coordinator after the convert: a member whose first JoinGroup a rolling
	// pod loses retries after max.poll.interval.ms + 5s (65s).
	rejoinWait = 2 * time.Minute
	// advanceFor is the least time the clients run between two committed
	// offset reads that must show progress.
	advanceFor = 20 * time.Second
	// posMaxPollRecords is the consumers' max.poll.records: the manual-commit
	// group's re-read bound per member, and small enough that the bound means
	// something against a few hundred records per partition.
	posMaxPollRecords = 50
	// autoCommitInterval is the auto-commit group's auto.commit.interval.ms.
	autoCommitInterval = 5 * time.Second
	// minDetect is the shortest detectUnroutedCommitsDuration a manifest
	// accepts. The client tests set it so verify_fence waits that long with the
	// fence up, which also lets each mirror catch up with its source before
	// sync_offsets reads the destination's high-water marks (a committed offset
	// past them refuses the whole sync).
	minDetect = 10 * time.Second
)

// --- kcp seams (killpoint) ---

// seam is one or more test-only switches (killpoint) set on a single kcp run.
type seam struct {
	env    []string // NAME=value, one per switch
	effect string
}

// cancelAfter stops a run right after the named FSM state, as an abrupt exit would.
func cancelAfter(state string) *seam {
	return &seam{env: []string{killpoint.EnvVar + "=" + state}, effect: "simulated abrupt exit"}
}

// heldAt holds a run after the named FSM state: kcp creates release+".held"
// on reaching it and waits until release exists.
func heldAt(state, release string) *seam {
	return &seam{
		env:    []string{killpoint.HoldEnvVar + "=" + state, killpoint.HoldFileEnvVar + "=" + release},
		effect: "holds after " + state + " until released",
	}
}

// holdTimeout bounds executeHeldAt's wait for kcp to reach its hold point.
const holdTimeout = 8 * time.Minute

// executeWith runs `kcp migration cutover execute --migration-yaml manifest`
// (plus extra flags) with s (nil for none) and onLine (nil for none).
func (e *env) executeWith(t *testing.T, report, manifest string, s *seam, onLine func(string), extra ...string) (string, error) {
	t.Helper()
	args := append([]string{"migration", "cutover", "execute", "--migration-yaml", manifest}, extra...)
	return e.runKCPWith(t, report, s, onLine, args...)
}

// executeHeldAt runs execute held after state: once kcp reaches it, whileHeld
// runs against the live world, then kcp is released and runs on. onLine sees
// every output line (nil for none). Returns kcp's output and process error.
func (e *env) executeHeldAt(t *testing.T, report, manifest, state string, whileHeld func(), onLine func(string), extra ...string) (string, error) {
	t.Helper()
	release := filepath.Join(t.TempDir(), "release")
	held := release + ".held"
	releaseKCP := func() {
		if f, err := os.OpenFile(release, os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			_ = f.Close()
		}
	}
	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	received := false
	// Registered before kcp starts, so a failed require below never leaves kcp
	// blocked until the execute timeout, and the kcp goroutine (which logs
	// through t) never outlives the test.
	t.Cleanup(func() {
		releaseKCP()
		if received {
			return
		}
		select {
		case <-done:
		case <-time.After(executeTimeout):
		}
	})
	go func() {
		out, err := e.executeWith(t, report, manifest, heldAt(state, release), onLine, extra...)
		done <- result{out, err}
	}()

	deadline := time.Now().Add(holdTimeout)
	for {
		if _, err := os.Stat(held); err == nil {
			break
		}
		require.Falsef(t, time.Now().After(deadline), "kcp must reach its hold point after %q within %s", state, holdTimeout)
		select {
		case r := <-done:
			received = true
			require.FailNowf(t, "kcp exited before its hold point",
				"kcp must reach its hold point after %q, but exited first (error: %v). Output:\n%s", state, r.err, r.out)
		case <-time.After(500 * time.Millisecond):
		}
	}
	t.Logf("\nKCP HELD ▸ paused after %q", state)
	if whileHeld != nil {
		whileHeld()
	}
	releaseKCP()
	t.Logf("\nKCP RELEASED ▸ the run continues from %q", state)
	select {
	case r := <-done:
		received = true
		return r.out, r.err
	case <-time.After(executeTimeout + time.Minute):
		t.Fatalf("the held kcp run did not return within %s of its release", executeTimeout+time.Minute)
		return "", nil
	}
}

// lineTimes records when kcp first printed each of a set of lines, in Unix
// ms (the clock the client tools log in). Its onLine runs on kcp's output
// reader goroutine.
type lineTimes struct {
	mu   sync.Mutex
	want []string
	seen map[string]int64
}

func newLineTimes(want ...string) *lineTimes {
	return &lineTimes{want: want, seen: map[string]int64{}}
}

func (l *lineTimes) onLine(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, w := range l.want {
		if _, ok := l.seen[w]; !ok && strings.Contains(line, w) {
			l.seen[w] = time.Now().UnixMilli()
		}
	}
}

// at is when kcp first printed w; 0 if it never did.
func (l *lineTimes) at(w string) int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.seen[w]
}

// --- Manifests ---

// writeDestManifest writes a staticToDynamicConversion manifest declaring
// consumerGroupCoordination: destination, with the section's policies block
// verbatim ("" for none).
func (e *env) writeDestManifest(t *testing.T, name, policies string) (path, id string) {
	t.Helper()
	return e.writeManifest(t, name, "    "+destCoordinationLine+"\n"+policies)
}

// detectPolicies is a policies block with the shortest unrouted-commit window.
func detectPolicies() string {
	return fmt.Sprintf("    policies:\n      detectUnroutedCommitsDuration: %s\n", minDetect)
}

// writeD2SManifest writes a dynamicToStaticConversion manifest for the suite's
// route, with the section's policies block verbatim ("" for none).
func (e *env) writeD2SManifest(t *testing.T, name, policies string) (path, id string) {
	t.Helper()
	id = "s2d-" + name
	manifest := e.manifestHead(id) + fmt.Sprintf(`  dynamicToStaticConversion:
    route:
      name: %q
      targetStreamingDomain: %q
%s`, e.route, e.domains.Dest, policies)
	return e.saveManifest(t, id, manifest)
}

// --- Route assertions ---

// requireDestCoordinated asserts the live route is the starting dynamic route
// of a destination-mode conversion (every topic on the source, coordination on
// the destination, no fence) and kept the keys the conversion does not own.
func (e *env) requireDestCoordinated(t *testing.T, ctx context.Context, before map[string]any) {
	t.Helper()
	live := e.liveRoute(t, ctx)
	require.Empty(t, CanonicalDynamicProblemsOn(live, e.domains, e.domains.Dest),
		"the route must be kcp's starting dynamic route with coordination on the destination")
	require.Equal(t, e.domains.Dest, CoordinationGroup(live), "coordination.group must be the target domain")
	for _, k := range []string{"endpoint", "brokerIdentificationStrategy", "security"} {
		require.Truef(t, jsonEqual(before[k], live[k]), "the conversion must keep the route's %s (was %v, now %v)", k, before[k], live[k])
	}
}

// requireStaticOnDest asserts the live route is static on the destination
// with no fence.
func (e *env) requireStaticOnDest(t *testing.T, ctx context.Context, why string) {
	t.Helper()
	live := e.liveRoute(t, ctx)
	require.Truef(t, StaticOn(live, e.domains.Dest, e.domains.DestID), "%s: the route must be static on the destination, got %v", why, live)
	require.Falsef(t, RouteFenced(live), "%s: the route must carry no route-level fence", why)
	require.Falsef(t, hasAnyFencing(live), "%s: the route must carry no rules.fencing entry", why)
}

// hasAnyFencing reports whether r carries any blocking rules.fencing entry.
func hasAnyFencing(r map[string]any) bool {
	rules, _ := r["rules"].(map[string]any)
	fencing, _ := rules["fencing"].([]any)
	for _, f := range fencing {
		if m, _ := f.(map[string]any); m["blocked"] == true {
			return true
		}
	}
	return false
}

// destCoordProbe is the watcher probe of a destination-mode conversion: the
// fence is kcp's route-level fence on the static route; the switch is the
// route dynamic with coordination on the destination.
func (e *env) destCoordProbe(ctx context.Context) (bool, bool, error) {
	raw, err := e.svc.GetGatewayYAML(ctx, e.namespace, e.gateway)
	if err != nil {
		return false, false, err
	}
	r := FindRoute(raw, e.route)
	switched := r != nil && r["mode"] == "dynamic" && CoordinationGroup(r) == e.domains.Dest
	return RouteFenced(r), switched, nil
}

// tbmProbe is the watcher probe of a topic-based migration batch over topics:
// the fence is a rules.fencing entry blocking any of them; the switch is
// every one of them routed to the destination.
func (e *env) tbmProbe(topics ...string) lib.Probe {
	return func(ctx context.Context) (bool, bool, error) {
		raw, err := e.svc.GetGatewayYAML(ctx, e.namespace, e.gateway)
		if err != nil {
			return false, false, err
		}
		r := FindRoute(raw, e.route)
		fenced, switched := false, len(topics) > 0
		for _, tp := range topics {
			fenced = fenced || TopicFenced(r, tp)
			switched = switched && RoutedTo(r, tp) == e.domains.Dest
		}
		return fenced, switched, nil
	}
}

// d2sProbe is the watcher probe of a dynamic-to-static switch: the fence is
// any blocking fence on the route (a direct switch must never show one); the
// switch is the route static on the destination.
func (e *env) d2sProbe(ctx context.Context) (bool, bool, error) {
	raw, err := e.svc.GetGatewayYAML(ctx, e.namespace, e.gateway)
	if err != nil {
		return false, false, err
	}
	r := FindRoute(raw, e.route)
	return RouteFenced(r) || hasAnyFencing(r), StaticOn(r, e.domains.Dest, e.domains.DestID), nil
}

// gatewayPodUIDs lists the gateway pods' UIDs.
func (e *env) gatewayPodUIDs(t *testing.T, ctx context.Context) map[k8stypes.UID]bool {
	t.Helper()
	pods, err := kubeClient(t).CoreV1().Pods(e.namespace).List(ctx, metav1.ListOptions{LabelSelector: "app=" + e.gateway})
	require.NoError(t, err, "list the gateway pods")
	out := map[k8stypes.UID]bool{}
	for _, p := range pods.Items {
		out[p.UID] = true
	}
	return out
}

// --- Cluster-side reads and writes ---

// committedValuesOn reads one group's committed offsets on c as plain values.
func (e *env) committedValuesOn(t *testing.T, c cluster, group string) map[string]map[int32]int64 {
	t.Helper()
	return committedValues(e.committedOffsets(t, c, group))
}

// seedGroup commits group's offsets on c directly: a group with no members.
func (e *env) seedGroup(t *testing.T, c cluster, group string, o offsets) {
	t.Helper()
	require.NoErrorf(t, e.groupClient(t, c).CommitGroupOffsets(t.Context(), group, o), "seed group %s on the %s", group, c)
}

// hwms reads topic's high-water mark per partition on c.
func (e *env) hwms(t *testing.T, c cluster, topic string) map[int32]int64 {
	t.Helper()
	if c == destCluster {
		return e.destHWMs(t, topic)
	}
	sc, err := sarama.NewClient([]string{e.sourceBootstrap}, e.saramaConfig(sourceCluster))
	require.NoError(t, err, "connect a client to the source")
	defer func() { _ = sc.Close() }()
	require.NoError(t, sc.RefreshMetadata(topic), "read %s's metadata on the source", topic)
	parts, err := sc.Partitions(topic)
	require.NoError(t, err)
	out := map[int32]int64{}
	for _, p := range parts {
		o, err := sc.GetOffset(topic, p, sarama.OffsetNewest)
		require.NoErrorf(t, err, "read %s[%d]'s high-water mark on the source", topic, p)
		out[p] = o
	}
	return out
}

// findValue scans every partition of topic on c, from its log start to its
// high-water mark, for a record whose value is value.
func (e *env) findValue(t *testing.T, c cluster, topic, value string) (partition int32, offset int64, found bool) {
	t.Helper()
	sc, err := sarama.NewClient([]string{e.bootstrap(c)}, e.saramaConfig(c))
	require.NoErrorf(t, err, "connect a client to the %s", c)
	defer func() { _ = sc.Close() }()
	consumer, err := sarama.NewConsumerFromClient(sc)
	require.NoError(t, err)
	defer func() { _ = consumer.Close() }()
	require.NoError(t, sc.RefreshMetadata(topic))
	parts, err := sc.Partitions(topic)
	require.NoErrorf(t, err, "list %s's partitions on the %s", topic, c)
	for _, p := range parts {
		start, err := sc.GetOffset(topic, p, sarama.OffsetOldest)
		require.NoError(t, err)
		end, err := sc.GetOffset(topic, p, sarama.OffsetNewest)
		require.NoError(t, err)
		if end <= start {
			continue
		}
		pc, err := consumer.ConsumePartition(topic, p, start)
		require.NoErrorf(t, err, "read %s[%d] on the %s", topic, p, c)
		deadline := time.After(time.Minute)
	scan:
		for {
			select {
			case m := <-pc.Messages():
				if string(m.Value) == value {
					_ = pc.Close()
					return p, m.Offset, true
				}
				if m.Offset >= end-1 {
					break scan
				}
			case <-deadline:
				_ = pc.Close()
				t.Fatalf("reading %s[%d] on the %s to its high-water mark %d timed out", topic, p, c, end)
			}
		}
		_ = pc.Close()
	}
	return 0, 0, false
}

// memberIDs is the member ids of group on c (classic DescribeGroups). A member
// keeps its id across a rebalance it stays in; one the coordinator forgot
// (UNKNOWN_MEMBER_ID) rejoins with a new id. Kafka's DescribeGroups reports no
// generation, so the ids are the harness's rejoin signal.
func (e *env) memberIDs(t *testing.T, c cluster, group string) []string {
	t.Helper()
	ds, err := e.groupClient(t, c).DescribeGroups([]string{group})
	require.NoErrorf(t, err, "describe %s on the %s", group, c)
	var ids []string
	for _, d := range ds {
		for id := range d.Members {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// mirrorStatus is topic's mirror status on the link ("" when not a mirror).
func (e *env) mirrorStatus(t *testing.T, ctx context.Context, topic string) string {
	t.Helper()
	ms, err := e.linkSvc.ListMirrorTopics(ctx, e.linkConfig())
	require.NoError(t, err, "list the link's mirrors")
	for _, m := range ms {
		if m.MirrorTopicName == topic {
			return m.MirrorStatus
		}
	}
	return ""
}

// destClientProps writes the config for a client that talks to the
// destination directly (SASL_SSL PLAIN, the destination's truststore) to a
// temp dir, never the report folder (run.sh copies the reports out), and
// returns its path.
func (e *env) destClientProps(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(destTruststorePassword)
	require.NoError(t, err, "read the destination truststore password (s2d-runner.yaml mounts destination-kafka-tls)")
	pw := strings.TrimSpace(string(raw))
	if i := strings.Index(pw, "="); i >= 0 { // CFK writes jksPassword=<password>
		pw = pw[i+1:]
	}
	props := fmt.Sprintf("security.protocol=SASL_SSL\nsasl.mechanism=PLAIN\n"+
		"sasl.jaas.config=org.apache.kafka.common.security.plain.PlainLoginModule required username=\"%s\" password=\"%s\";\n"+
		"ssl.truststore.location=%s\nssl.truststore.password=%s\nssl.endpoint.identification.algorithm=\n",
		e.saslUser, e.saslPassword, destTruststore, pw)
	path := filepath.Join(t.TempDir(), "dest-client.properties")
	require.NoError(t, os.WriteFile(path, []byte(props), 0o600))
	return path
}

// --- Clients through the gateway ---

// posProps writes the gateway consumers' config for the position tests: the
// suite's TLS and rebalance bounds, a small max.poll.records (the re-read
// bound) and an explicit auto-commit interval.
func (e *env) posProps(t *testing.T, dir string) string {
	t.Helper()
	props := fmt.Sprintf("security.protocol=SSL\nssl.truststore.location=%s\nssl.truststore.password=%s\n"+
		"max.poll.interval.ms=60000\nsession.timeout.ms=30000\nmax.poll.records=%d\nauto.commit.interval.ms=%d\n",
		gatewayTruststore, gatewayTruststorePassword, posMaxPollRecords, autoCommitInterval.Milliseconds())
	path := filepath.Join(dir, "pos-client.properties")
	require.NoError(t, os.WriteFile(path, []byte(props), 0o600))
	return path
}

// startPosConsumer runs a classic kafka-verifiable-consumer member of group on
// topic at bootstrap with props, reading from the earliest offset when the
// group has none, committing after every batch (or auto-committing), and
// logging every record.
func startPosConsumer(t *testing.T, dir, bootstrap, props, group, topic, member string, autoCommit bool) *clientProc {
	t.Helper()
	args := []string{"--bootstrap-server", bootstrap, "--consumer.config", props, "--group-protocol", "classic",
		"--group-id", group, "--topic", topic, "--reset-policy", "earliest", "--verbose"}
	if autoCommit {
		args = append(args, "--enable-autocommit")
	}
	return startClient(t, dir, "consumer-"+group+"-"+member, "kafka-verifiable-consumer", args...)
}

// posGroup is one consumer group of a position run.
type posGroup struct {
	group      string
	topic      string
	members    []string
	autoCommit bool
}

// posRun is the producers and consumers of one position test.
type posRun struct {
	dir       string
	props     string
	groups    []posGroup
	prefixes  map[string]int         // topic -> producer value prefix
	producers map[string]*clientProc // topic -> producer
	// consumers is every process started for a group, in start order;
	// members names each one's member, in the same order.
	consumers map[string][]*clientProc
	members   map[string][]string
}

// defaultPosGroups is the position tests' pair: a 2-member manual-commit
// group on the 3-partition topic and a 1-member auto-commit group on the
// other.
func (e *env) defaultPosGroups(prefix string) []posGroup {
	return []posGroup{
		{group: prefix + "-manual", topic: e.topic(1), members: []string{"a", "b"}},
		{group: prefix + "-auto", topic: e.topic(2), members: []string{"a"}, autoCommit: true},
	}
}

// startPosRun starts every group's members through the gateway, waits for
// each to be assigned and its group Stable on coord (where the route
// coordinates groups now), then one producer per topic, and waits for each
// producer's first acknowledged send.
func (e *env) startPosRun(t *testing.T, dir string, coord cluster, groups ...posGroup) *posRun {
	t.Helper()
	run := &posRun{dir: dir, props: e.posProps(t, dir), groups: groups, prefixes: map[string]int{},
		producers: map[string]*clientProc{}, consumers: map[string][]*clientProc{}, members: map[string][]string{}}
	t.Cleanup(func() { run.stopAll(t) })
	for _, g := range groups {
		for _, m := range g.members {
			run.startMember(t, e, g, m)
		}
	}
	for _, g := range groups {
		for _, c := range run.consumers[g.group] {
			c.waitForLine(t, `"name":"partitions_assigned"`, 3*time.Minute)
		}
		e.waitGroupState(t, coord, g.group, "Stable", len(g.members), 2*time.Minute)
	}
	// Unique per test: the consumers read from earliest, so records earlier
	// tests left on the topic are told apart by their prefix.
	base := int(time.Now().Unix()%1_000_000) * 10
	i := 0
	for _, g := range groups {
		if _, ok := run.producers[g.topic]; ok {
			continue
		}
		i++
		run.prefixes[g.topic] = base + i
		run.producers[g.topic] = e.startProducer(t, dir, g.topic, run.prefixes[g.topic])
	}
	for _, p := range run.producers {
		p.waitForLine(t, `"name":"producer_send_success"`, 2*time.Minute)
	}
	return run
}

// startMember starts one more member process of g through the gateway.
func (r *posRun) startMember(t *testing.T, e *env, g posGroup, member string) *clientProc {
	t.Helper()
	c := startPosConsumer(t, r.dir, e.gatewayBootstrap, r.props, g.group, g.topic, member, g.autoCommit)
	r.consumers[g.group] = append(r.consumers[g.group], c)
	r.members[g.group] = append(r.members[g.group], member)
	return c
}

func (r *posRun) stopProducers(t *testing.T) {
	for _, p := range r.producers {
		p.stop(t)
	}
}

func (r *posRun) stopConsumers(t *testing.T) {
	for _, cs := range r.consumers {
		for _, c := range cs {
			c.stop(t)
		}
	}
}

func (r *posRun) stopAll(t *testing.T) {
	r.stopProducers(t)
	r.stopConsumers(t)
}

// finish lets the clients run on for runAfter, stops the producers, lets the
// consumers drain and stops them.
func (r *posRun) finish(t *testing.T) {
	t.Helper()
	time.Sleep(runAfter)
	r.stopProducers(t)
	time.Sleep(drainFor)
	r.stopConsumers(t)
}

// groupLogs is one group's parsed client logs.
type groupLogs struct {
	g         posGroup
	prefix    string
	producers []lib.ProducerLog
	consumers []lib.ConsumerLog
}

// parse reads every client log of the run.
func (r *posRun) parse(t *testing.T) []groupLogs {
	t.Helper()
	var out []groupLogs
	for _, g := range r.groups {
		gl := groupLogs{g: g, prefix: fmt.Sprint(r.prefixes[g.topic])}
		f, err := os.Open(r.producers[g.topic].logPath)
		require.NoError(t, err)
		pl, err := lib.ParseProducerLog(f)
		_ = f.Close()
		require.NoError(t, err)
		gl.producers = append(gl.producers, pl)
		for i, c := range r.consumers[g.group] {
			f, err := os.Open(c.logPath)
			require.NoError(t, err)
			cl, err := lib.ParseConsumerLog(r.members[g.group][i], f)
			_ = f.Close()
			require.NoError(t, err)
			gl.consumers = append(gl.consumers, cl)
		}
		out = append(out, gl)
	}
	return out
}

// check runs the checker over one group's logs.
func (gl groupLogs) check(win lib.Windows, b lib.Bounds, fenceAbsent bool) lib.GroupResult {
	return lib.Check(lib.CheckInput{Group: gl.g.group, Topic: gl.g.topic, ValuePrefix: gl.prefix,
		Producers: gl.producers, Consumers: gl.consumers, Windows: win, Bounds: b, FenceAbsent: fenceAbsent})
}

// checkAll runs the checker per group, saves the verdicts as report, fails
// on any failing group, and returns the results with the parsed logs.
func (e *env) checkAll(t *testing.T, run *posRun, report string, win lib.Windows, b lib.Bounds, fenceAbsent bool) ([]lib.GroupResult, []groupLogs) {
	t.Helper()
	logs := run.parse(t)
	var sb strings.Builder
	var results []lib.GroupResult
	for _, gl := range logs {
		res := gl.check(win, b, fenceAbsent)
		results = append(results, res)
		sb.WriteString(res.String())
		if gaps := lib.Gaps(gl.consumers, gl.g.topic); len(gaps) > 0 {
			fmt.Fprintf(&sb, "   GAPS (skip ahead): %d\n", len(gaps))
			for _, g := range gaps {
				fmt.Fprintf(&sb, "      %s\n", g)
			}
		}
	}
	t.Logf("\n%s", sb.String())
	e.saveReport(t, report, sb.String())
	for _, r := range results {
		require.Truef(t, r.OK(), "group %s: %s", r.Group, strings.Join(r.Failures, "; "))
	}
	return results, logs
}

// requireNoGaps asserts no group skipped ahead on any partition.
func requireNoGaps(t *testing.T, logs []groupLogs) {
	t.Helper()
	for _, gl := range logs {
		gaps := lib.Gaps(gl.consumers, gl.g.topic)
		require.Emptyf(t, gaps, "group %s on %s skipped ahead on a partition (offsets never read): %v", gl.g.group, gl.g.topic, gaps)
	}
}

// transitionBounds widens the checker's default windows by how long the
// gateway took to apply the transition on every pod: on a rolling gateway the
// CR shows the fence (or the switch) up to a minute before the last pod
// serves it. fenceConfirmedMs and switchConfirmedMs are when kcp moved past
// the fence and the switch (0 when unknown).
//
// First live run: compare FenceAfter/SwitchAfter in checker.txt with the
// rollout's measured duration; if the rolling mode still shows unexplained
// re-reads at the edge, the windows need the pod-level times, not kcp's.
func transitionBounds(win lib.Windows, fenceConfirmedMs, switchConfirmedMs int64) lib.Bounds {
	b := lib.DefaultBounds()
	if win.FenceOnsetMs > 0 && fenceConfirmedMs > win.FenceOnsetMs {
		b.FenceAfter = max(b.FenceAfter, time.Duration(fenceConfirmedMs-win.FenceOnsetMs)*time.Millisecond+5*time.Second)
	}
	if win.SwitchDoneMs > 0 && switchConfirmedMs > win.SwitchDoneMs {
		b.SwitchAfter = max(b.SwitchAfter, time.Duration(switchConfirmedMs-win.SwitchDoneMs)*time.Millisecond+rejoinWait)
	}
	return b
}

// rebalancedSince is the rebalance events (per member) in a group's clients'
// logs from fromMs to the group's last acknowledged record. Events after the
// last ack are the clients' shutdown, not the transition's. A member cut off by
// a gateway change can rebalance well after the change, once its session
// times out, so the end of the window is the run's end, not a fixed delay.
func rebalancedSince(gl groupLogs, fromMs int64) map[string]int {
	return lib.RebalanceEventsBetween(gl.consumers, fromMs, lib.LastAckedMs(gl.producers, gl.prefix)+1)
}

// rolling reports whether a route change in this run rolls the gateway pods
// (a gateway without hot reload). Clients lose their connections while the old
// pods drain, and a member kept away from its coordinator past its session
// timeout is removed from its group and rejoins. That is accepted gateway
// behaviour: what a rolling switch must still guarantee is no lost record and
// a bounded re-read, not that no member rejoins.
func (e *env) rolling() bool { return e.mode == "rollout" }

// requireRollingReReadsBounded is the re-read check for a switch that must not
// move coordination but may cut connections (a direct d2s switch on a rolling
// gateway). A member that rejoined re-reads from its last commit: at most one
// max.poll.records for a manual-commit group, and for an auto-commit group at
// most the records acknowledged from one auto-commit interval before fromMs to
// the group's last rebalance after it.
func requireRollingReReadsBounded(t *testing.T, results []lib.GroupResult, logs []groupLogs, fromMs int64) {
	t.Helper()
	for i, res := range results {
		gl := logs[i]
		if gl.g.autoCommit {
			until := lib.LastAckedMs(gl.producers, gl.prefix) + 1
			end := max(lib.LastRebalanceBetween(gl.consumers, fromMs, until), fromMs)
			backlog := lib.AckedBetween(gl.producers, gl.prefix, fromMs-autoCommitInterval.Milliseconds(), end)
			require.LessOrEqualf(t, len(res.Duplicates), backlog,
				"group %s (auto-commit): %d re-read(s), more than the %d record(s) acknowledged since its last commit", res.Group, len(res.Duplicates), backlog)
			continue
		}
		for member, n := range lib.ReReadsByMember(res) {
			require.LessOrEqualf(t, n, posMaxPollRecords,
				"group %s (manual commit): member %s re-read %d record(s), more than one max.poll.records (%d)", res.Group, member, n, posMaxPollRecords)
		}
	}
}

// requireBoundedReReads asserts each group's re-reads are explained and
// bounded. A group whose members did not rebalance after the fence began has
// no unexplained re-read. A group that did rebalance re-reads from its last
// commit, and the checker's windows cannot place that re-read (the member
// stalled before the rebalance, so its first read can fall before them), so
// only the size is bounded: the manual-commit group's at most one
// max.poll.records per member; the auto-commit group's at most its fence
// backlog (the records acknowledged from one auto-commit interval plus the
// fence-onset lead before the fence to the fence's confirmation, or to the
// last member rebalance after the fence began if that is later).
func requireBoundedReReads(t *testing.T, results []lib.GroupResult, logs []groupLogs, win lib.Windows, b lib.Bounds) {
	t.Helper()
	for i, res := range results {
		gl := logs[i]
		if len(rebalancedSince(gl, win.FenceOnsetMs)) == 0 {
			require.Zerof(t, res.ByClass[lib.DupUnexplained], "group %s: %d unexplained re-read(s) with no member rebalance; only fence-onset and switch re-reads are expected",
				res.Group, res.ByClass[lib.DupUnexplained])
		}
		if gl.g.autoCommit {
			from := win.FenceOnsetMs - autoCommitInterval.Milliseconds() - b.FenceBefore.Milliseconds()
			end := win.FenceOnsetMs + b.FenceAfter.Milliseconds()
			// A member whose gateway connection is cut while the gateway applies
			// the change (a hot reload cuts them) does not commit until it times
			// out and rejoins, and the rejoin re-reads from its last commit. So
			// when a member rebalanced after the fence began, the backlog runs
			// to that rebalance. Events after the last ack are the clients'
			// shutdown, not the transition's.
			switchEnd := win.SwitchDoneMs + b.SwitchAfter.Milliseconds()
			until := min(switchEnd, lib.LastAckedMs(gl.producers, gl.prefix)+1)
			if rb := lib.LastRebalanceBetween(gl.consumers, win.FenceOnsetMs, until); rb > end {
				end = rb
			}
			backlog := lib.AckedBetween(gl.producers, gl.prefix, from, end)
			require.LessOrEqualf(t, len(res.Duplicates), backlog,
				"group %s (auto-commit): %d re-read(s), more than the fence backlog of %d record(s)", res.Group, len(res.Duplicates), backlog)
			continue
		}
		for member, n := range lib.ReReadsByMember(res) {
			require.LessOrEqualf(t, n, posMaxPollRecords,
				"group %s (manual commit): member %s re-read %d record(s), more than one max.poll.records (%d)", res.Group, member, n, posMaxPollRecords)
		}
	}
}

// sampler reads groups' committed offsets on c every interval until stopped,
// for a monotonicity check across a transition.
type sampler struct {
	mu      sync.Mutex
	groups  []string
	samples map[string][]lib.OffsetSample
	errs    []string
	cancel  context.CancelFunc
	done    chan struct{}
}

// startSampler polls with kcp's own group client. It never fails the test
// from its goroutine; read errors are kept and logged at stop.
func (e *env) startSampler(t *testing.T, c cluster, interval time.Duration, groups ...string) *sampler {
	t.Helper()
	gc := e.groupClient(t, c)
	ctx, cancel := context.WithCancel(context.Background())
	s := &sampler{groups: groups, samples: map[string][]lib.OffsetSample{}, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(s.done)
		tick := time.NewTicker(interval)
		defer tick.Stop()
		for {
			for _, g := range groups {
				o, err := gc.CommittedOffsets(ctx, g)
				s.mu.Lock()
				if err != nil {
					s.errs = append(s.errs, fmt.Sprintf("%s: %v", g, err))
				} else {
					vals := map[string]map[int32]int64{}
					for tp, parts := range o {
						vals[tp] = map[int32]int64{}
						for p, co := range parts {
							vals[tp][p] = co.Offset
						}
					}
					s.samples[g] = append(s.samples[g], lib.OffsetSample{AtMs: time.Now().UnixMilli(), Offsets: vals})
				}
				s.mu.Unlock()
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	t.Cleanup(func() { s.stopNow() })
	return s
}

func (s *sampler) stopNow() {
	s.cancel()
	<-s.done
}

// requireMonotonic stops the sampler and asserts that every requested group
// was read with committed offsets at least once and that none went backwards
// on any partition.
func (s *sampler) requireMonotonic(t *testing.T, why string) {
	t.Helper()
	s.stopNow()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.errs) > 0 {
		t.Logf("offset sampler read errors (transient while a coordinator moves): %v", s.errs)
	}
	require.Emptyf(t, lib.MonotonicProblems(s.groups, s.samples), "%s: committed-offset monotonicity", why)
}

// --- The lifecycle's stages on the suite's route ---

// convertResult is what a destination-mode conversion run printed and when.
type convertResult struct {
	id                 string
	out                string
	fenceConfirmedMs   int64 // kcp started verify_fence: the fence was confirmed on every pod
	convertConfirmedMs int64 // kcp returned: the dynamic route was confirmed on every pod
}

// convertDestination runs a destination-mode conversion named name to
// completion and asserts the converted route. whileSynced, when not nil, runs
// while kcp is held after offsets_synced.
func (e *env) convertDestination(t *testing.T, ctx context.Context, name string, whileSynced func()) convertResult {
	t.Helper()
	before := e.liveRoute(t, ctx)
	mani, id := e.writeDestManifest(t, name, detectPolicies())
	lt := newLineTimes(verifyHeader, convertHeader)
	var out string
	var err error
	if whileSynced != nil {
		out, err = e.executeHeldAt(t, "kcp-"+name+".log", mani, s2d.StateOffsetsSynced, whileSynced, lt.onLine)
	} else {
		out, err = e.executeWith(t, "kcp-"+name+".log", mani, nil, lt.onLine)
	}
	done := time.Now().UnixMilli()
	requireCompleted(t, out, err, id)
	for _, h := range []string{fenceHeader, verifyHeader, syncHeader, convertHeader} {
		require.Containsf(t, out, h, "a destination-mode conversion runs its %q step", h)
	}
	e.requireDestCoordinated(t, ctx, before)
	return convertResult{id: id, out: out, fenceConfirmedMs: lt.at(verifyHeader), convertConfirmedMs: done}
}

// tbmBatch runs one topic-based migration batch over topics to completion
// and asserts each is promoted and routed to the destination, with
// coordination still on the destination.
func (e *env) tbmBatch(t *testing.T, ctx context.Context, name string, topics ...string) (out string, switchConfirmedMs int64) {
	t.Helper()
	mani, id := e.writeDynamicManifest(t, name, topics...)
	out, err := e.executeWith(t, "kcp-"+name+".log", mani, nil, nil)
	switchConfirmedMs = time.Now().UnixMilli()
	require.NoError(t, err, "the topic-based migration batch must complete")
	require.Contains(t, out, fmt.Sprintf(migrationCompleted, id))
	live := e.liveRoute(t, ctx)
	require.Equal(t, e.domains.Dest, CoordinationGroup(live), "a batch must not move coordination")
	for _, tp := range topics {
		require.Equalf(t, e.domains.Dest, RoutedTo(live, tp), "%s must be routed to the destination after its batch", tp)
		require.Equalf(t, clusterlink.MirrorStatusStopped, e.mirrorStatus(t, ctx, tp), "%s's mirror must be promoted (STOPPED)", tp)
	}
	return out, switchConfirmedMs
}

// d2sDirect runs a dynamic-to-static conversion of the destination-coordinated
// route to completion and asserts direct mode: no fence, verify or sync step,
// no offsets reported synced, and the route static on the destination with no
// fence. kcp's tracing spans are not exported in this suite, so the step
// headers kcp prints per step (stepHeaders in d2s/orchestrator.go) stand in
// for the spans: a step that never ran printed no header.
func (e *env) d2sDirect(t *testing.T, ctx context.Context, name string) (out string, switchConfirmedMs int64) {
	t.Helper()
	mani, id := e.writeD2SManifest(t, name, "")
	out, err := e.executeWith(t, "kcp-"+name+".log", mani, nil, nil)
	switchConfirmedMs = time.Now().UnixMilli()
	requireCompleted(t, out, err, id)
	requireDirectOutput(t, out)
	e.requireStaticOnDest(t, ctx, "after the direct switch")
	return out, switchConfirmedMs
}

// requireDirectOutput asserts a d2s run took the direct workflow: it switched
// and never fenced, verified a fence or synced offsets.
func requireDirectOutput(t *testing.T, out string) {
	t.Helper()
	require.Contains(t, out, switchHeader, "a direct conversion runs its switch")
	for _, h := range []string{fenceHeader, verifyHeader, syncHeader} {
		require.NotContainsf(t, out, h, "a direct conversion must not run its %q step", h)
	}
	require.NotContains(t, out, syncedPrefix, "a direct conversion must not sync offsets")
}

// mirrorTopics mirrors each topic on the link.
func (e *env) mirrorTopics(t *testing.T, ctx context.Context, topics ...string) {
	t.Helper()
	for _, tp := range topics {
		e.addMirror(t, ctx, tp)
	}
}

// requireOffsetsEqual asserts want and got hold the same partitions with
// the same offsets.
func requireOffsetsEqual(t *testing.T, want, got map[string]map[int32]int64, why string) {
	t.Helper()
	require.NotEmptyf(t, want, "%s: nothing to compare", why)
	for tp, parts := range want {
		for p, o := range parts {
			g, ok := got[tp][p]
			require.Truef(t, ok, "%s: %s[%d] has no committed offset", why, tp, p)
			require.Equalf(t, o, g, "%s: %s[%d]", why, tp, p)
		}
	}
	for tp, parts := range got {
		for p := range parts {
			_, ok := want[tp][p]
			require.Truef(t, ok, "%s: %s[%d] is extra", why, tp, p)
		}
	}
}

// commitBeyond commits offset on c for group's topic[partition] directly (an
// admin commit, no members) and reads it back.
func (e *env) commitBeyond(t *testing.T, c cluster, group, topic string, partition int32, offset int64) {
	t.Helper()
	gc := e.groupClient(t, c)
	err := retryWhileCoordinatorLoads(func() error {
		return gc.CommitGroupOffsets(t.Context(), group, offsets{topic: {partition: client.CommittedOffset{Offset: offset}}})
	})
	require.NoErrorf(t, err, "commit %s[%d]=%d for %s on the %s", topic, partition, offset, group, c)
	got := e.committedValuesOn(t, c, group)
	require.Equalf(t, offset, got[topic][partition], "the %s must keep the commit %s[%d]=%d for %s", c, topic, partition, offset, group)
}
