package migplan

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/IBM/sarama"
	"github.com/confluentinc/kcp/internal/manifest"
	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func gm(name, target string, tgs []manifest.TopicGroupEntry) *manifest.GatewayMigration {
	g := &manifest.GatewayMigration{}
	g.Spec.DynamicMigration = &manifest.DynamicMigration{
		Route:      manifest.RouteRef{Name: name, TargetStreamingDomain: target},
		TopicGroup: tgs,
	}
	return g
}

// asConversion turns g into a dynamicToStaticConversion on the same route.
func asConversion(g *manifest.GatewayMigration) {
	route := g.Spec.DeclaredRoute()
	g.Spec.StaticMigration, g.Spec.DynamicMigration, g.Spec.StaticToDynamicConversion = nil, nil, nil
	g.Spec.DynamicToStaticConversion = &manifest.DynamicToStaticConversion{Route: route}
}

// asS2DConversion turns g into a staticToDynamicConversion on the same route.
func asS2DConversion(g *manifest.GatewayMigration) {
	route := g.Spec.DeclaredRoute()
	g.Spec.StaticMigration, g.Spec.DynamicMigration, g.Spec.DynamicToStaticConversion = nil, nil, nil
	g.Spec.StaticToDynamicConversion = &manifest.StaticToDynamicConversion{Route: route}
}

// asStatic turns g into a staticMigration with the same route and topic group.
func asStatic(g *manifest.GatewayMigration) {
	route, tg := g.Spec.DeclaredRoute(), g.Spec.DeclaredTopicGroup()
	g.Spec.DynamicMigration, g.Spec.DynamicToStaticConversion, g.Spec.StaticToDynamicConversion = nil, nil, nil
	g.Spec.StaticMigration = &manifest.StaticMigration{Route: route, TopicGroup: tg}
}

func strs(s ...string) *[]string { return &s }

func TestBuildReconcileInput(t *testing.T) {
	in, err := buildReconcileInput(gm("migration-route", "cc", []manifest.TopicGroupEntry{{
		Topics:        strs("a", "b"),
		TopicPatterns: strs("team-.*"),
	}}))
	if err != nil {
		t.Fatal(err)
	}
	if in.Route != "migration-route" || in.TargetDomain != "cc" {
		t.Errorf("route/target = %q/%q", in.Route, in.TargetDomain)
	}
	if len(in.Topics) != 2 || len(in.TopicPatterns) != 1 {
		t.Errorf("topics/patterns = %v / %v", in.Topics, in.TopicPatterns)
	}
	if in.PauseConsumerOffsetSync {
		t.Error("PauseConsumerOffsetSync must be false when the manifest does not opt in")
	}
}

func TestBuildReconcileInput_CarriesOffsetSyncPause(t *testing.T) {
	for _, c := range []struct {
		baseline    string
		wantEnabled bool
	}{
		{manifest.OffsetSyncBaselineEnabled, true},
		{manifest.OffsetSyncBaselineDisabled, false},
	} {
		t.Run(c.baseline, func(t *testing.T) {
			g := gm("migration-route", "cc", []manifest.TopicGroupEntry{{Topics: strs("a")}})
			asStatic(g)
			g.Spec.StaticMigration.ConsumerOffsetSync = &manifest.OffsetSyncPause{Pause: true, Baseline: c.baseline}
			in, err := buildReconcileInput(g)
			if err != nil {
				t.Fatal(err)
			}
			if !in.PauseConsumerOffsetSync {
				t.Error("PauseConsumerOffsetSync must carry the manifest's opt-in")
			}
			if in.OffsetSyncBaselineEnabled != c.wantEnabled {
				t.Errorf("OffsetSyncBaselineEnabled = %v, want %v", in.OffsetSyncBaselineEnabled, c.wantEnabled)
			}
		})
	}
}

func TestBuildReconcileInputValidation(t *testing.T) {
	cases := []struct {
		name   string
		route  string
		target string
		tgs    []manifest.TopicGroupEntry
	}{
		{"zero topicGroups", "r", "cc", nil},
		{"more than one topicGroup", "r", "cc", []manifest.TopicGroupEntry{
			{Topics: strs("a")},
			{Topics: strs("b")},
		}},
		{"missing route", "", "cc", []manifest.TopicGroupEntry{{Topics: strs("a")}}},
		{"missing targetStreamingDomain", "r", "", []manifest.TopicGroupEntry{{Topics: strs("a")}}},
		{"no topics or patterns", "r", "cc", []manifest.TopicGroupEntry{{}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := buildReconcileInput(gm(c.route, c.target, c.tgs)); err == nil {
				t.Errorf("%s must error", c.name)
			}
		})
	}
}

