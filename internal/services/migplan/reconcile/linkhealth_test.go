package reconcile

import (
	"strings"
	"testing"
)

const brokenLink = "AUTHENTICATION_ERROR"

func warnsAboutLink(r Report) bool {
	for _, w := range r.Warnings {
		if strings.Contains(w, "link_error="+brokenLink) {
			return true
		}
	}
	return false
}

func dynamicLinkHealthPlan(mirror MirrorState, link LinkFacts) *Plan {
	in := ReconcileInput{Type: TypeDynamic, Topics: []string{"t1"}, Route: "migration-route", TargetDomain: "cc"}
	return Reconcile(in, dynGateway(), []string{"t1"}, []string{"t1"}, map[string]MirrorState{"t1": mirror}, link, ClusterIDs{}, nil, "")
}

func staticLinkHealthPlan(switched bool, mirror MirrorState, link LinkFacts) *Plan {
	gw := staticGateway()
	if switched {
		route := gw.RawObj["spec"].(map[string]any)["routes"].([]any)[0].(map[string]any)
		route["streamingDomain"] = map[string]any{"name": "cc", "bootstrapServerId": "cc-bootstrap"}
	}
	in := ReconcileInput{Type: TypeStatic, Topics: []string{"t1"}, Route: "migration-route", TargetDomain: "cc"}
	return Reconcile(in, gw, []string{"t1"}, []string{"t1"}, map[string]MirrorState{"t1": mirror}, link, ClusterIDs{}, nil, "")
}

func TestLinkHealth_RefusesWhileAMirrorStillPromotes(t *testing.T) {
	broken := LinkFacts{Error: brokenLink}
	cases := map[string]*Plan{
		"dynamic active mirror":  dynamicLinkHealthPlan(MirrorActive, broken),
		"dynamic pending mirror": dynamicLinkHealthPlan(MirrorPending, broken),
		"static active mirror":   staticLinkHealthPlan(false, MirrorActive, broken),
		"static pending mirror":  staticLinkHealthPlan(false, MirrorPending, broken),
	}
	for name, p := range cases {
		t.Run(name, func(t *testing.T) {
			if !p.Report.Refused() || !hasFailedCheck(p.Report.Preconditions, LinkHealthyCheckName) {
				t.Fatalf("want a refusal on %q: %+v", LinkHealthyCheckName, p.Report)
			}
			if p.Artifacts != nil {
				t.Fatal("a refused plan must carry no artifacts")
			}
		})
	}
}

func TestLinkHealth_OnlyWarnsWhenNoMirrorNeedsTheLink(t *testing.T) {
	broken := LinkFacts{Error: brokenLink}

	t.Run("dynamic switch-only", func(t *testing.T) {
		p := dynamicLinkHealthPlan(MirrorStopped, broken)
		if p.Report.Refused() || p.Artifacts == nil {
			t.Fatalf("an already-promoted batch still switches over a broken link: %+v", p.Report)
		}
		if !warnsAboutLink(p.Report) {
			t.Errorf("want a warning naming the link error, got %v", p.Report.Warnings)
		}
	})

	t.Run("static finished migration re-run", func(t *testing.T) {
		p := staticLinkHealthPlan(true, MirrorStopped, broken)
		if p.Report.Refused() || !p.NothingToDo {
			t.Fatalf("a finished migration re-runs as a no-op over a broken link: refused=%v nothingToDo=%v %+v", p.Report.Refused(), p.NothingToDo, p.Report)
		}
		if !warnsAboutLink(p.Report) {
			t.Errorf("want a warning naming the link error, got %v", p.Report.Warnings)
		}
	})

	t.Run("static switch-only", func(t *testing.T) {
		p := staticLinkHealthPlan(false, MirrorStopped, broken)
		if p.Report.Refused() || p.Artifacts == nil {
			t.Fatalf("an already-promoted batch still switches over a broken link: %+v", p.Report)
		}
		if !warnsAboutLink(p.Report) {
			t.Errorf("want a warning naming the link error, got %v", p.Report.Warnings)
		}
	})

	t.Run("conversion", func(t *testing.T) {
		p := ReconcileConvert(convertInput(), convertGateway(), convergedTopics, convergedTopics, linkMirrors(),
			convergedPartitions(), broken, ClusterIDs{}, trackedGroups())
		if p.Report.Refused() {
			t.Fatalf("a conversion never uses the link, so a broken one must not refuse it: %+v", p.Report)
		}
		if !warnsAboutLink(p.Report) {
			t.Errorf("want a warning naming the link error, got %v", p.Report.Warnings)
		}
	})
}

func TestLinkHealth_HealthyLinkIsSilentWhenNothingNeedsIt(t *testing.T) {
	p := dynamicLinkHealthPlan(MirrorStopped, LinkFacts{})
	if len(p.Report.Warnings) != 0 || hasCheck(p.Report.Preconditions, LinkHealthyCheckName) {
		t.Fatalf("a healthy link needs no mention when nothing depends on it: %+v", p.Report)
	}
}

func TestLinkHealth_HealthyLinkIsReportedWhenAMirrorNeedsIt(t *testing.T) {
	for _, e := range []string{"", "NO_ERROR"} {
		p := dynamicLinkHealthPlan(MirrorActive, LinkFacts{Error: e})
		if p.Report.Refused() || !hasPassedCheck(p.Report.Preconditions, LinkHealthyCheckName) {
			t.Fatalf("link_error %q: want a passing %q check: %+v", e, LinkHealthyCheckName, p.Report)
		}
	}
}

// The gates judge the route and the link's shape; link health is decided from
// the classified plan, once the topics that depend on the link are known.
func TestPreconditionGatesDoNotJudgeLinkHealth(t *testing.T) {
	broken := LinkFacts{Error: brokenLink}

	dyn := ReconcileInput{Type: TypeDynamic, Route: "migration-route", TargetDomain: "cc"}
	res, _, ok := CheckPreconditions(dyn, dynGateway(), broken, ClusterIDs{})
	if !ok || hasCheck(res, LinkHealthyCheckName) {
		t.Errorf("CheckPreconditions must not judge link health: ok=%v %+v", ok, res)
	}

	st := ReconcileInput{Type: TypeStatic, Route: "migration-route", TargetDomain: "cc"}
	res, _, ok = CheckStaticPreconditions(st, staticGateway(), broken, nil, "", ClusterIDs{})
	if !ok || hasCheck(res, LinkHealthyCheckName) {
		t.Errorf("CheckStaticPreconditions must not judge link health: ok=%v %+v", ok, res)
	}
}

func hasCheck(res []PreconditionResult, name string) bool {
	for _, r := range res {
		if r.Name == name {
			return true
		}
	}
	return false
}

func hasPassedCheck(res []PreconditionResult, name string) bool {
	for _, r := range res {
		if r.Name == name && r.OK {
			return true
		}
	}
	return false
}
