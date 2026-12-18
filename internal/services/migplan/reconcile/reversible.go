package reconcile

import (
	"fmt"
	"sort"
)

// ReconcileReversibleStatic plans a reversible static migration from facts read
// on both clusters, both copies of the link and the gateway CR. It runs the
// gateway, identity and link checks, then places every selected topic in
// writable-side and mirror-side terms, then runs the group checks when a
// reversal or switch can follow. A refusal carries no artifacts and no
// reversal.
func ReconcileReversibleStatic(in ReversibleInput, f ReversibleFacts) *Plan {
	return applyGatewaySync(reconcileReversible(in, f), f.Gateway)
}

func reconcileReversible(in ReversibleInput, f ReversibleFacts) *Plan {
	report := Report{}
	refused := func() *Plan { return &Plan{Report: report, Mode: ModeReversibleStatic} }

	report.Preconditions = append(checkReversibleRoute(in, f), checkReversibleLink(in, f)...)
	report.Warnings = append(report.Warnings, groupFilterWarnings(in, f)...)
	sides, resolved := ResolveSides(in, f.Gateway)
	if !resolved && !report.Refused() {
		report.Preconditions = append(report.Preconditions, fail("writable side resolves", fmt.Sprintf(
			"writableOn %q names neither route.streamingDomains entry (%q or %q)", in.WritableOn, in.SourceDomain, in.TargetDomain)))
	}
	if report.Refused() {
		return refused()
	}

	topics, err := Explode(in.Topics, in.TopicPatterns, f.SourceTopics)
	if err != nil {
		report.Preconditions = append(report.Preconditions, fail("selector patterns compile", err.Error()))
		return refused()
	}
	if pc, ok := checkSelectionNotEmpty(topics); !ok {
		report.Preconditions = append(report.Preconditions, pc)
		return refused()
	}

	link := linkTopicSet(f)
	verdicts, clients := placeTopics(in, sides, f, topics)
	groups := CheckReversibleGroups(in, sides, f.Groups, link, topics, f.Topics(sides.Bound))
	report.Preconditions = append(report.Preconditions, checkSelectionCoversLink(topics, link), clients)
	report.Preconditions = append(report.Preconditions, groups.Preconditions...)
	report.Warnings = append(report.Warnings, groups.Warnings...)
	for _, tv := range verdicts {
		switch tv.Verdict {
		case Migratable:
			report.Migratable = append(report.Migratable, tv)
		case AwaitStopped:
			report.AwaitStopped = append(report.AwaitStopped, tv)
		case SwitchOnly:
			report.SwitchOnly = append(report.SwitchOnly, tv)
		case Unchanged:
			report.Unchanged = append(report.Unchanged, tv)
		case MirrorSettling:
			report.MirrorSettling = append(report.MirrorSettling, tv)
		default:
			report.FailFast = append(report.FailFast, tv)
		}
	}
	reversibleLinkHealth(&report, f, sides, topics)
	if report.Refused() {
		return refused()
	}
	restore := offsetSyncToRestore(in, f)
	report.RestoreOffsetSync = len(restore) > 0
	if !sides.Fenced {
		report.Warnings = append(report.Warnings, offsetSyncMismatchWarnings(in, f, restore)...)
	}

	// A fenced route is never done: even with nothing reversed, the switch
	// still has to lift the fence.
	if len(report.Unchanged) == len(verdicts) && !sides.Fenced {
		if len(restore) > 0 {
			return &Plan{Report: report, Mode: ModeReversibleStatic, Reversal: &Reversal{Sides: sides, RestoreOffsetSync: restore}}
		}
		return &Plan{Report: report, Mode: ModeReversibleStatic, NothingToDo: true, Reversal: &Reversal{Sides: sides}}
	}

	raw := f.Gateway.Route.Raw
	var bootstrapID string
	for id := range staticDomainBootstrapIDs(f.Gateway)[sides.WritableDomain] {
		bootstrapID = id
	}
	fence, err := BuildFenceFragment()
	if err != nil {
		report.Preconditions = append(report.Preconditions, fail("fence fragment builds", err.Error()))
		return refused()
	}
	switchover, err := BuildSwitchoverRoute(raw, sides.WritableDomain, bootstrapID)
	if err != nil {
		report.Preconditions = append(report.Preconditions, fail("switchover route builds", err.Error()))
		return refused()
	}
	rollback, err := BuildRollbackFenceRoute(raw)
	if err != nil {
		report.Preconditions = append(report.Preconditions, fail("rollback route builds", err.Error()))
		return refused()
	}

	reverse := sortedCopy(topicsOf(report.Migratable))
	awaitStopped := sortedCopy(topicsOf(report.AwaitStopped))
	switchOnly := sortedCopy(topicsOf(report.SwitchOnly))
	settling := sortedCopy(topicsOf(report.MirrorSettling))
	migrate := append(append(append(append([]string(nil), reverse...), awaitStopped...), switchOnly...), settling...)
	sort.Strings(migrate)
	// A back-out's route is bound to the side where its Migratable topics are
	// read-only mirrors, and its rollback is its switch.
	mayRollBack := !sides.BackOut && rollbackAllowed(report)
	return &Plan{
		Report: report,
		Mode:   ModeReversibleStatic,
		Artifacts: &Artifacts{
			FenceRules:         fence,
			SwitchoverRules:    switchover,
			RollbackFenceRules: rollback,
			FencedAtStart:      sides.Fenced,
			RollbackAllowed:    mayRollBack,
			MigrateTopics:      migrate,
			AwaitStopped:       awaitStopped,
		},
		Reversal: &Reversal{
			Sides:             sides,
			ReverseOn:         sides.Writable,
			Reverse:           reverse,
			AwaitStopped:      awaitStopped,
			SwitchOnly:        switchOnly,
			MirrorSettling:    settling,
			RestoreOffsetSync: restore,
		},
	}
}

// offsetSyncToRestore is every copy whose live consumer.offset.sync.enable
// differs from its declared baseline, source first; nil when no baseline is
// declared.
func offsetSyncToRestore(in ReversibleInput, f ReversibleFacts) []Side {
	if in.OffsetSync == nil {
		return nil
	}
	var out []Side
	for _, s := range bothSides {
		if f.Link(s).OffsetSyncEnabled != in.OffsetSync.Enabled(s) {
			out = append(out, s)
		}
	}
	return out
}

func offsetSyncMismatchWarnings(in ReversibleInput, f ReversibleFacts, sides []Side) []string {
	var out []string
	for _, s := range sides {
		want := manifestBaseline(in.OffsetSync.Enabled(s))
		out = append(out, fmt.Sprintf("%s has consumer.offset.sync.enable=%t, but spec.reversibleStaticMigration.consumerOffsetSync.baseline.%s is %q; kcp sets it to %q at the end of the run",
			copyLabel(s), f.Link(s).OffsetSyncEnabled, s, want, want))
	}
	return out
}

func manifestBaseline(enabled bool) string {
	if enabled {
		return "enabled"
	}
	return "disabled"
}
