package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// dsqlStrings reads an element that is one string or a list of strings.
func dsqlStrings(value any) ([]string, bool) {
	list, ok := value.([]any)
	if !ok {
		list = []any{value}
	}
	var out []string
	for _, item := range list {
		text, ok := item.(string)
		if !ok || text == "" || strings.Contains(text, "${") {
			return nil, false
		}
		out = append(out, text)
	}
	return out, len(out) > 0
}

// dsqlCallerIs reports whether a policy principal names the calling simulator
// principal: the account, or the role, user or role session of that name.
func (q *request) dsqlCallerIs(principal string) bool {
	account, name := q.e.cfg.Account, q.principal
	return principal == account || principal == "arn:aws:iam::"+account+":root" ||
		principal == "arn:aws:iam::"+account+":role/"+name || principal == "arn:aws:iam::"+account+":user/"+name ||
		strings.HasPrefix(principal, "arn:aws:sts::"+account+":assumed-role/"+name+"/")
}

// dsqlCheckPolicy applies the documented requirements for a cluster resource
// policy. The stored policy is never evaluated for an access decision; the
// only analysis is the lockout safety check on its Deny statements.
func (q *request) dsqlCheckPolicy(text, arn string, bypass bool) error {
	var doc map[string]any
	decoder := json.NewDecoder(strings.NewReader(text))
	if err := decoder.Decode(&doc); err != nil || doc == nil || decoder.Decode(new(any)) != io.EOF {
		return dsqlInvalid("The policy must be one JSON object.")
	}
	for key := range doc {
		if key != "Version" && key != "Id" && key != "Statement" {
			return dsqlInvalid("The policy element %s is not supported.", key)
		}
	}
	if doc["Version"] != "2012-10-17" {
		return dsqlInvalid("The policy Version must be 2012-10-17.")
	}
	statements, ok := doc["Statement"].([]any)
	if one, single := doc["Statement"].(map[string]any); single {
		statements, ok = []any{one}, true
	}
	if !ok || len(statements) == 0 {
		return dsqlInvalid("The policy needs at least one statement.")
	}
	var denies core.Statements
	for i, item := range statements {
		statement, _ := item.(map[string]any)
		for key := range statement {
			switch key {
			case "Sid", "Effect", "Principal", "Action", "Resource", "Condition":
			case "NotPrincipal", "NotResource":
				return dsqlInvalid("Aurora DSQL does not support %s in a cluster policy.", key)
			default:
				return dsqlInvalid("The simulator does not analyse the statement element %s.", key)
			}
		}
		effect := statement["Effect"]
		if effect != "Allow" && effect != "Deny" {
			return dsqlInvalid("Statement %d needs Effect Allow or Deny.", i+1)
		}
		principals := []string{"*"}
		if statement["Principal"] != "*" {
			named, _ := statement["Principal"].(map[string]any)
			if _, service := named["Service"]; service {
				return dsqlInvalid("A cluster policy cannot name a service principal.")
			}
			if principals, ok = dsqlStrings(named["AWS"]); !ok || len(named) != 1 {
				return dsqlInvalid("Statement %d needs a Principal that is \"*\" or lists AWS principals.", i+1)
			}
		}
		actions, hasActions := dsqlStrings(statement["Action"])
		resources, hasResources := dsqlStrings(statement["Resource"])
		if !hasActions || !hasResources {
			return dsqlInvalid("Statement %d needs Action and Resource as plain strings without policy variables.", i+1)
		}
		if condition, present := statement["Condition"]; present {
			if _, ok := condition.(map[string]any); !ok {
				return dsqlInvalid("Statement %d has a Condition that is not an object.", i+1)
			}
		}
		public, caller := false, false
		for _, principal := range principals {
			public = public || principal == "*"
			caller = caller || principal == "*" || q.dsqlCallerIs(principal)
		}
		if effect == "Allow" && public {
			// Condition keys are not evaluated, so a condition cannot narrow it.
			return dsqlInvalid("Statement %d grants public access through a wildcard principal.", i+1)
		}
		if effect == "Deny" && caller {
			denies = append(denies, core.Statement{Effect: "Deny", Action: actions, Resource: resources})
		}
	}
	if bypass || len(denies) == 0 {
		return nil
	}
	// A condition on a Deny statement is counted as met: the statement was
	// added above without it, and the identity-policy evaluator decides.
	lock := core.Policy{Version: "2012-10-17", Statement: denies}
	if core.Evaluate(lock, "dsql:PutClusterPolicy", arn) == "explicitDeny" && core.Evaluate(lock, "dsql:DeleteClusterPolicy", arn) == "explicitDeny" {
		return dsqlInvalid("The policy denies the caller both dsql:PutClusterPolicy and dsql:DeleteClusterPolicy on this cluster; set bypassPolicyLockoutSafetyCheck to accept that.")
	}
	return nil
}

