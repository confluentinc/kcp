package reconcile

import "github.com/goccy/go-yaml"

// catchAllPattern is the topic pattern of the single routing condition kcp's
// starting dynamic route carries: every topic to the source.
const catchAllPattern = ".*"

// convertedDynamicRules is the rules block of kcp's starting dynamic route:
// coordination pinned on coordinationDomain (the source or the target, per
// the manifest's consumerGroupCoordination), one catch-all condition to the
// source, no fencing. TBM's switchover prepends per-batch conditions ahead of
// the catch-all.
func convertedDynamicRules(coordinationDomain, sourceDomain string) map[string]any {
	return map[string]any{
		"routing": map[string]any{
			"coordination": map[string]any{"group": coordinationDomain},
			"conditions": []any{
				map[string]any{"topicPatterns": []any{catchAllPattern}, "streamingDomain": sourceDomain},
			},
		},
		"fencing": []any{},
	}
}

// BuildConvertedDynamicRoute returns raw, a static route bound to sourceDomain,
// converted to kcp's starting dynamic route and wrapped as {route: …}: mode
// dynamic, bound to the source then the target through streamingDomains, with
// the rules of convertedDynamicRules and coordination on the domain
// coordination names. streamingDomain and fence are dropped (reconcile refuses
// any fence that is not inert or kcp's own fence of a destination-mode run, so
// nothing that blocks is lost); every other key, security included, is kept
// as it is. It is a whole
// route because a field patch can't remove keys. raw is not modified.
func BuildConvertedDynamicRoute(raw map[string]any, sourceDomain, sourceBootstrapID, targetDomain, targetBootstrapID string, coordination Coordination) ([]byte, error) {
	route := make(map[string]any, len(raw)+2)
	for k, v := range raw {
		route[k] = v
	}
	delete(route, "streamingDomain")
	delete(route, "fence")
	route["mode"] = string(RouteModeDynamic)
	route["streamingDomains"] = []any{
		map[string]any{"name": sourceDomain, "bootstrapServerId": sourceBootstrapID},
		map[string]any{"name": targetDomain, "bootstrapServerId": targetBootstrapID},
	}
	route["rules"] = convertedDynamicRules(coordinationGroupDomain(coordination, sourceDomain, targetDomain), sourceDomain)
	return yaml.Marshal(map[string]any{"route": route})
}

// coordinationGroupDomain is the bound domain coordination names: the target for
// CoordinationDestination, the source otherwise.
func coordinationGroupDomain(coordination Coordination, sourceDomain, targetDomain string) string {
	if coordination == CoordinationDestination {
		return targetDomain
	}
	return sourceDomain
}

// BuildRestoreStaticRoute returns raw, the start-of-run static route, wrapped
// as {route: …} and otherwise unchanged: the route a rollback puts back.
func BuildRestoreStaticRoute(raw map[string]any) ([]byte, error) {
	return yaml.Marshal(map[string]any{"route": raw})
}
