// Package statictodynamic is the live e2e suite for a static-to-dynamic route
// conversion (spec.staticToDynamicConversion) against a real Confluent
// Gateway, cluster link and clients (Minikube profile kcp-e2e-s2d-<mode>, one
// per gateway mode: hot reload on or off). The e2e tests (build tag e2e) drive
// the real `kcp migration cutover execute` and run verifiable clients through
// the gateway across the conversion.
//
// This file is untagged so `make test-go` unit-tests it without a cluster: a
// wrong answer here would let a live assertion pass vacuously.
package statictodynamic

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/goccy/go-yaml"
)

// Domains names the route's two streaming domains and their bootstrap server
// ids, as the suite's gateway template declares them.
type Domains struct {
	Source, SourceID string
	Dest, DestID     string
}

// FindRoute returns the named route from a Gateway CR document, or nil when it
// is absent or the CR doesn't parse.
func FindRoute(cr []byte, name string) map[string]any {
	var obj map[string]any
	if err := yaml.Unmarshal(cr, &obj); err != nil {
		return nil
	}
	spec, _ := obj["spec"].(map[string]any)
	routes, _ := spec["routes"].([]any)
	for _, r := range routes {
		if rm, ok := r.(map[string]any); ok && rm["name"] == name {
			return rm
		}
	}
	return nil
}

// StaticOnSourceRoute returns a copy of base as the suite's starting route:
// static, bound to d.Source through d.SourceID, with no streamingDomains, no
// rules and no route-level fence. Every other key (name, endpoint,
// brokerIdentificationStrategy, security) is kept from base, so base must be
// the template route for those to be the template's.
func StaticOnSourceRoute(base map[string]any, d Domains) map[string]any {
	out := DeepCopy(base)
	delete(out, "streamingDomains")
	delete(out, "rules")
	delete(out, "fence")
	out["mode"] = "static"
	out["streamingDomain"] = map[string]any{"name": d.Source, "bootstrapServerId": d.SourceID}
	return out
}

// CanonicalDynamicRoute returns a copy of static as the route a conversion
// produces (reconcile.BuildConvertedDynamicRoute): dynamic over both domains,
// every topic routed to the source, group coordination on the source, no fence.
// Everything else is copied verbatim.
func CanonicalDynamicRoute(static map[string]any, d Domains) map[string]any {
	return CanonicalDynamicRouteOn(static, d, d.Source)
}

// CanonicalDynamicRouteOn is CanonicalDynamicRoute with group coordination on
// coord (d.Source, or d.Dest for a conversion declared
// consumerGroupCoordination: destination).
func CanonicalDynamicRouteOn(static map[string]any, d Domains, coord string) map[string]any {
	out := DeepCopy(static)
	delete(out, "streamingDomain")
	delete(out, "fence")
	out["mode"] = "dynamic"
	out["streamingDomains"] = []any{
		map[string]any{"name": d.Source, "bootstrapServerId": d.SourceID},
		map[string]any{"name": d.Dest, "bootstrapServerId": d.DestID},
	}
	out["rules"] = map[string]any{
		"routing": map[string]any{
			"coordination": map[string]any{"group": coord},
			"conditions": []any{
				map[string]any{"topicPatterns": []any{".*"}, "streamingDomain": d.Source},
			},
		},
		"fencing": []any{},
	}
	return out
}

// StaticOnSourceProblems lists why route r is not the suite's starting route:
// static on d.Source with d.SourceID, no streamingDomains, no rules, no fence
// that blocks anything, and security equal to wantSecurity. Empty when it is.
func StaticOnSourceProblems(r map[string]any, d Domains, wantSecurity any) []string {
	if r == nil {
		return []string{"route not found in the gateway CR"}
	}
	var p []string
	if r["mode"] != "static" {
		p = append(p, fmt.Sprintf("mode is %v, want static", r["mode"]))
	}
	sd, _ := r["streamingDomain"].(map[string]any)
	if sd["name"] != d.Source || sd["bootstrapServerId"] != d.SourceID {
		p = append(p, fmt.Sprintf("streamingDomain is %v, want %s/%s", r["streamingDomain"], d.Source, d.SourceID))
	}
	for _, k := range []string{"streamingDomains", "rules"} {
		if v, ok := r[k]; ok && !isEmpty(v) {
			p = append(p, fmt.Sprintf("%s is %v, want none", k, v))
		}
	}
	if !unfenced(r) {
		p = append(p, fmt.Sprintf("route-level fence %v present", r["fence"]))
	}
	if !jsonEqual(r["security"], wantSecurity) {
		p = append(p, fmt.Sprintf("security is %v, want it unchanged (%v)", r["security"], wantSecurity))
	}
	return p
}

