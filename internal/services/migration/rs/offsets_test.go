package rs

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/IBM/sarama"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/groupoffsets"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func copyPolicy() Policy {
	return Policy{PollInterval: time.Millisecond, OffsetCatchUpTimeout: time.Second, Workers: 2}
}

// kcpCopying is a world where kcp copies offsets, g1 and g2 committed on the source (the bound side) on a and b,
// and g1 also on x, which the run does not move.
func kcpCopying() *world {
	w := newWorld()
	w.offsetSync = &reconcile.OffsetSyncBaseline{Source: true, Target: true}
	w.sourceGroups.committed = groupoffsets.Snapshot{
		"g1": committed("a", 0, 10, "b", 0, 20, "x", 0, 5),
		"g2": committed("a", 0, 11, "b", 0, 21),
	}
	w.targetGroups.hwm = []map[string]map[int32]int64{marks("a", 0, 11, "b", 0, 21)}
	return w
}

func copyRun(t *testing.T, w *world) *testRun {
	t.Helper()
	r := newRun(t, w, w.gateway())
	r.at(t, planFixture())
	r.a.copyGroups = []string{"g1", "g2"}
	return r
}

func TestCopyOffsets_CopiesInScopeGroupsToTheSideEntered(t *testing.T) {
	w := kcpCopying()
	r := copyRun(t, w)
	require.NoError(t, r.a.CopyOffsets(context.Background(), r.config, copyPolicy()))
	assert.ElementsMatch(t, []string{"fetch:source:g1", "fetch:source:g2"}, w.log.Filter("fetch:"))
	assert.Equal(t, []string{"hwm:target"}, w.log.Filter("hwm:"))
	assert.ElementsMatch(t, []string{"commit:target:g1:a:0=10,b:0=20", "commit:target:g2:a:0=11,b:0=21"}, w.log.Filter("commit:"))
	assert.Empty(t, w.log.Filter("commit:source"), "nothing is written to the side the route is bound to")
	assert.Contains(t, r.out.String(), "Copied 4 committed offset(s) for 2 consumer group(s) to the target cluster (lkc-tgt)")
}

func TestCopyOffsets_WaitsForTheMirrorToCatchUp(t *testing.T) {
	w := kcpCopying()
	behind := marks("a", 0, 9, "b", 0, 21)
	w.targetGroups.hwm = []map[string]map[int32]int64{behind, behind, marks("a", 0, 11, "b", 0, 21)}
	r := copyRun(t, w)
	require.NoError(t, r.a.CopyOffsets(context.Background(), r.config, copyPolicy()))
	assert.Len(t, w.log.Filter("hwm:"), 3)
	assert.Len(t, w.log.Filter("commit:"), 2)
}

func TestCopyOffsets_FailsWhenTheMirrorNeverCatchesUp(t *testing.T) {
	w := kcpCopying()
	w.targetGroups.hwm = []map[string]map[int32]int64{marks("a", 0, 9, "b", 0, 21)}
	r := copyRun(t, w)
	p := copyPolicy()
	p.OffsetCatchUpTimeout = 5 * time.Millisecond
	err := r.a.CopyOffsets(context.Background(), r.config, p)
	require.ErrorIs(t, err, ErrOffsetsBehind)
	assert.Contains(t, err.Error(), "topic a partition 0")
	assert.Empty(t, w.log.Filter("commit:"))
}

func TestCopyOffsets_MissingPartitionFailsAtOnce(t *testing.T) {
	w := kcpCopying()
	w.targetGroups.hwm = []map[string]map[int32]int64{marks("a", 0, 11)}
	r := copyRun(t, w)
	err := r.a.CopyOffsets(context.Background(), r.config, copyPolicy())
	require.ErrorIs(t, err, groupoffsets.ErrOutOfRange)
	assert.Len(t, w.log.Filter("hwm:"), 1)
	assert.Empty(t, w.log.Filter("commit:"))
}

func TestCopyOffsets_MissingTopicFailsAtOnce(t *testing.T) {
	w := kcpCopying()
	w.targetGroups.topics = []string{"a"}
	r := copyRun(t, w)
	err := r.a.CopyOffsets(context.Background(), r.config, copyPolicy())
	require.ErrorIs(t, err, groupoffsets.ErrMissingTopics)
	assert.Empty(t, w.log.Filter("hwm:", "commit:"))
}

func TestCopyOffsets_LiveMembersNamesTheGroup(t *testing.T) {
	w := kcpCopying()
	w.targetGroups.commitErr = map[string]error{"g2": sarama.ErrUnknownMemberId}
	r := copyRun(t, w)
	err := r.a.CopyOffsets(context.Background(), r.config, copyPolicy())
	var live *LiveMembersError
	require.ErrorAs(t, err, &live)
	assert.Equal(t, "g2", live.Group)
	assert.Contains(t, err.Error(), "consumer group g2 has live members on the target cluster (lkc-tgt)")
}

