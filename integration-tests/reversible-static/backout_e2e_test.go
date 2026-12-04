//go:build e2e

package reversiblestatic

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/confluentinc/kcp/integration-tests/e2ekit"
	"github.com/confluentinc/kcp/internal/services/migration/killpoint"
	"github.com/confluentinc/kcp/internal/services/migration/rs"
	"github.com/stretchr/testify/require"
)

// A back-out is a run whose writableOn is set back to the side the fenced route
// is still bound to, after a flip stopped part way. Reconcile never allows it a
// rollback, so any failure keeps the fence.

// interruptAfterSettled runs mani toward the destination and stops it after
// settled: the route still fenced on the source, every topic writable on the
// destination. It then waits for the source to mirror every topic again: a
// back-out sent before that is refused, as the link cannot reverse a topic
// whose way back is not ACTIVE yet.
func (e *env) interruptAfterSettled(t *testing.T, ctx context.Context, mani string) {
	t.Helper()
	out, err := e.Execute(t, "kcp-run-1-interrupted.log", mani, e2ekit.CancelAfter(rs.StateSettled), nil)
	e2ekit.RequireInterrupted(t, out, err)
	e.requireWorld(t, ctx, world{sourceSide, true, writableOnDest})
	e.awaitMirrorsBack(t)
}

// requireBackedOut asserts the reset's state again, with the seeds' offsets on
// the source untouched.
func (e *env) requireBackedOut(t *testing.T, ctx context.Context, seeds []seed) {
	t.Helper()
	e.requireWorld(t, ctx, world{sourceSide, false, sourceSide})
	e.requireSeedOffsets(t, sourceSide, seeds)
}

func TestBackOut_AfterSettled(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("backout-settled", 0)...)
	toDest, _ := e.writeManifest(t, "backout-settled", e.domains.Dest)
	e.interruptAfterSettled(t, ctx, toDest)

	toSource, backID := e.writeManifest(t, "backout-settled-back", e.domains.Source)
	out, err := e.Execute(t, "kcp-run-2-backout.log", toSource, nil, nil)
	migration.RequireCompleted(t, out, err, backID)
	e.requireBackedOut(t, ctx, seeds)
}

// TestBackOut_RightAfterReverseAccepted: a consumer in an in-scope group reads
// through the gateway; run 1 toward the destination stops right after its
// reverse-and-start is accepted. A back-out sent straight away is refused with
// the fence kept: a topic is still reversing, or the group is still a member on
// the source until its session times out (the fence cut its heartbeats; it is
// killed so it cannot rejoin once a later run unfences). Once both clear, a
// re-run backs out.
func TestBackOut_RightAfterReverseAccepted(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("backout-early", 0)...)
	group := seeds[1].group
	dir := e.WorkDir(t)
	// The default session timeout, not GatewayConsumerProps' shorter one: run 2
	// must plan while the reversal or the membership is still in flight.
	props := filepath.Join(dir, "gateway-tls.properties")
	require.NoError(t, os.WriteFile(props, []byte(e2ekit.GatewayTLSProps(gatewayTruststore)), 0o600))
	c := e2ekit.StartConsumer(t, dir, e.gatewayBootstrap, props, "classic", group, e.topic(3), "gateway", false)
	e.kafka(sourceSide).WaitGroupState(t, group, "Stable", 1, 2*time.Minute)
	toDest, _ := e.writeManifest(t, "backout-early", e.domains.Dest)

	out, err := e.Execute(t, "kcp-run-1-interrupted.log", toDest, e2ekit.CancelAfter(killpoint.AfterReverseAccepted), nil)
	c.Kill(t)
	e2ekit.RequireInterrupted(t, out, err)
	e.requireRoute(t, ctx, sourceSide, true)

	toSource, backID := e.writeManifest(t, "backout-early-back", e.domains.Source)
	out, err = e.Execute(t, "kcp-run-2-refused.log", toSource, nil, nil)
	require.Error(t, err, "a back-out sent while the flip is still settling must be refused")
	require.Contains(t, out, "reconcile plan refused")
	e.requireWorld(t, ctx, world{sourceSide, true, reversing})

	e.pollRows(t, e.everyTopic(func(s, d string) bool { return writableOn(destSide, s, d) }),
		"run 1's reversal must settle on the destination")
	e.kafka(sourceSide).WaitGroupState(t, group, "Empty", 0, 2*time.Minute)

	out, err = e.Execute(t, "kcp-run-3-backout.log", toSource, nil, nil)
	migration.RequireCompleted(t, out, err, backID)
	// The consumer committed seeds[1]'s group past its seed while it ran.
	e.requireBackedOut(t, ctx, seeds[:1])
}

// TestBackOut_FailureKeepsFence: a back-out failing at verify_fence keeps the
// fence and reverses nothing; a plain re-run completes it.
func TestBackOut_FailureKeepsFence(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("backout-fail", 0)...)
	toDest, _ := e.writeManifest(t, "backout-fail", e.domains.Dest)
	e.interruptAfterSettled(t, ctx, toDest)

	toSource, backID := e.writeManifest(t, "backout-fail-back", e.domains.Source)
	out, err := e.Execute(t, "kcp-run-2-fails.log", toSource, e2ekit.FailAt(rs.EventVerifyFence), nil)
	requireFailedAt(t, out, err, rs.EventVerifyFence)
	require.Contains(t, out, rs.RollbackForbiddenReason)
	e.requireWorld(t, ctx, world{sourceSide, true, destSide})

	out, err = e.Execute(t, "kcp-run-3-backout.log", toSource, nil, nil)
	migration.RequireCompleted(t, out, err, backID)
	e.requireBackedOut(t, ctx, seeds)
}
