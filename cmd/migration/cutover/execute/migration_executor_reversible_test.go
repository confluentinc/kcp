package execute

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/confluentinc/kcp/internal/manifest"
	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/gateway/gatewaytest"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/confluentinc/kcp/internal/services/migration/rs"
	"github.com/fatih/color"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// This file drives the reversible branch of `execute` with a hand-built *migplan.Result (a real
// migplan.Reconcile cannot succeed in this process), a gateway fake whose generation moves with each patch,
// and both copies of the link as fakes behind executorDependencies.reversible.

var reversibleTopics = []string{"rev.a", "rev.b", "rev.c"}

const reversibleGatewayYAML = `apiVersion: platform.confluent.io/v1beta1
kind: Gateway
metadata:
  name: gateway-initial
spec:
  routes:
    - name: migration-route
      endpoint: gateway:9595
      streamingDomain:
        name: cp
        bootstrapServerId: SASL_PLAIN
`

// reversiblePlanResult is a feasible reversible plan at gateway generation 7: the route is bound to cp (the
// source) and every topic is reversed onto cc (the target), with nothing reversed yet.
func reversiblePlanResult() *migplan.Result {
	return &migplan.Result{
		Route:             "migration-route",
		Mode:              reconcile.ModeReversibleStatic,
		GatewayYAML:       reversibleGatewayYAML,
		PlanBaseline:      7,
		FenceYAML:         "fence:\n  scope: ALL\n  errorCode: BROKER_NOT_AVAILABLE\n",
		SwitchoverYAML:    "route:\n  name: migration-route\n  endpoint: gateway:9595\n  streamingDomain:\n    name: cc\n    bootstrapServerId: SASL_PLAIN\n",
		RollbackFenceYAML: "route:\n  name: migration-route\n  endpoint: gateway:9595\n  streamingDomain:\n    name: cp\n    bootstrapServerId: SASL_PLAIN\n",
		RollbackAllowed:   true,
		MigrateTopics:     append([]string(nil), reversibleTopics...),
		Reversal: &reconcile.Reversal{
			Sides: reconcile.Sides{
				Writable:       reconcile.SideTarget,
				Mirror:         reconcile.SideSource,
				WritableDomain: "cc",
				MirrorDomain:   "cp",
				Bound:          reconcile.SideSource,
				Moving:         true,
			},
			ReverseOn: reconcile.SideTarget,
			Reverse:   append([]string(nil), reversibleTopics...),
		},
	}
}

// reversibleLink is one copy of the link. Every mirror it lists has lag; onList, when set, runs before each
// listing with the number of listings so far.
type reversibleLink struct {
	mu       sync.Mutex
	lag      int
	onList   func(n int)
	lists    int
	reverses [][]string
}

func (l *reversibleLink) ListMirrorTopics(_ context.Context, cfg clusterlink.Config) ([]clusterlink.MirrorTopic, error) {
	l.mu.Lock()
	l.lists++
	n, onList := l.lists, l.onList
	l.mu.Unlock()
	if onList != nil {
		onList(n)
	}
	out := make([]clusterlink.MirrorTopic, 0, len(cfg.Topics))
	for _, t := range cfg.Topics {
		out = append(out, clusterlink.MirrorTopic{
			MirrorTopicName: t,
			SourceTopicName: t,
			MirrorStatus:    clusterlink.MirrorStatusActive,
			MirrorLags:      []clusterlink.MirrorLag{{Partition: 0, Lag: l.lag}},
		})
	}
	return out, nil
}

// ReverseAndStartMirrorTopics accepts every topic. Only the requests that reverse are recorded, not the
// validate-only one verify_fence sends.
func (l *reversibleLink) ReverseAndStartMirrorTopics(_ context.Context, _ clusterlink.Config, topics []string, opts ...clusterlink.ReverseOption) (*clusterlink.ReverseMirrorTopicsResponse, error) {
	var o clusterlink.ReverseOptions
	for _, opt := range opts {
		opt(&o)
	}
	if !o.ValidateOnly {
		l.mu.Lock()
		l.reverses = append(l.reverses, append([]string(nil), topics...))
		l.mu.Unlock()
	}
	entries := make([]map[string]any, 0, len(topics))
	for _, t := range topics {
		entries = append(entries, map[string]any{"mirror_topic_name": t})
	}
	body, err := json.Marshal(map[string]any{"data": entries})
	if err != nil {
		return nil, err
	}
	var resp clusterlink.ReverseMirrorTopicsResponse
	return &resp, json.Unmarshal(body, &resp)
}

