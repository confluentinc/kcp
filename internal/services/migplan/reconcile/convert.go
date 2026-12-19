package reconcile

import (
	"fmt"
	"strings"
)

// convertTargetCheckName names the precondition that refuses any other target.
const convertTargetCheckName = "conversion target is static"

// ReconcileConvert reconciles a dynamic-to-static route conversion
// (spec.dynamicToStaticConversion). The cluster link defines its scope: every
// mirror topic on the link, with no selector. It runs in stages and returns at
// the first that refuses: the route checks (CheckPreconditions, then the
// conversion's own: the target binding's bootstrap id, auth for the target
// domain, no fence kcp didn't write, no live route-level fence); the five
// credential checks (ConvertCredentialChecks: the four visibility probes and
// the destination's offset-write probe); then CheckLinkScope — every link
// topic promoted,
// unprefixed, on the destination, routed there and partition-matched; every
// source group committing only on link topics; no in-scope group active on the
// destination. On success the artifacts are the route's rules with kcp's
// convert fence, the route converted to static, and the rules without the
// fence for a rollback, and Plan.GroupsMove is true.
//
// A route that coordinates on the destination moves no group: after the route
// checks it runs only the link topic checks, and its artifacts are the route
// converted to static and the start-of-run dynamic route, whole, for a
// rollback (reconcileConvertDirect); Plan.GroupsMove is false.
//
// A route that is already static and bound to the target is a completed
// conversion: nothing to do — unless it carries a live route-level fence, which
// is refused. A static route bound anywhere else is refused.
func ReconcileConvert(in ReconcileInput, gw *GatewayConfig, sourceTopics, targetTopics []string,
	mirrors []LinkMirror, partitions PartitionCounts, link LinkFacts, ids ClusterIDs, groups GroupFacts) *Plan {

	return applyGatewaySync(reconcileConvert(in, gw, sourceTopics, targetTopics, mirrors, partitions, link, ids, groups), gw)
}

// CoordinatesOnDestination reports whether gw's dynamic route pins consumer
// group coordination on the target domain of a two-domain route: a conversion
// of such a route moves no group (ReconcileConvert plans it directly). The
// facts the plan needs are read before it runs, so the gather asks this to
// skip the reads a direct conversion never uses. False for anything else,
// including a route CheckPreconditions will refuse.
func CoordinatesOnDestination(gw *GatewayConfig, targetDomain string) bool {
	if gw == nil || gw.Route == nil || gw.Route.Mode != RouteModeDynamic || len(gw.Route.BoundDomains) != 2 {
		return false
	}
	bound := false
	for _, d := range gw.Route.BoundDomains {
		bound = bound || d == targetDomain
	}
	if !bound {
		return false
	}
	rt, _ := ParseRules(routingParent(gw.Route.Rules))
	return rt.CoordinationGroup() == targetDomain
}

