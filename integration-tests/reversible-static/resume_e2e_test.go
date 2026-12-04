//go:build e2e

package reversiblestatic

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/confluentinc/kcp/internal/services/migration/killpoint"
	"github.com/confluentinc/kcp/internal/services/migration/rs"
	"github.com/stretchr/testify/require"
)

// Lines the rs state machine prints that the resume, rollback and batching
// tests assert on (internal/services/migration/rs).
const (
	fenceAppliedLine    = "Fenced gateway CR applied (every topic on the route blocked)"
	unfencedLine        = "Unfenced gateway CR applied"
	earlierFenceLine    = "Route already carries kcp's fence from an earlier run"
	nothingToReverse    = "Nothing left to reverse"
	nothingReversing    = "Nothing reversing; skipping the settle wait"
	acceptedLine        = "Reverse-and-start accepted for %d topics on "
	batchSettledLine    = "%d topic(s) settled writable on "
	batchWaitingLine    = "Waiting for the current batch of %d topic(s) to settle..."
	sendingReverseDebug = "sending reverse-and-start"
)

// reverseBatchOf2 sends the four link topics in two reverse-and-start batches.
var reverseBatchOf2 = []string{"--reverse-batch-size", "2"}

// requireReversingOrReversedOnto asserts every topic has left the side it was
// writable on: its rows are mid-reversal toward side, or it is already writable
// there.
func (e *env) requireReversingOrReversedOnto(t *testing.T, side string, topics ...string) {
	t.Helper()
	other := sourceSide
	if side == sourceSide {
		other = destSide
	}
	ctx := context.Background()
	src, dst := e.rows(t, ctx, sourceSide), e.rows(t, ctx, destSide)
	for _, tp := range topics {
		s, d := rowOf(src, tp), rowOf(dst, tp)
		require.Falsef(t, writableOn(other, s, d), "%s must no longer be writable on the %s; source row %s, destination row %s", tp, other, s, d)
		require.Truef(t, writableOn(side, s, d) || pending(s) || pending(d),
			"%s must be reversing toward or writable on the %s; source row %s, destination row %s", tp, side, s, d)
	}
}

// requireResumedTopics asserts run 2's plan lists every topic as one an earlier
// run already reversed: still reversing (awaiting reversal) or settled (switch).
func requireResumedTopics(t *testing.T, out string, topics []string) {
	t.Helper()
	for _, tp := range topics {
		require.Truef(t, resumedTopic(out, tp), "%s must read awaiting reversal or switch (resume)", tp)
	}
}

func resumedTopic(out, tp string) bool {
	return awaitingTopic(tp).MatchString(out) || switchOnlyTopic(tp).MatchString(out)
}

func awaitingTopic(tp string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^\s+~\s+` + regexp.QuoteMeta(tp) + `\s+awaiting reversal$`)
}

func switchOnlyTopic(tp string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^\s+→\s+` + regexp.QuoteMeta(tp) + `\s+switch \(resume\)$`)
}

// requireEndState asserts the baseline's end state for a forward flip: the
// route static on the destination and unfenced, every topic writable on the
// destination, and the seeds' offsets carried there.
func (e *env) requireEndState(t *testing.T, ctx context.Context, seeds []seed, why string) {
	t.Helper()
	e.requireStaticOn(t, ctx, e.domains.Dest, why)
	e.requireWritableOn(t, destSide, e.linkTopics()...)
	e.requireOffsetsCarried(t, destSide, sourceSide, seeds)
}

// resumeCase is one kill point: the state (or checkpoint) run 1 stops after,
// what the world must look like then, and what run 2's output must show
// besides completing.
type resumeCase struct {
	state     string
	afterRun1 func(t *testing.T, ctx context.Context, e *env, out string)
	run2Shows []string
	// resumed: run 2's plan lists every topic as already reversing or reversed,
	// and it sends no reverse-and-start.
	resumed     bool
	nothingToDo bool
}

