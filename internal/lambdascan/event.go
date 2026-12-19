package lambdascan

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	kafkatypes "github.com/aws/aws-sdk-go-v2/service/kafka/types"
	"github.com/confluentinc/kcp/internal/state/migrate"
	"github.com/confluentinc/kcp/internal/types"
)

// Lambda's synchronous invoke request limit is 6 MB; keep the event under it.
const maxEventBytes = 6_000_000

// RegionFromArn returns the region of an MSK cluster ARN (arn:aws:kafka:<region>:<account>:cluster/...).
func RegionFromArn(clusterArn string) (string, error) {
	parts := strings.Split(clusterArn, ":")
	if len(parts) < 6 || parts[0] != "arn" || parts[2] != "kafka" || parts[3] == "" || !strings.HasPrefix(parts[5], "cluster/") {
		return "", fmt.Errorf("invalid MSK cluster ARN %q", clusterArn)
	}
	return parts[3], nil
}

// FindCluster returns the state entry for clusterArn in its region.
func FindCluster(state *types.State, clusterArn string) (*types.DiscoveredCluster, error) {
	region, err := RegionFromArn(clusterArn)
	if err != nil {
		return nil, err
	}
	if state == nil || state.MSKSources == nil {
		return nil, fmt.Errorf("cluster %s not found in the state file; run `kcp discover` first", clusterArn)
	}
	for i := range state.MSKSources.Regions {
		r := &state.MSKSources.Regions[i]
		if r.Name != region {
			continue
		}
		for j := range r.Clusters {
			if r.Clusters[j].Arn == clusterArn {
				return &r.Clusters[j], nil
			}
		}
	}
	return nil, fmt.Errorf("cluster %s not found in the state file; run `kcp discover` first", clusterArn)
}

// ClusterNetwork returns the cluster's subnets and security groups as recorded by `kcp discover`.
// For a serverless cluster they come from its first VPC config (see ServerlessNetwork): the
// recorded ClusterNetworking merges every VPC config, and a Lambda function must sit in one VPC.
func ClusterNetwork(cluster *types.DiscoveredCluster) (subnetIDs, securityGroupIDs []string) {
	if sl := cluster.AWSClientInformation.MskClusterConfig.Serverless; sl != nil && len(sl.VpcConfigs) > 0 {
		return ServerlessNetwork(cluster.Arn, sl.VpcConfigs)
	}
	n := cluster.AWSClientInformation.ClusterNetworking
	return n.SubnetIds, n.SecurityGroups
}

// ServerlessNetwork returns the subnets and security groups of a serverless cluster's first VPC
// config. Its VPC configs may be in different VPCs and a Lambda function's VpcConfig must be in
// one, so they are never merged; with more than one, it warns which one is used.
func ServerlessNetwork(clusterArn string, vpcConfigs []kafkatypes.VpcConfig) (subnetIDs, securityGroupIDs []string) {
	if len(vpcConfigs) == 0 {
		return nil, nil
	}
	first := vpcConfigs[0]
	if len(vpcConfigs) > 1 {
		slog.Warn(fmt.Sprintf("serverless cluster has %d VPC configs; the Lambda uses the first (subnets %s, security groups %s); pass --lambda-subnet-ids and --lambda-security-group-ids to use another",
			len(vpcConfigs), strings.Join(first.SubnetIds, ","), strings.Join(first.SecurityGroupIds, ",")), "cluster", clusterArn)
	}
	return first.SubnetIds, first.SecurityGroupIds
}

// ClusterCredentials returns a credentials file holding only clusterArn and only its selected auth
// method (unselected methods may still hold secrets), after checking that the method can run in
// the Lambda. Local certificate files cannot travel in the event, so TLS (client certificate)
// auth and a ca_cert on any method are rejected.
func ClusterCredentials(creds *types.Credentials, clusterArn string) (*types.Credentials, error) {
	region, err := RegionFromArn(clusterArn)
	if err != nil {
		return nil, err
	}
	if creds == nil {
		return nil, fmt.Errorf("cluster %s not found in the credentials file", clusterArn)
	}
	for _, r := range creds.Regions {
		if r.Name != region {
			continue
		}
		for _, c := range r.Clusters {
			if c.Arn != clusterArn {
				continue
			}
			method, err := selectedMethod(c.AuthMethod)
			if err != nil {
				return nil, fmt.Errorf("cluster %s: %w", clusterArn, err)
			}
			c.AuthMethod = method
			return &types.Credentials{Regions: []types.RegionAuth{{Name: region, Clusters: []types.ClusterAuth{c}}}}, nil
		}
	}
	return nil, fmt.Errorf("cluster %s not found in the credentials file", clusterArn)
}

