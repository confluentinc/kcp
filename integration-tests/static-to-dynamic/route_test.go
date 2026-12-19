package statictodynamic

import (
	"testing"

	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/require"
)

var testDomains = Domains{Source: "source-domain", SourceID: "SOURCE", Dest: "destination-domain", DestID: "DESTINATION"}

// templateCR is the gateway CR as setup.sh renders it (route trimmed to what
// the checks read), read back the way the harness reads it: YAML.
const templateCR = `
apiVersion: platform.confluent.io/v1beta1
kind: Gateway
spec:
  routes:
    - name: other-route
      mode: dynamic
    - name: s2d-route
      endpoint: bootstrap.gw.local:9595
      brokerIdentificationStrategy: {type: host, pattern: "broker$(nodeId).gw.local"}
      mode: static
      streamingDomain: {name: source-domain, bootstrapServerId: SOURCE}
      security:
        client: {authentication: {type: none}, tls: {secretRef: client-tls}}
        cluster:
          source-domain: {auth: passthrough}
          destination-domain: {auth: swap, secretStore: file-store, authentication: {type: plain}}
`

func templateRoute(t *testing.T) map[string]any {
	t.Helper()
	r := FindRoute([]byte(templateCR), "s2d-route")
	require.NotNil(t, r)
	return r
}

func TestFindRoute_PicksTheNamedRoute(t *testing.T) {
	require.Equal(t, "bootstrap.gw.local:9595", templateRoute(t)["endpoint"])
	require.Nil(t, FindRoute([]byte(templateCR), "missing"))
	require.Nil(t, FindRoute([]byte("{not yaml"), "s2d-route"))
}

func TestStaticOnSourceProblems_TemplateRoutePasses(t *testing.T) {
	r := templateRoute(t)
	require.Empty(t, StaticOnSourceProblems(r, testDomains, r["security"]))
}

func TestStaticOnSourceProblems_AcceptsWhatTheCRDDefaultsOnto(t *testing.T) {
	r := templateRoute(t)
	r["streamingDomains"] = []any{}
	r["rules"] = map[string]any{}
	r["fence"] = map[string]any{"scope": "NONE"}
	require.Empty(t, StaticOnSourceProblems(r, testDomains, templateRoute(t)["security"]))
}

func TestStaticOnSourceProblems_FlagsEachDeviation(t *testing.T) {
	sec := templateRoute(t)["security"]
	for name, mutate := range map[string]func(map[string]any){
		"dynamic": func(r map[string]any) { r["mode"] = "dynamic" },
		"on target": func(r map[string]any) {
			r["streamingDomain"] = map[string]any{"name": "destination-domain", "bootstrapServerId": "DESTINATION"}
		},
		"wrong id": func(r map[string]any) {
			r["streamingDomain"] = map[string]any{"name": "source-domain", "bootstrapServerId": "OTHER"}
		},
		"fenced": func(r map[string]any) {
			r["fence"] = map[string]any{"scope": "ALL", "errorCode": "BROKER_NOT_AVAILABLE"}
		},
		"has rules": func(r map[string]any) {
			r["rules"] = map[string]any{"fencing": []any{}, "routing": map[string]any{"coordination": map[string]any{"group": "source-domain"}}}
		},
		"has domains": func(r map[string]any) { r["streamingDomains"] = []any{map[string]any{"name": "source-domain"}} },
		"security changed": func(r map[string]any) {
			delete(r["security"].(map[string]any)["cluster"].(map[string]any), "destination-domain")
		},
	} {
		r := DeepCopy(templateRoute(t))
		mutate(r)
		require.NotEmptyf(t, StaticOnSourceProblems(r, testDomains, sec), "%s must be flagged", name)
	}
	require.NotEmpty(t, StaticOnSourceProblems(nil, testDomains, sec))
}

func TestStaticOnSourceRoute_RestoresTheStartRouteFromAnyShape(t *testing.T) {
	start := templateRoute(t)
	require.True(t, jsonEqual(start, StaticOnSourceRoute(start, testDomains)), "the template route is already the start route")

	dyn := CanonicalDynamicRoute(start, testDomains)
	dyn["fence"] = map[string]any{"scope": "ALL", "errorCode": "BROKER_NOT_AVAILABLE"}
	back := StaticOnSourceRoute(dyn, testDomains)
	require.Empty(t, StaticOnSourceProblems(back, testDomains, start["security"]))
	require.True(t, jsonEqual(start, back))
	require.Equal(t, "dynamic", dyn["mode"], "StaticOnSourceRoute must not mutate its input")
}

