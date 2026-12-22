package migplan

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/tracing"
	"github.com/confluentinc/kcp/internal/tracing/tracingtest"
	"github.com/confluentinc/kcp/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
)

type fakeGateway struct {
	gw  *reconcile.GatewayConfig
	err error
}

func (f *fakeGateway) Load(context.Context) (*reconcile.GatewayConfig, error) { return f.gw, f.err }

type fakeLister struct {
	topics    []string
	clusterID string
	err       error
}

func (f *fakeLister) ListTopics(context.Context) ([]string, error) { return f.topics, f.err }
func (f *fakeLister) ClusterID(context.Context) (string, error)    { return f.clusterID, f.err }

type fakeLink struct {
	ls  *LinkStatus
	err error
	// statusCalls and metadataCalls count which read the engine chose.
	statusCalls   int
	metadataCalls int
}

func (f *fakeLink) LinkStatus(context.Context) (*LinkStatus, error) {
	f.statusCalls++
	return f.ls, f.err
}

func (f *fakeLink) LinkMetadata(context.Context) (*LinkStatus, error) {
	f.metadataCalls++
	return f.ls, f.err
}

type fakeSecretChecker struct {
	missing    []string
	skipReason string
	calledWith []string
}

func (f *fakeSecretChecker) MissingSecrets(_ context.Context, names []string) ([]string, string, error) {
	f.calledWith = names
	return f.missing, f.skipReason, nil
}

func dynGatewayConfig() *reconcile.GatewayConfig {
	return &reconcile.GatewayConfig{Route: &reconcile.RouteConfig{
		Name:         "migration-route",
		Mode:         "dynamic",
		BoundDomains: []string{"msk", "cc"},
		Rules: map[string]any{"routing": map[string]any{
			"coordination": map[string]any{"group": "msk"},
			"default":      "msk",
		}},
	}}
}

// staticGatewayConfig mirrors reconcile's own package-scoped staticGateway()
// test helper (internal/services/migplan/reconcile/preconditions_test.go) —
// duplicated here rather than imported since that helper is unexported and
// this package's tests exercise the engine, not the pure core directly. The
// route is bound to "msk" (not the target "cc"), and stages redundant auth
// for "cc" referencing a single Secret, "cc-sasl-secret" — the one live
// secret-existence check a static-mode Run must make.
func staticGatewayConfig() *reconcile.GatewayConfig {
	route := map[string]any{
		"name":            "migration-route",
		"streamingDomain": map[string]any{"name": "msk", "bootstrapServerId": "msk-bootstrap"},
		"security": map[string]any{
			"cluster": map[string]any{
				"cc": map[string]any{
					"secretStore": "vault",
					"authentication": map[string]any{
						"sasl": map[string]any{"secretRef": "cc-sasl-secret"},
					},
				},
			},
		},
	}
	obj := map[string]any{
		"spec": map[string]any{
			"streamingDomains": []any{
				map[string]any{
					"name":         "msk",
					"kafkaCluster": map[string]any{"bootstrapServers": []any{map[string]any{"id": "msk-bootstrap"}}},
				},
				map[string]any{
					"name":         "cc",
					"kafkaCluster": map[string]any{"bootstrapServers": []any{map[string]any{"id": "cc-bootstrap"}}},
				},
			},
			"routes": []any{route},
		},
	}
	return &reconcile.GatewayConfig{
		Route:  &reconcile.RouteConfig{Name: "migration-route", Mode: "static", BoundDomains: []string{"msk"}, Raw: route},
		RawObj: obj,
	}
}

func TestEngineRun_CarriesGatewayGeneration(t *testing.T) {
	const gen = int64(12)
	engine := func(gw *reconcile.GatewayConfig, mirrors map[string]reconcile.MirrorState) *ReconciliationEngine {
		gw.Generation = gen
		return NewReconciliationEngine(
			&fakeGateway{gw: gw},
			&fakeLister{topics: []string{"orders"}},
			&fakeLister{topics: []string{"orders"}},
			&fakeLink{ls: &LinkStatus{Mirrors: mirrors}},
			&fakeSecretChecker{},
		)
	}
	active := map[string]reconcile.MirrorState{"orders": reconcile.MirrorActive}
	stopped := map[string]reconcile.MirrorState{"orders": reconcile.MirrorStopped}
	dynIn := reconcile.ReconcileInput{Topics: []string{"orders"}, Route: "migration-route", TargetDomain: "cc", Type: reconcile.TypeDynamic}
	staticIn := dynIn
	staticIn.Type = reconcile.TypeStatic

	convert := convertEngine(&fakeGroupLister{}, &fakeGroupLister{})
	convertGW := convertEngineGateway()
	convertGW.Generation = gen
	convert.gateway = &fakeGateway{gw: convertGW}

	cases := []struct {
		name    string
		eng     *ReconciliationEngine
		in      reconcile.ReconcileInput
		refused bool
	}{
		{"dynamic", engine(dynGatewayConfig(), active), dynIn, false},
		{"static", engine(staticGatewayConfig(), stopped), staticIn, false},
		{"convert", convert, convertIn, false},
		// A topic with no mirror on the target is refused.
		{"refused", engine(dynGatewayConfig(), map[string]reconcile.MirrorState{}), dynIn, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := tc.eng.Run(context.Background(), tc.in)
			if err != nil {
				t.Fatal(err)
			}
			if tc.refused && !plan.Report.Refused() {
				t.Fatal("expected a refusal")
			}
			if plan.GatewayGeneration != gen {
				t.Errorf("Plan.GatewayGeneration = %d, want %d", plan.GatewayGeneration, gen)
			}
			if got := newResult(plan).PlanBaseline; got != gen {
				t.Errorf("Result.PlanBaseline = %d, want %d", got, gen)
			}
		})
	}
}

// TestEngineRun_LinkModeAndErrorReachTheChecks feeds link.mode and link_error
// through the engine for each existing type: a bidirectional link refuses all
// three, and a broken link refuses while a mirror still has to be promoted.
func TestEngineRun_LinkModeAndErrorReachTheChecks(t *testing.T) {
	active := map[string]reconcile.MirrorState{"orders": reconcile.MirrorActive}
	topicEngine := func(gw *reconcile.GatewayConfig, ls *LinkStatus) *ReconciliationEngine {
		return NewReconciliationEngine(&fakeGateway{gw: gw}, &fakeLister{topics: []string{"orders"}},
			&fakeLister{topics: []string{"orders"}}, &fakeLink{ls: ls}, &fakeSecretChecker{})
	}
	convertWith := func(edit func(*LinkStatus)) *ReconciliationEngine {
		e := convertEngine(&fakeGroupLister{}, &fakeGroupLister{})
		edit(e.link.(*fakeLink).ls)
		return e
	}
	dynIn := reconcile.ReconcileInput{Topics: []string{"orders"}, Route: "migration-route", TargetDomain: "cc", Type: reconcile.TypeDynamic}
	staticIn := dynIn
	staticIn.Type = reconcile.TypeStatic

	for _, tc := range []struct {
		name  string
		eng   *ReconciliationEngine
		in    reconcile.ReconcileInput
		check string
	}{
		{"dynamic, bidirectional", topicEngine(dynGatewayConfig(), &LinkStatus{Mirrors: active, Mode: "BIDIRECTIONAL"}), dynIn, reconcile.LinkOneWayCheckName},
		{"static, bidirectional", topicEngine(staticGatewayConfig(), &LinkStatus{Mirrors: active, Mode: "BIDIRECTIONAL"}), staticIn, reconcile.LinkOneWayCheckName},
		{"convert, bidirectional", convertWith(func(ls *LinkStatus) { ls.Mode = "BIDIRECTIONAL" }), convertIn, reconcile.LinkOneWayCheckName},
		{"dynamic, broken", topicEngine(dynGatewayConfig(), &LinkStatus{Mirrors: active, Error: "AUTHENTICATION_ERROR"}), dynIn, reconcile.LinkHealthyCheckName},
		{"static, broken", topicEngine(staticGatewayConfig(), &LinkStatus{Mirrors: active, Error: "AUTHENTICATION_ERROR"}), staticIn, reconcile.LinkHealthyCheckName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := tc.eng.Run(context.Background(), tc.in)
			require.NoError(t, err)
			var failed []string
			for _, pc := range plan.Report.Preconditions {
				if !pc.OK {
					failed = append(failed, pc.Name)
				}
			}
			assert.Equal(t, []string{tc.check}, failed)
		})
	}
}

