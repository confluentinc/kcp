package rs

import (
	"context"
	"io"
	"sync"
	"time"

	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/gateway/gatewaytest"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
)

const testGatewayYAML = `apiVersion: platform.confluent.io/v1beta1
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

const (
	testFenceYAML         = "fence:\n  scope: ALL\n  errorCode: BROKER_NOT_AVAILABLE\n"
	testSwitchoverYAML    = "route:\n  name: migration-route\n  endpoint: gateway:9595\n  streamingDomain:\n    name: cc\n    bootstrapServerId: SASL_PLAIN\n"
	testRollbackFenceYAML = "route:\n  name: migration-route\n  endpoint: gateway:9595\n  streamingDomain:\n    name: cp\n    bootstrapServerId: SASL_PLAIN\n"
)

func testPolicy() Policy { return Policy{PollInterval: time.Millisecond} }

func quietReporter() *reporter { return &reporter{out: io.Discard, err: io.Discard} }

func testInput() reconcile.ReversibleInput {
	return reconcile.ReversibleInput{
		Topics:          []string{"a", "b"},
		Route:           "migration-route",
		LinkName:        "rev-link",
		SourceDomain:    "cp",
		TargetDomain:    "cc",
		WritableOn:      "cc",
		SourceClusterID: "src-id",
		TargetClusterID: "lkc-tgt",
	}
}

func testConfig() *migrun.MigrationConfig {
	return &migrun.MigrationConfig{
		MigrationId:   "rs-1",
		K8sNamespace:  "confluent",
		InitialCrName: "gateway-initial",
	}
}

// planFixture is a ready reversible plan: the route is bound to cp (source), a and b are reversed on the
// target's copy, and nothing has been reversed yet.
func planFixture() *migplan.Result {
	return &migplan.Result{
		Route:             "migration-route",
		Mode:              reconcile.ModeReversibleStatic,
		GatewayYAML:       testGatewayYAML,
		PlanBaseline:      7,
		FenceYAML:         testFenceYAML,
		SwitchoverYAML:    testSwitchoverYAML,
		RollbackFenceYAML: testRollbackFenceYAML,
		RollbackAllowed:   true,
		MigrateTopics:     []string{"a", "b"},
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
			Reverse:   []string{"a", "b"},
		},
	}
}

type listResult struct {
	mirrors []clusterlink.MirrorTopic
	err     error
}

type reverseCall struct {
	cfg    clusterlink.Config
	topics []string
	opts   clusterlink.ReverseOptions
}

// fakeLink is one copy of the link. The i-th ListMirrorTopics returns lists[i] (the last once they run out).
// reverse, when set, answers ReverseAndStartMirrorTopics; otherwise every topic is accepted.
type fakeLink struct {
	mu           sync.Mutex
	lists        []listResult
	listCalls    []clusterlink.Config
	reverse      func(ctx context.Context, topics []string, opts clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error)
	reverseCalls []reverseCall
}

func (f *fakeLink) ListMirrorTopics(_ context.Context, cfg clusterlink.Config) ([]clusterlink.MirrorTopic, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := len(f.listCalls)
	f.listCalls = append(f.listCalls, cfg)
	if len(f.lists) == 0 {
		return nil, nil
	}
	if i >= len(f.lists) {
		i = len(f.lists) - 1
	}
	return f.lists[i].mirrors, f.lists[i].err
}

func (f *fakeLink) ReverseAndStartMirrorTopics(ctx context.Context, cfg clusterlink.Config, topics []string, opts ...clusterlink.ReverseOption) (*clusterlink.ReverseMirrorTopicsResponse, error) {
	var o clusterlink.ReverseOptions
	for _, opt := range opts {
		opt(&o)
	}
	f.mu.Lock()
	f.reverseCalls = append(f.reverseCalls, reverseCall{cfg: cfg, topics: append([]string(nil), topics...), opts: o})
	reverse := f.reverse
	f.mu.Unlock()
	if reverse != nil {
		return reverse(ctx, topics, o)
	}
	return &clusterlink.ReverseMirrorTopicsResponse{}, nil
}

func (f *fakeLink) listCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.listCalls)
}

// mirrorsWithLag is one mirror row per topic, each with two partitions whose lags sum to lag.
func mirrorsWithLag(lag int, topics ...string) []clusterlink.MirrorTopic {
	out := make([]clusterlink.MirrorTopic, 0, len(topics))
	for _, t := range topics {
		out = append(out, clusterlink.MirrorTopic{
			MirrorTopicName: t,
			SourceTopicName: t,
			MirrorStatus:    clusterlink.MirrorStatusActive,
			MirrorLags:      []clusterlink.MirrorLag{{Partition: 0, Lag: lag - lag/2}, {Partition: 1, Lag: lag / 2}},
		})
	}
	return out
}

// world is everything the state machine reads and writes besides the gateway.
type world struct {
	source, target *fakeLink
	plan           *reconcile.Plan
	gatherErr      error
	gathers        int
	unfence        func(ctx context.Context, onto reconcile.Side, topics []string) (reconcile.Report, error)
	unfenceCalls   []unfenceCall
}

type unfenceCall struct {
	onto   reconcile.Side
	topics []string
}

func newWorld() *world {
	return &world{source: &fakeLink{}, target: &fakeLink{}}
}

func (w *world) deps() Dependencies {
	in := testInput()
	return Dependencies{
		Input: in,
		Gather: func(context.Context) (*reconcile.Plan, error) {
			w.gathers++
			return w.plan, w.gatherErr
		},
		ReadyToUnfence: func(ctx context.Context, onto reconcile.Side, topics []string) (reconcile.Report, error) {
			w.unfenceCalls = append(w.unfenceCalls, unfenceCall{onto: onto, topics: append([]string(nil), topics...)})
			if w.unfence != nil {
				return w.unfence(ctx, onto, topics)
			}
			return reconcile.Report{}, nil
		},
		SourceLink: LinkCopy{Client: w.source, Config: clusterlink.Config{RestEndpoint: "http://source", ClusterID: in.SourceClusterID, LinkName: in.LinkName}},
		TargetLink: LinkCopy{Client: w.target, Config: clusterlink.Config{RestEndpoint: "http://target", ClusterID: in.TargetClusterID, LinkName: in.LinkName}},
		Out:        io.Discard,
	}
}

func fakeTransitioner(gw *gatewaytest.Fake) gateway.TransitionerFactory {
	return gateway.NewTransitionerFactory(gw)
}

func newActions(w *world, gw *gatewaytest.Fake) *RSActions {
	a := NewRSActions(fakeTransitioner(gw), w.deps())
	a.reporter = quietReporter()
	return a
}
