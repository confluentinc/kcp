package rs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/gateway/gatewaytest"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/killpoint"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// reversingActions is a run initialized from res and fenced on gw, with the call log cleared: where the reverse
// step starts.
func reversingActions(t *testing.T, w *world, res *migplan.Result, gw *gatewaytest.Fake) (*RSActions, *migrun.MigrationConfig) {
	t.Helper()
	ctx := context.Background()
	a := newActions(w, gw)
	config := testConfig()
	require.NoError(t, a.Initialize(ctx, config, res))
	require.NoError(t, a.Fence(ctx, config))
	w.mu.Lock()
	w.calls = nil
	w.mu.Unlock()
	return a, config
}

// fourTopics is planFixture reversing a, b, c and d.
func fourTopics() *migplan.Result {
	res := planFixture()
	res.MigrateTopics = []string{"a", "b", "c", "d"}
	res.Reversal.Reverse = []string{"a", "b", "c", "d"}
	return res
}

// answer is a reverse-and-start response accepting accepted and refusing each refused topic with its message.
func answer(t *testing.T, accepted []string, refused map[string]string) *clusterlink.ReverseMirrorTopicsResponse {
	t.Helper()
	entries := make([]map[string]any, 0, len(accepted)+len(refused))
	for _, topic := range accepted {
		entries = append(entries, map[string]any{"mirror_topic_name": topic, "error_code": nil, "error_message": nil})
	}
	for topic, msg := range refused {
		entries = append(entries, map[string]any{"mirror_topic_name": topic, "error_code": 40, "error_message": msg})
	}
	body, err := json.Marshal(map[string]any{"data": entries})
	require.NoError(t, err)
	var resp clusterlink.ReverseMirrorTopicsResponse
	require.NoError(t, json.Unmarshal(body, &resp))
	return &resp
}

// refusing answers every request accepting every topic but refuse, which it refuses with msg while refuseFor
// says so (given the 1-based request number).
func refusing(t *testing.T, refuse, msg string, refuseFor func(request int) bool) func(context.Context, []string, clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error) {
	var mu sync.Mutex
	request := 0
	return func(_ context.Context, topics []string, _ clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error) {
		mu.Lock()
		request++
		n := request
		mu.Unlock()
		var accepted []string
		refused := map[string]string{}
		for _, topic := range topics {
			if topic == refuse && refuseFor(n) {
				refused[topic] = msg
			} else {
				accepted = append(accepted, topic)
			}
		}
		return answer(t, accepted, refused), nil
	}
}

func statusRows(status map[string]string) []clusterlink.MirrorTopic {
	out := make([]clusterlink.MirrorTopic, 0, len(status))
	for topic, s := range status {
		out = append(out, clusterlink.MirrorTopic{MirrorTopicName: topic, SourceTopicName: topic, MirrorStatus: s})
	}
	return out
}

func reverseTopics(f *fakeLink) [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out [][]string
	for _, c := range f.reverseCalls {
		if !c.opts.ValidateOnly {
			out = append(out, c.topics)
		}
	}
	return out
}

