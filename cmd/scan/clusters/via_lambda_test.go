package clusters

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/confluentinc/kcp/internal/lambdascan"
	lambdasource "github.com/confluentinc/kcp/internal/sources/lambda"
	"github.com/confluentinc/kcp/internal/state/migrate"
	"github.com/confluentinc/kcp/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	viaArnA = "arn:aws:kafka:us-east-1:123456789012:cluster/a/uuid-a"
	viaArnB = "arn:aws:kafka:us-east-1:123456789012:cluster/b/uuid-b"
)

// fakeLambdaScanner plays the Lambda: it decodes the event's state, sets the cluster's admin
// info through setInfo (like the in-Lambda scan + merge), and returns the state.
type fakeLambdaScanner struct {
	exitCode   int
	invokeErr  error
	cleanupErr error
	setInfo    func(info *types.KafkaAdminClientInformation)
	cleanups   int
}

func (f *fakeLambdaScanner) TemporaryCredentials(context.Context) (aws.Credentials, error) {
	return aws.Credentials{AccessKeyID: "ASIATEMP", SecretAccessKey: "s", SessionToken: "t"}, nil
}
func (f *fakeLambdaScanner) FetchCode(context.Context, lambdascan.CodeOptions) ([]byte, error) {
	return []byte("zip"), nil
}
func (f *fakeLambdaScanner) EnsureRole(context.Context, lambdascan.DeployOptions) (string, error) {
	return "arn:role", nil
}
func (f *fakeLambdaScanner) Deploy(context.Context, string, lambdascan.DeployOptions) (*lambdascan.Function, error) {
	return &lambdascan.Function{Name: "kcp-scan-test"}, nil
}
func (f *fakeLambdaScanner) WaitActive(context.Context, string, func(string, time.Duration)) error {
	return nil
}
func (f *fakeLambdaScanner) Cleanup(context.Context, string) error {
	f.cleanups++
	return f.cleanupErr
}

func (f *fakeLambdaScanner) Invoke(_ context.Context, _ string, ev lambdascan.Event) (*lambdascan.Result, error) {
	if f.invokeErr != nil {
		return nil, f.invokeErr
	}
	st, err := (&lambdascan.Result{StateGzipB64: ev.StateGzipB64}).ParseState()
	if err != nil {
		return nil, err
	}
	c := &st.MSKSources.Regions[0].Clusters[0]
	scanned := types.KafkaAdminClientInformation{}
	f.setInfo(&scanned)
	scanned.MergeFrom(c.KafkaAdminClientInformation)
	c.KafkaAdminClientInformation = scanned
	b, err := json.Marshal(st)
	if err != nil {
		return nil, err
	}
	return &lambdascan.Result{
		Steps: []lambdascan.StepResult{{Step: lambdascan.StepScanClusters, ExitCode: f.exitCode}},
		State: b,
	}, nil
}

func viaCluster(name, arn, topic string) types.DiscoveredCluster {
	c := types.DiscoveredCluster{Name: name, Arn: arn, Region: "us-east-1"}
	c.AWSClientInformation.ClusterNetworking = types.ClusterNetworking{SubnetIds: []string{"subnet-1"}, SecurityGroups: []string{"sg-1"}}
	c.KafkaAdminClientInformation = types.KafkaAdminClientInformation{
		ClusterID: "id-" + name,
		Topics:    &types.Topics{Details: []types.TopicDetails{{Name: topic, Partitions: 6}}},
		Acls:      []types.Acls{{ResourceName: "acl-" + name}},
	}
	return c
}

// writeViaLambdaFiles writes a state with clusters A and B and their credentials.
func writeViaLambdaFiles(t *testing.T) (statePath, credsPath string) {
	dir := t.TempDir()
	statePath = filepath.Join(dir, "kcp-state.json")
	credsPath = filepath.Join(dir, "msk-credentials.yaml")
	st := &types.State{
		SchemaVersion: migrate.CurrentSchemaVersion,
		MSKSources: &types.MSKSourcesState{Regions: []types.DiscoveredRegion{{
			Name:     "us-east-1",
			Clusters: []types.DiscoveredCluster{viaCluster("a", viaArnA, "old-a"), viaCluster("b", viaArnB, "old-b")},
		}}},
	}
	require.NoError(t, st.WriteToFile(statePath))
	creds := &types.Credentials{Regions: []types.RegionAuth{{Name: "us-east-1", Clusters: []types.ClusterAuth{
		{Name: "a", Arn: viaArnA, AuthMethod: types.AuthMethodConfig{IAM: &types.IAMConfig{Use: true}}},
		{Name: "b", Arn: viaArnB, AuthMethod: types.AuthMethodConfig{IAM: &types.IAMConfig{Use: true}}},
	}}}}
	require.NoError(t, creds.WriteToFile(credsPath))
	return statePath, credsPath
}