func TestEngineRunHappyPath(t *testing.T) {
	eng := NewReconciliationEngine(
		&fakeGateway{gw: dynGatewayConfig()},
		&fakeLister{topics: []string{"orders"}}, // source
		&fakeLister{topics: []string{"orders"}}, // target
		&fakeLink{ls: &LinkStatus{
			OffsetSyncEnabled: false,
			Mirrors:           map[string]reconcile.MirrorState{"orders": reconcile.MirrorActive},
		}},
		&fakeSecretChecker{},
	)
	in := reconcile.ReconcileInput{Topics: []string{"orders"}, Route: "migration-route", TargetDomain: "cc", Type: reconcile.TypeDynamic}
	plan, err := eng.Run(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Report.Refused() {
		t.Fatalf("expected success, refused: %+v", plan.Report)
	}
	if plan.Artifacts == nil || len(plan.Artifacts.PromoteTopics) != 1 {
		t.Fatalf("expected 1 migratable topic, got %+v", plan.Artifacts)
	}
}

// TestEngineRun_StaticSwitchedButUnobservedCR is the regression test for the
// Gateway drift bug (design: ~/claude-plans/kcp/2026-10-23-gateway-cr-pod-sync-design.md
// §8.2). The CR is switched to the target, but its status shows the operator
// has not caught up with that change, so the pods may still serve the fence.
// Reconcile reads the spec alone and would call every topic Unchanged; the pod
// check's verdict now decides whether that stands.
func TestEngineRun_StaticSwitchedButUnobservedCR(t *testing.T) {
	run := func(t *testing.T, sync reconcile.GatewaySync) *reconcile.Plan {
		t.Helper()
		eng := NewReconciliationEngine(
			NewGatewayFile("testdata/gateway-static-switched-unobserved.yaml", "migration-route").WithSync(sync),
			&fakeLister{topics: []string{"orders"}}, // source
			&fakeLister{topics: []string{"orders"}}, // target
			&fakeLink{ls: &LinkStatus{
				Mirrors: map[string]reconcile.MirrorState{"orders": reconcile.MirrorStopped},
			}},
			&fakeSecretChecker{},
		)
		in := reconcile.ReconcileInput{Type: reconcile.TypeStatic, Topics: []string{"orders"}, Route: "migration-route", TargetDomain: "cc"}
		plan, err := eng.Run(context.Background(), in)
		if err != nil {
			t.Fatal(err)
		}
		return plan
	}
	podsCheck := func(t *testing.T, plan *reconcile.Plan) reconcile.PreconditionResult {
		t.Helper()
		for _, pc := range plan.Report.Preconditions {
			if pc.Name == reconcile.GatewayPodsCheckName {
				return pc
			}
		}
		t.Fatalf("no %q precondition in %+v", reconcile.GatewayPodsCheckName, plan.Report.Preconditions)
		return reconcile.PreconditionResult{}
	}
	requireRefused := func(t *testing.T, plan *reconcile.Plan) reconcile.PreconditionResult {
		t.Helper()
		if !plan.Report.Refused() {
			t.Fatalf("expected a refusal, got %+v", plan.Report)
		}
		if plan.NothingToDo {
			t.Fatal("a refused plan must not be NothingToDo")
		}
		if plan.Artifacts != nil {
			t.Fatalf("Artifacts = %+v, want nil", plan.Artifacts)
		}
		pc := podsCheck(t, plan)
		if pc.OK {
			t.Fatalf("pods check passed, want failed: %+v", pc)
		}
		return pc
	}

	t.Run("out of sync refuses", func(t *testing.T) {
		detail := "the operator has not caught up with the CR: status.observedGeneration is 6, metadata.generation is 7"
		plan := run(t, reconcile.GatewaySync{Verdict: reconcile.SyncOutOfSync, Detail: detail})
		if pc := requireRefused(t, plan); pc.Detail != detail {
			t.Fatalf("Detail = %q, want %q", pc.Detail, detail)
		}
	})

	t.Run("cannot tell refuses, because the switch is treated as done", func(t *testing.T) {
		plan := run(t, reconcile.GatewaySync{Verdict: reconcile.SyncCannotTell, Detail: "could not read the gateway pods"})
		if pc := requireRefused(t, plan); !strings.Contains(pc.Detail, "1 topic(s) on the target") {
			t.Fatalf("Detail = %q, want it to mention 1 topic(s) on the target", pc.Detail)
		}
	})

	t.Run("in sync is nothing to do", func(t *testing.T) {
		plan := run(t, reconcile.GatewaySync{Verdict: reconcile.SyncInSync})
		if plan.Report.Refused() {
			t.Fatalf("expected success, refused: %+v", plan.Report)
		}
		if len(plan.Report.Unchanged) != 1 || plan.Report.Unchanged[0].Topic != "orders" {
			t.Fatalf("Unchanged = %+v, want [orders]", plan.Report.Unchanged)
		}
		if plan.Artifacts != nil {
			t.Fatalf("Artifacts = %+v, want nil: nothing is left to fence or switch", plan.Artifacts)
		}
		if !plan.NothingToDo {
			t.Fatal("the plan must be NothingToDo: the CR and the pods agree the switch is done")
		}
		if res := newResult(plan); res.SwitchoverYAML != "" {
			t.Fatalf("SwitchoverYAML = %q, want empty", res.SwitchoverYAML)
		}
		if strings.Contains(plan.GatewayYAML, "observedGeneration") {
			t.Fatal("the status that shows the operator lagging is stripped before reconcile decides")
		}
	})
}

// TestEngineRunProviderErrorIsError proves that a failure in ANY of the four
// providers surfaces as a Go error (an I/O failure the caller must handle), never
// swallowed into a feasibility refusal — a refusal means "read everything, the
// plan is infeasible", which is a different outcome from "could not read".
func TestEngineRunProviderErrorIsError(t *testing.T) {
	boom := errors.New("boom")
	okLink := &fakeLink{ls: &LinkStatus{Mirrors: map[string]reconcile.MirrorState{"orders": reconcile.MirrorActive}}}
	cases := []struct {
		name string
		eng  *ReconciliationEngine
	}{
		{"gateway", NewReconciliationEngine(&fakeGateway{err: boom}, &fakeLister{}, &fakeLister{}, okLink, &fakeSecretChecker{})},
		{"source", NewReconciliationEngine(&fakeGateway{gw: dynGatewayConfig()}, &fakeLister{err: boom}, &fakeLister{}, okLink, &fakeSecretChecker{})},
		{"target", NewReconciliationEngine(&fakeGateway{gw: dynGatewayConfig()}, &fakeLister{}, &fakeLister{err: boom}, okLink, &fakeSecretChecker{})},
		{"link", NewReconciliationEngine(&fakeGateway{gw: dynGatewayConfig()}, &fakeLister{}, &fakeLister{}, &fakeLink{err: boom}, &fakeSecretChecker{})},
	}
	in := reconcile.ReconcileInput{Topics: []string{"orders"}, Route: "migration-route", TargetDomain: "cc", Type: reconcile.TypeDynamic}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := c.eng.Run(context.Background(), in); err == nil {
				t.Fatalf("a %s-provider error must be returned as a Go error, not swallowed into a plan", c.name)
			}
		})
	}
}

