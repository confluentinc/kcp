//go:build e2e

package reversiblestatic

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/confluentinc/kcp/integration-tests/e2ekit"
	routeconversion "github.com/confluentinc/kcp/integration-tests/route-conversion"
	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/migration/rs"
	"github.com/stretchr/testify/require"
)

// executeTimeout bounds one kcp run: the lag wait, the fence, the reversal and
// its settle wait, and the switch, each gateway change with a hot reload on
// every gateway pod.
const executeTimeout = 10 * time.Minute

// In-pod paths rs-runner.yaml mounts.
const (
	gatewayTruststore          = "/etc/rs-gw-trust/truststore.jks"
	destTruststore             = "/etc/rs-dest-tls/truststore.jks"
	destTruststorePasswordFile = "/etc/rs-dest-tls/jksPassword.txt"
)

// The two clusters, each hosting one copy of the link.
const (
	sourceSide = "source"
	destSide   = "destination"
)

var migration = e2ekit.Outcome{
	Completed:   "Migration completed: %s",
	NothingToDo: " — nothing to do: no topic in it still needs migrating",
}

// env is the live topology, read from the KCP_RS_* environment run.sh passes
// (setup.sh's .env) plus the two secret-backed pod-spec vars.
type env struct {
	*e2ekit.KCP
	e2ekit.Gateway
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
	saslUser         string
	saslPassword     string

	linkSvc *clusterlink.ConfluentCloudService
}

// newEnv also logs the route and both copies' rows if the test fails.
func newEnv(t *testing.T) *env {
	t.Helper()
	envOr := e2ekit.EnvOr
	count, err := strconv.Atoi(envOr("KCP_RS_TOPIC_COUNT", "4"))
	require.NoError(t, err, "KCP_RS_TOPIC_COUNT must be a number")
	e := &env{
		KCP: &e2ekit.KCP{Binary: "/workspace/kcp", Timeout: executeTimeout, ReportsDir: os.Getenv("KCP_RS_REPORTS_DIR")},
		Gateway: e2ekit.Gateway{
			Svc:         gateway.NewK8sService(""),
			Namespace:   envOr("KCP_RS_NAMESPACE", "confluent"),
			GatewayName: envOr("KCP_RS_GATEWAY_NAME", "rs-gateway"),
			RouteName:   envOr("KCP_RS_ROUTE_NAME", "rs-route"),
		},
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
		saslUser:         os.Getenv("KCP_RS_DEST_SASL_USER"),
		saslPassword:     os.Getenv("KCP_RS_DEST_SASL_PASSWORD"),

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
	t.Cleanup(func() {
		if t.Failed() {
			e.logWorld(t)
		}
	})
	return e
}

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

func (e *env) bootstrapID(domain string) string {
	if domain == e.domains.Source {
		return e.domains.SourceID
	}
	return e.domains.DestID
}

func (e *env) kafka(side string) e2ekit.Cluster {
	if side == sourceSide {
		return e2ekit.Cluster{Name: side, Bootstrap: e.sourceBootstrap, ClientID: "kcp-reversible-static-e2e"}
	}
	return e2ekit.Cluster{Name: side, Bootstrap: e.destBootstrap, SASLUser: e.saslUser, SASLPassword: e.saslPassword, ClientID: "kcp-reversible-static-e2e"}
}

// writeManifest writes a reversible static migration of every link topic with
// writableOn set, and returns its path and migration id ("rs-<name>").
func (e *env) writeManifest(t *testing.T, name, writableOn string) (path, id string) {
	t.Helper()
	return e.writeManifestWith(t, name, writableOn, pausedBothEnabled)
}

// offsetSyncDecl is spec.reversibleStaticMigration.consumerOffsetSync (pause,
// and the baseline "enabled" or "disabled" per copy) and
// policies.consumerOffsetSyncDrainDuration. With pause kcp turns the link's
// offset sync off for the cutover; the link carries the offsets either way.
type offsetSyncDecl struct {
	pause          bool
	source, target string
	drain          time.Duration
}

var pausedBothEnabled = &offsetSyncDecl{pause: true, source: "enabled", target: "enabled"}

// writeManifestWith is writeManifest with decl declared, or no
// consumerOffsetSync when it is nil.
func (e *env) writeManifestWith(t *testing.T, name, writableOn string, decl *offsetSyncDecl) (path, id string) {
	t.Helper()
	id = "rs-" + name
	topics := make([]string, 0, e.topicCount)
	for _, tp := range e.linkTopics() {
		topics = append(topics, strconv.Quote(tp))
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
`, id,
		e.sourceClusterID, e.sourceREST, e.sourceBootstrap, filepath.Join(e.renderedDir, "source-creds.yaml"),
		e.destClusterID, e.destBootstrap, e.destREST, filepath.Join(e.renderedDir, "dest-kafka-creds.yaml"),
		e.linkName, filepath.Join(e.renderedDir, "link-creds.yaml"), filepath.Join(e.renderedDir, "source-link-creds.yaml"),
		e.Namespace, e.GatewayName,
		e.RouteName, e.domains.Source, e.sourceClusterID, e.domains.Dest, e.destClusterID,
		writableOn, strings.Join(topics, ", "))
	if decl != nil {
		manifest += fmt.Sprintf("    consumerOffsetSync:\n      pause: %t\n      baseline:\n        source: %s\n        target: %s\n", decl.pause, decl.source, decl.target)
		if decl.drain > 0 {
			manifest += fmt.Sprintf("    policies:\n      consumerOffsetSyncDrainDuration: %s\n", decl.drain)
		}
	}
	path = filepath.Join(e.renderedDir, id+".yaml")
	require.NoError(t, os.WriteFile(path, []byte(manifest), 0o600), "write the migration manifest")
	e.SaveReport(t, id+".yaml", manifest)
	return path, id
}

// stepDescriptions is how "failed during <description>" names each rs step.
var stepDescriptions = map[string]string{
	rs.EventFence:             "fencing route",
	rs.EventPauseOffsetSync:   "pausing consumer offset sync",
	rs.EventVerifyFence:       "verifying fence",
	rs.EventReverse:           "reversing mirror topics",
	rs.EventAwaitSettled:      "waiting for the reversal to settle",
	rs.EventSwitch:            "switching route",
	rs.EventRestoreOffsetSync: "restoring consumer offset sync",
	rs.EventAwaitMirrors:      "confirming the mirrors back (post-migration; clients are not affected)",
}

// requireFailedAt asserts a run exited non-zero with step (an rs event) as the
// step that failed.
func requireFailedAt(t *testing.T, out string, err error, step string) {
	t.Helper()
	desc, ok := stepDescriptions[step]
	require.Truef(t, ok, "%q is not an rs workflow step", step)
	require.Errorf(t, err, "the run must fail at %s", step)
	require.Containsf(t, out, "failed during "+desc, "the failure must be the %s step's", step)
}
