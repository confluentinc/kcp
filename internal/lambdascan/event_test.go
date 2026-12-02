package lambdascan

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	kafkatypes "github.com/aws/aws-sdk-go-v2/service/kafka/types"
	"github.com/confluentinc/kcp/internal/state/migrate"
	"github.com/confluentinc/kcp/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	arnA = "arn:aws:kafka:us-east-1:123456789012:cluster/a/uuid-a"
	arnB = "arn:aws:kafka:us-east-1:123456789012:cluster/b/uuid-b"
	arnC = "arn:aws:kafka:eu-west-1:123456789012:cluster/c/uuid-c"
)

func testState() *types.State {
	cluster := func(name, arn, region string) types.DiscoveredCluster {
		c := types.DiscoveredCluster{Name: name, Arn: arn, Region: region}
		c.AWSClientInformation.ClusterNetworking = types.ClusterNetworking{
			VpcId: "vpc-1", SubnetIds: []string{"subnet-" + name}, SecurityGroups: []string{"sg-" + name},
		}
		c.KafkaAdminClientInformation.ClusterID = "id-" + name
		return c
	}
	return &types.State{
		SchemaVersion: migrate.CurrentSchemaVersion,
		MSKSources: &types.MSKSourcesState{Regions: []types.DiscoveredRegion{
			{Name: "us-east-1", Clusters: []types.DiscoveredCluster{cluster("a", arnA, "us-east-1"), cluster("b", arnB, "us-east-1")}},
			{Name: "eu-west-1", Clusters: []types.DiscoveredCluster{cluster("c", arnC, "eu-west-1")}},
		}},
	}
}

func testCreds() *types.Credentials {
	return &types.Credentials{Regions: []types.RegionAuth{
		{Name: "us-east-1", Clusters: []types.ClusterAuth{
			{Name: "a", Arn: arnA, AuthMethod: types.AuthMethodConfig{SASLScram: &types.SASLScramConfig{Use: true, Username: "user-a", Password: "pass-a"}}},
			{Name: "b", Arn: arnB, AuthMethod: types.AuthMethodConfig{SASLScram: &types.SASLScramConfig{Use: true, Username: "user-b", Password: "pass-b"}}},
		}},
		{Name: "eu-west-1", Clusters: []types.ClusterAuth{
			{Name: "c", Arn: arnC, AuthMethod: types.AuthMethodConfig{TLS: &types.TLSConfig{Use: true, ClientCert: "/c.pem", ClientKey: "/k.pem"}}},
		}},
	}}
}

var tmpCreds = aws.Credentials{AccessKeyID: "ASIATEMP", SecretAccessKey: "temp-secret", SessionToken: "temp-token"}

func TestRegionFromArn(t *testing.T) {
	r, err := RegionFromArn(arnC)
	require.NoError(t, err)
	assert.Equal(t, "eu-west-1", r)
	for _, bad := range []string{"", "cluster/a", "arn:aws:lambda:us-east-1:1:function:x", "arn:aws:kafka::1:cluster/a/b"} {
		_, err := RegionFromArn(bad)
		assert.Error(t, err, bad)
	}
}

func TestFindClusterAndNetwork(t *testing.T) {
	c, err := FindCluster(testState(), arnB)
	require.NoError(t, err)
	subnets, sgs := ClusterNetwork(c)
	assert.Equal(t, []string{"subnet-b"}, subnets)
	assert.Equal(t, []string{"sg-b"}, sgs)

	_, err = FindCluster(testState(), "arn:aws:kafka:us-east-1:123456789012:cluster/z/uuid-z")
	require.ErrorContains(t, err, "kcp discover")
	_, err = FindCluster(&types.State{}, arnA)
	require.ErrorContains(t, err, "kcp discover")
}

