package migplan

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	kafkatypes "github.com/aws/aws-sdk-go-v2/service/kafka/types"
	"github.com/confluentinc/kcp/internal/client"
	"github.com/confluentinc/kcp/internal/manifest"
	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/groupoffsets"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/targets"
	"github.com/confluentinc/kcp/internal/tracing"
	"github.com/confluentinc/kcp/internal/types"
	"go.opentelemetry.io/otel/attribute"
)

// defaultKafkaVersion mirrors the version the other migrate/scan admin builders
// pin (internal/migrate/source.go, internal/sources/osk). The exact protocol
// version is inert for topic listing; parity with the rest of KCP is what matters.
const defaultKafkaVersion = "3.6.0"

// Result is the reconciliation outcome for an in-code caller (e.g. the migration
// state machine). On success it carries the three artifacts; on an infeasible
// plan Refused is true, the three outputs are empty, and Reasons explains why.
// A returned error is an I/O failure, NOT a refusal — a refusal is data.
type Result struct {
	Route          string   // the gateway route the fence/switchover rules apply to (the declared section's route.name)
	PromoteTopics  []string // topics that must still reach STOPPED before switch (Migratable + AwaitStopped); exclude AwaitStopped before promoting. SwitchOnly topics are migrated but absent here
	AwaitStopped   []string // subset of PromoteTopics already mid-promotion (PENDING_STOPPED); the FSM waits for these, never re-promotes them
	FenceYAML      string   // dynamic: the whole rules: block, fenced; static: the {fence: …} block
	SwitchoverYAML string   // dynamic: the whole rules: block, switched over; static: the whole switched {route: …}
	Refused        bool     // true ⇔ infeasible; the three above are empty
	Reasons        []string // why, when Refused (failed checks + blocked topics)

	// RestoreRouteYAML is the start-of-run route as a whole {route: …}: what a
	// rollback puts back. A static-to-dynamic conversion sets the static
	// route; a dynamic-to-static conversion that moves no group sets the
	// dynamic route.
	RestoreRouteYAML string

	// GroupsMove is reconcile.Plan.GroupsMove: the run moves consumer-group
	// coordination (fence, verify, offset copy before the switch).
	GroupsMove bool

	// RestoreOffsetSync is reconcile.Report.RestoreOffsetSync: a static run
	// must set the link's consumer offset sync back to the manifest's baseline
	// after the switch. Can be true with no topic left to migrate.
	RestoreOffsetSync bool

	// RollbackFenceYAML is the route as a pre-promote rollback leaves it: the
	// start-of-run route with kcp's fence for this batch taken out (dynamic:
	// the whole rules: block; static: the whole {route: …}). RollbackAllowed
	// is false once any topic in the batch is promoted or promoting, and then
	// the run must not roll back at all.
	RollbackFenceYAML string
	RollbackAllowed   bool

	// FencedAtStart is true when the start-of-run route already carries kcp's
	// fence for this migration, left by an earlier, interrupted run.
	FencedAtStart bool

	// MigrateTopics is every topic this run migrates, already-promoted ones
	// included: the topics the fence check watches for producers writing
	// straight to the source.
	MigrateTopics []string

	// NothingToDo is reconcile.Plan.NothingToDo: not refused, no topic left to
	// migrate and no offset-sync restore owed, so the run executes nothing.
	NothingToDo bool

	// GatewayYAML is the whole gateway CR the engine pulled, cleaned of
	// server-managed metadata and status (managedFields, resourceVersion, uid,
	// creationTimestamp and the version counter PlanBaseline carries — see
	// migplan/gatewayfile.go's cleanGatewayDoc). Set on both success and refusal
	// (the pull precedes the checks). It is the CR the run started from, handed
	// to the gateway layer as the base for its capability probe. Drift since the
	// plan was computed is guarded by PlanBaseline, not by diffing this document.
	GatewayYAML string

	// PlanBaseline is the opaque version of the CR GatewayYAML was pulled from
	// (reconcile.Plan.GatewayGeneration; cleanGatewayDoc strips it from
	// GatewayYAML itself), 0 when unknown. Set on both success and refusal, like
	// GatewayYAML. The run's gateway writes are first conditioned on it.
	PlanBaseline int64

	// Report is the full per-topic report, for rendering/diagnostics (the CLI
	// uses it). In-code callers can ignore it and use the fields above.
	Report reconcile.Report

	// Mode describes the artifact shape ("dynamic",
	// "static" or "convert-to-static"), mirroring reconcile.Plan.Mode; it is cross-checked
	// against the declared type by the caller. It tells a caller how to
	// interpret the artifacts (see reconcile.Plan.Mode): whole
	// rules: blocks for dynamic; a {fence: …} block and whole {route: …}
	// documents for static; whole rules: blocks for the fence and rollback and
	// a whole {route: …} (the route converted to static) for the switchover
	// under convert. Each applies to the named route, never as the whole CR.
	// reversible-static artifacts have the static shapes.
	Mode reconcile.PlanMode

	// Reversal is a reversible static plan's sides, the copy of the link to
	// reverse on, its topic lists and its in-scope groups; nil for every other
	// mode and on a refusal.
	Reversal *reconcile.Reversal
}

