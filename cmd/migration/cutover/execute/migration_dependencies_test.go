package execute

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/confluentinc/kcp/internal/manifest"
	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/gateway/gatewaytest"
	"github.com/confluentinc/kcp/internal/services/groupoffsets"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migration/groupsync"
	"github.com/confluentinc/kcp/internal/services/offset"
	"github.com/confluentinc/kcp/internal/types"
)

// stubDeps is executorDependencies over the shared stubs below, with gw and cl
// substituted when non-nil so a test can record what reaches them. Both
// branches' tests drive their runs through it.
func stubDeps(gw gateway.TransitionClient, cl clusterlink.Service) executorDependencies {
	if gw == nil {
		gw = stubGateway()
	}
	if cl == nil {
		cl = stubClusterLinkServiceImpl{}
	}
	return executorDependencies{
		offsets:     stubOffsetProviders,
		gateway:     func(*manifest.GatewayMigration) (gateway.TransitionClient, error) { return gw, nil },
		clusterLink: func(*manifest.GatewayMigration) (clusterlink.Service, error) { return cl, nil },
	}
}

// --- stub downstream services, shared by both branches' tests ---

// zeroLagOffsetProvider implements offset.Provider, reporting the same fixed
// offset for every topic requested — used for both source and destination, so
// every topic sees zero lag (wait_for_lags passes any threshold; promote sees
// exact zero lag) without dialing anything.
type zeroLagOffsetProvider struct{}

func (zeroLagOffsetProvider) GetMany(_ context.Context, topics []string) (map[string]map[int32]int64, error) {
	out := make(map[string]map[int32]int64, len(topics))
	for _, topic := range topics {
		out[topic] = map[int32]int64{0: 1000}
	}
	return out, nil
}

func stubOffsetProviders(*manifest.GatewayMigration) (offset.Provider, offset.Provider, func() error, error) {
	return zeroLagOffsetProvider{}, zeroLagOffsetProvider{}, func() error { return nil }, nil
}

// stubGateway is a gatewaytest.Fake configured with always-succeeding no-op
// behavior (VerifyRollout by the Fake's default, so no configId is injected), so
// the fence and switch transitions walk without reaching a real Kubernetes
// cluster. The Fake's patch methods error when unconfigured, so the patch
// functions are set to succeed. The engine's own gateway behavior is exercised
// in internal/services/gateway and internal/services/migration/tbm, not
// duplicated here.
func stubGateway() *gatewaytest.Fake {
	return &gatewaytest.Fake{
		PatchRouteGenFn: func(context.Context, string, string, gateway.RoutePatch, string, int64) (gateway.PatchResult, error) {
			return gateway.PatchResult{}, nil
		},
		PatchGatewayConfigIDFn: func(context.Context, string, string, string) (string, error) {
			return "", nil
		},
	}
}

// stubClusterLinkServiceImpl implements clusterlink.Service, reporting every
// requested topic as already STOPPED and accepting every promote, so the
// promote transition walks without reaching a real cluster-link REST endpoint.
type stubClusterLinkServiceImpl struct{}

func (stubClusterLinkServiceImpl) GetClusterLink(context.Context, clusterlink.Config) (*clusterlink.ClusterLink, error) {
	return nil, fmt.Errorf("stubClusterLinkServiceImpl.GetClusterLink not implemented")
}

func (stubClusterLinkServiceImpl) ListMirrorTopics(_ context.Context, config clusterlink.Config) ([]clusterlink.MirrorTopic, error) {
	out := make([]clusterlink.MirrorTopic, len(config.Topics))
	for i, t := range config.Topics {
		out[i] = clusterlink.MirrorTopic{MirrorTopicName: t, MirrorStatus: clusterlink.MirrorStatusStopped}
	}
	return out, nil
}

func (stubClusterLinkServiceImpl) ListConfigs(context.Context, clusterlink.Config) (map[string]string, error) {
	return nil, fmt.Errorf("stubClusterLinkServiceImpl.ListConfigs not implemented")
}

func (stubClusterLinkServiceImpl) ValidateTopics([]string, []string) error {
	return fmt.Errorf("stubClusterLinkServiceImpl.ValidateTopics not implemented")
}

func (stubClusterLinkServiceImpl) PromoteMirrorTopics(_ context.Context, _ clusterlink.Config, topicNames []string, _ ...clusterlink.PromoteOption) (*clusterlink.PromoteMirrorTopicsResponse, error) {
	return promoteAll(topicNames), nil
}

func (stubClusterLinkServiceImpl) CreateMirrorTopic(context.Context, clusterlink.Config, string, string) error {
	return fmt.Errorf("stubClusterLinkServiceImpl.CreateMirrorTopic not implemented")
}

