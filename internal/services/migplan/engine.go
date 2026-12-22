package migplan

import (
	"context"
	"fmt"
	"io"

	"go.opentelemetry.io/otel/attribute"

	"github.com/confluentinc/kcp/internal/services/groupoffsets"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/tracing"
)

// SecretExistenceChecker reports which of a list of Kubernetes Secret names
// don't exist in its namespace. Namespace is bound at construction (mirrors
// GatewayLive/ClusterLinkStatus's shape), not passed per-call — the static
// route strategy's one live-I/O precondition: does every secret the
// switchover target's own staged auth block references actually exist. Not
// a CR-scanning interface — the caller (engine.go) resolves which names to
// check via reconcile.ResolveStagedSecretNames and passes exactly those.
//
// skipReason is non-empty when the check could not run at all (a permission
// denial, not a missing secret) — see MissingSecrets' own doc comment for
// why this must never be conflated with err.
type SecretExistenceChecker interface {
	MissingSecrets(ctx context.Context, names []string) (missing []string, skipReason string, err error)
}

// ReconciliationEngine is the I/O layer: it holds the five provider seams,
// performs the live reads, and hands plain data to the pure core.
type ReconciliationEngine struct {
	gateway GatewayConfigSource
	source  TopicLister
	target  TopicLister
	link    LinkStatusProvider
	secrets SecretExistenceChecker

	// sourceGroups/targetGroups are set by WithGroupListers; only a route
	// conversion reads them.
	sourceGroups GroupLister
	targetGroups GroupLister

	// groupFactory builds group listers on demand; only a dynamic-route run
	// that finds its route destination-coordinated calls it.
	groupFactory GroupListerFactory
}

// GroupListerFactory builds the source and destination consumer-group listers
// on demand, with a closer for both. An error means the credentials or
// connections are unavailable.
type GroupListerFactory func() (source, target GroupLister, closer io.Closer, err error)

// WithGroupListerFactory supplies group listers built lazily, so a run that
// never needs them (a source-coordinated or static migration) opens no
// consumer-group connection. Listers set by WithGroupListers take precedence.
func (e *ReconciliationEngine) WithGroupListerFactory(f GroupListerFactory) *ReconciliationEngine {
	e.groupFactory = f
	return e
}

func NewReconciliationEngine(gateway GatewayConfigSource, source, target TopicLister, link LinkStatusProvider, secrets SecretExistenceChecker) *ReconciliationEngine {
	return &ReconciliationEngine{gateway: gateway, source: source, target: target, link: link, secrets: secrets}
}

// WithGroupListers adds the consumer-group listers a route conversion needs for
// its split-brain check. A topic migration never calls them.
func (e *ReconciliationEngine) WithGroupListers(source, target GroupLister) *ReconciliationEngine {
	e.sourceGroups, e.targetGroups = source, target
	return e
}

// Run gathers the live inputs and reconciles. A provider read failure is
// returned as an error; a feasibility refusal is carried in the *Plan's Report
// (with Artifacts nil), not as an error. The secrets provider is only
// consulted for a declared static migration on a static-mode route — a dynamic-route migration has no
// redundant-auth concept, so no live secret lookup is made for one.
// A route conversion (in.Type is TypeDynamicToStatic) reads its facts through
// GatherConvertFacts, lists the source groups and fetches the topics they have
// committed on, and reconciles through reconcile.ReconcileConvert; the secrets
// provider is not consulted for it.
func (e *ReconciliationEngine) Run(ctx context.Context, in reconcile.ReconcileInput) (*reconcile.Plan, error) {
	if in.Type == reconcile.TypeDynamicToStatic {
		return e.runConvert(ctx, in)
	}
	if in.Type == reconcile.TypeStaticToDynamic {
		return e.runStaticToDynamic(ctx, in)
	}

	gw, err := e.gateway.Load(ctx)
	if err != nil {
		return nil, fmt.Errorf("loading gateway config: %w", err)
	}
	src, err := e.source.ListTopics(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing source topics: %w", err)
	}
	tgt, err := e.target.ListTopics(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing target topics: %w", err)
	}
	link, err := e.link.LinkStatus(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading cluster-link status: %w", err)
	}

	// Cluster identities, to verify the clusters we read are the real source/dest.
	srcID, err := e.source.ClusterID(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading source cluster id: %w", err)
	}
	tgtID, err := e.target.ClusterID(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading target cluster id: %w", err)
	}
	ids := reconcile.ClusterIDs{Source: srcID, Target: tgtID, LinkSource: link.SourceClusterID}

	var missingSecrets []string
	var secretCheckSkipped string
	if in.Type == reconcile.TypeStatic && gw != nil && gw.Route != nil && gw.Route.Mode == reconcile.RouteModeStatic {
		if names := reconcile.ResolveStagedSecretNames(gw, in.TargetDomain); len(names) > 0 {
			missingSecrets, secretCheckSkipped, err = e.secrets.MissingSecrets(ctx, names)
			if err != nil {
				return nil, fmt.Errorf("checking staged auth secrets: %w", err)
			}
		}
	}

	plan := reconcile.Reconcile(in, gw, src, tgt, link.Mirrors, link.Facts(), ids, missingSecrets, secretCheckSkipped)
	if in.Type == reconcile.TypeDynamic {
		e.addDestinationGroupWarnings(ctx, plan, link.LinkMirrors)
	}
	// A permission denial is a skip, not a precondition failure — surfaced as
	// a warning (never blocking) rather than folded into missingSecrets,
	// which would otherwise read as "these specific secrets don't exist"
	// when the truth is "we couldn't check at all". See
	// SecretExistenceChecker's own doc comment for why this distinction
	// matters. Reconcile also threads secretCheckSkipped into the "staged
	// auth secrets exist" precondition itself (Skipped: true), so the
	// rendered report never shows a green [OK] for a check that never ran —
	// this warning and that precondition are two views of the same fact,
	// not a contradiction.
	if secretCheckSkipped != "" {
		plan.Report.Warnings = append(plan.Report.Warnings, secretCheckSkipped)
	}
	// Carry the CR the plan was computed against. The run's gateway patches are
	// probed against it (gateway.Target.GatewayCR); drift since the plan is
	// guarded by the generation below (PlanBaseline), not by diffing this YAML.
	plan.GatewayYAML = gw.RawYAML
	plan.GatewayGeneration = gw.Generation
	return plan, nil
}

