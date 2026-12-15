package s2d

import (
	"context"
	"testing"

	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInitialize_CopiesTheConversionArtifactsOntoConfig(t *testing.T) {
	a := gatewayActions(&mockGatewayService{})
	config := &migrun.MigrationConfig{Topics: []string{"stale"}, MigrateTopics: []string{"stale"}, AwaitStopped: []string{"stale"}}
	res := convertResult(t)
	res.PlanBaseline = 9

	require.NoError(t, a.Initialize(context.Background(), config, res))

	assert.Equal(t, res.Route, config.Route)
	assert.Equal(t, res.GatewayYAML, config.GatewayYAML)
	assert.Equal(t, res.SwitchoverYAML, config.SwitchoverYAML)
	assert.Equal(t, res.RestoreRouteYAML, config.RestoreRouteYAML)
	assert.Equal(t, int64(9), config.PlanBaseline)
	assert.Equal(t, int64(9), a.target(config).PlanBaseline, "the gateway target carries the plan's baseline")
	assert.Nil(t, config.Topics, "a conversion promotes no topics")
	assert.Nil(t, config.MigrateTopics)
	assert.Nil(t, config.AwaitStopped)
}

func TestInitialize_RejectsWrongModeAndMissingArtifacts(t *testing.T) {
	t.Run("no result", func(t *testing.T) {
		err := gatewayActions(&mockGatewayService{}).Initialize(context.Background(), &migrun.MigrationConfig{}, nil)
		require.Error(t, err)
	})
	t.Run("refused", func(t *testing.T) {
		config := &migrun.MigrationConfig{}
		res := &migplan.Result{Mode: reconcile.ModeConvertToDynamic, Refused: true, Reasons: []string{"R4: the route is not static on the source"}}

		err := gatewayActions(&mockGatewayService{}).Initialize(context.Background(), config, res)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "R4: the route is not static on the source")
		assert.Empty(t, config.SwitchoverYAML, "config is left alone")
	})
	for _, mode := range []reconcile.PlanMode{reconcile.ModeConvertToStatic, reconcile.ModeDynamic, reconcile.ModeStatic} {
		t.Run("mode "+string(mode), func(t *testing.T) {
			res := convertResult(t)
			res.Mode = mode

			err := gatewayActions(&mockGatewayService{}).Initialize(context.Background(), &migrun.MigrationConfig{}, res)

			require.Error(t, err)
			assert.Contains(t, err.Error(), `"`+string(mode)+`"`)
		})
	}
	for name, edit := range map[string]func(*migplan.Result){
		"route name": func(r *migplan.Result) { r.Route = "" },
		"gateway CR": func(r *migplan.Result) { r.GatewayYAML = "" },
		"switch":     func(r *migplan.Result) { r.SwitchoverYAML = "" },
		"restore":    func(r *migplan.Result) { r.RestoreRouteYAML = "" },
	} {
		t.Run("missing "+name, func(t *testing.T) {
			res := convertResult(t)
			edit(res)
			config := &migrun.MigrationConfig{}

			err := gatewayActions(&mockGatewayService{}).Initialize(context.Background(), config, res)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "without its "+name+" artifact")
			assert.Empty(t, config.Route, "config is left alone")
		})
	}
}
