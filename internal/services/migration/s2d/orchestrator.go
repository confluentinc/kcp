package s2d

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migration/killpoint"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/confluentinc/kcp/internal/tracing"
	"github.com/looplab/fsm"
	"go.opentelemetry.io/otel/attribute"
)

// WorkflowStep is one forward step: FSM topology plus an ops-facing Description. Mirrors d2s.WorkflowStep.
type WorkflowStep struct {
	Event       string
	Description string
	FromState   string
	ToState     string
}

// canonicalWorkflow is the ordered list of forward transitions Execute walks when the plan moves no group
// (coordination on the source): the convert follows initialize.
var canonicalWorkflow = []WorkflowStep{
	{EventInitialize, "initializing route conversion", StateUninitialized, StateInitialized},
	{EventConvert, "converting route to dynamic", StateInitialized, StateConverted},
}

// workflowGroupsMove is the ordered list of forward transitions Execute walks when the plan moves consumer
// groups (coordination on the destination): fence the static route, verify the fence, copy the groups' offsets,
// then convert. abort_fence is a compensating rollback, not a forward step (see handleStepFailure).
var workflowGroupsMove = []WorkflowStep{
	{EventInitialize, "initializing route conversion", StateUninitialized, StateInitialized},
	{EventFence, "fencing route", StateInitialized, StateFenced},
	{EventVerifyFence, "verifying fence", StateFenced, StateFenceVerified},
	{EventSyncOffsets, "syncing committed offsets", StateFenceVerified, StateOffsetsSynced},
	{EventConvert, "converting route to dynamic", StateOffsetsSynced, StateConverted},
}

// workflowFor picks the workflow from the plan's one fact, whether groups move. A nil result takes
// canonicalWorkflow, whose initialize refuses it.
func workflowFor(res *migplan.Result) []WorkflowStep {
	if res != nil && res.GroupsMove {
		return workflowGroupsMove
	}
	return canonicalWorkflow
}

// transitionTable is the one table covering both workflows, built without the plan: each event's sources are
// the union of its sources across the workflows (convert: initialized or offsets_synced), plus the abort_fence
// rollback. onConvert's guard keeps each run on its own workflow's edge.
func transitionTable() fsm.Events {
	var events fsm.Events
	index := map[string]int{}
	for _, wf := range [][]WorkflowStep{canonicalWorkflow, workflowGroupsMove} {
		for _, step := range wf {
			i, seen := index[step.Event]
			if !seen {
				index[step.Event] = len(events)
				events = append(events, fsm.EventDesc{Name: step.Event, Src: []string{step.FromState}, Dst: step.ToState})
				continue
			}
			if !slices.Contains(events[i].Src, step.FromState) {
				events[i].Src = append(events[i].Src, step.FromState)
			}
		}
	}
	return append(events, fsm.EventDesc{
		Name: EventAbortFence,
		Src:  []string{StateFenced, StateFenceVerified, StateOffsetsSynced},
		Dst:  StateInitialized,
	})
}

// stepHeaders is the banner Execute prints as it starts each step.
var stepHeaders = map[string]string{
	EventInitialize:  "Initializing route conversion...",
	EventFence:       "Fencing route...",
	EventVerifyFence: "Verifying fence...",
	EventSyncOffsets: "Syncing committed offsets...",
	EventConvert:     "Converting route to dynamic...",
}

// ExecutionParams is passed to fsm.Event and read back by the callbacks.
type ExecutionParams struct {
	// ReconcileResult is the plan migplan.Reconcile computed live before Execute; onInitialize consumes it.
	ReconcileResult *migplan.Result
}

func execParamsFromEvent(e *fsm.Event) ExecutionParams {
	if len(e.Args) > 0 {
		if p, ok := e.Args[0].(ExecutionParams); ok {
			return p
		}
	}
	return ExecutionParams{}
}

// S2DOrchestrator manages the FSM and coordinates the conversion. Mirrors d2s.D2SOrchestrator.
type S2DOrchestrator struct {
	config   *migrun.MigrationConfig
	fsm      *fsm.FSM
	actions  *S2DActions
	reporter *reporter

	// groupsMove is true while Execute walks workflowGroupsMove: the plan moves consumer groups.
	groupsMove bool
}

