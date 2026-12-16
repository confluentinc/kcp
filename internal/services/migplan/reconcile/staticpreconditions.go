package reconcile

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// StaticRouteView carries the static-mode facts CheckStaticPreconditions
// resolves for its caller to reuse downstream: whether the route's current
// binding already equals the target domain (RoutesToTarget, applied
// uniformly to every candidate topic's Classify call — a static route
// cannot bind different topics to different domains, unlike a dynamic
// route's per-topic OwnerRoute lookup), and the single bootstrap server id
// the switchover fragment needs (DeriveBootstrapServerID-equivalent,
// resolved once here rather than duplicated by the artifact builder).
type StaticRouteView struct {
	RoutesToTarget    bool
	BootstrapServerID string
}

// CheckStaticPreconditions runs the static-route run-level checks — the
// static-mode analog of CheckPreconditions. ok is true only if every check
// passed. missingSecrets is a plain-data fact already gathered by the I/O
// layer (via ResolveStagedSecretNames + a SecretExistenceChecker) — this
// pure function never does I/O itself. secretCheckSkipped is non-empty when
// that live check could not be run at all (a permission denial, not a
// missing secret) — see SecretExistenceChecker's own doc comment. When set,
// missingSecrets is expected to be empty (there was nothing to report), and
// the "staged auth secrets exist" result records the skip rather than a
// pass, so the report never claims a verification that never happened.
func CheckStaticPreconditions(in ReconcileInput, gw *GatewayConfig, link LinkFacts, missingSecrets []string, secretCheckSkipped string, ids ClusterIDs) ([]PreconditionResult, StaticRouteView, bool) {
	var res []PreconditionResult
	var view StaticRouteView

	if gw == nil || gw.Route == nil || gw.Route.Name != in.Route {
		return []PreconditionResult{fail("route exists", fmt.Sprintf("route %q not found in the gateway CR", in.Route))}, view, false
	}
	rc := gw.Route

	if rc.Mode == RouteModeStatic {
		res = append(res, pass("route is static"))
	} else {
		res = append(res, fail("route is static", fmt.Sprintf("staticMigration is declared but route %q is %q; it requires a static (all-at-once) route", rc.Name, rc.Mode)))
	}

	// A route carrying kcp's own fence is the state a resume finds after the
	// fence step, and passes. Any other fence was set by someone else: the switch
	// and a rollback would remove it, so the run is refused instead.
	if f, ok := mapField(rc.Raw, "fence"); ok && !isUnfencedStatic(f) && !isKcpStaticFence(f) {
		res = append(res, fail(staticFenceCheckName, fmt.Sprintf("route %q already carries a fence kcp didn't write (%s); remove it before migrating", rc.Name, renderFence(f))))
	} else {
		res = append(res, pass(staticFenceCheckName))
	}

	targetCheck, bootstrapServerID := targetDomainBootstrapCheck(in, gw)
	res = append(res, targetCheck)
	view.BootstrapServerID = bootstrapServerID

	routesToTarget := false
	if sd, ok := mapField(rc.Raw, "streamingDomain"); ok {
		routesToTarget = stringField(sd, "name") == in.TargetDomain
	}
	view.RoutesToTarget = routesToTarget
	// An already-bound route (routesToTarget) is NOT a precondition failure — the
	// classifier lands it as Unchanged, so a completed static migration
	// re-reconciles to a no-op. An already-bound route whose mirror is NOT stopped
	// still FailFasts ("routes to target but its mirror is not yet promoted").

	res = append(res, stagedAuthCheck(in, rc), stagedSecretsCheck(in, missingSecrets, secretCheckSkipped))

	res = append(res, checkLinkOneWay(link.Mode))
	res = checkClusterIdentities(res, in, ids)

	ok := true
	for _, r := range res {
		if !r.OK {
			ok = false
		}
	}
	return res, view, ok
}

