package gateway

import (
	"errors"
	"fmt"
)

// The texts below describe a fence or switch failure in terms of the gateway's
// pods and the Confluent operator. They live here so the migration FSMs, which
// own only intent, never spell out how the gateway applies a change.

// FenceUnconfirmedMessage is the text of a fence whose CR reached the cluster
// but whose effect on the serving pods was never confirmed.
const FenceUnconfirmedMessage = "fence could not be confirmed on every gateway pod"

// UnconfirmedFenceStopped says where a run stopped when the CR moved before the
// compensation for an unconfirmed fence could put it right.
const UnconfirmedFenceStopped = "fence applied but not confirmed on every gateway pod"

// FenceKeptWarning is the warning for an unconfirmed fence that is kept
// because a rollback is forbidden; reason says why.
func FenceKeptWarning(reason string) string {
	return "Fence could not be confirmed on every gateway pod — keeping the fence: " + reason
}

// WasRejected reports whether err is, or wraps, a *GatewayRejectedError: the
// operator explicitly refused the applied spec.
func WasRejected(err error) bool {
	var rejected *GatewayRejectedError
	return errors.As(err, &rejected)
}

// UnconfirmedFenceWarning is the warning announcing the compensation for an
// unconfirmed fence. A definite rejection is told as such, with the operator's
// own reason; anything else is the ambiguous unconfirmed case. attempt names
// the compensation ("remove it").
func UnconfirmedFenceWarning(stepFailure error, attempt string) string {
	var rejected *GatewayRejectedError
	if errors.As(stepFailure, &rejected) {
		return "Confluent operator rejected the fenced gateway spec (reason: " + rejected.Reason + ") — it never took effect; attempting to " + attempt
	}
	return "Fence could not be confirmed on every gateway pod — attempting to " + attempt
}

// UnconfirmedFenceNotRestored joins a failed compensation for an unconfirmed
// fence onto the fence's own failure. did names the compensation ("removing
// the fence") and held what the pods may still hold ("the fenced rules").
func UnconfirmedFenceNotRestored(stepFailure, err error, did, held string) error {
	return fmt.Errorf("%w; additionally, %s failed: %w; the gateway may still hold %s on some pods, so inspect it before re-running", stepFailure, did, err, held)
}

// SwitchUnconfirmedWarning is the warning for a switch whose patch reached the
// CR but could not be confirmed: held is what the CR now holds, serving what
// the pods may still serve.
func SwitchUnconfirmedWarning(held, serving string) string {
	return "Switch could not be confirmed — the Gateway CR already holds " + held + ", and the gateway pods may still serve " + serving + ". A re-run checks the gateway pods before doing anything"
}

// UnconfirmedConvertStopped says where a run stopped when the dynamic route
// reached the CR but the static route could not be put back.
const UnconfirmedConvertStopped = "dynamic route applied but unconfirmed; static route not restored"

// ConvertUnconfirmedWarning is the warning announcing the restore for a
// static-to-dynamic conversion whose route reached the CR but was never
// confirmed. A definite rejection is told as such, with the operator's own
// reason. The restore is safe because both routes send every topic to the
// source.
func ConvertUnconfirmedWarning(stepFailure error) string {
	const restoring = "restoring the static route (both routes send every topic to the source, so restoring is safe)"
	var rejected *GatewayRejectedError
	if errors.As(stepFailure, &rejected) {
		return stepFailure.Error() + "; Confluent operator rejected the dynamic route (reason: " + rejected.Reason + ") — it never took effect — " + restoring
	}
	return stepFailure.Error() + "; the dynamic route reached the Gateway CR but was not confirmed on every Gateway pod — " + restoring
}

// ConvertRestoreFailed joins a failed restore of the static route onto the
// conversion's own failure. UnconfirmedFenceNotRestored cannot serve here: it
// tells the user to inspect the gateway before re-running, while after a
// conversion the CR may hold either route and a re-run reconciles from either.
func ConvertRestoreFailed(stepFailure, err error) error {
	return fmt.Errorf("%w; additionally, restoring the static route failed: %w; the Gateway CR may hold the static or the dynamic route. Re-run kcp: it finishes the conversion from either shape", stepFailure, err)
}

// UnconfirmedDirectSwitchStopped says where a run stopped when a dynamic-to-static
// switch that moved no group reached the CR but the dynamic route could not be
// put back.
const UnconfirmedDirectSwitchStopped = "static route applied but unconfirmed; dynamic route not restored"

// DirectSwitchUnconfirmedWarning is the warning announcing the restore for a
// dynamic-to-static switch that moved no group and whose static route reached
// the CR but was never confirmed. A definite rejection is told as such, with
// the operator's own reason. The restore is safe because consumer groups
// already coordinate on the destination and no offsets moved.
func DirectSwitchUnconfirmedWarning(stepFailure error) string {
	const restoring = "restoring the dynamic route (consumer groups already coordinate on the destination and no offsets moved, so restoring is safe)"
	var rejected *GatewayRejectedError
	if errors.As(stepFailure, &rejected) {
		return stepFailure.Error() + "; Confluent operator rejected the static route (reason: " + rejected.Reason + ") — it never took effect — " + restoring
	}
	return stepFailure.Error() + "; the static route reached the Gateway CR but was not confirmed on every Gateway pod — " + restoring
}

// DirectSwitchRestoreFailed joins a failed restore of the dynamic route onto
// the direct switch's own failure.
func DirectSwitchRestoreFailed(stepFailure, err error) error {
	return fmt.Errorf("%w; additionally, restoring the dynamic route failed: %w; the Gateway CR may hold the static or the dynamic route, so inspect the gateway before re-running", stepFailure, err)
}

// DirectSwitchCancelledWarning is the warning for a dynamic-to-static switch
// that moved no group, whose static route reached the CR unconfirmed, on a run
// cancelled before the dynamic route could be restored.
func DirectSwitchCancelledWarning(stepFailure error) string {
	return stepFailure.Error() + "; the static route reached the Gateway CR but was not confirmed, and the run was cancelled before the dynamic route could be restored — the static route may be live, so inspect the gateway before re-running"
}
