package gateway

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
)

const (
	testPollInterval = 5 * time.Millisecond
	testWaitTimeout  = 400 * time.Millisecond
)

// staticProber answers every pod with the same configId.
func staticProber(configID string) podProber {
	return func(_ context.Context, e GatewayPodEndpoint) (ProbeResult, error) {
		return ProbeResult{Addr: e.Name, Outcome: ProbeApplied, ConfigID: configID}, nil
	}
}

// perPodProber answers each pod by name, defaulting to the old revision.
func perPodProber(byPod map[string]string, fallback string) podProber {
	return func(_ context.Context, e GatewayPodEndpoint) (ProbeResult, error) {
		id, ok := byPod[e.Name]
		if !ok {
			id = fallback
		}
		return ProbeResult{Addr: e.Name, Outcome: ProbeApplied, ConfigID: id}, nil
	}
}

func TestWaitForGatewayConfigID(t *testing.T) {
	const ns, gw, want = "confluent", "test-gateway", "kcp-new"

	t.Run("converges when every ready pod reports the wanted configId", func(t *testing.T) {
		cs := newFakeClientset(
			completeGatewayDeployment(gw, ns, 2),
			gatewayPodWithIP("gw-1", ns, gw, "uid-1", "10.0.1.1", true),
			gatewayPodWithIP("gw-2", ns, gw, "uid-2", "10.0.1.2", true),
		)

		err := waitForGatewayConfigID(context.Background(), cs, staticProber(want), ns, gw, ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: testWaitTimeout})
		require.NoError(t, err)
	})

	t.Run("waits while a pod still reports the previous configId", func(t *testing.T) {
		cs := newFakeClientset(
			completeGatewayDeployment(gw, ns, 2),
			gatewayPodWithIP("gw-1", ns, gw, "uid-1", "10.0.1.1", true),
			gatewayPodWithIP("gw-2", ns, gw, "uid-2", "10.0.1.2", true),
		)
		prober := perPodProber(map[string]string{"gw-1": want}, "kcp-old")

		err := waitForGatewayConfigID(context.Background(), cs, prober, ns, gw, ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: testWaitTimeout})
		require.Error(t, err, "one lagging pod must not be reported as converged")
	})

	t.Run("converges once a lagging pod catches up", func(t *testing.T) {
		cs := newFakeClientset(
			completeGatewayDeployment(gw, ns, 2),
			gatewayPodWithIP("gw-1", ns, gw, "uid-1", "10.0.1.1", true),
			gatewayPodWithIP("gw-2", ns, gw, "uid-2", "10.0.1.2", true),
		)

		var mu sync.Mutex
		calls := 0
		prober := func(_ context.Context, e GatewayPodEndpoint) (ProbeResult, error) {
			mu.Lock()
			defer mu.Unlock()
			calls++
			id := want
			// gw-2 lags for the first few rounds, then applies the revision.
			if e.Name == "gw-2" && calls < 6 {
				id = "kcp-old"
			}
			return ProbeResult{Outcome: ProbeApplied, ConfigID: id}, nil
		}

		err := waitForGatewayConfigID(context.Background(), cs, prober, ns, gw, ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: testWaitTimeout})
		require.NoError(t, err)
	})

	t.Run("an empty pod set never counts as success", func(t *testing.T) {
		// An all-of over zero pods is vacuously true; without an explicit guard
		// this would report a switchover as verified against no gateway at all.
		cs := newFakeClientset(completeGatewayDeployment(gw, ns, 2))

		err := waitForGatewayConfigID(context.Background(), cs, staticProber(want), ns, gw, ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: testWaitTimeout})
		require.Error(t, err)
	})

	t.Run("a pod set with no ready members never counts as success", func(t *testing.T) {
		cs := newFakeClientset(
			completeGatewayDeployment(gw, ns, 2),
			gatewayPodWithIP("gw-1", ns, gw, "uid-1", "10.0.1.1", false),
			gatewayPodWithIP("gw-2", ns, gw, "uid-2", "10.0.1.2", false),
		)

		err := waitForGatewayConfigID(context.Background(), cs, staticProber(want), ns, gw, ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: testWaitTimeout})
		require.Error(t, err)
	})

	t.Run("waits for the deployment rollout even when pods already report the id", func(t *testing.T) {
		// The roll case: surviving old pods may already carry the revision while
		// replacements are still coming up. Gating on the Deployment as well is
		// what makes one predicate cover both a hot-reload and a roll.
		cs := newFakeClientset(
			newGatewayDeployment(gw, ns, 2,
				withObservedGeneration(1),
				withReplicas(2),
				withUpdatedReplicas(1),
				withAvailableReplicas(1),
				withReadyReplicas(1),
			),
			gatewayPodWithIP("gw-1", ns, gw, "uid-1", "10.0.1.1", true),
		)

		err := waitForGatewayConfigID(context.Background(), cs, staticProber(want), ns, gw, ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: testWaitTimeout})
		require.Error(t, err, "an incomplete rollout must not be reported as converged")
	})

	t.Run("re-enumerates pods so a roll's replacements are seen", func(t *testing.T) {
		// Proves the pod set is read fresh each poll rather than snapshotted:
		// the original pod is replaced by a new one mid-wait.
		cs := newFakeClientset(
			completeGatewayDeployment(gw, ns, 1),
			gatewayPodWithIP("gw-old", ns, gw, "uid-old", "10.0.1.1", true),
		)
		prober := perPodProber(map[string]string{"gw-new": want}, "kcp-old")

		go func() {
			time.Sleep(40 * time.Millisecond)
			_ = cs.CoreV1().Pods(ns).Delete(context.Background(), "gw-old", metav1.DeleteOptions{})
			_, _ = cs.CoreV1().Pods(ns).Create(context.Background(),
				gatewayPodWithIP("gw-new", ns, gw, "uid-new", "10.0.1.9", true), metav1.CreateOptions{})
		}()

		err := waitForGatewayConfigID(context.Background(), cs, prober, ns, gw, ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: 2 * time.Second})
		require.NoError(t, err)
	})

	t.Run("a 404 from any pod fails fast rather than waiting", func(t *testing.T) {
		// The gateway image predates /config. That will never become a 200, so
		// waiting out the timeout only delays the real message.
		cs := newFakeClientset(
			completeGatewayDeployment(gw, ns, 1),
			gatewayPodWithIP("gw-1", ns, gw, "uid-1", "10.0.1.1", true),
		)
		prober := func(_ context.Context, _ GatewayPodEndpoint) (ProbeResult, error) {
			return ProbeResult{Outcome: ProbeEndpointAbsent}, nil
		}

		start := time.Now()
		err := waitForGatewayConfigID(context.Background(), cs, prober, ns, gw, ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: 10 * time.Second})
		require.Error(t, err)
		assert.Less(t, time.Since(start), 2*time.Second, "must not wait out the timeout")
		assert.Contains(t, err.Error(), "/config")
	})

	t.Run("a 404 from only some pods keeps waiting", func(t *testing.T) {
		// An image change is itself a rolling change, so mid-roll one pod can be
		// on an image that serves /config and another on one that does not.
		// Failing on the first 404 would abort a legitimate roll.
		cs := newFakeClientset(
			completeGatewayDeployment(gw, ns, 2),
			gatewayPodWithIP("gw-old", ns, gw, "uid-1", "10.0.1.1", true),
			gatewayPodWithIP("gw-new", ns, gw, "uid-2", "10.0.1.2", true),
		)
		prober := func(_ context.Context, e GatewayPodEndpoint) (ProbeResult, error) {
			if e.Name == "gw-old" {
				return ProbeResult{Outcome: ProbeEndpointAbsent}, nil
			}
			return ProbeResult{Outcome: ProbeApplied, ConfigID: want}, nil
		}

		err := waitForGatewayConfigID(context.Background(), cs, prober, ns, gw, ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: 50 * time.Millisecond})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "timed out", "a partial 404 must time out, not fail fast")
	})

	t.Run("a timeout is reported as a failure, not as still propagating", func(t *testing.T) {
		// A rejected CFK canary is indistinguishable from in-progress until the
		// deadline, so the message must not imply it may still succeed.
		cs := newFakeClientset(
			completeGatewayDeployment(gw, ns, 1),
			gatewayPodWithIP("gw-1", ns, gw, "uid-1", "10.0.1.1", true),
		)

		err := waitForGatewayConfigID(context.Background(), cs, staticProber("kcp-old"), ns, gw, ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: 50 * time.Millisecond})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "timed out")
	})

	t.Run("the timeout error reports counts, not pod names", func(t *testing.T) {
		cs := newFakeClientset(
			completeGatewayDeployment(gw, ns, 2),
			gatewayPodWithIP("gw-1", ns, gw, "uid-1", "10.0.1.1", true),
			gatewayPodWithIP("gw-2", ns, gw, "uid-2", "10.0.1.2", true),
		)

		err := waitForGatewayConfigID(context.Background(), cs, staticProber("kcp-old"), ns, gw, ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: 50 * time.Millisecond})
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "gw-1")
		assert.NotContains(t, err.Error(), "10.0.1.1")
	})

	t.Run("an unreachable pod keeps waiting rather than failing fast", func(t *testing.T) {
		// A pod that has just gone Ready can briefly refuse the connection. The
		// terminal reachability verdict belongs to the init-time capability probe,
		// not to a mid-migration wait that would flap on a transient.
		cs := newFakeClientset(
			completeGatewayDeployment(gw, ns, 1),
			gatewayPodWithIP("gw-1", ns, gw, "uid-1", "10.0.1.1", true),
		)
		probeCount := 0
		prober := func(_ context.Context, _ GatewayPodEndpoint) (ProbeResult, error) {
			probeCount++
			return ProbeResult{Outcome: ProbeUnreachable, Err: fmt.Errorf("connection refused")}, nil
		}

		err := waitForGatewayConfigID(context.Background(), cs, prober, ns, gw, ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: 50 * time.Millisecond})
		require.Error(t, err)
		assert.Greater(t, probeCount, 1, "must retry an unreachable pod")
	})

	t.Run("a cancelled context aborts", func(t *testing.T) {
		cs := newFakeClientset(
			completeGatewayDeployment(gw, ns, 1),
			gatewayPodWithIP("gw-1", ns, gw, "uid-1", "10.0.1.1", true),
		)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := waitForGatewayConfigID(ctx, cs, staticProber("kcp-old"), ns, gw, ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: 0})
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("a prober error aborts the wait", func(t *testing.T) {
		cs := newFakeClientset(
			completeGatewayDeployment(gw, ns, 1),
			gatewayPodWithIP("gw-1", ns, gw, "uid-1", "10.0.1.1", true),
		)
		prober := func(_ context.Context, _ GatewayPodEndpoint) (ProbeResult, error) {
			return ProbeResult{}, context.Canceled
		}

		err := waitForGatewayConfigID(context.Background(), cs, prober, ns, gw, ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: testWaitTimeout})
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("reports progress with monotonically increasing elapsed", func(t *testing.T) {
		cs := newFakeClientset(
			completeGatewayDeployment(gw, ns, 2),
			gatewayPodWithIP("gw-1", ns, gw, "uid-1", "10.0.1.1", true),
			gatewayPodWithIP("gw-2", ns, gw, "uid-2", "10.0.1.2", true),
		)
		prober := perPodProber(map[string]string{"gw-1": want}, "kcp-old")

		var got []ConfigWaitProgress
		_ = waitForGatewayConfigID(context.Background(), cs, prober, ns, gw, ConfigWaitOptions{
			ConfigID:         want,
			PollInterval:     testPollInterval,
			HotReloadTimeout: 60 * time.Millisecond,
			OnProgress: func(p ConfigWaitProgress) {
				got = append(got, p)
			},
		})

		require.NotEmpty(t, got)
		for i, p := range got {
			assert.Equal(t, want, p.Want)
			assert.Equal(t, 2, p.PodsReady)
			assert.Equal(t, 1, p.PodsAtWant)
			assert.False(t, p.Converged)
			if i > 0 {
				assert.GreaterOrEqual(t, p.Elapsed, got[i-1].Elapsed)
			}
		}
	})

	t.Run("reports a converged progress update on success", func(t *testing.T) {
		cs := newFakeClientset(
			completeGatewayDeployment(gw, ns, 1),
			gatewayPodWithIP("gw-1", ns, gw, "uid-1", "10.0.1.1", true),
		)

		var last ConfigWaitProgress
		err := waitForGatewayConfigID(context.Background(), cs, staticProber(want), ns, gw, ConfigWaitOptions{
			ConfigID:         want,
			PollInterval:     testPollInterval,
			HotReloadTimeout: testWaitTimeout,
			OnProgress:       func(p ConfigWaitProgress) { last = p },
		})
		require.NoError(t, err)

		assert.True(t, last.Converged)
		assert.True(t, last.RolloutComplete)
		assert.Equal(t, 1, last.PodsAtWant)
	})

	t.Run("rejects an empty wanted configId", func(t *testing.T) {
		// Waiting for "" would match a gateway that has never applied a revision
		// and pass immediately.
		cs := newFakeClientset(completeGatewayDeployment(gw, ns, 1))

		err := waitForGatewayConfigID(context.Background(), cs, staticProber(""), ns, gw, ConfigWaitOptions{ConfigID: "", PollInterval: testPollInterval, HotReloadTimeout: testWaitTimeout})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "configId")
	})
}

