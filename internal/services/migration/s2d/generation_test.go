package s2d

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- The gateway changed under kcp since the plan ---

// changedCR is the refusal a guarded write or check returns once the CR moved.
func changedCR(expected, observed int64) *gateway.GenerationChangedError {
	return &gateway.GenerationChangedError{Namespace: "confluent", Gateway: "gateway", Expected: expected, Observed: observed}
}

// scriptedRoutePatches answers the n-th route patch (0-based) with results[n], recording the patches; calls past
// the script succeed, leaving the CR at the version the patch was guarded on.
func scriptedRoutePatches(patches *[]gateway.RoutePatch, results ...func(expected int64) (gateway.PatchResult, error)) func(context.Context, string, string, gateway.RoutePatch, string, int64) (gateway.PatchResult, error) {
	return func(_ context.Context, _, _ string, rp gateway.RoutePatch, configID string, expected int64) (gateway.PatchResult, error) {
		n := len(*patches)
		*patches = append(*patches, rp)
		if n < len(results) {
			return results[n](expected)
		}
		return gateway.PatchResult{ConfigID: configID, Generation: expected}, nil
	}
}

func patchedTo(gen int64) func(int64) (gateway.PatchResult, error) {
	return func(int64) (gateway.PatchResult, error) { return gateway.PatchResult{Generation: gen}, nil }
}

func refusedAs(observed int64) func(int64) (gateway.PatchResult, error) {
	return func(expected int64) (gateway.PatchResult, error) {
		return gateway.PatchResult{}, changedCR(expected, observed)
	}
}

// unconfirmedGenerationRun is a run with plan baseline 4 whose convert's acceptance wait fails once.
func unconfirmedGenerationRun(t *testing.T, patches *[]gateway.RoutePatch, results ...func(int64) (gateway.PatchResult, error)) (*testRun, *mockGatewayService, error) {
	t.Helper()
	gw := &mockGatewayService{
		GetGatewayGenerationFn: func(context.Context, string, string) (int64, error) { return 4, nil },
	}
	gw.PatchRouteGenFn = scriptedRoutePatches(patches, results...)
	accepts := 0
	gw.WaitForGatewayAcceptedFn = func(context.Context, string, string, time.Duration, time.Duration) error {
		accepts++
		if accepts == 1 {
			return fmt.Errorf("gateway spec not accepted")
		}
		return nil
	}
	run := newTestRun(gw)
	res := convertResult(t)
	res.PlanBaseline = 4
	return run, gw, run.orch.Execute(context.Background(), res)
}

func TestExecute_UnconfirmedConvert_CRUnchanged_RestoreIsGuardedOnTheConvertsGeneration(t *testing.T) {
	var patches []gateway.RoutePatch
	_, gw, err := unconfirmedGenerationRun(t, &patches, patchedTo(5), patchedTo(6))

	require.ErrorIs(t, err, ErrConvertUnconfirmed)
	assert.NotErrorIs(t, err, gateway.ErrGatewayChanged)
	require.Len(t, patches, 2, "the convert, then the restore")
	assert.Equal(t, []int64{4, 5}, gw.RouteExpected, "the restore is guarded on the generation the convert left")
}

func TestExecute_UnconfirmedConvert_CRMovedBeforeRestore_StopsWithNoWrite(t *testing.T) {
	var patches []gateway.RoutePatch
	run, _, err := unconfirmedGenerationRun(t, &patches, patchedTo(5), refusedAs(6))

	require.Error(t, err)
	assert.ErrorIs(t, err, ErrConvertUnconfirmed, "the conversion's own failure survives")
	assert.ErrorIs(t, err, gateway.ErrGatewayChanged)
	assert.Contains(t, err.Error(), "kcp made no further gateway write")
	require.Len(t, patches, 2, "the convert, then the refused restore")
	assert.Contains(t, run.out.String(), changedCR(5, 6).Summary(gateway.UnconfirmedConvertStopped))
	assert.NotContains(t, run.out.String(), "Static route restored")
	assert.Equal(t, StateInitialized, run.state())
}

func TestExecute_ConvertPatchRefusal_StopsWithNoRestore(t *testing.T) {
	gw := &mockGatewayService{
		GetGatewayGenerationFn: func(context.Context, string, string) (int64, error) { return 4, nil },
	}
	var patches []gateway.RoutePatch
	gw.PatchRouteGenFn = scriptedRoutePatches(&patches, refusedAs(7))
	run := newTestRun(gw)
	res := convertResult(t)
	res.PlanBaseline = 4

	err := run.orch.Execute(context.Background(), res)

	require.ErrorIs(t, err, gateway.ErrGatewayChanged)
	require.Len(t, patches, 1, "the refused convert only")
	assert.Contains(t, run.out.String(), changedCR(4, 7).Summary("route not converted"))
	assert.NotContains(t, run.out.String(), "restoring the static route")
}
