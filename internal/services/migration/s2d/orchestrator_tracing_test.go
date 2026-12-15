package s2d

import (
	"context"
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
