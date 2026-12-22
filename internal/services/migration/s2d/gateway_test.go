package s2d

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/gateway/gatewaytest"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

// mockGatewayService is the shared gateway.TransitionClient fake.
type mockGatewayService = gatewaytest.Fake

// patchRecorder records every route patch in order; failAt makes the n-th patch (1-based) fail.
type patchRecorder struct {
	mu      sync.Mutex
	patches []gateway.RoutePatch
	failAt  map[int]error
}

func (p *patchRecorder) service() *mockGatewayService {
	return &mockGatewayService{
		PatchGatewayRouteFn: func(_ context.Context, _, _ string, rp gateway.RoutePatch, _ string) (string, error) {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.patches = append(p.patches, rp)
			return "", p.failAt[len(p.patches)]
		},
	}
}

// The test fixtures are the gateway package's s2d route-change goldens: a static-on-source route (cr.yaml), its
// canonical dynamic conversion (switch.yaml), and the start-of-run static route a restore puts back
// (rollback.yaml).
const routeChangeGoldenDir = "../../gateway/testdata/route_change/s2d"

func routeChangeGolden(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(routeChangeGoldenDir, name))
	require.NoError(t, err)
	return string(b)
}

func quietReporter() *reporter { return &reporter{out: io.Discard, err: io.Discard} }

func testConfig(t *testing.T) *migrun.MigrationConfig {
	t.Helper()
	return &migrun.MigrationConfig{
		MigrationId:      "s2d-1",
		K8sNamespace:     "confluent",
		InitialCrName:    "gateway",
		Route:            "migration-route",
		GatewayYAML:      routeChangeGolden(t, "cr.yaml"),
		SwitchoverYAML:   routeChangeGolden(t, "switch.yaml"),
		RestoreRouteYAML: routeChangeGolden(t, "rollback.yaml"),
	}
}

// convertResult is the reconcile result a live migplan.Reconcile returns for cr.yaml's route.
func convertResult(t *testing.T) *migplan.Result {
	t.Helper()
	return &migplan.Result{
		Route:            "migration-route",
		Mode:             reconcile.ModeConvertToDynamic,
		GatewayYAML:      routeChangeGolden(t, "cr.yaml"),
		SwitchoverYAML:   routeChangeGolden(t, "switch.yaml"),
		RestoreRouteYAML: routeChangeGolden(t, "rollback.yaml"),
	}
}

// fragmentRoute is the route value of a {route: ...} artifact, as a whole-route patch carries it.
func fragmentRoute(t *testing.T, yamlText string) any {
	t.Helper()
	v, err := gateway.FragmentValue([]byte(yamlText), "route")
	require.NoError(t, err)
	return v
}

// fakeTransitioner is the transitioner factory over a test gateway client; a nil client yields a Transitioner
// whose HasClient is false.
func fakeTransitioner(gw gateway.TransitionClient, opts ...gateway.TransitionerOption) gateway.TransitionerFactory {
	return gateway.NewTransitionerFactory(gw, opts...)
}

func gatewayActions(gw gateway.TransitionClient, opts ...gateway.TransitionerOption) *S2DActions {
	a := NewS2DActions(fakeTransitioner(gw, opts...))
	a.reporter = quietReporter()
	return a
}

func TestConvert_ReplacesTheWholeRouteWithTheDynamicOne(t *testing.T) {
	rec := &patchRecorder{}

	require.NoError(t, gatewayActions(rec.service()).Convert(context.Background(), testConfig(t)))

	require.Len(t, rec.patches, 1)
	rp := rec.patches[0]
	assert.Equal(t, "migration-route", rp.RouteName)
	assert.Empty(t, rp.Field, "a whole-route replace")
	assert.Equal(t, fragmentRoute(t, routeChangeGolden(t, "switch.yaml")), rp.Value)
}

func TestConvert_AConvertThatLandedButWasNotConfirmedIsMarked(t *testing.T) {
	gw := (&patchRecorder{}).service()
	gw.WaitForGatewayAcceptedFn = func(context.Context, string, string, time.Duration, time.Duration) error {
		return fmt.Errorf("operator never reconciled")
	}

	err := gatewayActions(gw).Convert(context.Background(), testConfig(t))

	require.ErrorIs(t, err, ErrConvertUnconfirmed)
	assert.NotErrorIs(t, err, migrun.ErrFenceUnconfirmed, "no shared sentinel is re-meant")
	assert.NotErrorIs(t, err, migrun.ErrSwitchUnconfirmed, "no shared sentinel is re-meant")
}

