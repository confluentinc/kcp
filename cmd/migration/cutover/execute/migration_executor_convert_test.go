package execute

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/manifest"
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/gateway/gatewaytest"
	"github.com/confluentinc/kcp/internal/services/groupoffsets"
	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/services/migration/d2s"
	"github.com/confluentinc/kcp/internal/types"
	"github.com/fatih/color"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// This file exercises the conversion branch of `execute` the way migration_executor_dynamic_test.go
// exercises the dynamic one: runConvertBranch is driven directly with a hand-built *migplan.Result (a real
// migplan.Reconcile cannot succeed in this process), the gateway is stubbed through executorDependencies,
// and the conversion's two clusters are a fake world behind executorDependencies.convert.

// convertFixture is the canonical manifest declared as a route conversion: a dynamicToStaticConversion
// section in place of the staticMigration one (no topicGroup).
func convertFixture(t *testing.T) fixture {
	return convertFixtureWith(t, "")
}

// The extra YAML is appended to the dynamicToStaticConversion section.
func convertFixtureWith(t *testing.T, extra string) fixture {
	return newFixture(t, func(doc string) string {
		old := "  staticMigration:\n    route:\n      name: migration-route\n      targetStreamingDomain: confluent-cloud\n    topicGroup:\n      - topicPatterns:\n          - '.*'\n"
		require.Contains(t, doc, old)
		return strings.Replace(doc, old, "  dynamicToStaticConversion:\n    route:\n      name: migration-route\n      targetStreamingDomain: confluent-cloud\n"+extra, 1)
	})
}

// convertPlanResult is what a live migplan.Reconcile returns for a convertible route over
// dynamicRouteGatewayYAML, which coordinates on the source, so groups move.
func convertPlanResult() *migplan.Result {
	return &migplan.Result{
		Route:             "migration-route",
		Mode:              "convert-to-static",
		GroupsMove:        true,
		GatewayYAML:       dynamicRouteGatewayYAML,
		FenceYAML:         dynamicRollbackFenceYAML + "  fencing:\n    - topicPatterns: [\".*\"]\n      blocked: true\n",
		SwitchoverYAML:    "route:\n  name: migration-route\n  endpoint: kafka-gw.example.com:9092\n  streamingDomain:\n    name: confluent-cloud\n    bootstrapServerId: sasl-plain\n",
		RollbackFenceYAML: dynamicRollbackFenceYAML,
		RollbackAllowed:   true,
	}
}

// convertWorld is a conversion's two clusters, faked: one promoted link topic (orders, routed to the
// destination), the given source groups each committed at orders[0]=5 in both snapshots, and an empty
// destination with room for it. It records what reaches it.
type convertWorld struct {
	mu            sync.Mutex
	facts         *migplan.ConvertFacts
	groups        []string
	waits         []time.Duration
	fetcherBuilds int
	commits       map[string]groupoffsets.Offsets
}

func newConvertWorld(groups ...string) *convertWorld {
	rules := map[string]any{
		"routing": map[string]any{
			"coordination": map[string]any{"group": "source"},
			"default":      "source",
			"conditions":   []any{map[string]any{"topics": []any{"orders"}, "streamingDomain": "confluent-cloud"}},
		},
		"fencing": []any{map[string]any{"topicPatterns": []any{".*"}, "blocked": true}},
	}
	return &convertWorld{
		groups: groups,
		facts: &migplan.ConvertFacts{
			Gateway: &reconcile.GatewayConfig{Route: &reconcile.RouteConfig{
				Name: "migration-route", Mode: "dynamic", BoundDomains: []string{"source", "confluent-cloud"}, Rules: rules,
			}},
			SourceTopics: []string{"orders"},
			TargetTopics: []string{"orders"},
			Link: &migplan.LinkStatus{LinkMirrors: []reconcile.LinkMirror{
				{SourceTopic: "orders", MirrorTopic: "orders", State: reconcile.MirrorStopped, Status: "STOPPED"},
			}},
			SourceCanDescribeGroups: true,
			TargetCanDescribeGroups: true,
			SourceCanDescribeTopics: true,
			TargetCanDescribeTopics: true,
			TargetCanCommitOffsets:  true,
			Partitions:              reconcile.PartitionCounts{Source: map[string]int{"orders": 1}, Target: map[string]int{"orders": 1}},
		},
	}
}

// CommittedOffsets is the source fetcher (groupoffsets.GroupOffsetFetcher).
func (w *convertWorld) CommittedOffsets(context.Context, string) (groupoffsets.Offsets, error) {
	return groupoffsets.Offsets{"orders": {0: {Offset: 5}}}, nil
}

// CommitGroupOffsets is the destination committer (groupoffsets.GroupCommitter).
func (w *convertWorld) CommitGroupOffsets(_ context.Context, group string, offsets groupoffsets.Offsets) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.commits == nil {
		w.commits = map[string]groupoffsets.Offsets{}
	}
	w.commits[group] = offsets
	return nil
}

