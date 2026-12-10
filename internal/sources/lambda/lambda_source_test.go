package lambda

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/confluentinc/kcp/internal/lambdascan"
	"github.com/confluentinc/kcp/internal/logging"
	"github.com/confluentinc/kcp/internal/sources"
	"github.com/confluentinc/kcp/internal/state/migrate"
	"github.com/confluentinc/kcp/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	arnA = "arn:aws:kafka:us-east-1:123456789012:cluster/a/uuid-a"
	arnB = "arn:aws:kafka:us-east-1:123456789012:cluster/b/uuid-b"
	arnT = "arn:aws:kafka:us-east-1:123456789012:cluster/t/uuid-t"
)

// fakeScanner stands in for *lambdascan.Client.
type fakeScanner struct {
	calls       []string
	events      []lambdascan.Event
	deployOpts  []lambdascan.DeployOptions
	deployErr   error
	waitErr     error
	invokeErr   error
	invoke      func(ctx context.Context, ev lambdascan.Event) (*lambdascan.Result, error)
	cleanupErr  error
	cleanupCtxs []error // ctx.Err() seen by Cleanup
	creds       *aws.Credentials
	roleOpts    []lambdascan.DeployOptions
}

func (f *fakeScanner) TemporaryCredentials(context.Context) (aws.Credentials, error) {
	f.calls = append(f.calls, "creds")
	if f.creds != nil {
		return *f.creds, nil
	}
	return aws.Credentials{AccessKeyID: "ASIATEMP", SecretAccessKey: "temp-secret", SessionToken: "temp-token"}, nil
}

func (f *fakeScanner) FetchCode(context.Context, lambdascan.CodeOptions) ([]byte, error) {
	f.calls = append(f.calls, "code")
	return []byte("zip"), nil
}

func (f *fakeScanner) EnsureRole(_ context.Context, opts lambdascan.DeployOptions) (string, error) {
	f.calls = append(f.calls, "role")
	f.roleOpts = append(f.roleOpts, opts)
	return "arn:aws:iam::123456789012:role/kcp-lambda-scanner", nil
}

func (f *fakeScanner) Deploy(_ context.Context, _ string, opts lambdascan.DeployOptions) (*lambdascan.Function, error) {
	f.calls = append(f.calls, "deploy")
	f.deployOpts = append(f.deployOpts, opts)
	if f.deployErr != nil {
		return nil, f.deployErr
	}
	return &lambdascan.Function{Name: "kcp-scan-test"}, nil
}

func (f *fakeScanner) WaitActive(_ context.Context, _ string, progress func(string, time.Duration)) error {
	f.calls = append(f.calls, "wait")
	progress("Active", time.Second)
	return f.waitErr
}

func (f *fakeScanner) Invoke(ctx context.Context, _ string, ev lambdascan.Event) (*lambdascan.Result, error) {
	f.calls = append(f.calls, "invoke")
	f.events = append(f.events, ev)
	if f.invokeErr != nil {
		return nil, f.invokeErr
	}
	return f.invoke(ctx, ev)
}

func (f *fakeScanner) Cleanup(ctx context.Context, _ string) error {
	f.calls = append(f.calls, "cleanup")
	f.cleanupCtxs = append(f.cleanupCtxs, ctx.Err())
	return f.cleanupErr
}

func cluster(name, arn string) types.DiscoveredCluster {
	c := types.DiscoveredCluster{Name: name, Arn: arn, Region: "us-east-1"}
	c.AWSClientInformation.ClusterNetworking = types.ClusterNetworking{SubnetIds: []string{"subnet-" + name}, SecurityGroups: []string{"sg-" + name}}
	return c
}

func testState() *types.State {
	return &types.State{
		SchemaVersion: migrate.CurrentSchemaVersion,
		MSKSources: &types.MSKSourcesState{Regions: []types.DiscoveredRegion{{
			Name:     "us-east-1",
			Clusters: []types.DiscoveredCluster{cluster("a", arnA), cluster("b", arnB), cluster("t", arnT)},
		}}},
	}
}

func testCreds() *types.Credentials {
	return &types.Credentials{Regions: []types.RegionAuth{{Name: "us-east-1", Clusters: []types.ClusterAuth{
		{Name: "a", Arn: arnA, AuthMethod: types.AuthMethodConfig{IAM: &types.IAMConfig{Use: true}}},
		{Name: "b", Arn: arnB, AuthMethod: types.AuthMethodConfig{SASLScram: &types.SASLScramConfig{Use: true, Username: "u", Password: "pass-b"}}},
		{Name: "t", Arn: arnT, AuthMethod: types.AuthMethodConfig{TLS: &types.TLSConfig{Use: true, ClientCert: "/c.pem"}}},
	}}}}
}