func reconcileConvert(in ReconcileInput, gw *GatewayConfig, sourceTopics, targetTopics []string,
	mirrors []LinkMirror, partitions PartitionCounts, link LinkFacts, ids ClusterIDs, groups GroupFacts) *Plan {

	report := Report{}

	// This strategy is the dynamic-to-static conversion only; any other
	// declared type must never run it, nor be told a static route is "nothing
	// to do".
	if in.Type != TypeDynamicToStatic {
		report.Preconditions = []PreconditionResult{fail(convertTargetCheckName, fmt.Sprintf(
			"the declared type is %q; this strategy runs a dynamic-to-static conversion only", in.Type))}
		return &Plan{Report: report, Mode: ModeConvertToStatic}
	}

	if gw != nil && gw.Route != nil && gw.Route.Mode == RouteModeStatic {
		if sd, ok := mapField(gw.Route.Raw, "streamingDomain"); ok && stringField(sd, "name") == in.TargetDomain {
			// A completed conversion is nothing to do only while the static
			// route blocks nothing: a live fence there is not "done".
			fenceCheck := routeLevelFenceCheck(gw.Route)
			report.Preconditions = []PreconditionResult{pass("route is already static on the target domain"), fenceCheck}
			if !fenceCheck.OK {
				return &Plan{Report: report, Mode: ModeConvertToStatic}
			}
			return &Plan{Report: report, Mode: ModeConvertToStatic, NothingToDo: true}
		}
		report.Preconditions = []PreconditionResult{fail("route is dynamic", fmt.Sprintf(
			"route %q is static but not bound to targetStreamingDomain %q; there is nothing to convert", gw.Route.Name, in.TargetDomain))}
		return &Plan{Report: report, Mode: ModeConvertToStatic}
	}

	// From here the route is dynamic (or CheckPreconditions refuses it). A
	// refusal returns no artifacts, so this run will not touch the route: if a
	// previous run left kcp's convert fence on it, that fence keeps blocking
	// every topic, and the operator must be told so.
	refused := func() *Plan {
		if gw != nil && gw.Route != nil && gw.Route.Mode == RouteModeDynamic {
			if rules, _ := ParseRules(gw.Route.Rules); rules.HasConvertFence() {
				report.Warnings = append(report.Warnings, fmt.Sprintf(
					"route %q still carries kcp's conversion fence (rules.fencing topicPatterns ['.*']), so it is blocking every topic on the route; fix the refusal above and re-run (kcp keeps or lifts the fence as the run proceeds), or remove kcp's entry from the route's rules.fencing by hand to restore traffic now",
					gw.Route.Name))
			}
		}
		return &Plan{Report: report, Mode: ModeConvertToStatic}
	}

	pcs, view, ok := CheckPreconditions(in, gw, link, ids)
	report.Preconditions = pcs
	if !ok {
		return refused()
	}
	report.Coordination = view.Coordination
	// Groups move only when the route coordinates on the source: with
	// coordination already on the destination, the conversion is a direct
	// switch (no fence, no offset copy, no group checks).
	groupsMove := view.Coordination == CoordinationSource
	rc := gw.Route

	bootstrapID, bound := targetBinding(rc.Raw, in.TargetDomain)
	if bound {
		report.Preconditions = append(report.Preconditions, pass("target binding carries a bootstrap server id"))
	} else {
		report.Preconditions = append(report.Preconditions, fail("target binding carries a bootstrap server id", fmt.Sprintf(
			"route %q's streamingDomains entry for %q has no bootstrapServerId; the static route needs one to bind to", rc.Name, in.TargetDomain)))
	}

	if _, has := stagedAuthFor(rc.Raw, in.TargetDomain); has {
		report.Preconditions = append(report.Preconditions, pass("route carries auth for the target domain"))
	} else {
		report.Preconditions = append(report.Preconditions, fail("route carries auth for the target domain", fmt.Sprintf(
			"route %q has no security.cluster.%s block; the static route needs it to reach the target", rc.Name, in.TargetDomain)))
	}

	base, _ := ParseRules(rc.Rules)
	if foreign := base.ForeignFences(); len(foreign) > 0 {
		report.Preconditions = append(report.Preconditions, fail("route has no fence kcp didn't write", fmt.Sprintf(
			"route %q's rules.fencing has %d entr(ies) kcp didn't write (%s); the conversion drops the rules tree, so they must go first — but find out what each is for before removing it: if one is an unfinished topic-based migration batch, finish that batch (rerun kcp migration cutover execute on its manifest) instead, since removing its fence would send producers back to a source topic the link no longer mirrors",
			rc.Name, len(foreign), renderFences(foreign))))
	} else {
		report.Preconditions = append(report.Preconditions, pass("route has no fence kcp didn't write"))
	}

	// BuildConvertedStaticRoute keeps every other route key, so a route-level
	// fence on the dynamic route would ride into the static route, where the
	// gateway enforces it.
	report.Preconditions = append(report.Preconditions, routeLevelFenceCheck(rc))
	if report.Refused() {
		return refused()
	}

	if !groupsMove {
		return reconcileConvertDirect(report, rc, in, bootstrapID, sourceTopics, targetTopics, mirrors, partitions, view, groups)
	}

	report.Preconditions = append(report.Preconditions, ConvertCredentialChecks(groups)...)
	// A refusal here returns before the link checks, on purpose: they read the
	// group and topic listings, and the visibility preconditions say those may
	// be partial, so their verdict would not be trustworthy. The offset-write
	// check refuses here too: no later check can make up for a credential that
	// will fail the write after the fence. The cost is that an operator who
	// fixes a credential can then meet a second refusal.
	if report.Refused() {
		return refused()
	}

	scope := CheckLinkScope(LinkScopeInput{
		Mirrors:         mirrors,
		SourceTopics:    sourceTopics,
		TargetTopics:    targetTopics,
		Partitions:      partitions,
		View:            view,
		CommittedTopics: groups.TrackedTopics,
		TargetStates:    groups.TargetStates,
		TargetTypes:     groups.TargetTypes,
	})
	report.Unchanged = append(report.Unchanged, scope.Unchanged...)
	report.FailFast = append(report.FailFast, scope.FailFast...)
	report.Preconditions = append(report.Preconditions, scope.Preconditions...)
	if scope.UntrackedTopicsWarning != "" {
		report.Warnings = append(report.Warnings, scope.UntrackedTopicsWarning)
	}
	report.Warnings = append(report.Warnings, scope.Warnings...)
	if report.Refused() {
		return refused()
	}
	// Every link topic is promoted by now, so nothing depends on the link.
	applyLinkHealth(&report, link.Error, false)

	fence, err := base.Clone()
	if err != nil {
		report.Preconditions = append(report.Preconditions, fail("fence rules clone", err.Error()))
		return refused()
	}
	fence.PrependConvertFence()
	rollback, err := base.Clone()
	if err != nil {
		report.Preconditions = append(report.Preconditions, fail("rollback rules clone", err.Error()))
		return refused()
	}
	rollback.DropConvertFence()

	fenceBytes, err := fence.Serialize()
	if err != nil {
		report.Preconditions = append(report.Preconditions, fail("fence rules serialize", err.Error()))
		return refused()
	}
	rollbackBytes, err := rollback.Serialize()
	if err != nil {
		report.Preconditions = append(report.Preconditions, fail("rollback rules serialize", err.Error()))
		return refused()
	}
	switchBytes, err := BuildConvertedStaticRoute(rc.Raw, in.TargetDomain, bootstrapID)
	if err != nil {
		report.Preconditions = append(report.Preconditions, fail("converted route builds", err.Error()))
		return refused()
	}
	// Only the fence artifact is size-checked: the rollback is the same rules
	// minus kcp's fence, so never larger, and the switchover is a route, not a
	// rules block.
	if len(fenceBytes) > MaxRulesBytes {
		report.Preconditions = append(report.Preconditions, fail("rules block within size limit",
			fmt.Sprintf("rules block is %d bytes (> %d)", len(fenceBytes), MaxRulesBytes)))
		return refused()
	}

	report.ConvertToStatic = true
	return &Plan{Report: report, Mode: ModeConvertToStatic, GroupsMove: true, Artifacts: &Artifacts{
		FenceRules:         fenceBytes,
		SwitchoverRules:    switchBytes,
		RollbackFenceRules: rollbackBytes,
		RollbackAllowed:    true,
		FencedAtStart:      base.HasConvertFence(),
	}}
}

