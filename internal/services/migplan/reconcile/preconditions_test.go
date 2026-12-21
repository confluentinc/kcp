package reconcile

import (
	"fmt"
	"strings"
	"testing"
)

func dynGateway() *GatewayConfig {
	return &GatewayConfig{Route: &RouteConfig{
		Name: "migration-route", Mode: "dynamic",
		BoundDomains: []string{"msk", "cc"},
		Rules:        map[string]any{"routing": map[string]any{"coordination": map[string]any{"group": "msk"}, "default": "msk"}},
	}}
}

// staticGateway builds a GatewayConfig for the static (all-at-once) route
// strategy's precondition tests (staticpreconditions_test.go). The route is
// built once and referenced from both obj (spec.routes[0]) and
// RouteConfig.Raw — the same object, mirroring findRoute's real behavior:
// a test that mutates it via gw.RawObj[...] (as
// TestStaticPreconditionsRoutesToTargetWhenAlreadyBound does) must see that
// mutation through gw.Route.Raw too, exactly as production code would after
// a live re-Load.
func staticGateway() *GatewayConfig {
	route := map[string]any{
		"name":            "migration-route",
		"streamingDomain": map[string]any{"name": "msk", "bootstrapServerId": "msk-bootstrap"},
		"security": map[string]any{
			"cluster": map[string]any{
				"cc": map[string]any{
					"secretStore": "vault",
					"authentication": map[string]any{
						"sasl": map[string]any{"secretRef": "cc-sasl-secret"},
					},
				},
			},
		},
	}
	obj := map[string]any{
		"spec": map[string]any{
			"streamingDomains": []any{
				map[string]any{
					"name":         "msk",
					"kafkaCluster": map[string]any{"bootstrapServers": []any{map[string]any{"id": "msk-bootstrap"}}},
				},
				map[string]any{
					"name":         "cc",
					"kafkaCluster": map[string]any{"bootstrapServers": []any{map[string]any{"id": "cc-bootstrap"}}},
				},
			},
			"routes": []any{route},
		},
	}
	return &GatewayConfig{
		Route:  &RouteConfig{Name: "migration-route", Mode: "static", BoundDomains: []string{"msk"}, Raw: route},
		RawObj: obj,
	}
}

func TestPreconditionsHappy(t *testing.T) {
	in := ReconcileInput{Type: TypeDynamic, Route: "migration-route", TargetDomain: "cc"}
	res, view, ok := CheckPreconditions(in, dynGateway(), LinkFacts{}, ClusterIDs{})
	if !ok {
		t.Fatalf("expected pass, got %+v", res)
	}
	if view.SourceDomain != "msk" || view.TargetDomain != "cc" {
		t.Errorf("domains: source=%q target=%q, want msk/cc", view.SourceDomain, view.TargetDomain)
	}
}

