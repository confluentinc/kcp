package migplan

import (
	"bytes"
	"strings"
	"testing"

	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/fatih/color"
)

// TestRenderReportTopicCentric exercises the common path: all route checks pass,
// a mix of blocked/ready/unchanged topics (a blocked topic ⇒ refused). It asserts
// the topic-centric structure, blocked-first ordering, the reason sub-line, the
// per-topic shadow warning, and the Terraform counts footer.
func TestRenderReportTopicCentric(t *testing.T) {
	color.NoColor = true // deterministic, plain output
	r := reconcile.Report{
		Preconditions: []reconcile.PreconditionResult{
			{Name: "route is dynamic", OK: true},
			{Name: "consumer offset sync disabled on link", OK: true},
		},
		FailFast:   []reconcile.TopicVerdict{{Topic: "team-b.audit", Reason: "not on the cluster link"}},
		Migratable: []reconcile.TopicVerdict{{Topic: "team-a.orders"}, {Topic: "billing-v2"}},
		Unchanged:  []reconcile.TopicVerdict{{Topic: "done"}},
		Warnings:   []string{`existing condition for "team-a.orders" (-> msk) is now shadowed`},
	}
	var buf bytes.Buffer
	RenderReport(&buf, r, RenderView{Route: "migration-route", TargetDomain: "cc"})
	out := buf.String()

	for _, want := range []string{
		`Migration plan · route "migration-route" → cc`,
		"Route checks",
		"[OK] route is dynamic",
		"Topics · 4 requested",
		"[FAIL] team-b.audit",
		"blocked",
		"↳ not on the cluster link",
		"+ team-a.orders",
		"ready",
		"= done",
		"unchanged",
		`existing condition for "team-a.orders"`, // shadow warning attached to its topic
		"Plan: 2 to migrate, 1 blocked, 1 unchanged  (refused — no artifacts)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("report missing %q; got:\n%s", want, out)
		}
	}

	// blocked-first: team-b.audit (blocked) appears before team-a.orders (ready).
	if strings.Index(out, "team-b.audit") > strings.Index(out, "team-a.orders") {
		t.Errorf("blocked topic must render before ready topics; got:\n%s", out)
	}
}

// TestRenderReportGateFailure: a failed route check stops the run before topics.
func TestRenderReportGateFailure(t *testing.T) {
	color.NoColor = true
	r := reconcile.Report{
		Preconditions: []reconcile.PreconditionResult{
			{Name: "route is dynamic", OK: true},
			{Name: "target domain is bound", OK: false, Detail: `"gcp" is not bound`},
		},
	}
	var buf bytes.Buffer
	RenderReport(&buf, r, RenderView{Route: "migration-route", TargetDomain: "gcp"})
	out := buf.String()
	if !strings.Contains(out, "[FAIL] target domain is bound — \"gcp\" is not bound") {
		t.Errorf("missing failed gate line; got:\n%s", out)
	}
	if !strings.Contains(out, "Refused at route checks — 1 failed") {
		t.Errorf("missing gate-refusal footer; got:\n%s", out)
	}
	if strings.Contains(out, "Topics ·") {
		t.Errorf("no topics section should render when a gate fails; got:\n%s", out)
	}
}

// TestRenderReportGateFailureKeepsWarnings: a refusal at the route checks
// still prints the report's warnings — e.g. that a route kcp left fenced is
// blocking every topic — rather than dropping them with the topic section.
func TestRenderReportGateFailureKeepsWarnings(t *testing.T) {
	color.NoColor = true
	r := reconcile.Report{
		Preconditions: []reconcile.PreconditionResult{
			{Name: "destination credential can commit offsets", OK: false, Detail: "denied"},
		},
		Warnings: []string{`route "migration-route" still carries kcp's conversion fence`},
	}
	var buf bytes.Buffer
	RenderReport(&buf, r, RenderView{Route: "migration-route", TargetDomain: "gcp"})
	out := buf.String()
	if !strings.Contains(out, `route "migration-route" still carries kcp's conversion fence`) {
		t.Errorf("a refusal must still print its warnings; got:\n%s", out)
	}
	if !strings.Contains(out, "Refused at route checks — 1 failed") {
		t.Errorf("missing gate-refusal footer; got:\n%s", out)
	}
}

