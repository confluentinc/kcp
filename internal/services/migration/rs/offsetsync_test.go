package rs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const syncKey = "consumer.offset.sync.enable"

func syncConfigs(on bool) map[string]string {
	if on {
		return map[string]string{syncKey: "true"}
	}
	return map[string]string{syncKey: "false"}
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
			err := r.a.RestoreOffsetSync(context.Background())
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
	err := r.a.restoreOffsetSyncAfterRollback(context.Background())
	require.Error(t, err)
	assert.Contains(t, r.out.String(), "set consumer.offset.sync.enable back by hand")
	assert.Equal(t, []string{"alter:source:" + syncKey + "=true", "alter:target:" + syncKey + "=true"}, w.log.Filter("alter:"),
		"a failed copy must not stop the other copy's restore")
}