// scanReturning answers like the handler: the input state with the cluster's admin info set.
func scanReturning(t *testing.T, exit int, topic string) func(context.Context, lambdascan.Event) (*lambdascan.Result, error) {
	return func(_ context.Context, ev lambdascan.Event) (*lambdascan.Result, error) {
		in := &lambdascan.Result{StateGzipB64: ev.StateGzipB64}
		st, err := in.ParseState()
		require.NoError(t, err)
		st.MSKSources.Regions[0].Clusters[0].KafkaAdminClientInformation = types.KafkaAdminClientInformation{
			ClusterID: "scanned",
			Topics:    &types.Topics{Details: []types.TopicDetails{{Name: topic, Partitions: 3}}},
		}
		b, err := json.Marshal(st)
		require.NoError(t, err)
		return &lambdascan.Result{
			Steps: []lambdascan.StepResult{{Step: lambdascan.StepScanClusters, ExitCode: exit, LogTail: "tail", Warnings: []string{"WARN boom"}}},
			State: b,
		}, nil
	}
}

func newSource(f *fakeScanner, arns ...string) (*Source, *bytes.Buffer) {
	var out bytes.Buffer
	s := New(Options{
		ClusterArns: arns,
		Version:     "1.2.3",
		NewScanner:  func(context.Context, string) (Scanner, error) { return f, nil },
		LookupNetwork: func(context.Context, string, string) ([]string, []string, error) {
			return []string{"subnet-lookup"}, []string{"sg-lookup"}, nil
		},
		Out: &out,
	})
	s.credentials = testCreds()
	return s, &out
}

func TestScan_Success(t *testing.T) {
	f := &fakeScanner{}
	f.invoke = scanReturning(t, 0, "orders")
	s, _ := newSource(f, arnA)
	res, err := s.Scan(context.Background(), sources.ScanOptions{State: testState()})
	require.NoError(t, err)
	require.NoError(t, s.CleanupErr())

	assert.Equal(t, types.SourceTypeMSK, res.SourceType)
	require.Len(t, res.Clusters, 1)
	assert.Equal(t, arnA, res.Clusters[0].Identifier.UniqueID)
	assert.Equal(t, "scanned", res.Clusters[0].KafkaAdminInfo.ClusterID)
	assert.Equal(t, []string{"code", "role", "deploy", "wait", "creds", "invoke", "cleanup"}, f.calls)

	// The cluster's own network from the state.
	assert.Equal(t, []string{"subnet-a"}, f.deployOpts[0].SubnetIDs)
	assert.Equal(t, []string{"sg-a"}, f.deployOpts[0].SecurityGroupIDs)
}

// The local entry's AWS data is kept: the Lambda's copy has no public endpoints.
func TestScan_KeepsLocalPublicEndpoints(t *testing.T) {
	st := testState()
	st.MSKSources.Regions[0].Clusters[0].AWSClientInformation.BootstrapBrokers.BootstrapBrokerStringPublicSaslIam = aws.String("b-1.public:9198")
	f := &fakeScanner{}
	f.invoke = scanReturning(t, 0, "orders")
	s, _ := newSource(f, arnA)
	res, err := s.Scan(context.Background(), sources.ScanOptions{State: st})
	require.NoError(t, err)
	info, ok := res.Clusters[0].SourceSpecificData.(types.AWSClientInformation)
	require.True(t, ok)
	assert.Equal(t, "b-1.public:9198", aws.ToString(info.BootstrapBrokers.BootstrapBrokerStringPublicSaslIam))
}

// The role is shared by every scan: only the function carries the cluster ARN tag.
func TestScan_RoleNotTaggedWithCluster(t *testing.T) {
	f := &fakeScanner{}
	f.invoke = scanReturning(t, 0, "orders")
	s, _ := newSource(f, arnA)
	_, err := s.Scan(context.Background(), sources.ScanOptions{State: testState()})
	require.NoError(t, err)
	require.Len(t, f.roleOpts, 1)
	assert.NotContains(t, f.roleOpts[0].Tags, "kcp-cluster-arn")
	assert.Equal(t, "kcp", f.roleOpts[0].Tags["created-by"])
	assert.Equal(t, arnA, f.deployOpts[0].Tags["kcp-cluster-arn"])
}

