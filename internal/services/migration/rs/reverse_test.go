package rs

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/killpoint"
	"github.com/confluentinc/kcp/internal/services/migration/rs/rstest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// refusing refuses topic with msg in the first n requests that reverse (every one when n < 0) and accepts every
// other topic. A validate-only request is accepted whole.
func refusing(topic, msg string, n int) func(context.Context, []string, clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error) {
	requests := 0
	return func(_ context.Context, topics []string, o clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error) {
		if o.ValidateOnly {
			return rstest.AcceptAll(topics), nil
		}
		requests++
		var accepted []string
		refused := map[string]string{}
		for _, t := range topics {
			if t == topic && (n < 0 || requests <= n) {
				refused[t] = msg
			} else {
				accepted = append(accepted, t)
			}
		}
		return rstest.Answer(accepted, refused), nil
	}
}

func statusRows(status map[string]string) []clusterlink.MirrorTopic {
	out := make([]clusterlink.MirrorTopic, 0, len(status))
	for t, s := range status {
		out = append(out, clusterlink.MirrorTopic{MirrorTopicName: t, SourceTopicName: t, MirrorStatus: s})
	}
	return out
}

// inFlight is a, reversed by an earlier run and still settling, with b and c left to reverse.
func inFlight() *migplan.Result {
	res := rstest.Plan("a", "b", "c")
	res.AwaitStopped = []string{"a"}
	res.Reversal.AwaitStopped, res.Reversal.Reverse = []string{"a"}, []string{"b", "c"}
	return res
}

func TestReverse_MarksSubmittedAndPassesTheResendCheck(t *testing.T) {
	w := newWorld()
	run := newRun(t, w, w.gateway())
	run.at(t, planFixture())
	var submitted bool
	var resendErr error
	w.target.Reverse = func(ctx context.Context, topics []string, o clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error) {
		submitted = run.a.ReverseSubmitted()
		resendErr = o.BeforeResend(ctx)
		return rstest.AcceptAll(topics), nil
	}

	require.NoError(t, run.a.Reverse(context.Background(), run.config, testPolicy()))

	assert.True(t, submitted, "submitted is set before the request, so a lost answer still counts")
	assert.NoError(t, resendErr, "the resend check passes on the CR the run's own fence left")
	assert.Equal(t, []string{"verify-unchanged", "reverse:target:a,b", "verify-unchanged"}, w.log.Entries())
}

func TestReverse_Refusals(t *testing.T) {
	refusedEveryTime := refusing("b", "mirror topic is not in a reversible state", -1)
	answersOnlyA := func(context.Context, []string, clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error) {
		return rstest.Answer([]string{"a"}, nil), nil
	}
	reversing := clusterlink.MirrorStatusPendingSynchronize
	tests := []struct {
		name     string
		topics   []string
		reverse  func(context.Context, []string, clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error)
		status   map[string]string
		wantSent [][]string
		wantErr  string
		wantOnce []string
	}{
		{
			name:     "refused on every attempt fails after three",
			reverse:  refusedEveryTime,
			status:   map[string]string{"a": reversing, "b": clusterlink.MirrorStatusActive},
			wantSent: [][]string{{"a", "b"}, {"b"}, {"b"}},
			wantErr:  "topic b failed reverse-and-start after 3 attempts: mirror topic is not in a reversible state",
			wantOnce: []string{
				"[WARN] Topic b reverse-and-start error (attempt 1/3): mirror topic is not in a reversible state\n",
				"[WARN] Topic b reverse-and-start error (attempt 2/3): mirror topic is not in a reversible state\n",
				"[WARN] Topic b reverse-and-start error (attempt 3/3): mirror topic is not in a reversible state\n",
			},
		},
		{
			name:     "refused once, accepted on the retry",
			reverse:  refusing("b", "try again", 1),
			status:   map[string]string{"a": reversing, "b": clusterlink.MirrorStatusActive},
			wantSent: [][]string{{"a", "b"}, {"b"}},
		},
		{
			name:   "refused but already reversing counts as accepted",
			topics: []string{"a", "b", "c"},
			reverse: func(context.Context, []string, clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error) {
				return rstest.Answer(nil, map[string]string{"a": "busy", "b": "busy", "c": "busy"}), nil
			},
			status: map[string]string{
				"a": clusterlink.MirrorStatusPendingSynchronize,
				"b": clusterlink.MirrorStatusPendingStopped,
				"c": clusterlink.MirrorStatusStopped,
			},
			wantSent: [][]string{{"a", "b", "c"}},
		},
		{
			name:     "missing from the answer and still active is refused",
			reverse:  answersOnlyA,
			status:   map[string]string{"a": reversing, "b": clusterlink.MirrorStatusActive},
			wantSent: [][]string{{"a", "b"}, {"b"}, {"b"}},
			wantErr:  "topic b failed reverse-and-start after 3 attempts: no answer from the cluster",
		},
		{
			name:     "missing from the answer but already reversing is accepted",
			reverse:  answersOnlyA,
			status:   map[string]string{"a": reversing, "b": reversing},
			wantSent: [][]string{{"a", "b"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			topics := tt.topics
			if topics == nil {
				topics = []string{"a", "b"}
			}
			w := newWorld()
			run := newRun(t, w, w.gateway())
			run.at(t, rstest.Plan(topics...))
			w.target.Reverse = tt.reverse
			w.target.Lists = []rstest.ListResult{{Mirrors: statusRows(tt.status)}}

			err := run.a.Reverse(context.Background(), run.config, testPolicy())

			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tt.wantErr)
			}
			assert.Equal(t, tt.wantSent, w.target.Reversed())
			assert.True(t, run.a.ReverseSubmitted())
			for _, cfg := range w.target.ListCalls() {
				assert.Nil(t, cfg.Topics, "the re-read lists every row on the copy")
			}
			for _, line := range tt.wantOnce {
				assert.Equal(t, 1, strings.Count(run.out.String(), line), line)
			}
			log := w.log.Entries()
			for i, c := range log {
				if strings.HasPrefix(c, "reverse:") {
					require.Positive(t, i)
					assert.Equal(t, "verify-unchanged", log[i-1], "%s is not preceded by a gateway check", c)
				}
			}
		})
	}
}

