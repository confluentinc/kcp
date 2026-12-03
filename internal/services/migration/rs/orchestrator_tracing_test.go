package rs

import (
	"context"
	"testing"

	"github.com/confluentinc/kcp/internal/services/migration/killpoint"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/confluentinc/kcp/internal/tracing/tracingtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTracing_RSExecute_StepSpansUnderTheRunSpan(t *testing.T) {
	rec := tracingtest.Install(t)
	w := readyWorld()
	run := newTestRun(t, w, w.recordingGateway(7))
	p := testPolicy()
	p.ReverseBatchSize = 5

	require.NoError(t, run.orch.Execute(context.Background(), planFixture(), p))

	spans := tracingtest.Spans(rec)
	runSpan := tracingtest.Find(t, spans, "migration.run")
	for key, want := range map[string]any{
		"kcp.strategy":           "reversible_static",
		"kcp.migration.id":       "rs-1",
		"kcp.topics.reverse":     int64(2),
		"kcp.reverse_batch_size": int64(5),
		"kcp.backout":            false,
		"kcp.topics.migrate":     int64(2),
		"kcp.rollback_allowed":   true,
	} {
		v, ok := tracingtest.Attr(runSpan, key)
		require.True(t, ok, key)
		assert.Equal(t, want, v.AsInterface(), key)
	}
	assert.Equal(t, []string{
		"step.initialize", "step.wait_for_lags", "step.fence", "step.verify_fence",
		"step.reverse", "step.await_settled", "step.switch",
	}, tracingtest.StepNames(tracingtest.Children(spans, runSpan)))

	verify := tracingtest.Find(t, spans, "step.verify_fence")
	assert.Equal(t, []string{"rs.gather_plan", "rs.same_run", "rs.validate_reverse"},
		tracingtest.Names(tracingtest.Children(spans, verify)))
	tracingtest.AssertNoValues(t, spans, "a", "b", "migration-route")
}

func TestTracing_RSExecute_LagWaitSkippedWhenNothingIsReversed(t *testing.T) {
	rec := tracingtest.Install(t)
	w := readyWorld()
	res := allSwitchOnly(w)
	run := newTestRun(t, w, w.recordingGateway(7))

	require.NoError(t, run.execute(context.Background(), res))

	lags := tracingtest.Find(t, tracingtest.Spans(rec), "step.wait_for_lags")
	skipped, ok := tracingtest.Attr(lags, "kcp.step.skipped")
	require.True(t, ok)
	assert.True(t, skipped.AsBool())
	reason, _ := tracingtest.Attr(lags, "kcp.step.skip_reason")
	assert.Equal(t, "nothing_to_reverse", reason.AsString())
}

func TestTracing_RSExecute_RollbackSpans(t *testing.T) {
	t.Run("this run's fence", func(t *testing.T) {
		rec := tracingtest.Install(t)
		t.Setenv(killpoint.FailEnvVar, EventVerifyFence)
		w := readyWorld()
		run := newTestRun(t, w, w.recordingGateway(7))

		require.Error(t, run.execute(context.Background(), planFixture()))

		spans := tracingtest.Spans(rec)
		rollback := tracingtest.Find(t, spans, "migration.rollback")
		path, _ := tracingtest.Attr(rollback, "kcp.rollback.path")
		assert.Equal(t, migrun.RollbackPathAbortFence, path.AsString())
		abort := tracingtest.Find(t, spans, "step.abort_fence")
		assert.Equal(t, rollback.SpanContext().SpanID(), abort.Parent().SpanID())
	})

	t.Run("an earlier run's fence", func(t *testing.T) {
		rec := tracingtest.Install(t)
		t.Setenv(killpoint.FailEnvVar, EventFence)
		w := readyWorld()
		res := fencedAtStart(w)
		run := newTestRun(t, w, w.recordingGateway(7))

		require.Error(t, run.execute(context.Background(), res))

		spans := tracingtest.Spans(rec)
		rollback := tracingtest.Find(t, spans, "migration.rollback")
		path, _ := tracingtest.Attr(rollback, "kcp.rollback.path")
		assert.Equal(t, migrun.RollbackPathEarlierRunFence, path.AsString())
		assert.Empty(t, tracingtest.FindAll(spans, "step.abort_fence"))
	})

	t.Run("an unconfirmed fence", func(t *testing.T) {
		rec := tracingtest.Install(t)
		w := readyWorld()
		gw := w.recordingGateway(7)
		failingAccept(gw, 1)
		run := newTestRun(t, w, gw)

		require.Error(t, run.execute(context.Background(), planFixture()))

		rollback := tracingtest.Find(t, tracingtest.Spans(rec), "migration.rollback")
		path, _ := tracingtest.Attr(rollback, "kcp.rollback.path")
		assert.Equal(t, migrun.RollbackPathUnconfirmedFence, path.AsString())
	})

	t.Run("none past the line", func(t *testing.T) {
		rec := tracingtest.Install(t)
		t.Setenv(killpoint.FailEnvVar, EventAwaitSettled)
		w := readyWorld()
		run := newTestRun(t, w, w.recordingGateway(7))

		require.Error(t, run.execute(context.Background(), planFixture()))

		assert.Empty(t, tracingtest.FindAll(tracingtest.Spans(rec), "migration.rollback"))
	})
}
