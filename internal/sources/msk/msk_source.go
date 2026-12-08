package msk

import (
	"context"
	"fmt"
	"log/slog"

	kafkatypes "github.com/aws/aws-sdk-go-v2/service/kafka/types"
	"github.com/confluentinc/kcp/internal/client"
	kafkaservice "github.com/confluentinc/kcp/internal/services/kafka"
	"github.com/confluentinc/kcp/internal/sources"
	"github.com/confluentinc/kcp/internal/types"
	"github.com/confluentinc/kcp/internal/utils"
)

// MSKSource implements the Source interface for AWS MSK clusters
type MSKSource struct {
	credentials *types.Credentials
}

// NewMSKSource creates a new MSK source
func NewMSKSource() *MSKSource {
	return &MSKSource{}
}

// Type returns the source type
func (s *MSKSource) Type() types.SourceType {
	return types.SourceTypeMSK
}

// LoadCredentials loads MSK credentials from a file
func (s *MSKSource) LoadCredentials(credentialsPath string) error {
	creds, errs := types.NewCredentialsFromFile(credentialsPath)
	if len(errs) > 0 {
		return fmt.Errorf("failed to load MSK credentials: %v", errs)
	}
	s.credentials = creds
	slog.Debug("loaded MSK credentials", "regions", len(creds.Regions))
	return nil
}

// GetClusters returns the list of MSK clusters from credentials
func (s *MSKSource) GetClusters() []sources.ClusterIdentifier {
	if s.credentials == nil {
		return nil
	}

	var clusters []sources.ClusterIdentifier
	for _, region := range s.credentials.Regions {
		for _, cluster := range region.Clusters {
			clusters = append(clusters, sources.ClusterIdentifier{
				Name:             cluster.Name,
				UniqueID:         cluster.Arn,
				BootstrapServers: nil, // Populated from state during scan
			})
		}
	}
	return clusters
}

// Scan performs scanning of all MSK clusters.
// opts.State must be non-nil — it contains broker addresses populated by kcp discover.
func (s *MSKSource) Scan(ctx context.Context, opts sources.ScanOptions) (*sources.ScanResult, error) {
	if s.credentials == nil {
		return nil, fmt.Errorf("credentials not loaded")
	}
	if opts.State == nil {
		return nil, fmt.Errorf("state is required for MSK scanning; run 'kcp discover' first")
	}

	slog.Info("starting MSK cluster scan")

	result := &sources.ScanResult{
		SourceType: types.SourceTypeMSK,
		Clusters:   make([]sources.ClusterScanResult, 0),
	}

	for _, regionAuth := range s.credentials.Regions {
		for _, clusterAuth := range regionAuth.Clusters {
			clusterResult, err := s.scanCluster(regionAuth.Name, clusterAuth, opts)
			if err != nil {
				slog.Warn(sources.SkippedClusterMsg, sources.SkippedClusterAttr, clusterAuth.Name, "error", err)
				continue
			}
			result.Clusters = append(result.Clusters, *clusterResult)
		}
	}

	slog.Info("MSK scan complete", "scanned", len(result.Clusters))
	return result, nil
}

