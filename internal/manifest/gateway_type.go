package manifest

import (
	"fmt"
	"strings"
	"time"
)

// MigrationType is the migration an operator declared, by which of the
// mutually exclusive spec sections the manifest carries. The values match the
// section names, and the static/dynamic vocabulary of the Gateway CRD's route
// modes. Mapping to the state-machine packages: STATIC is AAO
// (internal/services/migration), DYNAMIC is TBM
// (internal/services/migration/tbm), DYNAMIC_TO_STATIC is d2s
// (internal/services/migration/d2s), STATIC_TO_DYNAMIC is s2d, and
// REVERSIBLE_STATIC is rs (internal/services/migration/rs).
type MigrationType string

const (
	MigrationTypeStatic           MigrationType = "STATIC"
	MigrationTypeDynamic          MigrationType = "DYNAMIC"
	MigrationTypeDynamicToStatic  MigrationType = "DYNAMIC_TO_STATIC"
	MigrationTypeStaticToDynamic  MigrationType = "STATIC_TO_DYNAMIC"
	MigrationTypeReversibleStatic MigrationType = "REVERSIBLE_STATIC"
)

// The spec section keys, one per migration type.
const (
	SectionStaticMigration           = "staticMigration"
	SectionDynamicMigration          = "dynamicMigration"
	SectionDynamicToStaticConversion = "dynamicToStaticConversion"
	SectionStaticToDynamicConversion = "staticToDynamicConversion"
	SectionReversibleStaticMigration = "reversibleStaticMigration"
)

// sectionKeys is in canonical order; a new section goes last, so messages that
// list the older sections keep their prefix.
var sectionKeys = []string{SectionStaticMigration, SectionDynamicMigration, SectionDynamicToStaticConversion, SectionStaticToDynamicConversion, SectionReversibleStaticMigration}

// NoSectionDeclaredError is the error for a manifest that declares no single
// migration section.
func NoSectionDeclaredError() error {
	return fmt.Errorf("spec: exactly one of %s is required", strings.Join(sectionKeys, ", "))
}

// SectionKey returns the spec key that declares t, or "" for an unknown type.
func (t MigrationType) SectionKey() string {
	switch t {
	case MigrationTypeStatic:
		return SectionStaticMigration
	case MigrationTypeDynamic:
		return SectionDynamicMigration
	case MigrationTypeDynamicToStatic:
		return SectionDynamicToStaticConversion
	case MigrationTypeStaticToDynamic:
		return SectionStaticToDynamicConversion
	case MigrationTypeReversibleStatic:
		return SectionReversibleStaticMigration
	}
	return ""
}

// RouteRef names the route on the live Gateway CR to act on and the streaming
// domain it ends up bound to. There is no bootstrapServerId and no mode field:
// the bootstrap server id is derived from the live CR on every run, and the
// route's live mode is checked against the declared section by the reconcile
// preconditions.
type RouteRef struct {
	// Name is the spec.routes[].name of the route to fence and switch over.
	// Must exist in the initial CR. On a static route it must carry no fence
	// other than kcp's own.
	Name string `yaml:"name" json:"name"`
	// TargetStreamingDomain names a streaming domain already declared in the
	// initial CR's spec.streamingDomains. kcp derives the bootstrap server id
	// to bind the route to from the live CR — it is not written here. Safe with
	// no secret or auth change at cutover only because the route's
	// security.cluster already carries auth for this domain.
	TargetStreamingDomain string `yaml:"targetStreamingDomain" json:"targetStreamingDomain"`
}

// OffsetSyncPause is the static migration's opt-in to pausing the cluster
// link's consumer offset sync around the cutover.
type OffsetSyncPause struct {
	// Pause disables the link's consumer.offset.sync.enable right after the
	// fence and restores it after the switch.
	Pause bool `yaml:"pause,omitempty" json:"pause,omitempty"`
	// Baseline is the state consumer.offset.sync.enable was in BEFORE this
	// migration started ("enabled" or "disabled"). Required when Pause is set:
	// a resumed run cannot observe the pre-migration value (a fenced link with
	// sync disabled is ambiguous), so the operator declares it and kcp restores
	// sync to it at the end.
	Baseline string `yaml:"baseline,omitempty" json:"baseline,omitempty"`
}

// CommonPolicies are the policy fields every section carries.
type CommonPolicies struct {
	// HotReloadTimeout bounds the per-pod configId verification used when the
	// gateway supports hot-reload. 0 uses gateway.DefaultHotReloadTimeout; unlike
	// RolloutTimeout this is never unbounded, since a hot-reload moves no
	// Kubernetes signal to wait on.
	HotReloadTimeout time.Duration `yaml:"hotReloadTimeout,omitempty" json:"hotReloadTimeout,omitempty"`
	// GatewayConfigPort is the port serving the gateway's /config endpoint,
	// polled per pod to confirm a config revision was applied. 0 uses the
	// gateway default (9180).
	GatewayConfigPort int `yaml:"gatewayConfigPort,omitempty" json:"gatewayConfigPort,omitempty"`
}

