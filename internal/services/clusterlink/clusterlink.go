package clusterlink

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/confluentinc/kcp/internal/retry"
	"github.com/confluentinc/kcp/internal/tracing"
	"go.opentelemetry.io/otel/attribute"
)

// RequestTimeout bounds one REST request, response body included, so a request that hangs fails and is retried
// (internal/retry) instead of blocking the run.
const RequestTimeout = 30 * time.Second

// PromoteTimeout bounds one promote request. Confluent Cloud can take a while to accept a large batch, and a
// promote cut off while the cluster is still accepting it is resent and rejected topic by topic, so it gets
// longer than RequestTimeout.
const PromoteTimeout = 2 * time.Minute

// requestTimeout and promoteTimeout are the timeouts the requests use; tests shorten them.
var (
	requestTimeout = RequestTimeout
	promoteTimeout = PromoteTimeout
)

// httpStatusError is returned by doRequest/doPostRequest when the server
// responds with a non-success status code. Callers can use errors.As to
// branch on StatusCode (e.g. to distinguish 404 from 401).
type httpStatusError struct {
	StatusCode int
	Body       string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("unexpected status code %d: %s", e.StatusCode, e.Body)
}

// HTTPStatusCode lets internal/retry read the status without importing this package.
func (e *httpStatusError) HTTPStatusCode() int { return e.StatusCode }

// linkPath returns the escaped base path for the cluster link resource.
func linkPath(config Config) string {
	return fmt.Sprintf("/kafka/v3/clusters/%s/links/%s",
		url.PathEscape(config.ClusterID),
		url.PathEscape(config.LinkName))
}

// ClusterLink describes a Confluent Cloud cluster link as returned by
// GET /kafka/v3/clusters/{cluster_id}/links/{link_name}.
type ClusterLink struct {
	LinkName        string `json:"link_name"`
	LinkID          string `json:"link_id"`
	ClusterID       string `json:"cluster_id"`
	SourceClusterID string `json:"source_cluster_id"`
	LinkState       string `json:"link_state"`
	LinkError       string `json:"link_error,omitempty"`
	// RemoteClusterID is the other cluster of a bidirectional link, whose two
	// copies report a null source_cluster_id and destination_cluster_id.
	RemoteClusterID      string `json:"remote_cluster_id,omitempty"`
	DestinationClusterID string `json:"destination_cluster_id,omitempty"`
}

type MirrorLag struct {
	Partition             int `json:"partition"`
	Lag                   int `json:"lag"`
	LastSourceFetchOffset int `json:"last_source_fetch_offset"`
}

type MirrorTopic struct {
	MirrorTopicName string      `json:"mirror_topic_name"`
	SourceTopicName string      `json:"source_topic_name"`
	MirrorStatus    string      `json:"mirror_status"`
	MirrorLags      []MirrorLag `json:"mirror_lags"`
}

const (
	// Mirror topic status constants
	MirrorStatusActive = "ACTIVE"
	// MirrorStatusStopped is the terminal state once promotion/failover has
	// completed and the topic is a standalone writable topic. Promotion is
	// confirmed by waiting for this state; any other (transient) status is
	// treated as "not done yet".
	MirrorStatusStopped = "STOPPED"
	// MirrorStatusPendingStopped is the transient status a mirror holds after a
	// promote request is accepted but before it reaches STOPPED. Distinct from a
	// genuine failure: the promotion is in flight and will settle to STOPPED.
	MirrorStatusPendingStopped = "PENDING_STOPPED"
	// MirrorStatusPendingSynchronize and MirrorStatusPendingMirror are the
	// transient statuses of a reverse-and-start on a bidirectional link: the
	// copy being made writable synchronizes, the other starts mirroring.
	MirrorStatusPendingSynchronize = "PENDING_SYNCHRONIZE"
	MirrorStatusPendingMirror      = "PENDING_MIRROR"
	// MirrorStatusLinkFailed and MirrorStatusSourceUnavailable are a mirror its copy of the link reports cut off
	// from the other cluster: LINK_FAILED once the link has failed (an unresolvable bootstrap shows within
	// seconds), SOURCE_UNAVAILABLE once it is unavailable (an authentication failure shows only after
	// availability.check.ms x availability.check.consecutive.failure.threshold). Either is still read-only.
	MirrorStatusLinkFailed        = "LINK_FAILED"
	MirrorStatusSourceUnavailable = "SOURCE_UNAVAILABLE"
)

// Config holds cluster link configuration
type Config struct {
	RestEndpoint string
	ClusterID    string
	LinkName     string
	APIKey       string
	APISecret    string
	Topics       []string
	// Auth authenticates each REST request. When nil, requests fall back to
	// HTTP basic using APIKey/APISecret (so the existing migration-execute and
	// Confluent Cloud api-key callers keep working unchanged).
	Auth Authenticator
}

// authenticator returns the configured Authenticator, or a basic-auth fallback
// built from APIKey/APISecret when none is set.
func (c Config) authenticator() Authenticator {
	if c.Auth != nil {
		return c.Auth
	}
	return BasicAuth{Username: c.APIKey, Password: c.APISecret}
}

