package rs

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	syncKey    = "consumer.offset.sync.enable"
	filtersKey = "consumer.offset.group.filters"
	starFilter = `{"groupFilters":[{"name":"*","patternType":"LITERAL","filterType":"INCLUDE","topicTypes":["LOCAL_MIRROR"]}]}`
)

// syncConfigs is a copy of the link with sync on or off and the * filter stored, as kcp's pause leaves it.
func syncConfigs(on bool) map[string]string {
	return map[string]string{syncKey: fmt.Sprint(on), filtersKey: starFilter}
}

func offsetSyncPolicy() Policy {
	return Policy{PollInterval: time.Millisecond, OffsetSyncConfirmTimeout: time.Second}
}

func TestPauseOffsetSync(t *testing.T) {
	both := &reconcile.OffsetSyncBaseline{Source: true, Target: true}
	for _, tc := range []struct {
		name           string
		baseline       *reconcile.OffsetSyncBaseline
		source, target bool
		staleReads     int
		confirm        time.Duration
		alterErr       error
		wantAlters     []string
		wantErr        error
		wantErrText    string
	}{
		{name: "block absent", baseline: nil, source: true, target: true},
		{name: "both on", baseline: both, source: true, target: true,
			wantAlters: []string{"alter:source:" + syncKey + "=false", "alter:target:" + syncKey + "=false"}},
		{name: "only target on", baseline: both, source: false, target: true,
			wantAlters: []string{"alter:target:" + syncKey + "=false"}},
		{name: "on but declared disabled", baseline: &reconcile.OffsetSyncBaseline{Source: false, Target: false}, source: true, target: false,
			wantAlters: []string{"alter:source:" + syncKey + "=false"}},
		{name: "stale reads settle", baseline: both, source: true, target: true, staleReads: 2,
			wantAlters: []string{"alter:source:" + syncKey + "=false", "alter:target:" + syncKey + "=false"}},
		{name: "never confirmed", baseline: both, source: true, target: true, staleReads: 1 << 20, confirm: 5 * time.Millisecond,
			wantAlters: []string{"alter:source:" + syncKey + "=false", "alter:target:" + syncKey + "=false"}, wantErr: ErrOffsetSyncNotPaused},
		{name: "alter fails", baseline: both, source: true, target: true, alterErr: errors.New("boom"),
			wantAlters: []string{"alter:source:" + syncKey + "=false"}, wantErrText: "the source cluster (src-id)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld()
			w.offsetSync = tc.baseline
			w.source.Configs, w.target.Configs = syncConfigs(tc.source), syncConfigs(tc.target)
			w.source.StaleReads, w.target.StaleReads = tc.staleReads, tc.staleReads
			w.source.AlterErr, w.target.AlterErr = tc.alterErr, tc.alterErr
			r := newRun(t, w, w.gateway())
			p := offsetSyncPolicy()
			if tc.confirm > 0 {
				p.OffsetSyncConfirmTimeout = tc.confirm
			}
			err := r.a.PauseOffsetSync(context.Background(), p)
			assert.Equal(t, tc.wantAlters, w.log.Filter("alter:"))
			switch {
			case tc.wantErr != nil:
				require.ErrorIs(t, err, tc.wantErr)
			case tc.wantErrText != "":
				require.ErrorContains(t, err, tc.wantErrText)
			default:
				require.NoError(t, err)
			}
			if tc.baseline == nil {
				assert.Empty(t, w.log.Filter("configs:", "alter:"))
			}
		})
	}
}

