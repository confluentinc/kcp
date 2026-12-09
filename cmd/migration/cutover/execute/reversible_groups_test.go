package execute

import (
	"context"
	"testing"

	"github.com/confluentinc/kcp/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubTopicLister struct{ topics []string }

func (s stubTopicLister) ListTopics(context.Context) ([]string, error) { return s.topics, nil }
func (s stubTopicLister) ClusterID(context.Context) (string, error)    { return "id", nil }

func TestReversibleGroupSide_BuildsEveryLegWithoutDialling(t *testing.T) {
	conn := types.KafkaSourceConn{BootstrapServers: []string{"127.0.0.1:1"}}
	side, closeSide := newReversibleGroupSide(conn, stubTopicLister{topics: []string{"a"}}, "destination")
	t.Cleanup(func() { require.NoError(t, closeSide()) })

	assert.NotNil(t, side.Fetchers)
	assert.NotNil(t, side.Committers)
	assert.NotNil(t, side.HighWaterMarks)
	require.NotNil(t, side.Topics)
	topics, err := side.Topics(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{"a"}, topics)
}

func TestReversibleGroupSide_CloseWithoutASweepIsANoOp(t *testing.T) {
	_, closeSide := newReversibleGroupSide(types.KafkaSourceConn{BootstrapServers: []string{"127.0.0.1:1"}}, stubTopicLister{}, "source")
	require.NoError(t, closeSide())
}