// reconcileOptions holds the dependencies Reconcile builds by default but lets
// a caller override: the gateway source, the secrets provider and the
// report's destination.
type reconcileOptions struct {
	gateway GatewayConfigSource    // nil ⇒ pull the live CR from spec.gateway
	secrets SecretExistenceChecker // nil ⇒ built from the manifest's spec.gateway.namespace + kubeconfig
	svc     *gateway.K8sService    // nil ⇒ built from the manifest's kubeconfig, once per call
	out     io.Writer              // nil ⇒ os.Stdout
}

// Option customises Reconcile. Production and the state machine pass none.
type Option func(*reconcileOptions)

// WithGatewaySource overrides the gateway source. Tests use it to feed a static
// gateway fixture (NewGatewayFile) so the whole composition can be exercised
// without reaching Kubernetes; production pulls the live CR.
func WithGatewaySource(s GatewayConfigSource) Option {
	return func(o *reconcileOptions) { o.gateway = s }
}

// WithSecretExistenceChecker overrides the secret-existence provider. Tests
// use it to inject a fake so the static-route path can be exercised without
// a live cluster; production builds a real K8s-backed checker.
func WithSecretExistenceChecker(s SecretExistenceChecker) Option {
	return func(o *reconcileOptions) { o.secrets = s }
}

// WithGatewayService hands Reconcile (and BuildConvertProviders) a gateway
// service the caller already built, so one run shares a single service between
// the plan read and the apply path. Nil, or no option, builds one from the
// manifest's kubeconfig, as before.
func WithGatewayService(svc *gateway.K8sService) Option {
	return func(o *reconcileOptions) { o.svc = svc }
}

// WithOutput redirects the plan report (default os.Stdout), so a caller can
// capture, quiet, or relocate it.
func WithOutput(w io.Writer) Option {
	return func(o *reconcileOptions) { o.out = w }
}

// Reconcile is the single in-code entry point: given the parsed manifest, it
// derives the selector from the declared migration section's route, pulls the live Gateway CR named in
// spec.gateway, reads live source/target/link state, runs the engine, renders
// the plan report, and returns the Result. It opens the cluster connections and
// closes them before returning. err is an I/O failure only; a refusal is
// Result.Refused.
//
// The engine owns its own narrative: every caller (the command, the migration
// state machine) gets the report shown without rendering it themselves, and
// consumes the returned Result for the machine-facing outputs. The gateway
// source and the report destination are injectable (WithGatewaySource /
// WithOutput) for testing without live Kubernetes; both default to production.
func Reconcile(ctx context.Context, g *manifest.GatewayMigration, opts ...Option) (res *Result, err error) {
	ctx, span := tracing.Start(ctx, tracerName, "migplan.reconcile")
	defer func() {
		if res != nil {
			span.SetAttributes(
				attribute.String("kcp.route.mode", string(res.Mode)),
				attribute.Bool("kcp.refused", res.Refused),
				attribute.Bool("kcp.nothing_to_do", res.NothingToDo),
				attribute.Int("kcp.topics.migrate", len(res.MigrateTopics)),
			)
		}
		tracing.End(span, err)
	}()
	o := reconcileOptions{}
	for _, opt := range opts {
		opt(&o)
	}

	switch g.Spec.MigrationType() {
	case manifest.MigrationTypeReversibleStatic:
		return runReversibleAndRender(ctx, g, o)
	case manifest.MigrationTypeStatic, manifest.MigrationTypeDynamic, manifest.MigrationTypeDynamicToStatic, manifest.MigrationTypeStaticToDynamic:
	default:
		return nil, manifest.NoSectionDeclaredError()
	}

	in, err := buildReconcileInput(g)
	if err != nil {
		return nil, err
	}

	// A route conversion builds its providers through the same function
	// verify_fence uses (BuildConvertProviders), so the two read the live world
	// through identical wiring (decision 22). Only the gateway source stays
	// injectable here, for testing.
	// A destination-mode static-to-dynamic conversion moves consumer groups, so
	// it reads the same facts through the same wiring; it also checks the
	// static route's staged secrets.
	if needsGroupListers(in) {
		secrets, svc := o.secrets, o.svc
		if in.Type == reconcile.TypeStaticToDynamic && secrets == nil {
			if svc == nil {
				if svc, err = buildGatewayService(g); err != nil {
					return nil, err
				}
			}
			secrets = buildSecretExistenceChecker(g, svc)
		}
		p, closer, err := buildConvertProviders(g, o.gateway, true, svc)
		if err != nil {
			return nil, err
		}
		defer func() { _ = closer.Close() }()
		engine := NewReconciliationEngine(p.Gateway, p.Source, p.Target, p.Link, secrets).
			WithGroupListers(p.SourceGroups, p.TargetGroups)
		return runAndRender(ctx, engine, in, g, o)
	}

	gw, secrets, err := wireGatewayAndSecrets(g, o, in.Route, true)
	if err != nil {
		return nil, err
	}

	link, err := buildLinkStatusProvider(g)
	if err != nil {
		return nil, err
	}

	src, srcCloser, err := buildSourceTopicLister(g)
	if err != nil {
		return nil, err
	}
	defer func() { _ = srcCloser.Close() }()

	tgt, tgtCloser, err := buildTargetTopicLister(g)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tgtCloser.Close() }()

	engine := NewReconciliationEngine(gw, src, tgt, link, secrets)
	if in.Type == reconcile.TypeDynamic {
		// Consumer-group clients are built only if the live route turns out to
		// be destination-coordinated; a source-coordinated run opens none.
		engine.WithGroupListerFactory(func() (GroupLister, GroupLister, io.Closer, error) {
			return buildGroupListers(g)
		})
	}
	return runAndRender(ctx, engine, in, g, o)
}