func TestReverse_ErrorsAfterSubmit(t *testing.T) {
	ioErr := errors.New("503 service unavailable")
	tests := []struct {
		name    string
		edit    func(w *world)
		wantErr string
	}{
		{
			name: "the request fails",
			edit: func(w *world) {
				w.target.Reverse = func(context.Context, []string, clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error) {
					return nil, ioErr
				}
			},
			wantErr: "reverse-and-start on the target cluster (lkc-tgt): 503 service unavailable",
		},
		{
			name: "the status re-read after a refusal fails",
			edit: func(w *world) {
				w.target.Reverse = refusing("b", "busy", -1)
				w.target.Lists = []rstest.ListResult{{Err: ioErr}}
			},
			wantErr: "reading the mirror status on the target cluster (lkc-tgt) after reverse-and-start refused a topic: 503 service unavailable",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld()
			run := newRun(t, w, w.gateway())
			run.at(t, planFixture())
			tt.edit(w)

			err := run.a.Reverse(context.Background(), run.config, testPolicy())

			require.ErrorIs(t, err, ioErr)
			assert.EqualError(t, err, tt.wantErr)
			assert.Len(t, w.target.Reversed(), 1, "nothing is sent after the failure")
			assert.True(t, run.a.ReverseSubmitted())
		})
	}
}

func TestReverse_LeavesAnEarlierRunsReversalToTheSettleStep(t *testing.T) {
	w := newWorld()
	run := newRun(t, w, w.gateway())
	run.at(t, inFlight())

	require.NoError(t, run.a.Reverse(context.Background(), run.config, testPolicy()))

	assert.Equal(t, []string{"reverse:target:b,c"}, w.log.Filter("reverse:", "settled:", "unfence:"), "only the topics not yet reversing are sent, in one request")
}

func TestReverse_KillPointAfterAnAcceptedRequest(t *testing.T) {
	t.Setenv(killpoint.EnvVar, killpoint.AfterReverseAccepted)

	t.Run("the run stops before waiting for the reversal", func(t *testing.T) {
		w := newWorld()
		run := newRun(t, w, w.gateway())
		run.at(t, planFixture())

		err := run.a.Reverse(context.Background(), run.config, testPolicy())

		require.ErrorContains(t, err, killpoint.AfterReverseAccepted)
		assert.NotErrorIs(t, err, context.Canceled)
		assert.Equal(t, [][]string{{"a", "b"}}, w.target.Reversed())
		assert.Empty(t, w.log.Filter("settled:"))
	})
	t.Run("a request that accepted nothing does not fire it", func(t *testing.T) {
		w := newWorld()
		run := newRun(t, w, w.gateway())
		run.at(t, rstest.Plan("a"))
		w.target.Reverse = refusing("a", "try again", 1)

		require.ErrorContains(t, run.a.Reverse(context.Background(), run.config, testPolicy()), killpoint.AfterReverseAccepted)

		assert.Equal(t, [][]string{{"a"}, {"a"}}, w.target.Reversed())
	})
}

