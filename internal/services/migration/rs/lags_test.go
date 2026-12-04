package rs

import (
	"context"
	"errors"
	"testing"

	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/migration/rs/rstest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lagRun is a run initialized from planFixture, with the target copy's listings answered by lists.
func lagRun(t *testing.T, lists ...rstest.ListResult) (*testRun, *world) {
	t.Helper()
	w := newWorld()
	w.target.Lists = lists
	run := newRun(t, w, w.gateway())
	require.NoError(t, run.a.Initialize(context.Background(), run.config, planFixture()))
	return run, w
}

func TestWaitForLags_WaitsUntilTheSummedLagIsAtOrBelowThreshold(t *testing.T) {
	run, w := lagRun(t,
		rstest.ListResult{Mirrors: rstest.MirrorsWithLag(4, "a", "b")},
		rstest.ListResult{Mirrors: rstest.MirrorsWithLag(3, "a", "b")},
	)
	p := testPolicy()
	p.LagThreshold = 3

	require.NoError(t, run.a.WaitForLags(context.Background(), p))

	calls := w.target.ListCalls()
	require.Len(t, calls, 2, "lag 4 is 2+2 over two partitions: each is within 3, the sum is not")
	assert.Equal(t, []string{"a", "b"}, calls[0].Topics)
}

func TestWaitForLags_UnmeasuredLagIsNotCaughtUp(t *testing.T) {
	for name, lags := range map[string][]clusterlink.MirrorLag{
		"no lag entries":   nil,
		"a negative entry": {{Partition: 0, Lag: -1}, {Partition: 1, Lag: 0}},
	} {
		t.Run(name, func(t *testing.T) {
			run, w := lagRun(t,
				rstest.ListResult{Mirrors: append(rstest.MirrorsWithLag(0, "a"), clusterlink.MirrorTopic{MirrorTopicName: "b", MirrorLags: lags})},
				rstest.ListResult{Mirrors: rstest.MirrorsWithLag(0, "a", "b")},
			)

			require.NoError(t, run.a.WaitForLags(context.Background(), testPolicy()))

			assert.Len(t, w.target.ListCalls(), 2)
		})
	}
}

func TestWaitForLags_MissingRowIsAnError(t *testing.T) {
	run, w := lagRun(t, rstest.ListResult{Mirrors: rstest.MirrorsWithLag(0, "a")})

	err := run.a.WaitForLags(context.Background(), testPolicy())

	require.EqualError(t, err, "b has no mirror row on the target cluster (lkc-tgt)")
	assert.Len(t, w.target.ListCalls(), 1, "a missing row is not retried")
}

func TestWaitForLags_ReadFailures(t *testing.T) {
	boom := errors.New("connection refused")
	fail := rstest.ListResult{Err: boom}

	t.Run("three in a row fail the step", func(t *testing.T) {
		run, w := lagRun(t, fail)

		err := run.a.WaitForLags(context.Background(), testPolicy())

		require.ErrorIs(t, err, boom)
		assert.EqualError(t, err, "reading mirror lag failed 3 times in a row: connection refused")
		assert.Len(t, w.target.ListCalls(), 3)
	})
	t.Run("a success resets the count", func(t *testing.T) {
		behind := rstest.ListResult{Mirrors: rstest.MirrorsWithLag(5, "a", "b")}
		run, w := lagRun(t, fail, fail, behind, fail, fail, rstest.ListResult{Mirrors: rstest.MirrorsWithLag(0, "a", "b")})

		require.NoError(t, run.a.WaitForLags(context.Background(), testPolicy()))

		assert.Len(t, w.target.ListCalls(), 6)
	})
}

func TestWaitForLags_CancelReturnsCtxErr(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	run, w := lagRun(t)
	w.target.List = func(context.Context, clusterlink.Config) ([]clusterlink.MirrorTopic, error) {
		cancel()
		return nil, errors.New("request aborted")
	}

	err := run.a.WaitForLags(ctx, testPolicy())

	require.ErrorIs(t, err, context.Canceled)
}
