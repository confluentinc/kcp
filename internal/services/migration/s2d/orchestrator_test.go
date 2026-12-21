package s2d

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migration/killpoint"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testRun is a real orchestrator over a mocked gateway, with its terminal output captured.
type testRun struct {
	orch   *S2DOrchestrator
	config *migrun.MigrationConfig
	out    *strings.Builder
	errOut *strings.Builder
}

func newTestRun(gw gateway.TransitionClient) *testRun {
	config := &migrun.MigrationConfig{MigrationId: "test-s2d", K8sNamespace: "confluent", InitialCrName: "gateway"}
	actions := NewS2DActions(fakeTransitioner(gw))
	out, errOut := &strings.Builder{}, &strings.Builder{}
	actions.reporter = &reporter{out: out, err: errOut}
	return &testRun{orch: NewS2DOrchestrator(config, actions), config: config, out: out, errOut: errOut}
}

func (r *testRun) state() string { return r.orch.fsm.Current() }

// unconfirmedConvertGateway fails the convert's acceptance wait (the first) so the dynamic route lands but is
// never confirmed; the restore's wait succeeds.
func unconfirmedConvertGateway(rec *patchRecorder) *mockGatewayService {
	gw := rec.service()
	accepts := 0
	gw.WaitForGatewayAcceptedFn = func(context.Context, string, string, time.Duration, time.Duration) error {
		accepts++
		if accepts == 1 {
			return fmt.Errorf("operator never reconciled")
		}
		return nil
	}
	return gw
}

// An uninterrupted conversion: the plan-generation check first, then one whole-route convert patch guarded on
// that generation, confirmed.
func TestExecute_HappyPath(t *testing.T) {
	var calls []string
	var patches []gateway.RoutePatch
	gw := &mockGatewayService{
		GetGatewayGenerationFn: func(context.Context, string, string) (int64, error) {
			calls = append(calls, "generation")
			return 4, nil
		},
		PatchRouteGenFn: func(_ context.Context, _, _ string, rp gateway.RoutePatch, configID string, expected int64) (gateway.PatchResult, error) {
			calls = append(calls, "patch")
			patches = append(patches, rp)
			return gateway.PatchResult{ConfigID: configID, Generation: expected + 1}, nil
		},
	}
	run := newTestRun(gw)
	res := convertResult(t)
	res.PlanBaseline = 4

	require.NoError(t, run.orch.Execute(context.Background(), res))

	assert.Equal(t, StateConverted, run.state())
	require.Len(t, patches, 1, "one whole-route patch")
	assert.Empty(t, patches[0].Field)
	assert.Equal(t, fragmentRoute(t, res.SwitchoverYAML), patches[0].Value, "the converted route")
	require.NotEmpty(t, calls)
	assert.Equal(t, "generation", calls[0], "VerifyUnchangedSincePlan reads the CR before the patch")
	assert.Contains(t, calls, "patch")
	assert.Equal(t, []int64{4}, gw.RouteExpected, "the patch is guarded on the plan's generation")
	out := run.out.String()
	assert.Contains(t, out, "Converting route to dynamic...")
	assert.Contains(t, out, "Dynamic route applied")
	assert.Contains(t, out, "Route conversion complete!")
}

func TestExecute_RefusedReconcilePlanFailsAndStaysUninitialized(t *testing.T) {
	rec := &patchRecorder{}
	run := newTestRun(rec.service())
	res := &migplan.Result{Mode: "convert-to-dynamic", Refused: true, Reasons: []string{"the route is not static on the source"}}

	err := run.orch.Execute(context.Background(), res)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "the route is not static on the source")
	assert.Equal(t, StateUninitialized, run.state())
	assert.Empty(t, rec.patches)
}

func TestExecute_MissingGatewayClientFailsBeforeAnyStep(t *testing.T) {
	run := newTestRun(nil)

	err := run.orch.Execute(context.Background(), convertResult(t))

	require.EqualError(t, err, "the route conversion is missing dependencies: GatewayService")
	assert.Equal(t, StateUninitialized, run.state())
	assert.Empty(t, run.out.String(), "no step header or step output may be printed")
}

