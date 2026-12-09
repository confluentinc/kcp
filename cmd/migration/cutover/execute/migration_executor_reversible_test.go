package execute

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/confluentinc/kcp/internal/manifest"
	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/groupoffsets"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/confluentinc/kcp/internal/services/migration/rs"
	"github.com/confluentinc/kcp/internal/services/migration/rs/rstest"
	"github.com/fatih/color"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// This file drives the reversible branch of `execute` with rstest.Plan standing in for the live reconcile (a real
// migplan.Reconcile cannot succeed in this process) and both copies of the link as fakes behind
// executorDependencies.reversible.

var reversibleTopics = []string{"rev.a", "rev.b", "rev.c"}

func reversiblePlan() *migplan.Result { return rstest.Plan(reversibleTopics...) }

// reversibleWorld is the reversible branch's services: both copies of the link reporting every mirror at lag,
// every check passing, and the re-gather behind the fence returning fresh.
type reversibleWorld struct {
	source, target *rstest.Link
	lag            int
	fresh          *reconcile.Plan
	builds, closes int
	// sourceGroups replaces noGroupSide on the source when set.
	sourceGroups *rs.GroupSide
}

func newReversibleWorld() *reversibleWorld {
	w := &reversibleWorld{fresh: rstest.Fresh(reversiblePlan())}
	atLag := func(_ context.Context, cfg clusterlink.Config) ([]clusterlink.MirrorTopic, error) {
		return rstest.MirrorsWithLag(w.lag, cfg.Topics...), nil
	}
	w.source = &rstest.Link{Side: reconcile.SideSource, List: atLag}
	w.target = &rstest.Link{Side: reconcile.SideTarget, List: atLag}
	return w
}

func (w *reversibleWorld) services(g *manifest.GatewayMigration, _ *gateway.K8sService) (reversibleServices, error) {
	w.builds++
	in, err := migplan.BuildReversibleInput(g)
	if err != nil {
		return reversibleServices{}, err
	}
	link := func(l *rstest.Link, clusterID string) rs.LinkCopy {
		return rs.LinkCopy{Client: l, Config: clusterlink.Config{RestEndpoint: "http://" + clusterID, ClusterID: clusterID, LinkName: in.LinkName}}
	}
	sourceGroups := noGroupSide()
	if w.sourceGroups != nil {
		sourceGroups = *w.sourceGroups
	}
	return reversibleServices{
		deps: rs.Dependencies{
			Input:  in,
			Gather: func(context.Context) (*reconcile.Plan, error) { return w.fresh, nil },
			ReadyToUnfence: func(context.Context, reconcile.Side, []string) (reconcile.Report, error) {
				return reconcile.Report{}, nil
			},
			Settled: func(context.Context, reconcile.Side, []string) (reconcile.Report, []string, error) {
				return reconcile.Report{}, nil, nil
			},
			MirrorsActive: func(context.Context, reconcile.Side, []string) (reconcile.Report, []string, error) {
				return reconcile.Report{}, nil, nil
			},
			SourceLink:   link(w.source, in.SourceClusterID),
			TargetLink:   link(w.target, in.TargetClusterID),
			SourceGroups: sourceGroups,
			TargetGroups: noGroupSide(),
		},
		close: func() error {
			w.closes++
			return nil
		},
	}, nil
}

var errNoGroupInScope = errors.New("no consumer group is in scope")

// noGroupSide is a cluster's consumer groups that copy_offsets never reaches: the fresh plan names no in-scope group.
func noGroupSide() rs.GroupSide {
	return rs.GroupSide{
		Fetchers:       func() (groupoffsets.GroupOffsetFetcher, func(), error) { return nil, nil, errNoGroupInScope },
		Committers:     func() (groupoffsets.GroupCommitter, func(), error) { return nil, nil, errNoGroupInScope },
		Topics:         func(context.Context) ([]string, error) { return nil, errNoGroupInScope },
		HighWaterMarks: noMarks{},
	}
}

type noMarks struct{}

func (noMarks) GetMany(context.Context, []string) (map[string]map[int32]int64, error) {
	return nil, errNoGroupInScope
}

