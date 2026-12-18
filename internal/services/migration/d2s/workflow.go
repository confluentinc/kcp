package d2s

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/groupoffsets"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/groupsync"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/confluentinc/kcp/internal/services/offset"
)

// ErrDirectSwitchUnconfirmed marks a direct switch (one that moves no group) whose static route reached the
// Gateway CR but was not confirmed. The orchestrator restores the dynamic route on it. It is d2s's own, not
// migrun.ErrSwitchUnconfirmed, which means warn with no rollback in every FSM.
var ErrDirectSwitchUnconfirmed = errors.New("the static route reached the Gateway CR but was not confirmed")

// Policy is the conversion's execute-time policies; Workers is already resolved to its default.
type Policy struct {
	// DetectUnroutedCommitsDuration is the gap between verify_fence's two snapshots; 0 skips the check.
	DetectUnroutedCommitsDuration time.Duration
	// Workers is the number of offset-fetch and offset-commit workers, each with its own client.
	Workers int
}

// FactsGatherer reads a conversion's facts after the fence: migplan.GatherConvertFacts over this run's
// providers.
type FactsGatherer func(ctx context.Context) (*migplan.ConvertFacts, error)

// GroupStateLister lists the destination's consumer groups with their states, strictly (every broker).
type GroupStateLister = groupsync.GroupStateLister

// Dependencies is everything verify_fence and sync_offsets read or write besides the gateway. The command
// layer builds it from the manifest; tests pass fakes.
type Dependencies struct {
	// Input is the reconcile input (spec.route) the route preconditions are re-run against after the fence.
	Input reconcile.ReconcileInput
	// Gather reads the post-fence facts (verify_fence step 1).
	Gather FactsGatherer
	// SourceGroups lists every source group, strictly, for both snapshots.
	SourceGroups groupoffsets.GroupLister
	// DestinationGroups lists the destination's groups for the second split-brain check.
	DestinationGroups GroupStateLister
	// Fetchers builds one source offset fetcher per worker.
	Fetchers groupoffsets.FetcherFactory
	// Wait waits out the detection window; groupoffsets.Sleep when nil.
	Wait groupoffsets.WaitFunc
	// DestinationTopics lists the destination's non-internal topics afresh, before the high-water-mark sweep.
	DestinationTopics groupoffsets.TopicLister
	// HighWaterMarks sweeps the destination's high-water marks. Its client must never auto-create a topic.
	HighWaterMarks offset.Provider
	// Committers builds one destination committer per worker.
	Committers groupoffsets.CommitterFactory
	// Out receives a verify_fence refusal, rendered as --dry-run renders a report; os.Stdout when nil.
	Out io.Writer
}

// groupsync is the part of d.Dependencies the shared verify and sync read.
func (d Dependencies) groupsync() groupsync.Dependencies {
	return groupsync.Dependencies{
		SourceGroups:      d.SourceGroups,
		DestinationGroups: d.DestinationGroups,
		Fetchers:          d.Fetchers,
		Wait:              d.Wait,
		DestinationTopics: d.DestinationTopics,
		HighWaterMarks:    d.HighWaterMarks,
		Committers:        d.Committers,
	}
}

// groupsync is p as the shared verify and sync read it.
func (p Policy) groupsync() groupsync.Policy {
	return groupsync.Policy{DetectUnroutedCommitsDuration: p.DetectUnroutedCommitsDuration, Workers: p.Workers}
}

// groupsyncReporter adapts the conversion's reporter to groupsync.Reporter, whose Warn is the reporter's
// unexported warn.
type groupsyncReporter struct{ *reporter }

func (r groupsyncReporter) Warn(format string, a ...any) { r.warn(format, a...) }

// missing names the unset Dependencies fields a conversion cannot run without.
func (d Dependencies) missing() []string {
	var missing []string
	if d.Input.Route == "" {
		missing = append(missing, "Input.Route")
	}
	if d.Gather == nil {
		missing = append(missing, "Gather")
	}
	if d.SourceGroups == nil {
		missing = append(missing, "SourceGroups")
	}
	if d.DestinationGroups == nil {
		missing = append(missing, "DestinationGroups")
	}
	if d.Fetchers == nil {
		missing = append(missing, "Fetchers")
	}
	if d.DestinationTopics == nil {
		missing = append(missing, "DestinationTopics")
	}
	if d.HighWaterMarks == nil {
		missing = append(missing, "HighWaterMarks")
	}
	if d.Committers == nil {
		missing = append(missing, "Committers")
	}
	return missing
}

