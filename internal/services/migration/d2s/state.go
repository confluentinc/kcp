// Package d2s implements the FSM-driven orchestrator for a dynamic-to-static route conversion
// (spec.dynamicToStaticConversion): fence the dynamic route, re-check the conversion on post-fence data, copy
// the in-scope consumer groups' committed offsets to the destination, and switch the route to static. It reads
// and writes migrun.MigrationConfig, built from the manifest and the run's reconcile result on every run,
// like AAO and TBM.
//
// The state machine is its own, in tbm's shape. The lower-level mechanics are shared: gateway CR apply and
// verify (gateway.Transitioner), and the committed-offset engine (groupoffsets). Nothing is persisted:
// every run starts at uninitialized and re-derives everything from the live world.
//
// A route that already coordinates on the destination moves no group: reconcile's plan says so
// (migplan.Result.GroupsMove false) and the run is initialize then switch, with no fence and no offset copy.
//
// Not to be confused with internal/services/migration/offset_sync.go, which toggles the cluster link's
// consumer.offset.sync.enable.
package d2s

// ----- d2s FSM states and events -----

const (
	StateUninitialized = "uninitialized"
	StateInitialized   = "initialized"
	StateFenced        = "fenced"
	StateFenceVerified = "fence_verified"
	StateOffsetsSynced = "offsets_synced"
	StateSwitched      = "switched"
)

const (
	EventInitialize  = "initialize"
	EventFence       = "fence"
	EventVerifyFence = "verify_fence"
	EventSyncOffsets = "sync_offsets"
	// EventSwitch switches the route to static: from offsets_synced when groups move, or straight from
	// initialized when they do not (the route already coordinates on the destination). onSwitch guards which.
	EventSwitch = "switch"

	// EventAbortFence rolls back to initialized from any fenced state before the switch (fenced,
	// fence_verified, offsets_synced; spec decision 10): offsets written before the switch are inert, because
	// group coordination stays pinned to the source until the switch rewrites the route. The transition itself
	// unfences the gateway (see onAbortFence). A switch failure never takes it (decision 25), so in practice it
	// fires from fenced and fence_verified.
	EventAbortFence = "abort_fence"
)
