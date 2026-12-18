package groupsync

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"go.opentelemetry.io/otel/attribute"

	"github.com/confluentinc/kcp/internal/services/groupoffsets"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/tracing"
	"github.com/confluentinc/kcp/internal/types"
)

// Handoff is the snapshot Verify hands to Sync: the last committed-offset snapshot, restricted to the
// in-scope groups. Never nil after a pass.
type Handoff = groupoffsets.Snapshot

// ScopeFunc runs the caller's link and group checks on the gathered facts. committed maps each source group
// that holds commits to the topics it commits on (snapshot 1's CommittedTopics).
type ScopeFunc func(facts *migplan.ConvertFacts, committed map[string][]string) reconcile.LinkScope

// VerifyInput is what Verify reads.
type VerifyInput struct {
	// Facts are the gathered facts; Facts.Link must be set.
	Facts *migplan.ConvertFacts
	// Report is the checks already run; Verify extends a clone of it and never writes to the caller's slices.
	Report reconcile.Report
	// Scope runs the link and group checks.
	Scope ScopeFunc
	Deps  Dependencies
	// Policy is the execute-time policy; the caller validates it.
	Policy   Policy
	Reporter Reporter
	// SpanPrefix prefixes the span names ("d2s" gives "d2s.check_link_scope").
	SpanPrefix string
	// PolicyPath is the manifest path of the policies section, named when detection is disabled.
	PolicyPath string
	// Refused is the caller's refusal sentinel (d2s.ErrVerifyRefused, s2d.ErrVerifyRefused). A *Refusal
	// wraps it, so a refused check's span ends with the caller's wording.
	Refused error
}

// Refusal is a check that refused. Report is every check run so far, for the caller to render; Verify never
// renders.
type Refusal struct {
	Report reconcile.Report
	// Sentinel is the caller's refusal sentinel (VerifyInput.Refused); nil leaves the reasons alone.
	Sentinel error
}

// Error is the sentinel's text, a colon and a newline, then every reason; or only the reasons without a
// sentinel.
func (r *Refusal) Error() string {
	if r.Sentinel == nil {
		return Reasons(r.Report)
	}
	return r.Sentinel.Error() + ":\n" + Reasons(r.Report)
}

// Unwrap is the sentinel, so errors.Is matches it.
func (r *Refusal) Unwrap() error { return r.Sentinel }

// Reasons lists every failed check and refused topic of report, one per line.
func Reasons(report reconcile.Report) string {
	var reasons []string
	for _, pc := range report.Preconditions {
		if !pc.OK {
			reasons = append(reasons, pc.Name+": "+pc.Detail)
		}
	}
	for _, tv := range report.FailFast {
		reasons = append(reasons, tv.Topic+": "+tv.Reason)
	}
	return strings.Join(reasons, "\n")
}

