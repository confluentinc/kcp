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
}

// NewS2DActions creates the conversion's actions over gatewayTransitioner.
func NewS2DActions(gatewayTransitioner gateway.TransitionerFactory) *S2DActions {
	a := &S2DActions{reporter: newReporter()}
	// The reporter is read at call time: tests replace a.reporter after construction.
	if gatewayTransitioner != nil {
		a.gw = gatewayTransitioner(func() gateway.Reporter { return a.reporter })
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

// target names the gateway this run drives and the edits it makes; the gateway package derives whatever
// verification needs from them. s2d has no fence, so the convert change stands as both the fence and the switch:
// the capability probe reads the converted route either way.
func (a *S2DActions) target(config *migrun.MigrationConfig) gateway.Target {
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
// AwaitStopped are cleared.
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
	var missing []string
	for name, v := range map[string]string{
		"route name": res.Route,
		"gateway CR": res.GatewayYAML,
		"switch":     res.SwitchoverYAML,
		"restore":    res.RestoreRouteYAML,
	} {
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

	a.reporter.Success("Route conversion initialized for route %s", res.Route)
	return nil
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
		Applied:       "Static route restored",
	}).Err
}