// StaticPolicies are the execute-time knobs of a static (all-at-once)
// migration. Every value is optional and zero carries meaning: 0 promotes all
// at once / imposes no deadline / skips the check. Each is a default that
// `kcp migration cutover execute` can override with a per-policy flag for one run.
type StaticPolicies struct {
	LagThreshold     int `yaml:"lagThreshold,omitempty" json:"lagThreshold,omitempty"`
	PromoteBatchSize int `yaml:"promoteBatchSize,omitempty" json:"promoteBatchSize,omitempty"`
	// RolloutTimeout bounds the gateway rollout. 0 means no deadline, except
	// that a replaced pod stuck past its termination deadline, or a Ready pod
	// that stays silent on /config, still fails the wait.
	RolloutTimeout time.Duration `yaml:"rolloutTimeout,omitempty" json:"rolloutTimeout,omitempty"`
	// DetectUnroutedProducersDuration opts in to the pre-switchover unrouted
	// producer check; a detected increase aborts before switchover. 0 SKIPS the
	// check entirely; when set the minimum is 10s.
	DetectUnroutedProducersDuration time.Duration `yaml:"detectUnroutedProducersDuration,omitempty" json:"detectUnroutedProducersDuration,omitempty"`
	// ConsumerOffsetSyncDrainDuration waits after fencing, before disabling
	// consumer offset sync. 0 means no wait; it has no effect unless
	// consumerOffsetSync.pause is set.
	ConsumerOffsetSyncDrainDuration time.Duration `yaml:"consumerOffsetSyncDrainDuration,omitempty" json:"consumerOffsetSyncDrainDuration,omitempty"`
	CommonPolicies                  `yaml:",inline"`
}

// DynamicPolicies are the execute-time knobs of a dynamic (topic-based)
// migration.
type DynamicPolicies struct {
	LagThreshold     int `yaml:"lagThreshold,omitempty" json:"lagThreshold,omitempty"`
	PromoteBatchSize int `yaml:"promoteBatchSize,omitempty" json:"promoteBatchSize,omitempty"`
	// RolloutTimeout bounds the gateway rollout. 0 means no deadline, except
	// that a replaced pod stuck past its termination deadline, or a Ready pod
	// that stays silent on /config, still fails the wait.
	RolloutTimeout time.Duration `yaml:"rolloutTimeout,omitempty" json:"rolloutTimeout,omitempty"`
	// DetectUnroutedProducersDuration is the verify_fence monitoring window.
	// 0 SKIPS the check; when set the minimum is 10s.
	DetectUnroutedProducersDuration time.Duration `yaml:"detectUnroutedProducersDuration,omitempty" json:"detectUnroutedProducersDuration,omitempty"`
	CommonPolicies                  `yaml:",inline"`
}

// DynamicToStaticPolicies are the execute-time knobs of a dynamic-to-static
// route conversion.
type DynamicToStaticPolicies struct {
	// RolloutTimeout bounds the gateway rollout. 0 means no deadline, except
	// that a replaced pod stuck past its termination deadline, or a Ready pod
	// that stays silent on /config, still fails the wait.
	RolloutTimeout time.Duration `yaml:"rolloutTimeout,omitempty" json:"rolloutTimeout,omitempty"`
	// DetectUnroutedCommitsDuration is the gap between the two post-fence committed-offset snapshots,
	// to catch a consumer committing to the source directly. 0 SKIPS the check; minimum 10s.
	// Separate from detectUnroutedProducersDuration, which watches log-end offsets.
	DetectUnroutedCommitsDuration time.Duration `yaml:"detectUnroutedCommitsDuration,omitempty" json:"detectUnroutedCommitsDuration,omitempty"`
	// OffsetSyncConcurrency is how many workers, each with its own broker
	// connection, read and write consumer-group offsets, and read every source
	// group's committed topics when reconciling. 0 uses the built-in 8.
	OffsetSyncConcurrency int `yaml:"offsetSyncConcurrency,omitempty" json:"offsetSyncConcurrency,omitempty"`
	CommonPolicies        `yaml:",inline"`
}

// EffectiveOffsetSyncConcurrency resolves 0 to the built-in default.
func (p DynamicToStaticPolicies) EffectiveOffsetSyncConcurrency() int {
	return effectiveOffsetSyncConcurrency(p.OffsetSyncConcurrency)
}

func effectiveOffsetSyncConcurrency(n int) int {
	if n == 0 {
		return DefaultOffsetSyncConcurrency
	}
	return n
}

