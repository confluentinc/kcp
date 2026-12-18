package reconcile

import (
	"fmt"
	"sort"
)

const MaxRulesBytes = 512 * 1024

// reconcileDynamic reconciles a dynamic route. Reconcile dispatches to it or
// to reconcileStatic by the resolved route mode.
func reconcileDynamic(in ReconcileInput, gw *GatewayConfig, sourceTopics, targetTopics []string,
	mirrors map[string]MirrorState, link LinkFacts, ids ClusterIDs) *Plan {

	report := Report{}

	// Run-level gate: the route must be a dynamic route bound to exactly the
	// source and target domains, with coordination pinned to one of them and
	// offset sync off, and the clusters we read must be the real
	// source/destination. A failure here stops the run before any per-topic
	// work. A topic migration never touches groups, so either coordination
	// location runs the same sequence.
	pcs, view, ok := CheckPreconditions(in, gw, link, ids)
	report.Preconditions = pcs
	if !ok {
		return &Plan{Report: report, Mode: ModeDynamic}
	}
	report.Coordination = view.Coordination

	// Resolve the selector (exact names + patterns) to concrete topic names by
	// matching it against the live source topics.
	batch, err := Explode(in.Topics, in.TopicPatterns, sourceTopics)
	if err != nil {
		report.Preconditions = append(report.Preconditions, fail("selector patterns compile", err.Error()))
		return &Plan{Report: report, Mode: ModeDynamic}
	}
	if pc, ok := checkSelectionNotEmpty(batch); !ok {
		report.Preconditions = append(report.Preconditions, pc)
		return &Plan{Report: report, Mode: ModeDynamic}
	}

	srcSet := toSet(sourceTopics)
	tgtSet := toSet(targetTopics)

	// Classify each resolved topic against source/target presence, mirror state
	// and current routing.
	for _, topic := range batch {
		_, onSource := srcSet[topic]
		_, onTarget := tgtSet[topic]
		mirror := mirrors[topic] // zero value MirrorNone if absent
		domain, _ := OwnerRoute(topic, view.Conditions, view.DefaultDomain)
		routesToTarget := domain == view.TargetDomain

		tv := Classify(topic, onSource, onTarget, mirror, routesToTarget)
		switch tv.Verdict {
		case Migratable:
			report.Migratable = append(report.Migratable, tv)
		case SwitchOnly:
			report.SwitchOnly = append(report.SwitchOnly, tv)
		case AwaitStopped:
			report.AwaitStopped = append(report.AwaitStopped, tv)
		case Unchanged:
			report.Unchanged = append(report.Unchanged, tv)
		default:
			report.FailFast = append(report.FailFast, tv)
		}
	}

	// Topic sets for the resume plan:
	//   promote   = topics that still need to reach STOPPED (Active + Pending)
	//   toMigrate = every topic to route to target this run (Active + Pending + already-Stopped)
	// Unchanged topics are already switched and appear in neither.
	promote := topicsOf(report.Migratable, report.AwaitStopped)
	toMigrate := topicsOf(report.Migratable, report.AwaitStopped, report.SwitchOnly)

	// Warn when a topic we are about to migrate already appears in an
	// operator-authored exact-name routing condition: our prepended entry will
	// shadow theirs. Advisory only — we never remove the operator's condition.
	report.Warnings = append(report.Warnings, shadowWarnings(toMigrate, view.Conditions)...)

	applyLinkHealth(&report, link.Error, stillNeedsLink(report))

	// Refusal gate: any failed precondition or fail-fast topic means we emit no
	// artifacts at all (all-or-nothing).
	if report.Refused() {
		return &Plan{Report: report, Mode: ModeDynamic}
	}
	if len(toMigrate) == 0 {
		return &Plan{Report: report, Mode: ModeDynamic, NothingToDo: true}
	}

	// Build both artifacts from one pristine copy of the operator's rules, so the
	// fence and switchover derive independently from the same baseline. Both
	// derive from every topic to migrate (Migratable + AwaitStopped +
	// SwitchOnly) — including already-promoted SwitchOnly topics, since they
	// still need fencing ahead of their switchover and still need to switch.
	base, _ := ParseRules(gw.Route.Rules)
	fence, err := base.Clone()
	if err != nil {
		report.Preconditions = append(report.Preconditions, fail("fence rules clone", err.Error()))
		return &Plan{Report: report, Mode: ModeDynamic}
	}
	fence.PrependFence(toMigrate)

	switchover, err := base.Clone()
	if err != nil {
		report.Preconditions = append(report.Preconditions, fail("switchover rules clone", err.Error()))
		return &Plan{Report: report, Mode: ModeDynamic}
	}
	// The switched state is unfenced for our topics: on a resume the base was
	// pulled already-fenced, so drop kcp's own fence before routing to target
	// (operator fences are preserved). Without this a resumed migration leaves a
	// stale kcp fence on the switched route.
	switchover.DropFence(toMigrate)
	switchover.PrependCondition(toMigrate, view.TargetDomain)

	// The rollback target is the start-of-run rules with kcp's fence for this
	// batch taken out: the start-of-run rules themselves on a fresh run; on a
	// resume, without the fence the interrupted run left (operator fences are
	// preserved).
	rollback, err := base.Clone()
	if err != nil {
		report.Preconditions = append(report.Preconditions, fail("rollback rules clone", err.Error()))
		return &Plan{Report: report, Mode: ModeDynamic}
	}
	rollback.DropFence(toMigrate)

	fenceBytes, err := fence.Serialize()
	if err != nil {
		report.Preconditions = append(report.Preconditions, fail("fence rules serialize", err.Error()))
		return &Plan{Report: report, Mode: ModeDynamic}
	}
	switchBytes, err := switchover.Serialize()
	if err != nil {
		report.Preconditions = append(report.Preconditions, fail("switchover rules serialize", err.Error()))
		return &Plan{Report: report, Mode: ModeDynamic}
	}
	rollbackBytes, err := rollback.Serialize()
	if err != nil {
		report.Preconditions = append(report.Preconditions, fail("rollback rules serialize", err.Error()))
		return &Plan{Report: report, Mode: ModeDynamic}
	}

	// Guardrail: refuse if either serialized rules block exceeds the size limit.
	if len(fenceBytes) > MaxRulesBytes || len(switchBytes) > MaxRulesBytes {
		report.Preconditions = append(report.Preconditions, fail("rules block within size limit",
			fmt.Sprintf("rules block is %d bytes (> %d) — narrow the selector or migrate a smaller batch", max(len(fenceBytes), len(switchBytes)), MaxRulesBytes)))
		return &Plan{Report: report, Mode: ModeDynamic}
	}

	promoteSorted := append([]string(nil), promote...)
	sort.Strings(promoteSorted)
	awaitStoppedSorted := topicsOf(report.AwaitStopped)
	sort.Strings(awaitStoppedSorted)
	return &Plan{Report: report, Mode: ModeDynamic, Artifacts: &Artifacts{PromoteTopics: promoteSorted, AwaitStopped: awaitStoppedSorted,
		FenceRules: fenceBytes, SwitchoverRules: switchBytes, RollbackFenceRules: rollbackBytes, RollbackAllowed: rollbackAllowed(report),
		FencedAtStart: base.HasFence(toMigrate),
		MigrateTopics: sortedCopy(toMigrate)}}
}

