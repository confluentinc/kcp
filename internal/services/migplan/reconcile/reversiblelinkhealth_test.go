package reconcile

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

var (
	linkFailed        = row(RowLinkDown, "LINK_FAILED")
	sourceUnavailable = row(RowLinkDown, "SOURCE_UNAVAILABLE")
)

func breakCopy(f *ReversibleFacts, s Side, linkError string) {
	if s == SideSource {
		f.SourceLink.LinkError = linkError
	} else {
		f.TargetLink.LinkError = linkError
	}
}

// requireHealthRefusal asserts p is refused by the link-health check, naming
// the broken copy and its error and not the healthy one.
func requireHealthRefusal(t *testing.T, p *Plan, broken Side, linkError string) {
	t.Helper()
	if !p.Report.Refused() {
		t.Fatalf("want a refusal, got a plan: %+v", p.Report)
	}
	r := requireFailed(t, p.Report.Preconditions, rsHealthyCheckName, copyLabel(broken), linkError)
	if strings.Contains(r.Detail, copyLabel(broken.Other())) {
		t.Errorf("detail = %q names the healthy copy", r.Detail)
	}
}

func requireHealthWarning(t *testing.T, p *Plan, broken Side, linkError string) {
	t.Helper()
	if r, ok := findCheck(p.Report.Preconditions, rsHealthyCheckName); ok && !r.OK {
		t.Fatalf("the link-health check must not refuse: %+v", r)
	}
	for _, w := range p.Report.Warnings {
		if strings.Contains(w, copyLabel(broken)) && strings.Contains(w, "link_error="+linkError) {
			return
		}
	}
	t.Errorf("want a warning naming %s and link_error=%s, got %q", copyLabel(broken), linkError, p.Report.Warnings)
}

// fencedSwitchOnlyFacts is a forward run that failed at its switch: the route
// fenced on cp, every topic STOPPED on the target copy and mirrored on the
// source copy with mirror.
func fencedSwitchOnlyFacts(mirror MirrorRow) ReversibleFacts {
	return withGroups(placedFacts(reversibleGateway("cp", true),
		map[string]MirrorRow{"a": mirror, "b": mirror},
		map[string]MirrorRow{"a": stopped, "b": stopped},
		"a", "b"), nil)
}

// A run fenced with only the switch left needs nothing from the link, so a
// broken copy warns instead of keeping every client fenced.
func TestReversibleLinkHealth_FencedSwitchOnlyRerunPlans(t *testing.T) {
	for _, tc := range []struct {
		name      string
		broken    Side
		linkError string
		mirror    MirrorRow
	}{
		{"entered side's copy unresolvable", SideTarget, "UNRESOLVABLE_BOOTSTRAP_ERROR", active},
		{"mirror side's copy failed", SideSource, "UNRESOLVABLE_BOOTSTRAP_ERROR", linkFailed},
		{"mirror side's copy unauthenticated", SideSource, "AUTHENTICATION_ERROR", sourceUnavailable},
		{"mirror side's copy before its rows show it", SideSource, "AUTHENTICATION_ERROR", active},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fencedSwitchOnlyFacts(tc.mirror)
			breakCopy(&f, tc.broken, tc.linkError)
			p := ReconcileReversibleStatic(reversibleInput("cc"), f)
			requirePlanned(t, p)
			if got := topicsOf(p.Report.SwitchOnly); !reflect.DeepEqual(got, []string{"a", "b"}) {
				t.Errorf("switch-only = %v, want [a b]; report %+v", got, p.Report)
			}
			requireHealthWarning(t, p, tc.broken, tc.linkError)
		})
	}
}