// TestRenderReportSkippedPrecondition proves a Skipped precondition (a live
// check that could not be run, e.g. a permission denial) renders as a
// yellow — never the green [OK] a real pass gets, since that would claim a
// verification that never happened — and, being advisory (OK: true), does
// not stop the run at the route-checks gate the way a real failure does.
func TestRenderReportSkippedPrecondition(t *testing.T) {
	color.NoColor = true
	r := reconcile.Report{
		Preconditions: []reconcile.PreconditionResult{
			{Name: "route is static", OK: true},
			{Name: "staged auth secrets exist", OK: true, Skipped: true, Detail: "no permission to read secrets"},
		},
		Migratable: []reconcile.TopicVerdict{{Topic: "team-a.orders"}},
	}
	var buf bytes.Buffer
	RenderReport(&buf, r, RenderView{Route: "migration-route", TargetDomain: "cc"})
	out := buf.String()

	if !strings.Contains(out, "staged auth secrets exist — no permission to read secrets") {
		t.Errorf("skipped precondition must render as with its detail; got:\n%s", out)
	}
	if strings.Contains(out, "[OK] staged auth secrets exist") {
		t.Errorf("a skipped precondition must never render as a plain [OK] pass; got:\n%s", out)
	}
	if strings.Contains(out, "Refused at route checks") {
		t.Errorf("a skip is advisory and must not refuse at the route-checks gate; got:\n%s", out)
	}
	if !strings.Contains(out, "Topics ·") {
		t.Errorf("topics must still be evaluated past a skip (only a real failure stops the run); got:\n%s", out)
	}
}