// missingDependenciesError is nil for an empty list, else the conversion's missing-dependencies error.
func missingDependenciesError(missing []string) error {
	if len(missing) > 0 {
		return fmt.Errorf("the route conversion is missing dependencies: %s", strings.Join(missing, ", "))
	}
	return nil
}

// validate reports the Dependencies and the gateway client a conversion cannot run without.
func (a *D2SActions) validate() error {
	missing := a.deps.missing()
	if a.gw == nil || !a.gw.HasClient() {
		missing = append(missing, "GatewayService")
	}
	return missingDependenciesError(missing)
}

// D2SActions holds the business logic behind each transition.
type D2SActions struct {
	reporter *reporter
	deps     Dependencies

	// gw applies and confirms every gateway patch, and owns the bookkeeping that needs, including whether
	// the gateway changed under kcp since the plan.
	gw *gateway.Transitioner

	// direct is true once Initialize has taken a plan that moves no group: the switch is the run's only
	// gateway write, and an unconfirmed one is marked ErrDirectSwitchUnconfirmed.
	direct bool

	// handoff is verify_fence's last snapshot (2, or 1 when the direct-commit check is skipped),
	// restricted to the in-scope groups, for sync_offsets in the same run. nil until verify_fence
	// passes in this process; sync_offsets never reads the source itself.
	handoff groupoffsets.Snapshot
}

// NewD2SActions creates the conversion's actions over gatewayTransitioner and deps.
func NewD2SActions(gatewayTransitioner gateway.TransitionerFactory, deps Dependencies) *D2SActions {
	if deps.Wait == nil {
		deps.Wait = groupoffsets.Sleep
	}
	if deps.Out == nil {
		deps.Out = os.Stdout
	}
	a := &D2SActions{reporter: newReporter(), deps: deps}
	// The reporter is read at call time: tests replace a.reporter after construction.
	if gatewayTransitioner != nil {
		a.gw = gatewayTransitioner(func() gateway.Reporter { return a.reporter })
	}
	return a
}

// target names the gateway this run drives and the fence and switch edits it
// makes; the gateway package derives whatever verification needs from them. A
// direct run has no fence, so its switch stands in the fence's place, as s2d's
// convert does.
func (a *D2SActions) target(config *migrun.MigrationConfig) gateway.Target {
	fence := fenceChange(config)
	if a.direct {
		fence = switchChange(config)
	}
	return gateway.Target{
		Namespace:        config.K8sNamespace,
		Name:             config.InitialCrName,
		StartRouteFenced: config.FencedAtStart,
		GatewayCR:        []byte(config.GatewayYAML),
		Route:            config.Route,
		Fence:            fence,
		Switch:           switchChange(config),
		PlanBaseline:     config.PlanBaseline,
	}
}