// addDestinationGroupWarnings is a topic migration's best-effort check of
// consumer groups, run only when the live route is destination-coordinated and
// the plan is not refused (a source-coordinated run reads nothing here). A
// group committing on a topic off the cluster link becomes a warning, never a
// refusal: a topic migration cannot fix it. If the listers or credentials are
// unavailable, or any read fails, the check is reported as skipped instead.
func (e *ReconciliationEngine) addDestinationGroupWarnings(ctx context.Context, plan *reconcile.Plan, mirrors []reconcile.LinkMirror) {
	if plan.Report.Coordination != reconcile.CoordinationDestination || plan.Report.Refused() {
		return
	}
	skipWith := func(reason string) {
		plan.Report.Preconditions = append(plan.Report.Preconditions, reconcile.DynamicGroupsSkipped(reason))
	}
	// Only the source's groups are read: the destination's state is not part
	// of a warning-only rule.
	srcGroups := e.sourceGroups
	if srcGroups == nil {
		if e.groupFactory == nil {
			skipWith("no consumer-group access is configured for this run")
			return
		}
		s, _, closer, err := e.groupFactory()
		if closer != nil {
			defer func() { _ = closer.Close() }()
		}
		if err != nil {
			skipWith(err.Error())
			return
		}
		srcGroups = s
	}
	tracked, reason, err := committedTopicsIfVisible(ctx, srcGroups)
	if err != nil {
		skipWith(err.Error())
		return
	}
	if reason != "" {
		skipWith(reason)
		return
	}
	plan.Report.Warnings = append(plan.Report.Warnings, reconcile.DynamicGroupScopeWarnings(mirrors, tracked)...)
}

// committedTopicsIfVisible fetches the topics every source group has committed
// on, provided the source credential can see every group and topic. Otherwise
// the listing may be partial: it returns the reason and no topics.
func committedTopicsIfVisible(ctx context.Context, source GroupLister) (tracked map[string][]string, reason string, err error) {
	canGroups, err := source.CanDescribeAnyGroup(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("checking the source credential's group access: %w", err)
	}
	if !canGroups {
		return nil, "the source credential cannot describe arbitrary consumer groups", nil
	}
	canTopics, err := source.CanDescribeAnyTopic(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("checking the source credential's topic access: %w", err)
	}
	if !canTopics {
		return nil, "the source credential cannot describe arbitrary topics", nil
	}
	tracked, err = committedTopics(ctx, source)
	return tracked, "", err
}

// convertProviders is the engine's seams as GatherConvertFacts takes them.
func (e *ReconciliationEngine) convertProviders() ConvertProviders {
	return ConvertProviders{
		Gateway:      e.gateway,
		Source:       e.source,
		Target:       e.target,
		Link:         e.link,
		SourceGroups: e.sourceGroups,
		TargetGroups: e.targetGroups,
	}
}