func runViaLambda(t *testing.T, f *fakeLambdaScanner, statePath, credsPath string, extra ...string) error {
	t.Helper()
	prev := newLambdaScanner
	newLambdaScanner = func(context.Context, string) (lambdasource.Scanner, error) { return f, nil }
	t.Cleanup(func() { newLambdaScanner = prev })

	cmd := NewScanClustersCmd()
	cmd.SetArgs(append([]string{
		"--source-type", "msk", "--state-file", statePath, "--credentials-file", credsPath,
		"--via-lambda", "--cluster-arn", viaArnA,
	}, extra...))
	cmd.SetContext(context.Background())
	return cmd.Execute()
}

func clusterJSON(t *testing.T, statePath, arn string) []byte {
	t.Helper()
	st, err := types.NewStateFromFile(statePath)
	require.NoError(t, err)
	c, err := lambdascan.FindCluster(st, arn)
	require.NoError(t, err)
	b, err := json.Marshal(c)
	require.NoError(t, err)
	return b
}

func TestViaLambda_UpsertsOnlyScannedCluster(t *testing.T) {
	statePath, credsPath := writeViaLambdaFiles(t)
	beforeB := clusterJSON(t, statePath, viaArnB)

	f := &fakeLambdaScanner{setInfo: func(info *types.KafkaAdminClientInformation) {
		info.ClusterID = "id-a-new"
		info.Topics = &types.Topics{Details: []types.TopicDetails{{Name: "new-a", Partitions: 3}}}
	}}
	require.NoError(t, runViaLambda(t, f, statePath, credsPath))
	assert.Equal(t, 1, f.cleanups)

	assert.Equal(t, string(beforeB), string(clusterJSON(t, statePath, viaArnB)), "cluster B is byte-identical")

	st, err := types.NewStateFromFile(statePath)
	require.NoError(t, err)
	a, err := lambdascan.FindCluster(st, viaArnA)
	require.NoError(t, err)
	assert.Equal(t, "id-a-new", a.KafkaAdminClientInformation.ClusterID)
	var names []string
	for _, d := range a.KafkaAdminClientInformation.Topics.Details {
		names = append(names, d.Name)
	}
	assert.ElementsMatch(t, []string{"new-a", "old-a"}, names)
}

func TestViaLambda_RepeatedClusterArnScannedOnce(t *testing.T) {
	statePath, credsPath := writeViaLambdaFiles(t)
	f := &fakeLambdaScanner{setInfo: func(info *types.KafkaAdminClientInformation) { info.ClusterID = "id-a" }}
	require.NoError(t, runViaLambda(t, f, statePath, credsPath, "--cluster-arn", viaArnA+","+viaArnA, "--cluster-arn", viaArnA))
	assert.Equal(t, 1, f.cleanups)
}

func TestDedupe(t *testing.T) {
	assert.Equal(t, []string{viaArnB, viaArnA}, dedupe([]string{viaArnB, viaArnA, viaArnB, viaArnA}))
	assert.Empty(t, dedupe(nil))
}

func TestViaLambda_RescanWithEmptyTopicsKeepsEarlierTopics(t *testing.T) {
	statePath, credsPath := writeViaLambdaFiles(t)
	f := &fakeLambdaScanner{setInfo: func(info *types.KafkaAdminClientInformation) { info.ClusterID = "id-a" }}
	require.NoError(t, runViaLambda(t, f, statePath, credsPath))

	st, err := types.NewStateFromFile(statePath)
	require.NoError(t, err)
	a, err := lambdascan.FindCluster(st, viaArnA)
	require.NoError(t, err)
	require.NotNil(t, a.KafkaAdminClientInformation.Topics)
	require.Len(t, a.KafkaAdminClientInformation.Topics.Details, 1)
	assert.Equal(t, "old-a", a.KafkaAdminClientInformation.Topics.Details[0].Name)
	require.Len(t, a.KafkaAdminClientInformation.Acls, 1)
}

