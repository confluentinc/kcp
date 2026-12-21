package groupsync

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/IBM/sarama"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/confluentinc/kcp/internal/services/groupoffsets"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/types"
)

type recReporter struct {
	mu    sync.Mutex
	lines []string
	warns []string
}

func (r *recReporter) Success(f string, a ...any) { r.add("ok", f, a...) }
func (r *recReporter) Detail(f string, a ...any)  { r.add("detail", f, a...) }
func (r *recReporter) Warn(f string, a ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.warns = append(r.warns, fmt.Sprintf(f, a...))
}
func (r *recReporter) add(kind, f string, a ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, kind+": "+fmt.Sprintf(f, a...))
}

type fakeSource struct {
	mu       sync.Mutex
	listings [][]string
	rounds   []groupoffsets.Snapshot
	lists    int
}

func (s *fakeSource) listGroups(context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.lists
	if i >= len(s.listings) {
		i = len(s.listings) - 1
	}
	s.lists++
	return append([]string(nil), s.listings[i]...), nil
}

func (s *fakeSource) fetchers() groupoffsets.FetcherFactory {
	return func() (groupoffsets.GroupOffsetFetcher, func(), error) { return s, nil, nil }
}

func (s *fakeSource) CommittedOffsets(_ context.Context, group string) (groupoffsets.Offsets, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.lists
	if r > len(s.rounds) {
		r = len(s.rounds)
	}
	if r < 1 {
		r = 1
	}
	out := groupoffsets.Offsets{}
	for t, parts := range s.rounds[r-1][group] {
		out[t] = map[int32]groupoffsets.CommittedOffset{}
		for p, c := range parts {
			out[t][p] = c
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

type fakeDestination struct {
	mu        sync.Mutex
	groups    []types.ConsumerGroupListing
	topics    []string
	hwm       map[string]map[int32]int64
	commitErr map[string]error
	commits   map[string]groupoffsets.Offsets
	builds    int
	sweeps    int
}

func (d *fakeDestination) listGroups(context.Context) ([]types.ConsumerGroupListing, error) {
	return d.groups, nil
}
func (d *fakeDestination) listTopics(context.Context) ([]string, error) { return d.topics, nil }
func (d *fakeDestination) GetMany(_ context.Context, topics []string) (map[string]map[int32]int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sweeps++
	out := map[string]map[int32]int64{}
	for _, t := range topics {
		if p, ok := d.hwm[t]; ok {
			out[t] = p
		}
	}
	return out, nil
}
func (d *fakeDestination) committers() groupoffsets.CommitterFactory {
	return func() (groupoffsets.GroupCommitter, func(), error) {
		d.mu.Lock()
		d.builds++
		d.mu.Unlock()
		return d, nil, nil
	}
}
func (d *fakeDestination) CommitGroupOffsets(_ context.Context, group string, o groupoffsets.Offsets) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.commitErr[group]; err != nil {
		return err
	}
	if d.commits == nil {
		d.commits = map[string]groupoffsets.Offsets{}
	}
	d.commits[group] = o
	return nil
}

type world struct {
	src   *fakeSource
	dst   *fakeDestination
	waits []time.Duration
}

func cleanWorld() *world {
	return &world{
		src: &fakeSource{
			listings: [][]string{{"orders-app"}},
			rounds: []groupoffsets.Snapshot{{
				"orders-app": {"orders": {0: {Offset: 5}, 1: {Offset: 7, Metadata: "stream-time=1"}}},
			}},
		},
		dst: &fakeDestination{
			topics: []string{"orders"},
			hwm:    map[string]map[int32]int64{"orders": {0: 10, 1: 10, 2: 10}},
		},
	}
}

func (w *world) deps() Dependencies {
	return Dependencies{
		SourceGroups:      w.src.listGroups,
		DestinationGroups: w.dst.listGroups,
		Fetchers:          w.src.fetchers(),
		Wait:              func(_ context.Context, d time.Duration) error { w.waits = append(w.waits, d); return nil },
		DestinationTopics: w.dst.listTopics,
		HighWaterMarks:    w.dst,
		Committers:        w.dst.committers(),
	}
}

// inScopeAll puts every committed group in scope, as a passing link scope does.
func inScopeAll(_ *migplan.ConvertFacts, committed map[string][]string) reconcile.LinkScope {
	var groups []string
	for g := range committed {
		groups = append(groups, g)
	}
	return reconcile.LinkScope{InScopeGroups: groups}
}

func policy() Policy { return Policy{DetectUnroutedCommitsDuration: 10 * time.Second, Workers: 2} }

func verifyIn(w *world, r *recReporter, scope ScopeFunc, p Policy) VerifyInput {
	return VerifyInput{
		Facts:      &migplan.ConvertFacts{Link: &migplan.LinkStatus{}},
		Scope:      scope,
		Deps:       w.deps(),
		Policy:     p,
		Reporter:   r,
		SpanPrefix: "test",
		PolicyPath: "spec.test.policies",
	}
}

func TestVerify_RogueCommitsWindow(t *testing.T) {
	w := cleanWorld()
	w.src.rounds = append(w.src.rounds, groupoffsets.Snapshot{
		"orders-app": {"orders": {0: {Offset: 6}, 1: {Offset: 7, Metadata: "stream-time=1"}}},
	})

	_, err := Verify(context.Background(), verifyIn(w, &recReporter{}, inScopeAll, policy()))

	require.ErrorIs(t, err, groupoffsets.ErrRogueCommits)
	assert.Equal(t, []time.Duration{10 * time.Second}, w.waits)
}

func TestVerify_ZeroWindowSkipsAndSaysWhichPolicy(t *testing.T) {
	w := cleanWorld()
	r := &recReporter{}

	h, err := Verify(context.Background(), verifyIn(w, r, inScopeAll, Policy{Workers: 2}))

	require.NoError(t, err)
	assert.Empty(t, w.waits)
	assert.Len(t, h, 1)
	assert.Contains(t, r.lines, "detail: Detection disabled (spec.test.policies.detectUnroutedCommitsDuration=0) — skipping check")
}

func TestVerify_SplitBrainRefusesAfterSnapshot(t *testing.T) {
	w := cleanWorld()
	w.dst.groups = []types.ConsumerGroupListing{{GroupID: "orders-app", State: "Stable"}}

	h, err := Verify(context.Background(), verifyIn(w, &recReporter{}, inScopeAll, policy()))

	var ref *Refusal
	require.ErrorAs(t, err, &ref)
	assert.Nil(t, h)
	var names []string
	for _, pc := range ref.Report.Preconditions {
		if !pc.OK {
			names = append(names, pc.Name)
		}
	}
	assert.Equal(t, []string{reconcile.GroupSplitBrainCheckName}, names)
	assert.Equal(t, []time.Duration{10 * time.Second}, w.waits, "seen only after the wait")
}

func TestVerify_ScopeRefusalComesBeforeTheWait(t *testing.T) {
	w := cleanWorld()
	refuse := func(*migplan.ConvertFacts, map[string][]string) reconcile.LinkScope {
		return reconcile.LinkScope{Preconditions: []reconcile.PreconditionResult{{Name: "x", Detail: "bad"}}}
	}

	_, err := Verify(context.Background(), verifyIn(w, &recReporter{}, refuse, policy()))

	var ref *Refusal
	require.ErrorAs(t, err, &ref)
	assert.Contains(t, ref.Error(), "x: bad")
	assert.Empty(t, w.waits)
}

func TestVerify_HandoffRestrictedToInScope(t *testing.T) {
	w := cleanWorld()
	w.src.listings = [][]string{{"orders-app", "other-app"}}
	w.src.rounds[0]["other-app"] = groupoffsets.Offsets{"orders": {0: {Offset: 1}}}
	only := func(*migplan.ConvertFacts, map[string][]string) reconcile.LinkScope {
		return reconcile.LinkScope{InScopeGroups: []string{"orders-app"}, Warnings: []string{"idle group"}}
	}
	r := &recReporter{}

	h, err := Verify(context.Background(), verifyIn(w, r, only, policy()))

	require.NoError(t, err)
	assert.Len(t, h, 1)
	assert.Contains(t, h, "orders-app")
	assert.Equal(t, []string{"idle group"}, r.warns)
}

func TestSync_BuildsPlanAndApplies(t *testing.T) {
	w := cleanWorld()
	snap := w.src.rounds[0]

	require.NoError(t, Sync(context.Background(), snap, w.deps(), policy(), &recReporter{}))

	assert.Equal(t, map[string]groupoffsets.Offsets(snap), w.dst.commits)
	assert.Equal(t, 1, w.dst.sweeps)
}

func TestSync_LiveMembersError(t *testing.T) {
	w := cleanWorld()
	w.dst.commitErr = map[string]error{"orders-app": fmt.Errorf("x: %w", sarama.ErrUnknownMemberId)}

	err := Sync(context.Background(), w.src.rounds[0], w.deps(), policy(), &recReporter{})

	var live *LiveMembersError
	require.ErrorAs(t, err, &live)
	assert.Equal(t, "orders-app", live.Group)
	assert.Contains(t, err.Error(), "consumer group orders-app has live members on the destination; stop them, then rerun")
	assert.ErrorIs(t, err, sarama.ErrUnknownMemberId)
}

func TestSync_NoCommitsIsSkipped(t *testing.T) {
	w := cleanWorld()
	r := &recReporter{}

	require.NoError(t, Sync(context.Background(), groupoffsets.Snapshot{}, w.deps(), policy(), r))

	assert.Zero(t, w.dst.builds)
	assert.Contains(t, r.lines, "ok: No in-scope consumer group has committed offsets — nothing to sync")
}

func TestSync_OutOfRangeRefusesWritesNothing(t *testing.T) {
	w := cleanWorld()
	w.dst.hwm["orders"][0] = 4

	err := Sync(context.Background(), w.src.rounds[0], w.deps(), policy(), &recReporter{})

	require.ErrorIs(t, err, groupoffsets.ErrOutOfRange)
	assert.Zero(t, w.dst.builds)
	assert.Empty(t, w.dst.commits)
	assert.False(t, errors.Is(err, context.Canceled))
}

// A refusal carries the caller's sentinel: errors.Is matches it and the text leads with it.
func TestVerify_RefusalWrapsTheCallersSentinel(t *testing.T) {
	w := cleanWorld()
	refuse := func(*migplan.ConvertFacts, map[string][]string) reconcile.LinkScope {
		return reconcile.LinkScope{Preconditions: []reconcile.PreconditionResult{{Name: "x", Detail: "bad"}}}
	}
	sentinel := errors.New("the checks refused")
	in := verifyIn(w, &recReporter{}, refuse, policy())
	in.Refused = sentinel

	_, err := Verify(context.Background(), in)

	require.ErrorIs(t, err, sentinel)
	assert.Equal(t, "the checks refused:\nx: bad", err.Error())
}

// Verify never writes into the caller's report slices.
func TestVerify_LeavesTheCallersReportAlone(t *testing.T) {
	w := cleanWorld()
	refuse := func(*migplan.ConvertFacts, map[string][]string) reconcile.LinkScope {
		return reconcile.LinkScope{Preconditions: []reconcile.PreconditionResult{{Name: "x", Detail: "bad"}}}
	}
	backing := make([]reconcile.PreconditionResult, 1, 4)
	backing[0] = reconcile.PreconditionResult{Name: "route", OK: true}
	in := verifyIn(w, &recReporter{}, refuse, policy())
	in.Report.Preconditions = backing

	_, err := Verify(context.Background(), in)

	require.Error(t, err)
	assert.Equal(t, reconcile.PreconditionResult{}, backing[:2][1], "the caller's backing array is untouched")
}
