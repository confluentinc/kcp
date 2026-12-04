// Package rs implements the FSM-driven orchestrator for a reversible static migration
// (spec.reversibleStaticMigration): wait for the mirrors being reversed to catch up, fence the static route,
// re-check the whole plan behind the fence, reverse the bidirectional link's mirrors so the writable side's
// copies become writable, wait for the reversal to settle on both clusters, and switch the route to the
// writable side.
//
// The state machine is its own, in d2s's shape. Gateway changes go through gateway.Transitioner. Nothing is
// persisted: every run starts at uninitialized and re-derives everything from the live world.
package rs

const (
	StateUninitialized = "uninitialized"
	StateInitialized   = "initialized"
	StateLagsOK        = "lags_ok"
	StateFenced        = "fenced"
	StateFenceVerified = "fence_verified"
	StateReversed      = "reversed"
	StateSettled       = "settled"
	StateSwitched      = "switched"
)

const (
	EventInitialize   = "initialize"
	EventWaitForLags  = "wait_for_lags"
	EventFence        = "fence"
	EventVerifyFence  = "verify_fence"
	EventReverse      = "reverse"
	EventAwaitSettled = "await_settled"
	EventSwitch       = "switch"

	// EventAbortFence rolls back to initialized from fenced or fence_verified, and only while no
	// reverse-and-start has been submitted: once one has, unfencing onto the bound side could send clients
	// to topics that are no longer writable there.
	EventAbortFence = "abort_fence"
)