// runResumeCase: reset, seed, run 1 toward the destination interrupted at
// c.state (non-zero exit), record and check the live world, run 2 with no seam,
// then the baseline's end state.
func runResumeCase(t *testing.T, name string, c resumeCase) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	topics := e.linkTopics()
	seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("resume-"+name, 0)...)
	mani, id := e.writeManifest(t, "resume-"+name, e.domains.Dest)
	e.snapshot(t, ctx, "before", "BEFORE (expect the route static on the source, every topic writable on the source)", seeds)

	out, err := e.execute(t, "kcp-run-1-interrupted.log", mani, cancelAfter(c.state), nil)
	e.snapshot(t, ctx, "after-interrupt", "AFTER the interrupt at "+c.state, seeds)
	requireInterrupted(t, out, err)
	c.afterRun1(t, ctx, e, out)

	specBefore := e.readSpec(t, ctx)
	out, err = e.execute(t, "kcp-run-2-resume.log", mani, nil, nil)
	e.snapshot(t, ctx, "after-resume", "AFTER the resume (expect the route static on the destination, every topic writable on the destination)", seeds)
	if c.nothingToDo {
		requireNothingToDo(t, out, err, id)
		require.Equal(t, specBefore, e.readSpec(t, ctx), "a nothing-to-do run must not touch the gateway CR")
	} else {
		requireCompleted(t, out, err, id)
	}
	for _, want := range c.run2Shows {
		require.Contains(t, out, want)
	}
	if c.resumed {
		requireResumedTopics(t, out, topics)
		require.NotRegexp(t, `Reverse-and-start accepted for \d+ topics`, out, "run 2 must not reverse anything again")
	}
	e.requireEndState(t, ctx, seeds, "after the resume")
	t.Logf("\nRESULT: interrupted after %s, the re-run finished the migration with the baseline's end state.", c.state)
}

// untouched: the run stopped before its fence step.
func untouched(t *testing.T, ctx context.Context, e *env, _ string) {
	e.requireStaticOn(t, ctx, e.domains.Source, "interrupted before the fence step")
	e.requireWritableOn(t, sourceSide, e.linkTopics()...)
}

// fencedUntouched: the run fenced the route and reversed nothing.
func fencedUntouched(t *testing.T, ctx context.Context, e *env, _ string) {
	e.requireFenced(t, ctx, e.domains.Source, "interrupted after the fence, before the reversal")
	e.requireWritableOn(t, sourceSide, e.linkTopics()...)
}

// fencedReversing: the run fenced the route and its reverse-and-start was
// accepted; the reversal may or may not have settled yet.
func fencedReversing(t *testing.T, ctx context.Context, e *env, _ string) {
	e.requireFenced(t, ctx, e.domains.Source, "interrupted past the line")
	e.requireReversingOrReversedOnto(t, destSide, e.linkTopics()...)
}

func TestResume_AfterInitialized(t *testing.T) {
	runResumeCase(t, "initialized", resumeCase{
		state:     rs.StateInitialized,
		afterRun1: untouched,
		run2Shows: []string{fenceAppliedLine, fmt.Sprintf(acceptedLine, 4)},
	})
}

func TestResume_AfterLagsOK(t *testing.T) {
	runResumeCase(t, "lags-ok", resumeCase{
		state:     rs.StateLagsOK,
		afterRun1: untouched,
		run2Shows: []string{fenceAppliedLine, fmt.Sprintf(acceptedLine, 4)},
	})
}

func TestResume_AfterFenced(t *testing.T) {
	runResumeCase(t, "fenced", resumeCase{
		state:     rs.StateFenced,
		afterRun1: fencedUntouched,
		run2Shows: []string{earlierFenceLine, fmt.Sprintf(acceptedLine, 4)},
	})
}

func TestResume_AfterFenceVerified(t *testing.T) {
	runResumeCase(t, "fence-verified", resumeCase{
		state:     rs.StateFenceVerified,
		afterRun1: fencedUntouched,
		run2Shows: []string{earlierFenceLine, fmt.Sprintf(acceptedLine, 4)},
	})
}