// runConvert reads a conversion's facts (GatherConvertFacts, shared with the
// d2s state machine's verify_fence), then lists every source group and fetches
// the topics each has committed on — the one read verify_fence takes from its
// own first snapshot instead — and reconciles. A listing or fetch failure is an
// I/O error, never a refusal: a partial result could hide a split-brain or a
// group committing outside the link. Both reads are skipped when a DESCRIBE
// probe denied, as GatherConvertFacts skips the partition counts: the core
// refuses on the probe before it reads them, and a filtered credential could
// turn them into an error instead of that refusal.
func (e *ReconciliationEngine) runConvert(ctx context.Context, in reconcile.ReconcileInput) (*reconcile.Plan, error) {
	gatherCtx, span := tracing.Start(ctx, tracerName, "migplan.gather_facts")
	providers := e.convertProviders()
	providers.SkipGroupReads = func(gw *reconcile.GatewayConfig) bool {
		return reconcile.CoordinatesOnDestination(gw, in.TargetDomain)
	}
	facts, err := GatherConvertFacts(gatherCtx, providers)
	tracing.End(span, err)
	if err != nil {
		return nil, err
	}
	var tracked map[string][]string
	if !facts.GroupReadsSkipped && facts.describeAllowed() {
		if tracked, err = e.sourceCommittedTopics(ctx); err != nil {
			return nil, err
		}
	}

	plan := reconcile.ReconcileConvert(in, facts.Gateway, facts.SourceTopics, facts.TargetTopics, facts.Link.LinkMirrors,
		facts.Partitions, facts.Link.Facts(), facts.IDs, facts.GroupFacts(tracked))
	plan.GatewayYAML = facts.Gateway.RawYAML
	plan.GatewayGeneration = facts.Gateway.Generation
	return plan, nil
}

// sourceCommittedTopics lists every source group (a groupoffsets.list_groups
// span, as the conversion's own listings are) and fetches the topics each has
// committed on, in a migplan.committed_topics span whose workers each have a
// kafka.group_worker span.
func (e *ReconciliationEngine) sourceCommittedTopics(ctx context.Context) (map[string][]string, error) {
	return committedTopics(ctx, e.sourceGroups)
}

// committedTopics is sourceCommittedTopics over any source lister.
func committedTopics(ctx context.Context, source GroupLister) (map[string][]string, error) {
	srcGroups, err := groupoffsets.ListGroups(ctx, "source", source.ListGroups)
	if err != nil {
		return nil, fmt.Errorf("listing source consumer groups: %w", err)
	}
	srcIDs := make([]string, 0, len(srcGroups))
	for _, g := range srcGroups {
		srcIDs = append(srcIDs, g.GroupID)
	}
	fetchCtx, span := tracing.Start(ctx, tracerName, "migplan.committed_topics", attribute.Int("kcp.groups", len(srcIDs)))
	tracked, err := source.CommittedTopics(fetchCtx, srcIDs)
	tracing.End(span, err)
	if err != nil {
		return nil, fmt.Errorf("fetching committed offsets of source consumer groups: %w", err)
	}
	return tracked, nil
}

// runStaticToDynamic reconciles a static-to-dynamic route conversion. In
// source mode nothing moves, so it reads only the gateway CR, the link's
// offset-sync setting and source cluster id, the two cluster ids and, for a
// static route, the staged auth secrets: no topic list, consumer group, probe
// or partition count. Destination mode moves consumer groups, so it reads the
// conversion's facts as runConvert does (runStaticToDynamicDestination).
func (e *ReconciliationEngine) runStaticToDynamic(ctx context.Context, in reconcile.ReconcileInput) (*reconcile.Plan, error) {
	if in.Coordination == reconcile.CoordinationDestination {
		return e.runStaticToDynamicDestination(ctx, in)
	}
	gatherCtx, span := tracing.Start(ctx, tracerName, "migplan.gather_facts")
	gw, link, ids, missingSecrets, secretCheckSkipped, err := e.gatherStaticToDynamicFacts(gatherCtx, in)
	tracing.End(span, err)
	if err != nil {
		return nil, err
	}

	plan := reconcile.ReconcileStaticToDynamic(in, gw, link.OffsetSyncEnabled, ids, missingSecrets, secretCheckSkipped, reconcile.ToDynamicLinkFacts{})
	return finishStaticToDynamic(plan, gw, secretCheckSkipped), nil
}

