//go:build e2e

package reversiblestatic

import (
	"context"
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/services/migration/killpoint"
	"github.com/confluentinc/kcp/internal/services/migration/rs"
	"github.com/stretchr/testify/require"
)

// A back-out is a run whose writableOn is set back to the side the fenced route
// is still bound to, after a flip stopped part way. It reverses the topics back
// on that side's copy of the link and lifts the fence onto the same domain.
// Reconcile never allows it a rollback, so any failure keeps the fence.

const (
	backOutLine     = "Back-out: the route stays on %s; the switch only removes kcp's fence"
	switchedLine    = "Route switched to %s and fence removed"
	planRefusedLine = "reconcile plan refused"
)

// clusterLabel is how kcp names side's cluster in its output.
func (e *env) clusterLabel(side string) string {
	if side == sourceSide {
		return fmt.Sprintf("the source cluster (%s)", e.sourceClusterID)
	}
	return fmt.Sprintf("the target cluster (%s)", e.destClusterID)
}

// interruptAfterSettled runs mani toward the destination and stops it after
// settled: the route still fenced on the source, every topic writable on the
// destination.
func (e *env) interruptAfterSettled(t *testing.T, ctx context.Context, mani string, seeds []seed) {
	t.Helper()
	out, err := e.execute(t, "kcp-run-1-interrupted.log", mani, cancelAfter(rs.StateSettled), nil)
	e.snapshot(t, ctx, "after-interrupt", "AFTER the interrupt at settled (expect fenced on the source, every topic writable on the destination)", seeds)
	requireInterrupted(t, out, err)
	e.requireFenced(t, ctx, e.domains.Source, "interrupted after the reversal settled")
	e.requireWritableOn(t, destSide, e.linkTopics()...)
}

// requireBackedOut asserts a completed back-out: it reversed every topic on the
// source copy, lifted the fence onto the source domain without a rollback, and
// left the reset's state.
func (e *env) requireBackedOut(t *testing.T, ctx context.Context, out string, seeds []seed) {
	t.Helper()
	require.Contains(t, out, fmt.Sprintf(backOutLine, e.domains.Source))
	require.Contains(t, out, fmt.Sprintf(acceptedLine, len(e.linkTopics()))+e.clusterLabel(sourceSide))
	require.Contains(t, out, fmt.Sprintf(switchedLine, e.domains.Source))
	require.NotContains(t, out, unfencedLine, "a back-out lifts the fence with its switch, never a rollback")
	require.NotContains(t, out, "the fence was removed", "a back-out must not roll back")
	e.requireStaticOn(t, ctx, e.domains.Source, "after the back-out")
	e.requireWritableOn(t, sourceSide, e.linkTopics()...)
	e.requireSeedOffsets(t, sourceSide, seeds)
}

// TestBackOut_AfterSettled: run 1 toward the destination stops after the
// reversal settled. Run 2, with writableOn back on the source, reverses every
// topic back on the source copy and unfences onto the source domain, with no
// rollback: the reset's state again.
func TestBackOut_AfterSettled(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("backout-settled", 0)...)
	toDest, _ := e.writeManifest(t, "backout-settled", e.domains.Dest)
	e.snapshot(t, ctx, "before", "BEFORE (expect the route static on the source, every topic writable on the source)", seeds)
	e.interruptAfterSettled(t, ctx, toDest, seeds)

	toSource, backID := e.writeManifest(t, "backout-settled-back", e.domains.Source)
	out, err := e.execute(t, "kcp-run-2-backout.log", toSource, nil, nil)
	e.snapshot(t, ctx, "after", "AFTER the back-out (expect the route static on the source and unfenced, every topic writable on the source)", seeds)
	requireCompleted(t, out, err, backID)
	e.requireBackedOut(t, ctx, out, seeds)
	t.Logf("\nRESULT: after a flip stopped at settled, the back-out reversed every topic home and unfenced onto the source.")
}

// backOutRefusal is either reason reconcile gives a back-out sent while the
// flip's reversal is still settling: a topic still reversing toward the
// destination, or the route's own group still a member on the source until its
// session times out.
func (e *env) backOutRefusal(group string) *regexp.Regexp {
	return regexp.MustCompile(
		`is mid-reversal toward ` + regexp.QuoteMeta(e.clusterLabel(destSide)) + `, the mirror side` +
			`|consumer group\(s\) [^\n]*` + regexp.QuoteMeta(group) + `[^\n]* have members on ` +
			regexp.QuoteMeta(e.clusterLabel(sourceSide)) + `, the side being entered[^\n]*session timeout`)
}

