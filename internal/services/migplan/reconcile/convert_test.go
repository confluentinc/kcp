package reconcile

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// convertGateway is a fully-migrated TBM route: both topics have kcp's
// condition to cc ahead of the catch-all to msk.
func convertGateway() *GatewayConfig {
	rules := map[string]any{
		"routing": map[string]any{
			"coordination": map[string]any{"group": "msk"},
			"conditions": []any{
				map[string]any{"topics": []any{"orders", "payments"}, "streamingDomain": "cc"},
				map[string]any{"topicPatterns": []any{".*"}, "streamingDomain": "msk"},
			},
		},
		"fencing": []any{},
	}
	route := dynamicRouteRaw()
	route["rules"] = rules
	return &GatewayConfig{Route: &RouteConfig{
		Name: "migration-route", Mode: "dynamic", BoundDomains: []string{"msk", "cc"},
		Rules: rules, Raw: route,
	}}
}

func convertInput() ReconcileInput {
	return ReconcileInput{Route: "migration-route", TargetDomain: "cc", Type: TypeDynamicToStatic}
}

var convergedTopics = []string{"orders", "payments"}

// trackedGroups is one source group with committed offsets on both link topics.
func trackedGroups() GroupFacts {
	return GroupFacts{TrackedTopics: map[string][]string{"orders-app": {"orders", "payments"}}}
}

// linkMirrors is the finished link: both topics promoted, unprefixed.
func linkMirrors() []LinkMirror {
	return []LinkMirror{
		{SourceTopic: "orders", MirrorTopic: "orders", State: MirrorStopped, Status: "STOPPED"},
		{SourceTopic: "payments", MirrorTopic: "payments", State: MirrorStopped, Status: "STOPPED"},
	}
}

func convergedPartitions() PartitionCounts {
	return PartitionCounts{
		Source: map[string]int{"orders": 3, "payments": 3},
		Target: map[string]int{"orders": 3, "payments": 3},
	}
}

func reconcileConverged(gw *GatewayConfig, groups GroupFacts) *Plan {
	return ReconcileConvert(convertInput(), gw, convergedTopics, convergedTopics, linkMirrors(), convergedPartitions(), LinkFacts{}, ClusterIDs{}, groups)
}

