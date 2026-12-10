// Package lambda implements sources.Source by running `kcp scan clusters` for each selected MSK
// cluster inside a short-lived Lambda in the cluster's VPC (internal/lambdascan). The result is
// returned as an ordinary MSK ScanResult, so the caller merges and persists it exactly like a
// local scan.
package lambda

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/kafka"
	"github.com/confluentinc/kcp/internal/lambdascan"
	"github.com/confluentinc/kcp/internal/logging"
	"github.com/confluentinc/kcp/internal/sources"
	"github.com/confluentinc/kcp/internal/types"
)

// DefaultCleanupTimeout bounds deleting the function, which runs on a fresh context so it also
// happens after Ctrl-C. A VPC function can stay Pending for 1-3 minutes and cannot be deleted
// until it leaves Pending.
const DefaultCleanupTimeout = 3 * time.Minute

// minCredentialLifetime is the least lifetime the credentials sent to the function must have;
// a typical scan takes a few minutes. Below fullScanLifetime (the function's 15-minute timeout)
// kcp only warns: assume-role sessions default to 15 minutes.
const (
	minCredentialLifetime = 5 * time.Minute
	fullScanLifetime      = 15 * time.Minute
)

// Scanner is the subset of *lambdascan.Client the source uses.
type Scanner interface {
	TemporaryCredentials(ctx context.Context) (aws.Credentials, error)
	FetchCode(ctx context.Context, opts lambdascan.CodeOptions) ([]byte, error)
	EnsureRole(ctx context.Context, opts lambdascan.DeployOptions) (string, error)
	Deploy(ctx context.Context, roleArn string, opts lambdascan.DeployOptions) (*lambdascan.Function, error)
	WaitActive(ctx context.Context, name string, progress func(state string, elapsed time.Duration)) error
	Invoke(ctx context.Context, name string, ev lambdascan.Event) (*lambdascan.Result, error)
	Cleanup(ctx context.Context, name string) error
}

// Options configures the source.
type Options struct {
	ClusterArns      []string // scanned one after the other
	SubnetIDs        []string // default: the cluster's own
	SecurityGroupIDs []string // default: the cluster's own
	ZipPath          string   // local function zip instead of the release asset
	Version          string   // kcp version whose release asset is downloaded

	// NewScanner returns the client for a region (default: the caller's AWS config).
	NewScanner func(ctx context.Context, region string) (Scanner, error)
	// LookupNetwork returns the cluster's subnets and security groups when the state has none
	// (default: kafka:DescribeClusterV2).
	LookupNetwork func(ctx context.Context, region, clusterArn string) (subnetIDs, securityGroupIDs []string, err error)

	Out            io.Writer // terminal progress (default os.Stdout)
	CleanupTimeout time.Duration
}

// Source scans MSK clusters through a Lambda.
type Source struct {
	opts        Options
	credentials *types.Credentials
	code        []byte
	cleanupErrs []error
}

// New returns a Lambda-backed source.
func New(opts Options) *Source {
	if opts.NewScanner == nil {
		opts.NewScanner = DefaultScanner
	}
	if opts.LookupNetwork == nil {
		opts.LookupNetwork = DescribeClusterNetwork
	}
	if opts.Out == nil {
		opts.Out = os.Stdout
	}
	if opts.CleanupTimeout == 0 {
		opts.CleanupTimeout = DefaultCleanupTimeout
	}
	return &Source{opts: opts}
}

// DefaultScanner builds a lambdascan client from the caller's default AWS config.
func DefaultScanner(ctx context.Context, region string) (Scanner, error) {
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config: %w", err)
	}
	return lambdascan.New(cfg), nil
}

// DescribeClusterNetwork reads a cluster's client subnets and security groups with
// kafka:DescribeClusterV2 (provisioned or serverless; for serverless, its first VPC config only).
func DescribeClusterNetwork(ctx context.Context, region, clusterArn string) ([]string, []string, error) {
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
	if err != nil {
		return nil, nil, fmt.Errorf("failed to load AWS config: %w", err)
	}
	out, err := kafka.NewFromConfig(cfg).DescribeClusterV2(ctx, &kafka.DescribeClusterV2Input{ClusterArn: aws.String(clusterArn)})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to describe cluster %s: %w", clusterArn, err)
	}
	var subnets, sgs []string
	if info := out.ClusterInfo; info != nil {
		if p := info.Provisioned; p != nil && p.BrokerNodeGroupInfo != nil {
			subnets, sgs = p.BrokerNodeGroupInfo.ClientSubnets, p.BrokerNodeGroupInfo.SecurityGroups
		}
		if s := info.Serverless; s != nil {
			subnets, sgs = lambdascan.ServerlessNetwork(clusterArn, s.VpcConfigs)
		}
	}
	return subnets, sgs, nil
}