// selectedMethod returns a config holding only amc's selected auth method, or an error if it
// references a local certificate file.
func selectedMethod(amc types.AuthMethodConfig) (types.AuthMethodConfig, error) {
	authType, err := amc.SelectedAuthType(true)
	if err != nil {
		return types.AuthMethodConfig{}, err
	}
	var out types.AuthMethodConfig
	var caCert string
	switch authType {
	case types.AuthTypeTLS:
		return types.AuthMethodConfig{}, fmt.Errorf("TLS (client certificate) authentication is not supported with --via-lambda; the certificate files cannot be sent to the Lambda")
	case types.AuthTypeIAM:
		out.IAM = amc.IAM
	case types.AuthTypeSASLSCRAM:
		out.SASLScram, caCert = amc.SASLScram, amc.SASLScram.CACert
	case types.AuthTypeSASLPlain:
		out.SASLPlain, caCert = amc.SASLPlain, amc.SASLPlain.CACert
	case types.AuthTypeUnauthenticatedTLS:
		out.UnauthenticatedTLS, caCert = amc.UnauthenticatedTLS, amc.UnauthenticatedTLS.CACert
	case types.AuthTypeUnauthenticatedPlaintext:
		out.UnauthenticatedPlaintext = amc.UnauthenticatedPlaintext
	}
	if caCert != "" {
		return types.AuthMethodConfig{}, fmt.Errorf("%s with ca_cert is not supported with --via-lambda; the certificate file cannot be sent to the Lambda", authType)
	}
	return out, nil
}

// TrimState returns a state holding only the region and cluster entry for clusterArn: all the
// handler needs, and it keeps the request under the 6 MB invoke limit.
//
// The cluster entry keeps only AWSClientInformation, so the cluster the Lambda returns carries
// only the fresh scan, not the local entry's earlier data (e.g. metrics, costs). Callers must
// merge it into their state (KafkaAdminClientInformation.MergeFrom), not replace the entry.
func TrimState(state *types.State, clusterArn string) (*types.State, error) {
	cluster, err := FindCluster(state, clusterArn)
	if err != nil {
		return nil, err
	}
	// FindCluster validated the ARN. The entry is named from it, not from cluster.Region: the
	// handler looks the cluster up under the ARN's region.
	region, _ := RegionFromArn(clusterArn)
	// The Lambda runs in the cluster's VPC, so it uses the private endpoints: clear the public
	// ones, which the broker selection prefers and which need internet access from the subnets.
	info := cluster.AWSClientInformation
	b := &info.BootstrapBrokers
	b.BootstrapBrokerStringPublicSaslIam, b.BootstrapBrokerStringPublicSaslScram, b.BootstrapBrokerStringPublicTls = nil, nil, nil
	return &types.State{
		SchemaVersion: migrate.CurrentSchemaVersion,
		KcpBuildInfo:  state.KcpBuildInfo,
		Timestamp:     state.Timestamp,
		MSKSources: &types.MSKSourcesState{
			// Only what scan clusters reads (brokers, cluster config, networking). The previous
			// scan's topics/ACLs/groups, metrics and clients stay local: the CLI merges the
			// result into its own state, and the request and response share 6 MB limits.
			Regions: []types.DiscoveredRegion{{Name: region, Clusters: []types.DiscoveredCluster{{
				Name:                 cluster.Name,
				Arn:                  cluster.Arn,
				Region:               cluster.Region,
				AWSClientInformation: info,
			}}}},
		},
	}, nil
}

// BuildEvent builds the scan-clusters event for clusterArn from the local state and credentials
// file. Only tmp (temporary credentials) goes into the event. The state is trimmed (TrimState),
// so the result's cluster carries only the fresh scan: merge it into the local state (MergeFrom),
// do not replace the entry.
func BuildEvent(state *types.State, creds *types.Credentials, clusterArn string, tmp aws.Credentials) (Event, error) {
	region, err := RegionFromArn(clusterArn)
	if err != nil {
		return Event{}, err
	}
	if tmp.AccessKeyID == "" || tmp.SecretAccessKey == "" || tmp.SessionToken == "" {
		return Event{}, fmt.Errorf("temporary AWS credentials (with a session token) are required")
	}
	trimmed, err := TrimState(state, clusterArn)
	if err != nil {
		return Event{}, err
	}
	clusterCreds, err := ClusterCredentials(creds, clusterArn)
	if err != nil {
		return Event{}, err
	}
	credsYAML, err := clusterCreds.ToYaml()
	if err != nil {
		return Event{}, err
	}

	stateJSON, err := json.Marshal(trimmed)
	if err != nil {
		return Event{}, fmt.Errorf("failed to marshal state: %w", err)
	}
	stateB64, err := gzipBase64(stateJSON)
	if err != nil {
		return Event{}, fmt.Errorf("failed to compress state: %w", err)
	}

	return Event{
		ClusterArn:      clusterArn,
		Region:          region,
		Steps:           []string{StepScanClusters},
		StateGzipB64:    stateB64,
		CredentialsYAML: string(credsYAML),
		AccessKeyID:     tmp.AccessKeyID,
		SecretAccessKey: tmp.SecretAccessKey,
		SessionToken:    tmp.SessionToken,
	}, nil
}
