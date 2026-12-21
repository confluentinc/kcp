package d2s

import (
	"context"
	"errors"
	"fmt"

	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/groupsync"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
)

// ErrVerifyRefused is returned by VerifyFence when a conversion check refuses on the facts gathered after the
// fence. The refusal itself is printed with the reconcile report renderer, as --dry-run prints it.
var ErrVerifyRefused = errors.New("the conversion's checks refused after the fence")

// VerifyFence runs after the fence is confirmed as in force on the gateway and re-reads every fact:
//
//  1. gather the facts and re-run the route and credential checks; a refusal here comes before
//     snapshot 1, because a denied probe means the listings may be partial;
//  2. snapshot 1: a fresh strict listing of every source group, then their committed offsets;
//  3. the link and group checks on the gathered facts, including a first split-brain check on the
//     gathered destination listing; the in-scope groups form G;
//  4. to 6. only with a non-zero commits window: wait, take snapshot 2 from a fresh listing, and
//     compare (groupoffsets.DetectRogueCommits); any change is groupoffsets.ErrRogueCommits;
//  7. split-brain again, on a fresh destination listing (decision 23);
//  8. hand the last snapshot (2, or 1 if steps 4-6 were skipped), restricted to G, to sync_offsets.
//
// A refusal is returned as ErrVerifyRefused; a read failure is a plain error, never a refusal.
func (a *D2SActions) VerifyFence(ctx context.Context, config *migrun.MigrationConfig, p Policy) error {
	a.handoff = nil
	if p.DetectUnroutedCommitsDuration < 0 {
		return fmt.Errorf("verify_fence needs a detection window of zero (skip) or above, got %s", p.DetectUnroutedCommitsDuration)
	}

	// 1. Gather and probe.
	var (
		facts  *migplan.ConvertFacts
		report reconcile.Report
		view   reconcile.RouteView
	)
	if err := inSpan(ctx, "d2s.gather_facts", func(ctx context.Context) error {
		var err error
		facts, err = a.deps.Gather(ctx)
		if err != nil {
			return fmt.Errorf("gathering the conversion's facts after the fence: %w", err)
		}
		if facts == nil || facts.Link == nil {
			return errors.New("gathering the conversion's facts after the fence: the gatherer returned no cluster-link status")
		}
		// Confirm the gateway is unchanged since the plan. The gather already read the gateway, so the version
		// it saw is the check: no extra read. A moved gateway is not a refusal (that would roll back); it stops
		// the run with no further gateway write.
		// A nil gateway falls through to CheckPreconditions, which refuses it as a missing route.
		if facts.Gateway != nil {
			if err := a.gw.VerifyObservedUnchangedSincePlan(a.target(config), facts.Gateway.Generation); err != nil {
				return err
			}
		}
		routeChecks, v, ok := reconcile.CheckPreconditions(a.deps.Input, facts.Gateway, facts.Link.Facts(), facts.IDs)
		view = v
		report.Preconditions = routeChecks
		if !ok {
			return a.refuse(config, report)
		}
		report.Preconditions = append(report.Preconditions, convertFenceCheck(facts.Gateway))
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
	a.reporter.Success("Route and credentials re-checked after the fence")

	// 2. to 8. Snapshot, link and group checks, the direct-commit window, split-brain, hand-off.
	handoff, err := groupsync.Verify(ctx, groupsync.VerifyInput{
		Facts:  facts,
		Report: report,
		Scope: func(facts *migplan.ConvertFacts, committed map[string][]string) reconcile.LinkScope {
			gf := facts.GroupFacts(committed)
			return reconcile.CheckLinkScope(reconcile.LinkScopeInput{
				Mirrors:         facts.Link.LinkMirrors,
				SourceTopics:    facts.SourceTopics,
				TargetTopics:    facts.TargetTopics,
				Partitions:      facts.Partitions,
				View:            view,
				CommittedTopics: gf.TrackedTopics,
				TargetStates:    gf.TargetStates,
				TargetTypes:     gf.TargetTypes,
			})
		},
		Deps:       a.deps.groupsync(),
		Policy:     p.groupsync(),
		Reporter:   groupsyncReporter{a.reporter},
		SpanPrefix: "d2s",
		PolicyPath: "spec.dynamicToStaticConversion.policies",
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

// convertFenceCheckName names verify_fence's check that kcp's conversion fence is still on the route.
const convertFenceCheckName = "route carries kcp's conversion fence"

// convertFenceCheck refuses a route that lost kcp's convert fence after the fence step: every check
// verify_fence runs assumes the fence is up. gw has passed CheckPreconditions, so its route is set.
func convertFenceCheck(gw *reconcile.GatewayConfig) reconcile.PreconditionResult {
	rules, err := reconcile.ParseRules(gw.Route.Rules)
	if err == nil && rules.HasConvertFence() {
		return reconcile.PreconditionResult{Name: convertFenceCheckName, OK: true}
	}
	return reconcile.PreconditionResult{Name: convertFenceCheckName, Detail: "the route no longer carries kcp's conversion fence — it was removed or reverted after the fence step"}
}

// refuse renders report as --dry-run would and returns ErrVerifyRefused carrying every failed check.
func (a *D2SActions) refuse(config *migrun.MigrationConfig, report reconcile.Report) error {
	migplan.RenderReport(a.deps.Out, report, migplan.RenderView{Route: config.Route, TargetDomain: a.deps.Input.TargetDomain, Mode: reconcile.ModeConvertToStatic})
	return fmt.Errorf("%w:\n%s", ErrVerifyRefused, groupsync.Reasons(report))
}
