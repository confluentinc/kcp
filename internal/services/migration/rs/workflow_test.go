package rs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/gateway/gatewaytest"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

func TestInitialize_Table(t *testing.T) {
	tests := []struct {
		name    string
		edit    func(*migplan.Result)
		nilRes  bool
		wantErr string
	}{
		{name: "nil result", nilRes: true, wantErr: "no reconcile result"},
		{name: "refused", edit: func(r *migplan.Result) {
			r.Refused = true
			r.Reasons = []string{"a: no mirror row", "b: no mirror row"}
		}, wantErr: "reconcile plan refused:\na: no mirror row\nb: no mirror row"},
		{name: "wrong mode", edit: func(r *migplan.Result) { r.Mode = reconcile.ModeStatic }, wantErr: `"static"`},
		{name: "nil reversal", edit: func(r *migplan.Result) { r.Reversal = nil }, wantErr: "without its reversal"},
		{name: "route name", edit: func(r *migplan.Result) { r.Route = "" }, wantErr: "without its route name artifact"},
		{name: "gateway CR", edit: func(r *migplan.Result) { r.GatewayYAML = "" }, wantErr: "without its gateway CR artifact"},
		{name: "fence", edit: func(r *migplan.Result) { r.FenceYAML = "" }, wantErr: "without its fence artifact"},
		{name: "switch", edit: func(r *migplan.Result) { r.SwitchoverYAML = "" }, wantErr: "without its switch artifact"},
		{name: "rollback", edit: func(r *migplan.Result) { r.RollbackFenceYAML = "" }, wantErr: "without its rollback artifact"},
		{name: "several missing, sorted", edit: func(r *migplan.Result) {
			r.SwitchoverYAML, r.FenceYAML = "", ""
		}, wantErr: "without its fence, switch artifact(s)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := planFixture()
			if tt.edit != nil {
				tt.edit(res)
			}
			if tt.nilRes {
				res = nil
			}
			config := testConfig()
			err := newActions(newWorld(), &gatewaytest.Fake{}).Initialize(context.Background(), config, res)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Empty(t, config.FenceYAML, "a failed initialize leaves the config alone")
		})
	}

	t.Run("happy path", func(t *testing.T) {
		res := planFixture()
		res.FencedAtStart = true
		res.AwaitStopped = []string{"c"}
		res.MigrateTopics = []string{"a", "b", "c"}
		config := testConfig()
		config.Topics = []string{"stale"}
		a := newActions(newWorld(), &gatewaytest.Fake{})

		require.NoError(t, a.Initialize(context.Background(), config, res))

		assert.Equal(t, res.Route, config.Route)
		assert.Equal(t, res.PlanBaseline, config.PlanBaseline)
		assert.Equal(t, res.GatewayYAML, config.GatewayYAML)
		assert.Equal(t, res.FenceYAML, config.FenceYAML)
		assert.Equal(t, res.SwitchoverYAML, config.SwitchoverYAML)
		assert.Equal(t, res.RollbackFenceYAML, config.RollbackFenceYAML)
		assert.True(t, config.RollbackAllowed)
		assert.True(t, config.FencedAtStart)
		assert.Equal(t, []string{"a", "b", "c"}, config.MigrateTopics)
		assert.Equal(t, []string{"c"}, config.AwaitStopped)
		assert.Nil(t, config.Topics)
		assert.Equal(t, *res.Reversal, a.reversal)
	})

	t.Run("reports the route and the writable side", func(t *testing.T) {
		a := newActions(newWorld(), &gatewaytest.Fake{})
		r, out := capturingReporter(t)
		a.reporter = r

		require.NoError(t, a.Initialize(context.Background(), testConfig(), planFixture()))

		assert.Equal(t, "   [OK] Reversible static migration initialized for route migration-route: writable on cc (target)\n", out.String())
	})
}

