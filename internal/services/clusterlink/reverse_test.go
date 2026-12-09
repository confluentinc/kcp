package clusterlink

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/confluentinc/kcp/internal/retry/retrytest"
	"github.com/confluentinc/kcp/internal/tracing/tracingtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type reverseAPI struct {
	t         *testing.T
	mu        sync.Mutex
	status    map[string]string
	posts     [][]string
	paths     []string
	queries   []string
	gets      int
	onReverse func(api *reverseAPI, n int, topics []string, w http.ResponseWriter)
}

func (a *reverseAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/mirrors:reverse-and-start-mirror"):
		body, err := io.ReadAll(r.Body)
		require.NoError(a.t, err)
		var req struct {
			MirrorTopicNames []string `json:"mirror_topic_names"`
		}
		require.NoError(a.t, json.Unmarshal(body, &req))
		a.posts = append(a.posts, req.MirrorTopicNames)
		a.paths = append(a.paths, r.URL.Path)
		a.queries = append(a.queries, r.URL.RawQuery)
		a.onReverse(a, len(a.posts), req.MirrorTopicNames, w)
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/mirrors"):
		a.gets++
		writeMirrors(a.t, w, a.status)
	default:
		a.t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
	}
}

func (a *reverseAPI) accept(topics []string, w http.ResponseWriter) {
	resp := ReverseMirrorTopicsResponse{}
	for _, topic := range topics {
		a.status[topic] = MirrorStatusPendingSynchronize
		resp.Data = append(resp.Data, promoteEntry{MirrorTopicName: topic})
	}
	w.Header().Set("Content-Type", "application/json")
	require.NoError(a.t, json.NewEncoder(w).Encode(resp))
}

func reverseNames(resp *ReverseMirrorTopicsResponse) []string {
	var out []string
	for _, d := range resp.Data {
		out = append(out, d.MirrorTopicName)
	}
	return out
}

func runReverse(t *testing.T, api *reverseAPI, topics []string, opts ...ReverseOption) (*ReverseMirrorTopicsResponse, error) {
	t.Helper()
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	return NewConfluentCloudService(server.Client()).ReverseAndStartMirrorTopics(context.Background(), testConfig(server.URL), topics, opts...)
}

func TestReverseAndStart_PostsTopicsToReversePath(t *testing.T) {
	retrytest.Fast(t)
	api := &reverseAPI{t: t, status: map[string]string{"a": MirrorStatusActive, "b": MirrorStatusActive}}
	api.onReverse = func(a *reverseAPI, n int, topics []string, w http.ResponseWriter) { a.accept(topics, w) }

	resp, err := runReverse(t, api, []string{"a", "b"})

	require.NoError(t, err)
	assert.Equal(t, []string{"/kafka/v3/clusters/lkc-1/links/link-1/mirrors:reverse-and-start-mirror"}, api.paths)
	assert.Equal(t, [][]string{{"a", "b"}}, api.posts)
	assert.Equal(t, []string{""}, api.queries, "no validate_only unless asked for")
	assert.Equal(t, []string{"a", "b"}, reverseNames(resp))
}

func TestReverseAndStart_Empty(t *testing.T) {
	retrytest.Fast(t)
	api := &reverseAPI{t: t, status: map[string]string{}}
	api.onReverse = func(a *reverseAPI, n int, topics []string, w http.ResponseWriter) { a.accept(topics, w) }

	resp, err := runReverse(t, api, nil)

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Empty(t, resp.Data)
	assert.Empty(t, api.posts)
	assert.Zero(t, api.gets)
}

func TestReverseAndStart_ValidateOnlySetsQuery(t *testing.T) {
	retrytest.Fast(t)
	api := &reverseAPI{t: t, status: map[string]string{"a": MirrorStatusActive}}
	api.onReverse = func(a *reverseAPI, n int, topics []string, w http.ResponseWriter) {
		resp := ReverseMirrorTopicsResponse{Data: []promoteEntry{{MirrorTopicName: "a"}}}
		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(resp))
	}

	resp, err := runReverse(t, api, []string{"a"}, ReverseValidateOnly())

	require.NoError(t, err)
	assert.Equal(t, []string{"validate_only=true"}, api.queries)
	assert.Equal(t, []string{"a"}, reverseNames(resp))
}

