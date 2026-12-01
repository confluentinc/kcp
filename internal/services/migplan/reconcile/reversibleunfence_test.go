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
