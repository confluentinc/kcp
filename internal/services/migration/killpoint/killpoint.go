// Package killpoint holds the migration FSMs' test-only seams.
//
// The kill point lets a live resume test deterministically simulate an abrupt
// kcp exit (a Ctrl-C, lost network, power loss) at a chosen point: it cancels
// the run context right after a named checkpoint and the run returns, leaving
// the world an exit at that point would leave. A real Ctrl-C ends the process
// wherever it is (kcp installs no signal handler); the kill point makes the
// stopping point exact.
//
// The failure hook makes a named workflow step fail instead of running, so a
// live test can drive a step failure (and the rollback it triggers)
// deterministically. The step fails through the same handling a real failure of
// that step takes.
//
// The hold point pauses the run right after a named checkpoint until a release
// file appears, so a live test can change the world mid-run (edit the Gateway CR,
// say) and then let the run carry on. The run signals it is holding by creating
// "<file>.held"; the test creates "<file>" to release it.
//
// The gateway-step delay holds a gateway patch back for a set time, so a live
// test can vary the gap between two gateway changes.
//
// All are inert unless their environment variable is set, so they never
// fire in production. Each env var is a per-invocation switch the e2e harness
// sets on the kcp process under test; a normal run never sets them.
package killpoint

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/confluentinc/kcp/internal/tracing"
)

// EnvVar names the checkpoint after which the run should cancel itself. When
// unset (the production default) the seam is inert. The value is a checkpoint
// token — for the FSM-boundary checkpoints, an FSM state name such as "fenced"
// or "promoted".
const EnvVar = "KCP_TEST_CANCEL_AFTER"

// AfterPromoteAccepted is an intra-step checkpoint (not an FSM state name): it
// fires inside the promote loop right after a promote request is accepted
// (error_code 0) but before the mirror is confirmed STOPPED, leaving mirrors in
// PENDING_STOPPED — the state a resume must handle without re-promoting.
const AfterPromoteAccepted = "promote_accepted"

// AfterReverseAccepted is an intra-step checkpoint (not an FSM state name): it
// fires inside the reverse loop right after the first reverse-and-start request
// that accepted any topic, before the reversal is confirmed settled, leaving
// mirrors mid-reversal on both copies of the link.
const AfterReverseAccepted = "reverse_accepted"

// ShouldCancelAfter reports whether the run should cancel itself now that the
// given checkpoint has been reached. It is true only when EnvVar is set to
// exactly this checkpoint; unset or any other value is false.
func ShouldCancelAfter(checkpoint string) bool {
	want := os.Getenv(EnvVar)
	return want != "" && want == checkpoint
}

// FailEnvVar names the workflow step (an FSM event such as "verify_fence") the
// failure hook fails. When unset (the production default) the hook is inert.
const FailEnvVar = "KCP_TEST_FAIL_AT"

// FailAt returns an error when FailEnvVar names step, and nil otherwise. The
// FSMs call it as each step starts; a non-nil error fails the step in place of
// its action.
func FailAt(step string) error {
	if want := os.Getenv(FailEnvVar); want != "" && want == step {
		return fmt.Errorf("test failure hook: %s failed (%s=%s)", step, FailEnvVar, want)
	}
	return nil
}

// DelayEnvVar delays the gateway patch of named transitions, as a comma-separated
// list of step=duration pairs such as "switchover=20s,fence=5s". The steps are
// the gateway transition steps (fence, switchover, unfence, convert, restore).
// It lets a live test vary the gap between two gateway changes without changing
// what kcp does in between. When unset (the production default) it is inert.
const DelayEnvVar = "KCP_TEST_DELAY_BEFORE_GATEWAY_STEP"

// DelayBeforeGatewayStep sleeps, inside a wait.test_delay_before_gateway_step
// span, for the duration DelayEnvVar gives step, and returns at once when it
// gives none. An unparseable value is an error, so a mistyped test fails rather
// than silently running undelayed.
func DelayBeforeGatewayStep(ctx context.Context, step string) error {
	raw := os.Getenv(DelayEnvVar)
	if raw == "" {
		return nil
	}
	for _, pair := range strings.Split(raw, ",") {
		name, value, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok {
			return fmt.Errorf("test delay %s=%q: %q is not step=duration", DelayEnvVar, raw, pair)
		}
		if name != step {
			continue
		}
		d, err := time.ParseDuration(value)
		if err != nil {
			return fmt.Errorf("test delay %s=%q: %w", DelayEnvVar, raw, err)
		}
		slog.Warn("test delay before gateway step", "step", step, "delay", d)
		return tracing.Wait(ctx, "test_delay_before_gateway_step", d)
	}
	return nil
}

// HoldEnvVar names the checkpoint (an FSM state name) after which the run holds.
// When unset (the production default) the hold point is inert.
const HoldEnvVar = "KCP_TEST_HOLD_AFTER"

// HoldFileEnvVar names the release file the hold waits for. The run creates
// "<file>.held" on reaching the hold; the test creates "<file>" to release it.
const HoldFileEnvVar = "KCP_TEST_HOLD_FILE"

const holdPollInterval = 200 * time.Millisecond

// HoldAfter holds the run at checkpoint when HoldEnvVar names it: it creates
// "<file>.held", then polls until "<file>" exists (nil) or ctx ends (ctx.Err()).
// It errors when HoldFileEnvVar is unset or "<file>.held" cannot be created, and
// is a no-op (nil, no I/O) when HoldEnvVar is unset or names another checkpoint.
func HoldAfter(ctx context.Context, checkpoint string) error {
	if want := os.Getenv(HoldEnvVar); want == "" || want != checkpoint {
		return nil
	}
	file := os.Getenv(HoldFileEnvVar)
	if file == "" {
		return fmt.Errorf("test hold point %s=%s requires %s to be set", HoldEnvVar, checkpoint, HoldFileEnvVar)
	}
	if err := os.WriteFile(file+".held", nil, 0o600); err != nil {
		return fmt.Errorf("test hold point: creating %s.held: %w", file, err)
	}
	slog.Warn("test hold point reached — waiting for release", "afterState", checkpoint, "file", file)

	ticker := time.NewTicker(holdPollInterval)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(file); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
