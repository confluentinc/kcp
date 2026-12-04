//go:build e2e

package reversiblestatic

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/confluentinc/kcp/integration-tests/e2ekit"
	"github.com/confluentinc/kcp/internal/services/migration/killpoint"
	"github.com/confluentinc/kcp/internal/services/migration/rs"
	"github.com/stretchr/testify/require"
)

const acceptedLine = "Reverse-and-start accepted for %d topics on "

// reverseBatchOf2 sends the four link topics in two reverse-and-start batches.
var reverseBatchOf2 = []string{"--reverse-batch-size", "2"}

// TestResume_After stops run 1 toward the destination after each stop point,
// checks the world it leaves, and re-runs: run 2 reverses only what run 1 did
// not and ends in the baseline's end state.
func TestResume_After(t *testing.T) {
	for _, c := range []struct {
		stop        string
		afterRun1   world
		run2Accepts int // reverse-and-start requests run 2 sends
	}{
		{rs.StateLagsOK, world{sourceSide, false, sourceSide}, 1},
		{rs.StateFenceVerified, world{sourceSide, true, sourceSide}, 1},
		{killpoint.AfterReverseAccepted, world{sourceSide, true, reversing}, 0},
		{rs.StateSettled, world{sourceSide, true, writableOnDest}, 0},
		{rs.StateSwitched, world{destSide, false, writableOnDest}, 0},
	} {
		t.Run(c.stop, func(t *testing.T) {
			e := newEnv(t)
			ctx := context.Background()
			e.reset(t, ctx)
			name := "resume-" + strings.ReplaceAll(c.stop, "_", "-")
			seeds := e.seedGroups(t, sourceSide, e.defaultSeeds(name, 0)...)
			mani, id := e.writeManifest(t, name, e.domains.Dest)

			out, err := e.Execute(t, "kcp-run-1-interrupted.log", mani, e2ekit.CancelAfter(c.stop), nil)
			e2ekit.RequireInterrupted(t, out, err)
			e.requireWorld(t, ctx, c.afterRun1)

			out, err = e.Execute(t, "kcp-run-2-resume.log", mani, nil, nil)
			switch {
			case c.stop != rs.StateSwitched:
				migration.RequireCompleted(t, out, err, id)
			case strings.Contains(out, "Only the wait for the mirrors back"):
				// Run 1 stopped before its mirrors back were ACTIVE: run 2 only waits for them.
				migration.RequireCompleted(t, out, err, id)
				require.NotContains(t, out, "Fencing route...", "a switched route is not fenced again")
			default:
				migration.RequireNothingToDo(t, out, err, id)
			}
			require.Equal(t, c.run2Accepts, strings.Count(out, "Reverse-and-start accepted for"), "reverse-and-start requests sent by run 2")
			e.requireEndState(t, ctx, seeds)
		})
	}
}

// TestReversible_Batched: with --reverse-batch-size 2 a forward flip and a flip
// back each reverse the four topics in two batches.
func TestReversible_Batched(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("batched", 0)...)
	toDest, id := e.writeManifest(t, "batched", e.domains.Dest)

	out, err := e.Execute(t, "kcp-run-1-forward.log", toDest, nil, nil, reverseBatchOf2...)
	migration.RequireCompleted(t, out, err, id)
	require.Equal(t, 2, strings.Count(out, fmt.Sprintf(acceptedLine, 2)), "two batches of 2 topics must be accepted")
	e.requireEndState(t, ctx, seeds)

	toSource, backID := e.writeManifest(t, "batched-back", e.domains.Source)
	out, err = e.Execute(t, "kcp-run-2-back.log", toSource, nil, nil, reverseBatchOf2...)
	migration.RequireCompleted(t, out, err, backID)
	require.Equal(t, 2, strings.Count(out, fmt.Sprintf(acceptedLine, 2)), "two batches of 2 topics must be accepted")
	e.requireWorld(t, ctx, world{sourceSide, false, sourceSide})
}

// TestResume_MidBatch: run 1 stops after its first batch of 2 is accepted; run
// 2 sends one batch, the other 2 topics, and finishes.
func TestResume_MidBatch(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	topics := e.linkTopics()
	mani, id := e.writeManifest(t, "mid-batch", e.domains.Dest)

	out, err := e.Execute(t, "kcp-run-1-interrupted.log", mani, e2ekit.CancelAfter(killpoint.AfterReverseAccepted), nil, reverseBatchOf2...)
	e2ekit.RequireInterrupted(t, out, err)
	require.Equal(t, 1, strings.Count(out, fmt.Sprintf(acceptedLine, 2)), "run 1 must stop after its first batch")
	e.requireRoute(t, ctx, sourceSide, true)
	e.requireReversingOntoDest(t, topics[:2]...)
	e.requireWritableOn(t, sourceSide, topics[2:]...)

	out, err = e.Execute(t, "kcp-run-2-resume.log", mani, nil, nil, reverseBatchOf2...)
	migration.RequireCompleted(t, out, err, id)
	require.Equal(t, 1, strings.Count(out, "Reverse-and-start accepted for"), "run 2 must send one request")
	require.Equal(t, 1, strings.Count(out, fmt.Sprintf(acceptedLine, 2)), "run 2's one request must carry the second batch of 2")
	e.requireEndState(t, ctx, nil)
}
