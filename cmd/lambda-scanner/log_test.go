package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/confluentinc/kcp/internal/sources"
)

func decodeLog(t *testing.T, enc string) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(enc)
	require.NoError(t, err)
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	require.NoError(t, err)
	b, err := io.ReadAll(zr)
	require.NoError(t, err)
	return string(b)
}

// randomLines returns n incompressible log lines numbered 0..n-1.
func randomLines(t *testing.T, n int) string {
	t.Helper()
	var sb strings.Builder
	buf := make([]byte, 64)
	for i := range n {
		_, err := rand.Read(buf)
		require.NoError(t, err)
		fmt.Fprintf(&sb, "2026-01-01 INFO line %06d %s\n", i, hex.EncodeToString(buf))
	}
	return sb.String()
}

func TestHandleReturnsFullScrubbedLog(t *testing.T) {
	h, _ := newTestHandler(t, "")
	script := `#!/bin/sh
echo "2026-01-01 INFO step $1 started" >> kcp.log
echo "2026-01-01 WARN leak s3cret sekret tok3n" >> kcp.log
if [ "$1" = "discover" ]; then
  echo '{}' > kcp-state.json
  printf 'regions:\n- name: us-east-1\n  clusters:\n  - name: demo\n    arn: ` + testArn + `\n' > msk-credentials.yaml
fi
`
	require.NoError(t, os.WriteFile(h.kcpPath, []byte(script), 0o755))
	res := h.handle(context.Background(), event{
		ClusterArn: testArn, AccessKeyID: "AKIA", SecretAccessKey: "sekret", SessionToken: "tok3n",
		Region: "us-east-1", Steps: []string{"discover", "scan-msk-connectors"}, CredentialsYAML: sampleCredentials,
	})
	require.Empty(t, res.Error)
	require.NotEmpty(t, res.LogGzipB64)
	assert.False(t, res.LogTruncated)

	log := decodeLog(t, res.LogGzipB64)
	// Every step's lines, in order: the log spans the whole invocation, not one step.
	first, second := strings.Index(log, "step discover started"), strings.Index(log, "step scan started")
	require.GreaterOrEqual(t, first, 0)
	require.Greater(t, second, first)
	for _, secret := range []string{"s3cret", "sekret", "tok3n"} {
		assert.NotContains(t, log, secret)
	}
}

func TestHandleNoLogNoField(t *testing.T) {
	h, _ := newTestHandler(t, "")
	require.NoError(t, os.WriteFile(h.kcpPath, []byte("#!/bin/sh\necho '{}' > kcp-state.json\n"), 0o755))
	res := h.handle(context.Background(), event{ClusterArn: testArn, AccessKeyID: "AKIA", SecretAccessKey: "sek", Region: "us-east-1", Steps: []string{"discover"}})
	assert.Empty(t, res.LogGzipB64)
	assert.False(t, res.LogTruncated)
	out, err := json.Marshal(res)
	require.NoError(t, err)
	assert.NotContains(t, string(out), "log_gzip_b64")
}

func TestCollectLogIncludesRotatedBackupsInOrder(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kcp-2026-01-01T00-00-01.000.log"), []byte("b\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kcp-2026-01-01T00-00-00.000.log"), []byte("a\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kcp.log"), []byte("c\n"), 0o600))
	enc, truncated, err := collectLog(dir, maxLogB64Bytes, scrubber{})
	require.NoError(t, err)
	assert.False(t, truncated)
	assert.Equal(t, "a\nb\nc\n", decodeLog(t, enc))
}

