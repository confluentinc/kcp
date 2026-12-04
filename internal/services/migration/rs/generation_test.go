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

// assertStoppedWithNoWrite checks a stop on a changed CR after this run's fence. pastLine says whether the stop
// also tells the user that kcp keeps the fence because a reverse-and-start was submitted.
func assertStoppedWithNoWrite(t *testing.T, run *testRun, w *world, err error, summary string, pastLine bool) {
	t.Helper()
	require.ErrorIs(t, err, gateway.ErrGatewayChanged)
	assert.Empty(t, filtered(w.callLog(), "unfence:source"), "no unfence check")
	assert.Equal(t, []string{"patch:fence"}, filtered(w.callLog(), "patch:"), "no gateway write after the fence")
	out := run.out.String()
	assert.Contains(t, out, summary)
	assert.Contains(t, out, "Inspect the gateway:\n   kubectl -n confluent get gateway gateway-initial -o yaml")
	assert.NotContains(t, out, "the fence was removed")
	assert.NotContains(t, out, "keeping the fence")
	if pastLine {
		assertInOrder(t, out, summary, "[WARN] "+pastLineRemediation(planFixture().Reversal.Sides))
	} else {
		assert.NotContains(t, out, "reverse-and-start was submitted")
	}
}

func TestGeneration_ChangedAtVerifyStopsWithNoWrite(t *testing.T) {
	w := readyWorld()
	w.plan.GatewayGeneration = 9
	run := newTestRun(t, w, w.recordingGateway(7))

	err := run.execute(context.Background(), planFixture())

	assertStoppedWithNoWrite(t, run, w, err, changedCR(8, 9).Summary(stoppedAt(StateFenced, false, false)), false)
	assert.Equal(t, []string{"list:target", "patch:fence", "gather"}, w.callLog(), "no validate-only request")
	assert.Equal(t, StateFenced, run.state())
}

func TestGeneration_ChangedBeforeReverseStopsWithNoWrite(t *testing.T) {
	w := readyWorld()
	gw := w.recordingGateway(7)
	generationReads(w, gw, 9)
	run := newTestRun(t, w, gw)

	err := run.execute(context.Background(), planFixture())

	assertStoppedWithNoWrite(t, run, w, err, changedCR(8, 9).Summary("fence applied, nothing reversed"), false)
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

	assertStoppedWithNoWrite(t, run, w, err, changedCR(8, 9).Summary("fence applied, reversal submitted, not finished"), true)
	assert.Equal(t, [][]string{{"a"}}, reverseTopics(w.target), "the second batch is never sent")
	assert.Equal(t, StateFenceVerified, run.state())
}

func TestGeneration_ChangedBeforeSwitchStopsWithNoWrite(t *testing.T) {
	w := readyWorld()
	gw := w.recordingGateway(7)
	generationReads(w, gw, 8, 9)
	run := newTestRun(t, w, gw)

	err := run.execute(context.Background(), planFixture())

	assertStoppedWithNoWrite(t, run, w, err, changedCR(8, 9).Summary("fence applied, topics reversed, route not switched"), true)
	assert.Equal(t, StateSettled, run.state())
}

func TestGeneration_ChangedBeforeSwitchOnAResumeNamesTheLine(t *testing.T) {
	w := readyWorld()
	res := resumeInFlight(w)
	gw := w.recordingGateway(7)
	generationReads(w, gw, 9)
	run := newTestRun(t, w, gw)

	err := run.execute(context.Background(), res)

	require.ErrorIs(t, err, gateway.ErrGatewayChanged)
	assert.False(t, run.orch.actions.ReverseSubmitted(), "an earlier run submitted the reversal")
	assert.Empty(t, filtered(w.callLog(), "patch:", "unfence:source"), "no unfence check and no gateway write")
	summary := changedCR(7, 9).Summary("fence applied, topics reversed, route not switched")
	assertInOrder(t, run.out.String(), summary, "[WARN] "+pastLineRemediation(res.Reversal.Sides))
	assert.Equal(t, StateSettled, run.state())
}
