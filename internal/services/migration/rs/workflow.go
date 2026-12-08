package rs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/confluentinc/kcp/internal/tracing"
)

const defaultPollInterval = 2 * time.Second

// defaultMirrorWatchTimeout bounds the unfenced wait for the mirrors back. It runs after clients are switched, so
// it costs no downtime; it is generous so that it never trips on a healthy link (hundreds of topics settle in
// about a minute), and bounded so that a link that cannot mirror back does not leave kcp waiting forever.
const defaultMirrorWatchTimeout = 10 * time.Minute

// Policy is the reversible migration's execute-time policies.
type Policy struct {
	// LagThreshold is the most a topic's mirror lag, summed over its partitions, may be before the fence.
	LagThreshold int
	// ReverseBatchSize caps the topics per reverse-and-start request; 0 sends every topic in one request.
	ReverseBatchSize int
	// PollInterval is the lag and settle poll interval; 0 means 2s.
	PollInterval time.Duration
	// MirrorWatchTimeout bounds the unfenced wait for the mirrors back; 0 means defaultMirrorWatchTimeout. Not
	// a manifest policy: tests shorten it.
	MirrorWatchTimeout time.Duration
	// OffsetSyncConfirmTimeout bounds the read-back after pausing consumer offset sync; 0 means
	// defaultOffsetSyncConfirmTimeout.
	OffsetSyncConfirmTimeout time.Duration
	// OffsetCatchUpTimeout bounds the wait for the side entered to hold every committed offset kcp copies; 0 means
	// defaultOffsetCatchUpTimeout.
	OffsetCatchUpTimeout time.Duration
	// Workers is the number of offset-fetch and offset-commit workers; 0 means manifest.DefaultOffsetSyncConcurrency.
	Workers int
}

func (p Policy) interval() time.Duration {
	if p.PollInterval <= 0 {
		return defaultPollInterval
	}
	return p.PollInterval
}

func (p Policy) mirrorWatchTimeout() time.Duration {
	if p.MirrorWatchTimeout <= 0 {
		return defaultMirrorWatchTimeout
	}
	return p.MirrorWatchTimeout
}

// LinkClient is what the state machine calls on one cluster's copy of the bidirectional link.
type LinkClient interface {
	ReverseAndStartMirrorTopics(ctx context.Context, cfg clusterlink.Config, topics []string, opts ...clusterlink.ReverseOption) (*clusterlink.ReverseMirrorTopicsResponse, error)
	ListMirrorTopics(ctx context.Context, cfg clusterlink.Config) ([]clusterlink.MirrorTopic, error)
	ListConfigs(ctx context.Context, cfg clusterlink.Config) (map[string]string, error)
	AlterConfigs(ctx context.Context, cfg clusterlink.Config, alterations []clusterlink.ConfigAlteration) error
}

var _ LinkClient = (*clusterlink.ConfluentCloudService)(nil)

// LinkCopy is one cluster's copy of the link: the client and the config addressing it.
type LinkCopy struct {
	Client LinkClient
	Config clusterlink.Config
}

// PlanGatherer re-gathers every fact and reconciles the reversible plan afresh.
type PlanGatherer func(ctx context.Context) (*reconcile.Plan, error)

// UnfenceChecker reads afresh whether topics are settled writable on onto, the side an unfence would point the
// route at.
type UnfenceChecker func(ctx context.Context, onto reconcile.Side, topics []string) (reconcile.Report, error)

// SettledChecker reads afresh whether topics are settled on onto and returns those that are not. It does not
// refuse over mirrors outside topics, so it can judge one batch while later batches are still mirrors.
type SettledChecker func(ctx context.Context, onto reconcile.Side, topics []string) (reconcile.Report, []string, error)

// Dependencies is everything the state machine reads or writes besides the gateway. The command layer builds it
// from the manifest; tests pass fakes.
type Dependencies struct {
	Input reconcile.ReversibleInput
	// Gather re-reads the whole plan behind the fence (verify_fence).
	Gather PlanGatherer
	// ReadyToUnfence runs before every unfence, the switch's included.
	ReadyToUnfence UnfenceChecker
	// Settled is polled, fenced, until a reversal leaves every topic writable on the writable side.
	Settled SettledChecker
	// MirrorsActive is polled, unfenced, until the other side is an ACTIVE mirror of every topic.
	MirrorsActive          SettledChecker
	SourceLink, TargetLink LinkCopy
	// SourceGroups and TargetGroups are each cluster's consumer-group reads and writes; required only when kcp
	// copies offsets.
	SourceGroups, TargetGroups GroupSide
	// Out receives a verify_fence refusal, rendered as --dry-run renders a report; os.Stdout when nil.
	Out io.Writer
}

// Link returns side s's copy of the link.
func (d Dependencies) Link(s reconcile.Side) LinkCopy {
	if s == reconcile.SideSource {
		return d.SourceLink
	}
	return d.TargetLink
}

