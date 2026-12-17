package d2s

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/services/groupoffsets"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/types"
	"github.com/fatih/color"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// verify runs VerifyFence on w with the test policy, rendering refusals into w.rendered as plain text.
func verify(t *testing.T, w *world) (*D2SActions, error) {
	t.Helper()
	color.NoColor = true
	a := NewD2SActions(fakeTransitioner(&mockGatewayService{}), w.deps())
	a.reporter = quietReporter()
	return a, a.VerifyFence(context.Background(), testConfig(), testPolicy())
}

func TestVerifyFence_ACleanPassHandsTheSecondSnapshotOn(t *testing.T) {
	w := cleanWorld()

	a, err := verify(t, w)

	require.NoError(t, err)
	assert.Equal(t, w.src.rounds[0], a.handoff, "snapshot 2, restricted to the in-scope groups, is what sync copies")
	assert.Equal(t, 1, w.gathers, "the facts are gathered afresh after the fence")
	assert.Equal(t, 2, w.src.lists, "a fresh source listing for each snapshot")
	assert.Equal(t, []time.Duration{10 * time.Second}, w.waits, "the policy's window, waited once")
	assert.Equal(t, 1, w.dst.groupLists, "the destination is listed again after snapshot 1")
	assert.Empty(t, w.rendered.String(), "nothing is rendered when nothing refuses")
}

// Review Focus 1: nothing committed anywhere is a convertible route, not a missing hand-off.
func TestVerifyFence_NoCommittingGroupsHandsOverAnEmptySnapshot(t *testing.T) {
	w := cleanWorld()
	w.src.listings = [][]string{{"idle-app"}}
	w.src.rounds = []groupoffsets.Snapshot{{}}

	a, err := verify(t, w)

	require.NoError(t, err)
	require.NotNil(t, a.handoff, "an empty hand-off is still a hand-off: sync_offsets must run and write nothing")
	assert.Empty(t, a.handoff)
}

// Review Focus 4 (the err assertions): the reason reaches kcp.log through the error.
func TestVerifyFence_RefusesOnTheGatheredFactsBeforeTheFirstSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name  string
		check string
		edit  func(*migplan.ConvertFacts)
	}{
		{"the destination cannot write offsets", reconcile.TargetOffsetCommitCheckName, func(f *migplan.ConvertFacts) { f.TargetCanCommitOffsets = false }},
		{"the source cannot list every group", reconcile.SourceGroupVisibilityCheckName, func(f *migplan.ConvertFacts) { f.SourceCanDescribeGroups = false }},
		{"the destination cannot describe every topic", reconcile.TargetTopicVisibilityCheckName, func(f *migplan.ConvertFacts) { f.TargetCanDescribeTopics = false }},
		{"offset sync was turned on since reconcile", "consumer offset sync disabled on link", func(f *migplan.ConvertFacts) { f.Link.OffsetSyncEnabled = true }},
		{"the link is bidirectional", reconcile.LinkOneWayCheckName, func(f *migplan.ConvertFacts) { f.Link.Mode = "BIDIRECTIONAL" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := cleanWorld()
			tc.edit(w.facts)

			a, err := verify(t, w)

			require.ErrorIs(t, err, ErrVerifyRefused)
			assert.Contains(t, err.Error(), tc.check+": ", "the error carries the failed check and its detail")
			assert.Contains(t, w.rendered.String(), "[FAIL] "+tc.check, "rendered as --dry-run renders it")
			assert.Zero(t, w.src.lists, "no snapshot is taken on listings a refused check says may be partial")
			assert.Nil(t, a.handoff)
		})
	}
}

func TestVerifyFence_BidirectionalRefusalPointsAtReversibleStatic(t *testing.T) {
	w := cleanWorld()
	w.facts.Link.Mode = "BIDIRECTIONAL"

	_, err := verify(t, w)

	require.ErrorIs(t, err, ErrVerifyRefused)
	assert.Contains(t, err.Error(), "declare reversibleStaticMigration instead")
}

