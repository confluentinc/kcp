package rs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// settlingOnly is a rerun after a switch onto cc, with cp still becoming a mirror of a and b: the route is
// unfenced on cc and only the wait for the mirrors back is left.
func settlingOnly() *migplan.Result {
	res := planFixture()
	res.RollbackAllowed = false
	res.Reversal.Sides.Bound, res.Reversal.Sides.Moving = reconcile.SideTarget, false
	res.Reversal.Reverse, res.Reversal.MirrorSettling = nil, []string{"a", "b"}
	return res
}

// mirrorsPending answers the mirror check with pending still waiting, until it has been asked `times` times.
func mirrorsPending(times int, pending ...string) func(context.Context, reconcile.Side, []string) (reconcile.Report, []string, error) {
	calls := 0
	return func(context.Context, reconcile.Side, []string) (reconcile.Report, []string, error) {
		calls++
		if calls > times {
			return reconcile.Report{}, nil, nil
		}
		return refusal(reconcile.RsMirrorsActiveCheckName, "not yet"), pending, nil
	}
}

func refusal(name, detail string) reconcile.Report {
	return reconcile.Report{Preconditions: []reconcile.PreconditionResult{{Name: name, Detail: detail}}}
}

func TestAwaitMirrors_WaitsUnfencedUntilActive(t *testing.T) {
	w := newWorld()
	w.mirrors = mirrorsPending(2, "a")
	run := newRun(t, w, w.gateway())

	require.NoError(t, run.execute(context.Background(), planFixture()))

	assert.Equal(t, StateMirrored, run.state())
	assert.Equal(t, []string{"patch:route", "mirrors:target:a,b", "mirrors:target:a,b", "mirrors:target:a,b"},
		w.log.Filter("patch:route", "mirrors:"), "the watch only reads, after the switch")
	assertInOrder(t, run.out.String(),
		"[OK] Route switched to cc and fence removed",
		"[OK] Clients are migrated: every topic is writable on the target cluster (lkc-tgt), and the gateway routes clients to cc",
		"↳ Waiting up to 10m0s for the link to make every topic an ACTIVE mirror on the source cluster (src-id). This only restores the way back; clients are not affected",
		"↳ 1 of 2 topics are ACTIVE mirrors on the source cluster (src-id)",
		"[OK] All 2 topic(s) are ACTIVE mirrors on the source cluster (src-id): the link can reverse them back",
		"Reversible static migration complete!",
	)
}

func TestAwaitMirrors_Failures(t *testing.T) {
	readErr := errors.New("connection reset")
	tests := []struct {
		name    string
		mirrors func(context.Context, reconcile.Side, []string) (reconcile.Report, []string, error)
		wantErr []string
	}{
		{
			name:    "the deadline passes with mirrors still pending",
			mirrors: mirrorsPending(1<<30, "a"),
			wantErr: []string{
				"failed during confirming the mirrors back (post-migration; clients are not affected): the mirrors back could not be confirmed ACTIVE within 20ms",
				"The migration itself is complete: every topic is writable on the target cluster (lkc-tgt) and the gateway routes clients to cc",
				"But 1 topic(s) are not ACTIVE mirrors on the source cluster (src-id) yet: a",
				`so moving back (writableOn "cp") would be refused`,
				"then re-run the same command to finish the check",
			},
		},
		{
			name: "every read fails until the deadline",
			mirrors: func(context.Context, reconcile.Side, []string) (reconcile.Report, []string, error) {
				return reconcile.Report{}, nil, readErr
			},
			wantErr: []string{"But kcp could not read the mirrors on the source cluster (src-id): connection reset"},
		},
		{
			name: "a refusal waiting cannot clear fails at once",
			mirrors: func(context.Context, reconcile.Side, []string) (reconcile.Report, []string, error) {
				return refusal("both copies of the link exist", "the source copy of the link rev-link was not found"), nil, nil
			},
			wantErr: []string{"the mirrors back could not be confirmed ACTIVE on the source cluster (src-id):", "the source copy of the link rev-link was not found"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld()
			w.mirrors = tt.mirrors
			run := newRun(t, w, w.gateway())

			err := run.orch.Execute(context.Background(), planFixture(), Policy{PollInterval: time.Millisecond, MirrorWatchTimeout: 20 * time.Millisecond})

			require.ErrorIs(t, err, ErrMirrorsNotConfirmed)
			for _, want := range tt.wantErr {
				assert.Contains(t, err.Error(), want)
			}
			assert.Equal(t, StateOffsetSyncRestored, run.state())
			assert.Equal(t, []string{"patch:fence", "patch:route"}, w.log.Filter("patch:"), "no gateway write after the switch")
			out := run.out.String()
			assert.Contains(t, out, "[WARN] "+mirrorsUnconfirmedWarning("cc"))
			assert.NotContains(t, out, "fence and does not undo it", "the route is unfenced: no fence talk")
			assert.NotContains(t, out, "Reversible static migration complete!")
		})
	}
}

