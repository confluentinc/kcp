package rs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/IBM/sarama"
	"github.com/confluentinc/kcp/internal/services/groupoffsets"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/confluentinc/kcp/internal/services/offset"
	"github.com/confluentinc/kcp/internal/tracing"
	"go.opentelemetry.io/otel/attribute"
)

// GroupSide is one cluster's consumer-group reads and writes for copy_offsets: committed offsets read and written
// one group per request on pooled clients, a fresh topic listing, and a high-water-mark sweep whose client never
// auto-creates a topic.
type GroupSide struct {
	Fetchers       groupoffsets.FetcherFactory
	Committers     groupoffsets.CommitterFactory
	Topics         groupoffsets.TopicLister
	HighWaterMarks offset.Provider
}

// Groups returns side s's consumer groups.
func (d Dependencies) Groups(s reconcile.Side) GroupSide {
	if s == reconcile.SideSource {
		return d.SourceGroups
	}
	return d.TargetGroups
}

// ErrOffsetsBehind is returned when the side entered does not reach every committed offset kcp would copy within
// the catch-up wait.
var ErrOffsetsBehind = errors.New("the cluster being entered has not caught up to every committed offset")

// LiveMembersError is a group the side entered refused kcp's admin commit for because it has live members there.
type LiveMembersError struct {
	Group   string
	Cluster string
	Err     error
}

func (e *LiveMembersError) Error() string {
	return fmt.Sprintf("consumer group %s has live members on %s; stop them, then rerun", e.Group, e.Cluster)
}

func (e *LiveMembersError) Unwrap() error { return e.Err }

type liveMembersCommitter struct {
	groupoffsets.GroupCommitter
	cluster string
}

func (c liveMembersCommitter) CommitGroupOffsets(ctx context.Context, group string, offsets groupoffsets.Offsets) error {
	err := c.GroupCommitter.CommitGroupOffsets(ctx, group, offsets)
	if errors.Is(err, sarama.ErrUnknownMemberId) {
		return &LiveMembersError{Group: group, Cluster: c.cluster, Err: err}
	}
	return err
}

func liveMembersAware(newCommitter groupoffsets.CommitterFactory, cluster string) groupoffsets.CommitterFactory {
	return func() (groupoffsets.GroupCommitter, func(), error) {
		c, release, err := newCommitter()
		if err != nil {
			return nil, nil, err
		}
		return liveMembersCommitter{GroupCommitter: c, cluster: cluster}, release, nil
	}
}

// CopyOffsets copies the in-scope groups' committed offsets on the run's topics from the side the route is bound
// to onto the side being entered, before any reverse-and-start, so that a failure can still roll back. With the
// link's offset sync paused and the clients fenced, the bound side's offsets are final. It waits, bounded, until
// the side entered holds every offset it would write, which means its mirrors caught up behind the fence; a topic
// or partition missing there fails at once. Offsets written here do nothing until the switch, because group
// coordination follows the route. It passes through when the link copies offsets, on a back-out (the clients stay
// on the cluster holding their groups), and when no group has committed on the run's topics.
func (a *RSActions) CopyOffsets(ctx context.Context, config *migrun.MigrationConfig, p Policy) error {
	switch {
	case !a.kcpCopiesOffsets():
		tracing.MarkSkipped(ctx, "link_copies_offsets")
		a.reporter.Detail("The cluster link copies consumer offsets — nothing to copy")
		return nil
	case a.reversal.Sides.Bound == a.reversal.Sides.Writable:
		tracing.MarkSkipped(ctx, "back_out")
		a.reporter.Detail("A back-out keeps the clients on the cluster that holds their groups — nothing to copy")
		return nil
	case len(a.copyGroups) == 0:
		tracing.MarkSkipped(ctx, "no_groups")
		a.reporter.Detail("No consumer group commits on this run's topics — nothing to copy")
		return nil
	}
	if err := a.gw.VerifyUnchangedSincePlan(ctx, a.target(config), "copy_offsets"); err != nil {
		return err
	}
	bound, entered := a.deps.Groups(a.reversal.Sides.Bound), a.deps.Groups(a.reversal.Sides.Writable)
	label := a.deps.Input.ClusterLabel(a.reversal.Sides.Writable)

	snap, err := groupoffsets.TakeSnapshot(ctx, bound.Fetchers, a.copyGroups, p.workers())
	if err != nil {
		return fmt.Errorf("on %s: %w", a.deps.Input.ClusterLabel(a.reversal.Sides.Bound), err)
	}
	snap = onlyTopics(snap, config.MigrateTopics)
	if len(snap) == 0 {
		tracing.MarkSkipped(ctx, "no_commits")
		a.reporter.Success("No in-scope consumer group has committed offsets on this run's topics — nothing to copy")
		return nil
	}

	plan, err := a.awaitCaughtUp(ctx, entered, snap, label, p)
	if err != nil {
		return err
	}
	tracing.SetAttributes(ctx, attribute.Int("kcp.offsets.groups", len(plan.Commits)), attribute.Int("kcp.offsets.partitions", plan.Partitions()))
	a.reporter.Detail("Writing %d committed offset(s) for %d consumer group(s) to %s...", plan.Partitions(), len(plan.Commits), label)
	if err := groupoffsets.Apply(ctx, liveMembersAware(entered.Committers, label), plan, p.workers()); err != nil {
		return err
	}
	a.reporter.Success("Copied %d committed offset(s) for %d consumer group(s) to %s", plan.Partitions(), len(plan.Commits), label)
	return nil
}

