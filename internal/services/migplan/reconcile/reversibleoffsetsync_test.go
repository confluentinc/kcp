package reconcile

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

func withBaseline(in ReversibleInput, source, target bool) ReversibleInput {
	in.OffsetSync = &OffsetSyncBaseline{Source: source, Target: target}
	return in
}

// failedChecks names every check in res that failed.
func failedChecks(res []PreconditionResult) []string {
	var failed []string
	for _, r := range res {
		if !r.OK {
			failed = append(failed, r.Name+": "+r.Detail)
		}
	}
	return failed
}

func TestReversibleLinkChecks_Baseline_SyncOffAccepted(t *testing.T) {
	f := neverReversedFacts()
	res := checkReversibleLink(withBaseline(reversibleInput("cc"), true, true), f)
	if r, ok := findCheck(res, rsGroupFilterCheckName); !ok || !r.OK {
		t.Errorf("want the filter check to pass, got %+v (found %v)", r, ok)
	}
}

func TestReversibleLinkChecks_Baseline_FilterJudgedOnlyWhereEnabled(t *testing.T) {
	in := withBaseline(reversibleInput("cc"), true, false)

	f := neverReversedFacts()
	f.TargetLink.GroupFilters = ""
	if r, ok := findCheck(checkReversibleLink(in, f), rsGroupFilterCheckName); !ok || !r.OK {
		t.Errorf("a copy declared disabled has no filter to judge, got %+v (found %v)", r, ok)
	}

	f = neverReversedFacts()
	f.SourceLink.GroupFilters = ""
	r, ok := findCheck(checkReversibleLink(in, f), rsGroupFilterCheckName)
	if !ok || r.OK || !strings.Contains(r.Detail, copyLabel(SideSource)) {
		t.Errorf("want the source copy's empty filter refused, got %+v (found %v)", r, ok)
	}
}

func TestReversibleLinkChecks_NoPause_JudgesFilterOnLiveSync(t *testing.T) {
	f := neverReversedFacts()
	f.TargetLink.GroupFilters = ""
	res := checkReversibleLink(reversibleInput("cc"), f)
	if failed := failedChecks(res); len(failed) != 0 {
		t.Errorf("with sync off on both copies nothing about offset sync is refused, got %v", failed)
	}

	f.TargetLink.OffsetSyncEnabled = true
	r, ok := findCheck(checkReversibleLink(reversibleInput("cc"), f), rsGroupFilterCheckName)
	if !ok || r.OK || !strings.Contains(r.Detail, copyLabel(SideTarget)) {
		t.Errorf("a copy syncing during the run must carry the * filter, got %+v (found %v)", r, ok)
	}

	f = neverReversedFacts()
	f.TargetLink.OffsetSyncEnabled = true
	res = checkReversibleLink(reversibleInput("cc"), f)
	if failed := failedChecks(res); len(failed) != 0 {
		t.Errorf("sync on without pause is allowed, as in staticMigration, got %v", failed)
	}
	if r, ok := findCheck(res, rsGroupFilterCheckName); !ok || !r.OK {
		t.Errorf("want the filter check to pass on the syncing copy, got %+v (found %v)", r, ok)
	}
}

const targetMismatchWarning = `the target copy of the link has consumer.offset.sync.enable=false, but spec.reversibleStaticMigration.consumerOffsetSync.baseline.target is "enabled"; kcp sets it to "enabled" at the end of the run`

func TestReconcileReversible_Baseline_WarnsOnMismatchAtFreshStart(t *testing.T) {
	in := withBaseline(reversibleInput("cc"), true, true)
	f := withGroups(neverReversedFacts(), nil)
	f.TargetLink.OffsetSyncEnabled = false
	p := ReconcileReversibleStatic(in, f)
	requirePlanned(t, p)
	if !slices.Contains(p.Report.Warnings, targetMismatchWarning) {
		t.Errorf("want the mismatch warning, got %q", p.Report.Warnings)
	}

	f.Gateway = reversibleGateway("cp", true)
	p = ReconcileReversibleStatic(in, f)
	requirePlanned(t, p)
	if slices.Contains(p.Report.Warnings, targetMismatchWarning) {
		t.Errorf("behind kcp's fence sync off is kcp's own pause, got %q", p.Report.Warnings)
	}
}