func (s *MSKSource) scanCluster(region string, clusterAuth types.ClusterAuth, opts sources.ScanOptions) (*sources.ClusterScanResult, error) {
	discoveredCluster, err := s.findClusterInState(opts.State, region, clusterAuth.Arn)
	if err != nil {
		return nil, fmt.Errorf("failed to get cluster from discovery state: %v", err)
	}

	authType, err := clusterAuth.GetSelectedAuthType()
	if err != nil {
		return nil, fmt.Errorf("failed to determine auth type for cluster: %s in region: %s: %v", clusterAuth.Arn, region, err)
	}

	slog.Info(fmt.Sprintf("starting broker scan using %s authentication", authType))
	slog.Debug("starting broker scan", "clusterArn", clusterAuth.Arn, "authType", authType)

	brokerAddresses, err := discoveredCluster.AWSClientInformation.GetBootstrapBrokersForAuthType(authType)
	if err != nil {
		return nil, fmt.Errorf("failed to get broker addresses for cluster: %s in region: %s: %v", clusterAuth.Arn, region, err)
	}

	clientBrokerEncryptionInTransit := utils.GetClientBrokerEncryptionInTransit(discoveredCluster.AWSClientInformation.MskClusterConfig)
	kafkaVersion := utils.GetKafkaVersion(discoveredCluster.AWSClientInformation)

	kafkaAdmin, err := createKafkaAdmin(authType, brokerAddresses, clientBrokerEncryptionInTransit, region, kafkaVersion, clusterAuth)
	if err != nil {
		return nil, fmt.Errorf("failed to create Kafka admin: %v", err)
	}
	defer func() { _ = (*kafkaAdmin).Close() }()

	// Consumer-group discovery uses an isolated client pinned at Kafka 3.8.0
	// (see client.NewConsumerGroupClient). If it cannot be built (e.g. auth
	// error), degrade rather than fail the whole scan: log a warning and pass
	// a nil scanner, which ScanKafkaResources nil-guards.
	var groupScanner client.ConsumerGroupScanner
	groupClient, err := createConsumerGroupClient(authType, brokerAddresses, region, clusterAuth)
	if err != nil {
		slog.Warn("failed to create consumer group client; skipping consumer group discovery", "clusterArn", clusterAuth.Arn, "error", err)
	} else {
		groupScanner = groupClient
		defer func() { _ = groupClient.Close() }()
	}

	ks := kafkaservice.NewKafkaService(*kafkaAdmin, groupScanner, kafkaservice.KafkaServiceOpts{
		AuthType:           authType,
		ClusterArn:         clusterAuth.Arn,
		SkipTopics:         opts.SkipTopics,
		SkipACLs:           opts.SkipACLs,
		SkipConsumerGroups: opts.SkipConsumerGroups,
	})

	clusterType := discoveredCluster.AWSClientInformation.MskClusterConfig.ClusterType
	kafkaAdminInfo, err := ks.ScanKafkaResources(clusterType)
	if err != nil {
		return nil, fmt.Errorf("failed to scan Kafka resources: %v", err)
	}

	// Store the SASL mechanism used to connect (if applicable)
	if authType == types.AuthTypeSASLSCRAM && clusterAuth.AuthMethod.SASLScram != nil {
		kafkaAdminInfo.SaslMechanism = types.NormalizeSaslMechanism(clusterAuth.AuthMethod.SASLScram.Mechanism)
	}

	slog.Info("broker scan complete")
	slog.Debug("broker scan complete", "clusterArn", clusterAuth.Arn)

	return &sources.ClusterScanResult{
		Identifier: sources.ClusterIdentifier{
			Name:     discoveredCluster.Name,
			UniqueID: clusterAuth.Arn,
		},
		KafkaAdminInfo:     kafkaAdminInfo,
		SourceSpecificData: discoveredCluster.AWSClientInformation,
	}, nil
}

func (s *MSKSource) findClusterInState(state *types.State, region, clusterArn string) (*types.DiscoveredCluster, error) {
	if state.MSKSources == nil {
		return nil, fmt.Errorf("no MSK sources found in state file")
	}
	for i, currentRegion := range state.MSKSources.Regions {
		if currentRegion.Name == region {
			for j, currentCluster := range currentRegion.Clusters {
				if currentCluster.Arn == clusterArn {
					return &state.MSKSources.Regions[i].Clusters[j], nil
				}
			}
		}
	}
	return nil, fmt.Errorf("cluster %s not found in region %s", clusterArn, region)
}

func createKafkaAdmin(authType types.AuthType, brokerAddresses []string, clientBrokerEncryptionInTransit kafkatypes.ClientBroker, region string, kafkaVersion string, clusterAuth types.ClusterAuth) (*client.KafkaAdmin, error) {
	// MSK uses AWS-managed certificates; never skip TLS verification.
	authOpt, err := client.AdminOptionForAuthMethod(authType, clusterAuth.AuthMethod, false)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve auth option: %w", err)
	}

	kafkaAdmin, err := client.NewKafkaAdmin(brokerAddresses, clientBrokerEncryptionInTransit, region, kafkaVersion, authOpt)
	if err != nil {
		return nil, fmt.Errorf("failed to create Kafka admin: %v", err)
	}
	return &kafkaAdmin, nil
}

// createConsumerGroupClient builds the isolated consumer-group discovery client
// (client.NewConsumerGroupClient pins Kafka 3.8.0 internally; no version is
// passed here). Mirrors createKafkaAdmin's auth resolution.
func createConsumerGroupClient(authType types.AuthType, brokerAddresses []string, region string, clusterAuth types.ClusterAuth) (*client.ConsumerGroupClient, error) {
	// MSK uses AWS-managed certificates; never skip TLS verification.
	authOpt, err := client.AdminOptionForAuthMethod(authType, clusterAuth.AuthMethod, false)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve auth option: %w", err)
	}

	groupClient, err := client.NewConsumerGroupClient(brokerAddresses, region, authOpt)
	if err != nil {
		return nil, fmt.Errorf("failed to create consumer group client: %w", err)
	}
	return groupClient, nil
}
