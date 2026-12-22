package s2d

import (
	"context"
	"testing"

	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInitialize_CopiesTheConversionArtifactsOntoConfig(t *testing.T) {
	a := gatewayActions(&mockGatewayService{})
	config := &migrun.MigrationConfig{Topics: []string{"stale"}, MigrateTopics: []string{"stale"}, AwaitStopped: []string{"stale"}}
	res := convertResult(t)
	res.PlanBaseline = 9

	require.NoError(t, a.Initialize(context.Background(), config, res))

	assert.Equal(t, res.Route, config.Route)
	assert.Equal(t, res.GatewayYAML, config.GatewayYAML)
	assert.Equal(t, res.SwitchoverYAML, config.SwitchoverYAML)
	assert.Equal(t, res.RestoreRouteYAML, config.RestoreRouteYAML)
	assert.Equal(t, int64(9), config.PlanBaseline)
	assert.Equal(t, int64(9), a.target(config).PlanBaseline, "the gateway target carries the plan's baseline")
	assert.Nil(t, config.Topics, "a conversion promotes no topics")
	assert.Nil(t, config.MigrateTopics)
	assert.Nil(t, config.AwaitStopped)
}

func TestInitialize_RejectsWrongModeAndMissingArtifacts(t *testing.T) {
	t.Run("no result", func(t *testing.T) {
		err := gatewayActions(&mockGatewayService{}).Initialize(context.Background(), &migrun.MigrationConfig{}, nil)
		require.Error(t, err)
	})
	t.Run("refused", func(t *testing.T) {
		config := &migrun.MigrationConfig{}
		res := &migplan.Result{Mode: reconcile.ModeConvertToDynamic, Refused: true, Reasons: []string{"the route is not static on the source"}}

		err := gatewayActions(&mockGatewayService{}).Initialize(context.Background(), config, res)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "the route is not static on the source")
		assert.Empty(t, config.SwitchoverYAML, "config is left alone")
	})
	for _, mode := range []reconcile.PlanMode{reconcile.ModeConvertToStatic, reconcile.ModeDynamic, reconcile.ModeStatic} {
		t.Run("mode "+string(mode), func(t *testing.T) {
			res := convertResult(t)
			res.Mode = mode

			err := gatewayActions(&mockGatewayService{}).Initialize(context.Background(), &migrun.MigrationConfig{}, res)

			require.Error(t, err)
			assert.Contains(t, err.Error(), `"`+string(mode)+`"`)
		})
	}
	for name, edit := range map[string]func(*migplan.Result){
		"route name": func(r *migplan.Result) { r.Route = "" },
		"gateway CR": func(r *migplan.Result) { r.GatewayYAML = "" },
		"switch":     func(r *migplan.Result) { r.SwitchoverYAML = "" },
		"restore":    func(r *migplan.Result) { r.RestoreRouteYAML = "" },
	} {
		t.Run("missing "+name, func(t *testing.T) {
			res := convertResult(t)
			edit(res)
			config := &migrun.MigrationConfig{}

			err := gatewayActions(&mockGatewayService{}).Initialize(context.Background(), config, res)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "without its "+name+" artifact")
			assert.Empty(t, config.Route, "config is left alone")
		})
	}
}

// One table holds both workflows, built without the plan.
func TestFSM_TableAllowsBothPaths(t *testing.T) {
	run := newTestRun((&patchRecorder{}).service())

	run.orch.fsm.SetState(StateInitialized)
	assert.True(t, run.orch.fsm.Can(EventFence), "fence from initialized (groups move)")
	assert.True(t, run.orch.fsm.Can(EventConvert), "convert from initialized (source coordination)")
	assert.False(t, run.orch.fsm.Can(EventAbortFence), "no abort_fence from initialized")

	run.orch.fsm.SetState(StateOffsetsSynced)
	assert.True(t, run.orch.fsm.Can(EventConvert), "convert from offsets_synced (groups move)")

	for _, s := range []string{StateFenced, StateFenceVerified, StateOffsetsSynced} {
		run.orch.fsm.SetState(s)
		assert.True(t, run.orch.fsm.Can(EventAbortFence), "abort_fence from %s", s)
	}
	for _, s := range []string{StateUninitialized, StateInitialized, StateConverted} {
		run.orch.fsm.SetState(s)
		assert.False(t, run.orch.fsm.Can(EventAbortFence), "no abort_fence from %s", s)
	}
	run.orch.fsm.SetState(StateFenced)
	assert.True(t, run.orch.fsm.Can(EventVerifyFence))
	run.orch.fsm.SetState(StateFenceVerified)
	assert.True(t, run.orch.fsm.Can(EventSyncOffsets))
}

