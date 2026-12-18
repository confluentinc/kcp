package rs

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/killpoint"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/confluentinc/kcp/internal/tracing"
)

// maxReverseAttempts is how many reverse-and-start requests a topic the cluster refuses is sent in, in all.
const maxReverseAttempts = 3

const noAnswer = "no answer from the cluster"

// ReverseSubmitted reports whether the run has sent a reverse-and-start request, answered or not. From then on it
// never unfences onto the side the route is bound to.
func (a *RSActions) ReverseSubmitted() bool { return a.reverseSubmitted }

// Reverse sends reverse-and-start for every topic left to reverse in one request, on the copy that becomes
// writable. A topic the cluster refuses is sent again, up to maxReverseAttempts in all. Splitting the request
// gains nothing: the link paces the reversal by topic, not by request.
func (a *RSActions) Reverse(ctx context.Context, config *migrun.MigrationConfig, p Policy) error {
	if len(a.reversal.Reverse) == 0 {
		tracing.MarkSkipped(ctx, "nothing_to_reverse")
		a.reporter.Detail("Nothing left to reverse")
		return nil
	}
	if err := a.checkLinkHealthy(ctx); err != nil {
		return err
	}
	link := a.deps.link(a.reversal.ReverseOn)
	label := a.deps.Input.ClusterLabel(a.reversal.ReverseOn)

	// Every request is past the point of no return, so the CR must still be the one kcp's fence left immediately
	// before it: every retry, and every request the client sends again after a lost answer.
	checkUnchanged := func(ctx context.Context) error {
		return a.gw.VerifyUnchangedSincePlan(ctx, a.target(config), "reverse")
	}

	remaining := slices.Sorted(slices.Values(a.reversal.Reverse))
	attempts := map[string]int{}
	for len(remaining) > 0 {
		if err := checkUnchanged(ctx); err != nil {
			return err
		}
		a.reverseSubmitted = true
		resp, err := link.Client.ReverseAndStartMirrorTopics(ctx, link.Config, remaining, clusterlink.ReverseCheckBeforeResend(checkUnchanged))
		if err != nil {
			return fmt.Errorf("reverse-and-start on %s: %w", label, err)
		}
		accepted, refused, err := a.readAnswer(ctx, link, remaining, resp)
		if err != nil {
			return fmt.Errorf("reading the mirror status on %s after reverse-and-start refused a topic: %w", label, err)
		}

		var exhausted string
		for _, t := range slices.Sorted(maps.Keys(refused)) {
			attempts[t]++
			a.reporter.warn("Topic %s reverse-and-start error (attempt %d/%d): %s", t, attempts[t], maxReverseAttempts, refused[t])
			if attempts[t] >= maxReverseAttempts && exhausted == "" {
				exhausted = t
			}
		}
		if len(accepted) > 0 {
			a.reporter.Success("Reverse-and-start accepted for %d topics on %s", len(accepted), label)
			remaining = slices.DeleteFunc(remaining, func(t string) bool { return slices.Contains(accepted, t) })
		}
		if exhausted != "" {
			return fmt.Errorf("topic %s failed reverse-and-start after %d attempts: %s", exhausted, maxReverseAttempts, refused[exhausted])
		}
		if len(accepted) > 0 && killpoint.ShouldCancelAfter(killpoint.AfterReverseAccepted) {
			slog.Warn("test kill-point reached — cancelling run to simulate an abrupt exit", "afterCheckpoint", killpoint.AfterReverseAccepted)
			return fmt.Errorf("test kill-point %q reached (reverse-and-start accepted, reversal not yet confirmed settled)", killpoint.AfterReverseAccepted)
		}

		if len(refused) > 0 {
			if err := tracing.Wait(ctx, "reverse_poll", p.interval()); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkLinkHealthy reads both copies' link_error immediately before the first reverse-and-start. verify_fence judged
// the link moments earlier, but a copy that breaks in between turns reverse-and-start into a half-reversal that
// neither side can finish, so an error here, or a failed read, stops the run while it can still roll back.
func (a *RSActions) checkLinkHealthy(ctx context.Context) error {
	var problems []string
	for _, s := range []reconcile.Side{reconcile.SideSource, reconcile.SideTarget} {
		link := a.deps.link(s)
		l, err := link.Client.GetClusterLink(ctx, link.Config)
		switch {
		case err != nil:
			problems = append(problems, fmt.Sprintf("the %s copy of the link could not be read: %v", s, err))
		case !reconcile.LinkHealthy(l.LinkError):
			problems = append(problems, fmt.Sprintf("the %s copy of the link reports link_error=%s", s, l.LinkError))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("%s; kcp sent no reverse-and-start, because on a broken link it can leave topics half-reversed. Fix the link (credentials, connectivity) and re-run",
			strings.Join(problems, "; "))
	}
	return nil
}

// readAnswer splits the topics sent into those resp accepts and those it refuses, with why. A refused topic that
// link's copy already shows reversing was reversed by an earlier request whose answer was lost, so it counts as
// accepted.
func (a *RSActions) readAnswer(ctx context.Context, link LinkCopy, sent []string, resp *clusterlink.ReverseMirrorTopicsResponse) ([]string, map[string]string, error) {
	accepted, refused := splitAnswer(sent, resp)
	if len(refused) == 0 {
		return accepted, refused, nil
	}
	cfg := link.Config
	cfg.Topics = nil
	mirrors, err := link.Client.ListMirrorTopics(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	for _, m := range mirrors {
		if _, ok := refused[m.MirrorTopicName]; !ok {
			continue
		}
		switch m.MirrorStatus {
		case clusterlink.MirrorStatusPendingSynchronize, clusterlink.MirrorStatusPendingStopped, clusterlink.MirrorStatusStopped:
			slog.Debug("reverse-and-start refused a topic already reversing; counting it as accepted",
				"topic", m.MirrorTopicName, "error", refused[m.MirrorTopicName])
			delete(refused, m.MirrorTopicName)
			accepted = append(accepted, m.MirrorTopicName)
		}
	}
	return accepted, refused, nil
}

// splitAnswer sorts the topics sent into those resp accepts and those it refuses. A topic with no entry in the
// answer is refused: silence is not acceptance.
func splitAnswer(sent []string, resp *clusterlink.ReverseMirrorTopicsResponse) (accepted []string, refused map[string]string) {
	refused = map[string]string{}
	answered := map[string]bool{}
	failed := map[string]string{}
	if resp != nil {
		for _, d := range resp.Data {
			answered[d.MirrorTopicName] = true
		}
		failed = resp.Failed()
	}
	for _, t := range sent {
		switch msg, bad := failed[t]; {
		case bad:
			refused[t] = msg
		case !answered[t]:
			refused[t] = noAnswer
		default:
			accepted = append(accepted, t)
		}
	}
	return accepted, refused
}

// AwaitSettled waits until every topic the run moves is settled writable on the writable side.
func (a *RSActions) AwaitSettled(ctx context.Context, config *migrun.MigrationConfig, p Policy) error {
	if len(a.reversal.Reverse) == 0 && len(a.reversal.AwaitStopped) == 0 {
		tracing.MarkSkipped(ctx, "nothing_reversing")
		a.reporter.Detail("Nothing reversing; skipping the settle wait")
		return nil
	}
	return a.awaitSettled(ctx, config.MigrateTopics, p)
}

// stuckTopics follows, poll by poll, the topics a settle check reports stuck. A topic is confirmed only when two
// polls in a row give it the same problem: each poll reads the two copies of the link one after the other, so a
// single poll mid-reversal can pair rows that never existed together.
type stuckTopics struct {
	last, confirmed map[string]string
}

// confirm records this poll's stuck topics and returns those confirmed with a problem not returned for them before.
func (s *stuckTopics) confirm(now []reconcile.StuckTopic) []reconcile.StuckTopic {
	if s.confirmed == nil {
		s.confirmed = map[string]string{}
	}
	var out []reconcile.StuckTopic
	seen := make(map[string]string, len(now))
	for _, t := range now {
		seen[t.Topic] = t.Problem
		if s.last[t.Topic] == t.Problem && s.confirmed[t.Topic] != t.Problem {
			s.confirmed[t.Topic] = t.Problem
			out = append(out, t)
		}
	}
	s.last = seen
	return out
}

// awaitSettled polls until topics are settled writable on the writable side, with no deadline: kcp cannot predict
// how long a reversal takes, and some stuck mirrors (PAUSED, FAILED) clear once an operator acts on them. A read
// error is retried on the next poll, as AwaitMirrors does, so that one failed REST call does not leave the route
// fenced mid-reversal; unlike AwaitMirrors there is no deadline to bound the retries, so maxReadFailures reads in
// a row failing ends the step. A refusal from before the per-topic check (a link copy gone) fails it at once:
// waiting cannot clear that. A topic the link is not moving is named, with why, once two polls agree on it.
func (a *RSActions) awaitSettled(ctx context.Context, topics []string, p Policy) error {
	writable := a.reversal.Sides.Writable
	label := a.deps.Input.ClusterLabel(writable)
	var stuck stuckTopics
	failures := 0
	for {
		report, unsettled, err := a.deps.Settled(ctx, writable, topics)
		switch {
		case err != nil:
			failures++
			if failures >= maxReadFailures {
				return fmt.Errorf("checking that the reversal settled on %s failed %d times in a row: %w", label, failures, err)
			}
			slog.Warn("checking that the reversal settled failed, retrying on the next poll",
				"attempt", failures, "maxAttempts", maxReadFailures, "error", err)
		case !report.Refused():
			a.reporter.Detail("%d topic(s) settled writable on %s", len(topics), label)
			return nil
		case len(unsettled) == 0:
			return fmt.Errorf("checking that the reversal settled on %s:\n%s", label, strings.Join(failedChecks(report), "\n"))
		default:
			failures = 0
			a.reporter.Detail("%d of %d topics settled writable on %s", len(topics)-len(unsettled), len(topics), label)
			for _, s := range stuck.confirm(report.Stuck) {
				a.reporter.warn("%s. The link is not moving it onto %s; kcp keeps waiting, with the route fenced", s.Problem, label)
			}
		}
		if err := tracing.Wait(ctx, "settle_poll", p.interval()); err != nil {
			return err
		}
	}
}
