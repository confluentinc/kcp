package s2d

import (
	"context"
	"errors"
	"fmt"

	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/groupsync"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/confluentinc/kcp/internal/tracing"
)

// ErrVerifyRefused is returned by VerifyFence when a conversion check refuses on the facts gathered after the
// fence. The refusal itself is printed with the reconcile report renderer, as --dry-run prints it.
var ErrVerifyRefused = errors.New("the conversion's checks refused after the fence")

// errNoGroupSync is a verify_fence or sync_offsets called on actions WithGroupSync did not wire.
var errNoGroupSync = errors.New("the route conversion's group sync is not wired (WithGroupSync)")

// VerifyFence runs after the static route's fence is confirmed on the gateway and re-reads every fact:
//
//  1. gather the facts, confirm the gateway is unchanged since the plan, and re-check that the route is still
//     the static route on its source carrying kcp's fence (reconcile.CheckToDynamicFenced), then reconcile's
//     link and cluster checks (offset sync off, cluster identities; reconcile.CheckToDynamicLinkAndClusters),
//     then the credential checks; a refusal here comes before snapshot 1, because a denied probe means the listings
//     may be partial;
//  2. to 8. groupsync.Verify: snapshot 1, the group rule over the link's mirrors with the plan-time wording
//     (reconcile.CheckGroupScope with ToDynamic, so a group that began committing on an unmirrored topic
//     since the plan is refused, R10), split brain and share clash, the optional direct-commit window,
//     split brain again, and the hand-off of the last snapshot restricted to the in-scope groups.
//
// A refusal is returned as ErrVerifyRefused; a read failure is a plain error, never a refusal.
func (a *S2DActions) VerifyFence(ctx context.Context, config *migrun.MigrationConfig, p Policy) error {
	a.handoff = nil
	if a.deps == nil {
		return errNoGroupSync
	}
	if p.DetectUnroutedCommitsDuration < 0 {
		return fmt.Errorf("verify_fence needs a detection window of zero (skip) or above, got %s", p.DetectUnroutedCommitsDuration)
	}

	// 1. Gather and probe.
	var (
		facts  *migplan.ConvertFacts
		report reconcile.Report
	)
	if err := inSpan(ctx, "s2d.gather_facts", func(ctx context.Context) error {
		var err error
		facts, err = a.deps.Gather(ctx)
		if err != nil {
			return fmt.Errorf("gathering the conversion's facts after the fence: %w", err)
		}
		if facts == nil || facts.Link == nil {
			return errors.New("gathering the conversion's facts after the fence: the gatherer returned no cluster-link status")
		}
		// The gather already read the gateway, so the version it saw is the check: no extra read. A moved
		// gateway is not a refusal (that would roll back); it stops the run with no further gateway write. A nil
		// gateway falls through to CheckToDynamicFenced, which refuses it as a missing route.
		if facts.Gateway != nil {
			if err := a.gw.VerifyObservedUnchangedSincePlan(a.target(config), facts.Gateway.Generation); err != nil {
				return err
			}
		}
		report.Preconditions = reconcile.CheckToDynamicFenced(a.deps.Input, facts.Gateway)
		if report.Refused() {
			return a.refuse(config, report)
		}
		// Reconcile's link and cluster checks, on the post-fence facts: offset sync turned on since the plan
		// would overwrite the offsets sync_offsets copies.
		report.Preconditions = append(report.Preconditions,
			reconcile.CheckToDynamicLinkAndClusters(a.deps.Input, facts.Link.OffsetSyncEnabled, facts.IDs)...)
		if report.Refused() {
			return a.refuse(config, report)
		}
		report.Preconditions = append(report.Preconditions, reconcile.ConvertCredentialChecks(facts.GroupFacts(nil))...)
		if report.Refused() {
			return a.refuse(config, report)
		}
		return nil
	}); err != nil {
		return err
	}
	a.reporter.Success("Route, cluster link, clusters and credentials re-checked after the fence")

	// 2. to 8. Snapshot, group checks, the direct-commit window, split brain, hand-off.
	handoff, err := groupsync.Verify(ctx, groupsync.VerifyInput{
		Facts:  facts,
		Report: report,
		Scope: func(facts *migplan.ConvertFacts, committed map[string][]string) reconcile.LinkScope {
			gf := facts.GroupFacts(committed)
			return reconcile.CheckGroupScope(reconcile.GroupScopeInput{
				Mirrors:         facts.Link.LinkMirrors,
				SourceTopics:    facts.SourceTopics,
				CommittedTopics: gf.TrackedTopics,
				TargetStates:    gf.TargetStates,
				TargetTypes:     gf.TargetTypes,
				ToDynamic:       true,
			})
		},
		Deps:       a.deps.groupsync(),
		Policy:     p.groupsync(),
		Reporter:   groupsyncReporter{a.reporter},
		SpanPrefix: "s2d",
		PolicyPath: "spec.staticToDynamicConversion.policies",
		Refused:    ErrVerifyRefused,
	})
	var refusal *groupsync.Refusal
	if errors.As(err, &refusal) {
		return a.refuse(config, refusal.Report)
	}
	if err != nil {
		return err
	}
	a.handoff = handoff
	return nil
}

// refuse renders report as --dry-run would and returns ErrVerifyRefused carrying every failed check.
func (a *S2DActions) refuse(config *migrun.MigrationConfig, report reconcile.Report) error {
	migplan.RenderReport(a.deps.Out, report, migplan.RenderView{Route: config.Route, TargetDomain: a.deps.Input.TargetDomain, Mode: reconcile.ModeConvertToDynamic})
	return fmt.Errorf("%w:\n%s", ErrVerifyRefused, groupsync.Reasons(report))
}

// inSpan runs fn inside a span named name, a child of the span in ctx, and ends the span with fn's error (a
// refusal included, so a refused check shows as the span that refused).
func inSpan(ctx context.Context, name string, fn func(ctx context.Context) error) (err error) {
	ctx, span := tracing.Start(ctx, tracerName, name)
	defer func() { tracing.End(span, err) }()
	return fn(ctx)
}
