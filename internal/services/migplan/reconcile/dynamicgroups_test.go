package reconcile

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDynamicGroupScopeWarnings(t *testing.T) {
	mirrors := []LinkMirror{
		{SourceTopic: "orders", MirrorTopic: "orders"},
		{SourceTopic: "renamed", MirrorTopic: "renamed-copy"},
	}
	t.Run("off-link and renamed-mirror commits warn", func(t *testing.T) {
		w := DynamicGroupScopeWarnings(mirrors, map[string][]string{
			"a": {"orders"}, "b": {"orders", "payments"}, "c": {"renamed"}, "d": nil,
		})
		require.Len(t, w, 1)
		assert.Contains(t, w[0], "b (payments)")
		assert.Contains(t, w[0], "c (renamed)")
		assert.False(t, strings.Contains(w[0], "a ("))
	})
	t.Run("all on the link is silent", func(t *testing.T) {
		assert.Nil(t, DynamicGroupScopeWarnings(mirrors, map[string][]string{"a": {"orders"}}))
	})
}

func TestDynamicGroupsSkipped_IsAdvisory(t *testing.T) {
	p := DynamicGroupsSkipped("boom")
	assert.True(t, p.OK)
	assert.True(t, p.Skipped)
	assert.Contains(t, p.Detail, "could not check consumer groups: boom")
}
