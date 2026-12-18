package migplan

import (
	"fmt"
	"io"
	"strings"

	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/fatih/color"
)

// RenderView carries the display-only context RenderReport needs beyond the
// Report itself: the route/target for the header, whether to expand per-topic
// facts (--verbose), and the success-footer note (where artifacts went, or that
// this was a dry-run).
type RenderView struct {
	Route        string
	TargetDomain string
	Verbose      bool
	ArtifactNote string // shown in the success footer, e.g. "artifacts → ./out"
	// Mode is the plan's mode. A dynamic-to-static conversion (ModeConvertToStatic)
	// lists the cluster link's topics, each promoted one reads "promoted", and
	// the footer counts link topics instead of topics to migrate. A static-to-dynamic
	// conversion (ModeConvertToDynamic) has no topics, so the report is the route
	// checks and a one-outcome footer. A reversible static plan
	// (ModeReversibleStatic) heads the report with the move and the copy of the
	// link it reverses on, from Reversal.
	Mode reconcile.PlanMode
	// Reversal is a reversible static plan's sides and topic lists; nil on a
	// refusal, when the header names TargetDomain as where the route ends up.
	Reversal *reconcile.Reversal
}

// RenderReport writes the topic-centric plan to w: a header, the route checks
// (always every one), then the requested topics — blocked first, then ready,
// then unchanged — and a Terraform-style counts footer. Colours match the
// direct-API migration renderer (green ready, red blocked, faint unchanged,
// yellow warnings). Colour is gated by fatih/color's process-global
// color.NoColor, which the library initialises from os.Stdout's TTY status and
// the NO_COLOR env var — it is NOT keyed off w. So a non-terminal stdout (piped
// output, `go test`) yields plain text, but redirecting w to a file while stdout
// stays a TTY would still emit ANSI; set color.NoColor if that matters.
func RenderReport(w io.Writer, r reconcile.Report, v RenderView) {
	green := color.New(color.FgGreen)
	red := color.New(color.FgRed)
	yellow := color.New(color.FgYellow)
	faint := color.New(color.Faint)
	bold := color.New(color.Bold)
	conversion := v.Mode == reconcile.ModeConvertToStatic
	toDynamic := v.Mode == reconcile.ModeConvertToDynamic
	reversible := v.Mode == reconcile.ModeReversibleStatic

	if v.Route != "" {
		switch {
		case toDynamic:
			// The route becomes dynamic on its source; the target domain is only added.
			_, _ = fmt.Fprintln(w, bold.Sprintf("Conversion plan · route %q → dynamic on its source (adds %s)", v.Route, v.TargetDomain))
		case conversion:
			_, _ = fmt.Fprintln(w, bold.Sprintf("Conversion plan · route %q → static on %s", v.Route, v.TargetDomain))
		case reversible:
			renderReversibleHeader(w, bold, v)
		default:
			_, _ = fmt.Fprintln(w, bold.Sprintf("Migration plan · route %q → %s", v.Route, v.TargetDomain))
		}
		_, _ = fmt.Fprintln(w)
	}

	// Where the route coordinates consumer groups. Printed only for the
	// destination: a source-coordinated report is left exactly as it was.
	if r.Coordination == reconcile.CoordinationDestination {
		_, _ = fmt.Fprintf(w, "Coordination: %s\n", r.Coordination)
		_, _ = fmt.Fprintln(w)
	}

	// Route checks — always every line, pass or fail.
	_, _ = fmt.Fprintln(w, "Route checks")
	failedGates := 0
	for _, p := range r.Preconditions {
		switch {
		case p.Skipped:
			// Advisory, never a refusal reason (OK is always true here) — but
			// must not render as a plain "[OK] passed" the way a real pass does,
			// since that would claim a verification that never happened.
			_, _ = fmt.Fprintf(w, "  %s %s\n", yellow.Sprint("[WARN]"), yellow.Sprintf("%s — %s", p.Name, p.Detail))
			renderEvidence(w, faint, p.Evidence)
		case p.OK:
			_, _ = fmt.Fprintf(w, "  %s %s\n", green.Sprint("[OK]"), p.Name)
		default:
			failedGates++
			_, _ = fmt.Fprintf(w, "  %s %s\n", red.Sprint("[FAIL]"), red.Sprintf("%s — %s", p.Name, p.Detail))
			renderEvidence(w, faint, p.Evidence)
		}
	}

	// A gate that fails before topic evaluation leaves no topics to list. The
	// pod check fails after topics are evaluated, so its refusal still shows
	// them below.
	topicsEvaluated := len(r.Migratable)+len(r.SwitchOnly)+len(r.AwaitStopped)+len(r.MirrorSettling)+len(r.Unchanged)+len(r.FailFast) > 0
	if failedGates > 0 && !topicsEvaluated && !toDynamic {
		// No topic lines to attach warnings to, but a refusal's warnings can
		// matter most (e.g. a route kcp left fenced): print them all.
		for _, wn := range r.Warnings {
			_, _ = fmt.Fprintf(w, "  %s %s\n", yellow.Sprint("[WARN]"), yellow.Sprint(wn))
		}
		_, _ = fmt.Fprintln(w)
		_, _ = fmt.Fprintln(w, red.Sprintf("Refused at route checks — %d failed. No topics evaluated, no artifacts.", failedGates))
		return
	}

	// Topics — blocked first (what Omar must fix), then ready, then unchanged.
	total := len(r.FailFast) + len(r.Migratable) + len(r.SwitchOnly) + len(r.AwaitStopped) + len(r.MirrorSettling) + len(r.Unchanged)
	switch {
	case toDynamic:
		// No topics: the route checks and the footer are the whole report.
	case !conversion:
		_, _ = fmt.Fprintln(w)
		_, _ = fmt.Fprintf(w, "Topics · %d requested\n", total)
	case total > 0:
		_, _ = fmt.Fprintln(w)
		_, _ = fmt.Fprintf(w, "Link topics · %d\n", total)
	}
	// A conversion's settled topics are promoted mirrors already routed to the target.
	unchangedWord := "unchanged"
	if conversion {
		unchangedWord = "promoted"
	}
	// A reversible plan's in-flight topics are mid-reversal; nothing is promoted.
	awaitWord := "awaiting promotion"
	if reversible {
		awaitWord = "awaiting reversal"
	}

	width := 0
	for _, group := range [][]reconcile.TopicVerdict{r.FailFast, r.Migratable, r.SwitchOnly, r.AwaitStopped, r.MirrorSettling, r.Unchanged} {
		for _, tv := range group {
			if len(tv.Topic) > width {
				width = len(tv.Topic)
			}
		}
	}

	renderTopic := func(glyph string, col *color.Color, word string, tv reconcile.TopicVerdict, showReason bool) {
		// The topic name is padded plain (no ANSI) so columns align; glyph and
		// status word carry the colour.
		_, _ = fmt.Fprintf(w, "  %s %-*s  %s\n", col.Sprint(glyph), width, tv.Topic, col.Sprint(word))
		if showReason && tv.Reason != "" {
			_, _ = fmt.Fprintf(w, "      %s %s\n", faint.Sprint("↳"), tv.Reason)
		}
		if v.Verbose {
			_, _ = fmt.Fprintf(w, "      %s %s\n", faint.Sprint("↳"),
				faint.Sprintf("source %s · mirror %s · target %s · routes %s", tv.S, tv.M, tv.T, tv.R))
		}
		for _, wn := range warningsForTopic(tv.Topic, r.Warnings) {
			_, _ = fmt.Fprintf(w, "      %s %s\n", yellow.Sprint("[WARN]"), yellow.Sprint(wn))
		}
	}

	for _, tv := range r.FailFast {
		renderTopic("[FAIL]", red, "blocked", tv, true)
	}
	for _, tv := range r.Migratable {
		renderTopic("+", green, "ready", tv, false)
	}
	for _, tv := range r.SwitchOnly {
		renderTopic("→", green, "switch (resume)", tv, false)
	}
	for _, tv := range r.AwaitStopped {
		renderTopic("~", yellow, awaitWord, tv, false)
	}
	for _, tv := range r.MirrorSettling {
		renderTopic("~", yellow, "writable, mirror back settling", tv, false)
	}
	for _, tv := range r.Unchanged {
		renderTopic("=", faint, unchangedWord, tv, false)
	}

	// Any warning that doesn't reference a listed topic (rare) → trailing note.
	for _, wn := range unattachedWarnings(r) {
		_, _ = fmt.Fprintf(w, "  %s %s\n", yellow.Sprint("[WARN]"), yellow.Sprint(wn))
	}

	// Footer — Terraform-style counts, blocked shown only when there are any.
	nMig, nBlk, nUnch := len(r.Migratable), len(r.FailFast), len(r.Unchanged)
	var parts []string
	switch {
	case toDynamic:
		parts = toDynamicFooterParts(r)
	case conversion:
		parts = conversionFooterParts(r, total)
	default:
		parts = append(parts, fmt.Sprintf("%d to migrate", nMig))
		if nBlk > 0 {
			parts = append(parts, fmt.Sprintf("%d blocked", nBlk))
		}
		if n := len(r.SwitchOnly); n > 0 {
			parts = append(parts, fmt.Sprintf("%d to switch", n))
		}
		if n := len(r.AwaitStopped); n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, awaitWord))
		}
		if n := len(r.MirrorSettling); n > 0 {
			parts = append(parts, fmt.Sprintf("%d mirror(s) back settling", n))
		}
		parts = append(parts, fmt.Sprintf("%d unchanged", nUnch))
		if r.RestoreOffsetSync {
			parts = append(parts, "offset-sync restore")
		}
		if r.ConvertToStatic {
			parts = append(parts, "route to static")
		}
	}

	var outcome string
	switch {
	case r.Refused():
		outcome = red.Sprint("(refused — no artifacts)")
	case toDynamic && !r.ConvertToDynamic:
		outcome = faint.Sprint("(nothing to do)")
	case !toDynamic && nMig == 0 && len(r.SwitchOnly) == 0 && len(r.AwaitStopped) == 0 && len(r.MirrorSettling) == 0 && !r.RestoreOffsetSync && !r.ConvertToStatic:
		outcome = faint.Sprint("(nothing to do)")
	default:
		note := v.ArtifactNote
		if note == "" {
			note = "artifacts written"
		}
		outcome = green.Sprintf("(%s)", note)
	}
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintf(w, "Plan: %s  %s\n", strings.Join(parts, ", "), outcome)
}