func TestCanonicalDynamicProblems_CanonicalRoutePasses(t *testing.T) {
	built := CanonicalDynamicRoute(templateRoute(t), testDomains)
	require.Empty(t, CanonicalDynamicProblems(built, testDomains))
	require.Equal(t, "static", templateRoute(t)["mode"])

	// Read back from the CR, with the empty singular binding the CRD defaults
	// onto a dynamic route and the domains in the other order.
	built["streamingDomain"] = map[string]any{"name": "", "bootstrapServerId": ""}
	sds := built["streamingDomains"].([]any)
	built["streamingDomains"] = []any{sds[1], sds[0]}
	raw, err := yaml.Marshal(map[string]any{"spec": map[string]any{"routes": []any{built}}})
	require.NoError(t, err)
	back := FindRoute(raw, "s2d-route")
	require.Empty(t, CanonicalDynamicProblems(back, testDomains))
	require.True(t, jsonEqual(templateRoute(t)["security"], back["security"]))
	require.True(t, jsonEqual(templateRoute(t)["brokerIdentificationStrategy"], back["brokerIdentificationStrategy"]))
}

func TestCanonicalDynamicProblems_FlagsEachDeviation(t *testing.T) {
	for name, mutate := range map[string]func(map[string]any){
		"static": func(r map[string]any) { r["mode"] = "static" },
		"one domain": func(r map[string]any) {
			r["streamingDomains"] = []any{map[string]any{"name": "source-domain", "bootstrapServerId": "SOURCE"}}
		},
		"wrong id": func(r map[string]any) {
			r["streamingDomains"] = []any{
				map[string]any{"name": "source-domain", "bootstrapServerId": "SOURCE"},
				map[string]any{"name": "destination-domain", "bootstrapServerId": "OTHER"},
			}
		},
		"bound singular": func(r map[string]any) {
			r["streamingDomain"] = map[string]any{"name": "source-domain", "bootstrapServerId": "SOURCE"}
		},
		"coordination on target": func(r map[string]any) {
			routing(r)["coordination"] = map[string]any{"group": "destination-domain"}
		},
		"extra condition": func(r map[string]any) {
			routing(r)["conditions"] = append([]any{map[string]any{"topics": []any{"s2d-topic-002"}, "streamingDomain": "source-domain"}},
				routing(r)["conditions"].([]any)...)
		},
		"catch-all to target": func(r map[string]any) {
			routing(r)["conditions"] = []any{map[string]any{"topicPatterns": []any{".*"}, "streamingDomain": "destination-domain"}}
		},
		"narrower pattern": func(r map[string]any) {
			routing(r)["conditions"] = []any{map[string]any{"topicPatterns": []any{"s2d-.*"}, "streamingDomain": "source-domain"}}
		},
		"extra key on condition": func(r map[string]any) {
			routing(r)["conditions"] = []any{map[string]any{"topicPatterns": []any{".*"}, "streamingDomain": "source-domain", "topics": []any{"x"}}}
		},
		"routing default": func(r map[string]any) { routing(r)["default"] = map[string]any{"streamingDomain": "source-domain"} },
		"rules fencing": func(r map[string]any) {
			r["rules"].(map[string]any)["fencing"] = []any{map[string]any{"topicPatterns": []any{".*"}, "blocked": true}}
		},
		"route fence": func(r map[string]any) {
			r["fence"] = map[string]any{"scope": "ALL", "errorCode": "BROKER_NOT_AVAILABLE"}
		},
	} {
		r := CanonicalDynamicRoute(templateRoute(t), testDomains)
		mutate(r)
		require.NotEmptyf(t, CanonicalDynamicProblems(r, testDomains), "%s must be flagged", name)
	}
	require.NotEmpty(t, CanonicalDynamicProblems(nil, testDomains))
}

func routing(r map[string]any) map[string]any {
	return r["rules"].(map[string]any)["routing"].(map[string]any)
}

func TestEquivalentRoutes_IgnoresCRDDefaults(t *testing.T) {
	start := templateRoute(t)
	live := DeepCopy(start)
	live["streamingDomains"] = []any{}
	live["rules"] = map[string]any{}
	live["fence"] = map[string]any{"scope": "NONE"}
	require.True(t, EquivalentRoutes(live, start))
	require.True(t, EquivalentRoutes(start, live), "symmetric")
	require.True(t, EquivalentRoutes(start, DeepCopy(start)))
}

