//go:build e2e

package reversiblestatic

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	routeconversion "github.com/confluentinc/kcp/integration-tests/route-conversion"
	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/migration/killpoint"
	"github.com/stretchr/testify/require"
)

// kcpBinary is the in-pod path run.sh copies the linux kcp binary to.
const kcpBinary = "/workspace/kcp"

// executeTimeout bounds one kcp run: the lag wait, the fence, the reversal and
// its settle wait, and the switch, each gateway change with a hot reload on
// every gateway pod.
const executeTimeout = 10 * time.Minute

// In-pod paths rs-runner.yaml mounts.
const (
	gatewayTruststore         = "/etc/rs-gw-trust/truststore.jks"
	gatewayTruststorePassword = "changeit"

	destTruststore             = "/etc/rs-dest-tls/truststore.jks"
	destTruststorePasswordFile = "/etc/rs-dest-tls/jksPassword.txt"
)

// The two clusters, each hosting one copy of the link.
const (
	sourceSide = "source"
	destSide   = "destination"
)

// env is the live topology, read from the KCP_RS_* environment run.sh passes
// (setup.sh's .env) plus the two secret-backed pod-spec vars.
type env struct {
	namespace        string
	gateway          string
	route            string
	domains          routeconversion.Domains
	sourceBootstrap  string
	destBootstrap    string
	gatewayBootstrap string
	sourceREST       string
	destREST         string
	sourceClusterID  string
	destClusterID    string
	linkName         string
	topicPrefix      string
	topicCount       int
	renderedDir      string
	reportsDir       string
	saslUser         string
	saslPassword     string

	svc     *gateway.K8sService
	linkSvc *clusterlink.ConfluentCloudService
}