// TestRenderReport_ResumeBuckets proves the resume verdicts (SwitchOnly,
// AwaitStopped) render with their own glyph/status word and are counted in
// the footer.
func TestRenderReport_ResumeBuckets(t *testing.T) {
	color.NoColor = true
	r := reconcile.Report{
		SwitchOnly:   []reconcile.TopicVerdict{{Topic: "t1", Verdict: reconcile.SwitchOnly}},
		AwaitStopped: []reconcile.TopicVerdict{{Topic: "t2", Verdict: reconcile.AwaitStopped}},
	}
	var b strings.Builder
	RenderReport(&b, r, RenderView{})
	out := b.String()
	for _, want := range []string{"t1", "t2", "switch", "awaiting", "1 to switch", "1 awaiting promotion"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
}

// TestRenderReport_ResumeOnlyIsActionable proves a plan with ONLY resume work
// (SwitchOnly/AwaitStopped topics, zero Migratable) is actionable, not "nothing
// to do" — there IS a switch/await to perform, so it must reach the same
// artifact-note footer branch a Migratable-only plan does.
func TestRenderReport_ResumeOnlyIsActionable(t *testing.T) {
	color.NoColor = true
	r := reconcile.Report{
		SwitchOnly:   []reconcile.TopicVerdict{{Topic: "t1", Verdict: reconcile.SwitchOnly}},
		AwaitStopped: []reconcile.TopicVerdict{{Topic: "t2", Verdict: reconcile.AwaitStopped}},
	}
	var buf bytes.Buffer
	RenderReport(&buf, r, RenderView{ArtifactNote: "artifacts → ./out"})
	out := buf.String()

	if strings.Contains(out, "nothing to do") {
		t.Errorf("a resume-only plan (SwitchOnly/AwaitStopped) has actionable work and must not render \"nothing to do\"; got:\n%s", out)
	}
	if !strings.Contains(out, "(artifacts → ./out)") {
		t.Errorf("a resume-only plan must reach the actionable artifact-note footer branch; got:\n%s", out)
	}
}

// TestRenderReport_RestoreOnlyIsActionable: every topic is already migrated but
// an offset-sync restore is still owed, so the plan has work and names it.
func TestRenderReport_RestoreOnlyIsActionable(t *testing.T) {
	color.NoColor = true
	r := reconcile.Report{
		Unchanged:         []reconcile.TopicVerdict{{Topic: "t1", Verdict: reconcile.Unchanged}},
		RestoreOffsetSync: true,
	}
	var buf bytes.Buffer
	RenderReport(&buf, r, RenderView{ArtifactNote: "plan ready"})
	out := buf.String()

	if strings.Contains(out, "nothing to do") {
		t.Errorf("a plan that owes an offset-sync restore must not render \"nothing to do\"; got:\n%s", out)
	}
	if !strings.Contains(out, "offset-sync restore") || !strings.Contains(out, "(plan ready)") {
		t.Errorf("the footer must name the owed restore and reach the actionable branch; got:\n%s", out)
	}
}

// TestRenderReport_SwitchOnlyWarningNotDoublePrinted proves a shadow warning
// attached to a SwitchOnly topic (mirroring how reconcile.go's
// shadowWarnings(toMigrate, ...) attaches warnings to SwitchOnly/AwaitStopped
// topics too, since toMigrate includes them) renders exactly once — on the
// topic's own line — and is not also re-printed as a trailing "unattached"
// warning.
func TestRenderReport_SwitchOnlyWarningNotDoublePrinted(t *testing.T) {
	color.NoColor = true
	warning := `existing condition for "t1" (-> msk) is now shadowed`
	r := reconcile.Report{
		SwitchOnly: []reconcile.TopicVerdict{{Topic: "t1", Verdict: reconcile.SwitchOnly}},
		Warnings:   []string{warning},
	}
	var buf bytes.Buffer
	RenderReport(&buf, r, RenderView{})
	out := buf.String()

	if !strings.Contains(out, warning) {
		t.Fatalf("output missing warning %q:\n%s", warning, out)
	}
	if n := strings.Count(out, warning); n != 1 {
		t.Errorf("warning %q must appear exactly once (attached to its SwitchOnly topic line), got %d occurrences:\n%s", warning, n, out)
	}
}

// TestRenderReport_AwaitStoppedWarningNotDoublePrinted mirrors
// TestRenderReport_SwitchOnlyWarningNotDoublePrinted for the AwaitStopped
// bucket: a shadow warning naming an AwaitStopped topic must render exactly
// once, not once on the topic line and again as a trailing "unattached" note.
func TestRenderReport_AwaitStoppedWarningNotDoublePrinted(t *testing.T) {
	color.NoColor = true
	warning := `existing condition for "t2" (-> msk) is now shadowed`
	r := reconcile.Report{
		AwaitStopped: []reconcile.TopicVerdict{{Topic: "t2", Verdict: reconcile.AwaitStopped}},
		Warnings:     []string{warning},
	}
	var buf bytes.Buffer
	RenderReport(&buf, r, RenderView{})
	out := buf.String()

	if !strings.Contains(out, warning) {
		t.Fatalf("output missing warning %q:\n%s", warning, out)
	}
	if n := strings.Count(out, warning); n != 1 {
		t.Errorf("warning %q must appear exactly once (attached to its AwaitStopped topic line), got %d occurrences:\n%s", warning, n, out)
	}
}

// TestRenderReportSuccessAndVerbose: all ready ⇒ success footer with the artifact
// note; --verbose adds the per-topic facts sub-line.
func TestRenderReportSuccessAndVerbose(t *testing.T) {
	color.NoColor = true
	r := reconcile.Report{
		Preconditions: []reconcile.PreconditionResult{{Name: "route is dynamic", OK: true}},
		Migratable: []reconcile.TopicVerdict{
			{Topic: "billing-v2", S: "present", M: "mirroring", T: "present", R: "->source"},
		},
	}
	var buf bytes.Buffer
	RenderReport(&buf, r, RenderView{Route: "r", TargetDomain: "cc", Verbose: true, ArtifactNote: "artifacts → ./out"})
	out := buf.String()
	if !strings.Contains(out, "Plan: 1 to migrate, 0 unchanged  (artifacts → ./out)") {
		t.Errorf("missing success footer; got:\n%s", out)
	}
	if !strings.Contains(out, "↳ source present · mirror mirroring · target present · routes ->source") {
		t.Errorf("--verbose must show the per-topic facts line; got:\n%s", out)
	}
}

func TestRenderReport_ConversionFooter(t *testing.T) {
	r := reconcile.Report{
		Preconditions:   []reconcile.PreconditionResult{{Name: "route is dynamic", OK: true}},
		Unchanged:       []reconcile.TopicVerdict{{Topic: "orders", Verdict: reconcile.Unchanged}},
		ConvertToStatic: true,
	}
	var buf bytes.Buffer
	RenderReport(&buf, r, RenderView{Route: "migration-route", TargetDomain: "cc", ArtifactNote: "plan ready"})
	out := buf.String()

	if !strings.Contains(out, "route to static") {
		t.Errorf("footer must name the conversion, got:\n%s", out)
	}
	if strings.Contains(out, "nothing to do") {
		t.Errorf("a conversion with work must not render as nothing to do, got:\n%s", out)
	}
}

// A conversion's report speaks of the cluster link's topics, not requested ones, and never
// counts topics "to migrate".
func TestRenderReport_ConversionWording(t *testing.T) {
	r := reconcile.Report{
		Preconditions: []reconcile.PreconditionResult{{Name: "route is dynamic", OK: true}},
		Unchanged: []reconcile.TopicVerdict{
			{Topic: "orders", Verdict: reconcile.Unchanged},
			{Topic: "payments", Verdict: reconcile.Unchanged},
		},
		ConvertToStatic: true,
	}
	var buf bytes.Buffer
	RenderReport(&buf, r, RenderView{Route: "tbm-route", TargetDomain: "destination-domain", ArtifactNote: "plan ready", Mode: reconcile.ModeConvertToStatic})
	out := buf.String()

	for _, want := range []string{
		`Conversion plan · route "tbm-route" → static on destination-domain`,
		"Link topics · 2",
		"= orders    promoted",
		"Plan: route to static, 2 link topics  (plan ready)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q; got:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"requested", "unchanged", "to migrate", "Migration plan"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("a conversion report must not say %q; got:\n%s", unwanted, out)
		}
	}
}

