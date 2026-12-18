package s2d

import (
	"context"
	"strings"
	"testing"

	"github.com/confluentinc/kcp/internal/services/groupoffsets"
	"github.com/confluentinc/kcp/internal/tracing/tracingtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
)

// R20: verify_fence and sync_offsets carry the shared spans under s2d.* names.
func TestTracing_S2D_VerifyAndSyncInnerSpans(t *testing.T) {
	rec := tracingtest.Install(t)
	run := newGroupSyncRun(&patchRecorder{}, cleanWorld())
	require.NoError(t, run.orch.Execute(context.Background(), destinationResult(t)))

	spans := tracingtest.Spans(rec)
	verify := tracingtest.Find(t, spans, "step.verify_fence")
	assert.Equal(t, []string{
		"s2d.gather_facts",
		"groupoffsets.list_groups", "groupoffsets.snapshot",
		"s2d.check_link_scope",
		"groupoffsets.detect_rogue_commits",
		"groupoffsets.list_groups", "s2d.check_split_brain",
	}, tracingtest.Names(tracingtest.Children(spans, verify)))
	sync := tracingtest.Find(t, spans, "step.sync_offsets")
	assert.Equal(t, []string{"groupoffsets.destination_hwm", "groupoffsets.apply"},
		tracingtest.Names(tracingtest.Children(spans, sync)))

	scope := tracingtest.Find(t, spans, "s2d.check_link_scope")
	inScope, ok := tracingtest.Attr(scope, "kcp.groups.in_scope")
	require.True(t, ok)
	assert.Equal(t, int64(1), inScope.AsInt64(), "cleanWorld seeds one group, orders-app")
	assert.Empty(t, tracingtest.FindAll(spans, "d2s.check_link_scope"))
	tracingtest.AssertNoValues(t, spans, "orders-app", "orders", "migration-route", "source-domain", "destination-domain")
}

// A group committing off the link after the fence ends s2d.check_link_scope with an error.
func TestTracing_S2D_OffLinkRefusalEndsTheScopeSpanWithError(t *testing.T) {
	rec := tracingtest.Install(t)
	w := cleanWorld()
	w.src.listings = [][]string{{"orders-app", "audit-app"}}
	w.src.rounds[0]["audit-app"] = groupoffsets.Offsets{"audit": {0: {Offset: 1}}}

	_, err := verify(t, w)
	require.ErrorIs(t, err, ErrVerifyRefused)

	s := tracingtest.Find(t, tracingtest.Spans(rec), "s2d.check_link_scope")
	assert.Equal(t, codes.Error, s.Status().Code)
	assert.True(t, strings.HasPrefix(s.Status().Description, ErrVerifyRefused.Error()+":\n"),
		"the span's status names the refusal: %q", s.Status().Description)
}

// A refused fence re-check ends s2d.gather_facts with an error.
func TestTracing_S2D_RemovedFenceEndsTheGatherSpanWithError(t *testing.T) {
	rec := tracingtest.Install(t)
	w := cleanWorld()
	delete(w.facts.Gateway.Route.Raw, "fence")

	_, err := verify(t, w)
	require.ErrorIs(t, err, ErrVerifyRefused)

	s := tracingtest.Find(t, tracingtest.Spans(rec), "s2d.gather_facts")
	assert.Equal(t, codes.Error, s.Status().Code)
}
