package clusters

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/confluentinc/kcp/internal/build_info"
	"github.com/confluentinc/kcp/internal/client"
	"github.com/confluentinc/kcp/internal/lambdascan"
	"github.com/confluentinc/kcp/internal/services/iampolicy"
	jmx "github.com/confluentinc/kcp/internal/services/jmx"
	prometheussvc "github.com/confluentinc/kcp/internal/services/prometheus"
	"github.com/confluentinc/kcp/internal/sources"
	lambdasource "github.com/confluentinc/kcp/internal/sources/lambda"
	"github.com/confluentinc/kcp/internal/sources/msk"
	"github.com/confluentinc/kcp/internal/sources/osk"
	"github.com/confluentinc/kcp/internal/types"
	"github.com/confluentinc/kcp/internal/utils"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

var (
	stateFile          string
	credentialsFile    string
	sourceType         string
	skipTopics         bool
	skipACLs           bool
	skipConsumerGroups bool
	metricsSource      string
	metricsDuration    string
	metricsInterval    string
	metricsRange       string

	viaLambda              bool
	lambdaClusterArns      []string
	lambdaSubnetIDs        []string
	lambdaSecurityGroupIDs []string
	lambdaZip              string

	// newLambdaScanner builds the lambdascan client per region; replaced in tests.
	newLambdaScanner = lambdasource.DefaultScanner
)

func scanClustersIAMAnnotation() string {
	return iampolicy.RenderStatements(
		"Only required for `--source-type msk`. Apache Kafka scans use credentials from the credentials file, not AWS IAM.",
		[]iampolicy.Statement{
			{
				Sid: "MSKClusterKafkaAccess",
				Actions: []string{
					"kafka-cluster:Connect",
					"kafka-cluster:DescribeCluster",
					"kafka-cluster:DescribeClusterDynamicConfiguration",
					"kafka-cluster:DescribeGroup",
					"kafka-cluster:DescribeTopic",
				},
				Resources: []string{
					"arn:aws:kafka:<AWS REGION>:<AWS ACCOUNT ID>:topic/<MSK CLUSTER NAME>/<MSK CLUSTER ID>/*",
					"arn:aws:kafka:<AWS REGION>:<AWS ACCOUNT ID>:group/<MSK CLUSTER NAME>/<MSK CLUSTER ID>/*",
					"arn:aws:kafka:<AWS REGION>:<AWS ACCOUNT ID>:cluster/<MSK CLUSTER NAME>/<MSK CLUSTER ID>",
				},
			},
		},
	) + "\n\n" + iampolicy.RenderStatements(
		"Additionally required for `--via-lambda`. The caller's credentials create the function. The Lambda runs the scan with temporary credentials derived from them, so the caller also needs the Kafka access above. `sts:GetSessionToken` is only used with long-lived access keys. The `"+lambdascan.DefaultRoleName+"` execution role is created on first use and kept (deleting it right after the function strands the function's VPC network interfaces). It only has `AWSLambdaENIManagementAccess`, so no CloudWatch log group is created.",
		[]iampolicy.Statement{
			{
				Sid: "LambdaScanExecutionRole",
				Actions: []string{
					"iam:GetRole",
					"iam:CreateRole",
					"iam:TagRole",
					"iam:PassRole",
				},
				Resources: []string{"arn:aws:iam::<AWS ACCOUNT ID>:role/" + lambdascan.DefaultRoleName},
			},
			{
				Sid:       "LambdaScanAttachENIPolicy",
				Actions:   []string{"iam:AttachRolePolicy"},
				Resources: []string{"arn:aws:iam::<AWS ACCOUNT ID>:role/" + lambdascan.DefaultRoleName},
				Condition: map[string]map[string]string{"ArnEquals": {"iam:PolicyARN": lambdascan.ENIManagementPolicyArn}},
			},
			{
				Sid: "LambdaScanFunction",
				Actions: []string{
					"lambda:CreateFunction",
					"lambda:TagResource",
					"lambda:GetFunction",
					"lambda:InvokeFunction",
					"lambda:DeleteFunction",
				},
				Resources: []string{"arn:aws:lambda:<AWS REGION>:<AWS ACCOUNT ID>:function:kcp-scan-*"},
			},
			{
				Sid: "LambdaScanNetworking",
				Actions: []string{
					"ec2:DescribeSecurityGroups",
					"ec2:DescribeSubnets",
					"ec2:DescribeVpcs",
					"kafka:DescribeClusterV2",
					"sts:GetSessionToken",
				},
				Resources: []string{"*"},
			},
		},
	)
}

