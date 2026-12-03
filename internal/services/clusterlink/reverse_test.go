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
	"time"

	"github.com/confluentinc/kcp/internal/retry/retrytest"
	"github.com/confluentinc/kcp/internal/tracing/tracingtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// reverseAPI is a cluster-link REST API with mirror topics in a status map. onReverse decides each
// reverse-and-start request's fate; it is called with the request number (from 1) and the topics asked for.
// Every reverse request's topics, path and raw query are recorded.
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

// accept starts reversing topics and answers like Confluent Platform.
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
	api := &reverseAPI{t: t, status: map[string]string{"a": MirrorStatusActive, "b": MirrorStatusActive, "c": MirrorStatusActive}}
	api.onReverse = func(a *reverseAPI, n int, topics []string, w http.ResponseWriter) {
		if n == 1 {
			// The cluster accepted a and b, then the connection dropped before the answer.
			a.status["a"] = MirrorStatusPendingSynchronize
			a.status["b"] = MirrorStatusPendingStopped
			resetConnection(t, w)
			return
		}
		a.accept(topics, w)
	}

	resp, err := runReverse(t, api, []string{"a", "b", "c"})

	require.NoError(t, err)
	assert.Equal(t, [][]string{{"a", "b", "c"}, {"c"}}, api.posts, "a and b were accepted by the first request and are not sent again")
	assert.Equal(t, 1, api.gets)
	assert.ElementsMatch(t, []string{"a", "b", "c"}, reverseNames(resp))
	assert.Empty(t, resp.Failed())
}

func TestReverseAndStart_StoppedCountsAsAccepted(t *testing.T) {
	retrytest.Fast(t)
	api := &reverseAPI{t: t, status: map[string]string{"a": MirrorStatusActive, "b": MirrorStatusActive, "c": MirrorStatusActive}}
	api.onReverse = func(a *reverseAPI, n int, topics []string, w http.ResponseWriter) {
		if n == 1 {
			a.status["a"] = MirrorStatusStopped
			a.status["b"] = MirrorStatusStopped
			resetConnection(t, w)
			return
		}
		a.accept(topics, w)
	}

	resp, err := runReverse(t, api, []string{"a", "b", "c"})

	require.NoError(t, err)
	assert.Equal(t, [][]string{{"a", "b", "c"}, {"c"}}, api.posts)
	assert.ElementsMatch(t, []string{"a", "b", "c"}, reverseNames(resp))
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
	resp := &ReverseMirrorTopicsResponse{Data: []promoteEntry{
		{MirrorTopicName: "ok"},
		{MirrorTopicName: "coded", ErrorCode: 40002},
		{MirrorTopicName: "messaged", ErrorMessage: "topic is not a mirror"},
		{MirrorTopicName: "both", ErrorCode: 40401, ErrorMessage: "not found"},
	}}

	assert.Equal(t, map[string]string{
		"coded":    "error code 40002",
		"messaged": "topic is not a mirror",
		"both":     "not found",
	}, resp.Failed())
	assert.Empty(t, (&ReverseMirrorTopicsResponse{}).Failed())
}

func TestReverseMirrorTopicsResponse_DecodesConfluentPlatformNulls(t *testing.T) {
	body := `{"kind":"KafkaReverseAndStartMirrorList","data":[` +
		`{"kind":"KafkaReverseAndStartMirror","mirror_topic_name":"accepted","error_code":null,"error_message":null},` +
		`{"kind":"KafkaReverseAndStartMirror","mirror_topic_name":"refused","error_code":40002,"error_message":"topic is not a mirror"}]}`

	var resp ReverseMirrorTopicsResponse
	require.NoError(t, json.Unmarshal([]byte(body), &resp))

	assert.Equal(t, []string{"accepted", "refused"}, reverseNames(&resp))
	assert.Equal(t, map[string]string{"refused": "topic is not a mirror"}, resp.Failed())
}

func TestReverseAndStart_ReadsTheStatusOfTopicsOutsideConfigTopics(t *testing.T) {
	retrytest.Fast(t)
	api := &reverseAPI{t: t, status: map[string]string{"a": MirrorStatusActive, "b": MirrorStatusActive}}
	api.onReverse = func(a *reverseAPI, n int, topics []string, w http.ResponseWriter) {
		if n == 1 {
			a.status["a"] = MirrorStatusPendingSynchronize
			resetConnection(t, w)
			return
		}
		a.accept(topics, w)
	}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	config := testConfig(server.URL)
	config.Topics = []string{"b"}

	resp, err := NewConfluentCloudService(server.Client()).ReverseAndStartMirrorTopics(context.Background(), config, []string{"a", "b"})

	require.NoError(t, err)
	assert.Equal(t, [][]string{{"a", "b"}, {"b"}}, api.posts, "a is reversing and is not sent again, although Config.Topics does not list it")
	assert.ElementsMatch(t, []string{"a", "b"}, reverseNames(resp))
}

