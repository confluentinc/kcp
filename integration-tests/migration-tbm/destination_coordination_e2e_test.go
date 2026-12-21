//go:build e2e

package migration_tbm_e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/IBM/sarama"
	"github.com/confluentinc/kcp/internal/client"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/require"
)

// A topic-based migration batch on a route that coordinates consumer groups
// on the destination (the route a destination-mode static-to-dynamic
// conversion leaves): the plan passes the relaxed coordination precondition
// (R4/R15) and warns, without refusing, about a source group committing on a
// topic not on the cluster link (R16).
//
// These tests reconcile against a copy of the live gateway CR with the
// route's coordination moved to the target domain (DecideHermetic), so the
// shared live route, which the batch tests depend on, is never changed. The
// source, destination and cluster link reads are live. The full batch on a
// destination-coordinated route, with clients, promote and switch, runs in
// the static-to-dynamic suite (lifecycle_e2e_test.go, positions_e2e_test.go),
// where a real destination-mode conversion leaves that route.

// coordinationPassName is the precondition a destination-coordinated route
// passes (reconcile.CheckPreconditions); the source form keeps its old name.
const (
	coordinationPassName       = "coordination.group pinned on a bound domain"
	sourceCoordinationPassName = "coordination.group pinned on source"
	offLinkWarning             = "have committed offsets on topics that are not on the cluster link; the route coordinates consumer groups on the destination"
)

// destinationCoordinatedCR writes a copy of the live gateway CR whose route
// coordinates consumer groups on domain, and returns its path.
func (h *tbmHarness) destinationCoordinatedCR(t *testing.T, route, domain string) string {
	t.Helper()
	var cr map[string]any
	require.NoError(t, yaml.Unmarshal(h.e.readCR(t, h.ctx), &cr))
	spec, _ := cr["spec"].(map[string]any)
	routes, _ := spec["routes"].([]any)
	found := false
	for _, r := range routes {
		rm, _ := r.(map[string]any)
		if rm["name"] != route {
			continue
		}
		rules, _ := rm["rules"].(map[string]any)
		routing, _ := rules["routing"].(map[string]any)
		require.NotNilf(t, routing, "route %q must carry rules.routing", route)
		routing["coordination"] = map[string]any{"group": domain}
		found = true
	}
	require.Truef(t, found, "route %q must exist in the live gateway CR", route)
	raw, err := yaml.Marshal(cr)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "gateway-destination-coordinated.yaml")
	require.NoError(t, os.WriteFile(path, raw, 0o600))
	return path
}

// preconditionPassed reports whether the report carries a passing
// precondition named name.
func preconditionPassed(r reconcile.Report, name string) bool {
	for _, p := range r.Preconditions {
		if p.OK && p.Name == name {
			return true
		}
	}
	return false
}

// warningContaining returns the first report warning containing every sub, or "".
func warningContaining(r reconcile.Report, subs ...string) string {
	for _, w := range r.Warnings {
		all := true
		for _, s := range subs {
			all = all && strings.Contains(w, s)
		}
		if all {
			return w
		}
	}
	return ""
}

// TestDestinationCoordination_TBMPlanAcceptsDestinationRoute: on headroom
// topic 048 (an active mirror no other test promotes), the plan for a
// destination-coordinated route passes the coordination precondition under
// its new name, is not refused, and promotes the topic; the same batch on the
// live, source-coordinated route passes the old precondition.
func TestDestinationCoordination_TBMPlanAcceptsDestinationRoute(t *testing.T) {
	h := newHarness(t)
	g := h.manifestForTopics(t, "batch-01.yaml", []string{h.e.topicName(48)})
	ref := g.Spec.DeclaredRoute()

	res := h.DecideHermetic(t, g, h.destinationCoordinatedCR(t, ref.Name, ref.TargetStreamingDomain))
	require.Falsef(t, res.Refused, "a destination-coordinated route must not refuse a batch; reasons=%v", res.Reasons)
	require.Truef(t, preconditionPassed(res.Report, coordinationPassName), "the plan must pass %q; preconditions=%+v", coordinationPassName, res.Report.Preconditions)
	require.Contains(t, res.PromoteTopics, h.e.topicName(48))
	require.False(t, res.GroupsMove, "a topic-based migration moves no consumer group")

	live := h.Decide(t, g)
	require.Falsef(t, live.Refused, "the live route must not refuse the batch; reasons=%v", live.Reasons)
	require.Truef(t, preconditionPassed(live.Report, sourceCoordinationPassName), "the live route must pass %q", sourceCoordinationPassName)
}

// TestDestinationCoordination_TBMWarnsOffLinkGroup: a source group with a
// commit on a source topic not mirrored on the link (049..055 are not) makes
// the destination-coordinated plan warn, naming the group and the topic, and
// the plan is still not refused. The live, source-coordinated route does not
// warn about it. The group is deleted when the test ends.
func TestDestinationCoordination_TBMWarnsOffLinkGroup(t *testing.T) {
	h := newHarness(t)
	g := h.manifestForTopics(t, "batch-01.yaml", []string{h.e.topicName(48)})
	ref := g.Spec.DeclaredRoute()
	offLink := h.e.topicName(50)
	group := "tbm-e2e-dc-offlink"

	gc, err := client.NewConsumerGroupClient([]string{h.e.sourceBootstrap}, "", client.WithUnauthenticatedPlaintextAuth())
	require.NoError(t, err, "connect a consumer-group client to the source")
	t.Cleanup(func() { _ = gc.Close() })
	require.NoError(t, gc.CommitGroupOffsets(h.ctx, group, map[string]map[int32]client.CommittedOffset{offLink: {0: {Offset: 0}}}),
		"seed %s on the source", group)
	t.Cleanup(func() { deleteSourceGroup(t, h, group) })

	res := h.DecideHermetic(t, g, h.destinationCoordinatedCR(t, ref.Name, ref.TargetStreamingDomain))
	require.Falsef(t, res.Refused, "an off-link group must warn, not refuse; reasons=%v", res.Reasons)
	w := warningContaining(res.Report, group+" ("+offLink+")", offLinkWarning)
	require.NotEmptyf(t, w, "the plan must warn about %s on %s; warnings=%v; preconditions=%+v (a skipped %q means the group check could not run)",
		group, offLink, res.Report.Warnings, res.Report.Preconditions, reconcile.DynamicGroupScopeCheckName)
	require.Contains(t, w, "This does not stop the migration")

	live := h.Decide(t, g)
	require.Empty(t, warningContaining(live.Report, group), "a source-coordinated route must not warn about the group")
}

// deleteSourceGroup deletes the test's group on the source; a failure is
// logged, not fatal, since the group holds no members and harms no other test.
func deleteSourceGroup(t *testing.T, h *tbmHarness, group string) {
	t.Helper()
	cfg := sarama.NewConfig()
	cfg.Version = sarama.V2_8_0_0
	cfg.ClientID = "kcp-e2e-tbm-dc"
	admin, err := sarama.NewClusterAdmin([]string{h.e.sourceBootstrap}, cfg)
	if err != nil {
		t.Logf("WARN: could not connect to delete %s: %v", group, err)
		return
	}
	defer func() { _ = admin.Close() }()
	if err := admin.DeleteConsumerGroup(group); err != nil {
		t.Logf("WARN: could not delete %s on the source: %v", group, err)
	}
}