func TestPreconditionsFailures(t *testing.T) {
	base := ReconcileInput{Type: TypeDynamic, Route: "migration-route", TargetDomain: "cc"}

	// target not bound
	if _, _, ok := CheckPreconditions(ReconcileInput{Type: TypeDynamic, Route: "migration-route", TargetDomain: "gcp"}, dynGateway(), LinkFacts{}, ClusterIDs{}); ok {
		t.Error("unbound target domain must fail")
	}
	// offset sync enabled
	if _, _, ok := CheckPreconditions(base, dynGateway(), LinkFacts{OffsetSyncEnabled: true}, ClusterIDs{}); ok {
		t.Error("offset sync enabled must fail")
	}
	// coordination on neither bound domain (on the target it passes: see
	// TestCheckPreconditions_CoordinationDestinationPasses)
	gw := dynGateway()
	gw.Route.Rules["routing"].(map[string]any)["coordination"].(map[string]any)["group"] = "gcp"
	if _, _, ok := CheckPreconditions(base, gw, LinkFacts{}, ClusterIDs{}); ok {
		t.Error("coordination on neither bound domain must fail")
	}
	// static route
	gw2 := dynGateway()
	gw2.Route.Mode = "static"
	if _, _, ok := CheckPreconditions(base, gw2, LinkFacts{}, ClusterIDs{}); ok {
		t.Error("static route must fail (dynamic-only engine)")
	}
	// three bound domains
	gw3 := dynGateway()
	gw3.Route.BoundDomains = []string{"msk", "cc", "extra"}
	if _, _, ok := CheckPreconditions(base, gw3, LinkFacts{}, ClusterIDs{}); ok {
		t.Error("more than two bound domains must fail")
	}

	// an operator routing pattern RE2 cannot compile must refuse (rather than
	// letting OwnerRoute silently mis-route the topic).
	gw4 := dynGateway()
	gw4.Route.Rules["routing"].(map[string]any)["conditions"] = []any{
		map[string]any{"streamingDomain": "cc", "topicPatterns": []any{"team-(a"}},
	}
	res, _, ok := CheckPreconditions(base, gw4, LinkFacts{}, ClusterIDs{})
	if ok {
		t.Error("an uncompilable operator routing pattern must fail")
	}
	if !hasFailedCheck(res, "gateway routing patterns compile") {
		t.Errorf("expected the routing-patterns-compile check to fail, got %+v", res)
	}
}

func hasFailedCheck(res []PreconditionResult, name string) bool {
	for _, r := range res {
		if r.Name == name && !r.OK {
			return true
		}
	}
	return false
}

func TestPreconditionsClusterIdentity(t *testing.T) {
	base := ReconcileInput{Type: TypeDynamic, Route: "migration-route", TargetDomain: "cc", TargetClusterID: "tgt-1"}
	gw := dynGateway()

	// all identities line up → pass
	if _, _, ok := CheckPreconditions(base, gw, LinkFacts{}, ClusterIDs{Source: "src-1", Target: "tgt-1", LinkSource: "src-1"}); !ok {
		t.Error("matching cluster identities must pass")
	}
	// the link mirrors from a different source than spec.source → fail
	if _, _, ok := CheckPreconditions(base, gw, LinkFacts{}, ClusterIDs{Source: "src-1", Target: "tgt-1", LinkSource: "OTHER"}); ok {
		t.Error("link source != source cluster must fail")
	}
	// the target cluster reports a different id than spec.target.clusterId → fail
	if _, _, ok := CheckPreconditions(base, gw, LinkFacts{}, ClusterIDs{Source: "src-1", Target: "OTHER", LinkSource: "src-1"}); ok {
		t.Error("target cluster != manifest clusterId must fail")
	}
	// empty ids (destination omits source_cluster_id / metadata unavailable) →
	// can't prove a mismatch, so it must skip (pass), not fail.
	if _, _, ok := CheckPreconditions(base, gw, LinkFacts{}, ClusterIDs{}); !ok {
		t.Error("empty cluster ids must skip (pass), not fail")
	}
}

// coordinationCheck returns the coordination precondition, whichever name it
// carries.
func coordinationCheck(t *testing.T, res []PreconditionResult) PreconditionResult {
	t.Helper()
	for _, r := range res {
		if strings.HasPrefix(r.Name, "coordination.group pinned on") {
			return r
		}
	}
	t.Fatalf("no coordination precondition in %+v", res)
	return PreconditionResult{}
}

func TestCheckPreconditions_CoordinationDestinationPasses(t *testing.T) {
	in := ReconcileInput{Type: TypeDynamic, Route: "migration-route", TargetDomain: "cc"}
	gw := dynGateway()
	gw.Route.Rules["routing"].(map[string]any)["coordination"].(map[string]any)["group"] = "cc"

	res, view, ok := CheckPreconditions(in, gw, LinkFacts{}, ClusterIDs{})
	if !ok {
		t.Fatalf("coordination on the target domain must pass, got %+v", res)
	}
	if view.Coordination != CoordinationDestination {
		t.Errorf("view.Coordination = %q, want %q", view.Coordination, CoordinationDestination)
	}
	pc := coordinationCheck(t, res)
	if pc.Name != "coordination.group pinned on a bound domain" || !pc.OK {
		t.Errorf("coordination check = %+v, want a pass named %q", pc, "coordination.group pinned on a bound domain")
	}
}