// mirrorsStuck answers the mirror check with a refusing a, stuck with problem, for every poll in polls (1-based);
// any other poll has a merely pending, and once past the last stuck poll every mirror is ACTIVE.
func mirrorsStuck(problem string, polls ...int) (func(context.Context, reconcile.Side, []string) (reconcile.Report, []string, error), *int) {
	calls := 0
	return func(context.Context, reconcile.Side, []string) (reconcile.Report, []string, error) {
		calls++
		if calls > polls[len(polls)-1] {
			return reconcile.Report{}, nil, nil
		}
		report := refusal(reconcile.RsMirrorsActiveCheckName, problem)
		for _, p := range polls {
			if p == calls {
				report.Stuck = []reconcile.StuckTopic{{Topic: "a", Problem: problem}}
			}
		}
		return report, []string{"a"}, nil
	}, &calls
}

func TestAwaitMirrors_ConfirmedStuckTopicFailsAtOnce(t *testing.T) {
	const problem = "a is not confirmed as mirrored back from the target cluster (lkc-tgt) (target copy ACTIVE, source copy ACTIVE): it is writable on both clusters; someone promoted or failed it over, so the link no longer gives a way back"
	w := newWorld()
	mirrors, calls := mirrorsStuck(problem, 1, 2, 3)
	w.mirrors = mirrors
	run := newRun(t, w, w.gateway())

	err := run.orch.Execute(context.Background(), planFixture(), Policy{PollInterval: time.Millisecond, MirrorWatchTimeout: time.Hour})

	require.ErrorIs(t, err, ErrMirrorsNotConfirmed)
	assert.Equal(t, 2, *calls, "fails once two polls agree, without waiting for the deadline")
	for _, want := range []string{
		"the mirrors back could not be confirmed ACTIVE on the source cluster (src-id)",
		"The migration itself is complete: every topic is writable on the target cluster (lkc-tgt) and the gateway routes clients to cc",
		"the link is not making 1 topic(s) ACTIVE mirrors on the source cluster (src-id), and waiting will not change that:\n" + problem,
		`so moving back (writableOn "cp") would be refused`,
		"then re-run the same command to finish the check",
	} {
		assert.Contains(t, err.Error(), want)
	}
	assert.NotContains(t, err.Error(), "within")
	assert.Equal(t, StateOffsetSyncRestored, run.state())
	assert.Contains(t, run.out.String(), "[WARN] "+mirrorsUnconfirmedWarning("cc"))
}

// One poll can pair rows from two moments, so a topic stuck on a single poll is not a reason to stop.
func TestAwaitMirrors_StuckOnOnePollKeepsWaiting(t *testing.T) {
	w := newWorld()
	mirrors, calls := mirrorsStuck("a is not confirmed as mirrored back: it is writable on both clusters", 1, 3)
	w.mirrors = mirrors
	run := newRun(t, w, w.gateway())

	require.NoError(t, run.execute(context.Background(), planFixture()))
	assert.Equal(t, StateMirrored, run.state())
	assert.Equal(t, 4, *calls)
}

