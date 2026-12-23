package catalog

import (
	"database/sql"
	"regexp"
	"slices"
	"strings"
)

// efsClientActions are the actions a file system policy decides here: the
// permissions of a client of the file system.
var efsClientActions = []string{"elasticfilesystem:clientmount", "elasticfilesystem:clientwrite", "elasticfilesystem:clientrootaccess", "elasticfilesystem:client*"}

// efsConditionKeys are the documented condition keys for EFS clients that a
// request to the local file path has a value for, with their operators.
var efsConditionKeys = map[string]string{
	"aws:securetransport":                           "Bool",
	"elasticfilesystem:accesspointarn":              "StringEquals",
	"elasticfilesystem:accessedviamounttarget":      "Bool",
	"elasticfilesystem:accessedviaregionalendpoint": "Bool",
}

// efsIdentity is the ARN of a role or user, the two forms that can name a
// simulator identity. Identities have no path, and a request does not tell
// which session of a role it belongs to.
var efsIdentity = regexp.MustCompile(`^arn:aws:iam::([0-9]{12}):(?:role|user)/[A-Za-z0-9_+=,.@-]{1,128}$`)

// efsPolicyStatements reads the policy of the file system arn as the
// statements that decide a client's request. A statement that never could is
// refused: one that names another file system or a principal no caller of the
// account can be. A statement may name only the client actions: the simulator
// does not apply the policy to operations of the EFS API, so a policy that
// would govern them is refused, and no policy can lock its author out of
// PutFileSystemPolicy.
func efsPolicyStatements(text, arn string) ([]latticeStatement, error) {
	refuse := func(reason string) error {
		return Failure("InvalidPolicyException", "The file system policy is not valid: "+reason)
	}
	if strings.Contains(text, "${") {
		return nil, refuse("the simulator evaluates no policy variables.")
	}
	statements, err := resourcePolicyStatements(text, arn, efsConditionKeys)
	if err != nil {
		return nil, refuse(err.Error())
	}
	account := strings.Split(arn, ":")[4]
	wholeAccount := func(principal string) bool {
		return principal == account || principal == "arn:aws:iam::"+account+":root"
	}
	for i, statement := range statements {
		for _, principal := range statement.principals {
			if identity := efsIdentity.FindStringSubmatch(principal); principal != "*" && !wholeAccount(principal) && (identity == nil || identity[1] != account) {
				return nil, refuse("a Principal must be *, the account " + account + " or the ARN of one of its roles or users without a path, not " + principal + ".")
			}
		}
		for _, resource := range statement.resources {
			if !latticeGlob(resource, arn) {
				return nil, refuse("every Resource must match this file system, " + arn + ", and " + resource + " does not.")
			}
		}
		for _, action := range statement.actions {
			if !slices.Contains(efsClientActions, strings.ToLower(action)) {
				return nil, refuse("the simulator evaluates it for file access only, so every Action must be elasticfilesystem:ClientMount, ClientWrite, ClientRootAccess or Client*, not " + action + ".")
			}
		}
		if !statement.deny {
			// Allowing the account only lets its IAM policies grant the action,
			// which they do on their own here. It is no grant to a caller.
			statements[i].principals = slices.DeleteFunc(statement.principals, wholeAccount)
		}
	}
	return statements, nil
}

// efsFileSystemPolicy implements PutFileSystemPolicy, DescribeFileSystemPolicy
// and DeleteFileSystemPolicy on the row of the file system, so the policy is
// deleted with it.
func efsFileSystemPolicy(q *request) (map[string]any, error) {
	authorized, fs, err := q.efsTarget("FileSystemId")
	if err != nil {
		return nil, err
	}
	policy := fs.Policy
	if q.op.Name == "DescribeFileSystemPolicy" {
		if policy == "" {
			return nil, &fault{kind: "notfound", code: "PolicyNotFound", message: "The default file system policy is in effect for " + authorized.ID + "."}
		}
	} else {
		policy, _ = q.input["Policy"].(string) // DeleteFileSystemPolicy has none
		if q.op.Name == "PutFileSystemPolicy" {
			if _, err := efsPolicyStatements(policy, authorized.ARN); err != nil {
				return nil, err
			}
		}
		err := q.commit(func(tx *sql.Tx) error {
			r, err := q.efsSame(tx, authorized, "FileSystemNotFound", "File system")
			if err != nil {
				return err
			}
			if fs, err = efsDecodeFS(r); err != nil {
				return err
			}
			fs.Policy = policy
			r.Document, _ = encodeDoc(fs)
			return updateRow(tx, r)
		})
		if err != nil || q.op.Name == "DeleteFileSystemPolicy" {
			return map[string]any{}, err
		}
	}
	return q.efsProject(q.official.Output, map[string]any{"FileSystemId": authorized.ID, "Policy": policy})
}