func TestCheckPreconditions_CoordinationSourceUnchanged(t *testing.T) {
	in := ReconcileInput{Type: TypeDynamic, Route: "migration-route", TargetDomain: "cc"}
	res, view, ok := CheckPreconditions(in, dynGateway(), LinkFacts{}, ClusterIDs{})
	if !ok {
		t.Fatalf("coordination on the source domain must pass, got %+v", res)
	}
	if view.Coordination != CoordinationSource {
		t.Errorf("view.Coordination = %q, want %q", view.Coordination, CoordinationSource)
	}
	pc := coordinationCheck(t, res)
	if pc.Name != "coordination.group pinned on source" || !pc.OK || pc.Detail != "" || pc.Skipped || len(pc.Evidence) != 0 {
		t.Errorf("coordination check = %+v, want today's pass %q with no detail", pc, "coordination.group pinned on source")
	}
}

func TestCheckPreconditions_CoordinationNeitherDomainRefuses(t *testing.T) {
	in := ReconcileInput{Type: TypeDynamic, Route: "migration-route", TargetDomain: "cc"}
	for _, group := range []string{"gcp", ""} {
		t.Run(fmt.Sprintf("group=%q", group), func(t *testing.T) {
			gw := dynGateway()
			coord := gw.Route.Rules["routing"].(map[string]any)["coordination"].(map[string]any)
			if group == "" {
				delete(coord, "group")
			} else {
				coord["group"] = group
			}
			res, view, ok := CheckPreconditions(in, gw, LinkFacts{}, ClusterIDs{})
			if ok {
				t.Fatalf("coordination.group %q must refuse, got %+v", group, res)
			}
			if view.Coordination != "" {
				t.Errorf("view.Coordination = %q, want empty on a refusal", view.Coordination)
			}
			pc := coordinationCheck(t, res)
			if pc.OK || pc.Name != "coordination.group pinned on source" {
				t.Errorf("coordination check = %+v, want a failure named %q", pc, "coordination.group pinned on source")
			}
			if !strings.Contains(pc.Detail, fmt.Sprintf("coordination.group is %q", group)) {
				t.Errorf("detail %q must name the value %q", pc.Detail, group)
			}
		})
	}
}

func TestCheckPreconditions_RefusesBidirectionalLink(t *testing.T) {
	in := ReconcileInput{Type: TypeDynamic, Route: "migration-route", TargetDomain: "cc"}
	res, _, ok := CheckPreconditions(in, dynGateway(), LinkFacts{Mode: "BIDIRECTIONAL"}, ClusterIDs{})
	if ok || !hasFailedCheck(res, LinkOneWayCheckName) {
		t.Fatalf("ok = %v, want refused on %q: %+v", ok, LinkOneWayCheckName, res)
	}
}

// A link whose configs don't report link.mode is not evidence of a
// bidirectional link, so the existing paths pass it.
func TestCheckPreconditions_AbsentLinkModeIsOneWay(t *testing.T) {
	in := ReconcileInput{Type: TypeDynamic, Route: "migration-route", TargetDomain: "cc"}
	res, _, ok := CheckPreconditions(in, dynGateway(), LinkFacts{}, ClusterIDs{})
	if !ok {
		t.Fatalf("want ok, got %+v", res)
	}
	if !hasPassedCheck(res, LinkOneWayCheckName) {
		t.Errorf("want the one-way check reported as passing, got %+v", res)
	}
}
