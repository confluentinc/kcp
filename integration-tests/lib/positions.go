package lib

// Read-position helpers over the checker's parsed client logs. Check proves
// at-least-once by value; these say where a group read from: no skip ahead
// on a partition, where it resumed after a transition or a restart, which
// member re-read, and whether a member rejoined or had a commit refused.

import (
	"fmt"
	"sort"
	"strings"
)

// Gap is a skip ahead in a group's reads of one partition: the group read
// offset Next while the highest offset it had read so far was After, so the
// offsets After+1..Next-1 were never read.
type Gap struct {
	Partition   int32
	After, Next int64
	AtMs        int64
	Member      string
}

func (g Gap) String() string {
	return fmt.Sprintf("p%d: read %d after %d (offsets %d..%d skipped) by %s at %d",
		g.Partition, g.Next, g.After, g.After+1, g.Next-1, g.Member, g.AtMs)
}

// mergedReads is every read of topic by the group's members, in time order
// (ties broken by partition, then offset, then member).
func mergedReads(consumers []ConsumerLog, topic string) []ConsumedRecord {
	var out []ConsumedRecord
	for _, c := range consumers {
		for _, r := range c.Records {
			if r.Topic == topic {
				out = append(out, r)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.TimestampMs != b.TimestampMs {
			return a.TimestampMs < b.TimestampMs
		}
		if a.Partition != b.Partition {
			return a.Partition < b.Partition
		}
		if a.Offset != b.Offset {
			return a.Offset < b.Offset
		}
		return a.Member < b.Member
	})
	return out
}

// Gaps returns every skip ahead in the group's reads of topic, partition by
// partition, over all members' reads in time order. Every read of the topic
// counts, whatever its value: the suites' topics hold only records written by
// the Kafka tools (non-transactional, so at consecutive offsets), and earlier
// tests' records sit below this run's. Tracking starts at the group's first
// read of each partition; a re-read (an offset at or below the highest read so
// far) is never a gap.
func Gaps(consumers []ConsumerLog, topic string) []Gap {
	hi := map[int32]int64{}
	var gaps []Gap
	for _, r := range mergedReads(consumers, topic) {
		top, seen := hi[r.Partition]
		switch {
		case !seen:
			hi[r.Partition] = r.Offset
		case r.Offset > top+1:
			gaps = append(gaps, Gap{Partition: r.Partition, After: top, Next: r.Offset, AtMs: r.TimestampMs, Member: r.Member})
			hi[r.Partition] = r.Offset
		case r.Offset > top:
			hi[r.Partition] = r.Offset
		}
	}
	return gaps
}

// FirstReadsAfter returns, per partition of topic, the group's first read at
// or after afterMs (Unix ms, the clock the tools log in).
func FirstReadsAfter(consumers []ConsumerLog, topic string, afterMs int64) map[int32]Read {
	out := map[int32]Read{}
	for _, r := range mergedReads(consumers, topic) {
		if r.TimestampMs < afterMs {
			continue
		}
		if _, ok := out[r.Partition]; !ok {
			out[r.Partition] = r.Read
		}
	}
	return out
}

// ReReadsByMember counts a result's duplicates by the member that re-read
// each record: the member of its second read.
func ReReadsByMember(r GroupResult) map[string]int {
	out := map[string]int{}
	for _, d := range r.Duplicates {
		if len(d.Reads) > 1 {
			out[d.Reads[1].Member]++
		}
	}
	return out
}

// AckedBetween counts the acknowledged records of this run (values
// "<valuePrefix>.<n>") whose ack time is in [fromMs, toMs].
func AckedBetween(producers []ProducerLog, valuePrefix string, fromMs, toMs int64) int {
	prefix := valuePrefix + "."
	seen := map[string]bool{}
	for _, p := range producers {
		for v, rec := range p.Acked {
			if strings.HasPrefix(v, prefix) && rec.TimestampMs >= fromMs && rec.TimestampMs <= toMs {
				seen[v] = true
			}
		}
	}
	return len(seen)
}

// RebalanceEventsBetween counts, per member, the partitions_assigned and
// partitions_revoked events in [fromMs, untilMs). A member that keeps its
// assignment through a transition logs none; one that rejoins logs a
// revocation and an assignment. Capture untilMs before the clients are
// stopped: shutting a member down logs a revocation and rebalances the
// members still running, and none of that is the transition's doing.
func RebalanceEventsBetween(consumers []ConsumerLog, fromMs, untilMs int64) map[string]int {
	out := map[string]int{}
	for _, c := range consumers {
		for _, ts := range append(append([]int64(nil), c.AssignedAtMs...), c.RevokedAtMs...) {
			if ts >= fromMs && ts < untilMs {
				out[c.Member]++
			}
		}
	}
	return out
}

// LastRebalanceBetween is the time of the latest partitions_assigned or
// partitions_revoked event of any member in [fromMs, untilMs), or 0 if there
// is none. untilMs is exclusive, as for RebalanceEventsBetween.
func LastRebalanceBetween(consumers []ConsumerLog, fromMs, untilMs int64) int64 {
	var last int64
	for _, c := range consumers {
		for _, ts := range append(append([]int64(nil), c.AssignedAtMs...), c.RevokedAtMs...) {
			if ts >= fromMs && ts < untilMs && ts > last {
				last = ts
			}
		}
	}
	return last
}

// LastAckedMs is the ack time of the latest acknowledged record of this run
// (values "<valuePrefix>.<n>"), or 0 if none. Consumers stop after the
// producers, so it bounds the run's own events from the shutdown ones.
func LastAckedMs(producers []ProducerLog, valuePrefix string) int64 {
	prefix := valuePrefix + "."
	var last int64
	for _, p := range producers {
		for v, rec := range p.Acked {
			if strings.HasPrefix(v, prefix) && rec.TimestampMs > last {
				last = rec.TimestampMs
			}
		}
	}
	return last
}

// CommitErrorsBetween returns every failed commit in [fromMs, untilMs), over
// all members, in time order. Capture untilMs before the clients are stopped,
// as for RebalanceEventsBetween.
func CommitErrorsBetween(consumers []ConsumerLog, fromMs, untilMs int64) []CommitError {
	var out []CommitError
	for _, c := range consumers {
		for _, e := range c.CommitErrors {
			if e.TimestampMs >= fromMs && e.TimestampMs < untilMs {
				out = append(out, e)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].TimestampMs < out[j].TimestampMs })
	return out
}

// IsUnknownMember reports whether a failed commit is the coordinator's
// UNKNOWN_MEMBER_ID: the member is not in the group the coordinator holds, so
// it must rejoin.
func IsUnknownMember(e CommitError) bool {
	s := strings.ToLower(e.Error)
	return strings.Contains(s, "not aware of this member") || strings.Contains(s, "unknown_member_id") ||
		strings.Contains(s, "unknownmemberid")
}

// OffsetSample is one read of a group's committed offsets
// (topic -> partition -> offset), taken at AtMs.
type OffsetSample struct {
	AtMs    int64
	Offsets map[string]map[int32]int64
}

// OffsetDecreases lists every time a partition's committed offset was lower
// than in the sample before it. Samples must be in time order. A partition
// absent from a sample is skipped, not a decrease.
func OffsetDecreases(samples []OffsetSample) []string {
	last := map[string]map[int32]int64{}
	var out []string
	for _, s := range samples {
		topics := make([]string, 0, len(s.Offsets))
		for tp := range s.Offsets {
			topics = append(topics, tp)
		}
		sort.Strings(topics)
		for _, tp := range topics {
			parts := s.Offsets[tp]
			ps := make([]int32, 0, len(parts))
			for p := range parts {
				ps = append(ps, p)
			}
			sort.Slice(ps, func(i, j int) bool { return ps[i] < ps[j] })
			if last[tp] == nil {
				last[tp] = map[int32]int64{}
			}
			for _, p := range ps {
				o := parts[p]
				if prev, ok := last[tp][p]; ok && o < prev {
					out = append(out, fmt.Sprintf("%s[%d]: %d -> %d at %d", tp, p, prev, o, s.AtMs))
				}
				last[tp][p] = o
			}
		}
	}
	return out
}

// MonotonicProblems checks a sampler's reads for every requested group, in
// order: a group with no sample holding a committed offset (every read
// errored, or the group never committed) is a problem, so the check cannot
// pass vacuously; so is any decrease (OffsetDecreases).
func MonotonicProblems(groups []string, samples map[string][]OffsetSample) []string {
	var out []string
	for _, g := range groups {
		read := false
		for _, s := range samples[g] {
			if len(s.Offsets) > 0 {
				read = true
				break
			}
		}
		if !read {
			out = append(out, fmt.Sprintf("group %s: no sample read any committed offset", g))
			continue
		}
		if d := OffsetDecreases(samples[g]); len(d) > 0 {
			out = append(out, fmt.Sprintf("group %s: committed offsets went backwards: %s", g, strings.Join(d, "; ")))
		}
	}
	return out
}
