//go:build e2e

package e2ekit

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

// Gateway is the suite's Gateway CR and the route under test.
type Gateway struct {
	Svc         *gateway.K8sService
	Namespace   string
	GatewayName string
	RouteName   string
}

// ReadCR fetches the live Gateway CR as YAML.
func (g Gateway) ReadCR(t *testing.T, ctx context.Context) []byte {
	t.Helper()
	raw, err := g.Svc.GetGatewayYAML(ctx, g.Namespace, g.GatewayName)
	require.NoError(t, err, "read the gateway CR")
	return raw
}

// ReadSpec is the live Gateway CR's spec, re-encoded: what a nothing-to-do run
// must leave untouched (status and metadata move on their own).
func (g Gateway) ReadSpec(t *testing.T, ctx context.Context) string {
	t.Helper()
	var obj map[string]any
	require.NoError(t, yaml.Unmarshal(g.ReadCR(t, ctx), &obj))
	spec, err := yaml.Marshal(obj["spec"])
	require.NoError(t, err)
	return string(spec)
}

// ReplaceRoute writes route as the whole of the suite's route with a fresh
// configId, then waits for the operator to accept it and for every gateway pod
// to report that configId, whether CFK hot-reloads the pods or rolls them (a
// roll is detected from the Deployment generation and gets the longer budget).
func (g Gateway) ReplaceRoute(t *testing.T, ctx context.Context, route map[string]any) {
	t.Helper()
	id, err := gateway.NewConfigID()
	require.NoError(t, err)
	baseline, err := g.Svc.GetGatewayDeploymentGeneration(ctx, g.Namespace, g.GatewayName)
	require.NoError(t, err, "read the gateway deployment generation")
	stored, err := g.Svc.PatchGatewayRoute(ctx, g.Namespace, g.GatewayName, gateway.RoutePatch{RouteName: g.RouteName, Value: route}, id, 0)
	require.NoError(t, err, "patch route %q", g.RouteName)
	require.Equal(t, id, stored.ConfigID, "the gateway CR must store the configId sent")
	require.NoError(t, g.Svc.WaitForGatewayAccepted(ctx, g.Namespace, g.GatewayName, 2*time.Second, 3*time.Minute),
		"the operator must accept the patched route")
	require.NoError(t, g.Svc.WaitForGatewayConfigID(ctx, g.Namespace, g.GatewayName, gateway.ConfigWaitOptions{
		ConfigID: id, PollInterval: time.Second, HotReloadTimeout: 2 * time.Minute,
		BaselineDeploymentGeneration: baseline, RollTimeout: 10 * time.Minute,
	}), "every gateway pod must hot-reload configId %s", id)
}

// Generations reads the live CR's metadata.generation and
// status.observedGeneration: the spec revision the CR holds, and the last one
// the operator observed.
func (g Gateway) Generations(t *testing.T, ctx context.Context) (generation, observed int64) {
	t.Helper()
	var cr struct {
		Metadata struct {
			Generation *int64 `yaml:"generation"`
		} `yaml:"metadata"`
		Status struct {
			ObservedGeneration *int64 `yaml:"observedGeneration"`
		} `yaml:"status"`
	}
	require.NoError(t, yaml.Unmarshal(g.ReadCR(t, ctx), &cr), "parse the gateway CR")
	require.NotNil(t, cr.Metadata.Generation, "the gateway CR must carry metadata.generation")
	require.NotNil(t, cr.Status.ObservedGeneration, "the gateway CR must carry status.observedGeneration")
	return *cr.Metadata.Generation, *cr.Status.ObservedGeneration
}

// BumpGeneration changes the CR's spec out from under kcp, as an operator's
// edit would: it JSON-patches spec.configId to a fresh value, which raises
// metadata.generation. Returns the new generation. A suite's reset writes a
// fresh configId, so nothing needs undoing.
func (g Gateway) BumpGeneration(t *testing.T, ctx context.Context) int64 {
	t.Helper()
	before, _ := g.Generations(t, ctx)
	cfg, err := gateway.RESTConfig("")
	require.NoError(t, err, "build the in-cluster config")
	dc, err := dynamic.NewForConfig(cfg)
	require.NoError(t, err, "build the dynamic client")
	gvr := schema.GroupVersionResource{Group: gateway.GatewayGroup, Version: gateway.GatewayVersion, Resource: gateway.GatewayResourcePlural}
	value := fmt.Sprintf("e2e-bump-%d", time.Now().UnixNano())
	patch := fmt.Sprintf(`[{"op":"add","path":"/spec/configId","value":%q}]`, value)
	_, err = dc.Resource(gvr).Namespace(g.Namespace).Patch(ctx, g.GatewayName, types.JSONPatchType, []byte(patch), metav1.PatchOptions{})
	require.NoError(t, err, "patch spec.configId on the gateway CR")
	after, _ := g.Generations(t, ctx)
	require.Greaterf(t, after, before, "patching spec.configId must raise metadata.generation (was %d)", before)
	t.Logf("\nGATEWAY CR CHANGED: spec.configId set to %s, metadata.generation %d -> %d", value, before, after)
	return after
}
