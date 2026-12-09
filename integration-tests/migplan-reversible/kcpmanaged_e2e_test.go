//go:build e2e

package migplan_reversible_e2e

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/IBM/sarama"
	"github.com/confluentinc/kcp/integration-tests/e2ekit"
	"github.com/confluentinc/kcp/internal/client"
	"github.com/confluentinc/kcp/internal/manifest"
	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/rs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// offsetSyncInterval is the link's consumer.offset.sync.ms (setup.sh).
const offsetSyncInterval = 5 * time.Second

func kcpCopiesOffsets(source, target string) func(*manifest.GatewayMigration) {
	return func(g *manifest.GatewayMigration) {
		g.Spec.ReversibleStaticMigration.ConsumerOffsetSync = &manifest.ReversibleOffsetSync{
			Baseline: manifest.ReversibleOffsetSyncBaseline{Source: source, Target: target},
		}
	}
}

func linkCopy(rest, clusterID string) rs.LinkCopy {
	return rs.LinkCopy{
		Client: clusterlink.NewConfluentCloudService(http.DefaultClient),
		Config: clusterlink.Config{RestEndpoint: rest, ClusterID: clusterID, LinkName: linkName, Auth: clusterlink.NoHeaderAuth{}},
	}
}

// offsetSyncActions is kcp's own pause and restore over both live copies of the link, both declared enabled. It
// registers as cleanup a restore of sync on both copies, so a failed test leaves the link as setup.sh did.
func offsetSyncActions(t *testing.T) *rs.RSActions {
	t.Helper()
	a := rs.NewRSActions(nil, rs.Dependencies{
		Input: reconcile.ReversibleInput{
			SourceClusterID: sourceClusterID, TargetClusterID: destClusterID,
			OffsetSync: &reconcile.OffsetSyncBaseline{Source: true, Target: true},
		},
		SourceLink: linkCopy(sourceREST, sourceClusterID),
		TargetLink: linkCopy(destREST, destClusterID),
	})
	t.Cleanup(func() {
		for _, c := range [][2]string{{sourceREST, sourceClusterID}, {destREST, destClusterID}} {
			code, body := restDo(t, http.MethodPut, linkURL(c[0], c[1])+"/configs:alter",
				map[string]any{"data": []map[string]string{{"name": manifest.LinkConfigOffsetSyncEnable, "value": "true"}}})
			require.Contains(t, []int{http.StatusOK, http.StatusNoContent}, code, "restoring sync on %s: %s", c[1], body)
		}
	})
	return a
}

// withoutRevHalfSync turns off offset sync on rev-half, setup.sh's half-created link on dest, until the test ends.
// Before CP 8.3 (KGLOBAL-9387) a link's offset sync writes to every mirror topic on its cluster, whichever link owns
// it, so on the suite's cp-server 8.1.2 rev-half would keep syncing rev.a's groups from the source while kcp has
// rev-link paused.
func withoutRevHalfSync(t *testing.T) {
	t.Helper()
	url := fmt.Sprintf("%s/kafka/v3/clusters/%s/links/rev-half/configs:alter", destREST, destClusterID)
	set := func(v string) {
		code, body := restDo(t, http.MethodPut, url, map[string]any{"data": []map[string]string{{"name": manifest.LinkConfigOffsetSyncEnable, "value": v}}})
		require.Contains(t, []int{http.StatusOK, http.StatusNoContent}, code, "setting rev-half's sync to %s: %s", v, body)
	}
	set("false")
	t.Cleanup(func() { set("true") })
	time.Sleep(offsetSyncInterval + 2*time.Second)
}

func offsetSyncPolicy() rs.Policy {
	return rs.Policy{PollInterval: 500 * time.Millisecond, OffsetSyncConfirmTimeout: 30 * time.Second}
}

func linkConfigs(t *testing.T, rest, clusterID string) map[string]string {
	t.Helper()
	c := linkCopy(rest, clusterID)
	cfg, err := c.Client.ListConfigs(t.Context(), c.Config)
	require.NoErrorf(t, err, "reading the link's configs on %s", clusterID)
	return cfg
}

func without(cfg map[string]string, key string) map[string]string {
	out := map[string]string{}
	for k, v := range cfg {
		if k != key {
			out[k] = v
		}
	}
	return out
}

