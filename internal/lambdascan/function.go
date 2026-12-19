package lambdascan

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

const (
	FunctionTimeoutSeconds = 900  // 15 min, the Lambda maximum
	FunctionMemoryMB       = 1024 // MB
	functionHandler        = "bootstrap"

	// IAM changes take a few seconds to reach Lambda; a new role may not be assumable yet.
	createRetryAttempts = 10
	invokeRetryAttempts = 10
	maxBackoff          = 20 * time.Second
	waitActiveTimeout   = 10 * time.Minute
	cleanupTimeout      = 5 * time.Minute
)

// NewFunctionName returns a fresh function name, kcp-scan-<random>.
func NewFunctionName() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "kcp-scan-" + hex.EncodeToString(b[:])
}

// Function identifies a deployed scan function.
type Function struct {
	Name string
	Arn  string
}

// Deploy creates the scan function (provided.al2023, arm64, 15 min, 1024 MB) in the given
// subnets and security groups, retrying while a new role is not yet assumable, and verifies the
// uploaded code's SHA-256.
func (c *Client) Deploy(ctx context.Context, roleArn string, opts DeployOptions) (*Function, error) {
	if len(opts.ZipBytes) == 0 {
		return nil, fmt.Errorf("no function code")
	}
	if len(opts.SubnetIDs) == 0 || len(opts.SecurityGroupIDs) == 0 {
		return nil, fmt.Errorf("subnet IDs and security group IDs are required")
	}
	name := opts.FunctionName
	if name == "" {
		name = NewFunctionName()
	}
	in := &lambda.CreateFunctionInput{
		FunctionName:  aws.String(name),
		Role:          aws.String(roleArn),
		Runtime:       lambdatypes.RuntimeProvidedal2023,
		Architectures: []lambdatypes.Architecture{lambdatypes.ArchitectureArm64},
		Handler:       aws.String(functionHandler),
		Timeout:       aws.Int32(FunctionTimeoutSeconds),
		MemorySize:    aws.Int32(FunctionMemoryMB),
		Code:          &lambdatypes.FunctionCode{ZipFile: opts.ZipBytes},
		VpcConfig: &lambdatypes.VpcConfig{
			SubnetIds:        opts.SubnetIDs,
			SecurityGroupIds: opts.SecurityGroupIDs,
		},
		Description: aws.String("kcp scan clusters (temporary; deleted after the scan)"),
		Tags:        opts.Tags,
	}

	var out *lambda.CreateFunctionOutput
	var err error
	backoff := 2 * time.Second
	for attempt := 1; ; attempt++ {
		out, err = c.Lambda.CreateFunction(ctx, in)
		if err == nil || !isRolePropagationError(err) || attempt == createRetryAttempts {
			break
		}
		if serr := c.sleep(ctx, backoff); serr != nil {
			return nil, serr
		}
		backoff = min(backoff*2, maxBackoff)
	}
	if err != nil {
		err = fmt.Errorf("failed to create Lambda function %s: %w", name, err)
		// A caller-supplied name may be someone else's existing function, which must never be
		// claimed (and so deleted), whatever the error.
		if opts.FunctionName != "" {
			return nil, err
		}
		// The name is ours (random), so whatever the error, the function may exist: the SDK
		// retries a request whose response was lost, and the retry can fail with any API error
		// after the first attempt created it. Return the name so the caller's cleanup deletes
		// it; DeleteFunction treats NotFound as success.
		return &Function{Name: name}, err
	}

	fn := &Function{Name: name, Arn: aws.ToString(out.FunctionArn)}
	sum := sha256.Sum256(opts.ZipBytes)
	if want, got := base64.StdEncoding.EncodeToString(sum[:]), aws.ToString(out.CodeSha256); got != want {
		return fn, fmt.Errorf("lambda function %s code SHA-256 mismatch (got %s, want %s)", name, got, want)
	}
	return fn, nil
}

// isRolePropagationError reports the CreateFunction errors returned while a new role (or its
// policy attachment) has not yet propagated to Lambda.
func isRolePropagationError(err error) bool {
	var ipv *lambdatypes.InvalidParameterValueException
	if !errors.As(err, &ipv) {
		return false
	}
	msg := strings.ToLower(ipv.ErrorMessage())
	return strings.Contains(msg, "cannot be assumed") || strings.Contains(msg, "does not have permissions to call")
}

// WaitActive polls the function until it is Active (VPC functions take 1-3 min to create their
// network interfaces), calling progress after each poll. It fails if the function turns Failed.
func (c *Client) WaitActive(ctx context.Context, name string, progress func(state string, elapsed time.Duration)) error {
	ctx, cancel := context.WithTimeout(ctx, waitActiveTimeout)
	defer cancel()
	interval := c.PollInterval
	if interval == 0 {
		interval = 3 * time.Second
	}
	start := time.Now()
	for {
		out, err := c.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(name)})
		if err != nil {
			return fmt.Errorf("failed to get Lambda function %s: %w", name, err)
		}
		var state lambdatypes.State
		var reason string
		if out.Configuration != nil {
			state, reason = out.Configuration.State, aws.ToString(out.Configuration.StateReason)
		}
		if progress != nil {
			progress(string(state), time.Since(start))
		}
		switch state {
		case lambdatypes.StateActive:
			return nil
		case lambdatypes.StateFailed, lambdatypes.StateInactive:
			return fmt.Errorf("lambda function %s is %s: %s", name, state, reason)
		}
		if err := c.sleep(ctx, interval); err != nil {
			return fmt.Errorf("lambda function %s did not become Active: %w", name, err)
		}
	}
}

