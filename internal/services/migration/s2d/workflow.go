package s2d

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
)

// ErrConvertUnconfirmed marks a convert whose dynamic route reached the Gateway CR but was not confirmed. It is
// s2d's own: the shared migrun sentinels mean something else (ErrSwitchUnconfirmed warns with no rollback,
// ErrFenceUnconfirmed names a fence), and re-meaning one would change every FSM.
var ErrConvertUnconfirmed = errors.New("the dynamic route reached the Gateway CR but was not confirmed")

// S2DActions holds the business logic behind each transition.
type S2DActions struct {
	reporter *reporter

	// gw applies and confirms every gateway patch, and owns the bookkeeping that needs, including whether
	// the gateway changed under kcp since the plan.
	gw *gateway.Transitioner

	// groupsMove is true once Initialize has taken a plan that moves consumer groups (coordination on the
	// destination): the run fences the static route before it converts.
	groupsMove bool

	// verifyFence and syncOffsets are the verify_fence and sync_offsets steps of a run that moves groups. nil
	// until an Option wires them; a run that moves groups refuses to start without both.
	verifyFence stepFunc
	syncOffsets stepFunc
}

// stepFunc is one step of a run that moves consumer groups, run against the run's config.
type stepFunc func(ctx context.Context, config *migrun.MigrationConfig) error

// Option configures S2DActions at construction.
type Option func(*S2DActions)

// NewS2DActions creates the conversion's actions over gatewayTransitioner, configured by opts.
func NewS2DActions(gatewayTransitioner gateway.TransitionerFactory, opts ...Option) *S2DActions {
	a := &S2DActions{reporter: newReporter()}
	// The reporter is read at call time: tests replace a.reporter after construction.
	if gatewayTransitioner != nil {
		a.gw = gatewayTransitioner(func() gateway.Reporter { return a.reporter })
	}
	for _, opt := range opts {
		opt(a)
	}
	return a
}

// validate reports the gateway client a conversion cannot run without.
func (a *S2DActions) validate() error {
	if a.gw == nil || !a.gw.HasClient() {
		return errors.New("the route conversion is missing dependencies: GatewayService")
	}
	return nil
}

// errGroupSyncNotWired is a run that moves consumer groups without its group steps: it must not fence a route it
// cannot finish.
var errGroupSyncNotWired = errors.New("the route conversion is missing dependencies: group sync (verify_fence, sync_offsets)")

// validateGroupSync reports a run that moves groups whose verify_fence or sync_offsets is not wired.
func (a *S2DActions) validateGroupSync() error {
	if a.verifyFence == nil || a.syncOffsets == nil {
		return errGroupSyncNotWired
	}
	return nil
}

// target names the gateway this run drives and the edits it makes; the gateway package derives whatever
// verification needs from them. A run that moves no group has no fence, so the convert change stands as both
// the fence and the switch: the capability probe reads the converted route either way. A run that moves groups
// fences the static route first, and its start route may carry an earlier run's fence (FencedAtStart).
func (a *S2DActions) target(config *migrun.MigrationConfig) gateway.Target {
	if a.groupsMove {
		return gateway.Target{
			Namespace:        config.K8sNamespace,
			Name:             config.InitialCrName,
			StartRouteFenced: config.FencedAtStart,
			GatewayCR:        []byte(config.GatewayYAML),
			Route:            config.Route,
			Fence:            fenceChange(config),
			Switch:           convertChange(config),
			PlanBaseline:     config.PlanBaseline,
		}
	}
	return gateway.Target{
		Namespace:        config.K8sNamespace,
		Name:             config.InitialCrName,
		StartRouteFenced: false,
		GatewayCR:        []byte(config.GatewayYAML),
		Route:            config.Route,
		Fence:            convertChange(config),
		Switch:           convertChange(config),
		PlanBaseline:     config.PlanBaseline,
	}
}