// A topic still to reverse needs the link: reverse-and-start on a broken copy
// leaves the topic half-reversed.
func TestReversibleLinkHealth_RefusesWhileTopicsStillToReverse(t *testing.T) {
	for _, broken := range bothSides {
		t.Run(string(broken), func(t *testing.T) {
			f := withGroups(neverReversedFacts(), nil)
			breakCopy(&f, broken, "UNRESOLVABLE_BOOTSTRAP_ERROR")
			requireHealthRefusal(t, ReconcileReversibleStatic(reversibleInput("cc"), f), broken, "UNRESOLVABLE_BOOTSTRAP_ERROR")
		})
	}
}

// A reversal in flight still needs the link to finish.
func TestReversibleLinkHealth_RefusesWhileReversing(t *testing.T) {
	for _, broken := range bothSides {
		t.Run(string(broken), func(t *testing.T) {
			f := withGroups(placedFacts(reversibleGateway("cp", true),
				map[string]MirrorRow{"a": pendingMirror, "b": pendingMirror},
				map[string]MirrorRow{"a": pendingSynchronize, "b": pendingSynchronize},
				"a", "b"), nil)
			breakCopy(&f, broken, "AUTHENTICATION_ERROR")
			requireHealthRefusal(t, ReconcileReversibleStatic(reversibleInput("cc"), f), broken, "AUTHENTICATION_ERROR")
		})
	}
}

func TestReversibleLinkHealth_HealthyLinkPassesWhenTopicsStillToReverse(t *testing.T) {
	p := ReconcileReversibleStatic(reversibleInput("cc"), withGroups(neverReversedFacts(), nil))
	requirePlanned(t, p)
	if r, ok := findCheck(p.Report.Preconditions, rsHealthyCheckName); !ok || !r.OK {
		t.Errorf("want a passing %q, got %+v", rsHealthyCheckName, p.Report.Preconditions)
	}
}

// An omitted link_error is healthy.
func TestReversibleLinkHealth_EmptyLinkErrorIsHealthy(t *testing.T) {
	f := withGroups(neverReversedFacts(), nil)
	f.SourceLink.LinkError, f.TargetLink.LinkError = "", ""
	requirePlanned(t, ReconcileReversibleStatic(reversibleInput("cc"), f))
}

func TestReversibleLinkHealth_NothingToDoWarns(t *testing.T) {
	f := withGroups(placedFacts(reversibleGateway("cc", false),
		map[string]MirrorRow{"a": active, "b": active},
		map[string]MirrorRow{"a": stopped, "b": stopped},
		"a", "b"), nil)
	breakCopy(&f, SideTarget, "UNRESOLVABLE_BOOTSTRAP_ERROR")
	p := ReconcileReversibleStatic(reversibleInput("cc"), f)
	if p.Report.Refused() || !p.NothingToDo {
		t.Fatalf("want nothing to do, got refused=%v nothingToDo=%v: %+v", p.Report.Refused(), p.NothingToDo, p.Report)
	}
	requireHealthWarning(t, p, SideTarget, "UNRESOLVABLE_BOOTSTRAP_ERROR")
}

// An unfenced route already on the writable side with its mirrors cut off from
// the link only has the watch for the way back left to run.
func TestReversibleLinkHealth_UnfencedWithMirrorLinkDownIsSettling(t *testing.T) {
	f := withGroups(placedFacts(reversibleGateway("cc", false),
		map[string]MirrorRow{"a": linkFailed, "b": active},
		map[string]MirrorRow{"a": stopped, "b": stopped},
		"a", "b"), nil)
	breakCopy(&f, SideSource, "UNRESOLVABLE_BOOTSTRAP_ERROR")
	p := ReconcileReversibleStatic(reversibleInput("cc"), f)
	requirePlanned(t, p)
	if got := topicsOf(p.Report.MirrorSettling); !reflect.DeepEqual(got, []string{"a"}) {
		t.Errorf("mirror-settling = %v, want [a]; report %+v", got, p.Report)
	}
}