// A Gateway CR changed since the plan stops the run before any gateway write.
func TestExecute_GatewayChangedStopsWithNoWrite(t *testing.T) {
	gw := &mockGatewayService{
		GetGatewayGenerationFn: func(context.Context, string, string) (int64, error) { return 7, nil },
	}
	var patches []gateway.RoutePatch
	gw.PatchRouteGenFn = scriptedRoutePatches(&patches)
	detects := 0
	gw.DetectCapabilityFn = func(context.Context, string, string, int, []byte, []byte) (gateway.Capability, error) {
		detects++
		return gateway.Capability{Mode: gateway.VerifyRollout}, nil
	}
	run := newTestRun(gw)
	res := convertResult(t)
	res.PlanBaseline = 4

	err := run.orch.Execute(context.Background(), res)

	require.Error(t, err)
	assert.ErrorIs(t, err, gateway.ErrGatewayChanged)
	assert.NotErrorIs(t, err, ErrConvertUnconfirmed)
	assert.Empty(t, patches, "no gateway write")
	assert.Empty(t, gw.RouteExpected, "no patch was even attempted")
	assert.Zero(t, detects, "the check precedes every other gateway call")
	assert.Contains(t, run.out.String(), changedCR(4, 7).Summary("route not converted"))
	assert.Contains(t, run.errOut.String(), changedCR(4, 7).Remediation())
	assert.NotContains(t, run.out.String(), "restoring the static route")
	assert.Equal(t, StateInitialized, run.state())
}

// A convert that landed but was not confirmed is rolled back by restoring the static start route.
func TestExecute_UnconfirmedConvertRestoresStaticRoute(t *testing.T) {
	rec := &patchRecorder{}
	run := newTestRun(unconfirmedConvertGateway(rec))
	res := convertResult(t)

	err := run.orch.Execute(context.Background(), res)

	require.ErrorIs(t, err, ErrConvertUnconfirmed)
	assert.NotErrorIs(t, err, migrun.ErrFenceUnconfirmed)
	assert.NotErrorIs(t, err, migrun.ErrSwitchUnconfirmed)
	assert.Equal(t, StateInitialized, run.state(), "the convert transition never completed")
	require.Len(t, rec.patches, 2, "the convert, then exactly one restore")
	assert.Empty(t, rec.patches[0].Field)
	assert.Equal(t, fragmentRoute(t, res.SwitchoverYAML), rec.patches[0].Value)
	assert.Empty(t, rec.patches[1].Field, "the restore is a whole-route replace")
	assert.Equal(t, fragmentRoute(t, res.RestoreRouteYAML), rec.patches[1].Value, "the restore puts back the start-of-run static route")

	stepFailure := fmt.Errorf("failed during %s: %w", stepFor(t, EventConvert).Description, unwrapToStep(t, err))
	out := run.out.String()
	assert.Contains(t, out, gateway.ConvertUnconfirmedWarning(stepFailure))
	assert.Contains(t, out, "Static route applied")
	assert.Contains(t, out, "Static route restored — traffic unchanged, every topic still on the source")
	assert.Equal(t, 1, strings.Count(out, "Static route restored"), "a successful restore says it was restored once, on confirmation")
	assert.Equal(t, 1, strings.Count(out, "operator never reconciled"), "the step failure is printed once, in the warning")
	assert.NotContains(t, out, "Route conversion complete!")
}

// unwrapToStep recovers the convert action's own error from the step failure Execute returned, so a test can
// rebuild the exact warning text.
func unwrapToStep(t *testing.T, err error) error {
	t.Helper()
	const prefix = "failed during converting route to dynamic: "
	require.True(t, strings.HasPrefix(err.Error(), prefix), err.Error())
	type wrapper interface{ Unwrap() error }
	w, ok := err.(wrapper)
	require.True(t, ok)
	return w.Unwrap()
}