func TestViaLambda_FailedStepLeavesFileUnchanged(t *testing.T) {
	statePath, credsPath := writeViaLambdaFiles(t)
	before, err := os.ReadFile(statePath)
	require.NoError(t, err)

	f := &fakeLambdaScanner{exitCode: 1, setInfo: func(info *types.KafkaAdminClientInformation) { info.ClusterID = "x" }}
	require.ErrorContains(t, runViaLambda(t, f, statePath, credsPath), "scan-clusters failed")
	assert.Equal(t, 1, f.cleanups)

	after, err := os.ReadFile(statePath)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestViaLambda_InvokeErrorCleansUpAndLeavesFileUnchanged(t *testing.T) {
	statePath, credsPath := writeViaLambdaFiles(t)
	before, _ := os.ReadFile(statePath)
	f := &fakeLambdaScanner{invokeErr: errors.New("read timeout"), cleanupErr: errors.New("delete it manually with: aws lambda delete-function")}
	err := runViaLambda(t, f, statePath, credsPath)
	require.ErrorContains(t, err, "read timeout")
	require.ErrorContains(t, err, "aws lambda delete-function", "cleanup failure is reported too")
	assert.Equal(t, 1, f.cleanups)
	after, _ := os.ReadFile(statePath)
	assert.Equal(t, before, after)
}

func TestViaLambda_CleanupFailureAfterSuccessPersistsAndErrors(t *testing.T) {
	statePath, credsPath := writeViaLambdaFiles(t)
	f := &fakeLambdaScanner{
		cleanupErr: errors.New("delete it manually with: aws lambda delete-function --function-name kcp-scan-test"),
		setInfo:    func(info *types.KafkaAdminClientInformation) { info.ClusterID = "id-a-new" },
	}
	require.ErrorContains(t, runViaLambda(t, f, statePath, credsPath), "cleanup failed")
	st, err := types.NewStateFromFile(statePath)
	require.NoError(t, err)
	a, _ := lambdascan.FindCluster(st, viaArnA)
	assert.Equal(t, "id-a-new", a.KafkaAdminClientInformation.ClusterID, "the scan result is still saved")
}

func TestViaLambda_CleanupFailureReportedWhenSaveFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	statePath, credsPath := writeViaLambdaFiles(t)
	f := &fakeLambdaScanner{
		cleanupErr: errors.New("delete it manually with: aws lambda delete-function --function-name kcp-scan-test"),
		setInfo:    func(info *types.KafkaAdminClientInformation) { info.ClusterID = "id-a-new" },
	}
	// A read-only state file and directory make saving the state fail.
	dir := filepath.Dir(statePath)
	require.NoError(t, os.Chmod(statePath, 0o400))
	require.NoError(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	err := runViaLambda(t, f, statePath, credsPath)
	require.ErrorContains(t, err, "failed to save state")
	require.ErrorContains(t, err, "aws lambda delete-function", "cleanup failure is reported too")
}

func TestViaLambda_FlagValidation(t *testing.T) {
	t.Setenv("CLUSTER_ARN", "") // an exported value would fill --cluster-arn (empty counts as unset)
	statePath, credsPath := writeViaLambdaFiles(t)
	f := &fakeLambdaScanner{setInfo: func(*types.KafkaAdminClientInformation) {}}
	for _, tc := range []struct {
		extra []string
		want  string
	}{
		{[]string{"--metrics", "jolokia"}, "--metrics cannot be used with --via-lambda"},
		{[]string{"--skip-topics"}, "--skip-topics cannot be used with --via-lambda"},
		{[]string{"--cluster-arn", "bogus"}, "invalid MSK cluster ARN"},
		{[]string{"--cluster-arn", viaArnB, "--lambda-subnet-ids", "subnet-1"}, "apply to a single --cluster-arn"},
		{[]string{"--cluster-arn", "arn:aws-cn:kafka:cn-north-1:123456789012:cluster/c/uuid-c"}, "aws partition only"},
	} {
		err := runViaLambda(t, f, statePath, credsPath, tc.extra...)
		require.ErrorContains(t, err, tc.want, tc.extra)
	}
	assert.Zero(t, f.cleanups, "nothing deployed")

	cmd := NewScanClustersCmd()
	cmd.SetArgs([]string{"--source-type", "apache-kafka", "--credentials-file", credsPath, "--via-lambda", "--cluster-arn", viaArnA})
	require.ErrorContains(t, cmd.Execute(), "only supported for --source-type msk")

	cmd = NewScanClustersCmd()
	cmd.SetArgs([]string{"--source-type", "msk", "--credentials-file", credsPath, "--via-lambda"})
	require.ErrorContains(t, cmd.Execute(), "--cluster-arn is required")

	cmd = NewScanClustersCmd()
	cmd.SetArgs([]string{"--source-type", "msk", "--credentials-file", credsPath, "--lambda-zip", "x.zip"})
	require.ErrorContains(t, cmd.Execute(), "requires --via-lambda")
}

// An exported CLUSTER_ARN (used by other kcp commands) must not break a local scan.
func TestLocalScanIgnoresClusterArnFromEnv(t *testing.T) {
	statePath, credsPath := writeViaLambdaFiles(t)
	t.Setenv("CLUSTER_ARN", viaArnA)
	cmd := NewScanClustersCmd()
	cmd.SetArgs([]string{"--source-type", "msk", "--state-file", statePath, "--credentials-file", credsPath})
	err := cmd.Execute()
	if err != nil {
		assert.NotContains(t, err.Error(), "requires --via-lambda")
	}
}

// An exported SKIP_TOPICS=false asks for a full scan, which --via-lambda always does.
func TestViaLambda_SkipFlagFalseFromEnvAllowed(t *testing.T) {
	statePath, credsPath := writeViaLambdaFiles(t)
	t.Setenv("SKIP_TOPICS", "false")
	f := &fakeLambdaScanner{setInfo: func(info *types.KafkaAdminClientInformation) { info.ClusterID = "id-a" }}
	require.NoError(t, runViaLambda(t, f, statePath, credsPath))
}