// A read failing after a pending poll must not report that poll's topics as the state at the deadline.
func TestAwaitMirrors_DeadlineAfterReadErrorsNamesTheReadError(t *testing.T) {
	w := newWorld()
	calls := 0
	w.mirrors = func(context.Context, reconcile.Side, []string) (reconcile.Report, []string, error) {
		if calls++; calls == 1 {
			return refusal(reconcile.RsMirrorsActiveCheckName, "not yet"), []string{"a"}, nil
		}
		return reconcile.Report{}, nil, errors.New("connection reset")
	}
	run := newRun(t, w, w.gateway())

	err := run.orch.Execute(context.Background(), planFixture(), Policy{PollInterval: time.Millisecond, MirrorWatchTimeout: 20 * time.Millisecond})

	require.ErrorIs(t, err, ErrMirrorsNotConfirmed)
	assert.Contains(t, err.Error(), "But kcp could not read the mirrors on the source cluster (src-id): connection reset")
	assert.NotContains(t, err.Error(), "not ACTIVE mirrors on the source cluster (src-id) yet")
}

func TestAwaitMirrors_ReadErrorsAreRetried(t *testing.T) {
	w := newWorld()
	calls := 0
	w.mirrors = func(context.Context, reconcile.Side, []string) (reconcile.Report, []string, error) {
		if calls++; calls == 1 {
			return reconcile.Report{}, nil, errors.New("connection reset")
		}
		return reconcile.Report{}, nil, nil
	}
	run := newRun(t, w, w.gateway())

	require.NoError(t, run.execute(context.Background(), planFixture()))
	assert.Equal(t, StateMirrored, run.state())
	assert.Equal(t, 2, calls)
}

func TestAwaitMirrors_CancelledSaysClientsAreFine(t *testing.T) {
	w := newWorld()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w.mirrors = func(context.Context, reconcile.Side, []string) (reconcile.Report, []string, error) {
		cancel()
		return refusal(reconcile.RsMirrorsActiveCheckName, "not yet"), []string{"a"}, nil
	}
	run := newRun(t, w, w.gateway())

	err := run.execute(ctx, planFixture())

	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, StateOffsetSyncRestored, run.state())
	assert.Contains(t, run.out.String(), "[WARN] "+mirrorsUnconfirmedWarning("cc"))
	assert.NotContains(t, run.out.String(), "keeping the fence")
}

// A rerun that finds the route already switched runs only the watch: no lag wait, fence, reversal or switch.
func TestExecute_SettlingOnlyRunsOnlyTheWatch(t *testing.T) {
	w := newWorld()
	w.mirrors = mirrorsPending(1, "a")
	res := settlingOnly()
	run := newRun(t, w, w.gateway())

	require.NoError(t, run.execute(context.Background(), res))

	assert.Equal(t, StateMirrored, run.state())
	assert.Equal(t, []string{"mirrors:target:a,b", "mirrors:target:a,b"}, w.log.Entries(), "no gateway or link write")
	out := run.out.String()
	assertInOrder(t, out,
		"Initializing reversible static migration...",
		"Confirming the mirrors back (post-migration; clients are not affected)...",
		"[OK] Clients are migrated: every topic is writable on the target cluster (lkc-tgt), and the gateway routes clients to cc",
		"[OK] All 2 topic(s) are ACTIVE mirrors on the source cluster (src-id): the link can reverse them back",
		"Reversible static migration complete!",
	)
	for _, skipped := range []string{"Waiting for mirror lag...", "Fencing route...", "Switching route..."} {
		assert.NotContains(t, out, skipped)
	}
}