// Operation values accepted by AlterConfigs. They mirror the Confluent REST v3
// batch-alter conventions: SET writes the value, DELETE clears it back to the
// server-side default.
const (
	OperationSet    = "SET"
	OperationDelete = "DELETE"
)

// ConfigAlteration is one entry in a batch :alter request body. Operation must
// be OperationSet or OperationDelete; Value is ignored for DELETE.
type ConfigAlteration struct {
	Name      string `json:"name"`
	Value     string `json:"value"`
	Operation string `json:"operation"`
}

// promoteEntry is one topic in a promote response: accepted when ErrorCode is 0. It is an alias for the
// unnamed struct, so PromoteMirrorTopicsResponse.Data keeps its type.
type promoteEntry = struct {
	MirrorTopicName string `json:"mirror_topic_name"`
	ErrorMessage    string `json:"error_message,omitempty"`
	ErrorCode       int    `json:"error_code,omitempty"`
}

type PromoteMirrorTopicsResponse struct {
	Data []promoteEntry `json:"data"`
}

// Service defines cluster link operations.
//
// Lifecycle operations (CreateClusterLink) are intentionally NOT part of this
// interface — they live on *ConfluentCloudService directly, because they are
// setup operations rather than ongoing monitoring.
type Service interface {
	GetClusterLink(ctx context.Context, config Config) (*ClusterLink, error)
	ListMirrorTopics(ctx context.Context, config Config) ([]MirrorTopic, error)
	ListConfigs(ctx context.Context, config Config) (map[string]string, error)
	ValidateTopics(topics []string, clusterLinkTopics []string) error
	PromoteMirrorTopics(ctx context.Context, config Config, topicNames []string, opts ...PromoteOption) (*PromoteMirrorTopicsResponse, error)

	// CreateMirrorTopic creates a mirror topic on the link via POST .../mirrors.
	CreateMirrorTopic(ctx context.Context, config Config, sourceTopic, mirrorTopic string) error

	// ListTopics returns the names of all topics on the cluster via
	// GET /kafka/v3/clusters/{cluster_id}/topics.
	ListTopics(ctx context.Context, config Config) ([]string, error)

	// CreateTopic creates a plain (non-mirror) topic via
	// POST /kafka/v3/clusters/{cluster_id}/topics.
	CreateTopic(ctx context.Context, config Config, req CreateTopicRequest) error

	// AlterConfigs applies the given alterations to the cluster link's configs.
	//
	// IMPORTANT: this method is NOT atomic across multiple alterations. The
	// implementation iterates the slice and issues one network call per entry,
	// short-circuiting on the first error. On mid-batch failure, alterations
	// before the failing index are already persisted server-side; alterations
	// at and after the failing index are NOT applied. The returned error does
	// not identify which entries succeeded — callers that need batch
	// atomicity must implement compensation themselves, or call this method
	// with a single alteration at a time.
	AlterConfigs(ctx context.Context, config Config, alterations []ConfigAlteration) error
}

// HTTPClient interface for HTTP operations
type HTTPClient interface {
	Do(req *http.Request) (*http.Response, error)
}

// ConfluentCloudService implements cluster link operations using Confluent Cloud REST API
type ConfluentCloudService struct {
	httpClient HTTPClient
}

// NewConfluentCloudService creates a new cluster link service
func NewConfluentCloudService(httpClient HTTPClient) *ConfluentCloudService {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &ConfluentCloudService{
		httpClient: httpClient,
	}
}

// GetClusterLink fetches the cluster link resource. Translates common
// failure statuses (404, 401/403) into user-facing messages so callers can
// surface actionable errors to the CLI.
func (s *ConfluentCloudService) GetClusterLink(ctx context.Context, config Config) (*ClusterLink, error) {
	var link ClusterLink
	if err := s.doRequest(ctx, config, linkPath(config), &link); err != nil {
		var statusErr *httpStatusError
		if errors.As(err, &statusErr) {
			switch statusErr.StatusCode {
			case http.StatusNotFound:
				return nil, fmt.Errorf("cluster link %q not found on cluster %s: %w", config.LinkName, config.ClusterID, ErrLinkNotFound)
			case http.StatusUnauthorized, http.StatusForbidden:
				return nil, fmt.Errorf("authentication failed (status %d) — verify the target REST credentials", statusErr.StatusCode)
			}
		}
		return nil, fmt.Errorf("failed to get cluster link: %w", err)
	}
	return &link, nil
}

func (s *ConfluentCloudService) ListMirrorTopics(ctx context.Context, config Config) (mirrors []MirrorTopic, err error) {
	ctx, span := tracing.Start(ctx, tracerName, "clusterlink.list_mirror_topics")
	defer func() {
		span.SetAttributes(attribute.Int("kcp.mirrors", len(mirrors)))
		tracing.End(span, err)
	}()
	path := linkPath(config) + "/mirrors"

	var response struct {
		Data []MirrorTopic `json:"data"`
	}

	if err := s.doRequest(ctx, config, path, &response); err != nil {
		return nil, fmt.Errorf("failed to list cluster link mirror topics: %w", err)
	}

	// If no topics specified, return all
	if len(config.Topics) == 0 {
		return response.Data, nil
	}

	// Filter for specified topics only
	migrationTopics := make([]MirrorTopic, 0, len(config.Topics))
	for _, topic := range response.Data {
		if slices.Contains(config.Topics, topic.MirrorTopicName) {
			migrationTopics = append(migrationTopics, topic)
		}
	}

	return migrationTopics, nil
}

