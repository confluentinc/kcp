package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/confluentinc/kcp/internal/tracing"
)

// podRef identifies a pod in a trace without naming it (span attributes never
// carry pod names): a short hash of its UID, stable for the pod's life and new
// for any replacement.
func podRef(uid string) string {
	sum := sha256.Sum256([]byte(uid))
	return hex.EncodeToString(sum[:4])
}

// podRefs is the sorted podRefs of pods, for comparing pod sets across a wait.
func podRefs(pods []corev1.Pod) []string {
	refs := make([]string, 0, len(pods))
	for i := range pods {
		refs = append(refs, podRef(string(pods[i].UID)))
	}
	slices.Sort(refs)
	return refs
}

const (
	// configProbeRequestTimeout bounds a single GET /config call. Short, because
	// it is retried every poll and a pod that is slow to answer is indistinguishable
	// from one that is not answering.
	configProbeRequestTimeout = 5 * time.Second

	// DefaultHotReloadTimeout is the budget for a hot-reload to reach every pod.
	//
	// It is a ceiling, not a wait: WaitForGatewayConfigID returns the moment every
	// pod reports the new configId, so this is only ever spent on failure. Measured
	// convergence is ~4-6s locally and ~14s on EKS, so 90s is deliberately generous
	// — a timeout here is terminal, and waiting longer costs far less than failing a
	// switchover that was about to succeed. Lowering it buys nothing on the happy
	// path and only makes that false failure more likely.
	DefaultHotReloadTimeout = 90 * time.Second
)

// ConfigWaitProgress reports the state of a per-pod configId wait.
type ConfigWaitProgress struct {
	// Want is the configId being waited for.
	Want string

	// PodsTotal is every gateway pod with an IP, ready or not.
	PodsTotal int

	// PodsReady is how many of those are Ready, and therefore probed.
	PodsReady int

	// PodsAtWant is how many ready pods report Want.
	PodsAtWant int

	// PodsTerminating is how many gateway pods have a DeletionTimestamp. A
	// terminating pod is no longer Ready but still serves its open
	// connections, so none may remain before the wait can report convergence.
	PodsTerminating int

	// RolloutComplete is the backing Deployment's rollout state.
	RolloutComplete bool

	// Mechanism is what the cluster has been observed doing so far, which
	// selects the budget and the wording. It can change from
	// MechanismNoRollObserved to MechanismPodRoll mid-wait, never back.
	Mechanism RolloutMechanism

	Elapsed   time.Duration
	Converged bool
}

// podProber reads one gateway pod's config endpoint. Injected so the wait logic
// is testable without standing up an HTTP server per pod.
type podProber func(ctx context.Context, endpoint GatewayPodEndpoint) (ProbeResult, error)

// ConfigWaitOptions parameterises a per-pod configId wait.
//
// The two budgets exist because the same verification covers both mechanisms but
// they take wildly different amounts of time. A hot-reload converges in seconds,
// so a short, always-bounded budget is right and a timeout is a real failure. A
// roll has to pull images and pass readiness probes, and the user already has a
// knob for how long they will tolerate that.
type ConfigWaitOptions struct {
	// ConfigID is the revision every Ready pod must report.
	ConfigID string

	// Port serves GET /config. 0 selects DefaultGatewayConfigPort.
	Port int

	// BaselineDeploymentGeneration is the backing Deployment's
	// metadata.generation from immediately before the apply. A generation past
	// it means CFK chose to replace the pods, which switches the wait to
	// RollTimeout. 0 means it could not be read; the wait then stays on the
	// bounded HotReloadTimeout rather than widening to the roll budget. Widening
	// on an unknown baseline is the direction that hangs forever on a gateway
	// whose config watcher never started (RollTimeout is usually unbounded) —
	// precisely the failure this budget exists to surface — so an unreadable
	// baseline is capped, at the known cost of failing a real rollout that
	// exceeds HotReloadTimeout. See the switch site in WaitForGatewayConfigID
	// for the full rationale, and note this is deliberately the opposite of how
	// observeRolloutMechanism treats an unknown baseline.
	BaselineDeploymentGeneration int64

	PollInterval time.Duration

	// HotReloadTimeout bounds the wait for as long as no roll has been observed.
	// 0 selects DefaultHotReloadTimeout; it is deliberately never unbounded,
	// because a hot-reload moves no Kubernetes signal that could be waited on
	// instead.
	HotReloadTimeout time.Duration

	// RollTimeout replaces HotReloadTimeout the moment a roll is observed. 0
	// means no deadline, matching --rollout-timeout's default: the operator
	// drives a rollout to completion. Ctrl-C ends kcp with the gateway as it is
	// (fenced, if the fence was applied) and a re-run continues from there. A
	// replaced pod overdue past its deletion deadline by ReplacedPodOverdueMargin
	// fails the wait whatever this timeout, and so does a Ready pod that has not
	// answered GET /config for ReadyPodSilentMargin.
	RollTimeout time.Duration

	OnProgress func(ConfigWaitProgress)
}