// terminatingGatewayPod is a gateway pod that has been asked to go away (its
// DeletionTimestamp is set) and is no longer Ready, but still exists and so
// still serves its open connections.
func terminatingGatewayPod(name, ns, gw, uid, ip string) *corev1.Pod {
	pod := gatewayPodWithIP(name, ns, gw, uid, ip, false)
	now := metav1.Now()
	pod.DeletionTimestamp = &now
	return pod
}

func TestWaitForGatewayConfigID_TerminatingPodBlocksConvergence(t *testing.T) {
	const ns, gw, want = "confluent", "test-gateway", "kcp-new"
	cs := newFakeClientset(
		completeGatewayDeployment(gw, ns, 1),
		gatewayPodWithIP("gw-new", ns, gw, "uid-new", "10.0.1.1", true),
		terminatingGatewayPod("gw-old", ns, gw, "uid-old", "10.0.1.2"),
	)

	err := waitForGatewayConfigID(context.Background(), cs, staticProber(want), ns, gw,
		ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: testWaitTimeout})
	require.Error(t, err, "a terminating pod still serves traffic and must block convergence")
	assert.Contains(t, err.Error(), "1 terminating")
}

func TestWaitForGatewayConfigID_ConvergesOnceTerminatingPodIsGone(t *testing.T) {
	const ns, gw, want = "confluent", "test-gateway", "kcp-new"
	cs := newFakeClientset(
		completeGatewayDeployment(gw, ns, 1),
		gatewayPodWithIP("gw-new", ns, gw, "uid-new", "10.0.1.1", true),
		terminatingGatewayPod("gw-old", ns, gw, "uid-old", "10.0.1.2"),
	)

	var once sync.Once
	err := waitForGatewayConfigID(context.Background(), cs, staticProber(want), ns, gw, ConfigWaitOptions{
		ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: testWaitTimeout,
		OnProgress: func(p ConfigWaitProgress) {
			if p.PodsTerminating > 0 {
				once.Do(func() {
					_ = cs.CoreV1().Pods(ns).Delete(context.Background(), "gw-old", metav1.DeleteOptions{})
				})
			}
		},
	})
	require.NoError(t, err)
}