// reconcileStatic is the static-route reconciliation strategy. It reuses
// Explode/Classify unchanged: topics resolve against the source cluster's
// live topic list exactly like dynamic mode, and classification uses the
// same truth table, with routesToTarget computed once at the route level
// (view.RoutesToTarget) rather than per-topic — a static route cannot bind
// different topics to different domains. Report.Refused()'s existing
// definition already produces the correct all-or-nothing policy; no new
// refusal logic is needed. Unlike dynamic mode, there is no shadow-warning
// concept (no per-topic routing conditions exist to shadow) and no
// rules-size guardrail (the fragments are a few dozen bytes, never
// realistically oversized). It alone decides whether the run owes an
// offset-sync restore (Report.RestoreOffsetSync), from the manifest's pause
// opt-in and baseline and the link's live offset sync setting.
func reconcileStatic(in ReconcileInput, gw *GatewayConfig, sourceTopics, targetTopics []string,
	mirrors map[string]MirrorState, link LinkFacts, ids ClusterIDs, missingSecrets []string, secretCheckSkipped string) *Plan {

	report := Report{}

	pcs, view, ok := CheckStaticPreconditions(in, gw, link, missingSecrets, secretCheckSkipped, ids)
	report.Preconditions = pcs
	if !ok {
		return &Plan{Report: report, Mode: ModeStatic}
	}

	batch, err := Explode(in.Topics, in.TopicPatterns, sourceTopics)
	if err != nil {
		report.Preconditions = append(report.Preconditions, fail("selector patterns compile", err.Error()))
		return &Plan{Report: report, Mode: ModeStatic}
	}
	if pc, ok := checkSelectionNotEmpty(batch); !ok {
		report.Preconditions = append(report.Preconditions, pc)
		return &Plan{Report: report, Mode: ModeStatic}
	}

	srcSet := toSet(sourceTopics)
	tgtSet := toSet(targetTopics)

	for _, topic := range batch {
		_, onSource := srcSet[topic]
		_, onTarget := tgtSet[topic]
		mirror := mirrors[topic]

		tv := Classify(topic, onSource, onTarget, mirror, view.RoutesToTarget)
		switch tv.Verdict {
		case Migratable:
			report.Migratable = append(report.Migratable, tv)
		case SwitchOnly:
			report.SwitchOnly = append(report.SwitchOnly, tv)
		case AwaitStopped:
			report.AwaitStopped = append(report.AwaitStopped, tv)
		case Unchanged:
			report.Unchanged = append(report.Unchanged, tv)
		default:
			report.FailFast = append(report.FailFast, tv)
		}
	}

	// promote = topics still needing STOPPED (Active+Pending); toMigrate =
	// every topic to migrate, incl. already-promoted SwitchOnly topics. The
	// static fence/switchover fragments are whole-route (no topic list), so
	// only the refusal/no-op gate and the promote set change here.
	promote := topicsOf(report.Migratable, report.AwaitStopped)
	toMigrate := topicsOf(report.Migratable, report.AwaitStopped, report.SwitchOnly)

	applyLinkHealth(&report, link.Error, stillNeedsLink(report))

	if report.Refused() {
		return &Plan{Report: report, Mode: ModeStatic}
	}
	// A restore is owed when the pause is opted in and either this run pauses
	// (a cutover is in flight) or an earlier run's pause was never restored
	// (the link's live offset sync still differs from the baseline).
	restoreOffsetSync := in.PauseConsumerOffsetSync &&
		(len(toMigrate) > 0 || link.OffsetSyncEnabled != in.OffsetSyncBaselineEnabled)
	if len(toMigrate) == 0 {
		report.RestoreOffsetSync = restoreOffsetSync
		return &Plan{Report: report, Mode: ModeStatic, NothingToDo: !restoreOffsetSync}
	}

	fenceFragment, err := BuildFenceFragment()
	if err != nil {
		report.Preconditions = append(report.Preconditions, fail("fence fragment builds", err.Error()))
		return &Plan{Report: report, Mode: ModeStatic}
	}
	switchoverRoute, err := BuildSwitchoverRoute(gw.Route.Raw, in.TargetDomain, view.BootstrapServerID)
	if err != nil {
		report.Preconditions = append(report.Preconditions, fail("switchover route builds", err.Error()))
		return &Plan{Report: report, Mode: ModeStatic}
	}
	rollbackRoute, err := BuildRollbackFenceRoute(gw.Route.Raw)
	if err != nil {
		report.Preconditions = append(report.Preconditions, fail("rollback route builds", err.Error()))
		return &Plan{Report: report, Mode: ModeStatic}
	}

	report.RestoreOffsetSync = restoreOffsetSync
	promoteSorted := append([]string(nil), promote...)
	sort.Strings(promoteSorted)
	awaitStoppedSorted := topicsOf(report.AwaitStopped)
	sort.Strings(awaitStoppedSorted)
	return &Plan{Report: report, Mode: ModeStatic, Artifacts: &Artifacts{PromoteTopics: promoteSorted, AwaitStopped: awaitStoppedSorted,
		FenceRules: fenceFragment, SwitchoverRules: switchoverRoute, RollbackFenceRules: rollbackRoute, RollbackAllowed: rollbackAllowed(report),
		FencedAtStart: hasKcpStaticFence(gw.Route.Raw),
		MigrateTopics: sortedCopy(toMigrate)}}
}

