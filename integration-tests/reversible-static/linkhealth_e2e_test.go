//go:build e2e

package reversiblestatic

import (
	"context"
	"testing"
	"time"

	"github.com/confluentinc/kcp/integration-tests/e2ekit"
	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/rs"
	"github.com/stretchr/testify/require"
)

// unresolvableBootstrap breaks a copy of the link within seconds: the copy
// reports link_error=UNRESOLVABLE_BOOTSTRAP_ERROR and its ACTIVE mirrors read
// LINK_FAILED. A wrong password would take availability.check.ms x
// availability.check.consecutive.failure.threshold (5 min by default) to show.
const unresolvableBootstrap = "nowhere.invalid:9092"

// linkErrorTimeout bounds a wait for a copy's link_error to change.
const linkErrorTimeout = time.Minute

// breakLink points side's copy of the link at a host that never resolves and
// waits until the copy reports a link_error. The returned repair puts the copy's
// bootstrap back and waits until it reports no error and no mirror on it reads
// as cut off; it also runs when the test ends.
func (e *env) breakLink(t *testing.T, side string) (repair func()) {
	t.Helper()
	was := e.linkConfigs(t, side)[manifestBootstrapConfig]
	require.NotEmptyf(t, was, "the %s copy must report its bootstrap.servers", side)
	e.alterLink(t, side, unresolvableBootstrap)
	repaired := false
	repair = func() {
		if repaired {
			return
		}
		repaired = true
		e.alterLink(t, side, was)
		e.awaitLinkError(t, side, reconcile.LinkHealthy, "the repaired copy must report no link_error")
		e.pollRows(t, func(src, dst map[string]string) bool {
			rows := src
			if side == destSide {
				rows = dst
			}
			for _, s := range rows {
				if s == clusterlink.MirrorStatusLinkFailed || s == clusterlink.MirrorStatusSourceUnavailable {
					return false
				}
			}
			return true
		}, "no mirror on the repaired copy may still read as cut off")
	}
	t.Cleanup(repair)
	e.awaitLinkError(t, side, func(s string) bool { return !reconcile.LinkHealthy(s) }, "the broken copy must report a link_error")
	return repair
}

const manifestBootstrapConfig = "bootstrap.servers"

func (e *env) alterLink(t *testing.T, side, bootstrap string) {
	t.Helper()
	require.NoErrorf(t, e.linkSvc.AlterConfigs(t.Context(), e.linkConfig(side), []clusterlink.ConfigAlteration{
		{Name: manifestBootstrapConfig, Value: bootstrap, Operation: clusterlink.OperationSet},
	}), "set bootstrap.servers on the %s copy", side)
}

func (e *env) awaitLinkError(t *testing.T, side string, ok func(linkError string) bool, what string) {
	t.Helper()
	var last string
	require.Eventuallyf(t, func() bool {
		l, err := e.linkSvc.GetClusterLink(context.Background(), e.linkConfig(side))
		if err != nil {
			return false
		}
		last = l.LinkError
		return ok(l.LinkError)
	}, linkErrorTimeout, 2*time.Second, "%s (%s copy, last link_error %q)", what, side, last)
}

// failAtSwitch leaves the route fenced on the source with every topic writable
// on the destination and an ACTIVE mirror on the source: a forward run whose
// only work left is the switch.
func (e *env) failAtSwitch(t *testing.T, ctx context.Context, mani string) {
	t.Helper()
	out, err := e.Execute(t, "kcp-run-1-fail-at-switch.log", mani, e2ekit.FailAt(rs.EventSwitch), nil)
	requireFailedAt(t, out, err, rs.EventSwitch)
	e.requireWorld(t, ctx, world{sourceSide, true, writableOnDest})
	e.awaitMirrorsBack(t)
}

