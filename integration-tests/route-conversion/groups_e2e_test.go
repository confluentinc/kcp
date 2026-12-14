//go:build e2e

package routeconversion

import (
	"strings"
	"testing"
	"time"

	"github.com/IBM/sarama"
	"github.com/confluentinc/kcp/integration-tests/e2ekit"
	"github.com/confluentinc/kcp/internal/client"
	"github.com/stretchr/testify/require"
)

// cluster picks the source (PLAINTEXT) or the destination (SASL_SSL PLAIN).
type cluster int

const (
	sourceCluster cluster = iota
	destCluster
)

func (c cluster) String() string {
	if c == sourceCluster {
		return "source"
	}
	return "destination"
}

// kafka is c as the shared harness addresses it.
func (e *env) kafka(c cluster) e2ekit.Cluster {
	if c == sourceCluster {
		return e2ekit.Cluster{Name: c.String(), Bootstrap: e.sourceBootstrap, ClientID: "kcp-route-conversion-e2e"}
	}
	return e2ekit.Cluster{Name: c.String(), Bootstrap: e.destBootstrap, SASLUser: e.saslUser, SASLPassword: e.saslPassword, ClientID: "kcp-route-conversion-e2e"}
}

func (e *env) groupClient(t *testing.T, c cluster) *client.ConsumerGroupClient {
	t.Helper()
	return e.kafka(c).GroupClient(t)
}

// admin is for what kcp's client doesn't do: delete groups, read an offset's
// leader epoch, create a topic.
func (e *env) admin(t *testing.T, c cluster) sarama.ClusterAdmin {
	t.Helper()
	return e.kafka(c).Admin(t)
}

// offsets is one group's committed offsets: topic -> partition -> offset.
type offsets map[string]map[int32]client.CommittedOffset

// seed is a consumer group whose offsets the harness commits on the source
// directly, with no live members.
type seed struct {
	group   string
	offsets offsets
}

// seedGroups commits each seed's offsets (with their metadata) on the source.
func (e *env) seedGroups(t *testing.T, seeds ...seed) []seed {
	t.Helper()
	gc := e.groupClient(t, sourceCluster)
	for _, s := range seeds {
		require.NoErrorf(t, gc.CommitGroupOffsets(t.Context(), s.group, s.offsets), "seed group %s on the source", s.group)
	}
	return seeds
}

// defaultSeeds are two groups on link topics: one on rc-topic-001's three
// partitions with distinct metadata strings, one on rc-topic-003. The offsets
// sit below the records setup.sh wrote to every partition.
func (e *env) defaultSeeds(prefix string) []seed {
	return []seed{
		{group: prefix + "-a", offsets: offsets{e.topic(1): {
			0: {Offset: 3, Metadata: prefix + "-meta-p0"},
			1: {Offset: 4, Metadata: prefix + "-meta-p1"},
			2: {Offset: 5, Metadata: prefix + "-meta-p2"},
		}}},
		{group: prefix + "-b", offsets: offsets{e.topic(3): {0: {Offset: 7}}}},
	}
}

// sourceOffsets reads one group's committed offsets on the source.
func (e *env) sourceOffsets(t *testing.T, group string) offsets {
	t.Helper()
	gc := e.groupClient(t, sourceCluster)
	var got offsets
	err := e2ekit.RetryWhileCoordinatorLoads(func() error {
		var err error
		got, err = gc.CommittedOffsets(t.Context(), group)
		return err
	})
	require.NoErrorf(t, err, "read %s's offsets on the source", group)
	return got
}

// destOffset is one destination commit as an OffsetFetch v7 returns it.
type destOffset struct {
	Offset      int64
	Metadata    string
	LeaderEpoch int32
}

