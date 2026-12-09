package rs

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/confluentinc/kcp/internal/services/groupoffsets"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/rs/rstest"
)

// fakeGroups is one cluster's consumer groups. It logs "fetch:<side>:<group>", "topics:<side>", "hwm:<side>" and
// "commit:<side>:<group>:<topic>:<partition>=<offset>,...".
type fakeGroups struct {
	side      reconcile.Side
	log       *rstest.CallLog
	committed groupoffsets.Snapshot
	topics    []string
	// hwm answers the i-th high-water-mark sweep with hwm[i], the last once they run out.
	hwm       []map[string]map[int32]int64
	commitErr map[string]error

	mu      sync.Mutex
	sweeps  int
	commits groupoffsets.Snapshot
}

func (g *fakeGroups) name() string { return string(g.side) }

func (g *fakeGroups) CommittedOffsets(_ context.Context, group string) (groupoffsets.Offsets, error) {
	g.log.Record("fetch:" + g.name() + ":" + group)
	return g.committed[group], nil
}

func (g *fakeGroups) CommitGroupOffsets(_ context.Context, group string, offsets groupoffsets.Offsets) error {
	var parts []string
	for t, ps := range offsets {
		for p, o := range ps {
			parts = append(parts, fmt.Sprintf("%s:%d=%d", t, p, o.Offset))
		}
	}
	sort.Strings(parts)
	g.log.Record("commit:" + g.name() + ":" + group + ":" + strings.Join(parts, ","))
	if err := g.commitErr[group]; err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.commits == nil {
		g.commits = groupoffsets.Snapshot{}
	}
	g.commits[group] = offsets
	return nil
}

func (g *fakeGroups) GetMany(_ context.Context, _ []string) (map[string]map[int32]int64, error) {
	g.log.Record("hwm:" + g.name())
	g.mu.Lock()
	defer g.mu.Unlock()
	i := min(g.sweeps, len(g.hwm)-1)
	g.sweeps++
	if i < 0 {
		return map[string]map[int32]int64{}, nil
	}
	return g.hwm[i], nil
}

func (g *fakeGroups) groupSide() GroupSide {
	return GroupSide{
		Fetchers:   func() (groupoffsets.GroupOffsetFetcher, func(), error) { return g, nil, nil },
		Committers: func() (groupoffsets.GroupCommitter, func(), error) { return g, nil, nil },
		Topics: func(context.Context) ([]string, error) {
			g.log.Record("topics:" + g.name())
			return g.topics, nil
		},
		HighWaterMarks: g,
	}
}

func committed(entries ...any) groupoffsets.Offsets {
	out := groupoffsets.Offsets{}
	for i := 0; i < len(entries); i += 3 {
		t, p, o := entries[i].(string), int32(entries[i+1].(int)), int64(entries[i+2].(int))
		if out[t] == nil {
			out[t] = map[int32]groupoffsets.CommittedOffset{}
		}
		out[t][p] = groupoffsets.CommittedOffset{Offset: o}
	}
	return out
}

func marks(entries ...any) map[string]map[int32]int64 {
	out := map[string]map[int32]int64{}
	for i := 0; i < len(entries); i += 3 {
		t, p, o := entries[i].(string), int32(entries[i+1].(int)), int64(entries[i+2].(int))
		if out[t] == nil {
			out[t] = map[int32]int64{}
		}
		out[t][p] = o
	}
	return out
}
