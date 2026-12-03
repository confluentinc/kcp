package reconcile

import (
	"fmt"
	"sort"

	"github.com/confluentinc/kcp/internal/regexanchor"
)

const SelectionNotEmptyCheckName = "selection matches at least one topic"

// checkSelectionNotEmpty refuses a selection that resolves to no topic.
// Literal topics always resolve, so only topicPatterns that match no source
// topic land here, most likely a typo. On a reversible route the empty
// selection would otherwise move the clients with nothing reversed.
func checkSelectionNotEmpty(selected []string) (PreconditionResult, bool) {
	if len(selected) > 0 {
		return PreconditionResult{}, true
	}
	return fail(SelectionNotEmptyCheckName,
		"topicGroup selects no topic: no topicPatterns entry matches a topic on the source cluster; check the patterns against the source topic names"), false
}

// Explode resolves a selector into concrete topic names: the de-duplicated,
// sorted union of exactTopics and every sourceTopics entry matching any pattern.
// Patterns are anchored full-match (RE2). Determinism (sort) keeps artifacts
// stable across runs.
func Explode(exactTopics, patterns, sourceTopics []string) ([]string, error) {
	set := map[string]struct{}{}
	for _, t := range exactTopics {
		set[t] = struct{}{}
	}
	for _, p := range patterns {
		re, err := regexanchor.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("invalid topicPattern %q: %w", p, err)
		}
		for _, t := range sourceTopics {
			if re.MatchString(t) {
				set[t] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(set))
	for t := range set {
		out = append(out, t)
	}
	sort.Strings(out)
	return out, nil
}
