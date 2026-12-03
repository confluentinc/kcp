package rs

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
)

// ErrVerifyRefused is returned by VerifyFence when a check refuses on the facts read after the fence. The refusal
// itself is printed with the reconcile report renderer, as --dry-run prints it.
var ErrVerifyRefused = errors.New("the reversible migration's checks refused after the fence")

const (
	fenceStillOnCheckName  = "kcp's fence is still on the route"
	sameRunCheckName       = "the route and topics are as planned"
	reverseAcceptCheckName = "reverse-and-start would be accepted"
)

// VerifyFence re-reads the whole plan behind the fence and refuses unless it still describes this run: not
// refused, kcp's fence on the route, the same sides and every topic in the same bucket, and the cluster willing
// to reverse the topics left to reverse (a validate-only request, which reverses nothing). A gateway changed since
// the plan is gateway.ErrGatewayChanged, a refusal is ErrVerifyRefused, and a read failure is a plain error.
func (a *RSActions) VerifyFence(ctx context.Context, config *migrun.MigrationConfig) error {
	var plan *reconcile.Plan
	if err := inSpan(ctx, "rs.gather_plan", func(ctx context.Context) error {
		var err error
		plan, err = a.deps.Gather(ctx)
		if err != nil {
			return fmt.Errorf("re-reading the migration after the fence: %w", err)
		}
		if plan == nil {
			return errors.New("re-reading the migration after the fence: the gatherer returned no plan")
		}
		if err := a.gw.VerifyObservedUnchangedSincePlan(a.target(config), plan.GatewayGeneration); err != nil {
			return err
		}
		if plan.Report.Refused() {
			return a.refuse(config, plan.Report, plan.Reversal)
		}
		if plan.Reversal == nil || !plan.Reversal.Sides.Fenced {
			return a.refuse(config, withFailed(plan.Report, fenceStillOnCheckName,
				"the route no longer carries kcp's fence: it was removed or reverted after the fence step"), plan.Reversal)
		}
		return nil
	}); err != nil {
		return err
	}

	if err := inSpan(ctx, "rs.same_run", func(context.Context) error {
		if problems := sameRun(a.reversal, *plan.Reversal); len(problems) > 0 {
			return a.refuse(config, withFailed(plan.Report, sameRunCheckName, strings.Join(problems, "; ")), plan.Reversal)
		}
		return nil
	}); err != nil {
		return err
	}

	if len(a.reversal.Reverse) > 0 {
		if err := inSpan(ctx, "rs.validate_reverse", func(ctx context.Context) error {
			side := a.reversal.ReverseOn
			link := a.deps.Link(side)
			resp, err := link.Client.ReverseAndStartMirrorTopics(ctx, link.Config, a.reversal.Reverse, clusterlink.ReverseValidateOnly())
			if err != nil {
				return fmt.Errorf("validating reverse-and-start on %s: %w", a.deps.Input.ClusterLabel(side), err)
			}
			if resp == nil {
				return fmt.Errorf("validating reverse-and-start on %s: no response", a.deps.Input.ClusterLabel(side))
			}
			if refusals := validateRefusals(a.reversal.Reverse, resp); len(refusals) > 0 {
				return a.refuse(config, withFailed(plan.Report, reverseAcceptCheckName, strings.Join(refusals, "; ")), plan.Reversal)
			}
			return nil
		}); err != nil {
			return err
		}
	}

	a.reporter.Success("Fence verified: the plan still holds")
	return nil
}

// validateRefusals is every requested topic the validate-only answer does not accept, sorted. The cluster answers
// each requested topic with an entry, so a topic with no entry is not accepted: silence is not consent.
func validateRefusals(requested []string, resp *clusterlink.ReverseMirrorTopicsResponse) []string {
	answered := make(map[string]bool, len(resp.Data))
	for _, d := range resp.Data {
		answered[d.MirrorTopicName] = true
	}
	var refusals []string
	for topic, msg := range resp.Failed() {
		refusals = append(refusals, topic+": "+msg)
	}
	for _, topic := range requested {
		if !answered[topic] {
			refusals = append(refusals, topic+": no answer from the cluster")
		}
	}
	sort.Strings(refusals)
	return refusals
}

