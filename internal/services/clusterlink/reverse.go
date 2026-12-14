package clusterlink

import (
	"context"
	"fmt"

	"github.com/confluentinc/kcp/internal/tracing"
	"go.opentelemetry.io/otel/attribute"
)

// ReverseMirrorTopicsResponse is the answer to a reverse-and-start request: one entry per topic.
type ReverseMirrorTopicsResponse = PromoteMirrorTopicsResponse

// Failed returns the refused topics with their error messages, or the error code when a refusal carries no
// message.
func (r *PromoteMirrorTopicsResponse) Failed() map[string]string {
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

type ReverseOptions struct {
	BeforeResend func(ctx context.Context) error
	ValidateOnly bool
}

type ReverseOption func(*ReverseOptions)

// ReverseValidateOnly asks the cluster whether it would reverse each topic, reversing nothing.
func ReverseValidateOnly() ReverseOption {
	return func(o *ReverseOptions) { o.ValidateOnly = true }
}

// ReverseCheckBeforeResend runs check before each request resent after a retryable failure (not before the
// first). A failing check stops the call with no further request.
func ReverseCheckBeforeResend(check func(ctx context.Context) error) ReverseOption {
	return func(o *ReverseOptions) { o.BeforeResend = check }
}

// ApplyReverseOptions returns the options opts set.
func ApplyReverseOptions(opts ...ReverseOption) ReverseOptions {
	var o ReverseOptions
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// ReverseAndStartMirrorTopics reverses the named mirror topics on a bidirectional link: config's copy becomes
// writable and the other copy starts mirroring from it. After a lost answer, topics now PENDING_SYNCHRONIZE,
// PENDING_STOPPED or STOPPED on config's copy count as accepted and are not resent. A validate-only request
// changes nothing, so it is resent in full.
func (s *ConfluentCloudService) ReverseAndStartMirrorTopics(ctx context.Context, config Config, topicNames []string, opts ...ReverseOption) (_ *ReverseMirrorTopicsResponse, err error) {
	o := ApplyReverseOptions(opts...)
	ctx, span := tracing.Start(ctx, tracerName, "clusterlink.reverse_and_start_mirror_topics",
		attribute.Int("kcp.topics", len(topicNames)),
		attribute.Bool("kcp.validate_only", o.ValidateOnly))
	defer func() { tracing.End(span, err) }()
	if len(topicNames) == 0 {
		return &ReverseMirrorTopicsResponse{}, nil
	}

	a := mirrorAction{
		name:         "reverse",
		retryOp:      "rest.reverse_and_start",
		path:         "/mirrors:reverse-and-start-mirror",
		accepted:     []string{MirrorStatusPendingSynchronize, MirrorStatusPendingStopped, MirrorStatusStopped},
		beforeResend: o.BeforeResend,
	}
	if o.ValidateOnly {
		a.path += "?validate_only=true"
		a.accepted = nil
	}
	resp, err := s.sendMirrorAction(ctx, config, topicNames, a)
	if err != nil {
		return nil, fmt.Errorf("failed to reverse mirror topics: %w", err)
	}
	return resp, nil
}
