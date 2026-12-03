package reversiblestatic

import (
	"testing"

	routeconversion "github.com/confluentinc/kcp/integration-tests/route-conversion"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const gatewayCR = `apiVersion: platform.confluent.io/v1beta1
kind: Gateway
metadata:
  name: rs-gateway
spec:
  routes:
    - name: rs-route
      endpoint: bootstrap.gw.local:9595
      mode: static
      streamingDomain:
        name: source-domain
        bootstrapServerId: SOURCE
      fence:
        scope: ALL
        errorCode: BROKER_NOT_AVAILABLE
      security:
        cluster:
          source-domain:
            auth: swap
            secretStore: file-store
          destination-domain:
            auth: swap
            secretStore: file-store
`

func TestHasStaticFence(t *testing.T) {
	cases := map[string]struct {
		route map[string]any
		want  bool
	}{
		"kcp's fence":             {map[string]any{"fence": StaticFence()}, true},
		"no fence":                {map[string]any{}, false},
		"empty fence":             {map[string]any{"fence": map[string]any{}}, false},
		"scope NONE":              {map[string]any{"fence": map[string]any{"scope": "NONE"}}, false},
		"another error code":      {map[string]any{"fence": map[string]any{"scope": "ALL", "errorCode": "UNKNOWN_SERVER_ERROR"}}, false},
		"an extra key":            {map[string]any{"fence": map[string]any{"scope": "ALL", "errorCode": "BROKER_NOT_AVAILABLE", "topics": []any{"a"}}}, false},
		"scope only (no code)":    {map[string]any{"fence": map[string]any{"scope": "ALL"}}, false},
		"not a map":               {map[string]any{"fence": "ALL"}, false},
		"read from a live CR":     {routeconversion.FindRoute([]byte(gatewayCR), "rs-route"), true},
		"another scope, kcp code": {map[string]any{"fence": map[string]any{"scope": "WRITE", "errorCode": "BROKER_NOT_AVAILABLE"}}, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, c.want, HasStaticFence(c.route))
		})
	}
}

func TestUnfenced(t *testing.T) {
	cases := map[string]struct {
		route map[string]any
		want  bool
	}{
		"no fence":      {map[string]any{}, true},
		"nil fence":     {map[string]any{"fence": nil}, true},
		"empty fence":   {map[string]any{"fence": map[string]any{}}, true},
		"scope NONE":    {map[string]any{"fence": map[string]any{"scope": "NONE"}}, true},
		"scope none":    {map[string]any{"fence": map[string]any{"scope": "none"}}, true},
		"kcp's fence":   {map[string]any{"fence": StaticFence()}, false},
		"a foreign one": {map[string]any{"fence": map[string]any{"scope": "ALL"}}, false},
		"not a map":     {map[string]any{"fence": "ALL"}, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, c.want, Unfenced(c.route))
		})
	}
}

func TestStaticRouteOn(t *testing.T) {
	live := routeconversion.FindRoute([]byte(gatewayCR), "rs-route")
	require.NotNil(t, live)
	live["streamingDomains"] = []any{map[string]any{"name": "source-domain"}}
	live["rules"] = map[string]any{"fencing": []any{}}

	got := StaticRouteOn(live, "destination-domain", "DESTINATION")

	assert.True(t, routeconversion.StaticOn(got, "destination-domain", "DESTINATION"))
	assert.True(t, Unfenced(got), "the reset route carries no fence")
	for _, k := range []string{"fence", "streamingDomains", "rules"} {
		assert.NotContains(t, got, k)
	}
	assert.Equal(t, live["security"], got["security"], "security is kept")
	assert.Equal(t, "bootstrap.gw.local:9595", got["endpoint"])
	assert.True(t, HasStaticFence(live), "the input is not modified")
	assert.True(t, routeconversion.StaticOn(live, "source-domain", "SOURCE"), "the input is not modified")
}

func TestWithStaticFence(t *testing.T) {
	live := StaticRouteOn(routeconversion.FindRoute([]byte(gatewayCR), "rs-route"), "source-domain", "SOURCE")
	require.True(t, Unfenced(live))

	got := WithStaticFence(live)

	assert.True(t, HasStaticFence(got))
	assert.True(t, routeconversion.StaticOn(got, "source-domain", "SOURCE"), "the binding is kept")
	assert.True(t, Unfenced(live), "the input is not modified")
}
