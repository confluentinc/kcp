package execute

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/manifest"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/gateway/gatewaytest"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/tracing/tracingtest"
	"github.com/fatih/color"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

// A static-to-dynamic conversion drives runToDynamicBranch the way migration_executor_convert_test.go drives
// runConvertBranch: a hand-built *migplan.Result stands in for the live reconcile and the gateway is stubbed.
// The s2d state machine's own goldens (cr.yaml, switch.yaml, rollback.yaml) are the artifacts.

const toDynamicGoldenDir = "../../../../internal/services/gateway/testdata/route_change/s2d"

func toDynamicGolden(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(toDynamicGoldenDir, name))
	require.NoError(t, err)
	return string(b)
}

// toDynamicFixture is the canonical manifest declared as a static-to-dynamic conversion.
func toDynamicFixture(t *testing.T) fixture {
	return newFixture(t, func(doc string) string {
		old := "  staticMigration:\n    route:\n      name: migration-route\n      targetStreamingDomain: confluent-cloud\n    topicGroup:\n      - topicPatterns:\n          - '.*'\n"
		require.Contains(t, doc, old)
		return strings.Replace(doc, old, "  staticToDynamicConversion:\n    route:\n      name: migration-route\n      targetStreamingDomain: confluent-cloud\n", 1)
	})
}

// toDynamicPlanResult is what a live migplan.Reconcile returns for a convertible static route.
func toDynamicPlanResult(t *testing.T) *migplan.Result {
	return &migplan.Result{
		Route:            "migration-route",
		Mode:             reconcile.ModeConvertToDynamic,
		GatewayYAML:      toDynamicGolden(t, "cr.yaml"),
		SwitchoverYAML:   toDynamicGolden(t, "switch.yaml"),
		RestoreRouteYAML: toDynamicGolden(t, "rollback.yaml"),
	}
}

func runToDynamicBranchFor(t *testing.T, editGateway func(*manifest.GatewayMigration), deps executorDependencies) (string, error) {
	t.Helper()
	color.NoColor = true
	g := loadGateway(t, toDynamicFixture(t).manifestPath)
	if editGateway != nil {
		editGateway(g)
	}
	config := buildFreshMigrationConfig(g, "msk-prod-to-cc-batch-1")
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	err := runToDynamicBranch(cmd, g, &config, toDynamicPlanResult(t), deps)
	return out.String(), err
}

func TestToDynamicFixture_IsAStaticToDynamicManifest(t *testing.T) {
	g := loadGateway(t, toDynamicFixture(t).manifestPath)
	assert.Equal(t, manifest.MigrationTypeStaticToDynamic, g.Spec.MigrationType())
}

func TestRunToDynamicBranch_RunsToCompletionOnStubbedServices(t *testing.T) {
	gw := newPatchRecordingGateway()

	out, err := runToDynamicBranchFor(t, nil, stubDeps(gw, nil))

	require.NoError(t, err)
	assert.Contains(t, out, "Route conversion completed: msk-prod-to-cc-batch-1")
	assert.Equal(t, []string{""}, gw.patched(), "one whole-route replace")
}

// rolloutTimeout, hotReloadTimeout and gatewayConfigPort reach the transitioner the branch builds.
func TestRunToDynamicBranch_PassesPolicies(t *testing.T) {
	rec := &toDynamicPolicyGateway{Fake: stubGateway()}
	rec.DetectCapabilityFn = func(_ context.Context, _, _ string, port int, _, _ []byte) (gateway.Capability, error) {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		rec.port = port
		return rec.capability, nil
	}
	rec.WaitForGatewayPodsFn = func(_ context.Context, _, _ string, _ map[k8stypes.UID]struct{}, _ int64, _, timeout time.Duration, _ func(gateway.PodRolloutProgress)) error {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		rec.rollout = append(rec.rollout, timeout)
		return nil
	}
	rec.WaitForConfigIDFn = func(_ context.Context, _, _ string, opts gateway.ConfigWaitOptions) error {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		rec.hotReload = append(rec.hotReload, opts.HotReloadTimeout)
		return nil
	}
	rec.PatchGatewayConfigIDFn = func(context.Context, string, string, string) (string, error) { return "probe-rev", nil }
	edit := func(g *manifest.GatewayMigration) {
		p := &g.Spec.StaticToDynamicConversion.Policies
		p.RolloutTimeout = 7 * time.Minute
		p.HotReloadTimeout = 45 * time.Second
		p.GatewayConfigPort = 9999
	}

	rec.capability = gateway.Capability{Mode: gateway.VerifyRollout}
	_, err := runToDynamicBranchFor(t, edit, stubDeps(rec, nil))
	require.NoError(t, err)
	assert.Equal(t, 9999, rec.port, "gatewayConfigPort reaches the capability probe")
	assert.Equal(t, []time.Duration{7 * time.Minute}, rec.rollout, "rolloutTimeout bounds the rollout wait")

	rec.capability = gateway.Capability{Mode: gateway.VerifyPerPodConfigID}
	_, err = runToDynamicBranchFor(t, edit, stubDeps(rec, nil))
	require.NoError(t, err)
	assert.Equal(t, []time.Duration{45 * time.Second}, rec.hotReload, "hotReloadTimeout bounds the hot-reload wait")
}

