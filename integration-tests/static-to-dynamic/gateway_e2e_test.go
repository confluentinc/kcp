//go:build e2e

package statictodynamic

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// readCR fetches the live Gateway CR as YAML.
func (e *env) readCR(t *testing.T, ctx context.Context) []byte {
	t.Helper()
	raw, err := e.svc.GetGatewayYAML(ctx, e.namespace, e.gateway)
	require.NoError(t, err, "read the gateway CR")
	return raw
}

// readSpec is the live Gateway CR's spec, re-encoded: what a refused, dry or
// nothing-to-do run must leave untouched (status and metadata move on their own).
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
	r := FindRoute(e.readCR(t, ctx), e.route)
	require.NotNilf(t, r, "route %q must exist in the gateway CR", e.route)
	return r
}

// startRoute is the suite's starting route: the route of the gateway CR
// setup.sh rendered, static on the source with the template's strategy and
// security, whatever a test has done to the live route since.
func (e *env) startRoute(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(e.renderedDir, gatewayCRFile))
	require.NoError(t, err, "read the rendered gateway CR")
	r := FindRoute(raw, e.route)
	require.NotNilf(t, r, "route %q must exist in the rendered gateway CR", e.route)
	return StaticOnSourceRoute(r, e.domains)
}

// replaceRoute writes route as the whole of the suite's route with a fresh
// configId, then waits for the operator to accept it and for every gateway pod
// to report that configId, whether CFK hot-reloads the pods or rolls them (a
// roll is detected from the Deployment generation and gets the longer budget).
// Written during an earlier roll, it also waits that roll out.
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
	}), "every gateway pod must report configId %s", id)
}

// deploymentGeneration is the gateway Deployment's metadata.generation: it
// rises when CFK changes the pod template, that is when it rolls the pods.
func (e *env) deploymentGeneration(t *testing.T, ctx context.Context) int64 {
	t.Helper()
	g, err := e.svc.GetGatewayDeploymentGeneration(ctx, e.namespace, e.gateway)
	require.NoError(t, err, "read the gateway deployment generation")
	return g
}

// restoreStartRoute puts the starting route back and checks it took. When the
// live route already equals the starting route it writes nothing: the patch
// would change only spec.configId, which a gateway with hot reload off may
// never apply (no pod reports the new id unless CFK rolls), so the confirmation
// could never succeed. Either way it then waits for the gateway to settle, so
// no roll an earlier write set off is still running when the test starts.
//
// Security is checked against the live route's own: the operator may default
// fields into it, so tests compare security read back from the CR, never the
// rendered file's.
func (e *env) restoreStartRoute(t *testing.T, ctx context.Context) {
	t.Helper()
	start := e.startRoute(t)
	if EquivalentRoutes(e.liveRoute(t, ctx), start) {
		t.Logf("the live route is already the starting route; no write, waiting for the gateway to settle")
	} else {
		e.replaceRoute(t, ctx, start)
	}
	e.waitSettled(t, ctx)
	e.requireStaticOnSource(t, ctx, e.liveRoute(t, ctx)["security"], "after restoring the starting route")
	require.NotEmptyf(t, e.liveRoute(t, ctx)["security"], "the restored route must carry the template's security")
}

// settleTimeout bounds waitSettled: a 2-pod roll took under a minute in the
// spike; this leaves room for a slow image pull or probe.
const settleTimeout = 10 * time.Minute

// waitSettled waits until the operator has observed the gateway CR's current
// generation, the gateway Deployment's rollout is complete, and exactly its
// replicas of gateway pods exist, every one Ready and none terminating; on a
// hot-reload gateway it then waits for every pod to report the CR's configId
// (waitConfigConverged). It is for a gateway kcp or the harness has already
// written, to let any roll or reload that write set off finish.
func (e *env) waitSettled(t *testing.T, ctx context.Context) {
	t.Helper()
	require.NoError(t, e.svc.WaitForGatewayAccepted(ctx, e.namespace, e.gateway, 2*time.Second, 3*time.Minute),
		"the operator must accept the gateway CR")
	cs := kubeClient(t)
	var last string
	deadline := time.Now().Add(settleTimeout)
	for {
		settled, why, err := e.gatewaySettled(ctx, cs)
		switch {
		case err != nil:
			last = err.Error()
		case settled:
			e.waitConfigConverged(t, ctx)
			return
		default:
			last = why
		}
		require.Falsef(t, time.Now().After(deadline), "the gateway must settle within %s; last seen: %s", settleTimeout, last)
		time.Sleep(2 * time.Second)
	}
}