func convertPrecondition(t *testing.T, r Report, name string) PreconditionResult {
	t.Helper()
	for _, p := range r.Preconditions {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("no precondition %q in %+v", name, r.Preconditions)
	return PreconditionResult{}
}

func TestReconcileConvert_HappyPath(t *testing.T) {
	p := reconcileConverged(convertGateway(), trackedGroups())

	if p.Mode != "convert-to-static" {
		t.Fatalf("Mode = %q, want convert", p.Mode)
	}
	if p.Report.Refused() || p.Artifacts == nil || p.NothingToDo {
		t.Fatalf("want a feasible plan with artifacts, got %+v", p)
	}
	if !p.Report.ConvertToStatic {
		t.Error("Report.ConvertToStatic must be set when a conversion has work")
	}
	if len(p.Report.Unchanged) != 2 {
		t.Errorf("Unchanged = %v, want both topics", p.Report.Unchanged)
	}
	fencing := artifactFencing(t, p.Artifacts.FenceRules)
	if len(fencing) != 1 || !isKcpConvertFence(fencing[0]) {
		t.Errorf("fence artifact fencing = %v, want exactly kcp's convert fence", fencing)
	}
	if got := artifactFencing(t, p.Artifacts.RollbackFenceRules); len(got) != 0 {
		t.Errorf("rollback artifact fencing = %v, want none", got)
	}
	route := switchedRoute(t, p.Artifacts.SwitchoverRules)
	if sd, _ := route["streamingDomain"].(map[string]any); sd["name"] != "cc" || sd["bootstrapServerId"] != "CC" {
		t.Errorf("switched streamingDomain = %v, want cc/CC", route["streamingDomain"])
	}
	if !p.Artifacts.RollbackAllowed {
		t.Error("a conversion promotes nothing, so rollback is always allowed before the switch")
	}
	if p.Artifacts.FencedAtStart {
		t.Error("FencedAtStart must be false on a route kcp hasn't fenced")
	}
}

func TestReconcileConvert_UntrackedConvergedTopicIsSilent(t *testing.T) {
	// A converged topic nobody commits on (e.g. _schemas) adds no warning.
	p := reconcileConverged(convertGateway(), GroupFacts{})
	if p.Report.Refused() || len(p.Report.Warnings) != 0 {
		t.Fatalf("got %+v, want a clean plan", p.Report)
	}
}

// A link topic two groups commit on is one topic: checked once, reported once.
func TestReconcileConvert_ALinkTopicTwoGroupsCommitOnIsReportedOnce(t *testing.T) {
	groups := GroupFacts{TrackedTopics: map[string][]string{
		"orders-app": {"orders", "payments"},
		"audit-app":  {"orders"},
	}}
	p := reconcileConverged(convertGateway(), groups)

	if p.Report.Refused() {
		t.Fatalf("got %+v, want a clean plan", p.Report)
	}
	count := map[string]int{}
	for _, tv := range p.Report.Unchanged {
		count[tv.Topic]++
	}
	if count["orders"] != 1 || count["payments"] != 1 || len(p.Report.Unchanged) != 2 {
		t.Errorf("Unchanged topic counts = %v, want orders and payments once each", count)
	}
}

func TestJoinCapped(t *testing.T) {
	names := func(n int) []string {
		var out []string
		for i := 1; i <= n; i++ {
			out = append(out, fmt.Sprintf("t%02d", i))
		}
		return out
	}
	for _, tc := range []struct {
		n    int
		want string
	}{
		{0, ""},
		{1, "t01"},
		{20, strings.Join(names(20), ", ")}, // exactly the cap: everything shown, no tail
		{21, strings.Join(names(20), ", ") + " and 1 more"},
		{25, strings.Join(names(20), ", ") + " and 5 more"},
	} {
		if got := joinCapped(names(tc.n), 20); got != tc.want {
			t.Errorf("joinCapped(%d names, 20) = %q, want %q", tc.n, got, tc.want)
		}
	}
}

func TestReconcileConvert_RefusesWhenTheSourceGroupListingIsIncomplete(t *testing.T) {
	groups := trackedGroups()
	groups.SourceListingIncomplete = "the source credential cannot describe arbitrary consumer groups"

	p := reconcileConverged(convertGateway(), groups)

	if !p.Report.Refused() || p.Artifacts != nil {
		t.Fatal("a conversion whose source group listing may be partial must refuse: a hidden group's topics are never verified")
	}
	pc := convertPrecondition(t, p.Report, SourceGroupVisibilityCheckName)
	if pc.OK || !strings.Contains(pc.Detail, "cannot describe arbitrary consumer groups") {
		t.Errorf("visibility precondition = %+v, want a failure carrying the reason", pc)
	}
}

func TestReconcileConvert_RefusesWhenTheDestinationGroupListingIsIncomplete(t *testing.T) {
	groups := trackedGroups()
	groups.TargetListingIncomplete = "the destination credential cannot describe arbitrary consumer groups"

	p := reconcileConverged(convertGateway(), groups)

	if !p.Report.Refused() || p.Artifacts != nil {
		t.Fatal("a destination group listing that may be partial must refuse: a hidden active group is a missed split-brain")
	}
	pc := convertPrecondition(t, p.Report, TargetGroupVisibilityCheckName)
	if pc.OK || !strings.Contains(pc.Detail, "destination credential cannot describe arbitrary consumer groups") {
		t.Errorf("visibility precondition = %+v, want a failure carrying the reason", pc)
	}
	if src := convertPrecondition(t, p.Report, SourceGroupVisibilityCheckName); !src.OK {
		t.Errorf("source visibility = %+v, want it unaffected by the destination", src)
	}
}

func TestReconcileConvert_RefusesWhenACredentialCannotDescribeEveryTopic(t *testing.T) {
	for _, tc := range []struct {
		side   string
		set    func(*GroupFacts, string)
		name   string
		others []string // the other visibility preconditions, which must stay unaffected
	}{
		{"source", func(g *GroupFacts, r string) { g.SourceTopicsIncomplete = r }, SourceTopicVisibilityCheckName,
			[]string{SourceGroupVisibilityCheckName, TargetGroupVisibilityCheckName, TargetTopicVisibilityCheckName}},
		{"destination", func(g *GroupFacts, r string) { g.TargetTopicsIncomplete = r }, TargetTopicVisibilityCheckName,
			[]string{SourceGroupVisibilityCheckName, TargetGroupVisibilityCheckName, SourceTopicVisibilityCheckName}},
	} {
		t.Run(tc.side, func(t *testing.T) {
			groups := trackedGroups()
			tc.set(&groups, "the "+tc.side+" credential cannot describe arbitrary topics")

			p := reconcileConverged(convertGateway(), groups)

			if !p.Report.Refused() || p.Artifacts != nil {
				t.Fatal("a credential that may not describe every topic silently loses topics from the offset fetch: refuse")
			}
			pc := convertPrecondition(t, p.Report, tc.name)
			if pc.OK || !strings.Contains(pc.Detail, "cannot describe arbitrary topics") {
				t.Errorf("%s = %+v, want a failure carrying the reason", tc.name, pc)
			}
			for _, other := range tc.others {
				if o := convertPrecondition(t, p.Report, other); !o.OK {
					t.Errorf("%s = %+v, want it unaffected", other, o)
				}
			}
		})
	}
}

func TestReconcileConvert_CompleteTopicVisibilityPasses(t *testing.T) {
	p := reconcileConverged(convertGateway(), trackedGroups())

	for _, name := range []string{SourceTopicVisibilityCheckName, TargetTopicVisibilityCheckName} {
		if pc := convertPrecondition(t, p.Report, name); !pc.OK {
			t.Errorf("%s = %+v, want a pass", name, pc)
		}
	}
}

func TestReconcileConvert_CompleteGroupListingsPass(t *testing.T) {
	p := reconcileConverged(convertGateway(), trackedGroups())

	for _, name := range []string{SourceGroupVisibilityCheckName, TargetGroupVisibilityCheckName} {
		if pc := convertPrecondition(t, p.Report, name); !pc.OK {
			t.Errorf("%s = %+v, want a pass", name, pc)
		}
	}
}

func TestReconcileConvert_RefusesSplitBrain(t *testing.T) {
	groups := trackedGroups()
	groups.TargetStates = map[string]string{"orders-app": "Stable"}

	p := reconcileConverged(convertGateway(), groups)

	if !p.Report.Refused() {
		t.Fatal("an in-scope group active on the destination must refuse")
	}
	if pc := convertPrecondition(t, p.Report, GroupSplitBrainCheckName); pc.OK {
		t.Errorf("split-brain precondition = %+v, want a failure", pc)
	}
}

func TestReconcileConvert_RefusesAShareGroupNameClash(t *testing.T) {
	groups := trackedGroups()
	groups.TargetStates = map[string]string{"orders-app": "Empty"}
	groups.TargetTypes = map[string]string{"orders-app": "share"}

	p := reconcileConverged(convertGateway(), groups)

	if !p.Report.Refused() {
		t.Fatal("an in-scope group held as a share group on the destination must refuse")
	}
	if pc := convertPrecondition(t, p.Report, GroupShareClashCheckName); pc.OK {
		t.Errorf("share-clash precondition = %+v, want a failure", pc)
	}
}

func TestReconcileConvert_IdleDestinationGroupWarns(t *testing.T) {
	groups := trackedGroups()
	groups.TargetStates = map[string]string{"orders-app": "Empty"}

	p := reconcileConverged(convertGateway(), groups)

	if p.Report.Refused() {
		t.Fatalf("an Empty destination group must not refuse, got %+v", p.Report)
	}
	if len(p.Report.Warnings) != 1 || !strings.Contains(p.Report.Warnings[0], "orders-app") {
		t.Errorf("warnings = %v, want one naming orders-app", p.Report.Warnings)
	}
}

func TestReconcileConvert_ResumeAlreadyFenced(t *testing.T) {
	gw := convertGateway()
	gw.Route.Rules["fencing"] = []any{map[string]any{"topicPatterns": []any{".*"}, "blocked": true}}

	p := reconcileConverged(gw, GroupFacts{})

	if p.Report.Refused() || p.Artifacts == nil {
		t.Fatalf("a resume after the fence must still plan, got %+v", p.Report)
	}
	if !p.Artifacts.FencedAtStart {
		t.Error("FencedAtStart must be true when the route already carries kcp's convert fence")
	}
	if got := artifactFencing(t, p.Artifacts.FenceRules); len(got) != 1 {
		t.Errorf("fence artifact fencing = %v, want one convert fence, not two", got)
	}
	if got := artifactFencing(t, p.Artifacts.RollbackFenceRules); len(got) != 0 {
		t.Errorf("rollback artifact fencing = %v, want kcp's fence removed", got)
	}
}

func TestReconcileConvert_RefusesAFenceKcpDidNotWrite(t *testing.T) {
	gw := convertGateway()
	gw.Route.Rules["fencing"] = []any{map[string]any{"topics": []any{"orders"}, "blocked": true, "trafficType": "PRODUCE"}}

	p := reconcileConverged(gw, GroupFacts{})

	if !p.Report.Refused() {
		t.Fatal("an operator fence the switch would drop must refuse")
	}
	if pc := convertPrecondition(t, p.Report, "route has no fence kcp didn't write"); pc.OK {
		t.Errorf("foreign-fence precondition = %+v, want a failure", pc)
	}
}

// A topic-based migration batch that stopped after promote leaves its own fence ({topics, blocked}) on its
// still-source-routed topics. Removing that fence by hand sends producers back to a source copy the link no
// longer mirrors, so the refusal must not just say "remove": it points at finishing the batch.
func TestReconcileConvert_ForeignFenceAdviceCoversAnUnfinishedBatch(t *testing.T) {
	gw := convertGateway()
	gw.Route.Rules["fencing"] = []any{map[string]any{"topics": []any{"orders"}, "blocked": true}}

	p := reconcileConverged(gw, GroupFacts{})

	pc := convertPrecondition(t, p.Report, "route has no fence kcp didn't write")
	if pc.OK {
		t.Fatalf("foreign-fence precondition = %+v, want a failure", pc)
	}
	if strings.Contains(pc.Detail, "so remove them first") {
		t.Errorf("detail = %q must not tell the operator to just remove the fence", pc.Detail)
	}
	for _, want := range []string{"topic-based migration batch", "kcp migration cutover execute"} {
		if !strings.Contains(pc.Detail, want) {
			t.Errorf("detail = %q, want it to contain %q", pc.Detail, want)
		}
	}
}

func TestReconcileConvert_RefusesWithoutTargetAuth(t *testing.T) {
	gw := convertGateway()
	delete(gw.Route.Raw["security"].(map[string]any)["cluster"].(map[string]any), "cc")

	p := reconcileConverged(gw, GroupFacts{})

	if pc := convertPrecondition(t, p.Report, "route carries auth for the target domain"); pc.OK {
		t.Errorf("target-auth precondition = %+v, want a failure", pc)
	}
}

func TestReconcileConvert_RefusesATargetBindingWithoutABootstrapID(t *testing.T) {
	gw := convertGateway()
	gw.Route.Raw["streamingDomains"] = []any{
		map[string]any{"name": "msk", "bootstrapServerId": "MSK"},
		map[string]any{"name": "cc"},
	}

	p := reconcileConverged(gw, GroupFacts{})

	if pc := convertPrecondition(t, p.Report, "target binding carries a bootstrap server id"); pc.OK {
		t.Errorf("bootstrap-id precondition = %+v, want a failure", pc)
	}
}

func TestReconcileConvert_AlreadyStaticOnTargetIsNothingToDo(t *testing.T) {
	gw := staticGateway()
	gw.Route.Raw["streamingDomain"] = map[string]any{"name": "cc", "bootstrapServerId": "cc-bootstrap"}

	p := reconcileConverged(gw, GroupFacts{})

	if p.Report.Refused() || !p.NothingToDo || p.Artifacts != nil {
		t.Fatalf("a completed conversion must re-reconcile to nothing to do, got %+v", p)
	}
	if p.Mode != "convert-to-static" {
		t.Errorf("Mode = %q, want convert", p.Mode)
	}
}

func TestReconcileConvert_StaticElsewhereIsRefused(t *testing.T) {
	p := reconcileConverged(staticGateway(), GroupFacts{}) // static, bound to msk

	if !p.Report.Refused() {
		t.Fatal("a static route bound to another domain has nothing to convert and must refuse")
	}
}

func TestReconcile_RefusesAConversionInput(t *testing.T) {
	p := Reconcile(convertInput(), dynGateway(), nil, nil, nil, LinkFacts{}, ClusterIDs{}, nil, "")

	if !p.Report.Refused() || p.Artifacts != nil {
		t.Fatal("Reconcile must refuse an input with ConvertTo set, never plan it as a topic migration")
	}
}

// ReconcileConvert runs only a dynamic-to-static conversion; any other declared
// type (or none) is refused before anything else.
func TestReconcileConvert_RefusesANonStaticTarget(t *testing.T) {
	for _, to := range []MigrationType{TypeDynamic, "", TypeStatic} {
		t.Run(string(to), func(t *testing.T) {
			in := convertInput()
			in.Type = to

			p := ReconcileConvert(in, convertGateway(), convergedTopics, convergedTopics, linkMirrors(), convergedPartitions(), LinkFacts{}, ClusterIDs{}, GroupFacts{})

			if !p.Report.Refused() || p.Artifacts != nil || p.NothingToDo {
				t.Fatalf("Type %q must refuse, got %+v", to, p)
			}
			pc := convertPrecondition(t, p.Report, "conversion target is static")
			if pc.OK || !strings.Contains(pc.Detail, `"`+string(to)+`"`) {
				t.Errorf("precondition = %+v, want a failure naming %q", pc, to)
			}
		})
	}
	// Also refused on a route that is already static on the target: the
	// strategy never reports nothing-to-do for a conversion it doesn't run.
	gw := staticGateway()
	gw.Route.Raw["streamingDomain"] = map[string]any{"name": "cc", "bootstrapServerId": "cc-bootstrap"}
	in := convertInput()
	in.Type = TypeDynamic
	if p := ReconcileConvert(in, gw, convergedTopics, convergedTopics, linkMirrors(), convergedPartitions(), LinkFacts{}, ClusterIDs{}, GroupFacts{}); !p.Report.Refused() || p.NothingToDo {
		t.Fatalf("Type dynamic on a static route must refuse, got %+v", p)
	}
}

const routeFenceCheckName = "route has no route-level fence"

// A route-level fence on the dynamic route is carried into the static route
// unchanged, where the gateway would enforce it; the conversion refuses it.
func TestReconcileConvert_RefusesARouteLevelFence(t *testing.T) {
	gw := convertGateway()
	gw.Route.Raw["fence"] = map[string]any{"scope": "ALL", "errorCode": "BROKER_NOT_AVAILABLE"}

	p := reconcileConverged(gw, GroupFacts{})

	if !p.Report.Refused() || p.Artifacts != nil {
		t.Fatal("a route-level fence the static route would enforce must refuse the conversion")
	}
	pc := convertPrecondition(t, p.Report, routeFenceCheckName)
	if pc.OK {
		t.Fatalf("route-fence precondition = %+v, want a failure", pc)
	}
	for _, want := range []string{"migration-route", `"scope":"ALL"`, "remove it"} {
		if !strings.Contains(pc.Detail, want) {
			t.Errorf("detail = %q, want it to contain %q", pc.Detail, want)
		}
	}
}

// An inert route-level fence (empty, or scope NONE as the CRD may default it)
// blocks nothing and does not refuse.
func TestReconcileConvert_InertRouteLevelFencePasses(t *testing.T) {
	for name, fence := range map[string]map[string]any{
		"empty":      {},
		"scope NONE": {"scope": "NONE"},
		"scope none": {"scope": "none", "errorCode": "BROKER_NOT_AVAILABLE"},
	} {
		t.Run(name, func(t *testing.T) {
			gw := convertGateway()
			gw.Route.Raw["fence"] = fence

			p := reconcileConverged(gw, GroupFacts{})

			if p.Report.Refused() || p.Artifacts == nil {
				t.Fatalf("an inert route-level fence must not refuse, got %+v", p.Report)
			}
			if pc := convertPrecondition(t, p.Report, routeFenceCheckName); !pc.OK {
				t.Errorf("route-fence precondition = %+v, want a pass", pc)
			}
		})
	}
}

// A completed conversion re-reconciles to nothing to do only when the static
// route is unfenced; a static route on the target that carries a live fence is
// refused, never reported as done.
func TestReconcileConvert_AlreadyStaticOnTargetWithAFenceIsRefused(t *testing.T) {
	gw := staticGateway()
	gw.Route.Raw["streamingDomain"] = map[string]any{"name": "cc", "bootstrapServerId": "cc-bootstrap"}
	gw.Route.Raw["fence"] = map[string]any{"scope": "ALL", "errorCode": "BROKER_NOT_AVAILABLE"}

	p := reconcileConverged(gw, GroupFacts{})

	if p.NothingToDo {
		t.Fatal("a fenced static route must not be reported as nothing to do")
	}
	if !p.Report.Refused() {
		t.Fatal("a fenced static route on the target must refuse")
	}
	if pc := convertPrecondition(t, p.Report, routeFenceCheckName); pc.OK {
		t.Errorf("route-fence precondition = %+v, want a failure", pc)
	}
}

// An inert fence on a completed conversion is still nothing to do.
func TestReconcileConvert_AlreadyStaticOnTargetWithAnInertFenceIsNothingToDo(t *testing.T) {
	gw := staticGateway()
	gw.Route.Raw["streamingDomain"] = map[string]any{"name": "cc", "bootstrapServerId": "cc-bootstrap"}
	gw.Route.Raw["fence"] = map[string]any{"scope": "NONE"}

	p := reconcileConverged(gw, GroupFacts{})

	if p.Report.Refused() || !p.NothingToDo {
		t.Fatalf("an inert fence on a completed conversion is still nothing to do, got %+v", p)
	}
}

func TestReconcileConvert_RefusesALinkTopicThatIsNotPromoted(t *testing.T) {
	mirrors := linkMirrors()
	mirrors[0].State, mirrors[0].Status = MirrorActive, "ACTIVE"

	p := ReconcileConvert(convertInput(), convertGateway(), convergedTopics, convergedTopics, mirrors, convergedPartitions(), LinkFacts{}, ClusterIDs{}, trackedGroups())

	if !p.Report.Refused() || p.Artifacts != nil {
		t.Fatal("an unpromoted link topic must refuse the conversion")
	}
	if len(p.Report.FailFast) != 1 || p.Report.FailFast[0].Topic != "orders" {
		t.Fatalf("FailFast = %v, want orders", p.Report.FailFast)
	}
	for _, pc := range p.Report.Preconditions {
		if pc.Name == GroupScopeCheckName || pc.Name == GroupSplitBrainCheckName {
			t.Errorf("precondition %q ran, want the group stages skipped after a link topic refusal", pc.Name)
		}
	}
}

func TestReconcileConvert_RefusesAGroupCommittingOutsideTheLink(t *testing.T) {
	topics := append([]string{"refunds"}, convergedTopics...)
	groups := trackedGroups()
	groups.TrackedTopics["refunds-app"] = []string{"refunds"}

	p := ReconcileConvert(convertInput(), convertGateway(), topics, convergedTopics, linkMirrors(), convergedPartitions(), LinkFacts{}, ClusterIDs{}, groups)

	if !p.Report.Refused() || p.Artifacts != nil {
		t.Fatal("a group committing outside the link must refuse the conversion")
	}
	if pc := convertPrecondition(t, p.Report, GroupScopeCheckName); pc.OK || !strings.Contains(pc.Detail, "refunds-app (refunds)") {
		t.Errorf("group rule = %+v, want a failure naming refunds-app and refunds", pc)
	}
}

func TestReconcileConvert_UntrackedTopicOffTheLinkWarnsOnly(t *testing.T) {
	topics := append([]string{"_schemas"}, convergedTopics...)

	p := ReconcileConvert(convertInput(), convertGateway(), topics, convergedTopics, linkMirrors(), convergedPartitions(), LinkFacts{}, ClusterIDs{}, trackedGroups())

	if p.Report.Refused() || p.Artifacts == nil {
		t.Fatalf("an untracked topic off the link must not refuse, got %+v", p.Report)
	}
	if len(p.Report.Warnings) != 1 || !strings.Contains(p.Report.Warnings[0], "_schemas") {
		t.Fatalf("warnings = %v, want one naming _schemas", p.Report.Warnings)
	}
}

func TestReconcileConvert_VisibilityRefusalStopsBeforeTheLinkChecks(t *testing.T) {
	mirrors := linkMirrors()
	mirrors[0].State = MirrorActive // would refuse, if the link checks ran
	groups := trackedGroups()
	groups.SourceTopicsIncomplete = "the source credential cannot describe arbitrary topics"

	p := ReconcileConvert(convertInput(), convertGateway(), convergedTopics, convergedTopics, mirrors, convergedPartitions(), LinkFacts{}, ClusterIDs{}, groups)

	if !p.Report.Refused() {
		t.Fatal("a denied visibility probe must refuse")
	}
	if len(p.Report.FailFast) != 0 || len(p.Report.Unchanged) != 0 {
		t.Errorf("FailFast = %v, Unchanged = %v: the link checks read listings the probe says may be partial, so they must not run", p.Report.FailFast, p.Report.Unchanged)
	}
}

func TestReconcileConvert_RouteRefusalStopsBeforeVisibility(t *testing.T) {
	gw := convertGateway()
	delete(gw.Route.Raw["security"].(map[string]any)["cluster"].(map[string]any), "cc") // no auth for the target domain
	groups := trackedGroups()
	groups.SourceListingIncomplete = "would also refuse"

	p := reconcileConverged(gw, groups)

	if !p.Report.Refused() {
		t.Fatal("a route without target auth must refuse")
	}
	for _, pc := range p.Report.Preconditions {
		if pc.Name == SourceGroupVisibilityCheckName {
			t.Errorf("visibility precondition ran after a route refusal: %+v", p.Report.Preconditions)
		}
	}
}

func TestReconcileConvert_RefusesWhenTheDestinationCannotWriteOffsets(t *testing.T) {
	groups := trackedGroups()
	groups.TargetCommitDenied = "the destination credential cannot commit offsets for arbitrary consumer groups and topics"

	p := reconcileConverged(convertGateway(), groups)

	if !p.Report.Refused() || p.Artifacts != nil {
		t.Fatal("a destination credential that cannot write offsets must refuse before the fence, not fail in sync_offsets after it")
	}
	pc := convertPrecondition(t, p.Report, TargetOffsetCommitCheckName)
	if pc.OK || !strings.Contains(pc.Detail, "cannot commit offsets") {
		t.Errorf("offset-write precondition = %+v, want a failure carrying the reason", pc)
	}
	for _, other := range []string{SourceGroupVisibilityCheckName, TargetGroupVisibilityCheckName, SourceTopicVisibilityCheckName, TargetTopicVisibilityCheckName} {
		if o := convertPrecondition(t, p.Report, other); !o.OK {
			t.Errorf("%s = %+v, want it unaffected", other, o)
		}
	}
	if n := len(p.Report.Unchanged) + len(p.Report.FailFast); n != 0 {
		t.Errorf("the credential stage must stop before the link checks; %d topic(s) were evaluated", n)
	}
}

func TestReconcileConvert_OffsetWritePermissionPasses(t *testing.T) {
	p := reconcileConverged(convertGateway(), trackedGroups())

	if pc := convertPrecondition(t, p.Report, TargetOffsetCommitCheckName); !pc.OK {
		t.Errorf("%s = %+v, want a pass", TargetOffsetCommitCheckName, pc)
	}
	if p.Report.Refused() {
		t.Fatalf("a converged route with full credentials must plan, got %+v", p.Report)
	}
}

// fencedConvertGateway is convertGateway after a previous run's fence step:
// kcp's wildcard convert fence heads rules.fencing.
func fencedConvertGateway() *GatewayConfig {
	gw := convertGateway()
	gw.Route.Rules["fencing"] = []any{map[string]any{"topicPatterns": []any{".*"}, "blocked": true}}
	return gw
}

const leftFencedWarning = "still carries kcp's conversion fence"

func leftFencedWarnings(r Report) []string {
	var out []string
	for _, w := range r.Warnings {
		if strings.Contains(w, leftFencedWarning) {
			out = append(out, w)
		}
	}
	return out
}

// TestReconcileConvert_ARefusalOnARouteKcpLeftFencedSaysSo — a previous run
// fenced the route and died (or failed to unfence); a rerun that refuses
// returns no artifacts, so nothing would remove the fence. The operator must
// be told the route is blocking every topic, on every refusal stage after the
// route is known to be dynamic.
func TestReconcileConvert_ARefusalOnARouteKcpLeftFencedSaysSo(t *testing.T) {
	cases := map[string]func() *Plan{
		"route checks (CheckPreconditions)": func() *Plan {
			return ReconcileConvert(convertInput(), fencedConvertGateway(), convergedTopics, convergedTopics, linkMirrors(), convergedPartitions(), LinkFacts{OffsetSyncEnabled: true}, ClusterIDs{}, trackedGroups())
		},
		"route checks (conversion's own)": func() *Plan {
			gw := fencedConvertGateway()
			delete(gw.Route.Raw["security"].(map[string]any)["cluster"].(map[string]any), "cc")
			return reconcileConverged(gw, trackedGroups())
		},
		"credential stage": func() *Plan {
			groups := trackedGroups()
			groups.TargetCommitDenied = "the destination credential cannot commit offsets"
			return reconcileConverged(fencedConvertGateway(), groups)
		},
		"link scope": func() *Plan {
			mirrors := linkMirrors()
			mirrors[0].State, mirrors[0].Status = MirrorActive, "ACTIVE"
			return ReconcileConvert(convertInput(), fencedConvertGateway(), convergedTopics, convergedTopics, mirrors, convergedPartitions(), LinkFacts{}, ClusterIDs{}, trackedGroups())
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			p := run()
			if !p.Report.Refused() || p.Artifacts != nil {
				t.Fatalf("want a refusal, got %+v", p.Report)
			}
			got := leftFencedWarnings(p.Report)
			if len(got) != 1 {
				t.Fatalf("warnings = %v, want one saying the route is still fenced", p.Report.Warnings)
			}
			want := `route "migration-route" still carries kcp's conversion fence (rules.fencing topicPatterns ['.*']), so it is blocking every topic on the route; fix the refusal above and re-run (kcp keeps or lifts the fence as the run proceeds), or remove kcp's entry from the route's rules.fencing by hand to restore traffic now`
			if got[0] != want {
				t.Errorf("warning = %q, want %q", got[0], want)
			}
		})
	}
}