func TestWorkflowFor_PicksTheWorkflowFromGroupsMove(t *testing.T) {
	assert.Equal(t, canonicalWorkflow, workflowFor(convertResult(t)), "source coordination: today's workflow")
	assert.Equal(t, workflowGroupsMove, workflowFor(destinationResult(t)))
	assert.Equal(t, canonicalWorkflow, workflowFor(nil), "a nil result takes today's workflow, whose initialize refuses it")
	var events []string
	for _, s := range workflowGroupsMove {
		events = append(events, s.Event)
	}
	assert.Equal(t, []string{EventInitialize, EventFence, EventVerifyFence, EventSyncOffsets, EventConvert}, events)
}

// The run is initialized for real (config carries every artifact), so a convert past the guard would write the
// dynamic route: the empty patch list is the guard's doing.
func TestConvertGuard_RefusesFromInitializedWhenGroupsMove(t *testing.T) {
	rec := &patchRecorder{}
	run := newDestinationRun(rec.service(), &groupSteps{})
	params := ExecutionParams{ReconcileResult: destinationResult(t)}
	require.NoError(t, run.orch.fsm.Event(context.Background(), EventInitialize, params))
	require.Equal(t, StateInitialized, run.state())
	require.NotEmpty(t, run.config.SwitchoverYAML, "a convert past the guard would have a route to write")

	err := run.orch.fsm.Event(context.Background(), EventConvert, params)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "groups move")
	assert.Equal(t, StateInitialized, run.state())
	assert.Empty(t, rec.patches, "no gateway write")
}

// As above: initialized for real, then moved to offsets_synced, so only the guard keeps the convert from writing.
func TestConvertGuard_RefusesFromOffsetsSyncedWhenDirect(t *testing.T) {
	rec := &patchRecorder{}
	run := newDestinationRun(rec.service(), &groupSteps{})
	params := ExecutionParams{ReconcileResult: convertResult(t)}
	require.NoError(t, run.orch.fsm.Event(context.Background(), EventInitialize, params))
	require.NotEmpty(t, run.config.SwitchoverYAML, "a convert past the guard would have a route to write")
	run.orch.fsm.SetState(StateOffsetsSynced)

	err := run.orch.fsm.Event(context.Background(), EventConvert, params)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no group moves")
	assert.Equal(t, StateOffsetsSynced, run.state())
	assert.Empty(t, rec.patches, "no gateway write")
}

func TestInitialize_Destination_CopiesTheFenceArtifacts(t *testing.T) {
	a := gatewayActions(&mockGatewayService{})
	config := &migrun.MigrationConfig{}
	res := destinationResult(t)
	res.FencedAtStart = true

	require.NoError(t, a.Initialize(context.Background(), config, res))

	assert.Equal(t, res.FenceYAML, config.FenceYAML)
	assert.Equal(t, res.RollbackFenceYAML, config.RollbackFenceYAML)
	assert.Equal(t, res.RestoreRouteYAML, config.RestoreRouteYAML)
	assert.True(t, config.RollbackAllowed)
	assert.True(t, config.FencedAtStart)
}

func TestInitialize_Destination_RejectsAPlanWithoutItsFenceArtifacts(t *testing.T) {
	for name, edit := range map[string]func(*migplan.Result){
		"fence":    func(r *migplan.Result) { r.FenceYAML = "" },
		"rollback": func(r *migplan.Result) { r.RollbackFenceYAML = "" },
		"restore":  func(r *migplan.Result) { r.RestoreRouteYAML = "" },
	} {
		t.Run(name, func(t *testing.T) {
			res := destinationResult(t)
			edit(res)
			config := &migrun.MigrationConfig{}

			err := gatewayActions(&mockGatewayService{}).Initialize(context.Background(), config, res)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "without its "+name+" artifact")
			assert.Empty(t, config.Route, "config is left alone")
		})
	}
}

// The fenced workflow's target carries the static fence and the convert; the direct workflow's is today's
// (TestTarget_CarriesTheConvertChangeAsFenceAndSwitch).
func TestTarget_Destination_CarriesTheFenceAndTheConvert(t *testing.T) {
	a := gatewayActions(&mockGatewayService{})
	config := &migrun.MigrationConfig{}
	res := destinationResult(t)
	res.FencedAtStart = true
	require.NoError(t, a.Initialize(context.Background(), config, res))

	tg := a.target(config)

	assert.Equal(t, gateway.RouteChange{Edit: gateway.EditRouteFence, Artifact: []byte(res.FenceYAML)}, tg.Fence)
	assert.Equal(t, convertChange(config), tg.Switch)
	assert.True(t, tg.StartRouteFenced)
}