func newEnv(t *testing.T) *env {
	t.Helper()
	count, err := strconv.Atoi(envOr("KCP_RS_TOPIC_COUNT", "4"))
	require.NoError(t, err, "KCP_RS_TOPIC_COUNT must be a number")
	e := &env{
		namespace: envOr("KCP_RS_NAMESPACE", "confluent"),
		gateway:   envOr("KCP_RS_GATEWAY_NAME", "rs-gateway"),
		route:     envOr("KCP_RS_ROUTE_NAME", "rs-route"),
		domains: routeconversion.Domains{
			Source: envOr("KCP_RS_SOURCE_DOMAIN", "source-domain"), SourceID: envOr("KCP_RS_SOURCE_BOOTSTRAP_ID", "SOURCE"),
			Dest: envOr("KCP_RS_DEST_DOMAIN", "destination-domain"), DestID: envOr("KCP_RS_DEST_BOOTSTRAP_ID", "DESTINATION"),
		},
		sourceBootstrap:  os.Getenv("KCP_RS_SOURCE_BOOTSTRAP"),
		destBootstrap:    os.Getenv("KCP_RS_DEST_BOOTSTRAP"),
		gatewayBootstrap: envOr("KCP_RS_GATEWAY_BOOTSTRAP", "bootstrap.gw.local:9595"),
		sourceREST:       os.Getenv("KCP_RS_SOURCE_REST_ENDPOINT"),
		destREST:         os.Getenv("KCP_RS_DEST_REST_ENDPOINT"),
		sourceClusterID:  os.Getenv("KCP_RS_SOURCE_CLUSTER_ID"),
		destClusterID:    os.Getenv("KCP_RS_DEST_CLUSTER_ID"),
		linkName:         envOr("KCP_RS_CLUSTER_LINK_NAME", "rs-link"),
		topicPrefix:      envOr("KCP_RS_TOPIC_PREFIX", "rs-topic-"),
		topicCount:       count,
		renderedDir:      envOr("KCP_RS_RENDERED_DIR", "/workspace/rendered"),
		reportsDir:       os.Getenv("KCP_RS_REPORTS_DIR"),
		saslUser:         os.Getenv("KCP_RS_DEST_SASL_USER"),
		saslPassword:     os.Getenv("KCP_RS_DEST_SASL_PASSWORD"),

		svc:     gateway.NewK8sService(""),
		linkSvc: clusterlink.NewConfluentCloudService(http.DefaultClient),
	}
	for name, v := range map[string]string{
		"KCP_RS_SOURCE_BOOTSTRAP": e.sourceBootstrap, "KCP_RS_DEST_BOOTSTRAP": e.destBootstrap,
		"KCP_RS_SOURCE_REST_ENDPOINT": e.sourceREST, "KCP_RS_DEST_REST_ENDPOINT": e.destREST,
		"KCP_RS_SOURCE_CLUSTER_ID": e.sourceClusterID, "KCP_RS_DEST_CLUSTER_ID": e.destClusterID,
		"KCP_RS_DEST_SASL_USER": e.saslUser, "KCP_RS_DEST_SASL_PASSWORD": e.saslPassword,
	} {
		require.NotEmptyf(t, v, "%s must be set (run the suite with run.sh)", name)
	}
	return e
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// topic is the zero-padded link topic name for an index (1 -> rs-topic-001),
// matching setup.sh.
func (e *env) topic(i int) string { return fmt.Sprintf("%s%03d", e.topicPrefix, i) }

// linkTopics is every topic setup.sh put on the link, sorted.
func (e *env) linkTopics() []string {
	out := make([]string, 0, e.topicCount)
	for i := 1; i <= e.topicCount; i++ {
		out = append(out, e.topic(i))
	}
	sort.Strings(out)
	return out
}

// domainOf is the streaming domain that reaches side.
func (e *env) domainOf(side string) string {
	if side == sourceSide {
		return e.domains.Source
	}
	return e.domains.Dest
}

// writeManifest writes a reversible static migration of every link topic with
// writableOn set, and returns its path and migration id ("rs-<name>"). Each
// extra is a YAML block placed under reversibleStaticMigration, written as at
// the top level (for example "policies:\n  reverseBatchSize: 2").
func (e *env) writeManifest(t *testing.T, name, writableOn string, extra ...string) (path, id string) {
	t.Helper()
	id = "rs-" + name
	topics := make([]string, 0, e.topicCount)
	for _, tp := range e.linkTopics() {
		topics = append(topics, strconv.Quote(tp))
	}
	var more strings.Builder
	for _, block := range extra {
		for _, line := range strings.Split(strings.TrimRight(block, "\n"), "\n") {
			more.WriteString("    " + line + "\n")
		}
	}
	manifest := fmt.Sprintf(`apiVersion: kcp.confluent.io/v1alpha1
kind: GatewayMigration
metadata:
  name: %s
spec:
  source:
    type: confluent-platform
    clusterId: %q
    restEndpoint: %q
    bootstrapServers: [%q]
    credentials: %s
  target:
    type: confluent-platform
    clusterId: %q
    kafka:
      bootstrapServers: [%q]
      restEndpoint: %q
      clusterCredentials: %s
  clusterLink:
    name: %q
    linkCredentials: %s
    sourceLinkCredentials: %s
  gateway:
    namespace: %q
    cr-name: %q
  reversibleStaticMigration:
    route:
      name: %q
      streamingDomains:
        - name: %q
          clusterId: %q
        - name: %q
          clusterId: %q
    writableOn: %q
    topicGroup:
      - topics: [%s]
%s`, id,
		e.sourceClusterID, e.sourceREST, e.sourceBootstrap, filepath.Join(e.renderedDir, "source-creds.yaml"),
		e.destClusterID, e.destBootstrap, e.destREST, filepath.Join(e.renderedDir, "dest-kafka-creds.yaml"),
		e.linkName, filepath.Join(e.renderedDir, "link-creds.yaml"), filepath.Join(e.renderedDir, "source-link-creds.yaml"),
		e.namespace, e.gateway,
		e.route, e.domains.Source, e.sourceClusterID, e.domains.Dest, e.destClusterID,
		writableOn, strings.Join(topics, ", "), more.String())
	path = filepath.Join(e.renderedDir, id+".yaml")
	require.NoError(t, os.WriteFile(path, []byte(manifest), 0o600), "write the migration manifest")
	e.saveReport(t, id+".yaml", manifest)
	return path, id
}

// cancelAfter stops a run right after the named FSM state (or the
// reverse_accepted checkpoint), as an abrupt exit would.
func cancelAfter(state string) map[string]string {
	return map[string]string{killpoint.EnvVar: state}
}

// failAt makes the named workflow step (an FSM event) fail the way a real
// failure of it would.
func failAt(step string) map[string]string {
	return map[string]string{killpoint.FailEnvVar: step}
}

// holdAfter holds a run after the named FSM state: kcp creates file+".held"
// on reaching it and waits until file exists.
func holdAfter(state, file string) map[string]string {
	return map[string]string{killpoint.HoldEnvVar: state, killpoint.HoldFileEnvVar: file}
}

// execute runs `kcp migration cutover execute --migration-yaml manifest`
// (plus extraArgs) with the seam env (nil for a plain run). Its combined
// output is returned, logged in full and saved as logName in the test's
// folder, with the exit result.
func (e *env) execute(t *testing.T, logName, manifest string, env map[string]string, extraArgs []string) (string, error) {
	t.Helper()
	return e.runKCP(t, logName, "", env, nil, append([]string{"migration", "cutover", "execute", "--migration-yaml", manifest}, extraArgs...)...)
}

// executeLogged is execute in a fresh working directory, so the kcp.log kcp
// writes there holds this run only (the console output carries no
// timestamps). It also returns that kcp.log, saved beside the run's output as
// <logName without .log>.kcp.log.
func (e *env) executeLogged(t *testing.T, logName, manifest string, env map[string]string, extraArgs []string) (out, kcpLog string, err error) {
	t.Helper()
	dir := t.TempDir()
	out, err = e.runKCP(t, logName, dir, env, nil, append([]string{"migration", "cutover", "execute", "--migration-yaml", manifest}, extraArgs...)...)
	raw, readErr := os.ReadFile(filepath.Join(dir, "kcp.log"))
	require.NoError(t, readErr, "read the run's kcp.log")
	e.saveReport(t, strings.TrimSuffix(logName, ".log")+".kcp.log", string(raw))
	return out, string(raw), err
}

// dryRun runs execute with --dry-run.
func (e *env) dryRun(t *testing.T, logName, manifest string) (string, error) {
	t.Helper()
	return e.execute(t, logName, manifest, nil, []string{"--dry-run"})
}

// holdPollInterval and holdTimeout bound executeHeld's wait for kcp to reach
// its hold point.
const (
	holdPollInterval = 500 * time.Millisecond
	holdTimeout      = 5 * time.Minute
)

// executeHeld runs execute held after state: once kcp reaches it, whileHeld
// runs against the live world, then kcp is released and runs on. Returns
// kcp's output and process error, as execute does.
func (e *env) executeHeld(t *testing.T, logName, manifest, state string, whileHeld func(), extraArgs []string) (string, error) {
	t.Helper()
	release := filepath.Join(t.TempDir(), "release")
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
		out, err := e.execute(t, logName, manifest, holdAfter(state, release), extraArgs)
		done <- result{out, err}
	}()

	deadline := time.Now().Add(holdTimeout)
	for {
		if _, err := os.Stat(release + ".held"); err == nil {
			break
		}
		require.Falsef(t, time.Now().After(deadline), "kcp must reach its hold point after %q within %s", state, holdTimeout)
		select {
		case r := <-done:
			received = true
			require.FailNowf(t, "kcp exited before its hold point",
				"kcp must reach its hold point after %q, but exited first (error: %v). Output:\n%s", state, r.err, r.out)
		case <-time.After(holdPollInterval):
		}
	}
	t.Logf("\nKCP HELD: paused after %q; changing the world now", state)
	if whileHeld != nil {
		whileHeld()
	}
	releaseKCP()
	t.Logf("\nKCP RELEASED: the run continues from %q", state)
	select {
	case r := <-done:
		received = true
		return r.out, r.err
	case <-time.After(executeTimeout + time.Minute):
		t.Fatalf("the held kcp run did not return within %s of its release", executeTimeout+time.Minute)
		return "", nil
	}
}

