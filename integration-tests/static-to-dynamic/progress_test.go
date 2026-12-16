package statictodynamic

import (
	"testing"

	routeconversion "github.com/confluentinc/kcp/integration-tests/route-conversion"
	"github.com/stretchr/testify/require"
)

func TestAckedAndConsumedAfter(t *testing.T) {
	acked := map[string]routeconversion.ProducedRecord{
		"p.1": {TimestampMs: 900},  // before the conversion
		"p.2": {TimestampMs: 1100}, // after, consumed
		"p.3": {TimestampMs: 1200}, // after, never consumed
		"p.4": {TimestampMs: 1000}, // exactly at the boundary: not after
	}
	consumed := map[string]int{"p.1": 1, "p.2": 2, "p.4": 1}
	require.Equal(t, 1, AckedAndConsumedAfter(acked, consumed, 1000))
	require.Zero(t, AckedAndConsumedAfter(acked, map[string]int{"p.1": 1, "p.4": 1}, 1000), "warm-up records alone show no progress")
	require.Zero(t, AckedAndConsumedAfter(nil, consumed, 0))
}

func TestAnyOffsetAdvanced(t *testing.T) {
	before := map[string]map[int32]int64{"t": {0: 10, 1: 20}}
	require.True(t, AnyOffsetAdvanced(before, map[string]map[int32]int64{"t": {0: 10, 1: 21}}))
	require.False(t, AnyOffsetAdvanced(before, map[string]map[int32]int64{"t": {0: 10, 1: 20}}), "equal is not progress")
	require.False(t, AnyOffsetAdvanced(before, map[string]map[int32]int64{"t": {0: 9, 1: 20}}))
	require.False(t, AnyOffsetAdvanced(before, map[string]map[int32]int64{}))
	require.False(t, AnyOffsetAdvanced(map[string]map[int32]int64{}, before), "no pre-conversion value to advance past")
}