// TestReconciliationEngine_Run_StaticMode_ChecksOnlyTargetSecret proves that a
// static-mode route causes Run to resolve exactly the target's staged secret
// name(s) via reconcile.ResolveStagedSecretNames and invoke the secrets
// provider with exactly that list — not an empty/whole-CR scan — and that the
// provider's result flows through to the returned Plan (via Reconcile's
// missingSecrets arg, surfaced as a precondition failure when non-empty).
func TestReconciliationEngine_Run_StaticMode_ChecksOnlyTargetSecret(t *testing.T) {
	secrets := &fakeSecretChecker{missing: nil}
	eng := NewReconciliationEngine(
		&fakeGateway{gw: staticGatewayConfig()},
		&fakeLister{topics: []string{"orders"}}, // source
		&fakeLister{topics: []string{"orders"}}, // target
		&fakeLink{ls: &LinkStatus{
			Mirrors: map[string]reconcile.MirrorState{"orders": reconcile.MirrorActive},
		}},
		secrets,
	)
	in := reconcile.ReconcileInput{Topics: []string{"orders"}, Route: "migration-route", TargetDomain: "cc", Type: reconcile.TypeStatic}
	plan, err := eng.Run(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Mode != "static" {
		t.Fatalf("plan.Mode = %q, want %q", plan.Mode, "static")
	}
	if len(secrets.calledWith) != 1 || secrets.calledWith[0] != "cc-sasl-secret" {
		t.Fatalf("secrets.calledWith = %v, want [cc-sasl-secret]", secrets.calledWith)
	}

	// Now prove a reported-missing secret surfaces as a precondition failure.
	secretsMissing := &fakeSecretChecker{missing: []string{"cc-sasl-secret"}}
	eng2 := NewReconciliationEngine(
		&fakeGateway{gw: staticGatewayConfig()},
		&fakeLister{topics: []string{"orders"}},
		&fakeLister{topics: []string{"orders"}},
		&fakeLink{ls: &LinkStatus{
			Mirrors: map[string]reconcile.MirrorState{"orders": reconcile.MirrorActive},
		}},
		secretsMissing,
	)
	plan2, err := eng2.Run(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if !plan2.Report.Refused() {
		t.Fatalf("expected refusal when the secrets provider reports a missing secret, got %+v", plan2.Report)
	}
}

// TestReconciliationEngine_Run_StaticMode_SecretCheckSkippedIsWarningNotRefusal
// is a regression test for a real bug found via live e2e testing: a
// permission denial reaching this far must surface as a Report.Warnings
// entry, never a refusal — a skipped check is not the same fact as a
// confirmed-missing secret, and conflating them made every AAO e2e migration
// fail outright in an RBAC-restricted namespace.
func TestReconciliationEngine_Run_StaticMode_SecretCheckSkippedIsWarningNotRefusal(t *testing.T) {
	secrets := &fakeSecretChecker{skipReason: "no permission to read secrets in namespace \"confluent\""}
	eng := NewReconciliationEngine(
		&fakeGateway{gw: staticGatewayConfig()},
		&fakeLister{topics: []string{"orders"}},
		&fakeLister{topics: []string{"orders"}},
		&fakeLink{ls: &LinkStatus{
			Mirrors: map[string]reconcile.MirrorState{"orders": reconcile.MirrorActive},
		}},
		secrets,
	)
	in := reconcile.ReconcileInput{Topics: []string{"orders"}, Route: "migration-route", TargetDomain: "cc", Type: reconcile.TypeStatic}
	plan, err := eng.Run(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Report.Refused() {
		t.Fatalf("a skipped secret check must not refuse the plan, got %+v", plan.Report)
	}
	found := false
	for _, w := range plan.Report.Warnings {
		if w == secrets.skipReason {
			found = true
		}
	}
	if !found {
		t.Fatalf("Report.Warnings = %v, want it to contain the skip reason %q", plan.Report.Warnings, secrets.skipReason)
	}

	// The precondition line itself must record the skip too — not a plain
	// pass — so the rendered report never claims "[OK] staged auth secrets
	// exist" for a check that never ran, contradicting the warning above.
	foundPrecondition := false
	for _, pc := range plan.Report.Preconditions {
		if pc.Name == "staged auth secrets exist" {
			foundPrecondition = true
			if !pc.OK || !pc.Skipped {
				t.Errorf("staged auth secrets exist precondition = %+v, want OK: true, Skipped: true", pc)
			}
			if pc.Detail != secrets.skipReason {
				t.Errorf("precondition Detail = %q, want the skip reason %q", pc.Detail, secrets.skipReason)
			}
		}
	}
	if !foundPrecondition {
		t.Fatalf("expected a %q precondition, got %+v", "staged auth secrets exist", plan.Report.Preconditions)
	}
}

// TestReconciliationEngine_Run_DynamicMode_NeverCallsSecretsProvider proves
// that a dynamic-mode gateway never invokes the secrets provider at all — a
// dynamic-route migration has no redundant-auth concept, so no live secret
// check should ever be made for one.
func TestReconciliationEngine_Run_DynamicMode_NeverCallsSecretsProvider(t *testing.T) {
	secrets := &fakeSecretChecker{}
	eng := NewReconciliationEngine(
		&fakeGateway{gw: dynGatewayConfig()},
		&fakeLister{topics: []string{"orders"}},
		&fakeLister{topics: []string{"orders"}},
		&fakeLink{ls: &LinkStatus{
			Mirrors: map[string]reconcile.MirrorState{"orders": reconcile.MirrorActive},
		}},
		secrets,
	)
	in := reconcile.ReconcileInput{Topics: []string{"orders"}, Route: "migration-route", TargetDomain: "cc", Type: reconcile.TypeDynamic}
	if _, err := eng.Run(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if secrets.calledWith != nil {
		t.Fatalf("secrets provider must never be called for a dynamic-mode route, calledWith=%v", secrets.calledWith)
	}
}

type fakeGroupLister struct {
	partitions    map[string]int // nil answers 1 for every requested topic
	partitionsErr error
	partitionsFor []string
	partitionsN   int
	groups        []types.ConsumerGroupListing
	err           error
	calls         int
	tracked       map[string][]string
	trackedErr    error
	trackedFor    []string // the group ids CommittedTopics was asked about
	trackedN      int
	denied        bool // CanDescribeAnyGroup reports false
	accessErr     error
	topicsDenied  bool // CanDescribeAnyTopic reports false
	topicsErr     error
	commitDenied  bool // CanCommitAnyOffsets reports false
	commitErr     error
	commitN       int
	groupProbeN   int
}

func (f *fakeGroupLister) CanDescribeAnyGroup(context.Context) (bool, error) {
	f.groupProbeN++
	if f.accessErr != nil {
		return false, f.accessErr
	}
	return !f.denied, nil
}

func (f *fakeGroupLister) ListGroups(context.Context) ([]types.ConsumerGroupListing, error) {
	f.calls++
	return f.groups, f.err
}

func (f *fakeGroupLister) CommittedTopics(_ context.Context, groups []string) (map[string][]string, error) {
	f.trackedN++
	f.trackedFor = groups
	return f.tracked, f.trackedErr
}

// convertEngineGateway is a fully-migrated dynamic route the conversion can plan.
func convertEngineGateway() *reconcile.GatewayConfig {
	rules := map[string]any{"routing": map[string]any{
		"coordination": map[string]any{"group": "msk"},
		"conditions":   []any{map[string]any{"topics": []any{"orders"}, "streamingDomain": "cc"}},
	}}
	raw := map[string]any{
		"name": "migration-route",
		"streamingDomains": []any{
			map[string]any{"name": "msk", "bootstrapServerId": "MSK"},
			map[string]any{"name": "cc", "bootstrapServerId": "CC"},
		},
		"security": map[string]any{"cluster": map[string]any{"cc": map[string]any{"auth": "passthrough"}}},
		"rules":    rules,
	}
	return &reconcile.GatewayConfig{Route: &reconcile.RouteConfig{
		Name: "migration-route", Mode: "dynamic", BoundDomains: []string{"msk", "cc"}, Rules: rules, Raw: raw,
	}}
}

func convertEngine(src, tgt GroupLister) *ReconciliationEngine {
	return NewReconciliationEngine(
		&fakeGateway{gw: convertEngineGateway()},
		&fakeLister{topics: []string{"orders"}},
		&fakeLister{topics: []string{"orders"}},
		&fakeLink{ls: &LinkStatus{
			Mirrors:     map[string]reconcile.MirrorState{"orders": reconcile.MirrorStopped},
			LinkMirrors: []reconcile.LinkMirror{{SourceTopic: "orders", MirrorTopic: "orders", State: reconcile.MirrorStopped, Status: "STOPPED"}},
		}},
		&fakeSecretChecker{},
	).WithGroupListers(src, tgt)
}

var convertIn = reconcile.ReconcileInput{Route: "migration-route", TargetDomain: "cc", Type: reconcile.TypeDynamicToStatic}

func TestEngineRun_ConversionUsesBothGroupListers(t *testing.T) {
	src := &fakeGroupLister{
		groups:  []types.ConsumerGroupListing{{GroupID: "orders-app"}},
		tracked: map[string][]string{"orders-app": {"orders"}},
	}
	tgt := &fakeGroupLister{groups: []types.ConsumerGroupListing{{GroupID: "orders-app", State: "Stable"}}}

	plan, err := convertEngine(src, tgt).Run(context.Background(), convertIn)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Mode != "convert-to-static" {
		t.Fatalf("Mode = %q, want convert", plan.Mode)
	}
	if !plan.Report.Refused() {
		t.Fatal("the group listing must reach the split-brain check: orders-app is active on the destination")
	}
	if src.calls != 1 || tgt.calls != 1 {
		t.Errorf("group lister calls = %d/%d, want 1/1", src.calls, tgt.calls)
	}
}

func TestEngineRun_ConversionFetchesCommittedTopicsFromTheSourceOnly(t *testing.T) {
	src := &fakeGroupLister{
		groups:  []types.ConsumerGroupListing{{GroupID: "a"}, {GroupID: "b"}},
		tracked: map[string][]string{"a": {"orders"}},
	}
	tgt := &fakeGroupLister{}

	plan, err := convertEngine(src, tgt).Run(context.Background(), convertIn)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(src.trackedFor, []string{"a", "b"}) || src.trackedN != 1 {
		t.Errorf("source CommittedTopics asked about %v (%d calls), want [a b] once", src.trackedFor, src.trackedN)
	}
	if tgt.trackedN != 0 {
		t.Errorf("destination CommittedTopics called %d times, want 0", tgt.trackedN)
	}
	if len(plan.Report.Unchanged) != 1 || plan.Report.Unchanged[0].Topic != "orders" {
		t.Errorf("Unchanged = %v, want the link topic orders checked", plan.Report.Unchanged)
	}
}

func TestEngineRun_ConversionRefusesWhenTheSourceCredentialCannotSeeEveryGroup(t *testing.T) {
	for name, src := range map[string]*fakeGroupLister{
		"denied": {denied: true},
	} {
		t.Run(name, func(t *testing.T) {
			plan, err := convertEngine(src, &fakeGroupLister{}).Run(context.Background(), convertIn)
			if err != nil {
				t.Fatal(err)
			}
			if !plan.Report.Refused() {
				t.Fatal("a source credential whose group listing may be partial must refuse the conversion")
			}
			refused := false
			for _, pc := range plan.Report.Preconditions {
				if pc.Name == reconcile.SourceGroupVisibilityCheckName && !pc.OK {
					refused = true
				}
			}
			if !refused {
				t.Errorf("preconditions = %+v, want %q to fail", plan.Report.Preconditions, reconcile.SourceGroupVisibilityCheckName)
			}
		})
	}
}

func TestEngineRun_ConversionRefusesWhenTheDestinationCredentialCannotSeeEveryGroup(t *testing.T) {
	for name, tgt := range map[string]*fakeGroupLister{
		"denied": {denied: true},
	} {
		t.Run(name, func(t *testing.T) {
			plan, err := convertEngine(&fakeGroupLister{}, tgt).Run(context.Background(), convertIn)
			if err != nil {
				t.Fatal(err)
			}
			failed := map[string]bool{}
			for _, pc := range plan.Report.Preconditions {
				if !pc.OK {
					failed[pc.Name] = true
				}
			}
			if !failed[reconcile.TargetGroupVisibilityCheckName] || failed[reconcile.SourceGroupVisibilityCheckName] {
				t.Errorf("failed preconditions = %v, want only %q", failed, reconcile.TargetGroupVisibilityCheckName)
			}
		})
	}
}

func (f *fakeGroupLister) CanDescribeAnyTopic(context.Context) (bool, error) {
	if f.topicsErr != nil {
		return false, f.topicsErr
	}
	return !f.topicsDenied, nil
}

func TestEngineRun_ConversionRefusesWhenACredentialCannotDescribeEveryTopic(t *testing.T) {
	for name, tc := range map[string]struct {
		src, tgt *fakeGroupLister
		failing  string
	}{
		"source":      {&fakeGroupLister{topicsDenied: true}, &fakeGroupLister{}, reconcile.SourceTopicVisibilityCheckName},
		"destination": {&fakeGroupLister{}, &fakeGroupLister{topicsDenied: true}, reconcile.TargetTopicVisibilityCheckName},
	} {
		t.Run(name, func(t *testing.T) {
			plan, err := convertEngine(tc.src, tc.tgt).Run(context.Background(), convertIn)
			if err != nil {
				t.Fatal(err)
			}
			failed := map[string]bool{}
			for _, pc := range plan.Report.Preconditions {
				if !pc.OK {
					failed[pc.Name] = true
				}
			}
			if len(failed) != 1 || !failed[tc.failing] {
				t.Errorf("failed preconditions = %v, want only %q", failed, tc.failing)
			}
		})
	}
}

func TestEngineRun_ConversionTopicProbeFailureIsAnError(t *testing.T) {
	boom := errors.New("metadata failed")
	for name, eng := range map[string]*ReconciliationEngine{
		"source":      convertEngine(&fakeGroupLister{topicsErr: boom}, &fakeGroupLister{}),
		"destination": convertEngine(&fakeGroupLister{}, &fakeGroupLister{topicsErr: boom}),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := eng.Run(context.Background(), convertIn); !errors.Is(err, boom) {
				t.Fatalf("Run error = %v, want the topic probe failure as an error, not a refusal", err)
			}
		})
	}
}

func TestEngineRun_ConversionAccessCheckFailureIsAnError(t *testing.T) {
	boom := errors.New("metadata failed")
	for name, eng := range map[string]*ReconciliationEngine{
		"source":      convertEngine(&fakeGroupLister{accessErr: boom}, &fakeGroupLister{}),
		"destination": convertEngine(&fakeGroupLister{}, &fakeGroupLister{accessErr: boom}),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := eng.Run(context.Background(), convertIn); !errors.Is(err, boom) {
				t.Fatalf("Run error = %v, want the access check failure as an error, not a refusal", err)
			}
		})
	}
}