func TestNewResult(t *testing.T) {
	// success: artifacts mapped, not refused, no reasons
	ok := newResult(&reconcile.Plan{
		Report: reconcile.Report{Migratable: []reconcile.TopicVerdict{{Topic: "a"}}},
		Artifacts: &reconcile.Artifacts{
			PromoteTopics:      []string{"a", "b"},
			AwaitStopped:       []string{"b"},
			FenceRules:         []byte("fence-yaml"),
			SwitchoverRules:    []byte("switch-yaml"),
			RollbackFenceRules: []byte("rollback-fence-yaml"),
			RollbackAllowed:    true,
			FencedAtStart:      true,
			MigrateTopics:      []string{"a", "b", "c"},
		},
		GatewayYAML: "gw-yaml",
		Mode:        "static",
	})
	if ok.Refused {
		t.Error("a plan with artifacts must not be Refused")
	}
	if ok.FenceYAML != "fence-yaml" || ok.SwitchoverYAML != "switch-yaml" || ok.RollbackFenceYAML != "rollback-fence-yaml" {
		t.Errorf("artifact strings = %q / %q / %q", ok.FenceYAML, ok.SwitchoverYAML, ok.RollbackFenceYAML)
	}
	if !ok.RollbackAllowed {
		t.Error("RollbackAllowed must mirror the plan's")
	}
	if !ok.FencedAtStart {
		t.Error("FencedAtStart must mirror the plan's")
	}
	if len(ok.MigrateTopics) != 3 {
		t.Errorf("MigrateTopics = %v, want the plan's [a b c]", ok.MigrateTopics)
	}
	if ok.GatewayYAML != "gw-yaml" {
		t.Errorf("GatewayYAML = %q, want gw-yaml", ok.GatewayYAML)
	}
	if len(ok.PromoteTopics) != 2 || len(ok.Reasons) != 0 {
		t.Errorf("topics=%v reasons=%v", ok.PromoteTopics, ok.Reasons)
	}
	if len(ok.AwaitStopped) != 1 || ok.AwaitStopped[0] != "b" {
		t.Errorf("AwaitStopped = %v, want [b] (the resume await subset must map onto the Result)", ok.AwaitStopped)
	}
	if ok.Mode != "static" {
		t.Errorf("Mode = %q, want static (must mirror plan.Mode)", ok.Mode)
	}
	if ok.RestoreOffsetSync {
		t.Error("RestoreOffsetSync must be false when the report does not owe a restore")
	}
	if ok.NothingToDo {
		t.Error("a plan with artifacts must not be NothingToDo")
	}

	// nothing to do: the plan's verdict is carried onto the Result as-is.
	noop := newResult(&reconcile.Plan{
		Report:      reconcile.Report{Unchanged: []reconcile.TopicVerdict{{Topic: "a"}}},
		NothingToDo: true,
		Mode:        "dynamic",
	})
	if !noop.NothingToDo || noop.Refused {
		t.Errorf("NothingToDo=%v Refused=%v, want true/false", noop.NothingToDo, noop.Refused)
	}

	// a restore owed with no topic left: no artifacts, but the verdict is carried.
	restore := newResult(&reconcile.Plan{
		Report: reconcile.Report{Unchanged: []reconcile.TopicVerdict{{Topic: "a"}}, RestoreOffsetSync: true},
		Mode:   "static",
	})
	if !restore.RestoreOffsetSync || restore.Refused {
		t.Errorf("RestoreOffsetSync=%v Refused=%v, want true/false", restore.RestoreOffsetSync, restore.Refused)
	}
	if restore.FenceYAML != "" || restore.SwitchoverYAML != "" || len(restore.PromoteTopics) != 0 {
		t.Error("a restore-only plan must carry no fence, switchover or promote work")
	}

	// refused: nil artifacts, Refused true, reasons from failed checks + fail-fast,
	// but the pulled gateway YAML is still carried (the pull precedes the checks).
	ref := newResult(&reconcile.Plan{
		Report: reconcile.Report{
			Preconditions: []reconcile.PreconditionResult{{Name: "route is dynamic", OK: false, Detail: "is static"}},
			FailFast:      []reconcile.TopicVerdict{{Topic: "x", Reason: "not on the cluster link"}},
		},
		GatewayYAML: "gw-yaml",
	})
	if !ref.Refused {
		t.Error("a refused plan must have Refused=true")
	}
	if ref.FenceYAML != "" || ref.RollbackFenceYAML != "" || ref.RollbackAllowed || len(ref.PromoteTopics) != 0 {
		t.Error("a refused plan must carry no artifacts")
	}
	if ref.GatewayYAML != "gw-yaml" {
		t.Errorf("a refused plan must still carry the pulled GatewayYAML, got %q", ref.GatewayYAML)
	}
	if len(ref.Reasons) != 2 {
		t.Fatalf("expected 2 reasons, got %v", ref.Reasons)
	}
	if ref.Reasons[0] != "route is dynamic: is static" || ref.Reasons[1] != "x: not on the cluster link" {
		t.Errorf("reasons = %v", ref.Reasons)
	}
}

// homeWithFakeKubeconfig points $HOME at a temp dir whose .kube/config names an
// unreachable API server, and marks the process as not in a pod, so a client
// built from the home kubeconfig fails to connect rather than to configure.
func homeWithFakeKubeconfig(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".kube"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".kube", "config"), []byte(`apiVersion: v1
kind: Config
clusters:
- name: fake
  cluster:
    server: https://127.0.0.1:1
contexts:
- name: fake
  context: {cluster: fake, user: fake}
current-context: fake
users:
- name: fake
  user: {token: fake}
`), 0o600))
	t.Setenv("HOME", home)
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
}