// runKCP execs the in-pod kcp binary in dir ("" for the test's own working
// directory). Its combined output is streamed line by line to onLine (nil for
// none) while it runs, so a test can act at a precise point of the run, and is
// returned, logged in full and saved as logName in the test's folder, with the
// exit result.
func (e *env) runKCP(t *testing.T, logName, dir string, seam map[string]string, onLine func(string), args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), executeTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, kcpBinary, args...)
	cmd.Dir = dir
	cmd.Env = os.Environ()
	desc := "kcp " + strings.Join(args, " ")
	if len(seam) > 0 {
		keys := make([]string, 0, len(seam))
		for k := range seam {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var set []string
		for _, k := range keys {
			set = append(set, k+"="+seam[k])
		}
		cmd.Env = append(cmd.Env, set...)
		desc += "    [" + strings.Join(set, " ") + "]"
	}
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	var buf bytes.Buffer
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			line := sc.Text()
			buf.WriteString(line + "\n")
			if onLine != nil {
				onLine(line)
			}
		}
		_, _ = io.Copy(io.Discard, pr)
	}()
	err := cmd.Start()
	if err == nil {
		err = cmd.Wait()
	}
	_ = pw.Close()
	wg.Wait()
	out := buf.String()

	t.Logf("\n===== RAW KCP RUN: %s\n%s\n----- process exit: err=%v -----\n", desc, out, err)
	e.saveReport(t, logName, fmt.Sprintf("$ %s\n\n%s\n----- process exit: err=%v -----\n", desc, out, err))
	return out, err
}

// testReportDir is this test's folder in the run's reports dir, created on first
// use; "" when reports are off (KCP_RS_REPORTS_DIR unset).
func (e *env) testReportDir(t *testing.T) string {
	t.Helper()
	if e.reportsDir == "" {
		return ""
	}
	dir := filepath.Join(e.reportsDir, t.Name())
	require.NoError(t, os.MkdirAll(dir, 0o755), "create the test's report folder")
	return dir
}

// saveReport writes one file into the test's report folder; a no-op when
// reports are off.
func (e *env) saveReport(t *testing.T, name, content string) {
	t.Helper()
	dir := e.testReportDir(t)
	if dir == "" {
		return
	}
	require.NoErrorf(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644), "write report %s", name)
}

// workDir is a scratch folder for this test's client configs and logs: the
// test's report folder when reports are on (so the logs are copied out), else
// a temp dir.
func (e *env) workDir(t *testing.T) string {
	t.Helper()
	if dir := e.testReportDir(t); dir != "" {
		return dir
	}
	return t.TempDir()
}

// gatewayClientConfig writes the properties a Kafka CLI client needs to reach
// the gateway (TLS, trusting its self-signed certificate) into dir.
func (e *env) gatewayClientConfig(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "gw-client.properties")
	props := fmt.Sprintf("security.protocol=SSL\nssl.truststore.location=%s\nssl.truststore.password=%s\n", gatewayTruststore, gatewayTruststorePassword)
	require.NoError(t, os.WriteFile(path, []byte(props), 0o644))
	return path
}