// buildGroupListers builds the source and destination consumer-group listers
// from the manifest, with a closer for both.
func buildGroupListers(g *manifest.GatewayMigration) (GroupLister, GroupLister, io.Closer, error) {
	var opened closers
	srcConn, err := sourceConn(g)
	if err != nil {
		return nil, nil, nil, err
	}
	srcGroups, srcCloser, err := buildGroupLister(srcConn, offsetSyncWorkers(g))
	if err != nil {
		return nil, nil, nil, err
	}
	opened = append(opened, srcCloser)
	tgtConn, err := targetConn(g)
	if err != nil {
		_ = opened.Close()
		return nil, nil, nil, err
	}
	tgtGroups, tgtCloser, err := buildGroupLister(tgtConn, offsetSyncWorkers(g))
	if err != nil {
		_ = opened.Close()
		return nil, nil, nil, err
	}
	opened = append(opened, tgtCloser)
	return srcGroups, tgtGroups, opened, nil
}

// needsGroupListers reports whether a run reads consumer-group facts, and so
// builds its providers through buildConvertProviders: a dynamic-to-static
// conversion, and a static-to-dynamic conversion with destination
// coordination. Every other run reads exactly what it read before.
func needsGroupListers(in reconcile.ReconcileInput) bool {
	switch in.Type {
	case reconcile.TypeDynamicToStatic:
		return true
	case reconcile.TypeStaticToDynamic:
		return in.Coordination == reconcile.CoordinationDestination
	}
	return false
}

// runAndRender runs engine on in, renders the report and returns the Result.
func runAndRender(ctx context.Context, engine *ReconciliationEngine, in reconcile.ReconcileInput, g *manifest.GatewayMigration, o reconcileOptions) (*Result, error) {
	plan, err := engine.Run(ctx, in)
	if err != nil {
		return nil, err
	}
	res := newResult(plan)
	// The route the artifacts apply to — where the caller grafts the rules.
	res.Route = in.Route

	// The engine renders its own report so no caller has to.
	out := o.out
	if out == nil {
		out = os.Stdout
	}
	RenderReport(out, res.Report, RenderView{
		Route:        g.Spec.DeclaredRoute().Name,
		TargetDomain: g.Spec.DeclaredRoute().TargetStreamingDomain,
		ArtifactNote: "plan ready",
		Mode:         res.Mode,
	})
	return res, nil
}

// runReversibleAndRender is Reconcile for a reversible static migration: its
// own input and providers, both copies of the link, and its own report header.
func runReversibleAndRender(ctx context.Context, g *manifest.GatewayMigration, o reconcileOptions) (*Result, error) {
	in, err := buildReversibleInput(g)
	if err != nil {
		return nil, err
	}
	gw, secrets, err := wireGatewayAndSecrets(g, o, in.Route, true)
	if err != nil {
		return nil, err
	}
	p, closer, err := buildReversibleProviders(g, gw, secrets)
	if err != nil {
		return nil, err
	}
	defer func() { _ = closer.Close() }()

	plan, err := RunReversible(ctx, in, p)
	if err != nil {
		return nil, err
	}
	res := newResult(plan)
	res.Route = in.Route

	out := o.out
	if out == nil {
		out = os.Stdout
	}
	RenderReport(out, res.Report, RenderView{
		Route:        in.Route,
		TargetDomain: in.WritableOn,
		ArtifactNote: "plan ready",
		Mode:         res.Mode,
		Reversal:     res.Reversal,
	})
	return res, nil
}

func newResult(plan *reconcile.Plan) *Result {
	r := &Result{Refused: plan.Report.Refused(), RestoreOffsetSync: plan.Report.RestoreOffsetSync,
		NothingToDo: plan.NothingToDo, GroupsMove: plan.GroupsMove, GatewayYAML: plan.GatewayYAML, PlanBaseline: plan.GatewayGeneration,
		Report: plan.Report, Mode: plan.Mode, Reversal: plan.Reversal}
	if plan.Artifacts != nil {
		r.PromoteTopics = plan.Artifacts.PromoteTopics
		r.AwaitStopped = plan.Artifacts.AwaitStopped
		r.FenceYAML = string(plan.Artifacts.FenceRules)
		r.SwitchoverYAML = string(plan.Artifacts.SwitchoverRules)
		r.RestoreRouteYAML = string(plan.Artifacts.RestoreRoute)
		r.RollbackFenceYAML = string(plan.Artifacts.RollbackFenceRules)
		r.RollbackAllowed = plan.Artifacts.RollbackAllowed
		r.FencedAtStart = plan.Artifacts.FencedAtStart
		r.MigrateTopics = plan.Artifacts.MigrateTopics
	}
	if r.Refused {
		for _, p := range plan.Report.Preconditions {
			if !p.OK {
				r.Reasons = append(r.Reasons, p.Name+": "+p.Detail)
			}
		}
		for _, tv := range plan.Report.FailFast {
			r.Reasons = append(r.Reasons, tv.Topic+": "+tv.Reason)
		}
	}
	return r
}