func NewScanClustersCmd() *cobra.Command {
	scanClustersCmd := &cobra.Command{
		Use:   "clusters",
		Short: "Scan Kafka clusters using the Kafka Admin API",
		Long: `Scan MSK or Apache Kafka clusters — including Confluent Platform and other Kafka-API-compatible distributions — to discover topics, ACLs, and other metadata via the Kafka Admin API. Results are merged into the kcp-state.json file.

Source-specific notes:

- ` + "`--source-type msk`" + ` reads cluster connection details from the ` + "`msk-credentials.yaml`" + ` file produced by ` + "`kcp discover`" + `. Enable exactly one authentication method per cluster in that file before scanning. SCRAM is forced to SHA-512 (the only mechanism MSK supports).
- ` + "`--source-type apache-kafka`" + ` reads from a hand-authored ` + "`apache-kafka-credentials.yaml`" + ` file. SASL/SCRAM defaults to SHA-256 — set ` + "`auth_method.sasl_scram.mechanism: SHA512`" + ` if your cluster requires SHA-512. The full schema and worked examples are documented at [Apache Kafka configuration → Credentials](../../apache-kafka-configuration/credentials.md).

For the step-by-step workflow from discovery to viewing the results, see [Getting started](../../getting-started.md).

Consumer groups:

- Consumer group discovery runs by default; pass ` + "`--skip-consumer-groups`" + ` to turn it off. For every group KCP records its KIP-848 type (` + "`classic`" + `, ` + "`consumer`" + `, ` + "`share`" + `, ` + "`streams`" + `), state, and coordinator, and merges them into the state file.
- Reading the group *type* requires a broker running Kafka 3.8 or newer; against older brokers the type is reported as blank and every group is treated as classic-protocol.
- Only ` + "`classic`" + ` groups are fully described (members and their assigned topics). ` + "`consumer`" + `, ` + "`share`" + `, and ` + "`streams`" + ` groups record type, state, and coordinator but not member-level detail (that needs the newer ConsumerGroupDescribe API); they are flagged with incomplete detail in the state file and UI.

Metrics collection (Apache Kafka only):

- ` + "`--metrics jolokia`" + ` polls each broker's Jolokia HTTP endpoint live for the duration set by ` + "`--metrics-duration`" + ` (interval: ` + "`--metrics-interval`" + `, default 10s).
- ` + "`--metrics prometheus`" + ` queries a Prometheus server for historical metrics over ` + "`--metrics-range`" + ` (e.g. 7d, 30d).

Both backends produce the same metric shape and feed reports and the UI. See [Apache Kafka configuration → Metrics collection](../../apache-kafka-configuration/metrics-collection.md) for the metric list, the counter-based rate calculation, and authentication options.

Scanning private MSK clusters (` + "`--via-lambda`" + `):

- ` + "`--via-lambda`" + ` runs the scan inside a temporary AWS Lambda in the cluster's VPC, so kcp does not need a network path to the brokers. Pass each cluster with ` + "`--cluster-arn`" + ` (repeatable). Clusters are scanned one after the other, one function each.
- The function runs in the cluster's own subnets and security groups (from the state file, else ` + "`kafka:DescribeClusterV2`" + `). Override them with ` + "`--lambda-subnet-ids`" + ` and ` + "`--lambda-security-group-ids`" + ` when the cluster's security group does not allow traffic from itself.
- The function code is the ` + "`" + lambdascan.ReleaseAssetName + "`" + ` asset of the release matching this kcp version, checked against ` + "`" + lambdascan.ChecksumAssetName + "`" + `. Development builds must pass ` + "`--lambda-zip`" + ` (built with ` + "`make build-lambda-scanner`" + `).
- Only temporary AWS credentials are sent to the function (long-lived keys are exchanged with ` + "`sts:GetSessionToken`" + `), with only the scanned cluster's entries from the state and credentials files. TLS (client certificate) authentication and a ` + "`ca_cert`" + ` on the cluster's auth method are not supported.
- The function is deleted at the end, also on failure and Ctrl+C. If that fails, kcp prints the ` + "`aws lambda delete-function`" + ` command and exits non-zero. The ` + "`" + lambdascan.DefaultRoleName + "`" + ` IAM role is created once and kept.
- A failed scan leaves the state file unchanged and exits non-zero. The Lambda's kcp.log is appended to the local kcp.log, each line tagged ` + "`source=lambda`" + `.
- Limits: 15 minutes per cluster. ` + "`--metrics`" + ` and the ` + "`--skip-*`" + ` flags are not supported.`,
		Example: `  # Scan an MSK cluster (credentials from kcp discover)
  kcp scan clusters --source-type msk --state-file kcp-state.json --credentials-file msk-credentials.yaml

  # Scan an Apache Kafka cluster (hand-authored credentials)
  kcp scan clusters --source-type apache-kafka --state-file kcp-state.json --credentials-file apache-kafka-credentials.yaml

  # Apache Kafka with live Jolokia metric collection
  kcp scan clusters --source-type apache-kafka --state-file kcp-state.json \
      --credentials-file apache-kafka-credentials.yaml \
      --metrics jolokia --metrics-duration 5m --metrics-interval 10s

  # Apache Kafka with historical Prometheus metrics
  kcp scan clusters --source-type apache-kafka --state-file kcp-state.json \
      --credentials-file apache-kafka-credentials.yaml \
      --metrics prometheus --metrics-range 30d

  # Private MSK cluster, scanned from a temporary Lambda in its VPC
  kcp scan clusters --source-type msk --state-file kcp-state.json --credentials-file msk-credentials.yaml \
      --via-lambda --cluster-arn arn:aws:kafka:eu-west-1:123456789012:cluster/orders/abcd-1234`,
		Annotations: map[string]string{
			iampolicy.AnnotationKey: scanClustersIAMAnnotation(),
		},
		SilenceErrors: true,
		Args:          cobra.NoArgs,
		PreRunE:       preRunScanClusters,
		RunE:          runScanClusters,
	}

	requiredFlags := pflag.NewFlagSet("required", pflag.ExitOnError)
	requiredFlags.SortFlags = false
	requiredFlags.StringVar(&sourceType, "source-type", "", "Source type: 'msk' or 'apache-kafka' (required)")
	requiredFlags.StringVar(&stateFile, "state-file", "kcp-state.json", "Path to the KCP state file")
	requiredFlags.StringVar(&credentialsFile, "credentials-file", "", "Path to credentials file (msk-credentials.yaml or apache-kafka-credentials.yaml)")
	scanClustersCmd.Flags().AddFlagSet(requiredFlags)

	optionalFlags := pflag.NewFlagSet("optional", pflag.ExitOnError)
	optionalFlags.SortFlags = false
	optionalFlags.BoolVar(&skipTopics, "skip-topics", false, "Skip topic discovery")
	optionalFlags.BoolVar(&skipACLs, "skip-acls", false, "Skip ACL discovery")
	optionalFlags.BoolVar(&skipConsumerGroups, "skip-consumer-groups", false, "Skip consumer group discovery")
	scanClustersCmd.Flags().AddFlagSet(optionalFlags)

	metricsFlags := pflag.NewFlagSet("metrics", pflag.ExitOnError)
	metricsFlags.SortFlags = false
	metricsFlags.StringVar(&metricsSource, "metrics", "", "Metrics collection source: 'jolokia' or 'prometheus' (Apache Kafka only)")
	metricsFlags.StringVar(&metricsDuration, "metrics-duration", "", "Duration to poll Jolokia (e.g. 10m, 1h). Required with --metrics jolokia.")
	metricsFlags.StringVar(&metricsInterval, "metrics-interval", "10s", "Polling interval for Jolokia (e.g. 10s, 30s). Default: 10s.")
	metricsFlags.StringVar(&metricsRange, "metrics-range", "", "Day range to query from Prometheus (e.g. 7d, 30d). Required with --metrics prometheus.")
	scanClustersCmd.Flags().AddFlagSet(metricsFlags)

	lambdaFlags := pflag.NewFlagSet("lambda", pflag.ExitOnError)
	lambdaFlags.SortFlags = false
	lambdaFlags.BoolVar(&viaLambda, "via-lambda", false, "Run the scan in a temporary AWS Lambda in each cluster's VPC (MSK only)")
	lambdaFlags.StringSliceVar(&lambdaClusterArns, "cluster-arn", []string{}, "MSK cluster ARN(s) to scan with --via-lambda (comma separated or repeated flag; required with --via-lambda)")
	lambdaFlags.StringSliceVar(&lambdaSubnetIDs, "lambda-subnet-ids", []string{}, "Subnets for the Lambda (default: the cluster's own)")
	lambdaFlags.StringSliceVar(&lambdaSecurityGroupIDs, "lambda-security-group-ids", []string{}, "Security groups for the Lambda (default: the cluster's own)")
	lambdaFlags.StringVar(&lambdaZip, "lambda-zip", "", "Local Lambda zip (built with make build-lambda-scanner) instead of the release asset; required for development builds")
	scanClustersCmd.Flags().AddFlagSet(lambdaFlags)

	_ = scanClustersCmd.MarkFlagRequired("source-type")
	_ = scanClustersCmd.MarkFlagRequired("credentials-file")

	return scanClustersCmd
}

