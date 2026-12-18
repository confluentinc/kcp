package reconcile

import (
	"encoding/json"
	"fmt"
	"strings"
)

const (
	rsBoundDomainCheckName   = "route is bound to one of the two declared domains"
	rsDomainsCheckName       = "both domains are declared with exactly one bootstrap server id"
	rsStagedAuthCheckName    = "route carries pre-staged auth for both domains"
	rsSecretsCheckName       = "staged auth secrets exist"
	rsLinkExistsCheckName    = "cluster link exists on both clusters"
	rsTargetIDCheckName      = "target cluster matches the manifest"
	rsSourceIDCheckName      = "source cluster matches the manifest"
	rsRemoteIDsCheckName     = "each link copy points at the other cluster"
	rsOneLinkCheckName       = "both link copies are one link"
	rsHealthyCheckName       = "cluster link is healthy on both copies"
	rsBidirectionalCheckName = "cluster link is bidirectional on both copies"
	rsNoPrefixCheckName      = "cluster link has no prefix on either copy"
	rsGroupFilterCheckName   = "consumer offset group filter is the single * LOCAL_MIRROR entry on every copy that syncs offsets during the run"
	rsSectionKey             = "reversibleStaticMigration"
	rsBidirectionalLinkMode  = "BIDIRECTIONAL"
)

// GroupFilterFix is how to set the one consumer.offset.group.filters value GroupFilterProblem accepts.
const GroupFilterFix = `set consumer.offset.group.filters to {"groupFilters":[{"name":"*","patternType":"LITERAL","filterType":"INCLUDE","topicTypes":["LOCAL_MIRROR"]}]} on both copies (configs:alter; takes effect without a link restart)`

var bothSides = []Side{SideSource, SideTarget}

func copyLabel(s Side) string { return fmt.Sprintf("the %s copy of the link", s) }

// failOrPass fails name with the problems joined, or passes it when there are
// none.
func failOrPass(name string, problems []string) PreconditionResult {
	if len(problems) == 0 {
		return pass(name)
	}
	return fail(name, strings.Join(problems, "; "))
}

// checkReversibleRoute runs the gateway checks, in order: the route exists, is
// static, is bound to a declared domain, carries no foreign fence; both
// domains are declared with one bootstrap server id each; the route stages auth
// for both, and those secrets exist. A missing route stops it there.
func checkReversibleRoute(in ReversibleInput, f ReversibleFacts) []PreconditionResult {
	gw := f.Gateway
	if gw == nil || gw.Route == nil || gw.Route.Name != in.Route {
		return []PreconditionResult{fail("route exists", fmt.Sprintf("route %q not found in the gateway CR", in.Route))}
	}
	rc := gw.Route
	res := []PreconditionResult{pass("route exists")}

	if rc.Mode == RouteModeStatic {
		res = append(res, pass("route is static"))
	} else {
		res = append(res, fail("route is static", fmt.Sprintf("%s is declared but route %q is %q; it requires a static (all-at-once) route", rsSectionKey, rc.Name, rc.Mode)))
	}

	switch bound := boundDomain(rc); {
	case bound == "":
		res = append(res, fail(rsBoundDomainCheckName, fmt.Sprintf("route %q has no streamingDomain binding", rc.Name)))
	case bound != in.SourceDomain && bound != in.TargetDomain:
		res = append(res, fail(rsBoundDomainCheckName, fmt.Sprintf("route %q is bound to %q, which is neither route.streamingDomains entry (%q or %q)",
			rc.Name, bound, in.SourceDomain, in.TargetDomain)))
	default:
		res = append(res, pass(rsBoundDomainCheckName))
	}

	if fence, ok := mapField(rc.Raw, "fence"); ok && !isUnfencedStatic(fence) && !isKcpStaticFence(fence) {
		res = append(res, fail(staticFenceCheckName, fmt.Sprintf("route %q already carries a fence kcp didn't write (%s); remove it before migrating", rc.Name, renderFence(fence))))
	} else {
		res = append(res, pass(staticFenceCheckName))
	}

	domains := staticDomainBootstrapIDs(gw)
	var domainProblems, authProblems []string
	for _, s := range bothSides {
		d := in.Domain(s)
		ids, declared := domains[d]
		switch {
		case !declared:
			domainProblems = append(domainProblems, fmt.Sprintf("streaming domain %q is not declared in the gateway CR's spec.streamingDomains", d))
		case len(ids) != 1:
			domainProblems = append(domainProblems, fmt.Sprintf("streaming domain %q declares %d bootstrap server ids; kcp cannot pick one for a multi-homed domain", d, len(ids)))
		}
		if p := stagedAuthProblem(in.Route, rc.Raw, d); p != "" {
			authProblems = append(authProblems, p)
		}
	}
	res = append(res, failOrPass(rsDomainsCheckName, domainProblems), failOrPass(rsStagedAuthCheckName, authProblems))

	switch {
	case f.SecretCheckSkipped != "":
		res = append(res, skip(rsSecretsCheckName, f.SecretCheckSkipped))
	case len(f.MissingSecrets) > 0:
		res = append(res, fail(rsSecretsCheckName, fmt.Sprintf("secret(s) %s referenced by route %q's staged auth do not exist", strings.Join(f.MissingSecrets, ", "), in.Route)))
	default:
		res = append(res, pass(rsSecretsCheckName))
	}
	return res
}

