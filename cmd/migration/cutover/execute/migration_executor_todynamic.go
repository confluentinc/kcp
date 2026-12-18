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

// runToDynamicBranch runs the static-to-dynamic route conversion. It skips buildExecutorServices and the d2s
// conversion services. In source mode (the plan moves no consumer group) it builds only the gateway service: the
// conversion reads no topics, offsets or cluster link. In destination mode (reconcileResult.GroupsMove) it also
// builds the group-sync services (deps.groupSync) that verify_fence and sync_offsets run over.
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
	if err != nil {
		tracing.End(buildSpan, err)
		return fmt.Errorf("failed to build gateway service: %w", err)
	}
	var opts []s2d.Option
	if reconcileResult.GroupsMove {
		opt, closeFn, err := buildToDynamicGroupSync(cmd, g, deps)
		tracing.End(buildSpan, err)
		if err != nil {
			return fmt.Errorf("failed to build the route conversion's group-sync services: %w", err)
		}
		defer func() { _ = closeFn() }()
		opts = append(opts, opt)
	} else {
		tracing.End(buildSpan, nil)
	}

	actions := s2d.NewS2DActions(newGatewayTransitioner(gatewayService, policy.RolloutTimeout, policy.HotReloadTimeout, policy.GatewayConfigPort), opts...)
	if err := s2d.NewS2DOrchestrator(config, actions).Execute(ctx, reconcileResult); err != nil {
		return fmt.Errorf("failed to execute route conversion: %w", err)
	}

	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Route conversion completed: %s\n", config.MigrationId)
	return nil
}

// buildToDynamicGroupSync builds a destination-mode conversion's group-sync services through deps.groupSync over
// the run's shared gateway service, and returns the s2d option that wires them with the manifest's policies, and
// the close function the caller defers.
func buildToDynamicGroupSync(cmd *cobra.Command, g *manifest.GatewayMigration, deps executorDependencies) (s2d.Option, func() error, error) {
	if deps.groupSync == nil {
		return nil, nil, fmt.Errorf("no group-sync services are configured for this command")
	}
	gs, err := deps.groupSync(g, deps.convertOver)
	if err != nil {
		return nil, nil, err
	}
	d, err := toDynamicDependencies(g, gs)
	if err != nil {
		_ = gs.close()
		return nil, nil, err
	}
	d.Out = cmd.OutOrStdout()
	policy := g.Spec.StaticToDynamicConversion.Policies
	return s2d.WithGroupSync(d, s2d.Policy{
		DetectUnroutedCommitsDuration: policy.DetectUnroutedCommitsDuration,
		Workers:                       policy.EffectiveOffsetSyncConcurrency(),
	}), gs.close, nil
}

// toDynamicDependencies is a destination-mode conversion's s2d Dependencies over the shared group-sync services
// gs. Input is the reconcile input migplan builds for g, as the d2s builder's is: it carries spec.route, the
// declared coordination and spec.target.clusterId, so verify_fence's post-fence cluster-identity re-check runs
// against the manifest's target.
func toDynamicDependencies(g *manifest.GatewayMigration, gs groupSyncServices) (s2d.Dependencies, error) {
	in, err := migplan.BuildReconcileInput(g)
	if err != nil {
		return s2d.Dependencies{}, err
	}
	return s2d.Dependencies{
		Input:             in,
		Gather:            gs.gather,
		SourceGroups:      gs.deps.SourceGroups,
		DestinationGroups: gs.deps.DestinationGroups,
		Fetchers:          gs.deps.Fetchers,
		Wait:              gs.deps.Wait,
		DestinationTopics: gs.deps.DestinationTopics,
		HighWaterMarks:    gs.deps.HighWaterMarks,
		Committers:        gs.deps.Committers,
	}, nil
}