// kcp's pause and restore write only consumer.offset.sync.enable, one key per call. cp-server keeps the stored
// group filter while sync is off and every other link config stays as it was, so the restore leaves both copies
// exactly as they started: what kcp relies on to never snapshot or rewrite the filter.
func TestKcpManagedPauseAndRestoreLeaveTheLinkAsItWasLive(t *testing.T) {
	before := map[string]map[string]string{
		"source": linkConfigs(t, sourceREST, sourceClusterID),
		"dest":   linkConfigs(t, destREST, destClusterID),
	}
	for side, cfg := range before {
		require.Equalf(t, "true", cfg[manifest.LinkConfigOffsetSyncEnable], "%s copy: setup.sh turns sync on", side)
		require.Emptyf(t, reconcile.GroupFilterProblem(cfg[manifest.LinkConfigOffsetGroupFilters]), "%s copy: setup.sh stores the * filter", side)
	}
	a := offsetSyncActions(t)

	require.NoError(t, a.PauseOffsetSync(t.Context(), offsetSyncPolicy()))
	paused := map[string]map[string]string{
		"source": linkConfigs(t, sourceREST, sourceClusterID),
		"dest":   linkConfigs(t, destREST, destClusterID),
	}
	for side := range before {
		assert.Equalf(t, "false", paused[side][manifest.LinkConfigOffsetSyncEnable], "%s copy: paused", side)
		assert.Equalf(t, before[side][manifest.LinkConfigOffsetGroupFilters], paused[side][manifest.LinkConfigOffsetGroupFilters],
			"%s copy: the filter must survive sync off byte for byte", side)
		assert.Equalf(t, without(before[side], manifest.LinkConfigOffsetSyncEnable), without(paused[side], manifest.LinkConfigOffsetSyncEnable),
			"%s copy: the pause must change nothing but sync", side)
	}

	require.NoError(t, a.RestoreOffsetSync(t.Context(), offsetSyncPolicy()))
	assert.Equal(t, before["source"], linkConfigs(t, sourceREST, sourceClusterID), "source copy after the restore")
	assert.Equal(t, before["dest"], linkConfigs(t, destREST, destClusterID), "dest copy after the restore")
}

func committedOn(t *testing.T, broker, group string) map[string]map[int32]int64 {
	t.Helper()
	gc := e2ekit.Cluster{Name: broker, Bootstrap: broker, ClientID: "kcp-migplan-reversible-e2e"}.GroupClient(t)
	var got map[string]map[int32]client.CommittedOffset
	require.NoError(t, e2ekit.RetryWhileCoordinatorLoads(func() error {
		var err error
		got, err = gc.CommittedOffsets(t.Context(), group)
		return err
	}), "reading %s's offsets on %s", group, broker)
	out := map[string]map[int32]int64{}
	for topic, parts := range got {
		out[topic] = map[int32]int64{}
		for p, c := range parts {
			out[topic][p] = c.Offset
		}
	}
	return out
}

func commitOn(t *testing.T, broker, group, topic string, partition int32, offset int64) {
	t.Helper()
	gc := e2ekit.Cluster{Name: broker, Bootstrap: broker, ClientID: "kcp-migplan-reversible-e2e"}.GroupClient(t)
	require.NoErrorf(t, gc.CommitGroupOffsets(t.Context(), group, map[string]map[int32]client.CommittedOffset{topic: {partition: {Offset: offset}}}),
		"committing %s on %s", group, broker)
}

// deleteGroup deletes group on the source, waits out one sync interval so a sync already reading it can't re-create
// it on dest, then deletes it on dest.
func deleteGroup(t *testing.T, group string) {
	t.Helper()
	for i, broker := range []string{sourceBroker, destBroker} {
		if i == 1 {
			time.Sleep(offsetSyncInterval + 2*time.Second)
		}
		admin, err := sarama.NewClusterAdmin([]string{broker}, saramaConfig())
		require.NoError(t, err)
		err = admin.DeleteConsumerGroup(group)
		_ = admin.Close()
		if err != nil && !errors.Is(err, sarama.ErrGroupIDNotFound) {
			t.Errorf("deleting %s on %s: %v", group, broker, err)
		}
	}
}

