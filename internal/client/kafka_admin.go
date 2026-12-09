package client

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/IBM/sarama"
	"github.com/aws/aws-msk-iam-sasl-signer-go/signer"
	kafkatypes "github.com/aws/aws-sdk-go-v2/service/kafka/types"
	"github.com/confluentinc/kcp/internal/retry"
	"github.com/confluentinc/kcp/internal/types"
	"github.com/confluentinc/kcp/internal/utils"
)

// AdminConfig holds the configuration for creating a Kafka admin client
type AdminConfig struct {
	authType                 types.AuthType
	username                 string
	password                 string
	saslMechanism            string
	insecureSkipTLSVerify    bool
	awsAccessKey             string
	awsAccessSecret          string
	caCertFile               string
	clientCertFile           string
	clientKeyFile            string
	disableTLS               bool
	disableTopicAutoCreation bool
}

// AdminOption is a function type for configuring the Kafka admin client
type AdminOption func(*AdminConfig)

// WithIAMAuth configures the admin client to use IAM authentication
func WithIAMAuth() AdminOption {
	return func(config *AdminConfig) {
		config.authType = types.AuthTypeIAM
	}
}

// WithSASLSCRAMAuth configures the admin client to use SASL/SCRAM authentication.
// Set insecureSkipTLSVerify to true only in test environments with self-signed certificates.
func WithSASLSCRAMAuth(username, password, mechanism, caCertFile string, insecureSkipTLSVerify bool) AdminOption {
	return func(config *AdminConfig) {
		config.authType = types.AuthTypeSASLSCRAM
		config.username = username
		config.password = password
		config.saslMechanism = mechanism
		config.caCertFile = caCertFile
		config.insecureSkipTLSVerify = insecureSkipTLSVerify
	}
}

// WithUnauthenticatedTlsAuth configures one-way (server-only) TLS with no client
// auth. insecureSkipTLSVerify disables certificate verification (test envs only).
func WithUnauthenticatedTlsAuth(caCertFile string, insecureSkipTLSVerify bool) AdminOption {
	return func(config *AdminConfig) {
		config.authType = types.AuthTypeUnauthenticatedTLS
		config.caCertFile = caCertFile
		config.insecureSkipTLSVerify = insecureSkipTLSVerify
	}
}

func WithUnauthenticatedPlaintextAuth() AdminOption {
	return func(config *AdminConfig) {
		config.authType = types.AuthTypeUnauthenticatedPlaintext
	}
}

// WithTLSAuth configures mutual TLS (client cert + key). insecureSkipTLSVerify
// disables server-certificate verification (test envs only).
func WithTLSAuth(caCertFile string, clientCertFile string, clientKeyFile string, insecureSkipTLSVerify bool) AdminOption {
	return func(config *AdminConfig) {
		config.authType = types.AuthTypeTLS
		config.caCertFile = caCertFile
		config.clientCertFile = clientCertFile
		config.clientKeyFile = clientKeyFile
		config.insecureSkipTLSVerify = insecureSkipTLSVerify
	}
}

// WithSASLPlainAuth configures SASL/PLAIN over TLS (SASL_SSL) — used for Confluent
// Cloud and any TLS-wrapped SASL/PLAIN listener. insecureSkipTLSVerify disables
// certificate verification (test envs only). For a cleartext SASL_PLAINTEXT
// listener use WithSASLPlainAuthNoTLS.
func WithSASLPlainAuth(username, password, caCertFile string, insecureSkipTLSVerify bool) AdminOption {
	return func(config *AdminConfig) {
		config.authType = types.AuthTypeSASLPlain
		config.username = username
		config.password = password
		config.caCertFile = caCertFile
		config.insecureSkipTLSVerify = insecureSkipTLSVerify
	}
}

// WithSASLPlainAuthNoTLS configures SASL/PLAIN authentication without TLS encryption.
// Used for source clusters on SASL_PLAINTEXT listeners. For TLS-wrapped SASL/PLAIN
// (SASL_SSL) use WithSASLPlainAuth.
func WithSASLPlainAuthNoTLS(username, password string) AdminOption {
	return func(config *AdminConfig) {
		config.authType = types.AuthTypeSASLPlain
		config.username = username
		config.password = password
		config.disableTLS = true
	}
}

