package rs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migration/killpoint"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/confluentinc/kcp/internal/tracing"
	"github.com/looplab/fsm"
	"go.opentelemetry.io/otel/attribute"
)

// WorkflowStep is one forward step: FSM topology plus an ops-facing Description.
type WorkflowStep struct {
	Event       string
	Description string
	FromState   string
	ToState     string
}

// canonicalWorkflow is the ordered list of forward transitions Execute walks. abort_fence is a compensating
// rollback, not a forward step (see EventAbortFence and handleStepFailure).
var canonicalWorkflow = []WorkflowStep{
	{EventInitialize, "initializing reversible static migration", StateUninitialized, StateInitialized},
	{EventWaitForLags, "waiting for mirror lag", StateInitialized, StateLagsOK},
	{EventFence, "fencing route", StateLagsOK, StateFenced},
	{EventPauseOffsetSync, "pausing consumer offset sync", StateFenced, StateOffsetSyncPaused},
	{EventVerifyFence, "verifying fence", StateOffsetSyncPaused, StateFenceVerified},
	{EventCopyOffsets, "copying consumer offsets", StateFenceVerified, StateOffsetsCopied},
	{EventReverse, "reversing mirror topics", StateOffsetsCopied, StateReversed},
	{EventAwaitSettled, "waiting for the reversal to settle", StateReversed, StateSettled},
	{EventSwitch, "switching route", StateSettled, StateSwitched},
	{EventRestoreOffsetSync, restoreStepDescription, StateSwitched, StateOffsetSyncRestored},
	{EventAwaitMirrors, mirrorsStepDescription, StateOffsetSyncRestored, StateMirrored},
}

const (
	mirrorsStepDescription = "confirming the mirrors back (post-migration; clients are not affected)"
	restoreStepDescription = "restoring consumer offset sync"
)

// restoreOnlyStep is the one step after initialize for a plan whose only work is putting the link copies' consumer
// offset sync back to its declared baseline (reconcile.Reversal.RestoreOnly); settlingOnlySteps are the steps
// after initialize for a plan whose route is already switched and whose only work is the mirrors back
// (reconcile.Reversal.SettlingOnly). Neither fences, reverses or changes the gateway.
var (
	restoreOnlyStep   = WorkflowStep{EventRestoreOffsetSync, restoreStepDescription, StateInitialized, StateOffsetSyncRestored}
	settlingOnlySteps = []WorkflowStep{restoreOnlyStep, {EventAwaitMirrors, mirrorsStepDescription, StateOffsetSyncRestored, StateMirrored}}
)

// executionParams is passed to fsm.Event and read back by the callbacks.
type executionParams struct {
	res    *migplan.Result
	policy Policy
}

func execParamsFromEvent(e *fsm.Event) executionParams {
	if len(e.Args) > 0 {
		if p, ok := e.Args[0].(executionParams); ok {
			return p
		}
	}
	return executionParams{}
}

// RSOrchestrator manages the FSM and coordinates the reversible static migration.
type RSOrchestrator struct {
	config   *migrun.MigrationConfig
	fsm      *fsm.FSM
	actions  *RSActions
	reporter *reporter
	// policy is the running Execute's, for the failure paths that restore offset sync outside a step.
	policy Policy
}

// NewRSOrchestrator creates the orchestrator. The FSM always starts at uninitialized: there is nothing to
// resume from, and every step re-derives its precondition from live state.
func NewRSOrchestrator(config *migrun.MigrationConfig, actions *RSActions) *RSOrchestrator {
	o := &RSOrchestrator{config: config, actions: actions, reporter: actions.reporter}

	events := make(fsm.Events, 0, len(canonicalWorkflow)+1)
	for _, step := range canonicalWorkflow {
		src := []string{step.FromState}
		if step.Event == restoreOnlyStep.Event {
			src = append(src, restoreOnlyStep.FromState)
		}
		events = append(events, fsm.EventDesc{Name: step.Event, Src: src, Dst: step.ToState})
	}
	events = append(events, fsm.EventDesc{
		Name: EventAbortFence,
		Src:  []string{StateFenced, StateOffsetSyncPaused, StateFenceVerified, StateOffsetsCopied},
		Dst:  StateInitialized,
	})

	o.fsm = fsm.NewFSM(StateUninitialized, events, fsm.Callbacks{
		"after_event":                      o.afterEventCallback,
		"before_" + EventInitialize:        o.onInitialize,
		"before_" + EventWaitForLags:       o.onWaitForLags,
		"before_" + EventFence:             o.onFence,
		"before_" + EventVerifyFence:       o.onVerifyFence,
		"before_" + EventPauseOffsetSync:   o.onPauseOffsetSync,
		"before_" + EventCopyOffsets:       o.onCopyOffsets,
		"before_" + EventRestoreOffsetSync: o.onRestoreOffsetSync,
		"before_" + EventReverse:           o.onReverse,
		"before_" + EventAwaitSettled:      o.onAwaitSettled,
		"before_" + EventSwitch:            o.onSwitch,
		"before_" + EventAwaitMirrors:      o.onAwaitMirrors,
		"before_" + EventAbortFence:        o.onAbortFence,
	})
	return o
}

