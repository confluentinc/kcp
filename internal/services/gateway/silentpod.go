package gateway

import (
	"errors"
	"fmt"
	"sort"
	"time"
)

// ErrReadyPodSilent is returned when a Ready gateway pod has not answered
// GET /config for ReadyPodSilentMargin. Waiting longer cannot help a wedged
// process. Same shape as ErrReplacedPodOverdue (overdue.go).
var ErrReadyPodSilent = errors.New("ready gateway pod is not answering")

// ReadyPodSilentMargin is how long a Ready pod may stay silent on GET /config
// before the wait fails. Five minutes is far beyond a normal Ready-to-serving
// blip and well beyond the 60s ReplacedPodOverdueMargin. A constant, so no
// other package can change it; tests shorten the unexported
// readyPodSilentMargin instead.
const ReadyPodSilentMargin = 5 * time.Minute

// readyPodSilentMargin is the margin silentPods.overdue applies. It starts at
// ReadyPodSilentMargin and exists only as a test seam.
var readyPodSilentMargin = ReadyPodSilentMargin

type silentEntry struct {
	uid       string
	firstSeen time.Time
	reason    error
}

// silentPods tracks, per Ready pod, since when it has been silent on /config.
// Not safe for concurrent use.
type silentPods struct {
	silent map[string]silentEntry
}

func newSilentPods() *silentPods {
	return &silentPods{silent: map[string]silentEntry{}}
}

// markSilent records a silent observation. The first-seen time is kept; the
// stored reason is replaced with the latest. A pod recreated under the same
// name has a different uid and starts a fresh clock.
func (s *silentPods) markSilent(pod, uid string, reason error, now time.Time) {
	e, ok := s.silent[pod]
	if !ok || e.uid != uid {
		e = silentEntry{uid: uid, firstSeen: now}
	}
	e.reason = reason
	s.silent[pod] = e
}

// markAnswered forgets a pod that answered, resetting its clock.
func (s *silentPods) markAnswered(pod string) {
	delete(s.silent, pod)
}

// keepOnly drops entries for pods that are not listed, not Ready, or listed
// under the same name with a different uid (a replacement).
func (s *silentPods) keepOnly(endpoints []GatewayPodEndpoint) {
	ready := map[string]string{}
	for _, ep := range endpoints {
		if ep.Ready {
			ready[ep.Name] = ep.UID
		}
	}
	for pod, e := range s.silent {
		if uid, ok := ready[pod]; !ok || uid != e.uid {
			delete(s.silent, pod)
		}
	}
}

// overdue returns the lexically first pod that has been silent for at least
// readyPodSilentMargin as of now.
func (s *silentPods) overdue(now time.Time) (pod string, silentFor time.Duration, reason error, ok bool) {
	names := make([]string, 0, len(s.silent))
	for name := range s.silent {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		e := s.silent[name]
		if d := now.Sub(e.firstSeen); d >= readyPodSilentMargin {
			return name, d, e.reason, true
		}
	}
	return "", 0, nil, false
}

// silentPodError builds the error for a silent Ready pod, wrapping
// ErrReadyPodSilent and naming the next step.
func silentPodError(namespace, pod string, silentFor time.Duration, reason error) error {
	return fmt.Errorf("%w: pod %s has not answered GET /config for %s (last: %v); if it is wedged, inspect it with kubectl -n %s logs %s or delete it with kubectl -n %s delete pod %s, otherwise check that kcp can reach it through the API server, then re-run kcp",
		ErrReadyPodSilent, pod, silentFor.Round(time.Second), reason, namespace, pod, namespace, pod)
}
