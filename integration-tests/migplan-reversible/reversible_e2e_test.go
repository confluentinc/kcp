//go:build e2e

package migplan_reversible_e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/confluentinc/kcp/internal/manifest"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const groupFilterCheck = "consumer offset group filter is the single * LOCAL_MIRROR entry on both copies"

func requirePlan(t *testing.T, res *migplan.Result) *reconcile.Reversal {
	t.Helper()
	require.False(t, res.Refused, "refused: %v", res.Reasons)
	require.Equal(t, reconcile.ModeReversibleStatic, res.Mode)
	require.NotNil(t, res.Reversal)
	return res.Reversal
}

func requireRefusedWith(t *testing.T, res *migplan.Result, want string) {
	t.Helper()
	require.True(t, res.Refused, "want a refusal mentioning %q", want)
	assert.Contains(t, strings.Join(res.Reasons, "\n"), want)
}

func writableOn(domain string) func(*manifest.GatewayMigration) {
	return func(g *manifest.GatewayMigration) { g.Spec.ReversibleStaticMigration.WritableOn = domain }
}

func selecting(topics ...string) func(*manifest.GatewayMigration) {
	return func(g *manifest.GatewayMigration) {
		g.Spec.ReversibleStaticMigration.TopicGroup = []manifest.TopicGroupEntry{{Topics: &topics}}
	}
}

// The link as setup.sh leaves it, never reversed, with the route on cp: a flip
// toward cc reverses both topics on the target copy. The group filter cp-server
// returns must pass the semantic comparison.
func TestReversiblePlanTowardTargetLive(t *testing.T) {
	res, _ := reconcileWith(t, loadManifest(t, nil), "testdata/gateway-bound-cp.yaml")
	rev := requirePlan(t, res)
	assert.Equal(t, reconcile.SideTarget, rev.ReverseOn)
	assert.Equal(t, []string{"rev.a", "rev.b"}, rev.Reverse)
	assert.Contains(t, rev.InScopeGroups, "g-rev")
	for _, p := range res.Report.Preconditions {
		if p.Name == groupFilterCheck {
			assert.True(t, p.OK, "the * filter as cp-server returns it: %s", p.Detail)
		}
	}
}

// A flip toward cc stopped after reversing rev.a, fenced, with the route still
// on cp; writableOn set back to cp backs it out: rev.a reverses back on the
// source copy and rev.b only switches (the fence comes off).
func TestReversibleBackOutLive(t *testing.T) {
	reverseAndSettle(t, false, "rev.a")
	res, out := reconcileWith(t, loadManifest(t, writableOn("cp")), "testdata/gateway-bound-cp-fenced.yaml")
	rev := requirePlan(t, res)
	assert.True(t, rev.Sides.BackOut)
	assert.Equal(t, reconcile.SideSource, rev.ReverseOn)
	assert.Equal(t, []string{"rev.a"}, rev.Reverse)
	assert.Equal(t, []string{"rev.b"}, rev.SwitchOnly)
	assert.Contains(t, out, "Back-out: the route stays on cp")
	assert.False(t, res.RollbackAllowed)
}

// Both topics reversed onto cc, the route still fenced on cp, writableOn cp:
// unfencing on cp before the reversal back would send producers to read-only
// mirrors, so the plan forbids a rollback.
func TestReversibleFullBackOutLive(t *testing.T) {
	reverseAndSettle(t, false, "rev.a", "rev.b")
	res, _ := reconcileWith(t, loadManifest(t, writableOn("cp")), "testdata/gateway-bound-cp-fenced.yaml")
	rev := requirePlan(t, res)
	assert.True(t, rev.Sides.BackOut)
	assert.Equal(t, reconcile.SideSource, rev.ReverseOn)
	assert.Equal(t, []string{"rev.a", "rev.b"}, rev.Reverse)
	assert.Empty(t, rev.SwitchOnly)
	assert.True(t, res.FencedAtStart)
	assert.False(t, res.RollbackAllowed)
}

