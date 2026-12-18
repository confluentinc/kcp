package groupsync

import (
	"context"
	"errors"
	"fmt"

	"github.com/IBM/sarama"

	"github.com/confluentinc/kcp/internal/services/groupoffsets"
	"github.com/confluentinc/kcp/internal/tracing"
)

// LiveMembersError is a destination consumer group the broker refused kcp's admin commit for because it has
// live members (UNKNOWN_MEMBER_ID). Retrying cannot help: its members must stop first.
type LiveMembersError struct {
	Group string
	Err   error
}

func (e *LiveMembersError) Error() string {
	return fmt.Sprintf("consumer group %s has live members on the destination; stop them, then rerun", e.Group)
}

func (e *LiveMembersError) Unwrap() error { return e.Err }

// liveMembersCommitter turns the broker's UNKNOWN_MEMBER_ID into a LiveMembersError naming the group.
type liveMembersCommitter struct {
	groupoffsets.GroupCommitter
}

func (c liveMembersCommitter) CommitGroupOffsets(ctx context.Context, group string, offsets groupoffsets.Offsets) error {
	err := c.GroupCommitter.CommitGroupOffsets(ctx, group, offsets)
	if errors.Is(err, sarama.ErrUnknownMemberId) {
		return &LiveMembersError{Group: group, Err: err}
	}
	return err
}

func liveMembersAware(newCommitter groupoffsets.CommitterFactory) groupoffsets.CommitterFactory {
	return func() (groupoffsets.GroupCommitter, func(), error) {
		c, release, err := newCommitter()
		if err != nil {
			return nil, nil, err
		}
		return liveMembersCommitter{c}, release, nil
	}
}

// Sync writes h to the destination; it never reads the source. In order: a fresh destination topic listing,
// refusing any snapshot topic missing from it, then one high-water-mark sweep whose client never
// auto-creates a topic (groupoffsets.DestinationHighWaterMarks); the out-of-range guard, which refuses the
// whole sync on any offset past its partition's high-water mark or any partition the destination lacks
// (groupoffsets.BuildPlan); then one admin commit per group on p.Workers workers (groupoffsets.Apply). A
// refusal writes nothing. spanPrefix is kept for the callers' span naming; the engine's own spans are named
// by groupoffsets.
func Sync(ctx context.Context, h Handoff, deps Dependencies, p Policy, r Reporter, spanPrefix string) error {
	_ = spanPrefix
	hwm, err := groupoffsets.DestinationHighWaterMarks(ctx, deps.DestinationTopics, deps.HighWaterMarks, h)
	if err != nil {
		return err
	}
	plan, err := groupoffsets.BuildPlan(h, hwm)
	if err != nil {
		return err
	}
	if len(plan.Commits) == 0 {
		tracing.MarkSkipped(ctx, "no_commits")
		r.Success("No in-scope consumer group has committed offsets — nothing to sync")
		return nil
	}
	r.Detail("Writing %d committed offset(s) for %d consumer group(s) to the destination...", plan.Partitions(), len(plan.Commits))
	if err := groupoffsets.Apply(ctx, liveMembersAware(deps.Committers), plan, p.Workers); err != nil {
		return err
	}
	r.Success("Synced %d committed offset(s) for %d consumer group(s) to the destination", plan.Partitions(), len(plan.Commits))
	return nil
}
