//go:build e2e

package statictodynamic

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
	"github.com/confluentinc/kcp/internal/client"
	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/stretchr/testify/require"
)

// --- Kafka clients through the gateway (kafka-verifiable-* subprocesses) ---

// clientProc is one kafka-verifiable-* tool running as a subprocess of the
// test, its JSON lines going to logPath and its log4j output to errPath.
type clientProc struct {
	name    string
	logPath string
	errPath string
	cmd     *exec.Cmd
	done    chan error
	stopped bool
}

// startClient runs tool (on the runner image's PATH) with args.
func startClient(t *testing.T, dir, name, tool string, args ...string) *clientProc {
	t.Helper()
	p := &clientProc{name: name, logPath: filepath.Join(dir, name+".log"), errPath: filepath.Join(dir, name+".err"), done: make(chan error, 1)}
	stdout, err := os.Create(p.logPath)
	require.NoError(t, err)
	stderr, err := os.Create(p.errPath)
	require.NoError(t, err)
	p.cmd = exec.Command(tool, args...)
	p.cmd.Stdout, p.cmd.Stderr = stdout, stderr
	// Several JVMs share the runner pod; keep each one small.
	p.cmd.Env = append(os.Environ(), "KAFKA_HEAP_OPTS=-Xms64m -Xmx256m")
	if err := p.cmd.Start(); err != nil {
		_ = stdout.Close()
		_ = stderr.Close()
		require.NoErrorf(t, err, "start %s", name)
	}
	go func() {
		p.done <- p.cmd.Wait()
		_ = stdout.Close()
		_ = stderr.Close()
	}()
	t.Cleanup(func() { p.stop(t) })
	t.Logf("started %s: %s %s", name, tool, strings.Join(args, " "))
	return p
}

// stop sends SIGTERM (the tools close their client and log shutdown_complete)
// and waits up to 30s before killing. Idempotent.
func (p *clientProc) stop(t *testing.T) {
	t.Helper()
	if p.stopped || p.cmd.Process == nil {
		return
	}
	p.stopped = true
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case err := <-p.done:
		_ = err // the exit status after a SIGTERM says nothing; the logs are the evidence
	case <-time.After(30 * time.Second):
		_ = p.cmd.Process.Kill()
		if err := <-p.done; err != nil {
			t.Logf("%s exited after the kill: %v", p.name, err)
		}
		t.Logf("WARN: %s did not stop on SIGTERM within 30s and was killed", p.name)
	}
}

// waitForLine waits until the client's log holds a line containing substr.
func (p *clientProc) waitForLine(t *testing.T, substr string, timeout time.Duration) {
	t.Helper()
	require.Eventuallyf(t, func() bool {
		raw, err := os.ReadFile(p.logPath)
		return err == nil && strings.Contains(string(raw), substr)
	}, timeout, time.Second, "%s never logged %q (see %s)", p.name, substr, p.errPath)
}

// gatewayClientProps writes the consumers' config for the gateway (TLS to the
// gateway's self-signed certificate; the gateway forwards to the source) and
// returns its path. max.poll.interval.ms and session.timeout.ms bound a
// rebalance that waits for a lost first JoinGroup across the pod roll.
func (e *env) gatewayClientProps(t *testing.T, dir string) string {
	t.Helper()
	props := fmt.Sprintf("security.protocol=SSL\nssl.truststore.location=%s\nssl.truststore.password=%s\n"+
		"max.poll.interval.ms=60000\nsession.timeout.ms=30000\n",
		gatewayTruststore, gatewayTruststorePassword)
	path := filepath.Join(dir, "gateway-client.properties")
	require.NoError(t, os.WriteFile(path, []byte(props), 0o600))
	return path
}

// startConsumer runs a classic-protocol kafka-verifiable-consumer member of
// group on topic through the gateway, reading from the earliest offset,
// committing after every batch and logging every record.
func (e *env) startConsumer(t *testing.T, dir, props, group, topic, member string) *clientProc {
	t.Helper()
	return startClient(t, dir, "consumer-"+group+"-"+member, "kafka-verifiable-consumer",
		"--bootstrap-server", e.gatewayBootstrap, "--consumer.config", props, "--group-protocol", "classic",
		"--group-id", group, "--topic", topic, "--reset-policy", "earliest", "--verbose")
}

// producerRate is the producer's throughput, in records per second.
const producerRate = 20

// startProducer runs a kafka-verifiable-producer on topic through the gateway:
// the default (idempotent) producer, acks=all, retries never exhausted within
// the run, values "<prefix>.<n>".
func (e *env) startProducer(t *testing.T, dir, topic string, prefix int) *clientProc {
	t.Helper()
	props := filepath.Join(dir, "producer-"+topic+".properties")
	require.NoError(t, os.WriteFile(props, []byte(fmt.Sprintf(
		"security.protocol=SSL\nssl.truststore.location=%s\nssl.truststore.password=%s\n"+
			"acks=all\nretries=2147483647\ndelivery.timeout.ms=300000\n",
		gatewayTruststore, gatewayTruststorePassword)), 0o600))
	return startClient(t, dir, "producer-"+topic, "kafka-verifiable-producer",
		"--bootstrap-server", e.gatewayBootstrap, "--producer.config", props, "--topic", topic,
		"--throughput", fmt.Sprint(producerRate), "--max-messages", "-1", "--value-prefix", fmt.Sprint(prefix))
}

