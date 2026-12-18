package d2s

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/confluentinc/kcp/internal/tracing/tracingtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

// testRestoreRouteYAML is the start-of-run dynamic route, whole, of a route that coordinates on the
// destination: what reconcile's direct plan hands back as RestoreRouteYAML.
const testRestoreRouteYAML = "route:\n  name: migration-route\n  endpoint: kafka-gw.example.com:9092\n  streamingDomains:\n    - name: source\n      bootstrapServerId: sasl-scram\n    - name: target\n      bootstrapServerId: sasl-plain\n  security:\n    cluster:\n      target:\n        auth: passthrough\n  rules:\n    routing:\n      coordination:\n        group: target\n      default: source\n      conditions:\n        - topics: [\"orders\"]\n          streamingDomain: target\n"

// directResult is the reconcile result for a route that already coordinates on the destination: no group
// moves, so no fence or rollback-fence artifacts, and the whole dynamic route for a restore.
func directResult() *migplan.Result {
	return &migplan.Result{
		Route:            "migration-route",
		Mode:             "convert-to-static",
		GatewayYAML:      strings.Replace(testGatewayYAML, "group: source", "group: target", 1),
		SwitchoverYAML:   testSwitchoverYAML,
		RestoreRouteYAML: testRestoreRouteYAML,
		RollbackAllowed:  true,
		GroupsMove:       false,
	}
}

func restoreRoute(t *testing.T) any {
	t.Helper()
	v, err := gateway.FragmentValue([]byte(testRestoreRouteYAML), "route")
	require.NoError(t, err)
	return v
}

func TestFSM_TableAllowsBothPaths(t *testing.T) {
	run := newTestRun((&patchRecorder{}).service(), cleanWorld().deps())

	run.orch.fsm.SetState(StateInitialized)
	assert.True(t, run.orch.fsm.Can(EventFence), "fence from initialized (groups move)")
	assert.True(t, run.orch.fsm.Can(EventSwitch), "switch from initialized (direct)")
	assert.False(t, run.orch.fsm.Can(EventAbortFence), "no abort_fence from initialized")

	run.orch.fsm.SetState(StateOffsetsSynced)
	assert.True(t, run.orch.fsm.Can(EventSwitch), "switch from offsets_synced (groups move)")
}

func TestExecute_GroupsMove_EmitsFullWorkflow(t *testing.T) {
	rec := tracingtest.Install(t)
	patches := &patchRecorder{}
	w := cleanWorld()
	run := newTestRun(patches.service(), w.deps())
	res := convertResult()
	res.GroupsMove = true

	require.NoError(t, run.execute(context.Background(), res))

	spans := tracingtest.Spans(rec)
	runSpan := tracingtest.Find(t, spans, "migration.run")
	assert.Equal(t, []string{
		"step.initialize", "step.fence", "step.verify_fence", "step.sync_offsets", "step.switch",
	}, tracingtest.StepNames(tracingtest.Children(spans, runSpan)))
	assert.Equal(t, []string{"rules", ""}, patches.fields(), "the fence, then the switch")
	assert.Equal(t, 1, w.gathers, "verify_fence ran")
	assert.NotEmpty(t, w.dst.commits, "sync_offsets ran")
	assert.Equal(t, StateSwitched, run.state())
}

func TestExecute_Direct_EmitsInitializeSwitchOnly(t *testing.T) {
	rec := tracingtest.Install(t)
	patches := &patchRecorder{}
	w := cleanWorld()
	run := newTestRun(patches.service(), w.deps())

	require.NoError(t, run.execute(context.Background(), directResult()))

	spans := tracingtest.Spans(rec)
	runSpan := tracingtest.Find(t, spans, "migration.run")
	assert.Equal(t, []string{"step.initialize", "step.switch"}, tracingtest.StepNames(tracingtest.Children(spans, runSpan)))
	for _, s := range spans {
		assert.NotEqual(t, "step.fence", s.Name(), "no fence span")
		assert.NotEqual(t, "step.abort_fence", s.Name(), "no abort_fence span")
	}
	assert.Equal(t, []string{""}, patches.fields(), "the switch only: no fence, no unfence")
	assert.Zero(t, w.gathers, "verify_fence never runs")
	assert.Zero(t, w.src.lists+w.src.fetches, "no source group is read")
	assert.Zero(t, w.dst.builds+w.dst.sweeps+w.dst.topicLists, "sync_offsets never runs")
	assert.Empty(t, w.dst.commits)
	assert.Equal(t, StateSwitched, run.state())
	assert.Contains(t, run.out.String(), "Route conversion complete!")
	assert.NotContains(t, strings.ToLower(run.out.String()), "fenc")
}

