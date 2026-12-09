package lambdascan

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/aws/smithy-go"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func deployOpts() DeployOptions {
	return DeployOptions{
		FunctionName:     "kcp-scan-test",
		SubnetIDs:        []string{"subnet-1"},
		SecurityGroupIDs: []string{"sg-1"},
		ZipBytes:         []byte("zip"),
		Tags:             map[string]string{"created-by": "kcp"},
	}
}

func propagationErr() error {
	return &lambdatypes.InvalidParameterValueException{Message: aws.String("The role defined for the function cannot be assumed by Lambda.")}
}

func TestDeploy_Config(t *testing.T) {
	l := &fakeLambda{}
	c, _ := newTestClient(l)
	fn, err := c.Deploy(context.Background(), "arn:role", deployOpts())
	require.NoError(t, err)
	assert.Equal(t, "kcp-scan-test", fn.Name)
	assert.Contains(t, fn.Arn, "function:kcp-scan-test")

	require.Len(t, l.createIn, 1)
	in := l.createIn[0]
	assert.Equal(t, lambdatypes.RuntimeProvidedal2023, in.Runtime)
	assert.Equal(t, []lambdatypes.Architecture{lambdatypes.ArchitectureArm64}, in.Architectures)
	assert.Equal(t, "bootstrap", aws.ToString(in.Handler))
	assert.EqualValues(t, 900, aws.ToInt32(in.Timeout))
	assert.EqualValues(t, 1024, aws.ToInt32(in.MemorySize))
	assert.Equal(t, "arn:role", aws.ToString(in.Role))
	assert.Equal(t, []string{"subnet-1"}, in.VpcConfig.SubnetIds)
	assert.Equal(t, []string{"sg-1"}, in.VpcConfig.SecurityGroupIds)
	assert.Equal(t, map[string]string{"created-by": "kcp"}, in.Tags)
}

func TestDeploy_RandomName(t *testing.T) {
	opts := deployOpts()
	opts.FunctionName = ""
	c, _ := newTestClient(&fakeLambda{})
	fn, err := c.Deploy(context.Background(), "arn:role", opts)
	require.NoError(t, err)
	assert.Regexp(t, `^kcp-scan-[0-9a-f]{12}$`, fn.Name)
}

func TestDeploy_RetriesRolePropagation(t *testing.T) {
	l := &fakeLambda{createErrs: []error{propagationErr(), propagationErr()}}
	c, sleeps := newTestClient(l)
	_, err := c.Deploy(context.Background(), "arn:role", deployOpts())
	require.NoError(t, err)
	assert.Len(t, l.createIn, 3)
	assert.Equal(t, []time.Duration{2 * time.Second, 4 * time.Second}, *sleeps)
}

func TestDeploy_GivesUpAfterMaxAttempts(t *testing.T) {
	errs := make([]error, createRetryAttempts+1)
	for i := range errs {
		errs[i] = propagationErr()
	}
	l := &fakeLambda{createErrs: errs}
	c, _ := newTestClient(l)
	_, err := c.Deploy(context.Background(), "arn:role", deployOpts())
	require.ErrorContains(t, err, "cannot be assumed")
	assert.Len(t, l.createIn, createRetryAttempts)
}

func TestDeploy_OtherErrorNotRetried(t *testing.T) {
	l := &fakeLambda{createErrs: []error{errors.New("AccessDenied")}}
	c, _ := newTestClient(l)
	_, err := c.Deploy(context.Background(), "arn:role", deployOpts())
	require.ErrorContains(t, err, "AccessDenied")
	assert.Len(t, l.createIn, 1)
}

func TestDeploy_CodeShaMismatchReturnsFunction(t *testing.T) {
	l := &fakeLambda{codeSha: "bogus"}
	c, _ := newTestClient(l)
	fn, err := c.Deploy(context.Background(), "arn:role", deployOpts())
	require.ErrorContains(t, err, "SHA-256 mismatch")
	require.NotNil(t, fn, "the created function is returned so the caller can delete it")
	assert.Equal(t, "kcp-scan-test", fn.Name)
}