func TestCollectLogKeepsNewestWholeLines(t *testing.T) {
	dir := t.TempDir()
	const n = 2000
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kcp.log"), []byte(randomLines(t, n)), 0o600))
	const limit = 16 << 10
	enc, truncated, err := collectLog(dir, limit, scrubber{})
	require.NoError(t, err)
	assert.True(t, truncated)
	assert.LessOrEqual(t, len(enc), limit)

	log := decodeLog(t, enc)
	lines := strings.Split(strings.TrimSuffix(log, "\n"), "\n")
	require.NotEmpty(t, lines)
	assert.Less(t, len(lines), n)
	for _, l := range lines {
		assert.True(t, strings.HasPrefix(l, "2026-01-01 INFO line "), "cut mid-line: %q", l)
	}
	assert.Contains(t, lines[len(lines)-1], "line 001999 ") // newest line kept
}

func TestCollectLogScrubsBeforeTruncating(t *testing.T) {
	dir := t.TempDir()
	content := randomLines(t, 500) + "2026-01-01 ERROR password=hunter2hunter2\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kcp.log"), []byte(content), 0o600))
	var sc scrubber
	sc.add("hunter2hunter2")
	enc, _, err := collectLog(dir, 8<<10, sc)
	require.NoError(t, err)
	log := decodeLog(t, enc)
	assert.Contains(t, log, "ERROR password=")
	assert.NotContains(t, log, "hunter2")
}

func TestFitResponseDropsFullLogFirst(t *testing.T) {
	res := result{
		Steps:      []stepResult{{Step: "scan-clusters", LogTail: "tail", Warnings: []string{"w"}}},
		State:      json.RawMessage(`{"schema_version":"x"}`),
		LogGzipB64: strings.Repeat("a", maxResponseBytes),
	}
	var got result
	require.NoError(t, json.Unmarshal(fitResponse(res), &got))
	assert.Empty(t, got.LogGzipB64)
	assert.True(t, got.LogTruncated)
	assert.Contains(t, got.Error, "log_gzip_b64 dropped")
	// Tails, warnings and state survive when dropping the log is enough.
	assert.Equal(t, "tail", got.Steps[0].LogTail)
	assert.Equal(t, []string{"w"}, got.Steps[0].Warnings)
	assert.JSONEq(t, `{"schema_version":"x"}`, string(got.State))
}

func TestFitResponseDropsLogThenTailsThenState(t *testing.T) {
	// State alone fits, but not with the tails: log and tails go, state stays.
	tails := result{
		Steps:        []stepResult{{Step: "scan-clusters", LogTail: strings.Repeat("t", 3_000_000)}},
		StateGzipB64: strings.Repeat("s", 3_000_000),
		LogGzipB64:   strings.Repeat("l", 1000),
	}
	var got result
	require.NoError(t, json.Unmarshal(fitResponse(tails), &got))
	assert.Empty(t, got.LogGzipB64)
	assert.Empty(t, got.Steps[0].LogTail)
	assert.True(t, got.LogTruncated)
	assert.NotEmpty(t, got.StateGzipB64)

	// State alone is too big: everything but the step outcomes goes.
	huge := tails
	huge.StateGzipB64 = strings.Repeat("s", maxResponseBytes+1)
	got = result{}
	require.NoError(t, json.Unmarshal(fitResponse(huge), &got))
	assert.Empty(t, got.StateGzipB64)
	assert.Empty(t, got.LogGzipB64)
	assert.True(t, got.LogTruncated)
	assert.Contains(t, got.Error, "state and logs dropped")
}

// A large state plus a full log stays under the response limit end to end.
func TestHandleLargeStateAndLogFit(t *testing.T) {
	h, _ := newTestHandler(t, "")
	logFile := filepath.Join(t.TempDir(), "big.log")
	require.NoError(t, os.WriteFile(logFile, []byte(randomLines(t, 40_000)), 0o600)) // ~5 MB, incompressible
	script := "#!/bin/sh\ncat '" + logFile + "' >> kcp.log\n"
	require.NoError(t, os.WriteFile(h.kcpPath, []byte(script), 0o755))
	state := `{"pad":"` + strings.Repeat("a", rawStateLimit-100) + `"}`
	res := h.handle(context.Background(), event{
		ClusterArn: testArn, AccessKeyID: "AKIA", SecretAccessKey: "sek", Region: "us-east-1", Steps: []string{"scan-msk-connectors"},
		State: json.RawMessage(state),
	})
	assert.True(t, res.LogTruncated)
	assert.LessOrEqual(t, len(res.LogGzipB64), maxLogB64Bytes)
	out := fitResponse(res)
	assert.LessOrEqual(t, len(out), maxResponseBytes)
	var got result
	require.NoError(t, json.Unmarshal(out, &got))
	assert.NotEmpty(t, got.State)
	assert.NotEmpty(t, got.LogGzipB64)
}