// A definite operator rejection is told as such in the warning.
func TestExecute_RejectedConvertNamesTheOperatorsReason(t *testing.T) {
	rec := &patchRecorder{}
	gw := rec.service()
	accepts := 0
	gw.WaitForGatewayAcceptedFn = func(context.Context, string, string, time.Duration, time.Duration) error {
		accepts++
		if accepts == 1 {
			return &gateway.GatewayRejectedError{Reason: "InvalidSpec"}
		}
		return nil
	}
	run := newTestRun(gw)

	require.ErrorIs(t, run.orch.Execute(context.Background(), convertResult(t)), ErrConvertUnconfirmed)

	assert.Contains(t, run.out.String(), "Confluent operator rejected the dynamic route (reason: InvalidSpec)")
	assert.Len(t, rec.patches, 2)
}

// A convert that never reached the cluster is not rolled back: there is nothing to restore.
func TestExecute_NotLandedDoesNotRestore(t *testing.T) {
	var patches []gateway.RoutePatch
	gw := &mockGatewayService{}
	gw.PatchRouteGenFn = func(_ context.Context, _, _ string, rp gateway.RoutePatch, _ string, _ int64) (gateway.PatchResult, error) {
		patches = append(patches, rp)
		return gateway.PatchResult{}, fmt.Errorf("k8s API unavailable")
	}
	run := newTestRun(gw)

	err := run.orch.Execute(context.Background(), convertResult(t))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "k8s API unavailable")
	assert.NotErrorIs(t, err, ErrConvertUnconfirmed)
	assert.Len(t, patches, 1, "one patch attempt, no restore")
	assert.NotContains(t, run.out.String(), "restoring the static route")
	assert.Equal(t, StateInitialized, run.state())
}

// A failed restore is reported alongside the convert failure.
func TestExecute_RestoreFailureIsReported(t *testing.T) {
	rec := &patchRecorder{}
	gw := rec.service()
	gw.WaitForGatewayAcceptedFn = func(context.Context, string, string, time.Duration, time.Duration) error {
		return fmt.Errorf("operator never reconciled")
	}
	run := newTestRun(gw)

	err := run.orch.Execute(context.Background(), convertResult(t))

	require.Error(t, err)
	assert.ErrorIs(t, err, ErrConvertUnconfirmed, "the conversion's own failure survives")
	assert.Contains(t, err.Error(), "restoring the static route")
	assert.Contains(t, err.Error(), "the Gateway CR may hold the static or the dynamic route")
	assert.Contains(t, err.Error(), "Re-run kcp: it finishes the conversion from either shape")
	assert.Len(t, rec.patches, 2, "the convert and the failed restore")
	assert.NotContains(t, run.out.String(), "traffic unchanged", "the restore landed but was never confirmed")
	assert.Equal(t, StateInitialized, run.state())
}

func TestExecute_CancelledContextNoCompensation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rec := &patchRecorder{}
	gw := rec.service()
	gw.WaitForGatewayAcceptedFn = func(context.Context, string, string, time.Duration, time.Duration) error {
		cancel()
		return context.Canceled
	}
	run := newTestRun(gw)

	err := run.orch.Execute(ctx, convertResult(t))

	require.Error(t, err)
	assert.Len(t, rec.patches, 1, "only the convert: no restore on a dead context")
	assert.NotContains(t, run.out.String(), "restoring the static route")
	assert.Equal(t, StateInitialized, run.state())
}

func TestExecute_FailureHookFailsTheConvertInPlace(t *testing.T) {
	t.Setenv(killpoint.FailEnvVar, EventConvert)
	rec := &patchRecorder{}
	run := newTestRun(rec.service())

	err := run.orch.Execute(context.Background(), convertResult(t))

	require.Error(t, err)
	assert.Contains(t, err.Error(), killpoint.FailEnvVar)
	assert.Empty(t, rec.patches, "the hook replaces the action")
	assert.Equal(t, StateInitialized, run.state())
}