func (d Dependencies) missing() []string {
	var missing []string
	if d.Input.Route == "" {
		missing = append(missing, "Input.Route")
	}
	if d.Gather == nil {
		missing = append(missing, "Gather")
	}
	if d.ReadyToUnfence == nil {
		missing = append(missing, "ReadyToUnfence")
	}
	if d.Settled == nil {
		missing = append(missing, "Settled")
	}
	if d.MirrorsActive == nil {
		missing = append(missing, "MirrorsActive")
	}
	for _, l := range []struct {
		name string
		link LinkCopy
	}{{"SourceLink", d.SourceLink}, {"TargetLink", d.TargetLink}} {
		if l.link.Client == nil {
			missing = append(missing, l.name+".Client")
		}
		if c := l.link.Config; c.RestEndpoint == "" || c.ClusterID == "" || c.LinkName == "" {
			missing = append(missing, l.name+".Config")
		}
	}
	if d.Input.OffsetSync != nil {
		for _, g := range []struct {
			name string
			side GroupSide
		}{{"SourceGroups", d.SourceGroups}, {"TargetGroups", d.TargetGroups}} {
			if g.side.Fetchers == nil || g.side.Committers == nil || g.side.Topics == nil || g.side.HighWaterMarks == nil {
				missing = append(missing, g.name)
			}
		}
	}
	return missing
}

// RSActions holds the business logic behind each transition.
type RSActions struct {
	reporter *reporter
	deps     Dependencies

	// gw applies and confirms every gateway patch, and owns the bookkeeping that needs, including whether
	// the gateway changed under kcp since the plan.
	gw *gateway.Transitioner

	reversal reconcile.Reversal

	// reverseSubmitted is set before the first reverse-and-start request is sent, so a request whose answer
	// is lost still counts.
	reverseSubmitted bool

	// copyGroups is the in-scope groups of verify_fence's fresh plan: the groups copy_offsets copies.
	copyGroups []string
}

// NewRSActions creates the reversible migration's actions over gatewayTransitioner and deps. A nil deps.Out
// is os.Stdout.
func NewRSActions(gatewayTransitioner gateway.TransitionerFactory, deps Dependencies) *RSActions {
	if deps.Out == nil {
		deps.Out = os.Stdout
	}
	a := &RSActions{reporter: newReporter(), deps: deps}
	// The reporter is read at call time: tests replace a.reporter after construction.
	if gatewayTransitioner != nil {
		a.gw = gatewayTransitioner(func() gateway.Reporter { return a.reporter })
	}
	return a
}

func (a *RSActions) validate() error {
	missing := a.deps.missing()
	if a.gw == nil || !a.gw.HasClient() {
		missing = append(missing, "GatewayService")
	}
	if len(missing) > 0 {
		return fmt.Errorf("the reversible static migration is missing dependencies: %s", strings.Join(missing, ", "))
	}
	return nil
}

func (a *RSActions) target(config *migrun.MigrationConfig) gateway.Target {
	return gateway.Target{
		Namespace:        config.K8sNamespace,
		Name:             config.InitialCrName,
		StartRouteFenced: config.FencedAtStart,
		GatewayCR:        []byte(config.GatewayYAML),
		Route:            config.Route,
		Fence:            fenceChange(config),
		Switch:           switchChange(config),
		PlanBaseline:     config.PlanBaseline,
	}
}

// Initialize checks the reconcile result is a feasible reversible static plan with all its artifacts and copies
// it onto config and the actions. A refused or malformed result fails before config is touched. Topics is
// cleared: the reversal's own lists say what each step acts on.
func (a *RSActions) Initialize(_ context.Context, config *migrun.MigrationConfig, res *migplan.Result) error {
	if res == nil {
		return errors.New("no reconcile result to initialize the reversible static migration from")
	}
	if res.Refused {
		return fmt.Errorf("reconcile plan refused:\n%s", strings.Join(res.Reasons, "\n"))
	}
	if res.Mode != reconcile.ModeReversibleStatic {
		return fmt.Errorf("the rs state machine runs a reversible static migration only; reconcile planned mode %q", res.Mode)
	}
	if res.Reversal == nil {
		return errors.New("reconcile planned a reversible static migration without its reversal")
	}
	if res.Reversal.RestoreOnly() {
		a.reversal = *res.Reversal
		a.reporter.Success("Reversible static migration initialized: only consumer offset sync is left to restore")
		return nil
	}
	var missing []string
	for name, v := range map[string]string{
		"route name": res.Route,
		"gateway CR": res.GatewayYAML,
		"fence":      res.FenceYAML,
		"switch":     res.SwitchoverYAML,
		"rollback":   res.RollbackFenceYAML,
	} {
		if v == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("reconcile planned a reversible static migration without its %s artifact(s)", strings.Join(missing, ", "))
	}

	config.Topics = nil
	config.Route = res.Route
	config.PlanBaseline = res.PlanBaseline
	config.GatewayYAML = res.GatewayYAML
	config.FenceYAML = res.FenceYAML
	config.SwitchoverYAML = res.SwitchoverYAML
	config.RollbackFenceYAML = res.RollbackFenceYAML
	config.RollbackAllowed = res.RollbackAllowed
	config.FencedAtStart = res.FencedAtStart
	config.MigrateTopics = res.MigrateTopics
	config.AwaitStopped = res.AwaitStopped
	a.reversal = *res.Reversal

	a.reporter.Success("Reversible static migration initialized for route %s: writable on %s (%s)",
		res.Route, a.reversal.Sides.WritableDomain, a.reversal.Sides.Writable)
	return nil
}