func TestValidate_MissingDependencies(t *testing.T) {
	a := NewRSActions(nil, Dependencies{})

	err := a.validate()

	require.EqualError(t, err, "the reversible static migration is missing dependencies: "+
		"Input.Route, Gather, ReadyToUnfence, BatchSettled, SourceLink.Client, SourceLink.Config, TargetLink.Client, TargetLink.Config, GatewayService")

	require.NoError(t, newActions(newWorld(), &gatewaytest.Fake{}).validate())
}

func TestValidate_IncompleteLinkConfig(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*clusterlink.Config)
	}{
		{name: "rest endpoint", edit: func(c *clusterlink.Config) { c.RestEndpoint = "" }},
		{name: "cluster id", edit: func(c *clusterlink.Config) { c.ClusterID = "" }},
		{name: "link name", edit: func(c *clusterlink.Config) { c.LinkName = "" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for side, want := range map[reconcile.Side]string{reconcile.SideSource: "SourceLink.Config", reconcile.SideTarget: "TargetLink.Config"} {
				d := newWorld().deps()
				if side == reconcile.SideSource {
					tt.edit(&d.SourceLink.Config)
				} else {
					tt.edit(&d.TargetLink.Config)
				}

				err := NewRSActions(fakeTransitioner(&gatewaytest.Fake{}), d).validate()

				require.EqualError(t, err, "the reversible static migration is missing dependencies: "+want)
			}
		})
	}
}

func TestDependencies_LinkPicksTheSide(t *testing.T) {
	d := newWorld().deps()

	assert.Equal(t, "http://source", d.Link(reconcile.SideSource).Config.RestEndpoint)
	assert.Equal(t, "http://target", d.Link(reconcile.SideTarget).Config.RestEndpoint)
}

func TestTarget_CarriesThePlanAndTheRouteChanges(t *testing.T) {
	a := newActions(newWorld(), &gatewaytest.Fake{})
	config := testConfig()
	require.NoError(t, a.Initialize(context.Background(), config, planFixture()))

	tg := a.target(config)

	assert.Equal(t, "confluent", tg.Namespace)
	assert.Equal(t, "gateway-initial", tg.Name)
	assert.Equal(t, "migration-route", tg.Route)
	assert.Equal(t, int64(7), tg.PlanBaseline)
	assert.Equal(t, []byte(testGatewayYAML), tg.GatewayCR)
	assert.Equal(t, fenceChange(config), tg.Fence)
	assert.Equal(t, switchChange(config), tg.Switch)
}

func TestRouteChanges(t *testing.T) {
	config := &migrun.MigrationConfig{FenceYAML: testFenceYAML, SwitchoverYAML: testSwitchoverYAML, RollbackFenceYAML: testRollbackFenceYAML}

	assert.Equal(t, gateway.RouteChange{Edit: gateway.EditRouteFence, Artifact: []byte(testFenceYAML)}, fenceChange(config))
	assert.Equal(t, gateway.RouteChange{Edit: gateway.EditRoute, Artifact: []byte(testSwitchoverYAML)}, switchChange(config))
	assert.Equal(t, gateway.RouteChange{Edit: gateway.EditRoute, Artifact: []byte(testRollbackFenceYAML)}, unfenceChange(config))
}