// StaticToDynamicPolicies are the execute-time knobs of a static-to-dynamic
// route conversion. It selects no topics. DetectUnroutedCommitsDuration and
// OffsetSyncConcurrency apply only when consumerGroupCoordination is
// destination, where the conversion moves consumer-group offsets; they mirror
// the dynamic-to-static fields of the same name.
type StaticToDynamicPolicies struct {
	// RolloutTimeout bounds the gateway rollout. 0 means no deadline, except
	// that a replaced pod stuck past its termination deadline, or a Ready pod
	// that stays silent on /config, still fails the wait.
	RolloutTimeout time.Duration `yaml:"rolloutTimeout,omitempty" json:"rolloutTimeout,omitempty"`
	// DetectUnroutedCommitsDuration is the gap between the two post-fence committed-offset snapshots,
	// to catch a consumer committing to the source directly. 0 SKIPS the check; minimum 10s.
	DetectUnroutedCommitsDuration time.Duration `yaml:"detectUnroutedCommitsDuration,omitempty" json:"detectUnroutedCommitsDuration,omitempty"`
	// OffsetSyncConcurrency is how many workers, each with its own broker
	// connection, read and write consumer-group offsets, and read every source
	// group's committed topics when reconciling. 0 uses the built-in 8.
	OffsetSyncConcurrency int `yaml:"offsetSyncConcurrency,omitempty" json:"offsetSyncConcurrency,omitempty"`
	CommonPolicies        `yaml:",inline"`
}

// EffectiveOffsetSyncConcurrency resolves 0 to the built-in default.
func (p StaticToDynamicPolicies) EffectiveOffsetSyncConcurrency() int {
	if p.OffsetSyncConcurrency == 0 {
		return DefaultOffsetSyncConcurrency
	}
	return p.OffsetSyncConcurrency
}

// The values of staticToDynamicConversion.consumerGroupCoordination: which
// bound domain the converted route coordinates consumer groups on.
const (
	CoordinationSource      = "source"
	CoordinationDestination = "destination"
)

// StaticMigration migrates topics across a static route (AAO): every selected
// topic cuts over together.
type StaticMigration struct {
	Route RouteRef `yaml:"route" json:"route"`
	// TopicGroup pairs the topic selection that migrates. Exactly one entry
	// today.
	TopicGroup         []TopicGroupEntry `yaml:"topicGroup" json:"topicGroup"`
	ConsumerOffsetSync *OffsetSyncPause  `yaml:"consumerOffsetSync,omitempty" json:"consumerOffsetSync,omitempty"`
	Policies           StaticPolicies    `yaml:"policies,omitempty" json:"policies,omitempty"`
}

// DynamicMigration migrates topics across a dynamic route (TBM): topics cut
// over incrementally, promoting mirror topics at zero lag.
type DynamicMigration struct {
	Route      RouteRef          `yaml:"route" json:"route"`
	TopicGroup []TopicGroupEntry `yaml:"topicGroup" json:"topicGroup"`
	Policies   DynamicPolicies   `yaml:"policies,omitempty" json:"policies,omitempty"`
}

// DynamicToStaticConversion converts a fully-migrated dynamic route to a static
// route bound to Route.TargetStreamingDomain, carrying consumer-group offsets
// across. It selects no topics: the cluster link is its scope.
type DynamicToStaticConversion struct {
	Route    RouteRef                `yaml:"route" json:"route"`
	Policies DynamicToStaticPolicies `yaml:"policies,omitempty" json:"policies,omitempty"`
}

// StaticToDynamicConversion converts a static route to a dynamic route over the
// route's current streaming domain and Route.TargetStreamingDomain, so topics can
// then migrate incrementally. It selects no topics and moves no data.
type StaticToDynamicConversion struct {
	Route RouteRef `yaml:"route" json:"route"`
	// ConsumerGroupCoordination is where the converted dynamic route
	// coordinates consumer groups: "source" (the default when omitted) or
	// "destination".
	ConsumerGroupCoordination string                  `yaml:"consumerGroupCoordination,omitempty" json:"consumerGroupCoordination,omitempty"`
	Policies                  StaticToDynamicPolicies `yaml:"policies,omitempty" json:"policies,omitempty"`
}

// EffectiveCoordination resolves an omitted consumerGroupCoordination to source.
func (c StaticToDynamicConversion) EffectiveCoordination() string {
	if c.ConsumerGroupCoordination == "" {
		return CoordinationSource
	}
	return c.ConsumerGroupCoordination
}

// ReversibleStreamingDomain pins a gateway streaming domain to the cluster it
// reaches, by spec.source's or spec.target's clusterId.
type ReversibleStreamingDomain struct {
	Name      string `yaml:"name" json:"name"`
	ClusterID string `yaml:"clusterId" json:"clusterId"`
}

// ReversibleRouteRef names the static route a reversible migration flips, and
// pins each of its two streaming domains to a cluster, in any order. The pins
// carry no direction, so a flip back changes only writableOn. kcp cannot verify
// a pin against the Gateway CR; the reconcile checks catch a swapped pair from
// the live mirror rows only while the route is unfenced.
type ReversibleRouteRef struct {
	Name             string                      `yaml:"name" json:"name"`
	StreamingDomains []ReversibleStreamingDomain `yaml:"streamingDomains" json:"streamingDomains"`
}