// renderReversibleHeader names the route and the move (from the side it is
// bound to, to the writable side), the copy of the link a reversal runs on when
// there is one, and a back-out.
func renderReversibleHeader(w io.Writer, bold *color.Color, v RenderView) {
	r := v.Reversal
	if r == nil {
		_, _ = fmt.Fprintln(w, bold.Sprintf("Reversible migration plan · route %q → %s", v.Route, v.TargetDomain))
		return
	}
	if r.SettlingOnly() {
		_, _ = fmt.Fprintln(w, bold.Sprintf("Reversible migration plan · route %q: already on %s", v.Route, r.Sides.WritableDomain))
		_, _ = fmt.Fprintf(w, "Already switched: clients write on %s. Only the wait for the mirrors back on %s is left; no gateway change\n",
			r.Sides.WritableDomain, r.Sides.MirrorDomain)
		return
	}
	bound := r.Sides.MirrorDomain
	if r.Sides.Bound == r.Sides.Writable {
		bound = r.Sides.WritableDomain
	}
	_, _ = fmt.Fprintln(w, bold.Sprintf("Reversible migration plan · route %q: %s → %s", v.Route, bound, r.Sides.WritableDomain))
	if len(r.Reverse)+len(r.AwaitStopped) > 0 {
		_, _ = fmt.Fprintf(w, "Reversal runs on the %s copy of the link (%s)\n", r.ReverseOn, r.Sides.WritableDomain)
	}
	if r.Sides.BackOut {
		_, _ = fmt.Fprintf(w, "Back-out: the route stays on %s; the switch only removes kcp's fence\n", r.Sides.WritableDomain)
	}
}

