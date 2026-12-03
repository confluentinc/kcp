package reconcile

import (
	"fmt"
	"sort"
	"strings"
)

const (
	// RsUnfenceCheckName names CheckSettled's and CheckReadyToUnfence's per-topic check.
	RsUnfenceCheckName       = "every topic is settled writable on the cluster the unfenced route points at"
	rsUnfenceCopiesCheckName = "both copies of the link exist"

	// notSettledOn and notSettledFormat word one per-topic problem. UnsettledTopics reads the topic name back as
	// everything before notSettledOn, so each problem must start with the topic name.
	notSettledOn     = " is not settled writable on "
	notSettledFormat = "%s" + notSettledOn + "%s (%s copy %s, %s copy %s): %s"
)

// CheckSettled decides whether every topic in topics is settled writable on
// side onto and ACTIVE on the other side. Unlike CheckReadyToUnfence it says
// nothing about mirrors on the link outside topics, so it can judge one batch
// of a reversal while later batches are still mirrors.
func CheckSettled(in ReversibleInput, onto Side, f ReversibleFacts, topics []string) Report {
	report, _ := checkSettled(in, onto, f, topics)
	return report
}

// CheckReadyToUnfence decides whether the route may be unfenced onto side
// onto: every topic must be settled writable there and ACTIVE on the other
// side, and the link must carry no mirror outside topics. The state machine
// runs it on freshly gathered facts before every unfence, rollback or switch;
// a refusal or a read error keeps the fence.
func CheckReadyToUnfence(in ReversibleInput, onto Side, f ReversibleFacts, topics []string) Report {
	report, checkedTopics := checkSettled(in, onto, f, topics)
	if checkedTopics {
		report.Preconditions = append(report.Preconditions, checkSelectionCoversLink(topics, linkTopicSet(f)))
	}
	return report
}

// checkSettled is CheckSettled, also reporting whether it got as far as the
// per-topic check: CheckReadyToUnfence runs its coverage check only then.
func checkSettled(in ReversibleInput, onto Side, f ReversibleFacts, topics []string) (Report, bool) {
	report := Report{}
	if onto != SideSource && onto != SideTarget {
		report.Preconditions = append(report.Preconditions, fail(RsUnfenceCheckName,
			fmt.Sprintf("internal error: the unfence side %q is neither source nor target", onto)))
		return report, false
	}
	var missing []string
	for _, s := range []Side{SideSource, SideTarget} {
		if !f.Link(s).Found {
			missing = append(missing, "the "+string(s)+" copy of the link "+in.LinkName+" was not found on "+in.ClusterLabel(s))
		}
	}
	report.Preconditions = append(report.Preconditions, failOrPass(rsUnfenceCopiesCheckName, missing))
	if len(missing) > 0 {
		return report, false
	}
	if len(topics) == 0 {
		report.Preconditions = append(report.Preconditions, fail(RsUnfenceCheckName,
			"no topics to check; kcp unfences only after checking every topic the run moved"))
		return report, false
	}

	other := onto.Other()
	ontoLabel, otherLabel := in.ClusterLabel(onto), in.ClusterLabel(other)
	onOnto, onOther := toSet(f.Topics(onto)), toSet(f.Topics(other))
	var problems []string
	for _, t := range topics {
		_, tOnOnto := onOnto[t]
		_, tOnOther := onOther[t]
		w, m := f.Link(onto).Rows[t], f.Link(other).Rows[t]
		p, reason := placeRow(w, m, tOnOnto, tOnOther, ontoLabel, otherLabel)
		var why string
		switch p {
		case placeReversed:
			continue
		case placeReversing:
			why = "its reversal onto that cluster has not finished"
		case placeReversible:
			why = "it is writable on " + otherLabel
		default:
			// placeRow words its reasons for the planner, where the other side
			// is the mirror side; a reversal away from onto reads as a planner
			// instruction there, so name it from the gate's side instead.
			if away, _ := placeRow(m, w, tOnOther, tOnOnto, otherLabel, ontoLabel); away == placeReversing {
				why = "it is reversing toward " + otherLabel
			} else {
				why = "it " + reason
			}
		}
		problems = append(problems, fmt.Sprintf(notSettledFormat, t, ontoLabel, onto, rowText(w), other, rowText(m), why))
	}
	report.Preconditions = append(report.Preconditions, failOrPass(RsUnfenceCheckName, problems))
	return report, true
}

// UnsettledTopics is the topics r's failed RsUnfenceCheckName check names as
// not settled, sorted. The detail joins one problem per topic with "; ", and a
// reason may itself hold "; ", so only a part that starts with a bare topic
// name followed by notSettledOn counts; Kafka topic names hold neither spaces
// nor ';'.
func UnsettledTopics(r Report) []string {
	seen := map[string]bool{}
	for _, pc := range r.Preconditions {
		if pc.OK || pc.Name != RsUnfenceCheckName {
			continue
		}
		for _, part := range strings.Split(pc.Detail, "; ") {
			if t, _, ok := strings.Cut(part, notSettledOn); ok && t != "" && !strings.ContainsAny(t, " ;") {
				seen[t] = true
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for t := range seen {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}