// WithInsecureSkipVerify disables TLS certificate verification. Prefer the
// per-auth insecureSkipTLSVerify parameter on the With*Auth builders; this
// standalone override remains for callers that set auth and skip separately.
func WithInsecureSkipVerify() AdminOption {
	return func(config *AdminConfig) {
		config.insecureSkipTLSVerify = true
	}
}

// WithTopicAutoCreationDisabled makes every metadata request the client sends ask the broker not to create a
// missing topic. sarama asks it to by default (Metadata.AllowAutoTopicCreation), so a client that looks up a
// topic deleted mid-run, on a broker with auto.create.topics.enable, would recreate it empty. Off by default:
// every existing client keeps sarama's default. A route conversion's high-water-mark sweep sets it.
func WithTopicAutoCreationDisabled() AdminOption {
	return func(config *AdminConfig) {
		config.disableTopicAutoCreation = true
	}
}

// AdminOptionForAuthMethod maps an auth type + method config to the corresponding
// AdminOption. skipTLSVerify is threaded into EVERY TLS-bearing path (SASL/SCRAM,
// SASL/PLAIN-over-TLS, unauthenticated-TLS, mTLS) so a caller does not need a
// separate WithInsecureSkipVerify() override; IAM is MSK-only (AWS public CA), so
// it never skips. A supplied ca_cert is plumbed through so a custom CA is trusted
// on the source connection itself — not only in the cluster-link truststore. IAM
// lives here, in the client package — never in the osk package (Apache Kafka has
// no IAM).
func AdminOptionForAuthMethod(authType types.AuthType, auth types.AuthMethodConfig, skipTLSVerify bool) (AdminOption, error) {
	switch authType {
	case types.AuthTypeIAM:
		return WithIAMAuth(), nil
	case types.AuthTypeSASLSCRAM:
		if auth.SASLScram == nil {
			return nil, fmt.Errorf("auth type %q selected but sasl_scram config is nil", authType)
		}
		return WithSASLSCRAMAuth(auth.SASLScram.Username, auth.SASLScram.Password, auth.SASLScram.Mechanism, auth.SASLScram.CACert, skipTLSVerify), nil
	case types.AuthTypeSASLPlain:
		if auth.SASLPlain == nil {
			return nil, fmt.Errorf("auth type %q selected but sasl_plain config is nil", authType)
		}
		// SASL/PLAIN over TLS (SASL_SSL) when the credential supplies a ca_cert OR
		// sets the explicit tls signal (UseTLS); otherwise SASL_PLAINTEXT. ca_cert
		// signals a TLS listener with a custom CA to trust; UseTLS signals a TLS
		// listener whose CA is in the system trust store (public CA, e.g. Confluent
		// Cloud) — CACert stays "" there so WithSASLPlainAuth falls back to system
		// roots (utils.OptionalCACertPool("") → nil pool → system roots). Neither
		// signal (the default for every existing scan/cutover/migrate config, which
		// never sets UseTLS) → SASL_PLAINTEXT, exactly as before.
		if auth.SASLPlain.CACert != "" || auth.SASLPlain.UseTLS {
			return WithSASLPlainAuth(auth.SASLPlain.Username, auth.SASLPlain.Password, auth.SASLPlain.CACert, skipTLSVerify), nil
		}
		return WithSASLPlainAuthNoTLS(auth.SASLPlain.Username, auth.SASLPlain.Password), nil
	case types.AuthTypeUnauthenticatedTLS:
		if auth.UnauthenticatedTLS == nil {
			return nil, fmt.Errorf("auth type %q selected but unauthenticated_tls config is nil", authType)
		}
		return WithUnauthenticatedTlsAuth(auth.UnauthenticatedTLS.CACert, skipTLSVerify), nil
	case types.AuthTypeUnauthenticatedPlaintext:
		return WithUnauthenticatedPlaintextAuth(), nil
	case types.AuthTypeTLS:
		if auth.TLS == nil {
			return nil, fmt.Errorf("auth type %q selected but tls config is nil", authType)
		}
		return WithTLSAuth(auth.TLS.CACert, auth.TLS.ClientCert, auth.TLS.ClientKey, skipTLSVerify), nil
	default:
		return nil, fmt.Errorf("auth type %q not supported", authType)
	}
}