func (l *reversibleLink) reversed() [][]string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([][]string(nil), l.reverses...)
}

// reversibleWorld is the reversible branch's services over two fake link copies, every check passing, and
// the gather after the fence finding the same run at the generation the fence left.
type reversibleWorld struct {
	source, target *reversibleLink
	builds         int
	closes         int
	// gatherErr, when set, fails the gather after the fence.
	gatherErr error
}

func newReversibleWorld() *reversibleWorld {
	return &reversibleWorld{source: &reversibleLink{}, target: &reversibleLink{}}
}

func (w *reversibleWorld) services(g *manifest.GatewayMigration, _ *gateway.K8sService) (reversibleServices, error) {
	w.builds++
	in, err := migplan.BuildReversibleInput(g)
	if err != nil {
		return reversibleServices{}, err
	}
	fresh := *reversiblePlanResult().Reversal
	fresh.Sides.Fenced = true
	ready := func(context.Context, reconcile.Side, []string) (reconcile.Report, error) {
		return reconcile.Report{}, nil
	}
	link := func(c *reversibleLink, clusterID string) rs.LinkCopy {
		return rs.LinkCopy{Client: c, Config: clusterlink.Config{RestEndpoint: "http://" + clusterID, ClusterID: clusterID, LinkName: in.LinkName}}
	}
	return reversibleServices{
		deps: rs.Dependencies{
			Input: in,
			Gather: func(context.Context) (*reconcile.Plan, error) {
				if w.gatherErr != nil {
					return nil, w.gatherErr
				}
				r := fresh
				return &reconcile.Plan{GatewayGeneration: 8, Mode: reconcile.ModeReversibleStatic, Reversal: &r}, nil
			},
			ReadyToUnfence: ready,
			BatchSettled:   ready,
			SourceLink:     link(w.source, in.SourceClusterID),
			TargetLink:     link(w.target, in.TargetClusterID),
			Out:            io.Discard,
		},
		close: func() error {
			w.closes++
			return nil
		},
	}, nil
}

// generationGateway is a gateway fake at generation 7 where each patch lands and moves the generation on by
// one, so the run's own writes never look like someone else's.
func generationGateway() *gatewaytest.Fake {
	var mu sync.Mutex
	generation := int64(7)
	return &gatewaytest.Fake{
		GetGatewayGenerationFn: func(context.Context, string, string) (int64, error) {
			mu.Lock()
			defer mu.Unlock()
			return generation, nil
		},
		PatchRouteGenFn: func(_ context.Context, _, _ string, _ gateway.RoutePatch, configID string, _ int64) (gateway.PatchResult, error) {
			mu.Lock()
			defer mu.Unlock()
			generation++
			return gateway.PatchResult{ConfigID: configID, Generation: generation}, nil
		},
	}
}

func reversibleDeps(w *reversibleWorld) executorDependencies {
	d := stubDeps(generationGateway(), nil)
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

// runReversibleBranchFor drives runReversibleBranch for g with reversiblePlanResult standing in for the live
// reconcile.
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
	captureStdout(t, func() { err = runReversibleBranch(cmd, g, &config, reversiblePlanResult(), deps) })
	return out.String(), err
}

