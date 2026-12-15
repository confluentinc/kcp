// Package s2d implements the FSM-driven orchestrator for a static-to-dynamic route conversion
// (spec.staticToDynamicConversion): one whole-route replace turning a static route on the source into the
// canonical dynamic route that still sends every topic to the source. It reads and writes
// migrun.MigrationConfig, built from the manifest and the run's reconcile result on every run, like AAO, TBM
// and d2s.
//
// The state machine is its own, in d2s's shape without verify or sync steps. The gateway mechanics are shared
// (gateway.Transitioner). Nothing is persisted: every run starts at uninitialized and re-derives everything
// from the live world.
//
// There is no abort event: the FSM only leaves initialized once the convert is confirmed, and converted has no
// later step that could fail. An unconfirmed convert cancels its transition, and the orchestrator puts the
// start-of-run static route back outside the FSM (see handleStepFailure).
package s2d

// ----- s2d FSM states and events -----

const (
	StateUninitialized = "uninitialized"
	StateInitialized   = "initialized"
	StateConverted     = "converted"
)

const (
	EventInitialize = "initialize"
	EventConvert    = "convert"
)