func configureSASLTypeOAuthAuthentication(config *sarama.Config, region string, insecureSkipVerify bool) {
	slog.Debug("configuring SASL/OAuth (IAM) authentication")
	config.Net.TLS.Enable = true
	// MSK presents Amazon's public CA, so no custom CA pool — just honor skip-verify.
	config.Net.TLS.Config = utils.TLSClientConfig(nil, insecureSkipVerify)
	config.Net.SASL.Enable = true
	config.Net.SASL.Mechanism = sarama.SASLTypeOAuth
	config.Net.SASL.TokenProvider = &MSKAccessTokenProvider{region: region}
}

// tlsConfigWithCA builds a *tls.Config trusting the given CA PEM file (system
// roots when caCertFile is empty), honoring insecureSkipVerify. Shared by the
// SASL/SCRAM, SASL/PLAIN (TLS), unauthenticated-TLS, and mTLS paths so a custom
// CA (self-managed/OSK SASL_SSL) is trusted on the source connection — not only
// in the cluster-link truststore. MSK uses Amazon's public CA, so caCertFile is
// empty there and this falls back to system roots.
func tlsConfigWithCA(caCertFile string, insecureSkipVerify bool) (*tls.Config, error) {
	pool, err := utils.OptionalCACertPool(caCertFile)
	if err != nil {
		return nil, err
	}
	return utils.TLSClientConfig(pool, insecureSkipVerify), nil
}

func configureSASLTypeSCRAMAuthentication(config *sarama.Config, username string, password string, mechanism string, caCertFile string, insecureSkipTLSVerify bool) error {
	slog.Debug("configuring SASL/SCRAM authentication", "mechanism", mechanism, "insecure_skip_tls_verify", insecureSkipTLSVerify)
	if insecureSkipTLSVerify {
		slog.Warn("TLS certificate verification is disabled - this should only be used in test environments with self-signed certificates")
	}
	tlsCfg, err := tlsConfigWithCA(caCertFile, insecureSkipTLSVerify)
	if err != nil {
		return err
	}
	config.Net.TLS.Enable = true
	config.Net.TLS.Config = tlsCfg
	config.Net.SASL.Enable = true
	config.Net.SASL.User = username
	config.Net.SASL.Password = password
	config.Net.SASL.Handshake = true

	// Default to SHA256 for OSK clusters (most common in open source)
	// MSK credentials are explicitly set to SHA512 during discovery (AWS MSK requirement)
	switch mechanism {
	case "", "SHA256", "SCRAM-SHA-256":
		config.Net.SASL.SCRAMClientGeneratorFunc = func() sarama.SCRAMClient {
			return &XDGSCRAMClient{HashGeneratorFcn: SHA256}
		}
		config.Net.SASL.Mechanism = sarama.SASLTypeSCRAMSHA256
	case "SHA512", "SCRAM-SHA-512":
		config.Net.SASL.SCRAMClientGeneratorFunc = func() sarama.SCRAMClient {
			return &XDGSCRAMClient{HashGeneratorFcn: SHA512}
		}
		config.Net.SASL.Mechanism = sarama.SASLTypeSCRAMSHA512
	default:
		return fmt.Errorf("unsupported SASL mechanism %q: must be SHA256, SHA512, SCRAM-SHA-256, or SCRAM-SHA-512", mechanism)
	}
	return nil
}

func configureSASLTypePlainAuthentication(config *sarama.Config, username string, password string, withTLSEncryption bool, caCertFile string, insecureSkipVerify bool) error {
	slog.Debug("configuring SASL/PLAIN authentication", "enableTlsEncryption", withTLSEncryption)
	if !withTLSEncryption {
		slog.Warn("SASL/PLAIN without TLS: credentials will be transmitted in cleartext over the network")
	}
	config.Net.TLS.Enable = withTLSEncryption
	if withTLSEncryption {
		tlsCfg, err := tlsConfigWithCA(caCertFile, insecureSkipVerify)
		if err != nil {
			return err
		}
		config.Net.TLS.Config = tlsCfg
	}
	config.Net.SASL.Enable = true
	config.Net.SASL.User = username
	config.Net.SASL.Password = password
	config.Net.SASL.Mechanism = sarama.SASLTypePlaintext
	return nil
}