// NewS2DOrchestrator creates the orchestrator. The FSM always starts at uninitialized: there is nothing to
// resume from, and every step re-derives its precondition from live state.
func NewS2DOrchestrator(config *migrun.MigrationConfig, actions *S2DActions) *S2DOrchestrator {
	o := &S2DOrchestrator{config: config, actions: actions, reporter: actions.reporter}

	o.fsm = fsm.NewFSM(StateUninitialized, transitionTable(), fsm.Callbacks{
		"before_event":               o.beforeEventCallback,
		"after_event":                o.afterEventCallback,
		"enter_state":                o.enterStateCallback,
		"leave_state":                o.leaveStateCallback,
		"before_" + EventInitialize:  o.onInitialize,
		"before_" + EventFence:       o.onFence,
		"before_" + EventVerifyFence: o.onVerifyFence,
		"before_" + EventSyncOffsets: o.onSyncOffsets,
		"before_" + EventConvert:     o.onConvert,
		"before_" + EventAbortFence:  o.onAbortFence,
	})
	return o
}

// Execute runs the whole conversion from uninitialized. res is the reconcile result the caller computed live
// for this manifest. res.GroupsMove picks the workflow: workflowGroupsMove when the run moves consumer groups,
// else canonicalWorkflow. A run that moves groups refuses before any step unless its group steps are wired.
func (o *S2DOrchestrator) Execute(ctx context.Context, res *migplan.Result) (err error) {
	runAttrs := []attribute.KeyValue{
		attribute.String("kcp.migration.id", o.config.MigrationId),
		attribute.String("kcp.strategy", "s2d"),
	}
	ctx, runSpan := tracing.Start(ctx, tracerName, "migration.run", runAttrs...)
	defer func() { tracing.End(runSpan, err) }()
	tracing.Mark(ctx, tracerName, "migration.started", runAttrs...)
	if err := o.actions.validate(); err != nil {
		return err
	}
	workflow := workflowFor(res)
	o.groupsMove = res != nil && res.GroupsMove
	if o.groupsMove {
		if err := o.actions.validateGroupSync(); err != nil {
			return err
		}
	}
	// A cancellable child context, so the test-only kill point can interrupt the run after a chosen
	// checkpoint with a real cancellation (inert unless killpoint.EnvVar is set).
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	params := ExecutionParams{ReconcileResult: res}
	for _, step := range workflow {
		if header, ok := stepHeaders[step.Event]; ok {
			o.reporter.section(header)
		}
		slog.Debug("executing s2d step", "step", step.Description)
		stepCtx, stepSpan := tracing.Start(ctx, tracerName, "step."+step.Event,
			attribute.String("kcp.step.from", step.FromState),
			attribute.String("kcp.step.to", step.ToState),
		)
		// Test-only failure hook: fails this step in place of its action when killpoint.FailEnvVar names it.
		stepErr := killpoint.FailAt(step.Event)
		if stepErr == nil {
			stepErr = o.fsm.Event(stepCtx, step.Event, params)
		}
		tracing.End(stepSpan, stepErr)
		if stepErr != nil {
			return o.handleStepFailure(ctx, step, stepErr)
		}
		if step.Event == EventInitialize {
			runSpan.SetAttributes(migrun.RunAttributes(o.config)...)
		}
		o.reporter.stepDone()

		if killpoint.ShouldCancelAfter(o.fsm.Current()) {
			slog.Warn("test kill-point reached — cancelling run to simulate an abrupt exit", "afterState", o.fsm.Current())
			cancel()
			return ctx.Err()
		}

		// Test-only hold seam: pause after the configured checkpoint until the
		// release file appears. No-op in production.
		if err := killpoint.HoldAfter(ctx, o.fsm.Current()); err != nil {
			return err
		}
	}

	o.reporter.complete("Route conversion complete!")
	return nil
}

// handleStepFailure maps a failed step to its compensation. A run that moves groups is handled by
// handleFencedStepFailure. For a run that moves no group the FSM stays where the failed step left it
// (uninitialized or initialized) in every case:
//   - a changed gateway CR stops the run with no gateway write;
//   - a cancelled context leaves the world for the next run, since the restore IO cannot run;
//   - a convert that reached the cluster but could not be confirmed (ErrConvertUnconfirmed) restores the
//     start-of-run static route. That is always safe: both routes send every topic to the source, and s2d has no
//     point of no return;
//   - any other failure (a convert that never reached the CR, or an initialize failure) has nothing to undo.
//
// A failed compensation is folded into the returned error, which main logs; it is only slog.Debug'd here so
// the user does not see it twice.
func (o *S2DOrchestrator) handleStepFailure(ctx context.Context, step WorkflowStep, stepErr error) error {
	if o.groupsMove {
		return o.handleFencedStepFailure(ctx, step, stepErr)
	}
	stepFailure := fmt.Errorf("failed during %s: %w", step.Description, stepErr)

	if errors.Is(stepErr, gateway.ErrGatewayChanged) {
		return o.stopOnGatewayChange(stepFailure, stepErr, stoppedAt(o.fsm.Current()))
	}
	if !errors.Is(stepErr, ErrConvertUnconfirmed) || ctx.Err() != nil {
		return stepFailure
	}
	return o.restoreAfterUnconfirmedConvert(ctx, stepFailure)
}