func TestEngineRun_ConversionCommittedTopicsFailureIsAnError(t *testing.T) {
	boom := errors.New("coordinator not available")
	src := &fakeGroupLister{groups: []types.ConsumerGroupListing{{GroupID: "a"}}, trackedErr: boom}
	if _, err := convertEngine(src, &fakeGroupLister{}).Run(context.Background(), convertIn); !errors.Is(err, boom) {
		t.Fatalf("Run error = %v, want the committed-offsets failure as an error, not a refusal", err)
	}
}

func TestEngineRun_ConversionGroupListingFailureIsAnError(t *testing.T) {
	boom := errors.New("broker b2 failed")
	for name, eng := range map[string]*ReconciliationEngine{
		"source": convertEngine(&fakeGroupLister{err: boom}, &fakeGroupLister{}),
		"target": convertEngine(&fakeGroupLister{}, &fakeGroupLister{err: boom}),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := eng.Run(context.Background(), convertIn); !errors.Is(err, boom) {
				t.Fatalf("Run error = %v, want the group listing failure as an error, not a refusal", err)
			}
		})
	}
}

func TestEngineRun_ConversionWithoutGroupListersIsAnError(t *testing.T) {
	eng := NewReconciliationEngine(&fakeGateway{gw: convertEngineGateway()}, &fakeLister{}, &fakeLister{},
		&fakeLink{ls: &LinkStatus{}}, &fakeSecretChecker{})
	if _, err := eng.Run(context.Background(), convertIn); err == nil {
		t.Fatal("a conversion with no group listers must error")
	}
}