// A topic whose copy on the side entered is a mirror cut off from the link was
// never reversed: it is not writable there, whatever the other side reads. It
// still needs reversing, so the broken copy refuses rather than warns that
// nothing needs the link.
func TestReversibleLinkHealth_LinkDownOnTheSideEnteredIsRefused(t *testing.T) {
	for _, fenced := range []bool{true, false} {
		for _, other := range []MirrorRow{stopped, row(RowNone, "")} {
			t.Run(fmt.Sprintf("fenced=%v/%s", fenced, rowText(other)), func(t *testing.T) {
				f := withGroups(placedFacts(reversibleGateway("cp", fenced),
					map[string]MirrorRow{"a": other, "b": other},
					map[string]MirrorRow{"a": linkFailed, "b": linkFailed},
					"a", "b"), nil)
				breakCopy(&f, SideTarget, "UNRESOLVABLE_BOOTSTRAP_ERROR")
				p := ReconcileReversibleStatic(reversibleInput("cc"), f)
				if len(p.Report.SwitchOnly) != 0 {
					t.Fatalf("want nothing to switch, got %+v", p.Report)
				}
				requireHealthRefusal(t, p, SideTarget, "UNRESOLVABLE_BOOTSTRAP_ERROR")
				if len(p.Report.FailFast) != 2 || !strings.Contains(p.Report.FailFast[0].Reason, "needs reversing") {
					t.Errorf("fail-fast = %+v, want both topics blocked as still needing reversal", p.Report.FailFast)
				}
				for _, w := range p.Report.Warnings {
					if strings.Contains(w, "link_error=") {
						t.Errorf("unexpected link warning %q", w)
					}
				}
			})
		}
	}
}

func TestPlaceRow_MirrorLinkDown(t *testing.T) {
	for _, tc := range []struct {
		name  string
		w, m  MirrorRow
		onW   bool
		place placement
	}{
		{"stopped next to a failed mirror", stopped, linkFailed, true, placeWritableLinkDown},
		{"stopped next to an unavailable mirror", stopped, sourceUnavailable, true, placeWritableLinkDown},
		{"never-reversed writable next to a failed mirror", row(RowNone, ""), linkFailed, true, placeWritableLinkDown},
		{"no row and no topic", row(RowNone, ""), linkFailed, false, placeInvalid},
		{"reversing next to a failed mirror", pendingSynchronize, linkFailed, true, placeInvalid},
		{"failed mirror next to a stopped topic", linkFailed, stopped, true, placeInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, reason := placeRow(tc.w, tc.m, tc.onW, true, "W", "M"); got != tc.place {
				t.Errorf("placeRow = %s (%s), want %s", got, reason, tc.place)
			}
		})
	}
}

// The switch only needs the topics writable where the route points; a mirror
// cut off from the link is still read-only on the other side.
func TestCheckReadyToUnfence_AcceptsMirrorLinkDown(t *testing.T) {
	f := fencedSwitchOnlyFacts(sourceUnavailable)
	if rep := CheckReadyToUnfence(reversibleInput("cc"), SideTarget, f, []string{"a", "b"}); rep.Refused() {
		t.Fatalf("want ready to unfence, got %s", refusalDetail(rep))
	}
}

// The watch for the way back ends at once on a mirror whose link is down: the
// link is not moving it, so waiting out the deadline tells nobody anything.
func TestCheckMirrorsActive_MirrorLinkDownIsStuck(t *testing.T) {
	f := fencedSwitchOnlyFacts(linkFailed)
	rep, unsettled := CheckMirrorsActive(reversibleInput("cc"), SideTarget, f, []string{"a", "b"})
	if !reflect.DeepEqual(unsettled, []string{"a", "b"}) {
		t.Errorf("unsettled = %v, want [a b]", unsettled)
	}
	if len(rep.Stuck) != 2 {
		t.Fatalf("stuck = %+v, want both topics", rep.Stuck)
	}
	if want := "LINK_FAILED"; !strings.Contains(rep.Stuck[0].Problem, want) {
		t.Errorf("stuck problem %q lacks %q", rep.Stuck[0].Problem, want)
	}
}