// CanonicalDynamicProblems lists why route r is not kcp's starting dynamic
// route: mode dynamic, exactly d.Source/d.SourceID and d.Dest/d.DestID in
// streamingDomains (either order), no singular binding, coordination.group
// d.Source, exactly one routing condition {topicPatterns: [".*"],
// streamingDomain: d.Source} and no routing.default, empty rules.fencing and no
// route-level fence. Empty when it is. Security is not compared (reconcile
// doesn't either); the caller checks it against the route before the run.
func CanonicalDynamicProblems(r map[string]any, d Domains) []string {
	return CanonicalDynamicProblemsOn(r, d, d.Source)
}

// CanonicalDynamicProblemsOn is CanonicalDynamicProblems with group
// coordination expected on coord: d.Source, or d.Dest for a conversion
// declared consumerGroupCoordination: destination. Every topic is still
// routed to the source either way.
func CanonicalDynamicProblemsOn(r map[string]any, d Domains, coord string) []string {
	if r == nil {
		return []string{"route not found in the gateway CR"}
	}
	var p []string
	if r["mode"] != "dynamic" {
		p = append(p, fmt.Sprintf("mode is %v, want dynamic", r["mode"]))
	}
	if !bindsBoth(r, d) {
		p = append(p, fmt.Sprintf("streamingDomains is %v, want %s/%s and %s/%s", r["streamingDomains"], d.Source, d.SourceID, d.Dest, d.DestID))
	}
	if sd, _ := r["streamingDomain"].(map[string]any); sd["name"] != nil && sd["name"] != "" {
		p = append(p, fmt.Sprintf("streamingDomain is %v, want none", r["streamingDomain"]))
	}
	if !unfenced(r) {
		p = append(p, fmt.Sprintf("route-level fence %v present", r["fence"]))
	}
	rules, _ := r["rules"].(map[string]any)
	routing, _ := rules["routing"].(map[string]any)
	if group := CoordinationGroup(r); group != coord {
		p = append(p, fmt.Sprintf("coordination.group is %v, want %s", group, coord))
	}
	conds, _ := routing["conditions"].([]any)
	if len(conds) != 1 || !isCatchAllTo(conds[0], d.Source) {
		p = append(p, fmt.Sprintf("routing conditions are %v, want exactly {topicPatterns: ['.*'], streamingDomain: %s}", routing["conditions"], d.Source))
	}
	if v, ok := routing["default"]; ok && !isEmpty(v) {
		p = append(p, fmt.Sprintf("routing.default is %v, want none", v))
	}
	if f, ok := rules["fencing"]; ok && !isEmpty(f) {
		p = append(p, fmt.Sprintf("rules.fencing is %v, want empty", f))
	}
	return p
}

// DeepCopy copies a route through JSON. Routes hold only strings, numbers,
// bools, lists and maps, so nothing is lost.
func DeepCopy(m map[string]any) map[string]any {
	raw, err := json.Marshal(m)
	if err != nil {
		panic(fmt.Sprintf("route is not JSON-encodable: %v", err))
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		panic(fmt.Sprintf("route does not round-trip through JSON: %v", err))
	}
	return out
}

// isCatchAllTo reports whether c is exactly {topicPatterns: [".*"],
// streamingDomain: domain}.
func isCatchAllTo(c any, domain string) bool {
	m, ok := c.(map[string]any)
	if !ok || len(m) != 2 || m["streamingDomain"] != domain {
		return false
	}
	pats, _ := m["topicPatterns"].([]any)
	return len(pats) == 1 && pats[0] == ".*"
}

// unfenced reports whether r carries no route-level fence that blocks
// anything: absent, empty, or scope NONE (any case), as reconcile reads it.
func unfenced(r map[string]any) bool {
	v, ok := r["fence"]
	if !ok || isEmpty(v) {
		return true
	}
	f, isMap := v.(map[string]any)
	if !isMap {
		return false
	}
	scope, _ := f["scope"].(string)
	return strings.EqualFold(scope, "NONE")
}

func bindsBoth(r map[string]any, d Domains) bool {
	sds, _ := r["streamingDomains"].([]any)
	if len(sds) != 2 {
		return false
	}
	want := map[string]string{d.Source: d.SourceID, d.Dest: d.DestID}
	for _, e := range sds {
		m, _ := e.(map[string]any)
		name, _ := m["name"].(string)
		id, ok := want[name]
		if !ok || m["bootstrapServerId"] != id {
			return false
		}
		delete(want, name)
	}
	return len(want) == 0
}