func TestDeploy_Validation(t *testing.T) {
	c, _ := newTestClient(&fakeLambda{})
	opts := deployOpts()
	opts.ZipBytes = nil
	_, err := c.Deploy(context.Background(), "arn:role", opts)
	require.Error(t, err)
	opts = deployOpts()
	opts.SubnetIDs = nil
	_, err = c.Deploy(context.Background(), "arn:role", opts)
	require.Error(t, err)
}

func TestWaitActive(t *testing.T) {
	l := &fakeLambda{states: []lambdatypes.State{lambdatypes.StatePending, lambdatypes.StatePending, lambdatypes.StateActive}}
	c, sleeps := newTestClient(l)
	var seen []string
	require.NoError(t, c.WaitActive(context.Background(), "fn", func(s string, _ time.Duration) { seen = append(seen, s) }))
	assert.Equal(t, []string{"Pending", "Pending", "Active"}, seen)
	assert.Len(t, *sleeps, 2)
}

func TestWaitActive_Failed(t *testing.T) {
	c, _ := newTestClient(&fakeLambda{states: []lambdatypes.State{lambdatypes.StateFailed}})
	err := c.WaitActive(context.Background(), "fn", nil)
	require.ErrorContains(t, err, "Failed")
	require.ErrorContains(t, err, "reason")
}