func TestEquivalentRoutes_FlagsRealDeviations(t *testing.T) {
	for name, mutate := range map[string]func(map[string]any){
		"dynamic": func(r map[string]any) { r["mode"] = "dynamic" },
		"on target": func(r map[string]any) {
			r["streamingDomain"] = map[string]any{"name": "destination-domain", "bootstrapServerId": "DESTINATION"}
		},
		"real fence": func(r map[string]any) {
			r["fence"] = map[string]any{"scope": "ALL", "errorCode": "BROKER_NOT_AVAILABLE"}
		},
		"real rules": func(r map[string]any) {
			r["rules"] = map[string]any{"fencing": []any{}, "routing": map[string]any{"coordination": map[string]any{"group": "source-domain"}}}
		},
		"real domains": func(r map[string]any) { r["streamingDomains"] = []any{map[string]any{"name": "source-domain"}} },
		"security": func(r map[string]any) {
			delete(r["security"].(map[string]any)["cluster"].(map[string]any), "destination-domain")
		},
		"endpoint": func(r map[string]any) { r["endpoint"] = "other.gw.local:9595" },
	} {
		live := DeepCopy(templateRoute(t))
		mutate(live)
		require.Falsef(t, EquivalentRoutes(live, templateRoute(t)), name)
	}
}

func TestEquivalentRoutes_DoesNotMutateItsInputs(t *testing.T) {
	live := DeepCopy(templateRoute(t))
	live["rules"] = map[string]any{}
	_ = EquivalentRoutes(live, templateRoute(t))
	require.Contains(t, live, "rules")
}

func TestCanonicalDynamicProblemsOn_DestinationCoordination(t *testing.T) {
	built := CanonicalDynamicRouteOn(templateRoute(t), testDomains, testDomains.Dest)
	require.Empty(t, CanonicalDynamicProblemsOn(built, testDomains, testDomains.Dest))
	require.Equal(t, testDomains.Dest, CoordinationGroup(built))
	require.Equal(t, testDomains.Source, RoutedTo(built, "s2d-topic-001"), "every topic still routes to the source")
	require.NotEmpty(t, CanonicalDynamicProblemsOn(built, testDomains, testDomains.Source), "coordination on the destination is not the source-mode route")
	require.NotEmpty(t, CanonicalDynamicProblems(built, testDomains))
	require.True(t, jsonEqual(CanonicalDynamicRoute(templateRoute(t), testDomains),
		CanonicalDynamicRouteOn(templateRoute(t), testDomains, testDomains.Source)), "the source form is unchanged")
}

func TestRouteFenced_OnlyABlockingRouteLevelFence(t *testing.T) {
	r := StaticOnSourceRoute(templateRoute(t), testDomains)
	require.False(t, RouteFenced(r))
	r["fence"] = map[string]any{"scope": "NONE"}
	require.False(t, RouteFenced(r))
	r["fence"] = map[string]any{"scope": "ALL", "errorCode": "BROKER_NOT_AVAILABLE"}
	require.True(t, RouteFenced(r))
	require.False(t, RouteFenced(nil))
}

func TestStaticOn_MatchesDomainAndID(t *testing.T) {
	r := StaticOnSourceRoute(templateRoute(t), testDomains)
	require.True(t, StaticOn(r, testDomains.Source, testDomains.SourceID))
	require.False(t, StaticOn(r, testDomains.Dest, testDomains.DestID))
	require.False(t, StaticOn(CanonicalDynamicRoute(r, testDomains), testDomains.Source, testDomains.SourceID))
	require.False(t, StaticOn(nil, testDomains.Source, testDomains.SourceID))
}

func TestWithTopicsRoutedTo_PrependsAConditionAndKeepsTheRest(t *testing.T) {
	base := CanonicalDynamicRouteOn(templateRoute(t), testDomains, testDomains.Dest)
	r := WithTopicsRoutedTo(base, testDomains.Dest, "s2d-topic-dest-only")
	require.Equal(t, testDomains.Dest, RoutedTo(r, "s2d-topic-dest-only"))
	require.Equal(t, testDomains.Source, RoutedTo(r, "s2d-topic-001"))
	require.Equal(t, testDomains.Source, RoutedTo(base, "s2d-topic-dest-only"), "the input is not modified")
	require.Len(t, routing(r)["conditions"], 2)
}

func TestTopicFenced_OnlyABlockedEntryNamingTheTopic(t *testing.T) {
	r := CanonicalDynamicRouteOn(templateRoute(t), testDomains, testDomains.Dest)
	require.False(t, TopicFenced(r, "s2d-topic-001"))
	r["rules"].(map[string]any)["fencing"] = []any{
		map[string]any{"topics": []any{"s2d-topic-002"}, "blocked": true},
		map[string]any{"topics": []any{"s2d-topic-001"}, "blocked": false},
	}
	require.False(t, TopicFenced(r, "s2d-topic-001"))
	require.True(t, TopicFenced(r, "s2d-topic-002"))
}