func TestReconcileConvert_ARefusalOnAnUnfencedRouteHasNoFenceWarning(t *testing.T) {
	groups := trackedGroups()
	groups.TargetCommitDenied = "the destination credential cannot commit offsets"

	p := reconcileConverged(convertGateway(), groups)

	if !p.Report.Refused() {
		t.Fatal("want a refusal")
	}
	if got := leftFencedWarnings(p.Report); len(got) != 0 {
		t.Errorf("warnings = %v, want none about a fence the route does not carry", got)
	}
}

func TestReconcileConvert_APassOnARouteKcpFencedHasNoFenceWarning(t *testing.T) {
	p := reconcileConverged(fencedConvertGateway(), trackedGroups())

	if p.Report.Refused() || p.Artifacts == nil || !p.Artifacts.FencedAtStart {
		t.Fatalf("want a plan resuming from the fence, got %+v", p.Report)
	}
	if got := leftFencedWarnings(p.Report); len(got) != 0 {
		t.Errorf("warnings = %v, want none: the run proceeds and keeps or lifts the fence itself", got)
	}
}

// A non-conversion declared type is refused before anything else.
func TestReconcileConvert_NonConversionTypeIsRefused(t *testing.T) {
	plan := ReconcileConvert(ReconcileInput{Type: TypeDynamic, Route: "migration-route", TargetDomain: "cc"},
		dynGateway(), nil, nil, nil, PartitionCounts{}, LinkFacts{}, ClusterIDs{}, GroupFacts{})
	if !plan.Report.Refused() {
		t.Fatal("a non-conversion type must be refused")
	}
	if got := plan.Report.Preconditions[0].Name; got != convertTargetCheckName {
		t.Fatalf("first precondition = %q, want %q", got, convertTargetCheckName)
	}
}