func TestWaitActive_Cancelled(t *testing.T) {
	c, _ := newTestClient(&fakeLambda{states: []lambdatypes.State{lambdatypes.StatePending}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := c.WaitActive(ctx, "fn", nil)
	require.ErrorIs(t, err, context.Canceled)
}

func TestWaitActive_GetError(t *testing.T) {
	c, _ := newTestClient(&fakeLambda{getErr: errors.New("boom")})
	require.ErrorContains(t, c.WaitActive(context.Background(), "fn", nil), "boom")
}

func okInvoke(t *testing.T, res Result) *lambda.InvokeOutput {
	b, err := json.Marshal(res)
	require.NoError(t, err)
	return &lambda.InvokeOutput{StatusCode: 200, Payload: b}
}

func TestInvoke(t *testing.T) {
	l := &fakeLambda{invokeOut: okInvoke(t, Result{Steps: []StepResult{{Step: StepScanClusters, ExitCode: 0}}})}
	c, _ := newTestClient(l)
	ev := Event{ClusterArn: arnA, Region: "us-east-1", Steps: []string{StepScanClusters}}
	res, err := c.Invoke(context.Background(), "fn", ev)
	require.NoError(t, err)
	require.NotNil(t, res.Step(StepScanClusters))
	assert.Nil(t, res.Step("discover"))

	require.Len(t, l.invokeIn, 1)
	assert.Equal(t, lambdatypes.InvocationTypeRequestResponse, l.invokeIn[0].InvocationType)
	var sent Event
	require.NoError(t, json.Unmarshal(l.invokeIn[0].Payload, &sent))
	assert.Equal(t, ev, sent)
}

func TestInvoke_RetriesResourceConflict(t *testing.T) {
	l := &fakeLambda{
		invokeErrs: []error{&lambdatypes.ResourceConflictException{Message: aws.String("Pending")}},
		invokeOut:  okInvoke(t, Result{}),
	}
	c, sleeps := newTestClient(l)
	_, err := c.Invoke(context.Background(), "fn", Event{})
	require.NoError(t, err)
	assert.Len(t, l.invokeIn, 2)
	assert.Len(t, *sleeps, 1)
}

func TestInvoke_RetriesTooManyRequests(t *testing.T) {
	l := &fakeLambda{
		invokeErrs: []error{
			&lambdatypes.TooManyRequestsException{Message: aws.String("Rate Exceeded")},
			&lambdatypes.TooManyRequestsException{Message: aws.String("Rate Exceeded")},
		},
		invokeOut: okInvoke(t, Result{}),
	}
	c, sleeps := newTestClient(l)
	_, err := c.Invoke(context.Background(), "fn", Event{})
	require.NoError(t, err)
	assert.Len(t, l.invokeIn, 3)
	assert.Equal(t, []time.Duration{2 * time.Second, 4 * time.Second}, *sleeps)
}

func TestInvoke_TooManyRequestsGivesUp(t *testing.T) {
	errs := make([]error, invokeRetryAttempts)
	for i := range errs {
		errs[i] = &lambdatypes.TooManyRequestsException{Message: aws.String("Rate Exceeded")}
	}
	l := &fakeLambda{invokeErrs: errs}
	c, _ := newTestClient(l)
	_, err := c.Invoke(context.Background(), "fn", Event{})
	require.ErrorContains(t, err, "Rate Exceeded")
	assert.Len(t, l.invokeIn, invokeRetryAttempts)
}

func TestInvoke_OtherErrorNotRetried(t *testing.T) {
	l := &fakeLambda{invokeErrs: []error{errors.New("timeout")}}
	c, _ := newTestClient(l)
	_, err := c.Invoke(context.Background(), "fn", Event{})
	require.ErrorContains(t, err, "timeout")
	assert.Len(t, l.invokeIn, 1)
}

func TestInvoke_FunctionError(t *testing.T) {
	l := &fakeLambda{invokeOut: &lambda.InvokeOutput{
		FunctionError: aws.String("Unhandled"),
		Payload:       []byte(`{"errorMessage":"region is required","errorType":"error"}`),
	}}
	c, _ := newTestClient(l)
	_, err := c.Invoke(context.Background(), "fn", Event{})
	require.ErrorContains(t, err, "region is required")
}

func TestInvoke_EventTooLarge(t *testing.T) {
	l := &fakeLambda{}
	c, _ := newTestClient(l)
	_, err := c.Invoke(context.Background(), "fn", Event{StateGzipB64: string(make([]byte, maxEventBytes))})
	require.ErrorContains(t, err, "request limit")
	assert.Empty(t, l.invokeIn)
}

func TestCleanup(t *testing.T) {
	l := &fakeLambda{}
	c, _ := newTestClient(l)
	require.NoError(t, c.Cleanup(context.Background(), "fn"))
	assert.Equal(t, []string{"fn"}, l.deleted)
}

func TestCleanup_IdempotentOnNotFound(t *testing.T) {
	l := &fakeLambda{deleteErr: &lambdatypes.ResourceNotFoundException{Message: aws.String("gone")}}
	c, _ := newTestClient(l)
	require.NoError(t, c.Cleanup(context.Background(), "fn"))
	require.NoError(t, c.Cleanup(context.Background(), "fn"))
}

func TestCleanup_FailureCarriesManualCommand(t *testing.T) {
	l := &fakeLambda{deleteErr: errors.New("AccessDenied")}
	c, _ := newTestClient(l)
	err := c.Cleanup(context.Background(), "kcp-scan-abc")
	require.ErrorContains(t, err, "AccessDenied")
	require.ErrorContains(t, err, "aws lambda delete-function --function-name kcp-scan-abc --region us-east-1")
}

func TestCleanup_RetriesPendingAndThrottled(t *testing.T) {
	l := &fakeLambda{deleteErrs: []error{
		&lambdatypes.ResourceConflictException{Message: aws.String("Pending")},
		&lambdatypes.TooManyRequestsException{Message: aws.String("Rate Exceeded")},
	}}
	c, sleeps := newTestClient(l)
	require.NoError(t, c.Cleanup(context.Background(), "fn"))
	assert.Len(t, l.deleted, 3)
	assert.Equal(t, []time.Duration{2 * time.Second, 4 * time.Second}, *sleeps)
}

// A still-Pending function is retried past any fixed attempt count, until the cleanup ctx is done.
func TestCleanup_PendingRetriesUntilCtxDone(t *testing.T) {
	l := &fakeLambda{deleteErr: &lambdatypes.ResourceConflictException{Message: aws.String("Pending")}}
	c, _ := newTestClient(l)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var sleeps []time.Duration
	c.Sleep = func(ctx context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		if len(sleeps) == 8 { // the deadline passes during the 8th wait
			cancel()
		}
		return ctx.Err()
	}
	err := c.Cleanup(ctx, "kcp-scan-abc")
	require.ErrorContains(t, err, "Pending")
	require.ErrorContains(t, err, "aws lambda delete-function --function-name kcp-scan-abc")
	assert.Len(t, l.deleted, 8)
	assert.Equal(t, []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second,
		20 * time.Second, 20 * time.Second, 20 * time.Second, 20 * time.Second}, sleeps)
}

// A ctx without a deadline (e.g. cleanup after Ctrl-C) still bounds the retries.
func TestCleanup_BoundedWithoutCallerDeadline(t *testing.T) {
	l := &fakeLambda{deleteErr: &lambdatypes.ResourceConflictException{Message: aws.String("Pending")}}
	c, _ := newTestClient(l)
	c.Sleep = func(ctx context.Context, d time.Duration) error {
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		assert.WithinDuration(t, time.Now().Add(cleanupTimeout), deadline, time.Minute)
		return context.DeadlineExceeded
	}
	err := c.Cleanup(context.Background(), "kcp-scan-abc")
	require.ErrorContains(t, err, "delete it manually with")
}

// Cleanup usually runs because the scan's ctx was cancelled (Ctrl+C): it still deletes.
func TestCleanup_RunsOnCancelledContext(t *testing.T) {
	l := &fakeLambda{deleteErrs: []error{&lambdatypes.ResourceConflictException{Message: aws.String("Pending")}}}
	c, _ := newTestClient(l)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, c.Cleanup(ctx, "kcp-scan-abc"))
	assert.Len(t, l.deleted, 2)
}

