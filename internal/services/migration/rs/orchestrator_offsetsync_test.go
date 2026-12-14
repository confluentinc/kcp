package rs

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/killpoint"
	"github.com/confluentinc/kcp/internal/services/migration/rs/rstest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pausing is newWorld with consumerOffsetSync.pause declared and both copies declared enabled.
func pausing() *world {
	w := newWorld()
	w.offsetSync = &reconcile.OffsetSyncBaseline{Source: true, Target: true}
	return w
}

// pausingRun is pausing with both copies syncing and the re-gather behind the fence finding res's run.
func pausingRun(t *testing.T, res *migplan.Result) (*world, *testRun) {
	t.Helper()
	w := pausing()
	w.source.Configs, w.target.Configs = syncConfigs(true), syncConfigs(true)
	w.plan = rstest.Fresh(res)
	return w, newRun(t, w, w.gateway())
}

func pausingRunWith(t *testing.T, baseline reconcile.OffsetSyncBaseline) (*world, *testRun) {
	t.Helper()
	w, run := pausingRun(t, planFixture())
	run.a.deps.Input.OffsetSync = &baseline
	return w, run
}

func indexOf(t *testing.T, entries []string, want string) int {
	t.Helper()
	i := slices.Index(entries, want)
	require.GreaterOrEqualf(t, i, 0, "%q not in %q", want, entries)
	return i
}

func indexOfPrefix(t *testing.T, entries []string, prefix string) int {
	t.Helper()
	i := slices.IndexFunc(entries, func(e string) bool { return strings.HasPrefix(e, prefix) })
	require.GreaterOrEqualf(t, i, 0, "no entry starting %q in %q", prefix, entries)
	return i
}

func TestExecute_NoPause_NeverTouchesTheLinkConfig(t *testing.T) {
	res := planFixture()
	w := newWorld()
	w.source.Configs, w.target.Configs = syncConfigs(true), syncConfigs(true)
	w.plan = rstest.Fresh(res)
	run := newRun(t, w, w.gateway())

	require.NoError(t, run.execute(context.Background(), res))

	assert.Equal(t, StateMirrored, run.state())
	assert.Empty(t, w.log.Filter("configs:", "alter:"))
	assert.Contains(t, run.out.String(), "Offset-sync pause not requested — nothing to pause")
	assert.Contains(t, run.out.String(), "Offset-sync pause not requested — nothing to restore")
}

func TestExecute_Pausing_HappyPath(t *testing.T) {
	res := planFixture()
	w, run := pausingRun(t, res)
	require.NoError(t, run.execute(context.Background(), res))
	assert.Equal(t, StateMirrored, run.state())

	log := w.log.Entries()
	fence := indexOf(t, log, "patch:fence")
	pauseSrc := indexOf(t, log, "alter:source:"+syncKey+"=false")
	pauseTgt := indexOf(t, log, "alter:target:"+syncKey+"=false")
	gather := indexOf(t, log, "gather")
	reverse := indexOf(t, log, "reverse:target:a,b")
	switched := indexOf(t, log, "patch:route")
	restoreSrc := indexOf(t, log, "alter:source:"+syncKey+"=true")
	restoreTgt := indexOf(t, log, "alter:target:"+syncKey+"=true")
	mirrors := indexOfPrefix(t, log, "mirrors:")
	assert.Less(t, fence, pauseSrc)
	assert.Less(t, pauseTgt, gather)
	assert.Less(t, gather, reverse)
	assert.Less(t, reverse, switched)
	assert.Less(t, switched, restoreSrc)
	assert.Less(t, restoreTgt, mirrors)
	assertInOrder(t, run.out.String(),
		"Fencing route...",
		"Pausing consumer offset sync...",
		"Verifying fence...",
		"Reversing mirror topics...",
		"Switching route...",
		"Restoring consumer offset sync...",
		"Confirming the mirrors back",
	)
}

func TestExecute_Pausing_RerunFencedAtStart(t *testing.T) {
	w := pausing()
	res := fencedAtStart(w)
	w.source.Configs, w.target.Configs = syncConfigs(false), syncConfigs(false)
	run := newRun(t, w, w.gateway())

	require.NoError(t, run.execute(context.Background(), res))

	assert.Equal(t, StateMirrored, run.state())
	assert.Equal(t, []string{"alter:source:" + syncKey + "=true", "alter:target:" + syncKey + "=true"}, w.log.Filter("alter:"),
		"nothing to pause; both restored at the end")
}