func TestAwaitSettled_PollsUntilSettled(t *testing.T) {
	w := newWorld()
	answers := []struct {
		report    reconcile.Report
		unsettled []string
	}{
		{notSettled("a", "b"), []string{"a", "b"}},
		{notSettled("b"), []string{"b"}},
		{},
	}
	w.settled = func(context.Context, reconcile.Side, []string) (reconcile.Report, []string, error) {
		next := answers[0]
		answers = answers[1:]
		return next.report, next.unsettled, nil
	}
	run := newRun(t, w, w.gateway())
	run.at(t, planFixture())

	require.NoError(t, run.a.AwaitSettled(context.Background(), run.config, testPolicy()))

	assert.Equal(t, []string{"settled:target:a,b", "settled:target:a,b", "settled:target:a,b"}, w.log.Entries())
	assert.Equal(t, "   ↳ 0 of 2 topics settled writable on the target cluster (lkc-tgt)\n"+
		"   ↳ 1 of 2 topics settled writable on the target cluster (lkc-tgt)\n"+
		"   ↳ 2 topic(s) settled writable on the target cluster (lkc-tgt)\n", run.out.String())
}

// A topic the link is not moving is named, with the check's reason, once two polls in a row agree on it, and only
// once per reason. A pairing seen on one poll only (the two copies are read one after the other) is not named.
func TestAwaitSettled_NamesAStuckTopicOnceTwoPollsAgree(t *testing.T) {
	row := func(s reconcile.RowStatus, raw string) reconcile.MirrorRow {
		return reconcile.MirrorRow{Status: s, Raw: raw}
	}
	var (
		stopped       = row(reconcile.RowStopped, "STOPPED")
		active        = row(reconcile.RowActive, "ACTIVE")
		paused        = row(reconcile.RowOther, "PAUSED")
		pendingStop   = row(reconcile.RowPendingStopped, "PENDING_STOPPED")
		pendingMirror = row(reconcile.RowPendingMirror, "PENDING_MIRROR")
	)
	type rows struct{ target, source reconcile.MirrorRow }
	polls := []map[string]rows{
		{"a": {pendingStop, pendingMirror}, "b": {pendingStop, active}},
		{"a": {stopped, paused}, "b": {pendingStop, pendingMirror}},
		{"a": {stopped, paused}, "b": {stopped, active}},
		{"a": {stopped, paused}, "b": {stopped, active}},
		{"a": {stopped, active}, "b": {stopped, active}},
	}
	w := newWorld()
	w.settled = func(_ context.Context, onto reconcile.Side, topics []string) (reconcile.Report, []string, error) {
		f := reversingOntoTarget(topics...)
		for tp, r := range polls[0] {
			f.TargetLink.Rows[tp], f.SourceLink.Rows[tp] = r.target, r.source
		}
		polls = polls[1:]
		report, unsettled := reconcile.CheckSettled(testInput(), onto, f, topics)
		return report, unsettled, nil
	}
	run := newRun(t, w, w.gateway())
	run.at(t, planFixture())

	require.NoError(t, run.a.AwaitSettled(context.Background(), run.config, testPolicy()))

	assert.Equal(t, "   ↳ 0 of 2 topics settled writable on the target cluster (lkc-tgt)\n"+
		"   ↳ 0 of 2 topics settled writable on the target cluster (lkc-tgt)\n"+
		"   ↳ 1 of 2 topics settled writable on the target cluster (lkc-tgt)\n"+
		"   [WARN] a is not settled writable on the target cluster (lkc-tgt) (target copy STOPPED, source copy PAUSED): "+
		"it has mirror statuses kcp does not act on (the target cluster (lkc-tgt): STOPPED, the source cluster (src-id): PAUSED). "+
		"The link is not moving it onto the target cluster (lkc-tgt); kcp keeps waiting, with the route fenced\n"+
		"   ↳ 1 of 2 topics settled writable on the target cluster (lkc-tgt)\n"+
		"   ↳ 2 topic(s) settled writable on the target cluster (lkc-tgt)\n", run.out.String())
}

// settledReads plays one answer per read of the settle check: an error where readErr is true, otherwise a topic
// not settled yet, and settled once the answers run out.
func settledReads(w *world, readErr error, answers ...bool) *int {
	reads := 0
	w.settled = func(context.Context, reconcile.Side, []string) (reconcile.Report, []string, error) {
		reads++
		if reads > len(answers) {
			return reconcile.Report{}, nil, nil
		}
		if answers[reads-1] {
			return reconcile.Report{}, nil, readErr
		}
		return notSettled("a"), []string{"a"}, nil
	}
	return &reads
}

func TestAwaitSettled_RetriesAReadErrorOnTheNextPoll(t *testing.T) {
	w := newWorld()
	reads := settledReads(w, errors.New("describing topics: 500"), false, true)
	run := newRun(t, w, w.gateway())
	run.at(t, planFixture())

	require.NoError(t, run.a.AwaitSettled(context.Background(), run.config, testPolicy()))

	assert.Equal(t, 3, *reads)
}