// reconcileConvertDirect finishes a conversion of a route that coordinates on
// the destination, once the route checks have passed: no consumer group
// moves, so there are no credential, group, split-brain or share-clash checks,
// no fence and no offset copy. The link topic checks still run (every link
// topic promoted, unprefixed, on the destination, routed there and
// partition-matched). On success the artifacts are the route converted to
// static and the start-of-run dynamic route, whole, for a rollback.
func reconcileConvertDirect(report Report, rc *RouteConfig, in ReconcileInput, bootstrapID string,
	sourceTopics, targetTopics []string, mirrors []LinkMirror, partitions PartitionCounts, view RouteView, groups GroupFacts) *Plan {

	refused := &Plan{Mode: ModeConvertToStatic}

	// No group moves, so no group credential is checked; the link-topic checks
	// below read partition counts, which the gather reads only when both
	// clusters' topic DESCRIBE probes allowed. A denial refuses here, on the
	// credential, rather than later as "partition count could not be read".
	report.Preconditions = append(report.Preconditions,
		checkVisibility(SourceTopicVisibilityCheckName, groups.SourceTopicsIncomplete),
		checkVisibility(TargetTopicVisibilityCheckName, groups.TargetTopicsIncomplete))
	if report.Refused() {
		refused.Report = report
		return refused
	}

	// The direct plan has no fence step and its rollback restores the route
	// whole, so kcp's convert fence left by an earlier run (one that moved
	// groups) would be put back; refuse until the operator removes it.
	if rules, _ := ParseRules(rc.Rules); rules.HasConvertFence() {
		report.Preconditions = append(report.Preconditions, fail(DirectNoConvertFenceCheckName, fmt.Sprintf(
			"route %q coordinates consumer groups on the destination already, but still carries kcp's conversion fence (rules.fencing topicPatterns ['.*']) from an earlier run, so it is blocking every topic on the route; remove kcp's entry from the route's rules.fencing, or restore the route to the unfenced dynamic route, then re-run",
			rc.Name)))
		refused.Report = report
		return refused
	}
	report.Preconditions = append(report.Preconditions, pass(DirectNoConvertFenceCheckName))

	scope := CheckLinkScope(LinkScopeInput{
		Mirrors:         mirrors,
		SourceTopics:    sourceTopics,
		TargetTopics:    targetTopics,
		Partitions:      partitions,
		View:            view,
		SkipGroupChecks: true,
	})
	report.Unchanged = append(report.Unchanged, scope.Unchanged...)
	report.FailFast = append(report.FailFast, scope.FailFast...)
	report.Preconditions = append(report.Preconditions, scope.Preconditions...)
	report.Warnings = append(report.Warnings, scope.Warnings...)
	if wn := directOffLinkWarning(sourceTopics, mirrorTopicSet(mirrors, false)); wn != "" {
		report.Warnings = append(report.Warnings, wn)
	}
	if report.Refused() {
		refused.Report = report
		return refused
	}

	switchBytes, err := BuildConvertedStaticRoute(rc.Raw, in.TargetDomain, bootstrapID)
	if err != nil {
		report.Preconditions = append(report.Preconditions, fail("converted route builds", err.Error()))
		refused.Report = report
		return refused
	}
	restoreBytes, err := BuildRestoreDynamicRoute(rc.Raw)
	if err != nil {
		report.Preconditions = append(report.Preconditions, fail("restore route builds", err.Error()))
		refused.Report = report
		return refused
	}

	report.ConvertToStatic = true
	return &Plan{Report: report, Mode: ModeConvertToStatic, GroupsMove: false, Artifacts: &Artifacts{
		SwitchoverRules: switchBytes,
		RestoreRoute:    restoreBytes,
		RollbackAllowed: true,
	}}
}

