package rs

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/confluentinc/kcp/internal/tracing"
	"go.opentelemetry.io/otel/attribute"
)

const maxLagReadFailures = 3

// WaitForLags polls the mirror lag of the topics to reverse on the copy they are reversed on until every topic's
// lag, summed over its partitions, is at or below p.LagThreshold. A topic with no mirror row there is an error:
// the world changed since the plan, and no row is not zero lag.
func (a *RSActions) WaitForLags(ctx context.Context, p Policy) error {
	topics := a.reversal.Reverse
	if len(topics) == 0 {
		tracing.MarkSkipped(ctx, "nothing_to_reverse")
		a.reporter.Detail("No topics to reverse; skipping the lag wait")
		return nil
	}

	side := a.reversal.ReverseOn
	link := a.deps.Link(side)
	cfg := link.Config
	cfg.Topics = topics

	polls, failures := 0, 0
	defer func() { tracing.SetAttributes(ctx, attribute.Int("kcp.polls", polls)) }()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		polls++
		mirrors, err := link.Client.ListMirrorTopics(ctx, cfg)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			failures++
			if failures >= maxLagReadFailures {
				return fmt.Errorf("reading mirror lag failed %d times in a row: %w", failures, err)
			}
			slog.Warn("reading mirror lag failed, retrying on the next poll",
				"attempt", failures, "maxAttempts", maxLagReadFailures, "error", err)
		} else {
			failures = 0
			lags := make(map[string]int, len(mirrors))
			for _, m := range mirrors {
				sum := 0
				for _, l := range m.MirrorLags {
					sum += l.Lag
				}
				lags[m.MirrorTopicName] = sum
			}
			caughtUp := 0
			for _, t := range topics {
				lag, ok := lags[t]
				if !ok {
					return fmt.Errorf("%s has no mirror row on %s", t, a.deps.Input.ClusterLabel(side))
				}
				if lag <= p.LagThreshold {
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