func TestConvert_APatchThatFailedIsNotUnconfirmed(t *testing.T) {
	rec := &patchRecorder{failAt: map[int]error{1: fmt.Errorf("k8s API unavailable")}}

	err := gatewayActions(rec.service()).Convert(context.Background(), testConfig(t))

	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrConvertUnconfirmed, "a patch that never landed has nothing to restore")
}

func TestRestoreStaticRoute_PutsBackTheStartOfRunRoute(t *testing.T) {
	rec := &patchRecorder{}

	require.NoError(t, gatewayActions(rec.service()).restoreStaticRoute(context.Background(), testConfig(t)))

	require.Len(t, rec.patches, 1)
	assert.Empty(t, rec.patches[0].Field, "a whole-route replace")
	assert.Equal(t, fragmentRoute(t, routeChangeGolden(t, "rollback.yaml")), rec.patches[0].Value)
}

// TestRestoreStaticRoute_SkipsThePodsCapturedAtConvert pins RestoresStart on the restore. On a rolling
// gateway the pods that existed before convert still carry the static start route, which is what the restore
// puts back, so the restore must wait only on the pods convert's roll created, never on the pre-convert ones.
func TestRestoreStaticRoute_SkipsThePodsCapturedAtConvert(t *testing.T) {
	captures := []map[k8stypes.UID]struct{}{
		{"pre-1": {}},
		{"pre-1": {}, "dynamic-1": {}},
	}
	var captured int
	var waits []map[k8stypes.UID]struct{}
	gw := &mockGatewayService{
		GetGatewayPodUIDsFn: func(context.Context, string, string) (map[k8stypes.UID]struct{}, error) {
			require.Less(t, captured, len(captures), "only convert and restore capture pods")
			c := captures[captured]
			captured++
			return c, nil
		},
		PatchGatewayRouteFn: func(context.Context, string, string, gateway.RoutePatch, string) (string, error) { return "", nil },
		WaitForGatewayPodsFn: func(_ context.Context, _, _ string, initialPodUIDs map[k8stypes.UID]struct{}, _ int64, _, _ time.Duration, _ func(gateway.PodRolloutProgress)) error {
			waits = append(waits, initialPodUIDs)
			return nil
		},
	}
	actions := gatewayActions(gw)
	config := testConfig(t)

	require.NoError(t, actions.Convert(context.Background(), config))
	require.NoError(t, actions.restoreStaticRoute(context.Background(), config))

	require.Len(t, waits, 2, "convert and restore each wait once")
	assert.Equal(t, map[k8stypes.UID]struct{}{"pre-1": {}}, waits[0], "convert waits on the pods it replaces")
	assert.Equal(t, map[k8stypes.UID]struct{}{"dynamic-1": {}}, waits[1],
		"the restore must not wait on the pre-convert pods, only on those carrying the dynamic route")
}

// A source-mode s2d has no fence: the target carries the convert change as both its fence and its switch, so the capability
// probe sees the converted route either way.
func TestTarget_CarriesTheConvertChangeAsFenceAndSwitch(t *testing.T) {
	config := testConfig(t)
	config.PlanBaseline = 9

	tg := gatewayActions(&mockGatewayService{}).target(config)

	assert.Equal(t, "confluent", tg.Namespace)
	assert.Equal(t, "gateway", tg.Name)
	assert.False(t, tg.StartRouteFenced)
	assert.Equal(t, []byte(config.GatewayYAML), tg.GatewayCR)
	assert.Equal(t, "migration-route", tg.Route)
	assert.Equal(t, convertChange(config), tg.Fence)
	assert.Equal(t, convertChange(config), tg.Switch)
	assert.Equal(t, int64(9), tg.PlanBaseline)
}

func TestNilTransitionerFactoryIsReportedByValidate(t *testing.T) {
	require.EqualError(t, NewS2DActions(nil).validate(), "the route conversion is missing dependencies: GatewayService")
}
