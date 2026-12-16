//go:build e2e

// Package e2ekit is the harness the live gateway e2e suites (route-conversion,
// reversible-static) share: running the in-pod kcp binary with the killpoint
// seams, per-test reports, the gateway CR, consumer groups and the Kafka CLI
// clients. It is e2e-tagged and not a _test.go package so both suites can
// import it.
package e2ekit

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/confluentinc/kcp/internal/services/migration/killpoint"
	"github.com/stretchr/testify/require"
)

// EnvOr is the environment variable key, or fallback when it is unset or empty.
func EnvOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// Seam is one or more test-only switches (killpoint) set on a single kcp run.
type Seam struct {
	Env    []string // NAME=value, one per switch
	Effect string
}

// CancelAfter stops a run right after the named FSM state (or checkpoint), as
// an abrupt exit would.
func CancelAfter(state string) *Seam {
	return &Seam{Env: []string{killpoint.EnvVar + "=" + state}, Effect: "simulated abrupt exit"}
}

// FailAt makes the named workflow step fail the way a real failure of it would.
func FailAt(step string) *Seam {
	return &Seam{Env: []string{killpoint.FailEnvVar + "=" + step}, Effect: "simulated step failure"}
}

// HoldAfter holds a run after the named FSM state: kcp creates release+".held"
// on reaching it and waits until release exists.
func HoldAfter(state, release string) *Seam {
	return &Seam{
		Env:    []string{killpoint.HoldEnvVar + "=" + state, killpoint.HoldFileEnvVar + "=" + release},
		Effect: "holds after " + state + " until released",
	}
}

// KCP runs the in-pod kcp binary and keeps each test's reports.
type KCP struct {
	Binary  string
	Timeout time.Duration // one run
	// ReportsDir is the run's reports folder; "" turns reports off.
	ReportsDir string
}

// TestReportDir is this test's folder in the reports dir, created on first use;
// "" when reports are off.
func (k *KCP) TestReportDir(t *testing.T) string {
	t.Helper()
	if k.ReportsDir == "" {
		return ""
	}
	dir := filepath.Join(k.ReportsDir, t.Name())
	require.NoError(t, os.MkdirAll(dir, 0o755), "create the test's report folder")
	return dir
}

// SaveReport writes one file into the test's report folder; a no-op when
// reports are off.
func (k *KCP) SaveReport(t *testing.T, name, content string) {
	t.Helper()
	dir := k.TestReportDir(t)
	if dir == "" {
		return
	}
	require.NoErrorf(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644), "write report %s", name)
}

// WorkDir is a scratch folder for this test's client configs and logs: the
// test's report folder when reports are on (so the logs are copied out), else
// a temp dir.
func (k *KCP) WorkDir(t *testing.T) string {
	t.Helper()
	if dir := k.TestReportDir(t); dir != "" {
		return dir
	}
	return t.TempDir()
}

// Execute runs `kcp migration cutover execute --migration-yaml manifest` plus
// extra with s (nil for a plain run); see Run.
func (k *KCP) Execute(t *testing.T, logName, manifest string, s *Seam, onLine func(string), extra ...string) (string, error) {
	t.Helper()
	return k.Run(t, logName, s, onLine, append([]string{"migration", "cutover", "execute", "--migration-yaml", manifest}, extra...)...)
}

// Run execs the kcp binary. Its combined output is streamed line by line to
// onLine (nil for none) while it runs, so a test can act at a precise point of
// the run, and is returned, logged in full and saved as logName in the test's
// folder, with the exit result.
func (k *KCP) Run(t *testing.T, logName string, s *Seam, onLine func(string), args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), k.Timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, k.Binary, args...)
	cmd.Env = os.Environ()
	desc := "kcp " + strings.Join(args, " ")
	if s != nil {
		cmd.Env = append(cmd.Env, s.Env...)
		desc += "    [" + strings.Join(s.Env, " ") + " -> " + s.Effect + "]"
	}
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	var buf bytes.Buffer
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			line := sc.Text()
			buf.WriteString(line + "\n")
			if onLine != nil {
				onLine(line)
			}
		}
		_, _ = io.Copy(io.Discard, pr)
	}()
	err := cmd.Start()
	if err == nil {
		err = cmd.Wait()
	}
	_ = pw.Close()
	wg.Wait()
	out := buf.String()

	t.Logf("\n===== RAW KCP RUN: %s\n%s\n----- process exit: err=%v -----\n", desc, out, err)
	k.SaveReport(t, logName, fmt.Sprintf("$ %s\n\n%s\n----- process exit: err=%v -----\n", desc, out, err))
	return out, err
}