func TestEngineRun_TopicMigrationNeverListsGroups(t *testing.T) {
	src, tgt := &fakeGroupLister{}, &fakeGroupLister{}
	eng := NewReconciliationEngine(
		&fakeGateway{gw: dynGatewayConfig()},
		&fakeLister{topics: []string{"orders"}},
		&fakeLister{topics: []string{"orders"}},
		&fakeLink{ls: &LinkStatus{Mirrors: map[string]reconcile.MirrorState{"orders": reconcile.MirrorActive}}},
		&fakeSecretChecker{},
	).WithGroupListers(src, tgt)

	in := reconcile.ReconcileInput{Topics: []string{"orders"}, Route: "migration-route", TargetDomain: "cc", Type: reconcile.TypeDynamic}
	if _, err := eng.Run(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if src.calls != 0 || tgt.calls != 0 {
		t.Errorf("a topic migration listed groups %d/%d times, want 0", src.calls, tgt.calls)
	}
}

func (f *fakeGroupLister) PartitionCounts(_ context.Context, topics []string) (map[string]int, error) {
	f.partitionsN++
	f.partitionsFor = topics
	if f.partitionsErr != nil {
		return nil, f.partitionsErr
	}
	if f.partitions != nil {
		return f.partitions, nil
	}
	out := make(map[string]int, len(topics))
	for _, t := range topics {
		out[t] = 1
	}
	return out, nil
}

func TestEngineRun_ConversionReadsLinkTopicPartitionsOnBothClusters(t *testing.T) {
	src, tgt := &fakeGroupLister{}, &fakeGroupLister{}

	if _, err := convertEngine(src, tgt).Run(context.Background(), convertIn); err != nil {
		t.Fatal(err)
	}
	if src.partitionsN != 1 || !reflect.DeepEqual(src.partitionsFor, []string{"orders"}) {
		t.Errorf("source PartitionCounts asked about %v (%d calls), want [orders] once", src.partitionsFor, src.partitionsN)
	}
	if tgt.partitionsN != 1 || !reflect.DeepEqual(tgt.partitionsFor, []string{"orders"}) {
		t.Errorf("destination PartitionCounts asked about %v (%d calls), want [orders] once", tgt.partitionsFor, tgt.partitionsN)
	}
}

func TestEngineRun_ConversionRefusesAPartitionMismatch(t *testing.T) {
	src := &fakeGroupLister{partitions: map[string]int{"orders": 3}}
	tgt := &fakeGroupLister{partitions: map[string]int{"orders": 6}}

	plan, err := convertEngine(src, tgt).Run(context.Background(), convertIn)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Report.FailFast) != 1 || !strings.Contains(plan.Report.FailFast[0].Reason, "6 partitions on the destination but 3") {
		t.Errorf("FailFast = %+v, want orders refused for its partition counts", plan.Report.FailFast)
	}
}

func TestEngineRun_ConversionSkipsPartitionCountsWhenAProbeDenied(t *testing.T) {
	boom := errors.New("TOPIC_AUTHORIZATION_FAILED")
	src := &fakeGroupLister{topicsDenied: true, partitionsErr: boom}

	plan, err := convertEngine(src, &fakeGroupLister{}).Run(context.Background(), convertIn)
	if err != nil {
		t.Fatalf("Run error = %v, want the visibility refusal, not a partition-count error", err)
	}
	if src.partitionsN != 0 {
		t.Errorf("PartitionCounts called %d times after a denied probe, want 0", src.partitionsN)
	}
	if !plan.Report.Refused() {
		t.Fatal("a denied topic probe must refuse")
	}
}

func TestEngineRun_ConversionSkipsSourceGroupReadsWhenAProbeDenied(t *testing.T) {
	boom := errors.New("GROUP_AUTHORIZATION_FAILED")
	for name, deny := range map[string]func(src, tgt *fakeGroupLister){
		"source groups":      func(src, _ *fakeGroupLister) { src.denied = true },
		"destination groups": func(_, tgt *fakeGroupLister) { tgt.denied = true },
		"source topics":      func(src, _ *fakeGroupLister) { src.topicsDenied = true },
		"destination topics": func(_, tgt *fakeGroupLister) { tgt.topicsDenied = true },
	} {
		t.Run(name, func(t *testing.T) {
			src := &fakeGroupLister{err: boom, trackedErr: boom}
			tgt := &fakeGroupLister{}
			deny(src, tgt)

			plan, err := convertEngine(src, tgt).Run(context.Background(), convertIn)
			if err != nil {
				t.Fatalf("Run error = %v, want the visibility refusal, not a source group read error", err)
			}
			if src.calls != 0 || src.trackedN != 0 {
				t.Errorf("source ListGroups called %d times, CommittedTopics %d times after a denied probe, want 0 and 0", src.calls, src.trackedN)
			}
			if !plan.Report.Refused() {
				t.Fatal("a denied probe must refuse")
			}
		})
	}
}

func TestEngineRun_ConversionPartitionCountFailureIsAnError(t *testing.T) {
	boom := errors.New("metadata failed")
	for name, eng := range map[string]*ReconciliationEngine{
		"source":      convertEngine(&fakeGroupLister{partitionsErr: boom}, &fakeGroupLister{}),
		"destination": convertEngine(&fakeGroupLister{}, &fakeGroupLister{partitionsErr: boom}),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := eng.Run(context.Background(), convertIn); !errors.Is(err, boom) {
				t.Fatalf("Run error = %v, want the partition-count failure as an error, not a refusal", err)
			}
		})
	}
}

func (f *fakeGroupLister) CanCommitAnyOffsets(context.Context) (bool, error) {
	f.commitN++
	if f.commitErr != nil {
		return false, f.commitErr
	}
	return !f.commitDenied, nil
}

func TestEngineRun_ConversionRefusesWhenTheDestinationCannotWriteOffsets(t *testing.T) {
	plan, err := convertEngine(&fakeGroupLister{}, &fakeGroupLister{commitDenied: true}).Run(context.Background(), convertIn)
	if err != nil {
		t.Fatalf("Run error = %v, want a refusal, not an error", err)
	}
	failed := map[string]bool{}
	for _, pc := range plan.Report.Preconditions {
		if !pc.OK {
			failed[pc.Name] = true
		}
	}
	if len(failed) != 1 || !failed[reconcile.TargetOffsetCommitCheckName] {
		t.Errorf("failed preconditions = %v, want only %q", failed, reconcile.TargetOffsetCommitCheckName)
	}
}

func TestEngineRun_ConversionProbesOffsetWritesOnTheDestinationOnly(t *testing.T) {
	src, tgt := &fakeGroupLister{}, &fakeGroupLister{}
	if _, err := convertEngine(src, tgt).Run(context.Background(), convertIn); err != nil {
		t.Fatal(err)
	}
	if src.commitN != 0 || tgt.commitN != 1 {
		t.Errorf("CanCommitAnyOffsets calls source/destination = %d/%d, want 0/1", src.commitN, tgt.commitN)
	}
}

func TestEngineRun_ConversionCommitProbeFailureIsAnError(t *testing.T) {
	boom := errors.New("coordinator not available")
	if _, err := convertEngine(&fakeGroupLister{}, &fakeGroupLister{commitErr: boom}).Run(context.Background(), convertIn); !errors.Is(err, boom) {
		t.Fatalf("Run error = %v, want the probe failure as an error, not a refusal", err)
	}
}