// DomainFor returns the name of the entry pinned to clusterID, "" when none is.
func (r ReversibleRouteRef) DomainFor(clusterID string) string {
	for _, d := range r.StreamingDomains {
		if d.ClusterID == clusterID {
			return d.Name
		}
	}
	return ""
}

// ReversibleStaticPolicies are the execute-time knobs of a reversible static
// migration.
type ReversibleStaticPolicies struct {
	// LagThreshold is per topic: the sum of its partitions' mirror lags on the
	// copy being made writable.
	LagThreshold int `yaml:"lagThreshold,omitempty" json:"lagThreshold,omitempty"`
	// RolloutTimeout bounds the gateway rollout. 0 means no deadline.
	RolloutTimeout time.Duration `yaml:"rolloutTimeout,omitempty" json:"rolloutTimeout,omitempty"`
	// OffsetSyncConcurrency is how many workers, each with its own broker
	// connection, read every group's committed topics on each cluster when
	// reconciling. 0 uses the built-in 8.
	OffsetSyncConcurrency int `yaml:"offsetSyncConcurrency,omitempty" json:"offsetSyncConcurrency,omitempty"`
	// ConsumerOffsetSyncDrainDuration waits after fencing, before disabling
	// consumer offset sync. 0 means no wait; it has no effect unless
	// consumerOffsetSync.pause is set.
	ConsumerOffsetSyncDrainDuration time.Duration `yaml:"consumerOffsetSyncDrainDuration,omitempty" json:"consumerOffsetSyncDrainDuration,omitempty"`
	CommonPolicies                  `yaml:",inline"`
}

// EffectiveOffsetSyncConcurrency resolves 0 to the built-in default.
func (p ReversibleStaticPolicies) EffectiveOffsetSyncConcurrency() int {
	return effectiveOffsetSyncConcurrency(p.OffsetSyncConcurrency)
}

// ReversibleStaticMigration moves topics and their clients across a static
// route by reversing each mirror on a bidirectional cluster link, so every topic
// stays mirrored back and the move can be undone. WritableOn names the domain
// the topics must be writable on when the run ends.
type ReversibleStaticMigration struct {
	Route      ReversibleRouteRef `yaml:"route" json:"route"`
	WritableOn string             `yaml:"writableOn" json:"writableOn"`
	// ConsumerOffsetSync with pause makes kcp turn the link's offset sync off
	// on both copies right after the fence, after an optional drain, and
	// restore each copy to its declared baseline after the switch. The link
	// carries consumer offsets; kcp never writes them. Without pause, kcp
	// leaves sync alone.
	ConsumerOffsetSync *ReversibleOffsetSync    `yaml:"consumerOffsetSync,omitempty" json:"consumerOffsetSync,omitempty"`
	TopicGroup         []TopicGroupEntry        `yaml:"topicGroup" json:"topicGroup"`
	Policies           ReversibleStaticPolicies `yaml:"policies,omitempty" json:"policies,omitempty"`
}

// ReversibleOffsetSync opts in to pausing the link's offset sync for the
// cutover. Baseline declares, per copy of the bidirectional link, the
// consumer.offset.sync.enable value before the migration started ("enabled" or
// "disabled"), and is required with Pause. kcp restores each copy to it at the
// end of a run: a rerun cannot read it back, because sync off mid-cutover may
// be kcp's own pause. A copy declared disabled carries no offsets into its
// cluster, so consumers there start from auto.offset.reset.
type ReversibleOffsetSync struct {
	Pause    bool                         `yaml:"pause,omitempty" json:"pause,omitempty"`
	Baseline ReversibleOffsetSyncBaseline `yaml:"baseline,omitempty" json:"baseline,omitempty"`
}

// ReversibleOffsetSyncBaseline is the declared value for spec.source's copy of
// the link and for spec.target's.
type ReversibleOffsetSyncBaseline struct {
	Source string `yaml:"source" json:"source"`
	Target string `yaml:"target" json:"target"`
}

// setSections returns the keys of the sections present, in canonical order.
func (s GatewaySpec) setSections() []string {
	var set []string
	if s.StaticMigration != nil {
		set = append(set, SectionStaticMigration)
	}
	if s.DynamicMigration != nil {
		set = append(set, SectionDynamicMigration)
	}
	if s.DynamicToStaticConversion != nil {
		set = append(set, SectionDynamicToStaticConversion)
	}
	if s.StaticToDynamicConversion != nil {
		set = append(set, SectionStaticToDynamicConversion)
	}
	if s.ReversibleStaticMigration != nil {
		set = append(set, SectionReversibleStaticMigration)
	}
	return set
}

// MigrationType returns the declared type, or "" unless exactly one section is
// set. It is the only code that inspects which section is present: all dispatch
// goes through it.
func (s GatewaySpec) MigrationType() MigrationType {
	if len(s.setSections()) != 1 {
		return ""
	}
	switch {
	case s.StaticMigration != nil:
		return MigrationTypeStatic
	case s.DynamicMigration != nil:
		return MigrationTypeDynamic
	case s.DynamicToStaticConversion != nil:
		return MigrationTypeDynamicToStatic
	case s.StaticToDynamicConversion != nil:
		return MigrationTypeStaticToDynamic
	case s.ReversibleStaticMigration != nil:
		return MigrationTypeReversibleStatic
	}
	return ""
}

