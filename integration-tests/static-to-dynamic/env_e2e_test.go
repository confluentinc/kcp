//go:build e2e

package statictodynamic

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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/stretchr/testify/require"
)

// kcpBinary is the in-pod path run.sh copies the linux kcp binary to.
const kcpBinary = "/workspace/kcp"

// executeTimeout bounds one kcp run: a conversion always rolls the gateway
// pods, and a refused or dry run is far quicker.
const executeTimeout = 10 * time.Minute

// gatewayCRFile is the gateway CR setup.sh rendered, copied into the runner's
// rendered dir by run.sh: the source of the starting route every reset puts back.
const gatewayCRFile = "gateway-static-to-dynamic.yaml"

// In-pod paths s2d-runner.yaml mounts.
const (
	gatewayTruststore         = "/etc/s2d-gw-trust/truststore.jks"
	gatewayTruststorePassword = "changeit"
)

// Lines kcp prints that the tests assert on (cmd/migration/cutover/execute,
// internal/services/migplan, internal/services/migration/s2d,
// internal/services/gateway/failure_text.go).
const (
	completedLine     = "Route conversion completed: %s"
	nothingToDoSuffix = " — nothing to do: the route is already dynamic on its source domain"
	feasibleFooter    = "Plan: route to dynamic on its source  (plan ready)"
	planHeader        = "Conversion plan · route %q → dynamic on its source (adds %s)"
	dryRunDone        = "dry-run complete: reconcile plan produced for %s"
	refusedLine       = "reconcile plan refused"
	// The fixed tail of gateway.ConvertUnconfirmedWarning for a convert that
	// reached the CR but was never confirmed (not a definite rejection).
	convertUnconfirmedTail = "the dynamic route reached the Gateway CR but was not confirmed on every Gateway pod — restoring the static route (both routes send every topic to the source, so restoring is safe)"
	staticRestored         = "Static route restored — traffic unchanged, every topic still on the source"
	restoreFailed          = "additionally, restoring the static route failed"
)

