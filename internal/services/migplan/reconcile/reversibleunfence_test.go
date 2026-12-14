package reconcile

import (
	"reflect"
	"strings"
	"testing"
)

func refusalDetail(r Report) string {
	var out []string
	for _, p := range r.Preconditions {
		if !p.OK {
			out = append(out, p.Detail)
		}
	}
	return strings.Join(out, "\n")
}

func TestCheckReadyToUnfence(t *testing.T) {
	rows := func(kv ...any) map[string]MirrorRow {
		m := map[string]MirrorRow{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1].(MirrorRow)
		}
		return m
	}
	for _, tc := range []struct {
		name           string
		onto           Side
		source, target map[string]MirrorRow
		mutate         func(*ReversibleFacts)
		topics         []string
		ready          bool
		want, deny     []string
	}{
		{name: "never reversed, onto source", onto: SideSource, source: rows(), target: rows("a", active, "b", active), ready: true},
		{name: "never reversed, onto target", onto: SideTarget, source: rows(), target: rows("a", active, "b", active),
			want: []string{"a is not settled writable on the target cluster (tgt-id) (target copy ACTIVE, source copy none): it is writable on the source cluster (src-id)", "b is not settled"}},
		{name: "reversed, onto target", onto: SideTarget, source: rows("a", active, "b", active), target: rows("a", stopped, "b", stopped), ready: true},
		{name: "reversed, onto source", onto: SideSource, source: rows("a", active, "b", active), target: rows("a", stopped, "b", stopped),
			want: []string{"a is not settled writable on the source cluster (src-id) (source copy ACTIVE, target copy STOPPED): it is writable on the target cluster (tgt-id)", "b is not settled"}},
		{name: "missing on onto", onto: SideSource, source: rows(), target: rows("a", active, "b", active),
			mutate: func(f *ReversibleFacts) { f.SourceTopics = []string{"b"} },
			want:   []string{"a is not settled writable on the source cluster (src-id) (source copy none, target copy ACTIVE): it does not exist on the source cluster (src-id)"}},
		{name: "reversing toward onto", onto: SideTarget, source: rows("a", pendingMirror, "b", active), target: rows("a", pendingSynchronize, "b", stopped),
			want: []string{"a is not settled writable on the target cluster (tgt-id) (target copy PENDING_SYNCHRONIZE, source copy PENDING_MIRROR): its reversal onto that cluster has not finished"}},
		{name: "writable, mirror back pending", onto: SideTarget, source: rows("a", pendingMirror, "b", active), target: rows("a", stopped, "b", stopped), ready: true},
		{name: "stuck reversing", onto: SideTarget, source: rows("a", pendingMirror, "b", active), target: rows("a", pendingStopped, "b", stopped),
			want: []string{"(target copy PENDING_STOPPED, source copy PENDING_MIRROR): its reversal onto that cluster has not finished"}},
		{name: "writable on the other side, onto still becoming a mirror", onto: SideSource, source: rows("a", pendingMirror, "b", active), target: rows("a", stopped, "b", stopped),
			want: []string{"a is not settled writable on the source cluster (src-id) (source copy PENDING_MIRROR, target copy STOPPED): it is reversing toward the target cluster (tgt-id)"}},
		{name: "reversing away from onto", onto: SideSource, source: rows("a", pendingMirror), target: rows("a", pendingSynchronize, "b", active),
			want: []string{"a is not settled writable on the source cluster (src-id) (source copy PENDING_MIRROR, target copy PENDING_SYNCHRONIZE): it is reversing toward the target cluster (tgt-id)"}, deny: []string{"the mirror side", "rerun"}},
		{name: "failed over", onto: SideSource, source: rows("a", stopped), target: rows("a", stopped, "b", active),
			want: []string{"(source copy STOPPED, target copy STOPPED): it is writable on both clusters"}},
		{name: "no row on either", onto: SideSource, source: rows(), target: rows("b", active),
			want: []string{"(source copy none, target copy none): it is not a mirror on the cluster link"}},
		{name: "uncovered link mirror", onto: SideSource, source: rows(), target: rows("a", active, "b", active, "c", active),
			want: []string{"topic(s) c have a mirror row"}},
		{name: "no topics", onto: SideSource, source: rows(), target: rows("a", active, "b", active), topics: []string{},
			want: []string{"no topics"}},
		{name: "copy not found", onto: SideSource, source: rows(), target: rows("a", active, "b", active),
			mutate: func(f *ReversibleFacts) { f.SourceLink.Found = false },
			want:   []string{"the source copy"}},
		{name: "target copy not found", onto: SideSource, source: rows(), target: rows("a", active, "b", active),
			mutate: func(f *ReversibleFacts) { f.TargetLink.Found = false },
			want:   []string{"the target copy"}},
		{name: "being promoted", onto: SideSource, source: rows("a", pendingStopped), target: rows("b", active),
			want: []string{"a is not settled writable on the source cluster (src-id) (source copy PENDING_STOPPED, target copy none): it is being promoted"}},
		{name: "unknown side", onto: Side(""), source: rows(), target: rows("a", active, "b", active),
			want: []string{"neither source nor target"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := placedFacts(reversibleGateway("cp", true), tc.source, tc.target, "a", "b")
			if tc.mutate != nil {
				tc.mutate(&f)
			}
			topics := tc.topics
			if topics == nil {
				topics = []string{"a", "b"}
			}
			rep := CheckReadyToUnfence(reversibleInput("cp"), tc.onto, f, topics)
			if rep.Refused() == tc.ready {
				t.Fatalf("Refused() = %v, want %v: %+v", rep.Refused(), !tc.ready, rep.Preconditions)
			}
			detail := refusalDetail(rep)
			for _, w := range tc.want {
				if !strings.Contains(detail, w) {
					t.Errorf("failure detail lacks %q:\n%s", w, detail)
				}
			}
			for _, d := range tc.deny {
				if strings.Contains(detail, d) {
					t.Errorf("failure detail carries planner wording %q:\n%s", d, detail)
				}
			}
		})
	}
}