// DeclaredRoute returns the declared section's route, or the zero RouteRef. For
// a reversible migration it is the route and the domain it ends up bound to,
// writableOn.
func (s GatewaySpec) DeclaredRoute() RouteRef {
	switch s.MigrationType() {
	case MigrationTypeStatic:
		return s.StaticMigration.Route
	case MigrationTypeDynamic:
		return s.DynamicMigration.Route
	case MigrationTypeDynamicToStatic:
		return s.DynamicToStaticConversion.Route
	case MigrationTypeStaticToDynamic:
		return s.StaticToDynamicConversion.Route
	case MigrationTypeReversibleStatic:
		m := s.ReversibleStaticMigration
		return RouteRef{Name: m.Route.Name, TargetStreamingDomain: m.WritableOn}
	}
	return RouteRef{}
}

// DeclaredCommonPolicies returns the declared section's common policies, or the
// zero value when no (or several) sections are declared.
func (s GatewaySpec) DeclaredCommonPolicies() CommonPolicies {
	switch s.MigrationType() {
	case MigrationTypeStatic:
		return s.StaticMigration.Policies.CommonPolicies
	case MigrationTypeDynamic:
		return s.DynamicMigration.Policies.CommonPolicies
	case MigrationTypeDynamicToStatic:
		return s.DynamicToStaticConversion.Policies.CommonPolicies
	case MigrationTypeStaticToDynamic:
		return s.StaticToDynamicConversion.Policies.CommonPolicies
	case MigrationTypeReversibleStatic:
		return s.ReversibleStaticMigration.Policies.CommonPolicies
	}
	return CommonPolicies{}
}

// DeclaredTopicGroup returns the declared migration's topic selection; nil for
// a conversion (which selects no topics) or an undeclared type.
func (s GatewaySpec) DeclaredTopicGroup() []TopicGroupEntry {
	switch s.MigrationType() {
	case MigrationTypeStatic:
		return s.StaticMigration.TopicGroup
	case MigrationTypeDynamic:
		return s.DynamicMigration.TopicGroup
	case MigrationTypeReversibleStatic:
		return s.ReversibleStaticMigration.TopicGroup
	}
	return nil
}

// DeclaredOffsetSync returns the static migration's offset-sync pause and its
// declared baseline; (false, "") for every other type.
func (s GatewaySpec) DeclaredOffsetSync() (pause bool, baseline string) {
	if s.MigrationType() == MigrationTypeStatic && s.StaticMigration.ConsumerOffsetSync != nil {
		c := s.StaticMigration.ConsumerOffsetSync
		return c.Pause, c.Baseline
	}
	return false, ""
}

// ValidatePolicies validates the declared section's policies. It is exported
// because `kcp migration cutover execute` re-validates after applying command-line
// overrides, which can introduce a value the manifest itself never carried.
// With no (or several) sections declared it returns nil: Validate reports that.
func (s GatewaySpec) ValidatePolicies() []error {
	switch s.MigrationType() {
	case MigrationTypeStatic:
		return s.StaticMigration.Policies.Validate("spec." + SectionStaticMigration + ".policies")
	case MigrationTypeDynamic:
		return s.DynamicMigration.Policies.Validate("spec." + SectionDynamicMigration + ".policies")
	case MigrationTypeDynamicToStatic:
		return s.DynamicToStaticConversion.Policies.Validate("spec." + SectionDynamicToStaticConversion + ".policies")
	case MigrationTypeStaticToDynamic:
		return s.StaticToDynamicConversion.Policies.Validate("spec." + SectionStaticToDynamicConversion + ".policies")
	case MigrationTypeReversibleStatic:
		return s.ReversibleStaticMigration.Policies.Validate("spec." + SectionReversibleStaticMigration + ".policies")
	}
	return nil
}

// PolicyLogArgs renders the declared section's policy as slog key/value pairs
// for the audit log line.
func (s GatewaySpec) PolicyLogArgs() []any {
	switch s.MigrationType() {
	case MigrationTypeStatic:
		return s.StaticMigration.Policies.LogArgs()
	case MigrationTypeDynamic:
		return s.DynamicMigration.Policies.LogArgs()
	case MigrationTypeDynamicToStatic:
		return s.DynamicToStaticConversion.Policies.LogArgs()
	case MigrationTypeStaticToDynamic:
		return s.StaticToDynamicConversion.Policies.LogArgs()
	case MigrationTypeReversibleStatic:
		return s.ReversibleStaticMigration.Policies.LogArgs()
	}
	return nil
}

// logArgs spells out the common policy fields for the audit log; each policies
// type's exported LogArgs appends its own fields to it, so each type's fields
// are spelled out in exactly one place and a new field cannot silently drop out.
func (p CommonPolicies) logArgs() []any {
	return []any{"hot_reload_timeout", p.HotReloadTimeout, "gateway_config_port", p.GatewayConfigPort}
}