// env is the live topology, read from the KCP_S2D_* environment run.sh passes
// (setup.sh's .env) plus the two secret-backed pod-spec vars.
type env struct {
	mode             string
	namespace        string
	gateway          string
	route            string
	domains          Domains
	sourceBootstrap  string
	destBootstrap    string
	gatewayBootstrap string
	restEndpoint     string
	destClusterID    string
	linkName         string
	topicPrefix      string
	renderedDir      string
	reportsDir       string
	saslUser         string
	saslPassword     string

	svc     *gateway.K8sService
	linkSvc *clusterlink.ConfluentCloudService
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{
		mode:      envOr("KCP_S2D_GATEWAY_MODE", "hot-reload"),
		namespace: envOr("KCP_S2D_NAMESPACE", "confluent"),
		gateway:   envOr("KCP_S2D_GATEWAY_NAME", "s2d-gateway"),
		route:     envOr("KCP_S2D_ROUTE_NAME", "s2d-route"),
		domains: Domains{
			Source: envOr("KCP_S2D_SOURCE_DOMAIN", "source-domain"), SourceID: envOr("KCP_S2D_SOURCE_BOOTSTRAP_ID", "SOURCE"),
			Dest: envOr("KCP_S2D_DEST_DOMAIN", "destination-domain"), DestID: envOr("KCP_S2D_DEST_BOOTSTRAP_ID", "DESTINATION"),
		},
		sourceBootstrap:  os.Getenv("KCP_S2D_SOURCE_BOOTSTRAP"),
		destBootstrap:    os.Getenv("KCP_S2D_DEST_BOOTSTRAP"),
		gatewayBootstrap: envOr("KCP_S2D_GATEWAY_BOOTSTRAP", "bootstrap.gw.local:9595"),
		restEndpoint:     os.Getenv("KCP_S2D_REST_ENDPOINT"),
		destClusterID:    os.Getenv("KCP_S2D_DEST_CLUSTER_ID"),
		linkName:         envOr("KCP_S2D_CLUSTER_LINK_NAME", "s2d-link"),
		topicPrefix:      envOr("KCP_S2D_TOPIC_PREFIX", "s2d-topic-"),
		renderedDir:      envOr("KCP_S2D_RENDERED_DIR", "/workspace/rendered"),
		reportsDir:       os.Getenv("KCP_S2D_REPORTS_DIR"),
		saslUser:         os.Getenv("KCP_S2D_DEST_SASL_USER"),
		saslPassword:     os.Getenv("KCP_S2D_DEST_SASL_PASSWORD"),

		svc:     gateway.NewK8sService(""),
		linkSvc: clusterlink.NewConfluentCloudService(http.DefaultClient),
	}
	for name, v := range map[string]string{
		"KCP_S2D_SOURCE_BOOTSTRAP": e.sourceBootstrap, "KCP_S2D_DEST_BOOTSTRAP": e.destBootstrap,
		"KCP_S2D_REST_ENDPOINT": e.restEndpoint, "KCP_S2D_DEST_CLUSTER_ID": e.destClusterID,
		"KCP_S2D_DEST_SASL_USER": e.saslUser, "KCP_S2D_DEST_SASL_PASSWORD": e.saslPassword,
	} {
		require.NotEmptyf(t, v, "%s must be set (run the suite with run.sh)", name)
	}
	t.Logf("gateway mode: %s", e.mode)
	return e
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// topic is the zero-padded topic name for an index (1 -> s2d-topic-001),
// matching setup.sh.
func (e *env) topic(i int) string { return fmt.Sprintf("%s%03d", e.topicPrefix, i) }

// manifestHead is the GatewayMigration up to (not including) its migration
// section, shared by the conversion and the dynamicMigration manifests.
func (e *env) manifestHead(id string) string {
	return fmt.Sprintf(`apiVersion: kcp.confluent.io/v1alpha1
kind: GatewayMigration
metadata:
  name: %s
spec:
  source:
    type: apache-kafka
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
    bootstrapServers: [%q]
    linkCredentials: %s
  gateway:
    namespace: %q
    cr-name: %q
`, id, e.sourceBootstrap, filepath.Join(e.renderedDir, "source-creds.yaml"),
		e.destClusterID, e.destBootstrap, e.restEndpoint, filepath.Join(e.renderedDir, "dest-kafka-creds.yaml"),
		e.linkName, e.destBootstrap, filepath.Join(e.renderedDir, "link-creds.yaml"),
		e.namespace, e.gateway)
}

// writeManifest writes a staticToDynamicConversion manifest for the suite's
// route and returns its path and migration id ("s2d-<name>"). policies is the
// section's policies block verbatim ("" for none), indented under the section.
func (e *env) writeManifest(t *testing.T, name, policies string) (path, id string) {
	t.Helper()
	id = "s2d-" + name
	manifest := e.manifestHead(id) + fmt.Sprintf(`  staticToDynamicConversion:
    route:
      name: %q
      targetStreamingDomain: %q
%s`, e.route, e.domains.Dest, policies)
	return e.saveManifest(t, id, manifest)
}

// writeDynamicManifest writes a dynamicMigration manifest for the suite's route
// over topics: the topic-based migration a converted route is meant to start.
func (e *env) writeDynamicManifest(t *testing.T, name string, topics ...string) (path, id string) {
	t.Helper()
	id = "s2d-" + name
	var list strings.Builder
	for _, tp := range topics {
		fmt.Fprintf(&list, "          - %q\n", tp)
	}
	manifest := e.manifestHead(id) + fmt.Sprintf(`  dynamicMigration:
    route:
      name: %q
      targetStreamingDomain: %q
    topicGroup:
      - topics:
%s`, e.route, e.domains.Dest, list.String())
	return e.saveManifest(t, id, manifest)
}

func (e *env) saveManifest(t *testing.T, id, manifest string) (path, gotID string) {
	t.Helper()
	path = filepath.Join(e.renderedDir, id+".yaml")
	require.NoError(t, os.WriteFile(path, []byte(manifest), 0o600), "write manifest %s", id)
	e.saveReport(t, id+".manifest.yaml", manifest)
	return path, id
}

// execute runs `kcp migration cutover execute --migration-yaml manifest`; see runKCP.
func (e *env) execute(t *testing.T, report, manifest string) (string, error) {
	t.Helper()
	return e.runKCP(t, report, "migration", "cutover", "execute", "--migration-yaml", manifest)
}

// dryRun runs `kcp migration cutover execute --migration-yaml manifest --dry-run`.
func (e *env) dryRun(t *testing.T, report, manifest string) (string, error) {
	t.Helper()
	return e.runKCP(t, report, "migration", "cutover", "execute", "--migration-yaml", manifest, "--dry-run")
}

// runKCP execs the in-pod kcp binary and returns its combined output, logged in
// full and saved as report in the test's folder, with the exit result.
func (e *env) runKCP(t *testing.T, report string, args ...string) (string, error) {
	t.Helper()
	return e.runKCPWith(t, report, nil, nil, args...)
}

// runKCPWith is runKCP with s's test-only switches (killpoint) set on the run
// (nil for none) and every output line streamed to onLine while kcp runs (nil
// for none), so a test can act at a precise point of the run. onLine runs on
// the output reader's goroutine.
func (e *env) runKCPWith(t *testing.T, report string, s *seam, onLine func(string), args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), executeTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, kcpBinary, args...)
	cmd.Env = os.Environ()
	desc := "kcp " + strings.Join(args, " ")
	if s != nil {
		cmd.Env = append(cmd.Env, s.env...)
		desc += "    [" + strings.Join(s.env, " ") + " -> " + s.effect + "]"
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

	t.Logf("\n"+
		"┌─────────────────────────────────────────────────────────────────────────────┐\n"+
		"│ RAW KCP RUN ▸ %s\n"+
		"└─────────────────────────────────────────────────────────────────────────────┘\n"+
		"%s\n"+
		"───── process exit: err=%v ─────\n", desc, out, err)
	e.saveReport(t, report, fmt.Sprintf("$ %s\n\n%s\n───── process exit: err=%v ─────\n", desc, out, err))
	return out, err
}

