package rs

import (
	"context"
	"errors"
	"testing"

	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/gateway/gatewaytest"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func initialized(t *testing.T, w *world, res *migplan.Result) *RSActions {
	t.Helper()
	a := newActions(w, &gatewaytest.Fake{})
	require.NoError(t, a.Initialize(context.Background(), testConfig(), res))
	return a
}

func TestWaitForLags_SkipsWithNothingToReverse(t *testing.T) {
	w := newWorld()
	res := planFixture()
	res.Reversal.Reverse = nil
	res.Reversal.SwitchOnly = []string{"a", "b"}
	a := initialized(t, w, res)
	r, out := capturingReporter(t)
	a.reporter = r

	require.NoError(t, a.WaitForLags(context.Background(), testPolicy()))

	assert.Zero(t, w.source.listCount())
	assert.Zero(t, w.target.listCount())
	assert.Equal(t, "   ↳ No topics to reverse; skipping the lag wait\n", out.String())
}

func TestWaitForLags_WaitsUntilAtOrBelowThreshold(t *testing.T) {
	w := newWorld()
	w.target.lists = []listResult{
		{mirrors: mirrorsWithLag(10, "a", "b")},
		{mirrors: mirrorsWithLag(3, "a", "b")},
		{mirrors: mirrorsWithLag(0, "a", "b")},
	}
	p := testPolicy()
	p.LagThreshold = 3
	a := initialized(t, w, planFixture())
	r, out := capturingReporter(t)
	a.reporter = r

	require.NoError(t, a.WaitForLags(context.Background(), p))

	assert.Equal(t, 2, w.target.listCount())
	assert.Equal(t, "   ↳ 0 of 2 topics at or below lag 3\n   ↳ 2 of 2 topics at or below lag 3\n", out.String())
}

func TestWaitForLags_EmptyOrNegativeLagIsNotCaughtUp(t *testing.T) {
	tests := []struct {
		name string
		lags []clusterlink.MirrorLag
	}{
		{name: "no lag entries", lags: nil},
		{name: "a negative entry", lags: []clusterlink.MirrorLag{{Partition: 0, Lag: -1}, {Partition: 1, Lag: 0}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld()
			w.target.lists = []listResult{
				{mirrors: append(mirrorsWithLag(0, "a"), clusterlink.MirrorTopic{MirrorTopicName: "b", MirrorLags: tt.lags})},
				{mirrors: mirrorsWithLag(0, "a", "b")},
			}

			require.NoError(t, initialized(t, w, planFixture()).WaitForLags(context.Background(), testPolicy()))

			assert.Equal(t, 2, w.target.listCount(), "b is not caught up until it reports a real lag")
		})
	}
}

func TestWaitForLags_SumsPartitionLagsPerTopic(t *testing.T) {
	w := newWorld()
	w.target.lists = []listResult{{mirrors: []clusterlink.MirrorTopic{
		{MirrorTopicName: "a", MirrorLags: []clusterlink.MirrorLag{{Partition: 0, Lag: 2}, {Partition: 1, Lag: 2}}},
		{MirrorTopicName: "b", MirrorLags: []clusterlink.MirrorLag{{Partition: 0, Lag: 0}}},
	}}, {mirrors: mirrorsWithLag(0, "a", "b")}}
	p := testPolicy()
	p.LagThreshold = 3

	require.NoError(t, initialized(t, w, planFixture()).WaitForLags(context.Background(), p))

	assert.Equal(t, 2, w.target.listCount(), "a's lag is 4 across its partitions, above 3")
}

func TestWaitForLags_MissingRowIsAnError(t *testing.T) {
	w := newWorld()
	w.target.lists = []listResult{{mirrors: mirrorsWithLag(0, "a")}}

	err := initialized(t, w, planFixture()).WaitForLags(context.Background(), testPolicy())

	require.EqualError(t, err, "b has no mirror row on the target cluster (lkc-tgt)")
	assert.Equal(t, 1, w.target.listCount(), "a missing row is not retried")
}

func TestWaitForLags_ThreeConsecutiveReadFailures(t *testing.T) {
	boom := errors.New("connection refused")

	t.Run("three in a row fail the step", func(t *testing.T) {
		w := newWorld()
		w.target.lists = []listResult{{err: boom}}

		err := initialized(t, w, planFixture()).WaitForLags(context.Background(), testPolicy())

		require.ErrorIs(t, err, boom)
		assert.EqualError(t, err, "reading mirror lag failed 3 times in a row: connection refused")
		assert.Equal(t, 3, w.target.listCount())
	})

	t.Run("a success resets the count", func(t *testing.T) {
		w := newWorld()
		behind := mirrorsWithLag(5, "a", "b")
		w.target.lists = []listResult{
			{err: boom}, {err: boom}, {mirrors: behind}, {err: boom}, {err: boom}, {mirrors: mirrorsWithLag(0, "a", "b")},
		}

		require.NoError(t, initialized(t, w, planFixture()).WaitForLags(context.Background(), testPolicy()))

		assert.Equal(t, 6, w.target.listCount())
	})
}

func TestWaitForLags_ReadsTheReverseOnCopy(t *testing.T) {
	w := newWorld()
	w.source.lists = []listResult{{mirrors: mirrorsWithLag(0, "a", "b")}}
	res := planFixture()
	res.Reversal.ReverseOn = reconcile.SideSource

	require.NoError(t, initialized(t, w, res).WaitForLags(context.Background(), testPolicy()))

	assert.Zero(t, w.target.listCount())
	require.Equal(t, 1, w.source.listCount())
	cfg := w.source.listCalls[0]
	assert.Equal(t, []string{"a", "b"}, cfg.Topics)
	assert.Equal(t, "http://source", cfg.RestEndpoint)
}

func TestWaitForLags_CancelDuringReadReturnsCtxErr(t *testing.T) {
	boom := errors.New("connection refused")
	for _, tt := range []struct {
		name          string
		earlierErrors int
	}{
		{name: "first read", earlierErrors: 0},
		{name: "a read that would be the last allowed failure", earlierErrors: maxLagReadFailures - 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			reads := 0
			w.target.list = func(context.Context, clusterlink.Config) ([]clusterlink.MirrorTopic, error) {
				reads++
				if reads <= tt.earlierErrors {
					return nil, boom
				}
				cancel()
				return nil, errors.New("request aborted")
			}

			err := initialized(t, w, planFixture()).WaitForLags(ctx, testPolicy())

			require.ErrorIs(t, err, context.Canceled)
			assert.NotErrorIs(t, err, boom, "a read cut short by the cancel is not counted as a failure")
			assert.Equal(t, tt.earlierErrors+1, w.target.listCount())
		})
	}
}
