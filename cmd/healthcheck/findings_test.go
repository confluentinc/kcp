package healthcheck

import (
	"testing"

	"github.com/confluentinc/kcp/internal/types"
)

func topicWithConfig(name string, rf int, configs map[string]string) types.TopicDetails {
	cfg := map[string]*string{}
	for k, v := range configs {
		v := v
		cfg[k] = &v
	}
	return types.TopicDetails{
		Name:              name,
		Partitions:        1,
		ReplicationFactor: rf,
		Configurations:    cfg,
	}
}

func findingIDs(fs []Finding) []string {
	out := make([]string, 0, len(fs))
	for _, f := range fs {
		out = append(out, f.ID)
	}
	return out
}

func contains(haystack []string, needle string) bool {
	for _, h := range haystack {
		if h == needle {
			return true
		}
	}
	return false
}

func TestEvaluateFindings_NilSafe(t *testing.T) {
	if got := EvaluateFindings(nil); got != nil {
		t.Errorf("expected nil findings for nil info, got %v", got)
	}
	if got := EvaluateFindings(&types.KafkaAdminClientInformation{}); got != nil {
		t.Errorf("expected nil findings for info without topics, got %v", got)
	}
}

func TestEvaluateFindings_NoFindingsForHealthyTopic(t *testing.T) {
	info := &types.KafkaAdminClientInformation{}
	info.SetTopics([]types.TopicDetails{
		topicWithConfig("healthy", 3, map[string]string{
			"min.insync.replicas":            "2",
			"unclean.leader.election.enable": "false",
		}),
	})
	got := EvaluateFindings(info)
	if len(got) != 0 {
		t.Errorf("expected no findings, got %d: %v", len(got), findingIDs(got))
	}
}

func TestEvaluateFindings_RF1IsCritical(t *testing.T) {
	info := &types.KafkaAdminClientInformation{}
	info.SetTopics([]types.TopicDetails{topicWithConfig("rf1", 1, nil)})

	got := EvaluateFindings(info)
	if len(got) != 1 || got[0].ID != "data-loss.rf-1" {
		t.Fatalf("expected single data-loss.rf-1 finding, got %v", findingIDs(got))
	}
	if got[0].Severity != SeverityCritical {
		t.Errorf("expected critical severity, got %s", got[0].Severity)
	}
}

func TestEvaluateFindings_RF2IsWarning(t *testing.T) {
	info := &types.KafkaAdminClientInformation{}
	info.SetTopics([]types.TopicDetails{topicWithConfig("rf2", 2, nil)})

	got := EvaluateFindings(info)
	if len(got) != 1 || got[0].ID != "data-loss.rf-2" {
		t.Fatalf("expected single data-loss.rf-2 finding, got %v", findingIDs(got))
	}
	if got[0].Severity != SeverityWarning {
		t.Errorf("expected warning severity, got %s", got[0].Severity)
	}
}

func TestEvaluateFindings_MinISRRules(t *testing.T) {
	cases := []struct {
		name   string
		rf     int
		minISR string
		wantID string // empty = expect no minISR finding
	}{
		{"impossible", 3, "4", "data-loss.minisr-impossible"},
		{"equals-rf", 3, "3", "data-loss.minisr-equals-rf"},
		{"too-low", 3, "1", "data-loss.minisr-too-low"},
		{"healthy", 3, "2", ""},
		{"rf1-no-minisr-finding", 1, "1", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info := &types.KafkaAdminClientInformation{}
			info.SetTopics([]types.TopicDetails{
				topicWithConfig("t", tc.rf, map[string]string{
					"min.insync.replicas": tc.minISR,
				}),
			})

			got := EvaluateFindings(info)
			ids := findingIDs(got)

			if tc.wantID == "" {
				for _, id := range ids {
					if id == "data-loss.minisr-impossible" || id == "data-loss.minisr-equals-rf" || id == "data-loss.minisr-too-low" {
						t.Errorf("did not expect a minISR finding, got %v", ids)
					}
				}
				return
			}
			if !contains(ids, tc.wantID) {
				t.Errorf("expected finding %s, got %v", tc.wantID, ids)
			}
		})
	}
}

func TestEvaluateFindings_UncleanLeaderConfig(t *testing.T) {
	info := &types.KafkaAdminClientInformation{}
	info.SetTopics([]types.TopicDetails{
		topicWithConfig("risky", 3, map[string]string{
			"unclean.leader.election.enable": "true",
		}),
		topicWithConfig("safe", 3, map[string]string{
			"unclean.leader.election.enable": "false",
		}),
		topicWithConfig("case-insensitive", 3, map[string]string{
			"unclean.leader.election.enable": "TRUE",
		}),
	})

	got := EvaluateFindings(info)
	ids := findingIDs(got)
	count := 0
	for _, id := range ids {
		if id == "data-loss.unclean-leader-config" {
			count++
		}
	}
	if count != 2 {
		t.Errorf("expected 2 unclean-leader findings (risky + case-insensitive), got %d (ids=%v)", count, ids)
	}
}

func TestEvaluateFindings_OrderedBySeverityThenID(t *testing.T) {
	info := &types.KafkaAdminClientInformation{}
	info.SetTopics([]types.TopicDetails{
		topicWithConfig("a-warn", 2, nil),                                       // data-loss.rf-2 (warning)
		topicWithConfig("b-crit", 1, nil),                                       // data-loss.rf-1 (critical)
		topicWithConfig("c-crit", 3, map[string]string{"unclean.leader.election.enable": "true"}),
	})

	got := EvaluateFindings(info)
	for i := 1; i < len(got); i++ {
		if severityRank(got[i].Severity) < severityRank(got[i-1].Severity) {
			t.Errorf("findings not sorted by severity: %v", got)
		}
	}
	// First two should be critical.
	if got[0].Severity != SeverityCritical || got[1].Severity != SeverityCritical {
		t.Errorf("expected critical findings first, got %v", got)
	}
}

func TestEvaluateFindings_MissingConfigIsSilent(t *testing.T) {
	// Topic has RF=3 and no minISR / unclean config at all.
	// We must not guess; expect no findings.
	info := &types.KafkaAdminClientInformation{}
	info.SetTopics([]types.TopicDetails{topicWithConfig("bare", 3, nil)})

	got := EvaluateFindings(info)
	if len(got) != 0 {
		t.Errorf("expected no findings when config is absent, got %v", findingIDs(got))
	}
}