func TestFakes_RecordCallsInOrder(t *testing.T) {
	ctx := context.Background()
	w := newWorld()
	a := newActions(w, w.recordingGateway(7))
	config := testConfig()
	require.NoError(t, a.Initialize(ctx, config, planFixture()))
	target := a.target(config)

	_, err := a.deps.Gather(ctx)
	require.NoError(t, err)
	_, err = w.target.ListMirrorTopics(ctx, a.deps.TargetLink.Config)
	require.NoError(t, err)
	require.NoError(t, a.gw.Apply(ctx, target, gateway.Transition{Step: "fence", Label: "fence", Change: fenceChange(config)}).Err)
	require.NoError(t, a.gw.VerifyUnchangedSincePlan(ctx, target, "reverse"), "the run's own patch is not a change under it")
	_, err = w.target.ReverseAndStartMirrorTopics(ctx, a.deps.TargetLink.Config, []string{"a", "b"}, clusterlink.ReverseValidateOnly())
	require.NoError(t, err)
	_, err = w.source.ReverseAndStartMirrorTopics(ctx, a.deps.SourceLink.Config, []string{"a"})
	require.NoError(t, err)
	_, err = a.deps.BatchSettled(ctx, reconcile.SideTarget, []string{"a"})
	require.NoError(t, err)
	_, err = a.deps.ReadyToUnfence(ctx, reconcile.SideTarget, []string{"a", "b"})
	require.NoError(t, err)
	require.NoError(t, a.gw.Apply(ctx, target, gateway.Transition{Step: "switchover", Label: "switch", Change: switchChange(config)}).Err)

	assert.Equal(t, []string{
		"gather",
		"list:target",
		"patch:fence",
		"verify-unchanged",
		"validate:target:a,b",
		"reverse:source:a",
		"settled:target:a",
		"unfence:target:a,b",
		"patch:route",
	}, w.callLog())
}

func TestFence_SkippedWhenFencedAtStart(t *testing.T) {
	ctx := context.Background()
	w := newWorld()
	a := newActions(w, w.recordingGateway(7))
	r, out := capturingReporter(t)
	res := planFixture()
	res.FencedAtStart = true
	config := testConfig()
	require.NoError(t, a.Initialize(ctx, config, res))
	a.reporter = r

	require.NoError(t, a.Fence(ctx, config))

	assert.Empty(t, w.callLog(), "no gateway read or patch")
	assert.Equal(t, "   ↳ Route already carries kcp's fence from an earlier run\n", out.String())
}

func TestFence_AppliesTheFence(t *testing.T) {
	ctx := context.Background()
	w := newWorld()
	a := newActions(w, w.recordingGateway(7))
	config := testConfig()
	require.NoError(t, a.Initialize(ctx, config, planFixture()))
	r, out := capturingReporter(t)
	a.reporter = r

	require.NoError(t, a.Fence(ctx, config))

	assert.Equal(t, []string{"patch:fence"}, w.callLog())
	assert.Contains(t, out.String(), "Fenced gateway CR applied (every topic on the route blocked)")
}

func TestFence_UnconfirmedIsMarked(t *testing.T) {
	ctx := context.Background()
	w := newWorld()
	gw := w.recordingGateway(7)
	gw.WaitForGatewayAcceptedFn = func(context.Context, string, string, time.Duration, time.Duration) error {
		return errors.New("gateway spec not accepted")
	}
	a := newActions(w, gw)
	config := testConfig()
	require.NoError(t, a.Initialize(ctx, config, planFixture()))

	err := a.Fence(ctx, config)

	require.ErrorIs(t, err, migrun.ErrFenceUnconfirmed)
	assert.NotErrorIs(t, err, gateway.ErrGatewayChanged)
	assert.Contains(t, err.Error(), "gateway spec not accepted")
	assert.Equal(t, []string{"patch:fence"}, w.callLog())
}

func aNotSettled(context.Context, reconcile.Side, []string) (reconcile.Report, error) {
	return notSettled("a"), nil
}

func switchActions(t *testing.T, w *world, gw *gatewaytest.Fake) (*RSActions, *migrun.MigrationConfig) {
	t.Helper()
	a := newActions(w, gw)
	config := testConfig()
	require.NoError(t, a.Initialize(context.Background(), config, planFixture()))
	return a, config
}

func TestSwitch_ChecksGatewayThenTopicsThenPatches(t *testing.T) {
	w := newWorld()
	a, config := switchActions(t, w, w.recordingGateway(7))
	r, out := capturingReporter(t)
	a.reporter = r

	require.NoError(t, a.Switch(context.Background(), config))

	assert.Equal(t, []string{"verify-unchanged", "unfence:target:a,b", "patch:route"}, w.callLog())
	assert.Equal(t, []unfenceCall{{onto: reconcile.SideTarget, topics: []string{"a", "b"}}}, w.unfenceCalls)
	assert.Contains(t, out.String(), "[OK] Route switched to cc and fence removed")
}

