package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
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
	ProfileARN, ProfileID, RoleARN, RoleID, ClusterARN string
}

// This is a trusted consumer component, not an independent wire operation.
// It never reads policy under the consumer's sole provider DB connection. The
// evaluator must have captured the same policy used for the PCS resource checks.
func admitPCSInstanceProfile(ctx context.Context, tx *sql.Tx, arn, clusterARN string, expected *pcsNativeProfileBinding, decide func(string, string, core.PolicyContext) string) (pcsNativeProfileBinding, error) {
	if tx == nil || decide == nil {
		return pcsNativeProfileBinding{}, fmt.Errorf("PCS requires a captured context-aware policy evaluator")
	}
	scope := regexp.MustCompile(`^arn:aws:pcs:([a-z0-9-]+):000000000000:cluster/pcs_[A-Za-z0-9]{10}$`).FindStringSubmatch(clusterARN)
	if len(scope) != 2 || !slices.Contains(Regions, scope[1]) {
		return pcsNativeProfileBinding{}, fmt.Errorf("%w: require the owning transaction's canonical local cluster ARN", errPCSProfileDependency)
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
	// The service is provider-derived. No wire header, template profile or
	// caller-provided service string enters this context.
	if decide("iam:PassRole", role.Arn, core.PolicyContext{"iam:PassedToService": "ec2.amazonaws.com"}) != "allowed" {
		return pcsNativeProfileBinding{}, errPCSProfileAuthority
	}
	if role.Path != "/" || !strings.HasPrefix(role.RoleName, "AWSPCS") {
		return pcsNativeProfileBinding{}, fmt.Errorf("%w: local native roles support root paths and PCS requires an AWSPCS role-name prefix", errPCSProfileDependency)
	}
	current := pcsNativeProfileBinding{profile.Arn, profile.InstanceProfileID, role.Arn, role.RoleID, clusterARN}
	if expected != nil && current != *expected {
		return pcsNativeProfileBinding{}, fmt.Errorf("%w: admitted profile or role incarnation changed", errPCSProfileDependency)
	}
	if err = pcsEC2ServiceTrust(role.AssumeRolePolicyDocument); err != nil {
		return pcsNativeProfileBinding{}, err
	}
	if err = pcsRoleRegistrationPermission(ctx, tx, role, clusterARN); err != nil {
		return pcsNativeProfileBinding{}, err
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

// Rebuild current native role policy sources inside this same consumer Tx;
// a legacy aggregate identity row is never adopted as role authority.
func pcsRoleRegistrationPermission(ctx context.Context, tx *sql.Tx, role IAMRole, clusterARN string) error {
	frame, err := iamInlineMutationFrame(ctx, tx, role)
	if err != nil {
		return err
	}
	if len(frame.inline) > 10 {
		return iamManagedBad()
	}
	effective := core.Policy{Version: "2012-10-17"}
	appendPolicy := func(document string) error {
		if len(document) > 32<<10 {
			return iamManagedBad()
		}
		part, e := core.ParsePolicy([]byte(document))
		if e != nil {
			return e
		}
		effective.Statement = append(effective.Statement, part.Statement...)
		if len(effective.Statement) > 100 {
			return iamManagedBad()
		}
		return nil
	}
	names := make([]string, 0, len(frame.inline))
	for name := range frame.inline {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		document := frame.inline[name]
		if !iamInlineName.MatchString(name) {
			return iamManagedBad()
		}
		if err = appendPolicy(document); err != nil {
			return err
		}
	}
	for _, policy := range frame.managed {
		for _, version := range policy.versions {
			if version.IsDefaultVersion {
				if err = appendPolicy(version.Document); err != nil {
					return err
				}
			}
		}
	}
	var aggregate string
	aggregateErr := tx.QueryRowContext(ctx, `SELECT document FROM identity_policies WHERE name=?`, role.RoleName).Scan(&aggregate)
	if len(effective.Statement) == 0 {
		if aggregateErr != nil && !errors.Is(aggregateErr, sql.ErrNoRows) {
			return aggregateErr
		}
		if aggregateErr == nil {
			return iamManagedBad()
		}
	} else {
		if aggregateErr != nil {
			return aggregateErr
		}
		normalized, e := json.Marshal(effective)
		if e != nil {
			return e
		}
		if len(normalized) > 32<<10 || aggregate != string(normalized) {
			return iamManagedBad()
		}
	}
	// No compute-agent credentials or context are invented. Conditional role
	// policies remain unsupported by this bounded registration prerequisite.
	if core.Evaluate(effective, "pcs:RegisterComputeNodeGroupInstance", clusterARN) != "allowed" {
		return fmt.Errorf("%w: contained role must permit pcs:RegisterComputeNodeGroupInstance on the actual cluster", errPCSProfileDependency)
	}
	return nil
}
