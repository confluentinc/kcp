package s2d

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/groupoffsets"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/confluentinc/kcp/internal/types"
	"github.com/fatih/color"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// destinationConfig is testConfig after a destination-mode initialize: the fence and its rollback are set.
func destinationConfig(t *testing.T) *migrun.MigrationConfig {
	t.Helper()
	config := testConfig(t)
	config.FenceYAML = routeChangeGolden(t, "fence.yaml")
	config.RollbackFenceYAML = routeChangeGolden(t, "rollback.yaml")
	config.RollbackAllowed = true
	return config
}

// groupSyncActions is S2DActions wired with WithGroupSync over w, past a destination-mode initialize.
func groupSyncActions(gw gateway.TransitionClient, w *world, p Policy) *S2DActions {
	a := NewS2DActions(fakeTransitioner(gw), WithGroupSync(w.deps(), p))
	a.reporter = quietReporter()
	a.groupsMove = true
	return a
}

// verify runs VerifyFence on w with the test policy, rendering refusals into w.rendered as plain text.
func verify(t *testing.T, w *world) (*S2DActions, error) {
	t.Helper()
	return verifyWithPolicy(t, w, testPolicy())
}

func verifyWithPolicy(t *testing.T, w *world, p Policy) (*S2DActions, error) {
	t.Helper()
	color.NoColor = true
	a := groupSyncActions(&mockGatewayService{}, w, p)
	return a, a.VerifyFence(context.Background(), destinationConfig(t), p)
}

// A clean pass hands sync_offsets the last snapshot restricted to the in-scope groups: a source group with no
// commits is in no scope and is not handed over.
func TestVerifyFence_HandsOffInScopeSnapshot(t *testing.T) {
	w := cleanWorld()
	w.src.listings = [][]string{{"orders-app", "idle-app"}}

	a, err := verify(t, w)

	require.NoError(t, err)
	assert.Equal(t, groupoffsets.Snapshot{"orders-app": w.src.rounds[0]["orders-app"]}, a.handoff)
	assert.Equal(t, 1, w.gathers, "the facts are gathered afresh after the fence")
	assert.Equal(t, 2, w.src.lists, "a fresh source listing for each snapshot")
	assert.Equal(t, []time.Duration{10 * time.Second}, w.waits, "the policy's window, waited once")
	assert.Equal(t, 1, w.dst.groupLists, "the destination is listed again after snapshot 1")
	assert.Empty(t, w.rendered.String(), "nothing is rendered when nothing refuses")
}

// The fence step confirmed kcp's fence, but the facts are re-read after it: a fence removed in between means the
// commits verify_fence watches are no longer fenced.
func TestVerifyFence_RefusesWhenFenceRemoved(t *testing.T) {
	w := cleanWorld()
	delete(w.facts.Gateway.Route.Raw, "fence")

	a, err := verify(t, w)

	require.ErrorIs(t, err, ErrVerifyRefused)
	assert.Contains(t, err.Error(), `route carries kcp's static fence: route "migration-route" no longer carries kcp's fence`)
	assert.Contains(t, w.rendered.String(), "[FAIL] route carries kcp's static fence")
	assert.Contains(t, w.rendered.String(), `Conversion plan · route "migration-route" → dynamic on its source`, "rendered as the s2d dry-run renders")
	assert.Zero(t, w.src.lists, "refused before any snapshot")
	assert.Nil(t, a.handoff)
}

func TestVerifyFence_RefusesWhenTheRouteIsNoLongerStatic(t *testing.T) {
	w := cleanWorld()
	w.facts.Gateway.Route.Mode = reconcile.RouteModeDynamic

	a, err := verify(t, w)

	require.ErrorIs(t, err, ErrVerifyRefused)
	assert.Contains(t, err.Error(), "after the fence step it must still be the static route on its source")
	assert.Zero(t, w.src.lists)
	assert.Nil(t, a.handoff)
}

