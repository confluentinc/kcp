package reconcile

// MigrationType is the migration the operator declared. It mirrors
// manifest.MigrationType's values: the reconcile core does not import manifest,
// so the migplan layer maps one onto the other. STATIC is the all-at-once
// strategy (reconcileStatic), DYNAMIC the topic-based one (reconcileDynamic),
// DYNAMIC_TO_STATIC the route conversion (ReconcileConvert), STATIC_TO_DYNAMIC the
// static-to-dynamic route conversion, REVERSIBLE_STATIC the reversible static
// migration (ReconcileReversibleStatic).
type MigrationType string

const (
	TypeStatic           MigrationType = "STATIC"
	TypeDynamic          MigrationType = "DYNAMIC"
	TypeDynamicToStatic  MigrationType = "DYNAMIC_TO_STATIC"
	TypeStaticToDynamic  MigrationType = "STATIC_TO_DYNAMIC"
	TypeReversibleStatic MigrationType = "REVERSIBLE_STATIC"
)

// sectionKey is the manifest section that declares this type, for refusals that
// must name the declaration the operator actually wrote ("" for an unknown type).
func (t MigrationType) sectionKey() string {
	switch t {
	case TypeStatic:
		return "staticMigration"
	case TypeDynamic:
		return "dynamicMigration"
	case TypeDynamicToStatic:
		return "dynamicToStaticConversion"
	case TypeStaticToDynamic:
		return "staticToDynamicConversion"
	case TypeReversibleStatic:
		return "reversibleStaticMigration"
	}
	return ""
}

// PlanMode is the strategy a Plan was reconciled under, and what
// migplan.Result.Mode carries. It is distinct from RouteMode on purpose:
// "convert-to-static" and "convert-to-dynamic" are plan shapes with no
// route-mode equivalent.
type PlanMode string

const (
	ModeStatic           PlanMode = "static"
	ModeDynamic          PlanMode = "dynamic"
	ModeConvertToStatic  PlanMode = "convert-to-static"
	ModeConvertToDynamic PlanMode = "convert-to-dynamic"
	// ModeReversibleStatic artifacts are the static route's: FenceRules a
	// {fence: …} block, SwitchoverRules and RollbackFenceRules a whole route.
	ModeReversibleStatic PlanMode = "reversible-static"
)

// RouteMode is the Gateway route's own mode (the CR's `mode` field, or the
// mode inferred from its streaming-domain binding).
type RouteMode string

const (
	RouteModeStatic  RouteMode = "static"
	RouteModeDynamic RouteMode = "dynamic"
)