func (s *Source) Type() types.SourceType { return types.SourceTypeMSK }

// LoadCredentials loads msk-credentials.yaml.
func (s *Source) LoadCredentials(credentialsPath string) error {
	creds, errs := types.NewCredentialsFromFile(credentialsPath)
	if len(errs) > 0 {
		return fmt.Errorf("failed to load MSK credentials: %v", errs)
	}
	s.credentials = creds
	return nil
}

// GetClusters returns the selected clusters.
func (s *Source) GetClusters() []sources.ClusterIdentifier {
	ids := make([]sources.ClusterIdentifier, 0, len(s.opts.ClusterArns))
	for _, arn := range s.opts.ClusterArns {
		ids = append(ids, sources.ClusterIdentifier{Name: clusterName(arn), UniqueID: arn})
	}
	return ids
}

// CleanupErr reports functions that could not be deleted (each error carries the manual
// delete command). The scan result itself is still valid when only cleanup failed.
func (s *Source) CleanupErr() error { return errors.Join(s.cleanupErrs...) }

// Scan scans each selected cluster in its own Lambda, one after the other. Every cluster is
// checked (state entry, credentials, auth method, subnets and security groups) before anything
// is created. Any failed cluster fails the whole scan, so the caller writes nothing.
func (s *Source) Scan(ctx context.Context, opts sources.ScanOptions) (*sources.ScanResult, error) {
	if s.credentials == nil {
		return nil, fmt.Errorf("credentials not loaded")
	}
	if opts.State == nil {
		return nil, fmt.Errorf("state is required for MSK scanning; run 'kcp discover' first")
	}
	if len(s.opts.ClusterArns) == 0 {
		return nil, fmt.Errorf("no cluster ARNs to scan")
	}
	targets := make([]target, 0, len(s.opts.ClusterArns))
	for _, arn := range s.opts.ClusterArns {
		region, err := lambdascan.RegionFromArn(arn)
		if err != nil {
			return nil, err
		}
		cluster, err := lambdascan.FindCluster(opts.State, arn)
		if err != nil {
			return nil, err
		}
		if _, err := lambdascan.ClusterCredentials(s.credentials, arn); err != nil {
			return nil, err
		}
		subnets, sgs, err := s.network(ctx, region, cluster)
		if err != nil {
			return nil, err
		}
		targets = append(targets, target{arn: arn, region: region, cluster: cluster, subnets: subnets, sgs: sgs})
	}

	result := &sources.ScanResult{SourceType: types.SourceTypeMSK}
	for _, t := range targets {
		cr, err := s.scanCluster(ctx, opts.State, t)
		if err != nil {
			return nil, err
		}
		result.Clusters = append(result.Clusters, *cr)
	}
	return result, nil
}

// target is one cluster to scan, resolved before anything is created.
type target struct {
	arn, region  string
	cluster      *types.DiscoveredCluster
	subnets, sgs []string
}