// Initialize runs the initialize transition: it checks the reconcile result is a feasible conversion with all
// its artifacts and copies them onto config. A refused or malformed result cancels the transition before
// config is touched. A conversion promotes no topics, so Topics, MigrateTopics and AwaitStopped are cleared.
// A plan that moves groups needs the fence and rollback artifacts; one that moves no group (direct) has
// neither and needs the whole-route restore instead.
func (a *D2SActions) Initialize(ctx context.Context, config *migrun.MigrationConfig, res *migplan.Result) error {
	if res == nil {
		return errors.New("no reconcile result to initialize the route conversion from")
	}
	if res.Refused {
		return fmt.Errorf("reconcile plan refused:\n%s", strings.Join(res.Reasons, "\n"))
	}
	if res.Mode != reconcile.ModeConvertToStatic {
		return fmt.Errorf("the d2s state machine runs a route conversion only; reconcile planned mode %q", res.Mode)
	}
	required := map[string]string{
		"route name": res.Route,
		"gateway CR": res.GatewayYAML,
		"switch":     res.SwitchoverYAML,
	}
	if res.GroupsMove {
		required["fence"] = res.FenceYAML
		required["rollback"] = res.RollbackFenceYAML
	} else {
		required["restore"] = res.RestoreRouteYAML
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
	config.FenceYAML = res.FenceYAML
	config.SwitchoverYAML = res.SwitchoverYAML
	config.RollbackFenceYAML = res.RollbackFenceYAML
	config.RestoreRouteYAML = res.RestoreRouteYAML
	config.RollbackAllowed = res.RollbackAllowed
	config.FencedAtStart = res.FencedAtStart
	a.direct = !res.GroupsMove

	a.reporter.Success("Route conversion initialized for route %s", res.Route)
	return nil
}

// Fence runs the fence transition: it sets the route's rules to reconcile's fence artifact (the route's rules
// plus kcp's wildcard convert fence, topicPatterns ['.*']) and confirms the change took effect on the gateway. It is
// applied on every run, as TBM's fence is: when an earlier run's fence is already up the patch sets the same
// rules, a no-op in effect. Once the patch has reached the cluster every failure is marked
// migrun.ErrFenceUnconfirmed: the fenced rules are live and may hold client traffic, so the orchestrator
// removes them.
func (a *D2SActions) Fence(ctx context.Context, config *migrun.MigrationConfig) error {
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

// unfenceGateway sets the route's rules to reconcile's rollback target (the start-of-run rules without kcp's
// convert fence) and confirms it. Called by onAbortFence and by handleStepFailure's direct paths. It works
// whether or not this process fenced, like Fence: a run can reach a rollback without this process having fenced.
func (a *D2SActions) unfenceGateway(ctx context.Context, config *migrun.MigrationConfig) error {
	return a.gw.Apply(ctx, a.target(config), gateway.Transition{
		Step:          "unfence",
		Label:         "unfence",
		Change:        unfenceChange(config),
		RestoresStart: true,
		What:          "unfenced gateway CR",
		Applied:       "Unfenced gateway CR applied",
	}).Err
}

// Switch runs the switch transition: one whole-route replace with reconcile's converted route (singular
// streamingDomain bound to the target, no rules tree, so no fence), confirmed as in force on the gateway. It is the
// only point of no return; a failure keeps the fence (see handleStepFailure). Once the patch has reached the
// cluster every failure is marked ErrSwitchUnconfirmed, mirroring Fence's migrun.ErrFenceUnconfirmed. A direct
// run's switch is switchDirect.
func (a *D2SActions) Switch(ctx context.Context, config *migrun.MigrationConfig) error {
	if a.direct {
		return a.switchDirect(ctx, config)
	}
	res := a.gw.Apply(ctx, a.target(config), gateway.Transition{
		Step:    "switchover",
		Label:   "switch",
		Change:  switchChange(config),
		What:    "switchover gateway CR",
		Applied: "Static route applied",
	})
	if err := res.ErrMarkedWith(migrun.ErrSwitchUnconfirmed); err != nil {
		return err
	}
	a.reporter.Success("Gateway switchover complete — the route is static on its target domain")
	return nil
}

// switchDirect is the switch of a run that moves no group: the same whole-route replace, as the run's only
// gateway write. It first confirms nobody changed the gateway since the plan, since a restore would put back
// the planned route. Once the patch has reached the cluster every failure is marked ErrDirectSwitchUnconfirmed:
// the static route may be live, so the orchestrator restores the dynamic one.
func (a *D2SActions) switchDirect(ctx context.Context, config *migrun.MigrationConfig) error {
	target := a.target(config)
	if err := a.gw.VerifyUnchangedSincePlan(ctx, target, "switchover"); err != nil {
		return err
	}
	res := a.gw.Apply(ctx, target, gateway.Transition{
		Step:    "switchover",
		Label:   "switch",
		Change:  switchChange(config),
		What:    "switchover gateway CR",
		Applied: "Static route applied",
	})
	if err := res.ErrMarkedWith(ErrDirectSwitchUnconfirmed); err != nil {
		return err
	}
	a.reporter.Success("Gateway switchover complete — the route is static on its target domain")
	return nil
}

// restoreDynamicRoute replaces the route with reconcile's start-of-run dynamic route and confirms it. Called by
// the orchestrator after an unconfirmed direct switch.
func (a *D2SActions) restoreDynamicRoute(ctx context.Context, config *migrun.MigrationConfig) error {
	return a.gw.Apply(ctx, a.target(config), gateway.Transition{
		Step:          "restore",
		Label:         "restore",
		Change:        restoreDynamicChange(config),
		RestoresStart: true,
		What:          "dynamic route gateway CR",
		Applied:       "Dynamic route applied",
	}).Err
}