// --- Cluster-side clients (the harness's own view of both clusters) ---

// cluster picks the source (PLAINTEXT) or the destination (SASL_SSL PLAIN).
type cluster int

const (
	sourceCluster cluster = iota
	destCluster
)

func (c cluster) String() string {
	if c == sourceCluster {
		return "source"
	}
	return "destination"
}

func (e *env) bootstrap(c cluster) string {
	if c == sourceCluster {
		return e.sourceBootstrap
	}
	return e.destBootstrap
}

// groupClient is kcp's own consumer-group client for c, closed when the test ends.
func (e *env) groupClient(t *testing.T, c cluster) *client.ConsumerGroupClient {
	t.Helper()
	opt := client.WithUnauthenticatedPlaintextAuth()
	if c == destCluster {
		opt = client.WithSASLPlainAuth(e.saslUser, e.saslPassword, "", true)
	}
	gc, err := client.NewConsumerGroupClient([]string{e.bootstrap(c)}, "", opt)
	require.NoErrorf(t, err, "connect a consumer-group client to the %s", c)
	t.Cleanup(func() { _ = gc.Close() })
	return gc
}

// saramaConfig is the harness's sarama config for c.
func (e *env) saramaConfig(c cluster) *sarama.Config {
	cfg := sarama.NewConfig()
	cfg.Version = sarama.V3_8_0_0
	cfg.ClientID = "kcp-s2d-e2e"
	if c == destCluster {
		cfg.Net.SASL.Enable = true
		cfg.Net.SASL.Mechanism = sarama.SASLTypePlaintext
		cfg.Net.SASL.User = e.saslUser
		cfg.Net.SASL.Password = e.saslPassword
		cfg.Net.TLS.Enable = true
		// The destination's certificate is signed by setup's throwaway CA.
		cfg.Net.TLS.Config = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // test-only cluster
	}
	return cfg
}

// admin is a plain sarama admin for c, closed when the test ends.
func (e *env) admin(t *testing.T, c cluster) sarama.ClusterAdmin {
	t.Helper()
	a, err := sarama.NewClusterAdmin([]string{e.bootstrap(c)}, e.saramaConfig(c))
	require.NoErrorf(t, err, "connect an admin client to the %s", c)
	t.Cleanup(func() { _ = a.Close() })
	return a
}

// offsets is one group's committed offsets: topic -> partition -> offset.
type offsets map[string]map[int32]client.CommittedOffset

// committedOffsets reads one group's committed offsets on c.
func (e *env) committedOffsets(t *testing.T, c cluster, group string) offsets {
	t.Helper()
	gc := e.groupClient(t, c)
	var got offsets
	err := retryWhileCoordinatorLoads(func() error {
		var err error
		got, err = gc.CommittedOffsets(t.Context(), group)
		return err
	})
	require.NoErrorf(t, err, "read %s's offsets on the %s", group, c)
	return got
}

// coordinatorLoadWait bounds how long an offset read waits for a group
// coordinator that is moving or still loading __consumer_offsets.
const coordinatorLoadWait = 60 * time.Second

func coordinatorLoading(err error) bool {
	return errors.Is(err, sarama.ErrOffsetsLoadInProgress) ||
		errors.Is(err, sarama.ErrNotCoordinatorForConsumer) ||
		errors.Is(err, sarama.ErrConsumerCoordinatorNotAvailable)
}

// retryWhileCoordinatorLoads runs read until it succeeds, fails with any other
// error, or coordinatorLoadWait passes; it returns the last error.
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

// deleteAllGroups deletes every consumer group on c. A group whose members are
// still leaving is retried until the deadline.
func (e *env) deleteAllGroups(t *testing.T, c cluster) {
	t.Helper()
	listing, err := e.groupClient(t, c).ListGroupsAllBrokers(t.Context())
	require.NoErrorf(t, err, "list the %s's groups", c)
	admin := e.admin(t, c)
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
			require.NoErrorf(t, err, "delete group %s on the %s", l.GroupID, c)
		}
	}
	after, err := e.groupClient(t, c).ListGroupsAllBrokers(t.Context())
	require.NoError(t, err)
	var left []string
	for _, l := range after {
		left = append(left, l.GroupID)
	}
	sort.Strings(left)
	require.Emptyf(t, left, "every group on the %s must be gone", c)
}

// waitGroupState waits until group on c has the given state (case-insensitive)
// and at least members members.
func (e *env) waitGroupState(t *testing.T, c cluster, group, state string, members int, timeout time.Duration) {
	t.Helper()
	gc := e.groupClient(t, c)
	var lastErr error
	deadline := time.Now().Add(timeout)
	for {
		ds, err := gc.DescribeGroups([]string{group})
		switch {
		case err != nil:
			lastErr = err
			t.Logf("poll (group %s): transient describe error, retrying: %v", group, err)
		case len(ds) == 1 && strings.EqualFold(ds[0].State, state) && len(ds[0].Members) >= members:
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("group %s on the %s must reach %s with %d member(s) within %s; last read error: %v", group, c, state, members, timeout, lastErr)
		}
		time.Sleep(time.Second)
	}
}