// TestBuildGatewaySource_UnsetKubeconfigOffAPodUsesTheHomeKubeconfig: with
// spec.gateway.kubeconfig unset outside a pod, reconcile's gateway pull uses
// ~/.kube/config — it reaches for the API server named there — instead of
// failing to build a client at all.
func TestBuildGatewaySource_UnsetKubeconfigOffAPodUsesTheHomeKubeconfig(t *testing.T) {
	homeWithFakeKubeconfig(t)
	g := &manifest.GatewayMigration{}
	g.Spec.Gateway.Namespace = "confluent"
	g.Spec.Gateway.CrName = "my-gateway"

	src, err := buildGatewaySource(g, "migration-route", false)
	require.NoError(t, err)
	_, err = src.Load(context.Background())

	require.Error(t, err, "the fake API server is unreachable")
	assert.NotContains(t, err.Error(), "no configuration has been provided", "the home kubeconfig must be used")
	assert.Contains(t, err.Error(), "127.0.0.1:1", "the client must call the API server named in ~/.kube/config")
}

// TestBuildSecretExistenceChecker_UnsetKubeconfigOffAPodUsesTheHomeKubeconfig:
// the same default for reconcile's staged-secret check.
func TestBuildSecretExistenceChecker_UnsetKubeconfigOffAPodUsesTheHomeKubeconfig(t *testing.T) {
	homeWithFakeKubeconfig(t)
	g := &manifest.GatewayMigration{}
	g.Spec.Gateway.Namespace = "confluent"

	svc, err := buildGatewayService(g)
	require.NoError(t, err)
	checker := buildSecretExistenceChecker(g, svc)
	_, _, err = checker.MissingSecrets(context.Background(), []string{"s"})

	require.Error(t, err, "the fake API server is unreachable")
	assert.NotContains(t, err.Error(), "no configuration has been provided", "the home kubeconfig must be used")
	assert.Contains(t, err.Error(), "127.0.0.1:1", "the client must call the API server named in ~/.kube/config")
}

func TestBuildReconcileInput_Conversion(t *testing.T) {
	g := gm("migration-route", "cc", nil)
	asConversion(g)
	g.Spec.Target.ClusterID = "lkc-123"

	in, err := buildReconcileInput(g)

	require.NoError(t, err)
	assert.Equal(t, reconcile.ReconcileInput{
		Route: "migration-route", TargetDomain: "cc", TargetClusterID: "lkc-123",
		Type: reconcile.TypeDynamicToStatic, OffsetSyncBaselineEnabled: true,
	}, in)
}

func TestBuildReconcileInput_ConversionStillNeedsRouteAndTarget(t *testing.T) {
	for _, c := range []struct{ route, target string }{{"", "cc"}, {"r", ""}} {
		g := gm(c.route, c.target, nil)
		asConversion(g)
		_, err := buildReconcileInput(g)
		assert.Error(t, err, "route=%q target=%q", c.route, c.target)
	}
}

// targetGM builds a manifest whose destination Kafka leg resolves from a
// credentials file with the given body.
func targetGM(t *testing.T, credsBody string) *manifest.GatewayMigration {
	t.Helper()
	p := filepath.Join(t.TempDir(), "dest-kafka-creds.yaml")
	require.NoError(t, os.WriteFile(p, []byte(credsBody), 0600))
	g := gm("migration-route", "cc", nil)
	g.Spec.Target.Kafka = &manifest.TargetKafka{
		BootstrapServers:   []string{"pkc-1.example:9092"},
		ClusterCredentials: manifest.CredentialsRef{Path: p},
	}
	return g
}

// A Confluent Cloud destination over sasl_plain with neither ca_cert nor an
// explicit tls signal still dials SASL_SSL.
func TestTargetConn_SASLPlainWithoutCACertForcesTLS(t *testing.T) {
	conn, err := targetConn(targetGM(t, "sasl_plain:\n  username: CC_KEY\n  password: CC_SECRET\n"))
	require.NoError(t, err)
	require.NotNil(t, conn.AuthMethod.SASLPlain)
	assert.True(t, conn.AuthMethod.SASLPlain.UseTLS, "a sasl_plain destination with no ca_cert and no tls must dial TLS")
	assert.Equal(t, []string{"pkc-1.example:9092"}, conn.BootstrapServers)
}

// A sasl_plain destination with a ca_cert already selects TLS through the CA;
// targetConn leaves it exactly as configured.
func TestTargetConn_SASLPlainWithCACertIsLeftAlone(t *testing.T) {
	ca := filepath.Join(t.TempDir(), "dest-ca.pem")
	require.NoError(t, os.WriteFile(ca, []byte("pem"), 0600))

	conn, err := targetConn(targetGM(t, "sasl_plain:\n  username: CC_KEY\n  password: CC_SECRET\n  ca_cert: "+ca+"\n"))
	require.NoError(t, err)
	require.NotNil(t, conn.AuthMethod.SASLPlain)
	assert.Equal(t, ca, conn.AuthMethod.SASLPlain.CACert)
	assert.False(t, conn.AuthMethod.SASLPlain.UseTLS, "a ca_cert destination must not have UseTLS forced on")
}

