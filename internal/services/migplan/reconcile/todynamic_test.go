package reconcile

import (
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"
)

// s2dInput is the reconcile input the s2d fixture is built for.
var s2dInput = ReconcileInput{Type: TypeStaticToDynamic, Route: "migration-route", TargetDomain: "destination-domain"}

// gatewayFromDoc resolves the named route from a parsed CR the way the
// provider's findRoute does (mode from the field, else inferred from the
// binding; Raw is the same object as the route in doc).
func gatewayFromDoc(t *testing.T, doc map[string]any, name string) *GatewayConfig {
	t.Helper()
	routes, _ := doc["spec"].(map[string]any)["routes"].([]any)
	for _, r := range routes {
		route, _ := r.(map[string]any)
		if stringField(route, "name") != name {
			continue
		}
		rc := &RouteConfig{Name: name, Raw: route}
		sds, _ := sliceField(route, "streamingDomains")
		for _, sd := range sds {
			if m, ok := sd.(map[string]any); ok {
				rc.BoundDomains = append(rc.BoundDomains, stringField(m, "name"))
			}
		}
		switch mode := stringField(route, "mode"); {
		case mode != "":
			rc.Mode = RouteMode(mode)
		case len(sds) > 0:
			rc.Mode = RouteModeDynamic
		default:
			rc.Mode = RouteModeStatic
		}
		if rules, ok := mapField(route, "rules"); ok {
			rc.Rules = rules
		} else {
			rc.Rules = map[string]any{}
		}
		return &GatewayConfig{Route: rc, RawObj: doc}
	}
	return &GatewayConfig{RawObj: doc}
}

// s2dGateway is the static-on-source fixture, after mutate (if any) has edited
// the parsed CR and its route.
func s2dGateway(t *testing.T, mutate func(doc, route map[string]any)) *GatewayConfig {
	t.Helper()
	doc := loadS2DDoc(t)
	if mutate != nil {
		mutate(doc, s2dRouteOf(t, doc))
	}
	return gatewayFromDoc(t, doc, "migration-route")
}

// canonicalS2DGateway is the fixture with its route replaced by the converted
// route, after mutate (if any) has edited that route.
func canonicalS2DGateway(t *testing.T, mutate func(route map[string]any)) *GatewayConfig {
	t.Helper()
	return canonicalS2DGatewayWith(t, CoordinationSource, mutate)
}

// canonicalS2DGatewayWith is canonicalS2DGateway with the converted route
// built for coordination.
func canonicalS2DGatewayWith(t *testing.T, coordination Coordination, mutate func(route map[string]any)) *GatewayConfig {
	t.Helper()
	doc := loadS2DDoc(t)
	b, err := BuildConvertedDynamicRoute(s2dRouteOf(t, doc), "source-domain", "SOURCE", "destination-domain", "DESTINATION", coordination)
	if err != nil {
		t.Fatal(err)
	}
	route := switchedRoute(t, b)
	if mutate != nil {
		mutate(route)
	}
	doc["spec"].(map[string]any)["routes"] = []any{route}
	return gatewayFromDoc(t, doc, "migration-route")
}

func s2dPlan(gw *GatewayConfig) *Plan {
	return ReconcileStaticToDynamic(s2dInput, gw, false, ClusterIDs{}, nil, "", ToDynamicLinkFacts{})
}

func failedNames(r Report) []string {
	var out []string
	for _, p := range r.Preconditions {
		if !p.OK {
			out = append(out, p.Name)
		}
	}
	return out
}

func TestReconcileStaticToDynamic_Feasible(t *testing.T) {
	gw := s2dGateway(t, nil)
	plan := s2dPlan(gw)
	if plan.Report.Refused() {
		t.Fatalf("expected a feasible plan, failed: %v (%+v)", failedNames(plan.Report), plan.Report.Preconditions)
	}
	if plan.Mode != ModeConvertToDynamic || plan.NothingToDo || !plan.Report.ConvertToDynamic {
		t.Fatalf("Mode=%q NothingToDo=%v ConvertToDynamic=%v", plan.Mode, plan.NothingToDo, plan.Report.ConvertToDynamic)
	}
	a := plan.Artifacts
	if a == nil || !a.RollbackAllowed {
		t.Fatalf("artifacts = %+v, want both routes and RollbackAllowed", a)
	}
	wantSwitch, err := BuildConvertedDynamicRoute(gw.Route.Raw, "source-domain", "SOURCE", "destination-domain", "DESTINATION", CoordinationSource)
	if err != nil {
		t.Fatal(err)
	}
	if string(a.SwitchoverRules) != string(wantSwitch) {
		t.Errorf("SwitchoverRules =\n%s\nwant\n%s", a.SwitchoverRules, wantSwitch)
	}
	wantRestore, err := BuildRestoreStaticRoute(gw.Route.Raw)
	if err != nil {
		t.Fatal(err)
	}
	if string(a.RestoreRoute) != string(wantRestore) {
		t.Errorf("RestoreRoute =\n%s\nwant\n%s", a.RestoreRoute, wantRestore)
	}
	if a.FenceRules != nil || a.RollbackFenceRules != nil || len(a.PromoteTopics) != 0 || a.FencedAtStart {
		t.Errorf("a conversion to dynamic sets only the two routes, got %+v", a)
	}
}

// TestReconcileStaticToDynamic_ConvertedRoutePassesTBMChecks, in-package
// form: the converted route, read back as the provider would, passes TBM's own
// run-level checks. todynamic_tbm_test.go repeats it through the real file
// provider.
func TestReconcileStaticToDynamic_ConvertedRoutePassesTBMChecks(t *testing.T) {
	plan := s2dPlan(s2dGateway(t, nil))
	if plan.Artifacts == nil {
		t.Fatalf("expected a feasible plan, got %+v", plan.Report)
	}
	doc := loadS2DDoc(t)
	doc["spec"].(map[string]any)["routes"] = []any{switchedRoute(t, plan.Artifacts.SwitchoverRules)}
	gw := gatewayFromDoc(t, doc, "migration-route")
	in := s2dInput
	in.Type = TypeDynamic
	if res, _, ok := CheckPreconditions(in, gw, LinkFacts{}, ClusterIDs{}); !ok {
		t.Fatalf("converted route must pass CheckPreconditions as dynamicMigration, got %+v", res)
	}
}