// A caller deadline still in the future bounds the retries.
func TestCleanup_PendingStopsAtCallerDeadline(t *testing.T) {
	l := &fakeLambda{deleteErr: &lambdatypes.ResourceConflictException{Message: aws.String("Pending")}}
	c, _ := newTestClient(l)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := c.Cleanup(ctx, "kcp-scan-abc")
	require.ErrorContains(t, err, "delete it manually with")
}

// AWS refused the request (API error): nothing exists, nothing to clean up. A transport error or
// cancellation has an unknown outcome: the name is returned so the caller's cleanup runs.
func TestDeploy_CreateErrorOutcome(t *testing.T) {
	refused := &fakeLambda{createErrs: []error{&smithy.GenericAPIError{Code: "AccessDeniedException", Message: "no"}}}
	c, _ := newTestClient(refused)
	fn, err := c.Deploy(context.Background(), "arn:role", deployOpts())
	require.Error(t, err)
	assert.Nil(t, fn, "a caller-named function is never claimed")

	generated := deployOpts()
	generated.FunctionName = ""

	// Generated name: any API error may follow an SDK retry of a create that succeeded.
	refusedGen := &fakeLambda{createErrs: []error{&smithy.GenericAPIError{Code: "ServiceException", Message: "5xx"}}}
	c, _ = newTestClient(refusedGen)
	fn, err = c.Deploy(context.Background(), "arn:role", generated)
	require.Error(t, err)
	require.NotNil(t, fn)
	conflict := &fakeLambda{createErrs: []error{&smithy.GenericAPIError{Code: "ResourceConflictException", Message: "Function already exist"}}}
	c, _ = newTestClient(conflict)
	fn, err = c.Deploy(context.Background(), "arn:role", generated)
	require.Error(t, err)
	require.NotNil(t, fn, "a retried create may have created the function on the first attempt")
	assert.Contains(t, fn.Name, "kcp-scan-")

	// A caller-supplied name may be someone else's function: never claim it.
	conflict = &fakeLambda{createErrs: []error{&smithy.GenericAPIError{Code: "ResourceConflictException", Message: "Function already exist"}}}
	c, _ = newTestClient(conflict)
	fn, err = c.Deploy(context.Background(), "arn:role", deployOpts())
	require.Error(t, err)
	assert.Nil(t, fn)

	unknown := &fakeLambda{createErrs: []error{context.Canceled}}
	c, _ = newTestClient(unknown)
	fn, err = c.Deploy(context.Background(), "arn:role", generated)
	require.ErrorIs(t, err, context.Canceled)
	require.NotNil(t, fn)
	assert.Contains(t, fn.Name, "kcp-scan-")
}

// A caller-supplied name is never claimed, whatever the create error.
func TestDeploy_CallerNamedNeverClaimed(t *testing.T) {
	for _, createErr := range []error{
		context.Canceled,
		errors.New("connection reset"),
		&smithy.GenericAPIError{Code: "ResourceConflictException", Message: "Function already exist"},
		&smithy.GenericAPIError{Code: "AccessDeniedException", Message: "no"},
	} {
		c, _ := newTestClient(&fakeLambda{createErrs: []error{createErr}})
		fn, err := c.Deploy(context.Background(), "arn:role", deployOpts())
		require.Error(t, err)
		assert.Nil(t, fn, "%v", createErr)
	}
}
