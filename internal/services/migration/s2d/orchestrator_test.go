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
