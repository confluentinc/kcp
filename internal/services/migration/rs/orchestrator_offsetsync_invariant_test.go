package rs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/killpoint"
	"github.com/confluentinc/kcp/internal/services/migration/rs/rstest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var kcpManagedSteps = []string{
	EventInitialize, EventWaitForLags, EventFence, EventPauseOffsetSync, EventVerifyFence, EventCopyOffsets,
	EventReverse, EventAwaitSettled, EventSwitch, EventRestoreOffsetSync, EventAwaitMirrors,
}

var kcpManagedStates = []string{
	StateInitialized, StateLagsOK, StateFenced, StateOffsetSyncPaused, StateFenceVerified, StateOffsetsCopied,
	StateReversed, StateSettled, StateSwitched, StateOffsetSyncRestored,
}

var baselines = map[string]reconcile.OffsetSyncBaseline{
	"both enabled":                    {Source: true, Target: true},
	"source disabled, target enabled": {Source: false, Target: true},
}

// requireOffsetSyncInvariant checks what a kcp-managed run leaves on the link, whatever it hit: kcp wrote only
// consumer.offset.sync.enable, the filters are untouched, and each copy holds its declared value, or kcp never wrote
// it, unless the route still carries kcp's fence, the run said how to set it by hand, or the process died after the
// switch (killedAfterSwitch). In those cases the next run's plan owes the restore: any copy off its declared value
// puts it in Reversal.RestoreOffsetSync.
func requireOffsetSyncInvariant(t *testing.T, w *world, run *testRun, baseline reconcile.OffsetSyncBaseline, killedAfterSwitch bool) {
	t.Helper()
	for _, a := range w.log.Filter("alter:") {
		require.Truef(t, strings.HasPrefix(a, "alter:source:"+syncKey+"=") || strings.HasPrefix(a, "alter:target:"+syncKey+"="),
			"kcp must write only %s, wrote %q", syncKey, a)
	}
	assert.Equal(t, starFilter, w.source.Configs[filtersKey], "the source copy's filter")
	assert.Equal(t, starFilter, w.target.Configs[filtersKey], "the target copy's filter")

	settled := func(side string, cfg map[string]string, want bool) bool {
		return cfg[syncKey] == fmt.Sprint(want) || len(w.log.Filter("alter:"+side+":")) == 0
	}
	atBaseline := settled("source", w.source.Configs, baseline.Source) && settled("target", w.target.Configs, baseline.Target)
	patches := w.log.Filter("patch:")
	fenced := len(patches) > 0 && patches[len(patches)-1] == "patch:fence"
	out := run.out.String()
	said := strings.Contains(out, OffsetSyncRestoreWarning("cc")) || strings.Contains(out, "set consumer.offset.sync.enable back by hand")
	require.Truef(t, atBaseline || fenced || said || killedAfterSwitch,
		"sync must be back at its declared value, or the fence kept, or the run must say so; source %s, target %s, patches %q\n%s",
		w.source.Configs[syncKey], w.target.Configs[syncKey], patches, out)
	if !fenced && !said && !killedAfterSwitch {
		assert.NotContains(t, out, "consumer.offset.group.filters", "the * filter must raise no warning")
	}
}

func kcpManagedRunWith(t *testing.T, baseline reconcile.OffsetSyncBaseline) (*world, *testRun) {
	t.Helper()
	res := planFixture()
	w, run := kcpManagedRun(t, res)
	w.offsetSync = &baseline
	run.a.deps.Input.OffsetSync = &baseline
	return w, run
}

