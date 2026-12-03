package rs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFence_SkippedWhenFencedAtStart(t *testing.T) {
	ctx := context.Background()
	w := newWorld()
	a := newActions(w, w.recordingGateway(7))
	r, out := capturingReporter(t)
	res := planFixture()
	res.FencedAtStart = true
	config := testConfig()
	require.NoError(t, a.Initialize(ctx, config, res))
	a.reporter = r

	require.NoError(t, a.Fence(ctx, config))

	assert.Empty(t, w.callLog(), "no gateway read or patch")
	assert.Equal(t, "   ↳ Route already carries kcp's fence from an earlier run\n", out.String())
}

func TestFence_AppliesTheFence(t *testing.T) {
	ctx := context.Background()
	w := newWorld()
	a := newActions(w, w.recordingGateway(7))
	config := testConfig()
	require.NoError(t, a.Initialize(ctx, config, planFixture()))

	require.NoError(t, a.Fence(ctx, config))

	assert.Equal(t, []string{"patch:fence"}, w.callLog())
}

func TestFence_UnconfirmedIsMarked(t *testing.T) {
	ctx := context.Background()
	w := newWorld()
	gw := w.recordingGateway(7)
	gw.WaitForGatewayAcceptedFn = func(context.Context, string, string, time.Duration, time.Duration) error {
		return errors.New("gateway spec not accepted")
	}
	a := newActions(w, gw)
	config := testConfig()
	require.NoError(t, a.Initialize(ctx, config, planFixture()))

	err := a.Fence(ctx, config)

	require.ErrorIs(t, err, migrun.ErrFenceUnconfirmed)
	assert.NotErrorIs(t, err, gateway.ErrGatewayChanged)
	assert.Contains(t, err.Error(), "gateway spec not accepted")
	assert.Equal(t, []string{"patch:fence"}, w.callLog())
}
