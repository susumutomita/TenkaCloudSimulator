package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// The merged configuration of the deployments must be what AWS WAF evaluates
// for the stage, and a web ACL of the customer must survive all of it.
func TestNetworkSecurityManagerDecidesTheStageWebACL(t *testing.T) {
	waf, stage := wafFixture(t)
	var services []*catalog.Service
	for _, s := range catalog.Services() {
		if s.Model == "network-security-manager" {
			services = append(services, s)
		}
	}
	engine, err := catalog.New(waf.db, catalog.Config{Regions: Regions, Account: "000000000000", DefaultPrincipal: "admin", StageFirewalls: StageFirewalls{},
		Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}, services)
	if err != nil {
		t.Fatal(err)
	}
	type object = map[string]any
	call := func(method, path string, input object, status int) object {
		t.Helper()
		var data []byte
		if input != nil {
			data, _ = json.Marshal(input)
		}
		r := httptest.NewRequest(method, path, bytes.NewReader(data))
		r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20261225/"+wafTestRegion+"/network-security-manager/aws4_request, SignedHeaders=host, Signature=0")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, r)
		out := object{}
		if w.Body.Len() > 0 {
			_ = json.Unmarshal(w.Body.Bytes(), &out)
		}
		if w.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		return out
	}
	rule := func(name string, configuration object) string {
		return call("POST", "/rules", object{"ruleName": name, "firewallType": "WAF", "ruleType": "CONFIGURATION", "configuration": configuration}, 201)["ruleArn"].(string)
	}
	policy := func(name string, priority int, resolution string, rules ...string) string {
		var list []object
		for _, arn := range rules {
			list = append(list, object{"ruleIdentifier": arn})
		}
		return call("POST", "/policies", object{"policyName": name, "priority": priority, "firewallType": "WAF", "associatedTemplateAndRuleList": list,
			"policyConfiguration": object{"remediationEnabled": true, "resourcesCleanUp": true,
				"wafConfig": object{"existingCustomerWebACLResolution": resolution, "conflictResolution": "MERGE_WHERE_APPLICABLE"}}}, 201)["policyArn"].(string)
	}
	scope := call("POST", "/scopes", object{"scopeName": "stages", "scopeConfiguration": object{"resourceScopes": object{"AWS::ApiGateway::Stage": object{"includeAll": true}}}}, 201)["scopeArn"]
	deploy := func(name, policy string) string {
		return call("POST", "/deployments", object{"deploymentName": name, "deploymentConfiguration": object{"enableCrossAccountVisibility": false},
			"associatedPolicyList": []object{{"policyIdentifier": policy}}, "associatedScopeList": []object{{"scopeIdentifier": scope}}}, 201)["deploymentArn"].(string)
	}
	remove := func(kind, arn string) { call("DELETE", "/"+kind+"/"+url.PathEscape(arn), nil, 204) }
	decides := func(want string) *WAFWebACL {
		t.Helper()
		acl, err := waf.ForResource(t.Context(), wafTestRegion, stage)
		if err != nil {
			t.Fatal(err)
		}
		got := "none"
		if acl != nil {
			got, _ = wafAction(acl.DefaultAction, true)
		}
		if got != want {
			t.Fatalf("the stage has default action %s, want %s", got, want)
		}
		return acl
	}

	visibility := rule("visibility", object{"VisibilityConfig": object{"SampledRequestsEnabled": false, "CloudWatchMetricsEnabled": false, "MetricName": "nsm"}})
	allow := policy("baseline", 2, "OVERRIDE_ASSOCIATION", visibility, rule("allow", object{"DefaultAction": object{"Allow": object{}}}))
	block := policy("lockdown", 1, "RETROFIT", rule("block", object{"DefaultAction": object{"Block": object{}}}))

	customers, err := waf.Create(t.Context(), wafTestRegion, wafTestACL())
	if err != nil {
		t.Fatal(err)
	}
	if err := waf.Associate(t.Context(), wafTestRegion, stage, customers.ARN); err != nil {
		t.Fatal(err)
	}
	baseline := deploy("baseline", allow)
	if made := decides("ALLOW"); made.ARN == customers.ARN {
		t.Fatal("OVERRIDE_ASSOCIATION kept the web ACL of the customer")
	}
	lockdown := deploy("lockdown", block)
	if made := decides("BLOCK"); made.VisibilityConfig.MetricName != "nsm" {
		t.Fatal("a setting that only the lower-priority policy has was lost")
	}
	statuses := call("GET", "/resource-sync-statuses?deploymentIdentifier="+url.QueryEscape(baseline), nil, 200)["resourceSynchronizationStatuses"].([]any)
	if statuses[0].(object)["synchronizationStatus"] != "OUT_OF_SYNC" {
		t.Fatalf("the overridden deployment reports %v", statuses)
	}

	// The customer's web ACL again: the first policy now decides to retrofit it.
	if err := waf.Associate(t.Context(), wafTestRegion, stage, customers.ARN); err != nil {
		t.Fatal(err)
	}
	engine.EvaluateNetworkSecurityManager(t.Context())
	if kept := decides("BLOCK"); kept.ARN != customers.ARN || len(kept.Rules) != 1 {
		t.Fatalf("RETROFIT left %+v", kept)
	}
	remove("deployments", lockdown)
	decides("ALLOW")
	remove("deployments", baseline)
	decides("none")
	if left, err := waf.List(t.Context(), wafTestRegion, "", 10); err != nil || len(left) != 1 || left[0].ARN != customers.ARN {
		t.Fatalf("web ACLs after the cleanup: %v %v", left, err)
	}
}
