//go:build e2e

package migplan_e2e

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
)

// TestGatewayPermutationsLive drives the whole engine (real gateway-file parse +
// live source/target/link) against a range of gateway-config shapes, asserting
// each precondition gate fires end-to-end — not merely in the pure unit tests.
// The rows that pass are the rich fixture, coordination on the target domain
// and the static resume; the rest each violate exactly one precondition and
// must refuse with no artifacts.
func TestGatewayPermutationsLive(t *testing.T) {
	batch := []string{"team-a.orders", "team-a.payments", "billing-v2"}

	cases := []struct {
		name         string
		gatewayFile  string
		targetDomain string
		secrets      migplan.SecretExistenceChecker // nil => fakeSecretChecker{} (no missing, no skip)
		wantRefuse   bool
		failPrecond  string // substring of the precondition name that must be failing
		failFast     string // substring of a fail-fast topic's reason (refusal via fail-fast, not a precondition)
	}{
		{"rich dynamic route passes", "testdata/gateway.yaml", "cc", nil, false, "", ""},
		{"three bound domains refused", "testdata/gateway-three-domains.yaml", "cc", nil, true, "binds exactly two", ""},
		// Coordination may sit on either bound domain (the target after a
		// destination-mode static-to-dynamic conversion); any other domain refuses.
		{"coordination on target passes", "testdata/gateway-coord-on-target.yaml", "cc", nil, false, "", ""},
		{"coordination on an unbound domain refused", "testdata/gateway-coord-on-unbound-domain.yaml", "cc", nil, true, "coordination.group pinned on source", ""},
		{"unbound target domain refused", "testdata/gateway.yaml", "gcp", nil, true, "target domain is bound", ""},

		// Static-route (AAO) strategy permutations — each fixture violates
		// exactly one CheckStaticPreconditions check, same one-violation-per-row
		// discipline as the dynamic rows above.
		{"static route missing staged auth refused", "testdata/gateway-static.yaml", "cc", nil, true, "route carries pre-staged auth for the target domain", ""},
		{"static route target domain not declared refused", "testdata/gateway-static-domain-not-declared.yaml", "cc", nil, true, "target domain is declared", ""},
		{"static route multi-homed target domain refused", "testdata/gateway-static-multi-bootstrap.yaml", "cc", nil, true, "exactly one bootstrap server id", ""},
		{"static route missing secrets refused", "testdata/gateway-static-redundant-auth.yaml", "cc", fakeSecretChecker{missing: []string{"cc-redundant-auth"}}, true, "staged auth secrets exist", ""},

		// Resume states, which no route-level precondition refuses:
		//  - already BOUND to target while mirrors are still ACTIVE is an
		//    inconsistent world (route says target, mirror not promoted) → each
		//    topic fail-fasts.
		//  - already FENCED by kcp is a legitimate resume (a prior run fenced,
		//    then was interrupted) → a normal migratable plan that re-fences
		//    idempotently.
		{"static route already bound to target, mirrors not promoted -> fail-fast", "testdata/gateway-static-already-bound.yaml", "cc", nil, true, "", "routes to target but its mirror is not yet promoted"},
		{"static route already fenced is a valid resume (not refused)", "testdata/gateway-static-already-fenced.yaml", "cc", nil, false, "", ""},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			secrets := c.secrets
			if secrets == nil {
				secrets = fakeSecretChecker{}
			}
			eng := newLiveEngineFor(t, c.gatewayFile, "migration-route", secrets)
			typ := reconcile.TypeDynamic
			if strings.Contains(c.gatewayFile, "gateway-static") {
				typ = reconcile.TypeStatic
			}
			in := reconcile.ReconcileInput{Type: typ, Topics: batch, Route: "migration-route", TargetDomain: c.targetDomain}

			plan, err := eng.Run(context.Background(), in)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if plan.Report.Refused() != c.wantRefuse {
				t.Fatalf("Refused()=%v, want %v; preconditions=%+v failFast=%+v",
					plan.Report.Refused(), c.wantRefuse, plan.Report.Preconditions, plan.Report.FailFast)
			}
			if c.wantRefuse {
				if plan.Artifacts != nil {
					t.Errorf("a refused run must emit no artifacts, got %+v", plan.Artifacts)
				}
				if c.failPrecond != "" && !hasFailedPrecondition(plan.Report, c.failPrecond) {
					t.Errorf("expected a failed precondition matching %q, got %+v", c.failPrecond, plan.Report.Preconditions)
				}
				if c.failFast != "" && !hasFailFast(plan.Report, c.failFast) {
					t.Errorf("expected a fail-fast topic whose reason matches %q, got %+v", c.failFast, plan.Report.FailFast)
				}
			}
		})
	}
}

// TestOffsetSyncEnabledRefusesLive flips the REAL cluster link's
// consumer.offset.sync.enable to true and asserts the engine refuses on the
// "consumer offset sync disabled on link" precondition — proving that gate is
// driven by the live link config, not a supplied flag. Resets the link on exit.
func TestOffsetSyncEnabledRefusesLive(t *testing.T) {
	setOffsetSync(t, "true")
	t.Cleanup(func() { setOffsetSync(t, "false") })

	eng := newLiveEngine(t)
	in := reconcile.ReconcileInput{
		Type:         reconcile.TypeDynamic,
		Topics:       []string{"team-a.orders", "team-a.payments", "billing-v2"},
		Route:        "migration-route",
		TargetDomain: "cc",
	}
	plan, err := eng.Run(context.Background(), in)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !plan.Report.Refused() {
		t.Fatalf("offset sync enabled on the link must refuse; preconditions=%+v", plan.Report.Preconditions)
	}
	if plan.Artifacts != nil {
		t.Errorf("a refused run must emit no artifacts")
	}
	if !hasFailedPrecondition(plan.Report, "consumer offset sync disabled on link") {
		t.Errorf("expected the offset-sync precondition to fail, got %+v", plan.Report.Preconditions)
	}
}

func hasFailedPrecondition(r reconcile.Report, nameSubstr string) bool {
	for _, p := range r.Preconditions {
		if !p.OK && strings.Contains(p.Name, nameSubstr) {
			return true
		}
	}
	return false
}

func hasFailFast(r reconcile.Report, reasonSubstr string) bool {
	for _, tv := range r.FailFast {
		if strings.Contains(tv.Reason, reasonSubstr) {
			return true
		}
	}
	return false
}

// setOffsetSync PUTs the cluster link's consumer.offset.sync.enable to value.
func setOffsetSync(t *testing.T, value string) {
	t.Helper()
	url := destRESTEndpoint + "/kafka/v3/clusters/" + destClusterID +
		"/links/" + linkName + "/configs/consumer.offset.sync.enable"
	req, err := http.NewRequest(http.MethodPut, url, strings.NewReader(`{"value":"`+value+`"}`))
	if err != nil {
		t.Fatalf("build offset-sync request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("set offset sync %s: %v", value, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		t.Fatalf("set offset sync %s: HTTP %d", value, resp.StatusCode)
	}
}