func TestSwitchGuard_RefusesFromInitializedWhenGroupsMove(t *testing.T) {
	patches := &patchRecorder{}
	run := newTestRun(patches.service(), cleanWorld().deps())
	res := convertResult()
	res.GroupsMove = true
	run.orch.fsm.SetState(StateInitialized)

	err := run.orch.fsm.Event(context.Background(), EventSwitch, ExecutionParams{ReconcileResult: res})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "groups move")
	assert.Equal(t, StateInitialized, run.state())
	assert.Empty(t, patches.patches, "no gateway write")
}

func TestSwitchGuard_RefusesFromOffsetsSyncedWhenDirect(t *testing.T) {
	patches := &patchRecorder{}
	run := newTestRun(patches.service(), cleanWorld().deps())
	run.orch.fsm.SetState(StateOffsetsSynced)

	err := run.orch.fsm.Event(context.Background(), EventSwitch, ExecutionParams{ReconcileResult: directResult()})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no group moves")
	assert.Equal(t, StateOffsetsSynced, run.state())
	assert.Empty(t, patches.patches, "no gateway write")
}

func TestDirect_SwitchNeverLanded_ChangesNothing(t *testing.T) {
	patches := &patchRecorder{failAt: map[int]error{1: fmt.Errorf("k8s API unavailable")}}
	run := newTestRun(patches.service(), cleanWorld().deps())

	err := run.execute(context.Background(), directResult())

	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrDirectSwitchUnconfirmed, "the patch never reached the CR")
	assert.NotErrorIs(t, err, migrun.ErrSwitchUnconfirmed)
	assert.Len(t, patches.patches, 1, "the failed switch only: no restore")
	assert.Contains(t, err.Error(), "k8s API unavailable")
	assert.Contains(t, err.Error(), "unchanged")
	assert.Contains(t, err.Error(), "still dynamic")
	assert.NotContains(t, strings.ToLower(err.Error()), "fence")
	assert.NotContains(t, strings.ToLower(run.out.String()), "fenc")
	assert.Equal(t, StateInitialized, run.state())
}

// directUnconfirmedSwitchRun's switch patch lands but the operator rejects it; the restore's acceptance
// passes. On a rolling gateway the switch captures {pre-1} and the restore {pre-1, static-1}. restoreFails
// makes the restore patch fail.
func directUnconfirmedSwitchRun(t *testing.T, restoreFails bool) (*testRun, *patchRecorder, []map[k8stypes.UID]struct{}, error) {
	t.Helper()
	patches := &patchRecorder{}
	if restoreFails {
		patches.failAt = map[int]error{2: fmt.Errorf("k8s API unavailable")}
	}
	gw := patches.service()
	accepts := 0
	gw.WaitForGatewayAcceptedFn = func(context.Context, string, string, time.Duration, time.Duration) error {
		accepts++
		if accepts == 1 {
			return &gateway.GatewayRejectedError{Reason: "InvalidSpec"}
		}
		return nil
	}
	captures := []map[k8stypes.UID]struct{}{{"pre-1": {}}, {"pre-1": {}, "static-1": {}}}
	captured := 0
	gw.GetGatewayPodUIDsFn = func(context.Context, string, string) (map[k8stypes.UID]struct{}, error) {
		c := captures[captured%len(captures)]
		captured++
		return c, nil
	}
	var waits []map[k8stypes.UID]struct{}
	gw.WaitForGatewayPodsFn = func(_ context.Context, _, _ string, initial map[k8stypes.UID]struct{}, _ int64, _, _ time.Duration, _ func(gateway.PodRolloutProgress)) error {
		waits = append(waits, initial)
		return nil
	}
	run := newTestRun(gw, cleanWorld().deps())
	err := run.execute(context.Background(), directResult())
	return run, patches, waits, err
}

func TestDirect_SwitchUnconfirmed_RestoresDynamicRoute(t *testing.T) {
	run, patches, waits, err := directUnconfirmedSwitchRun(t, false)

	require.ErrorIs(t, err, ErrDirectSwitchUnconfirmed)
	assert.NotErrorIs(t, err, migrun.ErrSwitchUnconfirmed, "the full path's warn-only sentinel is not used here")
	require.Len(t, patches.patches, 2, "the switch, then one restore")
	assert.Equal(t, "", patches.patches[1].Field, "the restore replaces the whole route")
	assert.Equal(t, restoreRoute(t), patches.patches[1].Value, "the restore is reconcile's RestoreRouteYAML")
	require.Len(t, waits, 1, "only the restore reaches the rollout wait")
	assert.Equal(t, map[k8stypes.UID]struct{}{"static-1": {}}, waits[0],
		"the restore puts the start back (RestoresStart): it skips the start-of-run pods")
	out := run.out.String()
	assert.Contains(t, out, "restoring the dynamic route")
	assert.Contains(t, out, "Dynamic route restored")
	assert.NotContains(t, strings.ToLower(out), "fenc")
	assert.Equal(t, StateInitialized, run.state())
}

