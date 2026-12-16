package reconcile

import (
	"fmt"
	"strings"
)

// Precondition names of the static-to-dynamic conversion.
const (
	toDynamicTypeCheckName      = "conversion target is dynamic"
	toDynamicSourceCheckName    = "route is static on the source domain"
	toDynamicFenceCheckName     = "route carries no fence"
	toDynamicOffsetSyncName     = "consumer offset sync disabled on link"
	toDynamicCanonicalCheckName = "dynamic route is kcp's starting shape"
	toDynamicHostStrategyName   = "route uses the host (SNI) broker identification strategy"
	toDynamicClientTLSName      = "route has client TLS"
	toDynamicNothingToDoName    = "route is already kcp's starting dynamic route"
)

// ReconcileStaticToDynamic reconciles a static-to-dynamic route conversion
// (spec.staticToDynamicConversion): a static route still bound to its source
// domain becomes kcp's starting dynamic route (BuildConvertedDynamicRoute),
// with every topic still routed to the source. Nothing moves; a topic-based
// migration (dynamicMigration) can then start from that route.
//
// A static route is refused unless it is bound to the source, the target
// domain is staged (declared with one bootstrap server id, auth pre-staged on
// the route, its secrets present), the route carries no fence, it uses the
// host (SNI) strategy with client TLS, the link's consumer offset sync is off
// and the clusters are the declared ones. Every failing check is reported
// together. On success the artifacts are the converted route and the
// start-of-run static route for a rollback.
//
// A dynamic route that is exactly kcp's starting shape is a completed
// conversion: nothing to do. Any other dynamic route is refused: kcp does not
// rewrite a dynamic route it did not produce.
func ReconcileStaticToDynamic(in ReconcileInput, gw *GatewayConfig, offsetSyncEnabled bool, ids ClusterIDs, missingSecrets []string, secretCheckSkipped string) *Plan {
	return applyGatewaySync(reconcileStaticToDynamic(in, gw, offsetSyncEnabled, ids, missingSecrets, secretCheckSkipped), gw)
}

func reconcileStaticToDynamic(in ReconcileInput, gw *GatewayConfig, offsetSyncEnabled bool, ids ClusterIDs, missingSecrets []string, secretCheckSkipped string) *Plan {
	report := Report{}
	refused := func() *Plan { return &Plan{Report: report, Mode: ModeConvertToDynamic} }

	// This strategy is the static-to-dynamic conversion only; any other
	// declared type must never run it, nor be told a dynamic route is "nothing
	// to do".
	if in.Type != TypeStaticToDynamic {
		report.Preconditions = []PreconditionResult{fail(toDynamicTypeCheckName, fmt.Sprintf(
			"the declared type is %q; this strategy runs a static-to-dynamic conversion only", in.Type))}
		return refused()
	}

	if gw == nil || gw.Route == nil || gw.Route.Name != in.Route {
		report.Preconditions = []PreconditionResult{fail("route exists", fmt.Sprintf("route %q not found in the gateway CR", in.Route))}
		return refused()
	}
	rc := gw.Route

	switch rc.Mode {
	case RouteModeDynamic:
		if deviation := dynamicDeviation(gw, in.TargetDomain); deviation != "" {
			report.Preconditions = []PreconditionResult{fail(toDynamicCanonicalCheckName, fmt.Sprintf(
				"route %q is dynamic but not the shape staticToDynamicConversion produces (%s); kcp does not rewrite a dynamic route it did not produce. If a topic-based migration is under way, run dynamicMigration instead",
				rc.Name, deviation))}
			return refused()
		}
		report.Preconditions = []PreconditionResult{pass(toDynamicNothingToDoName)}
		return &Plan{Report: report, Mode: ModeConvertToDynamic, NothingToDo: true}
	case RouteModeStatic:
	default:
		report.Preconditions = []PreconditionResult{fail(toDynamicSourceCheckName, fmt.Sprintf(
			"route %q is %q; staticToDynamicConversion converts a static route", rc.Name, rc.Mode))}
		return refused()
	}

	sourceCheck, source, sourceID := staticSourceCheck(rc, in.TargetDomain)
	report.Preconditions = append(report.Preconditions, sourceCheck)

	targetCheck, targetID := targetDomainBootstrapCheck(in, gw)
	report.Preconditions = append(report.Preconditions,
		targetCheck,
		stagedAuthCheck(in, rc),
		stagedSecretsCheck(in, missingSecrets, secretCheckSkipped),
		noFenceToDropCheck(rc),
		hostStrategyCheck(rc),
		clientTLSCheck(rc),
	)

	if offsetSyncEnabled {
		report.Preconditions = append(report.Preconditions, fail(toDynamicOffsetSyncName,
			"consumer offset sync is enabled on the cluster link; disable it before running staticToDynamicConversion: a dynamic route requires it off"))
	} else {
		report.Preconditions = append(report.Preconditions, pass(toDynamicOffsetSyncName))
	}

	report.Preconditions = checkClusterIdentities(report.Preconditions, in, ids)
	if report.Refused() {
		return refused()
	}

	converted, err := BuildConvertedDynamicRoute(rc.Raw, source, sourceID, in.TargetDomain, targetID)
	if err != nil {
		report.Preconditions = append(report.Preconditions, fail("converted route builds", err.Error()))
		return refused()
	}
	restore, err := BuildRestoreStaticRoute(rc.Raw)
	if err != nil {
		report.Preconditions = append(report.Preconditions, fail("restore route builds", err.Error()))
		return refused()
	}

	report.ConvertToDynamic = true
	return &Plan{Report: report, Mode: ModeConvertToDynamic, Artifacts: &Artifacts{
		SwitchoverRules: converted,
		RestoreRoute:    restore,
		RollbackAllowed: true,
	}}
}

