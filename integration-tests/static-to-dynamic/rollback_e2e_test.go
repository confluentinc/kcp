//go:build e2e

package statictodynamic

import (
	"context"
	"strings"
	"testing"

	"github.com/confluentinc/kcp/internal/services/migration/s2d"
	"github.com/stretchr/testify/require"
)

// unconfirmablePolicies returns, for the gateway mode, a policies block under
// which the convert patch lands but its confirmation times out (the conversion
// always rolls the gateway pods; a 2-pod roll took 25-56s in the spike).
// StaticToDynamicPolicies.Validate rejects only negative values, so both are
// accepted.
//
//   - rollout (hot reload off): capability resolves to rollout verification, so
//     kcp runs no hot-reload smoke test and injects no configId. The patch is
//     written, then the operator-acceptance wait and the replaced-pods wait are
//     each bounded by rolloutTimeout; 1s expires on the first, Landed is true,
//     and the failure is marked ErrConvertUnconfirmed.
//   - hot-reload: before the first patch kcp smoke-tests hot reload with a
//     configId-only change, whose acceptance wait is bounded by rolloutTimeout
//     and whose per-pod wait (no roll) by hotReloadTimeout. hotReloadTimeout is
//     left at its 90s default so the smoke test confirms; rolloutTimeout is 10s,
//     enough for the operator to accept, shorter than the roll. The convert
//     patch is written, and the per-pod configId wait switches to the 10s
//     rollTimeout (measured from the start of that wait) once the Deployment
//     generation rises, so it times out mid-roll with Landed true.
func unconfirmablePolicies(mode string) string {
	if mode == "rollout" {
		return "    policies:\n      rolloutTimeout: 1s\n      hotReloadTimeout: 1s\n"
	}
	return "    policies:\n      rolloutTimeout: 10s\n"
}

// TestRollback_UnconfirmedConvertRestoresStaticRoute (AC20): the dynamic route
// reaches the gateway CR but its confirmation times out, so kcp restores the
// start-of-run static route. The run fails naming the unconfirmed dynamic route,
// the live route is the starting route again, and once the roll settles a
// plain re-run converts.
//
// The restore runs under the same budget and rolls the pods back, so it is
// usually unconfirmed too: kcp then reports the failed restore alongside the
// convert's failure. Either way the restore patch reaches the CR, which is what
// this test asserts; which of the two kcp reported is logged.
func TestRollback_UnconfirmedConvertRestoresStaticRoute(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	before := e.liveRoute(t, ctx)
	security := before["security"]

	mani, _ := e.writeManifest(t, "rollback-unconfirmed", unconfirmablePolicies(e.mode))
	out, err := e.execute(t, "kcp-run-1-unconfirmed.log", mani)
	require.Error(t, err, "an unconfirmed convert must fail the run")
	require.Contains(t, out, s2d.ErrConvertUnconfirmed.Error(), "the failure must name the unconfirmed dynamic route")
	require.Contains(t, out, convertUnconfirmedTail, "kcp must announce the restore of the static route")
	switch {
	case strings.Contains(out, staticRestored):
		t.Logf("kcp confirmed the restore of the static route within its budget")
	case strings.Contains(out, restoreFailed):
		t.Logf("kcp could not confirm the restore within its budget and reported it (the restore patch still landed)")
	default:
		require.Failf(t, "kcp reported neither outcome of the restore", "want %q or %q in the output", staticRestored, restoreFailed)
	}
	e.requireStaticOnSource(t, ctx, security, "after kcp restored the static route")
	require.True(t, jsonEqual(before, e.liveRoute(t, ctx)), "the restored route must be the start-of-run route exactly")

	// Let the rolls kcp set off settle. The live route is the starting route
	// already, so this writes nothing and waits for the gateway to settle.
	e.restoreStartRoute(t, ctx)

	mani, id := e.writeManifest(t, "rollback-rerun", "")
	out, err = e.execute(t, "kcp-run-2-rerun.log", mani)
	requireCompleted(t, out, err, id)
	e.requireCanonicalDynamic(t, ctx, before)
	t.Logf("\nRESULT: the unconfirmed dynamic route was replaced by the static route, and a plain re-run converted.")
}
