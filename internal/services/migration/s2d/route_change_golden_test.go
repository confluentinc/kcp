package s2d

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The goldens are shared with the gateway package's RouteChange tests. A source-mode s2d has no fence, so the
// convert change (switch.yaml) stands where d2s uses fence.yaml; the restore is pinned by unfence_patch.golden.
// A destination-mode s2d fences the static route first (fence.yaml, fence_patch.golden), below.

type patchGolden struct {
	RouteName string `json:"route_name"`
	Field     string `json:"field"`
	Value     any    `json:"value"`
}

func readPatchGolden(t *testing.T, name string) patchGolden {
	t.Helper()
	var want patchGolden
	require.NoError(t, json.Unmarshal([]byte(routeChangeGolden(t, name)), &want))
	return want
}

func TestRouteChangeGoldens_Patches(t *testing.T) {
	config := testConfig(t)
	for _, tc := range []struct {
		name   string
		change func(*migrun.MigrationConfig) gateway.RouteChange
		golden string
	}{
		{"convert", convertChange, "switch_patch.golden"},
		{"restore", restoreChange, "unfence_patch.golden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rp, err := tc.change(config).Patch(config.Route)
			require.NoError(t, err)
			want := readPatchGolden(t, tc.golden)
			assert.Equal(t, want.RouteName, rp.RouteName)
			assert.Equal(t, want.Field, rp.Field)
			assert.Equal(t, want.Value, rp.Value)
		})
	}
}

// probeCRs builds the capability probe CRs the gateway Transitioner derives from the FSM's target, the same
// RouteProbe call over the same plain data.
func probeCRs(a *S2DActions, config *migrun.MigrationConfig) (fenced, switched []byte, err error) {
	tg := a.target(config)
	return gateway.RouteProbe(tg.GatewayCR, tg.Route, tg.Fence, tg.Switch)
}

func TestRouteChangeGoldens_ProbeCRs(t *testing.T) {
	config := testConfig(t)
	fenced, switched, err := probeCRs(&S2DActions{}, config)
	require.NoError(t, err)
	assert.Equal(t, routeChangeGolden(t, "fenced_cr.yaml"), string(fenced))
	assert.Equal(t, routeChangeGolden(t, "switched_cr.yaml"), string(switched))
}

// The convert writes the same route patch whether the gateway hot-reloads or rolls; how it is confirmed
// is the Transitioner's business.
func TestRouteChangeGoldens_ConvertPatchUnderEitherGatewayMode(t *testing.T) {
	want := readPatchGolden(t, "switch_patch.golden")
	for name, capability := range map[string]gateway.Capability{
		"rolling":    {Mode: gateway.VerifyRollout},
		"hot reload": {Mode: gateway.VerifyPerPodConfigID, CRDSupportsConfigID: true, HotReloadEnabled: true},
	} {
		t.Run(name, func(t *testing.T) {
			rec := &patchRecorder{}
			gw := rec.service()
			gw.DetectCapabilityFn = func(context.Context, string, string, int, []byte, []byte) (gateway.Capability, error) {
				return capability, nil
			}
			gw.PatchGatewayConfigIDFn = func(_ context.Context, _, _, id string) (string, error) { return id, nil }

			a := gatewayActions(gw)
			require.NoError(t, a.Convert(context.Background(), testConfig(t)))

			require.Len(t, rec.patches, 1)
			assert.Equal(t, want.RouteName, rec.patches[0].RouteName)
			assert.Equal(t, want.Field, rec.patches[0].Field)
			assert.Equal(t, want.Value, rec.patches[0].Value)
			assert.Equal(t, capability.Mode, a.gw.Capability().Mode, "the convert ran under the %s mode", name)
		})
	}
}

// Destination coordination: the fence sets kcp's static fence on the route (fence.yaml, the fragment reconcile
// builds); the unfence puts the start-of-run static route back whole, the same patch as the restore.
func TestRouteChangeGoldens_FenceAndUnfencePatches(t *testing.T) {
	config := testConfig(t)
	config.FenceYAML = routeChangeGolden(t, "fence.yaml")
	config.RollbackFenceYAML = routeChangeGolden(t, "rollback.yaml")
	for _, tc := range []struct {
		name   string
		change func(*migrun.MigrationConfig) gateway.RouteChange
		golden string
	}{
		{"fence", fenceChange, "fence_patch.golden"},
		{"unfence", unfenceChange, "unfence_patch.golden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rp, err := tc.change(config).Patch(config.Route)
			require.NoError(t, err)
			want := readPatchGolden(t, tc.golden)
			assert.Equal(t, want.RouteName, rp.RouteName)
			assert.Equal(t, want.Field, rp.Field)
			assert.Equal(t, want.Value, rp.Value)
		})
	}
}

// fence.yaml is the fence reconcile builds, not a hand-written lookalike.
func TestRouteChangeGoldens_FenceArtifactIsReconciles(t *testing.T) {
	built, err := reconcile.BuildFenceFragment()
	require.NoError(t, err)
	want, err := gateway.FragmentValue(built, "fence")
	require.NoError(t, err)
	got, err := gateway.FragmentValue([]byte(routeChangeGolden(t, "fence.yaml")), "fence")
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

// In the fenced workflow the capability probe's fenced CR is the static route with kcp's fence on it.
func TestRouteChangeGoldens_DestinationProbeCRs(t *testing.T) {
	config := testConfig(t)
	config.FenceYAML = routeChangeGolden(t, "fence.yaml")
	fenced, switched, err := probeCRs(&S2DActions{groupsMove: true}, config)
	require.NoError(t, err)
	assert.Equal(t, routeChangeGolden(t, "fence_fenced_cr.yaml"), string(fenced))
	assert.Equal(t, routeChangeGolden(t, "switched_cr.yaml"), string(switched))
}