// targetDomainBootstrapCheck checks that the target domain is declared in the
// CR's spec.streamingDomains with exactly one bootstrap server id, and returns
// that id ("" unless the check passed).
func targetDomainBootstrapCheck(in ReconcileInput, gw *GatewayConfig) (PreconditionResult, string) {
	ids, declared := staticDomainBootstrapIDs(gw)[in.TargetDomain]
	switch {
	case !declared:
		return fail("target domain is declared", fmt.Sprintf("targetStreamingDomain %q is not declared in the gateway CR's spec.streamingDomains", in.TargetDomain)), ""
	case len(ids) == 1:
		var id string
		for only := range ids {
			id = only
		}
		return pass("target domain declares exactly one bootstrap server id"), id
	default:
		return fail("target domain declares exactly one bootstrap server id", fmt.Sprintf("streaming domain %q declares %d bootstrap server ids; kcp cannot pick one for a multi-homed domain", in.TargetDomain, len(ids))), ""
	}
}

// stagedAuthCheck checks that the route carries a pre-staged
// security.cluster.<target> block with a secretStore and an authentication
// block.
func stagedAuthCheck(in ReconcileInput, rc *RouteConfig) PreconditionResult {
	const name = "route carries pre-staged auth for the target domain"
	if p := stagedAuthProblem(in.Route, rc.Raw, in.TargetDomain); p != "" {
		return fail(name, p)
	}
	return pass(name)
}

// stagedSecretsCheck turns the gathered secret-existence facts into a result:
// a skip when the check could not run, a failure naming missing secrets.
func stagedSecretsCheck(in ReconcileInput, missingSecrets []string, secretCheckSkipped string) PreconditionResult {
	switch {
	case secretCheckSkipped != "":
		return skip("staged auth secrets exist", secretCheckSkipped)
	case len(missingSecrets) > 0:
		return fail("staged auth secrets exist", fmt.Sprintf("secret(s) %s referenced by route %q's staged auth for %q do not exist", strings.Join(missingSecrets, ", "), in.Route, in.TargetDomain))
	default:
		return pass("staged auth secrets exist")
	}
}

// staticDomainBootstrapIDs maps each streaming domain the CR declares (at
// spec.streamingDomains[]) to the bootstrap server ids it defines under
// kafkaCluster.bootstrapServers. This is the canonical implementation.
func staticDomainBootstrapIDs(gw *GatewayConfig) map[string]map[string]struct{} {
	domains := map[string]map[string]struct{}{}
	if gw == nil || gw.RawObj == nil {
		return domains
	}
	spec, ok := mapField(gw.RawObj, "spec")
	if !ok {
		return domains
	}
	rawDomains, ok := sliceField(spec, "streamingDomains")
	if !ok {
		return domains
	}
	for _, raw := range rawDomains {
		domain, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		name := stringField(domain, "name")
		if name == "" {
			continue
		}
		ids := map[string]struct{}{}
		cluster, _ := mapField(domain, "kafkaCluster")
		servers, _ := sliceField(cluster, "bootstrapServers")
		for _, rawServer := range servers {
			server, ok := rawServer.(map[string]any)
			if !ok {
				continue
			}
			if id := stringField(server, "id"); id != "" {
				ids[id] = struct{}{}
			}
		}
		domains[name] = ids
	}
	return domains
}

// stagedAuthProblem says what is missing from route's pre-staged
// security.cluster.<domain> block; "" when it carries a secretStore and an
// authentication block.
func stagedAuthProblem(routeName string, route map[string]any, domain string) string {
	staged, ok := stagedAuthFor(route, domain)
	switch {
	case !ok:
		return fmt.Sprintf("route %q has no pre-staged security.cluster.%s block — the redundant auth this switch depends on is not configured", routeName, domain)
	case stringField(staged, "secretStore") == "":
		return fmt.Sprintf("route %q's security.cluster.%s has no secretStore", routeName, domain)
	}
	if auth, ok := mapField(staged, "authentication"); !ok || len(auth) == 0 {
		return fmt.Sprintf("route %q's security.cluster.%s has no authentication block", routeName, domain)
	}
	return ""
}