// checkReversibleLink runs the identity and link checks, in order: both copies
// exist; each cluster is the one the manifest pins; each copy points at the
// other cluster and both are one link; then each copy is bidirectional and
// unprefixed, and every copy that syncs offsets during the run carries the *
// group filter. A missing copy stops it after the cluster checks. Every ID
// check fails closed on an empty value. Link health is judged after placement
// (reversibleLinkHealth).
func checkReversibleLink(in ReversibleInput, f ReversibleFacts) []PreconditionResult {
	var missing []string
	for _, s := range bothSides {
		if !f.Link(s).Found {
			missing = append(missing, fmt.Sprintf("the cluster link %q was never created on the %s cluster", in.LinkName, s))
		}
	}
	res := []PreconditionResult{
		failOrPass(rsLinkExistsCheckName, missing),
		clusterIDCheck(rsTargetIDCheckName, SideTarget, in.TargetClusterID, f.LiveTargetClusterID),
		clusterIDCheck(rsSourceIDCheckName, SideSource, in.SourceClusterID, f.LiveSourceClusterID),
	}
	if len(missing) > 0 {
		return res
	}

	var remote []string
	for _, s := range bothSides {
		want := in.TargetClusterID
		if s == SideTarget {
			want = in.SourceClusterID
		}
		switch got := f.Link(s).RemoteClusterID; {
		case got == "":
			remote = append(remote, fmt.Sprintf("%s reports no remote_cluster_id, so kcp cannot prove it points at the %s cluster", copyLabel(s), s.Other()))
		case got != want:
			remote = append(remote, fmt.Sprintf("%s points at cluster %q, not the %s cluster (%q)", copyLabel(s), got, s.Other(), want))
		}
	}
	res = append(res, failOrPass(rsRemoteIDsCheckName, remote))

	switch src, tgt := f.SourceLink.LinkID, f.TargetLink.LinkID; {
	case src == "" || tgt == "":
		res = append(res, fail(rsOneLinkCheckName, fmt.Sprintf("a link copy reports no link_id (source copy %q, target copy %q), so kcp cannot prove both copies are one link", src, tgt)))
	case src != tgt:
		res = append(res, fail(rsOneLinkCheckName, fmt.Sprintf("the source copy of the link has link_id %q and the target copy %q; they are two links that share the name %q", src, tgt, in.LinkName)))
	default:
		res = append(res, pass(rsOneLinkCheckName))
	}

	perCopy := func(name string, problem func(c LinkCopy) string) PreconditionResult {
		var problems []string
		for _, s := range bothSides {
			if p := problem(f.Link(s)); p != "" {
				problems = append(problems, copyLabel(s)+" "+p)
			}
		}
		return failOrPass(name, problems)
	}
	res = append(res,
		perCopy(rsBidirectionalCheckName, func(c LinkCopy) string {
			switch c.Mode {
			case rsBidirectionalLinkMode:
				return ""
			case "":
				return "reports no link.mode; " + rsSectionKey + " needs link.mode=BIDIRECTIONAL on both copies"
			}
			return fmt.Sprintf("has link.mode=%s; %s needs link.mode=BIDIRECTIONAL on both copies", c.Mode, rsSectionKey)
		}),
		perCopy(rsNoPrefixCheckName, func(c LinkCopy) string {
			if c.Prefix == "" {
				return ""
			}
			return fmt.Sprintf("has cluster.link.prefix=%q; %s doesn't support a prefixed link, because the Gateway routes by topic name", c.Prefix, rsSectionKey)
		}),
	)
	if filterIsWarningOnly(in, f) {
		return res
	}
	filter := failOrPass(rsGroupFilterCheckName, groupFilterProblems(in, f))
	if !filter.OK {
		filter.Detail += "; " + GroupFilterFix
	}
	return append(res, filter)
}

