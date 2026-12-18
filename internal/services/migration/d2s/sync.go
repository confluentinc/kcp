package d2s

import (
	"context"
	"errors"

	"github.com/confluentinc/kcp/internal/services/migration/groupsync"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
)

// errNoHandoff is returned by SyncOffsets when this run's verify_fence handed over no snapshot.
var errNoHandoff = errors.New("sync_offsets has no committed-offset snapshot from this run's verify_fence; it never reads the source itself, so re-run the conversion")

// LiveMembersError is a destination consumer group the broker refused kcp's admin commit for because it has
// live members. See groupsync.LiveMembersError.
type LiveMembersError = groupsync.LiveMembersError

// SyncOffsets runs the sync_offsets transition on the snapshot this run's verify_fence handed over (snapshot
// 2, restricted to the in-scope groups); it never reads the source. The write itself is groupsync.Sync. A
// refusal writes nothing; any failure triggers abort_fence, which is safe because offsets written before the
// switch are inert.
func (a *D2SActions) SyncOffsets(ctx context.Context, config *migrun.MigrationConfig, p Policy) error {
	snap := a.handoff
	if snap == nil {
		return errNoHandoff
	}
	if err := a.gw.VerifyUnchangedSincePlan(ctx, a.target(config), "sync_offsets"); err != nil {
		return err
	}
	return groupsync.Sync(ctx, snap, a.deps.groupsync(), p.groupsync(), groupsyncReporter{a.reporter}, "d2s")
}
