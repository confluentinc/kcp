//go:build e2e

package reversiblestatic

import (
	"context"
	"testing"

	"github.com/confluentinc/kcp/integration-tests/e2ekit"
	"github.com/confluentinc/kcp/internal/services/migration/rs"
	"github.com/stretchr/testify/require"
)

// TestFailAt fails one step of a run toward the destination with the failure
// hook. Before the line (the first reverse-and-start submitted) the fence comes
// off; past it, and on a failed switch, the fence stays and the run says why. A
// plain re-run then finishes with the baseline's end state.
func TestFailAt(t *testing.T) {
	for _, c := range []struct {
		name    string
		step    string
		before  *e2ekit.Seam // an earlier run, interrupted
		after   world
		keptFor func(e *env) string // the reason a kept fence is given
	}{
		{"verify-fence", rs.EventVerifyFence, nil, world{sourceSide, false, sourceSide}, nil},
		// The rerun fails before its own fence, so the earlier run's fence is
		// removed directly, not along abort_fence.
		{"fence-on-rerun", rs.EventFence, e2ekit.CancelAfter(rs.StateFenced), world{sourceSide, false, sourceSide}, nil},
		{"await-settled", rs.EventAwaitSettled, nil, world{sourceSide, true, reversing},
			func(e *env) string { return rs.PastLineRemediation(e.domains.Source) }},
		{"switch", rs.EventSwitch, nil, world{sourceSide, true, writableOnDest},
			func(*env) string { return "Switch failed — keeping the fence" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			ctx := context.Background()
			e.reset(t, ctx)
			seeds := e.seedGroups(t, sourceSide, e.defaultSeeds("fail-"+c.name, 0)...)
			mani, id := e.writeManifest(t, "fail-at-"+c.name, e.domains.Dest)

			if c.before != nil {
				out, err := e.Execute(t, "kcp-run-0-interrupted.log", mani, c.before, nil)
				e2ekit.RequireInterrupted(t, out, err)
				e.requireRoute(t, ctx, sourceSide, true)
			}
			out, err := e.Execute(t, "kcp-run-1-fails.log", mani, e2ekit.FailAt(c.step), nil)
			requireFailedAt(t, out, err, c.step)
			if c.keptFor != nil {
				require.Contains(t, out, c.keptFor(e))
			}
			e.requireWorld(t, ctx, c.after)

			out, err = e.Execute(t, "kcp-run-2-rerun.log", mani, nil, nil)
			migration.RequireCompleted(t, out, err, id)
			e.requireEndState(t, ctx, seeds)
		})
	}
}