func gzipFile(t *testing.T, path, content string) {
	t.Helper()
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	_, err := zw.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	require.NoError(t, os.WriteFile(path, b.Bytes(), 0o600))
}

// lumberjack (Compress: true) gzips backups to .log.gz; a .log left beside its .gz (kcp exited
// mid-compression) is the complete copy and wins.
func TestCollectLogReadsCompressedBackups(t *testing.T) {
	dir := t.TempDir()
	gzipFile(t, filepath.Join(dir, "kcp-2026-01-01T00-00-00.000.log.gz"), "a\n")
	gzipFile(t, filepath.Join(dir, "kcp-2026-01-01T00-00-01.000.log.gz"), "partial")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kcp-2026-01-01T00-00-01.000.log"), []byte("b\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kcp.log"), []byte("c\n"), 0o600))
	enc, truncated, err := collectLog(dir, maxLogB64Bytes, scrubber{})
	require.NoError(t, err)
	assert.False(t, truncated)
	assert.Equal(t, "a\nb\nc\n", decodeLog(t, enc))
}

// A single line longer than the budget is cut by bytes rather than dropped silently.
func TestCollectLogLongSingleLine(t *testing.T) {
	dir := t.TempDir()
	line := strings.TrimSuffix(randomLines(t, 1), "\n") + strings.Repeat(hex.EncodeToString([]byte("0123456789abcdef")), 2000)
	b := make([]byte, 40_000)
	_, err := rand.Read(b)
	require.NoError(t, err)
	line += hex.EncodeToString(b) + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kcp.log"), []byte(line), 0o600))
	enc, truncated, err := collectLog(dir, 8<<10, scrubber{})
	require.NoError(t, err)
	assert.True(t, truncated)
	assert.LessOrEqual(t, len(enc), 8<<10)
	got := decodeLog(t, enc)
	assert.NotEmpty(t, got)
	assert.True(t, strings.HasSuffix(line, got))
}

