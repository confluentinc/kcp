package rs

import (
	"context"
	"testing"

	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/gateway/gatewaytest"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
}

func TestValidate_MissingDependencies(t *testing.T) {
	a := NewRSActions(nil, Dependencies{})

	err := a.validate()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "the reversible static migration is missing dependencies: ")
	for _, name := range []string{"Input.Route", "Gather", "ReadyToUnfence", "SourceLink.Client", "TargetLink.Client", "GatewayService"} {
		assert.Contains(t, err.Error(), name)
	}

	require.NoError(t, newActions(newWorld(), &gatewaytest.Fake{}).validate())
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