func (s *Source) scanCluster(ctx context.Context, state *types.State, t target) (*sources.ClusterScanResult, error) {
	arn, cluster, subnets, sgs := t.arn, t.cluster, t.subnets, t.sgs

	s.say("\nScanning %s via Lambda (%s)\n", cluster.Name, arn)
	sc, err := s.opts.NewScanner(ctx, t.region)
	if err != nil {
		return nil, err
	}
	if s.code == nil {
		s.say("   Getting the Lambda code\n")
		if s.code, err = sc.FetchCode(ctx, lambdascan.CodeOptions{ZipPath: s.opts.ZipPath, Version: s.opts.Version}); err != nil {
			if s.opts.ZipPath == "" {
				return nil, fmt.Errorf("%w; build the zip with make build-lambda-scanner and pass --lambda-zip", err)
			}
			return nil, err
		}
	}

	deploy := lambdascan.DeployOptions{
		SubnetIDs:        subnets,
		SecurityGroupIDs: sgs,
		ZipBytes:         s.code,
		Tags:             map[string]string{"created-by": "kcp", "kcp-cluster-arn": arn},
	}
	// The role is shared by every scan (and kept): tag it with nothing cluster-specific.
	roleArn, err := sc.EnsureRole(ctx, lambdascan.DeployOptions{Tags: map[string]string{"created-by": "kcp"}})
	if err != nil {
		return nil, err
	}

	s.say("   Creating Lambda function in subnets %s, security groups %s\n", strings.Join(subnets, ","), strings.Join(sgs, ","))
	fn, err := sc.Deploy(ctx, roleArn, deploy)
	if fn != nil {
		defer s.cleanup(sc, fn.Name)
	}
	if err != nil {
		return nil, err
	}

	if err := sc.WaitActive(ctx, fn.Name, func(st string, elapsed time.Duration) {
		s.say("   Waiting for %s to become Active: %s (%s)\n", fn.Name, st, elapsed.Round(time.Second))
	}); err != nil {
		return nil, err
	}

	// Fetched just before the invoke (deploying can take minutes) and must outlive it.
	tmp, err := sc.TemporaryCredentials(ctx)
	if err != nil {
		return nil, err
	}
	if tmp.CanExpire {
		left := time.Until(tmp.Expires).Round(time.Second)
		if left < minCredentialLifetime {
			return nil, fmt.Errorf("cluster %s: your AWS credentials expire in %s; refresh them (for example aws sso login) and rerun", arn, left)
		}
		if left < fullScanLifetime {
			slog.Warn("AWS credentials expire before the Lambda timeout; a scan that runs longer fails", "expires_in", left.String(), "lambda_timeout", fullScanLifetime.String())
		}
	}
	ev, err := lambdascan.BuildEvent(state, s.credentials, arn, tmp)
	if err != nil {
		return nil, err
	}

	s.say("   Running scan-clusters in %s (up to 15 min)\n", fn.Name)
	res, err := sc.Invoke(ctx, fn.Name, ev)
	if err != nil {
		return nil, err
	}
	writeLog(fn.Name, arn, res)
	return s.clusterResult(arn, cluster, res)
}

// network returns the function's subnets and security groups: the flags, else the state, else
// kafka:DescribeClusterV2.
func (s *Source) network(ctx context.Context, region string, cluster *types.DiscoveredCluster) ([]string, []string, error) {
	subnets, sgs := s.opts.SubnetIDs, s.opts.SecurityGroupIDs
	if len(subnets) == 0 || len(sgs) == 0 {
		own, ownSGs := lambdascan.ClusterNetwork(cluster)
		// Look up only when a value no flag supplies is also missing from the state.
		if (len(subnets) == 0 && len(own) == 0) || (len(sgs) == 0 && len(ownSGs) == 0) {
			var err error
			if own, ownSGs, err = s.opts.LookupNetwork(ctx, region, cluster.Arn); err != nil {
				return nil, nil, err
			}
		}
		if len(subnets) == 0 {
			subnets = own
		}
		if len(sgs) == 0 {
			sgs = ownSGs
		}
	}
	if len(subnets) == 0 || len(sgs) == 0 {
		return nil, nil, fmt.Errorf("cluster %s: no subnets or security groups found; pass --lambda-subnet-ids and --lambda-security-group-ids", cluster.Arn)
	}
	return subnets, sgs, nil
}