// destOffsets reads one group's committed offsets on the destination with
// their metadata and leader epoch (kcp's client drops the epoch).
func (e *env) destOffsets(t *testing.T, group string) map[string]map[int32]destOffset {
	t.Helper()
	admin := e.admin(t, destCluster)
	var resp *sarama.OffsetFetchResponse
	err := e2ekit.RetryWhileCoordinatorLoads(func() error {
		var err error
		if resp, err = admin.ListConsumerGroupOffsets(group, nil); err != nil {
			return err
		}
		for _, parts := range resp.Blocks {
			for _, b := range parts {
				if e2ekit.CoordinatorLoading(b.Err) {
					return b.Err
				}
			}
		}
		return nil
	})
	require.NoErrorf(t, err, "read %s's offsets on the destination", group)
	out := map[string]map[int32]destOffset{}
	for topic, parts := range resp.Blocks {
		for p, b := range parts {
			require.Equalf(t, sarama.ErrNoError, b.Err, "%s %s[%d] on the destination", group, topic, p)
			if b.Offset < 0 {
				continue
			}
			if out[topic] == nil {
				out[topic] = map[int32]destOffset{}
			}
			out[topic][p] = destOffset{Offset: b.Offset, Metadata: b.Metadata, LeaderEpoch: b.LeaderEpoch}
		}
	}
	return out
}

// requireSynced asserts every seed's destination offsets equal its source
// offsets, metadata included, each written with leader epoch -1.
func (e *env) requireSynced(t *testing.T, seeds []seed) {
	t.Helper()
	for _, s := range seeds {
		src := e.sourceOffsets(t, s.group)
		dst := e.destOffsets(t, s.group)
		require.NotEmptyf(t, src, "%s must still have offsets on the source", s.group)
		require.Lenf(t, dst, len(src), "%s: the destination must hold exactly the source's topics", s.group)
		for topic, parts := range src {
			require.Lenf(t, dst[topic], len(parts), "%s %s: the destination must hold every source partition", s.group, topic)
			for p, c := range parts {
				d := dst[topic][p]
				require.Equalf(t, c.Offset, d.Offset, "%s %s[%d] offset", s.group, topic, p)
				require.Equalf(t, c.Metadata, d.Metadata, "%s %s[%d] metadata", s.group, topic, p)
				require.Equalf(t, int32(-1), d.LeaderEpoch, "%s %s[%d] leader epoch", s.group, topic, p)
			}
		}
	}
}

// requireNoDestOffsets asserts none of the seeds has offsets on the destination.
func (e *env) requireNoDestOffsets(t *testing.T, seeds []seed, why string) {
	t.Helper()
	for _, s := range seeds {
		require.Emptyf(t, e.destOffsets(t, s.group), "%s: %s must have no offsets on the destination", why, s.group)
	}
}

// deleteAllGroups deletes every consumer group on c and asserts none is left.
func (e *env) deleteAllGroups(t *testing.T, c cluster) {
	t.Helper()
	e.kafka(c).DeleteAllGroups(t)
	e.kafka(c).RequireNoGroups(t)
}

// waitGroupState waits until group on c has the given state (case-insensitive)
// and at least members members.
func (e *env) waitGroupState(t *testing.T, c cluster, group, state string, members int, timeout time.Duration) {
	t.Helper()
	e.kafka(c).WaitGroupState(t, group, state, members, timeout)
}

// waitListedGroup waits until c's group listing (ListGroups, what kcp's
// split-brain check reads) shows group with the given type and state
// (case-insensitive). Unlike waitGroupState it works for a KIP-848 group, which
// the classic DescribeGroups API does not describe.
func (e *env) waitListedGroup(t *testing.T, c cluster, group, groupType, state string, timeout time.Duration) {
	t.Helper()
	gc := e.groupClient(t, c)
	var last string
	deadline := time.Now().Add(timeout)
	for {
		listing, err := gc.ListGroupsWithType()
		if err != nil {
			last = err.Error()
			t.Logf("poll (group %s): transient listing error, retrying: %v", group, err)
		}
		for _, l := range listing {
			if l.GroupID != group {
				continue
			}
			if strings.EqualFold(l.Type, groupType) && strings.EqualFold(l.State, state) {
				return
			}
			last = "listed as type " + l.Type + ", state " + l.State
		}
		if time.Now().After(deadline) {
			t.Fatalf("group %s on the %s must be listed as type %s, state %s within %s; last seen: %s", group, c, groupType, state, timeout, last)
		}
		time.Sleep(time.Second)
	}
}