func TestSwitch_GatewayChangedStopsBeforeTheCheck(t *testing.T) {
	w := newWorld()
	a, config := switchActions(t, w, w.recordingGateway(8))

	err := a.Switch(context.Background(), config)

	require.ErrorIs(t, err, gateway.ErrGatewayChanged)
	assert.Equal(t, []string{"verify-unchanged"}, w.callLog(), "no unfence check and no patch")
}

func TestSwitch_NotReadyKeepsFence(t *testing.T) {
	w := newWorld()
	w.unfence = aNotSettled
	a, config := switchActions(t, w, w.recordingGateway(7))

	err := a.Switch(context.Background(), config)

	require.ErrorIs(t, err, ErrNotReadyToUnfence)
	assert.EqualError(t, err, "the topics are not settled writable on the cluster the route would point at, the target cluster (lkc-tgt):\n"+
		reconcile.RsUnfenceCheckName+": "+notSettled("a").Preconditions[1].Detail)
	assert.Equal(t, []string{"verify-unchanged", "unfence:target:a,b"}, w.callLog(), "no patch")
}

func TestSwitch_ReadErrorKeepsFence(t *testing.T) {
	w := newWorld()
	w.unfence = func(context.Context, reconcile.Side, []string) (reconcile.Report, error) {
		return reconcile.Report{}, errors.New("listing mirror topics on the target cluster: connection refused")
	}
	a, config := switchActions(t, w, w.recordingGateway(7))

	err := a.Switch(context.Background(), config)

	require.EqualError(t, err, "checking the topics before unfencing: listing mirror topics on the target cluster: connection refused")
	assert.NotErrorIs(t, err, ErrNotReadyToUnfence)
	assert.Equal(t, []string{"verify-unchanged", "unfence:target:a,b"}, w.callLog(), "no patch")
}

func TestSwitch_UnconfirmedIsMarked(t *testing.T) {
	t.Run("landed but not accepted", func(t *testing.T) {
		w := newWorld()
		gw := w.recordingGateway(7)
		gw.WaitForGatewayAcceptedFn = func(context.Context, string, string, time.Duration, time.Duration) error {
			return errors.New("gateway spec not accepted")
		}
		a, config := switchActions(t, w, gw)

		err := a.Switch(context.Background(), config)

		require.ErrorIs(t, err, migrun.ErrSwitchUnconfirmed)
		assert.Contains(t, err.Error(), "gateway spec not accepted")
	})

	t.Run("never landed", func(t *testing.T) {
		w := newWorld()
		gw := w.recordingGateway(7)
		gw.PatchRouteGenFn = func(context.Context, string, string, gateway.RoutePatch, string, int64) (gateway.PatchResult, error) {
			return gateway.PatchResult{}, errors.New("admission webhook denied the patch")
		}
		a, config := switchActions(t, w, gw)

		err := a.Switch(context.Background(), config)

		require.Error(t, err)
		assert.NotErrorIs(t, err, migrun.ErrSwitchUnconfirmed, "a patch that never reached the cluster is not unconfirmed")
		assert.Contains(t, err.Error(), "admission webhook denied the patch")
	})
}