// DirectNoConvertFenceCheckName names the direct-mode precondition that
// refuses a destination-coordinated route still carrying kcp's convert fence.
const DirectNoConvertFenceCheckName = "route carries no kcp conversion fence"

// routeLevelFenceCheckName names the precondition that refuses a route-level
// fence on a route being converted (or already converted) to static.
const routeLevelFenceCheckName = "route has no route-level fence"

// routeLevelFenceCheck passes when the route carries no route-level fence, or
// an inert one (empty, or scope NONE as the CRD may default it — see
// isUnfencedStatic). Any other fence — including one that is not a map — would
// be enforced by the gateway once the route is static, so it refuses. kcp never
// writes a route-level fence for a conversion (its fence is a rules.fencing
// entry), so there is no kcp-owned exception here.
func routeLevelFenceCheck(rc *RouteConfig) PreconditionResult {
	v, present := rc.Raw["fence"]
	if !present || v == nil {
		return pass(routeLevelFenceCheckName)
	}
	f, isMap := v.(map[string]any)
	if isMap && isUnfencedStatic(f) {
		return pass(routeLevelFenceCheckName)
	}
	rendered := fmt.Sprintf("%v", v)
	if isMap {
		rendered = renderFence(f)
	}
	return fail(routeLevelFenceCheckName, fmt.Sprintf(
		"route %q carries a route-level fence (%s) that the static route would enforce; remove it before converting",
		rc.Name, rendered))
}

// renderFences renders fencing entries for a refusal message.
func renderFences(entries []any) string {
	out := ""
	for i, e := range entries {
		if i > 0 {
			out += ", "
		}
		if m, ok := e.(map[string]any); ok {
			out += renderFence(m)
		} else {
			out += fmt.Sprintf("%v", e)
		}
	}
	return out
}

// joinCapped joins names for a message, showing at most max and a count of the
// rest.
func joinCapped(names []string, max int) string {
	if len(names) <= max {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:max], ", "), len(names)-max)
}