func (w *reversibleWorld) deps() executorDependencies {
	d := stubDeps(rstest.Gateway(nil, 7), nil)
	d.reversible = w.services
	return d
}

// loadReversible is reversibleManifest loaded, selecting reversibleTopics.
func loadReversible(t *testing.T) *manifest.GatewayMigration {
	t.Helper()
	g := loadGateway(t, reversibleManifest(t))
	topics := append([]string(nil), reversibleTopics...)
	g.Spec.ReversibleStaticMigration.TopicGroup = []manifest.TopicGroupEntry{{Topics: &topics}}
	return g
}

// runReversibleBranchFor drives runReversibleBranch for g with reversiblePlan as the reconcile result, and returns
// what the command printed.
func runReversibleBranchFor(t *testing.T, ctx context.Context, g *manifest.GatewayMigration, deps executorDependencies) (string, error) {
	t.Helper()
	noColor := color.NoColor
	color.NoColor = true
	t.Cleanup(func() { color.NoColor = noColor })
	config := buildFreshMigrationConfig(g, g.Metadata.Name)
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetContext(ctx)
	var err error
	captureStdout(t, func() { err = runReversibleBranch(cmd, g, &config, reversiblePlan(), deps) })
	return out.String(), err
}

func TestExecute_ReversibleStaticRealRunReachesTheBranch(t *testing.T) {
	t.Run("the command goes on to the live reconcile", func(t *testing.T) {
		t.Setenv("HOME", "")
		t.Setenv("KUBERNETES_SERVICE_HOST", "")
		path := reversibleManifest(t)
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, []byte(strings.Replace(string(raw), "    cr-name: gateway-initial\n", "    cr-name: gateway-initial\n    kubeconfig: ~/kube\n", 1)), 0o600))
		deps := fatalDeps(t)
		deps.k8s = nil
		cmd := newMigrationExecuteCmd(deps)
		var out strings.Builder
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{"--migration-yaml", path})

		err = cmd.Execute()

		require.Error(t, err)
		assert.True(t, strings.HasPrefix(err.Error(), "failed to produce the reconcile plan: "), "the run goes on to the live reconcile: %v", err)
	})
	t.Run("executePlan hands a feasible plan to the reversible branch", func(t *testing.T) {
		deps := fatalDeps(t)
		called := 0
		deps.gateway = func(*manifest.GatewayMigration) (gateway.TransitionClient, error) { return rstest.Gateway(nil, 7), nil }
		deps.reversible = func(*manifest.GatewayMigration, *gateway.K8sService) (reversibleServices, error) {
			called++
			return reversibleServices{}, errors.New("stub reached")
		}
		cmd := &cobra.Command{}
		cmd.SetOut(&strings.Builder{})

		err := executePlan(cmd, loadReversible(t), &migrun.MigrationConfig{MigrationId: "cp-to-cc"}, reversiblePlan(), deps)

		require.EqualError(t, err, "failed to build reversible-migration services: stub reached")
		assert.Equal(t, 1, called)
	})
}

func TestExecutePlan_ReversibleStaticNothingToDo(t *testing.T) {
	var out strings.Builder
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	res := &migplan.Result{Mode: reconcile.ModeReversibleStatic, NothingToDo: true}

	err := executePlan(cmd, gatewayOf(t, manifest.MigrationTypeReversibleStatic), &migrun.MigrationConfig{MigrationId: "cp-to-cc"}, res, fatalDeps(t))

	require.NoError(t, err)
	assert.Contains(t, out.String(), "Migration completed: cp-to-cc — nothing to do: no topic in it still needs migrating")
}

func TestExecute_ReversibleStatic_RunsToCompletionOnStubbedServices(t *testing.T) {
	w := newReversibleWorld()

	out, err := runReversibleBranchFor(t, context.Background(), loadReversible(t), w.deps())

	require.NoError(t, err)
	assert.Contains(t, out, "Migration completed: cp-to-cc")
	assert.Equal(t, 1, w.builds)
	assert.Equal(t, 1, w.closes, "the services are closed once the run ends")
	assert.Equal(t, [][]string{reversibleTopics}, w.target.Reversed(), "the target copy reverses the topics, in one request")
	assert.Empty(t, w.source.Reversed())
}