// TestRollbackUnfence_ChecksBoundSide also pins RestoresStart through what it changes: on a rolling gateway the
// unfence waits only on the pods the fence's roll created, not on the pods from before this run's fence.
func TestRollbackUnfence_ChecksBoundSide(t *testing.T) {
	ctx := context.Background()
	w := newWorld()
	gw := w.recordingGateway(7)
	captures := []map[k8stypes.UID]struct{}{{"pre-1": {}}, {"pre-1": {}, "fenced-1": {}}}
	var waits []map[k8stypes.UID]struct{}
	reads := 0
	gw.GetGatewayPodUIDsFn = func(context.Context, string, string) (map[k8stypes.UID]struct{}, error) {
		require.Less(t, reads, len(captures), "only the fence and the unfence capture pods")
		reads++
		return captures[reads-1], nil
	}
	gw.WaitForGatewayPodsFn = func(_ context.Context, _, _ string, initial map[k8stypes.UID]struct{}, _ int64, _, _ time.Duration, _ func(gateway.PodRolloutProgress)) error {
		waits = append(waits, initial)
		return nil
	}
	a, config := switchActions(t, w, gw)
	require.NoError(t, a.Fence(ctx, config))

	require.NoError(t, a.unfenceGateway(ctx, config))

	assert.Equal(t, []string{"patch:fence", "unfence:source:a,b", "patch:route"}, w.callLog())
	assert.Equal(t, []unfenceCall{{onto: reconcile.SideSource, topics: []string{"a", "b"}}}, w.unfenceCalls)
	require.Len(t, waits, 2)
	assert.Equal(t, 2, reads)
	assert.Equal(t, map[k8stypes.UID]struct{}{"fenced-1": {}}, waits[1], "the unfence patch carries RestoresStart")
}

func TestSwitch_DoesNotRestoreStart(t *testing.T) {
	ctx := context.Background()
	w := newWorld()
	gw := w.recordingGateway(7)
	captures := []map[k8stypes.UID]struct{}{{"pre-1": {}}, {"pre-1": {}, "fenced-1": {}}}
	var waits []map[k8stypes.UID]struct{}
	reads := 0
	gw.GetGatewayPodUIDsFn = func(context.Context, string, string) (map[k8stypes.UID]struct{}, error) {
		require.Less(t, reads, len(captures), "only the fence and the switch capture pods")
		reads++
		return captures[reads-1], nil
	}
	gw.WaitForGatewayPodsFn = func(_ context.Context, _, _ string, initial map[k8stypes.UID]struct{}, _ int64, _, _ time.Duration, _ func(gateway.PodRolloutProgress)) error {
		waits = append(waits, initial)
		return nil
	}
	a, config := switchActions(t, w, gw)
	require.NoError(t, a.Fence(ctx, config))

	require.NoError(t, a.Switch(ctx, config))

	require.Len(t, waits, 2)
	assert.Equal(t, map[k8stypes.UID]struct{}{"pre-1": {}, "fenced-1": {}}, waits[1], "the switch waits on every pod")
}

func TestRollbackUnfence_RefusedPastTheLine(t *testing.T) {
	w := newWorld()
	a, config := switchActions(t, w, w.recordingGateway(7))
	a.reverseSubmitted = true

	err := a.unfenceGateway(context.Background(), config)

	require.ErrorIs(t, err, ErrUnfencePastLine)
	assert.Empty(t, w.callLog(), "no check and no patch")
}

func TestRollbackUnfence_NotReadyKeepsFence(t *testing.T) {
	w := newWorld()
	w.unfence = aNotSettled
	a, config := switchActions(t, w, w.recordingGateway(7))

	err := a.unfenceGateway(context.Background(), config)

	require.ErrorIs(t, err, ErrNotReadyToUnfence)
	assert.Contains(t, err.Error(), ", the source cluster (src-id):\n")
	assert.Equal(t, []string{"unfence:source:a,b"}, w.callLog(), "no patch")
}

func TestRollbackUnfence_ReadErrorKeepsFence(t *testing.T) {
	w := newWorld()
	w.unfence = func(context.Context, reconcile.Side, []string) (reconcile.Report, error) {
		return reconcile.Report{}, errors.New("listing mirror topics on the source cluster: connection refused")
	}
	a, config := switchActions(t, w, w.recordingGateway(7))

	err := a.unfenceGateway(context.Background(), config)

	require.EqualError(t, err, "checking the topics before unfencing: listing mirror topics on the source cluster: connection refused")
	assert.NotErrorIs(t, err, ErrNotReadyToUnfence)
	assert.Equal(t, []string{"unfence:source:a,b"}, w.callLog(), "no patch")
}