func configureUnauthenticatedAuthentication(config *sarama.Config, withTLSEncryption bool, caCertFile string, insecureSkipVerify bool) error {
	slog.Debug("enabling TLS encryption", "enableTlsEncryption", withTLSEncryption)
	config.Net.TLS.Enable = withTLSEncryption
	tlsCfg, err := tlsConfigWithCA(caCertFile, insecureSkipVerify)
	if err != nil {
		return err
	}
	config.Net.TLS.Config = tlsCfg
	return nil
}

func configureTLSAuth(config *sarama.Config, caCertFile string, clientCertFile string, clientKeyFile string, insecureSkipVerify bool) error {
	tlsConfig, err := tlsConfigWithCA(caCertFile, insecureSkipVerify)
	if err != nil {
		return err
	}
	if err := utils.AppendClientCert(tlsConfig, clientCertFile, clientKeyFile); err != nil {
		return err
	}

	config.Net.TLS.Enable = true
	config.Net.TLS.Config = tlsConfig
	return nil
}

func configureCommonSettings(config *sarama.Config, clientID string, kafkaVersion sarama.KafkaVersion) {
	config.Version = kafkaVersion
	config.ClientID = clientID

	// Network-level timeout configurations
	config.Net.DialTimeout = 10 * time.Second // Connection establishment timeout
	config.Net.ReadTimeout = 30 * time.Second // Socket read operations timeout
	config.Net.KeepAlive = 30 * time.Second   // TCP keep-alive interval

	// Request-specific timeout configurations
	config.Metadata.Timeout = 15 * time.Second // Metadata request timeout

	// Retry configuration with backoff
	config.Metadata.Retry.Max = 3
	config.Metadata.Retry.Backoff = 250 * time.Millisecond
}

// ClusterKafkaMetadata represents cluster information including brokers, controller, and cluster ID
type ClusterKafkaMetadata struct {
	Brokers      []*sarama.Broker
	ControllerID int32
	ClusterID    string
}

// KafkaAdmin interface defines the Kafka admin operations we need
type KafkaAdmin interface {
	ListTopicsWithConfigs() (map[string]sarama.TopicDetail, error)
	ListTopicsWithNonDefaultConfigs() (map[string]sarama.TopicDetail, error)
	ListTopicInternalFlags(ctx context.Context) (map[string]bool, error)
	GetClusterKafkaMetadata() (*ClusterKafkaMetadata, error)
	ClusterID(ctx context.Context) (string, error)
	DescribeConfig() ([]sarama.ConfigEntry, error)
	ListAcls() ([]sarama.ResourceAcls, error)
	Close() error
}

// MSKAccessTokenProvider implements sarama.AccessTokenProvider for MSK IAM authentication
type MSKAccessTokenProvider struct {
	region string
}

func (m *MSKAccessTokenProvider) Token() (*sarama.AccessToken, error) {
	token, _, err := signer.GenerateAuthToken(context.TODO(), m.region)

	return &sarama.AccessToken{Token: token}, err
}

// KafkaAdminClient wraps sarama.ClusterAdmin to implement our KafkaAdmin interface
type KafkaAdminClient struct {
	admin           sarama.ClusterAdmin
	region          string
	config          AdminConfig
	saramaConfig    *sarama.Config
	resourceAcls    map[string]sarama.ResourceAcls
	brokerAddresses []string
}

/*
A custom implementation of the ListTopics() function in Sarama that returns all topic configs
instead of just overridden configs. This was done to reduce the number of requests to the broker.
https://github.com/IBM/sarama/blob/main/admin.go#L349
*/
func (k *KafkaAdminClient) ListTopicsWithConfigs() (map[string]sarama.TopicDetail, error) {
	// Include ALL configs without filtering (no default/sensitive filtering)
	return k.listTopicsWithConfigs(func(*sarama.ConfigEntry) bool { return true })
}

// ListTopicsWithNonDefaultConfigs is like ListTopicsWithConfigs but ConfigEntries
// contains only configs explicitly set at the topic level (DYNAMIC_TOPIC_CONFIG,
// sarama.SourceTopic), not server/broker/static defaults — the set faithful for
// recreating a topic.
func (k *KafkaAdminClient) ListTopicsWithNonDefaultConfigs() (map[string]sarama.TopicDetail, error) {
	// keep only configs explicitly set at the topic level
	return k.listTopicsWithConfigs(func(entry *sarama.ConfigEntry) bool {
		return entry.Source == sarama.SourceTopic
	})
}

