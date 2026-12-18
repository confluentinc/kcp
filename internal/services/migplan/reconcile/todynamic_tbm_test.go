package reconcile_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/goccy/go-yaml"
)

// TestReconcileStaticToDynamic_ConvertedRouteLoadsAsTBMRoute: the
// converted route, applied to the fixture CR and read back through the real
// file provider, passes TBM's own run-level checks when declared as
// dynamicMigration against the same facts.
func TestReconcileStaticToDynamic_ConvertedRouteLoadsAsTBMRoute(t *testing.T) {
	const fixture = "testdata/s2d-static-gateway.yaml"
	ctx := context.Background()
	gw, err := migplan.NewGatewayFile(fixture, "migration-route").Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	in := reconcile.ReconcileInput{Type: reconcile.TypeStaticToDynamic, Route: "migration-route", TargetDomain: "destination-domain"}
	plan := reconcile.ReconcileStaticToDynamic(in, gw, false, reconcile.ClusterIDs{}, nil, "", reconcile.ToDynamicLinkFacts{})
	if plan.Report.Refused() || plan.Artifacts == nil {
		t.Fatalf("expected a feasible plan, got %+v", plan.Report)
	}

	var artifact map[string]any
	if err := yaml.Unmarshal(plan.Artifacts.SwitchoverRules, &artifact); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	doc["spec"].(map[string]any)["routes"] = []any{artifact["route"]}
	out, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	converted := filepath.Join(t.TempDir(), "converted.yaml")
	if err := os.WriteFile(converted, out, 0o600); err != nil {
		t.Fatal(err)
	}

	gw2, err := migplan.NewGatewayFile(converted, "migration-route").Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	in.Type = reconcile.TypeDynamic
	if res, _, ok := reconcile.CheckPreconditions(in, gw2, reconcile.LinkFacts{}, reconcile.ClusterIDs{}); !ok {
		t.Fatalf("converted route must pass CheckPreconditions as dynamicMigration, got %+v", res)
	}

	// And reconciling it as s2d again is nothing to do.
	in.Type = reconcile.TypeStaticToDynamic
	if again := reconcile.ReconcileStaticToDynamic(in, gw2, false, reconcile.ClusterIDs{}, nil, "", reconcile.ToDynamicLinkFacts{}); !again.NothingToDo {
		t.Fatalf("the converted route must be nothing to do on a re-run, got %+v", again.Report)
	}
}