// Every link topic of a conversion is already promoted, so nothing in it needs
// the link to replicate: a broken link must not refuse here, where a refusal
// rolls back the fence.
func TestVerifyFence_ABrokenLinkDoesNotRefuse(t *testing.T) {
	w := cleanWorld()
	w.facts.Link.Error = "AUTHENTICATION_ERROR"

	a, err := verify(t, w)

	require.NoError(t, err)
	assert.Equal(t, w.src.rounds[0], a.handoff)
	assert.Empty(t, w.rendered.String())
}

func TestVerifyFence_RefusesOnTheLinkAndGroupChecks(t *testing.T) {
	for _, tc := range []struct {
		name string
		want string
		edit func(*world)
	}{
		{"a link topic is not promoted", "its mirror is ACTIVE, not promoted", func(w *world) {
			w.facts.Link.LinkMirrors[0].State = reconcile.MirrorActive
			w.facts.Link.LinkMirrors[0].Status = "ACTIVE"
		}},
		{"the partition counts differ", "6 partitions on the destination but 3", func(w *world) {
			w.facts.Partitions.Target["orders"] = 6
		}},
		{"a group commits outside the link", "audit-app (audit)", func(w *world) {
			w.src.listings = [][]string{{"orders-app", "audit-app"}}
			w.src.rounds[0]["audit-app"] = groupoffsets.Offsets{"audit": {0: {Offset: 1}}}
		}},
		{"an in-scope group is active on the destination", "orders-app (Stable)", func(w *world) {
			w.facts.TargetGroupListing = []types.ConsumerGroupListing{{GroupID: "orders-app", State: "Stable"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := cleanWorld()
			tc.edit(w)

			a, err := verify(t, w)

			require.ErrorIs(t, err, ErrVerifyRefused)
			assert.Contains(t, err.Error(), tc.want)
			assert.Contains(t, w.rendered.String(), tc.want)
			assert.Contains(t, w.rendered.String(), "Link topics · ", "the refusal is rendered in conversion terms")
			assert.NotContains(t, w.rendered.String(), "Topics · ")
			assert.Contains(t, w.rendered.String(), "Plan: 1 link topic", "one link topic is counted in the singular")
			assert.NotContains(t, w.rendered.String(), "1 link topics")
			assert.Empty(t, w.waits, "a refusal on snapshot 1 comes before the wait")
			assert.Equal(t, 1, w.src.lists)
			assert.Nil(t, a.handoff)
		})
	}
}

func TestVerifyFence_ADirectCommitDuringTheWindowAborts(t *testing.T) {
	w := cleanWorld()
	w.src.rounds = append(w.src.rounds, groupoffsets.Snapshot{
		"orders-app": {"orders": {0: {Offset: 6}, 1: {Offset: 7, Metadata: "stream-time=1"}}},
	})

	a, err := verify(t, w)

	require.ErrorIs(t, err, groupoffsets.ErrRogueCommits)
	assert.NotErrorIs(t, err, ErrVerifyRefused, "a rogue commit is its own cause, not a check refusal")
	assert.Contains(t, err.Error(), "group orders-app topic orders partition 0: 5 -> 6")
	assert.Zero(t, w.dst.groupLists, "nothing after the diff runs")
	assert.Nil(t, a.handoff)
}

func TestVerifyFence_AGroupThatStartsCommittingDuringTheWindowAborts(t *testing.T) {
	w := cleanWorld()
	w.src.listings = [][]string{{"orders-app"}, {"orders-app", "late-app"}}
	w.src.rounds = append(w.src.rounds, groupoffsets.Snapshot{
		"orders-app": w.src.rounds[0]["orders-app"],
		"late-app":   {"orders": {0: {Offset: 1}}},
	})

	_, err := verify(t, w)

	require.ErrorIs(t, err, groupoffsets.ErrRogueCommits)
	assert.Contains(t, err.Error(), "group late-app topic orders partition 0: new commit at 1")
}

// Review Focus 3, decision 23: a destination group that becomes active during the wait is caught, and the
// report shows that check once, as the failure.
func TestVerifyFence_SplitBrainSeenOnlyAfterTheWaitRefuses(t *testing.T) {
	w := cleanWorld()
	w.dst.groups = []types.ConsumerGroupListing{{GroupID: "orders-app", State: "Stable"}}

	a, err := verify(t, w)

	require.ErrorIs(t, err, ErrVerifyRefused)
	assert.Contains(t, err.Error(), reconcile.GroupSplitBrainCheckName+": ")
	assert.Equal(t, []time.Duration{10 * time.Second}, w.waits, "seen only after the wait")
	out := w.rendered.String()
	assert.Equal(t, 1, strings.Count(out, reconcile.GroupSplitBrainCheckName), "the fresh result replaces the first check's line:\n%s", out)
	assert.Contains(t, out, "[FAIL] "+reconcile.GroupSplitBrainCheckName)
	assert.Contains(t, out, "orders-app (Stable)")
	assert.Nil(t, a.handoff)
}

func TestVerifyFence_ReadFailuresAreErrorsNotRefusals(t *testing.T) {
	boom := errors.New("boom")
	for name, edit := range map[string]func(*world){
		"gathering the facts":        func(w *world) { w.gatherErr = boom },
		"listing the source groups":  func(w *world) { w.src.listErr = boom },
		"fetching committed offsets": func(w *world) { w.src.fetchErr = boom },
		"listing destination groups": func(w *world) { w.dst.groupsErr = boom },
	} {
		t.Run(name, func(t *testing.T) {
			w := cleanWorld()
			edit(w)

			a, err := verify(t, w)

			require.ErrorIs(t, err, boom)
			assert.NotErrorIs(t, err, ErrVerifyRefused)
			assert.NotErrorIs(t, err, groupoffsets.ErrRogueCommits)
			assert.Empty(t, w.rendered.String(), "a read failure is not a verdict, so there is no report")
			assert.Nil(t, a.handoff)
		})
	}
	t.Run("the facts carry no link status", func(t *testing.T) {
		w := cleanWorld()
		w.facts.Link = nil

		_, err := verify(t, w)

		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrVerifyRefused)
	})
	t.Run("the wait is cancelled", func(t *testing.T) {
		w := cleanWorld()
		deps := w.deps()
		deps.Wait = func(context.Context, time.Duration) error { return context.Canceled }
		a := NewD2SActions(fakeTransitioner(&mockGatewayService{}), deps)
		a.reporter = quietReporter()

		err := a.VerifyFence(context.Background(), testConfig(), testPolicy())

		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, a.handoff)
	})
}

