//go:build e2e

package routeconversion

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/confluentinc/kcp/integration-tests/e2ekit"
	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// executeTimeout bounds one kcp run (fence, a detection window, sync, switch,
// each with a hot reload on every gateway pod).
const executeTimeout = 10 * time.Minute

// minDetect is the shortest detectUnroutedCommitsDuration a manifest accepts;
// every test uses it unless it needs a longer window.
const minDetect = 10 * time.Second

// In-pod paths rc-runner.yaml mounts.
const (
	gatewayTruststore      = "/etc/rc-gw-trust/truststore.jks"
	destTruststore         = "/etc/rc-dest-tls/truststore.jks"
	destTruststorePassword = "/etc/rc-dest-tls/jksPassword.txt"
)

// env is the live topology, read from the KCP_RC_* environment run.sh passes
// (setup.sh's .env) plus the two secret-backed pod-spec vars.
type env struct {
	*e2ekit.KCP
	e2ekit.Gateway
	domains          Domains
	sourceBootstrap  string
	destBootstrap    string
	gatewayBootstrap string
	restEndpoint     string
	destClusterID    string
	linkName         string
	topicPrefix      string
	orphanTopic      string
	renderedDir      string
	saslUser         string
	saslPassword     string

	linkSvc *clusterlink.ConfluentCloudService
}

func newEnv(t *testing.T) *env {
	t.Helper()
	envOr := e2ekit.EnvOr
	e := &env{
		KCP: &e2ekit.KCP{Binary: "/workspace/kcp", Timeout: executeTimeout, ReportsDir: os.Getenv("KCP_RC_REPORTS_DIR")},
		Gateway: e2ekit.Gateway{
			Svc:         gateway.NewK8sService(""),
			Namespace:   envOr("KCP_RC_NAMESPACE", "confluent"),
			GatewayName: envOr("KCP_RC_GATEWAY_NAME", "rc-gateway"),
			RouteName:   envOr("KCP_RC_ROUTE_NAME", "rc-route"),
		},
		domains: Domains{
			Source: envOr("KCP_RC_SOURCE_DOMAIN", "source-domain"), SourceID: envOr("KCP_RC_SOURCE_BOOTSTRAP_ID", "SOURCE"),
			Dest: envOr("KCP_RC_DEST_DOMAIN", "destination-domain"), DestID: envOr("KCP_RC_DEST_BOOTSTRAP_ID", "DESTINATION"),
		},
		sourceBootstrap:  os.Getenv("KCP_RC_SOURCE_BOOTSTRAP"),
		destBootstrap:    os.Getenv("KCP_RC_DEST_BOOTSTRAP"),
		gatewayBootstrap: envOr("KCP_RC_GATEWAY_BOOTSTRAP", "bootstrap.gw.local:9595"),
		restEndpoint:     os.Getenv("KCP_RC_REST_ENDPOINT"),
		destClusterID:    os.Getenv("KCP_RC_DEST_CLUSTER_ID"),
		linkName:         envOr("KCP_RC_CLUSTER_LINK_NAME", "rc-link"),
		topicPrefix:      envOr("KCP_RC_TOPIC_PREFIX", "rc-topic-"),
		orphanTopic:      envOr("KCP_RC_ORPHAN_TOPIC", "rc-orphan"),
		renderedDir:      envOr("KCP_RC_RENDERED_DIR", "/workspace/rendered"),
		saslUser:         os.Getenv("KCP_RC_DEST_SASL_USER"),
		saslPassword:     os.Getenv("KCP_RC_DEST_SASL_PASSWORD"),

		linkSvc: clusterlink.NewConfluentCloudService(http.DefaultClient),
	}
	for name, v := range map[string]string{
		"KCP_RC_SOURCE_BOOTSTRAP": e.sourceBootstrap, "KCP_RC_DEST_BOOTSTRAP": e.destBootstrap,
		"KCP_RC_REST_ENDPOINT": e.restEndpoint, "KCP_RC_DEST_CLUSTER_ID": e.destClusterID,
		"KCP_RC_DEST_SASL_USER": e.saslUser, "KCP_RC_DEST_SASL_PASSWORD": e.saslPassword,
	} {
		require.NotEmptyf(t, v, "%s must be set (run the suite with run.sh)", name)
	}
	return e
}

// topic is the zero-padded link topic name for an index (1 -> rc-topic-001),
// matching setup.sh.
func (e *env) topic(i int) string { return fmt.Sprintf("%s%03d", e.topicPrefix, i) }

// The migration id kcp prints is "rc-<name>"; a zero detect omits the commits window.
func (e *env) writeManifest(t *testing.T, name string, detect time.Duration) (path, id string) {
	t.Helper()
	policies := ""
	if detect > 0 {
		policies = fmt.Sprintf("    policies:\n      detectUnroutedCommitsDuration: %s\n", detect)
	}
	return e.writeManifestWithPolicies(t, name, policies)
}

