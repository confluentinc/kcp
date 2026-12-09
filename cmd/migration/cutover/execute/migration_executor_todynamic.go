package execute

import (
	"fmt"

	"github.com/confluentinc/kcp/internal/manifest"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/confluentinc/kcp/internal/services/migration/s2d"
	"github.com/confluentinc/kcp/internal/tracing"
	"github.com/spf13/cobra"
)

// runToDynamicBranch runs the static-to-dynamic route conversion. It builds only the gateway service: the
// conversion reads no topics, offsets or cluster link, so it skips buildExecutorServices and the d2s
// conversion services.
func runToDynamicBranch(
	cmd *cobra.Command,
	g *manifest.GatewayMigration,
	config *migrun.MigrationConfig,
	reconcileResult *migplan.Result,
	deps executorDependencies,
) error {
	ctx := commandContext(cmd)
	policy := g.Spec.StaticToDynamicConversion.Policies

	_, buildSpan := tracing.Start(ctx, tracerName, "migration.build_services")
	gatewayService, err := deps.gateway(g)
	tracing.End(buildSpan, err)
	if err != nil {
		return fmt.Errorf("failed to build gateway service: %w", err)
	}

	actions := s2d.NewS2DActions(newGatewayTransitioner(gatewayService, policy.RolloutTimeout, policy.HotReloadTimeout, policy.GatewayConfigPort))
	if err := s2d.NewS2DOrchestrator(config, actions).Execute(ctx, reconcileResult); err != nil {
		return fmt.Errorf("failed to execute route conversion: %w", err)
	}

	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Route conversion completed: %s\n", config.MigrationId)
	return nil
}
