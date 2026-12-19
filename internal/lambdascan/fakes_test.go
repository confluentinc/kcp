package lambdascan

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
)

type fakeIAM struct {
	getErrs   []error // returned in order before getErr
	getErr    error
	roleArn   string
	createIn  *iam.CreateRoleInput
	createErr error
	attachIn  []*iam.AttachRolePolicyInput
	attachErr error
}

func (f *fakeIAM) GetRole(_ context.Context, in *iam.GetRoleInput, _ ...func(*iam.Options)) (*iam.GetRoleOutput, error) {
	if len(f.getErrs) > 0 {
		err := f.getErrs[0]
		f.getErrs = f.getErrs[1:]
		if err != nil {
			return nil, err
		}
		return &iam.GetRoleOutput{Role: &iamtypes.Role{RoleName: in.RoleName, Arn: aws.String(f.roleArn)}}, nil
	}
	if f.getErr != nil {
		return nil, f.getErr
	}
	return &iam.GetRoleOutput{Role: &iamtypes.Role{RoleName: in.RoleName, Arn: aws.String(f.roleArn)}}, nil
}

func (f *fakeIAM) CreateRole(_ context.Context, in *iam.CreateRoleInput, _ ...func(*iam.Options)) (*iam.CreateRoleOutput, error) {
	f.createIn = in
	if f.createErr != nil {
		return nil, f.createErr
	}
	return &iam.CreateRoleOutput{Role: &iamtypes.Role{RoleName: in.RoleName, Arn: aws.String("arn:aws:iam::123456789012:role/" + aws.ToString(in.RoleName))}}, nil
}

func (f *fakeIAM) AttachRolePolicy(_ context.Context, in *iam.AttachRolePolicyInput, _ ...func(*iam.Options)) (*iam.AttachRolePolicyOutput, error) {
	f.attachIn = append(f.attachIn, in)
	if f.attachErr != nil {
		return nil, f.attachErr
	}
	return &iam.AttachRolePolicyOutput{}, nil
}

type fakeLambda struct {
	createErrs []error // returned in order, then success
	createIn   []*lambda.CreateFunctionInput
	codeSha    string // overrides the computed CodeSha256 when set

	states  []lambdatypes.State // returned in order by GetFunction; the last one repeats
	getErr  error
	getCall int

	invokeErrs []error
	invokeIn   []*lambda.InvokeInput
	invokeOut  *lambda.InvokeOutput

	deleteErr  error
	deleteErrs []error // returned in order before deleteErr applies
	deleted    []string
}

func (f *fakeLambda) CreateFunction(_ context.Context, in *lambda.CreateFunctionInput, _ ...func(*lambda.Options)) (*lambda.CreateFunctionOutput, error) {
	f.createIn = append(f.createIn, in)
	if len(f.createErrs) > 0 {
		err := f.createErrs[0]
		f.createErrs = f.createErrs[1:]
		return nil, err
	}
	sha := f.codeSha
	if sha == "" {
		sum := sha256.Sum256(in.Code.ZipFile)
		sha = base64.StdEncoding.EncodeToString(sum[:])
	}
	return &lambda.CreateFunctionOutput{
		FunctionName: in.FunctionName,
		FunctionArn:  aws.String("arn:aws:lambda:us-east-1:123456789012:function:" + aws.ToString(in.FunctionName)),
		CodeSha256:   aws.String(sha),
	}, nil
}

func (f *fakeLambda) GetFunction(_ context.Context, _ *lambda.GetFunctionInput, _ ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	i := min(f.getCall, len(f.states)-1)
	f.getCall++
	return &lambda.GetFunctionOutput{Configuration: &lambdatypes.FunctionConfiguration{
		State:       f.states[i],
		StateReason: aws.String("reason"),
	}}, nil
}

func (f *fakeLambda) Invoke(_ context.Context, in *lambda.InvokeInput, optFns ...func(*lambda.Options)) (*lambda.InvokeOutput, error) {
	f.invokeIn = append(f.invokeIn, in)
	var o lambda.Options
	for _, fn := range optFns {
		fn(&o)
	}
	if o.RetryMaxAttempts != 1 {
		panic("Invoke must disable SDK retries")
	}
	if len(f.invokeErrs) > 0 {
		err := f.invokeErrs[0]
		f.invokeErrs = f.invokeErrs[1:]
		return nil, err
	}
	return f.invokeOut, nil
}

func (f *fakeLambda) DeleteFunction(ctx context.Context, in *lambda.DeleteFunctionInput, _ ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error) {
	if err := ctx.Err(); err != nil { // like the SDK: no call on a done context
		return nil, err
	}
	f.deleted = append(f.deleted, aws.ToString(in.FunctionName))
	if len(f.deleteErrs) > 0 {
		err := f.deleteErrs[0]
		f.deleteErrs = f.deleteErrs[1:]
		return nil, err
	}
	if f.deleteErr != nil {
		return nil, f.deleteErr
	}
	return &lambda.DeleteFunctionOutput{}, nil
}

type fakeSTS struct {
	calls int
	err   error
}

func (f *fakeSTS) GetSessionToken(_ context.Context, _ *sts.GetSessionTokenInput, _ ...func(*sts.Options)) (*sts.GetSessionTokenOutput, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	exp := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	return &sts.GetSessionTokenOutput{Credentials: &ststypes.Credentials{
		AccessKeyId:     aws.String("ASIATEMP"),
		SecretAccessKey: aws.String("temp-secret"),
		SessionToken:    aws.String("temp-token"),
		Expiration:      &exp,
	}}, nil
}

// fakeHTTP serves fixed bodies by URL.
type fakeHTTP struct {
	bodies map[string][]byte
	urls   []string
}

func (f *fakeHTTP) Do(req *http.Request) (*http.Response, error) {
	u := req.URL.String()
	f.urls = append(f.urls, u)
	b, ok := f.bodies[u]
	if !ok {
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(bytes.NewReader(nil))}, nil
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(b))}, nil
}

// newTestClient returns a Client whose sleeps are recorded instead of waited.
func newTestClient(l *fakeLambda) (*Client, *[]time.Duration) {
	var sleeps []time.Duration
	return &Client{
		IAM:    &fakeIAM{roleArn: "arn:aws:iam::123456789012:role/kcp-lambda-scanner"},
		Lambda: l,
		STS:    &fakeSTS{},
		Region: "us-east-1",
		Sleep: func(ctx context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return ctx.Err()
		},
	}, &sleeps
}