type toDynamicPolicyGateway struct {
	*gatewaytest.Fake
	mu         sync.Mutex
	port       int
	capability gateway.Capability
	rollout    []time.Duration
	hotReload  []time.Duration
}

func TestExecute_ToDynamicMode_TracesUnderTheCommandSpan(t *testing.T) {
	rec := tracingtest.Install(t)
	g := loadGateway(t, toDynamicFixture(t).manifestPath)
	config := buildFreshMigrationConfig(g, "msk-prod-to-cc-batch-1")
	cmd, root := commandWithRootSpan()

	require.NoError(t, runToDynamicBranch(cmd, g, &config, toDynamicPlanResult(t), stubDeps(newPatchRecordingGateway(), nil)))
	root.End()

	spans := tracingtest.Spans(rec)
	run := requireUnderRoot(t, spans, root)
	requireStarted(t, spans, run)
	strategy, _ := tracingtest.Attr(run, "kcp.strategy")
	assert.Equal(t, "s2d", strategy.AsString())
}

// --dry-run on an s2d manifest passes manifest and policy validation and reaches the reconcile read. The fixture's
// kubeconfig is unreachable, so reconcile fails there (the same seam the other dry-run tests use). This does not
// show that a dry run writes nothing: the dry-run branch takes no injected dependencies, and a real run fails at the
// same read. The feasible footer itself is pinned in migplan's render tests.
func TestExecute_DryRun_ToDynamic(t *testing.T) {
	_, err := runExecute(t, "--migration-yaml", toDynamicFixture(t).manifestPath, "--dry-run")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to produce the reconcile plan")
}

// An s2d plan runs the s2d state machine: the gateway is built once and nothing else is.
func TestExecutePlan_ToDynamicRunsTheToDynamicBranch(t *testing.T) {
	var builds serviceBuilds
	gw := newPatchRecordingGateway()

	out, err := runExecutePlan(t, toDynamicFixture(t), toDynamicPlanResult(t), countingDeps(stubDeps(gw, nil), &builds))

	require.NoError(t, err)
	assert.Contains(t, out, "Route conversion completed: msk-prod-to-cc-batch-1")
	assert.Equal(t, 1, builds.gateway)
	assert.Zero(t, builds.offsets)
	assert.Zero(t, builds.clusterLink)
	assert.Zero(t, builds.convert)
	assert.Equal(t, []string{""}, gw.patched())
}

func TestExecutePlan_ToDynamicNothingToDo(t *testing.T) {
	var builds serviceBuilds
	res := &migplan.Result{Route: "migration-route", Mode: reconcile.ModeConvertToDynamic, NothingToDo: true}

	out, err := runExecutePlan(t, toDynamicFixture(t), res, countingDeps(stubDeps(nil, nil), &builds))

	require.NoError(t, err)
	assert.Zero(t, builds.total())
	assert.Equal(t, "Route conversion completed: msk-prod-to-cc-batch-1 — nothing to do: the route is already dynamic on its source domain\n", out)
}

func TestExecutePlan_ToDynamicResultModeMustMatchDeclaredType(t *testing.T) {
	g := gatewayOf(t, manifest.MigrationTypeStaticToDynamic)
	err := executePlan(newExecuteCmd(t), g, nil, &migplan.Result{Mode: reconcile.ModeStatic}, executorDependencies{})
	require.ErrorContains(t, err, "does not match the declared")
	require.ErrorContains(t, err, `expected "convert-to-dynamic"`)
}
