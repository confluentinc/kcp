package clusterlink

import (
	"context"
	"fmt"

	"github.com/confluentinc/kcp/internal/retry"
	"github.com/confluentinc/kcp/internal/tracing"
	"go.opentelemetry.io/otel/attribute"
)

// ReverseMirrorTopicsResponse is the answer to a reverse-and-start request: one entry per topic, accepted when
// it carries no error.
type ReverseMirrorTopicsResponse struct {
	Data []promoteEntry `json:"data"`
}

// Failed returns the topics the cluster refused, with their error messages, or the error code when a refusal
// carries no message.
func (r *ReverseMirrorTopicsResponse) Failed() map[string]string {
	failed := map[string]string{}
	for _, d := range r.Data {
		if d.ErrorCode != 0 || d.ErrorMessage != "" {
			msg := d.ErrorMessage
			if msg == "" {
				msg = fmt.Sprintf("error code %d", d.ErrorCode)
			}
			failed[d.MirrorTopicName] = msg
		}
	}
	return failed
}

// ReverseOptions holds what a call's ReverseOption values set.
type ReverseOptions struct {
	// BeforeResend, if set, runs immediately before each reverse request sent again.
	BeforeResend func(ctx context.Context) error
	// ValidateOnly asks the cluster to check the reversal without performing it.
	ValidateOnly bool
}

// ReverseOption configures one ReverseAndStartMirrorTopics call.
type ReverseOption func(*ReverseOptions)

// ReverseValidateOnly sends the request with validate_only=true: the cluster answers per topic whether it would
// reverse it, and reverses nothing.
func ReverseValidateOnly() ReverseOption {
	return func(o *ReverseOptions) { o.ValidateOnly = true }
}

// ReverseCheckBeforeResend runs check immediately before each reverse request sent again after a retryable
// failure. The first request is the caller's to check. A check that fails stops the call with no further
// request: its error is returned (wrapped) and is not retried, unless internal/retry would retry it itself.
func ReverseCheckBeforeResend(check func(ctx context.Context) error) ReverseOption {
	return func(o *ReverseOptions) { o.BeforeResend = check }
}

// ReverseAndStartMirrorTopics reverses the named mirror topics on a bidirectional link: config's copy becomes
// writable and the other copy starts mirroring from it. A request that fails on a connection error, a timeout,
// or a 429, 502, 503 or 504 may still have reached the cluster, so it is never resent blindly: the mirror status
// on config's copy is read again, topics now PENDING_SYNCHRONIZE, PENDING_STOPPED or STOPPED count as accepted,
// and only the rest are sent again, within the retry budget (internal/retry). The response lists every topic
// once: those accepted by an earlier request whose answer was lost with no error, the rest as the last request
// answered them.
//
// A validate-only request changes nothing on the cluster, so after a lost answer the full list is sent again
// with no status read.
func (s *ConfluentCloudService) ReverseAndStartMirrorTopics(ctx context.Context, config Config, topicNames []string, opts ...ReverseOption) (_ *ReverseMirrorTopicsResponse, err error) {
	var o ReverseOptions
	for _, opt := range opts {
		opt(&o)
	}
	ctx, span := tracing.Start(ctx, tracerName, "clusterlink.reverse_and_start_mirror_topics",
		attribute.Int("kcp.batch.size", len(topicNames)),
		attribute.Bool("kcp.validate_only", o.ValidateOnly))
	defer func() { tracing.End(span, err) }()
	if len(topicNames) == 0 {
		return &ReverseMirrorTopicsResponse{}, nil
	}

	merged := &ReverseMirrorTopicsResponse{}
	pending := topicNames
	unanswered := false // the last reverse request failed in a way that may still have reached the cluster
	sent := false
	err = retry.Do(ctx, "rest.reverse_and_start", func(ctx context.Context) error {
		if unanswered && !o.ValidateOnly {
			still, err := s.notYetReversing(ctx, config, pending, merged)
			if err != nil {
				return err
			}
			pending, unanswered = still, false
			if len(pending) == 0 {
				return nil
			}
		}
		if sent && o.BeforeResend != nil {
			if err := o.BeforeResend(ctx); err != nil {
				return err
			}
		}
		sent = true
		resp, err := s.postReverse(ctx, config, pending, o.ValidateOnly)
		if err != nil {
			unanswered = retry.Retryable(err)
			return err
		}
		merged.Data = append(merged.Data, resp.Data...)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to reverse mirror topics: %w", err)
	}
	return merged, nil
}

// postReverse sends one reverse-and-start request for topicNames, bounded by PromoteTimeout.
func (s *ConfluentCloudService) postReverse(ctx context.Context, config Config, topicNames []string, validateOnly bool) (*ReverseMirrorTopicsResponse, error) {
	requestBody := struct {
		MirrorTopicNames []string `json:"mirror_topic_names"`
	}{
		MirrorTopicNames: topicNames,
	}
	path := linkPath(config) + "/mirrors:reverse-and-start-mirror"
	if validateOnly {
		path += "?validate_only=true"
	}
	var response ReverseMirrorTopicsResponse
	if err := s.doPostRequest(ctx, config, path, promoteTimeout, requestBody, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

// notYetReversing reads the mirror status after a reverse request whose answer was lost. Topics in pending that
// are now PENDING_SYNCHRONIZE, PENDING_STOPPED or STOPPED on config's copy were accepted by that request: they
// are added to merged as accepted. It returns the rest, which are sent again.
func (s *ConfluentCloudService) notYetReversing(ctx context.Context, config Config, pending []string, merged *ReverseMirrorTopicsResponse) ([]string, error) {
	unfiltered := config
	unfiltered.Topics = nil // ListMirrorTopics filters by Config.Topics; pending may hold topics outside it
	mirrors, err := s.ListMirrorTopics(ctx, unfiltered)
	if err != nil {
		return nil, fmt.Errorf("reading mirror status after a reverse request went unanswered: %w", err)
	}
	status := make(map[string]string, len(mirrors))
	for _, m := range mirrors {
		status[m.MirrorTopicName] = m.MirrorStatus
	}
	var still []string
	for _, topic := range pending {
		switch status[topic] {
		case MirrorStatusPendingSynchronize, MirrorStatusPendingStopped, MirrorStatusStopped:
			merged.Data = append(merged.Data, promoteEntry{MirrorTopicName: topic})
		default:
			still = append(still, topic)
		}
	}
	return still, nil
}