func verifyWithPolicy(t *testing.T, w *world, p Policy) (*D2SActions, error) {
	t.Helper()
	color.NoColor = true
	a := NewD2SActions(fakeTransitioner(&mockGatewayService{}), w.deps())
	a.reporter = quietReporter()
	return a, a.VerifyFence(context.Background(), testConfig(), p)
}

func TestVerifyFence_AZeroWindowSkipsTheDirectCommitCheck(t *testing.T) {
	w := cleanWorld()
	w.src.rounds = append(w.src.rounds, groupoffsets.Snapshot{
		"orders-app": {"orders": {0: {Offset: 6}}},
	})

	a, err := verifyWithPolicy(t, w, Policy{Workers: 2})

	require.NoError(t, err, "a commit that would have been caught is not looked for")
	assert.Equal(t, w.src.rounds[0], a.handoff, "snapshot 1, restricted to the in-scope groups, is what sync copies")
	assert.Equal(t, 1, w.gathers, "the facts are still gathered after the fence")
	assert.Equal(t, 1, w.src.lists, "only the first snapshot lists the source")
	assert.Empty(t, w.waits, "no detection window is waited")
	assert.Equal(t, 1, w.dst.groupLists, "split-brain is still re-checked")
}

func TestVerifyFence_AZeroWindowStillRefusesOnSplitBrain(t *testing.T) {
	w := cleanWorld()
	w.dst.groups = []types.ConsumerGroupListing{{GroupID: "orders-app", State: "Stable"}}

	a, err := verifyWithPolicy(t, w, Policy{Workers: 2})

	require.ErrorIs(t, err, ErrVerifyRefused)
	assert.Nil(t, a.handoff)
}