// Verify takes the first committed-offset snapshot, runs in.Scope, optionally waits and takes a second
// snapshot to catch commits that bypass the gateway, re-checks split brain on a fresh destination listing
// and returns the last snapshot restricted to the in-scope groups. A check that refuses returns *Refusal;
// a read failure or rogue commit is a plain error.
func Verify(ctx context.Context, in VerifyInput) (Handoff, error) {
	report := in.Report
	report.Preconditions = slices.Clone(report.Preconditions)
	report.FailFast = slices.Clone(report.FailFast)
	report.Warnings = slices.Clone(report.Warnings)
	deps, p, r := in.Deps, in.Policy, in.Reporter

	// Snapshot 1.
	groups, err := groupoffsets.ListGroups(ctx, "source", deps.SourceGroups)
	if err != nil {
		return nil, fmt.Errorf("listing source consumer groups for the first snapshot: %w", err)
	}
	first, err := groupoffsets.TakeSnapshot(ctx, deps.Fetchers, groups, p.Workers)
	if err != nil {
		return nil, fmt.Errorf("taking the first committed-offset snapshot: %w", err)
	}
	r.Detail("First snapshot: %d of %d source consumer group(s) have committed offsets", len(first), len(groups))

	// The link and group checks. The untracked-topic warning (scope.UntrackedTopicsWarning) is reconcile's
	// alone and is not repeated here.
	var scope reconcile.LinkScope
	if err := inSpan(ctx, in.SpanPrefix+".check_link_scope", func(ctx context.Context) error {
		scope = in.Scope(in.Facts, first.CommittedTopics())
		report.Unchanged = scope.Unchanged
		report.FailFast = scope.FailFast
		report.Preconditions = append(report.Preconditions, scope.Preconditions...)
		report.Warnings = append(report.Warnings, scope.Warnings...)
		// The in-scope groups exist once the group rule passed, so a later refusal (split brain) keeps the count.
		if scope.InScopeGroups != nil {
			tracing.SetAttributes(ctx, attribute.Int("kcp.groups.in_scope", len(scope.InScopeGroups)))
		}
		if scope.Refused() {
			return &Refusal{Report: report, Sentinel: in.Refused}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	inScope := scope.InScopeGroups
	r.Success("Link topics and consumer groups re-checked: %d link topic(s), %d in-scope consumer group(s)", len(in.Facts.Link.LinkMirrors), len(inScope))

	// Only with a non-zero window: wait, snapshot 2 from a fresh listing, and the diff.
	// ErrRogueCommits is returned as is; so is a wait, list or fetch failure (not evidence of a commit).
	second := first
	if p.DetectUnroutedCommitsDuration == 0 {
		slog.Debug("unrouted commit detection disabled, skipping")
		r.Detail("Detection disabled (%s.detectUnroutedCommitsDuration=0) — skipping check", in.PolicyPath)
		tracing.MarkSkipped(ctx, "detection_disabled")
	} else {
		r.Detail("Watching committed offsets for %s, for a client committing to the source directly...", p.DetectUnroutedCommitsDuration)
		second, err = groupoffsets.DetectRogueCommits(ctx, first, deps.SourceGroups, deps.Fetchers, p.Workers, p.DetectUnroutedCommitsDuration, deps.Wait)
		if err != nil {
			return nil, err
		}
		r.Success("Committed offsets held still while fenced — no direct commits detected")
	}

	// Split-brain again, after snapshot 1. Refusal only; the idle-group warning is not repeated.
	listing, err := groupoffsets.ListGroups(ctx, "destination", deps.DestinationGroups)
	if err != nil {
		return nil, fmt.Errorf("listing destination consumer groups after snapshot 1: %w", err)
	}
	if err := inSpan(ctx, in.SpanPrefix+".check_split_brain", func(context.Context) error {
		splitBrain, _ := reconcile.CheckGroupSplitBrain(inScope, groupStates(listing))
		if !splitBrain.OK {
			report.Preconditions = replacePrecondition(report.Preconditions, splitBrain)
			return &Refusal{Report: report, Sentinel: in.Refused}
		}
		return nil
	}); err != nil {
		return nil, err
	}

	// Hand-off. Never nil after a pass, even with no in-scope group: sync then writes nothing. A pass
	// renders no report, so the link scope's warnings (idle destination groups whose offsets sync will
	// overwrite) are printed here.
	handoff := restrictTo(second, inScope)
	for _, wn := range scope.Warnings {
		r.Warn("%s", wn)
	}
	r.Success("Fence verified — %d consumer group(s) to sync", len(handoff))
	return handoff, nil
}

// groupStates is each listed group's state.
func groupStates(listing []types.ConsumerGroupListing) map[string]string {
	out := make(map[string]string, len(listing))
	for _, l := range listing {
		out[l.GroupID] = l.State
	}
	return out
}

// restrictTo is snap with only groups' entries. The result is never nil.
func restrictTo(snap groupoffsets.Snapshot, groups []string) groupoffsets.Snapshot {
	out := groupoffsets.Snapshot{}
	for _, g := range groups {
		if offsets, ok := snap[g]; ok {
			out[g] = offsets
		}
	}
	return out
}

// replacePrecondition puts pc in place of the precondition with the same name, or appends it.
func replacePrecondition(pcs []reconcile.PreconditionResult, pc reconcile.PreconditionResult) []reconcile.PreconditionResult {
	out := make([]reconcile.PreconditionResult, 0, len(pcs)+1)
	replaced := false
	for _, p := range pcs {
		if p.Name == pc.Name {
			out = append(out, pc)
			replaced = true
			continue
		}
		out = append(out, p)
	}
	if !replaced {
		out = append(out, pc)
	}
	return out
}