// wireGatewayAndSecrets resolves the gateway source and the secret checker for
// a topic migration, building whatever o does not supply. One service backs
// both the CR read and the staged-secret check, so the kubeconfig is resolved
// once and the clients are built once; o.svc, when set, is that service and
// nothing is built.
func wireGatewayAndSecrets(g *manifest.GatewayMigration, o reconcileOptions, route string, podCheck bool) (GatewayConfigSource, SecretExistenceChecker, error) {
	gw := o.gateway
	secrets := o.secrets
	if gw == nil || secrets == nil {
		svc := o.svc
		if svc == nil {
			var err error
			if svc, err = buildGatewayService(g); err != nil {
				return nil, nil, err
			}
		}
		if gw == nil {
			gw = gatewaySourceOver(svc, g, route, podCheck)
		}
		if secrets == nil {
			secrets = buildSecretExistenceChecker(g, svc)
		}
	}
	return gw, secrets, nil
}

// buildGatewaySource wires the live Gateway CR pull from spec.gateway: the CR is
// read from Kubernetes by namespace + cr-name via the existing gateway service,
// using the manifest's kubeconfig (see manifest.GatewayMigration.KubeconfigPath
// for its default). podCheck also checks the gateway pods against the CR it
// read, on the manifest's /config port.
func buildGatewaySource(g *manifest.GatewayMigration, route string, podCheck bool) (GatewayConfigSource, error) {
	svc, err := buildGatewayService(g)
	if err != nil {
		return nil, err
	}
	return gatewaySourceOver(svc, g, route, podCheck), nil
}

// buildGatewayService builds the one gateway.K8sService a run shares between
// the CR read and the staged-secret check. The kubeconfig is resolved here;
// the clients behind it are built lazily on first use.
func buildGatewayService(g *manifest.GatewayMigration) (*gateway.K8sService, error) {
	kubeconfig, err := g.KubeconfigPath()
	if err != nil {
		return nil, err
	}
	return gateway.NewK8sService(kubeconfig), nil
}

// gatewaySourceOver wires the live Gateway CR pull over svc.
func gatewaySourceOver(svc *gateway.K8sService, g *manifest.GatewayMigration, route string, podCheck bool) GatewayConfigSource {
	live := NewGatewayLive(svc, g.Spec.Gateway.Namespace, g.Spec.Gateway.CrName, route)
	if podCheck {
		live.WithPodCheck(svc, g.Spec.DeclaredCommonPolicies().GatewayConfigPort)
	}
	return live
}

// buildSecretExistenceChecker wires the live Secret-existence check from
// spec.gateway.namespace over the same gateway.K8sService the CR read uses.
// Built unconditionally (mirroring every other provider builder here) even for
// a dynamic-route manifest, which will simply never invoke it — see engine.go's
// Run.
func buildSecretExistenceChecker(g *manifest.GatewayMigration, svc *gateway.K8sService) SecretExistenceChecker {
	return gateway.NewSecretChecker(svc, g.Spec.Gateway.Namespace)
}

// buildReconcileInput maps the manifest's declared migration section onto the
// engine-owned ReconcileInput: the declared type, the route, and — for the two
// migrations — exactly one topicGroup entry. A conversion carries no topic
// selection.
func buildReconcileInput(g *manifest.GatewayMigration) (reconcile.ReconcileInput, error) {
	t := g.Spec.MigrationType()
	if t == "" {
		return reconcile.ReconcileInput{}, manifest.NoSectionDeclaredError()
	}
	if t == manifest.MigrationTypeReversibleStatic {
		return reconcile.ReconcileInput{}, fmt.Errorf("internal error: %s is reconciled through its own input", manifest.SectionReversibleStaticMigration)
	}
	section := "spec." + t.SectionKey()
	r := g.Spec.DeclaredRoute()
	if r.Name == "" {
		return reconcile.ReconcileInput{}, fmt.Errorf("%s.route.name: required", section)
	}
	if r.TargetStreamingDomain == "" {
		return reconcile.ReconcileInput{}, fmt.Errorf("%s.route.targetStreamingDomain: required", section)
	}
	pause, baseline := g.Spec.DeclaredOffsetSync()
	in := reconcile.ReconcileInput{
		Route:           r.Name,
		TargetDomain:    r.TargetStreamingDomain,
		TargetClusterID: g.Spec.Target.ClusterID,

		PauseConsumerOffsetSync:   pause,
		OffsetSyncBaselineEnabled: baseline != manifest.OffsetSyncBaselineDisabled,
	}

	switch t {
	case manifest.MigrationTypeDynamicToStatic:
		in.Type = reconcile.TypeDynamicToStatic
		return in, nil
	case manifest.MigrationTypeStaticToDynamic:
		in.Type = reconcile.TypeStaticToDynamic
		in.Coordination = reconcile.Coordination(g.Spec.StaticToDynamicConversion.EffectiveCoordination())
		return in, nil
	case manifest.MigrationTypeStatic:
		in.Type = reconcile.TypeStatic
	case manifest.MigrationTypeDynamic:
		in.Type = reconcile.TypeDynamic
	default:
		return reconcile.ReconcileInput{}, fmt.Errorf("internal error: no reconcile input for migration type %q", t)
	}

	tgs := g.Spec.DeclaredTopicGroup()
	if len(tgs) != 1 {
		return reconcile.ReconcileInput{}, fmt.Errorf("%s.topicGroup: exactly one entry is required, got %d", section, len(tgs))
	}
	tg := tgs[0]
	if tg.Topics != nil {
		in.Topics = *tg.Topics
	}
	if tg.TopicPatterns != nil {
		in.TopicPatterns = *tg.TopicPatterns
	}
	if len(in.Topics) == 0 && len(in.TopicPatterns) == 0 {
		return reconcile.ReconcileInput{}, fmt.Errorf("%s.topicGroup[0]: at least one of topics / topicPatterns is required", section)
	}
	return in, nil
}