func TestExecute_KillPointCancelsAfterTheNamedState(t *testing.T) {
	t.Setenv(killpoint.EnvVar, StateInitialized)
	rec := &patchRecorder{}
	run := newTestRun(rec.service())

	err := run.orch.Execute(context.Background(), convertResult(t))

	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, StateInitialized, run.state())
	assert.Empty(t, rec.patches)
}

func TestStoppedAt(t *testing.T) {
	assert.Equal(t, "route not converted", stoppedAt(StateUninitialized))
	assert.Equal(t, "route not converted", stoppedAt(StateInitialized))
	assert.Equal(t, "route converted", stoppedAt(StateConverted))
	assert.Equal(t, "run stopped at state x", stoppedAt("x"))
}

func stepFor(t *testing.T, event string) WorkflowStep {
	t.Helper()
	for _, s := range canonicalWorkflow {
		if s.Event == event {
			return s
		}
	}
	t.Fatalf("no workflow step for %s", event)
	return WorkflowStep{}
}

// The FSM names no gateway internals; it builds a gateway.Target and calls the Transitioner.
func TestS2DNamesNoGatewayInternals(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	forbidden := []string{"kubectl", "configId", "/config", "PatchGatewayRoute", "RoutePatch", `"rules"`, `"streamingDomain"`, "9180"}
	checked := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		require.NoError(t, err)
		checked++
		for _, word := range forbidden {
			assert.NotContains(t, string(b), word, "%s names gateway internals", f)
		}
	}
	assert.Positive(t, checked)
}

// ----- destination coordination: the fenced workflow -----

// groupSteps counts and scripts the verify_fence and sync_offsets stubs a fenced run calls, in order.
type groupSteps struct {
	calls                []string
	verifyErr, syncErr   error
	verifyHook, syncHook func(config *migrun.MigrationConfig)
}

func (g *groupSteps) option() Option {
	return withGroupSteps(
		func(_ context.Context, config *migrun.MigrationConfig) error {
			g.calls = append(g.calls, EventVerifyFence)
			if g.verifyHook != nil {
				g.verifyHook(config)
			}
			return g.verifyErr
		},
		func(_ context.Context, config *migrun.MigrationConfig) error {
			g.calls = append(g.calls, EventSyncOffsets)
			if g.syncHook != nil {
				g.syncHook(config)
			}
			return g.syncErr
		},
	)
}

// withGroupSteps injects the group steps a fenced run calls; Task 9's WithGroupSync is the production option.
func withGroupSteps(verify, sync stepFunc) Option {
	return func(a *S2DActions) {
		a.verifyFence = verify
		a.syncOffsets = sync
	}
}

// newDestinationRun is newTestRun with the group-step stubs wired.
func newDestinationRun(gw gateway.TransitionClient, steps *groupSteps) *testRun {
	config := &migrun.MigrationConfig{MigrationId: "test-s2d", K8sNamespace: "confluent", InitialCrName: "gateway"}
	actions := NewS2DActions(fakeTransitioner(gw), steps.option())
	out, errOut := &strings.Builder{}, &strings.Builder{}
	actions.reporter = &reporter{out: out, err: errOut}
	return &testRun{orch: NewS2DOrchestrator(config, actions), config: config, out: out, errOut: errOut}
}

// destinationResult is the reconcile result of a destination-mode conversion: groups move, so the plan carries
// kcp's static fence and the unfenced start route as its rollback (the same route the restore puts back).
func destinationResult(t *testing.T) *migplan.Result {
	t.Helper()
	res := convertResult(t)
	res.GroupsMove = true
	res.FenceYAML = routeChangeGolden(t, "fence.yaml")
	res.RollbackFenceYAML = routeChangeGolden(t, "rollback.yaml")
	res.RollbackAllowed = true
	return res
}

func fenceValue(t *testing.T) any {
	t.Helper()
	v, err := gateway.FragmentValue([]byte(routeChangeGolden(t, "fence.yaml")), "fence")
	require.NoError(t, err)
	return v
}

