package lambdascan

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

const (
	// InvokeReadTimeout bounds the synchronous Invoke HTTP call: the function timeout (15 min)
	// plus a margin.
	InvokeReadTimeout = 16 * time.Minute

	// sessionTokenSeconds is the lifetime of credentials minted for long-lived keys.
	sessionTokenSeconds = 3600
)

// IAMAPI is the subset of the IAM client used to manage the execution role.
type IAMAPI interface {
	GetRole(ctx context.Context, in *iam.GetRoleInput, optFns ...func(*iam.Options)) (*iam.GetRoleOutput, error)
	CreateRole(ctx context.Context, in *iam.CreateRoleInput, optFns ...func(*iam.Options)) (*iam.CreateRoleOutput, error)
	AttachRolePolicy(ctx context.Context, in *iam.AttachRolePolicyInput, optFns ...func(*iam.Options)) (*iam.AttachRolePolicyOutput, error)
}

// LambdaAPI is the subset of the Lambda client used to run the scan function.
type LambdaAPI interface {
	CreateFunction(ctx context.Context, in *lambda.CreateFunctionInput, optFns ...func(*lambda.Options)) (*lambda.CreateFunctionOutput, error)
	GetFunction(ctx context.Context, in *lambda.GetFunctionInput, optFns ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error)
	Invoke(ctx context.Context, in *lambda.InvokeInput, optFns ...func(*lambda.Options)) (*lambda.InvokeOutput, error)
	DeleteFunction(ctx context.Context, in *lambda.DeleteFunctionInput, optFns ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error)
}

// STSAPI is the subset of the STS client used to mint temporary credentials.
type STSAPI interface {
	GetSessionToken(ctx context.Context, in *sts.GetSessionTokenInput, optFns ...func(*sts.Options)) (*sts.GetSessionTokenOutput, error)
}

// HTTPDoer downloads release assets.
type HTTPDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

// Client deploys, invokes and deletes the scan function. All AWS calls use the caller's
// aws.Config; the temporary credentials returned by TemporaryCredentials are only ever placed in
// the invoke event.
type Client struct {
	IAM         IAMAPI
	Lambda      LambdaAPI
	STS         STSAPI
	Credentials aws.CredentialsProvider
	Region      string

	HTTP           HTTPDoer
	ReleaseBaseURL string // default DefaultReleaseBaseURL

	// Sleep waits between retries and polls; replaced in tests.
	Sleep func(ctx context.Context, d time.Duration) error
	// PollInterval is the WaitActive poll interval (default 3s).
	PollInterval time.Duration
}

// New returns a Client using cfg for every AWS call. When the Lambda client's HTTP client is the
// SDK's buildable client, its timeout is raised to InvokeReadTimeout so a full-length synchronous
// invocation is not cut off, keeping its transport options (AWS_CA_BUNDLE, proxy). A caller's own
// HTTP client is used unchanged; Invoke bounds each call with a context deadline instead.
func New(cfg aws.Config) *Client {
	return &Client{
		IAM: iam.NewFromConfig(cfg),
		Lambda: lambda.NewFromConfig(cfg, func(o *lambda.Options) {
			if b, ok := o.HTTPClient.(*awshttp.BuildableClient); ok {
				o.HTTPClient = b.WithTimeout(InvokeReadTimeout)
			}
		}),
		STS:            sts.NewFromConfig(cfg),
		Credentials:    cfg.Credentials,
		Region:         cfg.Region,
		HTTP:           &http.Client{Timeout: 5 * time.Minute},
		ReleaseBaseURL: DefaultReleaseBaseURL,
	}
}

func (c *Client) sleep(ctx context.Context, d time.Duration) error {
	if c.Sleep != nil {
		return c.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// TemporaryCredentials returns credentials safe to send to the Lambda: the caller's credentials
// as-is when they are already temporary (have a session token), otherwise short-lived credentials
// from sts:GetSessionToken.
func (c *Client) TemporaryCredentials(ctx context.Context) (aws.Credentials, error) {
	if c.Credentials == nil {
		return aws.Credentials{}, fmt.Errorf("no AWS credentials configured")
	}
	// The SDK's cache returns the session minted at the first AWS call (minutes ago, before the
	// role and function were set up). Drop it so a refreshable provider (assume-role, SSO) mints a
	// fresh session for the function; static or env credentials are unaffected.
	if cache, ok := c.Credentials.(*aws.CredentialsCache); ok {
		cache.Invalidate()
	}
	creds, err := c.Credentials.Retrieve(ctx)
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("failed to retrieve AWS credentials: %w", err)
	}
	if creds.SessionToken != "" {
		return creds, nil
	}
	out, err := c.STS.GetSessionToken(ctx, &sts.GetSessionTokenInput{DurationSeconds: aws.Int32(sessionTokenSeconds)})
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("failed to get temporary credentials (sts:GetSessionToken): %w", err)
	}
	if out.Credentials == nil {
		return aws.Credentials{}, fmt.Errorf("sts:GetSessionToken returned no credentials")
	}
	tmp := aws.Credentials{
		AccessKeyID:     aws.ToString(out.Credentials.AccessKeyId),
		SecretAccessKey: aws.ToString(out.Credentials.SecretAccessKey),
		SessionToken:    aws.ToString(out.Credentials.SessionToken),
		Source:          "sts:GetSessionToken",
	}
	if out.Credentials.Expiration != nil {
		tmp.CanExpire, tmp.Expires = true, *out.Credentials.Expiration
	}
	return tmp, nil
}