func TestWaitForGatewayConfigID_NoRollConvergesImmediately(t *testing.T) {
	const ns, gw, want = "confluent", "test-gateway", "kcp-new"
	cs := newFakeClientset(
		completeGatewayDeployment(gw, ns, 2),
		gatewayPodWithIP("gw-1", ns, gw, "uid-1", "10.0.1.1", true),
		gatewayPodWithIP("gw-2", ns, gw, "uid-2", "10.0.1.2", true),
	)

	polls := 0
	err := waitForGatewayConfigID(context.Background(), cs, staticProber(want), ns, gw, ConfigWaitOptions{
		ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: testWaitTimeout,
		OnProgress: func(p ConfigWaitProgress) {
			polls++
			assert.Zero(t, p.PodsTerminating)
		},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, polls, "a gateway that is not rolling must converge on the first poll")
}

func TestWaitForGatewayConfigID_FailedPodDoesNotBlockConvergence(t *testing.T) {
	const ns, gw, want = "confluent", "test-gateway", "kcp-new"
	evicted := terminatingGatewayPod("gw-evicted", ns, gw, "uid-ev", "10.0.1.3")
	evicted.Status.Phase = corev1.PodFailed
	failedNoDeletion := gatewayPodWithIP("gw-failed", ns, gw, "uid-f", "10.0.1.4", false)
	failedNoDeletion.Status.Phase = corev1.PodFailed
	cs := newFakeClientset(
		completeGatewayDeployment(gw, ns, 1),
		gatewayPodWithIP("gw-new", ns, gw, "uid-new", "10.0.1.1", true),
		evicted,
		failedNoDeletion,
	)

	err := waitForGatewayConfigID(context.Background(), cs, staticProber(want), ns, gw,
		ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: testWaitTimeout})
	require.NoError(t, err, "a Failed pod serves nothing and must not block")
}