// --- Topics on the destination ---

// destTopics lists the suite's topics (topicPrefix*) on the destination.
func (e *env) destTopics(t *testing.T) []string {
	t.Helper()
	all, err := e.admin(t, destCluster).ListTopics()
	require.NoError(t, err, "list the destination's topics")
	var out []string
	for name := range all {
		if strings.HasPrefix(name, e.topicPrefix) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// deleteDestTopics deletes every suite topic on the destination (a mirror
// included) and waits until none is listed.
func (e *env) deleteDestTopics(t *testing.T) {
	t.Helper()
	topics := e.destTopics(t)
	if len(topics) == 0 {
		return
	}
	admin := e.admin(t, destCluster)
	for _, tp := range topics {
		err := admin.DeleteTopic(tp)
		if err != nil && !errors.Is(err, sarama.ErrUnknownTopicOrPartition) {
			require.NoErrorf(t, err, "delete %s on the destination", tp)
		}
	}
	require.Eventuallyf(t, func() bool {
		all, err := admin.ListTopics()
		if err != nil {
			return false
		}
		for _, tp := range topics {
			if _, ok := all[tp]; ok {
				return false
			}
		}
		return true
	}, 2*time.Minute, 2*time.Second, "%v must be gone from the destination", topics)
	t.Logf("deleted %v on the destination", topics)
}

// createDestTopic creates a plain (not mirrored) topic on the destination.
func (e *env) createDestTopic(t *testing.T, topic string, partitions int32) {
	t.Helper()
	err := e.admin(t, destCluster).CreateTopic(topic, &sarama.TopicDetail{NumPartitions: partitions, ReplicationFactor: 1}, false)
	require.NoErrorf(t, err, "create %s on the destination", topic)
}

// destHWMs reads topic's high-water mark per partition on the destination.
func (e *env) destHWMs(t *testing.T, topic string) map[int32]int64 {
	t.Helper()
	c, err := sarama.NewClient([]string{e.destBootstrap}, e.saramaConfig(destCluster))
	require.NoError(t, err, "connect a client to the destination")
	defer func() { _ = c.Close() }()
	require.NoError(t, c.RefreshMetadata(topic), "read %s's metadata on the destination", topic)
	parts, err := c.Partitions(topic)
	require.NoError(t, err, "list %s's partitions on the destination", topic)
	out := map[int32]int64{}
	for _, p := range parts {
		o, err := c.GetOffset(topic, p, sarama.OffsetNewest)
		require.NoErrorf(t, err, "read %s[%d]'s high-water mark on the destination", topic, p)
		out[p] = o
	}
	return out
}

// --- The cluster link (destination REST) ---

// linkConfig is the destination cluster-link REST config; the SASL credential
// (pod-spec env) is the HTTP basic auth, as in setup.sh.
func (e *env) linkConfig() clusterlink.Config {
	return clusterlink.Config{RestEndpoint: e.restEndpoint, ClusterID: e.destClusterID, LinkName: e.linkName,
		APIKey: e.saslUser, APISecret: e.saslPassword}
}

// setOffsetSync sets consumer.offset.sync.enable on the link and reads it back.
// setup.sh blocks CFK reconcile on the link, so nothing puts it back.
func (e *env) setOffsetSync(t *testing.T, ctx context.Context, enabled bool) {
	t.Helper()
	value := fmt.Sprint(enabled)
	err := e.linkSvc.AlterConfigs(ctx, e.linkConfig(), []clusterlink.ConfigAlteration{
		{Name: "consumer.offset.sync.enable", Value: value, Operation: clusterlink.OperationSet},
	})
	require.NoErrorf(t, err, "set consumer.offset.sync.enable=%s on the link", value)
	require.Eventuallyf(t, func() bool {
		cfg, err := e.linkSvc.ListConfigs(ctx, e.linkConfig())
		return err == nil && cfg["consumer.offset.sync.enable"] == value
	}, time.Minute, 2*time.Second, "the link must report consumer.offset.sync.enable=%s", value)
}

// addMirror mirrors topic (already on the source) on the link and waits for
// the mirror to be ACTIVE.
func (e *env) addMirror(t *testing.T, ctx context.Context, topic string) {
	t.Helper()
	require.NoError(t, e.linkSvc.CreateMirrorTopic(ctx, e.linkConfig(), topic, topic), "mirror %s on the link", topic)
	require.Eventuallyf(t, func() bool {
		ms, err := e.linkSvc.ListMirrorTopics(ctx, e.linkConfig())
		if err != nil {
			return false
		}
		for _, m := range ms {
			if m.MirrorTopicName == topic && m.MirrorStatus == clusterlink.MirrorStatusActive {
				return true
			}
		}
		return false
	}, 2*time.Minute, 2*time.Second, "the mirror %s must become ACTIVE", topic)
	t.Logf("mirrored %s on the link (ACTIVE)", topic)
}