// Reconcile is the single entry point for both topic-migration strategies. The
// strategy is chosen by the declared in.Type, never inferred from the live
// route: TypeStatic runs reconcileStatic, TypeDynamic reconcileDynamic, and each
// strategy's own preconditions refuse a route whose mode disagrees with the
// declaration. A conversion type is not a topic migration: Reconcile refuses it
// (Mode "convert-to-static" or "convert-to-dynamic") and the caller must use
// ReconcileConvert or ReconcileStaticToDynamic instead. An empty or
// unrecognized type is refused, never defaulted into a strategy.
func Reconcile(in ReconcileInput, gw *GatewayConfig, sourceTopics, targetTopics []string,
	mirrors map[string]MirrorState, link LinkFacts, ids ClusterIDs, missingSecrets []string, secretCheckSkipped string) *Plan {

	switch in.Type {
	case TypeStatic:
		return applyGatewaySync(reconcileStatic(in, gw, sourceTopics, targetTopics, mirrors, link, ids, missingSecrets, secretCheckSkipped), gw)
	case TypeDynamic:
		return applyGatewaySync(reconcileDynamic(in, gw, sourceTopics, targetTopics, mirrors, link, ids), gw)
	case TypeDynamicToStatic:
		return &Plan{Mode: ModeConvertToStatic, Report: Report{Preconditions: []PreconditionResult{fail(
			"conversion reconciled by ReconcileConvert",
			"the declared type is a dynamic-to-static conversion, so this run must be reconciled by ReconcileConvert, not the topic-migration strategies")}}}
	case TypeStaticToDynamic:
		return &Plan{Mode: ModeConvertToDynamic, Report: Report{Preconditions: []PreconditionResult{fail(
			"conversion reconciled by ReconcileStaticToDynamic",
			"the declared type is a static-to-dynamic conversion, so this run must be reconciled by ReconcileStaticToDynamic, not the topic-migration strategies")}}}
	case TypeReversibleStatic:
		return &Plan{Mode: ModeReversibleStatic, Report: Report{Preconditions: []PreconditionResult{fail(
			"reversibleStaticMigration reconciled by ReconcileReversibleStatic",
			"the declared type is a reversible static migration, so this run must be reconciled by ReconcileReversibleStatic, not the topic-migration strategies")}}}
	default:
		return &Plan{Report: Report{Preconditions: []PreconditionResult{fail(
			"migration type declared",
			fmt.Sprintf("migration type %q is not recognized; declare exactly one of staticMigration, dynamicMigration, dynamicToStaticConversion, staticToDynamicConversion, reversibleStaticMigration", in.Type))}}}
	}
}