// The same API-key file dials the same transport as a Confluent Cloud source
// and as the destination.
func TestSourceConn_ConfluentCloudSourceDialsTLSLikeTheTarget(t *testing.T) {
	g := targetGM(t, "sasl_plain:\n  username: CC_KEY\n  password: CC_SECRET\n")
	g.Spec.Source = manifest.GatewaySource{
		Type:             manifest.SourceConfluentCloud,
		BootstrapServers: []string{"pkc-2.example:9092"},
		Credentials:      g.Spec.Target.Kafka.ClusterCredentials,
	}

	src, err := sourceConn(g)
	require.NoError(t, err)
	tgt, err := targetConn(g)
	require.NoError(t, err)
	require.NotNil(t, src.AuthMethod.SASLPlain)
	assert.True(t, src.AuthMethod.SASLPlain.UseTLS)
	assert.Equal(t, tgt.AuthMethod, src.AuthMethod)
}

func TestBuildReconcileInput_IsTheInternalBuilder(t *testing.T) {
	g := gm("migration-route", "cc", nil)
	asConversion(g)

	got, err := BuildReconcileInput(g)
	require.NoError(t, err)
	want, err := buildReconcileInput(g)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestBuildConvertProviders_ABadManifestIsAnErrorAndOpensNothing(t *testing.T) {
	homeWithFakeKubeconfig(t)
	g := gm("migration-route", "cc", nil)
	asConversion(g)
	g.Spec.Gateway.Namespace = "confluent"
	g.Spec.Gateway.CrName = "my-gateway"

	_, closer, err := BuildConvertProviders(g)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "spec.target.kafka: required")
	assert.Nil(t, closer, "nothing is handed back to close on failure")
}

func TestClosers_ClosesEveryOneInReverseAndJoinsTheErrors(t *testing.T) {
	var order []string
	mk := func(name string, err error) io.Closer {
		return closerFunc(func() error { order = append(order, name); return err })
	}
	boom := errors.New("boom")
	err := closers{mk("a", nil), mk("b", boom), mk("c", nil)}.Close()
	assert.Equal(t, []string{"c", "b", "a"}, order)
	assert.ErrorIs(t, err, boom)
}

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

// Decision 22: Reconcile's conversion path builds its providers through
// BuildConvertProviders, so a manifest that cannot build them fails both the
// same way, before any live read.
func TestReconcile_AConversionBuildsItsProvidersLikeVerifyFence(t *testing.T) {
	homeWithFakeKubeconfig(t)
	g := gm("migration-route", "cc", nil)
	asConversion(g)
	g.Spec.Gateway.Namespace = "confluent"
	g.Spec.Gateway.CrName = "my-gateway"

	_, _, wantErr := BuildConvertProviders(g)
	require.Error(t, wantErr)

	_, err := Reconcile(context.Background(), g, WithOutput(io.Discard))

	require.Error(t, err)
	assert.Equal(t, wantErr.Error(), err.Error())
}

func TestBuildReconcileInput_TypePerSection(t *testing.T) {
	g := gm("migration-route", "cc", []manifest.TopicGroupEntry{{Topics: strs("t1")}})

	in, err := buildReconcileInput(g)
	require.NoError(t, err)
	require.Equal(t, reconcile.TypeDynamic, in.Type)
	require.Equal(t, []string{"t1"}, in.Topics)

	asStatic(g)
	g.Spec.StaticMigration.ConsumerOffsetSync = &manifest.OffsetSyncPause{Pause: true, Baseline: manifest.OffsetSyncBaselineDisabled}
	in, err = buildReconcileInput(g)
	require.NoError(t, err)
	require.Equal(t, reconcile.TypeStatic, in.Type)
	require.True(t, in.PauseConsumerOffsetSync)
	require.False(t, in.OffsetSyncBaselineEnabled)

	asConversion(g)
	in, err = buildReconcileInput(g)
	require.NoError(t, err)
	require.Equal(t, reconcile.TypeDynamicToStatic, in.Type)
	require.Empty(t, in.Topics, "a conversion carries no topic selection")

	asS2DConversion(g)
	in, err = buildReconcileInput(g)
	require.NoError(t, err)
	require.Equal(t, reconcile.TypeStaticToDynamic, in.Type)
	require.Empty(t, in.Topics, "a conversion carries no topic selection")
}

func TestBuildReconcileInput_NoDeclaredTypeErrors(t *testing.T) {
	g := gm("migration-route", "cc", []manifest.TopicGroupEntry{{Topics: strs("t1")}})
	g.Spec.DynamicMigration = nil
	_, err := buildReconcileInput(g)
	require.ErrorContains(t, err, "exactly one of staticMigration, dynamicMigration, dynamicToStaticConversion, staticToDynamicConversion")
}

