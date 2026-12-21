package reconcile

import (
	"os"
	"reflect"
	"testing"

	"github.com/goccy/go-yaml"
)

// s2dFixturePath is the static-on-source gateway CR the s2d tests start from.
const s2dFixturePath = "testdata/s2d-static-gateway.yaml"

// loadS2DDoc parses the s2d fixture CR into a fresh tree.
func loadS2DDoc(t *testing.T) map[string]any {
	t.Helper()
	b, err := os.ReadFile(s2dFixturePath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatalf("parse %s: %v", s2dFixturePath, err)
	}
	return doc
}

// s2dRouteOf returns the doc's first route, the one the fixture names
// migration-route.
func s2dRouteOf(t *testing.T, doc map[string]any) map[string]any {
	t.Helper()
	route, ok := doc["spec"].(map[string]any)["routes"].([]any)[0].(map[string]any)
	if !ok {
		t.Fatal("fixture has no route")
	}
	return route
}

// deepCopyRoute round-trips v through YAML so a test can mutate the copy.
func deepCopyRoute(t *testing.T, v map[string]any) map[string]any {
	t.Helper()
	b, err := yaml.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := yaml.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestBuildConvertedDynamicRoute: the converted route equals the input
// on every key except streamingDomain, mode, fence, streamingDomains and rules.
func TestBuildConvertedDynamicRoute(t *testing.T) {
	withMode := s2dRouteOf(t, loadS2DDoc(t))
	noMode := deepCopyRoute(t, withMode)
	delete(noMode, "mode")
	inertFence := deepCopyRoute(t, withMode)
	inertFence["fence"] = map[string]any{"scope": "NONE"}

	for name, raw := range map[string]map[string]any{
		"route-conversion route made static": withMode,
		"no mode key":                        noMode,
		"inert fence":                        inertFence,
	} {
		t.Run(name, func(t *testing.T) {
			before := deepCopyRoute(t, raw)
			b, err := BuildConvertedDynamicRoute(raw, "source-domain", "SOURCE", "destination-domain", "DESTINATION", CoordinationSource)
			if err != nil {
				t.Fatal(err)
			}
			route := switchedRoute(t, b)

			if route["mode"] != "dynamic" {
				t.Errorf("mode = %v, want dynamic", route["mode"])
			}
			wantDomains := []any{
				map[string]any{"name": "source-domain", "bootstrapServerId": "SOURCE"},
				map[string]any{"name": "destination-domain", "bootstrapServerId": "DESTINATION"},
			}
			if !reflect.DeepEqual(route["streamingDomains"], wantDomains) {
				t.Errorf("streamingDomains = %v, want %v", route["streamingDomains"], wantDomains)
			}
			wantRules := map[string]any{
				"routing": map[string]any{
					"coordination": map[string]any{"group": "source-domain"},
					"conditions": []any{
						map[string]any{"topicPatterns": []any{".*"}, "streamingDomain": "source-domain"},
					},
				},
				"fencing": []any{},
			}
			if !reflect.DeepEqual(route["rules"], wantRules) {
				t.Errorf("rules = %v, want %v", route["rules"], wantRules)
			}
			for _, k := range []string{"streamingDomain", "fence"} {
				if _, ok := route[k]; ok {
					t.Errorf("converted route must not carry %s", k)
				}
			}

			replaced := map[string]bool{"streamingDomain": true, "mode": true, "fence": true, "streamingDomains": true, "rules": true}
			for k, v := range before {
				if replaced[k] {
					continue
				}
				if !reflect.DeepEqual(route[k], v) {
					t.Errorf("key %s = %v, want it unchanged (%v)", k, route[k], v)
				}
			}
			for k := range route {
				if _, ok := before[k]; !ok && !replaced[k] {
					t.Errorf("converted route adds key %s", k)
				}
			}
			if !reflect.DeepEqual(raw, before) {
				t.Error("raw must not be modified")
			}
		})
	}
}

// TestBuildRestoreStaticRoute: the restore artifact is the live static route,
// wrapped as {route: …}, with nothing added or removed.
func TestBuildRestoreStaticRoute(t *testing.T) {
	raw := s2dRouteOf(t, loadS2DDoc(t))
	before := deepCopyRoute(t, raw)
	b, err := BuildRestoreStaticRoute(raw)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc) != 1 {
		t.Fatalf("restore artifact must hold only route, got keys %v", doc)
	}
	if !reflect.DeepEqual(doc["route"], before) {
		t.Fatalf("restore route = %v, want %v", doc["route"], before)
	}
}

// TestConvertedDynamicRules_CoordinationOnTarget: in destination mode the
// starting rules pin coordination on the target domain; the single catch-all
// still routes every topic to the source.
func TestConvertedDynamicRules_CoordinationOnTarget(t *testing.T) {
	got := convertedDynamicRules("destination-domain", "source-domain")
	want := map[string]any{
		"routing": map[string]any{
			"coordination": map[string]any{"group": "destination-domain"},
			"conditions": []any{
				map[string]any{"topicPatterns": []any{".*"}, "streamingDomain": "source-domain"},
			},
		},
		"fencing": []any{},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rules = %v, want %v", got, want)
	}
}

// TestBuildConvertedDynamicRoute_CoordinationDestination: the converted route
// for destination coordination, byte for byte. It differs from the source-mode
// route only in coordination.group.
func TestBuildConvertedDynamicRoute_CoordinationDestination(t *testing.T) {
	b, err := BuildConvertedDynamicRoute(s2dRouteOf(t, loadS2DDoc(t)), "source-domain", "SOURCE", "destination-domain", "DESTINATION", CoordinationDestination)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/s2d-destination-converted-route.golden.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != string(want) {
		t.Fatalf("converted route =\n%s\nwant\n%s", b, want)
	}
}
