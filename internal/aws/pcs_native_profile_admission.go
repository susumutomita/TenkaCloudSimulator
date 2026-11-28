package aws

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

var (
	errPCSProfileDependency = errors.New("PCS instance-profile dependency is invalid")
	errPCSProfileAuthority  = errors.New("PCS role passing is not authorized")
)

// These are actual profile and role incarnations, not just a reusable name.
// The future owning PCS record must retain them and revalidate in its transaction.
type pcsNativeProfileBinding struct {
	ProfileARN, ProfileID, RoleARN, RoleID string
}

// This is a trusted consumer component, not an independent wire operation.
// It never reads policy under the consumer's sole provider DB connection. The
// evaluator must have captured the same policy used for the PCS resource checks.
func admitPCSInstanceProfile(ctx context.Context, tx *sql.Tx, arn string, expected *pcsNativeProfileBinding, decide func(string, string, core.PolicyContext) string) (pcsNativeProfileBinding, error) {
	if tx == nil || decide == nil {
		return pcsNativeProfileBinding{}, fmt.Errorf("PCS requires a captured context-aware policy evaluator")
	}
	name, ok := strings.CutPrefix(arn, iamInstanceProfileARN)
	if !ok || !iamInlineName.MatchString(name) {
		return pcsNativeProfileBinding{}, fmt.Errorf("%w: use an actual root-path local instance-profile ARN", errPCSProfileDependency)
	}
	profile, err := iamProfileRead(ctx, tx, name, false)
	if err != nil {
		var missing ssmFailure
		if errors.As(err, &missing) && missing.code == "NoSuchEntity" {
			return pcsNativeProfileBinding{}, fmt.Errorf("%w: profile no longer exists", errPCSProfileDependency)
		}
		return pcsNativeProfileBinding{}, err
	}
	if profile.Arn != arn || len(profile.Roles) != 1 {
		return pcsNativeProfileBinding{}, fmt.Errorf("%w: profile must contain exactly one current role", errPCSProfileDependency)
	}
	role := profile.Roles[0]
	current := pcsNativeProfileBinding{profile.Arn, profile.InstanceProfileID, role.Arn, role.RoleID}
	if expected != nil && current != *expected {
		return pcsNativeProfileBinding{}, fmt.Errorf("%w: admitted profile or role incarnation changed", errPCSProfileDependency)
	}
	if err = pcsEC2ServiceTrust(role.AssumeRolePolicyDocument); err != nil {
		return pcsNativeProfileBinding{}, err
	}
	// The service is provider-derived. No wire header, template profile or
	// caller-provided service string enters this context.
	if decide("iam:PassRole", role.Arn, core.PolicyContext{"iam:PassedToService": "ec2.amazonaws.com"}) != "allowed" {
		return pcsNativeProfileBinding{}, errPCSProfileAuthority
	}
	return current, nil
}

func pcsEC2ServiceTrust(document string) error {
	if _, err := iamTrust(document); err != nil {
		return fmt.Errorf("invalid persisted PCS role trust: %w", err)
	}
	var trust struct {
		Version   string
		Statement iamTrustStatements
	}
	if err := iamStrictJSON([]byte(document), &trust); err != nil {
		return err
	}
	allowed, denied := false, false
	for _, statement := range trust.Statement {
		for _, service := range statement.Principal.Service {
			if service != "ec2.amazonaws.com" {
				continue
			}
			if len(statement.Condition) != 0 {
				return fmt.Errorf("%w: conditional EC2 service trust is unsupported", errPCSProfileDependency)
			}
			if statement.Effect == "Deny" {
				denied = true
			} else if statement.Effect == "Allow" {
				allowed = true
			}
		}
	}
	if !allowed || denied {
		return fmt.Errorf("%w: an unconditional EC2 service trust Allow without a matching Deny is required", errPCSProfileDependency)
	}
	return nil
}
