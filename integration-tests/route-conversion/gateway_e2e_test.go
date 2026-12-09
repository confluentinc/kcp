//go:build e2e

package routeconversion

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// liveRoute is the suite's route as the live CR holds it.
func (e *env) liveRoute(t *testing.T, ctx context.Context) map[string]any {
	t.Helper()
	r := FindRoute(e.ReadCR(t, ctx), e.RouteName)
	require.NotNilf(t, r, "route %q must exist in the gateway CR", e.RouteName)
	return r
}

// fenceByHand puts kcp's conversion fence on the live route, as a run
// interrupted after its fence step would leave it.
func (e *env) fenceByHand(t *testing.T, ctx context.Context) {
	t.Helper()
	e.ReplaceRoute(t, ctx, WithConvertFence(e.liveRoute(t, ctx)))
	require.True(t, HasConvertFence(e.liveRoute(t, ctx)), "the route must now carry kcp's conversion fence")
}

// requirePostTBM asserts the route is the unfenced post-TBM route over every
// link topic.
func (e *env) requirePostTBM(t *testing.T, ctx context.Context, why string) {
	t.Helper()
	p := DynamicProblems(e.liveRoute(t, ctx), e.domains, e.linkTopics(t, ctx), false)
	require.Emptyf(t, p, "%s: the route must be the unfenced post-TBM route", why)
}

// requireFenced asserts the route is the post-TBM route with kcp's conversion
// fence (and only it) in rules.fencing.
func (e *env) requireFenced(t *testing.T, ctx context.Context, why string) {
	t.Helper()
	p := DynamicProblems(e.liveRoute(t, ctx), e.domains, e.linkTopics(t, ctx), true)
	require.Emptyf(t, p, "%s: the route must be the post-TBM route carrying kcp's conversion fence", why)
}

// requireConvertedRoute asserts the route is a finished conversion with its
// security unchanged from before.
func (e *env) requireConvertedRoute(t *testing.T, ctx context.Context, securityBefore any) {
	t.Helper()
	require.Empty(t, ConvertedProblems(e.liveRoute(t, ctx), e.domains, securityBefore),
		"the route must be static on the destination with no rules, no streamingDomains and the same security")
}