func TestRenderReport_ConversionBlockedTopicRefuses(t *testing.T) {
	r := reconcile.Report{
		Preconditions: []reconcile.PreconditionResult{{Name: "route is dynamic", OK: true}},
		FailFast:      []reconcile.TopicVerdict{{Topic: "clicks", Verdict: reconcile.FailFast, Reason: "mirror is ACTIVE, not promoted"}},
		Unchanged:     []reconcile.TopicVerdict{{Topic: "orders", Verdict: reconcile.Unchanged}},
	}
	var buf bytes.Buffer
	RenderReport(&buf, r, RenderView{Route: "tbm-route", TargetDomain: "destination-domain", Mode: reconcile.ModeConvertToStatic})
	out := buf.String()

	for _, want := range []string{"Link topics · 2", "[FAIL] clicks", "blocked", "Plan: 2 link topics, 1 blocked  (refused — no artifacts)"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q; got:\n%s", want, out)
		}
	}
}

// An already-static route has no link topics to list: the report says so instead of
// "Topics · 0 requested".
func TestRenderReport_ConversionAlreadyStatic(t *testing.T) {
	r := reconcile.Report{
		Preconditions: []reconcile.PreconditionResult{{Name: "route is already static on the target domain", OK: true}},
	}
	var buf bytes.Buffer
	RenderReport(&buf, r, RenderView{Route: "tbm-route", TargetDomain: "destination-domain", Mode: reconcile.ModeConvertToStatic})
	out := buf.String()

	if !strings.Contains(out, "Plan: route already static on its target  (nothing to do)") {
		t.Errorf("missing the already-static footer; got:\n%s", out)
	}
	if strings.Contains(out, "Link topics") || strings.Contains(out, "requested") {
		t.Errorf("an already-static route lists no topics; got:\n%s", out)
	}
}

func TestRenderReportShowsCheckEvidence(t *testing.T) {
	color.NoColor = true
	r := reconcile.Report{
		Preconditions: []reconcile.PreconditionResult{
			{Name: "gateway pods serve the CR", Detail: "a pod differs", Evidence: []string{"p-0: 41", "p-1: 42"}},
		},
	}
	var buf bytes.Buffer
	RenderReport(&buf, r, RenderView{Route: "migration-route", TargetDomain: "cc"})
	out := buf.String()
	for _, line := range []string{"      ↳ p-0: 41", "      ↳ p-1: 42"} {
		if !strings.Contains(out, line) {
			t.Errorf("missing evidence line %q; got:\n%s", line, out)
		}
	}
	if strings.Index(out, "↳ p-0: 41") < strings.Index(out, "gateway pods serve the CR") {
		t.Errorf("evidence must render under its check; got:\n%s", out)
	}
}