// R10: a group that begins committing on an unmirrored topic between the plan and the fence is refused after the
// fence, by the same rule (CheckGroupScope with ToDynamic) and in the same words as at plan time. A mirror under a
// prefixed name does not count as mirrored: the destination coordinator stores commits under the name clients use.
func TestVerifyFence_OffLinkCommitAfterFenceRefuses(t *testing.T) {
	for _, tc := range []struct {
		name      string
		edit      func(*world)
		offending string
	}{
		{"a group commits on an unmirrored topic", func(w *world) {
			w.facts.SourceTopics = []string{"orders", "audit"}
			w.src.listings = [][]string{{"orders-app", "audit-app"}}
			w.src.rounds[0]["audit-app"] = groupoffsets.Offsets{"audit": {0: {Offset: 1}}}
		}, "audit-app (audit)"},
		{"a group commits on a topic mirrored under a prefixed name", func(w *world) {
			w.facts.Link.LinkMirrors[0].MirrorTopic = "src.orders"
		}, "orders-app (orders)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := cleanWorld()
			tc.edit(w)

			a, err := verify(t, w)

			require.ErrorIs(t, err, ErrVerifyRefused)
			assert.Contains(t, err.Error(), tc.offending)

			// The plan-time rule, on the same facts, gives the same detail; the d2s rule would not.
			committed := w.src.rounds[0].CommittedTopics()
			planTime := reconcile.CheckGroupScope(reconcile.GroupScopeInput{
				Mirrors: w.facts.Link.LinkMirrors, SourceTopics: w.facts.SourceTopics, CommittedTopics: committed, ToDynamic: true,
			})
			require.Len(t, planTime.Preconditions, 1)
			require.False(t, planTime.Preconditions[0].OK)
			assert.Contains(t, err.Error(), reconcile.GroupScopeCheckName+": "+planTime.Preconditions[0].Detail)
			assert.Contains(t, err.Error(), "not mirrored on the cluster link")
			d2sRule := reconcile.CheckGroupScope(reconcile.GroupScopeInput{
				Mirrors: w.facts.Link.LinkMirrors, SourceTopics: w.facts.SourceTopics, CommittedTopics: committed,
			})
			if !d2sRule.Preconditions[0].OK {
				assert.NotContains(t, err.Error(), d2sRule.Preconditions[0].Detail, "the s2d wording, not d2s's")
			}

			assert.Contains(t, w.rendered.String(), "[FAIL] "+reconcile.GroupScopeCheckName)
			assert.Empty(t, w.waits, "a refusal on snapshot 1 comes before the wait")
			assert.Nil(t, a.handoff)
		})
	}
}

func TestVerifyFence_RogueCommitsDetected(t *testing.T) {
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

// R8: the credential checks re-run on the gathered facts, before the first snapshot.
func TestVerifyFence_RefusesOnTheCredentialChecksBeforeTheFirstSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name  string
		check string
		edit  func(*world)
	}{
		{"the destination cannot write offsets", reconcile.TargetOffsetCommitCheckName, func(w *world) { w.facts.TargetCanCommitOffsets = false }},
		{"the source cannot list every group", reconcile.SourceGroupVisibilityCheckName, func(w *world) { w.facts.SourceCanDescribeGroups = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := cleanWorld()
			tc.edit(w)

			a, err := verify(t, w)

			require.ErrorIs(t, err, ErrVerifyRefused)
			assert.Contains(t, err.Error(), tc.check+": ")
			assert.Contains(t, w.rendered.String(), "[FAIL] "+tc.check)
			assert.Zero(t, w.src.lists, "no snapshot is taken on listings a refused check says may be partial")
			assert.Nil(t, a.handoff)
		})
	}
}

// R8: an in-scope group that becomes active on the destination during the wait refuses.
func TestVerifyFence_SplitBrainSeenOnlyAfterTheWaitRefuses(t *testing.T) {
	w := cleanWorld()
	w.dst.groups = []types.ConsumerGroupListing{{GroupID: "orders-app", State: "Stable"}}

	a, err := verify(t, w)

	require.ErrorIs(t, err, ErrVerifyRefused)
	assert.Contains(t, err.Error(), reconcile.GroupSplitBrainCheckName+": ")
	assert.Equal(t, []time.Duration{10 * time.Second}, w.waits, "seen only after the wait")
	assert.Nil(t, a.handoff)
}