// WaitForGatewayConfigID blocks until every Ready gateway pod reports
// opts.ConfigID, or fails.
func (s *K8sService) WaitForGatewayConfigID(ctx context.Context, namespace, gatewayName string, opts ConfigWaitOptions) error {
	clientset, err := s.clientset()
	if err != nil {
		return err
	}

	pods := clientset.CoreV1().Pods(namespace)
	probe := k8sConfigProber(pods, opts.Port, configProbeRequestTimeout)

	return waitForGatewayConfigID(ctx, clientset, probe, namespace, gatewayName, opts)
}

// waitForGatewayConfigID is the inner orchestration used by
// WaitForGatewayConfigID. Split from the method so unit tests can inject a fake
// clientset and a stub prober.
//
// This is the mechanism-agnostic verification the whole design rests on. The
// predicate is:
//
//	the Deployment's rollout is complete
//	AND at least one pod is Ready
//	AND every Ready pod reports the wanted configId
//	AND no pod is terminating
//
// It holds for a hot-reload and for a pod roll alike, so kcp never has to
// predict which one CFK chose. A hot-reload has the running gateway apply the
// new config file in place; a roll starts replacements from that same file. In
// both cases the file carries the wanted configId, and in both cases the
// Deployment ends up rollout-complete — immediately for a hot-reload, eventually
// for a roll.
//
// Each clause is load-bearing:
//
//   - Deployment rollout: absorbs the pod-set churn of a roll, where surviving
//     old pods may already report the wanted id while replacements are still
//     coming up. Without it, a roll could be declared converged halfway through.
//   - at least one Ready pod: an all-of over an empty set is vacuously true, so
//     without this an empty or entirely unready pod set would read as success.
//   - fresh enumeration every poll: a snapshot taken before the apply goes stale
//     the moment a roll replaces a pod.
//
// The budget adapts as the mechanism reveals itself. The wait starts on the
// hot-reload budget and switches to the roll budget the moment the Deployment's
// generation moves past the pre-apply baseline. That check is free: the loop
// already reads the Deployment every poll for the rollout clause.
//
// Doing it inside the loop rather than deciding up front matters twice over.
// Deciding up front would mean paying the roll-confirmation window before the
// first probe, adding ~10s to a hot-reload that converges in ~2s. And a roll is
// not always apparent immediately — CFK can write the Deployment a moment after
// it writes the CR status — so a wait that committed to the short budget at the
// start could still time out mid-rollout, with traffic already fenced.
func waitForGatewayConfigID(ctx context.Context, clientset kubernetes.Interface, probe podProber, namespace, gatewayName string, opts ConfigWaitOptions) (err error) {
	want := opts.ConfigID
	if want == "" {
		return fmt.Errorf("cannot wait for an empty gateway configId: a gateway that has never applied a revision reports none, and would match immediately")
	}

	hotReloadTimeout := opts.HotReloadTimeout
	if hotReloadTimeout <= 0 {
		hotReloadTimeout = DefaultHotReloadTimeout
	}

	// terminatingWait times the part of the wait spent only on terminating pods:
	// every other condition holds and the pods still draining are what is left.
	// Absent from a trace when nothing was draining.
	var terminatingWait phaseSpan
	defer func() { terminatingWait.leave(err) }()

	start := time.Now()
	mechanism := MechanismNoRollObserved

	// budgetExpired reports whether the wait has run past whichever budget the
	// currently-observed mechanism selects.
	budgetExpired := func() bool {
		if mechanism == MechanismPodRoll {
			if opts.RollTimeout <= 0 {
				return false
			}
			return time.Since(start) >= opts.RollTimeout
		}
		return time.Since(start) >= hotReloadTimeout
	}

	// budgetDeadline is when the currently-observed mechanism's budget ends, and
	// false when that budget is unbounded (a roll with no RollTimeout).
	budgetDeadline := func() (time.Time, bool) {
		if mechanism == MechanismPodRoll {
			if opts.RollTimeout <= 0 {
				return time.Time{}, false
			}
			return start.Add(opts.RollTimeout), true
		}
		return start.Add(hotReloadTimeout), true
	}

	// Retained for the timeout message, which reports counts rather than pod
	// identities.
	var lastProgress ConfigWaitProgress

	// lastUnanswered names the pod that did not yield a configId on the most
	// recent pass, and why. The timeout message carries it: without it, a hung pod
	// reads the same as a change CFK rejected.
	var lastUnanswered string

	// silent tracks how long each Ready pod has gone without answering GET
	// /config. A pod silent for readyPodSilentMargin fails the wait whatever the
	// budget: on a roll with no RollTimeout it would otherwise wait forever.
	silent := newSilentPods()

	// The pod set as first and last seen, and when each pod first reported want,
	// go on the caller's span: the same pods at both ends is the proof that the
	// change was applied in place rather than by replacing pods.
	waitSpan := trace.SpanFromContext(ctx)
	var startPods, endPods []string
	reportedWant := map[string]bool{}
	pass := 0
	defer func() {
		waitSpan.SetAttributes(
			attribute.Int("kcp.gateway.config_wait.passes", pass),
			attribute.String("kcp.gateway.config_wait.mechanism", string(mechanism)),
			attribute.StringSlice("kcp.gateway.pods.at_start", startPods),
			attribute.StringSlice("kcp.gateway.pods.at_end", endPods),
			attribute.Bool("kcp.gateway.pods.unchanged", slices.Equal(startPods, endPods)),
		)
	}()

poll:
	for !budgetExpired() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		pass++

		gatewayPods, err := listGatewayPods(ctx, clientset, namespace, gatewayName)
		if err != nil {
			return err
		}
		endPods = podRefs(gatewayPods)
		if startPods == nil {
			startPods = endPods
		}

		// A terminating pod still listed well past its deletion deadline will
		// not leave on its own (e.g. its node is gone), so the terminating
		// clause below could never clear. Fail whatever the timeout. Every
		// gateway pod counts, including ones with no IP.
		if pod, by := overduePod(gatewayPods, func(*corev1.Pod) bool { return true }, time.Now()); pod != nil {
			slog.Warn("terminating gateway pod is overdue", "pod", pod.Name, "node", overdueNode(pod), "overdueBy", by.Round(time.Second))
			return overdueError(namespace, pod, by)
		}
		endpoints := podsToEndpoints(gatewayPods)
		// A pod that left, or is no longer Ready, restarts its clock if it comes back.
		silent.keepOnly(endpoints)

		dep, err := resolveGatewayDeployment(ctx, clientset, namespace, gatewayName)
		if err != nil {
			return err
		}
		rolloutComplete := deploymentRolloutComplete(dep)

		// A known baseline is required to widen the budget, which is the opposite
		// of how observeRolloutMechanism treats an unknown one — deliberately.
		// There, an unknown baseline routes to the convergence wait, which is the
		// cautious choice because the alternative is declaring there is nothing to
		// wait for. Here the roll budget is usually unbounded, so accepting an
		// unknown baseline as evidence of a roll would silently convert this into
		// a wait with no deadline — and hanging forever is precisely the outcome
		// on a gateway whose config watcher never started, which is the failure
		// this budget exists to surface. A live Deployment's generation is never
		// 0, so this only excludes the case where the pre-apply read failed.
		if mechanism == MechanismNoRollObserved &&
			opts.BaselineDeploymentGeneration > 0 &&
			dep.Generation > opts.BaselineDeploymentGeneration {
			mechanism = MechanismPodRoll
			slog.Debug("gateway deployment generation advanced during the config wait; switching to the rollout budget",
				"gateway", gatewayName, "baselineGeneration", opts.BaselineDeploymentGeneration,
				"generation", dep.Generation, "rollTimeout", opts.RollTimeout)
		}

		// Counted over every endpoint before any probe runs, so a pass the budget
		// cuts short still reports the cluster as it is, not as far as it got.
		readyCount := 0
		terminatingCount := 0
		for _, endpoint := range endpoints {
			if endpoint.Terminating {
				terminatingCount++
			}
			if endpoint.Ready {
				readyCount++
			}
		}
		atWant := 0
		absentCount := 0
		unanswered := ""

		// progress is this pass's observations as they stand now.
		progress := func(converged bool) ConfigWaitProgress {
			return ConfigWaitProgress{
				Want:            want,
				PodsTotal:       len(endpoints),
				PodsReady:       readyCount,
				PodsAtWant:      atWant,
				PodsTerminating: terminatingCount,
				RolloutComplete: rolloutComplete,
				Mechanism:       mechanism,
				Elapsed:         time.Since(start),
				Converged:       converged,
			}
		}

		for _, endpoint := range endpoints {
			// Not-ready pods are not probed: a pod still starting has nothing
			// meaningful to report, and requiring it would deadlock a roll.
			if !endpoint.Ready {
				continue
			}

			// Probes run one after another and each may hang for the full
			// request timeout, so a pass can outlast the budget. Cap each probe at
			// what is left of it.
			probeCtx, cancelProbe := ctx, context.CancelFunc(func() {})
			if deadline, bounded := budgetDeadline(); bounded {
				probeCtx, cancelProbe = context.WithDeadline(ctx, deadline)
			}
			result, err := probe(probeCtx, endpoint)
			// Read before cancelProbe, which ends probeCtx whatever happened.
			budgetEnded := probeCtx.Err() != nil
			cancelProbe()
			if err != nil {
				// Only the budget ended, mid-probe, with the caller's context still
				// live: report it as the timeout it is. A per-request timeout comes
				// back as ProbeUnreachable (probeVerdict) and the wait keeps polling.
				if ctx.Err() == nil && budgetEnded {
					lastUnanswered = fmt.Sprintf("%s did not answer GET %s before the wait ended", endpoint.Name, GatewayConfigEndpointPath)
					lastProgress = progress(false)
					break poll
				}
				// Anything else abandons the wait: the caller's own context ended, or
				// the prober failed outright.
				return fmt.Errorf("failed to probe the gateway config endpoint: %w", err)
			}

			switch result.Outcome {
			case ProbeEndpointAbsent:
				// Counted rather than failed on immediately. A 404 from *every*
				// pod means the image does not serve /config and no amount of
				// waiting will change that. A 404 from only some pods means a
				// mixed-image roll is in progress — an image change is itself a
				// rolling change — and the pods still coming up may well serve it.
				absentCount++
				silent.markAnswered(endpoint.Name)
				slog.Debug("gateway pod does not serve the config endpoint", "pod", endpoint.Name, "addr", result.Addr)
			case ProbeApplied:
				// Any answer, even an old configId, shows the process is serving
				// /config, so it restarts the silent clock.
				silent.markAnswered(endpoint.Name)
				if result.ConfigID == want {
					atWant++
					if !reportedWant[endpoint.UID] {
						reportedWant[endpoint.UID] = true
						waitSpan.AddEvent("gateway pod reports the configId", trace.WithAttributes(
							append(probeAttrs(result),
								attribute.String("kcp.gateway.pod", podRef(endpoint.UID)),
								attribute.Int64("kcp.gateway.config_wait.elapsed_ms", time.Since(start).Milliseconds()),
								attribute.Int("kcp.gateway.config_wait.pass", pass))...))
					}
				} else {
					slog.Debug("gateway pod still reports a previous configId", "pod", endpoint.Name, "addr", result.Addr, "got", result.ConfigID, "want", want)
				}
			case ProbeNeverSet:
				silent.markAnswered(endpoint.Name)
				slog.Debug("gateway pod reports no applied configId yet", "pod", endpoint.Name, "addr", result.Addr)
			case ProbeUnreachable, ProbeUnexpected:
				// Kept non-terminal on purpose. A pod that has just gone Ready can
				// briefly refuse the connection; the terminal reachability verdict
				// belongs to the init-time capability probe, not to a
				// mid-migration wait that would flap on a transient.
				slog.Debug("gateway config endpoint probe did not yield a configId", "pod", endpoint.Name, "outcome", result.Outcome, "error", result.Err)
				unanswered = fmt.Sprintf("%s did not answer GET %s: %v", endpoint.Name, GatewayConfigEndpointPath, result.Err)
				// Non-terminal per probe, but not forever: silentPods bounds it.
				reason := result.Err
				if reason == nil {
					reason = fmt.Errorf("probe outcome %s", result.Outcome)
				}
				silent.markSilent(endpoint.Name, endpoint.UID, reason, time.Now())
			default:
				silent.markAnswered(endpoint.Name)
			}
		}
		lastUnanswered = unanswered

		if pod, d, reason, ok := silent.overdue(time.Now()); ok {
			slog.Warn("ready gateway pod is not answering", "pod", pod, "silentFor", d.Round(time.Second), "reason", reason)
			return silentPodError(namespace, pod, d, reason)
		}

		// Unanimous 404: the image does not serve /config, so this will never
		// succeed and waiting out the timeout only delays the real cause.
		if readyCount > 0 && absentCount == readyCount {
			return fmt.Errorf("no gateway pod serves %s (HTTP 404 from all %d ready pods); the gateway image predates 1.3.0, so a configId cannot be verified per pod", GatewayConfigEndpointPath, readyCount)
		}

		// A terminating pod is usually already not Ready, so the clauses above skip
		// it, yet it still serves its open connections with the old config until
		// it is gone. Trivially true when nothing is rolling.
		converged := rolloutComplete && readyCount > 0 && atWant == readyCount && terminatingCount == 0
		if rolloutComplete && readyCount > 0 && atWant == readyCount && terminatingCount > 0 {
			terminatingWait.enter(ctx, "gateway.wait_terminating_pods", attribute.Int("kcp.gateway.pods.terminating_at_start", terminatingCount))
		}

		lastProgress = progress(converged)
		if opts.OnProgress != nil {
			opts.OnProgress(lastProgress)
		}
		waitSpan.AddEvent("config poll", trace.WithAttributes(
			attribute.Int("kcp.gateway.config_wait.pass", pass),
			attribute.Int("kcp.gateway.pods.total", len(endpoints)),
			attribute.Int("kcp.gateway.pods.ready", readyCount),
			attribute.Int("kcp.gateway.pods.at_want", atWant),
			attribute.Int("kcp.gateway.pods.terminating", terminatingCount),
			attribute.Bool("kcp.gateway.deployment.rollout_complete", rolloutComplete),
			attribute.Int64("kcp.gateway.deployment.generation", dep.Generation),
			attribute.String("kcp.gateway.config_wait.mechanism", string(mechanism)),
			attribute.Bool("kcp.gateway.config_wait.converged", converged)))

		if converged {
			slog.Debug("all ready gateway pods report the applied configId",
				"gateway", gatewayName, "pods", readyCount, "mechanism", mechanism, "elapsed", time.Since(start))
			return nil
		}

		if err := tracing.Wait(ctx, "config_poll_interval", opts.PollInterval); err != nil {
			return err
		}
	}

	// The time actually spent, not the configured budget: a probe hanging at the
	// end of a pass is cut at the budget, but the wait may still have started late.
	spent := time.Since(start).Round(100 * time.Millisecond)
	unansweredNote := ""
	if lastUnanswered != "" {
		unansweredNote = "; " + lastUnanswered
	}
	return fmt.Errorf("timed out after %s waiting for the gateway to apply the configId on every pod: %d of %d ready pods report it, %d terminating, deployment rollout complete=%t, observed mechanism=%s%s. Treat this as a failure rather than as still propagating — a change rejected by CFK's canary is indistinguishable from one still in flight until the deadline",
		spent, lastProgress.PodsAtWant, lastProgress.PodsReady, lastProgress.PodsTerminating, lastProgress.RolloutComplete, mechanism, unansweredNote)
}
