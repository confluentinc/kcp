package reconcile

import "fmt"

// DynamicGroupScopeCheckName names the advisory precondition a topic migration
// on a destination-coordinated route reports when it could not check consumer
// groups.
const DynamicGroupScopeCheckName = "consumer groups commit only on cluster-link topics"

// DynamicGroupsSkipped is the skipped precondition a destination-coordinated
// topic migration reports when the group check could not run (no listers,
// unavailable credentials, a failed read). Skipped and OK: advisory, never a
// refusal.
func DynamicGroupsSkipped(reason string) PreconditionResult {
	return skip(DynamicGroupScopeCheckName, "could not check consumer groups: "+reason)
}

// DynamicGroupScopeWarnings is the group rule of a topic migration on a
// destination-coordinated route, as warnings only: a topic migration cannot
// fix a group committing off the link, and the state may have arisen after a
// conversion. It applies the same rule as CheckGroupScope with ToDynamic (a
// topic is on the link only if its mirror keeps the source name, because the
// destination coordinator stores commits under the name clients use) and
// returns one warning naming the offending groups, or nil when none.
func DynamicGroupScopeWarnings(mirrors []LinkMirror, committed map[string][]string) []string {
	offending, _ := offLinkCommits(mirrorTopicSet(mirrors, true), committed)
	if len(offending) == 0 {
		return nil
	}
	return []string{fmt.Sprintf(
		"consumer group(s) %s have committed offsets on topics that are not on the cluster link; the route coordinates consumer groups on the destination, which has no copy of those topics, so these groups' commits on them will fail. Migrate the topic (add it to the cluster link and a topic-based migration batch); or, if the commits are stale, delete the group's offsets on those topics (kafka-consumer-groups --delete-offsets) or delete the group. This does not stop the migration",
		joinCapped(offending, 20))}
}