// CheckMirrorsActive is the strict check the unfenced watch runs: a topic passes only once the other side is an
// ACTIVE mirror of it.
func TestCheckMirrorsActive(t *testing.T) {
	for _, tc := range []struct {
		name           string
		source, target map[string]MirrorRow
		unsettled      []string
		want           string
	}{
		{name: "both mirrored back", source: map[string]MirrorRow{"a": active, "b": active}, target: map[string]MirrorRow{"a": stopped, "b": stopped}},
		{name: "one still becoming a mirror", source: map[string]MirrorRow{"a": pendingMirror, "b": active}, target: map[string]MirrorRow{"a": stopped, "b": stopped},
			unsettled: []string{"a"},
			want:      "a is not confirmed as mirrored back from the target cluster (tgt-id) (target copy STOPPED, source copy PENDING_MIRROR): it is writable there, but the link has not made it an ACTIVE mirror on the source cluster (src-id) yet"},
		{name: "not writable yet", source: map[string]MirrorRow{"a": pendingMirror, "b": active}, target: map[string]MirrorRow{"a": pendingStopped, "b": stopped},
			unsettled: []string{"a"}, want: "its reversal onto that cluster has not finished"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := placedFacts(reversibleGateway("cc", false), tc.source, tc.target, "a", "b")
			rep, unsettled := CheckMirrorsActive(reversibleInput("cc"), SideTarget, f, []string{"a", "b"})
			if !reflect.DeepEqual(unsettled, tc.unsettled) {
				t.Errorf("unsettled = %v, want %v", unsettled, tc.unsettled)
			}
			if len(rep.Stuck) != 0 {
				t.Errorf("stuck = %+v, want none: every refused topic is mid-way onto the target", rep.Stuck)
			}
			if rep.Refused() != (tc.want != "") {
				t.Fatalf("Refused() = %v: %+v", rep.Refused(), rep.Preconditions)
			}
			if tc.want != "" && !strings.Contains(refusalDetail(rep), tc.want) {
				t.Errorf("failure detail lacks %q:\n%s", tc.want, refusalDetail(rep))
			}
			if got := checkNames(rep.Preconditions); !reflect.DeepEqual(got, []string{"both copies of the link exist", RsMirrorsActiveCheckName}) {
				t.Errorf("checks = %v", got)
			}
		})
	}
}

func TestCheckReadyToUnfence_ChecksInOrder(t *testing.T) {
	f := placedFacts(reversibleGateway("cp", true), map[string]MirrorRow{}, map[string]MirrorRow{"a": active, "b": active}, "a", "b")
	rep := CheckReadyToUnfence(reversibleInput("cp"), SideSource, f, []string{"a", "b"})
	want := []string{"both copies of the link exist", RsUnfenceCheckName, rsCoverageCheckName}
	if got := checkNames(rep.Preconditions); !reflect.DeepEqual(got, want) {
		t.Errorf("checks = %v, want %v", got, want)
	}
}

// halfReversedFacts is a link reversed onto the target for a and b only, with c and d still mirrors on the target's
// copy: topics outside a migration's selection, or ones the cluster has not reversed yet.
func halfReversedFacts() ReversibleFacts {
	return placedFacts(reversibleGateway("cp", true),
		map[string]MirrorRow{"a": active, "b": active},
		map[string]MirrorRow{"a": stopped, "b": stopped, "c": active, "d": active},
		"a", "b", "c", "d")
}