// ListTopicInternalFlags returns every topic of an all-topics metadata request,
// keyed by name, with the broker's own IsInternal flag. Brokers include the
// Kafka-internal topics (__consumer_offsets, __transaction_state) in that
// response; unlike ListTopicsWithConfigs (which reports them like any other
// topic, and whose output scan depends on), this exposes the flag so a caller
// that wants user topics only can drop them by the broker's word rather than by
// a name prefix. It sends no DescribeConfigs request. A connection error is
// retried (internal/retry) after closing the controller's connection.
func (k *KafkaAdminClient) ListTopicInternalFlags(ctx context.Context) (map[string]bool, error) {
	var flags map[string]bool
	err := retry.Do(ctx, "kafka.list_topics", func(context.Context) error {
		var err error
		flags, err = k.listTopicInternalFlagsOnce()
		return err
	}, retry.WithBeforeRetry(k.closeController))
	return flags, err
}

// listTopicInternalFlagsOnce is one attempt of ListTopicInternalFlags.
func (k *KafkaAdminClient) listTopicInternalFlagsOnce() (map[string]bool, error) {
	controller, err := k.admin.Controller()
	if err != nil {
		return nil, fmt.Errorf("failed to get controller: %w", err)
	}
	metadataResp, err := controller.GetMetadata(sarama.NewMetadataRequest(k.saramaConfig.Version, nil))
	if err != nil {
		return nil, fmt.Errorf("failed to get metadata: %w", err)
	}
	flags := make(map[string]bool, len(metadataResp.Topics))
	for _, topic := range metadataResp.Topics {
		flags[topic.Name] = topic.IsInternal
	}
	return flags, nil
}

// listTopicsWithConfigs is the shared controller + metadata + DescribeConfigs flow
// used by ListTopicsWithConfigs and ListTopicsWithNonDefaultConfigs. The keep
// predicate decides which config entries are retained on each topic.
func (k *KafkaAdminClient) listTopicsWithConfigs(keep func(*sarama.ConfigEntry) bool) (map[string]sarama.TopicDetail, error) {
	// Get controller to use as a connection broker to avoid opening a new broker connection
	controller, err := k.admin.Controller()
	if err != nil {
		return nil, fmt.Errorf("failed to get controller: %w", err)
	}

	// Send the all-topic MetadataRequest
	metadataReq := sarama.NewMetadataRequest(k.saramaConfig.Version, nil)
	metadataResp, err := controller.GetMetadata(metadataReq)
	if err != nil {
		return nil, fmt.Errorf("failed to get metadata: %w", err)
	}

	topicsDetailsMap := make(map[string]sarama.TopicDetail)
	var describeConfigsResources []*sarama.ConfigResource

	if len(metadataResp.Topics) == 0 && len(metadataResp.Brokers) > 0 {
		slog.Warn("no topics found in metadata response, this cluster may have no user topics or the client may lack permissions")
	}

	for _, topic := range metadataResp.Topics {
		topicDetails := sarama.TopicDetail{
			NumPartitions: int32(len(topic.Partitions)),
		}
		if len(topic.Partitions) > 0 {
			topicDetails.ReplicaAssignment = map[int32][]int32{}
			for _, partition := range topic.Partitions {
				topicDetails.ReplicaAssignment[partition.ID] = partition.Replicas
			}
			topicDetails.ReplicationFactor = int16(len(topic.Partitions[0].Replicas))
		}
		topicsDetailsMap[topic.Name] = topicDetails

		// we populate the resources we want to describe from the MetadataResponse
		topicResource := &sarama.ConfigResource{
			Type: sarama.TopicResource,
			Name: topic.Name,
		}
		describeConfigsResources = append(describeConfigsResources, topicResource)
	}

	// Send the DescribeConfigsRequest
	describeConfigsReq := &sarama.DescribeConfigsRequest{
		Resources: describeConfigsResources,
	}

	if k.saramaConfig.Version.IsAtLeast(sarama.V1_1_0_0) {
		describeConfigsReq.Version = 1
	}

	if k.saramaConfig.Version.IsAtLeast(sarama.V2_0_0_0) {
		describeConfigsReq.Version = 2
	}

	describeConfigsResp, err := controller.DescribeConfigs(describeConfigsReq)
	if err != nil {
		return nil, fmt.Errorf("failed to describe configs: %w", err)
	}

	for _, resource := range describeConfigsResp.Resources {
		topicDetails := topicsDetailsMap[resource.Name]
		topicDetails.ConfigEntries = make(map[string]*string)

		for _, entry := range resource.Configs {
			if !keep(entry) {
				continue
			}
			v := entry.Value
			topicDetails.ConfigEntries[entry.Name] = &v
		}

		topicsDetailsMap[resource.Name] = topicDetails
	}

	return topicsDetailsMap, nil
}