func (p StaticPolicies) LogArgs() []any {
	return append([]any{
		"lag_threshold", p.LagThreshold,
		"promote_batch_size", p.PromoteBatchSize,
		"rollout_timeout", p.RolloutTimeout,
		"detect_unrouted_producers_duration", p.DetectUnroutedProducersDuration,
		"consumer_offset_sync_drain_duration", p.ConsumerOffsetSyncDrainDuration,
	}, p.logArgs()...)
}

func (p DynamicPolicies) LogArgs() []any {
	return append([]any{
		"lag_threshold", p.LagThreshold,
		"promote_batch_size", p.PromoteBatchSize,
		"rollout_timeout", p.RolloutTimeout,
		"detect_unrouted_producers_duration", p.DetectUnroutedProducersDuration,
	}, p.logArgs()...)
}

func (p DynamicToStaticPolicies) LogArgs() []any {
	return append([]any{
		"rollout_timeout", p.RolloutTimeout,
		"detect_unrouted_commits_duration", p.DetectUnroutedCommitsDuration,
		"offset_sync_concurrency", p.EffectiveOffsetSyncConcurrency(),
	}, p.logArgs()...)
}

func (p StaticToDynamicPolicies) LogArgs() []any {
	return append([]any{
		"rollout_timeout", p.RolloutTimeout,
		"detect_unrouted_commits_duration", p.DetectUnroutedCommitsDuration,
		"offset_sync_concurrency", p.EffectiveOffsetSyncConcurrency(),
	}, p.logArgs()...)
}

func (p ReversibleStaticPolicies) LogArgs() []any {
	return append([]any{
		"lag_threshold", p.LagThreshold,
		"rollout_timeout", p.RolloutTimeout,
		"offset_sync_concurrency", p.EffectiveOffsetSyncConcurrency(),
		"consumer_offset_sync_drain_duration", p.ConsumerOffsetSyncDrainDuration,
	}, p.logArgs()...)
}

// --- validation ---

func (p CommonPolicies) validate(path string) []error {
	var errs []error
	if p.HotReloadTimeout < 0 {
		errs = append(errs, fmt.Errorf("%s.hotReloadTimeout: must not be negative (0 uses the built-in default)", path))
	}
	if p.GatewayConfigPort < 0 {
		errs = append(errs, fmt.Errorf("%s.gatewayConfigPort: must not be negative (0 uses the default port)", path))
	}
	return errs
}

func validateLag(path string, lag int) []error {
	if lag < 0 {
		return []error{fmt.Errorf("%s.lagThreshold: must not be negative", path)}
	}
	return nil
}

func validateLagAndBatch(path string, lag, batch int) []error {
	errs := validateLag(path, lag)
	if batch < 0 {
		errs = append(errs, fmt.Errorf("%s.promoteBatchSize: must not be negative (0 promotes all at once)", path))
	}
	return errs
}

func validateRollout(path string, d time.Duration) []error {
	if d < 0 {
		return []error{fmt.Errorf("%s.rolloutTimeout: must not be negative (0 means no deadline)", path)}
	}
	return nil
}

func validateDetectProducers(path string, d time.Duration) []error {
	switch {
	case d < 0:
		return []error{fmt.Errorf("%s.detectUnroutedProducersDuration: must not be negative (0 skips the check)", path)}
	case d > 0 && d < minDetectionWindow:
		return []error{fmt.Errorf(
			"%s.detectUnroutedProducersDuration: must be at least %s when set (0 skips the check) — a shorter window cannot span a producer's metadata refresh",
			path, minDetectionWindow)}
	}
	return nil
}

// Validate checks the static policies. path is the field path of the policies
// block, e.g. "spec.staticMigration.policies".
func (p StaticPolicies) Validate(path string) []error {
	errs := validateLagAndBatch(path, p.LagThreshold, p.PromoteBatchSize)
	errs = append(errs, validateRollout(path, p.RolloutTimeout)...)
	errs = append(errs, validateDetectProducers(path, p.DetectUnroutedProducersDuration)...)
	if p.ConsumerOffsetSyncDrainDuration < 0 {
		errs = append(errs, fmt.Errorf("%s.consumerOffsetSyncDrainDuration: must not be negative (0 means no wait)", path))
	}
	return append(errs, p.validate(path)...)
}

// Validate checks the dynamic policies.
func (p DynamicPolicies) Validate(path string) []error {
	errs := validateLagAndBatch(path, p.LagThreshold, p.PromoteBatchSize)
	errs = append(errs, validateRollout(path, p.RolloutTimeout)...)
	errs = append(errs, validateDetectProducers(path, p.DetectUnroutedProducersDuration)...)
	return append(errs, p.validate(path)...)
}