// Takes the conversion's policies block verbatim, for a test that writes an explicit window.
func (e *env) writeManifestWithPolicies(t *testing.T, name, policies string) (path, id string) {
	t.Helper()
	id = "rc-" + name
	manifest := fmt.Sprintf(`apiVersion: kcp.confluent.io/v1alpha1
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
  dynamicToStaticConversion:
    route:
      name: %q
      targetStreamingDomain: %q
%s`, id, e.sourceBootstrap, filepath.Join(e.renderedDir, "source-creds.yaml"),
		e.destClusterID, e.destBootstrap, e.restEndpoint, filepath.Join(e.renderedDir, "dest-kafka-creds.yaml"),
		e.linkName, e.destBootstrap, filepath.Join(e.renderedDir, "link-creds.yaml"),
		e.Namespace, e.GatewayName, e.RouteName, e.domains.Dest, policies)
	path = filepath.Join(e.renderedDir, id+".yaml")
	require.NoError(t, os.WriteFile(path, []byte(manifest), 0o600), "write the conversion manifest")
	e.SaveReport(t, "manifest.yaml", manifest)
	return path, id
}

// The CFK operator, as e2e_install_operator installs it
// (integration-tests/lib/cp-e2e-env.sh): Helm release confluent-operator, its
// pods labelled app=confluent-operator.
const (
	operatorDeployment = "confluent-operator"
	operatorPodLabel   = "app=confluent-operator"
)

// kubeClient is a clientset for the runner pod's service account.
func kubeClient(t *testing.T) kubernetes.Interface {
	t.Helper()
	cfg, err := rest.InClusterConfig()
	require.NoError(t, err, "in-cluster config (the suite runs in the runner pod)")
	cs, err := kubernetes.NewForConfig(cfg)
	require.NoError(t, err, "build the clientset")
	return cs
}

// scaleOperator sets the CFK operator Deployment's replicas.
func (e *env) scaleOperator(t *testing.T, ctx context.Context, cs kubernetes.Interface, replicas int32) {
	t.Helper()
	deps := cs.AppsV1().Deployments(e.Namespace)
	scale, err := deps.GetScale(ctx, operatorDeployment, metav1.GetOptions{})
	require.NoError(t, err, "read the operator's scale")
	scale.Spec.Replicas = replicas
	_, err = deps.UpdateScale(ctx, operatorDeployment, scale, metav1.UpdateOptions{})
	require.NoErrorf(t, err, "scale the operator to %d", replicas)
}

// operatorPods lists the CFK operator's pods, terminating ones included. It
// returns the error rather than failing the test, because it's polled from
// require.Eventually, which runs its condition off the test goroutine.
func (e *env) operatorPods(ctx context.Context, cs kubernetes.Interface) ([]corev1.Pod, error) {
	pods, err := cs.CoreV1().Pods(e.Namespace).List(ctx, metav1.ListOptions{LabelSelector: operatorPodLabel})
	if err != nil {
		return nil, err
	}
	return pods.Items, nil
}

// stopOperator scales the CFK operator to 0 and waits until none of its pods
// is listed, so not even a terminating pod can still reconcile a CR change.
// The gateway pods keep running, but no change to the gateway CR reaches
// them. When the test ends it scales the operator back to 1, waits for it to
// be Ready, then waits for it to accept the gateway CR, so the next test's
// reset starts from a settled gateway.
func (e *env) stopOperator(t *testing.T, ctx context.Context) {
	t.Helper()
	cs := kubeClient(t)
	// Registered before the scale-down, so a failure anywhere after it still
	// brings the operator back. Scaling a running operator to 1 is a no-op.
	t.Cleanup(func() {
		ctx := context.Background()
		e.scaleOperator(t, ctx, cs, 1)
		require.Eventually(t, func() bool {
			pods, err := e.operatorPods(ctx, cs)
			if err != nil {
				return false
			}
			for _, p := range pods {
				for _, c := range p.Status.Conditions {
					if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
						return true
					}
				}
			}
			return false
		}, 3*time.Minute, 2*time.Second, "the operator must come back Ready")
		require.NoError(t, e.Svc.WaitForGatewayAccepted(ctx, e.Namespace, e.GatewayName, 2*time.Second, 3*time.Minute),
			"the restored operator must accept the gateway CR")
		t.Logf("\nCFK OPERATOR RESTORED ▸ %s scaled back to 1 and the gateway CR accepted", operatorDeployment)
	})
	e.scaleOperator(t, ctx, cs, 0)
	require.Eventually(t, func() bool {
		pods, err := e.operatorPods(ctx, cs)
		return err == nil && len(pods) == 0
	}, 2*time.Minute, 2*time.Second, "every operator pod must be gone")
	t.Logf("\nCFK OPERATOR STOPPED ▸ %s scaled to 0, no operator pod left: gateway CR changes no longer reach the pods", operatorDeployment)
}

// dryRun runs `kcp migration cutover execute --migration-yaml manifest --dry-run`.
func (e *env) dryRun(t *testing.T, report, manifest string) (string, error) {
	t.Helper()
	return e.Execute(t, report, manifest, nil, nil, "--dry-run")
}
