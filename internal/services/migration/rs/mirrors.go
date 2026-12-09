package rs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/confluentinc/kcp/internal/tracing"
)

// maxNamedTopics caps how many topic names a message lists.
const maxNamedTopics = 20

// ErrMirrorsNotConfirmed is returned when the unfenced watch ends with mirrors back it could not confirm ACTIVE.
// Clients are already switched when it is returned; only the way back is unconfirmed.
var ErrMirrorsNotConfirmed = errors.New("the mirrors back could not be confirmed ACTIVE")

// AwaitMirrors runs unfenced, once clients write on the writable side: it waits, for at most
// p.mirrorWatchTimeout(), until the other side is an ACTIVE mirror of every topic the run moved, so the link can
// reverse them back. It never touches the gateway or the link. A read error is retried until the deadline: the
// wait is past every client-facing step, and a transient REST failure must not fail a finished migration.
func (a *RSActions) AwaitMirrors(ctx context.Context, config *migrun.MigrationConfig, p Policy) error {
	writable, mirror := a.reversal.Sides.Writable, a.reversal.Sides.Mirror
	writableLabel, mirrorLabel := a.deps.Input.ClusterLabel(writable), a.deps.Input.ClusterLabel(mirror)
	topics := config.MigrateTopics
	a.reporter.Success("Clients are migrated: every topic is writable on %s, and the gateway routes clients to %s",
		writableLabel, a.reversal.Sides.WritableDomain)

	timeout := p.mirrorWatchTimeout()
	deadline := time.Now().Add(timeout)
	announced := false
	var lastErr error
	var unsettled []string
	for {
		report, pending, err := a.deps.MirrorsActive(ctx, writable, topics)
		switch {
		case err != nil:
			lastErr = err
			slog.Debug("reading the mirrors back failed; retrying until the deadline", "error", err)
		case !report.Refused():
			a.reporter.Success("All %d topic(s) are ACTIVE mirrors on %s: the link can reverse them back", len(topics), mirrorLabel)
			return nil
		case len(pending) == 0:
			// A refusal from before the per-topic check (a link copy gone): waiting cannot clear it.
			return fmt.Errorf("%w on %s:\n%s", ErrMirrorsNotConfirmed, mirrorLabel, strings.Join(failedChecks(report), "\n"))
		default:
			lastErr, unsettled = nil, pending
			if !announced {
				a.reporter.Detail("Waiting up to %s for the link to make every topic an ACTIVE mirror on %s. This only restores the way back; clients are not affected",
					timeout, mirrorLabel)
				announced = true
			}
			a.reporter.Detail("%d of %d topics are ACTIVE mirrors on %s", len(topics)-len(pending), len(topics), mirrorLabel)
		}
		if !time.Now().Before(deadline) {
			return a.mirrorsNotConfirmed(timeout, unsettled, lastErr)
		}
		if err := tracing.Wait(ctx, "mirror_poll", p.interval()); err != nil {
			return err
		}
	}
}

// mirrorsNotConfirmed is the error a watch that ran out of time ends with: the migration is done, the way back is
// not confirmed.
func (a *RSActions) mirrorsNotConfirmed(timeout time.Duration, unsettled []string, lastErr error) error {
	s := a.reversal.Sides
	mirrorLabel := a.deps.Input.ClusterLabel(s.Mirror)
	var what string
	switch {
	case len(unsettled) > 0:
		what = fmt.Sprintf("%d topic(s) are not ACTIVE mirrors on %s yet: %s", len(unsettled), mirrorLabel, cappedNames(unsettled))
	case lastErr != nil:
		what = fmt.Sprintf("kcp could not read the mirrors on %s: %v", mirrorLabel, lastErr)
	default:
		what = "kcp could not read the mirrors on " + mirrorLabel
	}
	return fmt.Errorf("%w within %s. The migration itself is complete: every topic is writable on %s and the gateway routes clients to %s. "+
		"But %s. Until they are, the link cannot reverse them back, so moving back (writableOn %q) would be refused. "+
		"Check the cluster link on %s (its link_error and these topics' mirror status), then re-run the same command to finish the check",
		ErrMirrorsNotConfirmed, timeout, a.deps.Input.ClusterLabel(s.Writable), s.WritableDomain, what, s.MirrorDomain, mirrorLabel)
}

// cappedNames lists topics, at most maxNamedTopics of them, and how many more there are.
func cappedNames(topics []string) string {
	if len(topics) <= maxNamedTopics {
		return strings.Join(topics, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(topics[:maxNamedTopics], ", "), len(topics)-maxNamedTopics)
}