// Fence sets kcp's fence on the route and confirms it, unless the route already carried it at the start. A
// patch that may have landed unconfirmed is marked migrun.ErrFenceUnconfirmed.
func (a *RSActions) Fence(ctx context.Context, config *migrun.MigrationConfig) error {
	if config.FencedAtStart {
		tracing.MarkSkipped(ctx, "fenced_at_start")
		a.reporter.Detail("Route already carries kcp's fence from an earlier run")
		return nil
	}
	return a.gw.Apply(ctx, a.target(config), gateway.Transition{
		Step:    "fence",
		Label:   "fence",
		Change:  fenceChange(config),
		What:    "fenced gateway CR",
		Applied: "Fenced gateway CR applied (every topic on the route blocked)",
	}).ErrMarkedWith(migrun.ErrFenceUnconfirmed)
}

// ErrUnfencePastLine is returned by an unfence once the run submitted a reverse-and-start.
var ErrUnfencePastLine = errors.New("reverse-and-start was submitted, so kcp does not unfence onto the bound side")

// ErrNotReadyToUnfence is returned, with no patch sent, when the unfence check refuses or cannot read the topics:
// unfencing could send clients to topics that are not writable on the cluster the route would point at.
var ErrNotReadyToUnfence = errors.New("the topics are not confirmed settled writable on the cluster the route would point at")

// checkReadyToUnfence reads afresh whether every topic the run moves is settled writable on onto.
func (a *RSActions) checkReadyToUnfence(ctx context.Context, c *migrun.MigrationConfig, onto reconcile.Side) error {
	label := a.deps.Input.ClusterLabel(onto)
	report, err := a.deps.ReadyToUnfence(ctx, onto, c.MigrateTopics)
	if err != nil {
		return fmt.Errorf("%w, %s: reading the topics failed: %w", ErrNotReadyToUnfence, label, err)
	}
	if report.Refused() {
		return fmt.Errorf("%w, %s:\n%s", ErrNotReadyToUnfence, label, strings.Join(failedChecks(report), "\n"))
	}
	return nil
}

// Switch points the route at the writable side and takes the fence out in one change, once the gateway is
// confirmed unchanged since the plan and every topic is settled writable there. A patch that may have landed
// unconfirmed is marked migrun.ErrSwitchUnconfirmed.
func (a *RSActions) Switch(ctx context.Context, c *migrun.MigrationConfig) error {
	target := a.target(c)
	if err := a.gw.VerifyUnchangedSincePlan(ctx, target, "switch"); err != nil {
		return err
	}
	if err := a.checkReadyToUnfence(ctx, c, a.reversal.Sides.Writable); err != nil {
		return err
	}
	return a.gw.Apply(ctx, target, gateway.Transition{
		Step:    "switchover",
		Label:   "switch",
		Change:  switchChange(c),
		What:    "switchover gateway CR",
		Applied: "Route switched to " + a.reversal.Sides.WritableDomain + " and fence removed",
	}).ErrMarkedWith(migrun.ErrSwitchUnconfirmed)
}

// unfenceGateway is the rollback: it puts the start-of-run route back, without the fence, once every topic is
// settled writable on the side the route is bound to.
func (a *RSActions) unfenceGateway(ctx context.Context, c *migrun.MigrationConfig) error {
	// A submitted reverse-and-start whose answer was lost can still land after the check below reads the
	// rows as they were, so the check alone can't make unfencing onto the bound side safe past the line.
	if a.reverseSubmitted {
		return ErrUnfencePastLine
	}
	if err := a.checkReadyToUnfence(ctx, c, a.reversal.Sides.Bound); err != nil {
		return err
	}
	return a.gw.Apply(ctx, a.target(c), gateway.Transition{
		Step:          "unfence",
		Label:         "unfence",
		Change:        unfenceChange(c),
		RestoresStart: true,
		What:          "unfenced gateway CR",
		Applied:       "Unfenced gateway CR applied",
	}).Err
}
