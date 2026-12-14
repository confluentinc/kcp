//go:build e2e

package routeconversion

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/confluentinc/kcp/integration-tests/e2ekit"
	"github.com/confluentinc/kcp/internal/client"
	"github.com/confluentinc/kcp/internal/types"
	"github.com/stretchr/testify/require"
)

// requireRefusedUnchanged asserts reconcile refused the run and it changed
// nothing: a non-zero exit with reconcile's refusal naming every want, no fence
// applied (so the refusal cannot have come from verify_fence after a fence went
// up and came down), the route exactly as before, and no seed offsets on the
// destination.
func (e *env) requireRefusedUnchanged(t *testing.T, ctx context.Context, out string, err error, routeBefore map[string]any, seeds []seed, want ...string) {
	t.Helper()
	require.Error(t, err, "a refused conversion must exit non-zero")
	require.Contains(t, out, "reconcile plan refused")
	require.NotContains(t, out, fenceAppliedLine, "a reconcile refusal must not apply the fence")
	for _, w := range want {
		require.Contains(t, out, w)
	}
	require.True(t, jsonEqual(routeBefore, e.liveRoute(t, ctx)), "a refusal must leave the route exactly as it was")
	e.requireNoDestOffsets(t, seeds, "a refused run")
}

// A link mirror that is still ACTIVE refuses the conversion. The mirror is
// promoted at the end so the next test's reset finds the link fully promoted
// and routes the new topic to the destination.
func TestRefusal_UnpromotedLinkTopic(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	seeds := e.seedGroups(t, e.defaultSeeds("unpromoted")...)
	// Unique per run: promotion is irreversible, so a re-run on the same
	// environment needs a topic that is not on the link yet.
	topic := fmt.Sprintf("%snew-%d", e.topicPrefix, time.Now().Unix())
	e.addMirror(t, ctx, topic)
	t.Cleanup(func() { e.promoteAll(t, context.Background()) })
	routeBefore := e.liveRoute(t, ctx)
	mani, _ := e.writeManifest(t, "refuse-unpromoted", minDetect)

	out, err := e.Execute(t, "kcp-run-1-refused.log", mani, nil, nil)
	e.requireRefusedUnchanged(t, ctx, out, err, routeBefore, seeds, topic+" cannot be converted", "ACTIVE, not promoted")
	t.Logf("\nRESULT: an ACTIVE link mirror refused the conversion and nothing changed.")
}

// A group with a commit on a topic that is not on the link refuses the
// conversion, naming the group and the topic.
func TestRefusal_GroupCommitsOutsideTheLink(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	seeds := e.seedGroups(t, e.defaultSeeds("outside")...)
	e.seedGroups(t, seed{group: "outside-orphan", offsets: offsets{e.orphanTopic: {0: {Offset: 0}}}})
	routeBefore := e.liveRoute(t, ctx)
	mani, _ := e.writeManifest(t, "refuse-outside", minDetect)

	out, err := e.Execute(t, "kcp-run-1-refused.log", mani, nil, nil)
	e.requireRefusedUnchanged(t, ctx, out, err, routeBefore, seeds,
		"outside-orphan ("+e.orphanTopic+")", "have committed offsets on topics that are not on the cluster link")
	t.Logf("\nRESULT: a group committing outside the link refused the conversion and nothing changed.")
}

// An in-scope source group with live members on the destination refuses the
// conversion (split brain).
func TestRefusal_GroupActiveOnTheDestination(t *testing.T) {
	refuseGroupActiveOnTheDestination(t, "active", types.ConsumerGroupTypeClassic)
}

// The same split brain with a KIP-848 (consumer protocol) group on the
// destination: kcp's listing must report it, and with an active state.
func TestRefusal_KIP848GroupActiveOnTheDestination(t *testing.T) {
	refuseGroupActiveOnTheDestination(t, "active848", types.ConsumerGroupTypeConsumer)
}

