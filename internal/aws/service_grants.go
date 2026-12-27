package aws

import (
	"encoding/json"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// serviceRequest is a request that an AWS service makes for a resource of this
// account.
type serviceRequest struct {
	service, action string
	resource        string // "" for the trust policy of a role
	source          string // the ARN of the resource that the service works for, or ""
}

const localAccount = "000000000000"

// grants reports whether a resource policy allows a request of a service. A
// statement of a form that is not evaluated here allows nothing, and denies the
// request if its effect is Deny.
func (r serviceRequest) grants(document string) bool {
	var policy struct{ Statement json.RawMessage }
	if json.Unmarshal([]byte(document), &policy) != nil {
		return false
	}
	var statements []map[string]json.RawMessage
	if json.Unmarshal(policy.Statement, &statements) != nil {
		var one map[string]json.RawMessage
		if json.Unmarshal(policy.Statement, &one) != nil {
			return false
		}
		statements = append(statements, one)
	}
	allowed := false
	for _, statement := range statements {
		var effect string
		_ = json.Unmarshal(statement["Effect"], &effect)
		applies, known := r.matches(statement)
		if effect != "Allow" && (applies || !known) {
			return false
		}
		allowed = allowed || applies && known
	}
	return allowed
}

func (r serviceRequest) matches(statement map[string]json.RawMessage) (applies, known bool) {
	known = true
	for field := range statement {
		switch field {
		case "Sid", "Effect", "Principal", "Action", "Condition":
		case "Resource":
			known = known && r.resource != ""
		default:
			known = false
		}
	}
	list := func(raw json.RawMessage) (values core.StringList) {
		if json.Unmarshal(raw, &values) != nil {
			known = false
		}
		return values
	}
	// AWS does not document that "*" lets a service in. It can still deny.
	everyone := string(statement["Principal"]) == `"*"`
	principal := everyone
	var principals map[string]json.RawMessage
	if !everyone && json.Unmarshal(statement["Principal"], &principals) != nil {
		known = false
	}
	for _, service := range list(orEmpty(principals["Service"])) {
		principal = principal || service == r.service
	}
	action := false
	for _, pattern := range list(orEmpty(statement["Action"])) {
		action = action || globMatch(strings.ToLower(pattern), strings.ToLower(r.action))
	}
	resource := r.resource == ""
	for _, pattern := range list(orEmpty(statement["Resource"])) {
		resource = resource || globMatch(pattern, r.resource)
	}
	if !principal || !action || !resource {
		return false, known
	}
	conditions, evaluated := r.meets(statement["Condition"])
	return conditions, known && evaluated && !(conditions && everyone)
}

func orEmpty(raw json.RawMessage) json.RawMessage {
	if raw == nil {
		return json.RawMessage("[]")
	}
	return raw
}

// meets evaluates the keys that AWS documents against a confused deputy.
func (r serviceRequest) meets(raw json.RawMessage) (met, known bool) {
	if raw == nil {
		return true, true
	}
	var conditions map[string]map[string]core.StringList
	if json.Unmarshal(raw, &conditions) != nil {
		return false, false
	}
	for operator, terms := range conditions {
		var compare func(pattern, value string) bool
		switch strings.TrimSuffix(operator, "IfExists") {
		case "StringEquals":
			compare = func(pattern, value string) bool { return pattern == value }
		case "StringLike":
			compare = globMatch
		case "ArnEquals", "ArnLike":
			compare = arnMatch
		case "Bool":
			compare = strings.EqualFold
		default:
			return false, false
		}
		for key, patterns := range terms {
			var value string
			switch strings.ToLower(key) {
			case "aws:sourceaccount":
				value = localAccount
			case "aws:sourcearn":
				value = r.source
			case "aws:securetransport":
				value = "true"
			default:
				return false, false
			}
			if value == "" {
				return false, false // The request has the key, but its value is unknown here.
			}
			found := false
			for _, pattern := range patterns {
				if strings.Contains(pattern, "${") {
					return false, false
				}
				found = found || compare(pattern, value)
			}
			if !found {
				return false, true
			}
		}
	}
	return true, true
}

// globMatch compares a value with a pattern of "*" and "?".
func globMatch(pattern, value string) bool {
	star, mark := -1, 0
	p, v := 0, 0
	for v < len(value) {
		switch {
		case p < len(pattern) && pattern[p] == '*':
			star, mark = p, v
			p++
		case p < len(pattern) && (pattern[p] == '?' || pattern[p] == value[v]):
			p++
			v++
		case star >= 0:
			mark++
			p, v = star+1, mark
		default:
			return false
		}
	}
	return strings.Trim(pattern[p:], "*") == ""
}

// arnMatch compares the six parts of two ARNs, because a wildcard does not
// reach beyond a colon between them.
func arnMatch(pattern, value string) bool {
	patterns, values := strings.SplitN(pattern, ":", 6), strings.SplitN(value, ":", 6)
	if len(patterns) != 6 || len(values) != 6 {
		return false
	}
	for i := range patterns {
		if !globMatch(patterns[i], values[i]) {
			return false
		}
	}
	return true
}