// A byte cut inside one long line keeps the first rune whole.
func TestCollectLogLongLineCutAtRune(t *testing.T) {
	dir := t.TempDir()
	b := make([]byte, 30_000)
	_, err := rand.Read(b)
	require.NoError(t, err)
	var line strings.Builder
	for _, c := range hex.EncodeToString(b) {
		line.WriteString("é")
		line.WriteRune(c)
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kcp.log"), []byte(line.String()+"\n"), 0o600))
	enc, truncated, err := collectLog(dir, 8<<10, scrubber{})
	require.NoError(t, err)
	assert.True(t, truncated)
	assert.True(t, utf8.ValidString(decodeLog(t, enc)))
}

func TestLineCutsKeepRunesWhole(t *testing.T) {
	long := strings.Repeat("é", maxWarnLineLen)
	assert.True(t, utf8.ValidString(warnLine(long)))
	assert.True(t, utf8.ValidString(tail(long, 7)))
}

// A secret that happens to be part of the skip line's text must not hide the skip.
func TestHandleScanClustersSkipDetectedDespiteMaskedWord(t *testing.T) {
	h, _ := newTestHandler(t, "")
	script := `#!/bin/sh
echo "2026-01-01T00:00:00Z WARN ` + sources.SkippedClusterMsg + ` cluster=demo error=boom" >> kcp.log
`
	require.NoError(t, os.WriteFile(h.kcpPath, []byte(script), 0o755))
	res := h.handle(context.Background(), event{
		ClusterArn: testArn, AccessKeyID: "AKIA", SecretAccessKey: "cluster", Region: "us-east-1", Steps: []string{"scan-clusters"},
		State: json.RawMessage(`{}`), CredentialsYAML: sampleCredentials,
	})
	require.Len(t, res.Steps, 1)
	assert.Equal(t, 1, res.Steps[0].ExitCode)
}

// A multiline secret on the skip line is masked whole, and the line is not added twice.
func TestHandleScanClustersSkipLineMultilineSecret(t *testing.T) {
	h, _ := newTestHandler(t, "")
	script := `#!/bin/sh
printf '2026-01-01T00:00:00Z WARN ` + sources.SkippedClusterMsg + ` cluster=demo error=MULTI\nLINESECRET tail\n' >> kcp.log
`
	require.NoError(t, os.WriteFile(h.kcpPath, []byte(script), 0o755))
	res := h.handle(context.Background(), event{
		ClusterArn: testArn, AccessKeyID: "AKIA", SecretAccessKey: "MULTI\nLINESECRET", Region: "us-east-1", Steps: []string{"scan-clusters"},
		State: json.RawMessage(`{}`), CredentialsYAML: sampleCredentials,
	})
	require.Len(t, res.Steps, 1)
	assert.Equal(t, 1, res.Steps[0].ExitCode)
	skips := 0
	for _, w := range res.Steps[0].Warnings {
		assert.NotContains(t, w, "MULTI")
		if strings.Contains(w, sources.SkippedClusterMsg) {
			skips++
		}
	}
	assert.Equal(t, 1, skips)
}

func TestScrubberMasksEscapedForms(t *testing.T) {
	var sc scrubber
	sc.add(`p@ss"w/rd\x`)
	for _, in := range []string{
		`password=p@ss"w/rd\x`,
		`error: "p@ss\"w/rd\\x"`,
		`url=https://u:p%40ss%22w%2Frd%5Cx@host`,
		`{"password":"p@ss\"w/rd\\x"}`,
	} {
		out := sc.apply(in)
		assert.Contains(t, out, redacted, in)
		for _, frag := range []string{`ss"w`, `ss\"w`, `ss%22w`} {
			assert.NotContains(t, out, frag, in)
		}
	}
}

// kcp's MSK source logs a warning and exits 0 when it cannot scan a cluster; the handler scans
// one cluster, so that is a failed step.
// url.URL renders userinfo with its own escaping (only a few characters), unlike QueryEscape.
func TestScrubberMasksURLUserinfo(t *testing.T) {
	var sc scrubber
	sc.add("p+w@x")
	u := url.URL{Scheme: "https", User: url.UserPassword("u", "p+w@x"), Host: "host"}
	out := sc.apply("url=" + u.String())
	assert.NotContains(t, out, "p+w")
	assert.Contains(t, out, redacted)
}

func TestHandleScanClustersSkipIsFailure(t *testing.T) {
	h, _ := newTestHandler(t, "")
	script := `#!/bin/sh
echo "2026-01-01T00:00:00Z WARN ` + sources.SkippedClusterMsg + ` cluster=demo error=boom" >> kcp.log
echo ran
`
	require.NoError(t, os.WriteFile(h.kcpPath, []byte(script), 0o755))
	res := h.handle(context.Background(), event{
		ClusterArn: testArn, AccessKeyID: "AKIA", SecretAccessKey: "sek", Region: "us-east-1", Steps: []string{"scan-clusters"},
		State: json.RawMessage(`{}`), CredentialsYAML: sampleCredentials,
	})
	require.Len(t, res.Steps, 1)
	assert.Equal(t, 1, res.Steps[0].ExitCode)
	assert.Contains(t, res.Steps[0].LogTail, "kcp skipped the cluster")
}

func TestStepLogOnlyAfterOffset(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "kcp.log")
	first := "t WARN " + sources.SkippedClusterMsg + " cluster=a\n"
	require.NoError(t, os.WriteFile(p, []byte(first+"t INFO ok\n"), 0o600))
	assert.Equal(t, strings.TrimSuffix(first, "\n"), warningLine(stepLog(dir, 0, nil), sources.SkippedClusterMsg))
	assert.Empty(t, warningLine(stepLog(dir, int64(len(first)), nil), sources.SkippedClusterMsg))

	other := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(other, "kcp.log"), []byte("t WARN "+sources.SkippedClusterMsg+" link whose mirror topics could not be listed link=x\n"), 0o600))
	assert.Empty(t, warningLine(stepLog(other, 0, nil), sources.SkippedClusterMsg))
}

