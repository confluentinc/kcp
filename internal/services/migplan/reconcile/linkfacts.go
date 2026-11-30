package reconcile

import "fmt"

// LinkFacts is what the existing cutover paths read from the target copy of the
// cluster link.
type LinkFacts struct {
	OffsetSyncEnabled bool
	// Mode is the link's link.mode config; "" when the configs don't report it.
	Mode string
	// Error is the link's link_error; "" when the REST response omits it.
	Error string
}

const (
	LinkOneWayCheckName  = "cluster link is not bidirectional"
	LinkHealthyCheckName = "cluster link reports no error"
)

// linkHealthy keys on link_error, never link_state: a healthy link passes
// through other states, and a broken one can keep showing ACTIVE mirrors while
// nothing replicates. Some surfaces omit the field, which also means healthy.
func linkHealthy(linkError string) bool {
	return linkError == "" || linkError == "NO_ERROR"
}

// checkLinkOneWay refuses only an explicit BIDIRECTIONAL: these paths promote
// mirror topics, and a missing mode is not evidence of a bidirectional link.
func checkLinkOneWay(mode string) PreconditionResult {
	if mode == "BIDIRECTIONAL" {
		return fail(LinkOneWayCheckName, "the cluster link is bidirectional (link.mode=BIDIRECTIONAL); this migration type promotes mirror topics and does not support a bidirectional link — declare reversibleStaticMigration instead")
	}
	return pass(LinkOneWayCheckName)
}

// stillNeedsLink reports whether a classified topic migration still depends on
// the link replicating: a mirror yet to be promoted, or one mid-promotion. A
// promoted mirror no longer replicates, so switching it over, or finding it
// already switched, never touches the link.
func stillNeedsLink(r Report) bool {
	return len(r.Migratable) > 0 || len(r.AwaitStopped) > 0
}

// applyLinkHealth decides the link's health from the classified plan, so it
// runs after the topics are classified rather than with the route gates. A
// broken link refuses the run only while something still needs it to
// replicate; otherwise it is a warning, and a healthy link is reported only
// when it matters.
func applyLinkHealth(r *Report, linkError string, needsLink bool) {
	switch {
	case needsLink:
		r.Preconditions = append(r.Preconditions, checkLinkHealthy(linkError))
	case !linkHealthy(linkError):
		r.Warnings = append(r.Warnings, fmt.Sprintf(
			"the cluster link reports link_error=%s; nothing left in this run depends on it replicating, so the run continues. Fix the link (credentials, connectivity) if you still need it", linkError))
	}
}

func checkLinkHealthy(linkError string) PreconditionResult {
	if !linkHealthy(linkError) {
		return fail(LinkHealthyCheckName, fmt.Sprintf("the cluster link reports link_error=%s, so nothing is being replicated; fix the link (credentials, connectivity) and rerun", linkError))
	}
	return pass(LinkHealthyCheckName)
}