// validateConversionOffsetPolicies checks the commit-detection window and the
// offset-sync concurrency, shared by both conversions that move group offsets.
func validateConversionOffsetPolicies(path string, detect time.Duration, concurrency int) []error {
	var errs []error
	switch d := detect; {
	case d < 0:
		errs = append(errs, fmt.Errorf("%s.detectUnroutedCommitsDuration: must not be negative (0 skips the check)", path))
	case d > 0 && d < minDetectionWindow:
		errs = append(errs, fmt.Errorf(
			"%s.detectUnroutedCommitsDuration: must be at least %s when set (0 skips the check) — a shorter window can miss a consumer on default auto-commit settings",
			path, minDetectionWindow))
	}
	errs = append(errs, validateOffsetSyncConcurrency(path, concurrency)...)
	return errs
}

// Validate checks the conversion policies.
func (p DynamicToStaticPolicies) Validate(path string) []error {
	errs := validateRollout(path, p.RolloutTimeout)
	errs = append(errs, validateConversionOffsetPolicies(path, p.DetectUnroutedCommitsDuration, p.OffsetSyncConcurrency)...)
	return append(errs, p.validate(path)...)
}

// Validate checks the static-to-dynamic conversion policies.
func (p StaticToDynamicPolicies) Validate(path string) []error {
	errs := validateRollout(path, p.RolloutTimeout)
	errs = append(errs, validateConversionOffsetPolicies(path, p.DetectUnroutedCommitsDuration, p.OffsetSyncConcurrency)...)
	return append(errs, p.validate(path)...)
}

// Validate checks the reversible static policies.
func (p ReversibleStaticPolicies) Validate(path string) []error {
	errs := validateLag(path, p.LagThreshold)
	errs = append(errs, validateRollout(path, p.RolloutTimeout)...)
	errs = append(errs, validateOffsetSyncConcurrency(path, p.OffsetSyncConcurrency)...)
	if p.ConsumerOffsetSyncDrainDuration < 0 {
		errs = append(errs, fmt.Errorf("%s.consumerOffsetSyncDrainDuration: must not be negative (0 means no wait)", path))
	}
	return append(errs, p.validate(path)...)
}

func validateOffsetSyncConcurrency(path string, n int) []error {
	if n < 0 {
		return []error{fmt.Errorf("%s.offsetSyncConcurrency: must not be negative (0 uses the built-in %d)", path, DefaultOffsetSyncConcurrency)}
	}
	return nil
}

func validateRouteRef(path string, r RouteRef) []error {
	var errs []error
	if blank(r.Name) {
		errs = append(errs, fmt.Errorf("%s.name: must not be blank", path))
	}
	if blank(r.TargetStreamingDomain) {
		errs = append(errs, fmt.Errorf("%s.targetStreamingDomain: must not be blank", path))
	}
	return errs
}

func validateReversibleRoute(path string, r ReversibleRouteRef, sourceID, targetID string) []error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	if blank(r.Name) {
		add("%s.name: must not be empty", path)
	}
	domains := path + ".streamingDomains"
	if len(r.StreamingDomains) != 2 {
		add("%s: must have exactly two entries (got %d)", domains, len(r.StreamingDomains))
	}
	names, ids := map[string]bool{}, map[string]bool{}
	for i, d := range r.StreamingDomains {
		entry := fmt.Sprintf("%s[%d]", domains, i)
		switch {
		case blank(d.Name):
			add("%s.name: must not be empty", entry)
		case names[d.Name]:
			add("%s: names must differ (both %q)", domains, d.Name)
		}
		names[d.Name] = true
		switch {
		case blank(d.ClusterID):
			add("%s.clusterId: must not be empty", entry)
		case ids[d.ClusterID]:
			add("%s: clusterIds must differ (both %q)", domains, d.ClusterID)
		case d.ClusterID != sourceID && d.ClusterID != targetID:
			add("%s.clusterId: %q is neither spec.source.clusterId (%q) nor spec.target.clusterId (%q)", entry, d.ClusterID, sourceID, targetID)
		}
		ids[d.ClusterID] = true
	}
	return errs
}

func validateWritableOn(path string, m *ReversibleStaticMigration) []error {
	if blank(m.WritableOn) {
		return []error{fmt.Errorf("%s: must not be empty", path)}
	}
	var names []string
	for _, d := range m.Route.StreamingDomains {
		if d.Name == m.WritableOn {
			return nil
		}
		if !blank(d.Name) {
			names = append(names, d.Name)
		}
	}
	return []error{fmt.Errorf("%s: %q is not the name of a route.streamingDomains entry (%s)", path, m.WritableOn, strings.Join(names, ", "))}
}