// sameRun returns how fresh differs from orig as a run, or nothing when it is the same run. A topic may move from
// AwaitStopped to SwitchOnly: a reversal an earlier run submitted that finished since the plan. Every other move
// between buckets, and any topic joining or leaving the run, is a problem.
func sameRun(orig, fresh reconcile.Reversal) []string {
	var problems []string
	if orig.Sides.Writable != fresh.Sides.Writable {
		problems = append(problems, fmt.Sprintf("writable side changed from %s to %s", orig.Sides.Writable, fresh.Sides.Writable))
	}
	if orig.Sides.Bound != fresh.Sides.Bound {
		problems = append(problems, fmt.Sprintf("route bound side changed from %s to %s", orig.Sides.Bound, fresh.Sides.Bound))
	}

	was, now := buckets(orig), buckets(fresh)
	topics := make([]string, 0, len(was)+len(now))
	for t := range was {
		topics = append(topics, t)
	}
	for t := range now {
		if _, ok := was[t]; !ok {
			topics = append(topics, t)
		}
	}
	sort.Strings(topics)
	for _, t := range topics {
		before, inOrig := was[t]
		after, inFresh := now[t]
		switch {
		case !inOrig:
			problems = append(problems, fmt.Sprintf("%s is new to the run", t))
		case !inFresh:
			problems = append(problems, fmt.Sprintf("%s is no longer in the run", t))
		case before == after, before == reconcile.AwaitStopped && after == reconcile.SwitchOnly:
		default:
			problems = append(problems, fmt.Sprintf("%s was %s and is now %s", t, before, after))
		}
	}
	return problems
}

// buckets is each of r's topics with the bucket it is in: Reverse is Migratable.
func buckets(r reconcile.Reversal) map[string]reconcile.Verdict {
	out := make(map[string]reconcile.Verdict, len(r.Reverse)+len(r.AwaitStopped)+len(r.SwitchOnly))
	for _, list := range []struct {
		topics  []string
		verdict reconcile.Verdict
	}{{r.Reverse, reconcile.Migratable}, {r.AwaitStopped, reconcile.AwaitStopped}, {r.SwitchOnly, reconcile.SwitchOnly}} {
		for _, t := range list.topics {
			out[t] = list.verdict
		}
	}
	return out
}

// withFailed is report with a failed precondition name added.
func withFailed(report reconcile.Report, name, detail string) reconcile.Report {
	report.Preconditions = append(append([]reconcile.PreconditionResult(nil), report.Preconditions...),
		reconcile.PreconditionResult{Name: name, Detail: detail})
	return report
}

// refuse renders report as --dry-run would and returns ErrVerifyRefused carrying every failed check.
func (a *RSActions) refuse(config *migrun.MigrationConfig, report reconcile.Report, fresh *reconcile.Reversal) error {
	migplan.RenderReport(a.deps.Out, report, migplan.RenderView{
		Route:        config.Route,
		TargetDomain: a.deps.Input.WritableOn,
		Mode:         reconcile.ModeReversibleStatic,
		Reversal:     fresh,
	})
	return fmt.Errorf("%w:\n%s", ErrVerifyRefused, strings.Join(failedChecks(report), "\n"))
}

// failedChecks is every failed precondition of report as "name: detail", then every fail-fast topic as
// "topic: reason".
func failedChecks(report reconcile.Report) []string {
	var reasons []string
	for _, pc := range report.Preconditions {
		if !pc.OK {
			reasons = append(reasons, pc.Name+": "+pc.Detail)
		}
	}
	for _, tv := range report.FailFast {
		reasons = append(reasons, tv.Topic+": "+tv.Reason)
	}
	return reasons
}