// invokeOnce sends one Invoke call bounded by InvokeReadTimeout, which also covers a caller's HTTP
// client that New left without that timeout.
func (c *Client) invokeOnce(ctx context.Context, in *lambda.InvokeInput, optFns ...func(*lambda.Options)) (*lambda.InvokeOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, InvokeReadTimeout)
	defer cancel()
	return c.Lambda.Invoke(ctx, in, optFns...)
}

// Invoke runs the function synchronously with ev and returns the decoded result. It retries
// ResourceConflictException (function still Pending) and TooManyRequestsException (concurrency
// limit). A function error (bad event) is an error.
func (c *Client) Invoke(ctx context.Context, name string, ev Event) (*Result, error) {
	payload, err := json.Marshal(ev)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal event: %w", err)
	}
	if len(payload) > maxEventBytes {
		return nil, fmt.Errorf("event is %d bytes, over the %d byte Lambda request limit", len(payload), maxEventBytes)
	}
	in := &lambda.InvokeInput{
		FunctionName:   aws.String(name),
		InvocationType: lambdatypes.InvocationTypeRequestResponse,
		Payload:        payload,
	}
	// Never let the SDK re-send a long-running invocation on its own.
	noRetry := func(o *lambda.Options) { o.RetryMaxAttempts = 1 }

	var out *lambda.InvokeOutput
	backoff := 2 * time.Second
	for attempt := 1; ; attempt++ {
		out, err = c.invokeOnce(ctx, in, noRetry)
		if err == nil || !isRetryableLambdaError(err) || attempt == invokeRetryAttempts {
			break
		}
		if serr := c.sleep(ctx, backoff); serr != nil {
			return nil, serr
		}
		backoff = min(backoff*2, maxBackoff)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to invoke Lambda function %s: %w", name, err)
	}
	if out.FunctionError != nil {
		var fe struct {
			ErrorMessage string `json:"errorMessage"`
			ErrorType    string `json:"errorType"`
		}
		_ = json.Unmarshal(out.Payload, &fe)
		return nil, fmt.Errorf("lambda function %s returned an error (%s): %s %s", name, aws.ToString(out.FunctionError), fe.ErrorType, fe.ErrorMessage)
	}
	var res Result
	if err := json.Unmarshal(out.Payload, &res); err != nil {
		return nil, fmt.Errorf("failed to decode Lambda response: %w", err)
	}
	return &res, nil
}

// isRetryableLambdaError reports a function still Pending or updating (ResourceConflictException)
// or throttled by the concurrency limit (TooManyRequestsException).
func isRetryableLambdaError(err error) bool {
	var conflict *lambdatypes.ResourceConflictException
	var throttled *lambdatypes.TooManyRequestsException
	return errors.As(err, &conflict) || errors.As(err, &throttled)
}

// Cleanup deletes the function (only the function; the role is kept), retrying while it is still
// Pending or updating, or throttled, for at most cleanupTimeout (a VPC function can stay Pending
// for 1-3 minutes) or until ctx is done. A function that is already gone is not an error. On
// failure the error carries the command to delete it by hand.
func (c *Client) Cleanup(ctx context.Context, name string) error {
	// Detached from cancellation: cleanup usually runs because ctx was cancelled (Ctrl+C) or
	// timed out. A caller deadline still in the future, if shorter, bounds it.
	timeout := cleanupTimeout
	if dl, ok := ctx.Deadline(); ok && ctx.Err() == nil {
		timeout = min(timeout, time.Until(dl))
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	var err error
	backoff := 2 * time.Second
	for {
		_, err = c.Lambda.DeleteFunction(ctx, &lambda.DeleteFunctionInput{FunctionName: aws.String(name)})
		if err == nil {
			return nil
		}
		var nf *lambdatypes.ResourceNotFoundException
		if errors.As(err, &nf) {
			return nil
		}
		if !isRetryableLambdaError(err) {
			break
		}
		if serr := c.sleep(ctx, backoff); serr != nil {
			break
		}
		backoff = min(backoff*2, maxBackoff)
	}
	return fmt.Errorf("failed to delete Lambda function %s: %w; delete it manually with: %s", name, err, c.ManualDeleteCommand(name))
}

// ManualDeleteCommand is the aws CLI command that deletes the function.
func (c *Client) ManualDeleteCommand(name string) string {
	cmd := "aws lambda delete-function --function-name " + name
	if c.Region != "" {
		cmd += " --region " + c.Region
	}
	return cmd
}