// Execute runs the whole migration from uninitialized. res is the reconcile result the caller computed live for
// this manifest; p is the migration's effective policies.
func (o *RSOrchestrator) Execute(ctx context.Context, res *migplan.Result, p Policy) (err error) {
	reverse, backOut := 0, false
	if res != nil && res.Reversal != nil {
		reverse, backOut = len(res.Reversal.Reverse), res.Reversal.Sides.BackOut
	}
	runAttrs := []attribute.KeyValue{
		attribute.String("kcp.migration.id", o.config.MigrationId),
		attribute.String("kcp.strategy", "reversible_static"),
		attribute.Int("kcp.topics.reverse", reverse),
		attribute.Int("kcp.reverse_batch_size", p.ReverseBatchSize),
		attribute.Bool("kcp.backout", backOut),
	}
	ctx, runSpan := tracing.Start(ctx, tracerName, "migration.run", runAttrs...)
	defer func() { tracing.End(runSpan, err) }()
	tracing.Mark(ctx, tracerName, "migration.started", runAttrs...)
	if err := o.actions.validate(); err != nil {
		return err
	}
	// A cancellable child context, so the test-only kill point can interrupt the run after a chosen checkpoint
	// with a real cancellation (inert unless killpoint.EnvVar is set).
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	o.policy = p
	params := executionParams{res: res, policy: p}
	steps := canonicalWorkflow
	for i := 0; i < len(steps); i++ {
		step := steps[i]
		o.reporter.section(capitalize(step.Description) + "...")
		stepCtx, stepSpan := tracing.Start(ctx, tracerName, "step."+step.Event,
			attribute.String("kcp.step.from", step.FromState),
			attribute.String("kcp.step.to", step.ToState),
		)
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
			// The capacity limit makes append copy rather than write into canonicalWorkflow.
			switch {
			case o.actions.reversal.RestoreOnly():
				steps = append(steps[:i+1:i+1], restoreOnlyStep)
			case o.actions.reversal.SettlingOnly():
				steps = append(steps[:i+1:i+1], settlingOnlySteps...)
			}
		}
		o.reporter.stepDone()

		if killpoint.ShouldCancelAfter(o.fsm.Current()) {
			slog.Warn("test kill-point reached — cancelling run to simulate an abrupt exit", "afterState", o.fsm.Current())
			cancel()
			return ctx.Err()
		}
		if err := killpoint.HoldAfter(ctx, o.fsm.Current()); err != nil {
			return err
		}
	}

	o.reporter.complete("Reversible static migration complete!")
	return nil
}

