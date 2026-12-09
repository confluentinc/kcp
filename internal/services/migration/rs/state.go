// Package rs implements the FSM-driven orchestrator for a reversible static migration
// (spec.reversibleStaticMigration): wait for the mirrors being reversed to catch up, fence the static route,
// re-check the whole plan behind the fence, reverse the bidirectional link's mirrors so the writable side's
// copies become writable, wait until every topic is writable there, switch the route to the writable side, and
// then, unfenced, confirm the other side became an ACTIVE mirror of every topic so the link can reverse them back.
// A run that finds the route already switched and only mirrors back still settling runs only that last step.
//
// The state machine is its own, in d2s's shape. Gateway changes go through gateway.Transitioner. Nothing is
// persisted: every run starts at uninitialized and re-derives everything from the live world.
package rs

const (
	StateUninitialized      = "uninitialized"
	StateInitialized        = "initialized"
	StateLagsOK             = "lags_ok"
	StateFenced             = "fenced"
	StateOffsetSyncPaused   = "offset_sync_paused"
	StateFenceVerified      = "fence_verified"
	StateOffsetsCopied      = "offsets_copied"
	StateReversed           = "reversed"
	StateSettled            = "settled"
	StateSwitched           = "switched"
	StateOffsetSyncRestored = "offset_sync_restored"
	StateMirrored           = "mirrored"
)

const (
	EventInitialize   = "initialize"
	EventWaitForLags  = "wait_for_lags"
	EventFence        = "fence"
	EventVerifyFence  = "verify_fence"
	EventReverse      = "reverse"
	EventAwaitSettled = "await_settled"
	EventSwitch       = "switch"
	// EventPauseOffsetSync and EventRestoreOffsetSync pass through unless the manifest declares the link copies'
	// offset-sync baseline (spec.reversibleStaticMigration.consumerOffsetSync). EventRestoreOffsetSync runs unfenced,
	// after the switch or straight after initialize on a rerun with only the restore or the mirrors back left.
	EventPauseOffsetSync   = "pause_offset_sync"
	EventCopyOffsets       = "copy_offsets"
	EventRestoreOffsetSync = "restore_offset_sync"
	// EventAwaitMirrors runs unfenced, after the switch or, when the route is already switched, straight after
	// initialize: it waits, bounded, for the mirrors back to become ACTIVE. Clients are not affected by it.
	EventAwaitMirrors = "await_mirrors"

	// EventAbortFence rolls back to initialized from any fenced state before reverse, and only while no
	// reverse-and-start has been submitted: once one has, unfencing onto the bound side could send clients
	// to topics that are no longer writable there.
	EventAbortFence = "abort_fence"
)