// validateTopicGroup applies the structural rules for a migration's topic
// selection: exactly one entry with at least one of topics/topicPatterns on it,
// each pattern compiling as an anchored RE2 full-match.
func validateTopicGroup(path string, entries []TopicGroupEntry) []error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if len(entries) != 1 {
		add("%s: must have exactly one entry (got %d)", path, len(entries))
		if len(entries) == 0 {
			return errs
		}
	}
	e := entries[0]
	entry := path + "[0]"
	if e.Topics == nil && e.TopicPatterns == nil {
		add("%s: at least one of topics or topicPatterns is required", entry)
	}
	if e.Topics != nil {
		errs = append(errs, validateSelection(entry+".topics", *e.Topics)...)
	}
	if e.TopicPatterns != nil {
		errs = append(errs, validateSelection(entry+".topicPatterns", *e.TopicPatterns)...)
		for i, pat := range *e.TopicPatterns {
			if blank(pat) {
				continue
			}
			if _, err := anchoredPattern(pat); err != nil {
				add("%s.topicPatterns[%d]: not a valid regular expression: %v", entry, i, err)
			}
		}
	}
	return errs
}

func validateOffsetSyncPause(path string, c *OffsetSyncPause) []error {
	if c == nil {
		return nil
	}
	switch b := c.Baseline; {
	case b == "":
		if c.Pause {
			return []error{fmt.Errorf("%s.baseline: required when pause is set; must be %q or %q",
				path, OffsetSyncBaselineEnabled, OffsetSyncBaselineDisabled)}
		}
	case b != OffsetSyncBaselineEnabled && b != OffsetSyncBaselineDisabled:
		return []error{fmt.Errorf("%s.baseline: must be %q or %q (got %q)",
			path, OffsetSyncBaselineEnabled, OffsetSyncBaselineDisabled, b)}
	}
	return nil
}

func validateReversibleOffsetSync(path string, c *ReversibleOffsetSync) []error {
	if c == nil {
		return nil
	}
	var errs []error
	for _, side := range []struct{ name, value string }{{"source", c.Baseline.Source}, {"target", c.Baseline.Target}} {
		p := path + ".baseline." + side.name
		switch side.value {
		case OffsetSyncBaselineEnabled, OffsetSyncBaselineDisabled:
		case "":
			if c.Pause {
				errs = append(errs, fmt.Errorf("%s: required; must be %q or %q", p, OffsetSyncBaselineEnabled, OffsetSyncBaselineDisabled))
			}
		default:
			errs = append(errs, fmt.Errorf("%s: must be %q or %q (got %q)", p, OffsetSyncBaselineEnabled, OffsetSyncBaselineDisabled, side.value))
		}
	}
	return errs
}

// validateSection requires exactly one section and applies that section's
// rules.
func (s GatewaySpec) validateSection() []error {
	set := s.setSections()
	if len(set) != 1 {
		found := "none"
		if len(set) > 0 {
			found = strings.Join(set, ", ")
		}
		return []error{fmt.Errorf("spec: exactly one of %s is required (found: %s)", strings.Join(sectionKeys, ", "), found)}
	}

	var errs []error
	switch s.MigrationType() {
	case MigrationTypeStatic:
		p := "spec." + SectionStaticMigration
		m := s.StaticMigration
		errs = append(errs, validateRouteRef(p+".route", m.Route)...)
		errs = append(errs, validateTopicGroup(p+".topicGroup", m.TopicGroup)...)
		errs = append(errs, validateOffsetSyncPause(p+".consumerOffsetSync", m.ConsumerOffsetSync)...)
		errs = append(errs, m.Policies.Validate(p+".policies")...)
	case MigrationTypeDynamic:
		p := "spec." + SectionDynamicMigration
		m := s.DynamicMigration
		errs = append(errs, validateRouteRef(p+".route", m.Route)...)
		errs = append(errs, validateTopicGroup(p+".topicGroup", m.TopicGroup)...)
		errs = append(errs, m.Policies.Validate(p+".policies")...)
	case MigrationTypeDynamicToStatic:
		p := "spec." + SectionDynamicToStaticConversion
		m := s.DynamicToStaticConversion
		errs = append(errs, validateRouteRef(p+".route", m.Route)...)
		errs = append(errs, m.Policies.Validate(p+".policies")...)
	case MigrationTypeStaticToDynamic:
		p := "spec." + SectionStaticToDynamicConversion
		m := s.StaticToDynamicConversion
		errs = append(errs, validateRouteRef(p+".route", m.Route)...)
		if c := m.ConsumerGroupCoordination; c != "" && c != CoordinationSource && c != CoordinationDestination {
			errs = append(errs, fmt.Errorf("%s.consumerGroupCoordination: must be %q or %q (got %q)", p, CoordinationSource, CoordinationDestination, c))
		}
		errs = append(errs, m.Policies.Validate(p+".policies")...)
	case MigrationTypeReversibleStatic:
		p := "spec." + SectionReversibleStaticMigration
		m := s.ReversibleStaticMigration
		errs = append(errs, validateReversibleRoute(p+".route", m.Route, s.Source.ClusterID, s.Target.ClusterID)...)
		errs = append(errs, validateWritableOn(p+".writableOn", m)...)
		errs = append(errs, validateReversibleOffsetSync(p+".consumerOffsetSync", m.ConsumerOffsetSync)...)
		errs = append(errs, validateTopicGroup(p+".topicGroup", m.TopicGroup)...)
		errs = append(errs, m.Policies.Validate(p+".policies")...)
	}
	return errs
}
