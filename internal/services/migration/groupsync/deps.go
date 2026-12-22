// Package groupsync is the consumer-group offset verify and sync shared by the route conversions: a
// snapshot of the source groups' committed offsets, the link-scope and split-brain checks over them, and the
// write of the in-scope groups' offsets to the destination. It owns no gateway or sequencing knowledge.
package groupsync

import (
	"context"
	"time"

	"github.com/confluentinc/kcp/internal/services/groupoffsets"
	"github.com/confluentinc/kcp/internal/services/offset"
	"github.com/confluentinc/kcp/internal/types"
)

// Reporter is the narrative sink for a verify or sync.
type Reporter interface {
	Success(format string, a ...any)
	Detail(format string, a ...any)
	Warn(format string, a ...any)
}

// GroupStateLister lists the destination's consumer groups with their states, strictly (every broker).
type GroupStateLister func(ctx context.Context) ([]types.ConsumerGroupListing, error)

// Dependencies is everything verify and sync read or write.
type Dependencies struct {
	// SourceGroups lists every source group, strictly, for both snapshots.
	SourceGroups groupoffsets.GroupLister
	// DestinationGroups lists the destination's groups for the second split-brain check.
	DestinationGroups GroupStateLister
	// Fetchers builds one source offset fetcher per worker.
	Fetchers groupoffsets.FetcherFactory
	// Wait waits out the detection window.
	Wait groupoffsets.WaitFunc
	// DestinationTopics lists the destination's non-internal topics afresh, before the high-water-mark sweep.
	DestinationTopics groupoffsets.TopicLister
	// HighWaterMarks sweeps the destination's high-water marks. Its client must never auto-create a topic.
	HighWaterMarks offset.Provider
	// Committers builds one destination committer per worker.
	Committers groupoffsets.CommitterFactory
}

// Policy is the execute-time policies of a verify and sync; Workers is already resolved to its default.
type Policy struct {
	// DetectUnroutedCommitsDuration is the gap between the two snapshots; 0 skips the check.
	DetectUnroutedCommitsDuration time.Duration
	// Workers is the number of offset-fetch and offset-commit workers, each with its own client.
	Workers int
}