// destinationConvertGateway is convertGateway with coordination.group on the
// destination domain (cc).
func destinationConvertGateway() *GatewayConfig {
	gw := convertGateway()
	gw.Route.Rules["routing"].(map[string]any)["coordination"].(map[string]any)["group"] = "cc"
	return gw
}

func TestReconcileConvert_DestinationCoordination_DirectPlan(t *testing.T) {
	gw := destinationConvertGateway()
	// Group facts that would refuse a full conversion three times over: a
	// partial source listing, a group committing off the link and an in-scope
	// group active on the destination. Direct mode moves no group, so none of
	// them is checked.
	groups := GroupFacts{
		TrackedTopics:           map[string][]string{"orders-app": {"orders", "payments"}, "stray-app": {"refunds"}},
		TargetStates:            map[string]string{"orders-app": "Stable"},
		TargetTypes:             map[string]string{"orders-app": "share"},
		SourceListingIncomplete: "the source credential cannot describe arbitrary consumer groups",
		TargetCommitDenied:      "the destination credential cannot write offsets",
	}

	p := reconcileConverged(gw, groups)

	if p.Report.Refused() || p.Artifacts == nil || p.NothingToDo {
		t.Fatalf("want a feasible direct plan, got %+v", p)
	}
	if p.GroupsMove {
		t.Error("Plan.GroupsMove must be false when coordination is on the destination")
	}
	if !p.Report.ConvertToStatic {
		t.Error("Report.ConvertToStatic must be set: the route still converts")
	}
	if p.Report.Coordination != CoordinationDestination {
		t.Errorf("Report.Coordination = %q, want %q", p.Report.Coordination, CoordinationDestination)
	}
	a := p.Artifacts
	if len(a.SwitchoverRules) == 0 {
		t.Error("SwitchoverRules must be set")
	}
	route := switchedRoute(t, a.SwitchoverRules)
	if sd, _ := route["streamingDomain"].(map[string]any); sd["name"] != "cc" || sd["bootstrapServerId"] != "CC" {
		t.Errorf("switched streamingDomain = %v, want cc/CC", route["streamingDomain"])
	}
	want, err := BuildRestoreDynamicRoute(gw.Route.Raw)
	if err != nil {
		t.Fatalf("BuildRestoreDynamicRoute: %v", err)
	}
	if len(a.RestoreRoute) == 0 || string(a.RestoreRoute) != string(want) {
		t.Errorf("RestoreRoute = %q, want %q", a.RestoreRoute, want)
	}
	if len(a.FenceRules) != 0 || len(a.RollbackFenceRules) != 0 {
		t.Errorf("direct mode has no fence: FenceRules = %q, RollbackFenceRules = %q", a.FenceRules, a.RollbackFenceRules)
	}
	if a.FencedAtStart {
		t.Error("FencedAtStart must be false in direct mode")
	}
	// The link-topic checks read partition counts, so the topic credentials
	// are checked; nothing about a group is.
	for _, name := range []string{SourceTopicVisibilityCheckName, TargetTopicVisibilityCheckName} {
		if pc := convertPrecondition(t, p.Report, name); !pc.OK {
			t.Errorf("%s = %+v, want a pass", name, pc)
		}
	}
	for _, name := range []string{
		SourceGroupVisibilityCheckName, TargetGroupVisibilityCheckName, TargetOffsetCommitCheckName,
		GroupScopeCheckName, GroupSplitBrainCheckName, GroupShareClashCheckName,
	} {
		for _, pc := range p.Report.Preconditions {
			if pc.Name == name {
				t.Errorf("direct mode must not run %q, got %+v", name, pc)
			}
		}
	}
	if pc := convertPrecondition(t, p.Report, PromotedTopicsCheckName); !pc.OK {
		t.Errorf("%s = %+v, want a pass", PromotedTopicsCheckName, pc)
	}
	if len(p.Report.Unchanged) != 2 {
		t.Errorf("Unchanged = %v, want both link topics checked", p.Report.Unchanged)
	}
}