// GetMany is the destination high-water-mark sweep (offset.Provider).
func (w *convertWorld) GetMany(context.Context, []string) (map[string]map[int32]int64, error) {
	return map[string]map[int32]int64{"orders": {0: 10}}, nil
}

// services is executorDependencies.convert over this world.
func (w *convertWorld) services(g *manifest.GatewayMigration, _ *gateway.K8sService) (convertServices, error) {
	in, err := migplan.BuildReconcileInput(g)
	if err != nil {
		return convertServices{}, err
	}
	return convertServices{
		deps: d2s.Dependencies{
			Input:  in,
			Gather: func(context.Context) (*migplan.ConvertFacts, error) { return w.facts, nil },
			SourceGroups: func(context.Context) ([]string, error) {
				return append([]string(nil), w.groups...), nil
			},
			DestinationGroups: func(context.Context) ([]types.ConsumerGroupListing, error) { return nil, nil },
			Fetchers: func() (groupoffsets.GroupOffsetFetcher, func(), error) {
				w.mu.Lock()
				w.fetcherBuilds++
				w.mu.Unlock()
				return w, nil, nil
			},
			Wait: func(_ context.Context, d time.Duration) error {
				w.mu.Lock()
				w.waits = append(w.waits, d)
				w.mu.Unlock()
				return nil
			},
			DestinationTopics: func(context.Context) ([]string, error) { return []string{"orders"}, nil },
			HighWaterMarks:    w,
			Committers:        func() (groupoffsets.GroupCommitter, func(), error) { return w, nil, nil },
		},
		close: func() error { return nil },
	}, nil
}

// patchRecordingGateway is stubGateway recording each route patch's Field.
type patchRecordingGateway struct {
	*gatewaytest.Fake
	mu     sync.Mutex
	fields []string
}

func newPatchRecordingGateway() *patchRecordingGateway {
	r := &patchRecordingGateway{Fake: stubGateway()}
	r.PatchRouteGenFn = func(_ context.Context, _, _ string, rp gateway.RoutePatch, _ string, _ int64) (gateway.PatchResult, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.fields = append(r.fields, rp.Field)
		return gateway.PatchResult{}, nil
	}
	return r
}

func (r *patchRecordingGateway) patched() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.fields...)
}

func convertDeps(gw gateway.TransitionClient, w *convertWorld) executorDependencies {
	d := stubDeps(gw, nil)
	d.convert = w.services
	return d
}

// runConvertBranchFor drives runConvertBranch for f's manifest with convertPlanResult standing in for the live
// reconcile. editGateway, when set, edits the loaded manifest first (the stand-in for a flag override).
func runConvertBranchFor(t *testing.T, f fixture, editGateway func(*manifest.GatewayMigration), deps executorDependencies) (string, error) {
	t.Helper()
	color.NoColor = true
	g := loadGateway(t, f.manifestPath)
	if editGateway != nil {
		editGateway(g)
	}
	config := buildFreshMigrationConfig(g, "msk-prod-to-cc-batch-1")
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	err := runConvertBranch(cmd, g, &config, convertPlanResult(), deps)
	return out.String(), err
}

func TestConvertFixture_IsAConversionManifest(t *testing.T) {
	g := loadGateway(t, convertFixture(t).manifestPath)
	assert.Equal(t, manifest.MigrationTypeDynamicToStatic, g.Spec.MigrationType())
	assert.Nil(t, g.Spec.StaticMigration)
	assert.Nil(t, g.Spec.DynamicMigration)
}

func TestExecute_ConvertMode_RunsToCompletionOnStubbedServices(t *testing.T) {
	w := newConvertWorld("orders-app")
	gw := newPatchRecordingGateway()

	out, err := runConvertBranchFor(t, convertFixture(t), nil, convertDeps(gw, w))

	require.NoError(t, err)
	assert.Contains(t, out, "Route conversion completed: msk-prod-to-cc-batch-1")
	assert.Equal(t, map[string]groupoffsets.Offsets{"orders-app": {"orders": {0: {Offset: 5}}}}, w.commits)
	assert.Equal(t, []string{"rules", ""}, gw.patched(), "the fence (a rules patch), then the switch (a whole-route replace)")
}

// The conversion's reporter prints to os.Stdout, so the console lines are read off it.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	defer func() { os.Stdout = orig }()
	fn()
	require.NoError(t, w.Close())
	return <-done
}