// refuseGroupActiveOnTheDestination starts one destination member of an
// in-scope group with the given group protocol, waits for the listing to show
// it Stable, and expects reconcile to refuse and change nothing.
func refuseGroupActiveOnTheDestination(t *testing.T, name, protocol string) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	seeds := e.seedGroups(t, e.defaultSeeds(name)...)
	group := seeds[1].group
	dir := e.WorkDir(t)
	c := e2ekit.StartConsumer(t, dir, e.destBootstrap, e2ekit.DestClientProps(t, e.saslUser, e.saslPassword, destTruststore, destTruststorePassword), protocol, group, e.topic(3), "dest", false)
	defer c.Stop(t)
	// A classic consumer forms a classic group; a consumer-protocol one a "consumer" group.
	e.waitListedGroup(t, destCluster, group, protocol, "Stable", 2*time.Minute)
	routeBefore := e.liveRoute(t, ctx)
	mani, _ := e.writeManifest(t, "refuse-"+name, minDetect)

	out, err := e.Execute(t, "kcp-run-1-refused.log", mani, nil, nil)
	// The live destination member commits its own offsets for seeds[1], so only
	// seeds[0] is checked for the absence of kcp's sync.
	e.requireRefusedUnchanged(t, ctx, out, err, routeBefore, seeds[:1],
		group+" (Stable) exist on the source and already have members on the destination")
	t.Logf("\nRESULT: an in-scope %s group live on the destination refused the conversion and nothing changed.", protocol)
}

// A destination member that joins an in-scope group during verify_fence's
// detection window (after reconcile's check and verify_fence's first check
// passed) is caught by the second check, on a fresh destination listing
// (decision 23): the run fails, the fence comes off, and nothing is synced.
func TestRefusal_GroupActiveOnTheDestinationDuringTheWindow(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	seeds := e.seedGroups(t, e.defaultSeeds("window")...)
	group := seeds[1].group
	// Long enough for the consumer's JVM to start and its group to stabilise
	// before the second check lists the destination.
	detect := 45 * time.Second
	mani, _ := e.writeManifest(t, "refuse-window", detect)
	c := e2ekit.PrepareConsumer(t, e.WorkDir(t), e.destBootstrap, e2ekit.DestClientProps(t, e.saslUser, e.saslPassword, destTruststore, destTruststorePassword), types.ConsumerGroupTypeClassic, group, e.topic(3), "dest")
	defer c.Stop(t)

	// The member starts when kcp announces its window, so verify_fence's
	// first check (before the window) cannot see it. onLine runs on the output
	// reader's goroutine, so it reports through a channel.
	var once sync.Once
	started := make(chan error, 1)
	watching := fmt.Sprintf(watchingLine, detect)
	onLine := func(line string) {
		if strings.Contains(line, watching) {
			once.Do(func() { started <- c.Start() })
		}
	}

	out, err := e.Execute(t, "kcp-run-1-fails.log", mani, nil, onLine)
	select {
	case serr := <-started:
		require.NoError(t, serr, "start the destination consumer")
	default:
		t.Fatalf("kcp never printed %q, so no destination member was started", watching)
	}
	require.Error(t, err, "a destination member joining during the window must fail the run")
	require.Contains(t, out, group+" (Stable) exist on the source and already have members on the destination")
	require.Contains(t, out, "Conversion check failed after the fence — attempting to remove the fence")
	require.Contains(t, out, gatewayUnfenced)
	e.requirePostTBM(t, ctx, "the fence must come off after the refusal")
	// As above, the destination member commits its own offsets for seeds[1].
	e.requireNoDestOffsets(t, seeds[:1], "a refused run")
	t.Logf("\nRESULT: a destination member joining during the window was caught, the fence came off, and nothing was synced.")
}