// A serverless cluster's VPC configs may be in different VPCs: only the first is used, never a
// merge (discover's ClusterNetworking merges them).
func TestClusterNetworkServerlessUsesFirstVpcConfig(t *testing.T) {
	c, err := FindCluster(testState(), arnA)
	require.NoError(t, err)
	c.AWSClientInformation.ClusterNetworking.SubnetIds = []string{"subnet-1", "subnet-2"}
	c.AWSClientInformation.ClusterNetworking.SecurityGroups = []string{"sg-1", "sg-2"}
	c.AWSClientInformation.MskClusterConfig.Serverless = &kafkatypes.Serverless{VpcConfigs: []kafkatypes.VpcConfig{
		{SubnetIds: []string{"subnet-1"}, SecurityGroupIds: []string{"sg-1"}},
		{SubnetIds: []string{"subnet-2"}, SecurityGroupIds: []string{"sg-2"}},
	}}
	subnets, sgs := ClusterNetwork(c)
	assert.Equal(t, []string{"subnet-1"}, subnets)
	assert.Equal(t, []string{"sg-1"}, sgs)

	subnets, sgs = ServerlessNetwork(arnA, nil)
	assert.Empty(t, subnets)
	assert.Empty(t, sgs)
}

func TestBuildEvent(t *testing.T) {
	ev, err := BuildEvent(testState(), testCreds(), arnA, tmpCreds)
	require.NoError(t, err)
	assert.Equal(t, arnA, ev.ClusterArn)
	assert.Equal(t, "us-east-1", ev.Region)
	assert.Equal(t, []string{"scan-clusters"}, ev.Steps)
	assert.Equal(t, "ASIATEMP", ev.AccessKeyID)
	assert.Equal(t, "temp-secret", ev.SecretAccessKey)
	assert.Equal(t, "temp-token", ev.SessionToken)

	// Credentials hold only the target cluster.
	assert.Contains(t, ev.CredentialsYAML, arnA)
	assert.Contains(t, ev.CredentialsYAML, "pass-a")
	assert.NotContains(t, ev.CredentialsYAML, arnB)
	assert.NotContains(t, ev.CredentialsYAML, "pass-b")
	assert.NotContains(t, ev.CredentialsYAML, arnC)

	// The trimmed state loads with the normal loader and holds only the target cluster.
	raw, err := gunzipBase64(ev.StateGzipB64)
	require.NoError(t, err)
	st, err := types.NewStateFromBytes(raw)
	require.NoError(t, err)
	require.Len(t, st.MSKSources.Regions, 1)
	require.Len(t, st.MSKSources.Regions[0].Clusters, 1)
	assert.Equal(t, "us-east-1", st.MSKSources.Regions[0].Name)
	assert.Equal(t, arnA, st.MSKSources.Regions[0].Clusters[0].Arn)
	// Only what the scan reads is sent: the previous scan results stay local.
	sent := st.MSKSources.Regions[0].Clusters[0]
	assert.Equal(t, testState().MSKSources.Regions[0].Clusters[0].AWSClientInformation.ClusterNetworking, sent.AWSClientInformation.ClusterNetworking)
	assert.Empty(t, sent.KafkaAdminClientInformation.ClusterID)
	assert.Empty(t, sent.DiscoveredClients)
}

// The region entry is named from the ARN, not from the cluster's own (possibly empty) Region.
func TestTrimState_RegionFromArn(t *testing.T) {
	st := testState()
	st.MSKSources.Regions[0].Clusters[0].Region = ""
	trimmed, err := TrimState(st, arnA)
	require.NoError(t, err)
	assert.Equal(t, "us-east-1", trimmed.MSKSources.Regions[0].Name)
}