// buildReversibleInput maps spec.reversibleStaticMigration, the source and
// target cluster pins and the link name onto the core's input.
func buildReversibleInput(g *manifest.GatewayMigration) (reconcile.ReversibleInput, error) {
	m := g.Spec.ReversibleStaticMigration
	if m == nil || g.Spec.MigrationType() != manifest.MigrationTypeReversibleStatic {
		return reconcile.ReversibleInput{}, fmt.Errorf("internal error: the manifest does not declare %s", manifest.SectionReversibleStaticMigration)
	}
	section := "spec." + manifest.SectionReversibleStaticMigration
	if len(m.TopicGroup) != 1 {
		return reconcile.ReversibleInput{}, fmt.Errorf("%s.topicGroup: exactly one entry is required, got %d", section, len(m.TopicGroup))
	}
	in := reconcile.ReversibleInput{
		Route:           m.Route.Name,
		LinkName:        g.Spec.ClusterLink.Name,
		SourceDomain:    m.Route.DomainFor(g.Spec.Source.ClusterID),
		TargetDomain:    m.Route.DomainFor(g.Spec.Target.ClusterID),
		WritableOn:      m.WritableOn,
		SourceClusterID: g.Spec.Source.ClusterID,
		TargetClusterID: g.Spec.Target.ClusterID,
	}
	if tg := m.TopicGroup[0]; tg.Topics != nil {
		in.Topics = *tg.Topics
	}
	if tg := m.TopicGroup[0]; tg.TopicPatterns != nil {
		in.TopicPatterns = *tg.TopicPatterns
	}
	if len(in.Topics) == 0 && len(in.TopicPatterns) == 0 {
		return reconcile.ReversibleInput{}, fmt.Errorf("%s.topicGroup[0]: at least one of topics / topicPatterns is required", section)
	}
	if c := m.ConsumerOffsetSync; c != nil && c.Pause {
		in.OffsetSync = &reconcile.OffsetSyncBaseline{
			Source: c.Baseline.Source == manifest.OffsetSyncBaselineEnabled,
			Target: c.Baseline.Target == manifest.OffsetSyncBaselineEnabled,
		}
	}
	return in, nil
}

// buildReversibleProviders builds a reversible migration's live reads from the
// manifest: BuildUnfenceProviders' link copies (REST only, so a bad credential
// fails before any broker is dialled) and topic listers, then a group lister
// on each cluster. The returned io.Closer closes every client it opened; on
// an error nothing is left open.
func buildReversibleProviders(g *manifest.GatewayMigration, gw GatewayConfigSource, secrets SecretExistenceChecker) (ReversibleProviders, io.Closer, error) {
	p, base, err := BuildUnfenceProviders(g)
	if err != nil {
		return ReversibleProviders{}, nil, err
	}
	opened := closers{base}
	fail := func(err error) (ReversibleProviders, io.Closer, error) {
		_ = opened.Close()
		return ReversibleProviders{}, nil, err
	}
	srcConn, err := sourceConn(g)
	if err != nil {
		return fail(err)
	}
	if p.SourceGroups, base, err = buildGroupLister(srcConn, offsetSyncWorkers(g)); err != nil {
		return fail(err)
	}
	opened = append(opened, base)
	tgtConn, err := targetConn(g)
	if err != nil {
		return fail(err)
	}
	if p.TargetGroups, base, err = buildGroupLister(tgtConn, offsetSyncWorkers(g)); err != nil {
		return fail(err)
	}
	opened = append(opened, base)
	p.Gateway, p.Secrets = gw, secrets
	return p, opened, nil
}