func TestReconcileConvert_DestinationCoordination_LinkTopicChecksStillRefuse(t *testing.T) {
	mirrors := linkMirrors()
	mirrors[0].State, mirrors[0].Status = MirrorActive, "ACTIVE"
	p := ReconcileConvert(convertInput(), destinationConvertGateway(), convergedTopics, convergedTopics, mirrors,
		convergedPartitions(), LinkFacts{}, ClusterIDs{}, GroupFacts{})
	if !p.Report.Refused() || p.Artifacts != nil {
		t.Fatalf("an unpromoted link topic must refuse a direct conversion too, got %+v", p)
	}
}

func TestReconcileConvert_SourceCoordination_GroupsMove(t *testing.T) {
	p := reconcileConverged(convertGateway(), trackedGroups())

	if p.Report.Refused() || p.Artifacts == nil {
		t.Fatalf("want a feasible plan, got %+v", p)
	}
	if !p.GroupsMove {
		t.Error("Plan.GroupsMove must be true when coordination is on the source")
	}
	if p.Report.Coordination != CoordinationSource {
		t.Errorf("Report.Coordination = %q, want %q", p.Report.Coordination, CoordinationSource)
	}
	if len(p.Artifacts.FenceRules) == 0 || len(p.Artifacts.RollbackFenceRules) == 0 {
		t.Error("the full conversion keeps its fence and rollback artifacts")
	}
	if len(p.Artifacts.RestoreRoute) != 0 {
		t.Errorf("RestoreRoute = %q, want none on the full conversion", p.Artifacts.RestoreRoute)
	}
	for _, name := range []string{TargetOffsetCommitCheckName, GroupScopeCheckName, GroupSplitBrainCheckName, GroupShareClashCheckName} {
		if pc := convertPrecondition(t, p.Report, name); !pc.OK {
			t.Errorf("%s = %+v, want a pass", name, pc)
		}
	}
}