func TestReverseAndStart_IsNotCutOffAtTheRequestTimeout(t *testing.T) {
	retrytest.Fast(t)
	setTimeoutsForTest(t, 50*time.Millisecond, 5*time.Second)
	api := &reverseAPI{t: t, status: map[string]string{"a": MirrorStatusActive}}
	api.onReverse = func(a *reverseAPI, n int, topics []string, w http.ResponseWriter) {
		time.Sleep(150 * time.Millisecond) // the cluster takes a while to accept the batch
		a.accept(topics, w)
	}

	resp, err := runReverse(t, api, []string{"a"})

	require.NoError(t, err)
	assert.Len(t, api.posts, 1, "the reversal is sent once")
	assert.Zero(t, api.gets, "the reversal's own answer arrives, so the mirror status is not read")
	assert.Equal(t, []string{"a"}, reverseNames(resp))
}

func TestReverseAndStart_DoesNotRetryA400(t *testing.T) {
	retrytest.Fast(t)
	api := &reverseAPI{t: t, status: map[string]string{"a": MirrorStatusActive}}
	api.onReverse = func(a *reverseAPI, n int, topics []string, w http.ResponseWriter) {
		w.WriteHeader(http.StatusBadRequest)
	}

	_, err := runReverse(t, api, []string{"a"})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "400")
	assert.Len(t, api.posts, 1)
	assert.Zero(t, api.gets, "a rejected request is not followed by a status read")
}

func TestReverseAndStart_SendsNothingMoreWhenTheLostRequestReversedEverything(t *testing.T) {
	retrytest.Fast(t)
	api := &reverseAPI{t: t, status: map[string]string{"a": MirrorStatusActive, "b": MirrorStatusActive}}
	api.onReverse = func(a *reverseAPI, n int, topics []string, w http.ResponseWriter) {
		for _, topic := range topics {
			a.status[topic] = MirrorStatusPendingSynchronize
		}
		resetConnection(t, w)
	}

	resp, err := runReverse(t, api, []string{"a", "b"})

	require.NoError(t, err)
	assert.Len(t, api.posts, 1)
	assert.Equal(t, 1, api.gets)
	assert.Equal(t, []string{"a", "b"}, reverseNames(resp), "every topic is listed once")
	assert.Empty(t, resp.Failed())
}

func TestReverseAndStart_ReadsTheStatusAgainAfterASecondUnansweredRequest(t *testing.T) {
	retrytest.Fast(t)
	api := &reverseAPI{t: t, status: map[string]string{"a": MirrorStatusActive, "b": MirrorStatusActive, "c": MirrorStatusActive}}
	api.onReverse = func(a *reverseAPI, n int, topics []string, w http.ResponseWriter) {
		switch n {
		case 1:
			// The cluster accepted a, then the connection dropped before the answer.
			a.status["a"] = MirrorStatusPendingSynchronize
			resetConnection(t, w)
		case 2:
			// The resend's answer was lost too, after b was accepted.
			a.status["b"] = MirrorStatusPendingSynchronize
			resetConnection(t, w)
		default:
			a.accept(topics, w)
		}
	}

	resp, err := runReverse(t, api, []string{"a", "b", "c"})

	require.NoError(t, err)
	assert.Equal(t, [][]string{{"a", "b", "c"}, {"b", "c"}, {"c"}}, api.posts)
	assert.Equal(t, 2, api.gets, "the mirror status is read after each unanswered request")
	assert.ElementsMatch(t, []string{"a", "b", "c"}, reverseNames(resp))
	assert.Empty(t, resp.Failed())
}

func TestReverseAndStart_CheckBeforeResendPassingLetsTheResendGo(t *testing.T) {
	retrytest.Fast(t)
	api := &reverseAPI{t: t, status: map[string]string{"a": MirrorStatusActive}}
	api.onReverse = func(a *reverseAPI, n int, topics []string, w http.ResponseWriter) {
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		a.accept(topics, w)
	}
	var checksBeforePost []int
	check := func(context.Context) error {
		checksBeforePost = append(checksBeforePost, len(api.posts)+1)
		return nil
	}

	resp, err := runReverse(t, api, []string{"a"}, ReverseCheckBeforeResend(check))

	require.NoError(t, err)
	assert.Equal(t, [][]string{{"a"}, {"a"}}, api.posts)
	assert.Equal(t, []int{2}, checksBeforePost, "one check before the resent request; the caller checks before the first")
	assert.Equal(t, []string{"a"}, reverseNames(resp))
}

func TestTracing_ReverseAndStartMirrorTopics_IsASpanWithTheBatchSizeAndValidateOnly(t *testing.T) {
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
	size, _ := tracingtest.Attr(span, "kcp.batch.size")
	assert.Equal(t, int64(2), size.AsInt64())
	validateOnly, _ := tracingtest.Attr(span, "kcp.validate_only")
	assert.True(t, validateOnly.AsBool())
	tracingtest.AssertNoValues(t, spans, "orders", "payments")
}
