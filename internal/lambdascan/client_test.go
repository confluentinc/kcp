package lambdascan

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTemporaryCredentials_SessionCredentialsUsedAsIs(t *testing.T) {
	s := &fakeSTS{}
	c := &Client{STS: s, Credentials: credentials.NewStaticCredentialsProvider("ASIACALLER", "caller-secret", "caller-token")}
	got, err := c.TemporaryCredentials(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "ASIACALLER", got.AccessKeyID)
	assert.Equal(t, "caller-token", got.SessionToken)
	assert.Zero(t, s.calls, "no sts:GetSessionToken for credentials that are already temporary")
}

func TestTemporaryCredentials_LongLivedKeysExchanged(t *testing.T) {
	s := &fakeSTS{}
	c := &Client{STS: s, Credentials: credentials.NewStaticCredentialsProvider("AKIALONGLIVED", "long-secret", "")}
	got, err := c.TemporaryCredentials(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, s.calls)
	assert.Equal(t, "ASIATEMP", got.AccessKeyID)
	assert.Equal(t, "temp-secret", got.SecretAccessKey)
	assert.Equal(t, "temp-token", got.SessionToken)
	assert.True(t, got.CanExpire)
	assert.NotContains(t, got.AccessKeyID+got.SecretAccessKey, "LONG")
}

func TestTemporaryCredentials_Errors(t *testing.T) {
	_, err := (&Client{}).TemporaryCredentials(context.Background())
	require.Error(t, err)

	c := &Client{STS: &fakeSTS{err: errors.New("denied")}, Credentials: credentials.NewStaticCredentialsProvider("AKIA", "s", "")}
	_, err = c.TemporaryCredentials(context.Background())
	require.ErrorContains(t, err, "sts:GetSessionToken")

	c = &Client{Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return aws.Credentials{}, errors.New("no profile")
	})}
	_, err = c.TemporaryCredentials(context.Background())
	require.ErrorContains(t, err, "no profile")
}

func TestNew_UsesCallerConfig(t *testing.T) {
	cfg := aws.Config{Region: "eu-west-1", Credentials: credentials.NewStaticCredentialsProvider("A", "B", "")}
	c := New(cfg)
	assert.Equal(t, "eu-west-1", c.Region)
	assert.Equal(t, cfg.Credentials, c.Credentials)
	assert.NotNil(t, c.IAM)
	assert.NotNil(t, c.Lambda)
	assert.NotNil(t, c.STS)
}

func TestNew_KeepsCallerTransportOptions(t *testing.T) {
	bc := awshttp.NewBuildableClient().WithTransportOptions(func(tr *http.Transport) { tr.MaxIdleConns = 7 })
	c := New(aws.Config{Region: "eu-west-1", HTTPClient: bc})
	got, ok := c.Lambda.(*lambda.Client).Options().HTTPClient.(*awshttp.BuildableClient)
	require.True(t, ok)
	assert.Equal(t, 7, got.GetTransport().MaxIdleConns, "the caller's transport options are kept")
	assert.Equal(t, InvokeReadTimeout, got.GetTimeout())
}

type customHTTPClient struct{}

func (customHTTPClient) Do(*http.Request) (*http.Response, error) { return nil, errors.New("unused") }

func TestNew_KeepsCustomHTTPClient(t *testing.T) {
	c := New(aws.Config{Region: "eu-west-1", HTTPClient: customHTTPClient{}})
	assert.Equal(t, customHTTPClient{}, c.Lambda.(*lambda.Client).Options().HTTPClient)
}

// A cached refreshable session is dropped, so the function gets freshly minted credentials.
func TestTemporaryCredentials_RefreshesCachedSession(t *testing.T) {
	n := 0
	provider := aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		n++
		return aws.Credentials{AccessKeyID: "ASIA", SecretAccessKey: "s", SessionToken: fmt.Sprintf("t%d", n), CanExpire: true, Expires: time.Now().Add(time.Hour)}, nil
	})
	cache := aws.NewCredentialsCache(provider)
	_, err := cache.Retrieve(context.Background()) // minted at the first AWS call
	require.NoError(t, err)

	c := &Client{Credentials: cache}
	creds, err := c.TemporaryCredentials(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "t2", creds.SessionToken)
}