// A destination-coordinated route that still carries kcp's convert fence from
// an earlier run is refused: the direct plan has no fence step, and its
// restore would put the fence back.
func TestReconcileConvert_DestinationCoordination_RefusesKcpConvertFence(t *testing.T) {
	gw := fencedConvertGateway()
	gw.Route.Rules["routing"].(map[string]any)["coordination"].(map[string]any)["group"] = "cc"

	p := reconcileConverged(gw, trackedGroups())

	if !p.Report.Refused() {
		t.Fatalf("want a refusal, got %+v", p.Report)
	}
	if p.Artifacts != nil {
		t.Errorf("a refusal has no artifacts, got %+v", p.Artifacts)
	}
	if p.GroupsMove {
		t.Error("GroupsMove must be false on a destination-coordinated route")
	}
	pc := convertPrecondition(t, p.Report, DirectNoConvertFenceCheckName)
	if pc.OK {
		t.Fatalf("%s = %+v, want a failure", DirectNoConvertFenceCheckName, pc)
	}
	want := `route "migration-route" coordinates consumer groups on the destination already, but still carries kcp's conversion fence (rules.fencing topicPatterns ['.*']) from an earlier run, so it is blocking every topic on the route; remove kcp's entry from the route's rules.fencing, or restore the route to the unfenced dynamic route, then re-run`
	if pc.Detail != want {
		t.Errorf("detail =\n%s\nwant\n%s", pc.Detail, want)
	}
}