func (p *patchRecorder) fields() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := []string{}
	for _, rp := range p.patches {
		out = append(out, rp.Field)
	}
	return out
}

// acceptFailsAt fails the n-th acceptance wait (1-based) so that patch lands but is never confirmed.
func acceptFailsAt(gw *mockGatewayService, n int) {
	accepts := 0
	gw.WaitForGatewayAcceptedFn = func(context.Context, string, string, time.Duration, time.Duration) error {
		accepts++
		if accepts == n {
			return fmt.Errorf("operator never reconciled")
		}
		return nil
	}
}

func TestExecute_SourceMode_EmitsInitializeConvertOnly(t *testing.T) {
	rec := &patchRecorder{}
	steps := &groupSteps{}
	run := newDestinationRun(rec.service(), steps)

	require.NoError(t, run.orch.Execute(context.Background(), convertResult(t)))

	assert.Equal(t, StateConverted, run.state())
	assert.Equal(t, []string{""}, rec.fields(), "the convert only: no fence, no unfence")
	assert.Empty(t, steps.calls, "verify_fence and sync_offsets never run")
	assert.NotContains(t, strings.ToLower(run.out.String()), "fenc")
	assert.False(t, run.config.FencedAtStart)
	assert.False(t, run.config.RollbackAllowed, "source mode copies nothing beyond today's artifacts")
	assert.Empty(t, run.config.FenceYAML)
}

func TestExecute_Destination_EmitsFullWorkflow(t *testing.T) {
	rec := &patchRecorder{}
	steps := &groupSteps{}
	run := newDestinationRun(rec.service(), steps)
	res := destinationResult(t)

	require.NoError(t, run.orch.Execute(context.Background(), res))

	assert.Equal(t, StateConverted, run.state())
	assert.Equal(t, []string{EventVerifyFence, EventSyncOffsets}, steps.calls)
	require.Equal(t, []string{"fence", ""}, rec.fields(), "the fence, then the convert")
	assert.Equal(t, fenceValue(t), rec.patches[0].Value)
	assert.Equal(t, fragmentRoute(t, res.SwitchoverYAML), rec.patches[1].Value)
	out := run.out.String()
	for _, header := range []string{"Initializing route conversion...", "Fencing route...", "Verifying fence...", "Syncing committed offsets...", "Converting route to dynamic..."} {
		assert.Contains(t, out, header)
	}
	assert.Contains(t, out, "Route conversion complete!")
}

// A fenced run without its group steps wired refuses before any step: it must never fence a route it cannot
// finish.
func TestExecute_Destination_WithoutGroupSyncRefusesBeforeAnyStep(t *testing.T) {
	rec := &patchRecorder{}
	run := newTestRun(rec.service())

	err := run.orch.Execute(context.Background(), destinationResult(t))

	require.EqualError(t, err, "the route conversion is missing dependencies: group sync (verify_fence, sync_offsets)")
	assert.Equal(t, StateUninitialized, run.state())
	assert.Empty(t, rec.patches)
	assert.Empty(t, run.out.String())
}

// A failure after this run's fence takes abort_fence: one unfence, the start-of-run static route back whole.
func TestAbortFence_UnfencesToStartRoute(t *testing.T) {
	for _, tc := range []struct {
		name  string
		steps *groupSteps
		calls []string
	}{
		{"verify_fence fails", &groupSteps{verifyErr: fmt.Errorf("fence re-check refused")}, []string{EventVerifyFence}},
		{"sync_offsets fails", &groupSteps{syncErr: fmt.Errorf("commit refused")}, []string{EventVerifyFence, EventSyncOffsets}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &patchRecorder{}
			run := newDestinationRun(rec.service(), tc.steps)
			res := destinationResult(t)

			err := run.orch.Execute(context.Background(), res)

			require.Error(t, err)
			assert.NotErrorIs(t, err, migrun.ErrFenceUnconfirmed)
			assert.Equal(t, tc.calls, tc.steps.calls)
			assert.Equal(t, StateInitialized, run.state(), "abort_fence took the FSM back to initialized")
			require.Equal(t, []string{"fence", ""}, rec.fields(), "the fence, then exactly one unfence")
			assert.Equal(t, fragmentRoute(t, res.RollbackFenceYAML), rec.patches[1].Value, "the unfenced start-of-run static route")
			out := run.out.String()
			assert.Contains(t, out, "failed — attempting to remove the fence")
			assert.Contains(t, out, "Gateway unfenced — traffic restored to pre-fence state")
			assert.NotContains(t, out, "Route conversion complete!")
		})
	}
}