func TestWaitForGatewayConfigID_TerminatingRunningNotReadyPodBlocks(t *testing.T) {
	const ns, gw, want = "confluent", "test-gateway", "kcp-new"
	old := terminatingGatewayPod("gw-old", ns, gw, "uid-old", "10.0.1.2")
	old.Status.Phase = corev1.PodRunning // Running but no longer Ready
	cs := newFakeClientset(
		completeGatewayDeployment(gw, ns, 1),
		gatewayPodWithIP("gw-new", ns, gw, "uid-new", "10.0.1.1", true),
		old,
	)

	err := waitForGatewayConfigID(context.Background(), cs, staticProber(want), ns, gw,
		ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: testWaitTimeout})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "1 terminating")
}

// TestWaitForGatewayConfigID_OverdueTerminatingPodFailsFast: a terminating pod
// still listed well past its deletionTimestamp fails the wait at once instead of
// running out the generic hot-reload timeout.
func TestWaitForGatewayConfigID_OverdueTerminatingPodFailsFast(t *testing.T) {
	shortenOverdueMargin(t, 10*time.Millisecond)
	const ns, gw, want = "confluent", "test-gateway", "kcp-new"
	old := terminatingGatewayPod("gw-old", ns, gw, "uid-old", "10.0.1.2")
	old.Spec.NodeName = "node-b"
	past := metav1.NewTime(time.Now().Add(-time.Second))
	old.DeletionTimestamp = &past
	cs := newFakeClientset(
		completeGatewayDeployment(gw, ns, 1),
		gatewayPodWithIP("gw-new", ns, gw, "uid-new", "10.0.1.1", true),
		old,
	)

	// Safety net so a regression fails instead of hanging.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	err := waitForGatewayConfigID(ctx, cs, staticProber(want), ns, gw,
		ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: 5 * time.Second})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrReplacedPodOverdue))
	assert.Contains(t, err.Error(), "node-b")
	assert.Less(t, time.Since(start), time.Second)
}

