package lambdascan

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnsureRole_Existing(t *testing.T) {
	f := &fakeIAM{roleArn: "arn:aws:iam::1:role/kcp-lambda-scanner"}
	c := &Client{IAM: f}
	arn, err := c.EnsureRole(context.Background(), DeployOptions{})
	require.NoError(t, err)
	assert.Equal(t, "arn:aws:iam::1:role/kcp-lambda-scanner", arn)
	assert.Nil(t, f.createIn, "existing role is reused")
	require.Len(t, f.attachIn, 1, "the policy is (re)attached to repair a half-created role")
	assert.Equal(t, ENIManagementPolicyArn, aws.ToString(f.attachIn[0].PolicyArn))
}

// A pre-provisioned role works with only iam:GetRole (and iam:PassRole on create-function).
func TestEnsureRole_ExistingAttachAccessDenied(t *testing.T) {
	f := &fakeIAM{roleArn: "arn:aws:iam::1:role/kcp-lambda-scanner", attachErr: &smithy.GenericAPIError{Code: "AccessDenied", Message: "no"}}
	arn, err := (&Client{IAM: f}).EnsureRole(context.Background(), DeployOptions{})
	require.NoError(t, err)
	assert.Equal(t, "arn:aws:iam::1:role/kcp-lambda-scanner", arn)
	assert.Len(t, f.attachIn, 1)
}

func TestEnsureRole_ExistingAttachOtherError(t *testing.T) {
	f := &fakeIAM{roleArn: "arn:aws:iam::1:role/kcp-lambda-scanner", attachErr: errors.New("throttled")}
	_, err := (&Client{IAM: f}).EnsureRole(context.Background(), DeployOptions{})
	require.ErrorContains(t, err, "failed to attach")
}

func TestEnsureRole_CreatesMissing(t *testing.T) {
	f := &fakeIAM{getErr: &iamtypes.NoSuchEntityException{Message: aws.String("nope")}}
	c := &Client{IAM: f}
	arn, err := c.EnsureRole(context.Background(), DeployOptions{
		RoleName:               "custom-role",
		PermissionsBoundaryArn: "arn:aws:iam::1:policy/boundary",
		Tags:                   map[string]string{"z": "1", "a": "2"},
	})
	require.NoError(t, err)
	assert.Equal(t, "arn:aws:iam::123456789012:role/custom-role", arn)
	require.NotNil(t, f.createIn)
	assert.Equal(t, "custom-role", aws.ToString(f.createIn.RoleName))
	assert.Equal(t, "arn:aws:iam::1:policy/boundary", aws.ToString(f.createIn.PermissionsBoundary))
	assert.Contains(t, aws.ToString(f.createIn.AssumeRolePolicyDocument), "lambda.amazonaws.com")
	require.Len(t, f.createIn.Tags, 2)
	assert.Equal(t, "a", aws.ToString(f.createIn.Tags[0].Key))
	require.Len(t, f.attachIn, 1)
	assert.Equal(t, ENIManagementPolicyArn, aws.ToString(f.attachIn[0].PolicyArn))
}

// Two runs created the role at once: the loser reads the winner's role and treats it as existing.
func TestEnsureRole_ConcurrentCreate(t *testing.T) {
	f := &fakeIAM{
		roleArn:   "arn:aws:iam::1:role/kcp-lambda-scanner",
		getErrs:   []error{&iamtypes.NoSuchEntityException{Message: aws.String("nope")}, nil},
		createErr: &iamtypes.EntityAlreadyExistsException{Message: aws.String("exists")},
		attachErr: &smithy.GenericAPIError{Code: "AccessDenied", Message: "no"},
	}
	arn, err := (&Client{IAM: f}).EnsureRole(context.Background(), DeployOptions{})
	require.NoError(t, err)
	assert.Equal(t, "arn:aws:iam::1:role/kcp-lambda-scanner", arn)
	require.NotNil(t, f.createIn)
	assert.Len(t, f.attachIn, 1, "AccessDenied on attach is tolerated as for an existing role")
}

func TestEnsureRole_NoBoundaryByDefault(t *testing.T) {
	f := &fakeIAM{getErr: &iamtypes.NoSuchEntityException{}}
	_, err := (&Client{IAM: f}).EnsureRole(context.Background(), DeployOptions{})
	require.NoError(t, err)
	assert.Nil(t, f.createIn.PermissionsBoundary)
	assert.Nil(t, f.createIn.Tags)
	assert.Equal(t, DefaultRoleName, aws.ToString(f.createIn.RoleName))
}

func TestEnsureRole_Errors(t *testing.T) {
	_, err := (&Client{IAM: &fakeIAM{getErr: errors.New("AccessDenied")}}).EnsureRole(context.Background(), DeployOptions{})
	require.ErrorContains(t, err, "failed to get IAM role")

	_, err = (&Client{IAM: &fakeIAM{getErr: &iamtypes.NoSuchEntityException{}, createErr: errors.New("denied")}}).EnsureRole(context.Background(), DeployOptions{})
	require.ErrorContains(t, err, "failed to create IAM role")

	_, err = (&Client{IAM: &fakeIAM{getErr: &iamtypes.NoSuchEntityException{}, attachErr: errors.New("denied")}}).EnsureRole(context.Background(), DeployOptions{})
	require.ErrorContains(t, err, "failed to attach")

	// A role this run created must get the policy: AccessDenied is not tolerated here.
	_, err = (&Client{IAM: &fakeIAM{getErr: &iamtypes.NoSuchEntityException{}, attachErr: &smithy.GenericAPIError{Code: "AccessDenied"}}}).EnsureRole(context.Background(), DeployOptions{})
	require.ErrorContains(t, err, "failed to attach")
}

// The policy is attached in the role's partition (GovCloud, China).
func TestEnsureRole_PolicyInRolePartition(t *testing.T) {
	f := &fakeIAM{roleArn: "arn:aws-us-gov:iam::1:role/kcp-lambda-scanner"}
	_, err := (&Client{IAM: f}).EnsureRole(context.Background(), DeployOptions{})
	require.NoError(t, err)
	require.Len(t, f.attachIn, 1)
	assert.Equal(t, "arn:aws-us-gov:iam::aws:policy/service-role/AWSLambdaENIManagementAccess", aws.ToString(f.attachIn[0].PolicyArn))
}