func (stubClusterLinkServiceImpl) ListTopics(context.Context, clusterlink.Config) ([]string, error) {
	return nil, fmt.Errorf("stubClusterLinkServiceImpl.ListTopics not implemented")
}

func (stubClusterLinkServiceImpl) CreateTopic(context.Context, clusterlink.Config, clusterlink.CreateTopicRequest) error {
	return fmt.Errorf("stubClusterLinkServiceImpl.CreateTopic not implemented")
}

func (stubClusterLinkServiceImpl) AlterConfigs(context.Context, clusterlink.Config, []clusterlink.ConfigAlteration) error {
	return fmt.Errorf("stubClusterLinkServiceImpl.AlterConfigs not implemented")
}

// promoteAll builds a response accepting every named topic (error_code 0).
func promoteAll(topicNames []string) *clusterlink.PromoteMirrorTopicsResponse {
	resp := &clusterlink.PromoteMirrorTopicsResponse{}
	for _, name := range topicNames {
		resp.Data = append(resp.Data, struct {
			MirrorTopicName string `json:"mirror_topic_name"`
			ErrorMessage    string `json:"error_message,omitempty"`
			ErrorCode       int    `json:"error_code,omitempty"`
		}{MirrorTopicName: name})
	}
	return resp
}

// recordingClusterLinkService is stubClusterLinkServiceImpl plus a record of
// the batch size passed to each PromoteMirrorTopics call, so a test can observe
// how many topics the promote transition submitted per batch — the only
// externally visible effect of tbm.TBMActions.SetPromoteBatchSize.
type recordingClusterLinkService struct {
	stubClusterLinkServiceImpl
	mu      sync.Mutex
	batches []int
}

func (r *recordingClusterLinkService) PromoteMirrorTopics(_ context.Context, _ clusterlink.Config, topicNames []string, _ ...clusterlink.PromoteOption) (*clusterlink.PromoteMirrorTopicsResponse, error) {
	r.mu.Lock()
	r.batches = append(r.batches, len(topicNames))
	r.mu.Unlock()
	return promoteAll(topicNames), nil
}

func (r *recordingClusterLinkService) maxBatch() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	max := 0
	for _, n := range r.batches {
		if n > max {
			max = n
		}
	}
	return max
}

// portRecordingGateway is stubGateway plus a record of the port passed to
// DetectCapability — the first place a gateway transition uses the
// Transitioner's configured /config port (see gateway.WithConfigPort and
// gateway.Transitioner.EnsureCapability). Observing it here proves the policy
// reached the Transitioner BEFORE the capability probe ran.
type portRecordingGateway struct {
	*gatewaytest.Fake
	mu       sync.Mutex
	seenPort int
}

func newPortRecordingGateway() *portRecordingGateway {
	r := &portRecordingGateway{Fake: stubGateway()}
	r.DetectCapabilityFn = func(_ context.Context, _ string, _ string, port int, _ []byte, _ []byte) (gateway.Capability, error) {
		r.mu.Lock()
		r.seenPort = port
		r.mu.Unlock()
		return gateway.Capability{Mode: gateway.VerifyRollout}, nil
	}
	return r
}

func (r *portRecordingGateway) port() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.seenPort
}

// TestSourceConn_CACertReachesEveryTLSPath: a source ca_cert must reach the
// CACert of every TLS-fronted auth method (SASL/SCRAM, SASL/PLAIN over TLS,
// mTLS, unauthenticated TLS) — not only mTLS — so a source behind a private CA
// can be verified. Driven from real manifest credential files through
// sourceConn, which both branches use.
func TestSourceConn_CACertReachesEveryTLSPath(t *testing.T) {
	dir := t.TempDir()
	file := func(name string) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte("pem"), 0o600))
		return p
	}
	ca, cert, key := file("source-ca.pem"), file("client.pem"), file("client-key.pem")

	for name, tc := range map[string]struct {
		block  string
		caCert func(types.AuthMethodConfig) string
	}{
		"sasl_scram": {"sasl_scram:\n  username: u\n  password: p\n  mechanism: SHA512\n  ca_cert: " + ca + "\n",
			func(m types.AuthMethodConfig) string { return m.SASLScram.CACert }},
		"sasl_plain": {"sasl_plain:\n  username: u\n  password: p\n  ca_cert: " + ca + "\n",
			func(m types.AuthMethodConfig) string { return m.SASLPlain.CACert }},
		"mtls": {"mtls:\n  ca_cert: " + ca + "\n  client_cert: " + cert + "\n  client_key: " + key + "\n",
			func(m types.AuthMethodConfig) string { return m.TLS.CACert }},
		"unauthenticated_tls": {"unauthenticated_tls:\n  ca_cert: " + ca + "\n",
			func(m types.AuthMethodConfig) string { return m.UnauthenticatedTLS.CACert }},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixtureCreds(t, credOverrides{source: tc.block}, nil)
			conn, err := sourceConn(loadGateway(t, f.manifestPath))
			require.NoError(t, err)
			assert.Equal(t, ca, tc.caCert(conn.AuthMethod))
		})
	}
}