// restoreAfterUnconfirmedConvert puts the start-of-run static route back after a convert that reached the
// cluster but could not be confirmed. A failed restore is reported with the convert's own failure.
func (o *S2DOrchestrator) restoreAfterUnconfirmedConvert(ctx context.Context, stepFailure error) error {
	ctx, rollback := tracing.Start(ctx, tracerName, "migration.rollback",
		attribute.String("kcp.rollback.path", migrun.RollbackPathUnconfirmedConvert))
	var rollbackErr error
	defer func() { tracing.End(rollback, rollbackErr) }()

	o.reporter.warn("%s", gateway.ConvertUnconfirmedWarning(stepFailure))
	if err := o.actions.restoreStaticRoute(ctx, o.config); err != nil {
		rollbackErr = err
		if errors.Is(err, gateway.ErrGatewayChanged) {
			return o.stopOnGatewayChange(stepFailure, err, gateway.UnconfirmedConvertStopped)
		}
		slog.Debug("failed to restore the static route after an unconfirmed convert", "error", err)
		return gateway.ConvertRestoreFailed(stepFailure, err)
	}
	o.reporter.Success("Static route restored — traffic unchanged, every topic still on the source")
	return stepFailure
}

// handleFencedStepFailure maps a failed step of a run that moves groups to its compensation:
//   - a changed gateway CR stops the run with no gateway write;
//   - a fence that reached the cluster but could not be confirmed (migrun.ErrFenceUnconfirmed) is removed outside
//     the FSM;
//   - a convert that reached the cluster but could not be confirmed (ErrConvertUnconfirmed) restores the
//     start-of-run static route, as in a run that moves no group: that route is also the unfenced one;
//   - any other failure while kcp's fence is up rolls back: abort_fence when this run's fence has landed (a
//     convert that never reached the CR included: offsets on the destination are inert until the convert), or a
//     direct unfence when an earlier run's fence was up at the start (FencedAtStart) and this run failed before
//     its own fence step;
//   - for those rollbacks and the restore, a cancelled context leaves the world for the next run, since the IO
//     cannot run. The unconfirmed-fence removal does not check the context (as d2s's does not): on a cancelled
//     context its patch fails fast and is reported alongside the fence's own failure.
//
// A failed compensation is folded into the returned error, which main logs; it is only slog.Debug'd here so
// the user does not see it twice.
func (o *S2DOrchestrator) handleFencedStepFailure(ctx context.Context, step WorkflowStep, stepErr error) error {
	stepFailure := fmt.Errorf("failed during %s: %w", step.Description, stepErr)
	stopped := func() string { return fencedStoppedAt(o.fsm.Current(), o.config.FencedAtStart) }

	if errors.Is(stepErr, gateway.ErrGatewayChanged) {
		return o.stopOnGatewayChange(stepFailure, stepErr, stopped())
	}

	if errors.Is(stepErr, migrun.ErrFenceUnconfirmed) {
		if !o.config.RollbackAllowed {
			o.reporter.warn("%s", gateway.FenceKeptWarning(rollbackForbiddenReason))
			return stepFailure
		}
		return o.removeUnconfirmedFence(ctx, stepFailure)
	}

	if errors.Is(stepErr, ErrConvertUnconfirmed) {
		if ctx.Err() != nil {
			return stepFailure
		}
		return o.restoreAfterUnconfirmedConvert(ctx, stepFailure)
	}

	thisRunsFence := o.fsm.Can(EventAbortFence)
	earlierRunsFence := o.config.FencedAtStart && beforeFenceStep(o.fsm.Current())
	if (!thisRunsFence && !earlierRunsFence) || ctx.Err() != nil {
		return stepFailure
	}

	reason := strings.ToUpper(step.Description[:1]) + step.Description[1:] + " failed"
	if !o.config.RollbackAllowed {
		o.reporter.warn("%s — keeping the fence: %s", reason, rollbackForbiddenReason)
		return stepFailure
	}
	o.reporter.warn("%s — attempting to remove the fence", reason)

	path := migrun.RollbackPathAbortFence
	if !thisRunsFence {
		path = migrun.RollbackPathEarlierRunFence
	}
	ctx, rollback := tracing.Start(ctx, tracerName, "migration.rollback", attribute.String("kcp.rollback.path", path))
	var rollbackErr error
	defer func() { tracing.End(rollback, rollbackErr) }()

	if !thisRunsFence {
		// This run never reached fenced, so there is no abort_fence edge: only the gateway needs putting right.
		if err := o.actions.unfenceGateway(ctx, o.config); err != nil {
			rollbackErr = err
			if errors.Is(err, gateway.ErrGatewayChanged) {
				return o.stopOnGatewayChange(stepFailure, err, stopped())
			}
			slog.Debug("failed to unfence gateway during rollback", "error", err)
			return fmt.Errorf("%w; additionally, removing the fence failed: %w; the route may still block every topic, so inspect the gateway before re-running", stepFailure, err)
		}
		o.reporter.Success("Gateway unfenced — traffic restored to pre-fence state")
		return stepFailure
	}
	abortCtx, abortSpan := tracing.Start(ctx, tracerName, "step."+EventAbortFence,
		attribute.String("kcp.step.from", o.fsm.Current()),
		attribute.String("kcp.step.to", StateInitialized),
	)
	abortErr := o.fsm.Event(abortCtx, EventAbortFence)
	tracing.End(abortSpan, abortErr)
	if errors.Is(abortErr, gateway.ErrGatewayChanged) {
		rollbackErr = abortErr
		return o.stopOnGatewayChange(stepFailure, abortErr, stopped())
	}
	if abortErr != nil {
		rollbackErr = abortErr
		slog.Debug("failed to roll back to initialized", "error", abortErr)
		return fmt.Errorf("%w; additionally, removing the fence failed: %w; the route may still block every topic, so inspect the gateway before re-running", stepFailure, abortErr)
	}
	return stepFailure
}