// filtered is the call log keeping only entries with one of the prefixes.
func filtered(calls []string, prefixes ...string) []string {
	var out []string
	for _, c := range calls {
		for _, p := range prefixes {
			if strings.HasPrefix(c, p) {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

func notSettled(topics ...string) reconcile.Report {
	problems := make([]string, 0, len(topics))
	for _, topic := range topics {
		problems = append(problems, topic+" is not settled writable on the target cluster (lkc-tgt) (target copy PENDING_SYNCHRONIZE, source copy ACTIVE): its reversal onto that cluster has not finished")
	}
	return reconcile.Report{Preconditions: []reconcile.PreconditionResult{
		{Name: "both copies of the link exist", OK: true},
		{Name: reconcile.RsUnfenceCheckName, Detail: strings.Join(problems, "; ")},
	}}
}

func TestReverse_SkippedWhenNothingToReverse(t *testing.T) {
	w := newWorld()
	res := planFixture()
	res.Reversal.Reverse = nil
	res.Reversal.SwitchOnly = []string{"a", "b"}
	a, config := reversingActions(t, w, res, w.recordingGateway(7))
	r, out := capturingReporter(t)
	a.reporter = r

	require.NoError(t, a.Reverse(context.Background(), config, testPolicy()))

	assert.Empty(t, w.callLog())
	assert.False(t, a.ReverseSubmitted())
	assert.Equal(t, "   ↳ Nothing left to reverse\n", out.String())
}

func TestReverse_GatewayChangedBeforeSubmitStopsUnsubmitted(t *testing.T) {
	w := newWorld()
	gw := w.recordingGateway(7)
	a, config := reversingActions(t, w, planFixture(), gw)
	gw.GetGatewayGenerationFn = func(context.Context, string, string) (int64, error) {
		w.record("verify-unchanged")
		return 99, nil
	}

	err := a.Reverse(context.Background(), config, testPolicy())

	require.ErrorIs(t, err, gateway.ErrGatewayChanged)
	assert.Empty(t, reverseTopics(w.target))
	assert.Empty(t, reverseTopics(w.source))
	assert.False(t, a.ReverseSubmitted())
}

func TestReverse_SetsSubmittedBeforeTheCall(t *testing.T) {
	w := newWorld()
	a, config := reversingActions(t, w, planFixture(), w.recordingGateway(7))
	var submittedAtCall bool
	w.target.reverse = func(_ context.Context, topics []string, _ clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error) {
		submittedAtCall = a.ReverseSubmitted()
		return acceptAll(topics), nil
	}

	require.NoError(t, a.Reverse(context.Background(), config, testPolicy()))

	assert.True(t, submittedAtCall)
	assert.True(t, a.ReverseSubmitted())
}

func TestReverse_TransportErrorIsPastTheLine(t *testing.T) {
	w := newWorld()
	a, config := reversingActions(t, w, planFixture(), w.recordingGateway(7))
	sendErr := errors.New("connection reset by peer")
	w.target.reverse = func(context.Context, []string, clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error) {
		return nil, sendErr
	}

	err := a.Reverse(context.Background(), config, testPolicy())

	require.ErrorIs(t, err, sendErr)
	assert.Equal(t, "reverse-and-start on the target cluster (lkc-tgt): connection reset by peer", err.Error())
	assert.True(t, a.ReverseSubmitted())
}

func TestReverse_RefusedTopicRetriedThenFailsPastLine(t *testing.T) {
	w := newWorld()
	a, config := reversingActions(t, w, planFixture(), w.recordingGateway(7))
	a.deps.TargetLink.Config.Topics = []string{"a"}
	r, out := capturingReporter(t)
	a.reporter = r
	w.target.reverse = refusing(t, "b", "mirror topic is not in a reversible state", func(int) bool { return true })
	w.target.lists = []listResult{{mirrors: statusRows(map[string]string{
		"a": clusterlink.MirrorStatusPendingSynchronize, "b": clusterlink.MirrorStatusActive,
	})}}

	err := a.Reverse(context.Background(), config, testPolicy())

	require.Error(t, err)
	assert.Equal(t, "topic b failed reverse-and-start after 3 attempts: mirror topic is not in a reversible state", err.Error())
	assert.Equal(t, [][]string{{"a", "b"}, {"b"}, {"b"}}, reverseTopics(w.target))
	assert.True(t, a.ReverseSubmitted())
	for _, cfg := range w.target.listCalls {
		assert.Nil(t, cfg.Topics, "the re-read lists every row on the copy")
	}
	for i := 1; i <= 3; i++ {
		assert.Contains(t, out.String(), "   [FAIL] Topic b reverse-and-start error (attempt "+string(rune('0'+i))+"/3): mirror topic is not in a reversible state\n")
	}
	assert.Contains(t, out.String(), "   [OK] reverse-and-start accepted for 1 topics on the target cluster (lkc-tgt)\n")
}

func TestReverse_RefusedTopicAcceptedOnRetry(t *testing.T) {
	w := newWorld()
	a, config := reversingActions(t, w, planFixture(), w.recordingGateway(7))
	w.target.reverse = refusing(t, "b", "try again", func(n int) bool { return n == 1 })
	w.target.lists = []listResult{{mirrors: statusRows(map[string]string{
		"a": clusterlink.MirrorStatusPendingSynchronize, "b": clusterlink.MirrorStatusActive,
	})}}

	require.NoError(t, a.Reverse(context.Background(), config, testPolicy()))

	assert.Equal(t, [][]string{{"a", "b"}, {"b"}}, reverseTopics(w.target))
}

func TestReverse_RefusedButAlreadyReversingCountsAsAccepted(t *testing.T) {
	for _, status := range []string{
		clusterlink.MirrorStatusPendingSynchronize,
		clusterlink.MirrorStatusPendingStopped,
		clusterlink.MirrorStatusStopped,
	} {
		t.Run(status, func(t *testing.T) {
			w := newWorld()
			a, config := reversingActions(t, w, planFixture(), w.recordingGateway(7))
			r, out := capturingReporter(t)
			a.reporter = r
			w.target.reverse = refusing(t, "b", "already reversing", func(int) bool { return true })
			w.target.lists = []listResult{{mirrors: statusRows(map[string]string{
				"a": clusterlink.MirrorStatusPendingSynchronize, "b": status,
			})}}

			require.NoError(t, a.Reverse(context.Background(), config, testPolicy()))

			assert.Equal(t, [][]string{{"a", "b"}}, reverseTopics(w.target), "no retry request")
			assert.Equal(t, 1, w.target.listCount())
			assert.NotContains(t, out.String(), "[FAIL]")
			assert.Contains(t, out.String(), "   [OK] reverse-and-start accepted for 2 topics on the target cluster (lkc-tgt)\n")
		})
	}
}

func TestReverse_TopicMissingFromTheAnswerIsNotAccepted(t *testing.T) {
	t.Run("still active is an attempt", func(t *testing.T) {
		w := newWorld()
		a, config := reversingActions(t, w, planFixture(), w.recordingGateway(7))
		w.target.reverse = func(context.Context, []string, clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error) {
			return answer(t, []string{"a"}, nil), nil
		}
		w.target.lists = []listResult{{mirrors: statusRows(map[string]string{
			"a": clusterlink.MirrorStatusPendingSynchronize, "b": clusterlink.MirrorStatusActive,
		})}}

		err := a.Reverse(context.Background(), config, testPolicy())

		require.Error(t, err)
		assert.Equal(t, "topic b failed reverse-and-start after 3 attempts: no answer from the cluster", err.Error())
		assert.Equal(t, [][]string{{"a", "b"}, {"b"}, {"b"}}, reverseTopics(w.target))
	})
	t.Run("already reversing is accepted", func(t *testing.T) {
		w := newWorld()
		a, config := reversingActions(t, w, planFixture(), w.recordingGateway(7))
		w.target.reverse = func(context.Context, []string, clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error) {
			return answer(t, []string{"a"}, nil), nil
		}
		w.target.lists = []listResult{{mirrors: statusRows(map[string]string{
			"a": clusterlink.MirrorStatusPendingSynchronize, "b": clusterlink.MirrorStatusPendingSynchronize,
		})}}

		require.NoError(t, a.Reverse(context.Background(), config, testPolicy()))

		assert.Equal(t, [][]string{{"a", "b"}}, reverseTopics(w.target))
	})
}

func TestReverse_StatusReadErrorAfterRefusalFailsPastLine(t *testing.T) {
	w := newWorld()
	a, config := reversingActions(t, w, planFixture(), w.recordingGateway(7))
	w.target.reverse = refusing(t, "b", "busy", func(int) bool { return true })
	readErr := errors.New("503 service unavailable")
	w.target.lists = []listResult{{err: readErr}}

	err := a.Reverse(context.Background(), config, testPolicy())

	require.ErrorIs(t, err, readErr)
	assert.Equal(t, "reading the mirror status on the target cluster (lkc-tgt) after reverse-and-start refused b: 503 service unavailable", err.Error())
	assert.Len(t, reverseTopics(w.target), 1)
	assert.True(t, a.ReverseSubmitted())
}

func TestReverse_VerifiesGatewayBeforeEveryRequest(t *testing.T) {
	w := newWorld()
	a, config := reversingActions(t, w, fourTopics(), w.recordingGateway(7))
	w.target.reverse = refusing(t, "b", "try again", func(n int) bool { return n == 1 })
	w.target.lists = []listResult{{mirrors: statusRows(map[string]string{"b": clusterlink.MirrorStatusActive})}}
	p := testPolicy()
	p.ReverseBatchSize = 2

	require.NoError(t, a.Reverse(context.Background(), config, p))

	calls := w.callLog()
	requests := 0
	for i, c := range calls {
		if strings.HasPrefix(c, "reverse:") {
			requests++
			require.Positive(t, i)
			assert.Equal(t, "verify-unchanged", calls[i-1], "request %d (%s) is not preceded by a gateway check", requests, c)
		}
	}
	assert.Equal(t, 3, requests, "[a b] with b refused, then [b c], then [d]")
	assert.Equal(t, requests, len(filtered(calls, "verify-unchanged")))
	assert.Equal(t, [][]string{{"a", "b"}, {"b", "c"}, {"d"}}, reverseTopics(w.target))
}

func TestReverse_UsesReverseOnCopyAndResendCheck(t *testing.T) {
	w := newWorld()
	gw := w.recordingGateway(7)
	res := planFixture()
	res.Reversal.ReverseOn = reconcile.SideSource
	a, config := reversingActions(t, w, res, gw)

	require.NoError(t, a.Reverse(context.Background(), config, testPolicy()))

	assert.Empty(t, w.target.reverseCalls)
	require.Len(t, w.source.reverseCalls, 1)
	call := w.source.reverseCalls[0]
	assert.Equal(t, w.deps().SourceLink.Config, call.cfg)
	assert.Equal(t, []string{"a", "b"}, call.topics)
	assert.False(t, call.opts.ValidateOnly)
	require.NotNil(t, call.opts.BeforeResend)

	before := len(filtered(w.callLog(), "verify-unchanged"))
	require.NoError(t, call.opts.BeforeResend(context.Background()))
	assert.Equal(t, before+1, len(filtered(w.callLog(), "verify-unchanged")), "the resend check is the gateway check")

	gw.GetGatewayGenerationFn = func(context.Context, string, string) (int64, error) { return 99, nil }
	assert.ErrorIs(t, call.opts.BeforeResend(context.Background()), gateway.ErrGatewayChanged)
}

func TestReverse_UnbatchedSendsAllInOneRequest(t *testing.T) {
	w := newWorld()
	a, config := reversingActions(t, w, fourTopics(), w.recordingGateway(7))
	r, out := capturingReporter(t)
	a.reporter = r

	require.NoError(t, a.Reverse(context.Background(), config, testPolicy()))

	assert.Equal(t, [][]string{{"a", "b", "c", "d"}}, reverseTopics(w.target))
	assert.Empty(t, w.settledCalls)
	assert.Empty(t, w.unfenceCalls)
	assert.Equal(t, "   [OK] reverse-and-start accepted for 4 topics on the target cluster (lkc-tgt)\n", out.String())
}

func TestReverse_BatchesSettleBeforeTheNext(t *testing.T) {
	w := newWorld()
	a, config := reversingActions(t, w, fourTopics(), w.recordingGateway(7))
	checks := 0
	w.batchSettled = func(_ context.Context, _ reconcile.Side, topics []string) (reconcile.Report, error) {
		checks++
		if checks == 1 {
			return notSettled(topics...), nil
		}
		return reconcile.Report{}, nil
	}
	r, out := capturingReporter(t)
	a.reporter = r
	p := testPolicy()
	p.ReverseBatchSize = 2

	require.NoError(t, a.Reverse(context.Background(), config, p))

	assert.Equal(t, []string{
		"reverse:target:a,b",
		"settled:target:a,b",
		"settled:target:a,b",
		"reverse:target:c,d",
		"settled:target:c,d",
	}, filtered(w.callLog(), "reverse:", "settled:", "unfence:"))
	assert.Contains(t, out.String(), "   ↳ Waiting for the current batch of 2 topic(s) to settle...\n")
}

func TestReverse_BatchWaitNamesARefusalThatIsNotPerTopic(t *testing.T) {
	w := newWorld()
	a, config := reversingActions(t, w, fourTopics(), w.recordingGateway(7))
	checks := 0
	w.batchSettled = func(context.Context, reconcile.Side, []string) (reconcile.Report, error) {
		checks++
		if checks == 1 {
			return reconcile.Report{Preconditions: []reconcile.PreconditionResult{
				{Name: "both copies of the link exist", Detail: "the source copy of the link rev-link was not found"},
			}}, nil
		}
		return reconcile.Report{}, nil
	}
	r, out := capturingReporter(t)
	a.reporter = r
	p := testPolicy()
	p.ReverseBatchSize = 2

	require.NoError(t, a.Reverse(context.Background(), config, p))

	assert.Contains(t, out.String(), "   ↳ Waiting for the current batch of 2 topic(s) to settle...\n"+
		"   ↳ Not ready yet: both copies of the link exist: the source copy of the link rev-link was not found\n")
}

func TestReverse_BatchedSeedsInFlightFromEarlierRun(t *testing.T) {
	w := newWorld()
	res := planFixture()
	res.MigrateTopics = []string{"a", "b", "c"}
	res.AwaitStopped = []string{"a"}
	res.Reversal.AwaitStopped = []string{"a"}
	res.Reversal.Reverse = []string{"b", "c"}
	a, config := reversingActions(t, w, res, w.recordingGateway(7))
	p := testPolicy()
	p.ReverseBatchSize = 2

	require.NoError(t, a.Reverse(context.Background(), config, p))

	assert.Equal(t, []string{
		"settled:target:a",
		"reverse:target:b,c",
		"settled:target:b,c",
	}, filtered(w.callLog(), "reverse:", "settled:", "unfence:"))
	assert.Equal(t, [][]string{{"b", "c"}}, reverseTopics(w.target))
}

func TestReverse_UnbatchedDoesNotWaitForAnEarlierRunsReversal(t *testing.T) {
	w := newWorld()
	res := planFixture()
	res.MigrateTopics = []string{"a", "b", "c"}
	res.AwaitStopped = []string{"a"}
	res.Reversal.AwaitStopped = []string{"a"}
	res.Reversal.Reverse = []string{"b", "c"}
	a, config := reversingActions(t, w, res, w.recordingGateway(7))

	require.NoError(t, a.Reverse(context.Background(), config, testPolicy()))

	assert.Equal(t, []string{"reverse:target:b,c"}, filtered(w.callLog(), "reverse:", "settled:", "unfence:"))
}

func TestReverse_BatchSettleReadErrorFailsAtOnce(t *testing.T) {
	w := newWorld()
	a, config := reversingActions(t, w, fourTopics(), w.recordingGateway(7))
	readErr := errors.New("listing mirror topics: 500")
	w.batchSettled = func(context.Context, reconcile.Side, []string) (reconcile.Report, error) {
		return reconcile.Report{}, readErr
	}
	p := testPolicy()
	p.ReverseBatchSize = 2

	err := a.Reverse(context.Background(), config, p)

	require.ErrorIs(t, err, readErr)
	assert.Equal(t, "checking the reversed batch: listing mirror topics: 500", err.Error())
	assert.Equal(t, [][]string{{"a", "b"}}, reverseTopics(w.target))
	assert.Len(t, w.settledCalls, 1)
	assert.Empty(t, w.unfenceCalls)
	assert.True(t, a.ReverseSubmitted())
}

func TestReverse_KillPointAfterAccepted(t *testing.T) {
	t.Setenv(killpoint.EnvVar, killpoint.AfterReverseAccepted)
	w := newWorld()
	a, config := reversingActions(t, w, fourTopics(), w.recordingGateway(7))
	p := testPolicy()
	p.ReverseBatchSize = 2

	err := a.Reverse(context.Background(), config, p)

	require.Error(t, err)
	assert.NotErrorIs(t, err, context.Canceled)
	assert.Contains(t, err.Error(), killpoint.AfterReverseAccepted)
	assert.Equal(t, [][]string{{"a", "b"}}, reverseTopics(w.target), "the second batch is not sent")
	assert.Empty(t, w.settledCalls)
	assert.Empty(t, w.unfenceCalls)
	assert.True(t, a.ReverseSubmitted())
}

func TestReverse_KillPointWaitsForAnAcceptedRequest(t *testing.T) {
	t.Setenv(killpoint.EnvVar, killpoint.AfterReverseAccepted)
	w := newWorld()
	res := planFixture()
	res.MigrateTopics = []string{"a"}
	res.Reversal.Reverse = []string{"a"}
	a, config := reversingActions(t, w, res, w.recordingGateway(7))
	w.target.reverse = refusing(t, "a", "try again", func(n int) bool { return n == 1 })
	w.target.lists = []listResult{{mirrors: statusRows(map[string]string{"a": clusterlink.MirrorStatusActive})}}

	err := a.Reverse(context.Background(), config, testPolicy())

	require.Error(t, err)
	assert.Contains(t, err.Error(), killpoint.AfterReverseAccepted)
	assert.Equal(t, [][]string{{"a"}, {"a"}}, reverseTopics(w.target), "a request that accepted nothing does not fire it")
}

// reversingWorld backs a world's ReadyToUnfence and BatchSettled with the real reconcile checks over one
// link whose target copy mirrors every topic, never reversed. A reverse-and-start on the target's copy starts
// its topics reversing (target PENDING_SYNCHRONIZE, source PENDING_MIRROR); each check after that settles them
// (target STOPPED, source ACTIVE), so a batch is refused once and then passes.
type reversingWorld struct {
	mu       sync.Mutex
	in       reconcile.ReversibleInput
	topics   []string
	source   map[string]reconcile.MirrorRow
	target   map[string]reconcile.MirrorRow
	reversed map[string]bool
}

func newReversingWorld(w *world, topics ...string) *reversingWorld {
	rw := &reversingWorld{in: testInput(), topics: topics,
		source: map[string]reconcile.MirrorRow{}, target: map[string]reconcile.MirrorRow{}, reversed: map[string]bool{}}
	rw.in.Topics = topics
	for _, topic := range topics {
		rw.target[topic] = reconcile.MirrorRow{Status: reconcile.RowActive, Raw: clusterlink.MirrorStatusActive}
	}
	w.target.reverse = func(_ context.Context, batch []string, _ clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error) {
		rw.mu.Lock()
		defer rw.mu.Unlock()
		for _, topic := range batch {
			rw.target[topic] = reconcile.MirrorRow{Status: reconcile.RowPendingSynchronize, Raw: clusterlink.MirrorStatusPendingSynchronize}
			rw.source[topic] = reconcile.MirrorRow{Status: reconcile.RowPendingMirror, Raw: "PENDING_MIRROR"}
			rw.reversed[topic] = true
		}
		return acceptAll(batch), nil
	}
	w.unfence = rw.check(reconcile.CheckReadyToUnfence)
	w.batchSettled = rw.check(reconcile.CheckSettled)
	return rw
}

func (rw *reversingWorld) check(decide func(reconcile.ReversibleInput, reconcile.Side, reconcile.ReversibleFacts, []string) reconcile.Report) func(context.Context, reconcile.Side, []string) (reconcile.Report, error) {
	return func(_ context.Context, onto reconcile.Side, topics []string) (reconcile.Report, error) {
		rw.mu.Lock()
		defer rw.mu.Unlock()
		f := reconcile.ReversibleFacts{
			SourceTopics: rw.topics,
			TargetTopics: rw.topics,
			SourceLink:   reconcile.LinkCopy{Found: true, Rows: maps.Clone(rw.source)},
			TargetLink:   reconcile.LinkCopy{Found: true, Rows: maps.Clone(rw.target)},
		}
		rep := decide(rw.in, onto, f, topics)
		for topic := range rw.reversed {
			rw.target[topic] = reconcile.MirrorRow{Status: reconcile.RowStopped, Raw: clusterlink.MirrorStatusStopped}
			rw.source[topic] = reconcile.MirrorRow{Status: reconcile.RowActive, Raw: clusterlink.MirrorStatusActive}
		}
		return rep, nil
	}
}

func TestReverse_BatchesSettleAgainstTheRealChecks(t *testing.T) {
	w := newWorld()
	newReversingWorld(w, "a", "b", "c", "d")
	a, config := reversingActions(t, w, fourTopics(), w.recordingGateway(7))
	r, out := capturingReporter(t)
	a.reporter = r
	p := testPolicy()
	p.ReverseBatchSize = 2
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	require.NoError(t, a.Reverse(ctx, config, p), "a batch must settle while later batches are still mirrors")
	require.NoError(t, a.AwaitSettled(ctx, config, p))

	assert.Equal(t, []string{
		"reverse:target:a,b",
		"settled:target:a,b",
		"settled:target:a,b",
		"reverse:target:c,d",
		"settled:target:c,d",
		"settled:target:c,d",
		"unfence:target:a,b,c,d",
	}, filtered(w.callLog(), "reverse:", "settled:", "unfence:"))
	assert.Contains(t, out.String(), "   ↳ Waiting for the current batch of 2 topic(s) to settle...\n")
	assert.Contains(t, out.String(), "   ↳ 4 of 4 topics settled writable on the target cluster (lkc-tgt)\n")
}

func TestAwaitSettled_CountsFromTheRealCheck(t *testing.T) {
	w := newWorld()
	rw := newReversingWorld(w, "a", "b", "c")
	a, config := reversingActions(t, w, planFixture(), w.recordingGateway(7))
	config.MigrateTopics = []string{"a", "b", "c"}
	rw.target["a"] = reconcile.MirrorRow{Status: reconcile.RowStopped, Raw: clusterlink.MirrorStatusStopped}
	rw.source["a"] = reconcile.MirrorRow{Status: reconcile.RowActive, Raw: clusterlink.MirrorStatusActive}
	rw.target["b"] = reconcile.MirrorRow{Status: reconcile.RowPendingSynchronize, Raw: clusterlink.MirrorStatusPendingSynchronize}
	rw.source["b"] = reconcile.MirrorRow{Status: reconcile.RowPendingMirror, Raw: "PENDING_MIRROR"}
	rw.reversed["b"] = true
	rw.target["c"] = reconcile.MirrorRow{Status: reconcile.RowPendingStopped, Raw: clusterlink.MirrorStatusPendingStopped}
	rw.reversed["c"] = true
	r, out := capturingReporter(t)
	a.reporter = r

	require.NoError(t, a.AwaitSettled(context.Background(), config, testPolicy()))

	assert.Equal(t, "   ↳ 1 of 3 topics settled writable on the target cluster (lkc-tgt)\n"+
		"   ↳ 3 of 3 topics settled writable on the target cluster (lkc-tgt)\n", out.String())
}

func TestReverse_CancelledReadReturnsCtxErr(t *testing.T) {
	for _, tc := range []struct {
		name string
		rig  func(w *world, cancel context.CancelFunc)
	}{
		{"during the batch settle read", func(w *world, cancel context.CancelFunc) {
			w.batchSettled = func(ctx context.Context, _ reconcile.Side, _ []string) (reconcile.Report, error) {
				cancel()
				return reconcile.Report{}, fmt.Errorf("listing mirror topics: %w", ctx.Err())
			}
		}},
		{"during the reverse-and-start request", func(w *world, cancel context.CancelFunc) {
			w.target.reverse = func(context.Context, []string, clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error) {
				cancel()
				return nil, errors.New("Post \"http://target\": context canceled")
			}
		}},
		{"during the re-read after a refusal", func(w *world, cancel context.CancelFunc) {
			w.target.reverse = refusing(t, "b", "busy", func(int) bool { return true })
			w.target.list = func(context.Context, clusterlink.Config) ([]clusterlink.MirrorTopic, error) {
				cancel()
				return nil, errors.New("Get \"http://target\": context canceled")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld()
			a, config := reversingActions(t, w, fourTopics(), w.recordingGateway(7))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tc.rig(w, cancel)
			p := testPolicy()
			p.ReverseBatchSize = 2

			err := a.Reverse(ctx, config, p)

			assert.Equal(t, context.Canceled, err)
			assert.True(t, a.ReverseSubmitted())
		})
	}
}

func TestAwaitSettled_PollsUntilReady(t *testing.T) {
	w := newWorld()
	a, config := reversingActions(t, w, planFixture(), w.recordingGateway(7))
	answers := []reconcile.Report{notSettled("a", "b"), notSettled("b"), {}}
	w.unfence = func(context.Context, reconcile.Side, []string) (reconcile.Report, error) {
		next := answers[0]
		answers = answers[1:]
		return next, nil
	}
	r, out := capturingReporter(t)
	a.reporter = r

	require.NoError(t, a.AwaitSettled(context.Background(), config, testPolicy()))

	require.Len(t, w.unfenceCalls, 3)
	for _, c := range w.unfenceCalls {
		assert.Equal(t, reconcile.SideTarget, c.onto)
		assert.Equal(t, config.MigrateTopics, c.topics)
	}
	assert.Equal(t, "   ↳ 0 of 2 topics settled writable on the target cluster (lkc-tgt)\n"+
		"   ↳ 1 of 2 topics settled writable on the target cluster (lkc-tgt)\n"+
		"   ↳ 2 of 2 topics settled writable on the target cluster (lkc-tgt)\n", out.String())
}

func TestAwaitSettled_NamesARefusalThatIsNotPerTopic(t *testing.T) {
	w := newWorld()
	a, config := reversingActions(t, w, planFixture(), w.recordingGateway(7))
	calls := 0
	w.unfence = func(context.Context, reconcile.Side, []string) (reconcile.Report, error) {
		calls++
		if calls == 1 {
			return reconcile.Report{Preconditions: []reconcile.PreconditionResult{
				{Name: "both copies of the link exist", Detail: "the source copy of the link rev-link was not found"},
			}}, nil
		}
		return reconcile.Report{}, nil
	}
	r, out := capturingReporter(t)
	a.reporter = r

	require.NoError(t, a.AwaitSettled(context.Background(), config, testPolicy()))

	assert.Equal(t, "   ↳ 2 of 2 topics settled writable on the target cluster (lkc-tgt)\n"+
		"   ↳ Not ready yet: both copies of the link exist: the source copy of the link rev-link was not found\n"+
		"   ↳ 2 of 2 topics settled writable on the target cluster (lkc-tgt)\n", out.String())
}

func TestAwaitSettled_ReadErrorFailsAtOnce(t *testing.T) {
	w := newWorld()
	a, config := reversingActions(t, w, planFixture(), w.recordingGateway(7))
	readErr := errors.New("describing topics: 500")
	calls := 0
	w.unfence = func(context.Context, reconcile.Side, []string) (reconcile.Report, error) {
		calls++
		if calls == 1 {
			return notSettled("a"), nil
		}
		return reconcile.Report{}, readErr
	}

	err := a.AwaitSettled(context.Background(), config, testPolicy())

	require.ErrorIs(t, err, readErr)
	assert.Equal(t, "checking that the reversal settled: describing topics: 500", err.Error())
	assert.Len(t, w.unfenceCalls, 2)
}

func TestAwaitSettled_ParentCancelReturnsCtxErr(t *testing.T) {
	w := newWorld()
	a, config := reversingActions(t, w, planFixture(), w.recordingGateway(7))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	w.unfence = func(context.Context, reconcile.Side, []string) (reconcile.Report, error) {
		calls++
		if calls == 2 {
			cancel()
		}
		return notSettled("a"), nil
	}

	err := a.AwaitSettled(ctx, config, testPolicy())

	assert.Equal(t, context.Canceled, err)
	assert.Len(t, w.unfenceCalls, 2)
}

func TestAwaitSettled_SkippedWhenOnlySwitchOnly(t *testing.T) {
	w := newWorld()
	res := planFixture()
	res.Reversal.Reverse = nil
	res.Reversal.SwitchOnly = []string{"a", "b"}
	a, config := reversingActions(t, w, res, w.recordingGateway(7))
	r, out := capturingReporter(t)
	a.reporter = r

	require.NoError(t, a.AwaitSettled(context.Background(), config, testPolicy()))

	assert.Empty(t, w.unfenceCalls)
	assert.Equal(t, "   ↳ Nothing reversing; skipping the settle wait\n", out.String())
}

func TestAwaitSettled_WaitsForAnEarlierRunsReversal(t *testing.T) {
	w := newWorld()
	res := planFixture()
	res.AwaitStopped = []string{"a"}
	res.Reversal.AwaitStopped = []string{"a"}
	res.Reversal.Reverse = nil
	res.Reversal.SwitchOnly = []string{"b"}
	a, config := reversingActions(t, w, res, w.recordingGateway(7))

	require.NoError(t, a.AwaitSettled(context.Background(), config, testPolicy()))

	require.Len(t, w.unfenceCalls, 1)
	assert.Equal(t, []string{"a", "b"}, w.unfenceCalls[0].topics)
}