// TestReconciliationEngine_Run_SecretsGateFollowsTheDeclaredTypeAndRouteMode
// pins the staged-secrets gate: the provider is consulted only when a declared
// static migration meets a static-mode route. A declared type that disagrees
// with the live route mode is refused by the route-mode precondition before any
// secret is looked up.
func TestReconciliationEngine_Run_SecretsGateFollowsTheDeclaredTypeAndRouteMode(t *testing.T) {
	cases := []struct {
		name        string
		typ         reconcile.MigrationType
		gw          *reconcile.GatewayConfig
		wantCalled  bool
		wantRefused string // failed precondition name; empty means not refused
	}{
		{"static declared on a static route consults the provider", reconcile.TypeStatic, staticGatewayConfig(), true, ""},
		{"static declared on a dynamic route never consults the provider", reconcile.TypeStatic, dynGatewayConfig(), false, "route is static"},
		{"dynamic declared on a static route never consults the provider", reconcile.TypeDynamic, staticGatewayConfig(), false, "route is dynamic"},
		{"static-to-dynamic declared on a static route consults the provider", reconcile.TypeStaticToDynamic, staticGatewayConfig(), true, "route has client TLS"},
		{"static-to-dynamic declared on a dynamic route never consults the provider", reconcile.TypeStaticToDynamic, dynGatewayConfig(), false, "dynamic route is kcp's starting shape"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			secrets := &fakeSecretChecker{}
			eng := NewReconciliationEngine(
				&fakeGateway{gw: tc.gw},
				&fakeLister{topics: []string{"orders"}},
				&fakeLister{topics: []string{"orders"}},
				&fakeLink{ls: &LinkStatus{
					Mirrors: map[string]reconcile.MirrorState{"orders": reconcile.MirrorActive},
				}},
				secrets,
			)
			in := reconcile.ReconcileInput{Topics: []string{"orders"}, Route: "migration-route", TargetDomain: "cc", Type: tc.typ}
			plan, err := eng.Run(context.Background(), in)
			if err != nil {
				t.Fatal(err)
			}
			if called := secrets.calledWith != nil; called != tc.wantCalled {
				t.Fatalf("provider consulted = %v (calledWith=%v), want %v", called, secrets.calledWith, tc.wantCalled)
			}
			if tc.wantRefused == "" {
				if plan.Report.Refused() {
					t.Fatalf("unexpected refusal: %+v", plan.Report)
				}
				return
			}
			if !plan.Report.Refused() {
				t.Fatalf("expected a refusal naming %q, got %+v", tc.wantRefused, plan.Report)
			}
			failed := false
			for _, pc := range plan.Report.Preconditions {
				if pc.Name == tc.wantRefused && !pc.OK {
					failed = true
				}
			}
			if !failed {
				t.Fatalf("precondition %q did not fail: %+v", tc.wantRefused, plan.Report.Preconditions)
			}
		})
	}
}

func TestEngineRun_ConversionSpansItsFactsListingAndCommittedTopics(t *testing.T) {
	rec := tracingtest.Install(t)
	src := &fakeGroupLister{
		groups:  []types.ConsumerGroupListing{{GroupID: "a"}, {GroupID: "b"}},
		tracked: map[string][]string{"a": {"orders"}},
	}
	ctx, parent := tracing.Start(context.Background(), "test", "migplan.reconcile")

	_, err := convertEngine(src, &fakeGroupLister{}).Run(ctx, convertIn)
	parent.End()
	require.NoError(t, err)

	spans := tracingtest.Spans(rec)
	children := tracingtest.Children(spans, tracingtest.Find(t, spans, "migplan.reconcile"))
	assert.Equal(t, []string{"migplan.gather_facts", "groupoffsets.list_groups", "migplan.committed_topics"}, tracingtest.Names(children))
	list := tracingtest.Find(t, spans, "groupoffsets.list_groups")
	cluster, _ := tracingtest.Attr(list, "kcp.cluster")
	assert.Equal(t, "source", cluster.AsString())
	fetch := tracingtest.Find(t, spans, "migplan.committed_topics")
	n, ok := tracingtest.Attr(fetch, "kcp.groups")
	require.True(t, ok, "migplan.committed_topics carries kcp.groups")
	assert.Equal(t, int64(2), n.AsInt64())
	tracingtest.AssertNoValues(t, spans, "a", "b", "orders")
}

func TestEngineRun_AFailedCommittedTopicsFetchEndsItsSpanWithError(t *testing.T) {
	rec := tracingtest.Install(t)
	src := &fakeGroupLister{
		groups:     []types.ConsumerGroupListing{{GroupID: "a"}},
		trackedErr: errors.New("boom"),
	}

	_, err := convertEngine(src, &fakeGroupLister{}).Run(context.Background(), convertIn)
	require.Error(t, err)

	s := tracingtest.Find(t, tracingtest.Spans(rec), "migplan.committed_topics")
	assert.Equal(t, codes.Error, s.Status().Code)
}

const s2dFixture = "reconcile/testdata/s2d-static-gateway.yaml"

var s2dIn = reconcile.ReconcileInput{Type: reconcile.TypeStaticToDynamic, Route: "migration-route", TargetDomain: "destination-domain"}

// forbiddenLister fails the test on any topic listing: a static-to-dynamic
// conversion moves nothing, so it lists no topics. ClusterID is allowed.
type forbiddenLister struct {
	t  *testing.T
	id string
}

func (f *forbiddenLister) ListTopics(context.Context) ([]string, error) {
	f.t.Helper()
	f.t.Fatal("a static-to-dynamic conversion must not list topics")
	return nil, nil
}
func (f *forbiddenLister) ClusterID(context.Context) (string, error) { return f.id, nil }

func s2dEngine(t *testing.T, link *fakeLink, secrets *fakeSecretChecker) *ReconciliationEngine {
	t.Helper()
	// No group listers are wired: reaching for one would panic on a nil interface.
	return NewReconciliationEngine(NewGatewayFile(s2dFixture, "migration-route"),
		&forbiddenLister{t: t}, &forbiddenLister{t: t}, link, secrets)
}

func TestReconciliationEngine_Run_StaticToDynamic(t *testing.T) {
	secrets := &fakeSecretChecker{}
	eng := s2dEngine(t, &fakeLink{ls: &LinkStatus{}}, secrets)
	plan, err := eng.Run(context.Background(), s2dIn)
	require.NoError(t, err)
	require.False(t, plan.Report.Refused(), "%+v", plan.Report.Preconditions)
	assert.Equal(t, reconcile.ModeConvertToDynamic, plan.Mode)
	assert.True(t, plan.Report.ConvertToDynamic)
	require.NotNil(t, plan.Artifacts)
	assert.NotEmpty(t, plan.Artifacts.SwitchoverRules)
	assert.NotEmpty(t, plan.Artifacts.RestoreRoute)
	assert.NotEmpty(t, plan.GatewayYAML)
	assert.NotNil(t, secrets.calledWith, "a static route's staged secrets are checked")
}

func TestEngineRun_StaticToDynamicListsNoTopicsOrGroups(t *testing.T) {
	// forbiddenLister fails on ListTopics; the nil group listers would panic.
	link := &fakeLink{ls: &LinkStatus{}}
	eng := s2dEngine(t, link, &fakeSecretChecker{})
	_, err := eng.Run(context.Background(), s2dIn)
	require.NoError(t, err)
	// The mirror-listing read (LinkStatus) is never used; only metadata is.
	assert.Zero(t, link.statusCalls, "s2d must not read the link's mirror topics")
	assert.Equal(t, 1, link.metadataCalls)
}

func TestEngineRun_StaticToDynamicLinkDescribeError(t *testing.T) {
	link := &fakeLink{err: errors.New("describing cluster link: boom")}
	eng := s2dEngine(t, link, &fakeSecretChecker{})
	_, err := eng.Run(context.Background(), s2dIn)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "describing cluster link")
	assert.Zero(t, link.statusCalls, "s2d must not read the link's mirror topics")
}