func preRunScanClusters(cmd *cobra.Command, args []string) error {
	// Before env binding marks flags as changed: an exported CLUSTER_ARN (used by other kcp
	// commands) must not make a local scan fail with "requires --via-lambda".
	lambdaOnlyOnCLI := changedFlags(cmd, lambdaOnlyFlags)

	// Bind environment variables to flags
	if err := utils.BindEnvToFlags(cmd); err != nil {
		return err
	}

	// Validate and normalize source type. "apache-kafka" is the user-facing value;
	// internally the source is represented by the "osk" token.
	normalizedSourceType, err := types.ParseSourceTypeFlag(sourceType)
	if err != nil {
		return err
	}
	sourceType = string(normalizedSourceType)

	if err := validateLambdaFlags(cmd, lambdaOnlyOnCLI); err != nil {
		return err
	}

	// Validate credentials file naming convention
	if sourceType == "msk" && filepath.Base(credentialsFile) != "msk-credentials.yaml" {
		slog.Warn("credentials file should be named 'msk-credentials.yaml' for MSK sources", "file", credentialsFile)
	}
	if sourceType == "osk" && filepath.Base(credentialsFile) != "apache-kafka-credentials.yaml" {
		slog.Warn("credentials file should be named 'apache-kafka-credentials.yaml' for Apache Kafka sources", "file", credentialsFile)
	}

	// Validate metrics flags
	if metricsSource != "" {
		if sourceType != "osk" {
			return fmt.Errorf("--metrics is only supported for Apache Kafka sources (--source-type apache-kafka)")
		}
		switch metricsSource {
		case "jolokia":
			if metricsDuration == "" {
				return fmt.Errorf("--metrics-duration is required when --metrics jolokia is set")
			}
			if _, err := time.ParseDuration(metricsDuration); err != nil {
				return fmt.Errorf("invalid --metrics-duration '%s': %w", metricsDuration, err)
			}
			if _, err := time.ParseDuration(metricsInterval); err != nil {
				return fmt.Errorf("invalid --metrics-interval '%s': %w", metricsInterval, err)
			}
			duration, _ := time.ParseDuration(metricsDuration)
			interval, _ := time.ParseDuration(metricsInterval)
			if duration <= interval {
				return fmt.Errorf("--metrics-duration (%s) must be greater than --metrics-interval (%s) to collect at least one data point", metricsDuration, metricsInterval)
			}
			if cmd.Flags().Changed("metrics-range") {
				return fmt.Errorf("--metrics-range cannot be used with --metrics jolokia")
			}
		case "prometheus":
			if metricsRange == "" {
				return fmt.Errorf("--metrics-range is required when --metrics prometheus is set")
			}
			if _, err := utils.ParseDurationDays(metricsRange); err != nil {
				return fmt.Errorf("invalid --metrics-range '%s': must be like 1d, 7d, 30d", metricsRange)
			}
			if cmd.Flags().Changed("metrics-duration") {
				return fmt.Errorf("--metrics-duration cannot be used with --metrics prometheus")
			}
			if cmd.Flags().Changed("metrics-interval") {
				return fmt.Errorf("--metrics-interval cannot be used with --metrics prometheus")
			}
		default:
			return fmt.Errorf("invalid --metrics '%s': must be 'jolokia' or 'prometheus'", metricsSource)
		}
	}

	return nil
}