// Review Focus 5.
func TestBuildConvertServices_RequiresConversionType(t *testing.T) {
	_, err := buildConvertServices(gatewayOf(t, manifest.MigrationTypeDynamic), nil)
	require.ErrorContains(t, err, "not a route conversion")
}

// The d2s builder and the s2d destination branch build their group-sync services through the one
// buildGroupSyncServices: each maps the same shared services into its own Dependencies, field for field, over
// the reconcile input migplan builds for the manifest.
func TestBuildGroupSyncServices_SharedByD2S(t *testing.T) {
	var calls []string
	mark := func(name string) { calls = append(calls, name) }
	hwm := zeroLagOffsetProvider{}
	gs := groupSyncServices{
		deps: groupsync.Dependencies{
			SourceGroups:      func(context.Context) ([]string, error) { mark("source-groups"); return nil, nil },
			DestinationGroups: func(context.Context) ([]types.ConsumerGroupListing, error) { mark("dest-groups"); return nil, nil },
			Fetchers:          func() (groupoffsets.GroupOffsetFetcher, func(), error) { mark("fetchers"); return nil, nil, nil },
			Wait:              func(context.Context, time.Duration) error { mark("wait"); return nil },
			DestinationTopics: func(context.Context) ([]string, error) { mark("dest-topics"); return nil, nil },
			HighWaterMarks:    hwm,
			Committers:        func() (groupoffsets.GroupCommitter, func(), error) { mark("committers"); return nil, nil, nil },
		},
		gather: func(context.Context) (*migplan.ConvertFacts, error) { mark("gather"); return nil, nil },
	}
	exercise := func(gather func(context.Context) (*migplan.ConvertFacts, error), d groupsync.Dependencies) []string {
		calls = nil
		ctx := context.Background()
		_, _ = gather(ctx)
		_, _ = d.SourceGroups(ctx)
		_, _ = d.DestinationGroups(ctx)
		_, _, _ = d.Fetchers()
		_ = d.Wait(ctx, 0)
		_, _ = d.DestinationTopics(ctx)
		_, _, _ = d.Committers()
		assert.Equal(t, hwm, d.HighWaterMarks)
		return calls
	}
	want := []string{"gather", "source-groups", "dest-groups", "fetchers", "wait", "dest-topics", "committers"}

	d2sGateway := gatewayOf(t, manifest.MigrationTypeDynamicToStatic)
	wantIn, err := migplan.BuildReconcileInput(d2sGateway)
	require.NoError(t, err)
	dd := convertServicesFrom(wantIn, gs).deps
	assert.Equal(t, want, exercise(dd.Gather, groupsync.Dependencies{
		SourceGroups: dd.SourceGroups, DestinationGroups: dd.DestinationGroups, Fetchers: dd.Fetchers, Wait: dd.Wait,
		DestinationTopics: dd.DestinationTopics, HighWaterMarks: dd.HighWaterMarks, Committers: dd.Committers,
	}), "d2s")
	assert.Equal(t, wantIn, dd.Input)

	s2dGateway := gatewayOf(t, manifest.MigrationTypeStaticToDynamic)
	s2dGateway.Spec.StaticToDynamicConversion.ConsumerGroupCoordination = manifest.CoordinationDestination
	sd, err := toDynamicDependencies(s2dGateway, gs)
	require.NoError(t, err)
	assert.Equal(t, want, exercise(sd.Gather, groupsync.Dependencies{
		SourceGroups: sd.SourceGroups, DestinationGroups: sd.DestinationGroups, Fetchers: sd.Fetchers, Wait: sd.Wait,
		DestinationTopics: sd.DestinationTopics, HighWaterMarks: sd.HighWaterMarks, Committers: sd.Committers,
	}), "s2d")
}

// buildGroupSyncServices serves only a run that moves consumer groups: a dynamic-to-static conversion or a
// destination-mode static-to-dynamic one. Anything else is refused before any client is built.
func TestBuildGroupSyncServices_RefusesARunThatMovesNoGroups(t *testing.T) {
	for _, tc := range []struct {
		name string
		g    *manifest.GatewayMigration
	}{
		{"dynamic migration", gatewayOf(t, manifest.MigrationTypeDynamic)},
		{"static migration", gatewayOf(t, manifest.MigrationTypeStatic)},
		{"source-mode static-to-dynamic", gatewayOf(t, manifest.MigrationTypeStaticToDynamic)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := buildGroupSyncServices(tc.g, nil)
			require.ErrorContains(t, err, "moves no consumer groups")
		})
	}
}
