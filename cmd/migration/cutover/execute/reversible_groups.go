package execute

import (
	"context"
	"fmt"
	"sync"

	"github.com/IBM/sarama"
	"github.com/confluentinc/kcp/internal/client"
	"github.com/confluentinc/kcp/internal/services/groupoffsets"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migration/rs"
	"github.com/confluentinc/kcp/internal/services/offset"
	"github.com/confluentinc/kcp/internal/types"
)

// newReversibleGroupSide builds one cluster's consumer-group legs for a reversible run whose offsets kcp copies:
// one consumer-group client per pool worker over conn, topics' listing, and a high-water-mark sweep over a client
// that never auto-creates a topic. Nothing is dialled until a step uses it, so a run that copies nothing (a
// back-out, no groups) opens no extra connection. The returned func closes the sweep client if one was opened.
func newReversibleGroupSide(conn types.KafkaSourceConn, topics migplan.TopicLister, cluster string) (rs.GroupSide, func() error) {
	sweep := &lazySweep{conn: conn, cluster: cluster}
	groupClient := func() (*client.ConsumerGroupClient, func(), error) {
		c, err := newConsumerGroupClientForConn(conn)
		if err != nil {
			return nil, nil, fmt.Errorf("connecting to the %s cluster: %w", cluster, err)
		}
		return c, func() { _ = c.Close() }, nil
	}
	return rs.GroupSide{
		Fetchers: func() (groupoffsets.GroupOffsetFetcher, func(), error) {
			c, release, err := groupClient()
			if err != nil {
				return nil, nil, err
			}
			return c, release, nil
		},
		Committers: func() (groupoffsets.GroupCommitter, func(), error) {
			c, release, err := groupClient()
			if err != nil {
				return nil, nil, err
			}
			return c, release, nil
		},
		Topics:         topics.ListTopics,
		HighWaterMarks: sweep,
	}, sweep.close
}

// lazySweep is an offset.Provider whose client is dialled on the first sweep.
type lazySweep struct {
	conn    types.KafkaSourceConn
	cluster string

	mu     sync.Mutex
	client sarama.Client
	svc    offset.Provider
}

func (s *lazySweep) GetMany(ctx context.Context, topics []string) (map[string]map[int32]int64, error) {
	s.mu.Lock()
	if s.svc == nil {
		c, err := newKafkaClientForConn(s.conn, client.WithTopicAutoCreationDisabled())
		if err != nil {
			s.mu.Unlock()
			return nil, fmt.Errorf("connecting to the %s cluster for the high-water-mark sweep: %w", s.cluster, err)
		}
		s.client, s.svc = c, offset.NewOffsetService(c).WithCluster(s.cluster)
	}
	svc := s.svc
	s.mu.Unlock()
	return svc.GetMany(ctx, topics)
}

func (s *lazySweep) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client == nil {
		return nil
	}
	return s.client.Close()
}
