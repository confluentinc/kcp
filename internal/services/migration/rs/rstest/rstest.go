// Package rstest holds the fakes the reversible static migration's tests share: package rs's own and the command
// layer's. It must not import rs: rs's tests are in package rs, so that would be an import cycle.
package rstest

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/gateway/gatewaytest"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
)

// CallLog is the order of every call into the fakes that share it. A nil log records nothing.
type CallLog struct {
	mu      sync.Mutex
	entries []string
}

func (l *CallLog) Record(entry string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, entry)
}

func (l *CallLog) Entries() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.entries)
}

// Filter is the log keeping only the entries with one of prefixes.
func (l *CallLog) Filter(prefixes ...string) []string {
	var out []string
	for _, e := range l.Entries() {
		if slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(e, p) }) {
			out = append(out, e)
		}
	}
	return out
}

func (l *CallLog) Reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = nil
}

// ListResult is one ListMirrorTopics answer.
type ListResult struct {
	Mirrors []clusterlink.MirrorTopic
	Err     error
}

// reverseCall is one ReverseAndStartMirrorTopics call.
type reverseCall struct {
	Config clusterlink.Config
	Topics []string
	Opts   clusterlink.ReverseOptions
}

// Link is one cluster's copy of the bidirectional link. It logs "list:<side>", "validate:<side>:<topics>" and
// "reverse:<side>:<topics>" into Log.
type Link struct {
	Side reconcile.Side
	Log  *CallLog
	// Lists answers the i-th ListMirrorTopics with Lists[i], the last once they run out. List, when set, answers
	// instead.
	Lists []ListResult
	List  func(ctx context.Context, cfg clusterlink.Config) ([]clusterlink.MirrorTopic, error)
	// Reverse answers ReverseAndStartMirrorTopics; when nil every topic is accepted.
	Reverse func(ctx context.Context, topics []string, opts clusterlink.ReverseOptions) (*clusterlink.ReverseMirrorTopicsResponse, error)

	// Configs is the copy's live link configs: ListConfigs answers from it and AlterConfigs writes to it.
	Configs map[string]string
	// StaleReads makes the next StaleReads ListConfigs after each AlterConfigs answer the configs from before it.
	StaleReads int
	// AlterErrs[i], when non-nil, fails the i-th AlterConfigs, changing nothing. Past its end, AlterErr fails every
	// AlterConfigs.
	AlterErrs []error
	AlterErr  error
	// LinkError is the copy's link_error, as GetClusterLink answers it; LinkReadErr fails GetClusterLink instead.
	LinkError   string
	LinkReadErr error

	mu        sync.Mutex
	alters    int
	lists     []clusterlink.Config
	reverses  []reverseCall
	before    map[string]string
	stale     int
	linkReads int
}

// ListConfigs logs "configs:<side>".
func (l *Link) ListConfigs(_ context.Context, _ clusterlink.Config) (map[string]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.Log.Record("configs:" + string(l.Side))
	if l.stale > 0 {
		l.stale--
		return maps.Clone(l.before), nil
	}
	return maps.Clone(l.Configs), nil
}

// AlterConfigs logs "alter:<side>:<name>=<value>" per alteration.
func (l *Link) AlterConfigs(_ context.Context, _ clusterlink.Config, alterations []clusterlink.ConfigAlteration) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, a := range alterations {
		l.Log.Record("alter:" + string(l.Side) + ":" + a.Name + "=" + a.Value)
	}
	err := l.AlterErr
	if l.alters < len(l.AlterErrs) {
		err = l.AlterErrs[l.alters]
	}
	l.alters++
	if err != nil {
		return err
	}
	l.before = maps.Clone(l.Configs)
	if l.Configs == nil {
		l.Configs = map[string]string{}
	}
	for _, a := range alterations {
		l.Configs[a.Name] = a.Value
	}
	l.stale = l.StaleReads
	return nil
}

func (l *Link) ListMirrorTopics(ctx context.Context, cfg clusterlink.Config) ([]clusterlink.MirrorTopic, error) {
	l.mu.Lock()
	i := len(l.lists)
	l.lists = append(l.lists, cfg)
	l.mu.Unlock()
	l.Log.Record("list:" + string(l.Side))
	if l.List != nil {
		return l.List(ctx, cfg)
	}
	if len(l.Lists) == 0 {
		return nil, nil
	}
	r := l.Lists[min(i, len(l.Lists)-1)]
	return r.Mirrors, r.Err
}

func (l *Link) ReverseAndStartMirrorTopics(ctx context.Context, cfg clusterlink.Config, topics []string, opts ...clusterlink.ReverseOption) (*clusterlink.ReverseMirrorTopicsResponse, error) {
	o := clusterlink.ApplyReverseOptions(opts...)
	l.mu.Lock()
	l.reverses = append(l.reverses, reverseCall{Config: cfg, Topics: slices.Clone(topics), Opts: o})
	l.mu.Unlock()
	kind := "reverse:"
	if o.ValidateOnly {
		kind = "validate:"
	}
	l.Log.Record(kind + string(l.Side) + ":" + strings.Join(topics, ","))
	if l.Reverse != nil {
		return l.Reverse(ctx, topics, o)
	}
	return AcceptAll(topics), nil
}