// While kcp has sync paused, a commit on the source doesn't reach dest's mirror of rev.a; once kcp restores it, the
// link carries it within a few sync intervals. The pause is what stops the link's own copy, and the restore is what
// brings back the * filter's sync.
func TestKcpManagedSyncStopsWhilePausedAndResumesAfterRestoreLive(t *testing.T) {
	const group = "g-kcp-resume"
	t.Cleanup(func() { deleteGroup(t, group) })
	withoutRevHalfSync(t)
	a := offsetSyncActions(t)
	require.NoError(t, a.PauseOffsetSync(t.Context(), offsetSyncPolicy()))

	commitOn(t, sourceBroker, group, "rev.a", 0, 5)
	time.Sleep(3*offsetSyncInterval + 2*time.Second)
	assert.Empty(t, committedOn(t, destBroker, group)["rev.a"], "sync is paused: dest must not get the commit")

	require.NoError(t, a.RestoreOffsetSync(t.Context(), offsetSyncPolicy()))
	require.Eventually(t, func() bool { return committedOn(t, destBroker, group)["rev.a"][0] == 5 }, 6*offsetSyncInterval, time.Second,
		"after the restore the link must carry %s's commit to dest", group)
}

// With dest's copy paused, an admin commit for an empty group on dest's mirror of rev.a is accepted and reads back:
// how copy_offsets writes the groups to the side entered before the reversal.
func TestKcpManagedAdminCommitOnAPausedMirrorLive(t *testing.T) {
	const group = "g-kcp-copy"
	t.Cleanup(func() { deleteGroup(t, group) })
	require.Equal(t, "ACTIVE", mirrorStatus(t, destREST, destClusterID, "rev.a"))
	a := offsetSyncActions(t)
	require.NoError(t, a.PauseOffsetSync(t.Context(), offsetSyncPolicy()))

	commitOn(t, destBroker, group, "rev.a", 0, 7)

	assert.Equal(t, map[string]map[int32]int64{"rev.a": {0: 7}}, committedOn(t, destBroker, group))
	require.NoError(t, a.RestoreOffsetSync(t.Context(), offsetSyncPolicy()))
}

// With kcp copying offsets, a copy with sync off is not a refusal: the plan warns and owes the restore.
func TestKcpManagedAcceptsSyncOffLive(t *testing.T) {
	alterLinkConfig(t, sourceREST, sourceClusterID, manifest.LinkConfigOffsetSyncEnable, "false")
	res, _ := reconcileWith(t, loadManifest(t, kcpCopiesOffsets("enabled", "enabled")), "testdata/gateway-bound-cp.yaml")
	requirePlan(t, res)
	assert.Contains(t, strings.Join(res.Report.Warnings, "\n"), "the source copy of the link has consumer.offset.sync.enable=false")
	assert.True(t, res.RestoreOffsetSync)
}

// Both topics already writable on cc with the route there and unfenced, but the source copy left paused: the plan
// is the restore alone.
func TestKcpManagedRestoreOnlyLive(t *testing.T) {
	reverseAndSettle(t, false, "rev.a", "rev.b")
	alterLinkConfig(t, sourceREST, sourceClusterID, manifest.LinkConfigOffsetSyncEnable, "false")
	res, _ := reconcileWith(t, loadManifest(t, kcpCopiesOffsets("enabled", "enabled")), "testdata/gateway-bound-cc.yaml")
	rev := requirePlan(t, res)
	assert.True(t, rev.RestoreOnly(), "reversal %+v", rev)
	assert.Equal(t, []reconcile.Side{reconcile.SideSource}, rev.RestoreOffsetSync)
	assert.True(t, res.RestoreOffsetSync)
}

// A filter the plan rejects refuses a fresh run even when kcp copies offsets, but behind kcp's fence it is a warning,
// so a rerun can still finish and unfence.
func TestKcpManagedBadFilterWarnsOnlyBehindTheFenceLive(t *testing.T) {
	alterLinkConfig(t, sourceREST, sourceClusterID, manifest.LinkConfigOffsetGroupFilters,
		`{"groupFilters":[{"name":"g-","patternType":"PREFIXED","filterType":"INCLUDE","topicTypes":["LOCAL_MIRROR"]}]}`)
	g := loadManifest(t, kcpCopiesOffsets("enabled", "enabled"))

	res, _ := reconcileWith(t, g, "testdata/gateway-bound-cp.yaml")
	requireRefusedWith(t, res, "only the * filter")

	res, _ = reconcileWith(t, g, "testdata/gateway-bound-cp-fenced.yaml")
	requirePlan(t, res)
	warnings := strings.Join(res.Report.Warnings, "\n")
	assert.Contains(t, warnings, "only the * filter")
	assert.Contains(t, warnings, "the fenced run continues")
}