// TestBuildGatewaySourcePodCheck: the pod check is wired only when asked for,
// on the manifest's /config port. BuildConvertProviders (d2s verify_fence)
// passes false through buildConvertProviders; it dials Kafka, so it cannot run
// here and that one-line call is the thing to read.
func TestBuildGatewaySourcePodCheck(t *testing.T) {
	homeWithFakeKubeconfig(t)
	g := gm("migration-route", "cc", nil)
	g.Spec.DynamicMigration.Policies.GatewayConfigPort = 9999
	g.Spec.Gateway.Namespace = "confluent"
	g.Spec.Gateway.CrName = "my-gateway"

	with, err := buildGatewaySource(g, "migration-route", true)
	require.NoError(t, err)
	live, ok := with.(*GatewayLive)
	require.True(t, ok)
	assert.NotNil(t, live.podCheck)
	assert.Equal(t, 9999, live.podPort)

	without, err := buildGatewaySource(g, "migration-route", false)
	require.NoError(t, err)
	live, ok = without.(*GatewayLive)
	require.True(t, ok)
	assert.Nil(t, live.podCheck)
}

// WithGatewayService: an injected service is the one the CR read runs over and
// nothing is built (a manifest whose kubeconfig cannot resolve still wires);
// with no option migplan builds its own, and reports that failure as before.
func TestWireGatewayAndSecrets_UsesTheInjectedServiceAndBuildsNone(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	g := gm("migration-route", "cc", nil)
	g.Spec.Gateway.Kubeconfig = "~/kube"
	injected := gateway.NewK8sService("")

	var o reconcileOptions
	WithGatewayService(injected)(&o)
	gw, secrets, err := wireGatewayAndSecrets(g, o, "migration-route", true)

	require.NoError(t, err, "nothing is built, so the unresolvable kubeconfig is never read")
	live, ok := gw.(*GatewayLive)
	require.True(t, ok)
	assert.Same(t, injected, live.svc)
	assert.NotNil(t, secrets)

	_, _, err = wireGatewayAndSecrets(g, reconcileOptions{}, "migration-route", true)
	require.Error(t, err, "with no injected service migplan builds its own")
	assert.Contains(t, err.Error(), "spec.gateway.kubeconfig")
}

func reversibleGM(t *testing.T) *manifest.GatewayMigration {
	t.Helper()
	dir := t.TempDir()
	write := func(name, body string) manifest.CredentialsRef {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
		return manifest.CredentialsRef{Path: p}
	}
	g := &manifest.GatewayMigration{}
	g.Spec.Source = manifest.GatewaySource{Type: manifest.SourceConfluentPlatform, ClusterID: "src-id", RestEndpoint: "http://src-rest:8090",
		BootstrapServers: []string{"src:9092"}, Credentials: write("src.yaml", "unauthenticated_plaintext:\n  use: true\n")}
	g.Spec.Target = manifest.GatewayTarget{Type: manifest.TargetConfluentPlatform, ClusterID: "tgt-id",
		Kafka: &manifest.TargetKafka{RestEndpoint: "http://tgt-rest:8090", BootstrapServers: []string{"tgt:9092"}}}
	g.Spec.ClusterLink = manifest.GatewayClusterLink{Name: "rev-link",
		LinkCredentials:       write("link.yaml", "api_key: TGT_KEY\napi_secret: TGT_SECRET\n"),
		SourceLinkCredentials: write("source-link.yaml", "api_key: SRC_KEY\napi_secret: SRC_SECRET\n")}
	g.Spec.ReversibleStaticMigration = &manifest.ReversibleStaticMigration{
		Route:      manifest.ReversibleRouteRef{Name: "migration-route", StreamingDomains: []manifest.ReversibleStreamingDomain{{Name: "cp", ClusterID: "src-id"}, {Name: "cc", ClusterID: "tgt-id"}}},
		WritableOn: "cc",
		TopicGroup: []manifest.TopicGroupEntry{{Topics: strs("a", "b"), TopicPatterns: strs(`rev\..*`)}},
	}
	return g
}

func TestBuildReversibleInput_FromManifest(t *testing.T) {
	in, err := buildReversibleInput(reversibleGM(t))
	require.NoError(t, err)
	assert.Equal(t, reconcile.ReversibleInput{
		Topics:          []string{"a", "b"},
		TopicPatterns:   []string{`rev\..*`},
		Route:           "migration-route",
		LinkName:        "rev-link",
		SourceDomain:    "cp",
		TargetDomain:    "cc",
		WritableOn:      "cc",
		SourceClusterID: "src-id",
		TargetClusterID: "tgt-id",
	}, in)
}

func TestBuildReversibleInput_OffsetSyncOnlyWithPause(t *testing.T) {
	baseline := manifest.ReversibleOffsetSyncBaseline{Source: "enabled", Target: "disabled"}
	for _, tc := range []struct {
		name string
		cos  *manifest.ReversibleOffsetSync
		want *reconcile.OffsetSyncBaseline
	}{
		{"no block", nil, nil},
		{"baseline without pause is inert", &manifest.ReversibleOffsetSync{Baseline: baseline}, nil},
		{"pause with baseline", &manifest.ReversibleOffsetSync{Pause: true, Baseline: baseline}, &reconcile.OffsetSyncBaseline{Source: true, Target: false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := reversibleGM(t)
			g.Spec.ReversibleStaticMigration.ConsumerOffsetSync = tc.cos
			in, err := buildReversibleInput(g)
			require.NoError(t, err)
			assert.Equal(t, tc.want, in.OffsetSync)
		})
	}
}

