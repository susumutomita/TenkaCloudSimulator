package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// latticePolicyBytes is the documented quota "Auth policy size": 10 kilobytes.
const latticePolicyBytes = 10 * 1024

// latticeStatement is one statement of an auth policy, of an Amazon EFS file
// system policy or of an Amazon OpenSearch Service domain access policy, in the
// subset the simulator evaluates: Effect, Principal, Action, Resource and the
// Condition keys the service allows.
type latticeStatement struct {
	deny       bool
	principals []string
	actions    []string
	resources  []string
	// conditions maps a lower-case condition key to the values that meet it.
	conditions map[string][]string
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
	statements, err := resourcePolicyStatements(text, "", nil)
	if err != nil {
		return nil, latticePolicyInvalid(err.Error())
	}
	return statements, nil
}

// resourcePolicyStatements reads the statements of a resource policy and
// refuses every element the simulator does not evaluate. resource stands for
// a missing Resource element, which is required when it is empty. keys maps
// each lower-case condition key that is evaluated to its one operator, Bool,
// StringEquals or IpAddress.
func resourcePolicyStatements(text, resource string, keys map[string]string) ([]latticeStatement, error) {
	var document map[string]any
	if !uniqueGroupJSON([]byte(text)) || json.Unmarshal([]byte(text), &document) != nil || document == nil {
		return nil, errors.New("it must be one JSON object without duplicate keys.")
	}
	for key := range document {
		if key != "Version" && key != "Id" && key != "Statement" {
			return nil, errors.New("the element " + key + " is not a policy element.")
		}
	}
	if version, sent := document["Version"]; sent && version != "2012-10-17" && version != "2008-10-17" {
		return nil, errors.New("Version must be 2012-10-17 or 2008-10-17.")
	}
	if id, sent := document["Id"]; sent {
		if _, ok := id.(string); !ok {
			return nil, errors.New("Id must be a string.")
		}
	}
	items, ok := document["Statement"].([]any)
	if one, single := document["Statement"].(map[string]any); single {
		items, ok = []any{one}, true
	}
	if !ok || len(items) == 0 {
		return nil, errors.New("it needs at least one statement.")
	}
	statements := []latticeStatement{}
	for _, item := range items {
		raw, ok := item.(map[string]any)
		if !ok {
			return nil, errors.New("every statement must be an object.")
		}
		for key := range raw {
			switch key {
			case "Sid", "Effect", "Principal", "Action", "Resource":
			case "Condition", "NotPrincipal", "NotAction", "NotResource":
				if key != "Condition" || keys == nil {
					return nil, errors.New("the simulator does not evaluate " + key + " and refuses a policy that uses it.")
				}
			default:
				return nil, errors.New("the element " + key + " is not a statement element.")
			}
		}
		if sid, sent := raw["Sid"]; sent {
			if _, ok := sid.(string); !ok {
				return nil, errors.New("Sid must be a string.")
			}
		}
		statement := latticeStatement{deny: raw["Effect"] == "Deny"}
		if raw["Effect"] != "Allow" && raw["Effect"] != "Deny" {
			return nil, errors.New("Effect must be Allow or Deny.")
		}
		if raw["Principal"] == "*" {
			statement.principals = []string{"*"}
		} else {
			named, _ := raw["Principal"].(map[string]any)
			if statement.principals, ok = latticeStrings(named["AWS"]); !ok || len(named) != 1 {
				return nil, errors.New("Principal must be \"*\" or an object with only AWS principals; the simulator evaluates no service or federated principal.")
			}
		}
		if _, sent := raw["Resource"]; !sent && resource != "" {
			raw["Resource"] = resource
		}
		if condition, sent := raw["Condition"]; sent {
			if statement.conditions, ok = resourcePolicyConditions(condition, keys); !ok {
				return nil, errors.New("a Condition may use only these keys, each with its operator and plain values: " + resourcePolicyKeys(keys) + ".")
			}
		}
		var hasActions, hasResources bool
		statement.actions, hasActions = latticeStrings(raw["Action"])
		statement.resources, hasResources = latticeStrings(raw["Resource"])
		if !hasActions || !hasResources {
			return nil, errors.New("every statement needs Action and Resource as a string or a list of strings.")
		}
		statements = append(statements, statement)
	}
	return statements, nil
}

// accountIdentity is the ARN of a role or user, the two forms that can name a
// simulator identity. Identities have no path, and a request does not tell
// which session of a role it belongs to.
var accountIdentity = regexp.MustCompile(`^arn:aws:iam::([0-9]{12}):(?:role|user)/[A-Za-z0-9_+=,.@-]{1,128}$`)

