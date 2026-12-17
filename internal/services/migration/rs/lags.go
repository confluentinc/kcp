package rs

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/tracing"
	"go.opentelemetry.io/otel/attribute"
)

// maxReadFailures is how many reads of the same kind may fail in a row before a fenced wait gives up. Any success
// resets the count, and the poll interval is the backoff.
const maxReadFailures = 3

// WaitForLags polls the mirror lag of the topics to reverse on the copy they are reversed on until every topic's
// lag, summed over its partitions, is at or below p.LagThreshold. A topic with no mirror row there is an error:
// the world changed since the plan, and no row is not zero lag. A row whose lag is not known yet (see
// lagAtOrBelow) is not caught up, and the wait keeps polling.
func (a *RSActions) WaitForLags(ctx context.Context, p Policy) error {
	topics := a.reversal.Reverse
	if len(topics) == 0 {
		tracing.MarkSkipped(ctx, "nothing_to_reverse")
		a.reporter.Detail("No topics to reverse; skipping the lag wait")
		return nil
	}

	side := a.reversal.ReverseOn
	link := a.deps.link(side)
	cfg := link.Config
	cfg.Topics = topics

	polls, failures := 0, 0
	defer func() { tracing.SetAttributes(ctx, attribute.Int("kcp.polls", polls)) }()
	for {
		polls++
		mirrors, err := link.Client.ListMirrorTopics(ctx, cfg)
		if err != nil {
			failures++
			if failures >= maxReadFailures {
				return fmt.Errorf("reading mirror lag failed %d times in a row: %w", failures, err)
			}
			slog.Warn("reading mirror lag failed, retrying on the next poll",
				"attempt", failures, "maxAttempts", maxReadFailures, "error", err)
		} else {
			failures = 0
			rows := make(map[string]bool, len(mirrors))
			for _, m := range mirrors {
				rows[m.MirrorTopicName] = lagAtOrBelow(m.MirrorLags, p.LagThreshold)
			}
			caughtUp := 0
			for _, t := range topics {
				ok, found := rows[t]
				if !found {
					return fmt.Errorf("%s has no mirror row on %s", t, a.deps.Input.ClusterLabel(side))
				}
				if ok {
					caughtUp++
				}
			}
			a.reporter.Detail("%d of %d topics at or below lag %d", caughtUp, len(topics), p.LagThreshold)
			if caughtUp == len(topics) {
				return nil
			}
		}
		if err := tracing.Wait(ctx, "lag_poll", p.interval()); err != nil {
			return err
		}
	}
}

// lagAtOrBelow is true only for a row that reports at least one partition's lag, none negative, summing to at
// most threshold. An empty or negative lag is one the link has not measured, not zero lag.
func lagAtOrBelow(lags []clusterlink.MirrorLag, threshold int) bool {
	if len(lags) == 0 {
		return false
	}
	sum := 0
	for _, l := range lags {
		if l.Lag < 0 {
			return false
		}
		sum += l.Lag
	}
	return sum <= threshold
}
