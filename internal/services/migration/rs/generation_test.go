package rs

import (
	"context"
	"sync"
	"testing"

	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/gateway/gatewaytest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// changedCR is the refusal a guarded write or check returns once the CR moved.
func changedCR(expected, observed int64) *gateway.GenerationChangedError {
	return &gateway.GenerationChangedError{Namespace: "confluent", Gateway: "gateway-initial", Expected: expected, Observed: observed}
}

// generationReads makes the i-th (0-based) gateway generation read return gens[i], the last once they run out.
func generationReads(w *world, gw *gatewaytest.Fake, gens ...int64) {
	var mu sync.Mutex
	reads := 0
	gw.GetGatewayGenerationFn = func(context.Context, string, string) (int64, error) {
		w.record("verify-unchanged")
		mu.Lock()
		defer mu.Unlock()
		i := min(reads, len(gens)-1)
		reads++
		return gens[i], nil
	}
}

func assertStoppedWithNoWrite(t *testing.T, run *testRun, w *world, err error, summary string) {
	t.Helper()
	require.ErrorIs(t, err, gateway.ErrGatewayChanged)
	assert.Empty(t, filtered(w.callLog(), "unfence:source"), "no unfence check")
	assert.Equal(t, []string{"patch:fence"}, filtered(w.callLog(), "patch:"), "no gateway write after the fence")
	out := run.out.String()
	assert.Contains(t, out, summary)
	assert.Contains(t, out, "Inspect the gateway:\n   kubectl -n confluent get gateway gateway-initial -o yaml")
	assert.NotContains(t, out, "the fence was removed")
	assert.NotContains(t, out, "keeping the fence")
}

func TestGeneration_ChangedAtVerifyStopsWithNoWrite(t *testing.T) {
	w := readyWorld()
	w.plan.GatewayGeneration = 9
	run := newTestRun(t, w, w.recordingGateway(7))

	err := run.execute(context.Background(), planFixture())

	assertStoppedWithNoWrite(t, run, w, err, changedCR(8, 9).Summary(stoppedAt(StateFenced, false, false)))
	assert.Equal(t, []string{"list:target", "patch:fence", "gather"}, w.callLog(), "no validate-only request")
	assert.Equal(t, StateFenced, run.state())
}

func TestGeneration_ChangedBeforeReverseStopsWithNoWrite(t *testing.T) {
	w := readyWorld()
	gw := w.recordingGateway(7)
	generationReads(w, gw, 9)
	run := newTestRun(t, w, gw)

	err := run.execute(context.Background(), planFixture())

	assertStoppedWithNoWrite(t, run, w, err, changedCR(8, 9).Summary("fence applied, nothing reversed"))
	assert.Equal(t, []string{"list:target", "patch:fence", "gather", "validate:target:a,b", "verify-unchanged"}, w.callLog(),
		"no reverse-and-start")
	assert.False(t, run.orch.actions.ReverseSubmitted())
	assert.Equal(t, StateFenceVerified, run.state())
}

func TestGeneration_ChangedBetweenBatchesStopsWithNoWrite(t *testing.T) {
	w := readyWorld()
	gw := w.recordingGateway(7)
	generationReads(w, gw, 8, 9)
	run := newTestRun(t, w, gw)
	p := testPolicy()
	p.ReverseBatchSize = 1

	err := run.orch.Execute(context.Background(), planFixture(), p)

	assertStoppedWithNoWrite(t, run, w, err, changedCR(8, 9).Summary("fence applied, reversal submitted but not confirmed"))
	assert.Equal(t, [][]string{{"a"}}, reverseTopics(w.target), "the second batch is never sent")
	assert.Equal(t, StateFenceVerified, run.state())
}

func TestGeneration_ChangedBeforeSwitchStopsWithNoWrite(t *testing.T) {
	w := readyWorld()
	gw := w.recordingGateway(7)
	generationReads(w, gw, 8, 9)
	run := newTestRun(t, w, gw)

	err := run.execute(context.Background(), planFixture())

	assertStoppedWithNoWrite(t, run, w, err, changedCR(8, 9).Summary("fence applied, topics reversed, route not switched"))
	assert.Equal(t, StateSettled, run.state())
}