func TestVerifyFence_ANegativeWindowIsAnError(t *testing.T) {
	w := cleanWorld()

	_, err := verifyWithPolicy(t, w, Policy{DetectUnroutedCommitsDuration: -time.Second, Workers: 2})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "detection window")
	assert.Zero(t, w.gathers, "nothing is read when the check could not run")
}

// The fence step confirmed kcp's fence, but the facts are re-read after it: a fence removed or reverted in
// between (by an operator, or another writer) means the commits verify_fence watches are no longer fenced.
func TestVerifyFence_RefusesWhenTheRouteNoLongerCarriesKcpsFence(t *testing.T) {
	w := cleanWorld()
	w.facts.Gateway.Route.Rules["fencing"] = []any{}

	a, err := verify(t, w)

	require.ErrorIs(t, err, ErrVerifyRefused)
	assert.Contains(t, err.Error(), convertFenceCheckName+": the route no longer carries kcp's conversion fence — it was removed or reverted after the fence step")
	assert.Contains(t, w.rendered.String(), "[FAIL] "+convertFenceCheckName)
	assert.Zero(t, w.src.lists, "refused before any snapshot")
	assert.Nil(t, a.handoff)
}

// verify_fence re-reads the destination listing's group types with the rest of the facts: a share group named
// like an in-scope group refuses before the window, so nothing waits and nothing is written.
func TestVerifyFence_RefusesAShareGroupNameClash(t *testing.T) {
	w := cleanWorld()
	w.facts.TargetGroupListing = []types.ConsumerGroupListing{{GroupID: "orders-app", Type: "share", State: "Empty"}}

	a, err := verify(t, w)

	require.ErrorIs(t, err, ErrVerifyRefused)
	assert.Contains(t, err.Error(), reconcile.GroupShareClashCheckName+": ")
	assert.Contains(t, w.rendered.String(), "[FAIL] "+reconcile.GroupShareClashCheckName)
	assert.Empty(t, w.waits, "refused before the detection window")
	assert.Nil(t, a.handoff)
}

// An idle destination group with offsets passes, but the operator is told sync will overwrite its offsets.
func TestVerifyFence_APassPrintsTheIdleDestinationGroupWarning(t *testing.T) {
	color.NoColor = true
	w := cleanWorld()
	w.facts.TargetGroupListing = []types.ConsumerGroupListing{{GroupID: "orders-app", State: "Empty"}}
	a := NewD2SActions(fakeTransitioner(&mockGatewayService{}), w.deps())
	out := &strings.Builder{}
	a.reporter = &reporter{out: out, err: io.Discard}

	require.NoError(t, a.VerifyFence(context.Background(), testConfig(), testPolicy()))

	assert.Contains(t, out.String(), "consumer group(s) orders-app exist on the destination with committed offsets but no members")
	assert.Equal(t, 1, strings.Count(out.String(), "orders-app exist on the destination"), "printed once")
}

// The unchanged-since-the-plan check runs only on a gathered gateway, before CheckPreconditions, which
// tolerates a nil gateway: a gather that returns none must reach that path (a refused "route exists" check),
// not panic and not stop on the check.
func TestVerifyFence_ANilGatheredGatewayFallsThroughToThePreconditions(t *testing.T) {
	w := cleanWorld()
	w.facts.Gateway = nil

	gets := 0
	gw := &mockGatewayService{GetGatewayGenerationFn: func(context.Context, string, string) (int64, error) {
		gets++
		return 0, nil
	}}
	a := NewD2SActions(fakeTransitioner(gw), w.deps())
	a.reporter = quietReporter()
	config := testConfig()
	config.PlanBaseline = 7

	var err error
	require.NotPanics(t, func() {
		err = a.VerifyFence(context.Background(), config, testPolicy())
	})

	require.ErrorIs(t, err, ErrVerifyRefused)
	assert.Contains(t, err.Error(), "route exists: ", "the existing precondition handling refuses a missing route")
	assert.Zero(t, w.src.lists, "refused before any snapshot")
	assert.Zero(t, gets, "no gateway read without a gathered gateway")
}