const (
	holdPollInterval = 500 * time.Millisecond
	holdTimeout      = 5 * time.Minute
)

// ExecuteHeld runs Execute held after state: once kcp reaches it, whileHeld
// runs against the live world, then kcp is released and runs on.
func (k *KCP) ExecuteHeld(t *testing.T, logName, manifest, state string, whileHeld func(), extra ...string) (string, error) {
	t.Helper()
	release := filepath.Join(t.TempDir(), "release")
	releaseKCP := func() {
		if f, err := os.OpenFile(release, os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			_ = f.Close()
		}
	}
	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	received := false
	// Registered before kcp starts, so a failed require below never leaves kcp
	// blocked until the run timeout, and the kcp goroutine (which logs through
	// t) never outlives the test.
	t.Cleanup(func() {
		releaseKCP()
		if received {
			return
		}
		select {
		case <-done:
		case <-time.After(k.Timeout):
		}
	})
	go func() {
		out, err := k.Execute(t, logName, manifest, HoldAfter(state, release), nil, extra...)
		done <- result{out, err}
	}()

	deadline := time.Now().Add(holdTimeout)
	for {
		if _, err := os.Stat(release + ".held"); err == nil {
			break
		}
		require.Falsef(t, time.Now().After(deadline), "kcp must reach its hold point after %q within %s", state, holdTimeout)
		select {
		case r := <-done:
			received = true
			require.FailNowf(t, "kcp exited before its hold point",
				"kcp must reach its hold point after %q, but exited first (error: %v). Output:\n%s", state, r.err, r.out)
		case <-time.After(holdPollInterval):
		}
	}
	t.Logf("\nKCP HELD: paused after %q; changing the world now", state)
	if whileHeld != nil {
		whileHeld()
	}
	releaseKCP()
	t.Logf("\nKCP RELEASED: the run continues from %q", state)
	select {
	case r := <-done:
		received = true
		return r.out, r.err
	case <-time.After(k.Timeout + time.Minute):
		t.Fatalf("the held kcp run did not return within %s of its release", k.Timeout+time.Minute)
		return "", nil
	}
}

// Outcome is how a suite's FSM reports a finished run.
type Outcome struct {
	Completed   string // with a %s for the migration id
	NothingToDo string // appended to Completed by a re-run with nothing left
}

// RequireCompleted asserts a run finished in this run (not a nothing-to-do re-run).
func (o Outcome) RequireCompleted(t *testing.T, out string, err error, id string) {
	t.Helper()
	require.NoError(t, err, "the run must complete")
	require.Contains(t, out, fmt.Sprintf(o.Completed, id))
	require.NotContains(t, out, o.NothingToDo, "a run with work left must not report nothing to do")
}

// RequireNothingToDo asserts a run found its work already finished.
func (o Outcome) RequireNothingToDo(t *testing.T, out string, err error, id string) {
	t.Helper()
	require.NoError(t, err, "a re-run of a finished run must succeed")
	require.Contains(t, out, fmt.Sprintf(o.Completed, id)+o.NothingToDo)
}

// RequireInterrupted asserts a run stopped at its kill point.
func RequireInterrupted(t *testing.T, out string, err error) {
	t.Helper()
	require.Error(t, err, "the interrupted run must exit non-zero")
	require.Contains(t, out, "kill-point", "the non-zero exit must be the kill point firing, not a real failure")
}
