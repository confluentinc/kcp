package reconcile

import "fmt"

const (
	// RsUnfenceCheckName names CheckReadyToUnfence's per-topic check.
	RsUnfenceCheckName       = "every topic is settled writable on the cluster the unfenced route points at"
	rsUnfenceCopiesCheckName = "both copies of the link are readable"
)

// CheckReadyToUnfence decides whether the route may be unfenced onto side
// onto: every topic must be settled writable there and ACTIVE on the other
// side, and the link must carry no mirror outside topics. The state machine
// runs it on freshly gathered facts before every unfence, rollback or switch;
// a refusal or a read error keeps the fence.
func CheckReadyToUnfence(in ReversibleInput, onto Side, f ReversibleFacts, topics []string) Report {
	report := Report{}
	if onto != SideSource && onto != SideTarget {
		report.Preconditions = append(report.Preconditions, fail(RsUnfenceCheckName,
			fmt.Sprintf("internal error: the unfence side %q is neither source nor target", onto)))
		return report
	}
	var missing []string
	for _, s := range []Side{SideSource, SideTarget} {
		if !f.Link(s).Found {
			missing = append(missing, "the "+string(s)+" copy of the link "+in.LinkName+" was not found on "+in.ClusterLabel(s))
		}
	}
	report.Preconditions = append(report.Preconditions, failOrPass(rsUnfenceCopiesCheckName, missing))
	if len(missing) > 0 {
		return report
	}
	if len(topics) == 0 {
		report.Preconditions = append(report.Preconditions, fail(RsUnfenceCheckName,
			"no topics to check; kcp unfences only after checking every topic the run moved"))
		return report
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
		problems = append(problems, fmt.Sprintf("%s is not settled writable on %s (%s copy %s, %s copy %s): %s",
			t, ontoLabel, onto, rowText(w), other, rowText(m), why))
	}
	report.Preconditions = append(report.Preconditions,
		failOrPass(RsUnfenceCheckName, problems),
		checkSelectionCoversLink(topics, linkTopicSet(f)))
	return report
}