// buildReversibleLinkCopies builds the reader of each copy of the link over
// the same per-side REST legs BuildReversibleLinkWriters resolves.
func buildReversibleLinkCopies(g *manifest.GatewayMigration) (source, target LinkCopyProvider, err error) {
	src, tgt, err := BuildReversibleLinkWriters(g)
	if err != nil {
		return nil, nil, err
	}
	return NewClusterLinkCopy(src.Service, src.Config), NewClusterLinkCopy(tgt.Service, tgt.Config), nil
}

// ReversibleLinkWriter is one copy of a bidirectional link's REST leg: the
// service and the config that address that copy. Config.Topics is nil.
type ReversibleLinkWriter struct {
	Service *clusterlink.ConfluentCloudService
	Config  clusterlink.Config
}

// BuildReversibleLinkWriters builds the REST leg of each copy of the link: the
// source copy over the source's REST endpoint with sourceLinkCredentials, the
// target copy over the target's with linkCredentials. The link copies the plan
// reads are built from these same legs.
func BuildReversibleLinkWriters(g *manifest.GatewayMigration) (source, target ReversibleLinkWriter, err error) {
	if g.Spec.Target.Kafka == nil {
		return ReversibleLinkWriter{}, ReversibleLinkWriter{}, fmt.Errorf("spec.target.kafka: required")
	}
	srcCreds, err := g.SourceRestCredentials()
	if err != nil {
		return ReversibleLinkWriter{}, ReversibleLinkWriter{}, fmt.Errorf("resolving source REST credentials: %w", err)
	}
	if source, err = newLinkWriter(g.Spec.Source.RestEndpoint, g.Spec.Source.ClusterID, g.Spec.ClusterLink.Name, srcCreds); err != nil {
		return ReversibleLinkWriter{}, ReversibleLinkWriter{}, fmt.Errorf("building source REST client: %w", err)
	}
	tgtCreds, err := g.RestCredentials()
	if err != nil {
		return ReversibleLinkWriter{}, ReversibleLinkWriter{}, fmt.Errorf("resolving destination REST credentials: %w", err)
	}
	if target, err = newLinkWriter(g.Spec.Target.Kafka.RestEndpoint, g.Spec.Target.ClusterID, g.Spec.ClusterLink.Name, tgtCreds); err != nil {
		return ReversibleLinkWriter{}, ReversibleLinkWriter{}, fmt.Errorf("building destination REST client: %w", err)
	}
	return source, target, nil
}

// newLinkWriter builds one copy's REST leg with its own service and HTTP
// client: TLS trust is per service, and the two copies may trust different CAs.
func newLinkWriter(endpoint, clusterID, linkName string, creds *targets.Credentials) (ReversibleLinkWriter, error) {
	httpClient, err := creds.HTTPClient()
	if err != nil {
		return ReversibleLinkWriter{}, err
	}
	return ReversibleLinkWriter{
		Service: clusterlink.NewConfluentCloudService(httpClient),
		Config: clusterlink.Config{
			RestEndpoint: endpoint,
			ClusterID:    clusterID,
			LinkName:     linkName,
			Auth:         creds.Authenticator(),
		},
	}, nil
}

// buildLinkStatusProvider mirrors lagcheck.buildLagCheckConfig: the destination
// REST leg (whichever auth form the manifest resolves) drives the cluster-link
// service. Topics is empty ⇒ the provider reports every mirror on the link.
func buildLinkStatusProvider(g *manifest.GatewayMigration) (LinkStatusProvider, error) {
	if g.Spec.Target.Kafka == nil {
		return nil, fmt.Errorf("spec.target.kafka: required")
	}
	restCreds, err := g.RestCredentials()
	if err != nil {
		return nil, fmt.Errorf("resolving destination REST credentials: %w", err)
	}
	httpClient, err := restCreds.HTTPClient()
	if err != nil {
		return nil, fmt.Errorf("building destination REST client: %w", err)
	}
	svc := clusterlink.NewConfluentCloudService(httpClient)
	cfg := clusterlink.Config{
		RestEndpoint: g.Spec.Target.Kafka.RestEndpoint,
		ClusterID:    g.Spec.Target.ClusterID,
		LinkName:     g.Spec.ClusterLink.Name,
		Auth:         restCreds.Authenticator(),
		Topics:       []string{}, // empty ⇒ all mirrors
	}
	return NewClusterLinkStatus(svc, cfg), nil
}

// sourceConn resolves the source Kafka leg from the manifest, following the
// same auth resolution as `kcp migration cutover execute`.
func sourceConn(g *manifest.GatewayMigration) (types.KafkaSourceConn, error) {
	creds, errs := g.SourceCredentials()
	if len(errs) > 0 {
		return types.KafkaSourceConn{}, manifest.JoinProblems("spec.source.credentials", errs)
	}
	return types.MigrateConn(g.Spec.Source.BootstrapServers, creds), nil
}

// targetConn resolves the destination KAFKA leg (not the REST leg — they may
// differ).
func targetConn(g *manifest.GatewayMigration) (types.KafkaSourceConn, error) {
	if g.Spec.Target.Kafka == nil {
		return types.KafkaSourceConn{}, fmt.Errorf("spec.target.kafka: required")
	}
	creds, errs := g.DestinationKafkaCredentials()
	if len(errs) > 0 {
		return types.KafkaSourceConn{}, manifest.JoinProblems("spec.target.kafka.clusterCredentials", errs)
	}
	return types.MigrateConn(g.Spec.Target.Kafka.BootstrapServers, creds), nil
}