func TestDirect_RestoreFails_ReportsBoth(t *testing.T) {
	_, patches, _, err := directUnconfirmedSwitchRun(t, true)

	require.ErrorIs(t, err, ErrDirectSwitchUnconfirmed)
	assert.Len(t, patches.patches, 2)
	assert.Contains(t, err.Error(), "InvalidSpec", "the switch's own failure")
	assert.Contains(t, err.Error(), "k8s API unavailable", "the restore's failure")
	assert.Contains(t, err.Error(), "inspect the gateway")
	assert.NotContains(t, strings.ToLower(err.Error()), "fence")
}

func TestDirect_GatewayChanged_NoWrite(t *testing.T) {
	gw := &mockGatewayService{}
	var patches []gateway.RoutePatch
	gw.PatchRouteGenFn = scriptedRoutePatches(&patches)
	gw.GetGatewayGenerationFn = func(context.Context, string, string) (int64, error) { return 6, nil }
	run := newTestRun(gw, cleanWorld().deps())
	res := directResult()
	res.PlanBaseline = 4

	err := run.execute(context.Background(), res)

	require.ErrorIs(t, err, gateway.ErrGatewayChanged)
	assert.NotErrorIs(t, err, ErrDirectSwitchUnconfirmed)
	assert.Empty(t, patches, "no gateway write: neither the switch nor a restore")
	assert.Contains(t, run.out.String(), changedCR(4, 6).Summary("route not switched"))
	assert.NotContains(t, strings.ToLower(run.out.String()), "fenc")
	assert.Equal(t, StateInitialized, run.state())
}

func TestFullPath_UnconfirmedSwitch_StillWarnsNoRollback(t *testing.T) {
	patches := &patchRecorder{failAt: map[int]error{2: fmt.Errorf("%w: read back failed", gateway.ErrApplyUnverified)}}
	run := newTestRun(patches.service(), cleanWorld().deps())
	res := convertResult()
	res.GroupsMove = true
	res.RestoreRouteYAML = testRestoreRouteYAML

	err := run.execute(context.Background(), res)

	require.ErrorIs(t, err, migrun.ErrSwitchUnconfirmed)
	assert.NotErrorIs(t, err, ErrDirectSwitchUnconfirmed)
	assert.Len(t, patches.patches, 2, "the fence and the switch: no restore")
	assert.Contains(t, run.out.String(), "Switch could not be confirmed")
	assert.NotContains(t, run.out.String(), "Dynamic route restored")
	assert.Equal(t, StateOffsetsSynced, run.state())
}

func TestInitialize_Direct_RequiresRestoreNotFence(t *testing.T) {
	a := gatewayActions(&mockGatewayService{})
	config := &migrun.MigrationConfig{}

	require.NoError(t, a.Initialize(context.Background(), config, directResult()))
	assert.Equal(t, testRestoreRouteYAML, config.RestoreRouteYAML)
	assert.Empty(t, config.FenceYAML)
	assert.Empty(t, config.RollbackFenceYAML)

	res := directResult()
	res.RestoreRouteYAML = ""
	err := a.Initialize(context.Background(), &migrun.MigrationConfig{}, res)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "without its restore artifact")
}

func TestTracing_D2SExecute_Direct_RollbackSpanAfterAnUnconfirmedSwitch(t *testing.T) {
	rec := tracingtest.Install(t)
	_, _, _, err := directUnconfirmedSwitchRun(t, false)
	require.Error(t, err)

	rollback := tracingtest.Find(t, tracingtest.Spans(rec), "migration.rollback")
	path, _ := tracingtest.Attr(rollback, "kcp.rollback.path")
	assert.Equal(t, migrun.RollbackPathUnconfirmedSwitch, path.AsString())
}

// A direct switch that landed unconfirmed on a cancelled context cannot restore: the run warns that the static
// route may be live and must be inspected, and makes no further write.
func TestDirect_SwitchUnconfirmedOnCancelledContext_WarnsToInspect(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	patches := &patchRecorder{}
	gw := patches.service()
	gw.WaitForGatewayAcceptedFn = func(context.Context, string, string, time.Duration, time.Duration) error {
		cancel()
		return context.Canceled
	}
	run := newTestRun(gw, cleanWorld().deps())

	err := run.execute(ctx, directResult())

	require.ErrorIs(t, err, ErrDirectSwitchUnconfirmed)
	assert.Len(t, patches.patches, 1, "the switch only: no restore on a cancelled context")
	assert.Contains(t, run.out.String(), "the static route may be live, so inspect the gateway before re-running")
	assert.NotContains(t, run.out.String(), "Dynamic route restored")
}
