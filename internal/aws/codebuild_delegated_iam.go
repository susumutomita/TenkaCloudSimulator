package aws

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"net/url"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// Only IAM Query reads issued by the simulator are permitted. Every lookup
// uses the owning local emulator. No role or policy is imported into Tenka.
type buildIAMQuery struct {
	context.Context
	routes *ServiceRoutes
	region string
}

func (q buildIAMQuery) get(op string, args url.Values, out any) bool {
	raw, err := q.routes.buildLookup(q.Context, q.region, op, args, nil)
	if err != nil {
		return false
	}
	return xml.Unmarshal(raw, out) == nil
}

func buildIAMDocument(doc string) string {
	if strings.HasPrefix(strings.TrimSpace(doc), "{") {
		return doc
	}
	v, err := url.PathUnescape(doc)
	if err != nil {
		return ""
	}
	return v
}

// The worker has no AWS request context for IAM condition keys. A conditional
// grant conveys nothing. A conditional denial or any unsupported statement
// shape makes the whole role unusable. Unconditional denies always participate.
func addBuildDocument(policy *core.Policy, doc string) bool {
	data := []byte(buildIAMDocument(doc))
	var parsed struct {
		Version   string
		Statement json.RawMessage
	}
	if len(data) > 64<<10 || !stsUniqueJSON(data) || !iamTrustFields(data, "Version", "Statement") ||
		json.Unmarshal(data, &parsed) != nil || parsed.Version != "2012-10-17" {
		return false
	}
	var list []json.RawMessage
	if len(parsed.Statement) > 0 && parsed.Statement[0] == '{' {
		list = []json.RawMessage{parsed.Statement}
	} else if json.Unmarshal(parsed.Statement, &list) != nil {
		return false
	}
	if len(list) == 0 || len(list) > 100 {
		return false
	}
	for _, raw := range list {
		if !iamTrustFields(raw, "Sid", "Effect", "Action", "Resource", "Condition") {
			return false
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			return false
		}
		if _, conditional := fields["Condition"]; conditional {
			if string(fields["Effect"]) != `"Allow"` {
				return false
			}
			continue
		}
		p, err := core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":` + string(raw) + "}"))
		if err != nil || len(policy.Statement) >= 100 {
			return false
		}
		policy.Statement = append(policy.Statement, p.Statement...)
	}
	return true
}

func (q buildIAMQuery) managed(policy *core.Policy, arn string) bool {
	if !strings.HasPrefix(arn, "arn:aws:iam::000000000000:policy/") || len(arn) > 2048 {
		return false
	}
	var p struct {
		ARN     string `xml:"GetPolicyResult>Policy>Arn"`
		Version string `xml:"GetPolicyResult>Policy>DefaultVersionId"`
	}
	if !q.get("GetPolicy", url.Values{"PolicyArn": {arn}}, &p) || p.ARN != arn || p.Version == "" {
		return false
	}
	var v struct {
		Version  string `xml:"GetPolicyVersionResult>PolicyVersion>VersionId"`
		Default  bool   `xml:"GetPolicyVersionResult>PolicyVersion>IsDefaultVersion"`
		Document string `xml:"GetPolicyVersionResult>PolicyVersion>Document"`
	}
	return q.get("GetPolicyVersion", url.Values{"PolicyArn": {arn}, "VersionId": {p.Version}}, &v) &&
		v.Default && v.Version == p.Version && addBuildDocument(policy, v.Document)
}

func (routes *ServiceRoutes) delegatedBuildPolicy(ctx context.Context, region, name string) (*core.Policy, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	q := buildIAMQuery{ctx, routes, region}
	args := url.Values{"RoleName": {name}}
	var role struct {
		ARN      string    `xml:"GetRoleResult>Role>Arn"`
		Boundary *struct{} `xml:"GetRoleResult>Role>PermissionsBoundary"`
		Trust    string    `xml:"GetRoleResult>Role>AssumeRolePolicyDocument"`
	}
	if !q.get("GetRole", args, &role) || role.ARN != "arn:aws:iam::000000000000:role/"+name || role.Boundary != nil {
		return nil, nil
	}
	trust, err := iamTrustForService(buildIAMDocument(role.Trust), "codebuild.amazonaws.com")
	if err != nil || !trust {
		return nil, nil
	}
	var inline struct {
		Truncated *bool    `xml:"ListRolePoliciesResult>IsTruncated"`
		Names     []string `xml:"ListRolePoliciesResult>PolicyNames>member"`
	}
	var managed struct {
		Truncated *bool `xml:"ListAttachedRolePoliciesResult>IsTruncated"`
		Members   []struct {
			ARN string `xml:"PolicyArn"`
		} `xml:"ListAttachedRolePoliciesResult>AttachedPolicies>member"`
	}
	if !q.get("ListRolePolicies", args, &inline) || inline.Truncated == nil || *inline.Truncated || len(inline.Names) > 20 ||
		!q.get("ListAttachedRolePolicies", args, &managed) || managed.Truncated == nil || *managed.Truncated || len(managed.Members) > 20 {
		return nil, nil
	}
	p := &core.Policy{Version: "2012-10-17"}
	for _, id := range inline.Names {
		var v struct {
			Role     string `xml:"GetRolePolicyResult>RoleName"`
			Policy   string `xml:"GetRolePolicyResult>PolicyName"`
			Document string `xml:"GetRolePolicyResult>PolicyDocument"`
		}
		if id == "" || !q.get("GetRolePolicy", url.Values{"RoleName": {name}, "PolicyName": {id}}, &v) ||
			v.Role != name || v.Policy != id || !addBuildDocument(p, v.Document) {
			return nil, nil
		}
	}
	for _, member := range managed.Members {
		if !q.managed(p, member.ARN) {
			return nil, nil
		}
	}
	return p, nil
}