// configConvergeTimeout bounds waitConfigConverged. Ready pods are not enough on
// a hot-reload gateway: after back-to-back rolls CFK can promote an earlier
// config through its hot-reload canary, and the pods then take a kubelet
// ConfigMap sync to load the CR's current one.
const configConvergeTimeout = 5 * time.Minute

// waitConfigConverged waits, on a hot-reload gateway, until every pod reports
// the CR's current spec.configId, so a following kcp run does not meet pods
// still serving an earlier config (its pod-sync check rightly refuses then).
// A rolling gateway loads the config at pod start, so waitSettled covers it.
func (e *env) waitConfigConverged(t *testing.T, ctx context.Context) {
	t.Helper()
	if e.mode != "hot-reload" {
		return
	}
	var cr struct {
		Spec struct {
			ConfigID string `yaml:"configId"`
		} `yaml:"spec"`
	}
	require.NoError(t, yaml.Unmarshal(e.readCR(t, ctx), &cr), "parse the live gateway CR")
	if cr.Spec.ConfigID == "" {
		return
	}
	require.NoErrorf(t, e.svc.WaitForGatewayConfigID(ctx, e.namespace, e.gateway, gateway.ConfigWaitOptions{
		ConfigID: cr.Spec.ConfigID, PollInterval: 2 * time.Second, HotReloadTimeout: configConvergeTimeout,
	}), "every gateway pod must come to report the CR's configId %s within %s; if they never do, CFK did not propagate the CR's config to the pods",
		cr.Spec.ConfigID, configConvergeTimeout)
}

// gatewaySettled is one waitSettled check; why says what is still moving.
func (e *env) gatewaySettled(ctx context.Context, cs kubernetes.Interface) (bool, string, error) {
	dep, err := cs.AppsV1().Deployments(e.namespace).Get(ctx, e.gateway, metav1.GetOptions{})
	if err != nil {
		return false, "", err
	}
	st := dep.Status
	want := int32(1)
	if dep.Spec.Replicas != nil {
		want = *dep.Spec.Replicas
	}
	if st.ObservedGeneration < dep.Generation || st.UpdatedReplicas != want || st.AvailableReplicas != want || st.Replicas != want {
		return false, fmt.Sprintf("deployment generation %d (observed %d), replicas %d updated %d available %d, want %d",
			dep.Generation, st.ObservedGeneration, st.Replicas, st.UpdatedReplicas, st.AvailableReplicas, want), nil
	}
	pods, err := cs.CoreV1().Pods(e.namespace).List(ctx, metav1.ListOptions{LabelSelector: "app=" + e.gateway})
	if err != nil {
		return false, "", err
	}
	if int32(len(pods.Items)) != want {
		return false, fmt.Sprintf("%d gateway pods listed, want %d", len(pods.Items), want), nil
	}
	for _, p := range pods.Items {
		if p.DeletionTimestamp != nil {
			return false, "pod " + p.Name + " is terminating", nil
		}
		ready := false
		for _, c := range p.Status.Conditions {
			if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
				ready = true
			}
		}
		if !ready {
			return false, "pod " + p.Name + " is not Ready", nil
		}
	}
	return true, "", nil
}

// kubeClient is a clientset for the runner pod's service account.
func kubeClient(t *testing.T) kubernetes.Interface {
	t.Helper()
	cfg, err := rest.InClusterConfig()
	require.NoError(t, err, "in-cluster config (the suite runs in the runner pod)")
	cs, err := kubernetes.NewForConfig(cfg)
	require.NoError(t, err, "build the clientset")
	return cs
}

// requireStaticOnSource asserts the live route is the starting route: static on
// the source, nothing dynamic or fenced on it, and security as given.
func (e *env) requireStaticOnSource(t *testing.T, ctx context.Context, security any, why string) {
	t.Helper()
	p := StaticOnSourceProblems(e.liveRoute(t, ctx), e.domains, security)
	require.Emptyf(t, p, "%s: the route must be static on the source with its security unchanged", why)
}

// requireCanonicalDynamic asserts the live route is kcp's starting dynamic
// route and that the conversion kept every key it does not own (endpoint,
// broker identification, security) as they were in before.
func (e *env) requireCanonicalDynamic(t *testing.T, ctx context.Context, before map[string]any) {
	t.Helper()
	live := e.liveRoute(t, ctx)
	require.Empty(t, CanonicalDynamicProblems(live, e.domains), "the route must be kcp's starting dynamic route")
	for _, k := range []string{"endpoint", "brokerIdentificationStrategy", "security"} {
		require.Truef(t, jsonEqual(before[k], live[k]), "the conversion must keep the route's %s (was %v, now %v)", k, before[k], live[k])
	}
}