// handleStepFailure maps a failed step to its compensation, in this order:
//   - a changed gateway CR stops the run with no further gateway write;
//   - a fence that may have landed unconfirmed is removed, if the context is live and reconcile allows a rollback
//     (only the fence step returns it, so the run is never past the line here);
//   - a switch failure keeps the fence, whatever reached the CR;
//   - past the line (see pastTheLine) any failure keeps the fence: a submitted request may still land after any
//     check kcp could make, so unfencing onto the bound side could send clients to topics that are no longer
//     writable there. This holds on a cancelled context too;
//   - otherwise a failure while a fence is up rolls back, along abort_fence for this run's fence or by a direct
//     unfence for an earlier run's fence before this run's fence step, if the context is live and reconcile allows
//     it.
//
// Every stop that keeps a fence says why. Every unfence runs the unfence check on fresh facts first. A failed or
// refused compensation is folded into the returned error, which main logs, and keeps the fence. It is fired outside
// the FSM callbacks: the FSM's event lock is not reentrant, and abort_fence is an event.
func (o *RSOrchestrator) handleStepFailure(ctx context.Context, step WorkflowStep, stepErr error) error {
	stepFailure := fmt.Errorf("failed during %s: %w", step.Description, stepErr)

	// The route is already unfenced on the writable side, or was never fenced, so there is no fence to keep or remove.
	if step.Event == EventRestoreOffsetSync {
		o.reporter.warn("%s", OffsetSyncRestoreWarning(o.actions.reversal.Sides.WritableDomain))
		return fmt.Errorf("failed during %s: %w", step.Description, fsmCause(stepErr))
	}
	if step.Event == EventAwaitMirrors {
		o.reporter.warn("%s", MirrorsUnconfirmedWarning(o.actions.reversal.Sides.WritableDomain))
		return fmt.Errorf("failed during %s: %w", step.Description, fsmCause(stepErr))
	}

	if errors.Is(stepErr, gateway.ErrGatewayChanged) {
		return o.stopOnGatewayChange(stepFailure, stepErr, o.stoppedAt())
	}

	if errors.Is(stepErr, migrun.ErrFenceUnconfirmed) {
		if ctx.Err() != nil {
			o.reporter.warn("%s", gateway.FenceKeptWarning(cancelledReason))
			return stepFailure
		}
		if !o.config.RollbackAllowed {
			o.reporter.warn("%s", gateway.FenceKeptWarning(RollbackForbiddenReason))
			return stepFailure
		}
		return o.removeUnconfirmedFence(ctx, stepFailure)
	}

	if step.Event == EventSwitch {
		if errors.Is(stepErr, migrun.ErrSwitchUnconfirmed) {
			o.reporter.warn("%s", gateway.SwitchUnconfirmedWarning("the route on "+o.actions.reversal.Sides.WritableDomain, "the fenced route"))
			return stepFailure
		}
		o.reporter.warn("Switch failed — keeping the fence: %v. Resolve the failure, then re-run the same command to finish the switch", fsmCause(stepErr))
		return stepFailure
	}

	if o.pastTheLine() {
		return o.keepFencePastLine(stepFailure)
	}

	thisRunsFence := o.fsm.Can(EventAbortFence)
	earlierRunsFence := o.config.FencedAtStart && beforeFenceStep(o.fsm.Current())
	if !thisRunsFence && !earlierRunsFence {
		return stepFailure
	}
	if ctx.Err() != nil {
		o.reporter.warn("%s", cancelledKeepsFence)
		return stepFailure
	}

	reason := rollbackReason(step, stepErr)
	if !o.config.RollbackAllowed {
		o.reporter.warn("%s — keeping the fence: %s", reason, RollbackForbiddenReason)
		return stepFailure
	}

	path := migrun.RollbackPathAbortFence
	if !thisRunsFence {
		path = migrun.RollbackPathEarlierRunFence
	}
	ctx, rollback := tracing.Start(ctx, tracerName, "migration.rollback", attribute.String("kcp.rollback.path", path))
	var rollbackErr error
	defer func() { tracing.End(rollback, rollbackErr) }()

	if thisRunsFence {
		abortCtx, abortSpan := tracing.Start(ctx, tracerName, "step."+EventAbortFence,
			attribute.String("kcp.step.from", o.fsm.Current()),
			attribute.String("kcp.step.to", StateInitialized),
		)
		rollbackErr = o.fsm.Event(abortCtx, EventAbortFence)
		tracing.End(abortSpan, rollbackErr)
	} else {
		rollbackErr = o.actions.unfenceGateway(ctx, o.config)
	}
	if errors.Is(rollbackErr, gateway.ErrGatewayChanged) {
		return o.stopOnGatewayChange(stepFailure, rollbackErr, o.stoppedAt())
	}
	if errors.Is(rollbackErr, ErrNotReadyToUnfence) {
		return fmt.Errorf("%w; kcp kept the fence: %w", stepFailure, fsmCause(rollbackErr))
	}
	if rollbackErr != nil {
		slog.Debug("failed to remove the fence during rollback", "error", rollbackErr)
		return fmt.Errorf("%w; additionally, removing the fence failed: %w; the route may still block every topic, so inspect the gateway before re-running", stepFailure, fsmCause(rollbackErr))
	}
	o.reporter.warn("%s — the fence was removed", reason)
	if err := o.actions.restoreOffsetSyncAfterRollback(ctx, o.policy); err != nil {
		slog.Debug("failed to restore consumer offset sync after the rollback", "error", err)
	}
	return stepFailure
}

// OffsetSyncRestoreWarning is what a run whose consumer offset sync restore failed says: clients are fine, only
// the link copies' sync setting is left to put right.
func OffsetSyncRestoreWarning(writableDomain string) string {
	return fmt.Sprintf("Clients are not affected: the route is switched to %s and unfenced. consumer.offset.sync.enable is not back to its declared value on every copy of the link; re-run the same command, or set it by hand", writableDomain)
}