// accountPolicyStatements reads a resource policy that decides requests of the
// identities of account. A statement that never could decide one is refused: a
// principal that no caller of the account can be, or whatever applies reports
// about the statement. Allowing the account only lets its IAM policies grant
// the action, which they do on their own here, so it is no grant to a caller.
func accountPolicyStatements(text, resource, account string, keys map[string]string, applies func(latticeStatement) error) ([]latticeStatement, error) {
	if strings.Contains(text, "${") {
		return nil, errors.New("the simulator evaluates no policy variables.")
	}
	statements, err := resourcePolicyStatements(text, resource, keys)
	if err != nil {
		return nil, err
	}
	wholeAccount := func(principal string) bool {
		return principal == account || principal == "arn:aws:iam::"+account+":root"
	}
	for i, statement := range statements {
		for _, principal := range statement.principals {
			if identity := accountIdentity.FindStringSubmatch(principal); principal != "*" && !wholeAccount(principal) && (identity == nil || identity[1] != account) {
				return nil, errors.New("a Principal must be *, the account " + account + " or the ARN of one of its roles or users without a path, not " + principal + ".")
			}
		}
		if err := applies(statement); err != nil {
			return nil, err
		}
		if !statement.deny {
			statements[i].principals = slices.DeleteFunc(statement.principals, wholeAccount)
		}
	}
	return statements, nil
}

// combinedDecision joins what the identity policy of a caller and a resource
// policy of the same account decide: an explicit deny in either wins, and an
// allow in either is enough. See beyondBoundary for a caller with a boundary.
func combinedDecision(identity, policy string) string {
	if identity == "allowed" && policy == "explicitDeny" || identityOpen(identity) && policy != "implicitDeny" {
		return policy
	}
	return identity
}

// identityOpen reports whether a resource policy can still allow what the
// identity policy of the caller did not.
func identityOpen(identity string) bool {
	return identity == "implicitDeny" || identity == core.BoundaryDeny
}

// beyondBoundary returns the statements that count for a caller. A permissions
// boundary that does not allow the action limits what a statement gives to the
// ARN of the role, but not what it gives to everyone.
func beyondBoundary(identity string, statements []latticeStatement) []latticeStatement {
	if identity != core.BoundaryDeny {
		return statements
	}
	counted := slices.Clone(statements)
	for i, statement := range counted {
		if !statement.deny {
			counted[i].principals = slices.DeleteFunc(slices.Clone(statement.principals), func(principal string) bool { return principal != "*" })
		}
	}
	return counted
}

// resourcePolicyConditions reads a Condition element: every key must be one
// of keys, under its operator, with plain values. It is all or nothing, so no
// condition is ever dropped.
func resourcePolicyConditions(condition any, keys map[string]string) (map[string][]string, bool) {
	operators, ok := condition.(map[string]any)
	out := map[string][]string{}
	for operator, terms := range operators {
		named, _ := terms.(map[string]any)
		ok = ok && len(named) > 0
		for key, value := range named {
			key = strings.ToLower(key)
			if flag, isBool := value.(bool); isBool {
				value = strconv.FormatBool(flag)
			}
			values, plain := latticeStrings(value)
			if _, repeated := out[key]; !plain || repeated || keys[key] == "" || keys[key] != operator {
				return nil, false
			}
			for i := range values {
				if operator == "IpAddress" && !addressBlock(values[i]).IsValid() {
					return nil, false
				}
				if operator == "Bool" {
					values[i] = strings.ToLower(values[i])
					if values[i] != "true" && values[i] != "false" {
						return nil, false
					}
				}
			}
			out[key] = values
		}
	}
	return out, ok && len(out) > 0
}

// addressBlock reads an address or a CIDR block of an IpAddress condition. The
// zero block, which holds no address, stands for anything else.
func addressBlock(text string) netip.Prefix {
	if address, err := netip.ParseAddr(text); err == nil && address.Zone() == "" {
		return netip.PrefixFrom(address, address.BitLen())
	}
	block, _ := netip.ParsePrefix(text)
	return block
}

// conditionMet reports whether a request value meets a condition key: an
// address lies in one of the blocks, any other value is one of those accepted.
func conditionMet(key string, accepted []string, value string) bool {
	if key != "aws:sourceip" {
		return slices.Contains(accepted, value)
	}
	address, err := netip.ParseAddr(value)
	return err == nil && slices.ContainsFunc(accepted, func(text string) bool { return addressBlock(text).Contains(address.Unmap()) })
}

// resourcePolicyKeys names the supported condition keys for a refusal.
func resourcePolicyKeys(keys map[string]string) string {
	out := []string{}
	for key, operator := range keys {
		out = append(out, operator+" "+key)
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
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

// latticeDecide evaluates a resource policy for one action on one resource:
// an explicit Deny wins, then an Allow, else nothing allows. values holds the
// request's value of every condition key a statement can use.
func latticeDecide(statements []latticeStatement, account, name, action, resource string, values map[string]string) string {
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
		for key, accepted := range statement.conditions {
			caller = caller && conditionMet(key, accepted, values[key])
		}
		if !caller || !matches(statement.actions, strings.ToLower(action), true) || !matches(statement.resources, resource, false) {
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
