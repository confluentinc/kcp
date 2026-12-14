package execute

import (
	"fmt"

	"github.com/confluentinc/kcp/internal/manifest"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/confluentinc/kcp/internal/services/migration/rs"
	"github.com/confluentinc/kcp/internal/tracing"
	"github.com/spf13/cobra"
)

// reversibleServices is everything a reversible static migration drives its state machine with besides the
// gateway service, which comes from executorDependencies.gateway like every branch's. close releases every
// client the services hold.
type reversibleServices struct {
	deps  rs.Dependencies
	close func() error
}

// reversibleServicesFunc builds a reversible static migration's services from the manifest.
type reversibleServicesFunc func(g *manifest.GatewayMigration, gw *gateway.K8sService) (reversibleServices, error)

// runReversibleBranch skips buildExecutorServices: the reversible machine reads and writes both copies of the
// link itself, and its offset copy builds its own consumer-group legs (buildReversibleServices).
func runReversibleBranch(
	cmd *cobra.Command,
	g *manifest.GatewayMigration,
	config *migrun.MigrationConfig,
	reconcileResult *migplan.Result,
	deps executorDependencies,
) error {
	ctx := commandContext(cmd)
	policy := g.Spec.ReversibleStaticMigration.Policies

	if deps.reversible == nil {
		return fmt.Errorf("no reversible-migration services are configured for this command")
	}
	_, buildSpan := tracing.Start(ctx, tracerName, "migration.build_services")
	gatewayService, err := deps.gateway(g)
	if err != nil {
		tracing.End(buildSpan, err)
		return fmt.Errorf("failed to build gateway service: %w", err)
	}
	svc, err := deps.reversible(g, deps.sharedK8s)
	tracing.End(buildSpan, err)
	if err != nil {
		return fmt.Errorf("failed to build reversible-migration services: %w", err)
	}
	defer func() { _ = svc.close() }()
	svc.deps.Out = cmd.OutOrStdout()

	actions := rs.NewRSActions(newGatewayTransitioner(gatewayService, policy.RolloutTimeout, policy.HotReloadTimeout, policy.GatewayConfigPort), svc.deps)

	orchestrator := rs.NewRSOrchestrator(config, actions)
	if err := orchestrator.Execute(ctx, reconcileResult, rs.Policy{
		LagThreshold:                    policy.LagThreshold,
		ConsumerOffsetSyncDrainDuration: policy.ConsumerOffsetSyncDrainDuration,
	}); err != nil {
		return fmt.Errorf("failed to execute migration: %w", err)
	}

	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Migration completed: %s\n", config.MigrationId)
	return nil
}