// lambdaOnlyFlags are only valid with --via-lambda.
var lambdaOnlyFlags = []string{"cluster-arn", "lambda-subnet-ids", "lambda-security-group-ids", "lambda-zip"}

// changedFlags returns the names in names that are set on the command line.
func changedFlags(cmd *cobra.Command, names []string) []string {
	var out []string
	for _, f := range names {
		if cmd.Flags().Changed(f) {
			out = append(out, f)
		}
	}
	return out
}

// validateLambdaFlags checks the --via-lambda flags. lambdaOnlyOnCLI lists the Lambda-only
// flags given on the command line (not from the environment).
func validateLambdaFlags(cmd *cobra.Command, lambdaOnlyOnCLI []string) error {
	if !viaLambda {
		if len(lambdaOnlyOnCLI) > 0 {
			return fmt.Errorf("--%s requires --via-lambda", lambdaOnlyOnCLI[0])
		}
		return nil
	}
	if sourceType != string(types.SourceTypeMSK) {
		return fmt.Errorf("--via-lambda is only supported for --source-type msk")
	}
	if metricsSource != "" {
		return fmt.Errorf("--metrics cannot be used with --via-lambda")
	}
	// The Lambda handler always runs a full scan; it has no skip options. Checked by value, not
	// Changed: env binding marks flags changed, and SKIP_TOPICS=false asks for a full scan anyway.
	for f, on := range map[string]bool{"skip-topics": skipTopics, "skip-acls": skipACLs, "skip-consumer-groups": skipConsumerGroups} {
		if on {
			return fmt.Errorf("--%s cannot be used with --via-lambda", f)
		}
	}
	if len(lambdaClusterArns) == 0 {
		return fmt.Errorf("--cluster-arn is required with --via-lambda")
	}
	// A cluster named twice is scanned once.
	lambdaClusterArns = dedupe(lambdaClusterArns)
	// Subnets and security groups belong to one VPC, so overrides apply to one cluster only.
	if len(lambdaClusterArns) > 1 && (len(lambdaSubnetIDs) > 0 || len(lambdaSecurityGroupIDs) > 0) {
		return fmt.Errorf("--lambda-subnet-ids and --lambda-security-group-ids apply to a single --cluster-arn; scan clusters that need overrides one per run")
	}
	for _, arn := range lambdaClusterArns {
		if _, err := lambdascan.RegionFromArn(arn); err != nil {
			return err
		}
		// The documented IAM policy (ENI policy ARN, placeholder ARNs) is for the aws partition, and
		// other partitions are untested.
		if !strings.HasPrefix(arn, "arn:aws:kafka:") {
			return fmt.Errorf("--via-lambda supports clusters in the aws partition only: %s", arn)
		}
	}
	return nil
}