// staticSourceCheck checks that the static route is bound to a domain other
// than the target, through a bootstrap server id, and returns that domain and
// id. A static route has no BoundDomains: its binding is streamingDomain.
func staticSourceCheck(rc *RouteConfig, targetDomain string) (PreconditionResult, string, string) {
	sd, _ := mapField(rc.Raw, "streamingDomain")
	name, id := stringField(sd, "name"), stringField(sd, "bootstrapServerId")
	switch {
	case name == "":
		return fail(toDynamicSourceCheckName, fmt.Sprintf(
			"route %q is static but has no streamingDomain binding", rc.Name)), "", ""
	case name == targetDomain:
		return fail(toDynamicSourceCheckName, fmt.Sprintf(
			"route %q is static on the target domain %q; staticToDynamicConversion converts a route still on the source, and a finished all-at-once migration is out of scope",
			rc.Name, targetDomain)), "", ""
	case id == "":
		return fail(toDynamicSourceCheckName, fmt.Sprintf(
			"route %q's streamingDomain binds %q with no bootstrapServerId; the dynamic route needs it for the source", rc.Name, name)), "", ""
	}
	return pass(toDynamicSourceCheckName), name, id
}

// noFenceToDropCheck refuses any route-level fence that blocks something,
// kcp's own included, and any rules.fencing entry: the converted route drops
// both, so converting would silently lift them.
func noFenceToDropCheck(rc *RouteConfig) PreconditionResult {
	var found []string
	if v, present := rc.Raw["fence"]; present && v != nil {
		f, isMap := v.(map[string]any)
		switch {
		case isMap && isUnfencedStatic(f):
		case isMap && isKcpStaticFence(f):
			found = append(found, fmt.Sprintf("kcp's all-at-once fence (%s)", renderFence(f)))
		case isMap:
			found = append(found, fmt.Sprintf("a fence kcp didn't write (%s)", renderFence(f)))
		default:
			found = append(found, fmt.Sprintf("a fence kcp didn't write (%v)", v))
		}
	}
	if fencing := rc.Rules["fencing"]; !isEmptyValue(fencing) {
		if entries, ok := fencing.([]any); ok {
			found = append(found, fmt.Sprintf("rules.fencing with %d entr(ies) (%s)", len(entries), renderFences(entries)))
		} else {
			found = append(found, fmt.Sprintf("rules.fencing (%v)", fencing))
		}
	}
	if len(found) == 0 {
		return pass(toDynamicFenceCheckName)
	}
	return fail(toDynamicFenceCheckName, fmt.Sprintf(
		"route %q carries %s; remove it before converting; converting would drop it", rc.Name, strings.Join(found, " and ")))
}