func TestEngineRun_StaticToDynamicSpansItsFacts(t *testing.T) {
	rec := tracingtest.Install(t)
	ctx, parent := tracing.Start(context.Background(), "test", "migplan.reconcile")
	_, err := s2dEngine(t, &fakeLink{ls: &LinkStatus{}}, &fakeSecretChecker{}).Run(ctx, s2dIn)
	parent.End()
	require.NoError(t, err)
	spans := tracingtest.Spans(rec)
	children := tracingtest.Children(spans, tracingtest.Find(t, spans, "migplan.reconcile"))
	assert.Equal(t, []string{"migplan.gather_facts"}, tracingtest.Names(children))
}

// forbiddenGroupLister fails the test on any call: a source-mode
// static-to-dynamic conversion moves no group, so it reads no group fact.
type forbiddenGroupLister struct{ t *testing.T }

func (f *forbiddenGroupLister) fail(what string) {
	f.t.Helper()
	f.t.Fatalf("a source-mode static-to-dynamic conversion must not call %s", what)
}
func (f *forbiddenGroupLister) ListGroups(context.Context) ([]types.ConsumerGroupListing, error) {
	f.fail("ListGroups")
	return nil, nil
}
func (f *forbiddenGroupLister) CommittedTopics(context.Context, []string) (map[string][]string, error) {
	f.fail("CommittedTopics")
	return nil, nil
}
func (f *forbiddenGroupLister) CanDescribeAnyGroup(context.Context) (bool, error) {
	f.fail("CanDescribeAnyGroup")
	return false, nil
}
func (f *forbiddenGroupLister) CanDescribeAnyTopic(context.Context) (bool, error) {
	f.fail("CanDescribeAnyTopic")
	return false, nil
}
func (f *forbiddenGroupLister) CanCommitAnyOffsets(context.Context) (bool, error) {
	f.fail("CanCommitAnyOffsets")
	return false, nil
}
func (f *forbiddenGroupLister) PartitionCounts(context.Context, []string) (map[string]int, error) {
	f.fail("PartitionCounts")
	return nil, nil
}

// TestReconcileToDynamic_SourceMode_ReadsNoGroupFacts: with group listers
// wired, a source-mode static-to-dynamic conversion still reads exactly what
// it reads today: no group fact, no topic list, no mirror listing.
func TestReconcileToDynamic_SourceMode_ReadsNoGroupFacts(t *testing.T) {
	for _, c := range []reconcile.Coordination{"", reconcile.CoordinationSource} {
		t.Run(string(c), func(t *testing.T) {
			link := &fakeLink{ls: &LinkStatus{}}
			eng := s2dEngine(t, link, &fakeSecretChecker{}).
				WithGroupListers(&forbiddenGroupLister{t: t}, &forbiddenGroupLister{t: t})
			in := s2dIn
			in.Coordination = c
			plan, err := eng.Run(context.Background(), in)
			require.NoError(t, err)
			require.False(t, plan.Report.Refused(), "%+v", plan.Report.Preconditions)
			assert.False(t, plan.GroupsMove)
			assert.Zero(t, link.statusCalls, "source mode must not read the link's mirror topics")
			assert.Equal(t, 1, link.metadataCalls)
		})
	}
}

// s2dDestIn is s2dIn declaring destination coordination.
var s2dDestIn = func() reconcile.ReconcileInput {
	in := s2dIn
	in.Coordination = reconcile.CoordinationDestination
	return in
}()

// s2dDestEngine is a destination-mode s2d engine over the s2d fixture: orders
// is mirrored on the link, payments is a source topic with no mirror.
func s2dDestEngine(link *fakeLink, secrets *fakeSecretChecker, src, tgt GroupLister) *ReconciliationEngine {
	return NewReconciliationEngine(NewGatewayFile(s2dFixture, "migration-route"),
		&fakeLister{topics: []string{"orders", "payments"}},
		&fakeLister{topics: []string{"orders"}},
		link, secrets).WithGroupListers(src, tgt)
}

func s2dDestLink() *fakeLink {
	return &fakeLink{ls: &LinkStatus{
		Mirrors:     map[string]reconcile.MirrorState{"orders": reconcile.MirrorActive},
		LinkMirrors: []reconcile.LinkMirror{{SourceTopic: "orders", MirrorTopic: "orders", State: reconcile.MirrorActive, Status: "ACTIVE"}},
	}}
}

// TestEngineRun_StaticToDynamicDestination_GathersGroupFacts: destination mode
// reads the conversion's facts (topics, mirrors, probes, destination groups)
// and the source groups' committed topics, and the plan moves groups.
func TestEngineRun_StaticToDynamicDestination_GathersGroupFacts(t *testing.T) {
	src := &fakeGroupLister{
		groups:  []types.ConsumerGroupListing{{GroupID: "orders-app"}},
		tracked: map[string][]string{"orders-app": {"orders"}},
	}
	tgt := &fakeGroupLister{}
	link, secrets := s2dDestLink(), &fakeSecretChecker{}

	plan, err := s2dDestEngine(link, secrets, src, tgt).Run(context.Background(), s2dDestIn)
	require.NoError(t, err)
	require.False(t, plan.Report.Refused(), "%+v", plan.Report.Preconditions)
	assert.True(t, plan.GroupsMove)
	require.NotNil(t, plan.Artifacts)
	assert.NotEmpty(t, plan.Artifacts.FenceRules)
	assert.NotEmpty(t, plan.GatewayYAML)
	assert.Equal(t, 1, link.statusCalls, "destination mode reads the link's mirrors")
	assert.Equal(t, 1, src.calls)
	assert.Equal(t, 1, src.trackedN)
	assert.Equal(t, 1, tgt.calls)
	assert.Zero(t, tgt.trackedN, "committed topics are read on the source only")
	assert.NotNil(t, secrets.calledWith, "a static route's staged secrets are still checked")
	var warned bool
	for _, w := range plan.Report.Warnings {
		warned = warned || strings.Contains(w, "payments")
	}
	assert.True(t, warned, "the unmirrored payments topic is warned about: %q", plan.Report.Warnings)
}

// TestEngineRun_StaticToDynamicDestination_RefusesAnOffLinkCommit: the source
// groups' committed topics reach the group rule.
func TestEngineRun_StaticToDynamicDestination_RefusesAnOffLinkCommit(t *testing.T) {
	src := &fakeGroupLister{
		groups:  []types.ConsumerGroupListing{{GroupID: "mixed-app"}},
		tracked: map[string][]string{"mixed-app": {"orders", "payments"}},
	}
	plan, err := s2dDestEngine(s2dDestLink(), &fakeSecretChecker{}, src, &fakeGroupLister{}).Run(context.Background(), s2dDestIn)
	require.NoError(t, err)
	require.True(t, plan.Report.Refused())
	var detail string
	for _, p := range plan.Report.Preconditions {
		if p.Name == reconcile.GroupScopeCheckName && !p.OK {
			detail = p.Detail
		}
	}
	assert.Contains(t, detail, "mixed-app (payments)")
}

// TestEngineRun_StaticToDynamicDestination_SkipsSourceGroupReadsWhenAProbeDenied:
// as for d2s, a denied DESCRIBE probe refuses before the source groups are
// listed, so a filtered credential cannot turn the refusal into an error.
func TestEngineRun_StaticToDynamicDestination_SkipsSourceGroupReadsWhenAProbeDenied(t *testing.T) {
	boom := errors.New("GROUP_AUTHORIZATION_FAILED")
	src := &fakeGroupLister{denied: true, err: boom, trackedErr: boom}
	plan, err := s2dDestEngine(s2dDestLink(), &fakeSecretChecker{}, src, &fakeGroupLister{}).Run(context.Background(), s2dDestIn)
	require.NoError(t, err)
	assert.Zero(t, src.calls)
	assert.Zero(t, src.trackedN)
	require.True(t, plan.Report.Refused())
}

func TestEngineRun_StaticToDynamicDestination_WithoutGroupListersIsAnError(t *testing.T) {
	eng := NewReconciliationEngine(NewGatewayFile(s2dFixture, "migration-route"),
		&fakeLister{}, &fakeLister{}, s2dDestLink(), &fakeSecretChecker{})
	_, err := eng.Run(context.Background(), s2dDestIn)
	require.Error(t, err)
}

