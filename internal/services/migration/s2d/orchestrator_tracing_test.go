package s2d

import (
	"context"
	"errors"
	"testing"

	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/confluentinc/kcp/internal/tracing/tracingtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExecute_Tracing(t *testing.T) {
	t.Run("happy path", func(t *testing.T) {
		rec := tracingtest.Install(t)
		run := newTestRun((&patchRecorder{}).service())
		require.NoError(t, run.orch.Execute(context.Background(), convertResult(t)))

		spans := tracingtest.Spans(rec)
		runSpan := tracingtest.Find(t, spans, "migration.run")
		strategy, _ := tracingtest.Attr(runSpan, "kcp.strategy")
		assert.Equal(t, "s2d", strategy.AsString())
		assert.Equal(t, []string{"step.initialize", "step.convert"}, tracingtest.StepNames(tracingtest.Children(spans, runSpan)))
		assert.Empty(t, tracingtest.FindAll(spans, "migration.rollback"))
		tracingtest.AssertNoValues(t, spans, "migration-route", "source-domain", "destination-domain")
	})
	t.Run("unconfirmed convert", func(t *testing.T) {
		rec := tracingtest.Install(t)
		run := newTestRun(unconfirmedConvertGateway(&patchRecorder{}))
		require.Error(t, run.orch.Execute(context.Background(), convertResult(t)))

		spans := tracingtest.Spans(rec)
		runSpan := tracingtest.Find(t, spans, "migration.run")
		rollback := tracingtest.Find(t, spans, "migration.rollback")
		path, _ := tracingtest.Attr(rollback, "kcp.rollback.path")
		assert.Equal(t, migrun.RollbackPathUnconfirmedConvert, path.AsString())
		assert.Equal(t, runSpan.SpanContext().SpanID(), rollback.Parent().SpanID(), "the rollback runs under the run span")
		tracingtest.AssertNoValues(t, spans, "migration-route", "source-domain", "destination-domain")
	})
}

func TestExecute_Tracing_Destination(t *testing.T) {
	t.Run("full workflow", func(t *testing.T) {
		rec := tracingtest.Install(t)
		run := newDestinationRun((&patchRecorder{}).service(), &groupSteps{})
		require.NoError(t, run.orch.Execute(context.Background(), destinationResult(t)))

		spans := tracingtest.Spans(rec)
		runSpan := tracingtest.Find(t, spans, "migration.run")
		assert.Equal(t, []string{
			"step.initialize", "step.fence", "step.verify_fence", "step.sync_offsets", "step.convert",
		}, tracingtest.StepNames(tracingtest.Children(spans, runSpan)))
		assert.Empty(t, tracingtest.FindAll(spans, "migration.rollback"))
		tracingtest.AssertNoValues(t, spans, "migration-route", "source-domain", "destination-domain")
	})
	t.Run("abort_fence", func(t *testing.T) {
		rec := tracingtest.Install(t)
		run := newDestinationRun((&patchRecorder{}).service(), &groupSteps{syncErr: errors.New("commit refused")})
		require.Error(t, run.orch.Execute(context.Background(), destinationResult(t)))

		spans := tracingtest.Spans(rec)
		runSpan := tracingtest.Find(t, spans, "migration.run")
		rollback := tracingtest.Find(t, spans, "migration.rollback")
		path, _ := tracingtest.Attr(rollback, "kcp.rollback.path")
		assert.Equal(t, migrun.RollbackPathAbortFence, path.AsString())
		assert.Equal(t, runSpan.SpanContext().SpanID(), rollback.Parent().SpanID(), "the rollback runs under the run span")
		abort := tracingtest.Find(t, spans, "step.abort_fence")
		assert.Equal(t, rollback.SpanContext().SpanID(), abort.Parent().SpanID(), "abort_fence runs under the rollback span")
	})
	t.Run("unconfirmed fence", func(t *testing.T) {
		rec := tracingtest.Install(t)
		gw := (&patchRecorder{}).service()
		acceptFailsAt(gw, 1)
		run := newDestinationRun(gw, &groupSteps{})
		require.Error(t, run.orch.Execute(context.Background(), destinationResult(t)))

		rollback := tracingtest.Find(t, tracingtest.Spans(rec), "migration.rollback")
		path, _ := tracingtest.Attr(rollback, "kcp.rollback.path")
		assert.Equal(t, migrun.RollbackPathUnconfirmedFence, path.AsString())
	})
}
