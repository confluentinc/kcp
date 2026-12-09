//go:build e2e

package statictodynamic

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/require"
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

// restoreStartRoute puts the starting route back and checks it took. Its
// security is checked against the live route's own: the operator may default
// fields into it, so tests compare security read back from the CR, never the
// rendered file's.
func (e *env) restoreStartRoute(t *testing.T, ctx context.Context) {
	t.Helper()
	e.replaceRoute(t, ctx, e.startRoute(t))
	e.requireStaticOnSource(t, ctx, e.liveRoute(t, ctx)["security"], "after restoring the starting route")
	require.NotEmptyf(t, e.liveRoute(t, ctx)["security"], "the restored route must carry the template's security")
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
