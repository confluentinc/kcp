package rs

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/confluentinc/kcp/internal/services/clusterlink"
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

// Reverse sends reverse-and-start for every topic left to reverse, on the copy that becomes writable. A topic the
// cluster refuses is sent again, up to maxReverseAttempts in all. With p.ReverseBatchSize set, each batch must
// settle before the next is sent, and topics an earlier run left reversing count as the first batch.
func (a *RSActions) Reverse(ctx context.Context, config *migrun.MigrationConfig, p Policy) error {
	if len(a.reversal.Reverse) == 0 {
		tracing.MarkSkipped(ctx, "nothing_to_reverse")
		a.reporter.Detail("Nothing left to reverse")
		return nil
	}
	link := a.deps.Link(a.reversal.ReverseOn)
	label := a.deps.Input.ClusterLabel(a.reversal.ReverseOn)
	batched := p.ReverseBatchSize > 0

	// Every request is past the point of no return, so the CR must still be the one kcp's fence left immediately
	// before it: every batch, every retry, and every request the client sends again after a lost answer.
	checkUnchanged := func(ctx context.Context) error {
		return a.gw.VerifyUnchangedSincePlan(ctx, a.target(config), "reverse")
	}

	if batched && len(a.reversal.AwaitStopped) > 0 {
		if err := a.awaitSettled(ctx, a.reversal.AwaitStopped, p); err != nil {
			return err
		}
	}

	remaining := slices.Sorted(slices.Values(a.reversal.Reverse))
	attempts := map[string]int{}
	for len(remaining) > 0 {
		batch := remaining
		if batched && len(batch) > p.ReverseBatchSize {
			batch = batch[:p.ReverseBatchSize]
		}
		if err := checkUnchanged(ctx); err != nil {
			return err
		}
		a.reverseSubmitted = true
		resp, err := link.Client.ReverseAndStartMirrorTopics(ctx, link.Config, batch, clusterlink.ReverseCheckBeforeResend(checkUnchanged))
		if err != nil {
			return fmt.Errorf("reverse-and-start on %s: %w", label, err)
		}
		accepted, refused, err := a.readAnswer(ctx, link, batch, resp)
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
			remaining = slices.DeleteFunc(slices.Clone(remaining), func(t string) bool { return slices.Contains(accepted, t) })
		}
		if exhausted != "" {
			return fmt.Errorf("topic %s failed reverse-and-start after %d attempts: %s", exhausted, maxReverseAttempts, refused[exhausted])
		}
		if len(accepted) > 0 && killpoint.ShouldCancelAfter(killpoint.AfterReverseAccepted) {
			slog.Warn("test kill-point reached — cancelling run to simulate an abrupt exit", "afterCheckpoint", killpoint.AfterReverseAccepted)
			return fmt.Errorf("test kill-point %q reached (reverse-and-start accepted, reversal not yet confirmed settled)", killpoint.AfterReverseAccepted)
		}

		switch {
		case batched && len(accepted) > 0:
			err = a.awaitSettled(ctx, accepted, p)
		case len(refused) > 0:
			err = tracing.Wait(ctx, "reverse_poll", p.interval())
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// readAnswer splits batch into the topics resp accepts and those it refuses, with why. A refused topic that
// link's copy already shows reversing was reversed by an earlier request whose answer was lost, so it counts as
// accepted.
func (a *RSActions) readAnswer(ctx context.Context, link LinkCopy, batch []string, resp *clusterlink.ReverseMirrorTopicsResponse) ([]string, map[string]string, error) {
	accepted, refused := splitAnswer(batch, resp)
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
	slices.Sort(accepted)
	return accepted, refused, nil
}

// splitAnswer sorts batch into the topics resp accepts and those it refuses. A topic with no entry in the answer
// is refused: silence is not acceptance.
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

// AwaitSettled waits until every topic the run moves is settled writable on the writable side.
func (a *RSActions) AwaitSettled(ctx context.Context, config *migrun.MigrationConfig, p Policy) error {
	if len(a.reversal.Reverse) == 0 && len(a.reversal.AwaitStopped) == 0 {
		tracing.MarkSkipped(ctx, "nothing_reversing")
		a.reporter.Detail("Nothing reversing; skipping the settle wait")
		return nil
	}
	return a.awaitSettled(ctx, config.MigrateTopics, p)
}

// awaitSettled polls until topics are settled writable on the writable side, with no deadline: kcp cannot predict
// how long a reversal takes. The first read error fails the step, and so does a refusal from before the per-topic
// check (a link copy gone), which waiting cannot clear.
func (a *RSActions) awaitSettled(ctx context.Context, topics []string, p Policy) error {
	writable := a.reversal.Sides.Writable
	label := a.deps.Input.ClusterLabel(writable)
	for {
		report, unsettled, err := a.deps.Settled(ctx, writable, topics)
		if err != nil {
			return fmt.Errorf("checking that the reversal settled on %s: %w", label, err)
		}
		if !report.Refused() {
			a.reporter.Detail("%d topic(s) settled writable on %s", len(topics), label)
			return nil
		}
		if len(unsettled) == 0 {
			return fmt.Errorf("checking that the reversal settled on %s:\n%s", label, strings.Join(failedChecks(report), "\n"))
		}
		a.reporter.Detail("%d of %d topics settled writable on %s", len(topics)-len(unsettled), len(topics), label)
		if err := tracing.Wait(ctx, "settle_poll", p.interval()); err != nil {
			return err
		}
	}
}