// ListClusterLinks returns the names of every cluster link on the cluster
// (GET /kafka/v3/clusters/{cluster_id}/links). config.LinkName is ignored.
func (s *ConfluentCloudService) ListClusterLinks(ctx context.Context, config Config) ([]string, error) {
	path := fmt.Sprintf("/kafka/v3/clusters/%s/links", url.PathEscape(config.ClusterID))

	var response struct {
		Data []struct {
			LinkName string `json:"link_name"`
		} `json:"data"`
	}
	if err := s.doRequest(ctx, config, path, &response); err != nil {
		return nil, fmt.Errorf("failed to list cluster links: %w", err)
	}

	names := make([]string, 0, len(response.Data))
	for _, l := range response.Data {
		// Skip empty-named entries. cp-server lists UNMANAGED_SOURCE records with an
		// empty link_name after a source-initiated link is deleted; an empty name is
		// never an addressable resource ("/links//..." is a malformed 400 path), so
		// filter it here at the API boundary rather than in every caller.
		if l.LinkName == "" {
			continue
		}
		names = append(names, l.LinkName)
	}
	return names, nil
}

// ListConfigs retrieves cluster link configurations
func (s *ConfluentCloudService) ListConfigs(ctx context.Context, config Config) (map[string]string, error) {
	path := linkPath(config) + "/configs"

	var response struct {
		Data []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"data"`
	}

	if err := s.doRequest(ctx, config, path, &response); err != nil {
		return nil, fmt.Errorf("failed to list cluster link configs: %w", err)
	}

	configs := make(map[string]string, len(response.Data))
	for _, cfg := range response.Data {
		configs[cfg.Name] = cfg.Value
	}

	return configs, nil
}

// ValidateTopics validates that all specified topics exist in cluster link
func (s *ConfluentCloudService) ValidateTopics(topics []string, clusterLinkTopics []string) error {
	for _, topic := range topics {
		if !slices.Contains(clusterLinkTopics, topic) {
			return fmt.Errorf("topic %s not found in cluster link", topic)
		}
	}
	return nil
}

// AlterConfigs applies a batch of cluster link config alterations.
//
// The Confluent Platform Kafka REST v3 API exposes per-config endpoints
// rather than a batch :alter resource (verified against CP 8.x where POST
// /configs:alter returns 405). SET maps to PUT /configs/{name} with
// {"value": ...}, DELETE maps to DELETE /configs/{name}. We iterate the
// batch client-side to provide a stable interface above the
// version-dependent shape — first error short-circuits and is returned.
//
// NOT atomic: alterations before the failing index are already persisted
// server-side. The returned error does not identify the partition between
// applied and skipped entries. See the Service interface doc.
//
// Empty alterations short-circuit without a network call. 404 / 401 / 403
// translate to actionable messages matching GetClusterLink's style.
func (s *ConfluentCloudService) AlterConfigs(ctx context.Context, config Config, alterations []ConfigAlteration) error {
	if len(alterations) == 0 {
		return nil
	}

	for _, a := range alterations {
		path := linkPath(config) + "/configs/" + url.PathEscape(a.Name)
		var err error
		switch a.Operation {
		case OperationSet:
			body := struct {
				Value string `json:"value"`
			}{Value: a.Value}
			err = s.doPutRequest(ctx, config, path, body)
		case OperationDelete:
			err = s.doDeleteRequest(ctx, config, path)
		default:
			return fmt.Errorf("unsupported AlterConfigs operation %q for %s", a.Operation, a.Name)
		}
		if err != nil {
			return translateAlterError(config, a, err)
		}
	}
	return nil
}

func translateAlterError(config Config, alteration ConfigAlteration, err error) error {
	var statusErr *httpStatusError
	if errors.As(err, &statusErr) {
		switch statusErr.StatusCode {
		case http.StatusNotFound:
			return fmt.Errorf("cluster link %q not found on cluster %s (while %s %q)", config.LinkName, config.ClusterID, alteration.Operation, alteration.Name)
		case http.StatusUnauthorized, http.StatusForbidden:
			// Names the credential rather than a flag or a manifest field: this
			// package is shared with `kcp migration resources`, where the same credential
			// arrives under a different key.
			return fmt.Errorf("authentication failed (status %d) while %s %q on cluster link %q — verify the destination cluster API key and secret", statusErr.StatusCode, alteration.Operation, alteration.Name, config.LinkName)
		}
	}
	return fmt.Errorf("failed to %s cluster link config %q on link %q: %w", alteration.Operation, alteration.Name, config.LinkName, err)
}

// PromoteMirrorTopics promotes the named mirror topics. A promote that fails on a connection error, a timeout,
// or a 429, 502, 503 or 504 may still have reached the cluster, so it is never resent blindly: the mirror
// status is read again, topics now PENDING_STOPPED or STOPPED count as accepted, and only the rest are sent
// again, within the retry budget (internal/retry). The response lists every topic once: those accepted by an
// earlier request whose answer was lost with error code 0, the rest as the last request answered them.
// CheckBeforeResend runs a caller's check immediately before each request sent again.
func (s *ConfluentCloudService) PromoteMirrorTopics(ctx context.Context, config Config, topicNames []string, opts ...PromoteOption) (_ *PromoteMirrorTopicsResponse, err error) {
	ctx, span := tracing.Start(ctx, tracerName, "clusterlink.promote_mirror_topics", attribute.Int("kcp.batch.size", len(topicNames)))
	defer func() { tracing.End(span, err) }()
	if len(topicNames) == 0 {
		return &PromoteMirrorTopicsResponse{}, nil
	}

	o := ApplyPromoteOptions(opts...)
	resp, err := s.sendMirrorAction(ctx, config, topicNames, mirrorAction{
		name:         "promote",
		retryOp:      "rest.promote",
		path:         "/mirrors:promote",
		accepted:     []string{MirrorStatusPendingStopped, MirrorStatusStopped},
		beforeResend: o.BeforeResend,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to promote mirror topics: %w", err)
	}
	return resp, nil
}

// mirrorAction is a mirror-topic request whose answer can be lost after the cluster acted on it.
type mirrorAction struct {
	name         string   // in error text
	retryOp      string   // internal/retry operation name
	path         string   // under the link path, including any query
	accepted     []string // mirror statuses that show a lost request was acted on; nil means resend in full
	beforeResend func(ctx context.Context) error
}

// sendMirrorAction sends topicNames once and, after a retryable failure, resends only the topics the cluster
// did not act on: a lost answer may still have been acted on, so the mirror status is read first.
func (s *ConfluentCloudService) sendMirrorAction(ctx context.Context, config Config, topicNames []string, a mirrorAction) (*PromoteMirrorTopicsResponse, error) {
	merged := &PromoteMirrorTopicsResponse{}
	pending := topicNames
	unanswered := false
	sent := false
	err := retry.Do(ctx, a.retryOp, func(ctx context.Context) error {
		if unanswered && a.accepted != nil {
			still, err := s.notYetActedOn(ctx, config, pending, a, merged)
			if err != nil {
				return err
			}
			pending, unanswered = still, false
			if len(pending) == 0 {
				return nil
			}
		}
		if sent && a.beforeResend != nil {
			// The backoff before a resend leaves time for the world to change; a failed check is not retried.
			if err := a.beforeResend(ctx); err != nil {
				return err
			}
		}
		sent = true
		body := struct {
			MirrorTopicNames []string `json:"mirror_topic_names"`
		}{MirrorTopicNames: pending}
		var resp PromoteMirrorTopicsResponse
		if err := s.doPostRequest(ctx, config, linkPath(config)+a.path, promoteTimeout, body, &resp); err != nil {
			unanswered = retry.Retryable(err)
			return err
		}
		merged.Data = append(merged.Data, resp.Data...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return merged, nil
}

// PromoteOption configures one PromoteMirrorTopics call.
type PromoteOption func(*PromoteOptions)

// PromoteOptions holds what a call's PromoteOption values set. Implementations of Service read it with
// ApplyPromoteOptions.
type PromoteOptions struct {
	// BeforeResend, if set, runs immediately before each promote request sent again (see CheckBeforeResend).
	BeforeResend func(ctx context.Context) error
}

// ApplyPromoteOptions returns the options opts set.
func ApplyPromoteOptions(opts ...PromoteOption) PromoteOptions {
	var o PromoteOptions
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// CheckBeforeResend runs check immediately before each promote request PromoteMirrorTopics sends again after a
// retryable failure. The first request is the caller's to check. A promote is irreversible, so a check that
// fails stops the call with no further request: its error is returned (wrapped) and is not retried, unless
// internal/retry would retry it itself.
func CheckBeforeResend(check func(ctx context.Context) error) PromoteOption {
	return func(o *PromoteOptions) { o.BeforeResend = check }
}

// notYetActedOn reads the mirror status after a request whose answer was lost. Topics in pending now in one of
// a.accepted were accepted by that request and are added to merged; the rest are returned to be sent again.
func (s *ConfluentCloudService) notYetActedOn(ctx context.Context, config Config, pending []string, a mirrorAction, merged *PromoteMirrorTopicsResponse) ([]string, error) {
	unfiltered := config
	unfiltered.Topics = nil // ListMirrorTopics filters by Config.Topics; pending may hold topics outside it
	mirrors, err := s.ListMirrorTopics(ctx, unfiltered)
	if err != nil {
		return nil, fmt.Errorf("reading mirror status after a %s request went unanswered: %w", a.name, err)
	}
	status := make(map[string]string, len(mirrors))
	for _, m := range mirrors {
		status[m.MirrorTopicName] = m.MirrorStatus
	}
	var still []string
	for _, topic := range pending {
		if slices.Contains(a.accepted, status[topic]) {
			merged.Data = append(merged.Data, promoteEntry{MirrorTopicName: topic})
		} else {
			still = append(still, topic)
		}
	}
	return still, nil
}

// CreateMirrorTopic creates a mirror topic on the link. mirrorTopic must equal
// prefix+sourceTopic when the link has a cluster.link.prefix (the API enforces
// begins-with). Pass mirrorTopic == sourceTopic when there is no prefix.
func (s *ConfluentCloudService) CreateMirrorTopic(ctx context.Context, config Config, sourceTopic, mirrorTopic string) error {
	path := linkPath(config) + "/mirrors"
	body := struct {
		SourceTopicName string `json:"source_topic_name"`
		MirrorTopicName string `json:"mirror_topic_name,omitempty"`
	}{SourceTopicName: sourceTopic, MirrorTopicName: mirrorTopic}
	if err := s.doPostRequestExpectStatus(ctx, config, path, body); err != nil {
		var statusErr *httpStatusError
		if errors.As(err, &statusErr) {
			switch statusErr.StatusCode {
			case http.StatusUnauthorized, http.StatusForbidden:
				return fmt.Errorf("authentication failed (status %d) creating mirror topic %q on link %q", statusErr.StatusCode, sourceTopic, config.LinkName)
			}
		}
		return fmt.Errorf("failed to create mirror topic %q on link %q: %w", sourceTopic, config.LinkName, err)
	}
	return nil
}

// CreateTopicRequest describes a plain (non-mirror) topic to create on a cluster.
// CreateTopicRequest describes a plain (non-mirror) topic to create on a cluster.
// Replication factor is deliberately NOT included: KCP never specifies it, so the
// target cluster applies its own default. Confluent Cloud requires RF=3 and
// rejects any explicit other value (40002), and a self-managed CP target may have
// fewer brokers than the source — forwarding the source's RF would fail either.
type CreateTopicRequest struct {
	Name       string
	Partitions int
	Configs    map[string]string
}

func (s *ConfluentCloudService) ListTopics(ctx context.Context, config Config) ([]string, error) {
	var resp struct {
		Data []struct {
			TopicName string `json:"topic_name"`
		} `json:"data"`
	}
	path := fmt.Sprintf("/kafka/v3/clusters/%s/topics", url.PathEscape(config.ClusterID))
	if err := s.doRequest(ctx, config, path, &resp); err != nil {
		return nil, fmt.Errorf("failed to list topics: %w", err)
	}
	names := make([]string, len(resp.Data))
	for i, d := range resp.Data {
		names[i] = d.TopicName
	}
	return names, nil
}

// GetTopicPartitionCount returns the partitions_count of a single topic via
// GET /kafka/v3/clusters/{cluster_id}/topics/{topic_name}. Used by the
// newTopics reconciler to detect partition-count drift on existing target
// topics.
func (s *ConfluentCloudService) GetTopicPartitionCount(ctx context.Context, config Config, topic string) (int, error) {
	var resp struct {
		PartitionsCount int `json:"partitions_count"`
	}
	path := fmt.Sprintf("/kafka/v3/clusters/%s/topics/%s",
		url.PathEscape(config.ClusterID), url.PathEscape(topic))
	if err := s.doRequest(ctx, config, path, &resp); err != nil {
		return 0, fmt.Errorf("failed to get partition count for topic %q: %w", topic, err)
	}
	return resp.PartitionsCount, nil
}

func (s *ConfluentCloudService) CreateTopic(ctx context.Context, config Config, req CreateTopicRequest) error {
	type cfgEntry struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	keys := make([]string, 0, len(req.Configs))
	for k := range req.Configs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	cfgs := make([]cfgEntry, 0, len(req.Configs))
	for _, k := range keys {
		cfgs = append(cfgs, cfgEntry{Name: k, Value: req.Configs[k]})
	}
	// replication_factor is intentionally omitted so the target cluster applies
	// its default (CC → 3; CP → broker default.replication.factor).
	body := struct {
		TopicName       string     `json:"topic_name"`
		PartitionsCount int        `json:"partitions_count"`
		Configs         []cfgEntry `json:"configs,omitempty"`
	}{req.Name, req.Partitions, cfgs}

	path := fmt.Sprintf("/kafka/v3/clusters/%s/topics", url.PathEscape(config.ClusterID))
	if err := s.doPostRequestExpectStatus(ctx, config, path, body); err != nil {
		return fmt.Errorf("failed to create topic %q: %w", req.Name, err)
	}
	return nil
}

// doRequest performs an authenticated HTTP GET request to Confluent Cloud API, and again after a connection
// error, a timeout, or a 429, 502, 503 or 504 (internal/retry). Non-2xx responses are returned as
// *httpStatusError so callers can branch on the status code.
func (s *ConfluentCloudService) doRequest(ctx context.Context, config Config, path string, result interface{}) error {
	return retry.Do(ctx, "rest.get", func(ctx context.Context) error {
		return s.getOnce(ctx, config, path, result)
	}, retry.WithAttributes(attribute.String("kcp.retry.endpoint", endpointOf(path))))
}

// getOnce is one attempt of doRequest.
func (s *ConfluentCloudService) getOnce(ctx context.Context, config Config, path string, result interface{}) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, config.RestEndpoint+path, nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	config.authenticator().Apply(req)

	start := time.Now()
	res, err := s.httpClient.Do(req)
	if err != nil {
		slog.Debug("confluent cloud request failed", "method", http.MethodGet, "path", path, "ms", time.Since(start).Milliseconds(), "error", err)
		return fmt.Errorf("failed to execute request: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	slog.Debug("confluent cloud request", "method", http.MethodGet, "path", path, "status", res.StatusCode, "ms", time.Since(start).Milliseconds())

	if res.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(res.Body)
		return &httpStatusError{StatusCode: res.StatusCode, Body: string(body)}
	}

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return fmt.Errorf("failed to read response: %w", err)
	}

	if err := json.Unmarshal(body, result); err != nil {
		return fmt.Errorf("failed to unmarshal response: %w", err)
	}

	return nil
}

// doPostRequest performs an authenticated HTTP POST request to Confluent Cloud API, bounded by timeout.
func (s *ConfluentCloudService) doPostRequest(ctx context.Context, config Config, path string, timeout time.Duration, requestBody interface{}, result interface{}) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	jsonBody, err := json.Marshal(requestBody)
	if err != nil {
		return fmt.Errorf("failed to marshal request body: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, config.RestEndpoint+path, bytes.NewBuffer(jsonBody))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	config.authenticator().Apply(req)
	req.Header.Set("Content-Type", "application/json")

	start := time.Now()
	res, err := s.httpClient.Do(req)
	if err != nil {
		slog.Debug("confluent cloud request failed", "method", http.MethodPost, "path", path, "ms", time.Since(start).Milliseconds(), "error", err)
		return fmt.Errorf("failed to execute request: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	slog.Debug("confluent cloud request", "method", http.MethodPost, "path", path, "status", res.StatusCode, "ms", time.Since(start).Milliseconds())

	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusNoContent {
		body, _ := io.ReadAll(res.Body)
		return &httpStatusError{StatusCode: res.StatusCode, Body: string(body)}
	}

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return fmt.Errorf("failed to read response: %w", err)
	}

	if len(body) > 0 && result != nil {
		if err := json.Unmarshal(body, result); err != nil {
			return fmt.Errorf("failed to unmarshal response: %w", err)
		}
	}

	return nil
}

// doPutRequest performs an authenticated HTTP PUT, and again after a connection error, a timeout, or a 429,
// 502, 503 or 504 (internal/retry): AlterConfigs uses it to SET one config key, which is idempotent. Treats 200
// and 204 as success.
func (s *ConfluentCloudService) doPutRequest(ctx context.Context, config Config, path string, requestBody interface{}) error {
	return retry.Do(ctx, "rest.put", func(ctx context.Context) error {
		return s.putOnce(ctx, config, path, requestBody)
	}, retry.WithAttributes(attribute.String("kcp.retry.endpoint", endpointOf(path))))
}

// putOnce is one attempt of doPutRequest.
func (s *ConfluentCloudService) putOnce(ctx context.Context, config Config, path string, requestBody interface{}) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	jsonBody, err := json.Marshal(requestBody)
	if err != nil {
		return fmt.Errorf("failed to marshal request body: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, config.RestEndpoint+path, bytes.NewBuffer(jsonBody))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	config.authenticator().Apply(req)
	req.Header.Set("Content-Type", "application/json")

	start := time.Now()
	res, err := s.httpClient.Do(req)
	if err != nil {
		slog.Debug("confluent cloud request failed", "method", http.MethodPut, "path", path, "ms", time.Since(start).Milliseconds(), "error", err)
		return fmt.Errorf("failed to execute request: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
	}()
	slog.Debug("confluent cloud request", "method", http.MethodPut, "path", path, "status", res.StatusCode, "ms", time.Since(start).Milliseconds())

	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusNoContent {
		body, _ := io.ReadAll(res.Body)
		return &httpStatusError{StatusCode: res.StatusCode, Body: string(body)}
	}
	return nil
}

// doDeleteRequest performs an authenticated HTTP DELETE. Used by AlterConfigs
// to reset a single config key to its server-side default.
func (s *ConfluentCloudService) doDeleteRequest(ctx context.Context, config Config, path string) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, config.RestEndpoint+path, nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	config.authenticator().Apply(req)

	start := time.Now()
	res, err := s.httpClient.Do(req)
	if err != nil {
		slog.Debug("confluent cloud request failed", "method", http.MethodDelete, "path", path, "ms", time.Since(start).Milliseconds(), "error", err)
		return fmt.Errorf("failed to execute request: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
	}()
	slog.Debug("confluent cloud request", "method", http.MethodDelete, "path", path, "status", res.StatusCode, "ms", time.Since(start).Milliseconds())

	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusNoContent {
		body, _ := io.ReadAll(res.Body)
		return &httpStatusError{StatusCode: res.StatusCode, Body: string(body)}
	}
	return nil
}

func ClassifyMirrorTopics(mirrors []MirrorTopic) (topicNames []string, inactiveTopics []string) {
	for _, mirror := range mirrors {
		topicNames = append(topicNames, mirror.MirrorTopicName)
		if mirror.MirrorStatus != MirrorStatusActive {
			inactiveTopics = append(inactiveTopics, fmt.Sprintf("%s (status: %s)",
				mirror.MirrorTopicName, mirror.MirrorStatus))
		}
	}
	return topicNames, inactiveTopics
}

// GetActiveTopicsWithZeroLag returns topic names that are active and have zero lag across all partitions
func GetActiveTopicsWithZeroLag(mirrors []MirrorTopic) []string {
	var result []string
	for _, mirror := range mirrors {
		if mirror.MirrorStatus != MirrorStatusActive {
			continue
		}

		// Check if all partitions have zero lag
		allZeroLag := true
		for _, lag := range mirror.MirrorLags {
			if lag.Lag != 0 {
				allZeroLag = false
				break
			}
		}

		if allZeroLag {
			result = append(result, mirror.MirrorTopicName)
		}
	}
	return result
}

// HasActiveTopicsWithNonZeroLag checks if there are any active topics with non-zero lag
func HasActiveTopicsWithNonZeroLag(mirrors []MirrorTopic) bool {
	for _, mirror := range mirrors {
		if mirror.MirrorStatus != MirrorStatusActive {
			continue
		}
		for _, lag := range mirror.MirrorLags {
			slog.Debug("mirror topic", "topic", mirror.MirrorTopicName, "lag", lag.Lag, "partition", lag.Partition)
			if lag.Lag != 0 {
				return true
			}

		}
	}
	return false
}

// CountActiveMirrorTopics returns the count of active mirror topics
func CountActiveMirrorTopics(mirrors []MirrorTopic) int {
	count := 0
	for _, mirror := range mirrors {
		if mirror.MirrorStatus == MirrorStatusActive {
			count++
		}
	}
	return count
}

// ErrLinkExists is returned by CreateClusterLink when the target reports the
// link already exists. The reconcile model reads first so this is normally
// avoided; it is a belt-and-braces signal for the read-write race (§8.6).
var ErrLinkExists = errors.New("cluster link already exists")

// ErrLinkNotFound is returned (wrapped) by GetClusterLink when the target has
// no link of that name (HTTP 404), so callers can branch with errors.Is.
var ErrLinkNotFound = errors.New("cluster link not found")

// SourceTLSMaterial is inline PEM for the link's TLS connection to the source:
// the CA to trust the source (SSL/SASL_SSL) and, for mTLS, the client cert+key.
type SourceTLSMaterial struct {
	CACertPEM     string
	ClientCertPEM string // "" unless mTLS
	ClientKeyPEM  string // "" unless mTLS
}

// CreateClusterLinkRequest describes a destination-initiated cluster link:
// security.protocol plus optional SASL (mechanism + JAAS) and TLS material
// (SourceTLS), all derived from the source credentials.
type CreateClusterLinkRequest struct {
	SourceClusterID        string
	SourceBootstrapServers []string
	SecurityProtocol       string             // PLAINTEXT | SSL | SASL_SSL | SASL_PLAINTEXT
	SaslMechanism          string             // optional (SASL_*)
	SaslJaasConfig         string             // required when SaslMechanism is set (SASL_*)
	SourceTLS              *SourceTLSMaterial // optional: truststore (CA) and, for mTLS, keystore (client cert+key), as inline PEM
	Configs                map[string]string  // optional overrides from manifest spec.clusterLink.configs
	LinkMode               string             // DESTINATION (default when empty) | SOURCE
	ConnectionMode         string             // "" (omit, default) | INBOUND | OUTBOUND
}

// linkConfigEntry is one {name,value} pair in a create-link request body.
type linkConfigEntry struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// CreateClusterLink issues POST /kafka/v3/clusters/{ClusterID}/links/?link_name={LinkName}.
// Body shape matches the proven Terraform path (hcl/confluent/cluster_link.go).
func (s *ConfluentCloudService) CreateClusterLink(ctx context.Context, config Config, req CreateClusterLinkRequest) error {
	if req.SaslMechanism != "" && req.SaslJaasConfig == "" {
		return fmt.Errorf("SaslJaasConfig is required when SaslMechanism is set (link %q)", config.LinkName)
	}
	if req.SourceTLS != nil && (req.SourceTLS.ClientCertPEM == "") != (req.SourceTLS.ClientKeyPEM == "") {
		return fmt.Errorf("SourceTLS: ClientCertPEM and ClientKeyPEM must both be set or both empty (link %q)", config.LinkName)
	}
	// Assemble link configs. Derived defaults are added first; explicit
	// req.Configs then override any of them by name (so a single config key
	// never appears twice in the request body). This lets the manifest point
	// the link at the source's network-reachable address — which can differ
	// from the address KCP itself used to read the source — by overriding
	// bootstrap.servers.
	ordered := []string{}
	values := map[string]string{}
	put := func(name, value string) {
		if _, seen := values[name]; !seen {
			ordered = append(ordered, name)
		}
		values[name] = value
	}
	put("bootstrap.servers", strings.Join(req.SourceBootstrapServers, ","))
	linkMode := req.LinkMode
	if linkMode == "" {
		linkMode = "DESTINATION"
	}
	put("link.mode", linkMode)
	if req.ConnectionMode != "" {
		put("connection.mode", req.ConnectionMode)
	}
	if req.SecurityProtocol != "" {
		put("security.protocol", req.SecurityProtocol)
	}
	if req.SaslMechanism != "" {
		put("sasl.mechanism", req.SaslMechanism)
		put("sasl.jaas.config", req.SaslJaasConfig)
	}
	if req.SourceTLS != nil {
		if req.SourceTLS.CACertPEM != "" {
			put("ssl.truststore.type", "PEM")
			put("ssl.truststore.certificates", req.SourceTLS.CACertPEM)
		}
		if req.SourceTLS.ClientCertPEM != "" {
			put("ssl.keystore.type", "PEM")
			put("ssl.keystore.certificate.chain", req.SourceTLS.ClientCertPEM)
			put("ssl.keystore.key", req.SourceTLS.ClientKeyPEM)
		}
	}
	// req.Configs is an operator escape hatch for advanced link settings and
	// for overriding bootstrap.servers (see above). Callers should not use it to
	// override the protocol-defining keys (link.mode, security.protocol,
	// sasl.mechanism, sasl.jaas.config), which are set from the typed request
	// fields; doing so is unsupported and may conflict with validation.
	overrideKeys := make([]string, 0, len(req.Configs))
	for k := range req.Configs {
		overrideKeys = append(overrideKeys, k)
	}
	slices.Sort(overrideKeys) // deterministic order for newly-added keys
	for _, k := range overrideKeys {
		put(k, req.Configs[k])
	}
	configs := make([]linkConfigEntry, len(ordered))
	for i, name := range ordered {
		configs[i] = linkConfigEntry{Name: name, Value: values[name]}
	}

	// source_cluster_id is omitted entirely when empty: a source-initiated link's
	// SOURCE-side object must not carry it (only the DESTINATION-side object,
	// which sets connection.mode=INBOUND, identifies the source cluster id).
	body := struct {
		SourceClusterID string            `json:"source_cluster_id,omitempty"`
		Configs         []linkConfigEntry `json:"configs"`
	}{SourceClusterID: req.SourceClusterID, Configs: configs}

	// Create uses .../links/?link_name=NAME (linkPath embeds the name in the
	// path, which is what GET/DELETE want — so build the create path explicitly).
	createPath := fmt.Sprintf("/kafka/v3/clusters/%s/links/?link_name=%s",
		url.PathEscape(config.ClusterID), url.QueryEscape(config.LinkName))

	if err := s.doPostRequestExpectStatus(ctx, config, createPath, body); err != nil {
		var statusErr *httpStatusError
		if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusConflict {
			return ErrLinkExists
		}
		return fmt.Errorf("failed to create cluster link %q on cluster %s: %w", config.LinkName, config.ClusterID, err)
	}
	return nil
}

// GetKafkaClusterID returns the (single) Kafka cluster id from
// GET /kafka/v3/clusters. Confluent Server exposes exactly one entry.
func (s *ConfluentCloudService) GetKafkaClusterID(ctx context.Context, config Config) (string, error) {
	var resp struct {
		Data []struct {
			ClusterID string `json:"cluster_id"`
		} `json:"data"`
	}
	if err := s.doRequest(ctx, config, "/kafka/v3/clusters", &resp); err != nil {
		return "", fmt.Errorf("failed to list kafka clusters: %w", err)
	}
	if len(resp.Data) == 0 {
		return "", fmt.Errorf("no kafka cluster returned by %s/kafka/v3/clusters", config.RestEndpoint)
	}
	return resp.Data[0].ClusterID, nil
}

// doPostRequestExpectStatus posts a body and treats 200/201/204 as success,
// returning *httpStatusError otherwise. (doPostRequest unmarshals a result and
// only accepts 200/204; create returns 201 with no body we need.)
func (s *ConfluentCloudService) doPostRequestExpectStatus(ctx context.Context, config Config, path string, requestBody any) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	jsonBody, err := json.Marshal(requestBody)
	if err != nil {
		return fmt.Errorf("failed to marshal request body: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, config.RestEndpoint+path, bytes.NewBuffer(jsonBody))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	config.authenticator().Apply(req)
	req.Header.Set("Content-Type", "application/json")

	res, err := s.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to execute request: %w", err)
	}
	defer func() { _, _ = io.Copy(io.Discard, res.Body); _ = res.Body.Close() }()

	switch res.StatusCode {
	case http.StatusOK, http.StatusCreated, http.StatusNoContent:
		return nil
	default:
		b, _ := io.ReadAll(res.Body)
		return &httpStatusError{StatusCode: res.StatusCode, Body: string(b)}
	}
}

// endpointOf is path with the cluster, link, topic and mirror names in it replaced by placeholders, so a span
// attribute can say which endpoint a request hit without carrying a topic name.
func endpointOf(path string) string {
	parts := strings.Split(path, "/")
	for i := 1; i < len(parts); i++ {
		switch parts[i-1] {
		case "clusters":
			parts[i] = "{cluster}"
		case "links":
			parts[i] = "{link}"
		case "topics":
			parts[i] = "{topic}"
		case "mirrors":
			parts[i] = "{mirror}"
		}
	}
	return strings.Join(parts, "/")
}
