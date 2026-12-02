package lambdascan

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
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