// A failed unfence leaves the FSM fenced and says so in the error.
func TestAbortFence_UnfenceFailureIsReported(t *testing.T) {
	rec := &patchRecorder{failAt: map[int]error{2: fmt.Errorf("k8s API unavailable")}}
	run := newDestinationRun(rec.service(), &groupSteps{verifyErr: fmt.Errorf("fence re-check refused")})

	err := run.orch.Execute(context.Background(), destinationResult(t))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "fence re-check refused")
	assert.Contains(t, err.Error(), "k8s API unavailable")
	assert.Contains(t, err.Error(), "inspect the gateway before re-running")
	assert.Equal(t, StateFenced, run.state(), "the abort transition was cancelled")
}

func TestFence_UnconfirmedRemovesFence(t *testing.T) {
	rec := &patchRecorder{}
	gw := rec.service()
	acceptFailsAt(gw, 1)
	steps := &groupSteps{}
	run := newDestinationRun(gw, steps)
	res := destinationResult(t)

	err := run.orch.Execute(context.Background(), res)

	require.ErrorIs(t, err, migrun.ErrFenceUnconfirmed)
	assert.NotErrorIs(t, err, ErrConvertUnconfirmed)
	assert.Empty(t, steps.calls)
	assert.Equal(t, StateInitialized, run.state(), "the fence transition never completed")
	require.Equal(t, []string{"fence", ""}, rec.fields(), "the fence, then the patch removing it")
	assert.Equal(t, fragmentRoute(t, res.RollbackFenceYAML), rec.patches[1].Value)
	out := run.out.String()
	assert.Contains(t, out, "Fence could not be confirmed on every gateway pod — attempting to remove it")
	assert.Contains(t, out, "Fence removed — traffic restored to pre-fence state")
}

func TestFence_UnconfirmedRemovalFailureReportsBoth(t *testing.T) {
	rec := &patchRecorder{failAt: map[int]error{2: fmt.Errorf("k8s API unavailable")}}
	gw := rec.service()
	acceptFailsAt(gw, 1)
	run := newDestinationRun(gw, &groupSteps{})

	err := run.orch.Execute(context.Background(), destinationResult(t))

	require.ErrorIs(t, err, migrun.ErrFenceUnconfirmed)
	assert.Contains(t, err.Error(), "operator never reconciled")
	assert.Contains(t, err.Error(), "k8s API unavailable")
	assert.Len(t, rec.patches, 2)
}

// Resume (R5a): an earlier run's fence is up at the start. The fence step re-applies it (a no-op in effect) and
// the run proceeds.
func TestFence_FencedAtStart_AppliesAndProceeds(t *testing.T) {
	rec := &patchRecorder{}
	var startFenced []bool
	steps := &groupSteps{}
	run := newDestinationRun(rec.service(), steps)
	steps.verifyHook = func(config *migrun.MigrationConfig) {
		startFenced = append(startFenced, run.orch.actions.target(config).StartRouteFenced)
	}
	res := destinationResult(t)
	res.FencedAtStart = true

	require.NoError(t, run.orch.Execute(context.Background(), res))

	assert.Equal(t, StateConverted, run.state())
	assert.True(t, run.config.FencedAtStart)
	assert.Equal(t, []bool{true}, startFenced, "the target tells the gateway the start route is fenced")
	assert.Equal(t, []string{EventVerifyFence, EventSyncOffsets}, steps.calls)
	require.Equal(t, []string{"fence", ""}, rec.fields(), "the fence is re-applied, then the convert")
	assert.Equal(t, fenceValue(t), rec.patches[0].Value)
}

