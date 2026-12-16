package migplan

import (
	"context"
	"fmt"
	"sort"

	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
)

// offsetSyncEnableConfig is the cluster-link config key that governs consumer
// offset sync; a dynamic-route migration requires it disabled.
const offsetSyncEnableConfig = "consumer.offset.sync.enable"

const linkModeConfig = "link.mode"

// linkReader is the narrow slice of clusterlink.Service this provider needs: the
// link's mirror topics, its live config (consumer.offset.sync.enable), and its
// describe (for source_cluster_id).
type linkReader interface {
	ListMirrorTopics(ctx context.Context, config clusterlink.Config) ([]clusterlink.MirrorTopic, error)
	ListConfigs(ctx context.Context, config clusterlink.Config) (map[string]string, error)
	GetClusterLink(ctx context.Context, config clusterlink.Config) (*clusterlink.ClusterLink, error)
}

var _ LinkStatusProvider = (*ClusterLinkStatus)(nil)

// ClusterLinkStatus reports the link's per-topic mirror state (keyed by SOURCE
// topic name) and whether consumer offset sync is enabled — both read live from
// the destination cluster link. It implements LinkStatusProvider.
type ClusterLinkStatus struct {
	svc linkReader
	cfg clusterlink.Config
}

func NewClusterLinkStatus(svc linkReader, cfg clusterlink.Config) *ClusterLinkStatus {
	return &ClusterLinkStatus{svc: svc, cfg: cfg}
}

func (c *ClusterLinkStatus) LinkStatus(ctx context.Context) (*LinkStatus, error) {
	mirrors, err := c.svc.ListMirrorTopics(ctx, c.cfg)
	if err != nil {
		return nil, err
	}
	m := make(map[string]reconcile.MirrorState, len(mirrors))
	linkMirrors := make([]reconcile.LinkMirror, 0, len(mirrors))
	for _, mt := range mirrors {
		state := mapStatus(mt.MirrorStatus)
		m[mt.SourceTopicName] = state
		linkMirrors = append(linkMirrors, reconcile.LinkMirror{
			SourceTopic: mt.SourceTopicName,
			MirrorTopic: mt.MirrorTopicName,
			State:       state,
			Status:      mt.MirrorStatus,
		})
	}
	sort.Slice(linkMirrors, func(i, j int) bool { return linkMirrors[i].SourceTopic < linkMirrors[j].SourceTopic })

	configs, err := c.svc.ListConfigs(ctx, c.cfg)
	if err != nil {
		return nil, fmt.Errorf("reading cluster-link configs: %w", err)
	}
	// Absent ⇒ the link default, which is disabled; only an explicit "true" is on.
	enabled := configs[offsetSyncEnableConfig] == "true"

	link, err := c.svc.GetClusterLink(ctx, c.cfg)
	if err != nil {
		return nil, fmt.Errorf("describing cluster link: %w", err)
	}

	return &LinkStatus{
		OffsetSyncEnabled: enabled,
		Mirrors:           m,
		LinkMirrors:       linkMirrors,
		SourceClusterID:   link.SourceClusterID,
		Mode:              configs[linkModeConfig],
		Error:             link.LinkError,
	}, nil
}

// LinkMetadata reads only the link's describe and live config: the offset-sync
// setting and source_cluster_id. It never lists mirror topics, so its cost does
// not scale with the mirror count and a missing link fails on the describe.
func (c *ClusterLinkStatus) LinkMetadata(ctx context.Context) (*LinkStatus, error) {
	link, err := c.svc.GetClusterLink(ctx, c.cfg)
	if err != nil {
		return nil, fmt.Errorf("describing cluster link: %w", err)
	}
	configs, err := c.svc.ListConfigs(ctx, c.cfg)
	if err != nil {
		return nil, fmt.Errorf("reading cluster-link configs: %w", err)
	}
	return &LinkStatus{
		OffsetSyncEnabled: configs[offsetSyncEnableConfig] == "true",
		SourceClusterID:   link.SourceClusterID,
	}, nil
}

// mapStatus maps a cluster-link mirror status to the core's MirrorState.
// ACTIVE → mirroring, STOPPED → promoted, PENDING_STOPPED → pending (await),
// anything else → bad (fail-fast). Fail-closed: only these three named statuses
// are recognised; every other value (FAILED, PAUSED, PENDING_MIRROR, …) is bad.
func mapStatus(status string) reconcile.MirrorState {
	switch status {
	case clusterlink.MirrorStatusActive:
		return reconcile.MirrorActive
	case clusterlink.MirrorStatusStopped:
		return reconcile.MirrorStopped
	case clusterlink.MirrorStatusPendingStopped:
		return reconcile.MirrorPending
	default:
		return reconcile.MirrorBad
	}
}