func TestExecute_KcpManaged_EveryFailureLeavesSyncAtBaselineOrSaysSo(t *testing.T) {
	for name, baseline := range baselines {
		for _, step := range kcpManagedSteps {
			t.Run(name+"/fail at "+step, func(t *testing.T) {
				t.Setenv(killpoint.FailEnvVar, step)
				w, run := kcpManagedRunWith(t, baseline)
				require.Error(t, run.execute(context.Background(), planFixture()))
				requireOffsetSyncInvariant(t, w, run, baseline, false)
			})
		}
		for _, state := range kcpManagedStates {
			t.Run(name+"/cancel after "+state, func(t *testing.T) {
				t.Setenv(killpoint.EnvVar, state)
				w, run := kcpManagedRunWith(t, baseline)
				require.ErrorIs(t, run.execute(context.Background(), planFixture()), context.Canceled)
				requireOffsetSyncInvariant(t, w, run, baseline, state == StateSwitched)
			})
		}
		t.Run(name+"/completes", func(t *testing.T) {
			w, run := kcpManagedRunWith(t, baseline)
			require.NoError(t, run.execute(context.Background(), planFixture()))
			requireOffsetSyncInvariant(t, w, run, baseline, false)
			assert.Equal(t, fmt.Sprint(baseline.Source), w.source.Configs[syncKey])
			assert.Equal(t, fmt.Sprint(baseline.Target), w.target.Configs[syncKey])
		})
	}
}

func TestExecute_KcpManaged_DeclaredDisabledIsNeverTurnedOn(t *testing.T) {
	baseline := reconcile.OffsetSyncBaseline{Source: false, Target: true}
	for _, step := range append([]string{""}, kcpManagedSteps...) {
		t.Run("fail at "+step, func(t *testing.T) {
			if step != "" {
				t.Setenv(killpoint.FailEnvVar, step)
			}
			w, run := kcpManagedRunWith(t, baseline)
			_ = run.execute(context.Background(), planFixture())
			assert.NotContains(t, w.log.Filter("alter:"), "alter:source:"+syncKey+"=true")
		})
	}
}

// failFirstAlter fails the first AlterConfigs on its copy, so the pause fails there and the rollback's restore lands.
type failFirstAlter struct {
	*rstest.Link
	failed bool
}

func (f *failFirstAlter) AlterConfigs(ctx context.Context, cfg clusterlink.Config, alterations []clusterlink.ConfigAlteration) error {
	if !f.failed {
		f.failed = true
		f.Log.Record("alter:" + string(f.Side) + ":" + alterations[0].Name + "=" + alterations[0].Value)
		return errors.New("rest unavailable")
	}
	return f.Link.AlterConfigs(ctx, cfg, alterations)
}

func TestExecute_KcpManaged_PauseFailureRollsBackAndRestores(t *testing.T) {
	res := planFixture()
	w, run := kcpManagedRun(t, res)
	run.a.deps.TargetLink.Client = &failFirstAlter{Link: w.target}

	err := run.execute(context.Background(), res)

	require.ErrorContains(t, err, "setting "+syncKey+"=false on the target cluster (lkc-tgt)'s copy of the link")
	assert.Equal(t, StateInitialized, run.state())
	assert.Empty(t, w.log.Filter("reverse:", "commit:"))
	log := w.log.Entries()
	unfence := indexOf(t, log, "patch:route")
	assert.Less(t, indexOf(t, log, "alter:source:"+syncKey+"=false"), unfence)
	assert.Less(t, unfence, indexOf(t, log, "alter:source:"+syncKey+"=true"))
	assert.Equal(t, "true", w.source.Configs[syncKey])
	assert.Equal(t, "true", w.target.Configs[syncKey])
	requireOffsetSyncInvariant(t, w, run, reconcile.OffsetSyncBaseline{Source: true, Target: true}, false)
}

func TestExecute_KcpManaged_PauseNeverConfirmedRollsBackAndRestores(t *testing.T) {
	res := planFixture()
	w, run := kcpManagedRun(t, res)
	w.target.StaleReads = 1 << 20

	err := run.orch.Execute(context.Background(), res, Policy{PollInterval: time.Millisecond, OffsetSyncConfirmTimeout: 20 * time.Millisecond})

	require.ErrorIs(t, err, ErrOffsetSyncNotPaused)
	assert.Empty(t, w.log.Filter("reverse:", "commit:"))
	requireOffsetSyncInvariant(t, w, run, reconcile.OffsetSyncBaseline{Source: true, Target: true}, false)
}