// rollbackForbiddenReason is why a failure keeps the fence when reconcile forbade a rollback. A conversion's
// reconcile always allows one; this guards a result that says otherwise.
const rollbackForbiddenReason = "reconcile did not allow a rollback for this run. Resolve the failure, then re-run"

// removeUnconfirmedFence replaces the route with reconcile's rollback target after a fence that reached the
// cluster but could not be confirmed. A failed removal is reported with the fence's own failure.
func (o *S2DOrchestrator) removeUnconfirmedFence(ctx context.Context, stepFailure error) error {
	ctx, rollback := tracing.Start(ctx, tracerName, "migration.rollback",
		attribute.String("kcp.rollback.path", migrun.RollbackPathUnconfirmedFence))
	var rollbackErr error
	defer func() { tracing.End(rollback, rollbackErr) }()

	o.reporter.warn("%s", gateway.UnconfirmedFenceWarning(stepFailure, "remove it"))
	if err := o.actions.unfenceGateway(ctx, o.config); err != nil {
		rollbackErr = err
		if errors.Is(err, gateway.ErrGatewayChanged) {
			return o.stopOnGatewayChange(stepFailure, err, gateway.UnconfirmedFenceStopped)
		}
		slog.Debug("failed to remove an unconfirmed fence", "error", err)
		return gateway.UnconfirmedFenceNotRestored(stepFailure, err, "removing the fence", "the fenced route")
	}
	o.reporter.Success("Fence removed — traffic restored to pre-fence state")
	return stepFailure
}

// beforeFenceStep reports whether state comes before this run's fence lands.
func beforeFenceStep(state string) bool {
	return state == StateUninitialized || state == StateInitialized
}

// fencedStoppedAt says where a run that moves groups stopped, for a stop on a changed gateway CR: how far the
// gateway got, read from the FSM state the run halted at.
func fencedStoppedAt(state string, fencedAtStart bool) string {
	switch state {
	case StateUninitialized, StateInitialized:
		if fencedAtStart {
			return "an earlier run's fence applied"
		}
		return "no fence applied"
	case StateFenced:
		return "fence applied, not verified"
	case StateFenceVerified:
		return "fence applied, offsets not synced"
	case StateOffsetsSynced:
		return "offsets synced, route not converted"
	case StateConverted:
		return "route converted"
	default:
		return "run stopped at state " + state
	}
}

// stoppedAt says where a conversion stopped, for a stop on a changed gateway CR, read from the FSM state the
// run halted at.
func stoppedAt(state string) string {
	switch state {
	case StateUninitialized, StateInitialized:
		return "route not converted"
	case StateConverted:
		return "route converted"
	default:
		return "run stopped at state " + state
	}
}