// A flip toward cc that stopped right after reverse-and-start on rev.a, fenced
// on cp. While rev.a is mid-reversal, a rerun awaits it and reverses only
// rev.b, and a back-out refuses until it settles; once it settles, rev.a only
// switches. cp-server holds the rows in transitional states for about 7 s, far
// longer than a reconcile takes.
func TestReversibleReversalInFlightLive(t *testing.T) {
	settle := startReversal(t, false, "rev.a")

	res, _ := reconcileWith(t, loadManifest(t, nil), "testdata/gateway-bound-cp-fenced.yaml")
	rev := requirePlan(t, res)
	assert.Equal(t, []string{"rev.a"}, rev.AwaitStopped)
	assert.Equal(t, []string{"rev.b"}, rev.Reverse)
	assert.Equal(t, []string{"rev.a"}, res.AwaitStopped)
	assert.Equal(t, []string{"rev.a", "rev.b"}, res.MigrateTopics)
	assert.True(t, res.FencedAtStart)
	assert.False(t, res.RollbackAllowed)

	back, _ := reconcileWith(t, loadManifest(t, writableOn("cp")), "testdata/gateway-bound-cp-fenced.yaml")
	requireRefusedWith(t, back, "rev.a is mid-reversal toward the target cluster")

	settle()
	res, _ = reconcileWith(t, loadManifest(t, nil), "testdata/gateway-bound-cp-fenced.yaml")
	rev = requirePlan(t, res)
	assert.Equal(t, []string{"rev.a"}, rev.SwitchOnly)
	assert.Equal(t, []string{"rev.b"}, rev.Reverse)
	assert.Empty(t, rev.AwaitStopped)
	assert.False(t, res.RollbackAllowed)
}

// A topic someone failed over is writable on both clusters, whether the link
// never reversed it (no row on the source copy) or reversed it first (both
// rows STOPPED). The link no longer gives a way back, so the run refuses.
func TestReversibleRefusesTopicWritableOnBothLive(t *testing.T) {
	t.Run("failed over before any reversal", func(t *testing.T) {
		mirrorNewTopic(t, "rev.fo1")
		alterMirrors(t, destREST, destClusterID, "failover", "rev.fo1")
		waitRows(t, "rev.fo1", "none", "STOPPED")
		res, _ := reconcileWith(t, loadManifest(t, selecting("rev.a", "rev.b", "rev.fo1")), "testdata/gateway-bound-cp.yaml")
		requireRefusedWith(t, res, "rev.fo1 is writable on both clusters")
	})
	t.Run("failed over after a reversal", func(t *testing.T) {
		mirrorNewTopic(t, "rev.fo2")
		reverse(t, destREST, destClusterID, "rev.fo2")
		waitRows(t, "rev.fo2", "ACTIVE", "STOPPED")
		alterMirrors(t, sourceREST, sourceClusterID, "failover", "rev.fo2")
		waitRows(t, "rev.fo2", "STOPPED", "STOPPED")
		res, _ := reconcileWith(t, loadManifest(t, selecting("rev.a", "rev.b", "rev.fo2")), "testdata/gateway-bound-cp.yaml")
		requireRefusedWith(t, res, "rev.fo2 is writable on both clusters")
	})
}

// An operator paused rev.b's mirror; kcp doesn't act on a PAUSED row.
func TestReversibleRefusesPausedMirrorLive(t *testing.T) {
	alterMirrors(t, destREST, destClusterID, "pause", "rev.b")
	t.Cleanup(func() {
		alterMirrors(t, destREST, destClusterID, "resume", "rev.b")
		waitRow(t, destREST, destClusterID, "rev.b", "ACTIVE")
	})
	waitRow(t, destREST, destClusterID, "rev.b", "PAUSED")
	res, _ := reconcileWith(t, loadManifest(t, nil), "testdata/gateway-bound-cp.yaml")
	requireRefusedWith(t, res, "rev.b has mirror statuses kcp does not act on")
	assert.Contains(t, strings.Join(res.Reasons, "\n"), "): PAUSED")
}

// rev.b has a mirror row on the link but isn't selected. The route moves every
// client, so leaving rev.b out would strand it writable on the side they leave.
func TestReversibleRefusesUnselectedLinkMirrorLive(t *testing.T) {
	res, _ := reconcileWith(t, loadManifest(t, selecting("rev.a")), "testdata/gateway-bound-cp.yaml")
	requireRefusedWith(t, res, "topic(s) rev.b have a mirror row on the cluster link but are not selected")
}