// kcp.log rotated during the step: the warning is only in a (gzipped) backup that is new.
func TestStepLogInRotatedBackup(t *testing.T) {
	dir := t.TempDir()
	before := logBackups(dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kcp.log"), []byte("t INFO after rotation\n"), 0o600))
	gzipFile(t, filepath.Join(dir, "kcp-2026-01-01T00-00-00.000.log.gz"), "t WARN "+sources.SkippedClusterMsg+" cluster=a\n")
	// The offset is past the new kcp.log's end: it is read from 0, and does not hold the warning.
	assert.NotEmpty(t, warningLine(stepLog(dir, 1<<20, before), sources.SkippedClusterMsg))
}

// kcp.log rotated during the step and the new file already outgrew the old offset: it is still
// read from 0, so a warning in its first off bytes is found.
func TestStepLogRotatedLogOutgrowsOffset(t *testing.T) {
	dir := t.TempDir()
	const off = 100
	before := logBackups(dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kcp-2026-01-01T00-00-00.000.log"), []byte("t INFO before rotation\n"), 0o600))
	warn := "t WARN " + sources.SkippedClusterMsg + " cluster=a\n"
	require.Less(t, len(warn), off)
	content := warn + strings.Repeat("t INFO filler\n", 20)
	require.Greater(t, len(content), off)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kcp.log"), []byte(content), 0o600))
	assert.NotEmpty(t, warningLine(stepLog(dir, off, before), sources.SkippedClusterMsg))
}

// A backup that existed before the step holds an earlier step's lines, also once lumberjack
// gzips it during the step.
func TestStepLogIgnoresOlderBackup(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "kcp-2026-01-01T00-00-00.000.log")
	require.NoError(t, os.WriteFile(old, []byte("t WARN "+sources.SkippedClusterMsg+" cluster=a\n"), 0o600))
	before := logBackups(dir)
	gzipFile(t, old+".gz", "t WARN "+sources.SkippedClusterMsg+" cluster=a\n")
	require.NoError(t, os.Remove(old))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kcp.log"), []byte("t INFO ok\n"), 0o600))
	assert.Empty(t, warningLine(stepLog(dir, 0, before), sources.SkippedClusterMsg))
}

// A step that rotated kcp.log: warnings cover the backup and the whole new kcp.log.
func TestStepLogWarningsAcrossRotation(t *testing.T) {
	dir := t.TempDir()
	before := logBackups(dir)
	// The backup is kcp.log as it was at step start: its first off bytes are an earlier step's.
	earlier := "t ERROR earlier step\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kcp-2026-01-01T00-00-00.000.log"), []byte(earlier+"t ERROR in backup\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kcp.log"), []byte("t ERROR early in new file\n"+strings.Repeat("t INFO filler\n", 20)), 0o600))
	got := warnLines(stepLog(dir, int64(len(earlier)), before), 10)
	assert.Equal(t, []string{"t ERROR in backup", "t ERROR early in new file"}, got)
}

// An unreadable backup is left out (log_truncated), not the whole log.
func TestReadLogsSkipsCorruptBackup(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kcp-2026-01-01T00-00-00.000.log.gz"), []byte("not gzip"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kcp.log"), []byte("new\n"), 0o600))
	raw, truncated, err := readLogs(dir, 1<<20, scrubber{})
	require.NoError(t, err)
	assert.True(t, truncated)
	assert.Equal(t, "new\n", string(raw))
}