// A successful step's warnings reach the terminal and kcp.log, like a local scan's.
func TestScan_SuccessShowsWarnings(t *testing.T) {
	var records []slog.Record
	prev := logging.File()
	logging.SetFile(slog.New(recordHandler{&records}))
	t.Cleanup(func() { logging.SetFile(prev) })

	f := &fakeScanner{}
	f.invoke = scanReturning(t, 0, "orders")
	s, out := newSource(f, arnA)
	_, err := s.Scan(context.Background(), sources.ScanOptions{State: testState()})
	require.NoError(t, err)
	assert.Contains(t, out.String(), "   WARN boom\n")
	var warned []string
	for _, r := range records {
		if r.Level == slog.LevelWarn {
			warned = append(warned, r.Message)
		}
	}
	assert.Empty(t, warned, "the warning is already in kcp.log via the copied Lambda log; not written twice")
}

func TestScan_OnlyTemporaryCredentialsAndTargetClusterInEvent(t *testing.T) {
	f := &fakeScanner{}
	f.invoke = scanReturning(t, 0, "orders")
	s, _ := newSource(f, arnA)
	_, err := s.Scan(context.Background(), sources.ScanOptions{State: testState()})
	require.NoError(t, err)

	ev := f.events[0]
	assert.Equal(t, "ASIATEMP", ev.AccessKeyID)
	assert.Equal(t, "temp-token", ev.SessionToken)
	assert.Equal(t, []string{"scan-clusters"}, ev.Steps)
	assert.NotContains(t, ev.CredentialsYAML, arnB)
	assert.NotContains(t, ev.CredentialsYAML, "pass-b")
	b, _ := json.Marshal(ev)
	assert.NotContains(t, string(b), "AKIA")
}

func TestScan_NetworkOverridesAndLookup(t *testing.T) {
	f := &fakeScanner{}
	f.invoke = scanReturning(t, 0, "x")
	s, _ := newSource(f, arnA)
	s.opts.SubnetIDs = []string{"subnet-flag"}
	_, err := s.Scan(context.Background(), sources.ScanOptions{State: testState()})
	require.NoError(t, err)
	assert.Equal(t, []string{"subnet-flag"}, f.deployOpts[0].SubnetIDs)
	assert.Equal(t, []string{"sg-a"}, f.deployOpts[0].SecurityGroupIDs)

	st := testState()
	st.MSKSources.Regions[0].Clusters[0].AWSClientInformation.ClusterNetworking = types.ClusterNetworking{}
	f2 := &fakeScanner{invoke: scanReturning(t, 0, "x")}
	s2, _ := newSource(f2, arnA)
	_, err = s2.Scan(context.Background(), sources.ScanOptions{State: st})
	require.NoError(t, err)
	assert.Equal(t, []string{"subnet-lookup"}, f2.deployOpts[0].SubnetIDs)
	assert.Equal(t, []string{"sg-lookup"}, f2.deployOpts[0].SecurityGroupIDs)
}

func TestScan_ValidatesBeforeCreatingAnything(t *testing.T) {
	for name, arn := range map[string]string{
		"tls":           arnT,
		"not in state":  "arn:aws:kafka:us-east-1:123456789012:cluster/z/uuid-z",
		"invalid arn":   "not-an-arn",
		"second is bad": arnT,
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeScanner{}
			arns := []string{arn}
			if name == "second is bad" {
				arns = []string{arnA, arnT}
			}
			s, _ := newSource(f, arns...)
			_, err := s.Scan(context.Background(), sources.ScanOptions{State: testState()})
			require.Error(t, err)
			assert.Empty(t, f.calls, "nothing deployed")
		})
	}
}

func TestScan_NetworkResolvedBeforeCreatingAnything(t *testing.T) {
	st := testState()
	st.MSKSources.Regions[0].Clusters[1].AWSClientInformation.ClusterNetworking = types.ClusterNetworking{}
	f := &fakeScanner{}
	s, _ := newSource(f, arnA, arnB)
	s.opts.LookupNetwork = func(context.Context, string, string) ([]string, []string, error) {
		return nil, nil, errors.New("AccessDenied: kafka:DescribeClusterV2")
	}
	_, err := s.Scan(context.Background(), sources.ScanOptions{State: st})
	require.ErrorContains(t, err, "DescribeClusterV2")
	assert.Empty(t, f.calls, "the second cluster's network fails before the first is deployed")
}