// dedupe returns values without repeats, keeping the first occurrence's order.
func dedupe(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

func runScanClusters(cmd *cobra.Command, args []string) (retErr error) {
	parent := cmd.Context()
	if parent == nil {
		parent = context.Background()
	}
	// With --via-lambda, Ctrl-C / SIGTERM cancel the scan so the function is still deleted.
	// Local scans keep the default behaviour (the signal ends the process): they don't watch ctx.
	ctx := parent
	if viaLambda {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
		defer stop()
		// After the first signal cancels ctx, restore the default handling so a second Ctrl-C
		// ends the process (skipping the cleanup) instead of being swallowed.
		go func() {
			<-ctx.Done()
			stop()
		}()
	}

	// Load or create state file
	state, err := loadOrCreateState(stateFile)
	if err != nil {
		return fmt.Errorf("failed to load state file: %w", err)
	}

	// Create appropriate source based on source-type flag
	var source sources.Source
	var lambdaSource *lambdasource.Source
	switch {
	case viaLambda:
		lambdaSource = lambdasource.New(lambdasource.Options{
			ClusterArns:      lambdaClusterArns,
			SubnetIDs:        lambdaSubnetIDs,
			SecurityGroupIDs: lambdaSecurityGroupIDs,
			ZipPath:          lambdaZip,
			Version:          build_info.Version,
			NewScanner:       newLambdaScanner,
		})
		source = lambdaSource
		// On every return path: a function that could not be deleted is reported (with its
		// delete command) and the exit is non-zero.
		defer func() {
			if cerr := lambdaSource.CleanupErr(); cerr != nil {
				if retErr == nil {
					retErr = fmt.Errorf("scan succeeded but Lambda cleanup failed: %w", cerr)
				} else {
					retErr = errors.Join(retErr, cerr)
				}
			}
		}()
	case sourceType == "msk":
		source = msk.NewMSKSource()
	case sourceType == "osk":
		source = osk.NewOSKSource()
	default:
		return fmt.Errorf("unsupported source type: %s", sourceType)
	}

	// Load credentials
	if err := source.LoadCredentials(credentialsFile); err != nil {
		return fmt.Errorf("failed to load credentials: %w", err)
	}

	// Display clusters to be scanned
	clusters := source.GetClusters()
	slog.Info("clusters to scan", "count", len(clusters), "source", sourceType)
	for _, cluster := range clusters {
		slog.Debug("cluster", "name", cluster.Name, "id", cluster.UniqueID)
	}

	// Apache Kafka-specific docs pointer — link to the version of the docs that
	// matches this binary (build_info.DocsURL() resolves to /dev/ for
	// development builds and /<version>/ for release builds).
	if sourceType == "osk" {
		fmt.Printf("\nApache Kafka credentials file format & metrics options: %sapache-kafka-configuration/\n", build_info.DocsURL())
	}

	// Perform scan
	scanOpts := sources.ScanOptions{
		SkipTopics:         skipTopics,
		SkipACLs:           skipACLs,
		SkipConsumerGroups: skipConsumerGroups,
		State:              state,
	}

	slog.Info("starting cluster scan", "source", sourceType)
	scanResult, err := source.Scan(ctx, scanOpts)
	if err != nil {
		return fmt.Errorf("scan failed: %w", err)
	}

	// Merge scan results into state
	if err := mergeResultsIntoState(state, scanResult); err != nil {
		return fmt.Errorf("failed to merge scan results: %w", err)
	}

	// Collect metrics if enabled
	if metricsSource != "" && sourceType == "osk" {
		if err := collectMetrics(ctx, state, credentialsFile); err != nil {
			slog.Warn("metrics collection failed", "error", err)
			fmt.Printf("\nMetrics collection failed: %v\n", err)
		}
	}

	// Save updated state
	if err := state.PersistStateFile(stateFile); err != nil {
		return fmt.Errorf("failed to save state: %w", err)
	}

	slog.Info("scan completed successfully", "clusters", len(scanResult.Clusters), "state_file", stateFile)
	fmt.Printf("\nScan completed successfully\n")
	fmt.Printf("   Scanned %d cluster(s)\n", len(scanResult.Clusters))
	fmt.Printf("   State file: %s\n\n", stateFile)
	return nil
}

// loadOrCreateState loads existing state or creates a new one.
// Only creates a new state when the file does not exist — all other errors
// (corrupt JSON, permission denied, etc.) are returned to the caller to
// avoid silently discarding an existing state file.
func loadOrCreateState(stateFilePath string) (*types.State, error) {
	if _, err := os.Stat(stateFilePath); os.IsNotExist(err) {
		slog.Debug("creating new state file", "file", stateFilePath)
		state := types.NewStateFrom(nil)
		state.SchemaRegistries = &types.SchemaRegistriesState{}
		return state, nil
	}

	state, err := types.NewStateFromFile(stateFilePath)
	if err != nil {
		return nil, fmt.Errorf("failed to load state file: %w", err)
	}
	slog.Debug("loaded existing state file", "file", stateFilePath)
	return state, nil
}

// mergeResultsIntoState merges scan results into the state file
func mergeResultsIntoState(state *types.State, result *sources.ScanResult) error {
	switch result.SourceType {
	case types.SourceTypeMSK:
		return mergeMSKResults(state, result)
	case types.SourceTypeOSK:
		return mergeOSKResults(state, result)
	default:
		return fmt.Errorf("unsupported source type: %s", result.SourceType)
	}
}

// mergeMSKResults merges MSK scan results into state
func mergeMSKResults(state *types.State, result *sources.ScanResult) error {
	if state.MSKSources == nil {
		return fmt.Errorf("no MSK sources in state; run 'kcp discover' before scanning MSK clusters")
	}

	// Index scanned results by ARN for O(1) lookup
	scannedByARN := make(map[string]*types.KafkaAdminClientInformation, len(result.Clusters))
	for i := range result.Clusters {
		c := &result.Clusters[i]
		scannedByARN[c.Identifier.UniqueID] = c.KafkaAdminInfo
	}

	// Apply results into state in-place. Merge old admin info into the new
	// scan result before overwriting so previously-discovered data (topics,
	// ACLs, self-managed connectors) is preserved when the new scan returns
	// empty/nil for those fields. Mirrors the OSK merge path; ensures a
	// re-run of `kcp scan clusters` does not wipe data already in state.
	for i := range state.MSKSources.Regions {
		for j := range state.MSKSources.Regions[i].Clusters {
			cluster := &state.MSKSources.Regions[i].Clusters[j]
			if info, ok := scannedByARN[cluster.Arn]; ok {
				info.MergeFrom(cluster.KafkaAdminClientInformation)
				cluster.KafkaAdminClientInformation = *info
			}
		}
	}

	slog.Debug("merged MSK scan results", "clusters_scanned", len(result.Clusters))
	return nil
}

// mergeOSKResults merges OSK scan results into state
func mergeOSKResults(state *types.State, result *sources.ScanResult) error {
	if state.OSKSources == nil {
		state.OSKSources = &types.OSKSourcesState{
			Clusters: []types.OSKDiscoveredCluster{},
		}
	}

	// Build index of existing clusters by ID for efficient lookup
	existingIndex := make(map[string]int)
	for i := range state.OSKSources.Clusters {
		existingIndex[state.OSKSources.Clusters[i].ID] = i
	}

	// Separate scan results into updates and new clusters to avoid pointer
	// invalidation: appending to the slice may reallocate the backing array,
	// which would invalidate any pointers taken before the append.
	var newClusters []types.OSKDiscoveredCluster

	for _, clusterResult := range result.Clusters {
		metadata, ok := clusterResult.SourceSpecificData.(types.OSKClusterMetadata)
		if !ok {
			return fmt.Errorf("invalid source-specific data for Apache Kafka cluster")
		}

		newCluster := types.OSKDiscoveredCluster{
			ID:                          clusterResult.Identifier.UniqueID,
			BootstrapServers:            clusterResult.Identifier.BootstrapServers,
			KafkaAdminClientInformation: *clusterResult.KafkaAdminInfo,
			Metadata:                    metadata,
		}

		if idx, exists := existingIndex[newCluster.ID]; exists {
			existing := state.OSKSources.Clusters[idx]

			// Merge KafkaAdminClientInformation: preserve old topics/ACLs/connectors
			// if the new scan returned empty results (e.g. transient permission failure)
			newCluster.KafkaAdminClientInformation.MergeFrom(existing.KafkaAdminClientInformation)

			// Preserve discovered clients and metrics from prior scans
			newCluster.DiscoveredClients = existing.DiscoveredClients
			if newCluster.ClusterMetrics == nil {
				newCluster.ClusterMetrics = existing.ClusterMetrics
			}

			// Update in-place by index
			state.OSKSources.Clusters[idx] = newCluster
		} else {
			newClusters = append(newClusters, newCluster)
		}
	}

	// Append new clusters after all in-place updates are done
	state.OSKSources.Clusters = append(state.OSKSources.Clusters, newClusters...)

	slog.Debug("merged Apache Kafka scan results", "clusters", len(result.Clusters))
	return nil
}

func collectMetrics(ctx context.Context, state *types.State, credentialsFilePath string) error {
	creds, errs := types.NewOSKCredentialsFromFile(credentialsFilePath)
	if len(errs) > 0 {
		return fmt.Errorf("failed to reload credentials: %v", errs)
	}

	for _, clusterCreds := range creds.Clusters {
		var metrics *types.ProcessedClusterMetrics
		var err error

		switch metricsSource {
		case "jolokia":
			metrics, err = collectJolokiaMetrics(ctx, clusterCreds)
		case "prometheus":
			metrics, err = collectPrometheusMetrics(ctx, clusterCreds)
		}

		if err != nil {
			slog.Warn("metrics collection failed", "cluster", clusterCreds.ID, "source", metricsSource, "error", err)
			continue
		}

		oskCluster, err := state.GetOSKClusterByID(clusterCreds.ID)
		if err != nil {
			slog.Warn("cluster not found in state", "cluster", clusterCreds.ID, "error", err)
			continue
		}
		oskCluster.ClusterMetrics = metrics

		fmt.Printf("   Collected %d data points for cluster '%s'\n", len(metrics.Metrics), clusterCreds.ID)
	}

	return nil
}

func collectJolokiaMetrics(ctx context.Context, clusterCreds types.OSKClusterAuth) (*types.ProcessedClusterMetrics, error) {
	if !clusterCreds.HasJolokiaConfig() {
		return nil, fmt.Errorf("no jolokia config for cluster %s", clusterCreds.ID)
	}

	duration, _ := time.ParseDuration(metricsDuration)
	interval, _ := time.ParseDuration(metricsInterval)

	slog.Info("collecting Jolokia metrics", "cluster", clusterCreds.ID, "duration", duration, "interval", interval)
	fmt.Printf("\nCollecting Jolokia metrics for cluster '%s' (duration: %s, interval: %s)...\n", clusterCreds.ID, duration, interval)

	var jolokiaOpts []client.JolokiaOption
	if clusterCreds.Jolokia.Auth != nil {
		jolokiaOpts = append(jolokiaOpts, client.WithJolokiaBasicAuth(clusterCreds.Jolokia.Auth.Username, clusterCreds.Jolokia.Auth.Password))
	}
	if clusterCreds.Jolokia.TLS != nil {
		caPool, err := utils.OptionalCACertPool(clusterCreds.Jolokia.TLS.CACert)
		if err != nil {
			return nil, fmt.Errorf("loading Jolokia CA certificate: %w", err)
		}
		jolokiaOpts = append(jolokiaOpts, client.WithJolokiaTLS(caPool, clusterCreds.Jolokia.TLS.InsecureSkipVerify))
	}

	jmxService := jmx.NewJMXService(clusterCreds.Jolokia.Endpoints, jmx.BrokerMetricDefinitions(clusterCreds.Jolokia.MBeanOverrides), "broker", jolokiaOpts...)
	return jmxService.CollectOverDuration(ctx, duration, interval)
}

func collectPrometheusMetrics(ctx context.Context, clusterCreds types.OSKClusterAuth) (*types.ProcessedClusterMetrics, error) {
	if !clusterCreds.HasPrometheusConfig() {
		return nil, fmt.Errorf("no prometheus config for cluster %s", clusterCreds.ID)
	}

	queryRange, _ := utils.ParseDurationDays(metricsRange)

	slog.Info("collecting Prometheus metrics", "cluster", clusterCreds.ID, "range", metricsRange)
	fmt.Printf("\nCollecting Prometheus metrics for cluster '%s' (range: %s)...\n", clusterCreds.ID, metricsRange)

	var promOpts []client.PrometheusOption
	if clusterCreds.Prometheus.Auth != nil {
		promOpts = append(promOpts, client.WithPrometheusBasicAuth(
			clusterCreds.Prometheus.Auth.Username,
			clusterCreds.Prometheus.Auth.Password,
		))
	}
	if clusterCreds.Prometheus.TLS != nil {
		caPool, err := utils.OptionalCACertPool(clusterCreds.Prometheus.TLS.CACert)
		if err != nil {
			return nil, fmt.Errorf("loading Prometheus CA certificate: %w", err)
		}
		promOpts = append(promOpts, client.WithPrometheusTLS(caPool, clusterCreds.Prometheus.TLS.InsecureSkipVerify))
	}
	if clusterCreds.Prometheus.Timeout > 0 {
		promOpts = append(promOpts, client.WithPrometheusTimeout(clusterCreds.Prometheus.Timeout))
	}

	var labels map[string]string
	if clusterCreds.Prometheus.Filter != nil {
		labels = clusterCreds.Prometheus.Filter.Labels
	}

	promClient := client.NewPrometheusClient(clusterCreds.Prometheus.URL, promOpts...)
	promService := prometheussvc.NewPrometheusService(promClient, prometheussvc.BrokerQueryDefinitions(clusterCreds.Prometheus.MetricNames), labels)
	return promService.CollectMetrics(ctx, queryRange)
}