// stagedAuthFor returns route's pre-staged security.cluster.<domainName>
// block, if present. This is the canonical implementation.
func stagedAuthFor(route map[string]any, domainName string) (map[string]any, bool) {
	security, _ := mapField(route, "security")
	cluster, _ := mapField(security, "cluster")
	return mapField(cluster, domainName)
}

// staticSecretRefKeys are the Gateway CRD's Secret-naming field names —
// the canonical list for the static-route strategy, local to reconcile (which
// imports neither manifest nor gateway).
var staticSecretRefKeys = map[string]struct{}{
	"secretRef":            {},
	"configSecretRef":      {},
	"clientCredentialsRef": {},
}

// collectStaticSecretRefs recursively walks v and adds every
// staticSecretRefKeys-named string value found to names. Scoped by its
// caller (ResolveStagedSecretNames) to a single staged security.cluster.
// <domain> block, not the whole CR — a small, bounded subtree, so unlike
// gateway.collectSecretRefsGuarded (which walks a whole hand-authored CR and
// must guard against a YAML-alias "anchor bomb"), no cycle guard is needed
// here.
func collectStaticSecretRefs(v any, names map[string]struct{}) {
	switch node := v.(type) {
	case map[string]any:
		for key, child := range node {
			if _, known := staticSecretRefKeys[key]; known {
				if s, ok := child.(string); ok && s != "" {
					names[s] = struct{}{}
					continue
				}
			}
			collectStaticSecretRefs(child, names)
		}
	case []any:
		for _, child := range node {
			collectStaticSecretRefs(child, names)
		}
	}
}

// ResolveStagedSecretNames finds every Kubernetes Secret name gw.Route's
// pre-staged security.cluster.<targetDomain> block references — the
// secret(s) whose existence the redundant-auth switch depends on but has
// never exercised. Exported for the I/O layer (engine.go) to call before
// building missingSecrets to pass into Reconcile — CheckStaticPreconditions
// itself never calls this; it only consumes the already-gathered
// missingSecrets fact. Takes no route name: gw.Route is already the one
// route this GatewayConfig was resolved for (see RouteConfig.Raw) — there
// is nothing left to look up by name. Returns nil if the staged block
// isn't present; that absence is itself a precondition failure
// CheckStaticPreconditions reports separately, not an error here.
func ResolveStagedSecretNames(gw *GatewayConfig, targetDomain string) []string {
	if gw == nil || gw.Route == nil {
		return nil
	}
	staged, ok := stagedAuthFor(gw.Route.Raw, targetDomain)
	if !ok {
		return nil
	}
	names := map[string]struct{}{}
	collectStaticSecretRefs(staged, names)
	if len(names) == 0 {
		return nil
	}
	out := make([]string, 0, len(names))
	for n := range names {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// staticFenceCheckName names the precondition that refuses a route fenced by
// someone other than kcp.
const staticFenceCheckName = "route has no fence kcp didn't write"

// isKcpStaticFence reports whether f is exactly the fence kcp writes on a
// static route (see BuildFenceFragment): only scope and errorCode, with kcp's
// values. An empty errorMessage read back from the live CR does not count.
func isKcpStaticFence(f map[string]any) bool {
	return hasOnlyKeys(f, "scope", "errorCode") &&
		stringField(f, "scope") == staticFenceScope &&
		stringField(f, "errorCode") == staticFenceErrorCode
}

// hasKcpStaticFence reports whether the static route carries kcp's own fence.
func hasKcpStaticFence(route map[string]any) bool {
	f, ok := mapField(route, "fence")
	return ok && isKcpStaticFence(f)
}

// isUnfencedStatic reports whether f blocks nothing: an empty fence, or scope
// NONE in either case.
func isUnfencedStatic(f map[string]any) bool {
	return len(f) == 0 || strings.EqualFold(stringField(f, "scope"), "NONE")
}

// renderFence renders a fence for a refusal message.
func renderFence(f map[string]any) string {
	b, err := json.Marshal(f)
	if err != nil {
		return fmt.Sprintf("%v", f)
	}
	return string(b)
}