func TestReconcileReversible_Baseline_RestoreOnlyPlan(t *testing.T) {
	in := withBaseline(reversibleInput("cc"), true, true)
	f := placedFacts(reversibleGateway("cc", false),
		map[string]MirrorRow{"a": active, "b": active},
		map[string]MirrorRow{"a": stopped, "b": stopped},
		"a", "b")
	f.SourceLink.OffsetSyncEnabled = true
	p := ReconcileReversibleStatic(in, f)
	if p.Report.Refused() || p.NothingToDo || p.Artifacts != nil || p.Reversal == nil {
		t.Fatalf("want a restore-only plan, got refused=%v nothing=%v artifacts=%v reversal=%+v", p.Report.Refused(), p.NothingToDo, p.Artifacts, p.Reversal)
	}
	if !reflect.DeepEqual(p.Reversal.RestoreOffsetSync, []Side{SideTarget}) || !p.Reversal.RestoreOnly() {
		t.Errorf("reversal = %+v, RestoreOnly = %v", p.Reversal, p.Reversal.RestoreOnly())
	}
	if !p.Report.RestoreOffsetSync {
		t.Error("the report must carry the owed restore, so --dry-run does not say nothing to do")
	}

	f.TargetLink.OffsetSyncEnabled = true
	if p := ReconcileReversibleStatic(in, f); !p.NothingToDo {
		t.Errorf("both copies at their baseline: want nothing to do, got %+v", p.Reversal)
	}
}

func TestReconcileReversible_Baseline_FilterProblemWarnsBehindTheFence(t *testing.T) {
	in := withBaseline(reversibleInput("cc"), true, true)
	f := withGroups(neverReversedFacts(), nil)
	f.Gateway = reversibleGateway("cp", true)
	f.SourceLink.GroupFilters = ""

	p := ReconcileReversibleStatic(in, f)

	requirePlanned(t, p)
	want := `the source copy of the link has a consumer.offset.group.filters that is empty, so no consumer group's offsets are synced; the fenced run continues so it can finish or unfence, but the link does not carry the offsets of groups this filter leaves out: ` + GroupFilterFix
	if !slices.Contains(p.Report.Warnings, want) {
		t.Errorf("want the filter warning, got %q", p.Report.Warnings)
	}
	if r, ok := findCheck(p.Report.Preconditions, rsGroupFilterCheckName); ok {
		t.Errorf("behind the fence the filter is a warning, not a check, got %+v", r)
	}
}

func TestReconcileReversible_NoPause_FilterProblemWarnsBehindTheFence(t *testing.T) {
	f := withGroups(neverReversedFacts(), nil)
	f.Gateway = reversibleGateway("cp", true)
	f.SourceLink.OffsetSyncEnabled = true
	f.SourceLink.GroupFilters = ""

	p := ReconcileReversibleStatic(reversibleInput("cc"), f)

	requirePlanned(t, p)
	want := `the source copy of the link has a consumer.offset.group.filters that is empty, so no consumer group's offsets are synced; the fenced run continues so it can finish or unfence, but the link does not carry the offsets of groups this filter leaves out: ` + GroupFilterFix
	if !slices.Contains(p.Report.Warnings, want) {
		t.Errorf("want the filter warning, got %q", p.Report.Warnings)
	}
	if r, ok := findCheck(p.Report.Preconditions, rsGroupFilterCheckName); ok {
		t.Errorf("behind the fence the filter is a warning, not a check, got %+v", r)
	}
}

func TestReconcileReversible_FilterProblemRefusesUnlessFenced(t *testing.T) {
	f := withGroups(neverReversedFacts(), nil)
	f.SourceLink.GroupFilters = ""
	p := ReconcileReversibleStatic(withBaseline(reversibleInput("cc"), true, true), f)
	r, ok := findCheck(p.Report.Preconditions, rsGroupFilterCheckName)
	if !p.Report.Refused() || !ok || r.OK {
		t.Errorf("want a refusal on the filter check, got refused=%v check=%+v (found %v)", p.Report.Refused(), r, ok)
	}
}

func TestGroupFilterProblem_IsTheCheckRule(t *testing.T) {
	if p := GroupFilterProblem(`{"groupFilters":[{"name":"*","patternType":"LITERAL","filterType":"INCLUDE","topicTypes":["LOCAL_MIRROR"]}]}`); p != "" {
		t.Errorf("the * entry must pass, got %q", p)
	}
	if p := GroupFilterProblem(""); p == "" {
		t.Error("an empty filter must be a problem")
	}
}
