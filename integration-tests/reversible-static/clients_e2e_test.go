//go:build e2e

package reversiblestatic

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// clientProc is one kafka-verifiable-* tool running as a subprocess of the
// test, its JSON lines going to logPath and its log4j output to errPath.
type clientProc struct {
	name    string
	logPath string
	errPath string
	cmd     *exec.Cmd
	done    chan struct{}
	stopped bool
}

// startClient runs tool (on the runner image's PATH) with args, logging into
// dir. The test's end stops it if it is still running.
func startClient(t *testing.T, dir, name, tool string, args ...string) *clientProc {
	t.Helper()
	p := &clientProc{name: name, logPath: filepath.Join(dir, name+".log"), errPath: filepath.Join(dir, name+".err"), done: make(chan struct{})}
	stdout, err := os.Create(p.logPath)
	require.NoError(t, err)
	stderr, err := os.Create(p.errPath)
	if err != nil {
		_ = stdout.Close()
		require.NoError(t, err)
	}
	p.cmd = exec.Command(tool, args...)
	p.cmd.Stdout, p.cmd.Stderr = stdout, stderr
	// Several JVMs share the runner pod; keep each one small.
	p.cmd.Env = append(os.Environ(), "KAFKA_HEAP_OPTS=-Xms64m -Xmx256m")
	if err := p.cmd.Start(); err != nil {
		_, _ = stdout.Close(), stderr.Close()
		require.NoErrorf(t, err, "start %s", name)
	}
	go func() {
		_ = p.cmd.Wait()
		_, _ = stdout.Close(), stderr.Close()
		close(p.done)
	}()
	t.Cleanup(func() { p.stop(t) })
	t.Logf("CLIENT %s started: %s %s", name, tool, strings.Join(args, " "))
	return p
}

// stop sends SIGTERM (the tools close their client and leave their group) and
// kills the client if it has not exited within 30 s. Idempotent.
func (p *clientProc) stop(t *testing.T) {
	t.Helper()
	if p.stopped {
		return
	}
	p.stopped = true
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(30 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.done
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

// The gateway clients carry no credential: they reach the gateway over TLS
// and the gateway swaps in the cluster's own. The truststore password is the
// fixed one of setup's throwaway truststore.
func gatewayTLSProps() string {
	return fmt.Sprintf("security.protocol=SSL\nssl.truststore.location=%s\nssl.truststore.password=%s\n", gatewayTruststore, gatewayTruststorePassword)
}

// gatewayConsumerProps writes the consumers' config into dir. The session
// timeout is how long a member fenced off the side left stays a member there;
// max.poll.interval.ms bounds a rebalance that waits for a JoinGroup a gateway
// pod lost during a hot reload (by default the coordinator waits 300 s).
func gatewayConsumerProps(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "gateway-consumer.properties")
	require.NoError(t, os.WriteFile(path, []byte(gatewayTLSProps()+"max.poll.interval.ms=60000\nsession.timeout.ms=30000\n"), 0o600))
	return path
}

// startConsumer runs a kafka-verifiable-consumer member of group on topic
// through the gateway: the classic protocol, reading from the earliest offset,
// committing after every batch, logging every record.
func (e *env) startConsumer(t *testing.T, dir, props, group, topic, member string) *clientProc {
	t.Helper()
	return startClient(t, dir, "consumer-"+group+"-"+member, "kafka-verifiable-consumer",
		"--bootstrap-server", e.gatewayBootstrap, "--consumer.config", props, "--group-protocol", "classic",
		"--group-id", group, "--topic", topic, "--reset-policy", "earliest", "--verbose")
}

// producerRate is each producer's throughput, in records per second.
const producerRate = 20

// startProducer runs a kafka-verifiable-producer on topic through the gateway:
// the default (idempotent) producer, acks=all, retries never exhausted within
// the run, values "<prefix>.<n>", rate-limited to producerRate.
func (e *env) startProducer(t *testing.T, dir, topic string, prefix int) *clientProc {
	t.Helper()
	props := filepath.Join(dir, "producer-"+topic+".properties")
	require.NoError(t, os.WriteFile(props, []byte(gatewayTLSProps()+"acks=all\nretries=2147483647\ndelivery.timeout.ms=300000\n"), 0o600))
	return startClient(t, dir, "producer-"+topic, "kafka-verifiable-producer",
		"--bootstrap-server", e.gatewayBootstrap, "--producer.config", props, "--topic", topic,
		"--throughput", fmt.Sprint(producerRate), "--max-messages", "-1", "--value-prefix", fmt.Sprint(prefix))
}
