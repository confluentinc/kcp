package rs

import (
	"context"
	"errors"
	"testing"

	"github.com/IBM/sarama"
	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/killpoint"
	"github.com/confluentinc/kcp/internal/services/migration/rs/rstest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// kcpManagedRun is kcpCopying with both copies syncing and the fresh plan behind the fence naming g1 and g2 in
// scope.
func kcpManagedRun(t *testing.T, res *migplan.Result) (*world, *testRun) {
	t.Helper()
	w := kcpCopying()
	w.source.Configs, w.target.Configs = syncConfigs(true), syncConfigs(true)
	w.plan = rstest.Fresh(res)
	w.plan.Reversal.InScopeGroups = []string{"g1", "g2"}
	return w, newRun(t, w, w.gateway())
}

func indexOf(t *testing.T, entries []string, want string) int {
	t.Helper()
	for i, e := range entries {
		if e == want {
			return i
		}
	}
	t.Fatalf("%q not in %q", want, entries)
	return -1
}

func indexOfPrefix(t *testing.T, entries []string, prefix string) int {
	t.Helper()
	for i, e := range entries {
		if len(e) >= len(prefix) && e[:len(prefix)] == prefix {
			return i
		}
	}
	t.Fatalf("no entry starting %q in %q", prefix, entries)
	return -1
}

func TestExecute_NoBaseline_CopiesWithoutTouchingTheLinkConfig(t *testing.T) {
	res := planFixture()
	w := kcpCopying()
	w.offsetSync = nil
	w.source.Configs, w.target.Configs = syncConfigs(false), syncConfigs(false)
	w.plan = rstest.Fresh(res)
	w.plan.Reversal.InScopeGroups = []string{"g1", "g2"}
	run := newRun(t, w, w.gateway())
	require.NoError(t, run.execute(context.Background(), res))
	assert.Equal(t, StateMirrored, run.state())
	assert.Empty(t, w.log.Filter("configs:", "alter:"))
	assert.ElementsMatch(t, []string{"commit:target:g1:a:0=10,b:0=20", "commit:target:g2:a:0=11,b:0=21"}, w.log.Filter("commit:"))
	assert.Contains(t, run.out.String(), "Offset-sync pause not requested — nothing to pause")
	assert.Contains(t, run.out.String(), "Offset-sync pause not requested — nothing to restore")
}

func TestExecute_KcpManaged_HappyPath(t *testing.T) {
	res := planFixture()
	w, run := kcpManagedRun(t, res)
	require.NoError(t, run.execute(context.Background(), res))
	assert.Equal(t, StateMirrored, run.state())

	log := w.log.Entries()
	fence := indexOf(t, log, "patch:fence")
	pauseSrc := indexOf(t, log, "alter:source:"+syncKey+"=false")
	pauseTgt := indexOf(t, log, "alter:target:"+syncKey+"=false")
	gather := indexOf(t, log, "gather")
	commit := indexOfPrefix(t, log, "commit:target:")
	reverse := indexOf(t, log, "reverse:target:a,b")
	switched := indexOf(t, log, "patch:route")
	restoreSrc := indexOf(t, log, "alter:source:"+syncKey+"=true")
	restoreTgt := indexOf(t, log, "alter:target:"+syncKey+"=true")
	mirrors := indexOfPrefix(t, log, "mirrors:")
	assert.Less(t, fence, pauseSrc)
	assert.Less(t, pauseTgt, gather)
	assert.Less(t, gather, commit)
	assert.Less(t, commit, reverse)
	assert.Less(t, switched, restoreSrc)
	assert.Less(t, restoreTgt, mirrors)
	assertInOrder(t, run.out.String(),
		"Fencing route...",
		"Pausing consumer offset sync...",
		"Verifying fence...",
		"Copying consumer offsets...",
		"Reversing mirror topics...",
		"Switching route...",
		"Restoring consumer offset sync...",
		"Confirming the mirrors back",
	)
}

func TestExecute_KcpManaged_LiveMembersRollsBackAndRestores(t *testing.T) {
	res := planFixture()
	w, run := kcpManagedRun(t, res)
	w.targetGroups.commitErr = map[string]error{"g2": sarama.ErrUnknownMemberId}

	err := run.execute(context.Background(), res)

	require.ErrorContains(t, err, "consumer group g2 has live members")
	assert.Equal(t, StateInitialized, run.state())
	assert.Empty(t, w.log.Filter("reverse:"))
	log := w.log.Entries()
	unfence := indexOf(t, log, "patch:route")
	assert.Less(t, unfence, indexOf(t, log, "alter:source:"+syncKey+"=true"))
	assert.Less(t, unfence, indexOf(t, log, "alter:target:"+syncKey+"=true"))
}

func TestExecute_KcpManaged_RerunFencedAtStart(t *testing.T) {
	w := kcpCopying()
	res := fencedAtStart(w)
	w.plan.Reversal.InScopeGroups = []string{"g1", "g2"}
	w.source.Configs, w.target.Configs = syncConfigs(false), syncConfigs(false)
	run := newRun(t, w, w.gateway())

	require.NoError(t, run.execute(context.Background(), res))

	assert.Equal(t, StateMirrored, run.state())
	assert.Equal(t, []string{"alter:source:" + syncKey + "=true", "alter:target:" + syncKey + "=true"}, w.log.Filter("alter:"),
		"nothing to pause; both restored at the end")
	assert.Len(t, w.log.Filter("commit:target:"), 2)
}

func TestExecute_KcpManaged_RestoreOnly(t *testing.T) {
	w := kcpCopying()
	w.target.Configs, w.source.Configs = syncConfigs(false), syncConfigs(true)
	res := &migplan.Result{Mode: reconcile.ModeReversibleStatic, Reversal: &reconcile.Reversal{
		Sides:             reconcile.Sides{Writable: reconcile.SideTarget, Mirror: reconcile.SideSource, WritableDomain: "cc", MirrorDomain: "cp", Bound: reconcile.SideTarget},
		RestoreOffsetSync: []reconcile.Side{reconcile.SideTarget},
	}}
	run := newRun(t, w, w.gateway())

	require.NoError(t, run.execute(context.Background(), res))

	assert.Equal(t, StateOffsetSyncRestored, run.state())
	assert.Equal(t, []string{"alter:target:" + syncKey + "=true"}, w.log.Filter("alter:"))
	assert.Empty(t, w.log.Filter("patch:", "list:", "mirrors:"))
}

func TestExecute_KcpManaged_SettlingOnlyRestoresFirst(t *testing.T) {
	w := kcpCopying()
	w.source.Configs, w.target.Configs = syncConfigs(false), syncConfigs(false)
	run := newRun(t, w, w.gateway())

	require.NoError(t, run.execute(context.Background(), settlingOnly(w)))

	assert.Equal(t, StateMirrored, run.state())
	log := w.log.Entries()
	assert.Less(t, indexOf(t, log, "alter:target:"+syncKey+"=true"), indexOfPrefix(t, log, "mirrors:"))
	assert.Empty(t, w.log.Filter("patch:"))
}

func TestHandleStepFailure_RestoreFailedSaysRouteIsSwitched(t *testing.T) {
	res := planFixture()
	w, run := kcpManagedRun(t, res)
	run.a.deps.SourceLink.Client = &failSecondAlter{Link: w.source}

	err := run.execute(context.Background(), res)

	require.Error(t, err)
	assert.Equal(t, StateSwitched, run.state())
	assert.Contains(t, run.out.String(), OffsetSyncRestoreWarning("cc"))
	assert.Equal(t, "Clients are not affected: the route is switched to cc and unfenced. consumer.offset.sync.enable is not back to its declared value on every copy of the link; re-run the same command, or set it by hand", OffsetSyncRestoreWarning("cc"))
	assert.Len(t, w.log.Filter("patch:"), 2, "fence and switch only: no unfence")
}

func TestHandleStepFailure_EarlierRunsFenceRestoresSync(t *testing.T) {
	t.Setenv(killpoint.FailEnvVar, EventFence)
	w := kcpCopying()
	res := fencedAtStart(w)
	w.source.Configs, w.target.Configs = syncConfigs(false), syncConfigs(false)
	run := newRun(t, w, w.gateway())

	require.Error(t, run.execute(context.Background(), res))

	log := w.log.Entries()
	unfence := indexOf(t, log, "patch:route")
	assert.Less(t, unfence, indexOf(t, log, "alter:source:"+syncKey+"=true"))
	assert.Less(t, unfence, indexOf(t, log, "alter:target:"+syncKey+"=true"))
}

// failSecondAlter fails every AlterConfigs after the first, so the pause lands and the restore fails.
type failSecondAlter struct {
	*rstest.Link
	calls int
}

func (f *failSecondAlter) AlterConfigs(ctx context.Context, cfg clusterlink.Config, alterations []clusterlink.ConfigAlteration) error {
	f.calls++
	if f.calls > 1 {
		f.Log.Record("alter:source:" + alterations[0].Name + "=" + alterations[0].Value)
		return errors.New("rest unavailable")
	}
	return f.Link.AlterConfigs(ctx, cfg, alterations)
}

func TestHandleStepFailure_UnconfirmedFenceRemovalRestoresSync(t *testing.T) {
	w := kcpCopying()
	w.source.Configs, w.target.Configs = syncConfigs(false), syncConfigs(false)
	gw := w.gateway()
	failingAccept(gw, 1)
	run := newRun(t, w, gw)

	require.Error(t, run.execute(context.Background(), planFixture()))

	log := w.log.Entries()
	unfence := indexOf(t, log, "patch:route")
	assert.Less(t, unfence, indexOf(t, log, "alter:source:"+syncKey+"=true"))
	assert.Less(t, unfence, indexOf(t, log, "alter:target:"+syncKey+"=true"))
}