// A gateway changed since the plan is not a refusal (that would roll back): it stops the run before any read.
func TestVerifyFence_AGatewayChangedSinceThePlanStops(t *testing.T) {
	w := cleanWorld()
	w.facts.Gateway.Generation = 9
	gw := &mockGatewayService{}
	a := groupSyncActions(gw, w, testPolicy())
	config := destinationConfig(t)
	config.PlanBaseline = 4

	err := a.VerifyFence(context.Background(), config, testPolicy())

	require.ErrorIs(t, err, gateway.ErrGatewayChanged)
	assert.NotErrorIs(t, err, ErrVerifyRefused)
	assert.Zero(t, w.src.lists)
	assert.Nil(t, a.handoff)
}

func TestVerifyFence_ANegativeWindowIsAnError(t *testing.T) {
	w := cleanWorld()

	_, err := verifyWithPolicy(t, w, Policy{DetectUnroutedCommitsDuration: -time.Second, Workers: 2})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "detection window")
	assert.Zero(t, w.gathers, "nothing is read when the check could not run")
}

func TestVerifyFence_TheFactsCarryNoLinkStatus(t *testing.T) {
	w := cleanWorld()
	w.facts.Link = nil

	_, err := verify(t, w)

	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrVerifyRefused)
	assert.Empty(t, w.rendered.String())
}

// The link and cluster checks reconcile ran at plan time re-run on the post-fence facts: consumer offset sync
// turned on since the plan would overwrite the offsets sync_offsets copies, and a changed cluster means the
// copy would land on the wrong one.
func TestVerifyFence_RefusesOnTheLinkAndClusterChecksAfterTheFence(t *testing.T) {
	for _, tc := range []struct {
		name  string
		check string
		edit  func(*world)
	}{
		{"offset sync was turned on since the plan", "consumer offset sync disabled on link", func(w *world) {
			w.facts.Link.OffsetSyncEnabled = true
		}},
		{"the link mirrors from another source cluster", "source cluster matches the cluster link", func(w *world) {
			w.facts.IDs = reconcile.ClusterIDs{Source: "src-1", Target: "dst-1", LinkSource: "src-other"}
		}},
		{"the target cluster is not the manifest's", "target cluster matches the manifest", func(w *world) {
			w.facts.IDs = reconcile.ClusterIDs{Source: "src-1", Target: "dst-other", LinkSource: "src-1"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := cleanWorld()
			tc.edit(w)

			a, err := verify(t, w)

			require.ErrorIs(t, err, ErrVerifyRefused)
			assert.Contains(t, err.Error(), tc.check+": ", "the error names the failed check and its detail")
			assert.Contains(t, w.rendered.String(), "[FAIL] "+tc.check)
			assert.Zero(t, w.src.lists, "refused before any snapshot")
			assert.Nil(t, a.handoff)
		})
	}
}

// The same clusters as at plan time pass the re-check.
func TestVerifyFence_UnchangedLinkAndClustersPass(t *testing.T) {
	w := cleanWorld()
	w.facts.IDs = reconcile.ClusterIDs{Source: "src-1", Target: "dst-1", LinkSource: "src-1"}

	a, err := verify(t, w)

	require.NoError(t, err)
	assert.NotNil(t, a.handoff)
}

// The post-fence success line names every check that ran before the first snapshot: the route, the link and
// clusters, and the credentials.
func TestVerifyFence_SuccessLineNamesTheLinkAndClusterChecks(t *testing.T) {
	w := cleanWorld()
	color.NoColor = true
	var out bytes.Buffer
	a := groupSyncActions(&mockGatewayService{}, w, testPolicy())
	a.reporter = &reporter{out: &out, err: io.Discard}

	require.NoError(t, a.VerifyFence(context.Background(), destinationConfig(t), testPolicy()))

	assert.Contains(t, out.String(), "Route, cluster link, clusters and credentials re-checked after the fence")
}
