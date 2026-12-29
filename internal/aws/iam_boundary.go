package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// A role has at most one permissions boundary, which is a managed policy. It
// grants nothing: iamSyncPolicy saves its statements beside those of the role,
// and core allows an action only if both do.
// https://docs.aws.amazon.com/IAM/latest/UserGuide/access_policies_boundaries.html
const iamBoundarySchema = `CREATE TABLE IF NOT EXISTS aws_iam_role_boundaries (
 role_name TEXT PRIMARY KEY COLLATE NOCASE, role_id TEXT NOT NULL,
 policy_name TEXT NOT NULL COLLATE NOCASE, policy_id TEXT NOT NULL,
 FOREIGN KEY(role_name,role_id) REFERENCES aws_iam_roles(name,role_id),
 FOREIGN KEY(policy_name,policy_id) REFERENCES aws_iam_managed_policies(name,policy_id));`

// iamAttachedBoundary is the AttachedPermissionsBoundary of the API.
type iamAttachedBoundary struct {
	Type string `xml:"PermissionsBoundaryType"`
	ARN  string `xml:"PermissionsBoundaryArn"`
}

// SetBoundary replaces the boundary of a role. No ARN removes it.
func (s *IAMRoleStore) SetBoundary(ctx context.Context, name, arn string, expectedRoleID ...string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = iamSetBoundaryTx(ctx, tx, name, arn, expectedRoleID...); err != nil {
		return err
	}
	return tx.Commit()
}

func iamSetBoundaryTx(ctx context.Context, tx *sql.Tx, name, arn string, expectedRoleID ...string) (IAMRole, error) {
	role, err := iamManagedRole(ctx, tx, name)
	if err != nil {
		return role, err
	}
	if err = iamManagedExpectedRole(role, expectedRoleID); err != nil {
		return role, err
	}
	if arn == "" {
		if role.PermissionsBoundary == "" {
			return role, ssmFailure{"NoSuchEntity", "The role has no permissions boundary."}
		}
		err = iamExactlyOne(tx.ExecContext(ctx, "DELETE FROM aws_iam_role_boundaries WHERE role_name=? AND role_id=?", role.RoleName, role.RoleID))
	} else {
		var policy iamManagedRecord
		if policy, err = iamManagedRead(ctx, tx, arn); err != nil {
			if missing := (ssmFailure{}); errors.As(err, &missing) && missing.code == "NoSuchEntity" {
				err = ssmFailure{"NoSuchEntity", "The policy of the permissions boundary does not exist: " + arn}
			}
			return role, err
		}
		err = iamExactlyOne(tx.ExecContext(ctx, `INSERT INTO aws_iam_role_boundaries(role_name,role_id,policy_name,policy_id) VALUES(?,?,?,?)
 ON CONFLICT(role_name) DO UPDATE SET role_id=excluded.role_id,policy_name=excluded.policy_name,policy_id=excluded.policy_id`, role.RoleName, role.RoleID, iamManagedKey(policy), policy.PolicyID))
	}
	if err != nil {
		return role, err
	}
	if err = iamSyncPolicy(ctx, tx, role.RoleName); err != nil {
		return role, err
	}
	role.PermissionsBoundary = arn
	after, err := iamManagedRole(ctx, tx, role.RoleName)
	if err == nil && after != role {
		err = iamManagedBad()
	}
	return after, err
}

// iamBoundaryStatements returns nil for a role without a boundary.
func iamBoundaryStatements(ctx context.Context, tx *sql.Tx, role IAMRole) (core.Statements, error) {
	if role.PermissionsBoundary == "" {
		return nil, nil
	}
	policy, err := iamManagedRead(ctx, tx, role.PermissionsBoundary)
	if err != nil {
		if missing := (ssmFailure{}); errors.As(err, &missing) {
			return nil, iamManagedBad()
		}
		return nil, err
	}
	at := slices.IndexFunc(policy.versions, func(v IAMManagedPolicyVersion) bool { return v.IsDefaultVersion })
	document, err := core.ParsePolicy([]byte(policy.versions[at].Document))
	return document.Statement, err
}

// withoutBoundary returns the saved policy of a role as it would be without the
// boundary. A stack does not own a boundary that someone sets on its role: it is
// no drift, and the deletion of the role removes it.
func withoutBoundary(saved string) (string, error) {
	if saved == "" {
		return saved, nil
	}
	policy, err := core.ParseRolePolicy([]byte(saved))
	if err != nil || policy.Boundary == nil {
		return saved, err
	}
	if len(policy.Statement) == 0 {
		return "", nil // Without its boundary, the role would have no saved policy.
	}
	policy.Boundary = nil
	data, err := json.Marshal(policy)
	return string(data), err
}

// iamBoundaryActions are the operations whose requests have the key
// iam:PermissionsBoundary. true marks those that set it; the others are about a
// role that has it.
// https://docs.aws.amazon.com/service-authorization/latest/reference/list_awsidentityandaccessmanagementiam.html
var iamBoundaryActions = map[string]bool{
	"CreateRole": true, "PutRolePermissionsBoundary": true, "DeleteRolePermissionsBoundary": false,
	"PutRolePolicy": false, "DeleteRolePolicy": false, "AttachRolePolicy": false, "DetachRolePolicy": false,
}

// iamConditions returns the condition keys of an IAM request that the simulator
// knows, and those that the request does not have.
func iamConditions(action, boundary, policyARN string, role IAMRole) (core.PolicyContext, []string) {
	values, absent := core.PolicyContext{}, []string{"iam:PassedToService"}
	set := func(key, value string, has bool) {
		if has && value != "" {
			values[key] = value
		} else {
			absent = append(absent, key)
		}
	}
	sets, has := iamBoundaryActions[action]
	if !sets {
		boundary = role.PermissionsBoundary
	}
	set("iam:PermissionsBoundary", boundary, has)
	set("iam:PolicyARN", policyARN, action == "AttachRolePolicy" || action == "DetachRolePolicy")
	return values, absent
}

// passedTo is what a request says that hands a role to a service.
func passedTo(service string) core.PolicyContext {
	return core.PolicyContext{"iam:PassedToService": service + ".amazonaws.com"}
}

// withCaller adds what the simulator knows about the caller of every request.
func withCaller(ctx context.Context, values core.PolicyContext) core.PolicyContext {
	caller, ok := SDKIdentityFromContext(ctx)
	if !ok || caller.UserID == "" {
		return values
	}
	known := core.PolicyContext{"aws:userid": caller.UserID}
	maps.Copy(known, values)
	return known
}