// The kill point fires inside the reverse step, past the line: run 1 keeps the
// fence and says why.
func TestResume_AfterReverseAccepted(t *testing.T) {
	runResumeCase(t, "reverse-accepted", resumeCase{
		state: killpoint.AfterReverseAccepted,
		afterRun1: func(t *testing.T, ctx context.Context, e *env, out string) {
			require.Contains(t, out, fmt.Sprintf(acceptedLine, 4))
			require.Contains(t, out, rs.PastLineRemediation(e.domains.Source))
			require.NotContains(t, out, unfencedLine, "past the line the run must not unfence")
			fencedReversing(t, ctx, e, out)
		},
		run2Shows: []string{earlierFenceLine, nothingToReverse},
		resumed:   true,
	})
}

func TestResume_AfterReversed(t *testing.T) {
	runResumeCase(t, "reversed", resumeCase{
		state:     rs.StateReversed,
		afterRun1: fencedReversing,
		run2Shows: []string{earlierFenceLine, nothingToReverse},
		resumed:   true,
	})
}

// Settled means every topic is writable on the destination: run 2 has nothing
// to reverse or wait for, and only switches.
func TestResume_AfterSettled(t *testing.T) {
	runResumeCase(t, "settled", resumeCase{
		state: rs.StateSettled,
		afterRun1: func(t *testing.T, ctx context.Context, e *env, _ string) {
			e.requireFenced(t, ctx, e.domains.Source, "interrupted after the reversal settled")
			e.requireWritableOn(t, destSide, e.linkTopics()...)
		},
		run2Shows: []string{earlierFenceLine, nothingToReverse, nothingReversing},
		resumed:   true,
	})
}

func TestResume_AfterSwitched(t *testing.T) {
	runResumeCase(t, "switched", resumeCase{
		state: rs.StateSwitched,
		afterRun1: func(t *testing.T, ctx context.Context, e *env, _ string) {
			e.requireStaticOn(t, ctx, e.domains.Dest, "interrupted after the switch")
			e.requireWritableOn(t, destSide, e.linkTopics()...)
		},
		nothingToDo: true,
	})
}

// requireTwoBatches asserts a batched run of the four link topics sent two
// reverse-and-start requests of 2 topics, and waited for the first batch to
// settle before it sent the second.
func requireTwoBatches(t *testing.T, out string) {
	t.Helper()
	accepted, settled := fmt.Sprintf(acceptedLine, 2), fmt.Sprintf(batchSettledLine, 2)
	require.Equalf(t, 2, strings.Count(out, accepted), "two batches of 2 topics must be accepted")
	require.Equalf(t, 2, strings.Count(out, settled), "each batch must be confirmed settled")
	require.NotContains(t, out, fmt.Sprintf(acceptedLine, 4), "a batched run must not reverse every topic in one request")
	firstAccepted := strings.Index(out, accepted)
	firstSettled := strings.Index(out, settled)
	secondAccepted := firstAccepted + len(accepted) + strings.Index(out[firstAccepted+len(accepted):], accepted)
	require.Lessf(t, firstAccepted, firstSettled, "the first batch must be accepted before it settles")
	require.Lessf(t, firstSettled, secondAccepted, "the first batch must settle before the second is sent")
}

// TestReversible_Batched: with --reverse-batch-size 2 a forward flip and a flip
// back each reverse the four topics in two batches, the second sent only once
// the first settled.
func TestReversible_Batched(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	topics := e.linkTopics()
	seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("batched", 0)...)
	toDest, id := e.writeManifest(t, "batched", e.domains.Dest)
	e.snapshot(t, ctx, "before", "BEFORE (expect the route static on the source, every topic writable on the source)", seeds)

	out, err := e.execute(t, "kcp-run-1-forward.log", toDest, nil, reverseBatchOf2)
	e.snapshot(t, ctx, "after-forward", "AFTER the batched forward flip (expect the route static on the destination, every topic writable on the destination)", seeds)
	requireCompleted(t, out, err, id)
	requireTwoBatches(t, out)
	e.requireEndState(t, ctx, seeds, "after the batched forward flip")

	toSource, backID := e.writeManifest(t, "batched-back", e.domains.Source)
	out, err = e.execute(t, "kcp-run-2-back.log", toSource, nil, reverseBatchOf2)
	e.snapshot(t, ctx, "after", "AFTER the batched flip back (expect the route static on the source, every topic writable on the source)", nil)
	requireCompleted(t, out, err, backID)
	requireTwoBatches(t, out)
	e.requireStaticOn(t, ctx, e.domains.Source, "after the batched flip back")
	e.requireWritableOn(t, sourceSide, topics...)
	t.Logf("\nRESULT: each flip reversed the topics in two batches of 2, the second sent after the first settled.")
}

