package healthcheck

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"time"

	"github.com/confluentinc/kcp/internal/services/markdown"
	"github.com/confluentinc/kcp/internal/sources"
	"github.com/confluentinc/kcp/internal/sources/msk"
	"github.com/confluentinc/kcp/internal/sources/osk"
	"github.com/confluentinc/kcp/internal/types"
	"github.com/spf13/cobra"
)

// filenameSafe matches any character that should be stripped from a cluster
// identifier when building a default output filename.
var filenameSafe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// runHealthcheck is the entry point invoked by Cobra. It loads credentials
// via the configured source (OSK or MSK), scans each cluster via the Kafka
// Admin API, renders a markdown report per cluster, and writes it to disk.
// A per-cluster summary is logged via slog (which fans out to both kcp.log
// and the console).
func runHealthcheck(cmd *cobra.Command, args []string) error {
	ctx := context.Background()

	source, state, err := buildSource(sourceType, stateFile)
	if err != nil {
		return err
	}

	if err := source.LoadCredentials(credentialsFile); err != nil {
		return fmt.Errorf("failed to load credentials: %w", err)
	}

	clusters := source.GetClusters()
	slog.Info("clusters to healthcheck", "count", len(clusters), "source", sourceType)
	for _, cluster := range clusters {
		slog.Debug("cluster", "name", cluster.Name, "id", cluster.UniqueID)
	}

	// Reject --output with multiple clusters — there is no sensible way
	// to write N reports to a single explicit path. The default
	// per-cluster naming handles multi-cluster automatically.
	if outputFile != "" && len(clusters) > 1 {
		return fmt.Errorf("--output cannot be used when the credentials file contains multiple clusters (%d found); omit --output to use per-cluster default filenames", len(clusters))
	}

	scanOpts := sources.ScanOptions{
		SkipTopics: false,
		SkipACLs:   false,
		State:      state,
	}

	slog.Info("starting healthcheck scan")
	scanResult, err := source.Scan(ctx, scanOpts)
	if err != nil {
		return fmt.Errorf("healthcheck scan failed: %w", err)
	}

	timestamp := time.Now()
	reportPaths := make([]string, 0, len(scanResult.Clusters))
	for _, c := range scanResult.Clusters {
		path := resolveOutputPath(c, timestamp)

		md := RenderClusterHealthcheck(c, timestamp)
		if err := md.Print(markdown.PrintOptions{ToTerminal: false, ToFile: path}); err != nil {
			return fmt.Errorf("failed to write healthcheck report for cluster %s: %w", c.Identifier.Name, err)
		}
		reportPaths = append(reportPaths, path)

		userTopics := 0
		internalTopics := 0
		if c.KafkaAdminInfo.Topics != nil {
			userTopics = c.KafkaAdminInfo.Topics.Summary.Topics
			internalTopics = c.KafkaAdminInfo.Topics.Summary.InternalTopics
		}
		slog.Info("healthcheck complete",
			"cluster", c.Identifier.Name,
			"cluster_id", c.KafkaAdminInfo.ClusterID,
			"brokers", len(c.KafkaAdminInfo.DiscoveredBrokers),
			"user_topics", userTopics,
			"internal_topics", internalTopics,
			"acls", len(c.KafkaAdminInfo.Acls),
			"acls_recorded", c.KafkaAdminInfo.Acls != nil,
			"report", path,
		)

		// User-facing per-cluster summary. slog.Info above goes to kcp.log
		// only (the console handler defaults to WARN+); fmt.Printf gives
		// the operator immediate visible confirmation that the cluster
		// was scanned and where the report landed. Same pattern as
		// `scan clusters`.
		fmt.Printf("   • %s — %d broker(s), %d user topic(s), %d internal topic(s), ACLs: %s\n",
			c.Identifier.Name,
			len(c.KafkaAdminInfo.DiscoveredBrokers),
			userTopics,
			internalTopics,
			aclCount(c.KafkaAdminInfo.Acls),
		)
		fmt.Printf("     Report: %s\n", path)
	}

	fmt.Printf("\nHealthcheck completed successfully\n")
	fmt.Printf("   Scanned %d cluster(s) (source: %s)\n", len(scanResult.Clusters), sourceType)
	if len(reportPaths) == 1 {
		fmt.Printf("   Report: %s\n\n", reportPaths[0])
	} else {
		fmt.Printf("   Reports written: %d\n\n", len(reportPaths))
	}

	return nil
}

// buildSource constructs the configured Source. For MSK we also load the
// discovery state file (required to resolve cluster ARNs to broker
// addresses); OSK does not use the state file.
func buildSource(sourceType, stateFilePath string) (sources.Source, *types.State, error) {
	switch sourceType {
	case "osk":
		return osk.NewOSKSource(), nil, nil
	case "msk":
		state, err := loadStateFile(stateFilePath)
		if err != nil {
			return nil, nil, err
		}
		return msk.NewMSKSource(), state, nil
	default:
		return nil, nil, fmt.Errorf("unsupported source type: %s", sourceType)
	}
}

// loadStateFile reads the discovery state. Unlike `scan clusters` we do not
// fall back to creating a fresh state file — healthcheck has nothing to
// discover; an empty state for MSK means `kcp discover` has not been run.
func loadStateFile(path string) (*types.State, error) {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil, fmt.Errorf("state file %q not found; run 'kcp discover' before healthchecking MSK clusters", path)
	}
	state, err := types.NewStateFromFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to load state file %q: %w", path, err)
	}
	slog.Debug("loaded existing state file", "file", path)
	return state, nil
}

// resolveOutputPath returns the markdown output path for a cluster. When
// --output is set we honour it verbatim (multi-cluster case is rejected
// earlier in the runner). Otherwise we generate a default file in the
// working directory using the cluster name + timestamp.
func resolveOutputPath(c sources.ClusterScanResult, timestamp time.Time) string {
	if outputFile != "" {
		return outputFile
	}
	safeID := filenameSafe.ReplaceAllString(c.Identifier.Name, "-")
	return fmt.Sprintf("./healthcheck-%s-%s.md", safeID, timestamp.UTC().Format("20060102T150405Z"))
}

// aclCount renders the ACL count, or "not recorded" when ACLs were not scanned (nil), so it is
// not confused with a cluster that has none ([]).
func aclCount(acls []types.Acls) string {
	if acls == nil {
		return "not recorded"
	}
	return strconv.Itoa(len(acls))
}