func TestReconcileStaticToDynamic_Refusals(t *testing.T) {
	cases := []struct {
		name       string
		gw         func(t *testing.T) *GatewayConfig
		offsetSync bool
		ids        ClusterIDs
		missing    []string
		check      string
		detail     string // exact when set
		contains   []string
	}{
		{
			name:   "route missing",
			gw:     func(t *testing.T) *GatewayConfig { return gatewayFromDoc(t, loadS2DDoc(t), "other-route") },
			check:  "route exists",
			detail: `route "migration-route" not found in the gateway CR`,
		},
		{
			name: "static on the target",
			gw: func(t *testing.T) *GatewayConfig {
				return s2dGateway(t, func(_, r map[string]any) {
					r["streamingDomain"] = map[string]any{"name": "destination-domain", "bootstrapServerId": "DESTINATION"}
				})
			},
			check:  "route is static on the source domain",
			detail: `route "migration-route" is static on the target domain "destination-domain"; staticToDynamicConversion converts a route still on the source, and a finished all-at-once migration is out of scope`,
		},
		{
			name: "target domain not declared",
			gw: func(t *testing.T) *GatewayConfig {
				return s2dGateway(t, func(doc, _ map[string]any) {
					spec := doc["spec"].(map[string]any)
					spec["streamingDomains"] = spec["streamingDomains"].([]any)[:1]
				})
			},
			check:  "target domain is declared",
			detail: `targetStreamingDomain "destination-domain" is not declared in the gateway CR's spec.streamingDomains`,
		},
		{
			name: "target domain multi-homed",
			gw: func(t *testing.T) *GatewayConfig {
				return s2dGateway(t, func(doc, _ map[string]any) {
					d := doc["spec"].(map[string]any)["streamingDomains"].([]any)[1].(map[string]any)
					kc := d["kafkaCluster"].(map[string]any)
					kc["bootstrapServers"] = append(kc["bootstrapServers"].([]any), map[string]any{"id": "DESTINATION-2"})
				})
			},
			check:  "target domain declares exactly one bootstrap server id",
			detail: `streaming domain "destination-domain" declares 2 bootstrap server ids; kcp cannot pick one for a multi-homed domain`,
		},
		{
			name: "no staged auth",
			gw: func(t *testing.T) *GatewayConfig {
				return s2dGateway(t, func(_, r map[string]any) {
					delete(r["security"].(map[string]any)["cluster"].(map[string]any), "destination-domain")
				})
			},
			check:  "route carries pre-staged auth for the target domain",
			detail: `route "migration-route" has no pre-staged security.cluster.destination-domain block — the redundant auth this switch depends on is not configured`,
		},
		{
			name:    "staged secret missing",
			gw:      func(t *testing.T) *GatewayConfig { return s2dGateway(t, nil) },
			missing: []string{"plain-jaas"},
			check:   "staged auth secrets exist",
			detail:  `secret(s) plain-jaas referenced by route "migration-route"'s staged auth for "destination-domain" do not exist`,
		},
		{
			name: "kcp fence",
			gw: func(t *testing.T) *GatewayConfig {
				return s2dGateway(t, func(_, r map[string]any) {
					r["fence"] = map[string]any{"scope": "ALL", "errorCode": "BROKER_NOT_AVAILABLE"}
				})
			},
			check:    "route carries no fence",
			contains: []string{"kcp's all-at-once fence", `"scope":"ALL"`, "remove it before converting; converting would drop it"},
		},
		{
			name: "foreign fence",
			gw: func(t *testing.T) *GatewayConfig {
				return s2dGateway(t, func(_, r map[string]any) {
					r["fence"] = map[string]any{"scope": "ALL", "errorCode": "UNKNOWN_SERVER_ERROR", "errorMessage": "maintenance"}
				})
			},
			check:    "route carries no fence",
			contains: []string{"a fence kcp didn't write", "maintenance", "remove it before converting; converting would drop it"},
		},
		{
			name: "non-empty rules.fencing",
			gw: func(t *testing.T) *GatewayConfig {
				return s2dGateway(t, func(_, r map[string]any) {
					r["rules"] = map[string]any{"fencing": []any{map[string]any{"topics": []any{"orders"}}}}
				})
			},
			check:    "route carries no fence",
			contains: []string{"rules.fencing", "orders", "remove it before converting; converting would drop it"},
		},
		{
			name:       "offset sync on",
			gw:         func(t *testing.T) *GatewayConfig { return s2dGateway(t, nil) },
			offsetSync: true,
			check:      "consumer offset sync disabled on link",
			detail:     "consumer offset sync is enabled on the cluster link; disable it before running staticToDynamicConversion: a dynamic route requires it off",
		},
		{
			name:   "cluster identity",
			gw:     func(t *testing.T) *GatewayConfig { return s2dGateway(t, nil) },
			ids:    ClusterIDs{Source: "src-a", LinkSource: "src-b"},
			check:  "source cluster matches the cluster link",
			detail: `the cluster link mirrors from cluster "src-b", but spec.source is cluster "src-a"`,
		},
		{
			name: "dynamic not canonical",
			gw: func(t *testing.T) *GatewayConfig {
				return canonicalS2DGateway(t, func(r map[string]any) {
					r["rules"].(map[string]any)["routing"].(map[string]any)["coordination"].(map[string]any)["group"] = "third"
				})
			},
			check:    "dynamic route is kcp's starting shape",
			contains: []string{`route "migration-route" is dynamic but not the shape staticToDynamicConversion produces (`, "If a topic-based migration is under way, run dynamicMigration instead"},
		},
		{
			name: "port strategy",
			gw: func(t *testing.T) *GatewayConfig {
				return s2dGateway(t, func(_, r map[string]any) {
					r["brokerIdentificationStrategy"] = map[string]any{"type": "port"}
				})
			},
			check:  "route uses the host (SNI) broker identification strategy",
			detail: `route "migration-route" uses the port broker identification strategy, which the Gateway rejects on a dynamic route; switch the static route to host (SNI) first. That changes the broker addresses clients connect to and needs client TLS, so it is a client-facing change made outside kcp`,
		},
		{
			name: "no client TLS",
			gw: func(t *testing.T) *GatewayConfig {
				return s2dGateway(t, func(_, r map[string]any) {
					delete(r["security"].(map[string]any)["client"].(map[string]any), "tls")
				})
			},
			check:  "route has client TLS",
			detail: `route "migration-route" has no security.client.tls; the host (SNI) strategy a dynamic route needs requires client-to-gateway TLS`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := ReconcileStaticToDynamic(s2dInput, tc.gw(t), tc.offsetSync, tc.ids, tc.missing, "", ToDynamicLinkFacts{})
			if !plan.Report.Refused() || plan.Artifacts != nil || plan.NothingToDo || plan.Report.ConvertToDynamic {
				t.Fatalf("expected a refusal with nothing to act on, got %+v", plan)
			}
			if plan.Mode != ModeConvertToDynamic {
				t.Errorf("Mode = %q, want %q", plan.Mode, ModeConvertToDynamic)
			}
			if got := failedNames(plan.Report); len(got) != 1 || got[0] != tc.check {
				t.Fatalf("failed checks = %v, want only %q", got, tc.check)
			}
			d := failedDetail(t, plan.Report, tc.check)
			if tc.detail != "" && d != tc.detail {
				t.Errorf("detail =\n%q\nwant\n%q", d, tc.detail)
			}
			for _, s := range tc.contains {
				if !strings.Contains(d, s) {
					t.Errorf("detail %q does not contain %q", d, s)
				}
			}
		})
	}

	t.Run("all applicable failures reported together", func(t *testing.T) {
		gw := s2dGateway(t, func(_, r map[string]any) {
			r["brokerIdentificationStrategy"] = map[string]any{"type": "port"}
			delete(r["security"].(map[string]any)["client"].(map[string]any), "tls")
		})
		plan := ReconcileStaticToDynamic(s2dInput, gw, true, ClusterIDs{}, nil, "", ToDynamicLinkFacts{})
		want := []string{
			"route uses the host (SNI) broker identification strategy",
			"route has client TLS",
			"consumer offset sync disabled on link",
		}
		assertSetEqual(t, "failed checks", failedNames(plan.Report), want)
		if plan.Artifacts != nil {
			t.Fatal("a refusal carries no artifacts")
		}
	})

	t.Run("inert fence passes", func(t *testing.T) {
		gw := s2dGateway(t, func(_, r map[string]any) { r["fence"] = map[string]any{"scope": "NONE"} })
		if plan := s2dPlan(gw); plan.Report.Refused() || plan.Artifacts == nil {
			t.Fatalf("an inert fence must not refuse, failed: %v", failedNames(plan.Report))
		}
	})

	t.Run("inferred static mode", func(t *testing.T) {
		gw := s2dGateway(t, func(_, r map[string]any) { delete(r, "mode") })
		if gw.Route.Mode != RouteModeStatic {
			t.Fatalf("fixture must infer static, got %q", gw.Route.Mode)
		}
		plan := s2dPlan(gw)
		if plan.Report.Refused() || plan.Artifacts == nil {
			t.Fatalf("a route with no mode key, bound to the source, must convert, failed: %v", failedNames(plan.Report))
		}
		if route := switchedRoute(t, plan.Artifacts.SwitchoverRules); route["mode"] != "dynamic" {
			t.Fatalf("converted mode = %v, want dynamic", route["mode"])
		}
		// The restore half puts back exactly the start route: no mode key added.
		want := s2dRouteOf(t, loadS2DDoc(t))
		delete(want, "mode")
		restore := switchedRoute(t, plan.Artifacts.RestoreRoute)
		if _, ok := restore["mode"]; ok {
			t.Fatalf("restore route gained a mode key: %v", restore["mode"])
		}
		if !reflect.DeepEqual(restore, want) {
			t.Fatalf("restore route =\n%v\nwant the no-mode start route\n%v", restore, want)
		}
	})

	t.Run("skipped secret check is advisory", func(t *testing.T) {
		plan := ReconcileStaticToDynamic(s2dInput, s2dGateway(t, nil), false, ClusterIDs{}, nil, "secrets: forbidden", ToDynamicLinkFacts{})
		if plan.Report.Refused() || plan.Artifacts == nil {
			t.Fatalf("a skipped secret check must not refuse, failed: %v", failedNames(plan.Report))
		}
		for _, p := range plan.Report.Preconditions {
			if p.Name == "staged auth secrets exist" {
				if !p.Skipped || p.Detail != "secrets: forbidden" {
					t.Fatalf("secret check = %+v, want a skip", p)
				}
				return
			}
		}
		t.Fatal("no staged auth secrets exist check")
	})

	t.Run("wrong declared type", func(t *testing.T) {
		in := s2dInput
		in.Type = TypeDynamic
		plan := ReconcileStaticToDynamic(in, canonicalS2DGateway(t, nil), false, ClusterIDs{}, nil, "", ToDynamicLinkFacts{})
		if !plan.Report.Refused() || plan.NothingToDo || plan.Mode != ModeConvertToDynamic {
			t.Fatalf("another declared type must be refused, got %+v", plan)
		}
	})
}