// requireCompleted asserts a run converted the route in this run (not a
// nothing-to-do re-run).
func requireCompleted(t *testing.T, out string, err error, id string) {
	t.Helper()
	require.NoError(t, err, "the conversion must complete")
	require.Contains(t, out, fmt.Sprintf(completedLine, id))
	require.NotContains(t, out, nothingToDoSuffix, "a run with work left must not report nothing to do")
}

// requireNothingToDo asserts a run found the route already converted.
func requireNothingToDo(t *testing.T, out string, err error, id string) {
	t.Helper()
	require.NoError(t, err, "a re-run of a finished conversion must succeed")
	require.Contains(t, out, fmt.Sprintf(completedLine, id)+nothingToDoSuffix)
}

// testReportDir is this test's folder in the run's reports dir, created on first
// use; "" when reports are off (KCP_S2D_REPORTS_DIR unset).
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

// reset puts the environment back in the state setup.sh leaves, before every
// test: the route static on the source exactly as the template renders it
// (rewritten with a fresh configId and confirmed on every pod when it differs,
// left alone when it is already that route; the gateway settled either way), the link's
// consumer offset sync off, no suite topic on the destination (the baseline's
// mirror, the client test's watch topic) and no consumer group on either cluster.
func (e *env) reset(t *testing.T, ctx context.Context) {
	t.Helper()
	e.restoreStartRoute(t, ctx)
	e.setOffsetSync(t, ctx, false)
	e.deleteDestTopics(t)
	e.deleteAllGroups(t, sourceCluster)
	e.deleteAllGroups(t, destCluster)
	t.Logf("RESET ▸ route %q static on %s, offset sync off, no suite topic on the destination, no consumer groups", e.route, e.domains.Source)
}