// adminAuth resolves conn's auth into the shared admin option, and the IAM
// region when the auth is IAM.
func adminAuth(conn types.KafkaSourceConn) (string, client.AdminOption, error) {
	authType, err := conn.GetSelectedAuthType()
	if err != nil {
		return "", nil, fmt.Errorf("determining auth type: %w", err)
	}
	region := ""
	if authType == types.AuthTypeIAM && conn.AuthMethod.IAM != nil {
		region = conn.AuthMethod.IAM.Region
	}
	authOpt, err := client.AdminOptionForAuthMethod(authType, conn.AuthMethod, conn.InsecureSkipTLSVerify)
	if err != nil {
		return "", nil, fmt.Errorf("resolving auth option: %w", err)
	}
	return region, authOpt, nil
}

// buildSourceTopicLister builds the source-cluster topic lister. The returned
// io.Closer is the underlying Kafka admin; the caller owns closing it.
func buildSourceTopicLister(g *manifest.GatewayMigration) (TopicLister, io.Closer, error) {
	conn, err := sourceConn(g)
	if err != nil {
		return nil, nil, err
	}
	return buildTopicLister(conn)
}

// buildTargetTopicLister builds the destination-cluster topic lister. The
// returned io.Closer is the underlying Kafka admin; the caller owns closing it.
func buildTargetTopicLister(g *manifest.GatewayMigration) (TopicLister, io.Closer, error) {
	conn, err := targetConn(g)
	if err != nil {
		return nil, nil, err
	}
	return buildTopicLister(conn)
}

// buildTopicLister opens a Kafka admin for conn and wraps it as a TopicLister.
// The encryption-in-transit arg is inert (the auth option determines TLS). The
// returned io.Closer is the admin itself; the caller owns closing it.
func buildTopicLister(conn types.KafkaSourceConn) (TopicLister, io.Closer, error) {
	region, authOpt, err := adminAuth(conn)
	if err != nil {
		return nil, nil, err
	}
	admin, err := client.NewKafkaAdmin(conn.BootstrapServers, kafkatypes.ClientBrokerTls, region, defaultKafkaVersion, authOpt)
	if err != nil {
		return nil, nil, fmt.Errorf("connecting to cluster: %w", err)
	}
	return NewKafkaTopicLister(admin), admin, nil
}

// buildGroupLister opens a consumer-group client for conn (pinned at Kafka
// 3.8.0 for ListGroups v5 — see client.NewConsumerGroupClient) and wraps its
// strict listing as a GroupLister. The lister reads committed topics on workers
// workers, each opening its own client for conn and closing it when done. The
// returned io.Closer is the listing client; the caller owns closing it.
func buildGroupLister(conn types.KafkaSourceConn, workers int) (GroupLister, io.Closer, error) {
	region, authOpt, err := adminAuth(conn)
	if err != nil {
		return nil, nil, err
	}
	cg, err := client.NewConsumerGroupClient(conn.BootstrapServers, region, authOpt)
	if err != nil {
		return nil, nil, fmt.Errorf("connecting consumer-group client: %w", err)
	}
	fetchers := func() (groupoffsets.GroupOffsetFetcher, func(), error) {
		c, err := client.NewConsumerGroupClient(conn.BootstrapServers, region, authOpt)
		if err != nil {
			return nil, nil, fmt.Errorf("connecting consumer-group client: %w", err)
		}
		return c, func() { _ = c.Close() }, nil
	}
	return NewKafkaGroupLister(cg, fetchers, workers), cg, nil
}

// offsetSyncWorkers is the migration's offset sync worker count (d2s, s2d in
// destination mode, or a reversible static migration): reconcile reads the
// groups' committed topics with as many workers as the run reads and writes
// their offsets.
func offsetSyncWorkers(g *manifest.GatewayMigration) int {
	if c := g.Spec.DynamicToStaticConversion; c != nil {
		return c.Policies.EffectiveOffsetSyncConcurrency()
	}
	if c := g.Spec.StaticToDynamicConversion; c != nil {
		return c.Policies.EffectiveOffsetSyncConcurrency()
	}
	if r := g.Spec.ReversibleStaticMigration; r != nil {
		return r.Policies.EffectiveOffsetSyncConcurrency()
	}
	return manifest.DefaultOffsetSyncConcurrency
}

// BuildReconcileInput is buildReconcileInput for callers outside this package:
// the d2s state machine re-runs the route preconditions after the fence against
// the same input reconcile used.
func BuildReconcileInput(g *manifest.GatewayMigration) (reconcile.ReconcileInput, error) {
	return buildReconcileInput(g)
}

// BuildReversibleInput is buildReversibleInput for callers outside this
// package: the reversible state machine checks the unfence against the same
// input reconcile planned with.
func BuildReversibleInput(g *manifest.GatewayMigration) (reconcile.ReversibleInput, error) {
	return buildReversibleInput(g)
}

