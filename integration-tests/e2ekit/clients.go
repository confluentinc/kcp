//go:build e2e

package e2ekit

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

// GatewayTruststorePassword is the fixed password of setup's throwaway
// truststore for the gateway's self-signed certificate.
const GatewayTruststorePassword = "changeit"

// Client is one Kafka CLI tool running as a subprocess of the test, its stdout
// (the kafka-verifiable-* tools' JSON lines) going to LogPath and its stderr
// (log4j output) to ErrPath.
type Client struct {
	Name    string
	LogPath string
	ErrPath string
	cmd     *exec.Cmd
	done    chan struct{}
	stopped bool
}

// StartClient runs tool (on the runner image's PATH) with args.
func StartClient(t *testing.T, dir, name, tool string, args ...string) *Client {
	t.Helper()
	p := PrepareClient(t, dir, name, tool, args...)
	require.NoErrorf(t, p.Start(), "start %s", name)
	t.Logf("started %s: %s %s", name, tool, strings.Join(args, " "))
	return p
}

// PrepareClient is StartClient without the start, for a client started later
// from a goroutine that must not fail the test (an onLine callback): it calls
// Start and reports the error. The log files are closed when the test ends if
// the client never started. A started client is stopped when the test ends.
func PrepareClient(t *testing.T, dir, name, tool string, args ...string) *Client {
	t.Helper()
	p := &Client{Name: name, LogPath: filepath.Join(dir, name+".log"), ErrPath: filepath.Join(dir, name+".err"), done: make(chan struct{})}
	stdout, err := os.Create(p.LogPath)
	require.NoError(t, err)
	stderr, err := os.Create(p.ErrPath)
	require.NoError(t, err)
	p.cmd = exec.Command(tool, args...)
	p.cmd.Stdout, p.cmd.Stderr = stdout, stderr
	// Several JVMs share the runner pod; keep each one small.
	p.cmd.Env = append(os.Environ(), "KAFKA_HEAP_OPTS=-Xms64m -Xmx256m")
	t.Cleanup(func() {
		if p.cmd.Process == nil {
			_ = stdout.Close()
			_ = stderr.Close()
			return
		}
		p.Stop(t)
	})
	return p
}

// Start starts a prepared client. It does not touch t, so any goroutine may call it.
func (p *Client) Start() error {
	if err := p.cmd.Start(); err != nil {
		return err
	}
	go func() {
		_ = p.cmd.Wait()
		_ = p.cmd.Stdout.(*os.File).Close()
		_ = p.cmd.Stderr.(*os.File).Close()
		close(p.done)
	}()
	return nil
}

// Stop sends SIGTERM (the tools close their client and leave their group) and
// waits up to 30s before killing. Idempotent, and a no-op for a client that
// never started.
func (p *Client) Stop(t *testing.T) {
	t.Helper()
	p.end(t, syscall.SIGTERM)
}

// Kill sends SIGKILL: the client sends no leave, so its membership stays until
// the session times out.
func (p *Client) Kill(t *testing.T) {
	t.Helper()
	p.end(t, syscall.SIGKILL)
}

