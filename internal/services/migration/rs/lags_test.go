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

	require.NoError(t, initialized(t, w, res).WaitForLags(context.Background(), testPolicy()))

	assert.Zero(t, w.source.listCount())
	assert.Zero(t, w.target.listCount())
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

	require.NoError(t, initialized(t, w, planFixture()).WaitForLags(context.Background(), p))

	assert.Equal(t, 2, w.target.listCount())
}

func TestWaitForLags_SumsPartitionLagsPerTopic(t *testing.T) {
	w := newWorld()
	w.target.lists = []listResult{{mirrors: []clusterlink.MirrorTopic{
		{MirrorTopicName: "a", MirrorLags: []clusterlink.MirrorLag{{Partition: 0, Lag: 2}, {Partition: 1, Lag: 2}}},
		{MirrorTopicName: "b"},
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

func TestWaitForLags_CancelReturnsCtxErr(t *testing.T) {
	w := newWorld()
	w.target.lists = []listResult{{mirrors: mirrorsWithLag(9, "a", "b")}}
	a := initialized(t, w, planFixture())
	ctx, cancel := context.WithCancel(context.Background())
	p := testPolicy()
	p.PollInterval = 0
	cancel()

	require.ErrorIs(t, a.WaitForLags(ctx, p), context.Canceled)
}