func (k *KafkaAdminClient) DescribeConfig() ([]sarama.ConfigEntry, error) {
	return k.admin.DescribeConfig(sarama.ConfigResource{
		Type: sarama.ConfigResourceType(sarama.ConfigResourceType(sarama.BrokerResource)),
		Name: "1",
	})
}

func (k *KafkaAdminClient) GetClusterKafkaMetadata() (*ClusterKafkaMetadata, error) {
	brokers, controllerID, err := k.admin.DescribeCluster()
	if err != nil {
		return nil, err
	}

	var clusterID string
	// Get cluster ID by connecting to a broker and requesting metadata
	if len(brokers) > 0 {
		clusterID, err = k.getClusterIDFromBroker(brokers[0])
		if err != nil {
			return nil, err
		}
	}

	return &ClusterKafkaMetadata{
		Brokers:      brokers,
		ControllerID: controllerID,
		ClusterID:    clusterID,
	}, nil
}

// ClusterID reads the cluster's own id, as GetClusterKafkaMetadata does, retrying a connection error
// (internal/retry) after closing the controller's connection. Migration paths call it; scan keeps
// GetClusterKafkaMetadata's single attempt.
func (k *KafkaAdminClient) ClusterID(ctx context.Context) (string, error) {
	var id string
	err := retry.Do(ctx, "kafka.cluster_id", func(context.Context) error {
		md, err := k.GetClusterKafkaMetadata()
		if err != nil {
			return err
		}
		id = md.ClusterID
		return nil
	}, retry.WithBeforeRetry(k.closeController))
	return id, err
}

// closeController closes the controller's connection so the next request reconnects: sarama fails every
// request on a connection that broke until the broker is closed. A close's own error is not a result.
func (k *KafkaAdminClient) closeController() {
	if b, err := k.admin.Controller(); err == nil {
		_ = b.Close()
	}
}

// getClusterIDFromBroker establishes a connection to a specific broker and retrieves the cluster ID
func (k *KafkaAdminClient) getClusterIDFromBroker(broker *sarama.Broker) (string, error) {
	// Create a new broker connection
	brokerConn := sarama.NewBroker(broker.Addr())
	err := brokerConn.Open(k.saramaConfig)
	if err != nil {
		return "", fmt.Errorf("failed to open broker connection: %w", err)
	}
	defer func() { _ = brokerConn.Close() }()

	// Request metadata from the broker
	metadataReq := &sarama.MetadataRequest{Version: 7}
	metadata, err := brokerConn.GetMetadata(metadataReq)

	if err != nil {
		return "", fmt.Errorf("failed to get metadata: %w", err)
	}

	if metadata.ClusterID == nil {
		return "", fmt.Errorf("cluster ID not available in metadata")
	}

	return *metadata.ClusterID, nil
}

// ErrDescribeAclsRejected marks an error code the broker returned in the DescribeAcls response
// (as opposed to a connection, auth or client-side error).
var ErrDescribeAclsRejected = errors.New("broker rejected DescribeAcls")