// hostStrategyCheck refuses any broker identification strategy but host
// (SNI): the Gateway rejects a dynamic route on the port strategy at startup.
func hostStrategyCheck(rc *RouteConfig) PreconditionResult {
	strategy, _ := mapField(rc.Raw, "brokerIdentificationStrategy")
	typ := stringField(strategy, "type")
	switch {
	case strings.EqualFold(typ, "host"):
		return pass(toDynamicHostStrategyName)
	case strings.EqualFold(typ, "port"):
		return fail(toDynamicHostStrategyName, fmt.Sprintf(
			"route %q uses the port broker identification strategy, which the Gateway rejects on a dynamic route; switch the static route to host (SNI) first. That changes the broker addresses clients connect to and needs client TLS, so it is a client-facing change made outside kcp",
			rc.Name))
	}
	return fail(toDynamicHostStrategyName, fmt.Sprintf(
		"route %q's brokerIdentificationStrategy.type is %q; a dynamic route needs the host (SNI) strategy", rc.Name, typ))
}

// clientTLSCheck refuses a route with no security.client.tls: the host (SNI)
// strategy a dynamic route needs requires client-to-gateway TLS.
func clientTLSCheck(rc *RouteConfig) PreconditionResult {
	security, _ := mapField(rc.Raw, "security")
	client, _ := mapField(security, "client")
	if tls, ok := mapField(client, "tls"); ok && len(tls) > 0 {
		return pass(toDynamicClientTLSName)
	}
	return fail(toDynamicClientTLSName, fmt.Sprintf(
		"route %q has no security.client.tls; the host (SNI) strategy a dynamic route needs requires client-to-gateway TLS", rc.Name))
}

// dynamicDeviation returns the first way the dynamic route differs from kcp's
// starting shape for targetDomain (see BuildConvertedDynamicRoute), or "" when
// it is that shape. The source domain is the route's other bound domain. Each
// binding's bootstrap server id must be one the CR declares for that domain;
// the source's original id is not known once the route is dynamic. The
// security block is not compared.
func dynamicDeviation(gw *GatewayConfig, targetDomain string) string {
	rc := gw.Route
	sds, _ := sliceField(rc.Raw, "streamingDomains")
	if len(sds) != 2 {
		return fmt.Sprintf("it binds %d streaming domains, not the source and the target", len(sds))
	}
	declared := staticDomainBootstrapIDs(gw)
	var source string
	targetBound := false
	for _, raw := range sds {
		sd, ok := raw.(map[string]any)
		if !ok {
			return fmt.Sprintf("a streamingDomains entry is not a mapping (%v)", raw)
		}
		name, id := stringField(sd, "name"), stringField(sd, "bootstrapServerId")
		if name == targetDomain {
			if targetBound {
				return fmt.Sprintf("it binds the target domain %q twice", targetDomain)
			}
			targetBound = true
		} else {
			source = name
		}
		if _, ok := declared[name][id]; !ok {
			return fmt.Sprintf("its binding of %q uses bootstrap server id %q, which spec.streamingDomains does not declare for it", name, id)
		}
	}
	if !targetBound {
		return fmt.Sprintf("it does not bind the target domain %q", targetDomain)
	}

	rt, _ := ParseRules(routingParent(rc.Rules))
	if group := rt.CoordinationGroup(); group != source {
		return fmt.Sprintf("coordination.group is %q, not the source domain %q", group, source)
	}
	routing := rt.routing()
	conds, _ := sliceField(routing, "conditions")
	if len(conds) != 1 {
		return fmt.Sprintf("rules.routing.conditions has %d entries, not the single catch-all to the source", len(conds))
	}
	if cond, ok := conds[0].(map[string]any); !ok || !isCatchAllTo(cond, source) {
		return fmt.Sprintf("rules.routing.conditions[0] is not the catch-all {topicPatterns: [%q], streamingDomain: %s}", catchAllPattern, source)
	}
	if !isEmptyValue(routing["default"]) {
		return "rules.routing.default is set"
	}
	if !isEmptyValue(rc.Rules["fencing"]) {
		return "rules.fencing is not empty"
	}
	if v, present := rc.Raw["fence"]; present && v != nil {
		if f, isMap := v.(map[string]any); !isMap || !isUnfencedStatic(f) {
			return fmt.Sprintf("it carries a route-level fence (%v)", v)
		}
	}
	return ""
}

// isCatchAllTo reports whether cond is exactly {topicPatterns: [".*"],
// streamingDomain: domain}.
func isCatchAllTo(cond map[string]any, domain string) bool {
	patterns, _ := sliceField(cond, "topicPatterns")
	return hasOnlyKeys(cond, "topicPatterns", "streamingDomain") &&
		stringField(cond, "streamingDomain") == domain &&
		len(patterns) == 1 && patterns[0] == catchAllPattern
}
