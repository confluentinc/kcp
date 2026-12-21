package lib

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func readOn(ts int64, value string, partition int32, offset int64) string {
	return fmt.Sprintf(`{"timestamp":%d,"name":"record_data","key":null,"value":%q,"topic":"rc-topic-001","partition":%d,"offset":%d}`,
		ts, value, partition, offset)
}

func TestParseConsumerLog_RecordsRebalanceTimesAndCommitErrors(t *testing.T) {
	c := mustConsumer(t, "a", lines(assigned, consumed(95000, "7.0", 0, 754), committed(95002, true),
		committed(161000, false), revoked))
	require.Equal(t, []int64{2000}, c.AssignedAtMs)
	require.Equal(t, []int64{161500}, c.RevokedAtMs)
	require.Equal(t, []CommitError{{TimestampMs: 161000, Error: "The coordinator is not aware of this member."}}, c.CommitErrors)
	require.True(t, IsUnknownMember(c.CommitErrors[0]))
	require.False(t, IsUnknownMember(CommitError{Error: "The request timed out."}))
}

func TestGaps_ContiguousAndReReadReadsHaveNone(t *testing.T) {
	a := mustConsumer(t, "a", lines(readOn(1000, "1.0", 0, 10), readOn(1001, "1.1", 0, 11), readOn(1002, "1.2", 0, 12),
		readOn(5000, "1.1", 0, 11), readOn(5001, "1.2", 0, 12), readOn(5002, "1.3", 0, 13)))
	require.Empty(t, Gaps([]ConsumerLog{a}, "rc-topic-001"))
}

func TestGaps_ASkipAheadIsReportedPerPartition(t *testing.T) {
	a := mustConsumer(t, "a", lines(readOn(1000, "1.0", 0, 10), readOn(1001, "1.1", 0, 11), readOn(1002, "x", 1, 40)))
	// b takes partition 0 over after a rebalance and starts past what a read.
	b := mustConsumer(t, "b", lines(readOn(2000, "1.5", 0, 15), readOn(2001, "y", 1, 41)))
	g := Gaps([]ConsumerLog{a, b}, "rc-topic-001")
	require.Equal(t, []Gap{{Partition: 0, After: 11, Next: 15, AtMs: 2000, Member: "b"}}, g)
	require.Contains(t, g[0].String(), "offsets 12..14 skipped")
}

func TestGaps_OtherTopicsAreIgnored(t *testing.T) {
	other := `{"timestamp":1500,"name":"record_data","key":null,"value":"z","topic":"rc-topic-002","partition":0,"offset":99}`
	a := mustConsumer(t, "a", lines(readOn(1000, "1.0", 0, 10), other, readOn(2000, "1.1", 0, 11)))
	require.Empty(t, Gaps([]ConsumerLog{a}, "rc-topic-001"))
}

func TestFirstReadsAfter_PicksTheEarliestReadPerPartition(t *testing.T) {
	a := mustConsumer(t, "a", lines(readOn(1000, "1.0", 0, 10), readOn(3000, "1.4", 0, 14), readOn(3500, "x", 1, 7)))
	b := mustConsumer(t, "b", lines(readOn(2500, "1.2", 0, 12)))
	got := FirstReadsAfter([]ConsumerLog{a, b}, "rc-topic-001", 2000)
	require.Equal(t, map[int32]Read{
		0: {TimestampMs: 2500, Member: "b", Partition: 0, Offset: 12},
		1: {TimestampMs: 3500, Member: "a", Partition: 1, Offset: 7},
	}, got)
}

func TestReReadsByMember_CountsTheSecondReader(t *testing.T) {
	r := check(t, DefaultBounds(), fixtureWindows, producerFixture, map[string]string{
		"a": lines(consumed(90100, "7.0", 0, 754), consumed(98000, "7.1", 0, 755), consumed(98000, "7.2", 0, 756)),
		"b": lines(consumed(163000, "7.1", 0, 755), consumed(163000, "7.2", 0, 756), consumed(170100, "7.3", 0, 757)),
	})
	require.True(t, r.OK(), r.String())
	require.Equal(t, map[string]int{"b": 2}, ReReadsByMember(r))
}