// timeoutFetch builds a configFetcher keyed by pod name. A pod listed in
// hangCalls blocks until its request context ends for that many calls (-1:
// every call), then answers want. onFetch, when set, runs before each fetch.
type timeoutFetch struct {
	mu        sync.Mutex
	want      string
	hangCalls map[string]int
	calls     map[string]int
	onFetch   func(podName string)
}

func (f *timeoutFetch) fetch(ctx context.Context, podName string) (ProbeResult, error) {
	f.mu.Lock()
	f.calls[podName]++
	n := f.calls[podName]
	hang := f.hangCalls[podName]
	onFetch := f.onFetch
	f.mu.Unlock()
	if onFetch != nil {
		onFetch(podName)
	}
	if hang < 0 || n <= hang {
		<-ctx.Done()
		return ProbeResult{}, ctx.Err()
	}
	return ProbeResult{Addr: podName, Outcome: ProbeApplied, ConfigID: f.want}, nil
}

func (f *timeoutFetch) callCount(podName string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[podName]
}

func TestWaitForGatewayConfigID_ProbeTimeout(t *testing.T) {
	const ns, gw, want = "confluent", "test-gateway", "kcp-new"
	twoPods := func() kubernetes.Interface {
		return newFakeClientset(
			completeGatewayDeployment(gw, ns, 2),
			gatewayPodWithIP("gw-1", ns, gw, "uid-1", "10.0.1.1", true),
			gatewayPodWithIP("gw-2", ns, gw, "uid-2", "10.0.1.2", true),
		)
	}
	opts := ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: testWaitTimeout}

	t.Run("a single timed-out probe does not end the wait", func(t *testing.T) {
		f := &timeoutFetch{want: want, hangCalls: map[string]int{"gw-1": 1}, calls: map[string]int{}}
		err := waitForGatewayConfigID(context.Background(), twoPods(), newConfigProber(20*time.Millisecond, f.fetch), ns, gw, opts)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, f.callCount("gw-1"), 2, "the timed-out pod must be probed again")
	})

	t.Run("a pod that always times out still hits the wait deadline", func(t *testing.T) {
		f := &timeoutFetch{want: want, hangCalls: map[string]int{"gw-1": -1}, calls: map[string]int{}}
		err := waitForGatewayConfigID(context.Background(), twoPods(), newConfigProber(20*time.Millisecond, f.fetch), ns, gw, opts)
		require.Error(t, err)
		assert.False(t, errors.Is(err, context.DeadlineExceeded), "the wait's own deadline, not a probe's, must end it: %v", err)
		assert.Contains(t, err.Error(), "timed out after")
	})

	t.Run("hung pods cannot push the wait past its budget", func(t *testing.T) {
		// Three pods that never answer, each probe allowed 200ms, against a 300ms
		// budget. Probed one after another, a single pass would take 600ms: the
		// budget has to cut the pass short, not just be checked between passes.
		threePods := newFakeClientset(
			completeGatewayDeployment(gw, ns, 3),
			gatewayPodWithIP("gw-1", ns, gw, "uid-1", "10.0.1.1", true),
			gatewayPodWithIP("gw-2", ns, gw, "uid-2", "10.0.1.2", true),
			gatewayPodWithIP("gw-3", ns, gw, "uid-3", "10.0.1.3", true),
		)
		f := &timeoutFetch{want: want, hangCalls: map[string]int{"gw-1": -1, "gw-2": -1, "gw-3": -1}, calls: map[string]int{}}
		budget := 300 * time.Millisecond

		start := time.Now()
		err := waitForGatewayConfigID(context.Background(), threePods, newConfigProber(200*time.Millisecond, f.fetch), ns, gw,
			ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: budget})
		elapsed := time.Since(start)

		require.Error(t, err)
		assert.False(t, errors.Is(err, context.DeadlineExceeded), "the wait's own budget must end it, reported as a timeout: %v", err)
		assert.Contains(t, err.Error(), "timed out after")
		assert.Less(t, elapsed, budget+100*time.Millisecond, "a pass must not run on past the budget")
		// The pass was cut short, but the message still describes the cluster: all
		// three pods are Ready, none answered, and the Deployment is complete.
		assert.Contains(t, err.Error(), "0 of 3 ready pods report it")
		assert.Contains(t, err.Error(), "0 terminating")
		assert.Contains(t, err.Error(), "deployment rollout complete=true")
	})

	t.Run("the timeout message names the pod that did not answer", func(t *testing.T) {
		f := &timeoutFetch{want: want, hangCalls: map[string]int{"gw-1": -1}, calls: map[string]int{}}
		err := waitForGatewayConfigID(context.Background(), twoPods(), newConfigProber(20*time.Millisecond, f.fetch), ns, gw, opts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "gw-1", "the operator must be pointed at the pod that hung")
		assert.Contains(t, err.Error(), "did not answer")
		assert.NotContains(t, err.Error(), "gw-2", "a pod that answered is not the problem")
	})

	t.Run("parent cancelled mid-probe abandons the wait", func(t *testing.T) {
		parent, cancel := context.WithCancel(context.Background())
		defer cancel()
		f := &timeoutFetch{want: want, hangCalls: map[string]int{"gw-1": -1}, calls: map[string]int{},
			onFetch: func(pod string) {
				if pod == "gw-1" {
					cancel()
				}
			}}
		start := time.Now()
		err := waitForGatewayConfigID(parent, twoPods(), newConfigProber(time.Second, f.fetch), ns, gw, opts)
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Less(t, time.Since(start), testWaitTimeout)
	})
}