// Initialize runs the initialize transition: it checks the reconcile result is a feasible static-to-dynamic
// conversion with all its artifacts and copies them onto config. A refused or malformed result cancels the
// transition before config is touched. A conversion promotes no topics, so Topics, MigrateTopics and
// AwaitStopped are cleared. A plan that moves groups also needs the fence and rollback artifacts, and carries
// whether an earlier run's fence is up (FencedAtStart).
func (a *S2DActions) Initialize(ctx context.Context, config *migrun.MigrationConfig, res *migplan.Result) error {
	if res == nil {
		return errors.New("no reconcile result to initialize the route conversion from")
	}
	if res.Refused {
		return fmt.Errorf("reconcile plan refused:\n%s", strings.Join(res.Reasons, "\n"))
	}
	if res.Mode != reconcile.ModeConvertToDynamic {
		return fmt.Errorf("the s2d state machine runs a static-to-dynamic route conversion only; reconcile planned mode %q", res.Mode)
	}
	required := map[string]string{
		"route name": res.Route,
		"gateway CR": res.GatewayYAML,
		"switch":     res.SwitchoverYAML,
		"restore":    res.RestoreRouteYAML,
	}
	if res.GroupsMove {
		required["fence"] = res.FenceYAML
		required["rollback"] = res.RollbackFenceYAML
	}
	var missing []string
	for name, v := range required {
		if v == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("reconcile planned a route conversion without its %s artifact(s)", strings.Join(missing, ", "))
	}

	config.Topics, config.MigrateTopics, config.AwaitStopped = nil, nil, nil
	config.Route = res.Route
	config.PlanBaseline = res.PlanBaseline
	config.GatewayYAML = res.GatewayYAML
	config.SwitchoverYAML = res.SwitchoverYAML
	config.RestoreRouteYAML = res.RestoreRouteYAML
	if res.GroupsMove {
		config.FenceYAML = res.FenceYAML
		config.RollbackFenceYAML = res.RollbackFenceYAML
		config.RollbackAllowed = res.RollbackAllowed
		config.FencedAtStart = res.FencedAtStart
	}
	a.groupsMove = res.GroupsMove

	a.reporter.Success("Route conversion initialized for route %s", res.Route)
	return nil
}

// Fence runs the fence transition of a run that moves groups: it sets kcp's route-level fence on the static
// route (reconcile's fence artifact) and confirms the change took effect on the gateway. It is applied on every
// run: when an earlier run's fence is already up (FencedAtStart) the patch sets the same fence, a no-op in
// effect. Once the patch has reached the cluster every failure is marked migrun.ErrFenceUnconfirmed: the fence is
// live and may hold client traffic, so the orchestrator removes it.
func (a *S2DActions) Fence(ctx context.Context, config *migrun.MigrationConfig) error {
	res := a.gw.Apply(ctx, a.target(config), gateway.Transition{
		Step:    "fence",
		Label:   "fence",
		Change:  fenceChange(config),
		What:    "fenced gateway CR",
		Applied: "Fenced gateway CR applied (every topic on the route blocked)",
	})
	if err := res.ErrMarkedWith(migrun.ErrFenceUnconfirmed); err != nil {
		return err
	}
	a.reporter.Success("Gateway fenced and ready")
	return nil
}

// runGroupStep runs verify_fence or sync_offsets (step) of a run that moves groups. Execute refuses such a run
// before any step when either is unwired; the nil check guards a direct FSM event.
func runGroupStep(ctx context.Context, config *migrun.MigrationConfig, step stepFunc) error {
	if step == nil {
		return errGroupSyncNotWired
	}
	return step(ctx, config)
}

// unfenceGateway replaces the route with reconcile's rollback target (the start-of-run static route without a
// fence) and confirms it. Called by onAbortFence and by handleStepFailure's direct paths. It works whether or not
// this process fenced: a run can reach a rollback with only an earlier run's fence up.
func (a *S2DActions) unfenceGateway(ctx context.Context, config *migrun.MigrationConfig) error {
	return a.gw.Apply(ctx, a.target(config), gateway.Transition{
		Step:          "unfence",
		Label:         "unfence",
		Change:        unfenceChange(config),
		RestoresStart: true,
		What:          "unfenced gateway CR",
		Applied:       "Unfenced gateway CR applied",
	}).Err
}

// Convert runs the convert transition. It first confirms nobody changed the gateway since the plan: the patch
// is a whole-route replace computed from the planned CR, so a CR changed since must not be overwritten. Then it
// replaces the route with reconcile's canonical dynamic route and confirms it took effect on the gateway. Once
// the patch has reached the cluster every failure is marked ErrConvertUnconfirmed: the dynamic route may be
// live, so the orchestrator restores the static one.
func (a *S2DActions) Convert(ctx context.Context, config *migrun.MigrationConfig) error {
	target := a.target(config)
	if err := a.gw.VerifyUnchangedSincePlan(ctx, target, "convert"); err != nil {
		return err
	}
	res := a.gw.Apply(ctx, target, gateway.Transition{
		Step:    "convert",
		Label:   "convert",
		Change:  convertChange(config),
		What:    "dynamic route gateway CR",
		Applied: "Dynamic route applied",
	})
	if err := res.ErrMarkedWith(ErrConvertUnconfirmed); err != nil {
		return err
	}
	a.reporter.Success("Route converted to dynamic — every topic still routes to the source")
	return nil
}

// restoreStaticRoute replaces the route with reconcile's start-of-run static route and confirms it. Called by
// handleStepFailure after an unconfirmed convert.
func (a *S2DActions) restoreStaticRoute(ctx context.Context, config *migrun.MigrationConfig) error {
	return a.gw.Apply(ctx, a.target(config), gateway.Transition{
		Step:          "restore",
		Label:         "restore",
		Change:        restoreChange(config),
		RestoresStart: true,
		What:          "static route gateway CR",
		Applied:       "Static route applied",
	}).Err
}