func TestReverseAndStart_ResendsOnlyTopicsNotYetReversing(t *testing.T) {
	retrytest.Fast(t)
	api := &reverseAPI{t: t, status: map[string]string{"a": MirrorStatusActive, "b": MirrorStatusActive, "c": MirrorStatusActive, "d": MirrorStatusActive}}
	api.onReverse = func(a *reverseAPI, n int, topics []string, w http.ResponseWriter) {
		if n == 1 {
			a.status["a"] = MirrorStatusPendingSynchronize
			a.status["b"] = MirrorStatusPendingStopped
			a.status["c"] = MirrorStatusStopped
			resetConnection(t, w)
			return
		}
		a.accept(topics, w)
	}

	resp, err := runReverse(t, api, []string{"a", "b", "c", "d"})

	require.NoError(t, err)
	assert.Equal(t, [][]string{{"a", "b", "c", "d"}, {"d"}}, api.posts)
	assert.Equal(t, 1, api.gets)
	assert.ElementsMatch(t, []string{"a", "b", "c", "d"}, reverseNames(resp))
	assert.Empty(t, resp.Failed())
}

func TestReverseAndStart_CheckBeforeResendStopsResend(t *testing.T) {
	retrytest.Fast(t)
	api := &reverseAPI{t: t, status: map[string]string{"a": MirrorStatusActive}}
	api.onReverse = func(a *reverseAPI, n int, topics []string, w http.ResponseWriter) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	checks := 0
	check := func(context.Context) error {
		checks++
		return errCRChanged
	}

	resp, err := runReverse(t, api, []string{"a"}, ReverseCheckBeforeResend(check))

	require.ErrorIs(t, err, errCRChanged)
	assert.Nil(t, resp)
	assert.Contains(t, err.Error(), "failed to reverse mirror topics")
	assert.Len(t, api.posts, 1, "nothing is resent once the check fails")
	assert.Equal(t, 1, checks)
}

func TestReverseAndStart_ValidateOnlyResendsWithoutReread(t *testing.T) {
	retrytest.Fast(t)
	api := &reverseAPI{t: t, status: map[string]string{"a": MirrorStatusActive, "b": MirrorStatusActive}}
	api.onReverse = func(a *reverseAPI, n int, topics []string, w http.ResponseWriter) {
		if n == 1 {
			resetConnection(t, w)
			return
		}
		resp := ReverseMirrorTopicsResponse{}
		for _, topic := range topics {
			resp.Data = append(resp.Data, promoteEntry{MirrorTopicName: topic})
		}
		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(resp))
	}

	resp, err := runReverse(t, api, []string{"a", "b"}, ReverseValidateOnly())

	require.NoError(t, err)
	assert.Equal(t, [][]string{{"a", "b"}, {"a", "b"}}, api.posts, "a validate-only request changes nothing, so the full list is sent again")
	assert.Equal(t, []string{"validate_only=true", "validate_only=true"}, api.queries)
	assert.Zero(t, api.gets, "the mirror status is not read after a lost validate-only answer")
	assert.Equal(t, []string{"a", "b"}, reverseNames(resp))
}

func TestReverseMirrorTopicsResponse_Failed(t *testing.T) {
	body := `{"kind":"KafkaReverseAndStartMirrorList","data":[` +
		`{"kind":"KafkaReverseAndStartMirror","mirror_topic_name":"accepted","error_code":null,"error_message":null},` +
		`{"kind":"KafkaReverseAndStartMirror","mirror_topic_name":"coded","error_code":40002,"error_message":null},` +
		`{"kind":"KafkaReverseAndStartMirror","mirror_topic_name":"refused","error_code":40002,"error_message":"topic is not a mirror"}]}`

	var resp ReverseMirrorTopicsResponse
	require.NoError(t, json.Unmarshal([]byte(body), &resp))

	assert.Equal(t, []string{"accepted", "coded", "refused"}, reverseNames(&resp))
	assert.Equal(t, map[string]string{"coded": "error code 40002", "refused": "topic is not a mirror"}, resp.Failed())
}

func TestTracing_ReverseAndStartMirrorTopics_IsASpanWithTheTopicCountAndValidateOnly(t *testing.T) {
	rec := tracingtest.Install(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"mirror_topic_name":"orders"},{"mirror_topic_name":"payments"}]}`))
	}))
	defer srv.Close()

	_, err := NewConfluentCloudService(srv.Client()).ReverseAndStartMirrorTopics(context.Background(), testConfig(srv.URL), []string{"orders", "payments"}, ReverseValidateOnly())
	require.NoError(t, err)

	spans := tracingtest.Spans(rec)
	span := tracingtest.Find(t, spans, "clusterlink.reverse_and_start_mirror_topics")
	topics, _ := tracingtest.Attr(span, "kcp.topics")
	assert.Equal(t, int64(2), topics.AsInt64())
	validateOnly, _ := tracingtest.Attr(span, "kcp.validate_only")
	assert.True(t, validateOnly.AsBool())
	tracingtest.AssertNoValues(t, spans, "orders", "payments")
}