func TestReconcileConvert_DestinationCoordination_NoFencePassesTheFenceCheck(t *testing.T) {
	p := reconcileConverged(destinationConvertGateway(), GroupFacts{})

	if p.Report.Refused() || p.Artifacts == nil || len(p.Artifacts.RestoreRoute) == 0 {
		t.Fatalf("want a feasible direct plan, got %+v", p.Report)
	}
	if pc := convertPrecondition(t, p.Report, DirectNoConvertFenceCheckName); !pc.OK {
		t.Errorf("%s = %+v, want a pass", DirectNoConvertFenceCheckName, pc)
	}
}

// The groups-move path never runs the direct-mode fence check: it resumes from
// kcp's own fence.
func TestReconcileConvert_SourceCoordination_HasNoDirectFenceCheck(t *testing.T) {
	p := reconcileConverged(fencedConvertGateway(), trackedGroups())
	for _, pc := range p.Report.Preconditions {
		if pc.Name == DirectNoConvertFenceCheckName {
			t.Errorf("source mode must not run %q", pc.Name)
		}
	}
}

// A direct conversion warns about source topics off the cluster link: after the switch their traffic goes to
// the destination, which has no copy of them. It is a warning, never a refusal.
func TestReconcileConvert_DestinationCoordination_WarnsAboutSourceTopicsOffTheLink(t *testing.T) {
	const want = "topic(s) audit, refunds are on the source but not on the cluster link; after the switch the route sends their traffic to the destination, which has no copy of them: migrate them first if anything on this route still reads or writes them"
	source := []string{"orders", "payments", "refunds", "audit"}

	p := ReconcileConvert(convertInput(), destinationConvertGateway(), source, convergedTopics, linkMirrors(),
		convergedPartitions(), LinkFacts{}, ClusterIDs{}, GroupFacts{})

	if p.Report.Refused() || p.Artifacts == nil {
		t.Fatalf("source topics off the link must not refuse a direct conversion, got %+v", p.Report)
	}
	if !slices.Contains(p.Report.Warnings, want) {
		t.Errorf("warnings = %q, want %q", p.Report.Warnings, want)
	}
}