// dsqlStoredPolicy reads the policy record of a cluster. The record outlives a
// deleted policy so that a later policy continues the version sequence.
func (q *request) dsqlStoredPolicy(db querier, id string) (policy string, version int64, present bool, err error) {
	err = db.QueryRow("SELECT policy,version,present FROM aws_dsql_policies WHERE region=? AND cluster=?", q.region, id).Scan(&policy, &version, &present)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return policy, version, present, err
}

// dsqlExpected refuses a change whose expectedPolicyVersion is not current.
func (q *request) dsqlExpected(id string, version int64, present bool) error {
	expected, sent := q.input["expectedPolicyVersion"].(string)
	if sent && (!present || expected != strconv.FormatInt(version, 10)) {
		return dsqlConflict(id, "expectedPolicyVersion %s is not the current policy version of cluster %s.", expected, id)
	}
	return nil
}

func dsqlNoPolicy(id string) error {
	return dsqlMissing(id, "policy", "The cluster "+id+" has no resource-based policy.")
}

func (q *request) dsqlPutPolicy() (map[string]any, error) {
	text, _ := q.input["policy"].(string)
	bypass, _ := q.input["bypassPolicyLockoutSafetyCheck"].(bool)
	return q.dsqlInCluster(func(tx *sql.Tx, r row) (map[string]any, error) {
		if err := q.dsqlCheckPolicy(text, r.ARN, bypass); err != nil {
			return nil, err
		}
		return q.dsqlOnce(tx, func(tx *sql.Tx) (map[string]any, error) {
			_, version, present, err := q.dsqlStoredPolicy(tx, r.ID)
			if err != nil {
				return nil, err
			}
			if err := q.dsqlExpected(r.ID, version, present); err != nil {
				return nil, err
			}
			version++
			if _, err := tx.ExecContext(q.ctx, "INSERT OR REPLACE INTO aws_dsql_policies VALUES(?,?,?,?,1)", q.region, r.ID, text, version); err != nil {
				return nil, err
			}
			return map[string]any{"policyVersion": strconv.FormatInt(version, 10)}, nil
		})
	})
}

func (q *request) dsqlGetPolicy() (map[string]any, error) {
	r, err := q.dsqlTarget()
	if err != nil {
		return nil, err
	}
	text, version, present, err := q.dsqlStoredPolicy(q.e.store.db, r.ID)
	if err != nil {
		return nil, err
	}
	if !present {
		return nil, dsqlNoPolicy(r.ID)
	}
	return map[string]any{"policy": text, "policyVersion": strconv.FormatInt(version, 10)}, nil
}

func (q *request) dsqlDeletePolicy() (map[string]any, error) {
	return q.dsqlInCluster(func(tx *sql.Tx, r row) (map[string]any, error) {
		return q.dsqlOnce(tx, func(tx *sql.Tx) (map[string]any, error) {
			_, version, present, err := q.dsqlStoredPolicy(tx, r.ID)
			if err != nil {
				return nil, err
			}
			if !present {
				return nil, dsqlNoPolicy(r.ID)
			}
			if err := q.dsqlExpected(r.ID, version, true); err != nil {
				return nil, err
			}
			if _, err := tx.ExecContext(q.ctx, "UPDATE aws_dsql_policies SET policy='', present=0 WHERE region=? AND cluster=?", q.region, r.ID); err != nil {
				return nil, err
			}
			return map[string]any{"policyVersion": strconv.FormatInt(version, 10)}, nil
		})
	})
}
