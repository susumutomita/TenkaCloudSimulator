package catalog

import (
	"database/sql"
	"encoding/json"
	"strings"
	"time"
	"unicode"
)

// latticePolicyBytes is the documented quota "Auth policy size": 10 kilobytes.
const latticePolicyBytes = 10 * 1024

// latticeStatement is one statement of an auth policy in the subset the
// simulator evaluates: Effect, Principal, Action and Resource.
type latticeStatement struct {
	deny       bool
	principals []string
	actions    []string
	resources  []string
}

func latticePolicyInvalid(message string) error {
	return Failure("ValidationException", "The auth policy is not valid: "+message)
}

// latticeStrings reads a policy element that is one string or a list of strings.
func latticeStrings(value any) ([]string, bool) {
	list, ok := value.([]any)
	if !ok {
		list = []any{value}
	}
	out := []string{}
	for _, item := range list {
		text, ok := item.(string)
		if !ok || text == "" {
			return nil, false
		}
		out = append(out, text)
	}
	return out, len(out) > 0
}

// latticeParsePolicy checks an auth policy and returns its statements. The
// policy elements the simulator cannot evaluate (Condition, NotPrincipal,
// NotAction, NotResource and service principals) are refused, so a stored
// policy never holds a rule that a request would silently skip.
func latticeParsePolicy(text string) ([]latticeStatement, error) {
	if len(text) > latticePolicyBytes {
		return nil, latticePolicyInvalid("it is larger than the 10 kilobyte auth policy quota.")
	}
	if strings.ContainsAny(text, "\r\n") {
		return nil, latticePolicyInvalid("the policy string must not contain newlines or blank lines.")
	}
	if strings.IndexFunc(text, unicode.IsControl) >= 0 {
		return nil, latticePolicyInvalid("it contains control characters.")
	}
	var document map[string]any
	if !uniqueGroupJSON([]byte(text)) || json.Unmarshal([]byte(text), &document) != nil || document == nil {
		return nil, latticePolicyInvalid("it must be one JSON object without duplicate keys.")
	}
	for key := range document {
		if key != "Version" && key != "Id" && key != "Statement" {
			return nil, latticePolicyInvalid("the element " + key + " is not a policy element.")
		}
	}
	if version, sent := document["Version"]; sent && version != "2012-10-17" && version != "2008-10-17" {
		return nil, latticePolicyInvalid("Version must be 2012-10-17 or 2008-10-17.")
	}
	if id, sent := document["Id"]; sent {
		if _, ok := id.(string); !ok {
			return nil, latticePolicyInvalid("Id must be a string.")
		}
	}
	items, ok := document["Statement"].([]any)
	if one, single := document["Statement"].(map[string]any); single {
		items, ok = []any{one}, true
	}
	if !ok || len(items) == 0 {
		return nil, latticePolicyInvalid("it needs at least one statement.")
	}
	statements := []latticeStatement{}
	for _, item := range items {
		raw, ok := item.(map[string]any)
		if !ok {
			return nil, latticePolicyInvalid("every statement must be an object.")
		}
		for key := range raw {
			switch key {
			case "Sid", "Effect", "Principal", "Action", "Resource":
			case "Condition", "NotPrincipal", "NotAction", "NotResource":
				return nil, latticePolicyInvalid("the simulator does not evaluate " + key + " and refuses a policy that uses it.")
			default:
				return nil, latticePolicyInvalid("the element " + key + " is not a statement element.")
			}
		}
		if sid, sent := raw["Sid"]; sent {
			if _, ok := sid.(string); !ok {
				return nil, latticePolicyInvalid("Sid must be a string.")
			}
		}
		statement := latticeStatement{deny: raw["Effect"] == "Deny"}
		if raw["Effect"] != "Allow" && raw["Effect"] != "Deny" {
			return nil, latticePolicyInvalid("Effect must be Allow or Deny.")
		}
		if raw["Principal"] == "*" {
			statement.principals = []string{"*"}
		} else {
			named, _ := raw["Principal"].(map[string]any)
			if statement.principals, ok = latticeStrings(named["AWS"]); !ok || len(named) != 1 {
				return nil, latticePolicyInvalid("Principal must be \"*\" or an object with only AWS principals; the simulator evaluates no service or federated principal.")
			}
		}
		var hasActions, hasResources bool
		statement.actions, hasActions = latticeStrings(raw["Action"])
		statement.resources, hasResources = latticeStrings(raw["Resource"])
		if !hasActions || !hasResources {
			return nil, latticePolicyInvalid("every statement needs Action and Resource as a string or a list of strings.")
		}
		statements = append(statements, statement)
	}
	return statements, nil
}