func TestEngineRun_StaticToDynamicDestination_Spans(t *testing.T) {
	rec := tracingtest.Install(t)
	src := &fakeGroupLister{groups: []types.ConsumerGroupListing{{GroupID: "a"}}, tracked: map[string][]string{"a": {"orders"}}}
	ctx, parent := tracing.Start(context.Background(), "test", "migplan.reconcile")
	_, err := s2dDestEngine(s2dDestLink(), &fakeSecretChecker{}, src, &fakeGroupLister{}).Run(ctx, s2dDestIn)
	parent.End()
	require.NoError(t, err)
	spans := tracingtest.Spans(rec)
	children := tracingtest.Children(spans, tracingtest.Find(t, spans, "migplan.reconcile"))
	assert.Equal(t, []string{"migplan.gather_facts", "groupoffsets.list_groups", "migplan.committed_topics"}, tracingtest.Names(children))
}

// dynDestGatewayConfig is dynGatewayConfig with coordination.group pinned on
// the target domain "cc": a destination-coordinated route.
func dynDestGatewayConfig() *reconcile.GatewayConfig {
	gw := dynGatewayConfig()
	gw.Route.Rules = map[string]any{"routing": map[string]any{
		"coordination": map[string]any{"group": "cc"},
		"default":      "msk",
	}}
	return gw
}

// tbmGroupEngine is a TBM engine over gw with "orders" on the link (and the
// batch) and "payments" a source topic that is not.
func tbmGroupEngine(gw *reconcile.GatewayConfig) *ReconciliationEngine {
	return NewReconciliationEngine(
		&fakeGateway{gw: gw},
		&fakeLister{topics: []string{"orders", "payments"}},
		&fakeLister{topics: []string{"orders"}},
		&fakeLink{ls: &LinkStatus{
			Mirrors:     map[string]reconcile.MirrorState{"orders": reconcile.MirrorActive},
			LinkMirrors: []reconcile.LinkMirror{{SourceTopic: "orders", MirrorTopic: "orders", State: reconcile.MirrorActive, Status: "ACTIVE"}},
		}},
		&fakeSecretChecker{},
	)
}

var tbmIn = reconcile.ReconcileInput{Topics: []string{"orders"}, Route: "migration-route", TargetDomain: "cc", Type: reconcile.TypeDynamic}

func TestRunDynamic_DestinationCoordination_WarnsOnOffLinkGroup(t *testing.T) {
	src := &fakeGroupLister{
		groups:  []types.ConsumerGroupListing{{GroupID: "payments-app"}},
		tracked: map[string][]string{"payments-app": {"payments"}},
	}
	plan, err := tbmGroupEngine(dynDestGatewayConfig()).WithGroupListers(src, &fakeGroupLister{}).Run(context.Background(), tbmIn)
	require.NoError(t, err)
	require.False(t, plan.Report.Refused(), "%+v", plan.Report.Preconditions)
	require.NotNil(t, plan.Artifacts, "the plan still proceeds")
	var found bool
	for _, w := range plan.Report.Warnings {
		if strings.Contains(w, "payments-app") && strings.Contains(w, "payments") {
			found = true
		}
	}
	assert.True(t, found, "want an off-link group warning, got %v", plan.Report.Warnings)
}

func TestRunDynamic_DestinationCoordination_NoListers_Skipped(t *testing.T) {
	plan, err := tbmGroupEngine(dynDestGatewayConfig()).Run(context.Background(), tbmIn)
	require.NoError(t, err)
	require.False(t, plan.Report.Refused(), "%+v", plan.Report.Preconditions)
	require.NotNil(t, plan.Artifacts)
	var found bool
	for _, p := range plan.Report.Preconditions {
		if strings.Contains(p.Detail, "could not check consumer groups") {
			found = true
			assert.True(t, p.Skipped)
			assert.True(t, p.OK)
		}
	}
	assert.True(t, found, "want a skipped group precondition, got %+v", plan.Report.Preconditions)
}

func TestRunDynamic_DestinationCoordination_FactoryFailure_Skipped(t *testing.T) {
	eng := tbmGroupEngine(dynDestGatewayConfig()).WithGroupListerFactory(func() (GroupLister, GroupLister, io.Closer, error) {
		return nil, nil, nil, errors.New("no credentials")
	})
	plan, err := eng.Run(context.Background(), tbmIn)
	require.NoError(t, err)
	require.False(t, plan.Report.Refused())
	var found bool
	for _, p := range plan.Report.Preconditions {
		if p.Skipped && strings.Contains(p.Detail, "could not check consumer groups") && strings.Contains(p.Detail, "no credentials") {
			found = true
		}
	}
	assert.True(t, found, "%+v", plan.Report.Preconditions)
}

func TestRunDynamic_SourceCoordination_ReadsNoGroups(t *testing.T) {
	src, tgt := &fakeGroupLister{}, &fakeGroupLister{}
	eng := tbmGroupEngine(dynGatewayConfig()).WithGroupListers(src, tgt).
		WithGroupListerFactory(func() (GroupLister, GroupLister, io.Closer, error) {
			t.Fatal("a source-coordinated run must not build group listers")
			return nil, nil, nil, nil
		})
	plan, err := eng.Run(context.Background(), tbmIn)
	require.NoError(t, err)
	require.False(t, plan.Report.Refused())
	assert.Zero(t, src.calls+src.trackedN+tgt.calls+tgt.trackedN)
	for _, p := range plan.Report.Preconditions {
		assert.False(t, p.Skipped, "%+v", p)
	}
}

func TestRunStatic_ReadsNoGroups(t *testing.T) {
	src, tgt := &fakeGroupLister{}, &fakeGroupLister{}
	eng := NewReconciliationEngine(
		&fakeGateway{gw: staticGatewayConfig()},
		&fakeLister{topics: []string{"orders"}},
		&fakeLister{topics: []string{"orders"}},
		&fakeLink{ls: &LinkStatus{Mirrors: map[string]reconcile.MirrorState{"orders": reconcile.MirrorActive}}},
		&fakeSecretChecker{},
	).WithGroupListers(src, tgt).
		WithGroupListerFactory(func() (GroupLister, GroupLister, io.Closer, error) {
			t.Fatal("a static run must not build group listers")
			return nil, nil, nil, nil
		})
	in := tbmIn
	in.Type = reconcile.TypeStatic
	_, err := eng.Run(context.Background(), in)
	require.NoError(t, err)
	assert.Zero(t, src.calls+src.trackedN+tgt.calls+tgt.trackedN)
}

// A direct conversion (coordination already on the destination) moves no
// group, so the run lists no source group and leans on no group permission:
// a credential that cannot describe groups still plans.
func TestEngineRun_DirectConversionReadsNoGroupsAndNeedsNoGroupPermission(t *testing.T) {
	gw := convertEngineGateway()
	gw.Route.Rules["routing"].(map[string]any)["coordination"].(map[string]any)["group"] = "cc"
	src := &fakeGroupLister{denied: true, groups: []types.ConsumerGroupListing{{GroupID: "orders-app"}}}
	tgt := &fakeGroupLister{denied: true, commitDenied: true}
	eng := convertEngine(src, tgt)
	eng.gateway = &fakeGateway{gw: gw}

	plan, err := eng.Run(context.Background(), convertIn)
	if err != nil {
		t.Fatal(err)
	}
	if plan.GroupsMove {
		t.Fatal("GroupsMove = true on a destination-coordinated route")
	}
	if plan.Report.Refused() {
		t.Fatalf("a direct conversion must not refuse on group permissions or a bogus partition-count read, got %+v", plan.Report.Preconditions)
	}
	if src.calls != 0 || tgt.calls != 0 || src.trackedN != 0 {
		t.Errorf("ListGroups %d/%d, CommittedTopics %d: a direct conversion reads no group", src.calls, tgt.calls, src.trackedN)
	}
}