func reversibleView(rev *reconcile.Reversal) RenderView {
	return RenderView{Route: "migration-route", TargetDomain: "cc", ArtifactNote: "plan ready", Mode: reconcile.ModeReversibleStatic, Reversal: rev}
}

func TestRenderReport_ReversibleHeaderAndReverseSide(t *testing.T) {
	color.NoColor = true
	rev := &reconcile.Reversal{
		Sides:     reconcile.Sides{Writable: reconcile.SideTarget, Mirror: reconcile.SideSource, WritableDomain: "cc", MirrorDomain: "cp", Bound: reconcile.SideSource, Moving: true},
		ReverseOn: reconcile.SideTarget, Reverse: []string{"a"},
	}
	r := reconcile.Report{
		Preconditions: []reconcile.PreconditionResult{{Name: "route is static", OK: true}},
		Migratable:    []reconcile.TopicVerdict{{Topic: "a"}},
		AwaitStopped:  []reconcile.TopicVerdict{{Topic: "b"}},
	}
	var buf bytes.Buffer
	RenderReport(&buf, r, reversibleView(rev))
	out := buf.String()
	for _, want := range []string{
		`Reversible migration plan · route "migration-route": cp → cc`,
		"Reversal runs on the target copy of the link (cc)",
		"[OK] route is static",
		"Topics · 2 requested",
		"+ a",
		"~ b",
		"awaiting reversal",
		"Plan: 1 to migrate, 1 awaiting reversal, 0 unchanged  (plan ready)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Back-out") || strings.Contains(out, "promotion") {
		t.Errorf("a normal flip has no back-out line and no promotion:\n%s", out)
	}
}

func TestRenderReport_ReversibleBackOutLine(t *testing.T) {
	color.NoColor = true
	rev := &reconcile.Reversal{
		Sides:     reconcile.Sides{Writable: reconcile.SideSource, Mirror: reconcile.SideTarget, WritableDomain: "cp", MirrorDomain: "cc", Bound: reconcile.SideSource, Fenced: true, BackOut: true, Moving: true},
		ReverseOn: reconcile.SideSource, SwitchOnly: []string{"b"},
	}
	r := reconcile.Report{SwitchOnly: []reconcile.TopicVerdict{{Topic: "b"}}}
	var buf bytes.Buffer
	RenderReport(&buf, r, reversibleView(rev))
	out := buf.String()
	for _, want := range []string{
		`Reversible migration plan · route "migration-route": cp → cp`,
		"Back-out: the route stays on cp; the switch only removes kcp's fence",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Reversal runs on") {
		t.Errorf("nothing to reverse, so no reversal line:\n%s", out)
	}
}

// A refusal carries no reversal; the header still names the route and where
// it was meant to end up.
func TestRenderReport_ReversibleRefusalHeader(t *testing.T) {
	color.NoColor = true
	r := reconcile.Report{Preconditions: []reconcile.PreconditionResult{{Name: "cluster link exists on both clusters", Detail: "never created"}}}
	var buf bytes.Buffer
	RenderReport(&buf, r, reversibleView(nil))
	if out := buf.String(); !strings.Contains(out, `Reversible migration plan · route "migration-route" → cc`) {
		t.Errorf("header missing in:\n%s", out)
	}
}

// A rerun after the switch whose only work is the mirrors back says so, and
// is not "nothing to do".
func TestRenderReport_ReversibleSettlingOnly(t *testing.T) {
	color.NoColor = true
	rev := &reconcile.Reversal{
		Sides:          reconcile.Sides{Writable: reconcile.SideTarget, Mirror: reconcile.SideSource, WritableDomain: "cc", MirrorDomain: "cp", Bound: reconcile.SideTarget},
		ReverseOn:      reconcile.SideTarget,
		MirrorSettling: []string{"a"},
	}
	r := reconcile.Report{
		MirrorSettling: []reconcile.TopicVerdict{{Topic: "a"}},
		Unchanged:      []reconcile.TopicVerdict{{Topic: "b"}},
	}
	var buf bytes.Buffer
	RenderReport(&buf, r, reversibleView(rev))
	out := buf.String()
	for _, want := range []string{
		`Reversible migration plan · route "migration-route": already on cc`,
		"Already switched: clients write on cc. Only the wait for the mirrors back on cp is left; no gateway change",
		"Topics · 2 requested",
		"~ a  writable, mirror back settling",
		"Plan: 0 to migrate, 1 mirror(s) back settling, 1 unchanged  (plan ready)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "nothing to do") || strings.Contains(out, "Reversal runs on") {
		t.Errorf("a settling-only plan has work and nothing to reverse:\n%s", out)
	}
}