// interruptMidBatch runs a batched migration toward the destination that stops
// at the kill point after its first batch of 2 is accepted, and checks the world
// it leaves: fenced, the first batch reversing or reversed, the second batch
// still writable on the source.
func (e *env) interruptMidBatch(t *testing.T, ctx context.Context, mani string) (first, second []string) {
	t.Helper()
	topics := e.linkTopics()
	first, second = topics[:2], topics[2:]
	out, err := e.execute(t, "kcp-run-1-interrupted.log", mani, cancelAfter(killpoint.AfterReverseAccepted), reverseBatchOf2)
	e.snapshot(t, ctx, "after-interrupt", "AFTER the interrupt after the first batch (expect fenced, the first 2 topics reversing, the other 2 writable on the source)", nil)
	requireInterrupted(t, out, err)
	require.Equal(t, 1, strings.Count(out, fmt.Sprintf(acceptedLine, 2)), "run 1 must stop after its first batch")
	require.Contains(t, out, rs.PastLineRemediation(e.domains.Source))
	require.NotContains(t, out, unfencedLine, "past the line the run must not unfence")
	e.requireFenced(t, ctx, e.domains.Source, "interrupted after the first batch")
	e.requireReversingOrReversedOnto(t, destSide, first...)
	e.requireWritableOn(t, sourceSide, second...)
	return first, second
}

// TestResume_MidBatch: run 1 stops after its first batch is accepted. Run 2
// (debug output on, to see what it sends) completes: it treats the first batch
// as already sent, waits for it to settle, and sends one request, for the other
// 2 topics only. It skips when the first batch settled before run 2 planned, as
// there is then nothing in flight to wait for.
func TestResume_MidBatch(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	mani, id := e.writeManifest(t, "mid-batch", e.domains.Dest)
	e.snapshot(t, ctx, "before", "BEFORE (expect the route static on the source, every topic writable on the source)", nil)
	first, second := e.interruptMidBatch(t, ctx, mani)

	out, err := e.execute(t, "kcp-run-2-resume.log", mani, nil, append([]string{"--verbose"}, reverseBatchOf2...))
	e.snapshot(t, ctx, "after-resume", "AFTER the resume (expect the route static on the destination, every topic writable on the destination)", nil)
	requireCompleted(t, out, err, id)
	requireResumedTopics(t, out, first)
	for _, tp := range second {
		require.Regexpf(t, regexp.MustCompile(`(?m)^\s+\+\s+`+regexp.QuoteMeta(tp)+`\s+ready$`), out, "%s must read ready", tp)
	}
	accepted := fmt.Sprintf(acceptedLine, 2)
	require.Equal(t, 1, strings.Count(out, accepted), "run 2 must send one batch: the second")
	require.Equal(t, 1, strings.Count(out, sendingReverseDebug), "run 2 must send exactly one reverse-and-start")
	sent := regexp.MustCompile(regexp.QuoteMeta(sendingReverseDebug) + `.*topics=\[([^\]]*)\]`).FindStringSubmatch(out)
	require.NotNilf(t, sent, "run 2's debug output must name the topics it sent")
	require.Equal(t, second, strings.Fields(sent[1]), "run 2's one request must carry the second batch only")
	for _, tp := range first {
		require.NotContainsf(t, strings.Fields(sent[1]), tp, "run 2 must not resend %s from the first batch", tp)
	}

	var awaiting []string
	for _, tp := range first {
		if awaitingTopic(tp).MatchString(out) {
			awaiting = append(awaiting, tp)
			continue
		}
		require.Regexpf(t, switchOnlyTopic(tp), out, "%s must read awaiting reversal or switch (resume)", tp)
	}
	if len(awaiting) == 0 {
		e.requireEndState(t, ctx, nil, "after the mid-batch resume")
		t.Skipf("first batch settled before run 2 planned; the batch wait was not exercised")
	}

	// The waiting line prints only when a poll finds the batch unsettled, which
	// depends on how far it got before run 2 checked, so it is reported, not
	// required. The settled line is the ordering proof.
	settledAt := strings.Index(out, fmt.Sprintf(batchSettledLine, len(awaiting)))
	require.GreaterOrEqualf(t, settledAt, 0, "run 2 must confirm %v settled", awaiting)
	require.Lessf(t, settledAt, strings.Index(out, accepted), "run 2 must confirm %v settled before it sends the second batch", awaiting)
	if waitedAt := strings.Index(out, fmt.Sprintf(batchWaitingLine, len(awaiting))); waitedAt >= 0 {
		require.Lessf(t, waitedAt, settledAt, "run 2 must wait for %v before it confirms them settled", awaiting)
		t.Logf("run 2 polled %v at least once before they settled", awaiting)
	} else {
		t.Logf("run 2 found %v settled on its first batch check; no waiting line", awaiting)
	}

	e.requireEndState(t, ctx, nil, "after the mid-batch resume")
	t.Logf("\nRESULT: interrupted after the first batch, the re-run waited for %v to settle, sent only the second batch and finished the migration.", awaiting)
}