func TestRunReversibleBranch_AFailedRunClosesTheServicesAndRendersToTheCommand(t *testing.T) {
	w := newReversibleWorld()
	w.fresh.Reversal.Sides.Fenced = false

	out, err := runReversibleBranchFor(t, context.Background(), loadReversible(t), w.deps())

	require.ErrorIs(t, err, rs.ErrVerifyRefused)
	assert.Contains(t, out, "kcp's fence is still on the route", "the refusal is rendered to the command's output")
	assert.Equal(t, 1, w.closes)
}

func TestRunReversibleBranch_WiresLagThreshold(t *testing.T) {
	g := loadReversible(t)
	g.Spec.ReversibleStaticMigration.Policies.LagThreshold = 5
	w := newReversibleWorld()
	w.lag = 5
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// A threshold that did not reach the lag wait would keep it polling; a second listing ends the run.
	listings := 0
	atLag := w.target.List
	w.target.List = func(ctx context.Context, cfg clusterlink.Config) ([]clusterlink.MirrorTopic, error) {
		if listings++; listings > 1 {
			cancel()
		}
		return atLag(ctx, cfg)
	}

	_, err := runReversibleBranchFor(t, ctx, g, w.deps())

	require.NoError(t, err, "lag 5 is within a lagThreshold of 5, so the first poll passes")
}

type noOffsets struct{}

func (noOffsets) CommittedOffsets(context.Context, string) (groupoffsets.Offsets, error) {
	return nil, nil
}

func TestRunReversibleBranch_WiresOffsetSyncConcurrency(t *testing.T) {
	groups := []string{"g1", "g2", "g3", "g4", "g5", "g6", "g7", "g8", "g9", "g10"}
	for _, tc := range []struct {
		name        string
		concurrency int
		want        int
	}{
		{"offsetSyncConcurrency from the manifest", 3, 3},
		{"the built-in default when unset", 0, manifest.DefaultOffsetSyncConcurrency},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := loadReversible(t)
			g.Spec.ReversibleStaticMigration.Policies.OffsetSyncConcurrency = tc.concurrency
			w := newReversibleWorld()
			w.fresh.Reversal.InScopeGroups = groups
			var builds atomic.Int32
			side := noGroupSide()
			side.Fetchers = func() (groupoffsets.GroupOffsetFetcher, func(), error) {
				builds.Add(1)
				return noOffsets{}, nil, nil
			}
			w.sourceGroups = &side

			_, err := runReversibleBranchFor(t, context.Background(), g, w.deps())

			require.NoError(t, err)
			assert.Equal(t, int32(tc.want), builds.Load(), "one fetcher per worker reading the bound side's %d groups", len(groups))
		})
	}
}

func TestRunReversibleBranch_BuildErrorNamesTheReversibleServices(t *testing.T) {
	deps := stubDeps(rstest.Gateway(nil, 7), nil)
	deps.reversible = func(*manifest.GatewayMigration, *gateway.K8sService) (reversibleServices, error) {
		return reversibleServices{}, errors.New("boom")
	}

	_, err := runReversibleBranchFor(t, context.Background(), loadReversible(t), deps)

	require.EqualError(t, err, "failed to build reversible-migration services: boom")
}

// The reversible branch hands its services the gateway service the run shares with the plan read.
func TestRunReversibleBranch_SharesTheRunsGatewayService(t *testing.T) {
	g := loadReversible(t)
	var built, got *gateway.K8sService
	deps := stubDeps(rstest.Gateway(nil, 7), nil)
	deps.k8s = func(*manifest.GatewayMigration) (*gateway.K8sService, error) {
		built = gateway.NewK8sService("")
		return built, nil
	}
	deps.reversible = func(_ *manifest.GatewayMigration, gw *gateway.K8sService) (reversibleServices, error) {
		got = gw
		return reversibleServices{}, errors.New("stop")
	}
	_, shared := shareGatewayService(g, deps)

	_, err := runReversibleBranchFor(t, context.Background(), g, shared)

	require.Error(t, err)
	require.NotNil(t, built)
	assert.Same(t, built, got)
}
