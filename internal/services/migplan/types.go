// Package migplan is the I/O layer of the migration reconciliation engine: it
// gathers the four live inputs through provider interfaces and hands plain data
// to the pure core (the reconcile sub-package). The core never imports this
// package, so the package boundary enforces the two-layer split.
package migplan

import (
	"context"

	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
)

// GatewayConfigSource loads the current gateway config (a static file in the
// prototype, a live k8s pull later), resolved down to the single route the
// migration targets.
type GatewayConfigSource interface {
	Load(ctx context.Context) (*reconcile.GatewayConfig, error)
}

// TopicLister lists topics on one cluster (source or target) and reports that
// cluster's own Kafka cluster id. Implementations list non-internal topics only:
// topics the broker flags IsInternal (__consumer_offsets, __transaction_state)
// are excluded.
type TopicLister interface {
	ListTopics(ctx context.Context) ([]string, error)
	ClusterID(ctx context.Context) (string, error)
}

// LinkStatusProvider reports the cluster link's per-topic mirror state and the
// link-level consumer-offset-sync setting.
type LinkStatusProvider interface {
	LinkStatus(ctx context.Context) (*LinkStatus, error)
	// LinkMetadata is the cheap read: only OffsetSyncEnabled and
	// SourceClusterID are set, with no mirror listing. A conversion that moves
	// no topics uses it. It fails first, with "describing cluster link", when
	// the link does not exist.
	LinkMetadata(ctx context.Context) (*LinkStatus, error)
}

// LinkStatus is the cluster-link view the engine needs. Mirrors is keyed by the
// SOURCE topic name (the provider resolves any mirror-name prefix); AAO and TBM
// read it. LinkMirrors is every mirror with both its names, its mapped state
// and the link's raw status, sorted by source name; only a route conversion
// reads it, because it must see a prefix and name the exact mirror status.
// Mirrors and LinkMirrors are two views of the same mirror listing; a provider
// must build them together.
// SourceClusterID is the link's own source_cluster_id (empty if the destination
// does not report one — older CP), used to verify the source cluster's identity.
// Mode is the link's link.mode config and Error its link_error, each "" when
// not reported.
type LinkStatus struct {
	OffsetSyncEnabled bool
	Mirrors           map[string]reconcile.MirrorState
	LinkMirrors       []reconcile.LinkMirror
	SourceClusterID   string
	Mode              string
	Error             string
}

// Facts is the slice of the status the core's link checks read.
func (s *LinkStatus) Facts() reconcile.LinkFacts {
	return reconcile.LinkFacts{OffsetSyncEnabled: s.OffsetSyncEnabled, Mode: s.Mode, Error: s.Error}
}