// A flag covers what the state lacks: no kafka:DescribeClusterV2 call (the caller may not have it).
func TestNetwork_NoLookupWhenFlagCoversGap(t *testing.T) {
	st := testState()
	c := &st.MSKSources.Regions[0].Clusters[0]
	c.AWSClientInformation.ClusterNetworking.SecurityGroups = nil
	s, _ := newSource(&fakeScanner{}, arnA)
	s.opts.SecurityGroupIDs = []string{"sg-flag"}
	s.opts.LookupNetwork = func(context.Context, string, string) ([]string, []string, error) {
		t.Fatal("unexpected DescribeClusterV2 lookup")
		return nil, nil, nil
	}
	subnets, sgs, err := s.network(context.Background(), "us-east-1", c)
	require.NoError(t, err)
	assert.Equal(t, c.AWSClientInformation.ClusterNetworking.SubnetIds, subnets)
	assert.Equal(t, []string{"sg-flag"}, sgs)
}

func TestScan_FailedStepCleansUpAndErrors(t *testing.T) {
	f := &fakeScanner{}
	f.invoke = scanReturning(t, 1, "x")
	s, out := newSource(f, arnA)
	res, err := s.Scan(context.Background(), sources.ScanOptions{State: testState()})
	require.ErrorContains(t, err, "scan-clusters failed")
	assert.Nil(t, res)
	assert.Equal(t, "cleanup", f.calls[len(f.calls)-1])
	assert.Contains(t, out.String(), "WARN boom")
	assert.Contains(t, out.String(), "tail")
}

func TestScan_CleanupOnEveryFailure(t *testing.T) {
	cases := map[string]func(f *fakeScanner){
		"invoke error": func(f *fakeScanner) { f.invokeErr = errors.New("read timeout") },
		"wait error":   func(f *fakeScanner) { f.waitErr = errors.New("Failed") },
		"credentials expire too soon": func(f *fakeScanner) {
			f.creds = &aws.Credentials{AccessKeyID: "ASIA", SecretAccessKey: "s", SessionToken: "t", CanExpire: true, Expires: time.Now().Add(2 * time.Minute)}
		},
		"no step": func(f *fakeScanner) {
			f.invoke = func(context.Context, lambdascan.Event) (*lambdascan.Result, error) {
				return &lambdascan.Result{Error: "bad event"}, nil
			}
		},
		"no state": func(f *fakeScanner) {
			f.invoke = func(context.Context, lambdascan.Event) (*lambdascan.Result, error) {
				return &lambdascan.Result{Steps: []lambdascan.StepResult{{Step: lambdascan.StepScanClusters}}}, nil
			}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			f := &fakeScanner{}
			setup(f)
			s, _ := newSource(f, arnA)
			_, err := s.Scan(context.Background(), sources.ScanOptions{State: testState()})
			require.Error(t, err)
			assert.Equal(t, "cleanup", f.calls[len(f.calls)-1])
		})
	}
}

func TestScan_DeployFailureWithoutFunctionSkipsCleanup(t *testing.T) {
	f := &fakeScanner{deployErr: errors.New("AccessDenied")}
	s, _ := newSource(f, arnA)
	_, err := s.Scan(context.Background(), sources.ScanOptions{State: testState()})
	require.ErrorContains(t, err, "AccessDenied")
	assert.NotContains(t, f.calls, "cleanup")
}

func TestScan_CancelStillCleansUpOnFreshContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	f := &fakeScanner{}
	f.invoke = func(ctx context.Context, _ lambdascan.Event) (*lambdascan.Result, error) {
		cancel() // Ctrl-C during the invocation
		return nil, ctx.Err()
	}
	s, _ := newSource(f, arnA)
	_, err := s.Scan(ctx, sources.ScanOptions{State: testState()})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, "cleanup", f.calls[len(f.calls)-1])
	assert.NoError(t, f.cleanupCtxs[0], "cleanup runs on a live context")
}

func TestScan_CleanupFailureReported(t *testing.T) {
	f := &fakeScanner{cleanupErr: errors.New("delete it manually with: aws lambda delete-function --function-name kcp-scan-test --region us-east-1")}
	f.invoke = scanReturning(t, 0, "x")
	s, _ := newSource(f, arnA)
	res, err := s.Scan(context.Background(), sources.ScanOptions{State: testState()})
	require.NoError(t, err)
	require.NotNil(t, res)
	require.ErrorContains(t, s.CleanupErr(), "aws lambda delete-function")
}