// A client committing straight to the source while the fence is up is caught
// by verify_fence's detection window: the run fails, the fence comes off, and
// nothing reaches the destination.
func TestRefusal_DirectCommitDuringTheWindow(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	seeds := e.seedGroups(t, e.defaultSeeds("direct")...)
	detect := 30 * time.Second
	mani, _ := e.writeManifest(t, "refuse-direct", detect)

	// The commit is made when kcp announces its window: after the first
	// snapshot, so the second one sees the change. onLine runs on the output
	// reader's goroutine, so it reports through a channel instead of failing
	// the test itself.
	var once sync.Once
	committed := make(chan error, 1)
	watching := fmt.Sprintf(watchingLine, detect)
	gc := e.groupClient(t, sourceCluster)
	onLine := func(line string) {
		if !strings.Contains(line, watching) {
			return
		}
		once.Do(func() {
			raw, err := e.Svc.GetGatewayYAML(ctx, e.Namespace, e.GatewayName)
			if err != nil {
				committed <- fmt.Errorf("read the gateway CR when the window opened: %w", err)
				return
			}
			if !HasConvertFence(FindRoute(raw, e.RouteName)) {
				committed <- fmt.Errorf("kcp's fence was not on the route when the window opened")
				return
			}
			committed <- gc.CommitGroupOffsets(ctx, seeds[1].group, offsets{e.topic(3): {0: client.CommittedOffset{Offset: 9}}})
		})
	}

	out, err := e.Execute(t, "kcp-run-1-fails.log", mani, nil, onLine)
	select {
	case cerr := <-committed:
		require.NoError(t, cerr, "the direct commit to the source")
	default:
		t.Fatalf("kcp never printed %q, so no direct commit was made", watching)
	}
	require.Error(t, err, "a direct commit during the window must fail the run")
	require.Contains(t, out, rogueCommitsError)
	require.Contains(t, out, rogueCommitsReason)
	require.Contains(t, out, gatewayUnfenced)
	e.requirePostTBM(t, ctx, "the fence must come off after the direct-commit failure")
	e.requireNoDestOffsets(t, seeds, "a failed run")
	t.Logf("\nRESULT: a direct commit during the window failed the run, the fence came off, and nothing was synced.")
}

// A refusal while kcp's fence is already up (left by an interrupted run) warns
// that the route still blocks every topic and leaves the fence; once the cause
// is fixed a re-run converts the route.
func TestRefusal_WithKcpFenceAlreadyUp(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reset(t, ctx)
	seeds := e.seedGroups(t, e.defaultSeeds("fenceup")...)
	orphan := e.seedGroups(t, seed{group: "fenceup-orphan", offsets: offsets{e.orphanTopic: {0: {Offset: 0}}}})
	security := e.liveRoute(t, ctx)["security"]
	e.fenceByHand(t, ctx)
	routeBefore := e.liveRoute(t, ctx)
	mani, id := e.writeManifest(t, "refuse-fenceup", minDetect)

	out, err := e.Execute(t, "kcp-run-1-refused.log", mani, nil, nil)
	e.requireRefusedUnchanged(t, ctx, out, err, routeBefore, seeds,
		fmt.Sprintf("route %q still carries kcp's conversion fence", e.RouteName), "blocking every topic",
		orphan[0].group+" ("+e.orphanTopic+")", "have committed offsets on topics that are not on the cluster link")
	e.requireFenced(t, ctx, "a refusal must keep kcp's fence")

	admin := e.admin(t, sourceCluster)
	require.NoError(t, admin.DeleteConsumerGroup(orphan[0].group), "delete the group committing outside the link")
	out, err = e.Execute(t, "kcp-run-2-rerun.log", mani, nil, nil)
	conversion.RequireCompleted(t, out, err, id)
	e.requireConvertedRoute(t, ctx, security)
	e.requireSynced(t, seeds)
	t.Logf("\nRESULT: the refusal kept kcp's fence and warned; with the cause removed, a re-run converted the route.")
}
