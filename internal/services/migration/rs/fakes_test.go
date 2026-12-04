package rs

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/gateway/gatewaytest"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
	"github.com/fatih/color"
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

// capturingReporter writes stdout and stderr lines, uncoloured, into one buffer.
func capturingReporter(t *testing.T) (*reporter, *bytes.Buffer) {
	t.Helper()
	noColor := color.NoColor
	color.NoColor = true
	t.Cleanup(func() { color.NoColor = noColor })
	var buf bytes.Buffer
	return &reporter{out: &buf, err: &buf}, &buf
}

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
// list, when set, answers ListMirrorTopics instead. reverse, when set, answers ReverseAndStartMirrorTopics;
// otherwise every topic is accepted with one clean entry each. Every call is also recorded in the world's call log.
type fakeLink struct {
	mu           sync.Mutex
	side         reconcile.Side
	record       func(string)
	lists        []listResult
	list         func(ctx context.Context, cfg clusterlink.Config) ([]clusterlink.MirrorTopic, error)
	listCalls    []clusterlink.Config
	reverse      func(ctx context.Context, topics []string, opts clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error)
	reverseCalls []reverseCall
}

func (f *fakeLink) log(entry string) {
	if f.record != nil {
		f.record(entry)
	}
}

func (f *fakeLink) ListMirrorTopics(ctx context.Context, cfg clusterlink.Config) ([]clusterlink.MirrorTopic, error) {
	f.mu.Lock()
	i := len(f.listCalls)
	f.listCalls = append(f.listCalls, cfg)
	list := f.list
	f.mu.Unlock()
	f.log("list:" + string(f.side))
	if list != nil {
		return list(ctx, cfg)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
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
	kind := "reverse"
	if o.ValidateOnly {
		kind = "validate"
	}
	f.log(kind + ":" + string(f.side) + ":" + strings.Join(topics, ","))
	if reverse != nil {
		return reverse(ctx, topics, o)
	}
	return acceptAll(topics), nil
}

// acceptAll is the answer accepting every topic: one entry per topic with no error, as the cluster sends.
func acceptAll(topics []string) *clusterlink.ReverseMirrorTopicsResponse {
	entries := make([]map[string]any, 0, len(topics))
	for _, t := range topics {
		entries = append(entries, map[string]any{"mirror_topic_name": t, "error_code": nil, "error_message": nil})
	}
	body, err := json.Marshal(map[string]any{"data": entries})
	if err != nil {
		panic(err)
	}
	var resp clusterlink.ReverseMirrorTopicsResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		panic(err)
	}
	return &resp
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

// world is everything the state machine reads and writes besides the gateway. calls is the order of every
// call into the world, and into a gateway built by recordingGateway:
//
//	gather                    Gather
//	unfence:<side>:<topics>   ReadyToUnfence onto side
//	settled:<side>:<topics>   BatchSettled onto side
//	list:<side>               ListMirrorTopics on side's copy
//	validate:<side>:<topics>  ReverseAndStartMirrorTopics with ValidateOnly on side's copy
//	reverse:<side>:<topics>   ReverseAndStartMirrorTopics on side's copy
//	verify-unchanged          the gateway generation read
//	patch:<field>             a route patch: "fence" for the fence, "route" for a whole-route replace
type world struct {
	source, target *fakeLink
	plan           *reconcile.Plan
	gatherErr      error
	gathers        int
	unfence        func(ctx context.Context, onto reconcile.Side, topics []string) (reconcile.Report, error)
	unfenceCalls   []unfenceCall
	batchSettled   func(ctx context.Context, onto reconcile.Side, topics []string) (reconcile.Report, error)
	settledCalls   []unfenceCall

	mu    sync.Mutex
	calls []string
}

type unfenceCall struct {
	onto   reconcile.Side
	topics []string
}

func newWorld() *world {
	w := &world{}
	w.source = &fakeLink{side: reconcile.SideSource, record: w.record}
	w.target = &fakeLink{side: reconcile.SideTarget, record: w.record}
	return w
}

func (w *world) record(entry string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls = append(w.calls, entry)
}

func (w *world) callLog() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.calls...)
}

// recordingGateway is a gateway fake at generation that logs each generation read and route patch into the
// world's call log. Each patch lands and moves the generation on by one, so the run's own writes never look
// like someone else's.
func (w *world) recordingGateway(generation int64) *gatewaytest.Fake {
	var mu sync.Mutex
	return &gatewaytest.Fake{
		GetGatewayGenerationFn: func(context.Context, string, string) (int64, error) {
			w.record("verify-unchanged")
			mu.Lock()
			defer mu.Unlock()
			return generation, nil
		},
		PatchRouteGenFn: func(_ context.Context, _, _ string, rp gateway.RoutePatch, configID string, _ int64) (gateway.PatchResult, error) {
			field := rp.Field
			if field == "" {
				field = "route"
			}
			w.record("patch:" + field)
			mu.Lock()
			defer mu.Unlock()
			generation++
			return gateway.PatchResult{ConfigID: configID, Generation: generation}, nil
		},
	}
}

func (w *world) deps() Dependencies {
	in := testInput()
	return Dependencies{
		Input: in,
		Gather: func(context.Context) (*reconcile.Plan, error) {
			w.record("gather")
			w.gathers++
			return w.plan, w.gatherErr
		},
		ReadyToUnfence: func(ctx context.Context, onto reconcile.Side, topics []string) (reconcile.Report, error) {
			w.record("unfence:" + string(onto) + ":" + strings.Join(topics, ","))
			w.unfenceCalls = append(w.unfenceCalls, unfenceCall{onto: onto, topics: append([]string(nil), topics...)})
			if w.unfence != nil {
				return w.unfence(ctx, onto, topics)
			}
			return reconcile.Report{}, nil
		},
		BatchSettled: func(ctx context.Context, onto reconcile.Side, topics []string) (reconcile.Report, error) {
			w.record("settled:" + string(onto) + ":" + strings.Join(topics, ","))
			w.settledCalls = append(w.settledCalls, unfenceCall{onto: onto, topics: append([]string(nil), topics...)})
			if w.batchSettled != nil {
				return w.batchSettled(ctx, onto, topics)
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