func (p *Client) end(t *testing.T, sig syscall.Signal) {
	t.Helper()
	if p.stopped || p.cmd.Process == nil {
		return
	}
	p.stopped = true
	_ = p.cmd.Process.Signal(sig)
	select {
	case <-p.done:
	case <-time.After(30 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.done
		t.Logf("WARN: %s did not stop on %s within 30s and was killed", p.Name, sig)
	}
}

// WaitForLine waits until the client's log holds a line containing substr.
func (p *Client) WaitForLine(t *testing.T, substr string, timeout time.Duration) {
	t.Helper()
	require.Eventuallyf(t, func() bool {
		raw, err := os.ReadFile(p.LogPath)
		return err == nil && strings.Contains(string(raw), substr)
	}, timeout, time.Second, "%s never logged %q (see %s)", p.Name, substr, p.ErrPath)
}

// StartConsumer runs a kafka-verifiable-consumer member of group on topic with
// the given group protocol ("classic", or "consumer" for KIP-848), reading from
// the earliest offset and logging every record.
func StartConsumer(t *testing.T, dir, bootstrap, props, protocol, group, topic, member string, autoCommit bool) *Client {
	t.Helper()
	return StartClient(t, dir, "consumer-"+group+"-"+member, "kafka-verifiable-consumer",
		consumerArgs(bootstrap, props, protocol, group, topic, autoCommit)...)
}

// PrepareConsumer is StartConsumer without the start (see PrepareClient).
func PrepareConsumer(t *testing.T, dir, bootstrap, props, protocol, group, topic, member string) *Client {
	t.Helper()
	return PrepareClient(t, dir, "consumer-"+group+"-"+member, "kafka-verifiable-consumer",
		consumerArgs(bootstrap, props, protocol, group, topic, false)...)
}

func consumerArgs(bootstrap, props, protocol, group, topic string, autoCommit bool) []string {
	args := []string{"--bootstrap-server", bootstrap, "--consumer.config", props, "--group-protocol", protocol,
		"--group-id", group, "--topic", topic, "--reset-policy", "earliest", "--verbose"}
	if autoCommit {
		args = append(args, "--enable-autocommit")
	}
	return args
}

// GatewayTLSProps is the client config to reach the gateway: TLS to its
// self-signed certificate, no credential (the gateway swaps in the cluster's).
func GatewayTLSProps(truststore string) string {
	return fmt.Sprintf("security.protocol=SSL\nssl.truststore.location=%s\nssl.truststore.password=%s\n", truststore, GatewayTruststorePassword)
}

// GatewayConsumerProps writes the consumers' gateway config into dir and returns
// its path. max.poll.interval.ms and session.timeout.ms bound a rebalance that
// waits for a lost first JoinGroup: by default the coordinator waits out the
// 300s rebalance timeout.
func GatewayConsumerProps(t *testing.T, dir, truststore string) string {
	t.Helper()
	path := filepath.Join(dir, "gateway-client.properties")
	require.NoError(t, os.WriteFile(path, []byte(GatewayTLSProps(truststore)+"max.poll.interval.ms=60000\nsession.timeout.ms=30000\n"), 0o600))
	return path
}

// ProducerRate is each producer's throughput, in records per second.
const ProducerRate = 20

// StartProducer runs a kafka-verifiable-producer on topic through the gateway:
// the default (idempotent) producer, acks=all, retries never exhausted within
// the run, values "<prefix>.<n>".
func StartProducer(t *testing.T, dir, gatewayBootstrap, truststore, topic string, prefix int) *Client {
	t.Helper()
	props := filepath.Join(dir, "producer-"+topic+".properties")
	require.NoError(t, os.WriteFile(props, []byte(GatewayTLSProps(truststore)+"acks=all\nretries=2147483647\ndelivery.timeout.ms=300000\n"), 0o600))
	return StartClient(t, dir, "producer-"+topic, "kafka-verifiable-producer",
		"--bootstrap-server", gatewayBootstrap, "--producer.config", props, "--topic", topic,
		"--throughput", fmt.Sprint(ProducerRate), "--max-messages", "-1", "--value-prefix", fmt.Sprint(prefix))
}

// DestClientProps writes the client config for a client that talks to the
// destination directly (SASL_SSL PLAIN, the destination's own truststore) and
// returns its path. The file holds the credential, so it goes to a temporary
// directory, never the test's report folder: run.sh copies the reports out and
// CI uploads them as an artifact.
func DestClientProps(t *testing.T, user, password, truststore, truststorePasswordFile string) string {
	t.Helper()
	raw, err := os.ReadFile(truststorePasswordFile)
	require.NoError(t, err, "read the destination truststore password")
	pw := strings.TrimSpace(string(raw))
	if i := strings.Index(pw, "="); i >= 0 { // CFK writes jksPassword=<password>
		pw = pw[i+1:]
	}
	props := fmt.Sprintf("security.protocol=SASL_SSL\nsasl.mechanism=PLAIN\n"+
		"sasl.jaas.config=org.apache.kafka.common.security.plain.PlainLoginModule required username=\"%s\" password=\"%s\";\n"+
		"ssl.truststore.location=%s\nssl.truststore.password=%s\nssl.endpoint.identification.algorithm=\n",
		user, password, truststore, pw)
	path := filepath.Join(t.TempDir(), "dest-client.properties")
	require.NoError(t, os.WriteFile(path, []byte(props), 0o600))
	return path
}