func TestCopyOffsets_NothingToCopy(t *testing.T) {
	for _, tc := range []struct {
		name      string
		edit      func(w *world, r *testRun)
		wantFetch bool
	}{
		{name: "link copies offsets", edit: func(w *world, r *testRun) { r.a.deps.Input.OffsetSync = nil }},
		{name: "back-out", edit: func(w *world, r *testRun) { r.a.reversal.Sides.Writable = r.a.reversal.Sides.Bound }},
		{name: "no in-scope groups", edit: func(w *world, r *testRun) { r.a.copyGroups = nil }},
		{name: "commits only off the run's topics", wantFetch: true, edit: func(w *world, r *testRun) {
			w.sourceGroups.committed = groupoffsets.Snapshot{"g1": committed("x", 0, 5)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := kcpCopying()
			r := copyRun(t, w)
			tc.edit(w, r)
			require.NoError(t, r.a.CopyOffsets(context.Background(), r.config, copyPolicy()))
			assert.Empty(t, w.log.Filter("hwm:", "topics:", "commit:"))
			assert.Equal(t, tc.wantFetch, len(w.log.Filter("fetch:")) > 0)
		})
	}
}

func TestCopyOffsets_GatewayChangedStopsBeforeAnyRead(t *testing.T) {
	w := kcpCopying()
	gw := w.gateway()
	r := newRun(t, w, gw)
	r.at(t, planFixture())
	r.a.copyGroups = []string{"g1", "g2"}
	generationReads(w, gw, 9)
	err := r.a.CopyOffsets(context.Background(), r.config, copyPolicy())
	require.True(t, errors.Is(err, gateway.ErrGatewayChanged), "err = %v", err)
	assert.Empty(t, w.log.Filter("fetch:", "commit:"))
}

// TestCopyOffsets_WritesExactlyTheBoundOffsetsOnTheRunsTopics checks, over seeded random groups, that what lands on
// the side entered is the bound side's committed offsets (with their metadata) on the run's topics and nothing else:
// no group or partition missing, none extra, no offset above the side entered's high-water mark, nothing written to
// the bound side. A missing group or partition would send its consumers to auto.offset.reset.
func TestCopyOffsets_WritesExactlyTheBoundOffsetsOnTheRunsTopics(t *testing.T) {
	for seed := int64(1); seed <= 50; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(uint64(seed), 0))
			w := kcpCopying()
			bound, hwm, want := groupoffsets.Snapshot{}, map[string]map[int32]int64{}, groupoffsets.Snapshot{}
			for _, topic := range []string{"a", "b"} {
				hwm[topic] = map[int32]int64{}
				for p := int32(0); p < 4; p++ {
					hwm[topic][p] = 1000
				}
			}
			var groups []string
			for g := range 1 + rng.IntN(12) {
				group := fmt.Sprintf("g%02d", g)
				offsets := groupoffsets.Offsets{}
				for _, topic := range []string{"a", "b", "x"} {
					for p := int32(0); p < 4; p++ {
						if rng.IntN(3) == 0 {
							continue
						}
						if offsets[topic] == nil {
							offsets[topic] = map[int32]groupoffsets.CommittedOffset{}
						}
						o := groupoffsets.CommittedOffset{Offset: rng.Int64N(1001), Metadata: fmt.Sprintf("m-%s-%d", group, p)}
						offsets[topic][p] = o
						if topic != "x" {
							if want[group] == nil {
								want[group] = groupoffsets.Offsets{}
							}
							if want[group][topic] == nil {
								want[group][topic] = map[int32]groupoffsets.CommittedOffset{}
							}
							want[group][topic][p] = o
						}
					}
				}
				if len(offsets) > 0 {
					bound[group] = offsets
				}
				groups = append(groups, group)
			}
			w.sourceGroups.committed = bound
			w.targetGroups.hwm = []map[string]map[int32]int64{hwm}
			r := copyRun(t, w)
			r.a.copyGroups = groups

			require.NoError(t, r.a.CopyOffsets(context.Background(), r.config, copyPolicy()))

			got := w.targetGroups.commits
			if len(want) == 0 {
				assert.Empty(t, got)
			} else {
				assert.Equal(t, want, got)
			}
			for group, offsets := range got {
				for topic, ps := range offsets {
					for p, o := range ps {
						assert.LessOrEqualf(t, o.Offset, hwm[topic][p], "%s %s-%d above the high-water mark", group, topic, p)
					}
				}
			}
			assert.Empty(t, w.sourceGroups.commits, "nothing is written to the bound side")
		})
	}
}
