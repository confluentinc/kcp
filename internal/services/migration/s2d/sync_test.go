package s2d

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/IBM/sarama"
	"github.com/confluentinc/kcp/internal/services/groupoffsets"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// syncWith runs SyncOffsets on w as if this run's verify_fence had handed snap over.
func syncWith(t *testing.T, w *world, snap groupoffsets.Snapshot) error {
	t.Helper()
	a := groupSyncActions(&mockGatewayService{}, w, testPolicy())
	a.handoff = snap
	return a.SyncOffsets(context.Background(), destinationConfig(t), testPolicy())
}

// handedOver is cleanWorld's snapshot: orders-app at orders[0]=5, orders[1]=7 with its metadata.
func handedOver() groupoffsets.Snapshot { return cleanWorld().src.rounds[0] }

// The source groups' committed offsets, read by verify_fence, are written to the destination unchanged: the
// same direction as d2s (source to destination).
func TestSyncOffsets_WritesOffsetsSourceToDestination(t *testing.T) {
	w := cleanWorld()

	require.NoError(t, syncWith(t, w, handedOver()))

	assert.Equal(t, map[string]groupoffsets.Offsets(handedOver()), w.dst.commits, "every offset and its metadata, unchanged")
	assert.Equal(t, 1, w.dst.topicLists, "one fresh destination topic listing before the sweep")
	assert.Equal(t, 1, w.dst.sweeps, "one high-water-mark sweep")
	assert.Zero(t, w.src.lists+w.src.fetches, "sync never reads the source")
}

func TestSyncOffsets_NoHandoff(t *testing.T) {
	w := cleanWorld()
	a := groupSyncActions(&mockGatewayService{}, w, testPolicy())

	err := a.SyncOffsets(context.Background(), destinationConfig(t), testPolicy())

	require.ErrorIs(t, err, errNoHandoff)
	assert.Empty(t, w.dst.commits)
	assert.Zero(t, w.dst.topicLists+w.dst.sweeps)
}

// R8: an offset past the destination mirror's high-water mark refuses the whole sync; nothing is written.
func TestSyncOffsets_OutOfRangeWritesNothing(t *testing.T) {
	w := cleanWorld()
	w.dst.hwm["orders"][0] = 4

	err := syncWith(t, w, handedOver())

	require.ErrorIs(t, err, groupoffsets.ErrOutOfRange)
	assert.Contains(t, err.Error(), "committed 5, high-water mark 4")
	assert.Empty(t, w.dst.commits)
}

// newGroupSyncRun is a real orchestrator over a mocked gateway and w, wired with WithGroupSync.
func newGroupSyncRun(rec *patchRecorder, w *world) *testRun {
	config := &migrun.MigrationConfig{MigrationId: "test-s2d", K8sNamespace: "confluent", InitialCrName: "gateway"}
	actions := NewS2DActions(fakeTransitioner(rec.service()), WithGroupSync(w.deps(), testPolicy()))
	out, errOut := &strings.Builder{}, &strings.Builder{}
	actions.reporter = &reporter{out: out, err: errOut}
	return &testRun{orch: NewS2DOrchestrator(config, actions), config: config, out: out, errOut: errOut}
}

// Review Focus 4: live members on the destination refuse the commit; the run takes abort_fence and the route
// goes back to the unfenced static route.
func TestSyncOffsets_LiveMembers_AbortsFence(t *testing.T) {
	w := cleanWorld()
	w.dst.commitErr = map[string]error{
		"orders-app": fmt.Errorf("committing offset for consumer group orders-app, topic orders partition 0: %w", sarama.ErrUnknownMemberId),
	}
	rec := &patchRecorder{}
	run := newGroupSyncRun(rec, w)
	res := destinationResult(t)

	err := run.orch.Execute(context.Background(), res)

	var live *LiveMembersError
	require.ErrorAs(t, err, &live)
	assert.Equal(t, "orders-app", live.Group)
	assert.Contains(t, err.Error(), "consumer group orders-app has live members on the destination; stop them, then rerun")
	assert.Equal(t, StateInitialized, run.state(), "abort_fence took the FSM back to initialized")
	require.Equal(t, []string{"fence", ""}, rec.fields(), "the fence, then exactly one unfence: no convert")
	assert.Equal(t, fragmentRoute(t, res.RollbackFenceYAML), rec.patches[1].Value, "the unfenced start-of-run static route")
	out := run.out.String()
	assert.Contains(t, out, "Syncing committed offsets failed — attempting to remove the fence")
	assert.Contains(t, out, "Gateway unfenced — traffic restored to pre-fence state")
	assert.NotContains(t, out, "Route conversion complete!")
}

// The full destination-mode run, wired with WithGroupSync: fence, verify, copy, convert.
func TestExecute_Destination_WithGroupSyncCopiesTheOffsetsThenConverts(t *testing.T) {
	w := cleanWorld()
	rec := &patchRecorder{}
	run := newGroupSyncRun(rec, w)
	res := destinationResult(t)

	require.NoError(t, run.orch.Execute(context.Background(), res))

	assert.Equal(t, StateConverted, run.state())
	assert.Equal(t, map[string]groupoffsets.Offsets(handedOver()), w.dst.commits)
	require.Equal(t, []string{"fence", ""}, rec.fields(), "the fence, then the convert")
	assert.Equal(t, fragmentRoute(t, res.SwitchoverYAML), rec.patches[1].Value)
	assert.Contains(t, run.out.String(), "Fence verified — 1 consumer group(s) to sync")
	assert.Contains(t, run.out.String(), "Route conversion complete!")
}

// A refused verify_fence aborts the fence and renders its report.
func TestExecute_Destination_VerifyRefusalAbortsFence(t *testing.T) {
	w := cleanWorld()
	w.facts.TargetCanCommitOffsets = false
	rec := &patchRecorder{}
	run := newGroupSyncRun(rec, w)

	err := run.orch.Execute(context.Background(), destinationResult(t))

	require.ErrorIs(t, err, ErrVerifyRefused)
	assert.Equal(t, StateInitialized, run.state())
	require.Equal(t, []string{"fence", ""}, rec.fields())
	assert.Empty(t, w.dst.commits)
	assert.Contains(t, w.rendered.String(), "[FAIL] ")
}

// WithGroupSync with an incomplete Dependencies refuses before any step, naming what is missing.
func TestExecute_Destination_WithGroupSyncMissingDependenciesRefuses(t *testing.T) {
	w := cleanWorld()
	deps := w.deps()
	deps.Committers = nil
	deps.Gather = nil
	rec := &patchRecorder{}
	actions := NewS2DActions(fakeTransitioner(rec.service()), WithGroupSync(deps, testPolicy()))
	actions.reporter = quietReporter()
	orch := NewS2DOrchestrator(&migrun.MigrationConfig{MigrationId: "test-s2d"}, actions)

	err := orch.Execute(context.Background(), destinationResult(t))

	require.EqualError(t, err, "the route conversion is missing dependencies: Gather, Committers")
	assert.Equal(t, StateUninitialized, orch.fsm.Current())
	assert.Empty(t, rec.patches)
}

// Source mode never reads the group-sync dependencies, wired or not.
func TestExecute_SourceMode_WithGroupSyncTouchesNoGroup(t *testing.T) {
	w := cleanWorld()
	rec := &patchRecorder{}
	run := newGroupSyncRun(rec, w)

	require.NoError(t, run.orch.Execute(context.Background(), convertResult(t)))

	assert.Equal(t, StateConverted, run.state())
	assert.Zero(t, w.gathers+w.src.lists+w.dst.topicLists)
	assert.Empty(t, w.dst.commits)
}
