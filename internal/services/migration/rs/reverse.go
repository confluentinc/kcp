package rs

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/killpoint"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/confluentinc/kcp/internal/tracing"
	"github.com/fatih/color"
	"go.opentelemetry.io/otel/attribute"
)

// maxReverseAttempts is how many reverse-and-start requests a topic the cluster refuses is sent in, in all.
const maxReverseAttempts = 3

const noAnswer = "no answer from the cluster"

// ReverseSubmitted reports whether the run has sent a reverse-and-start request, answered or not. From then on it
// never unfences onto the side the route is bound to.
func (a *RSActions) ReverseSubmitted() bool { return a.reverseSubmitted }

// Reverse sends reverse-and-start for every topic left to reverse on the copy that becomes writable, after
// confirming before each request that the gateway is unchanged since the plan. A topic the cluster refuses, or
// leaves out of its answer, is sent again up to maxReverseAttempts in all, unless the copy shows it already
// reversing. With p.ReverseBatchSize set, each batch must be settled writable before the next is sent, and topics
// an earlier run left reversing count as the first batch and are never sent.
func (a *RSActions) Reverse(ctx context.Context, config *migrun.MigrationConfig, p Policy) error {
	if len(a.reversal.Reverse) == 0 {
		tracing.MarkSkipped(ctx, "nothing_to_reverse")
		a.reporter.Detail("Nothing left to reverse")
		return nil
	}

	side, writable := a.reversal.ReverseOn, a.reversal.Sides.Writable
	link := a.deps.Link(side)
	label := a.deps.Input.ClusterLabel(side)
	batched := p.ReverseBatchSize > 0

	remaining := make(map[string]bool, len(a.reversal.Reverse))
	for _, t := range a.reversal.Reverse {
		remaining[t] = true
	}
	var inFlight []string
	if batched {
		inFlight = append(inFlight, a.reversal.AwaitStopped...)
		sort.Strings(inFlight)
	}
	attempts := make(map[string]int)

	polls, batches, reverseErrors := 0, 0, 0
	defer func() {
		tracing.SetAttributes(ctx,
			attribute.Int("kcp.batches", batches),
			attribute.Int("kcp.reverse_errors", reverseErrors),
			attribute.Int("kcp.polls", polls))
	}()

	// Each request is past the point of no return, so the CR must still be the one kcp's fence left immediately
	// before it: every batch, every retry, and every request the client sends again after a lost answer.
	checkUnchanged := func(ctx context.Context) error {
		return a.gw.VerifyUnchangedSincePlan(ctx, a.target(config), "reverse")
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		polls++

		if len(inFlight) > 0 {
			report, err := a.deps.BatchSettled(ctx, writable, inFlight)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				return fmt.Errorf("checking the reversed batch: %w", err)
			}
			if report.Refused() {
				a.reporter.Detail("Waiting for the current batch of %d topic(s) to settle...", len(inFlight))
				a.notReady(report, unsettledOf(report, inFlight))
				if err := tracing.Wait(ctx, "reverse_poll", p.interval()); err != nil {
					return err
				}
				continue
			}
			a.reporter.Detail("%d topic(s) settled writable on %s", len(inFlight), a.deps.Input.ClusterLabel(writable))
			inFlight = nil
		}

		if len(remaining) == 0 {
			return nil
		}

		batch := make([]string, 0, len(remaining))
		for t := range remaining {
			batch = append(batch, t)
		}
		sort.Strings(batch)
		if batched && len(batch) > p.ReverseBatchSize {
			batch = batch[:p.ReverseBatchSize]
		}

		if err := checkUnchanged(ctx); err != nil {
			return err
		}
		a.reverseSubmitted = true
		batches++
		slog.Debug("sending reverse-and-start", "cluster", label, "topics", batch)
		resp, err := link.Client.ReverseAndStartMirrorTopics(ctx, link.Config, batch, clusterlink.ReverseCheckBeforeResend(checkUnchanged))
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return fmt.Errorf("reverse-and-start on %s: %w", label, err)
		}

		accepted, refused := splitAnswer(batch, resp)
		if len(refused) > 0 {
			reversing, err := a.alreadyReversing(ctx, link, refused)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				return fmt.Errorf("reading the mirror status on %s after reverse-and-start refused %s: %w",
					label, strings.Join(sortedKeys(refused), ", "), err)
			}
			for t := range reversing {
				slog.Debug("reverse-and-start refused a topic already reversing; counting it as accepted",
					"topic", t, "error", refused[t])
				delete(refused, t)
				accepted = append(accepted, t)
			}
			sort.Strings(accepted)
		}

		var exhausted string
		for _, t := range sortedKeys(refused) {
			msg := refused[t]
			reverseErrors++
			attempts[t]++
			a.reporter.printf("   %s Topic %s reverse-and-start error (attempt %d/%d): %s\n",
				color.RedString("[FAIL]"), t, attempts[t], maxReverseAttempts, msg)
			slog.Warn("reverse-and-start refused a topic",
				"topic", t, "error", msg, "attempt", attempts[t], "maxAttempts", maxReverseAttempts)
			if attempts[t] >= maxReverseAttempts && exhausted == "" {
				exhausted = t
			}
		}

		for _, t := range accepted {
			delete(remaining, t)
		}
		if batched {
			inFlight = append(inFlight, accepted...)
		}
		if len(accepted) > 0 {
			a.reporter.Success("Reverse-and-start accepted for %d topics on %s", len(accepted), label)
		}

		if exhausted != "" {
			return fmt.Errorf("topic %s failed reverse-and-start after %d attempts: %s",
				exhausted, maxReverseAttempts, refused[exhausted])
		}

		if len(accepted) > 0 && killpoint.ShouldCancelAfter(killpoint.AfterReverseAccepted) {
			slog.Warn("test kill-point reached — cancelling run to simulate an abrupt exit", "afterCheckpoint", killpoint.AfterReverseAccepted)
			return fmt.Errorf("test kill-point %q reached (reverse-and-start accepted, reversal not yet confirmed settled)", killpoint.AfterReverseAccepted)
		}

		if len(remaining) == 0 && len(inFlight) == 0 {
			return nil
		}
		if err := tracing.Wait(ctx, "reverse_poll", p.interval()); err != nil {
			return err
		}
	}
}