// withReadyPodSilentMargin shortens the silent-pod margin for one test.
func withReadyPodSilentMargin(t *testing.T, d time.Duration) {
	t.Helper()
	original := readyPodSilentMargin
	readyPodSilentMargin = d
	t.Cleanup(func() { readyPodSilentMargin = original })
}

// TestWaitForGatewayConfigID_SilentReadyPod: a Ready pod that does not answer
// GET /config for readyPodSilentMargin fails the wait, whatever the budget. A
// pod that answers, even with an old or no configId, never trips it.
func TestWaitForGatewayConfigID_SilentReadyPod(t *testing.T) {
	const ns, gw, want = "confluent", "test-gateway", "kcp-new"
	twoReadyPods := func(dep runtime.Object) kubernetes.Interface {
		return newFakeClientset(
			dep,
			gatewayPodWithIP("gw-1", ns, gw, "uid-1", "10.0.1.1", true),
			gatewayPodWithIP("gw-2", ns, gw, "uid-2", "10.0.1.2", true),
		)
	}
	// gw1Prober answers gw-2 with gw2ID and gw-1 with whatever gw1 returns.
	gw1Prober := func(gw2ID string, gw1 func() ProbeResult) podProber {
		var mu sync.Mutex
		return func(_ context.Context, e GatewayPodEndpoint) (ProbeResult, error) {
			if e.Name != "gw-1" {
				return ProbeResult{Addr: e.Name, Outcome: ProbeApplied, ConfigID: gw2ID}, nil
			}
			mu.Lock()
			defer mu.Unlock()
			r := gw1()
			r.Addr = e.Name
			return r, nil
		}
	}
	unreachable := ProbeResult{Outcome: ProbeUnreachable, Err: errors.New("proxy refused")}

	t.Run("roll mode with no deadline fails a pod silent past the margin", func(t *testing.T) {
		withReadyPodSilentMargin(t, 150*time.Millisecond)
		cs := twoReadyPods(newGatewayDeployment(gw, ns, 2, withObservedGeneration(2), withReplicas(2),
			withUpdatedReplicas(2), withAvailableReplicas(2), withReadyReplicas(2)))
		prober := gw1Prober(want, func() ProbeResult { return unreachable })

		start := time.Now()
		err := waitForGatewayConfigID(context.Background(), cs, prober, ns, gw, ConfigWaitOptions{
			ConfigID: want, PollInterval: testPollInterval,
			BaselineDeploymentGeneration: 1, RollTimeout: 0, HotReloadTimeout: 5 * time.Second,
		})
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrReadyPodSilent), "got: %v", err)
		assert.Contains(t, err.Error(), "gw-1")
		assert.Contains(t, err.Error(), "proxy refused")
		assert.NotContains(t, err.Error(), "gw-2", "a pod that answered is not the problem")
		assert.Less(t, time.Since(start), 2*time.Second)
	})

	t.Run("a pod silent for less than the margin then answering converges", func(t *testing.T) {
		withReadyPodSilentMargin(t, 5*time.Second)
		calls := 0
		prober := gw1Prober(want, func() ProbeResult {
			calls++
			if calls <= 3 {
				return unreachable
			}
			return ProbeResult{Outcome: ProbeApplied, ConfigID: want}
		})
		err := waitForGatewayConfigID(context.Background(), twoReadyPods(completeGatewayDeployment(gw, ns, 2)), prober, ns, gw,
			ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: 5 * time.Second})
		require.NoError(t, err)
	})

	t.Run("the clock restarts after an answer", func(t *testing.T) {
		// gw-1 is silent in stretches of ~90ms, each ended by one answer with an
		// old configId. Its total silence outlasts the 300ms margin but no single
		// stretch does, so only the budget may end the wait.
		withReadyPodSilentMargin(t, 300*time.Millisecond)
		lastAnswer := time.Now()
		prober := gw1Prober(want, func() ProbeResult {
			if time.Since(lastAnswer) < 90*time.Millisecond {
				return unreachable
			}
			lastAnswer = time.Now()
			return ProbeResult{Outcome: ProbeApplied, ConfigID: "kcp-old"}
		})
		err := waitForGatewayConfigID(context.Background(), twoReadyPods(completeGatewayDeployment(gw, ns, 2)), prober, ns, gw,
			ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: 700 * time.Millisecond})
		require.Error(t, err)
		assert.False(t, errors.Is(err, ErrReadyPodSilent), "an answer must restart the clock: %v", err)
		assert.Contains(t, err.Error(), "timed out after")
	})

	t.Run("an answering pod with an old configId never trips it", func(t *testing.T) {
		withReadyPodSilentMargin(t, 100*time.Millisecond)
		prober := gw1Prober(want, func() ProbeResult { return ProbeResult{Outcome: ProbeApplied, ConfigID: "kcp-old"} })
		err := waitForGatewayConfigID(context.Background(), twoReadyPods(completeGatewayDeployment(gw, ns, 2)), prober, ns, gw,
			ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: 400 * time.Millisecond})
		require.Error(t, err)
		assert.False(t, errors.Is(err, ErrReadyPodSilent), "got: %v", err)
		assert.Contains(t, err.Error(), "timed out after")
	})

	t.Run("a never-set pod never trips it", func(t *testing.T) {
		withReadyPodSilentMargin(t, 100*time.Millisecond)
		prober := gw1Prober(want, func() ProbeResult { return ProbeResult{Outcome: ProbeNeverSet} })
		err := waitForGatewayConfigID(context.Background(), twoReadyPods(completeGatewayDeployment(gw, ns, 2)), prober, ns, gw,
			ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: 400 * time.Millisecond})
		require.Error(t, err)
		assert.False(t, errors.Is(err, ErrReadyPodSilent), "got: %v", err)
		assert.Contains(t, err.Error(), "timed out after")
	})

	t.Run("a not-Ready pod is never probed or counted", func(t *testing.T) {
		// gw-1 is not Ready, so it is never probed; gw-2 keeps the wait running
		// past the margin by reporting an old configId.
		withReadyPodSilentMargin(t, 100*time.Millisecond)
		cs := newFakeClientset(
			completeGatewayDeployment(gw, ns, 2),
			gatewayPodWithIP("gw-1", ns, gw, "uid-1", "10.0.1.1", false),
			gatewayPodWithIP("gw-2", ns, gw, "uid-2", "10.0.1.2", true),
		)
		prober := gw1Prober("kcp-old", func() ProbeResult { return unreachable })
		err := waitForGatewayConfigID(context.Background(), cs, prober, ns, gw,
			ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: 400 * time.Millisecond})
		require.Error(t, err)
		assert.False(t, errors.Is(err, ErrReadyPodSilent), "got: %v", err)
		assert.Contains(t, err.Error(), "timed out after")
	})

	t.Run("a same-name replacement starts a fresh clock", func(t *testing.T) {
		const margin = 300 * time.Millisecond
		withReadyPodSilentMargin(t, margin)
		cs := twoReadyPods(completeGatewayDeployment(gw, ns, 2))
		var replacedAt atomic.Int64
		go func() {
			time.Sleep(margin / 2)
			ctx := context.Background()
			_ = cs.CoreV1().Pods(ns).Delete(ctx, "gw-1", metav1.DeleteOptions{})
			replacedAt.Store(time.Now().UnixNano())
			_, _ = cs.CoreV1().Pods(ns).Create(ctx, gatewayPodWithIP("gw-1", ns, gw, "uid-1b", "10.0.1.1", true), metav1.CreateOptions{})
		}()
		prober := gw1Prober(want, func() ProbeResult { return unreachable })
		err := waitForGatewayConfigID(context.Background(), cs, prober, ns, gw,
			ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: 5 * time.Second})
		end := time.Now()
		require.ErrorIs(t, err, ErrReadyPodSilent)
		// The replacement's clock starts when it first appears silent, so the
		// wait cannot end before a full margin has passed since the swap.
		assert.GreaterOrEqual(t, end.Sub(time.Unix(0, replacedAt.Load())), margin-20*time.Millisecond)
	})

	t.Run("a garbled answer counts as silent", func(t *testing.T) {
		withReadyPodSilentMargin(t, 150*time.Millisecond)
		prober := gw1Prober(want, func() ProbeResult {
			return ProbeResult{Outcome: ProbeUnexpected, Err: errors.New("invalid character 'x'")}
		})
		err := waitForGatewayConfigID(context.Background(), twoReadyPods(completeGatewayDeployment(gw, ns, 2)), prober, ns, gw,
			ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: 5 * time.Second})
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrReadyPodSilent), "got: %v", err)
		assert.Contains(t, err.Error(), "gw-1")
		assert.Contains(t, err.Error(), "invalid character")
	})

	t.Run("a cancelled parent context still returns the context error", func(t *testing.T) {
		withReadyPodSilentMargin(t, 150*time.Millisecond)
		parent, cancel := context.WithCancel(context.Background())
		defer cancel()
		start := time.Now()
		prober := func(ctx context.Context, e GatewayPodEndpoint) (ProbeResult, error) {
			if e.Name != "gw-1" {
				return ProbeResult{Addr: e.Name, Outcome: ProbeApplied, ConfigID: want}, nil
			}
			if time.Since(start) >= 50*time.Millisecond {
				cancel()
				return ProbeResult{}, ctx.Err()
			}
			return ProbeResult{Addr: e.Name, Outcome: ProbeUnreachable, Err: errors.New("proxy refused")}, nil
		}
		err := waitForGatewayConfigID(parent, twoReadyPods(completeGatewayDeployment(gw, ns, 2)), prober, ns, gw,
			ConfigWaitOptions{ConfigID: want, PollInterval: testPollInterval, HotReloadTimeout: 5 * time.Second})
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
		assert.False(t, errors.Is(err, ErrReadyPodSilent), "got: %v", err)
	})
}
