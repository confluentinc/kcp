package main

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The fixtures in testdata/contract are the wire contract with the kcp CLI (internal/lambdascan),
// which keeps its own copy of these fields and tests against the same files. They hold every field
// the CLI sends or reads (state and state_gzip_b64 are exclusive in practice, both are pinned
// here), so renaming one of those JSON tags on either side fails one of the two tests. Add a
// field here when the CLI starts using it.

func TestContractEvent(t *testing.T) {
	b, err := os.ReadFile("testdata/contract/event.json")
	require.NoError(t, err)
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var ev event
	require.NoError(t, dec.Decode(&ev), "fixture field unknown to the handler")
	_, err = ev.validate()
	require.NoError(t, err)

	// Every fixture field round-trips with the same value.
	var want, got map[string]any
	require.NoError(t, json.Unmarshal(b, &want))
	out, err := json.Marshal(ev)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(out, &got))
	for k, v := range want {
		assert.Equal(t, v, got[k], k)
	}
	in, err := ev.inputState()
	require.NoError(t, err)
	assert.JSONEq(t, `{"schema_version":"x"}`, string(in))
}

func TestContractResult(t *testing.T) {
	b, err := os.ReadFile("testdata/contract/result.json")
	require.NoError(t, err)
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var res result
	require.NoError(t, dec.Decode(&res), "fixture field unknown to the handler")
	out, err := json.Marshal(res)
	require.NoError(t, err)
	assert.JSONEq(t, string(b), string(out))
	assert.Equal(t, "2026-01-01 INFO scanning\n2026-01-01 WARN something odd\n", decodeLog(t, res.LogGzipB64))
}