// isEmpty is true for nil and for an empty map, list or string.
func isEmpty(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case map[string]any:
		return len(t) == 0
	case []any:
		return len(t) == 0
	case string:
		return t == ""
	}
	return false
}

// jsonEqual compares two decoded values by their JSON encoding, so a value read
// back from the CR equals one built in Go.
func jsonEqual(a, b any) bool {
	ra, errA := json.Marshal(a)
	rb, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(ra) == string(rb)
}

// EquivalentRoutes reports whether two routes are the same route once the
// inert defaults the CRD adds to a stored route are ignored: top-level fields
// that are nil, empty or zero-valued (streamingDomains: [], rules: {}) and a
// route-level fence that blocks nothing (scope NONE), the same inert forms
// StaticOnSourceProblems accepts. Anything else must match exactly.
func EquivalentRoutes(a, b map[string]any) bool {
	return jsonEqual(withoutInertDefaults(a), withoutInertDefaults(b))
}

// withoutInertDefaults returns a copy of r with its inert top-level defaults
// removed. r is not modified.
func withoutInertDefaults(r map[string]any) map[string]any {
	out := DeepCopy(r)
	for k, v := range out {
		if isEmpty(v) {
			delete(out, k)
		}
	}
	if unfenced(out) {
		delete(out, "fence")
	}
	return out
}

// CoordinationGroup is the route's rules.routing.coordination.group, "" when
// absent.
func CoordinationGroup(r map[string]any) string {
	rules, _ := r["rules"].(map[string]any)
	routing, _ := rules["routing"].(map[string]any)
	coord, _ := routing["coordination"].(map[string]any)
	g, _ := coord["group"].(string)
	return g
}

// RouteFenced reports whether r carries a route-level fence that blocks
// something: what a static route looks like between a destination-mode
// conversion's fence and its convert.
func RouteFenced(r map[string]any) bool { return r != nil && !unfenced(r) }

// StaticOn reports whether r is a static route bound to domain through id.
func StaticOn(r map[string]any, domain, id string) bool {
	if r == nil || r["mode"] != "static" {
		return false
	}
	sd, _ := r["streamingDomain"].(map[string]any)
	return sd["name"] == domain && sd["bootstrapServerId"] == id
}

// RoutedTo returns the streaming domain the dynamic route r sends topic to:
// the first routing condition listing it (topics) or matching it (a ".*"
// catch-all only; the suite's routes use no other pattern), else
// routing.default, else "".
func RoutedTo(r map[string]any, topic string) string {
	rules, _ := r["rules"].(map[string]any)
	routing, _ := rules["routing"].(map[string]any)
	conds, _ := routing["conditions"].([]any)
	for _, c := range conds {
		m, _ := c.(map[string]any)
		domain, _ := m["streamingDomain"].(string)
		topics, _ := m["topics"].([]any)
		for _, tp := range topics {
			if tp == topic {
				return domain
			}
		}
		pats, _ := m["topicPatterns"].([]any)
		for _, p := range pats {
			if p == ".*" {
				return domain
			}
		}
	}
	def, _ := routing["default"].(string)
	return def
}

// WithTopicsRoutedTo returns a copy of the dynamic route r with a routing
// condition sending topics to domain placed ahead of every other condition.
func WithTopicsRoutedTo(r map[string]any, domain string, topics ...string) map[string]any {
	out := DeepCopy(r)
	rules, _ := out["rules"].(map[string]any)
	if rules == nil {
		rules = map[string]any{}
		out["rules"] = rules
	}
	routing, _ := rules["routing"].(map[string]any)
	if routing == nil {
		routing = map[string]any{}
		rules["routing"] = routing
	}
	listed := make([]any, len(topics))
	for i, tp := range topics {
		listed[i] = tp
	}
	conds, _ := routing["conditions"].([]any)
	routing["conditions"] = append([]any{map[string]any{"streamingDomain": domain, "topics": listed}}, conds...)
	return out
}

// TopicFenced reports whether the dynamic route r carries a rules.fencing
// entry blocking topic by name: the fence a topic-based migration batch puts
// on its topics between its fence and switch steps.
func TopicFenced(r map[string]any, topic string) bool {
	rules, _ := r["rules"].(map[string]any)
	fencing, _ := rules["fencing"].([]any)
	for _, f := range fencing {
		m, _ := f.(map[string]any)
		if blocked, _ := m["blocked"].(bool); !blocked {
			continue
		}
		topics, _ := m["topics"].([]any)
		for _, tp := range topics {
			if tp == topic {
				return true
			}
		}
	}
	return false
}