// pastTheLine reports whether the run may no longer unfence onto the bound side: it submitted a reverse-and-start,
// or it reached reversed or later. The second covers a resume whose reversal an earlier run submitted: such a run
// passes the reverse step without submitting anything, and reconcile forbids its rollback, but the request it
// inherits may still land.
func (o *RSOrchestrator) pastTheLine() bool {
	return o.actions.ReverseSubmitted() || (!beforeFenceStep(o.fsm.Current()) && !o.fsm.Can(EventAbortFence))
}

// MirrorsUnconfirmedWarning is what a run whose unfenced watch for the mirrors back failed or was cancelled says:
// clients are fine, only the way back is unconfirmed.
func MirrorsUnconfirmedWarning(writableDomain string) string {
	return fmt.Sprintf("Clients are not affected: the route is unfenced on %s and every topic is writable there. Only the mirrors back are unconfirmed; re-run the same command to finish the check", writableDomain)
}

const (
	cancelledReason     = "the run was cancelled. Re-run the same command to continue"
	cancelledKeepsFence = "Run cancelled — keeping the fence (every topic on the route is blocked). Re-run the same command to continue"
)

// RollbackForbiddenReason is why a failure keeps the fence when reconcile forbade a rollback.
const RollbackForbiddenReason = "reconcile did not allow a rollback for this run (a back-out, or a topic already reversed or reversing at the start). Resolve the failure, then re-run"

// rollbackReason names a rollback's cause for the user.
func rollbackReason(step WorkflowStep, err error) string {
	if errors.Is(err, ErrVerifyRefused) {
		return "Reversible migration check failed after the fence"
	}
	return capitalize(step.Description) + " failed"
}

func capitalize(s string) string { return strings.ToUpper(s[:1]) + s[1:] }

// PastLineRemediation is what a run that keeps the fence after submitting a reverse-and-start tells the user, where
// mirrorDomain is the streaming domain that moving back makes writable again.
func PastLineRemediation(mirrorDomain string) string {
	return fmt.Sprintf("reverse-and-start was submitted, so kcp keeps the fence and does not undo it. Re-run the same command to finish the migration, or set writableOn to %q and re-run to move back", mirrorDomain)
}

// keepFencePastLine names the mirror side as the way back, which on a back-out is not the side the route is
// bound to.
func (o *RSOrchestrator) keepFencePastLine(stepFailure error) error {
	o.reporter.warn("%s", PastLineRemediation(o.actions.reversal.Sides.MirrorDomain))
	return stepFailure
}

// removeUnconfirmedFence puts the start-of-run route back after a fence that reached the cluster but could not be
// confirmed. A failed or refused removal is folded into the fence's own failure.
func (o *RSOrchestrator) removeUnconfirmedFence(ctx context.Context, stepFailure error) error {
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
		if errors.Is(err, ErrNotReadyToUnfence) {
			return fmt.Errorf("%w; kcp kept the fence: %w", stepFailure, err)
		}
		slog.Debug("failed to remove an unconfirmed fence", "error", err)
		return gateway.UnconfirmedFenceNotRestored(stepFailure, err, "removing the fence", "the fenced route")
	}
	o.reporter.Success("Fence removed — traffic restored to pre-fence state")
	if err := o.actions.restoreOffsetSyncAfterRollback(ctx, o.policy); err != nil {
		slog.Debug("failed to restore consumer offset sync after removing the fence", "error", err)
	}
	return stepFailure
}

func (o *RSOrchestrator) stoppedAt() string {
	return stoppedAt(o.fsm.Current(), o.config.FencedAtStart, o.actions.ReverseSubmitted())
}

// stoppedAt says where a run stopped, for a stop on a changed gateway CR: how far the gateway and the reversal
// got, read from the FSM state the run halted at.
func stoppedAt(state string, fencedAtStart, reverseSubmitted bool) string {
	switch state {
	case StateUninitialized, StateInitialized, StateLagsOK:
		if fencedAtStart {
			return "an earlier run's fence applied"
		}
		return "no fence applied"
	case StateFenced, StateOffsetSyncPaused:
		return "fence applied, not verified"
	case StateFenceVerified, StateOffsetsCopied:
		if reverseSubmitted {
			return "fence applied, reversal submitted, not finished"
		}
		return "fence applied, nothing reversed"
	case StateReversed:
		return "fence applied, reversal accepted, not settled"
	case StateSettled:
		return "fence applied, topics reversed, route not switched"
	case StateSwitched, StateOffsetSyncRestored:
		return "route switched, mirrors back not confirmed"
	case StateMirrored:
		return "route switched, mirrors back confirmed"
	default:
		return "run stopped at state " + state
	}
}

