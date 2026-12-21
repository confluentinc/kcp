// Package s2d implements the FSM-driven orchestrator for a static-to-dynamic route conversion
// (spec.staticToDynamicConversion): one whole-route replace turning a static route on the source into the
// canonical dynamic route that still sends every topic to the source. It reads and writes
// migrun.MigrationConfig, built from the manifest and the run's reconcile result on every run, like AAO, TBM
// and d2s.
//
// The state machine is its own, in d2s's shape: one transition table covering both of its workflows. With
// consumer-group coordination on the source (the default) groups do not move and the run is initialize then
// convert. With coordination on the destination reconcile's plan says groups move (migplan.Result.GroupsMove):
// the run fences the static route, verifies the fence, copies the groups' committed offsets to the destination,
// then converts. The gateway mechanics are shared (gateway.Transitioner). Nothing is persisted: every run starts
// at uninitialized and re-derives everything from the live world.
//
// abort_fence rolls a fenced run back to initialized before the convert. An unconfirmed convert cancels its
// transition, and the orchestrator puts the start-of-run static route back outside the FSM (see
// handleStepFailure).
package s2d

// ----- s2d FSM states and events -----

const (
	StateUninitialized = "uninitialized"
	StateInitialized   = "initialized"
	StateFenced        = "fenced"
	StateFenceVerified = "fence_verified"
	StateOffsetsSynced = "offsets_synced"
	StateConverted     = "converted"
)

const (
	EventInitialize  = "initialize"
	EventFence       = "fence"
	EventVerifyFence = "verify_fence"
	EventSyncOffsets = "sync_offsets"
	// EventConvert converts the route to dynamic: straight from initialized when groups do not move (coordination
	// on the source), or from offsets_synced when they do. onConvert guards which.
	EventConvert = "convert"

	// EventAbortFence rolls a fenced run back to initialized from any fenced state before the convert (fenced,
	// fence_verified, offsets_synced): offsets written to the destination before the convert are inert, because
	// group coordination stays on the source until the convert rewrites the route. The transition itself
	// unfences the gateway, restoring the start-of-run static route (see onAbortFence).
	EventAbortFence = "abort_fence"
)