// Resume: a fence step that never landed while an earlier run's fence is up unfences the gateway directly (no
// FSM edge: this run never reached fenced).
func TestFence_FencedAtStart_AFenceStepFailureUnfences(t *testing.T) {
	rec := &patchRecorder{failAt: map[int]error{1: fmt.Errorf("k8s API unavailable")}}
	run := newDestinationRun(rec.service(), &groupSteps{})
	res := destinationResult(t)
	res.FencedAtStart = true

	err := run.orch.Execute(context.Background(), res)

	require.Error(t, err)
	assert.NotErrorIs(t, err, migrun.ErrFenceUnconfirmed)
	require.Equal(t, []string{"fence", ""}, rec.fields(), "the failed fence, then the unfence")
	assert.Equal(t, fragmentRoute(t, res.RollbackFenceYAML), rec.patches[1].Value)
	assert.Equal(t, StateInitialized, run.state())
	assert.Contains(t, run.out.String(), "Fencing route failed — attempting to remove the fence")
	assert.Contains(t, run.out.String(), "Gateway unfenced")
}

func TestFence_NotFencedAtStart_AFenceStepFailureLiftsNothing(t *testing.T) {
	rec := &patchRecorder{failAt: map[int]error{1: fmt.Errorf("k8s API unavailable")}}
	run := newDestinationRun(rec.service(), &groupSteps{})

	err := run.orch.Execute(context.Background(), destinationResult(t))

	require.Error(t, err)
	assert.Len(t, rec.patches, 1, "the failed fence only")
	assert.NotContains(t, run.out.String(), "attempting to remove the fence")
	assert.Equal(t, StateInitialized, run.state())
}

// An unconfirmed convert in a fenced run is handled as today: the start-of-run static route is restored (it is
// also the unfenced route), outside the FSM, and abort_fence is not taken.
func TestConvert_UnconfirmedStillRestoresStaticRoute(t *testing.T) {
	rec := &patchRecorder{}
	gw := rec.service()
	acceptFailsAt(gw, 2)
	run := newDestinationRun(gw, &groupSteps{})
	res := destinationResult(t)

	err := run.orch.Execute(context.Background(), res)

	require.ErrorIs(t, err, ErrConvertUnconfirmed)
	assert.NotErrorIs(t, err, migrun.ErrFenceUnconfirmed)
	assert.NotErrorIs(t, err, migrun.ErrSwitchUnconfirmed)
	assert.Equal(t, StateOffsetsSynced, run.state(), "the convert transition never completed; no abort_fence")
	require.Equal(t, []string{"fence", "", ""}, rec.fields(), "the fence, the convert, then exactly one restore")
	assert.Equal(t, fragmentRoute(t, res.RestoreRouteYAML), rec.patches[2].Value)
	out := run.out.String()
	assert.Contains(t, out, "restoring the static route")
	assert.Contains(t, out, "Static route restored")
	assert.NotContains(t, out, "attempting to remove the fence")
}

// A convert that never reached the CR in a fenced run leaves this run's fence up: offsets on the destination are
// still inert, so abort_fence unfences.
func TestConvert_NotLandedInAFencedRunAbortsFence(t *testing.T) {
	rec := &patchRecorder{failAt: map[int]error{2: fmt.Errorf("k8s API unavailable")}}
	run := newDestinationRun(rec.service(), &groupSteps{})
	res := destinationResult(t)

	err := run.orch.Execute(context.Background(), res)

	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrConvertUnconfirmed)
	assert.Equal(t, StateInitialized, run.state())
	require.Equal(t, []string{"fence", "", ""}, rec.fields(), "the fence, the failed convert, then the unfence")
	assert.Equal(t, fragmentRoute(t, res.RollbackFenceYAML), rec.patches[2].Value)
	assert.Contains(t, run.out.String(), "Converting route to dynamic failed — attempting to remove the fence")
}

