package reconcile

import "fmt"

const (
	// RsUnfenceCheckName names CheckSettled's and CheckReadyToUnfence's per-topic check.
	RsUnfenceCheckName = "every topic is settled writable on the cluster the unfenced route points at"
	// RsMirrorsActiveCheckName names CheckMirrorsActive's per-topic check.
	RsMirrorsActiveCheckName = "every topic is an ACTIVE mirror on the other cluster"
	rsUnfenceCopiesCheckName = "both copies of the link exist"
)

// CheckSettled decides whether every topic in topics is writable on side onto
// and read-only on the other side (PENDING_MIRROR or ACTIVE), and returns the
// topics that are not. Unlike CheckReadyToUnfence it says nothing about mirrors
// on the link outside topics, so it can judge one batch of a reversal while
// later batches are still mirrors.
func CheckSettled(in ReversibleInput, onto Side, f ReversibleFacts, topics []string) (Report, []string) {
	report, unsettled, _ := checkTopicsOn(in, onto, f, topics, RsUnfenceCheckName, false)
	return report, unsettled
}

// CheckReadyToUnfence decides whether the route may be unfenced onto side
// onto: every topic must be writable there and read-only on the other side
// (PENDING_MIRROR or ACTIVE), and the link must carry no mirror outside topics.
// The state machine runs it on freshly gathered facts before every unfence,
// rollback or switch; a refusal or a read error keeps the fence. It does not
// wait for the other side to become ACTIVE: that only decides whether the link
// can reverse the topic back, not where clients can write, and
// CheckMirrorsActive confirms it once clients are unfenced.
func CheckReadyToUnfence(in ReversibleInput, onto Side, f ReversibleFacts, topics []string) Report {
	report, _, checkedTopics := checkTopicsOn(in, onto, f, topics, RsUnfenceCheckName, false)
	if checkedTopics {
		report.Preconditions = append(report.Preconditions, checkSelectionCoversLink(topics, linkTopicSet(f)))
	}
	return report
}

// CheckMirrorsActive decides whether every topic in topics is writable on side
// onto and an ACTIVE mirror on the other side, so the link can reverse it back,
// and returns the topics that are not.
func CheckMirrorsActive(in ReversibleInput, onto Side, f ReversibleFacts, topics []string) (Report, []string) {
	report, unsettled, _ := checkTopicsOn(in, onto, f, topics, RsMirrorsActiveCheckName, true)
	return report, unsettled
}

// checkTopicsOn places every topic in topics toward onto and refuses each that
// is not reversed onto it; a writable topic whose other side is still
// PENDING_MIRROR passes unless needActive. It also reports whether it got as far
// as the per-topic check: CheckReadyToUnfence runs its coverage check only then.
func checkTopicsOn(in ReversibleInput, onto Side, f ReversibleFacts, topics []string, checkName string, needActive bool) (Report, []string, bool) {
	report := Report{}
	if onto != SideSource && onto != SideTarget {
		report.Preconditions = append(report.Preconditions, fail(checkName,
			fmt.Sprintf("internal error: the unfence side %q is neither source nor target", onto)))
		return report, nil, false
	}
	var missing []string
	for _, s := range []Side{SideSource, SideTarget} {
		if !f.Link(s).Found {
			missing = append(missing, "the "+string(s)+" copy of the link "+in.LinkName+" was not found on "+in.ClusterLabel(s))
		}
	}
	report.Preconditions = append(report.Preconditions, failOrPass(rsUnfenceCopiesCheckName, missing))
	if len(missing) > 0 {
		return report, nil, false
	}
	if len(topics) == 0 {
		report.Preconditions = append(report.Preconditions, fail(checkName,
			"no topics to check; kcp unfences only after checking every topic the run moved"))
		return report, nil, false
	}

	other := onto.Other()
	ontoLabel, otherLabel := in.ClusterLabel(onto), in.ClusterLabel(other)
	onOnto, onOther := toSet(f.Topics(onto)), toSet(f.Topics(other))
	var problems, unsettled []string
	for _, t := range topics {
		_, tOnOnto := onOnto[t]
		_, tOnOther := onOther[t]
		w, m := f.Link(onto).Rows[t], f.Link(other).Rows[t]
		p, reason := placeRow(w, m, tOnOnto, tOnOther, ontoLabel, otherLabel)
		var why string
		switch p {
		case placeReversed:
			continue
		case placeWritable:
			if !needActive {
				continue
			}
			why = "it is writable there, but the link has not made it an ACTIVE mirror on " + otherLabel + " yet"
		case placeReversing:
			why = "its reversal onto that cluster has not finished"
		case placeReversible:
			why = "it is writable on " + otherLabel
		default:
			// placeRow words its reasons for the planner, where the other side
			// is the mirror side; a reversal away from onto reads as a planner
			// instruction there, so name it from the gate's side instead.
			if away, _ := placeRow(m, w, tOnOther, tOnOnto, otherLabel, ontoLabel); away == placeReversing || away == placeWritable {
				why = "it is reversing toward " + otherLabel
			} else {
				why = "it " + reason
			}
		}
		unsettled = append(unsettled, t)
		subject := "is not settled writable on " + ontoLabel
		if needActive {
			subject = "is not confirmed as mirrored back from " + ontoLabel
		}
		problems = append(problems, fmt.Sprintf("%s %s (%s copy %s, %s copy %s): %s",
			t, subject, onto, rowText(w), other, rowText(m), why))
	}
	report.Preconditions = append(report.Preconditions, failOrPass(checkName, problems))
	return report, unsettled, true
}