func TestCheckSettled_IgnoresMirrorsOutsideTheSelection(t *testing.T) {
	rep, _ := CheckSettled(reversibleInput("cp"), SideTarget, halfReversedFacts(), []string{"a", "b"})

	if rep.Refused() {
		t.Fatalf("CheckSettled refused a settled selection: %+v", rep.Preconditions)
	}
	want := []string{"both copies of the link exist", RsUnfenceCheckName}
	if got := checkNames(rep.Preconditions); !reflect.DeepEqual(got, want) {
		t.Errorf("checks = %v, want %v", got, want)
	}
}

func TestCheckReadyToUnfence_RefusesMirrorsOutsideTheSelection(t *testing.T) {
	rep := CheckReadyToUnfence(reversibleInput("cp"), SideTarget, halfReversedFacts(), []string{"a", "b"})

	if !rep.Refused() {
		t.Fatalf("CheckReadyToUnfence passed with c and d still mirrors: %+v", rep.Preconditions)
	}
	cov, ok := findCheck(rep.Preconditions, rsCoverageCheckName)
	if !ok || cov.OK || !strings.Contains(cov.Detail, "topic(s) c, d have a mirror row") {
		t.Errorf("coverage check = %+v, want it to refuse c, d", cov)
	}
	if pc, _ := findCheck(rep.Preconditions, RsUnfenceCheckName); !pc.OK {
		t.Errorf("per-topic check refused settled topics: %+v", pc)
	}
}

func TestCheckSettled_IsReadyToUnfenceWithoutCoverage(t *testing.T) {
	in := reversibleInput("cp")
	for _, tc := range []struct {
		name   string
		onto   Side
		f      ReversibleFacts
		topics []string
	}{
		{"half reversed, the reversed topics", SideTarget, halfReversedFacts(), []string{"a", "b"}},
		{"half reversed, the mirrors", SideTarget, halfReversedFacts(), []string{"c", "d"}},
		{"half reversed, everything", SideTarget, halfReversedFacts(), []string{"a", "b", "c", "d"}},
		{"onto source", SideSource, halfReversedFacts(), []string{"a", "b"}},
		{"no topics", SideTarget, halfReversedFacts(), []string{}},
		{"unknown side", Side("x"), halfReversedFacts(), []string{"a"}},
		{"copy not found", SideTarget, func() ReversibleFacts { f := halfReversedFacts(); f.TargetLink.Found = false; return f }(), []string{"a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settled, _ := CheckSettled(in, tc.onto, tc.f, tc.topics)
			ready := CheckReadyToUnfence(in, tc.onto, tc.f, tc.topics)
			var withoutCoverage []PreconditionResult
			for _, pc := range ready.Preconditions {
				if pc.Name != rsCoverageCheckName {
					withoutCoverage = append(withoutCoverage, pc)
				}
			}
			if !reflect.DeepEqual(settled.Preconditions, withoutCoverage) {
				t.Errorf("CheckSettled = %+v\nCheckReadyToUnfence without coverage = %+v", settled.Preconditions, withoutCoverage)
			}
		})
	}
}

func TestCheckSettled_ReturnsTheUnsettledTopics(t *testing.T) {
	in := reversibleInput("cp")
	f := placedFacts(reversibleGateway("cp", true),
		map[string]MirrorRow{"a": active, "b": pendingMirror, "d": active},
		map[string]MirrorRow{"a": stopped, "b": pendingSynchronize, "c": pendingStopped, "d": active, "e": active},
		"a", "b", "c", "d", "e")

	rep, unsettled := CheckSettled(in, SideTarget, f, []string{"e", "d", "c", "b", "a"})
	if want := []string{"e", "d", "c", "b"}; !reflect.DeepEqual(unsettled, want) {
		t.Errorf("unsettled = %v, want %v", unsettled, want)
	}
	var stuck []string
	for _, s := range rep.Stuck {
		stuck = append(stuck, s.Topic)
		if !strings.HasPrefix(s.Problem, s.Topic+" is not settled writable on ") || !strings.Contains(refusalDetail(rep), s.Problem) {
			t.Errorf("stuck %s: problem %q is not the refusal's line for it:\n%s", s.Topic, s.Problem, refusalDetail(rep))
		}
	}
	if want := []string{"e", "d", "c"}; !reflect.DeepEqual(stuck, want) {
		t.Errorf("stuck = %v, want %v: b is mid-reversal onto the target", stuck, want)
	}

	g := halfReversedFacts()
	g.SourceLink.Found = false
	if rep, unsettled := CheckSettled(in, SideTarget, g, []string{"a"}); !rep.Refused() || len(unsettled) != 0 {
		t.Errorf("copies missing: refused=%v unsettled=%v, want a refusal naming no topic", rep.Refused(), unsettled)
	}
}