// A Gateway CR changed since the plan stops a fenced run with no further write: no unfence.
func TestExecute_Destination_GatewayChangedAtConvertStopsWithNoWrite(t *testing.T) {
	var patches []gateway.RoutePatch
	gw := &mockGatewayService{
		// Someone edits the CR once kcp's fence is on it: the convert's check reads a newer version.
		GetGatewayGenerationFn: func(context.Context, string, string) (int64, error) {
			if len(patches) > 0 {
				return 9, nil
			}
			return 4, nil
		},
	}
	gw.PatchRouteGenFn = scriptedRoutePatches(&patches)
	run := newDestinationRun(gw, &groupSteps{})
	res := destinationResult(t)
	res.PlanBaseline = 4

	err := run.orch.Execute(context.Background(), res)

	require.ErrorIs(t, err, gateway.ErrGatewayChanged)
	require.Len(t, patches, 1, "the fence only: no convert, no unfence")
	assert.Equal(t, "fence", patches[0].Field)
	assert.Equal(t, StateOffsetsSynced, run.state())
	assert.Contains(t, run.out.String(), "offsets synced, route not converted")
	assert.NotContains(t, run.out.String(), "attempting to remove the fence")
}

func TestFencedStoppedAt(t *testing.T) {
	assert.Equal(t, "no fence applied", fencedStoppedAt(StateInitialized, false))
	assert.Equal(t, "an earlier run's fence applied", fencedStoppedAt(StateInitialized, true))
	assert.Equal(t, "fence applied, not verified", fencedStoppedAt(StateFenced, false))
	assert.Equal(t, "fence applied, offsets not synced", fencedStoppedAt(StateFenceVerified, false))
	assert.Equal(t, "offsets synced, route not converted", fencedStoppedAt(StateOffsetsSynced, false))
	assert.Equal(t, "route converted", fencedStoppedAt(StateConverted, false))
	assert.Equal(t, "run stopped at state x", fencedStoppedAt("x", false))
}

// RollbackAllowed=false (a plan that forbids a rollback) keeps an unconfirmed fence, with the shared wording.
func TestFence_UnconfirmedRollbackForbiddenKeepsTheFence(t *testing.T) {
	rec := &patchRecorder{}
	gw := rec.service()
	acceptFailsAt(gw, 1)
	steps := &groupSteps{}
	run := newDestinationRun(gw, steps)
	res := destinationResult(t)
	res.RollbackAllowed = false

	err := run.orch.Execute(context.Background(), res)

	require.ErrorIs(t, err, migrun.ErrFenceUnconfirmed)
	assert.Empty(t, steps.calls)
	require.Equal(t, []string{"fence"}, rec.fields(), "the fence only: no removal")
	out := run.out.String()
	assert.Contains(t, out, gateway.FenceKeptWarning(rollbackForbiddenReason))
	assert.NotContains(t, out, "attempting to remove")
}

// RollbackAllowed=false keeps this run's fence after a later step fails: no abort_fence.
func TestAbortFence_RollbackForbiddenKeepsTheFence(t *testing.T) {
	rec := &patchRecorder{}
	run := newDestinationRun(rec.service(), &groupSteps{verifyErr: fmt.Errorf("fence re-check refused")})
	res := destinationResult(t)
	res.RollbackAllowed = false

	err := run.orch.Execute(context.Background(), res)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "fence re-check refused")
	assert.Equal(t, StateFenced, run.state(), "no abort_fence")
	require.Equal(t, []string{"fence"}, rec.fields(), "the fence only: no unfence")
	out := run.out.String()
	assert.Contains(t, out, "Verifying fence failed — keeping the fence: "+rollbackForbiddenReason)
	assert.NotContains(t, out, "attempting to remove the fence")
}