func TestAckedBetween_CountsThisRunsAcksInTheWindow(t *testing.T) {
	p := mustProducer(t, producerFixture)
	require.Equal(t, 2, AckedBetween([]ProducerLog{p}, "7", 91000, 99000))
	require.Equal(t, 0, AckedBetween([]ProducerLog{p}, "6", 0, 200000))
	require.Equal(t, 4, AckedBetween([]ProducerLog{p, p}, "7", 0, 200000), "a value acked in two logs counts once")
}

func TestRebalanceEventsBetween_CountsOnlyEventsInTheWindow(t *testing.T) {
	// a: assigned at 2000 and revoked at 161500, one assigned at 170000 and a
	// revoked at 190000 (its shutdown, after the window).
	a := mustConsumer(t, "a", lines(assigned, revoked, `{"timestamp":170000,"name":"partitions_assigned","partitions":[]}`,
		`{"timestamp":190000,"name":"partitions_revoked","partitions":[]}`))
	b := mustConsumer(t, "b", lines(assigned))
	both := []ConsumerLog{a, b}
	require.Equal(t, map[string]int{"a": 2}, RebalanceEventsBetween(both, 160000, 180000))
	require.Empty(t, RebalanceEventsBetween(both, 175000, 180000), "nothing in this window")
	require.Equal(t, map[string]int{"a": 2}, RebalanceEventsBetween(both, 160000, 190000),
		"the upper bound is exclusive: the 190000 shutdown revocation is not counted")
	require.Equal(t, map[string]int{"a": 3}, RebalanceEventsBetween(both, 160000, 190001),
		"an unbounded window would count it")
	require.Empty(t, RebalanceEventsBetween(both, 180000, 190000), "a shutdown revocation at the bound is outside the window")
}

func TestLastRebalanceBetween_LatestEventInTheWindow(t *testing.T) {
	a := mustConsumer(t, "a", lines(assigned, revoked, `{"timestamp":170000,"name":"partitions_assigned","partitions":[]}`,
		`{"timestamp":190000,"name":"partitions_revoked","partitions":[]}`))
	b := mustConsumer(t, "b", lines(assigned))
	both := []ConsumerLog{a, b}
	require.EqualValues(t, 170000, LastRebalanceBetween(both, 160000, 180000))
	require.EqualValues(t, 0, LastRebalanceBetween(both, 175000, 180000), "no event in the window")
	require.EqualValues(t, 170000, LastRebalanceBetween(both, 160000, 190000), "the upper bound is exclusive")
	require.EqualValues(t, 190000, LastRebalanceBetween(both, 160000, 190001))
}

func TestLastAckedMs_LatestAckOfThisRunsRecords(t *testing.T) {
	pl := ProducerLog{Acked: map[string]ProducedRecord{
		"7.1": {Value: "7.1", TimestampMs: 100},
		"7.2": {Value: "7.2", TimestampMs: 300},
		"8.1": {Value: "8.1", TimestampMs: 900}, // another run's prefix
	}}
	require.EqualValues(t, 300, LastAckedMs([]ProducerLog{pl}, "7"))
	require.EqualValues(t, 0, LastAckedMs([]ProducerLog{pl}, "9"))
}

func TestCommitErrorsBetween_InTimeOrderWithinTheWindow(t *testing.T) {
	a := mustConsumer(t, "a", lines(committed(5000, false), committed(9000, false), committed(20000, false)))
	b := mustConsumer(t, "b", lines(committed(7000, false), committed(1000, false)))
	got := CommitErrorsBetween([]ConsumerLog{a, b}, 4000, 20000)
	require.Len(t, got, 3, "the failure at 20000 is on the exclusive bound and the one at 1000 is before the window")
	require.Equal(t, []int64{5000, 7000, 9000}, []int64{got[0].TimestampMs, got[1].TimestampMs, got[2].TimestampMs})
}