// TestLinkHealth_SwitchOnlyRerunWithTheEnteredSidesCopyBroken: run 1 fails at
// its switch, then the destination's copy of the link breaks. Its rows stay
// STOPPED, so the topics are still writable where the route points, and the
// re-run switches and unfences with a warning instead of keeping every client
// fenced until the link is repaired.
func TestLinkHealth_SwitchOnlyRerunWithTheEnteredSidesCopyBroken(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	before := e.snapshotLink(t)
	seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("lh-entered", 0)...)
	mani, id := e.writeManifest(t, "lh-entered", e.domains.Dest)
	e.failAtSwitch(t, ctx, mani)

	repair := e.breakLink(t, destSide)
	out, err := e.Execute(t, "kcp-run-2-rerun-link-broken.log", mani, nil, nil)
	migration.RequireCompleted(t, out, err, id)
	require.Contains(t, out, "the target copy of the link reports link_error=UNRESOLVABLE_BOOTSTRAP_ERROR", "the broken copy is a warning")
	e.requireRoute(t, ctx, destSide, false)

	repair()
	e.requireEndState(t, ctx, seeds)
	e.requireLinkAsBefore(t, before, "after the repair")
}

// TestLinkHealth_SwitchOnlyRerunWithTheMirrorSidesCopyBroken: run 1 fails at
// its switch, then the source's copy of the link, which holds the mirrors,
// breaks and its rows read LINK_FAILED. They are still read-only mirrors and
// the topics are writable on the destination, so the re-run switches and
// unfences; only its watch for the mirrors back fails, at once, saying clients
// are not affected. After the repair a re-run has nothing left to do.
func TestLinkHealth_SwitchOnlyRerunWithTheMirrorSidesCopyBroken(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	before := e.snapshotLink(t)
	seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("lh-mirror", 0)...)
	mani, id := e.writeManifest(t, "lh-mirror", e.domains.Dest)
	e.failAtSwitch(t, ctx, mani)

	repair := e.breakLink(t, sourceSide)
	e.pollRows(t, e.everyTopic(func(s, d string) bool {
		return s == clusterlink.MirrorStatusLinkFailed && d == clusterlink.MirrorStatusStopped
	}), "the source copy's mirrors must read LINK_FAILED")

	out, err := e.Execute(t, "kcp-run-2-rerun-link-broken.log", mani, nil, nil)
	requireFailedAt(t, out, err, rs.EventAwaitMirrors)
	require.Contains(t, out, rs.MirrorsUnconfirmedWarning(e.domains.Dest))
	require.Contains(t, out, clusterlink.MirrorStatusLinkFailed, "the watch names what the mirrors read")
	e.requireRoute(t, ctx, destSide, false)

	repair()
	e.awaitMirrorsBack(t)
	out, err = e.Execute(t, "kcp-run-3-after-repair.log", mani, nil, nil)
	migration.RequireNothingToDo(t, out, err, id)
	e.requireEndState(t, ctx, seeds)
	e.requireLinkAsBefore(t, before, "after the repair")
}

// TestLinkHealth_LinkBreaksBeforeReverseRollsBack: held after fence_verified,
// the destination's copy of the link breaks. The run reads both copies before
// its first reverse-and-start, sends none, and rolls back: reverse-and-start
// on a broken copy leaves the topics half-reversed, which neither side can
// finish. Once the link is repaired a re-run completes.
func TestLinkHealth_LinkBreaksBeforeReverseRollsBack(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	before := e.snapshotLink(t)
	seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("lh-before-reverse", 0)...)
	mani, id := e.writeManifest(t, "lh-before-reverse", e.domains.Dest)

	var repair func()
	out, err := e.ExecuteHeld(t, "kcp-run-1-held-then-link-broken.log", mani, rs.StateFenceVerified, func() {
		repair = e.breakLink(t, destSide)
	})
	requireFailedAt(t, out, err, rs.EventReverse)
	require.Contains(t, out, "kcp sent no reverse-and-start")
	require.NotContains(t, out, "Reverse-and-start accepted")
	e.requireRoute(t, ctx, sourceSide, false)

	repair()
	e.requireWorld(t, ctx, world{sourceSide, false, sourceSide})
	e.requireLinkAsBefore(t, before, "after the rollback")
	out, err = e.Execute(t, "kcp-run-2-rerun.log", mani, nil, nil)
	migration.RequireCompleted(t, out, err, id)
	e.requireEndState(t, ctx, seeds)
}