func TestExecute_Pausing_RestoreOnly(t *testing.T) {
	w := pausing()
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

func TestExecute_Pausing_SettlingOnlyRestoresFirst(t *testing.T) {
	w := pausing()
	w.source.Configs, w.target.Configs = syncConfigs(false), syncConfigs(false)
	run := newRun(t, w, w.gateway())

	require.NoError(t, run.execute(context.Background(), settlingOnly()))

	assert.Equal(t, StateMirrored, run.state())
	log := w.log.Entries()
	assert.Less(t, indexOf(t, log, "alter:target:"+syncKey+"=true"), indexOfPrefix(t, log, "mirrors:"))
	assert.Empty(t, w.log.Filter("patch:"))
}

func TestHandleStepFailure_RestoreFailedSaysRouteIsSwitched(t *testing.T) {
	res := planFixture()
	w, run := pausingRun(t, res)
	w.source.AlterErrs, w.source.AlterErr = []error{nil}, errors.New("rest unavailable")

	err := run.execute(context.Background(), res)

	require.Error(t, err)
	assert.Equal(t, StateSwitched, run.state())
	assert.Contains(t, run.out.String(), OffsetSyncRestoreWarning("cc"))
	assert.Equal(t, "Clients are not affected: the route is switched to cc and unfenced. consumer.offset.sync.enable is not back to its declared value on every copy of the link; re-run the same command, or set it by hand", OffsetSyncRestoreWarning("cc"))
	assert.Len(t, w.log.Filter("patch:"), 2, "fence and switch only: no unfence")
}

func TestHandleStepFailure_EarlierRunsFenceRestoresSync(t *testing.T) {
	t.Setenv(killpoint.FailEnvVar, EventFence)
	w := pausing()
	res := fencedAtStart(w)
	w.source.Configs, w.target.Configs = syncConfigs(false), syncConfigs(false)
	run := newRun(t, w, w.gateway())

	require.Error(t, run.execute(context.Background(), res))

	log := w.log.Entries()
	unfence := indexOf(t, log, "patch:route")
	assert.Less(t, unfence, indexOf(t, log, "alter:source:"+syncKey+"=true"))
	assert.Less(t, unfence, indexOf(t, log, "alter:target:"+syncKey+"=true"))
}

func TestHandleStepFailure_UnconfirmedFenceRemovalRestoresSync(t *testing.T) {
	w := pausing()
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

func TestExecute_DrainCancelledLeavesSyncOn(t *testing.T) {
	res := planFixture()
	w, run := pausingRun(t, res)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	run.a.reporter.out = cancelOn{w: run.out, line: "Draining consumer offset sync", cancel: cancel}

	err := run.orch.Execute(ctx, res, Policy{PollInterval: time.Millisecond, ConsumerOffsetSyncDrainDuration: time.Hour})

	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, w.log.Filter("alter:"), "the drain was cut short before the pause")
	assert.Equal(t, StateFenced, run.state())
	assert.Equal(t, []string{"patch:fence"}, w.log.Filter("patch:"), "a cancelled run keeps the fence for the re-run")
	assert.Contains(t, run.out.String(), cancelledKeepsFence)
}

// cancelOn cancels the run as the reporter announces line, so the cancel lands inside the step that prints it.
type cancelOn struct {
	w      io.Writer
	line   string
	cancel context.CancelFunc
}

func (c cancelOn) Write(p []byte) (int, error) {
	if strings.Contains(string(p), c.line) {
		c.cancel()
	}
	return c.w.Write(p)
}

func TestExecute_Pausing_RerunWithSyncAlreadyOffSkipsTheDrain(t *testing.T) {
	w := pausing()
	res := fencedAtStart(w)
	w.source.Configs, w.target.Configs = syncConfigs(false), syncConfigs(false)
	run := newRun(t, w, w.gateway())

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, run.orch.Execute(ctx, res, Policy{PollInterval: time.Millisecond, ConsumerOffsetSyncDrainDuration: time.Hour}),
		"an earlier run's pause left nothing to drain, so the fenced rerun must not wait it out")

	assert.Equal(t, StateMirrored, run.state())
	assert.Contains(t, run.out.String(), "Consumer offset sync is already off on the link's copy on")
	assert.Equal(t, []string{"alter:source:" + syncKey + "=true", "alter:target:" + syncKey + "=true"}, w.log.Filter("alter:"),
		"nothing to pause; both restored at the end")
}