func TestRenderReport_ToDynamic(t *testing.T) {
	pre := []reconcile.PreconditionResult{{Name: "route is static on the source domain", OK: true}}
	cases := []struct {
		name string
		r    reconcile.Report
		want string
	}{
		{"feasible", reconcile.Report{Preconditions: pre, ConvertToDynamic: true}, "Plan: route to dynamic on its source  (plan ready)"},
		{"nothing to do", reconcile.Report{Preconditions: pre}, "Plan: route already dynamic on its source  (nothing to do)"},
		{"refused", reconcile.Report{Preconditions: []reconcile.PreconditionResult{{Name: "route has client TLS", OK: false, Detail: "no"}}}, "Plan: route to dynamic  (refused — no artifacts)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			RenderReport(&buf, tc.r, RenderView{Route: "migration-route", TargetDomain: "cc", ArtifactNote: "plan ready", Mode: reconcile.ModeConvertToDynamic})
			out := buf.String()
			if !strings.Contains(out, tc.want) {
				t.Errorf("missing %q; got:\n%s", tc.want, out)
			}
			// The route becomes dynamic on its SOURCE; the header must not suggest
			// traffic moves to the target domain.
			if header := `Conversion plan · route "migration-route" → dynamic on its source (adds cc)`; !strings.Contains(out, header) {
				t.Errorf("missing header %q; got:\n%s", header, out)
			}
			for _, unwanted := range []string{"route to static", "link topic", "Migration plan", "Topics", "dynamic on cc"} {
				if strings.Contains(out, unwanted) {
					t.Errorf("must not say %q; got:\n%s", unwanted, out)
				}
			}
		})
	}
}

func TestRender_DestinationCoordinationLine(t *testing.T) {
	color.NoColor = true
	base := reconcile.Report{
		Preconditions: []reconcile.PreconditionResult{{Name: "route is dynamic", OK: true}},
		Unchanged:     []reconcile.TopicVerdict{{Topic: "orders"}},
	}
	render := func(r reconcile.Report) string {
		var buf bytes.Buffer
		RenderReport(&buf, r, RenderView{Route: "migration-route", TargetDomain: "cc", Mode: reconcile.ModeConvertToStatic})
		return buf.String()
	}

	dest := base
	dest.Coordination = reconcile.CoordinationDestination
	if out := render(dest); !strings.Contains(out, "\nCoordination: destination\n") {
		t.Errorf("destination mode must print a plain %q line; got:\n%s", "Coordination: destination", out)
	}

	src := base
	src.Coordination = reconcile.CoordinationSource
	if got, want := render(src), render(base); got != want {
		t.Errorf("source mode must print nothing new; got:\n%s\nwant:\n%s", got, want)
	}
	if out := render(src); strings.Contains(out, "Coordination") {
		t.Errorf("source mode must not print a coordination line; got:\n%s", out)
	}
}

// TestRenderReport_ToDynamic_Destination: a destination-mode static-to-dynamic
// plan states its coordination and that group offsets are copied (R21), and
// shows its warnings; source mode keeps today's footer (TestRenderReport_ToDynamic).
func TestRenderReport_ToDynamic_Destination(t *testing.T) {
	color.NoColor = true
	r := reconcile.Report{
		Preconditions:    []reconcile.PreconditionResult{{Name: "route is static on the source domain", OK: true}},
		ConvertToDynamic: true,
		Coordination:     reconcile.CoordinationDestination,
		Warnings:         []string{"topic(s) payments are not mirrored on the cluster link"},
	}
	var buf bytes.Buffer
	RenderReport(&buf, r, RenderView{Route: "migration-route", TargetDomain: "cc", ArtifactNote: "plan ready", Mode: reconcile.ModeConvertToDynamic})
	out := buf.String()
	for _, want := range []string{
		"\nCoordination: destination\n",
		"Plan: fence, group offsets to the destination, route to dynamic on its source  (plan ready)",
		"[WARN] topic(s) payments are not mirrored on the cluster link",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q; got:\n%s", want, out)
		}
	}
}