// awaitCaughtUp sweeps the side entered's high-water marks until every offset in snap is at or below its
// partition's mark, and returns the commits to write. A missing topic or partition fails at once; offsets still
// above their mark past the catch-up wait fail with ErrOffsetsBehind.
func (a *RSActions) awaitCaughtUp(ctx context.Context, entered GroupSide, snap groupoffsets.Snapshot, label string, p Policy) (*groupoffsets.Plan, error) {
	polls := 0
	defer func() { tracing.SetAttributes(ctx, attribute.Int("kcp.offsets.catchup_polls", polls)) }()
	deadline := time.Now().Add(p.offsetCatchUpTimeout())
	for {
		polls++
		hwm, err := groupoffsets.DestinationHighWaterMarks(ctx, entered.Topics, entered.HighWaterMarks, snap)
		if err != nil {
			return nil, fmt.Errorf("on %s: %w", label, err)
		}
		plan, err := groupoffsets.BuildPlan(snap, hwm)
		var oor *groupoffsets.OutOfRangeError
		if err == nil || !errors.As(err, &oor) || hasMissingPartition(oor) {
			if err != nil {
				return nil, fmt.Errorf("on %s: %w", label, err)
			}
			return plan, nil
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("%w on %s after %s: %s", ErrOffsetsBehind, label, p.offsetCatchUpTimeout(), behindDetail(oor))
		}
		if err := tracing.Wait(ctx, "offsets_catch_up", p.interval()); err != nil {
			return nil, err
		}
	}
}

func hasMissingPartition(e *groupoffsets.OutOfRangeError) bool {
	for _, v := range e.Violations {
		if v.NoPartition {
			return true
		}
	}
	return false
}

func behindDetail(e *groupoffsets.OutOfRangeError) string {
	const show = 5
	var parts []string
	for i, v := range e.Violations {
		if i == show {
			parts = append(parts, fmt.Sprintf("and %d more", len(e.Violations)-show))
			break
		}
		parts = append(parts, fmt.Sprintf("group %s topic %s partition %d: committed %d, high-water mark %d", v.Group, v.Topic, v.Partition, v.Offset, v.HighWaterMark))
	}
	return strings.Join(parts, "; ")
}

// onlyTopics is snap keeping only topics, dropping groups left with none.
func onlyTopics(snap groupoffsets.Snapshot, topics []string) groupoffsets.Snapshot {
	keep := make(map[string]struct{}, len(topics))
	for _, t := range topics {
		keep[t] = struct{}{}
	}
	out := groupoffsets.Snapshot{}
	for group, offsets := range snap {
		kept := groupoffsets.Offsets{}
		for t, ps := range offsets {
			if _, ok := keep[t]; ok {
				kept[t] = ps
			}
		}
		if len(kept) > 0 {
			out[group] = kept
		}
	}
	return out
}
