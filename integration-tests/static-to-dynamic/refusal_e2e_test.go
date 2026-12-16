//go:build e2e

package statictodynamic

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// Each test sets up one condition the conversion must refuse, runs execute,
// and asserts reconcile refused it by the named precondition, the run exited
// non-zero, and the gateway CR spec is exactly as before. The next test's
// reset puts the starting route back.

// Precondition names (internal/services/migplan/reconcile/todynamic.go and
// staticpreconditions.go).
const (
	staticOnSourceCheck = "route is static on the source domain"
	stagedAuthCheck     = "route carries pre-staged auth for the target domain"
	stagedSecretsCheck  = "staged auth secrets exist"
	noFenceCheck        = "route carries no fence"
	offsetSyncCheck     = "consumer offset sync disabled on link"
	canonicalCheck      = "dynamic route is kcp's starting shape"
	hostStrategyCheck   = "route uses the host (SNI) broker identification strategy"
)

// secretCheckSkipped is the tail of the warning kcp prints when it may not read
// Secrets and skips the staged auth Secret check (gateway.SecretChecker).
const secretCheckSkipped = "staged auth secret existence was not verified"

// runRefusal writes the live route as change returns it (nil to leave the route
// alone), runs execute and asserts the refusal names want and changed nothing.
func runRefusal(t *testing.T, name string, change func(e *env, start map[string]any) map[string]any, setup func(e *env, ctx context.Context), want string) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	if change != nil {
		e.replaceRoute(t, ctx, change(e, e.liveRoute(t, ctx)))
	}
	if setup != nil {
		setup(e, ctx)
	}
	mani, _ := e.writeManifest(t, "refuse-"+name, "")
	specBefore := e.readSpec(t, ctx)

	out, err := e.execute(t, "kcp-run-1-refused.log", mani)
	require.Error(t, err, "a refused conversion must exit non-zero")
	require.Contains(t, out, refusedLine)
	require.Contains(t, out, want, "the refusal must name the failed precondition")
	require.NotContains(t, out, "Dynamic route applied", "a reconcile refusal must not write the dynamic route")
	require.Equal(t, specBefore, e.readSpec(t, ctx), "a refusal must leave the gateway CR spec exactly as it was")
	t.Logf("\nRESULT: %q refused the conversion and the gateway CR is unchanged.", want)
}

// A static route already on the target domain.
func TestRefusal_TargetBound(t *testing.T) {
	runRefusal(t, "target-bound", func(e *env, start map[string]any) map[string]any {
		r := DeepCopy(start)
		r["streamingDomain"] = map[string]any{"name": e.domains.Dest, "bootstrapServerId": e.domains.DestID}
		return r
	}, nil, staticOnSourceCheck)
}

// No swap auth staged on the route for the target domain.
func TestRefusal_MissingStagedAuth(t *testing.T) {
	runRefusal(t, "missing-auth", func(e *env, start map[string]any) map[string]any {
		r := DeepCopy(start)
		security, _ := r["security"].(map[string]any)
		cluster, _ := security["cluster"].(map[string]any)
		require.Containsf(t, cluster, e.domains.Dest, "the starting route must stage auth for %s", e.domains.Dest)
		delete(cluster, e.domains.Dest)
		return r
	}, nil, stagedAuthCheck)
}

// The staged auth for the target domain references a Secret that does not
// exist. The route stays static on the source, so the gateway never mounts it;
// only kcp's existence check (the runner may read Secrets) can catch it before
// the conversion binds the destination and the new pods fail to mount it.
func TestRefusal_MissingStagedSecret(t *testing.T) {
	const missing = "s2d-e2e-missing-secret"
	runRefusal(t, "missing-secret", func(e *env, start map[string]any) map[string]any {
		r := DeepCopy(start)
		security, _ := r["security"].(map[string]any)
		cluster, _ := security["cluster"].(map[string]any)
		staged, _ := cluster[e.domains.Dest].(map[string]any)
		auth, _ := staged["authentication"].(map[string]any)
		jaas, _ := auth["jaasConfigPassThrough"].(map[string]any)
		require.NotEmptyf(t, jaas["secretRef"], "the starting route's staged auth for %s must name a JAAS Secret", e.domains.Dest)
		jaas["secretRef"] = missing
		return r
	}, nil, stagedSecretsCheck)
}

// The route carries a route-level fence (kcp's own all-at-once fence), which
// converting would silently drop.
func TestRefusal_FenceOnRoute(t *testing.T) {
	runRefusal(t, "fence", func(_ *env, start map[string]any) map[string]any {
		r := DeepCopy(start)
		r["fence"] = map[string]any{"scope": "ALL", "errorCode": "BROKER_NOT_AVAILABLE"}
		return r
	}, nil, noFenceCheck)
}

// The cluster link syncs consumer offsets itself. The next test's reset
// turns it back off; the cleanup does too, should this be the last test run.
func TestRefusal_OffsetSyncOn(t *testing.T) {
	runRefusal(t, "offset-sync", nil, func(e *env, ctx context.Context) {
		t.Cleanup(func() { e.setOffsetSync(t, context.Background(), false) })
		e.setOffsetSync(t, ctx, true)
	}, offsetSyncCheck)
}

// A dynamic route that is not the shape a conversion produces (an extra
// routing condition ahead of the catch-all, still to the source, so nothing
// moves while it is live): kcp does not rewrite a dynamic route it did not
// produce.
func TestRefusal_DynamicNotCanonical(t *testing.T) {
	runRefusal(t, "not-canonical", func(e *env, start map[string]any) map[string]any {
		r := CanonicalDynamicRoute(start, e.domains)
		routing := r["rules"].(map[string]any)["routing"].(map[string]any)
		routing["conditions"] = append([]any{
			map[string]any{"topics": []any{e.topic(2)}, "streamingDomain": e.domains.Source},
		}, routing["conditions"].([]any)...)
		require.NotEmpty(t, CanonicalDynamicProblems(r, e.domains), "the route under test must not be canonical")
		return r
	}, nil, canonicalCheck)
}

// A static route on the port broker identification strategy, which the
// Gateway rejects on a dynamic route.
func TestRefusal_PortStrategy(t *testing.T) {
	runRefusal(t, "port", func(_ *env, start map[string]any) map[string]any {
		r := DeepCopy(start)
		r["brokerIdentificationStrategy"] = map[string]any{"type": "port"}
		return r
	}, nil, hostStrategyCheck)
}