func TestScan_MultipleClustersSequential(t *testing.T) {
	f := &fakeScanner{}
	f.invoke = scanReturning(t, 0, "x")
	s, _ := newSource(f, arnA, arnB)
	res, err := s.Scan(context.Background(), sources.ScanOptions{State: testState()})
	require.NoError(t, err)
	require.Len(t, res.Clusters, 2)
	assert.Equal(t, []string{
		"code", "role", "deploy", "wait", "creds", "invoke", "cleanup",
		"role", "deploy", "wait", "creds", "invoke", "cleanup",
	}, f.calls, "code fetched once; one function per cluster, deleted before the next")
	assert.Equal(t, arnB, f.events[1].ClusterArn)
}

// recordHandler captures records written to the file-only logger.
type recordHandler struct{ records *[]slog.Record }

func (h recordHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h recordHandler) Handle(_ context.Context, r slog.Record) error {
	*h.records = append(*h.records, r)
	return nil
}
func (h recordHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h recordHandler) WithGroup(string) slog.Handler      { return h }

func TestScan_LambdaLogLinesTagged(t *testing.T) {
	var records []slog.Record
	prev := logging.File()
	logging.SetFile(slog.New(recordHandler{&records}))
	t.Cleanup(func() { logging.SetFile(prev) })

	f := &fakeScanner{}
	inner := scanReturning(t, 0, "x")
	f.invoke = func(ctx context.Context, ev lambdascan.Event) (*lambdascan.Result, error) {
		res, err := inner(ctx, ev)
		res.LogGzipB64 = gzipB64(t, "2026/01/01 10:00:00 INFO line one\n2026/01/01 10:00:01 WARN line two\n")
		return res, err
	}
	s, _ := newSource(f, arnA)
	_, err := s.Scan(context.Background(), sources.ScanOptions{State: testState()})
	require.NoError(t, err)

	var tagged []string
	tz := ""
	for _, r := range records {
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "source" && a.Value.String() == "lambda" {
				tagged = append(tagged, r.Message)
			}
			if a.Key == "tz" {
				tz = a.Value.String()
			}
			return true
		})
	}
	assert.Equal(t, "UTC", tz)
	assert.Contains(t, tagged, "2026/01/01 10:00:00 INFO line one")
	assert.Contains(t, tagged, "2026/01/01 10:00:01 WARN line two")
	assert.True(t, strings.HasPrefix(tagged[0], "lambda kcp.log begin"))
}

func TestGetClusters(t *testing.T) {
	s, _ := newSource(&fakeScanner{}, arnA)
	ids := s.GetClusters()
	require.Len(t, ids, 1)
	assert.Equal(t, "a", ids[0].Name)
	assert.Equal(t, arnA, ids[0].UniqueID)
}

func gzipB64(t *testing.T, s string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err := zw.Write([]byte(s))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

// A default assume-role session (15 minutes) is enough for a scan: kcp warns, it does not refuse.
func TestScan_FifteenMinuteCredentialsAllowed(t *testing.T) {
	f := &fakeScanner{creds: &aws.Credentials{AccessKeyID: "ASIA", SecretAccessKey: "s", SessionToken: "t", CanExpire: true, Expires: time.Now().Add(15 * time.Minute)}}
	f.invoke = scanReturning(t, 0, "orders")
	s, _ := newSource(f, arnA)
	_, err := s.Scan(context.Background(), sources.ScanOptions{State: testState()})
	require.NoError(t, err)
}

// Exit code 0 but no Kafka cluster ID: the Lambda skipped the cluster; nothing is accepted.
func TestScan_NoClusterIDMeansNotScanned(t *testing.T) {
	f := &fakeScanner{}
	f.invoke = scanReturning(t, 0, "orders")
	inner := f.invoke
	f.invoke = func(ctx context.Context, ev lambdascan.Event) (*lambdascan.Result, error) {
		res, err := inner(ctx, ev)
		if err != nil {
			return nil, err
		}
		st, err := res.ParseState()
		require.NoError(t, err)
		st.MSKSources.Regions[0].Clusters[0].KafkaAdminClientInformation.ClusterID = ""
		b, err := json.Marshal(st)
		require.NoError(t, err)
		res.State, res.StateGzipB64 = b, ""
		return res, nil
	}
	s, _ := newSource(f, arnA)
	_, err := s.Scan(context.Background(), sources.ScanOptions{State: testState()})
	require.ErrorContains(t, err, "returned no scan results")
	assert.Equal(t, "cleanup", f.calls[len(f.calls)-1])
}

func TestConsoleLineDropsTimestamp(t *testing.T) {
	assert.Equal(t, "WARN skipping consumer groups cluster=a", consoleLine("2026/01/02 03:04:05 WARN skipping consumer groups cluster=a"))
	assert.Equal(t, "no timestamp here", consoleLine("no timestamp here"))
}
