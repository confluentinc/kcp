package rs

import (
	"context"
	"testing"

	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migration/killpoint"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/confluentinc/kcp/internal/tracing/tracingtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTracing_StepSpansUnderTheRunSpan(t *testing.T) {
	rec := tracingtest.Install(t)
	w := newWorld()
	run := newRun(t, w, w.gateway())
	p := testPolicy()
	p.ReverseBatchSize = 5

	require.NoError(t, run.orch.Execute(context.Background(), planFixture(), p))

	spans := tracingtest.Spans(rec)
	runSpan := tracingtest.Find(t, spans, "migration.run")
	for key, want := range map[string]any{
		"kcp.strategy":           "reversible_static",
		"kcp.topics.reverse":     int64(2),
		"kcp.reverse_batch_size": int64(5),
		"kcp.backout":            false,
	} {
		v, ok := tracingtest.Attr(runSpan, key)
		require.True(t, ok, key)
		assert.Equal(t, want, v.AsInterface(), key)
	}
	assert.Equal(t, []string{
		"step.initialize", "step.wait_for_lags", "step.fence", "step.pause_offset_sync", "step.verify_fence",
		"step.copy_offsets", "step.reverse", "step.await_settled", "step.switch", "step.restore_offset_sync",
		"step.await_mirrors",
	}, tracingtest.StepNames(tracingtest.Children(spans, runSpan)))
	verify := tracingtest.Find(t, spans, "step.verify_fence")
	assert.Equal(t, []string{"rs.gather_plan", "rs.validate_reverse"}, tracingtest.Names(tracingtest.Children(spans, verify)))
	tracingtest.AssertNoValues(t, spans, "a", "b", "migration-route")
}

func TestTracing_LagWaitSkippedWhenNothingIsReversed(t *testing.T) {
	rec := tracingtest.Install(t)
	w := newWorld()
	res := allSwitchOnly(w)
	run := newRun(t, w, w.gateway())

	require.NoError(t, run.execute(context.Background(), res))

	lags := tracingtest.Find(t, tracingtest.Spans(rec), "step.wait_for_lags")
	skipped, ok := tracingtest.Attr(lags, "kcp.step.skipped")
	require.True(t, ok)
	assert.True(t, skipped.AsBool())
	reason, _ := tracingtest.Attr(lags, "kcp.step.skip_reason")
	assert.Equal(t, "nothing_to_reverse", reason.AsString())
}

func TestTracing_RollbackSpans(t *testing.T) {
	tests := []struct {
		name      string
		failAt    string
		res       func(*world) *migplan.Result
		unconfirm bool
		wantPath  string
	}{
		{name: "this run's fence", failAt: EventVerifyFence, wantPath: migrun.RollbackPathAbortFence},
		{name: "an earlier run's fence", failAt: EventFence, res: fencedAtStart, wantPath: migrun.RollbackPathEarlierRunFence},
		{name: "an unconfirmed fence", unconfirm: true, wantPath: migrun.RollbackPathUnconfirmedFence},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := tracingtest.Install(t)
			if tt.failAt != "" {
				t.Setenv(killpoint.FailEnvVar, tt.failAt)
			}
			w := newWorld()
			res := planFixture()
			if tt.res != nil {
				res = tt.res(w)
			}
			gw := w.gateway()
			if tt.unconfirm {
				failingAccept(gw, 1)
			}
			run := newRun(t, w, gw)

			require.Error(t, run.execute(context.Background(), res))

			spans := tracingtest.Spans(rec)
			rollback := tracingtest.Find(t, spans, "migration.rollback")
			path, _ := tracingtest.Attr(rollback, "kcp.rollback.path")
			assert.Equal(t, tt.wantPath, path.AsString())
			aborts := tracingtest.FindAll(spans, "step.abort_fence")
			if tt.wantPath == migrun.RollbackPathAbortFence {
				require.Len(t, aborts, 1)
				assert.Equal(t, rollback.SpanContext().SpanID(), aborts[0].Parent().SpanID())
			} else {
				assert.Empty(t, aborts)
			}
		})
	}
}
