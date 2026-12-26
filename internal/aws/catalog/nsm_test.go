package catalog

import (
	"net/url"
	"testing"
)

// A draft lies over the published description without an effect on what others
// refer to, versions are frozen, and what is in use can't be deleted. The merge
// of the policies is tested with the real AWS WAF in internal/aws.
func TestNetworkSecurityManagerDraftsVersionsAndReferences(t *testing.T) {
	h := newHarness(t, networkSecurityManager)
	type object = map[string]any
	call := func(method, path string, input any, status int, code string) object {
		t.Helper()
		r := h.rest(nsmModel, method, path, input)
		expect(t, r, status, code)
		return r.body
	}
	at := func(kind, arn string) string { return "/" + kind + "/" + url.PathEscape(arn) }
	allow, block := object{"DefaultAction": object{"Allow": object{}}}, object{"DefaultAction": object{"Block": object{}}}
	rule := func(configuration object) object {
		return object{"ruleName": "action", "firewallType": "WAF", "ruleType": "CONFIGURATION", "configuration": configuration}
	}

	for _, refused := range []object{
		{"ruleName": "inspect", "firewallType": "WAF", "ruleType": "INSPECTION", "configuration": object{"Name": "x"}},
		{"ruleName": "gateway", "firewallType": "IGW_FIREWALL", "ruleType": "CONFIGURATION", "configuration": allow},
		rule(object{"TokenDomains": []string{"example.com"}}),
	} {
		call("POST", "/rules", refused, 400, "ValidationException")
		refused["isPublished"] = false
		draft := call("POST", "/rules", refused, 201, "")
		call("DELETE", at("rules", str(draft["ruleArn"])), nil, 204, "")
	}

	made := call("POST", "/rules", rule(allow), 201, "")
	arn := str(made["ruleArn"])
	draft := call("PATCH", at("rules", arn), object{"updateToken": made["updateToken"], "configuration": block, "isPublished": false}, 200, "")
	if draft["status"] != "DRAFT" || draft["hasPublishedVersion"] != true {
		t.Fatalf("a draft over a published rule: %v", draft)
	}
	call("PATCH", at("rules", arn), object{"updateToken": made["updateToken"], "configuration": block, "isPublished": true}, 409, "ConflictException")
	version := call("POST", at("rules", arn)+"/snapshots", nil, 201, "")
	frozen := str(version["ruleArn"])
	call("PATCH", at("rules", arn), object{"updateToken": draft["updateToken"], "isPublished": true}, 200, "")
	for from, want := range map[string]object{frozen: allow, arn: block} {
		for action := range want["DefaultAction"].(object) {
			got := call("GET", at("rules", from), nil, 200, "")
			if lookupPath(got, "configuration.DefaultAction."+action) == nil || got["status"] != "ACTIVE" {
				t.Fatalf("%s has %v, want %s", from, got, action)
			}
		}
	}
	call("GET", at("rules", arn+":DRAFT"), nil, 404, "ResourceNotFoundException")

	policy := func(name string, priority int, rule string) object {
		return object{"policyName": name, "priority": priority, "firewallType": "WAF", "associatedTemplateAndRuleList": []object{{"ruleIdentifier": rule}},
			"policyConfiguration": object{"remediationEnabled": true, "resourcesCleanUp": true,
				"wafConfig": object{"existingCustomerWebACLResolution": "RETROFIT", "conflictResolution": "MERGE_WHERE_APPLICABLE"}}}
	}
	call("POST", "/policies", policy("missing", 1, arn+":7"), 400, "ValidationException")
	pinned := str(call("POST", "/policies", policy("pinned", 1, frozen), 201, "")["policyArn"])
	call("POST", "/policies", policy("same priority", 1, arn), 409, "ConflictException")

	// A create with tags needs the permission to tag, for a version too.
	tagged := rule(allow)
	tagged["tags"] = map[string]string{"team": "a"}
	h.policy.deny["network-security-manager:TagResource"] = true
	call("POST", "/rules", tagged, 403, "AccessDeniedException")
	call("POST", at("rules", arn)+"/snapshots", object{"tags": tagged["tags"]}, 403, "AccessDeniedException")
	call("POST", at("rules", arn)+"/snapshots", nil, 201, "")
	delete(h.policy.deny, "network-security-manager:TagResource")

	// The priority of a version stays taken when its policy gets another one.
	moved := call("POST", "/policies", policy("moved", 3, arn), 201, "")
	call("POST", at("policies", str(moved["policyArn"]))+"/snapshots", nil, 201, "")
	call("PATCH", at("policies", str(moved["policyArn"])), object{"updateToken": call("GET", at("policies", str(moved["policyArn"])), nil, 200, "")["updateToken"], "priority": 4, "isPublished": true}, 200, "")
	call("POST", "/policies", policy("priority of a version", 3, arn), 409, "ConflictException")
	call("DELETE", at("policies", str(moved["policyArn"])), nil, 204, "")
	call("DELETE", at("rules", frozen), nil, 409, "ConflictException")
	call("DELETE", at("rules", arn), nil, 409, "ConflictException")

	h.policy.deny["network-security-manager:DeletePolicy"] = true
	call("DELETE", at("policies", pinned), nil, 403, "AccessDeniedException")
	delete(h.policy.deny, "network-security-manager:DeletePolicy")
	call("DELETE", at("policies", pinned), nil, 204, "")
	call("DELETE", at("rules", arn), nil, 204, "")
	call("GET", at("rules", frozen), nil, 404, "ResourceNotFoundException")
}
