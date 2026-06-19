package healthcheck

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/confluentinc/kcp/internal/types"
)

// Severity classifies how serious a finding is.
type Severity string

const (
	SeverityCritical Severity = "critical"
	SeverityWarning  Severity = "warning"
	SeverityInfo     Severity = "info"
)

// severityRank orders severities for sorting (lower = more severe).
func severityRank(s Severity) int {
	switch s {
	case SeverityCritical:
		return 0
	case SeverityWarning:
		return 1
	case SeverityInfo:
		return 2
	default:
		return 99
	}
}

// severityIcon returns a short prefix used when rendering findings into
// the markdown report.
func severityIcon(s Severity) string {
	switch s {
	case SeverityCritical:
		return "🔴"
	case SeverityWarning:
		return "🟡"
	case SeverityInfo:
		return "🔵"
	default:
		return "•"
	}
}

// Finding is a single derived diagnostic produced from a cluster scan.
// IDs follow the convention `<category>.<short-name>` so they remain
// stable across releases and easy to filter on.
type Finding struct {
	ID       string
	Severity Severity
	Title    string
	Detail   string
}

// EvaluateFindings runs every static, state-derivable rule against the
// scan result and returns the resulting findings. It is a pure function
// — no I/O, no clock, no network — so it is straightforward to test.
//
// Today this covers the data-loss category only (RF and minISR config
// traps, unclean leader election config). Future categories
// (efficiency, live runtime, consumer-health) will append their own
// rules here.
func EvaluateFindings(info *types.KafkaAdminClientInformation) []Finding {
	if info == nil || info.Topics == nil {
		return nil
	}

	findings := make([]Finding, 0)
	for _, t := range info.Topics.Details {
		findings = append(findings, evaluateTopic(t)...)
	}

	// Stable order for reporting: most severe first, then by ID.
	sort.SliceStable(findings, func(i, j int) bool {
		if findings[i].Severity != findings[j].Severity {
			return severityRank(findings[i].Severity) < severityRank(findings[j].Severity)
		}
		if findings[i].ID != findings[j].ID {
			return findings[i].ID < findings[j].ID
		}
		return findings[i].Title < findings[j].Title
	})

	return findings
}

// evaluateTopic runs the data-loss config rules against a single topic.
//
// The rules implemented here are static — they look only at the
// configuration stored in the scan result. They do not query the broker
// for live state (under-replicated partitions, offline partitions,
// unclean elections that actually happened) — those are deferred to a
// future "live runtime" rule set.
func evaluateTopic(t types.TopicDetails) []Finding {
	var out []Finding

	// Rule: data-loss.rf-1 — replication_factor == 1 is a single point of
	// permanent data loss. Critical regardless of internal vs user topic;
	// internal topics like __consumer_offsets matter especially.
	if t.ReplicationFactor == 1 {
		out = append(out, Finding{
			ID:       "data-loss.rf-1",
			Severity: SeverityCritical,
			Title:    fmt.Sprintf("Topic `%s` has replication factor 1", t.Name),
			Detail:   "A single replica means losing the host broker or disk loses the topic's data permanently. Production topics should run with RF≥3.",
		})
	}

	// Rule: data-loss.rf-2 — replication_factor == 2 survives one broker
	// loss but has no quorum margin (minISR cannot be 2 without blocking
	// writes after a single failure). Warning-only.
	if t.ReplicationFactor == 2 {
		out = append(out, Finding{
			ID:       "data-loss.rf-2",
			Severity: SeverityWarning,
			Title:    fmt.Sprintf("Topic `%s` has replication factor 2", t.Name),
			Detail:   "RF=2 survives a single broker failure but leaves no quorum margin for minISR. Production topics should run with RF≥3.",
		})
	}

	// minISR rules depend on parsing the topic config. If the key is
	// absent we emit no finding rather than guessing — the topic is
	// inheriting a broker default that the scan does not capture today.
	minISRStr, present := configValue(t.Configurations, "min.insync.replicas")
	if present {
		minISR, err := strconv.Atoi(minISRStr)
		if err == nil {
			out = append(out, evaluateMinISR(t, minISR)...)
		}
	}

	// Rule: data-loss.unclean-leader-config — unclean leader election
	// permits Kafka to promote an out-of-sync replica, silently
	// discarding records that were on the previous leader but not yet
	// replicated.
	if uncleanStr, ok := configValue(t.Configurations, "unclean.leader.election.enable"); ok {
		if strings.EqualFold(uncleanStr, "true") {
			out = append(out, Finding{
				ID:       "data-loss.unclean-leader-config",
				Severity: SeverityCritical,
				Title:    fmt.Sprintf("Topic `%s` allows unclean leader election", t.Name),
				Detail:   "`unclean.leader.election.enable=true` lets Kafka promote an out-of-sync replica when no in-sync replica is available, silently dropping the unreplicated tail of the log. Prefer `false` for durability.",
			})
		}
	}

	return out
}

// evaluateMinISR returns findings derived from the relationship between
// min.insync.replicas and replication_factor on a single topic.
func evaluateMinISR(t types.TopicDetails, minISR int) []Finding {
	var out []Finding
	rf := t.ReplicationFactor

	switch {
	case minISR > rf:
		// Rule: data-loss.minisr-impossible — writes with acks=all can
		// never be satisfied because there are not enough replicas.
		out = append(out, Finding{
			ID:       "data-loss.minisr-impossible",
			Severity: SeverityCritical,
			Title:    fmt.Sprintf("Topic `%s` has min.insync.replicas (%d) > replication_factor (%d)", t.Name, minISR, rf),
			Detail:   "`min.insync.replicas` is larger than the topic's replication factor. Producers using `acks=all` can never satisfy this requirement, so writes will fail indefinitely.",
		})
	case minISR == rf && rf > 1:
		// Rule: data-loss.minisr-equals-rf — zero failure headroom: any
		// single broker failure blocks all acks=all writes to the topic.
		out = append(out, Finding{
			ID:       "data-loss.minisr-equals-rf",
			Severity: SeverityWarning,
			Title:    fmt.Sprintf("Topic `%s` has min.insync.replicas == replication_factor (%d)", t.Name, rf),
			Detail:   "Setting `min.insync.replicas == replication_factor` leaves no failure headroom — a single broker outage blocks all `acks=all` writes. Prefer `min.insync.replicas = replication_factor - 1`.",
		})
	case minISR == 1 && rf >= 3:
		// Rule: data-loss.minisr-too-low — high RF but minISR=1 means
		// writes are acknowledged after one replica, so a broker failure
		// can still lose records despite the extra copies.
		out = append(out, Finding{
			ID:       "data-loss.minisr-too-low",
			Severity: SeverityWarning,
			Title:    fmt.Sprintf("Topic `%s` has min.insync.replicas=1 despite replication_factor=%d", t.Name, rf),
			Detail:   "With `min.insync.replicas=1`, a write is acknowledged after one replica has it. The extra replicas do not protect data that was acknowledged but not yet replicated. Prefer `min.insync.replicas = replication_factor - 1`.",
		})
	}

	return out
}

// configValue dereferences a topic config map value safely. It returns
// the empty string + false if the key is absent or stored as a nil
// pointer.
func configValue(configs map[string]*string, key string) (string, bool) {
	if configs == nil {
		return "", false
	}
	v, ok := configs[key]
	if !ok || v == nil {
		return "", false
	}
	return *v, true
}