func TestReconcileConvert_DestinationCoordination_NoOffLinkWarningWhenEverySourceTopicIsOnTheLink(t *testing.T) {
	p := reconcileConverged(destinationConvertGateway(), GroupFacts{})

	if p.Report.Refused() || p.Artifacts == nil {
		t.Fatalf("want a feasible direct plan, got %+v", p.Report)
	}
	for _, w := range p.Report.Warnings {
		if strings.Contains(w, "not on the cluster link") {
			t.Errorf("unexpected off-link warning %q", w)
		}
	}
}

// Topics whose names start with '_' are listed in a separate clause, as in the source-mode warning.
func TestReconcileConvert_DestinationCoordination_OffLinkWarningSplitsInternalTopics(t *testing.T) {
	const want = "topic(s) audit are on the source but not on the cluster link; after the switch the route sends their traffic to the destination, which has no copy of them: migrate them first if anything on this route still reads or writes them. Also not on the link, and probably internal (name starts with '_'): _schemas"
	source := []string{"orders", "payments", "audit", "_schemas"}

	p := ReconcileConvert(convertInput(), destinationConvertGateway(), source, convergedTopics, linkMirrors(),
		convergedPartitions(), LinkFacts{}, ClusterIDs{}, GroupFacts{})

	if !slices.Contains(p.Report.Warnings, want) {
		t.Errorf("warnings = %q, want %q", p.Report.Warnings, want)
	}
}

func TestReconcileConvert_RefusesBidirectionalLink(t *testing.T) {
	p := ReconcileConvert(convertInput(), convertGateway(), convergedTopics, convergedTopics, linkMirrors(), convergedPartitions(),
		LinkFacts{Mode: "BIDIRECTIONAL"}, ClusterIDs{}, trackedGroups())
	if !p.Report.Refused() || !hasFailedCheck(p.Report.Preconditions, LinkOneWayCheckName) {
		t.Fatalf("want refused on %q, got %+v", LinkOneWayCheckName, p.Report.Preconditions)
	}
}

func TestCoordinatesOnDestination(t *testing.T) {
	onTarget := destinationConvertGateway()
	staticGw := convertGateway()
	staticGw.Route.Mode = RouteModeStatic
	oneDomain := destinationConvertGateway()
	oneDomain.Route.BoundDomains = []string{"cc"}
	neither := convertGateway()
	neither.Route.Rules["routing"].(map[string]any)["coordination"].(map[string]any)["group"] = "gcp"

	for name, tc := range map[string]struct {
		gw   *GatewayConfig
		want bool
	}{
		"coordination on the target":    {onTarget, true},
		"coordination on the source":    {convertGateway(), false},
		"coordination on neither":       {neither, false},
		"target not bound with another": {oneDomain, false},
		"static route":                  {staticGw, false},
		"no route":                      {&GatewayConfig{}, false},
		"no gateway":                    {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := CoordinatesOnDestination(tc.gw, "cc"); got != tc.want {
				t.Errorf("CoordinatesOnDestination = %v, want %v", got, tc.want)
			}
		})
	}
}

// A direct conversion reads partition counts, so it needs topic DESCRIBE on
// both clusters: a denied topic probe refuses on the visibility check instead
// of surfacing as "partition count could not be read; rerun". Group gaps stay
// irrelevant.
func TestReconcileConvert_DestinationCoordination_RefusesOnTopicVisibility(t *testing.T) {
	for name, tc := range map[string]struct {
		groups GroupFacts
		check  string
	}{
		"source": {GroupFacts{SourceTopicsIncomplete: "the source credential cannot describe arbitrary topics"}, SourceTopicVisibilityCheckName},
		"target": {GroupFacts{TargetTopicsIncomplete: "the destination credential cannot describe arbitrary topics"}, TargetTopicVisibilityCheckName},
	} {
		t.Run(name, func(t *testing.T) {
			p := ReconcileConvert(convertInput(), destinationConvertGateway(), convergedTopics, convergedTopics, linkMirrors(),
				PartitionCounts{}, LinkFacts{}, ClusterIDs{}, tc.groups)
			if !p.Report.Refused() || p.Artifacts != nil {
				t.Fatalf("want a refusal, got %+v", p.Report)
			}
			if pc := convertPrecondition(t, p.Report, tc.check); pc.OK {
				t.Fatalf("%s = %+v, want a failure", tc.check, pc)
			}
			if len(p.Report.FailFast) != 0 {
				t.Errorf("the link-scope checks must not run on partition counts that were never read: %+v", p.Report.FailFast)
			}
		})
	}
}