// renderEvidence prints what a check observed, one line each, under it.
func renderEvidence(w io.Writer, faint *color.Color, evidence []string) {
	for _, line := range evidence {
		_, _ = fmt.Fprintf(w, "      %s %s\n", faint.Sprint("↳"), faint.Sprint(line))
	}
}

// conversionFooterParts counts a conversion in its own terms: whether the route switches to
// static, how many link topics were checked, and how many of them block it. An already-static
// route (nothing checked, nothing to switch) says so.
func conversionFooterParts(r reconcile.Report, linkTopics int) []string {
	var parts []string
	if r.ConvertToStatic {
		parts = append(parts, "route to static")
	}
	switch {
	case linkTopics == 1:
		parts = append(parts, "1 link topic")
	case linkTopics > 1:
		parts = append(parts, fmt.Sprintf("%d link topics", linkTopics))
	}
	if n := len(r.FailFast); n > 0 {
		parts = append(parts, fmt.Sprintf("%d blocked", n))
	}
	if len(parts) == 0 {
		if r.Refused() {
			return []string{"0 link topics"}
		}
		return []string{"route already static on its target"}
	}
	return parts
}

// warningsForTopic returns the warnings whose text references topic by its
// quoted name (how the reconcile core spells topics in warning messages).
func warningsForTopic(topic string, warnings []string) []string {
	needle := "\"" + topic + "\""
	var out []string
	for _, wn := range warnings {
		if strings.Contains(wn, needle) {
			out = append(out, wn)
		}
	}
	return out
}

// unattachedWarnings returns warnings that reference none of the listed topics,
// so nothing is silently dropped when a warning can't be attached to a line.
func unattachedWarnings(r reconcile.Report) []string {
	listed := make([]reconcile.TopicVerdict, 0, len(r.FailFast)+len(r.Migratable)+len(r.SwitchOnly)+len(r.AwaitStopped)+len(r.MirrorSettling)+len(r.Unchanged))
	listed = append(listed, r.FailFast...)
	listed = append(listed, r.Migratable...)
	listed = append(listed, r.SwitchOnly...)
	listed = append(listed, r.AwaitStopped...)
	listed = append(listed, r.MirrorSettling...)
	listed = append(listed, r.Unchanged...)
	var out []string
	for _, wn := range r.Warnings {
		attached := false
		for _, tv := range listed {
			if strings.Contains(wn, "\""+tv.Topic+"\"") {
				attached = true
				break
			}
		}
		if !attached {
			out = append(out, wn)
		}
	}
	return out
}

// toDynamicFooterParts is a static-to-dynamic conversion's one outcome: the
// route to convert, or nothing (a refusal names no outcome).
func toDynamicFooterParts(r reconcile.Report) []string {
	switch {
	case r.ConvertToDynamic && r.Coordination == reconcile.CoordinationDestination:
		// Destination coordination fences the route and copies group offsets first.
		return []string{"fence", "group offsets to the destination", "route to dynamic on its source"}
	case r.ConvertToDynamic:
		return []string{"route to dynamic on its source"}
	case r.Refused():
		return []string{"route to dynamic"}
	}
	return []string{"route already dynamic on its source"}
}
