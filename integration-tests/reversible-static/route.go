// Package reversiblestatic is the live e2e suite for a reversible static
// migration (spec.reversibleStaticMigration) against a real Confluent Gateway,
// a bidirectional cluster link and real clients (Minikube profile
// kcp-e2e-reversible-static). The e2e tests (build tag e2e) drive the real
// `kcp migration cutover execute`, interrupt, fail or hold it with the
// killpoint seams, and inspect both copies of the link and the route it leaves.
//
// This file is untagged so `make test-go` unit-tests it without a cluster: a
// wrong answer here would let a live assertion pass vacuously. Route lookup and
// the static binding check come from the route-conversion suite.
package reversiblestatic

import (
	"strings"

	routeconversion "github.com/confluentinc/kcp/integration-tests/route-conversion"
)

// StaticFence is kcp's static-route fence, exactly as reconcile writes it.
func StaticFence() map[string]any {
	return map[string]any{"scope": "ALL", "errorCode": "BROKER_NOT_AVAILABLE"}
}

// HasStaticFence reports whether route r's route-level fence is exactly kcp's:
// scope ALL, error code BROKER_NOT_AVAILABLE and nothing else.
func HasStaticFence(r map[string]any) bool {
	f, ok := r["fence"].(map[string]any)
	if !ok || len(f) != 2 {
		return false
	}
	return f["scope"] == "ALL" && f["errorCode"] == "BROKER_NOT_AVAILABLE"
}

// Unfenced reports whether route r blocks nothing: no route-level fence, an
// empty one, or scope NONE.
func Unfenced(r map[string]any) bool {
	raw, ok := r["fence"]
	if !ok || raw == nil {
		return true
	}
	f, ok := raw.(map[string]any)
	if !ok {
		return false
	}
	scope, _ := f["scope"].(string)
	return len(f) == 0 || strings.EqualFold(scope, "NONE")
}

// StaticRouteOn returns a copy of live, static on domain with bootstrap server
// id id and unfenced. Every other key (name, endpoint,
// brokerIdentificationStrategy, security) is kept; a dynamic route's
// streamingDomains and rules are dropped.
func StaticRouteOn(live map[string]any, domain, id string) map[string]any {
	out := routeconversion.DeepCopy(live)
	for _, k := range []string{"fence", "streamingDomains", "rules"} {
		delete(out, k)
	}
	out["mode"] = "static"
	out["streamingDomain"] = map[string]any{"name": domain, "bootstrapServerId": id}
	return out
}

// WithStaticFence returns a copy of route r carrying kcp's fence, as a run
// interrupted after its fence step leaves it.
func WithStaticFence(r map[string]any) map[string]any {
	out := routeconversion.DeepCopy(r)
	out["fence"] = StaticFence()
	return out
}