func (s *Source) clusterResult(arn string, cluster *types.DiscoveredCluster, res *lambdascan.Result) (*sources.ClusterScanResult, error) {
	if res.Error != "" {
		slog.Warn("Lambda reported a problem", "cluster", arn, "error", res.Error)
	}
	step := res.Step(lambdascan.StepScanClusters)
	if step == nil {
		return nil, fmt.Errorf("cluster %s: the Lambda did not run scan-clusters: %s", arn, res.Error)
	}
	if step.ExitCode != 0 {
		for _, w := range step.Warnings {
			_, _ = fmt.Fprintf(s.opts.Out, "   %s\n", consoleLine(w))
		}
		if step.LogTail != "" {
			_, _ = fmt.Fprintf(s.opts.Out, "\n--- scan-clusters log tail ---\n%s\n---\n", step.LogTail)
		}
		return nil, fmt.Errorf("cluster %s: scan-clusters failed in the Lambda (exit code %d); the state file was not changed", arn, step.ExitCode)
	}
	returned, err := res.ParseState()
	if err != nil {
		return nil, fmt.Errorf("cluster %s: %w", arn, err)
	}
	if returned == nil {
		return nil, fmt.Errorf("cluster %s: the Lambda returned no state: %s", arn, res.Error)
	}
	scanned, err := lambdascan.FindCluster(returned, arn)
	if err != nil {
		return nil, fmt.Errorf("cluster %s missing from the state returned by the Lambda: %w", arn, err)
	}
	// Like a local scan's console WARN lines (no timestamp). They are already in kcp.log, copied
	// from the Lambda's log by writeLog.
	for _, w := range step.Warnings {
		_, _ = fmt.Fprintf(s.opts.Out, "   %s\n", consoleLine(w))
	}
	info := scanned.KafkaAdminClientInformation
	// The event carries no earlier scan data (lambdascan.TrimState), so a cluster the Lambda
	// really scanned comes back with its Kafka cluster ID. Without it, kcp skipped the cluster
	// even if the step exited 0 (for example a zip whose skip detection does not match).
	if info.ClusterID == "" {
		return nil, fmt.Errorf("cluster %s: the Lambda returned no scan results for the cluster (see the Lambda log in kcp.log); the state file was not changed", arn)
	}
	s.say("   scan-clusters finished in %s\n", (time.Duration(step.DurationMs) * time.Millisecond).Round(time.Second))
	return &sources.ClusterScanResult{
		Identifier:     sources.ClusterIdentifier{Name: cluster.Name, UniqueID: arn},
		KafkaAdminInfo: &info,
		// The local entry, like a local MSK scan: the Lambda's copy was trimmed (no public endpoints).
		SourceSpecificData: cluster.AWSClientInformation,
	}, nil
}

// cleanup deletes the function on a fresh context, so it also runs after Ctrl-C.
func (s *Source) cleanup(sc Scanner, name string) {
	ctx, cancel := context.WithTimeout(context.Background(), s.opts.CleanupTimeout)
	defer cancel()
	// A function that is still starting cannot be deleted yet and is retried, so say so: after
	// a Ctrl+C this can take minutes with nothing else on screen.
	s.say("   Deleting Lambda function %s (retried while it is still starting, up to %s)\n", name, s.opts.CleanupTimeout)
	if err := sc.Cleanup(ctx, name); err != nil {
		slog.Error("failed to delete Lambda function", "function", name, "error", err)
		s.cleanupErrs = append(s.cleanupErrs, err)
		return
	}
	s.say("   Deleted Lambda function %s (IAM role %s is kept for reuse)\n", name, lambdascan.DefaultRoleName)
}

// say prints terminal progress and mirrors it into kcp.log.
func (s *Source) say(format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	_, _ = fmt.Fprint(s.opts.Out, msg)
	logging.File().Info(strings.TrimSpace(msg))
}

// writeLog copies the Lambda's kcp.log into the local kcp.log, each line tagged source=lambda.
func writeLog(function, arn string, res *lambdascan.Result) {
	lines, err := res.LogLines()
	if err != nil {
		slog.Warn("could not read the Lambda's kcp.log", "function", function, "error", err)
		return
	}
	if len(lines) == 0 {
		if res.LogTruncated {
			slog.Warn("the Lambda's kcp.log was too large or unreadable and was not returned", "function", function)
		}
		return
	}
	l := logging.File()
	// The Lambda's lines are in UTC; the local kcp.log is in local time.
	l.Info("lambda kcp.log begin", "source", "lambda", "function", function, "cluster", arn, "lines", len(lines), "truncated", res.LogTruncated, "tz", "UTC")
	for _, line := range lines {
		l.Info(line, "source", "lambda")
	}
	l.Info("lambda kcp.log end", "source", "lambda", "function", function)
}

// clusterName returns the name segment of an MSK cluster ARN (.../cluster/<name>/<uuid>).
func clusterName(arn string) string {
	parts := strings.Split(arn, "/")
	if len(parts) >= 2 {
		return parts[1]
	}
	return arn
}

// logTimestamp matches the "<date> <time> " prefix of a kcp.log line.
var logTimestamp = regexp.MustCompile(`^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2} `)

// consoleLine renders a kcp.log line from the Lambda for the terminal: without its timestamp,
// as console log lines are.
func consoleLine(l string) string { return logTimestamp.ReplaceAllString(l, "") }