func (k *KafkaAdminClient) ListAcls() ([]sarama.ResourceAcls, error) {
	aclFilter := sarama.AclFilter{
		// nil means any resource name, principal, or host.
		ResourceType:              sarama.AclResourceAny,
		ResourceName:              nil,
		ResourcePatternTypeFilter: sarama.AclPatternAny,
		Principal:                 nil,
		Host:                      nil,
		Operation:                 sarama.AclOperationAny,
		PermissionType:            sarama.AclPermissionAny,
	}

	// sarama's ClusterAdmin.ListAcls ignores the response-level error code, so an
	// authorization failure looks like "no ACLs". Replicate its request here and
	// surface rsp.Err instead.
	request := &sarama.DescribeAclsRequest{AclFilter: aclFilter}
	if k.saramaConfig != nil && k.saramaConfig.Version.IsAtLeast(sarama.V2_0_0_0) {
		request.Version = 1
	}

	controller, err := k.admin.Controller()
	if err != nil {
		return nil, fmt.Errorf("failed to list ACLs: %w", err)
	}

	rsp, err := controller.DescribeAcls(request)
	if err != nil {
		return nil, fmt.Errorf("failed to list ACLs: %w", err)
	}

	// SECURITY_DISABLED: the cluster has no authorizer, so it has no ACLs (and enforces none).
	// That is "scanned, none", as sarama's own ListAcls reported it.
	if rsp.Err == sarama.ErrSecurityDisabled {
		slog.Debug("cluster has no authorizer configured (SECURITY_DISABLED); recording no ACLs")
		return []sarama.ResourceAcls{}, nil
	}
	if rsp.Err != sarama.ErrNoError {
		if rsp.ErrMsg != nil && *rsp.ErrMsg != "" {
			return nil, fmt.Errorf("failed to list ACLs: %w: %w: %s", ErrDescribeAclsRejected, rsp.Err, *rsp.ErrMsg)
		}
		return nil, fmt.Errorf("failed to list ACLs: %w: %w", ErrDescribeAclsRejected, rsp.Err)
	}

	result := make([]sarama.ResourceAcls, 0, len(rsp.ResourceAcls))
	for _, a := range rsp.ResourceAcls {
		result = append(result, *a)
	}

	return result, nil
}

func (k *KafkaAdminClient) Close() error {
	return k.admin.Close()
}

// buildKafkaClientConfig applies opts to a fresh AdminConfig (defaulting to IAM
// auth, same as NewKafkaClient/NewKafkaAdmin always have), then runs the shared
// per-authType configurator switch against a *sarama.Config pinned to version.
// It returns the resolved AdminConfig alongside the *sarama.Config so callers can
// still report authType in their own error messages.
//
// Shared by NewKafkaClient (pinned at sarama.V2_6_0_0, for offset fetching and the
// rest of scanning) and NewConsumerGroupClient (pinned at sarama.V3_8_0_0, the
// version KIP-848 ListGroups v5 requires) so the auth switch is defined once.
func buildKafkaClientConfig(region string, version sarama.KafkaVersion, opts ...AdminOption) (*sarama.Config, AdminConfig, error) {
	config := AdminConfig{
		authType: types.AuthTypeIAM,
	}
	for _, opt := range opts {
		opt(&config)
	}

	saramaConfig := sarama.NewConfig()
	configureCommonSettings(saramaConfig, "kcp-cli", version)

	switch config.authType {
	case types.AuthTypeIAM:
		configureSASLTypeOAuthAuthentication(saramaConfig, region, config.insecureSkipTLSVerify)
	case types.AuthTypeSASLSCRAM:
		if err := configureSASLTypeSCRAMAuthentication(saramaConfig, config.username, config.password, config.saslMechanism, config.caCertFile, config.insecureSkipTLSVerify); err != nil {
			return nil, config, fmt.Errorf("failed to configure SASL/SCRAM authentication: %w", err)
		}
	case types.AuthTypeSASLPlain:
		if err := configureSASLTypePlainAuthentication(saramaConfig, config.username, config.password, !config.disableTLS, config.caCertFile, config.insecureSkipTLSVerify); err != nil {
			return nil, config, fmt.Errorf("failed to configure SASL/PLAIN authentication: %w", err)
		}
	case types.AuthTypeUnauthenticatedTLS:
		if err := configureUnauthenticatedAuthentication(saramaConfig, true, config.caCertFile, config.insecureSkipTLSVerify); err != nil {
			return nil, config, fmt.Errorf("failed to configure unauthenticated TLS authentication: %w", err)
		}
	case types.AuthTypeUnauthenticatedPlaintext:
		if err := configureUnauthenticatedAuthentication(saramaConfig, false, config.caCertFile, config.insecureSkipTLSVerify); err != nil {
			return nil, config, fmt.Errorf("failed to configure unauthenticated plaintext authentication: %w", err)
		}
	case types.AuthTypeTLS:
		if err := configureTLSAuth(saramaConfig, config.caCertFile, config.clientCertFile, config.clientKeyFile, config.insecureSkipTLSVerify); err != nil {
			return nil, config, fmt.Errorf("failed to configure TLS authentication: %w", err)
		}
	default:
		return nil, config, fmt.Errorf("auth type %v not supported", config.authType)
	}

	if config.disableTopicAutoCreation {
		saramaConfig.Metadata.AllowAutoTopicCreation = false
	}
	return saramaConfig, config, nil
}

