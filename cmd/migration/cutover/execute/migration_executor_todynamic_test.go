package execute

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/manifest"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/gateway/gatewaytest"
	"github.com/confluentinc/kcp/internal/services/groupoffsets"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/groupsync"
	"github.com/confluentinc/kcp/internal/services/migration/s2d"
	"github.com/confluentinc/kcp/internal/tracing/tracingtest"
	"github.com/confluentinc/kcp/internal/types"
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

// --- destination coordination: the conversion moves consumer groups, so the branch builds group-sync services ---

// toDynamicDestinationFixture is toDynamicFixture declaring consumerGroupCoordination: destination; extra is
// appended to the staticToDynamicConversion section.
func toDynamicDestinationFixture(t *testing.T, extra string) fixture {
	return newFixture(t, func(doc string) string {
		old := "  staticMigration:\n    route:\n      name: migration-route\n      targetStreamingDomain: confluent-cloud\n    topicGroup:\n      - topicPatterns:\n          - '.*'\n"
		require.Contains(t, doc, old)
		return strings.Replace(doc, old, "  staticToDynamicConversion:\n    route:\n      name: migration-route\n      targetStreamingDomain: confluent-cloud\n    consumerGroupCoordination: destination\n"+extra, 1)
	})
}

// toDynamicDestinationResult is what a live migplan.Reconcile returns for a destination-mode conversion: groups
// move, so the plan carries kcp's static fence and the unfenced start route as its rollback.
func toDynamicDestinationResult(t *testing.T) *migplan.Result {
	res := toDynamicPlanResult(t)
	res.GroupsMove = true
	res.FenceYAML = toDynamicGolden(t, "fence.yaml")
	res.RollbackFenceYAML = toDynamicGolden(t, "rollback.yaml")
	res.RollbackAllowed = true
	return res
}

// newToDynamicWorld is a destination-mode conversion's two clusters, faked: after the fence the route is still
// static on source-domain carrying kcp's fence; one mirror topic, orders, still ACTIVE (s2d promotes nothing);
// the given source groups each committed at orders[0]=5; an empty destination with room for it. ids are the
// live cluster identities the post-fence gather reports.
func newToDynamicWorld(ids reconcile.ClusterIDs, groups ...string) *convertWorld {
	w := newConvertWorld(groups...)
	w.facts.Gateway = &reconcile.GatewayConfig{Route: &reconcile.RouteConfig{
		Name: "migration-route",
		Mode: reconcile.RouteModeStatic,
		Raw: map[string]any{
			"name":            "migration-route",
			"mode":            "static",
			"streamingDomain": map[string]any{"name": "source-domain", "bootstrapServerId": "SOURCE"},
			"fence":           map[string]any{"scope": "ALL", "errorCode": "BROKER_NOT_AVAILABLE"},
		},
	}}
	w.facts.Link.LinkMirrors = []reconcile.LinkMirror{{SourceTopic: "orders", MirrorTopic: "orders", State: reconcile.MirrorActive, Status: "ACTIVE"}}
	w.facts.IDs = ids
	return w
}

// groupSyncBuilder counts the group-sync builds and records the shared gateway service each was handed.
type groupSyncBuilder struct {
	w      *convertWorld
	builds int
	closes int
}

// services is executorDependencies.groupSync over w.
func (b *groupSyncBuilder) services(_ *manifest.GatewayMigration, _ *gateway.K8sService) (groupSyncServices, error) {
	b.builds++
	w := b.w
	return groupSyncServices{
		deps: groupsync.Dependencies{
			SourceGroups:      func(context.Context) ([]string, error) { return append([]string(nil), w.groups...), nil },
			DestinationGroups: func(context.Context) ([]types.ConsumerGroupListing, error) { return nil, nil },
			Fetchers: func() (groupoffsets.GroupOffsetFetcher, func(), error) {
				return w, nil, nil
			},
			Wait: func(_ context.Context, d time.Duration) error {
				w.mu.Lock()
				w.waits = append(w.waits, d)
				w.mu.Unlock()
				return nil
			},
			DestinationTopics: func(context.Context) ([]string, error) { return []string{"orders"}, nil },
			HighWaterMarks:    w,
			Committers:        func() (groupoffsets.GroupCommitter, func(), error) { return w, nil, nil },
		},
		gather: func(context.Context) (*migplan.ConvertFacts, error) { return w.facts, nil },
		close:  func() error { b.closes++; return nil },
	}, nil
}