// groupFilterProblems names every copy whose filter breaks GroupFilterProblem's
// rule. A filter matters only on a copy that syncs offsets during the run.
// With pause declared that is the copy's declared baseline, not its live value,
// since kcp turns sync off mid-cutover; without it, kcp never touches sync, so
// it is the live value.
func groupFilterProblems(in ReversibleInput, f ReversibleFacts) []string {
	var problems []string
	for _, s := range bothSides {
		syncs := f.Link(s).OffsetSyncEnabled
		if in.OffsetSync != nil {
			syncs = in.OffsetSync.Enabled(s)
		}
		if !syncs {
			continue
		}
		if p := GroupFilterProblem(f.Link(s).GroupFilters); p != "" {
			problems = append(problems, copyLabel(s)+" has a consumer.offset.group.filters that "+p)
		}
	}
	return problems
}

// filterIsWarningOnly is true when the route carries kcp's fence: the filter
// plays no part in finishing this cutover, and refusing would keep the clients
// fenced over a setting kcp never writes.
func filterIsWarningOnly(in ReversibleInput, f ReversibleFacts) bool {
	return f.Gateway != nil && f.Gateway.Route != nil && hasKcpStaticFence(f.Gateway.Route.Raw)
}

func groupFilterWarnings(in ReversibleInput, f ReversibleFacts) []string {
	if !filterIsWarningOnly(in, f) {
		return nil
	}
	var out []string
	for _, p := range groupFilterProblems(in, f) {
		out = append(out, p+"; the fenced run continues so it can finish or unfence, but the link does not carry the offsets of groups this filter leaves out: "+GroupFilterFix)
	}
	return out
}

// clusterIDCheck compares a side's live Kafka-protocol cluster ID with the
// manifest's pin, failing closed when either is empty.
func clusterIDCheck(name string, s Side, pinned, live string) PreconditionResult {
	switch {
	case pinned == "":
		return fail(name, fmt.Sprintf("spec.%s.clusterId is empty, so kcp cannot prove which cluster it read", s))
	case live == "":
		return fail(name, fmt.Sprintf("the %s cluster's ID could not be read over the Kafka protocol, so kcp cannot prove it is spec.%s (%q)", s, s, pinned))
	case live != pinned:
		return fail(name, fmt.Sprintf("spec.%s.clusterId is %q, but the %s cluster reports %q", s, pinned, s, live))
	}
	return pass(name)
}