// TestResume_MidBatchFailAtVerifyFenceKeepsFence: after run 1 stops past its
// first batch, a run 2 failing at verify_fence keeps the fence: reconcile
// forbids a rollback because topics were already reversing or reversed at its
// start. Run 3 completes.
func TestResume_MidBatchFailAtVerifyFenceKeepsFence(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	mani, id := e.writeManifest(t, "mid-batch-verify", e.domains.Dest)
	e.snapshot(t, ctx, "before", "BEFORE (expect the route static on the source, every topic writable on the source)", nil)
	first, second := e.interruptMidBatch(t, ctx, mani)

	out, err := e.execute(t, "kcp-run-2-fails.log", mani, failAt(rs.EventVerifyFence), reverseBatchOf2)
	e.snapshot(t, ctx, "after-failure", "AFTER run 2's failure (expect fenced, the first 2 topics reversed, the other 2 writable on the source)", nil)
	requireFailedAt(t, out, err, rs.EventVerifyFence)
	require.Contains(t, out, killpoint.FailEnvVar+"="+rs.EventVerifyFence, "the failure must be the hook's")
	require.Contains(t, out, "Verifying fence failed — keeping the fence: "+rs.RollbackForbiddenReason)
	require.NotContains(t, out, unfencedLine, "a forbidden rollback must not unfence")
	require.NotRegexp(t, `Reverse-and-start accepted for \d+ topics`, out, "a run failing at verify_fence must not reverse anything")
	e.requireFenced(t, ctx, e.domains.Source, "a forbidden rollback keeps the fence")
	e.requireReversingOrReversedOnto(t, destSide, first...)
	e.requireWritableOn(t, sourceSide, second...)

	out, err = e.execute(t, "kcp-run-3-rerun.log", mani, nil, reverseBatchOf2)
	requireCompleted(t, out, err, id)
	require.Equal(t, 1, strings.Count(out, fmt.Sprintf(acceptedLine, 2)), "run 3 must send only the second batch")
	e.requireEndState(t, ctx, nil, "after run 3")
	t.Logf("\nRESULT: with topics already reversing at its start, a run failing at verify_fence kept the fence, and run 3 finished the migration.")
}