func TestBuildReversibleInput_EntryOrderIsIrrelevant(t *testing.T) {
	g := reversibleGM(t)
	r := &g.Spec.ReversibleStaticMigration.Route
	r.StreamingDomains[0], r.StreamingDomains[1] = r.StreamingDomains[1], r.StreamingDomains[0]
	in, err := buildReversibleInput(g)
	require.NoError(t, err)
	assert.Equal(t, "cp", in.SourceDomain)
	assert.Equal(t, "cc", in.TargetDomain)
}

func TestBuildReversibleInput_RollbackKeepsDomains(t *testing.T) {
	g := reversibleGM(t)
	g.Spec.ReversibleStaticMigration.WritableOn = "cp"
	in, err := buildReversibleInput(g)
	require.NoError(t, err)
	assert.Equal(t, "cp", in.SourceDomain)
	assert.Equal(t, "cc", in.TargetDomain)
	assert.Equal(t, "cp", in.WritableOn)
}

func TestBuildReversibleInput_NeedsOneTopicGroup(t *testing.T) {
	g := reversibleGM(t)
	g.Spec.ReversibleStaticMigration.TopicGroup = nil
	_, err := buildReversibleInput(g)
	require.ErrorContains(t, err, "spec.reversibleStaticMigration.topicGroup")
}

func TestBuildReconcileInput_ReversibleIsAnInternalError(t *testing.T) {
	_, err := buildReconcileInput(reversibleGM(t))
	require.ErrorContains(t, err, "internal error: reversibleStaticMigration is reconciled through its own input")
}

func TestBuildReversibleLinkCopies_ReadOverTheWritersLegs(t *testing.T) {
	g := reversibleGM(t)
	src, tgt, err := buildReversibleLinkCopies(g)
	require.NoError(t, err)
	wantSrc, wantTgt, err := BuildReversibleLinkWriters(g)
	require.NoError(t, err)
	for name, c := range map[string]struct {
		copy LinkCopyProvider
		want ReversibleLinkWriter
	}{"source": {src, wantSrc}, "target": {tgt, wantTgt}} {
		got, ok := c.copy.(*ClusterLinkCopy)
		require.True(t, ok, name)
		assert.Equal(t, c.want.Config, got.cfg, name)
	}
	assert.NotSame(t, src.(*ClusterLinkCopy).svc, tgt.(*ClusterLinkCopy).svc, "each copy has its own REST service and HTTP client")
}

func TestBuildReversibleLinkWriters_PerSideConfig(t *testing.T) {
	src, tgt, err := BuildReversibleLinkWriters(reversibleGM(t))
	require.NoError(t, err)
	assert.Equal(t, "http://src-rest:8090", src.Config.RestEndpoint)
	assert.Equal(t, "src-id", src.Config.ClusterID)
	assert.Equal(t, "rev-link", src.Config.LinkName)
	assert.Equal(t, clusterlink.BasicAuth{Username: "SRC_KEY", Password: "SRC_SECRET"}, src.Config.Auth)
	assert.Nil(t, src.Config.Topics)
	assert.Equal(t, "http://tgt-rest:8090", tgt.Config.RestEndpoint)
	assert.Equal(t, "tgt-id", tgt.Config.ClusterID)
	assert.Equal(t, "rev-link", tgt.Config.LinkName)
	assert.Equal(t, clusterlink.BasicAuth{Username: "TGT_KEY", Password: "TGT_SECRET"}, tgt.Config.Auth)
	assert.Nil(t, tgt.Config.Topics)
	require.NotNil(t, src.Service)
	require.NotNil(t, tgt.Service)
	assert.NotSame(t, src.Service, tgt.Service, "each side has its own REST service")
}

func TestBuildReversibleLinkWriters_MissingTargetKafka(t *testing.T) {
	g := reversibleGM(t)
	g.Spec.Target.Kafka = nil
	_, _, err := BuildReversibleLinkWriters(g)
	require.EqualError(t, err, "spec.target.kafka: required")
}

func TestBuildReversibleLinkWriters_SourceCredentialsErrorNamesTheLeg(t *testing.T) {
	g := reversibleGM(t)
	g.Spec.ClusterLink.SourceLinkCredentials = manifest.CredentialsRef{Path: filepath.Join(t.TempDir(), "missing.yaml")}
	_, _, err := BuildReversibleLinkWriters(g)
	require.ErrorContains(t, err, "source REST credentials")
}

// plaintextBroker is a sarama mock broker that answers enough for an admin and
// a consumer-group client to be built against it.
func plaintextBroker(t *testing.T) string {
	t.Helper()
	mb := sarama.NewMockBroker(t, 1)
	t.Cleanup(mb.Close)
	mb.SetHandlerByMap(map[string]sarama.MockResponse{
		"ApiVersionsRequest": sarama.NewMockApiVersionsResponse(t),
		"MetadataRequest":    sarama.NewMockMetadataResponse(t).SetBroker(mb.Addr(), mb.BrokerID()).SetController(mb.BrokerID()),
	})
	return mb.Addr()
}

