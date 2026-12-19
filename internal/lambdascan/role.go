package lambdascan

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/smithy-go"
)

const (
	// DefaultRoleName is the execution role shared by every scan function. It is created when
	// missing and never deleted: Lambda releases a function's VPC network interfaces some minutes
	// after the function is deleted, using this role, so deleting it strands them.
	DefaultRoleName = "kcp-lambda-scanner"

	// ENIManagementPolicyArn is the only policy attached to the role (VPC network interfaces), in
	// the commercial partition; see eniPolicyArn for other partitions.
	ENIManagementPolicyArn = "arn:aws:iam::aws:policy/service-role/AWSLambdaENIManagementAccess"

	lambdaTrustPolicy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
)

// DeployOptions configures the role and the function.
type DeployOptions struct {
	RoleName               string // default DefaultRoleName; an existing role gets AWSLambdaENIManagementAccess attached (see EnsureRole)
	PermissionsBoundaryArn string // set on the role when it is created
	Tags                   map[string]string

	FunctionName     string // default NewFunctionName()
	SubnetIDs        []string
	SecurityGroupIDs []string
	ZipBytes         []byte
}

func (o DeployOptions) roleName() string {
	if o.RoleName == "" {
		return DefaultRoleName
	}
	return o.RoleName
}

// EnsureRole returns the ARN of the execution role, creating it when missing. It always attaches
// AWSLambdaENIManagementAccess (idempotent), which repairs a role an earlier failed run created
// without it. For a role that already exists, AccessDenied on the attach is tolerated: an admin
// may have pre-provisioned it, granting only iam:GetRole and iam:PassRole. It never deletes.
func (c *Client) EnsureRole(ctx context.Context, opts DeployOptions) (string, error) {
	name := opts.roleName()
	out, err := c.IAM.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(name)})
	var roleArn string
	existed := false
	switch {
	case err == nil:
		if out.Role == nil {
			return "", fmt.Errorf("iam:GetRole returned no role for %s", name)
		}
		roleArn = aws.ToString(out.Role.Arn)
		existed = true
	case isNoSuchEntity(err):
		in := &iam.CreateRoleInput{
			RoleName:                 aws.String(name),
			AssumeRolePolicyDocument: aws.String(lambdaTrustPolicy),
			Description:              aws.String("Execution role for kcp scan Lambda functions (VPC network access only). Kept between scans."),
			Tags:                     iamTags(opts.Tags),
		}
		if opts.PermissionsBoundaryArn != "" {
			in.PermissionsBoundary = aws.String(opts.PermissionsBoundaryArn)
		}
		created, err := c.IAM.CreateRole(ctx, in)
		switch {
		case err == nil:
			if created.Role == nil {
				return "", fmt.Errorf("iam:CreateRole returned no role for %s", name)
			}
			roleArn = aws.ToString(created.Role.Arn)
		case isEntityAlreadyExists(err):
			// Another run created it between our GetRole and CreateRole: use it as an existing role.
			got, gerr := c.IAM.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(name)})
			if gerr != nil {
				return "", fmt.Errorf("failed to get IAM role %s after a concurrent create: %w", name, gerr)
			}
			if got.Role == nil {
				return "", fmt.Errorf("iam:GetRole returned no role for %s", name)
			}
			roleArn = aws.ToString(got.Role.Arn)
			existed = true
		default:
			return "", fmt.Errorf("failed to create IAM role %s: %w", name, err)
		}
	default:
		return "", fmt.Errorf("failed to get IAM role %s: %w", name, err)
	}

	policyArn := eniPolicyArn(roleArn)
	if _, err := c.IAM.AttachRolePolicy(ctx, &iam.AttachRolePolicyInput{
		RoleName:  aws.String(name),
		PolicyArn: aws.String(policyArn),
	}); err != nil {
		if existed && isAccessDenied(err) {
			slog.Debug("not allowed to attach the ENI management policy to the existing IAM role; using it as-is", "role", name, "error", err)
			return roleArn, nil
		}
		return "", fmt.Errorf("failed to attach %s to IAM role %s: %w", policyArn, name, err)
	}
	return roleArn, nil
}

// eniPolicyArn returns ENIManagementPolicyArn in roleArn's partition (aws, aws-cn, aws-us-gov).
func eniPolicyArn(roleArn string) string {
	parts := strings.SplitN(roleArn, ":", 3)
	if len(parts) < 3 || parts[0] != "arn" || parts[1] == "" {
		return ENIManagementPolicyArn
	}
	return "arn:" + parts[1] + strings.TrimPrefix(ENIManagementPolicyArn, "arn:aws")
}

func isAccessDenied(err error) bool {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	code := apiErr.ErrorCode()
	return code == "AccessDenied" || code == "AccessDeniedException"
}

func isNoSuchEntity(err error) bool {
	var nse *iamtypes.NoSuchEntityException
	return errors.As(err, &nse)
}

func isEntityAlreadyExists(err error) bool {
	var eae *iamtypes.EntityAlreadyExistsException
	return errors.As(err, &eae)
}

func iamTags(tags map[string]string) []iamtypes.Tag {
	if len(tags) == 0 {
		return nil
	}
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]iamtypes.Tag, 0, len(keys))
	for _, k := range keys {
		out = append(out, iamtypes.Tag{Key: aws.String(k), Value: aws.String(tags[k])})
	}
	return out
}