func toDynamicDestinationDeps(gw gateway.TransitionClient, b *groupSyncBuilder) executorDependencies {
	d := stubDeps(gw, nil)
	d.groupSync = b.services
	return d
}

func runToDynamicDestinationFor(t *testing.T, f fixture, res *migplan.Result, deps executorDependencies) (string, error) {
	t.Helper()
	color.NoColor = true
	g := loadGateway(t, f.manifestPath)
	config := buildFreshMigrationConfig(g, "msk-prod-to-cc-batch-1")
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	err := runToDynamicBranch(cmd, g, &config, res, deps)
	return out.String(), err
}

// The manifest's spec.target.clusterId in the shared fixture.
const toDynamicFixtureTargetClusterID = "lkc-abc123"

func TestToDynamicDestinationFixture_DeclaresDestinationCoordination(t *testing.T) {
	g := loadGateway(t, toDynamicDestinationFixture(t, "").manifestPath)
	require.Equal(t, manifest.MigrationTypeStaticToDynamic, g.Spec.MigrationType())
	assert.Equal(t, manifest.CoordinationDestination, g.Spec.StaticToDynamicConversion.EffectiveCoordination())
	assert.Equal(t, toDynamicFixtureTargetClusterID, g.Spec.Target.ClusterID)
}

// Source mode moves no group: the branch builds the gateway and nothing else, exactly as before destination
// coordination existed.
func TestRunToDynamicBranch_SourceMode_BuildsGatewayOnly(t *testing.T) {
	var builds serviceBuilds
	b := &groupSyncBuilder{w: newToDynamicWorld(reconcile.ClusterIDs{})}
	gw := newPatchRecordingGateway()

	out, err := runToDynamicBranchFor(t, nil, countingDeps(toDynamicDestinationDeps(gw, b), &builds))

	require.NoError(t, err)
	assert.Contains(t, out, "Route conversion completed: msk-prod-to-cc-batch-1")
	assert.Zero(t, b.builds, "source mode must build no group-sync services")
	assert.Zero(t, builds.groupSync)
	assert.Equal(t, 1, builds.gateway)
	assert.Zero(t, builds.offsets)
	assert.Zero(t, builds.clusterLink)
	assert.Zero(t, builds.convert)
	assert.Equal(t, []string{""}, gw.patched(), "one whole-route replace")
}

// Destination mode builds the group-sync services once, closes them, and runs the full workflow over them:
// fence, verify, the offset copy, convert.
func TestRunToDynamicBranch_Destination_BuildsGroupSyncServices(t *testing.T) {
	var builds serviceBuilds
	w := newToDynamicWorld(reconcile.ClusterIDs{Target: toDynamicFixtureTargetClusterID}, "orders-app")
	b := &groupSyncBuilder{w: w}
	gw := newPatchRecordingGateway()

	out, err := runToDynamicDestinationFor(t, toDynamicDestinationFixture(t, ""), toDynamicDestinationResult(t),
		countingDeps(toDynamicDestinationDeps(gw, b), &builds))

	require.NoError(t, err)
	assert.Contains(t, out, "Route conversion completed: msk-prod-to-cc-batch-1")
	assert.Equal(t, 1, b.builds)
	assert.Equal(t, 1, b.closes, "the services are closed when the run ends")
	assert.Equal(t, 1, builds.groupSync)
	assert.Equal(t, 1, builds.gateway)
	assert.Zero(t, builds.offsets)
	assert.Zero(t, builds.clusterLink)
	assert.Zero(t, builds.convert)
	assert.Equal(t, map[string]groupoffsets.Offsets{"orders-app": {"orders": {0: {Offset: 5}}}}, w.commits)
	assert.Equal(t, []string{"fence", ""}, gw.patched(), "the fence, then the convert (a whole-route replace)")
}