func TestBuildReversibleProviders_UsesSharedGatewayService(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	g := reversibleGM(t)
	g.Spec.Gateway.Kubeconfig = "~/kube"
	g.Spec.Gateway.Namespace = "confluent"
	g.Spec.Gateway.CrName = "my-gateway"
	g.Spec.Source.BootstrapServers = []string{plaintextBroker(t)}
	g.Spec.Target.Kafka.BootstrapServers = []string{plaintextBroker(t)}
	plaintext := filepath.Join(t.TempDir(), "plaintext.yaml")
	require.NoError(t, os.WriteFile(plaintext, []byte("unauthenticated_plaintext: {}\n"), 0o600))
	g.Spec.Source.Credentials = manifest.CredentialsRef{Path: plaintext}
	g.Spec.Target.Kafka.ClusterCredentials = manifest.CredentialsRef{Path: plaintext}
	injected := gateway.NewK8sService("")

	p, closer, err := BuildReversibleProviders(g, WithGatewayService(injected))

	require.NoError(t, err, "nothing is built over the kubeconfig, so the unresolvable one is never read")
	t.Cleanup(func() { _ = closer.Close() })
	live, ok := p.Gateway.(*GatewayLive)
	require.True(t, ok)
	assert.Same(t, injected, live.svc)
	assert.Nil(t, live.podCheck, "the pod check is off, as for a conversion's verify_fence")
	assert.NotNil(t, p.Secrets)
	assert.NotNil(t, p.SourceGroups)
	assert.NotNil(t, p.TargetGroups)
	assert.NotNil(t, p.SourceLink)
	assert.NotNil(t, p.TargetLink)
	assert.NotNil(t, p.Source)
	assert.NotNil(t, p.Target)
}

func TestBuildReversibleProviders_ABadManifestIsAnErrorAndOpensNothing(t *testing.T) {
	g := reversibleGM(t)
	g.Spec.Target.Kafka = nil

	_, closer, err := BuildReversibleProviders(g, WithGatewayService(gateway.NewK8sService("")))

	require.EqualError(t, err, "spec.target.kafka: required")
	assert.Nil(t, closer)
}

func TestBuildReversibleProviders_AnotherMigrationTypeIsAnError(t *testing.T) {
	g := gm("other", "cc", nil)

	_, closer, err := BuildReversibleProviders(g, WithGatewayService(gateway.NewK8sService("")))

	require.ErrorContains(t, err, "the manifest does not declare reversibleStaticMigration")
	assert.Nil(t, closer)
}

// The reversible type takes its own path: only it resolves the source REST leg.
func TestReconcile_ReversibleTakesItsOwnPath(t *testing.T) {
	g := reversibleGM(t)
	g.Spec.ClusterLink.SourceLinkCredentials = manifest.CredentialsRef{Path: filepath.Join(t.TempDir(), "missing.yaml")}
	_, err := Reconcile(context.Background(), g, WithOutput(io.Discard),
		WithGatewaySource(&fakeGateway{}), WithSecretExistenceChecker(&fakeSecretChecker{}))
	require.ErrorContains(t, err, "source REST credentials")
}

func TestReconcile_UnknownTypeErrors(t *testing.T) {
	_, err := Reconcile(context.Background(), &manifest.GatewayMigration{}, WithOutput(io.Discard))
	require.ErrorContains(t, err, "exactly one of")
}

func TestNewResult_CarriesReversal(t *testing.T) {
	rev := &reconcile.Reversal{ReverseOn: reconcile.SideTarget, Reverse: []string{"a"}}
	r := newResult(&reconcile.Plan{Mode: reconcile.ModeReversibleStatic, Reversal: rev, Artifacts: &reconcile.Artifacts{MigrateTopics: []string{"a"}}})
	assert.Same(t, rev, r.Reversal)
	assert.Equal(t, reconcile.ModeReversibleStatic, r.Mode)
	assert.Nil(t, newResult(&reconcile.Plan{Mode: reconcile.ModeStatic}).Reversal)
}

func TestNewResult_CarriesRestoreRoute(t *testing.T) {
	plan := &reconcile.Plan{Mode: reconcile.ModeConvertToDynamic, Artifacts: &reconcile.Artifacts{
		SwitchoverRules: []byte("route: converted\n"), RestoreRoute: []byte("route: start\n"), RollbackAllowed: true}}
	r := newResult(plan)
	if r.RestoreRouteYAML != "route: start\n" || r.SwitchoverYAML != "route: converted\n" || r.Mode != reconcile.ModeConvertToDynamic {
		t.Errorf("result = %+v", r)
	}
}

func TestNewResult_CarriesGroupsMove(t *testing.T) {
	for _, move := range []bool{true, false} {
		plan := &reconcile.Plan{Mode: reconcile.ModeConvertToStatic, GroupsMove: move, Artifacts: &reconcile.Artifacts{
			SwitchoverRules: []byte("route: static\n"), RestoreRoute: []byte("route: dynamic\n"), RollbackAllowed: true}}
		r := newResult(plan)
		if r.GroupsMove != move {
			t.Errorf("GroupsMove = %v, want %v", r.GroupsMove, move)
		}
		if r.RestoreRouteYAML != "route: dynamic\n" {
			t.Errorf("RestoreRouteYAML = %q, want the plan's restore route", r.RestoreRouteYAML)
		}
	}
}