func TestReconcileStaticToDynamic_NothingToDo(t *testing.T) {
	plan := s2dPlan(canonicalS2DGateway(t, nil))
	if plan.Report.Refused() || !plan.NothingToDo || plan.Artifacts != nil || plan.Report.ConvertToDynamic {
		t.Fatalf("the canonical route must be nothing to do, got %+v", plan)
	}
	if plan.Mode != ModeConvertToDynamic {
		t.Fatalf("Mode = %q", plan.Mode)
	}
	want := []PreconditionResult{pass("route is already kcp's starting dynamic route")}
	if !reflect.DeepEqual(plan.Report.Preconditions, want) {
		t.Fatalf("preconditions = %+v, want %+v", plan.Report.Preconditions, want)
	}
}

// TestReconcileStaticToDynamic_DynamicNotCanonical: any single deviation
// from the canonical route fails one check only: "dynamic route is kcp's
// starting shape".
func TestReconcileStaticToDynamic_DynamicNotCanonical(t *testing.T) {
	routing := func(r map[string]any) map[string]any {
		return r["rules"].(map[string]any)["routing"].(map[string]any)
	}
	cases := map[string]func(r map[string]any){
		"extra condition": func(r map[string]any) {
			rt := routing(r)
			rt["conditions"] = append([]any{map[string]any{"topics": []any{"orders"}, "streamingDomain": "destination-domain"}}, rt["conditions"].([]any)...)
		},
		"condition to the target": func(r map[string]any) {
			routing(r)["conditions"].([]any)[0].(map[string]any)["streamingDomain"] = "destination-domain"
		},
		"condition with a narrower pattern": func(r map[string]any) {
			routing(r)["conditions"].([]any)[0].(map[string]any)["topicPatterns"] = []any{"orders.*"}
		},
		"coordination on neither domain": func(r map[string]any) {
			routing(r)["coordination"].(map[string]any)["group"] = "third"
		},
		"three domains": func(r map[string]any) {
			r["streamingDomains"] = append(r["streamingDomains"].([]any), map[string]any{"name": "third", "bootstrapServerId": "THIRD"})
		},
		"target not bound": func(r map[string]any) {
			r["streamingDomains"].([]any)[1] = map[string]any{"name": "third", "bootstrapServerId": "THIRD"}
		},
		"undeclared bootstrap id": func(r map[string]any) {
			r["streamingDomains"].([]any)[1].(map[string]any)["bootstrapServerId"] = "ELSEWHERE"
		},
		"non-empty fencing": func(r map[string]any) {
			r["rules"].(map[string]any)["fencing"] = []any{map[string]any{"topics": []any{"orders"}}}
		},
		"routing.default present": func(r map[string]any) {
			routing(r)["default"] = "source-domain"
		},
		"live route-level fence": func(r map[string]any) {
			r["fence"] = map[string]any{"scope": "ALL", "errorCode": "BROKER_NOT_AVAILABLE"}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			plan := s2dPlan(canonicalS2DGateway(t, mutate))
			if plan.NothingToDo || plan.Artifacts != nil || !plan.Report.Refused() {
				t.Fatalf("a deviation must refuse, got %+v", plan)
			}
			if got := failedNames(plan.Report); len(got) != 1 || got[0] != "dynamic route is kcp's starting shape" {
				t.Fatalf("failed checks = %v, want only the starting-shape check", got)
			}
			d := failedDetail(t, plan.Report, "dynamic route is kcp's starting shape")
			want := fmt.Sprintf("route %q is dynamic but not the shape staticToDynamicConversion produces (", "migration-route")
			if !strings.HasPrefix(d, want) || !strings.HasSuffix(d, "); kcp does not rewrite a dynamic route it did not produce. If a topic-based migration is under way, run dynamicMigration instead") {
				t.Fatalf("detail = %q", d)
			}
		})
	}

	t.Run("inert route-level fence is still canonical", func(t *testing.T) {
		plan := s2dPlan(canonicalS2DGateway(t, func(r map[string]any) { r["fence"] = map[string]any{"scope": "NONE"} }))
		if !plan.NothingToDo {
			t.Fatalf("an inert fence must not count as a deviation, got %+v", plan.Report)
		}
	})
	t.Run("security is not compared", func(t *testing.T) {
		plan := s2dPlan(canonicalS2DGateway(t, func(r map[string]any) { delete(r, "security") }))
		if !plan.NothingToDo {
			t.Fatalf("the security block is not part of the canonical shape, got %+v", plan.Report)
		}
	})
}