// stopOnGatewayChange ends a run whose gateway CR is no longer the one kcp last knew (err Is
// gateway.ErrGatewayChanged). kcp makes no further gateway write: it reports what it observed and where it
// stopped, and leaves the gateway for the user to inspect. err is either the step's own error or the restore's,
// in which case it is joined onto stepFailure so both survive.
func (o *S2DOrchestrator) stopOnGatewayChange(stepFailure, err error, stopped string) error {
	var gce *gateway.GenerationChangedError
	if errors.As(err, &gce) {
		o.reporter.warn("%s", gce.Summary(stopped))
		o.reporter.Remediation("%s", gce.Remediation())
	}
	slog.Debug("stopping on a changed gateway CR", "stopped", stopped, "error", err)
	if errors.Is(stepFailure, err) {
		return stepFailure
	}
	return fmt.Errorf("%w; kcp made no further gateway write: %w", stepFailure, err)
}

func (o *S2DOrchestrator) beforeEventCallback(ctx context.Context, e *fsm.Event) {
	slog.Debug("s2d FSM: before event", "event", e.Event, "src", e.Src, "dst", e.Dst)
}

func (o *S2DOrchestrator) afterEventCallback(ctx context.Context, e *fsm.Event) {
	slog.Info("route conversion state advanced", "event", e.Event, "from", e.Src, "to", e.Dst, "migration_id", o.config.MigrationId)
}

func (o *S2DOrchestrator) enterStateCallback(ctx context.Context, e *fsm.Event) {
	slog.Debug("s2d FSM: entering state", "state", e.Dst)
}

func (o *S2DOrchestrator) leaveStateCallback(ctx context.Context, e *fsm.Event) {
	slog.Debug("s2d FSM: leaving state", "state", e.Src)
}

func (o *S2DOrchestrator) onInitialize(ctx context.Context, e *fsm.Event) {
	if err := o.actions.Initialize(ctx, o.config, execParamsFromEvent(e).ReconcileResult); err != nil {
		e.Cancel(err)
	}
}

func (o *S2DOrchestrator) onFence(ctx context.Context, e *fsm.Event) {
	if err := o.actions.Fence(ctx, o.config); err != nil {
		e.Cancel(err)
	}
}

func (o *S2DOrchestrator) onVerifyFence(ctx context.Context, e *fsm.Event) {
	if err := runGroupStep(ctx, o.config, o.actions.verifyFence); err != nil {
		e.Cancel(err)
	}
}

func (o *S2DOrchestrator) onSyncOffsets(ctx context.Context, e *fsm.Event) {
	if err := runGroupStep(ctx, o.config, o.actions.syncOffsets); err != nil {
		e.Cancel(err)
	}
}

// onConvert guards the convert's two sources against the plan: from initialized only when no group moves
// (coordination on the source), from offsets_synced only when groups move (after the fence and the offset copy).
func (o *S2DOrchestrator) onConvert(ctx context.Context, e *fsm.Event) {
	res := execParamsFromEvent(e).ReconcileResult
	groupsMove := res != nil && res.GroupsMove
	switch {
	case e.Src == StateInitialized && groupsMove:
		e.Cancel(errors.New("refusing to convert from initialized: the plan says consumer groups move, so the route must be fenced and their offsets synced first"))
		return
	case e.Src == StateOffsetsSynced && !groupsMove:
		e.Cancel(errors.New("refusing to convert from offsets_synced: the plan says no group moves, so the convert follows initialize directly"))
		return
	}
	if err := o.actions.Convert(ctx, o.config); err != nil {
		e.Cancel(err)
	}
}

// onAbortFence unfences the gateway, restoring the start-of-run static route. If that fails the transition is
// cancelled, so the FSM stays fenced. The reason was announced by handleFencedStepFailure.
func (o *S2DOrchestrator) onAbortFence(ctx context.Context, e *fsm.Event) {
	if err := o.actions.unfenceGateway(ctx, o.config); err != nil {
		// A changed CR is reported by handleFencedStepFailure's stopOnGatewayChange.
		if !errors.Is(err, gateway.ErrGatewayChanged) {
			slog.Debug("failed to unfence gateway during rollback", "error", err)
		}
		e.Cancel(fmt.Errorf("failed to unfence gateway: %w", err))
		return
	}
	o.reporter.Success("Gateway unfenced — traffic restored to pre-fence state")
}