// stopOnGatewayChange ends a run whose gateway CR is no longer the one kcp last knew (err Is
// gateway.ErrGatewayChanged). kcp makes no further gateway write: it reports what it observed and where it stopped,
// and leaves the gateway for the user to inspect, and past the line says why it keeps the fence. err is either the
// step's own error or a compensation's, in which case it is joined onto stepFailure so both survive.
func (o *RSOrchestrator) stopOnGatewayChange(stepFailure, err error, stopped string) error {
	var gce *gateway.GenerationChangedError
	if errors.As(err, &gce) {
		o.reporter.warn("%s", gce.Summary(stopped))
		o.reporter.Remediation("%s", gce.Remediation())
	}
	if o.pastTheLine() {
		o.reporter.Remediation("%s", PastLineRemediation(o.actions.reversal.Sides.MirrorDomain))
	}
	slog.Debug("stopping on a changed gateway CR", "stopped", stopped, "error", err)
	if errors.Is(stepFailure, err) {
		return stepFailure
	}
	return fmt.Errorf("%w; kcp made no further gateway write: %w", stepFailure, err)
}

// beforeFenceStep reports whether state comes before this run's fence lands.
func beforeFenceStep(state string) bool {
	return state == StateUninitialized || state == StateInitialized || state == StateLagsOK
}

// fsmCause is err without the FSM's "transition canceled" wrapper, for the terminal.
func fsmCause(err error) error {
	var canceled fsm.CanceledError
	if errors.As(err, &canceled) && canceled.Err != nil {
		return canceled.Err
	}
	return err
}

func (o *RSOrchestrator) afterEventCallback(_ context.Context, e *fsm.Event) {
	slog.Info("reversible static migration state advanced", "event", e.Event, "from", e.Src, "to", e.Dst, "migration_id", o.config.MigrationId)
}

func (o *RSOrchestrator) onInitialize(ctx context.Context, e *fsm.Event) {
	if err := o.actions.Initialize(ctx, o.config, execParamsFromEvent(e).res); err != nil {
		e.Cancel(err)
	}
}

func (o *RSOrchestrator) onWaitForLags(ctx context.Context, e *fsm.Event) {
	if err := o.actions.WaitForLags(ctx, execParamsFromEvent(e).policy); err != nil {
		e.Cancel(err)
	}
}

func (o *RSOrchestrator) onFence(ctx context.Context, e *fsm.Event) {
	if err := o.actions.Fence(ctx, o.config); err != nil {
		e.Cancel(err)
	}
}

func (o *RSOrchestrator) onVerifyFence(ctx context.Context, e *fsm.Event) {
	if err := o.actions.VerifyFence(ctx, o.config); err != nil {
		e.Cancel(err)
	}
}

func (o *RSOrchestrator) onPauseOffsetSync(ctx context.Context, e *fsm.Event) {
	if err := o.actions.PauseOffsetSync(ctx, execParamsFromEvent(e).policy); err != nil {
		e.Cancel(err)
	}
}

func (o *RSOrchestrator) onCopyOffsets(ctx context.Context, e *fsm.Event) {
	if err := o.actions.CopyOffsets(ctx, o.config, execParamsFromEvent(e).policy); err != nil {
		e.Cancel(err)
	}
}

func (o *RSOrchestrator) onRestoreOffsetSync(ctx context.Context, e *fsm.Event) {
	if err := o.actions.RestoreOffsetSync(ctx, execParamsFromEvent(e).policy); err != nil {
		e.Cancel(err)
	}
}

func (o *RSOrchestrator) onReverse(ctx context.Context, e *fsm.Event) {
	if err := o.actions.Reverse(ctx, o.config, execParamsFromEvent(e).policy); err != nil {
		e.Cancel(err)
	}
}

func (o *RSOrchestrator) onAwaitSettled(ctx context.Context, e *fsm.Event) {
	if err := o.actions.AwaitSettled(ctx, o.config, execParamsFromEvent(e).policy); err != nil {
		e.Cancel(err)
	}
}

func (o *RSOrchestrator) onSwitch(ctx context.Context, e *fsm.Event) {
	if err := o.actions.Switch(ctx, o.config); err != nil {
		e.Cancel(err)
	}
}

func (o *RSOrchestrator) onAwaitMirrors(ctx context.Context, e *fsm.Event) {
	if err := o.actions.AwaitMirrors(ctx, o.config, execParamsFromEvent(e).policy); err != nil {
		e.Cancel(err)
	}
}

// onAbortFence cancels the transition on a failed unfence, so the FSM stays fenced.
func (o *RSOrchestrator) onAbortFence(ctx context.Context, e *fsm.Event) {
	if err := o.actions.unfenceGateway(ctx, o.config); err != nil {
		e.Cancel(err)
	}
}
