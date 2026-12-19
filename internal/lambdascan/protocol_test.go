package lambdascan

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The fixtures are the wire contract with cmd/lambda-scanner (package main, not importable),
// which tests its own structs against the same files. Renaming a JSON tag on either side fails
// one of the two tests.
const contractDir = "../../cmd/lambda-scanner/testdata/contract"

func strictDecode(t *testing.T, name string, v any) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(contractDir, name))
	require.NoError(t, err)
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	require.NoError(t, dec.Decode(v), "fixture field unknown to internal/lambdascan")
	return b
}

func TestContractEvent(t *testing.T) {
	var ev Event
	b := strictDecode(t, "event.json", &ev)
	out, err := json.Marshal(ev)
	require.NoError(t, err)
	assert.JSONEq(t, string(b), string(out))

	raw, err := gunzipBase64(ev.StateGzipB64)
	require.NoError(t, err)
	assert.JSONEq(t, `{"schema_version":"x"}`, string(raw))
}

func TestContractResult(t *testing.T) {
	var res Result
	b := strictDecode(t, "result.json", &res)
	out, err := json.Marshal(res)
	require.NoError(t, err)
	assert.JSONEq(t, string(b), string(out))

	lines, err := res.LogLines()
	require.NoError(t, err)
	assert.Equal(t, []string{"2026-01-01 INFO scanning", "2026-01-01 WARN something odd"}, lines)
	assert.True(t, res.LogTruncated)
	st, err := res.StateJSON()
	require.NoError(t, err)
	assert.JSONEq(t, `{"schema_version":"x"}`, string(st))
}

// The Lambda dropped a state it had (e.g. to fit the response): an error, not "no state".
func TestResult_ParseStateDropped(t *testing.T) {
	_, err := (&Result{StateBytes: 42, Error: "response too large"}).ParseState()
	require.ErrorContains(t, err, "left its 42-byte state out")
}

func TestResult_StateFromGzip(t *testing.T) {
	st := testState()
	b, err := json.Marshal(st)
	require.NoError(t, err)
	enc, err := gzipBase64(b)
	require.NoError(t, err)

	res := Result{StateGzipB64: enc}
	got, err := res.ParseState()
	require.NoError(t, err)
	require.NotNil(t, got.MSKSources)
	assert.Len(t, got.MSKSources.Regions, 2)

	none, err := (&Result{}).ParseState()
	require.NoError(t, err)
	assert.Nil(t, none)

	_, err = (&Result{StateGzipB64: "!!"}).ParseState()
	require.Error(t, err)
}

func TestResult_NoLog(t *testing.T) {
	lines, err := (&Result{}).LogLines()
	require.NoError(t, err)
	assert.Nil(t, lines)
}