// The target copy can't resolve the source's bootstrap server, so cp-server
// reports a link_error on that copy.
func TestReversibleRefusesBrokenLinkLive(t *testing.T) {
	t.Cleanup(func() {
		waitLinkError(t, destREST, destClusterID, func(e string) bool { return e == "NO_ERROR" }, "NO_ERROR")
		for _, topic := range []string{"rev.a", "rev.b"} {
			waitRow(t, destREST, destClusterID, topic, "ACTIVE")
		}
	})
	alterLinkConfig(t, destREST, destClusterID, "bootstrap.servers", "nosuchhost.invalid:9092")
	waitLinkError(t, destREST, destClusterID, func(e string) bool { return e != "" && e != "NO_ERROR" }, "an error")
	res, _ := reconcileWith(t, loadManifest(t, nil), "testdata/gateway-bound-cp.yaml")
	requireRefusedWith(t, res, "the target copy of the link reports link_error=")
}

// spec.source.bootstrapServers reaches dest, so the cluster kcp reads as the
// source is not the one spec.source.clusterId pins.
func TestReversibleRefusesWrongSourceClusterLive(t *testing.T) {
	g := loadManifest(t, func(g *manifest.GatewayMigration) { g.Spec.Source.BootstrapServers = []string{destBroker} })
	res, _ := reconcileWith(t, g, "testdata/gateway-bound-cp.yaml")
	requireRefusedWith(t, res, fmt.Sprintf("the source cluster reports %q", destClusterID))
}

// The route is on cp, unfenced, with writableOn cp: every topic is already
// writable there, so there is nothing to do.
func TestReversibleNothingToDoLive(t *testing.T) {
	res, _ := reconcileWith(t, loadManifest(t, writableOn("cp")), "testdata/gateway-bound-cp.yaml")
	require.False(t, res.Refused, "refused: %v", res.Reasons)
	assert.True(t, res.NothingToDo)
	require.NotNil(t, res.Reversal)
	assert.Empty(t, res.Reversal.Reverse)
	assert.Empty(t, res.Reversal.SwitchOnly)
}

// Both topics already writable on cc with the route there: a flip toward cp
// reverses both on the source copy.
func TestReversiblePlanTowardSourceLive(t *testing.T) {
	reverseAndSettle(t, false, "rev.a", "rev.b")
	res, _ := reconcileWith(t, loadManifest(t, writableOn("cp")), "testdata/gateway-bound-cc.yaml")
	rev := requirePlan(t, res)
	assert.Equal(t, reconcile.SideSource, rev.ReverseOn)
	assert.Equal(t, []string{"rev.a", "rev.b"}, rev.Reverse)
}

// A pattern matching no source topic refuses, on the never-reversed link with
// the route on cp and after a flip with the route on cc; an empty selection
// never plans a route move.
func TestReversibleRefusesEmptySelectionLive(t *testing.T) {
	noMatch := func(writable string) func(*manifest.GatewayMigration) {
		return func(g *manifest.GatewayMigration) {
			g.Spec.ReversibleStaticMigration.WritableOn = writable
			g.Spec.ReversibleStaticMigration.TopicGroup = []manifest.TopicGroupEntry{{TopicPatterns: &[]string{`nomatch\..*`}}}
		}
	}
	t.Run("route on cp", func(t *testing.T) {
		res, _ := reconcileWith(t, loadManifest(t, noMatch("cc")), "testdata/gateway-bound-cp.yaml")
		requireRefusedWith(t, res, "topicGroup selects no topic")
	})
	t.Run("route on cc after a flip", func(t *testing.T) {
		reverseAndSettle(t, false, "rev.a", "rev.b")
		res, _ := reconcileWith(t, loadManifest(t, noMatch("cp")), "testdata/gateway-bound-cc.yaml")
		requireRefusedWith(t, res, "topicGroup selects no topic")
	})
}

func TestReversibleRefusesSwappedDomainsLive(t *testing.T) {
	g := loadManifest(t, func(g *manifest.GatewayMigration) {
		d := g.Spec.ReversibleStaticMigration.Route.StreamingDomains
		d[0].ClusterID, d[1].ClusterID = d[1].ClusterID, d[0].ClusterID
	})
	res, _ := reconcileWith(t, g, "testdata/gateway-bound-cp.yaml")
	requireRefusedWith(t, res, "swapped")
}

func TestReversibleRefusesHalfCreatedLinkLive(t *testing.T) {
	g := loadManifest(t, func(g *manifest.GatewayMigration) { g.Spec.ClusterLink.Name = "rev-half" })
	res, _ := reconcileWith(t, g, "testdata/gateway-bound-cp.yaml")
	requireRefusedWith(t, res, "was never created on the source cluster")
}

