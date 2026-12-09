// Package lambdascan runs `kcp scan clusters` for one MSK cluster inside a short-lived AWS Lambda
// in the cluster's VPC (see cmd/lambda-scanner), so private clusters can be scanned from a laptop.
//
// It only talks to AWS through the small IAMAPI / LambdaAPI / STSAPI interfaces and takes any
// aws.Config, so it carries no CLI code and can be reused by other callers.
package lambdascan

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/confluentinc/kcp/internal/types"
)

// StepScanClusters is the handler step that runs `kcp scan clusters`.
const StepScanClusters = "scan-clusters"

// Event is the subset of the cmd/lambda-scanner invoke payload this package sends. cmd/lambda-scanner
// is package main and cannot be imported; the shared fixtures in
// cmd/lambda-scanner/testdata/contract pin the JSON tags on both sides.
type Event struct {
	ClusterArn      string   `json:"cluster_arn"`
	Region          string   `json:"region"`
	Steps           []string `json:"steps"`
	StateGzipB64    string   `json:"state_gzip_b64"`
	CredentialsYAML string   `json:"credentials_yaml"`

	AccessKeyID     string `json:"aws_access_key_id"`
	SecretAccessKey string `json:"aws_secret_access_key"`
	SessionToken    string `json:"aws_session_token"`

	LogTailBytes int `json:"log_tail_bytes,omitempty"`
}

// StepResult is the outcome of one handler step.
type StepResult struct {
	Step       string   `json:"step"`
	Target     string   `json:"target,omitempty"`
	Args       []string `json:"args,omitempty"`
	ExitCode   int      `json:"exit_code"` // -1 = skipped
	DurationMs int64    `json:"duration_ms"`
	LogTail    string   `json:"log_tail"`
	Warnings   []string `json:"warnings,omitempty"`
}

// Result is the subset of the cmd/lambda-scanner response this package reads.
type Result struct {
	Steps        []StepResult    `json:"steps"`
	DurationMs   int64           `json:"duration_ms"`
	State        json.RawMessage `json:"state,omitempty"`
	StateGzipB64 string          `json:"state_gzip_b64,omitempty"`
	StateBytes   int             `json:"state_bytes"`
	LogGzipB64   string          `json:"log_gzip_b64,omitempty"`
	LogTruncated bool            `json:"log_truncated,omitempty"`
	Error        string          `json:"error,omitempty"`
}

// Step returns the result of the named step, or nil if the handler did not report it.
func (r *Result) Step(name string) *StepResult {
	for i := range r.Steps {
		if r.Steps[i].Step == name {
			return &r.Steps[i]
		}
	}
	return nil
}

// StateJSON returns the returned state as JSON, from either `state` or `state_gzip_b64`.
// It returns nil (no error) when the response carries no state.
func (r *Result) StateJSON() ([]byte, error) {
	if len(r.State) > 0 && string(r.State) != "null" {
		return r.State, nil
	}
	if r.StateGzipB64 == "" {
		return nil, nil
	}
	b, err := gunzipBase64(r.StateGzipB64)
	if err != nil {
		return nil, fmt.Errorf("failed to decode state_gzip_b64: %w", err)
	}
	return b, nil
}

// ParseState parses the returned state with the normal state loader (which also migrates it
// from older schema versions). It returns nil (no error) when the response carries no state,
// and an error when the Lambda had a state but dropped it (e.g. to fit the response).
func (r *Result) ParseState() (*types.State, error) {
	b, err := r.StateJSON()
	if err != nil {
		return nil, err
	}
	if b == nil {
		if r.StateBytes > 0 {
			return nil, fmt.Errorf("the Lambda left its %d-byte state out of the response: %s", r.StateBytes, r.Error)
		}
		return nil, nil
	}
	st, err := types.NewStateFromBytes(b)
	if err != nil {
		return nil, fmt.Errorf("failed to parse state returned by the Lambda: %w", err)
	}
	return st, nil
}

// LogLines returns the lines of the Lambda's kcp.log (`log_gzip_b64`), oldest first.
func (r *Result) LogLines() ([]string, error) {
	if r.LogGzipB64 == "" {
		return nil, nil
	}
	b, err := gunzipBase64(r.LogGzipB64)
	if err != nil {
		return nil, fmt.Errorf("failed to decode log_gzip_b64: %w", err)
	}
	var lines []string
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		if line := strings.TrimRight(sc.Text(), "\r"); line != "" {
			lines = append(lines, line)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("failed to read log_gzip_b64: %w", err)
	}
	return lines, nil
}

func gzipBase64(b []byte) (string, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		return "", err
	}
	if err := zw.Close(); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}

func gunzipBase64(s string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	defer func() { _ = zr.Close() }()
	return io.ReadAll(zr)
}