func (l *Link) ListCalls() []clusterlink.Config {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.lists)
}

// Reversed is the topics of each request that reverses, leaving out validate-only ones.
func (l *Link) Reversed() [][]string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out [][]string
	for _, c := range l.reverses {
		if !c.Opts.ValidateOnly {
			out = append(out, c.Topics)
		}
	}
	return out
}

// Answer is a reverse-and-start answer with one entry per topic: accepted ones clean, refused ones with their
// message.
func Answer(accepted []string, refused map[string]string) *clusterlink.ReverseMirrorTopicsResponse {
	var resp clusterlink.ReverseMirrorTopicsResponse
	n := len(accepted) + len(refused)
	// The entry type is unexported; growing the slice yields zeroed entries to fill in.
	resp.Data = slices.Grow(resp.Data, n)[:n]
	for i, t := range accepted {
		resp.Data[i].MirrorTopicName = t
	}
	i := len(accepted)
	for _, t := range slices.Sorted(maps.Keys(refused)) {
		resp.Data[i].MirrorTopicName = t
		resp.Data[i].ErrorCode = 40002
		resp.Data[i].ErrorMessage = refused[t]
		i++
	}
	return &resp
}

func AcceptAll(topics []string) *clusterlink.ReverseMirrorTopicsResponse {
	return Answer(topics, nil)
}

// MirrorsWithLag is one ACTIVE mirror row per topic, each with two partitions whose lags sum to lag.
func MirrorsWithLag(lag int, topics ...string) []clusterlink.MirrorTopic {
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

// Gateway is a gateway fake at generation where each route patch lands and moves the generation on by one, so a
// run's own writes never look like someone else's. It logs "verify-unchanged" for each generation read and
// "patch:<field>" for each route patch ("patch:route" for a whole-route replace).
func Gateway(log *CallLog, generation int64) *gatewaytest.Fake {
	var mu sync.Mutex
	return &gatewaytest.Fake{
		GetGatewayGenerationFn: func(context.Context, string, string) (int64, error) {
			log.Record("verify-unchanged")
			mu.Lock()
			defer mu.Unlock()
			return generation, nil
		},
		PatchRouteGenFn: func(_ context.Context, _, _ string, rp gateway.RoutePatch, configID string, _ int64) (gateway.PatchResult, error) {
			field := rp.Field
			if field == "" {
				field = "route"
			}
			log.Record("patch:" + field)
			mu.Lock()
			defer mu.Unlock()
			generation++
			return gateway.PatchResult{ConfigID: configID, Generation: generation}, nil
		},
	}
}

const (
	gatewayYAML = `apiVersion: platform.confluent.io/v1beta1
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
	fenceYAML = "fence:\n  scope: ALL\n  errorCode: BROKER_NOT_AVAILABLE\n"
	// routeOnCC and RouteOnCP are migration-route, unfenced, on each streaming domain.
	routeOnCC = "route:\n  name: migration-route\n  endpoint: gateway:9595\n  streamingDomain:\n    name: cc\n    bootstrapServerId: SASL_PLAIN\n"
	RouteOnCP = "route:\n  name: migration-route\n  endpoint: gateway:9595\n  streamingDomain:\n    name: cp\n    bootstrapServerId: SASL_PLAIN\n"
)

// Plan is a feasible reversible static plan at gateway generation 7: migration-route is bound to cp (the source),
// unfenced, and every topic is to be reversed on the target's copy, making cc writable. Nothing is reversed yet.
func Plan(topics ...string) *migplan.Result {
	return &migplan.Result{
		Route:             "migration-route",
		Mode:              reconcile.ModeReversibleStatic,
		GatewayYAML:       gatewayYAML,
		PlanBaseline:      7,
		FenceYAML:         fenceYAML,
		SwitchoverYAML:    routeOnCC,
		RollbackFenceYAML: RouteOnCP,
		RollbackAllowed:   true,
		MigrateTopics:     slices.Clone(topics),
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
			Reverse:   slices.Clone(topics),
		},
	}
}

// Fresh is what the re-gather behind res's fence finds when nothing moved: res's reversal, fenced, at the
// generation the fence left (the plan's own when an earlier run's fence was already on the route).
func Fresh(res *migplan.Result) *reconcile.Plan {
	r := *res.Reversal
	r.Sides.Fenced = true
	generation := res.PlanBaseline
	if !res.FencedAtStart {
		generation++
	}
	return &reconcile.Plan{
		Report:            reconcile.Report{Preconditions: []reconcile.PreconditionResult{{Name: "route is static", OK: true}}},
		GatewayGeneration: generation,
		Mode:              reconcile.ModeReversibleStatic,
		Reversal:          &r,
	}
}

// GetClusterLink answers the copy's link_error. It is not logged: it is a read, and the call log records what the
// run decides from.
func (l *Link) GetClusterLink(_ context.Context, cfg clusterlink.Config) (*clusterlink.ClusterLink, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.linkReads++
	if l.LinkReadErr != nil {
		return nil, l.LinkReadErr
	}
	return &clusterlink.ClusterLink{LinkName: cfg.LinkName, LinkError: l.LinkError}, nil
}

// LinkReads is how many times GetClusterLink was called.
func (l *Link) LinkReads() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.linkReads
}