// splitAnswer sorts batch into the topics resp accepts and those it refuses, with why. A topic with no entry in
// the answer is refused: silence is not acceptance, and the mirror status decides.
func splitAnswer(batch []string, resp *clusterlink.ReverseMirrorTopicsResponse) (accepted []string, refused map[string]string) {
	refused = map[string]string{}
	answered := map[string]bool{}
	failed := map[string]string{}
	if resp != nil {
		for _, d := range resp.Data {
			answered[d.MirrorTopicName] = true
		}
		failed = resp.Failed()
	}
	for _, t := range batch {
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

// alreadyReversing is the topics in refused that link's copy shows PENDING_SYNCHRONIZE, PENDING_STOPPED or
// STOPPED: an earlier request, whose answer was lost, reversed them, so the cluster refuses to reverse them again.
func (a *RSActions) alreadyReversing(ctx context.Context, link LinkCopy, refused map[string]string) (map[string]bool, error) {
	cfg := link.Config
	cfg.Topics = nil
	mirrors, err := link.Client.ListMirrorTopics(ctx, cfg)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, m := range mirrors {
		if _, ok := refused[m.MirrorTopicName]; !ok {
			continue
		}
		switch m.MirrorStatus {
		case clusterlink.MirrorStatusPendingSynchronize, clusterlink.MirrorStatusPendingStopped, clusterlink.MirrorStatusStopped:
			out[m.MirrorTopicName] = true
		}
	}
	return out, nil
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// AwaitSettled polls until every topic the run moves is settled writable on the writable side, with no deadline:
// kcp cannot predict how long a reversal takes. The first read error fails the step.
func (a *RSActions) AwaitSettled(ctx context.Context, config *migrun.MigrationConfig, p Policy) error {
	if len(a.reversal.Reverse) == 0 && len(a.reversal.AwaitStopped) == 0 {
		tracing.MarkSkipped(ctx, "nothing_reversing")
		a.reporter.Detail("Nothing reversing; skipping the settle wait")
		return nil
	}

	writable := a.reversal.Sides.Writable
	label := a.deps.Input.ClusterLabel(writable)
	topics := config.MigrateTopics

	polls := 0
	defer func() { tracing.SetAttributes(ctx, attribute.Int("kcp.polls", polls)) }()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		polls++
		report, err := a.deps.ReadyToUnfence(ctx, writable, topics)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return fmt.Errorf("checking that the reversal settled: %w", err)
		}
		notYet := unsettledOf(report, topics)
		if !report.Refused() || checkedPerTopic(report) {
			a.reporter.Detail("%d of %d topics settled writable on %s", len(topics)-len(notYet), len(topics), label)
		} else {
			a.reporter.Detail("Topics on %s not checked yet", label)
		}
		if !report.Refused() {
			return nil
		}
		a.notReady(report, notYet)
		if err := tracing.Wait(ctx, "settle_poll", p.interval()); err != nil {
			return err
		}
	}
}

// unsettledOf is the topics, of the ones checked, that the report names as not yet settled.
func unsettledOf(report reconcile.Report, topics []string) []string {
	checked := make(map[string]bool, len(topics))
	for _, t := range topics {
		checked[t] = true
	}
	var out []string
	for _, t := range reconcile.UnsettledTopics(report) {
		if checked[t] {
			out = append(out, t)
		}
	}
	return out
}

// notReady names every failed check other than the per-topic one, whose topics the caller counts; that one
// is named too when no topic could be read from it.
func (a *RSActions) notReady(report reconcile.Report, notYet []string) {
	for _, pc := range report.Preconditions {
		if !pc.OK && (pc.Name != reconcile.RsUnfenceCheckName || len(notYet) == 0) {
			a.reporter.Detail("Not ready yet: %s: %s", pc.Name, pc.Detail)
		}
	}
}

// checkedPerTopic reports whether the per-topic settled check ran; it is skipped when the copies can't be read.
func checkedPerTopic(report reconcile.Report) bool {
	for _, pc := range report.Preconditions {
		if pc.Name == reconcile.RsUnfenceCheckName {
			return true
		}
	}
	return false
}