func TestRestoreOffsetSync(t *testing.T) {
	baseline := &reconcile.OffsetSyncBaseline{Source: true, Target: false}
	for _, tc := range []struct {
		name           string
		baseline       *reconcile.OffsetSyncBaseline
		source, target bool
		alterErr       error
		wantAlters     []string
	}{
		{name: "block absent", baseline: nil},
		{name: "source owed", baseline: baseline, source: false, target: false,
			wantAlters: []string{"alter:source:" + syncKey + "=true"}},
		{name: "already at baseline", baseline: baseline, source: true, target: false},
		{name: "alter fails", baseline: baseline, source: false, target: false, alterErr: errors.New("boom"),
			wantAlters: []string{"alter:source:" + syncKey + "=true"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld()
			w.offsetSync = tc.baseline
			w.source.Configs, w.target.Configs = syncConfigs(tc.source), syncConfigs(tc.target)
			w.source.AlterErr, w.target.AlterErr = tc.alterErr, tc.alterErr
			r := newRun(t, w, w.gateway())
			err := r.a.RestoreOffsetSync(context.Background(), offsetSyncPolicy())
			assert.Equal(t, tc.wantAlters, w.log.Filter("alter:"))
			if tc.alterErr != nil {
				require.ErrorIs(t, err, tc.alterErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestRestoreOffsetSyncAfterRollback_SoftFails(t *testing.T) {
	w := newWorld()
	w.offsetSync = &reconcile.OffsetSyncBaseline{Source: true, Target: true}
	w.source.Configs, w.target.Configs = syncConfigs(false), syncConfigs(false)
	w.source.AlterErr = errors.New("boom")
	r := newRun(t, w, w.gateway())
	err := r.a.restoreOffsetSyncAfterRollback(context.Background(), offsetSyncPolicy())
	require.Error(t, err)
	assert.Contains(t, r.out.String(), "set consumer.offset.sync.enable back by hand")
	assert.Equal(t, []string{"alter:source:" + syncKey + "=true", "alter:target:" + syncKey + "=true"}, w.log.Filter("alter:"),
		"a failed copy must not stop the other copy's restore")
}

func TestRestoreOffsetSync_ReadsBack(t *testing.T) {
	for _, tc := range []struct {
		name       string
		staleReads int
		confirm    time.Duration
		wantErr    error
	}{
		{name: "stale reads settle", staleReads: 2},
		{name: "never confirmed", staleReads: 1 << 20, confirm: 5 * time.Millisecond, wantErr: ErrOffsetSyncNotRestored},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld()
			w.offsetSync = &reconcile.OffsetSyncBaseline{Source: true, Target: true}
			w.source.Configs, w.target.Configs = syncConfigs(false), syncConfigs(true)
			w.source.StaleReads = tc.staleReads
			r := newRun(t, w, w.gateway())
			p := offsetSyncPolicy()
			if tc.confirm > 0 {
				p.OffsetSyncConfirmTimeout = tc.confirm
			}
			err := r.a.RestoreOffsetSync(context.Background(), p)
			assert.Equal(t, []string{"alter:source:" + syncKey + "=true"}, w.log.Filter("alter:"))
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				assert.Contains(t, err.Error(), "the source cluster (src-id)")
				return
			}
			require.NoError(t, err)
			assert.GreaterOrEqual(t, len(w.log.Filter("configs:source")), 1+tc.staleReads+1, "read, then read back past the stale reads")
		})
	}
}

func TestRestoreOffsetSync_WarnsOnABadFilterWhereSyncIsDeclaredOn(t *testing.T) {
	w := newWorld()
	w.offsetSync = &reconcile.OffsetSyncBaseline{Source: true, Target: false}
	w.source.Configs = map[string]string{syncKey: "false"}
	w.target.Configs = map[string]string{syncKey: "false", filtersKey: `{"groupFilters":[]}`}
	r := newRun(t, w, w.gateway())

	require.NoError(t, r.a.RestoreOffsetSync(context.Background(), offsetSyncPolicy()), "kcp never writes the filter, so a bad one is a warning")

	out := r.out.String()
	assert.Contains(t, out, "the source cluster (src-id)'s copy of the link has consumer.offset.sync.enable=true, but its consumer.offset.group.filters is empty, so no consumer group's offsets are synced; "+reconcile.GroupFilterFix)
	assert.NotContains(t, out, "the target cluster (lkc-tgt)'s copy of the link has", "a copy declared disabled has no filter to judge")
}

func TestRestoreOffsetSync_NoWarningWithTheStarFilter(t *testing.T) {
	w := newWorld()
	w.offsetSync = &reconcile.OffsetSyncBaseline{Source: true, Target: true}
	w.source.Configs, w.target.Configs = syncConfigs(false), syncConfigs(false)
	r := newRun(t, w, w.gateway())
	require.NoError(t, r.a.RestoreOffsetSync(context.Background(), offsetSyncPolicy()))
	assert.NotContains(t, r.out.String(), "consumer.offset.group.filters")
}

func TestRestoreOffsetSyncAfterRollback_ReadsBackAndWarnsOnABadFilter(t *testing.T) {
	w := newWorld()
	w.offsetSync = &reconcile.OffsetSyncBaseline{Source: true, Target: true}
	w.source.Configs = map[string]string{syncKey: "false"}
	w.target.Configs = syncConfigs(false)
	w.target.StaleReads = 2
	r := newRun(t, w, w.gateway())

	require.NoError(t, r.a.restoreOffsetSyncAfterRollback(context.Background(), offsetSyncPolicy()))

	assert.Equal(t, "true", w.target.Configs[syncKey])
	out := r.out.String()
	assert.Contains(t, out, "the source cluster (src-id)'s copy of the link has consumer.offset.sync.enable=true, but its consumer.offset.group.filters is empty")
	assert.NotContains(t, out, "set consumer.offset.sync.enable back by hand", "stale reads settle within the confirm wait")
}

func TestPauseOffsetSync_Drain(t *testing.T) {
	both := &reconcile.OffsetSyncBaseline{Source: true, Target: true}
	paused := []string{"alter:source:" + syncKey + "=false", "alter:target:" + syncKey + "=false"}
	for _, tc := range []struct {
		name       string
		baseline   *reconcile.OffsetSyncBaseline
		drain      time.Duration
		sourceOff  bool
		targetOff  bool
		res        func(*world) *migplan.Result
		cancelled  bool
		minElapsed time.Duration
		maxElapsed time.Duration
		wantAlters []string
		wantOut    string
		wantErr    error
	}{
		{name: "zero drain pauses at once", baseline: both, maxElapsed: time.Second, wantAlters: paused},
		{name: "drain waits, then pauses", baseline: both, drain: 40 * time.Millisecond, minElapsed: 40 * time.Millisecond,
			wantAlters: paused, wantOut: "Draining consumer offset sync for 40ms before pausing..."},
		{name: "cancelled drain leaves sync on", baseline: both, drain: time.Hour, cancelled: true, maxElapsed: time.Second,
			wantErr: context.Canceled},
		{name: "back-out skips the wait", baseline: both, drain: time.Hour, res: backOutToSource, maxElapsed: time.Second,
			wantAlters: paused, wantOut: "A back-out keeps the clients on the cluster that holds their groups — no offset-sync drain"},
		{name: "no pause ignores the drain", drain: time.Hour, maxElapsed: time.Second},
		{name: "entered copy declared disabled skips the wait", baseline: &reconcile.OffsetSyncBaseline{Source: true, Target: false},
			drain: time.Hour, maxElapsed: time.Second, wantAlters: paused,
			wantOut: "The link's copy on the target cluster (lkc-tgt) is declared disabled, so nothing carries offsets to the clients — no offset-sync drain"},
		{name: "left copy declared disabled still drains", baseline: &reconcile.OffsetSyncBaseline{Source: false, Target: true},
			drain: 40 * time.Millisecond, minElapsed: 40 * time.Millisecond,
			wantAlters: paused, wantOut: "Draining consumer offset sync for 40ms before pausing..."},
		{name: "rerun after an earlier pause skips the wait", baseline: both, drain: time.Hour, sourceOff: true, targetOff: true,
			maxElapsed: time.Second,
			wantOut:    "Consumer offset sync is already off on the link's copy on the target cluster (lkc-tgt), so nothing carries offsets to the clients — no offset-sync drain"},
		{name: "entered copy already off skips the wait and pauses the other", baseline: both, drain: time.Hour, targetOff: true,
			maxElapsed: time.Second, wantAlters: []string{"alter:source:" + syncKey + "=false"},
			wantOut: "Consumer offset sync is already off on the link's copy on the target cluster (lkc-tgt)"},
		{name: "left copy already off still drains", baseline: both, drain: 40 * time.Millisecond, sourceOff: true,
			minElapsed: 40 * time.Millisecond, wantAlters: []string{"alter:target:" + syncKey + "=false"},
			wantOut: "Draining consumer offset sync for 40ms before pausing..."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld()
			w.offsetSync = tc.baseline
			w.source.Configs, w.target.Configs = syncConfigs(!tc.sourceOff), syncConfigs(!tc.targetOff)
			res := planFixture()
			if tc.res != nil {
				res = tc.res(w)
			}
			r := newRun(t, w, w.gateway())
			r.at(t, res)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancelled {
				cancel()
			}
			p := offsetSyncPolicy()
			p.ConsumerOffsetSyncDrainDuration = tc.drain

			start := time.Now()
			err := r.a.PauseOffsetSync(ctx, p)
			elapsed := time.Since(start)

			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantAlters, w.log.Filter("alter:"))
			assert.GreaterOrEqual(t, elapsed, tc.minElapsed)
			if tc.maxElapsed > 0 {
				assert.Less(t, elapsed, tc.maxElapsed)
			}
			if tc.wantOut != "" {
				assert.Contains(t, r.out.String(), tc.wantOut)
			}
			if tc.baseline == nil {
				assert.Empty(t, w.log.Filter("configs:", "alter:"))
			}
		})
	}
}
