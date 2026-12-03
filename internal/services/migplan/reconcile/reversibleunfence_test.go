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
		{name: "half settled", onto: SideTarget, source: rows("a", pendingMirror, "b", active), target: rows("a", stopped, "b", stopped),
			want: []string{"(target copy STOPPED, source copy PENDING_MIRROR): its reversal onto that cluster has not finished"}},
		{name: "stuck reversing", onto: SideTarget, source: rows("a", pendingMirror, "b", active), target: rows("a", pendingStopped, "b", stopped),
			want: []string{"(target copy PENDING_STOPPED, source copy PENDING_MIRROR): its reversal onto that cluster has not finished"}},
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

func TestCheckReadyToUnfence_ChecksInOrder(t *testing.T) {
	f := placedFacts(reversibleGateway("cp", true), map[string]MirrorRow{}, map[string]MirrorRow{"a": active, "b": active}, "a", "b")
	rep := CheckReadyToUnfence(reversibleInput("cp"), SideSource, f, []string{"a", "b"})
	want := []string{"both copies of the link exist", RsUnfenceCheckName, rsCoverageCheckName}
	if got := checkNames(rep.Preconditions); !reflect.DeepEqual(got, want) {
		t.Errorf("checks = %v, want %v", got, want)
	}
}

// halfReversedFacts is a batched reversal onto the target after its first batch: a and b are reversed, c and d
// are still mirrors on the target's copy.
func halfReversedFacts() ReversibleFacts {
	return placedFacts(reversibleGateway("cp", true),
		map[string]MirrorRow{"a": active, "b": active},
		map[string]MirrorRow{"a": stopped, "b": stopped, "c": active, "d": active},
		"a", "b", "c", "d")
}

func TestCheckSettled_IgnoresMirrorsOutsideTheSelection(t *testing.T) {
	rep := CheckSettled(reversibleInput("cp"), SideTarget, halfReversedFacts(), []string{"a", "b"})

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
		{"half reversed, first batch", SideTarget, halfReversedFacts(), []string{"a", "b"}},
		{"half reversed, second batch", SideTarget, halfReversedFacts(), []string{"c", "d"}},
		{"half reversed, everything", SideTarget, halfReversedFacts(), []string{"a", "b", "c", "d"}},
		{"onto source", SideSource, halfReversedFacts(), []string{"a", "b"}},
		{"no topics", SideTarget, halfReversedFacts(), []string{}},
		{"unknown side", Side("x"), halfReversedFacts(), []string{"a"}},
		{"copy not found", SideTarget, func() ReversibleFacts { f := halfReversedFacts(); f.TargetLink.Found = false; return f }(), []string{"a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settled := CheckSettled(in, tc.onto, tc.f, tc.topics)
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

func TestUnsettledTopics(t *testing.T) {
	in := reversibleInput("cp")
	f := placedFacts(reversibleGateway("cp", true),
		map[string]MirrorRow{"a": active, "b.x-1_y": pendingMirror, "d": active},
		map[string]MirrorRow{"a": stopped, "b.x-1_y": pendingSynchronize, "c": pendingStopped, "d": active, "e": active},
		"a", "b.x-1_y", "c", "d", "e")
	topics := []string{"e", "d", "c", "b.x-1_y", "a"}

	for name, rep := range map[string]Report{
		"CheckSettled":        CheckSettled(in, SideTarget, f, topics),
		"CheckReadyToUnfence": CheckReadyToUnfence(in, SideTarget, f, topics),
	} {
		t.Run(name, func(t *testing.T) {
			pc, _ := findCheck(rep.Preconditions, RsUnfenceCheckName)
			if !strings.Contains(pc.Detail, "being promoted; once") {
				t.Fatalf("the fixture should carry a reason holding \"; \": %q", pc.Detail)
			}
			want := []string{"b.x-1_y", "c", "d", "e"}
			if got := UnsettledTopics(rep); !reflect.DeepEqual(got, want) {
				t.Errorf("UnsettledTopics = %v, want %v", got, want)
			}
		})
	}

	t.Run("settled", func(t *testing.T) {
		rep := CheckReadyToUnfence(in, SideTarget, halfReversedFacts(), []string{"a", "b"})
		if got := UnsettledTopics(rep); len(got) != 0 {
			t.Errorf("UnsettledTopics = %v, want none (only coverage refuses)", got)
		}
	})
	t.Run("copies missing", func(t *testing.T) {
		g := halfReversedFacts()
		g.SourceLink.Found = false
		if got := UnsettledTopics(CheckSettled(in, SideTarget, g, []string{"a"})); len(got) != 0 {
			t.Errorf("UnsettledTopics = %v, want none", got)
		}
	})
}