// The Lambda runs in the VPC: only the private endpoints are sent, the local state keeps both.
func TestTrimState_PrivateEndpointsOnly(t *testing.T) {
	st := testState()
	b := &st.MSKSources.Regions[0].Clusters[0].AWSClientInformation.BootstrapBrokers
	b.BootstrapBrokerStringSaslIam = aws.String("b-1.private:9098")
	b.BootstrapBrokerStringPublicSaslIam = aws.String("b-1.public:9198")
	b.BootstrapBrokerStringPublicSaslScram = aws.String("b-1.public:9196")
	b.BootstrapBrokerStringPublicTls = aws.String("b-1.public:9194")
	trimmed, err := TrimState(st, arnA)
	require.NoError(t, err)
	info := trimmed.MSKSources.Regions[0].Clusters[0].AWSClientInformation
	got, err := info.GetBootstrapBrokersForAuthType(types.AuthTypeIAM)
	require.NoError(t, err)
	assert.Equal(t, []string{"b-1.private:9098"}, got)
	assert.Nil(t, info.BootstrapBrokers.BootstrapBrokerStringPublicSaslScram)
	assert.Nil(t, info.BootstrapBrokers.BootstrapBrokerStringPublicTls)
	assert.Equal(t, "b-1.public:9198", aws.ToString(b.BootstrapBrokerStringPublicSaslIam), "local state unchanged")
}

func TestBuildEvent_RequiresTemporaryCredentials(t *testing.T) {
	_, err := BuildEvent(testState(), testCreds(), arnA, aws.Credentials{AccessKeyID: "AKIA", SecretAccessKey: "long"})
	require.ErrorContains(t, err, "session token")
}

func TestBuildEvent_RejectsTLS(t *testing.T) {
	_, err := BuildEvent(testState(), testCreds(), arnC, tmpCreds)
	require.ErrorContains(t, err, "TLS (client certificate)")
}

// Only the selected method is sent: an unselected method may still hold a password.
func TestClusterCredentials_OnlySelectedMethod(t *testing.T) {
	creds := &types.Credentials{Regions: []types.RegionAuth{{Name: "us-east-1", Clusters: []types.ClusterAuth{{
		Name: "a", Arn: arnA, AuthMethod: types.AuthMethodConfig{
			IAM:       &types.IAMConfig{Use: true},
			SASLScram: &types.SASLScramConfig{Use: false, Username: "old-user", Password: "old-pass"},
		},
	}}}}}
	got, err := ClusterCredentials(creds, arnA)
	require.NoError(t, err)
	am := got.Regions[0].Clusters[0].AuthMethod
	assert.Equal(t, types.AuthMethodConfig{IAM: &types.IAMConfig{Use: true}}, am)
}

func TestClusterCredentials_RejectsCACert(t *testing.T) {
	for name, am := range map[string]types.AuthMethodConfig{
		"scram": {SASLScram: &types.SASLScramConfig{Use: true, Username: "u", Password: "p", CACert: "/ca.pem"}},
		"plain": {SASLPlain: &types.SASLPlainConfig{Use: true, Username: "u", Password: "p", CACert: "/ca.pem"}},
		"tls":   {UnauthenticatedTLS: &types.UnauthenticatedTLSConfig{Use: true, CACert: "/ca.pem"}},
	} {
		creds := &types.Credentials{Regions: []types.RegionAuth{{Name: "us-east-1", Clusters: []types.ClusterAuth{{Name: "a", Arn: arnA, AuthMethod: am}}}}}
		_, err := ClusterCredentials(creds, arnA)
		require.ErrorContains(t, err, "ca_cert is not supported with --via-lambda", name)
	}
}

func TestClusterCredentials_Errors(t *testing.T) {
	_, err := ClusterCredentials(nil, arnA)
	require.ErrorContains(t, err, "not found")
	_, err = ClusterCredentials(testCreds(), "arn:aws:kafka:us-east-1:123456789012:cluster/z/uuid-z")
	require.ErrorContains(t, err, "not found")

	none := &types.Credentials{Regions: []types.RegionAuth{{Name: "us-east-1", Clusters: []types.ClusterAuth{{Name: "a", Arn: arnA}}}}}
	_, err = ClusterCredentials(none, arnA)
	require.ErrorContains(t, err, "no authentication method")
}
