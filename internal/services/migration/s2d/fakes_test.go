package s2d

import (
	"bytes"
	"context"
	"sync"
	"time"

	"github.com/confluentinc/kcp/internal/services/groupoffsets"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/types"
)

func testPolicy() Policy {
	return Policy{DetectUnroutedCommitsDuration: 10 * time.Second, Workers: 2}
}

// convertInput is the reconcile input of a destination-mode staticToDynamicConversion manifest for cr.yaml's
// route.
func convertInput() reconcile.ReconcileInput {
	return reconcile.ReconcileInput{
		Route:           "migration-route",
		TargetDomain:    "destination-domain",
		Type:            reconcile.TypeStaticToDynamic,
		Coordination:    reconcile.CoordinationDestination,
		TargetClusterID: "dst-1",
	}
}

// fencedRoute is cr.yaml's route as GatherConvertFacts reads it after the fence: still static on the source
// domain, carrying kcp's static fence (reconcile.BuildFenceFragment).
func fencedRoute() *reconcile.GatewayConfig {
	raw := map[string]any{
		"name": "migration-route",
		"mode": "static",
		"streamingDomain": map[string]any{
			"name":              "source-domain",
			"bootstrapServerId": "SOURCE",
		},
		"fence": map[string]any{"scope": "ALL", "errorCode": "BROKER_NOT_AVAILABLE"},
	}
	return &reconcile.GatewayConfig{Route: &reconcile.RouteConfig{
		Name: "migration-route",
		Mode: reconcile.RouteModeStatic,
		Raw:  raw,
	}}
}

// cleanFacts is a post-fence world with nothing wrong: one mirror topic, orders, mirrored under its own name
// (still ACTIVE: an s2d conversion promotes nothing), on both clusters; every probe allowed; no destination
// group.
func cleanFacts() *migplan.ConvertFacts {
	return &migplan.ConvertFacts{
		Gateway:      fencedRoute(),
		SourceTopics: []string{"orders"},
		TargetTopics: []string{"orders"},
		Link: &migplan.LinkStatus{
			LinkMirrors: []reconcile.LinkMirror{{SourceTopic: "orders", MirrorTopic: "orders", State: reconcile.MirrorActive, Status: "ACTIVE"}},
		},
		SourceCanDescribeGroups: true,
		TargetCanDescribeGroups: true,
		SourceCanDescribeTopics: true,
		TargetCanDescribeTopics: true,
		TargetCanCommitOffsets:  true,
		Partitions:              reconcile.PartitionCounts{Source: map[string]int{"orders": 3}, Target: map[string]int{"orders": 3}},
	}
}

// fakeSource is the source cluster's consumer groups. The i-th listing returns listings[i] (the last one once
// they run out). A fetch made after the n-th listing returns rounds[n-1] (the last round once they run out):
// verify_fence lists before each snapshot, so rounds[0] is snapshot 1 and rounds[1] snapshot 2.
type fakeSource struct {
	mu       sync.Mutex
	listings [][]string
	rounds   []groupoffsets.Snapshot
	listErr  error
	fetchErr error
	lists    int
	fetches  int
}

func (s *fakeSource) listGroups(context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listErr != nil {
		return nil, s.listErr
	}
	i := s.lists
	if i >= len(s.listings) {
		i = len(s.listings) - 1
	}
	s.lists++
	return append([]string(nil), s.listings[i]...), nil
}

func (s *fakeSource) fetchers() groupoffsets.FetcherFactory {
	return func() (groupoffsets.GroupOffsetFetcher, func(), error) { return s, nil, nil }
}

func (s *fakeSource) CommittedOffsets(_ context.Context, group string) (groupoffsets.Offsets, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fetchErr != nil {
		return nil, s.fetchErr
	}
	s.fetches++
	r := s.lists
	if r > len(s.rounds) {
		r = len(s.rounds)
	}
	if r < 1 {
		r = 1
	}
	return copyOffsets(s.rounds[r-1][group]), nil
}

func copyOffsets(o groupoffsets.Offsets) groupoffsets.Offsets {
	if o == nil {
		return nil
	}
	out := groupoffsets.Offsets{}
	for t, parts := range o {
		out[t] = map[int32]groupoffsets.CommittedOffset{}
		for p, c := range parts {
			out[t][p] = c
		}
	}
	return out
}

// fakeDestination is the destination cluster: its group listing, its topic listing, the high-water-mark
// sweep and the committers. It records every commit.
type fakeDestination struct {
	mu         sync.Mutex
	groups     []types.ConsumerGroupListing
	groupLists int
	topics     []string
	topicLists int
	hwm        map[string]map[int32]int64
	sweeps     int
	commitErr  map[string]error
	commits    map[string]groupoffsets.Offsets
}

func (d *fakeDestination) listGroups(context.Context) ([]types.ConsumerGroupListing, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.groupLists++
	return d.groups, nil
}

func (d *fakeDestination) listTopics(context.Context) ([]string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.topicLists++
	return d.topics, nil
}

// GetMany is the high-water-mark sweep (offset.Provider).
func (d *fakeDestination) GetMany(_ context.Context, topics []string) (map[string]map[int32]int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sweeps++
	out := map[string]map[int32]int64{}
	for _, t := range topics {
		if parts, ok := d.hwm[t]; ok {
			out[t] = parts
		}
	}
	return out, nil
}

func (d *fakeDestination) committers() groupoffsets.CommitterFactory {
	return func() (groupoffsets.GroupCommitter, func(), error) { return d, nil, nil }
}

func (d *fakeDestination) CommitGroupOffsets(_ context.Context, group string, offsets groupoffsets.Offsets) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.commitErr[group]; err != nil {
		return err
	}
	if d.commits == nil {
		d.commits = map[string]groupoffsets.Offsets{}
	}
	d.commits[group] = offsets
	return nil
}

// world is everything a destination-mode conversion reads and writes besides the gateway. A test edits its
// fields before the run; deps() reads them at call time.
type world struct {
	src       *fakeSource
	dst       *fakeDestination
	facts     *migplan.ConvertFacts
	gatherErr error
	gathers   int
	waits     []time.Duration
	rendered  bytes.Buffer
}

// cleanWorld is a conversion with nothing wrong: one in-scope group, orders-app, committed on orders
// partitions 0 and 1 (the same in both snapshots), and a destination whose mirror of orders has room for both.
func cleanWorld() *world {
	return &world{
		src: &fakeSource{
			listings: [][]string{{"orders-app"}},
			rounds: []groupoffsets.Snapshot{{
				"orders-app": {"orders": {0: {Offset: 5}, 1: {Offset: 7, Metadata: "stream-time=1"}}},
			}},
		},
		dst: &fakeDestination{
			topics: []string{"orders"},
			hwm:    map[string]map[int32]int64{"orders": {0: 10, 1: 10, 2: 10}},
		},
		facts: cleanFacts(),
	}
}

func (w *world) deps() Dependencies {
	return Dependencies{
		Input: convertInput(),
		Gather: func(context.Context) (*migplan.ConvertFacts, error) {
			w.gathers++
			return w.facts, w.gatherErr
		},
		SourceGroups:      w.src.listGroups,
		DestinationGroups: w.dst.listGroups,
		Fetchers:          w.src.fetchers(),
		Wait: func(_ context.Context, d time.Duration) error {
			w.waits = append(w.waits, d)
			return nil
		},
		DestinationTopics: w.dst.listTopics,
		HighWaterMarks:    w.dst,
		Committers:        w.dst.committers(),
		Out:               &w.rendered,
	}
}