func TestOffsetDecreases_FlagsOnlyABackwardsMove(t *testing.T) {
	s := []OffsetSample{
		{AtMs: 1, Offsets: map[string]map[int32]int64{"t": {0: 5, 1: 9}}},
		{AtMs: 2, Offsets: map[string]map[int32]int64{"t": {0: 5}}},
		{AtMs: 3, Offsets: map[string]map[int32]int64{"t": {0: 7, 1: 8}}},
	}
	require.Equal(t, []string{"t[1]: 9 -> 8 at 3"}, OffsetDecreases(s))
	require.Empty(t, OffsetDecreases(s[:2]))
}

func TestMonotonicProblems_EveryRequestedGroupNeedsOffsetsAndNoDecrease(t *testing.T) {
	up := []OffsetSample{{AtMs: 1, Offsets: map[string]map[int32]int64{"t": {0: 5}}}, {AtMs: 2, Offsets: map[string]map[int32]int64{"t": {0: 6}}}}
	down := []OffsetSample{{AtMs: 1, Offsets: map[string]map[int32]int64{"t": {0: 5}}}, {AtMs: 2, Offsets: map[string]map[int32]int64{"t": {0: 4}}}}
	empty := []OffsetSample{{AtMs: 1, Offsets: map[string]map[int32]int64{}}}

	require.Empty(t, MonotonicProblems([]string{"a"}, map[string][]OffsetSample{"a": up}))
	require.Equal(t, []string{"group b: no sample read any committed offset"},
		MonotonicProblems([]string{"a", "b"}, map[string][]OffsetSample{"a": up}), "a group whose every read errored fails")
	require.Equal(t, []string{"group a: no sample read any committed offset"},
		MonotonicProblems([]string{"a"}, map[string][]OffsetSample{"a": empty}), "samples with no offsets do not count")
	require.Equal(t, []string{"group a: committed offsets went backwards: t[0]: 5 -> 4 at 2"},
		MonotonicProblems([]string{"a"}, map[string][]OffsetSample{"a": down}))
}

func TestCheck_FenceAbsentNeedsNoFenceOnset(t *testing.T) {
	members := map[string]string{"a": lines(consumed(90100, "7.0", 0, 754), consumed(91100, "7.1", 0, 755),
		consumed(99100, "7.2", 0, 756), consumed(170100, "7.3", 0, 757))}
	in := CheckInput{Group: "ct-manual", Topic: "rc-topic-001", ValuePrefix: "7",
		Producers: []ProducerLog{mustProducer(t, producerFixture)}, Windows: Windows{SwitchDoneMs: switchAt},
		Bounds: DefaultBounds(), FenceAbsent: true}
	for m, s := range members {
		in.Consumers = append(in.Consumers, mustConsumer(t, m, s))
	}
	r := Check(in)
	require.True(t, r.OK(), r.String())
}

func TestWatcher_RecordsTheFirstSightingOfEach(t *testing.T) {
	var polls atomic.Int32
	w := StartWatcher(context.Background(), 5*time.Millisecond, func(context.Context) (bool, bool, error) {
		n := polls.Add(1)
		switch {
		case n == 1:
			return false, false, errors.New("transient")
		case n < 4:
			return false, false, nil
		case n < 8:
			return true, false, nil
		default:
			return false, true, nil
		}
	})
	require.Eventually(t, func() bool { return w.Windows().SwitchDoneMs > 0 }, 5*time.Second, 5*time.Millisecond)
	win := w.Stop()
	require.Positive(t, win.FenceOnsetMs)
	require.GreaterOrEqual(t, win.SwitchDoneMs, win.FenceOnsetMs)
	require.Equal(t, win, w.Stop(), "Stop is idempotent")
}