// The restore artifact must round-trip: it is the static route the run started
// from, so it parses back to the fixture route.
func TestReconcileStaticToDynamic_RestoreIsStartRoute(t *testing.T) {
	gw := s2dGateway(t, nil)
	plan := s2dPlan(gw)
	if plan.Artifacts == nil {
		t.Fatalf("expected a feasible plan, got %+v", plan.Report)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(plan.Artifacts.RestoreRoute, &doc); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(doc["route"], s2dRouteOf(t, loadS2DDoc(t))) {
		t.Fatalf("restore route = %v", doc["route"])
	}
}

func TestReconcile_StaticToDynamicTypeMustUseReconcileStaticToDynamic(t *testing.T) {
	plan := Reconcile(s2dInput, s2dGateway(t, nil), nil, nil, nil, LinkFacts{}, ClusterIDs{}, nil, "")
	if !plan.Report.Refused() {
		t.Fatal("the s2d type must be refused by Reconcile")
	}
	if plan.Mode != ModeConvertToDynamic {
		t.Fatalf("Mode = %q, want %q", plan.Mode, ModeConvertToDynamic)
	}
	if d := failedDetail(t, plan.Report, "conversion reconciled by ReconcileStaticToDynamic"); !strings.Contains(d, "ReconcileStaticToDynamic") {
		t.Fatalf("detail = %q", d)
	}
}

// toDynamicInput is s2dInput declaring coordination.
func toDynamicInput(coordination Coordination) ReconcileInput {
	in := s2dInput
	in.Coordination = coordination
	return in
}

// kcpStaticFence is the route-level fence kcp writes on a static route.
func kcpStaticFence() map[string]any {
	return map[string]any{"scope": "ALL", "errorCode": "BROKER_NOT_AVAILABLE"}
}

// TestReconcileToDynamic_SourceMode_UnchangedArtifacts: source coordination,
// declared or defaulted (empty), builds today's converted and restore routes
// byte for byte. The goldens were captured before coordination existed.
func TestReconcileToDynamic_SourceMode_UnchangedArtifacts(t *testing.T) {
	wantSwitch, err := os.ReadFile("testdata/s2d-source-converted-route.golden.yaml")
	if err != nil {
		t.Fatal(err)
	}
	wantRestore, err := os.ReadFile("testdata/s2d-source-restore-route.golden.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []Coordination{"", CoordinationSource} {
		t.Run(fmt.Sprintf("coordination %q", c), func(t *testing.T) {
			plan := ReconcileStaticToDynamic(toDynamicInput(c), s2dGateway(t, nil), false, ClusterIDs{}, nil, "", ToDynamicLinkFacts{})
			if plan.Report.Refused() || plan.Artifacts == nil {
				t.Fatalf("expected a feasible plan, failed: %v", failedNames(plan.Report))
			}
			if string(plan.Artifacts.SwitchoverRules) != string(wantSwitch) {
				t.Errorf("SwitchoverRules =\n%s\nwant\n%s", plan.Artifacts.SwitchoverRules, wantSwitch)
			}
			if string(plan.Artifacts.RestoreRoute) != string(wantRestore) {
				t.Errorf("RestoreRoute =\n%s\nwant\n%s", plan.Artifacts.RestoreRoute, wantRestore)
			}
			if plan.Artifacts.FencedAtStart {
				t.Error("FencedAtStart must be false on an unfenced route")
			}
		})
	}
}

// TestReconcileToDynamic_AlreadyDynamicSameCoordination_NothingToDo: kcp's
// starting dynamic route with the declared coordination is a completed
// conversion, in either mode.
func TestReconcileToDynamic_AlreadyDynamicSameCoordination_NothingToDo(t *testing.T) {
	for _, c := range []Coordination{CoordinationSource, CoordinationDestination} {
		t.Run(string(c), func(t *testing.T) {
			plan := ReconcileStaticToDynamic(toDynamicInput(c), canonicalS2DGatewayWith(t, c, nil), false, ClusterIDs{}, nil, "", ToDynamicLinkFacts{})
			if plan.Report.Refused() || !plan.NothingToDo || plan.Artifacts != nil || plan.Report.ConvertToDynamic {
				t.Fatalf("the converted route must be nothing to do, got %+v", plan)
			}
			want := []PreconditionResult{pass("route is already kcp's starting dynamic route")}
			if !reflect.DeepEqual(plan.Report.Preconditions, want) {
				t.Fatalf("preconditions = %+v, want %+v", plan.Report.Preconditions, want)
			}
		})
	}
}

// TestReconcileToDynamic_AlreadyDynamicOtherCoordination_Refuses: kcp's
// starting dynamic route coordinating on the other domain than the manifest
// declares is refused, naming both values (R7a): s2d never moves coordination.
func TestReconcileToDynamic_AlreadyDynamicOtherCoordination_Refuses(t *testing.T) {
	for _, tc := range []struct{ declared, live Coordination }{
		{CoordinationSource, CoordinationDestination},
		{CoordinationDestination, CoordinationSource},
	} {
		t.Run("declared "+string(tc.declared), func(t *testing.T) {
			plan := ReconcileStaticToDynamic(toDynamicInput(tc.declared), canonicalS2DGatewayWith(t, tc.live, nil), false, ClusterIDs{}, nil, "", ToDynamicLinkFacts{})
			if !plan.Report.Refused() || plan.NothingToDo || plan.Artifacts != nil || plan.Report.ConvertToDynamic {
				t.Fatalf("expected a refusal with nothing to act on, got %+v", plan)
			}
			if got := failedNames(plan.Report); len(got) != 1 || got[0] != "route coordination matches the manifest" {
				t.Fatalf("failed checks = %v, want only the coordination check", got)
			}
			d := failedDetail(t, plan.Report, "route coordination matches the manifest")
			for _, s := range []string{
				"consumerGroupCoordination: " + string(tc.declared),
				"on the " + string(tc.live) + " domain",
				"never moves coordination",
			} {
				if !strings.Contains(d, s) {
					t.Errorf("detail %q does not contain %q", d, s)
				}
			}
		})
	}
}

// TestReconcileToDynamic_OwnStaticFence_ResumesInDestinationMode: kcp's own
// static fence on the source-bound static route is an earlier destination-mode
// run interrupted between fence and convert (R5a): the plan resumes with
// FencedAtStart set, and neither the converted nor the restore route keeps
// the fence.
func TestReconcileToDynamic_OwnStaticFence_ResumesInDestinationMode(t *testing.T) {
	gw := s2dGateway(t, func(_, r map[string]any) { r["fence"] = kcpStaticFence() })
	plan := destPlan(gw, destLink(nil))
	if plan.Report.Refused() || plan.Artifacts == nil || plan.NothingToDo || !plan.Report.ConvertToDynamic {
		t.Fatalf("expected a feasible plan, failed: %v (%+v)", failedNames(plan.Report), plan.Report.Preconditions)
	}
	if !plan.Artifacts.FencedAtStart {
		t.Error("FencedAtStart must be true when the route carries kcp's static fence")
	}
	switched := switchedRoute(t, plan.Artifacts.SwitchoverRules)
	if _, ok := switched["fence"]; ok {
		t.Error("the converted route must not carry the fence")
	}
	if group := switched["rules"].(map[string]any)["routing"].(map[string]any)["coordination"].(map[string]any)["group"]; group != "destination-domain" {
		t.Errorf("coordination.group = %v, want destination-domain", group)
	}
	restore := switchedRoute(t, plan.Artifacts.RestoreRoute)
	if _, ok := restore["fence"]; ok {
		t.Error("the restore route must be the unfenced static route")
	}
	want := s2dRouteOf(t, loadS2DDoc(t))
	if !reflect.DeepEqual(restore, want) {
		t.Errorf("restore route =\n%v\nwant the unfenced start route\n%v", restore, want)
	}
}

// TestReconcileToDynamic_OwnStaticFence_RefusedInSourceMode: source mode has
// no fence phase, so kcp's static fence is not one of its runs and is refused
// as today.
func TestReconcileToDynamic_OwnStaticFence_RefusedInSourceMode(t *testing.T) {
	gw := s2dGateway(t, func(_, r map[string]any) { r["fence"] = kcpStaticFence() })
	plan := ReconcileStaticToDynamic(toDynamicInput(CoordinationSource), gw, false, ClusterIDs{}, nil, "", ToDynamicLinkFacts{})
	if !plan.Report.Refused() || plan.Artifacts != nil {
		t.Fatalf("expected a refusal, got %+v", plan)
	}
	if got := failedNames(plan.Report); len(got) != 1 || got[0] != "route carries no fence" {
		t.Fatalf("failed checks = %v, want only the fence check", got)
	}
	if d := failedDetail(t, plan.Report, "route carries no fence"); !strings.Contains(d, "kcp's all-at-once fence") {
		t.Errorf("detail = %q", d)
	}
}

// TestReconcileToDynamic_ForeignFence_Refused: a fence kcp didn't write, or
// any rules.fencing entry, is refused in either mode, kcp's own fence
// alongside it included.
func TestReconcileToDynamic_ForeignFence_Refused(t *testing.T) {
	cases := map[string]struct {
		mutate   func(r map[string]any)
		contains string
	}{
		"foreign route fence": {
			mutate: func(r map[string]any) {
				r["fence"] = map[string]any{"scope": "ALL", "errorCode": "UNKNOWN_SERVER_ERROR", "errorMessage": "maintenance"}
			},
			contains: "a fence kcp didn't write",
		},
		"kcp fence with rules.fencing": {
			mutate: func(r map[string]any) {
				r["fence"] = kcpStaticFence()
				r["rules"] = map[string]any{"fencing": []any{map[string]any{"topics": []any{"orders"}}}}
			},
			contains: "rules.fencing",
		},
	}
	for name, tc := range cases {
		for _, c := range []Coordination{CoordinationSource, CoordinationDestination} {
			t.Run(name+"/"+string(c), func(t *testing.T) {
				gw := s2dGateway(t, func(_, r map[string]any) { tc.mutate(r) })
				plan := ReconcileStaticToDynamic(toDynamicInput(c), gw, false, ClusterIDs{}, nil, "", ToDynamicLinkFacts{})
				if !plan.Report.Refused() || plan.Artifacts != nil {
					t.Fatalf("expected a refusal, got %+v", plan)
				}
				if got := failedNames(plan.Report); len(got) != 1 || got[0] != "route carries no fence" {
					t.Fatalf("failed checks = %v, want only the fence check", got)
				}
				if d := failedDetail(t, plan.Report, "route carries no fence"); !strings.Contains(d, tc.contains) {
					t.Errorf("detail %q does not contain %q", d, tc.contains)
				}
			})
		}
	}
}

// TestReconcileToDynamic_DestinationDeviation: in destination mode a dynamic
// route that is neither kcp's destination nor its source starting shape fails
// the starting-shape check, naming the target as the expected coordination.
func TestReconcileToDynamic_DestinationDeviation(t *testing.T) {
	gw := canonicalS2DGatewayWith(t, CoordinationDestination, func(r map[string]any) {
		r["rules"].(map[string]any)["routing"].(map[string]any)["coordination"].(map[string]any)["group"] = "third"
	})
	plan := ReconcileStaticToDynamic(toDynamicInput(CoordinationDestination), gw, false, ClusterIDs{}, nil, "", ToDynamicLinkFacts{})
	if got := failedNames(plan.Report); len(got) != 1 || got[0] != "dynamic route is kcp's starting shape" {
		t.Fatalf("failed checks = %v, want only the starting-shape check", got)
	}
	if d := failedDetail(t, plan.Report, "dynamic route is kcp's starting shape"); !strings.Contains(d, `coordination.group is "third", not the target domain "destination-domain"`) {
		t.Errorf("detail = %q", d)
	}
}

// destLink is destination-mode link facts over the s2d fixture: "orders" is
// mirrored on the link, "payments" is a source topic with no mirror. tracked
// is each source group's committed topics.
func destLink(tracked map[string][]string) ToDynamicLinkFacts {
	return ToDynamicLinkFacts{
		Mirrors:      []LinkMirror{{SourceTopic: "orders", MirrorTopic: "orders", State: MirrorActive, Status: "ACTIVE"}},
		SourceTopics: []string{"orders", "payments"},
		TargetTopics: []string{"orders"},
		Groups: GroupFacts{
			TrackedTopics: tracked,
			TargetStates:  map[string]string{},
			TargetTypes:   map[string]string{},
		},
		Enabled: true,
	}
}

// destPlan reconciles a destination-mode conversion of gw with link.
func destPlan(gw *GatewayConfig, link ToDynamicLinkFacts) *Plan {
	return ReconcileStaticToDynamic(toDynamicInput(CoordinationDestination), gw, false, ClusterIDs{}, nil, "", link)
}

// TestReconcileToDynamic_Destination_Artifacts: a destination-mode plan moves
// groups and carries the fence phase's artifacts: kcp's static fence fragment,
// the converted route coordinating on the destination, and, for both the
// unfence and the unconfirmed-convert restore, the start route without a
// fence, whole. The fixture's start route has no fence, so that route is the
// source-mode restore route byte for byte.
func TestReconcileToDynamic_Destination_Artifacts(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	wantFence := read("s2d-destination-fence-fragment.golden.yaml")
	wantSwitch := read("s2d-destination-converted-route.golden.yaml")
	wantRestore := read("s2d-source-restore-route.golden.yaml")

	for name, fence := range map[string]map[string]any{"unfenced start": nil, "kcp's fence at start": kcpStaticFence()} {
		t.Run(name, func(t *testing.T) {
			gw := s2dGateway(t, func(_, r map[string]any) {
				if fence != nil {
					r["fence"] = fence
				}
			})
			plan := destPlan(gw, destLink(map[string][]string{"orders-app": {"orders"}}))
			if plan.Report.Refused() || plan.Artifacts == nil || plan.NothingToDo || !plan.Report.ConvertToDynamic {
				t.Fatalf("expected a feasible plan, failed: %v (%+v)", failedNames(plan.Report), plan.Report.Preconditions)
			}
			if !plan.GroupsMove {
				t.Error("a destination-mode plan moves groups: GroupsMove must be true")
			}
			if plan.Report.Coordination != CoordinationDestination {
				t.Errorf("Report.Coordination = %q, want destination", plan.Report.Coordination)
			}
			a := plan.Artifacts
			if string(a.FenceRules) != wantFence {
				t.Errorf("FenceRules =\n%s\nwant\n%s", a.FenceRules, wantFence)
			}
			if string(a.SwitchoverRules) != wantSwitch {
				t.Errorf("SwitchoverRules =\n%s\nwant\n%s", a.SwitchoverRules, wantSwitch)
			}
			if string(a.RestoreRoute) != wantRestore {
				t.Errorf("RestoreRoute =\n%s\nwant\n%s", a.RestoreRoute, wantRestore)
			}
			if string(a.RollbackFenceRules) != wantRestore {
				t.Errorf("RollbackFenceRules =\n%s\nwant\n%s", a.RollbackFenceRules, wantRestore)
			}
			if _, ok := switchedRoute(t, a.RestoreRoute)["fence"]; ok {
				t.Error("the restore route must carry no fence")
			}
			if !a.RollbackAllowed {
				t.Error("RollbackAllowed must be true")
			}
			if a.FencedAtStart != (fence != nil) {
				t.Errorf("FencedAtStart = %v, want %v", a.FencedAtStart, fence != nil)
			}
		})
	}
}

// TestReconcileToDynamic_Destination_UnfencedPlanIsNotFencedAtStart: an
// unfenced destination-mode start is a first run, not a resume: FencedAtStart
// is false (it is not just "coordination is destination"), and its restore
// route is the unfenced start route.
func TestReconcileToDynamic_Destination_UnfencedPlanIsNotFencedAtStart(t *testing.T) {
	gw := s2dGateway(t, nil)
	plan := destPlan(gw, destLink(nil))
	if plan.Report.Refused() || plan.Artifacts == nil {
		t.Fatalf("expected a feasible plan, failed: %v", failedNames(plan.Report))
	}
	if plan.Artifacts.FencedAtStart {
		t.Error("FencedAtStart must be false on an unfenced destination-mode start")
	}
	want, err := BuildRollbackFenceRoute(gw.Route.Raw)
	if err != nil {
		t.Fatal(err)
	}
	if string(plan.Artifacts.RestoreRoute) != string(want) {
		t.Errorf("RestoreRoute =\n%s\nwant\n%s", plan.Artifacts.RestoreRoute, want)
	}
}

// TestReconcileToDynamic_Destination_GroupOnMixedTopicsRefuses: a group
// committed on a mirrored and an unmirrored topic refuses the whole group
// (R9), naming the group, the topic and the two fixes, in s2d's wording.
func TestReconcileToDynamic_Destination_GroupOnMixedTopicsRefuses(t *testing.T) {
	plan := destPlan(s2dGateway(t, nil), destLink(map[string][]string{"mixed-app": {"orders", "payments"}}))
	if !plan.Report.Refused() || plan.Artifacts != nil || plan.GroupsMove {
		t.Fatalf("expected a refusal with no artifacts, got %+v", plan)
	}
	if got := failedNames(plan.Report); len(got) != 1 || got[0] != GroupScopeCheckName {
		t.Fatalf("failed checks = %v, want only the group-scope check", got)
	}
	d := failedDetail(t, plan.Report, GroupScopeCheckName)
	for _, s := range []string{
		"mixed-app (payments)",
		"will fail once the route coordinates consumer groups on the destination",
		"mirror the topic on the cluster link",
		"retire the group",
		"delete the group or its offsets on those topics",
		"stopping its consumers alone does not clear this refusal",
	} {
		if !strings.Contains(d, s) {
			t.Errorf("detail %q does not contain %q", d, s)
		}
	}
	if strings.Contains(d, "after the switch those topics are not reachable") {
		t.Errorf("detail %q carries the dynamic-to-static wording", d)
	}
}

// TestReconcileToDynamic_Destination_GroupWithoutCommitsIgnored: a group with
// no commits is not tracked: it neither refuses the group rule nor reaches
// the split-brain check, even when active on the destination.
func TestReconcileToDynamic_Destination_GroupWithoutCommitsIgnored(t *testing.T) {
	link := destLink(map[string][]string{"idle-app": {}, "orders-app": {"orders"}})
	link.Groups.TargetStates = map[string]string{"idle-app": "Stable"}
	plan := destPlan(s2dGateway(t, nil), link)
	if plan.Report.Refused() || plan.Artifacts == nil {
		t.Fatalf("expected a feasible plan, failed: %v (%+v)", failedNames(plan.Report), plan.Report.Preconditions)
	}
	for _, name := range []string{GroupScopeCheckName, GroupSplitBrainCheckName, GroupShareClashCheckName} {
		if !hasPassed(plan.Report, name) {
			t.Errorf("check %q not reported as passed: %+v", name, plan.Report.Preconditions)
		}
	}
}

// TestReconcileToDynamic_Destination_UnmirroredUncommittedTopicWarns: a source
// topic with no mirror and no commits is a warning, never a refusal (R11),
// telling the operator it needs a mirror before clients commit on it.
func TestReconcileToDynamic_Destination_UnmirroredUncommittedTopicWarns(t *testing.T) {
	plan := destPlan(s2dGateway(t, nil), destLink(map[string][]string{"orders-app": {"orders"}}))
	if plan.Report.Refused() || plan.Artifacts == nil {
		t.Fatalf("expected a feasible plan, failed: %v", failedNames(plan.Report))
	}
	var warning string
	for _, w := range plan.Report.Warnings {
		if strings.Contains(w, "payments") {
			warning = w
		}
	}
	if warning == "" {
		t.Fatalf("warnings = %q, want one naming payments", plan.Report.Warnings)
	}
	for _, s := range []string{"not mirrored on the cluster link", "first commit", "mirror"} {
		if !strings.Contains(warning, s) {
			t.Errorf("warning %q does not contain %q", warning, s)
		}
	}
	if strings.Contains(warning, "the route sends their traffic to the destination") {
		t.Errorf("warning %q carries the dynamic-to-static wording", warning)
	}
}

// TestReconcileToDynamic_Destination_SplitBrainRefuses: an in-scope group
// active on the destination refuses (R8).
func TestReconcileToDynamic_Destination_SplitBrainRefuses(t *testing.T) {
	link := destLink(map[string][]string{"orders-app": {"orders"}})
	link.Groups.TargetStates = map[string]string{"orders-app": "Stable"}
	plan := destPlan(s2dGateway(t, nil), link)
	if !plan.Report.Refused() || plan.Artifacts != nil {
		t.Fatalf("expected a refusal, got %+v", plan)
	}
	if got := failedNames(plan.Report); len(got) != 1 || got[0] != GroupSplitBrainCheckName {
		t.Fatalf("failed checks = %v, want only the split-brain check", got)
	}
	if d := failedDetail(t, plan.Report, GroupSplitBrainCheckName); !strings.Contains(d, "orders-app (Stable)") {
		t.Errorf("detail = %q", d)
	}
}

// TestReconcileToDynamic_Destination_CredentialDeniedRefuses: a credential
// that cannot write offsets on the destination refuses, and the group checks,
// which would read listings the credential checks cannot vouch for, do not
// run.
func TestReconcileToDynamic_Destination_CredentialDeniedRefuses(t *testing.T) {
	link := destLink(map[string][]string{"mixed-app": {"orders", "payments"}})
	link.Groups.TargetCommitDenied = "the destination credential may not commit offsets"
	plan := destPlan(s2dGateway(t, nil), link)
	if !plan.Report.Refused() || plan.Artifacts != nil {
		t.Fatalf("expected a refusal, got %+v", plan)
	}
	if got := failedNames(plan.Report); len(got) != 1 || got[0] != TargetOffsetCommitCheckName {
		t.Fatalf("failed checks = %v, want only the offset-write check", got)
	}
	for _, p := range plan.Report.Preconditions {
		if p.Name == GroupScopeCheckName {
			t.Errorf("the group rule must not run after a credential refusal: %+v", p)
		}
	}
}

// TestReconcileToDynamic_SourceMode_IgnoresLinkFacts: source mode runs no
// group or credential check, whatever link facts it is handed.
func TestReconcileToDynamic_SourceMode_IgnoresLinkFacts(t *testing.T) {
	link := destLink(map[string][]string{"mixed-app": {"orders", "payments"}})
	link.Groups.TargetCommitDenied = "denied"
	want := s2dPlan(s2dGateway(t, nil))
	got := ReconcileStaticToDynamic(toDynamicInput(CoordinationSource), s2dGateway(t, nil), false, ClusterIDs{}, nil, "", link)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("source-mode plan with link facts =\n%+v\nwant\n%+v", got, want)
	}
	if got.GroupsMove {
		t.Error("a source-mode plan moves no group")
	}
}