// latticeGlob matches an IAM pattern, where * is any run of characters and ?
// is any one character.
func latticeGlob(pattern, value string) bool {
	p, v := []rune(pattern), []rune(value)
	star, mark, i, j := -1, 0, 0, 0
	for j < len(v) {
		switch {
		case i < len(p) && (p[i] == '?' || p[i] == v[j]):
			i, j = i+1, j+1
		case i < len(p) && p[i] == '*':
			star, mark, i = i, j, i+1
		case star >= 0:
			mark++
			i, j = star+1, mark
		default:
			return false
		}
	}
	for i < len(p) && p[i] == '*' {
		i++
	}
	return i == len(p)
}

// latticeCallerIs reports whether a policy principal names the calling
// simulator identity: everyone, the account, or the role, user or role
// session of that name.
func latticeCallerIs(principal, account, name string) bool {
	return principal == "*" || principal == account || principal == "arn:aws:iam::"+account+":root" ||
		principal == "arn:aws:iam::"+account+":role/"+name || principal == "arn:aws:iam::"+account+":user/"+name ||
		strings.HasPrefix(principal, "arn:aws:sts::"+account+":assumed-role/"+name+"/")
}

// latticeDecide evaluates an auth policy for vpc-lattice-svcs:Invoke on one
// request resource: an explicit Deny wins, then an Allow, else nothing allows.
func latticeDecide(statements []latticeStatement, account, name, resource string) string {
	decision := "implicitDeny"
	for _, statement := range statements {
		matches := func(patterns []string, value string, fold bool) bool {
			for _, pattern := range patterns {
				if fold {
					pattern = strings.ToLower(pattern)
				}
				if latticeGlob(pattern, value) {
					return true
				}
			}
			return false
		}
		caller := false
		for _, principal := range statement.principals {
			caller = caller || latticeCallerIs(principal, account, name)
		}
		if !caller || !matches(statement.actions, "vpc-lattice-svcs:invoke", true) || !matches(statement.resources, resource, false) {
			continue
		}
		if statement.deny {
			return "explicitDeny"
		}
		decision = "allowed"
	}
	return decision
}

// latticeStoredPolicy reads the auth policy kept in a service network or
// service row. present is false when the resource has none.
func latticeStoredPolicy(r row) (policy map[string]any, present bool) {
	policy, present = r.Document[latticeAuthPolicyKey].(map[string]any)
	return policy, present
}

// latticePolicyTarget names the resource kind and ARN of an auth policy
// identifier. A resource configuration never exists in the simulator.
func (q *request) latticePolicyTarget(identifier string) (string, string) {
	kind := "resourceConfiguration"
	switch {
	case strings.HasPrefix(identifier, "sn-") || strings.Contains(identifier, ":servicenetwork/"):
		kind = "serviceNetwork"
	case strings.HasPrefix(identifier, "svc-") || strings.Contains(identifier, ":service/"):
		kind = "service"
	}
	return kind, q.latticeARN(kind, identifier)
}

// latticeAuthPolicy implements PutAuthPolicy, GetAuthPolicy and
// DeleteAuthPolicy. The policy is stored in the row of its service network or
// service, so it is deleted with that resource.
func latticeAuthPolicy(q *request) (map[string]any, error) {
	identifier, _ := q.input["resourceIdentifier"].(string)
	kind, arn := q.latticePolicyTarget(identifier)
	text, _ := q.input["policy"].(string)
	if q.op.Name == "PutAuthPolicy" {
		if _, err := latticeParsePolicy(text); err != nil {
			return nil, err
		}
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	state := func(r row) string {
		if r.Document["authType"] == "AWS_IAM" {
			return "Active"
		}
		return "Inactive"
	}
	if q.op.Name == "GetAuthPolicy" {
		r, err := q.latticeRow(q.e.store.db, kind, arn, identifier)
		if err != nil {
			return nil, err
		}
		policy, present := latticeStoredPolicy(r)
		if !present {
			return nil, &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The resource " + identifier + " has no auth policy.",
				fields: map[string]any{"resourceId": identifier, "resourceType": "authpolicy"}}
		}
		return q.latticeProject(q.official.Output, map[string]any{"policy": policy["policy"], "state": state(r),
			"createdAt": policy["createdAt"], "lastUpdatedAt": policy["lastUpdatedAt"]})
	}
	out := map[string]any{}
	err := q.commit(func(tx *sql.Tx) error {
		r, err := q.latticeRow(tx, kind, arn, identifier)
		if err != nil {
			return err
		}
		previous, present := latticeStoredPolicy(r)
		if q.op.Name == "DeleteAuthPolicy" {
			if !present {
				return nil
			}
			delete(r.Document, latticeAuthPolicyKey)
			return updateRow(tx, r)
		}
		now := q.now().Format(time.RFC3339Nano)
		stored := map[string]any{"policy": text, "createdAt": now, "lastUpdatedAt": now}
		if present {
			stored["createdAt"] = previous["createdAt"]
		}
		r.Document[latticeAuthPolicyKey] = stored
		out["policy"], out["state"] = text, state(r)
		return updateRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.latticeProject(q.official.Output, out)
}