type groupFilterEntry struct {
	Name        string   `json:"name"`
	PatternType string   `json:"patternType"`
	FilterType  string   `json:"filterType"`
	TopicTypes  []string `json:"topicTypes"`
}

// GroupFilterProblem says how raw, a copy's consumer.offset.group.filters, falls
// short of exactly one {"name":"*","patternType":"LITERAL","filterType":
// "INCLUDE","topicTypes":["LOCAL_MIRROR"]} entry; "" when it is that entry. The
// comparison is semantic: key order, whitespace and the enums' case don't
// matter, but the name must be exactly *. Only the * entry is accepted: it
// covers every group, including ones created after reconcile, and LOCAL_MIRROR
// alone keeps each copy syncing offsets only for the topics it mirrors.
func GroupFilterProblem(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return "is empty, so no consumer group's offsets are synced"
	}
	var doc struct {
		GroupFilters []groupFilterEntry `json:"groupFilters"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return fmt.Sprintf("is not valid JSON (%v)", err)
	}
	if len(doc.GroupFilters) == 0 {
		return "is empty, so no consumer group's offsets are synced"
	}
	e := doc.GroupFilters[0]
	if len(doc.GroupFilters) > 1 || e.Name != "*" || !strings.EqualFold(e.PatternType, "LITERAL") || !strings.EqualFold(e.FilterType, "INCLUDE") {
		return "has a named, prefixed or exclusion entry; kcp currently supports only the * filter"
	}
	if len(e.TopicTypes) == 0 {
		return "includes every group (*) without topicTypes, so offsets sync in both directions and each copy overwrites the positions the other syncs"
	}
	for _, t := range e.TopicTypes {
		if strings.EqualFold(t, "REMOTE_MIRROR") {
			return "includes REMOTE_MIRROR in topicTypes, so offsets also sync for the topics this copy is the source of"
		}
	}
	if len(e.TopicTypes) != 1 || !strings.EqualFold(e.TopicTypes[0], "LOCAL_MIRROR") {
		return fmt.Sprintf("has topicTypes %v; only [\"LOCAL_MIRROR\"] is supported", e.TopicTypes)
	}
	return ""
}

// reversibleLinkHealth judges both copies' link_error from the classified
// plan: a topic still to reverse, or still reversing, needs the link, and
// reverse-and-start on a broken copy leaves it half-reversed, so a broken copy
// then refuses the run. A topic still a mirror on the writable side whose copy
// reads it cut off is blocked rather than to reverse, but it is the broken link
// that blocks it, so it needs the link too. Otherwise nothing left in the run
// needs the link to replicate (the switch needs only the topics writable where
// the route points), so a broken copy is a warning and the run can still lift
// kcp's fence.
func reversibleLinkHealth(r *Report, f ReversibleFacts, sides Sides, topics []string) {
	var broken []string
	for _, s := range bothSides {
		if e := f.Link(s).LinkError; !LinkHealthy(e) {
			broken = append(broken, fmt.Sprintf("%s reports link_error=%s", copyLabel(s), e))
		}
	}
	if stillNeedsLink(*r) || anyLinkDown(f.Link(sides.Writable).Rows, topics) {
		if len(broken) == 0 {
			r.Preconditions = append(r.Preconditions, pass(rsHealthyCheckName))
			return
		}
		r.Preconditions = append(r.Preconditions, fail(rsHealthyCheckName, strings.Join(broken, "; ")+
			"; a topic still to reverse needs it, and reverse-and-start on a broken copy can leave topics half-reversed; fix the link (credentials, connectivity) and rerun"))
		return
	}
	for _, b := range broken {
		r.Warnings = append(r.Warnings, b+"; nothing left in this run needs the link to replicate, so the run continues, but until the link is fixed it gives no way back")
	}
}

func anyLinkDown(rows map[string]MirrorRow, topics []string) bool {
	for _, t := range topics {
		if rows[t].Status == RowLinkDown {
			return true
		}
	}
	return false
}