// TestCheckToDynamicFenced_RefusesWhenFenceMissing: after the fence step the
// route must still be static on the source and carry kcp's static fence.
func TestCheckToDynamicFenced_RefusesWhenFenceMissing(t *testing.T) {
	in := toDynamicInput(CoordinationDestination)

	fenced := CheckToDynamicFenced(in, s2dGateway(t, func(_, r map[string]any) { r["fence"] = kcpStaticFence() }))
	for _, p := range fenced {
		if !p.OK {
			t.Errorf("fenced route: check %q failed: %s", p.Name, p.Detail)
		}
	}
	if len(fenced) == 0 {
		t.Fatal("no checks reported for the fenced route")
	}

	cases := map[string]struct {
		gw       *GatewayConfig
		failed   string
		contains string
	}{
		"fence removed": {
			gw: s2dGateway(t, nil), failed: "route carries kcp's static fence", contains: "no longer carries kcp's fence",
		},
		"foreign fence": {
			gw: s2dGateway(t, func(_, r map[string]any) {
				r["fence"] = map[string]any{"scope": "ALL", "errorCode": "UNKNOWN_SERVER_ERROR"}
			}),
			failed: "route carries kcp's static fence", contains: "no longer carries kcp's fence",
		},
		"route dynamic": {
			gw: canonicalS2DGatewayWith(t, CoordinationDestination, nil), failed: "route is static on the source domain", contains: "is \"dynamic\"",
		},
		"route missing": {
			gw: &GatewayConfig{}, failed: "route exists", contains: "not found",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := CheckToDynamicFenced(in, tc.gw)
			var failed []string
			var detail string
			for _, p := range got {
				if !p.OK {
					failed = append(failed, p.Name)
					detail = p.Detail
				}
			}
			if len(failed) != 1 || failed[0] != tc.failed {
				t.Fatalf("failed checks = %v, want only %q", failed, tc.failed)
			}
			if !strings.Contains(detail, tc.contains) {
				t.Errorf("detail %q does not contain %q", detail, tc.contains)
			}
		})
	}
}

