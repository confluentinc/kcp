package gateway

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func shortSilentMargin(t *testing.T) time.Duration {
	t.Helper()
	orig := readyPodSilentMargin
	readyPodSilentMargin = 10 * time.Second
	t.Cleanup(func() { readyPodSilentMargin = orig })
	return readyPodSilentMargin
}

func TestSilentPods_OverdueOnlyAfterTheMargin(t *testing.T) {
	margin := shortSilentMargin(t)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	boom := errors.New("boom")
	s := newSilentPods()
	s.markSilent("gw-1", "uid-1", boom, t0)

	if _, _, _, ok := s.overdue(t0.Add(margin - time.Nanosecond)); ok {
		t.Fatal("overdue just before the margin")
	}
	pod, silentFor, reason, ok := s.overdue(t0.Add(margin))
	if !ok || pod != "gw-1" || silentFor != margin || reason != boom {
		t.Fatalf("got pod=%q silentFor=%v reason=%v ok=%v", pod, silentFor, reason, ok)
	}
}

func TestSilentPods_FirstSeenTimeSurvivesLaterSilentObservations(t *testing.T) {
	margin := shortSilentMargin(t)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	first, second := errors.New("first"), errors.New("second")
	s := newSilentPods()
	s.markSilent("gw-1", "uid-1", first, t0)
	s.markSilent("gw-1", "uid-1", second, t0.Add(5*time.Second))

	_, silentFor, reason, ok := s.overdue(t0.Add(margin))
	if !ok || silentFor != margin || reason != second {
		t.Fatalf("got silentFor=%v reason=%v ok=%v", silentFor, reason, ok)
	}
}

func TestSilentPods_AnswerResetsTheClock(t *testing.T) {
	margin := shortSilentMargin(t)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := newSilentPods()
	s.markSilent("gw-1", "uid-1", errors.New("x"), t0)
	s.markAnswered("gw-1")
	s.markSilent("gw-1", "uid-1", errors.New("x"), t0.Add(margin-time.Second))

	if _, _, _, ok := s.overdue(t0.Add(margin)); ok {
		t.Fatal("overdue despite the clock being reset by an answer")
	}
}

func TestSilentPods_KeepOnlyDropsPodsThatLeftOrAreNotReady(t *testing.T) {
	margin := shortSilentMargin(t)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := newSilentPods()
	for _, p := range []string{"gw-1", "gw-2", "gw-3"} {
		s.markSilent(p, "uid-1", errors.New("x"), t0)
	}
	s.keepOnly([]GatewayPodEndpoint{{Name: "gw-1", UID: "uid-1", Ready: true}, {Name: "gw-2", UID: "uid-1", Ready: false}})

	if len(s.silent) != 1 {
		t.Fatalf("want 1 entry, got %d", len(s.silent))
	}
	pod, _, _, ok := s.overdue(t0.Add(margin))
	if !ok || pod != "gw-1" {
		t.Fatalf("want gw-1 overdue, got %q ok=%v", pod, ok)
	}
}

func TestSilentPods_NamesTheLexicallyFirstOverduePod(t *testing.T) {
	margin := shortSilentMargin(t)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := newSilentPods()
	s.markSilent("gw-2", "uid-1", errors.New("x"), t0)
	s.markSilent("gw-1", "uid-1", errors.New("x"), t0)

	pod, _, _, ok := s.overdue(t0.Add(margin))
	if !ok || pod != "gw-1" {
		t.Fatalf("want gw-1, got %q ok=%v", pod, ok)
	}
}

func TestSilentPodError_NamesThePodTheDurationTheReasonAndTheNextStep(t *testing.T) {
	err := silentPodError("ns1", "gw-1", 5*time.Minute+300*time.Millisecond, errors.New("connection refused"))
	if !errors.Is(err, ErrReadyPodSilent) {
		t.Fatalf("not ErrReadyPodSilent: %v", err)
	}
	for _, want := range []string{
		"gw-1", "5m0s", "connection refused",
		"kubectl -n ns1 logs gw-1", "kubectl -n ns1 delete pod gw-1", "re-run kcp",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message %q missing %q", err.Error(), want)
		}
	}
}

func TestSilentPods_ASameNameReplacementStartsAFreshClock(t *testing.T) {
	margin := shortSilentMargin(t)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := newSilentPods()
	s.markSilent("gw-1", "uid-old", errors.New("x"), t0)
	// The pod is deleted and recreated under the same name; the replacement is
	// silent too, almost a full margin later.
	s.markSilent("gw-1", "uid-new", errors.New("x"), t0.Add(margin-time.Second))
	if _, _, _, ok := s.overdue(t0.Add(margin)); ok {
		t.Fatal("a replacement must not inherit the old pod's silence")
	}
	if _, d, _, ok := s.overdue(t0.Add(2*margin - time.Second)); !ok || d != margin {
		t.Fatalf("the replacement's own clock should run out: ok=%v silentFor=%v", ok, d)
	}
}

func TestSilentPods_KeepOnlyDropsASameNamePodWithANewUID(t *testing.T) {
	shortSilentMargin(t)
	s := newSilentPods()
	s.markSilent("gw-1", "uid-old", errors.New("x"), time.Now())
	s.markSilent("gw-2", "uid-2", errors.New("x"), time.Now())
	s.keepOnly([]GatewayPodEndpoint{
		{Name: "gw-1", UID: "uid-new", Ready: true},
		{Name: "gw-2", UID: "uid-2", Ready: true},
	})
	if _, ok := s.silent["gw-1"]; ok {
		t.Error("gw-1 was replaced; its entry must be dropped")
	}
	if _, ok := s.silent["gw-2"]; !ok {
		t.Error("gw-2 is unchanged; its entry must stay")
	}
}
