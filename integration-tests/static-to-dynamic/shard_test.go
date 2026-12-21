//go:build !e2e

// Not in the e2e binary: these tests need shard.sh beside them, which the
// runner pod does not have. make test-go runs them.

package statictodynamic

import (
	"fmt"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// runShard sources shard.sh in bash and runs script with stdin, returning
// stdout, stderr and whether it succeeded.
func runShard(t *testing.T, script, stdin string) (string, string, bool) {
	t.Helper()
	cmd := exec.Command("bash", "-c", "set -euo pipefail; . ./shard.sh; "+script)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr, "bash did not run: %v", err)
	}
	return stdout.String(), stderr.String(), err == nil
}

func pick(t *testing.T, index, count int, names []string) []string {
	t.Helper()
	out, stderr, ok := runShard(t, fmt.Sprintf("shard_pick %d %d", index, count), strings.Join(names, "\n")+"\n")
	require.True(t, ok, "shard_pick %d %d failed: %s", index, count, stderr)
	return strings.Fields(out)
}

func testNames(n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("TestCase%02d", i)
	}
	return names
}

func TestShardPick_EveryTestInExactlyOneShard(t *testing.T) {
	names := testNames(40)
	// Shuffled input: the shards must not depend on the listing order.
	input := append([]string{}, names[20:]...)
	input = append(input, names[:20]...)

	seen := map[string]int{}
	var sizes []int
	for i := 1; i <= 3; i++ {
		got := pick(t, i, 3, input)
		sizes = append(sizes, len(got))
		for _, name := range got {
			seen[name]++
		}
	}
	require.Equal(t, []int{14, 13, 13}, sizes, "an even split")
	require.Len(t, seen, len(names), "no test dropped")
	for name, n := range seen {
		require.Equal(t, 1, n, "%s ran in %d shards", name, n)
	}
}

func TestShardPick_SameShardsEveryRun(t *testing.T) {
	names := testNames(10)
	reversed := append([]string{}, names...)
	sort.Sort(sort.Reverse(sort.StringSlice(reversed)))
	require.Equal(t, pick(t, 2, 3, names), pick(t, 2, 3, reversed))
}

func TestShardPick_CountOneIsEveryTest(t *testing.T) {
	names := testNames(7)
	require.Equal(t, names, pick(t, 1, 1, names))
}

func TestShardPick_IgnoresNonTestLines(t *testing.T) {
	got := pick(t, 1, 1, []string{"TestA", "BenchmarkB", "ExampleC", "", "ok  pkg 0.1s", "TestA"})
	require.Equal(t, []string{"TestA"}, got)
}

func TestShardPick_FailsOnAnEmptyList(t *testing.T) {
	_, stderr, ok := runShard(t, "shard_pick 1 3", "")
	require.False(t, ok)
	require.Contains(t, stderr, "listed no tests")
}

func TestShardPick_FailsWhenAShardGetsNoTests(t *testing.T) {
	_, stderr, ok := runShard(t, "shard_pick 3 3", "TestA\nTestB\n")
	require.False(t, ok)
	require.Contains(t, stderr, "shard 3 of 3 got no tests")
}

func TestShardValidate(t *testing.T) {
	for _, tc := range []struct {
		index, count string
		ok           bool
	}{
		{"", "", true},
		{"1", "1", true},
		{"1", "3", true},
		{"3", "3", true},
		{"0", "3", false},
		{"4", "3", false},
		{"1", "0", false},
		{"1", "", false},
		{"", "3", false},
		{"x", "3", false},
		{"1", "-3", false},
	} {
		_, stderr, ok := runShard(t, fmt.Sprintf("shard_validate '%s' '%s'", tc.index, tc.count), "")
		require.Equal(t, tc.ok, ok, "shard_validate %q %q: %s", tc.index, tc.count, stderr)
		if !tc.ok {
			require.Contains(t, stderr, "FATAL")
		}
	}
}

func TestShardRegex_MatchesExactlyThePickedTests(t *testing.T) {
	out, stderr, ok := runShard(t, "shard_regex", "TestA\nTestB_C\n")
	require.True(t, ok, stderr)
	pattern := strings.TrimSpace(out)
	require.Equal(t, "^(TestA|TestB_C)$", pattern)
	re := regexp.MustCompile(pattern)
	require.True(t, re.MatchString("TestA"))
	require.True(t, re.MatchString("TestB_C"))
	require.False(t, re.MatchString("TestAB"))
	require.False(t, re.MatchString("TestB"))
}