func TestReversibleRefusesOffsetSyncOffLive(t *testing.T) {
	alterLinkConfig(t, sourceREST, sourceClusterID, "consumer.offset.sync.enable", "false")
	res, _ := reconcileWith(t, loadManifest(t, nil), "testdata/gateway-bound-cp.yaml")
	requireRefusedWith(t, res, "source copy")
}

func TestReversibleRefusesNonStarFilterLive(t *testing.T) {
	alterLinkConfig(t, sourceREST, sourceClusterID, "consumer.offset.group.filters",
		`{"groupFilters":[{"name":"g-","patternType":"PREFIXED","filterType":"INCLUDE","topicTypes":["LOCAL_MIRROR"]}]}`)
	res, _ := reconcileWith(t, loadManifest(t, nil), "testdata/gateway-bound-cp.yaml")
	requireRefusedWith(t, res, "only the * filter")
}

// g-rev has members directly on cc, the side a flip toward cc enters.
func TestReversibleRefusesActiveGroupOnEnteredSideLive(t *testing.T) {
	joinGroup(t, destBroker, "g-rev", "rev.a")
	res, _ := reconcileWith(t, loadManifest(t, nil), "testdata/gateway-bound-cp.yaml")
	requireRefusedWith(t, res, "g-rev")
}

// g-offlink commits on a source topic that isn't on the link; that topic
// doesn't follow the switch.
func TestReversibleRefusesOffLinkCommitsLive(t *testing.T) {
	commitOffLink(t, "rev.offlink", "g-offlink")
	res, _ := reconcileWith(t, loadManifest(t, nil), "testdata/gateway-bound-cp.yaml")
	requireRefusedWith(t, res, "g-offlink")
}

// readyToUnfence runs the live unfence check onto side onto for both topics.
func readyToUnfence(t *testing.T, onto reconcile.Side) reconcile.Report {
	t.Helper()
	g := loadManifest(t, nil)
	in, err := migplan.BuildReversibleInput(g)
	require.NoError(t, err)
	p, closer, err := migplan.BuildUnfenceProviders(g)
	require.NoError(t, err)
	t.Cleanup(func() { _ = closer.Close() })
	rep, err := migplan.CheckReadyToUnfence(context.Background(), in, p, onto, []string{"rev.a", "rev.b"})
	require.NoError(t, err)
	return rep
}

func unfenceDetail(r reconcile.Report) string {
	var out []string
	for _, p := range r.Preconditions {
		if !p.OK {
			out = append(out, p.Detail)
		}
	}
	return strings.Join(out, "\n")
}

// The unfence check onto each side as the link moves: never reversed, rev.a
// mid-reversal toward cc, then both reversed onto cc. The last step is the
// back-out's rollback case: the route on cp would point at read-only mirrors.
func TestReversibleReadyToUnfenceLive(t *testing.T) {
	t.Run("never reversed", func(t *testing.T) {
		assert.False(t, readyToUnfence(t, reconcile.SideSource).Refused())
		assert.True(t, readyToUnfence(t, reconcile.SideTarget).Refused())
	})

	settle := startReversal(t, false, "rev.a")
	t.Run("in flight", func(t *testing.T) {
		onTarget := readyToUnfence(t, reconcile.SideTarget)
		assert.True(t, onTarget.Refused())
		assert.Contains(t, unfenceDetail(onTarget), "rev.a is not settled writable on the target cluster")
		assert.Contains(t, unfenceDetail(onTarget), "its reversal onto that cluster has not finished")
		assert.True(t, readyToUnfence(t, reconcile.SideSource).Refused())
	})
	settle()

	reverseAndSettle(t, false, "rev.b")
	t.Run("both reversed onto cc", func(t *testing.T) {
		assert.False(t, readyToUnfence(t, reconcile.SideTarget).Refused())
		onSource := readyToUnfence(t, reconcile.SideSource)
		assert.True(t, onSource.Refused())
		d := unfenceDetail(onSource)
		assert.Contains(t, d, "rev.a is not settled writable on the source cluster")
		assert.Contains(t, d, "rev.b is not settled writable on the source cluster")
		assert.Contains(t, d, "it is writable on the target cluster")
	})
}