// TestBackOut_RightAfterReverseAccepted: a consumer in an in-scope group reads
// through the gateway. Run 1 toward the destination stops right after its
// reverse-and-start is accepted. The fence cuts the consumer's heartbeats, so
// its membership on the source lasts one session timeout from the fence; the
// test kills it so it cannot rejoin once a later run unfences. Run 2, a
// back-out sent straight away, is refused with the fence kept: a topic is
// still reversing, or the group is still a member on the source. Reconcile
// refuses an in-flight reversal rather than waiting on it. Once the rows settle
// and the session has timed out, run 3 completes the back-out.
func TestBackOut_RightAfterReverseAccepted(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	topics := e.linkTopics()
	seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("backout-early", 0)...)
	group := seeds[1].group
	dir := e.workDir(t)
	c := e.startConsoleConsumer(t, dir, "gateway", e.gatewayBootstrap, e.gatewayClientConfig(t, dir), group, e.topic(3))
	e.waitGroupState(t, sourceSide, group, "Stable", 2*time.Minute)
	toDest, _ := e.writeManifest(t, "backout-early", e.domains.Dest)
	e.snapshot(t, ctx, "before", "BEFORE (expect the route static on the source, every topic writable on the source, the consumer's group Stable on the source)", seeds)

	out, err := e.execute(t, "kcp-run-1-interrupted.log", toDest, cancelAfter(killpoint.AfterReverseAccepted), nil)
	c.kill(t)
	requireInterrupted(t, out, err)
	require.Contains(t, out, fmt.Sprintf(acceptedLine, len(topics)))
	require.Contains(t, out, rs.PastLineRemediation(e.domains.Source))
	e.requireFenced(t, ctx, e.domains.Source, "interrupted past the line")

	toSource, backID := e.writeManifest(t, "backout-early-back", e.domains.Source)
	out, err = e.execute(t, "kcp-run-2-refused.log", toSource, nil, nil)
	src, dst := e.snapshot(t, ctx, "after-refusal", "AFTER the refused back-out (expect fenced on the source, every topic reversing or reversed onto the destination)", seeds)
	require.Error(t, err, "a back-out sent while the flip is still settling must be refused")
	require.Contains(t, out, planRefusedLine)
	require.Regexp(t, e.backOutRefusal(group), out, "the refusal must name the in-flight reversal or the group still on the source")
	// Rows only move forward, so a topic still pending after run 2 was pending
	// when run 2 planned.
	for _, tp := range topics {
		if pending(rowOf(src, tp)) || pending(rowOf(dst, tp)) {
			require.Containsf(t, out, tp+" is mid-reversal toward "+e.clusterLabel(destSide),
				"%s was still reversing after run 2 (source row %s, destination row %s), so run 2 must refuse it as mid-reversal, not wait on it", tp, rowOf(src, tp), rowOf(dst, tp))
		}
	}
	require.NotRegexp(t, `reverse-and-start accepted for \d+ topics`, out, "a refused back-out must not reverse anything")
	require.NotContains(t, out, unfencedLine, "a refused back-out must not unfence")
	e.requireFenced(t, ctx, e.domains.Source, "a refused back-out keeps the fence")
	e.requireReversingOrReversedOnto(t, destSide, topics...)

	e.pollRows(t, ctx, func(src, dst map[string]string) bool {
		for _, tp := range topics {
			if !writableOn(destSide, rowOf(src, tp), rowOf(dst, tp)) {
				return false
			}
		}
		return true
	}, "run 1's reversal must settle on the destination")
	e.waitGroupState(t, sourceSide, group, "Empty", 2*time.Minute)

	out, err = e.execute(t, "kcp-run-3-backout.log", toSource, nil, nil)
	e.snapshot(t, ctx, "after", "AFTER the back-out (expect the route static on the source and unfenced, every topic writable on the source)", seeds[:1])
	requireCompleted(t, out, err, backID)
	// The consumer committed seeds[1]'s group past its seed while it ran.
	e.requireBackedOut(t, ctx, out, seeds[:1])
	t.Logf("\nRESULT: a back-out sent right after the reverse-and-start was refused with the fence kept; once the reversal settled and the session timed out, a re-run backed out.")
}

// TestBackOut_FailureKeepsFence: after run 1 stops at settled, a back-out that
// fails at verify_fence keeps the fence, as reconcile forbids a back-out's
// rollback, and reverses nothing. A plain re-run completes the back-out.
func TestBackOut_FailureKeepsFence(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("backout-fail", 0)...)
	toDest, _ := e.writeManifest(t, "backout-fail", e.domains.Dest)
	e.snapshot(t, ctx, "before", "BEFORE (expect the route static on the source, every topic writable on the source)", seeds)
	e.interruptAfterSettled(t, ctx, toDest, seeds)

	toSource, backID := e.writeManifest(t, "backout-fail-back", e.domains.Source)
	out, err := e.execute(t, "kcp-run-2-fails.log", toSource, failAt(rs.EventVerifyFence), nil)
	e.snapshot(t, ctx, "after-failure", "AFTER the failed back-out (expect fenced on the source, every topic writable on the destination)", seeds)
	requireHookFailedAt(t, out, err, rs.EventVerifyFence)
	require.Contains(t, out, fmt.Sprintf(backOutLine, e.domains.Source))
	require.Contains(t, out, "Verifying fence failed — keeping the fence: "+rs.RollbackForbiddenReason)
	require.NotContains(t, out, unfencedLine, "a back-out's failure must not unfence")
	require.NotRegexp(t, `reverse-and-start accepted for \d+ topics`, out, "a run failing at verify_fence must not reverse anything")
	e.requireFenced(t, ctx, e.domains.Source, "a failed back-out keeps the fence")
	e.requireWritableOn(t, destSide, e.linkTopics()...)

	out, err = e.execute(t, "kcp-run-3-backout.log", toSource, nil, nil)
	e.snapshot(t, ctx, "after", "AFTER the re-run (expect the route static on the source and unfenced, every topic writable on the source)", seeds)
	requireCompleted(t, out, err, backID)
	e.requireBackedOut(t, ctx, out, seeds)
	t.Logf("\nRESULT: a back-out failing at verify_fence kept the fence and reversed nothing, and a plain re-run backed out.")
}