// NewKafkaClient creates a sarama.Client (not a ClusterAdmin) for offset fetching.
// Uses the same auth configuration options as NewKafkaAdmin.
func NewKafkaClient(brokerAddresses []string, region string, opts ...AdminOption) (sarama.Client, error) {
	saramaConfig, config, err := buildKafkaClientConfig(region, sarama.V2_6_0_0, opts...)
	if err != nil {
		return nil, err
	}

	client, err := sarama.NewClient(brokerAddresses, saramaConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create Kafka client: authType=%v brokerAddresses=%v error=%w", config.authType, brokerAddresses, err)
	}

	return client, nil
}

// NewKafkaAdmin creates a new Kafka admin client for the given broker addresses and region
func NewKafkaAdmin(brokerAddresses []string, clientBrokerEncryptionInTransit kafkatypes.ClientBroker, region string, kafkaVersion string, opts ...AdminOption) (KafkaAdmin, error) {
	// Default configuration
	config := AdminConfig{
		authType: types.AuthTypeIAM, // Default to IAM auth
	}

	// Apply all options
	for _, opt := range opts {
		opt(&config)
	}

	saramaKafkaVersion, err := sarama.ParseKafkaVersion(kafkaVersion)
	if err != nil {
		return nil, fmt.Errorf("failed to parse Kafka version: %v", err)
	}

	saramaConfig := sarama.NewConfig()
	configureCommonSettings(saramaConfig, "kcp-cli", saramaKafkaVersion)

	switch config.authType {
	case types.AuthTypeIAM:
		configureSASLTypeOAuthAuthentication(saramaConfig, region, config.insecureSkipTLSVerify)
	case types.AuthTypeSASLSCRAM:
		if err := configureSASLTypeSCRAMAuthentication(saramaConfig, config.username, config.password, config.saslMechanism, config.caCertFile, config.insecureSkipTLSVerify); err != nil {
			return nil, fmt.Errorf("failed to configure SASL/SCRAM authentication: %w", err)
		}
	case types.AuthTypeSASLPlain:
		if err := configureSASLTypePlainAuthentication(saramaConfig, config.username, config.password, !config.disableTLS, config.caCertFile, config.insecureSkipTLSVerify); err != nil {
			return nil, fmt.Errorf("failed to configure SASL/PLAIN authentication: %w", err)
		}
	case types.AuthTypeUnauthenticatedTLS:
		if err := configureUnauthenticatedAuthentication(saramaConfig, true, config.caCertFile, config.insecureSkipTLSVerify); err != nil {
			return nil, fmt.Errorf("failed to configure unauthenticated TLS authentication: %w", err)
		}
	case types.AuthTypeUnauthenticatedPlaintext:
		if err := configureUnauthenticatedAuthentication(saramaConfig, false, config.caCertFile, config.insecureSkipTLSVerify); err != nil {
			return nil, fmt.Errorf("failed to configure unauthenticated plaintext authentication: %w", err)
		}
	case types.AuthTypeTLS:
		err := configureTLSAuth(saramaConfig, config.caCertFile, config.clientCertFile, config.clientKeyFile, config.insecureSkipTLSVerify)
		if err != nil {
			return nil, fmt.Errorf("failed to configure TLS authentication: %w", err)
		}
	default:
		return nil, fmt.Errorf("auth type: %v not yet supported", config.authType)
	}

	admin, err := sarama.NewClusterAdmin(brokerAddresses, saramaConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create admin client: authType=%v brokerAddresses=%v error=%v", config.authType, brokerAddresses, err)
	}

	return &KafkaAdminClient{
		admin:           admin,
		region:          region,
		config:          config,
		saramaConfig:    saramaConfig,
		resourceAcls:    make(map[string]sarama.ResourceAcls),
		brokerAddresses: brokerAddresses,
	}, nil
}