// rollbackAllowed reports whether a pre-promote failure may roll the batch back
// (unfence it): only while no topic in it is promoted (SwitchOnly) or promoting
// (AwaitStopped). Once a mirror is promoted it no longer replicates, so sending
// its clients back to the source would split them from the target; the run
// must go forward instead.
func rollbackAllowed(report Report) bool {
	return len(report.SwitchOnly) == 0 && len(report.AwaitStopped) == 0
}

// sortedCopy returns a sorted copy of ss, leaving ss unchanged.
func sortedCopy(ss []string) []string {
	out := append([]string(nil), ss...)
	sort.Strings(out)
	return out
}

// topicsOf flattens the Topic field of one or more verdict buckets into a single
// slice, preserving classification order across buckets.
func topicsOf(groups ...[]TopicVerdict) []string {
	var out []string
	for _, g := range groups {
		for _, tv := range g {
			out = append(out, tv.Topic)
		}
	}
	return out
}

func toSet(ss []string) map[string]struct{} {
	m := make(map[string]struct{}, len(ss))
	for _, s := range ss {
		m[s] = struct{}{}
	}
	return m
}

// shadowWarnings flags any migratable topic that also appears in an operator's
// existing exact-name condition (which our prepend will shadow). Never removes.
func shadowWarnings(migratable []string, conditions []Condition) []string {
	mset := toSet(migratable)
	var out []string
	for _, c := range conditions {
		for _, t := range c.Topics {
			if _, ok := mset[t]; ok {
				out = append(out, fmt.Sprintf("existing condition for %q (-> %s) is now shadowed by this migration and will not match", t, c.Domain))
			}
		}
	}
	return out
}
