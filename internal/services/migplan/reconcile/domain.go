package reconcile

// Condition is one routing condition, projected read-only from the rules tree.
// Topics are exact names; TopicPatterns are anchored regexes; a topic matches
// the condition if it is in Topics OR matches any pattern.
type Condition struct {
	Topics        []string
	TopicPatterns []string
	Domain        string // the streamingDomain this condition routes to
}

// RouteView is the read-only projection of the route's rules the core reasons
// over. SourceDomain/TargetDomain are resolved during preconditions.
type RouteView struct {
	Conditions    []Condition
	DefaultDomain string
	SourceDomain  string
	TargetDomain  string
	// Coordination is where the route's rules.routing.coordination.group
	// lives, resolved during preconditions: the source or the destination
	// (target) domain. Empty until CheckPreconditions passes.
	Coordination Coordination
}

// Coordination is the bound domain a dynamic route coordinates consumer
// groups on: rules.routing.coordination.group named against the route's two
// bound domains.
type Coordination string

const (
	// CoordinationSource: coordination.group is the source domain.
	CoordinationSource Coordination = "source"
	// CoordinationDestination: coordination.group is the target domain.
	CoordinationDestination Coordination = "destination"
)