// An omitted or explicit 0s commits window runs the conversion end to end without the check.
func TestExecute_ConvertMode_ADisabledCommitsWindowSkipsTheCheckEndToEnd(t *testing.T) {
	const window = "detectUnroutedCommitsDuration"
	cases := []struct {
		name    string
		extra   string
		written bool
	}{
		{"omitted", "", false},
		{"explicit 0s", "    policies:\n      " + window + ": 0s\n", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := convertFixtureWith(t, tc.extra)
			raw, err := os.ReadFile(f.manifestPath)
			require.NoError(t, err)
			assert.Equal(t, tc.written, strings.Contains(string(raw), window), "the manifest's window must match the case")
			w := newConvertWorld("orders-app")
			gw := newPatchRecordingGateway()
			var out string

			console := captureStdout(t, func() {
				out, err = runConvertBranchFor(t, f, nil, convertDeps(gw, w))
			})

			require.NoError(t, err)
			assert.Contains(t, out, "Route conversion completed: msk-prod-to-cc-batch-1")
			assert.Contains(t, console, "Detection disabled (spec.dynamicToStaticConversion.policies.detectUnroutedCommitsDuration=0)")
			assert.NotContains(t, console, "Watching committed offsets")
			assert.NotContains(t, console, "no direct commits detected")
			assert.Empty(t, w.waits, "no detection window is waited")
			assert.Equal(t, []string{"rules", ""}, gw.patched(), "the fence, then the switch")
			assert.Equal(t, map[string]groupoffsets.Offsets{"orders-app": {"orders": {0: {Offset: 5}}}}, w.commits,
				"every seeded offset reaches the destination from snapshot 1")
		})
	}
}

func TestExecute_ConvertMode_PoliciesReachTheStateMachine(t *testing.T) {
	groups := []string{"g1", "g2", "g3", "g4"}
	t.Run("manifest values", func(t *testing.T) {
		w := newConvertWorld(groups...)
		edit := func(g *manifest.GatewayMigration) {
			g.Spec.DynamicToStaticConversion.Policies.DetectUnroutedCommitsDuration = 45 * time.Second
			g.Spec.DynamicToStaticConversion.Policies.OffsetSyncConcurrency = 3
		}

		_, err := runConvertBranchFor(t, convertFixture(t), edit, convertDeps(newPatchRecordingGateway(), w))

		require.NoError(t, err)
		assert.Equal(t, []time.Duration{45 * time.Second}, w.waits, "detectUnroutedCommitsDuration is the wait between the snapshots")
		assert.Equal(t, 6, w.fetcherBuilds, "three workers for each of the two snapshots")
	})
	t.Run("built-in defaults", func(t *testing.T) {
		w := newConvertWorld(groups...)

		_, err := runConvertBranchFor(t, convertFixture(t), nil, convertDeps(newPatchRecordingGateway(), w))

		require.NoError(t, err)
		assert.Empty(t, w.waits, "an unset detectUnroutedCommitsDuration skips the check")
		assert.Equal(t, 4, w.fetcherBuilds, "the default 8 workers, capped at the 4 groups, for the one snapshot")
	})
}

// --gateway-config-port, applied through the command's own override path,
// reaches the convert capability probe (DetectCapability) through the
// gateway.WithConfigPort option the convert executor builds its actions with.
func TestExecute_ConvertMode_GatewayConfigPortOverrideReachesConvertCapabilityProbe(t *testing.T) {
	cmd := NewMigrationExecuteCmd()
	require.NoError(t, cmd.Flags().Parse([]string{"--migration-yaml", "x", "--gateway-config-port", "9999"}))
	override := func(g *manifest.GatewayMigration) { require.NoError(t, applyPolicyOverrides(cmd, g)) }
	rec := newPortRecordingGateway()

	_, err := runConvertBranchFor(t, convertFixture(t), override, convertDeps(rec, newConvertWorld("orders-app")))

	require.NoError(t, err)
	assert.Equal(t, 9999, rec.port(), "--gateway-config-port must reach the convert capability probe")
}

func TestExecute_ConvertMode_AVerifyRefusalRemovesTheFenceAndFails(t *testing.T) {
	w := newConvertWorld("orders-app")
	w.facts.TargetCanCommitOffsets = false
	gw := newPatchRecordingGateway()

	out, err := runConvertBranchFor(t, convertFixture(t), nil, convertDeps(gw, w))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to execute route conversion")
	assert.Contains(t, err.Error(), "destination credential can write consumer-group offsets")
	assert.Contains(t, out, "[FAIL] destination credential can write consumer-group offsets", "the refusal is rendered to the command's output")
	assert.NotContains(t, out, "Route conversion completed")
	assert.Equal(t, []string{"rules", "rules"}, gw.patched(), "the fence, then the rollback")
	assert.Empty(t, w.commits)
}

func TestBuildConvertServices_RefusesATopicMigrationManifest(t *testing.T) {
	g := loadGateway(t, newFixture(t, nil).manifestPath)

	_, err := buildConvertServices(g, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a route conversion")
}

// TestExecute_ConvertMode_AServicesBuildFailureNamesTheConversionServices — building the conversion's
// services is more than a connection (the reconcile input, the gather, the fetchers), so its failure is
// worded as that, not as a cluster connection failure.
func TestExecute_ConvertMode_AServicesBuildFailureNamesTheConversionServices(t *testing.T) {
	deps := stubDeps(newPatchRecordingGateway(), nil)
	deps.convert = func(*manifest.GatewayMigration, *gateway.K8sService) (convertServices, error) {
		return convertServices{}, errors.New("boom")
	}

	_, err := runConvertBranchFor(t, convertFixture(t), nil, deps)

	require.Error(t, err)
	assert.Equal(t, "failed to build route-conversion services: boom", err.Error())
}