func TestAwaitSettled_FailsAfterConsecutiveReadErrors(t *testing.T) {
	w := newWorld()
	readErr := errors.New("describing topics: 500")
	reads := settledReads(w, readErr, false, true, true, true, true)
	run := newRun(t, w, w.gateway())
	run.at(t, planFixture())

	err := run.a.AwaitSettled(context.Background(), run.config, testPolicy())

	require.ErrorIs(t, err, readErr)
	assert.EqualError(t, err, "checking that the reversal settled on the target cluster (lkc-tgt) failed 3 times in a row: describing topics: 500")
	assert.Equal(t, 1+maxReadFailures, *reads, "no read after the last tolerated failure")
}

func TestAwaitSettled_ASuccessfulReadResetsTheFailureCount(t *testing.T) {
	w := newWorld()
	reads := settledReads(w, errors.New("describing topics: 500"), true, true, false, true, true, false)
	run := newRun(t, w, w.gateway())
	run.at(t, planFixture())

	require.NoError(t, run.a.AwaitSettled(context.Background(), run.config, testPolicy()))

	assert.Equal(t, 7, *reads)
}

func TestAwaitSettled_LinkCopyGoneFailsAtOnce(t *testing.T) {
	w := newWorld()
	reads := 0
	w.settled = func(_ context.Context, onto reconcile.Side, topics []string) (reconcile.Report, []string, error) {
		reads++
		f := reversingOntoTarget("a", "b")
		if reads > 1 {
			f.TargetLink = reconcile.LinkCopy{}
		}
		report, unsettled := reconcile.CheckSettled(testInput(), onto, f, topics)
		return report, unsettled, nil
	}
	run := newRun(t, w, w.gateway())
	run.at(t, planFixture())

	err := run.a.AwaitSettled(context.Background(), run.config, testPolicy())

	assert.EqualError(t, err, "checking that the reversal settled on the target cluster (lkc-tgt):\n"+
		"both copies of the link exist: the target copy of the link rev-link was not found on the target cluster (lkc-tgt)")
	assert.Equal(t, 2, reads, "no read after the copy is gone")
}

func TestAwaitSettled_WaitsForAnEarlierRunsReversal(t *testing.T) {
	w := newWorld()
	res := planFixture()
	res.AwaitStopped = []string{"a"}
	res.Reversal.Reverse, res.Reversal.AwaitStopped, res.Reversal.SwitchOnly = nil, []string{"a"}, []string{"b"}
	run := newRun(t, w, w.gateway())
	run.at(t, res)

	require.NoError(t, run.a.AwaitSettled(context.Background(), run.config, testPolicy()))

	assert.Equal(t, []string{"settled:target:a,b"}, w.log.Entries(), "every topic the run moves")
}

// A copy that breaks between verify_fence and the reverse step must stop the run before the line: reverse-and-start
// on a broken copy leaves the topics half-reversed, with no way to finish the reversal from either side.
func TestReverse_BrokenCopyStopsBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct {
		name      string
		broken    func(w *world)
		wantInErr []string
	}{
		{"target copy reports an error", func(w *world) { w.target.LinkError = "UNRESOLVABLE_BOOTSTRAP_ERROR" },
			[]string{"target copy", "link_error=UNRESOLVABLE_BOOTSTRAP_ERROR"}},
		{"source copy reports an error", func(w *world) { w.source.LinkError = "AUTHENTICATION_ERROR" },
			[]string{"source copy", "link_error=AUTHENTICATION_ERROR"}},
		{"a copy cannot be read", func(w *world) { w.source.LinkReadErr = errors.New("connection refused") },
			[]string{"source copy", "connection refused"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld()
			run := newRun(t, w, w.gateway())
			run.at(t, planFixture())
			tc.broken(w)
			w.target.Reverse = func(context.Context, []string, clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error) {
				t.Fatal("no reverse-and-start may be sent on a broken link")
				return nil, nil
			}

			err := run.a.Reverse(context.Background(), run.config, testPolicy())

			require.Error(t, err)
			for _, want := range tc.wantInErr {
				assert.Contains(t, err.Error(), want)
			}
			assert.False(t, run.a.ReverseSubmitted(), "nothing was sent, so the run is still before the line")
		})
	}
}

func TestReverse_HealthyLinkReadBeforeTheRequest(t *testing.T) {
	w := newWorld()
	run := newRun(t, w, w.gateway())
	run.at(t, planFixture())
	w.target.LinkError, w.source.LinkError = "NO_ERROR", ""

	require.NoError(t, run.a.Reverse(context.Background(), run.config, testPolicy()))
	assert.Equal(t, 1, w.source.LinkReads(), "the source copy's link_error is read")
	assert.Equal(t, 1, w.target.LinkReads(), "the target copy's link_error is read")
}
