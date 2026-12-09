package s2d

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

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

// canonicalWorkflow is the ordered list of forward transitions Execute walks.
var canonicalWorkflow = []WorkflowStep{
	{EventInitialize, "initializing route conversion", StateUninitialized, StateInitialized},
	{EventConvert, "converting route to dynamic", StateInitialized, StateConverted},
}

// stepHeaders is the banner Execute prints as it starts each step.
var stepHeaders = map[string]string{
	EventInitialize: "Initializing route conversion...",
	EventConvert:    "Converting route to dynamic...",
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
}

// NewS2DOrchestrator creates the orchestrator. The FSM always starts at uninitialized: there is nothing to
// resume from, and every step re-derives its precondition from live state.
func NewS2DOrchestrator(config *migrun.MigrationConfig, actions *S2DActions) *S2DOrchestrator {
	o := &S2DOrchestrator{config: config, actions: actions, reporter: actions.reporter}

	events := make(fsm.Events, 0, len(canonicalWorkflow))
	for _, step := range canonicalWorkflow {
		events = append(events, fsm.EventDesc{Name: step.Event, Src: []string{step.FromState}, Dst: step.ToState})
	}

	o.fsm = fsm.NewFSM(StateUninitialized, events, fsm.Callbacks{
		"before_event":              o.beforeEventCallback,
		"after_event":               o.afterEventCallback,
		"enter_state":               o.enterStateCallback,
		"leave_state":               o.leaveStateCallback,
		"before_" + EventInitialize: o.onInitialize,
		"before_" + EventConvert:    o.onConvert,
	})
	return o
}

// Execute runs the whole conversion from uninitialized. res is the reconcile result the caller computed live
// for this manifest.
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
	// A cancellable child context, so the test-only kill point can interrupt the run after a chosen
	// checkpoint with a real cancellation (inert unless killpoint.EnvVar is set).
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	params := ExecutionParams{ReconcileResult: res}
	for _, step := range canonicalWorkflow {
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

// handleStepFailure maps a failed step to its compensation. The FSM stays where the failed step left it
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

func (o *S2DOrchestrator) onConvert(ctx context.Context, e *fsm.Event) {
	if err := o.actions.Convert(ctx, o.config); err != nil {
		e.Cancel(err)
	}
}