// hasPassed reports whether r carries the named check as passed.
func hasPassed(r Report, name string) bool {
	for _, p := range r.Preconditions {
		if p.Name == name && p.OK && !p.Skipped {
			return true
		}
	}
	return false
}

// TestReconcileToDynamic_Destination_LinkFactsNotReadRefuses: a destination-mode plan moves consumer groups, so
// it must never skip the group checks because its caller did not read the link and group facts (Enabled false):
// it refuses, failing closed. Source mode reads none of them and is unchanged.
func TestReconcileToDynamic_Destination_LinkFactsNotReadRefuses(t *testing.T) {
	plan := ReconcileStaticToDynamic(toDynamicInput(CoordinationDestination), s2dGateway(t, nil), false, ClusterIDs{}, nil, "", ToDynamicLinkFacts{})
	if !plan.Report.Refused() || plan.Artifacts != nil || plan.GroupsMove {
		t.Fatalf("expected a refusal, got %+v", plan)
	}
	if got := failedNames(plan.Report); len(got) != 1 || got[0] != ToDynamicGroupFactsReadCheckName {
		t.Fatalf("failed checks = %v, want only %q", got, ToDynamicGroupFactsReadCheckName)
	}
	if d := failedDetail(t, plan.Report, ToDynamicGroupFactsReadCheckName); !strings.Contains(d, "consumerGroupCoordination is destination") {
		t.Errorf("detail = %q", d)
	}

	source := ReconcileStaticToDynamic(toDynamicInput(CoordinationSource), s2dGateway(t, nil), false, ClusterIDs{}, nil, "", ToDynamicLinkFacts{})
	if source.Report.Refused() {
		t.Fatalf("source mode must not need link facts, failed: %v", failedNames(source.Report))
	}
	for _, pc := range source.Report.Preconditions {
		if pc.Name == ToDynamicGroupFactsReadCheckName {
			t.Errorf("source mode ran %q", pc.Name)
		}
	}
}