func TestExecute_ReversibleStaticRealRunReachesTheBranch(t *testing.T) {
	t.Run("the command no longer refuses a real run", func(t *testing.T) {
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
		var called int
		deps.gateway = func(*manifest.GatewayMigration) (gateway.TransitionClient, error) { return generationGateway(), nil }
		deps.reversible = func(*manifest.GatewayMigration, *gateway.K8sService) (reversibleServices, error) {
			called++
			return reversibleServices{}, errors.New("stub reached")
		}
		cmd := &cobra.Command{}
		var out strings.Builder
		cmd.SetOut(&out)

		err := executePlan(cmd, loadReversible(t), &migrun.MigrationConfig{MigrationId: "cp-to-cc"}, reversiblePlanResult(), deps)

		require.EqualError(t, err, "failed to build reversible-migration services: stub reached")
		assert.Equal(t, 1, called)
		assert.NotContains(t, out.String(), "completed")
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
	gw := generationGateway()
	var mu sync.Mutex
	var patches []gateway.RoutePatch
	patch := gw.PatchRouteGenFn
	gw.PatchRouteGenFn = func(ctx context.Context, ns, name string, rp gateway.RoutePatch, configID string, expected int64) (gateway.PatchResult, error) {
		mu.Lock()
		patches = append(patches, rp)
		mu.Unlock()
		return patch(ctx, ns, name, rp, configID, expected)
	}
	deps := stubDeps(gw, nil)
	deps.reversible = w.services

	out, err := runReversibleBranchFor(t, context.Background(), loadReversible(t), deps)

	require.NoError(t, err)
	assert.Contains(t, out, "Migration completed: cp-to-cc")
	assert.Equal(t, 1, w.builds)
	assert.Equal(t, 1, w.closes, "the services are closed once the run ends")
	require.Len(t, patches, 2, "a fence, then the switch")
	assert.Equal(t, "fence", patches[0].Field)
	assert.Empty(t, patches[1].Field, "the switch replaces the whole route")
	route, ok := patches[1].Value.(map[string]any)
	require.True(t, ok, "the switch patch is a route: %T", patches[1].Value)
	domain, ok := route["streamingDomain"].(map[string]any)
	require.True(t, ok, "the switched route names a streaming domain: %v", route)
	assert.Equal(t, "cc", domain["name"])
	assert.Equal(t, [][]string{reversibleTopics}, w.target.reversed(), "the target copy reverses the topics")
	assert.Empty(t, w.source.reversed(), "nothing is reversed on the bound side's copy")
}

func TestRunReversibleBranch_WiresPolicy(t *testing.T) {
	t.Run("reverseBatchSize defaults to every topic in one request", func(t *testing.T) {
		w := newReversibleWorld()

		_, err := runReversibleBranchFor(t, context.Background(), loadReversible(t), reversibleDeps(w))

		require.NoError(t, err)
		assert.Equal(t, [][]string{reversibleTopics}, w.target.reversed())
	})
	t.Run("--reverse-batch-size 2", func(t *testing.T) {
		cmd := NewMigrationExecuteCmd()
		require.NoError(t, cmd.Flags().Parse([]string{"--migration-yaml", "x", "--reverse-batch-size", "2"}))
		g := loadReversible(t)
		require.NoError(t, applyPolicyOverrides(cmd, g))
		w := newReversibleWorld()

		_, err := runReversibleBranchFor(t, context.Background(), g, reversibleDeps(w))

		require.NoError(t, err)
		assert.Equal(t, [][]string{{"rev.a", "rev.b"}, {"rev.c"}}, w.target.reversed())
	})
	t.Run("lagThreshold from the manifest", func(t *testing.T) {
		g := loadReversible(t)
		g.Spec.ReversibleStaticMigration.Policies.LagThreshold = 5
		w := newReversibleWorld()
		w.target.lag = 5
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// A threshold that did not reach the lag wait would keep it polling; the second listing ends the run.
		w.target.onList = func(n int) {
			if n > 1 {
				cancel()
			}
		}

		_, err := runReversibleBranchFor(t, ctx, g, reversibleDeps(w))

		require.NoError(t, err, "lag 5 is within a lagThreshold of 5, so the first poll passes")
		assert.Equal(t, [][]string{reversibleTopics}, w.target.reversed())
	})
}

func TestRunReversibleBranch_BuildErrorNamesTheReversibleServices(t *testing.T) {
	deps := stubDeps(generationGateway(), nil)
	deps.reversible = func(*manifest.GatewayMigration, *gateway.K8sService) (reversibleServices, error) {
		return reversibleServices{}, errors.New("boom")
	}

	_, err := runReversibleBranchFor(t, context.Background(), loadReversible(t), deps)

	require.EqualError(t, err, "failed to build reversible-migration services: boom")
}

func TestRunReversibleBranch_FailedRunClosesTheServicesOnce(t *testing.T) {
	w := newReversibleWorld()
	w.gatherErr = errors.New("gather failed")

	_, err := runReversibleBranchFor(t, context.Background(), loadReversible(t), reversibleDeps(w))

	require.Error(t, err)
	assert.Equal(t, 1, w.closes)
}

type countingCloser struct{ closes int }

func (c *countingCloser) Close() error {
	c.closes++
	return nil
}

func TestBuildReversibleServices_ClosesWhatItOpened(t *testing.T) {
	g := loadGateway(t, reversibleManifest(t))
	providers := func(c *countingCloser, err error) func(*manifest.GatewayMigration) (migplan.ReversibleProviders, io.Closer, error) {
		return func(*manifest.GatewayMigration) (migplan.ReversibleProviders, io.Closer, error) {
			if err != nil {
				return migplan.ReversibleProviders{}, nil, err
			}
			return migplan.ReversibleProviders{}, c, nil
		}
	}
	withOpts := func(f func(*manifest.GatewayMigration) (migplan.ReversibleProviders, io.Closer, error)) func(*manifest.GatewayMigration, *gateway.K8sService) (migplan.ReversibleProviders, io.Closer, error) {
		return func(g *manifest.GatewayMigration, _ *gateway.K8sService) (migplan.ReversibleProviders, io.Closer, error) {
			return f(g)
		}
	}

	t.Run("close closes both providers", func(t *testing.T) {
		full, unfence := &countingCloser{}, &countingCloser{}
		b := reversibleProviderBuilders{full: withOpts(providers(full, nil)), unfence: providers(unfence, nil)}

		svc, err := b.services(g, nil)
		require.NoError(t, err)
		assert.Zero(t, full.closes+unfence.closes, "nothing is closed before the run ends")
		require.NoError(t, svc.close())

		assert.Equal(t, 1, full.closes)
		assert.Equal(t, 1, unfence.closes)
		assert.Empty(t, missingDeps(svc.deps))
	})
	t.Run("a failed unfence build closes the full providers", func(t *testing.T) {
		full := &countingCloser{}
		b := reversibleProviderBuilders{full: withOpts(providers(full, nil)), unfence: providers(nil, errors.New("dial"))}

		_, err := b.services(g, nil)

		require.ErrorContains(t, err, "dial")
		assert.Equal(t, 1, full.closes)
	})
	t.Run("a failed full build opens nothing else", func(t *testing.T) {
		b := reversibleProviderBuilders{
			full: withOpts(providers(nil, errors.New("dial"))),
			unfence: func(*manifest.GatewayMigration) (migplan.ReversibleProviders, io.Closer, error) {
				t.Fatal("unfence providers built after the full build failed")
				return migplan.ReversibleProviders{}, nil, nil
			},
		}

		_, err := b.services(g, nil)

		require.ErrorContains(t, err, "dial")
	})
}

// bindingReads records which provider set each read went to.
type bindingReads struct{ sets []string }

func (r *bindingReads) read(set string) { r.sets = append(r.sets, set) }

func (r *bindingReads) take() []string {
	out := r.sets
	r.sets = nil
	return out
}

type bindingGateway struct {
	set   string
	reads *bindingReads
}

func (b bindingGateway) Load(context.Context) (*reconcile.GatewayConfig, error) {
	b.reads.read(b.set)
	return nil, errors.New("gateway read")
}

type bindingTopics struct {
	set   string
	reads *bindingReads
}

func (b bindingTopics) ListTopics(context.Context) ([]string, error) {
	b.reads.read(b.set)
	return []string{"rev.a"}, nil
}

func (b bindingTopics) ClusterID(context.Context) (string, error) {
	b.reads.read(b.set)
	return "", nil
}

type bindingLinkCopy struct {
	set   string
	reads *bindingReads
	copy  reconcile.LinkCopy
}

func (b bindingLinkCopy) LinkCopy(context.Context) (reconcile.LinkCopy, error) {
	b.reads.read(b.set)
	return b.copy, nil
}

// bindingProviders is a provider set named set. rev.a is settled writable on the target, and the target copy also
// mirrors rev.b: settled for a check of rev.a alone, but a link mirror outside the selection.
func bindingProviders(set string, reads *bindingReads) migplan.ReversibleProviders {
	return migplan.ReversibleProviders{
		Gateway: bindingGateway{set, reads},
		Source:  bindingTopics{set, reads},
		Target:  bindingTopics{set, reads},
		SourceLink: bindingLinkCopy{set, reads, reconcile.LinkCopy{
			Found: true,
			Rows:  map[string]reconcile.MirrorRow{"rev.a": {Status: reconcile.RowActive}},
		}},
		TargetLink: bindingLinkCopy{set, reads, reconcile.LinkCopy{
			Found: true,
			Rows:  map[string]reconcile.MirrorRow{"rev.b": {Status: reconcile.RowActive}},
		}},
	}
}

func bindingBuilders(reads *bindingReads, fullGW **gateway.K8sService) reversibleProviderBuilders {
	return reversibleProviderBuilders{
		full: func(_ *manifest.GatewayMigration, gw *gateway.K8sService) (migplan.ReversibleProviders, io.Closer, error) {
			if fullGW != nil {
				*fullGW = gw
			}
			return bindingProviders("full", reads), &countingCloser{}, nil
		},
		unfence: func(*manifest.GatewayMigration) (migplan.ReversibleProviders, io.Closer, error) {
			return bindingProviders("unfence", reads), &countingCloser{}, nil
		},
	}
}

func onlySet(t *testing.T, want string, got []string) {
	t.Helper()
	require.NotEmpty(t, got, "no read reached a provider set")
	for _, s := range got {
		assert.Equal(t, want, s)
	}
}

func TestBuildReversibleServices_Wiring(t *testing.T) {
	g := loadGateway(t, reversibleManifest(t))

	t.Run("each link copy addresses its own side", func(t *testing.T) {
		svc, err := bindingBuilders(&bindingReads{}, nil).services(g, nil)
		require.NoError(t, err)

		src := svc.deps.Link(reconcile.SideSource).Config
		assert.Equal(t, "http://localhost:18190", src.RestEndpoint)
		assert.Equal(t, "src-cluster", src.ClusterID)
		assert.Equal(t, "rev-link", src.LinkName)
		tgt := svc.deps.Link(reconcile.SideTarget).Config
		assert.Equal(t, "http://localhost:28190", tgt.RestEndpoint)
		assert.Equal(t, "tgt-cluster", tgt.ClusterID)
		assert.Equal(t, "rev-link", tgt.LinkName)
	})
	t.Run("the re-gather reads the full providers, the unfence checks the unfence providers", func(t *testing.T) {
		reads := &bindingReads{}
		svc, err := bindingBuilders(reads, nil).services(g, nil)
		require.NoError(t, err)
		ctx := context.Background()
		selected := []string{"rev.a"}

		_, err = svc.deps.Gather(ctx)
		require.ErrorContains(t, err, "gateway read")
		onlySet(t, "full", reads.take())

		ready, err := svc.deps.ReadyToUnfence(ctx, reconcile.SideTarget, selected)
		require.NoError(t, err)
		onlySet(t, "unfence", reads.take())
		assert.True(t, ready.Refused(), "ReadyToUnfence refuses the mirror of rev.b outside the selection")

		settled, err := svc.deps.BatchSettled(ctx, reconcile.SideTarget, selected)
		require.NoError(t, err)
		onlySet(t, "unfence", reads.take())
		assert.False(t, settled.Refused(), "BatchSettled judges only the selected topics: %+v", settled.Preconditions)
	})
	t.Run("the full providers get the run's gateway service", func(t *testing.T) {
		gw := gateway.NewK8sService("")
		var got *gateway.K8sService

		_, err := bindingBuilders(&bindingReads{}, &got).services(g, gw)

		require.NoError(t, err)
		assert.Same(t, gw, got)
	})
}

// The reversible branch hands its services the gateway service the run shares with the plan read.
func TestRunReversibleBranch_SharesTheRunsGatewayService(t *testing.T) {
	g := loadReversible(t)
	var built, got *gateway.K8sService
	deps := stubDeps(generationGateway(), nil)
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

func TestBuildReversibleServices_RefusesAnotherMigrationType(t *testing.T) {
	_, err := buildReversibleServices(loadGateway(t, newFixture(t, nil).manifestPath), nil)

	require.ErrorContains(t, err, "not a reversible static migration")
}

// missingDeps names the dependencies left unset, as the state machine's own check would.
func missingDeps(d rs.Dependencies) []string {
	var missing []string
	if d.Gather == nil {
		missing = append(missing, "Gather")
	}
	if d.ReadyToUnfence == nil {
		missing = append(missing, "ReadyToUnfence")
	}
	if d.BatchSettled == nil {
		missing = append(missing, "BatchSettled")
	}
	for name, l := range map[string]rs.LinkCopy{"SourceLink": d.SourceLink, "TargetLink": d.TargetLink} {
		if l.Client == nil || l.Config.RestEndpoint == "" || l.Config.ClusterID == "" || l.Config.LinkName == "" {
			missing = append(missing, name)
		}
	}
	if d.Input.Route == "" {
		missing = append(missing, "Input")
	}
	return missing
}