// BuildUnfenceProviders builds only the reads GatherUnfenceFacts needs: both
// copies of the link and a topic lister on each cluster. Gateway, Secrets and
// the group listers are nil. The returned io.Closer closes every client it
// opened; on an error nothing is left open and the closer is nil.
func BuildUnfenceProviders(g *manifest.GatewayMigration) (ReversibleProviders, io.Closer, error) {
	var opened closers
	fail := func(err error) (ReversibleProviders, io.Closer, error) {
		_ = opened.Close()
		return ReversibleProviders{}, nil, err
	}
	srcLink, tgtLink, err := buildReversibleLinkCopies(g)
	if err != nil {
		return fail(err)
	}
	src, c, err := buildSourceTopicLister(g)
	if err != nil {
		return fail(err)
	}
	opened = append(opened, c)
	tgt, c, err := buildTargetTopicLister(g)
	if err != nil {
		return fail(err)
	}
	opened = append(opened, c)
	return ReversibleProviders{Source: src, Target: tgt, SourceLink: srcLink, TargetLink: tgtLink}, opened, nil
}

// BuildReversibleProviders builds every read RunReversible needs, the way
// Reconcile builds them for a reversible migration, except that the gateway
// source's pod check is off (as BuildConvertProviders). The returned io.Closer
// closes every client it opened; on an error nothing is left open and the
// closer is nil.
func BuildReversibleProviders(g *manifest.GatewayMigration, opts ...Option) (ReversibleProviders, io.Closer, error) {
	in, err := buildReversibleInput(g)
	if err != nil {
		return ReversibleProviders{}, nil, err
	}
	o := reconcileOptions{}
	for _, opt := range opts {
		opt(&o)
	}
	gw, secrets, err := wireGatewayAndSecrets(g, o, in.Route, false)
	if err != nil {
		return ReversibleProviders{}, nil, err
	}
	return buildReversibleProviders(g, gw, secrets)
}

// BuildConvertProviders builds a route conversion's providers from the manifest
// the way Reconcile builds its own: the live gateway CR pull for the declared route name,
// the cluster-link status from the destination REST leg, a topic lister and a
// consumer-group lister on each cluster. The returned io.Closer closes every
// client it opened; the caller owns it. On an error nothing is left open and
// the closer is nil.
// WithGatewayService is the only option it reads: it supplies the gateway
// service the live CR pull runs over.
func BuildConvertProviders(g *manifest.GatewayMigration, opts ...Option) (ConvertProviders, io.Closer, error) {
	o := reconcileOptions{}
	for _, opt := range opts {
		opt(&o)
	}
	return buildConvertProviders(g, nil, false, o.svc)
}

// buildConvertProviders is BuildConvertProviders with an optional gateway
// source: nil builds the live CR pull, anything else is used as is (Reconcile's
// test seam, WithGatewaySource). podCheck adds the pod check to the live pull.
// svc, when non-nil, is the service the live pull runs over; nil builds one.
func buildConvertProviders(g *manifest.GatewayMigration, gw GatewayConfigSource, podCheck bool, svc *gateway.K8sService) (ConvertProviders, io.Closer, error) {
	var opened closers
	fail := func(err error) (ConvertProviders, io.Closer, error) {
		_ = opened.Close()
		return ConvertProviders{}, nil, err
	}

	if gw == nil {
		if svc != nil {
			gw = gatewaySourceOver(svc, g, g.Spec.DeclaredRoute().Name, podCheck)
		} else {
			var err error
			if gw, err = buildGatewaySource(g, g.Spec.DeclaredRoute().Name, podCheck); err != nil {
				return fail(err)
			}
		}
	}
	link, err := buildLinkStatusProvider(g)
	if err != nil {
		return fail(err)
	}
	src, srcCloser, err := buildSourceTopicLister(g)
	if err != nil {
		return fail(err)
	}
	opened = append(opened, srcCloser)
	tgt, tgtCloser, err := buildTargetTopicLister(g)
	if err != nil {
		return fail(err)
	}
	opened = append(opened, tgtCloser)
	srcConn, err := sourceConn(g)
	if err != nil {
		return fail(err)
	}
	srcGroups, srcGroupsCloser, err := buildGroupLister(srcConn, offsetSyncWorkers(g))
	if err != nil {
		return fail(err)
	}
	opened = append(opened, srcGroupsCloser)
	tgtConn, err := targetConn(g)
	if err != nil {
		return fail(err)
	}
	tgtGroups, tgtGroupsCloser, err := buildGroupLister(tgtConn, offsetSyncWorkers(g))
	if err != nil {
		return fail(err)
	}
	opened = append(opened, tgtGroupsCloser)

	return ConvertProviders{
		Gateway:      gw,
		Source:       src,
		Target:       tgt,
		Link:         link,
		SourceGroups: srcGroups,
		TargetGroups: tgtGroups,
	}, opened, nil
}

// closers closes several clients as one: in reverse order of opening, every one
// of them, with the errors joined.
type closers []io.Closer

func (c closers) Close() error {
	var errs []error
	for i := len(c) - 1; i >= 0; i-- {
		errs = append(errs, c[i].Close())
	}
	return errors.Join(errs...)
}