func TestBuildReconcileInput_StaticToDynamicCarriesCoordination(t *testing.T) {
	g := gm("migration-route", "cc", nil)
	asS2DConversion(g)
	in, err := buildReconcileInput(g)
	require.NoError(t, err)
	assert.Equal(t, reconcile.CoordinationSource, in.Coordination, "an omitted field defaults to source")

	g.Spec.StaticToDynamicConversion.ConsumerGroupCoordination = manifest.CoordinationDestination
	in, err = buildReconcileInput(g)
	require.NoError(t, err)
	assert.Equal(t, reconcile.CoordinationDestination, in.Coordination)
}

// TestNeedsGroupListers: Reconcile wires consumer-group listers (through
// buildConvertProviders) for a dynamic-to-static conversion and for a
// destination-mode static-to-dynamic conversion only.
func TestNeedsGroupListers(t *testing.T) {
	cases := []struct {
		in   reconcile.ReconcileInput
		want bool
	}{
		{reconcile.ReconcileInput{Type: reconcile.TypeDynamicToStatic}, true},
		{reconcile.ReconcileInput{Type: reconcile.TypeStaticToDynamic, Coordination: reconcile.CoordinationDestination}, true},
		{reconcile.ReconcileInput{Type: reconcile.TypeStaticToDynamic, Coordination: reconcile.CoordinationSource}, false},
		{reconcile.ReconcileInput{Type: reconcile.TypeStaticToDynamic}, false},
		{reconcile.ReconcileInput{Type: reconcile.TypeDynamic, Coordination: reconcile.CoordinationDestination}, false},
		{reconcile.ReconcileInput{Type: reconcile.TypeStatic}, false},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, needsGroupListers(tc.in), "%s/%q", tc.in.Type, tc.in.Coordination)
	}
}

func TestOffsetSyncWorkers_StaticToDynamic(t *testing.T) {
	g := gm("migration-route", "cc", nil)
	asS2DConversion(g)
	g.Spec.StaticToDynamicConversion.Policies.OffsetSyncConcurrency = 3
	assert.Equal(t, 3, offsetSyncWorkers(g), "reconcile reads committed topics with the s2d policy's workers")
}

// A destination-mode static-to-dynamic Reconcile wires its staged-secret check over a gateway service: the
// injected one when given, else one it builds from the manifest's kubeconfig; an injected secret checker means
// none is built. The manifest has no target Kafka, so once wired the provider build fails the same way every
// time; only the unwired branch reaches the unresolvable kubeconfig.
func TestReconcile_S2DDestination_WiresTheSecretCheckOverTheRunsGatewayService(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	g := gm("migration-route", "cc", nil)
	asS2DConversion(g)
	g.Spec.StaticToDynamicConversion.ConsumerGroupCoordination = manifest.CoordinationDestination
	g.Spec.Gateway.Kubeconfig = "~/kube"
	g.Spec.Gateway.Namespace = "confluent"
	g.Spec.Gateway.CrName = "my-gateway"
	const providersErr = "spec.target.kafka: required"

	t.Run("nothing injected builds a service", func(t *testing.T) {
		_, err := Reconcile(context.Background(), g, WithOutput(io.Discard))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "spec.gateway.kubeconfig", "the unwired secret check builds a service from the kubeconfig")
	})
	t.Run("an injected service is used and none is built", func(t *testing.T) {
		_, err := Reconcile(context.Background(), g, WithGatewayService(gateway.NewK8sService("")), WithOutput(io.Discard))
		require.Error(t, err)
		assert.Contains(t, err.Error(), providersErr)
		assert.NotContains(t, err.Error(), "spec.gateway.kubeconfig")
	})
	t.Run("an injected secret checker builds no service", func(t *testing.T) {
		_, err := Reconcile(context.Background(), g,
			WithSecretExistenceChecker(&fakeSecretChecker{}),
			WithGatewaySource(NewGatewayFile(s2dFixture, "migration-route")),
			WithOutput(io.Discard))
		require.Error(t, err)
		assert.Contains(t, err.Error(), providersErr)
		assert.NotContains(t, err.Error(), "spec.gateway.kubeconfig")
	})
}

// Every declared type except reversible is reconciled by Reconcile's generic
// path; the manifests here carry no cluster config, so the run stops on a
// later I/O error, but never on "no section declared".
func TestReconcile_EveryDeclaredTypeIsRouted(t *testing.T) {
	homeWithFakeKubeconfig(t)
	for name, declare := range map[string]func(*manifest.GatewayMigration){
		"static":            asStatic,
		"dynamic":           func(*manifest.GatewayMigration) {},
		"dynamic-to-static": asConversion,
		"static-to-dynamic": asS2DConversion,
	} {
		t.Run(name, func(t *testing.T) {
			g := gm("migration-route", "cc", nil)
			declare(g)

			_, err := Reconcile(context.Background(), g, WithOutput(io.Discard))

			require.Error(t, err)
			assert.NotEqual(t, manifest.NoSectionDeclaredError().Error(), err.Error())
		})
	}
}