// The run's detectUnroutedCommitsDuration reaches verify_fence's window.
func TestRunToDynamicBranch_Destination_PassesTheCommitsWindow(t *testing.T) {
	w := newToDynamicWorld(reconcile.ClusterIDs{Target: toDynamicFixtureTargetClusterID}, "orders-app")
	f := toDynamicDestinationFixture(t, "    policies:\n      detectUnroutedCommitsDuration: 15s\n")

	_, err := runToDynamicDestinationFor(t, f, toDynamicDestinationResult(t), toDynamicDestinationDeps(newPatchRecordingGateway(), &groupSyncBuilder{w: w}))

	require.NoError(t, err)
	assert.Equal(t, []time.Duration{15 * time.Second}, w.waits)
}

// The post-fence cluster-identity re-check runs against the manifest's spec.target.clusterId: a target that
// reports another id after the fence refuses the run before any offset is copied. With the id missing from the
// re-check's input the check would silently pass.
func TestRunToDynamicBranch_Destination_ReChecksTheManifestTargetClusterID(t *testing.T) {
	w := newToDynamicWorld(reconcile.ClusterIDs{Target: "lkc-someone-else"}, "orders-app")
	gw := newPatchRecordingGateway()

	_, err := runToDynamicDestinationFor(t, toDynamicDestinationFixture(t, ""), toDynamicDestinationResult(t),
		toDynamicDestinationDeps(gw, &groupSyncBuilder{w: w}))

	require.Error(t, err)
	assert.ErrorIs(t, err, s2d.ErrVerifyRefused)
	assert.Contains(t, err.Error(), "target cluster matches the manifest")
	assert.Empty(t, w.commits, "nothing is copied after a refused re-check")
}

// toDynamicDependencies carries the manifest's reconcile input (route, target domain and cluster id, declared
// coordination) into the s2d Dependencies, exactly as the d2s builder does.
func TestToDynamicDependencies_CarriesTheReconcileInput(t *testing.T) {
	g := loadGateway(t, toDynamicDestinationFixture(t, "").manifestPath)
	b := &groupSyncBuilder{w: newToDynamicWorld(reconcile.ClusterIDs{})}
	gs, err := b.services(g, nil)
	require.NoError(t, err)

	d, err := toDynamicDependencies(g, gs)

	require.NoError(t, err)
	want, err := migplan.BuildReconcileInput(g)
	require.NoError(t, err)
	assert.Equal(t, want, d.Input)
	assert.Equal(t, toDynamicFixtureTargetClusterID, d.Input.TargetClusterID)
	assert.Equal(t, "migration-route", d.Input.Route)
	assert.Equal(t, reconcile.CoordinationDestination, d.Input.Coordination)
}

// A destination-mode run with no group-sync builder configured fails before any gateway write.
func TestRunToDynamicBranch_Destination_WithoutGroupSyncBuilderErrors(t *testing.T) {
	gw := newPatchRecordingGateway()

	_, err := runToDynamicDestinationFor(t, toDynamicDestinationFixture(t, ""), toDynamicDestinationResult(t), stubDeps(gw, nil))

	require.ErrorContains(t, err, "no group-sync services are configured")
	assert.Empty(t, gw.patched())
}

// A failed group-sync build fails the run before any gateway write.
func TestRunToDynamicBranch_Destination_BuildFailureStopsBeforeAnyWrite(t *testing.T) {
	gw := newPatchRecordingGateway()
	deps := stubDeps(gw, nil)
	deps.groupSync = func(*manifest.GatewayMigration, *gateway.K8sService) (groupSyncServices, error) {
		return groupSyncServices{}, errors.New("dial tcp: refused")
	}

	_, err := runToDynamicDestinationFor(t, toDynamicDestinationFixture(t, ""), toDynamicDestinationResult(t), deps)

	require.ErrorContains(t, err, "dial tcp: refused")
	assert.Empty(t, gw.patched())
}