// runStaticToDynamicDestination reconciles a destination-mode static-to-dynamic
// conversion: it reads the conversion's facts (GatherConvertFacts, as d2s
// does) and the staged auth secrets, then lists every source group and fetches
// the topics each has committed on, and hands them to the core's group checks.
// The source group reads are skipped when a DESCRIBE probe denied, as in
// runConvert: the core refuses on the probe before it reads them.
func (e *ReconciliationEngine) runStaticToDynamicDestination(ctx context.Context, in reconcile.ReconcileInput) (*reconcile.Plan, error) {
	gatherCtx, span := tracing.Start(ctx, tracerName, "migplan.gather_facts")
	facts, missingSecrets, secretCheckSkipped, err := e.gatherStaticToDynamicDestinationFacts(gatherCtx, in)
	tracing.End(span, err)
	if err != nil {
		return nil, err
	}
	var tracked map[string][]string
	if facts.describeAllowed() {
		if tracked, err = e.sourceCommittedTopics(ctx); err != nil {
			return nil, err
		}
	}

	plan := reconcile.ReconcileStaticToDynamic(in, facts.Gateway, facts.Link.OffsetSyncEnabled, facts.IDs, missingSecrets, secretCheckSkipped,
		reconcile.ToDynamicLinkFacts{
			Mirrors:      facts.Link.LinkMirrors,
			SourceTopics: facts.SourceTopics,
			TargetTopics: facts.TargetTopics,
			Groups:       facts.GroupFacts(tracked),
			Enabled:      true,
		})
	return finishStaticToDynamic(plan, facts.Gateway, secretCheckSkipped), nil
}

// finishStaticToDynamic surfaces a skipped secret check as a warning too (as
// in Run) and carries the CR the plan was computed against.
func finishStaticToDynamic(plan *reconcile.Plan, gw *reconcile.GatewayConfig, secretCheckSkipped string) *reconcile.Plan {
	if secretCheckSkipped != "" {
		plan.Report.Warnings = append(plan.Report.Warnings, secretCheckSkipped)
	}
	plan.GatewayYAML = gw.RawYAML
	plan.GatewayGeneration = gw.Generation
	return plan
}

func (e *ReconciliationEngine) gatherStaticToDynamicFacts(ctx context.Context, in reconcile.ReconcileInput) (gw *reconcile.GatewayConfig, link *LinkStatus, ids reconcile.ClusterIDs, missingSecrets []string, secretCheckSkipped string, err error) {
	if gw, err = e.gateway.Load(ctx); err != nil {
		return nil, nil, ids, nil, "", fmt.Errorf("loading gateway config: %w", err)
	}
	if link, err = e.link.LinkMetadata(ctx); err != nil {
		return nil, nil, ids, nil, "", fmt.Errorf("reading cluster-link status: %w", err)
	}
	srcID, err := e.source.ClusterID(ctx)
	if err != nil {
		return nil, nil, ids, nil, "", fmt.Errorf("reading source cluster id: %w", err)
	}
	tgtID, err := e.target.ClusterID(ctx)
	if err != nil {
		return nil, nil, ids, nil, "", fmt.Errorf("reading target cluster id: %w", err)
	}
	ids = reconcile.ClusterIDs{Source: srcID, Target: tgtID, LinkSource: link.SourceClusterID}
	if missingSecrets, secretCheckSkipped, err = e.stagedSecrets(ctx, gw, in); err != nil {
		return nil, nil, ids, nil, "", err
	}
	return gw, link, ids, missingSecrets, secretCheckSkipped, nil
}

// gatherStaticToDynamicDestinationFacts reads a destination-mode conversion's
// facts through GatherConvertFacts (its single gateway read included) and the
// staged auth secrets of the CR it read.
func (e *ReconciliationEngine) gatherStaticToDynamicDestinationFacts(ctx context.Context, in reconcile.ReconcileInput) (*ConvertFacts, []string, string, error) {
	facts, err := GatherConvertFacts(ctx, e.convertProviders())
	if err != nil {
		return nil, nil, "", err
	}
	missing, skipped, err := e.stagedSecrets(ctx, facts.Gateway, in)
	if err != nil {
		return nil, nil, "", err
	}
	return facts, missing, skipped, nil
}

// stagedSecrets checks, for a static route, that every secret the target
// domain's staged auth references exists; nothing is read otherwise.
func (e *ReconciliationEngine) stagedSecrets(ctx context.Context, gw *reconcile.GatewayConfig, in reconcile.ReconcileInput) (missing []string, skipped string, err error) {
	if gw == nil || gw.Route == nil || gw.Route.Mode != reconcile.RouteModeStatic {
		return nil, "", nil
	}
	names := reconcile.ResolveStagedSecretNames(gw, in.TargetDomain)
	if len(names) == 0 {
		return nil, "", nil
	}
	if missing, skipped, err = e.secrets.MissingSecrets(ctx, names); err != nil {
		return nil, "", fmt.Errorf("checking staged auth secrets: %w", err)
	}
	return missing, skipped, nil
}