// Only the newest maxRaw bytes are read, across backups and inside one file.
func TestReadLogsBounded(t *testing.T) {
	dir := t.TempDir()
	gzipFile(t, filepath.Join(dir, "kcp-2026-01-01T00-00-00.000.log.gz"), "old1\nold2\n")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kcp-2026-01-01T00-00-01.000.log"), []byte("mid\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kcp.log"), []byte("new\n"), 0o600))

	raw, truncated, err := readLogs(dir, 1<<20, scrubber{})
	require.NoError(t, err, scrubber{})
	assert.False(t, truncated)
	assert.Equal(t, "old1\nold2\nmid\nnew\n", string(raw))

	raw, truncated, err = readLogs(dir, len("mid\nnew\n"), scrubber{})
	require.NoError(t, err)
	assert.True(t, truncated)
	assert.Equal(t, "mid\nnew\n", string(raw))

	// A cut exactly at a line boundary keeps that whole line.
	raw, truncated, err = readLogs(dir, len("old2\nmid\nnew\n"), scrubber{})
	require.NoError(t, err)
	assert.True(t, truncated)
	assert.Equal(t, "old2\nmid\nnew\n", string(raw))

	// A cut inside a line drops that partial line.
	raw, truncated, err = readLogs(dir, len("ld2\nmid\nnew\n"), scrubber{})
	require.NoError(t, err)
	assert.True(t, truncated)
	assert.Equal(t, "mid\nnew\n", string(raw))
}

// A secret cut by the raw-size cap must not survive as a fragment, including a multiline one
// whose later lines would otherwise remain after the partial first line is dropped.
func TestReadLogsRawCutCannotLeakSecretFragment(t *testing.T) {
	for _, secret := range []string{"hunter2hunter2", "hunter2\nhunter2"} {
		dir := t.TempDir()
		content := "2026 ERROR key=" + secret + "\n2026 INFO after\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "kcp.log"), []byte(content), 0o600))
		var sc scrubber
		sc.add(secret)
		// The budget starts inside the secret (before scrubbing).
		raw, truncated, err := readLogs(dir, len("ter2hunter2\n2026 INFO after\n"), sc)
		require.NoError(t, err)
		assert.True(t, truncated)
		assert.NotContains(t, string(raw), "hunter2", secret)
		assert.Contains(t, string(raw), "2026 INFO after\n", secret)
	}
}

// A single line over the budget is dropped; the log is reported truncated, not empty.
func TestCollectLogKeepsTruncatedWhenEverythingDropped(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kcp.log"), []byte(strings.Repeat("x", maxRawLogBytes+1)), 0o600))
	enc, truncated, err := collectLog(dir, maxLogB64Bytes, scrubber{})
	require.NoError(t, err)
	assert.Empty(t, enc)
	assert.True(t, truncated)
}

func TestLogHasWarningAttributeOrder(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kcp.log"), []byte("2026/01/01 00:00:00 WARN "+sources.SkippedClusterMsg+" error=boom cluster=a\n"), 0o600))
	assert.NotEmpty(t, warningLine(stepLog(dir, 0, nil), sources.SkippedClusterMsg))
}

// Once the budget is cut inside a file, older backups are not read into the bytes the dropped
// partial line freed.
func TestReadLogsStopsAfterCut(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kcp-2026-01-01T00-00-00.000.log"), []byte("o\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kcp.log"), []byte("partial-line\nnew\n"), 0o600))
	// The budget cuts inside "partial-line"; dropping it leaves room for "o\n", which must stay out.
	raw, truncated, err := readLogs(dir, len("line\nnew\n"), scrubber{})
	require.NoError(t, err)
	assert.True(t, truncated)
	assert.Equal(t, "new\n", string(raw))
}
