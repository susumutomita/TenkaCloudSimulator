package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

type nsmObject = map[string]any

// nsmTest is the service over two stages that the real AWS WAF protects.
type nsmTest struct {
	*testing.T
	engine     *catalog.Engine
	waf        *WAFStore
	apis       *APIGatewayStore
	api        string
	prod, beta string // the ARNs of the stages
	visibility string // a rule
}

func newNSMTest(t *testing.T) *nsmTest {
	waf, stage := wafFixture(t)
	services := slices.DeleteFunc(catalog.Services(), func(s *catalog.Service) bool { return s.Model != "network-security-manager" })
	engine, err := catalog.New(waf.db, catalog.Config{Regions: Regions, Account: "000000000000", DefaultPrincipal: "admin", StageFirewalls: StageFirewalls{},
		Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}, services)
	if err != nil {
		t.Fatal(err)
	}
	apis, err := NewAPIGatewayStore(waf.db)
	if err != nil {
		t.Fatal(err)
	}
	api, name, err := wafStageParts(wafTestRegion, stage)
	if err != nil {
		t.Fatal(err)
	}
	made, err := apis.Stage(t.Context(), wafTestRegion, api, name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := apis.CreateStage(t.Context(), wafTestRegion, api, "beta", made.DeploymentID, nil); err != nil {
		t.Fatal(err)
	}
	n := &nsmTest{T: t, engine: engine, waf: waf, apis: apis, api: api, prod: stage, beta: strings.TrimSuffix(stage, name) + "beta"}
	n.visibility = n.rule("visibility", nsmObject{"VisibilityConfig": nsmObject{"SampledRequestsEnabled": false, "CloudWatchMetricsEnabled": false, "MetricName": "nsm"}})
	return n
}

func (n *nsmTest) call(method, path string, input nsmObject, status int) nsmObject {
	n.Helper()
	var data []byte
	if input != nil {
		data, _ = json.Marshal(input)
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(data))
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20261225/"+wafTestRegion+"/network-security-manager/aws4_request, SignedHeaders=host, Signature=0")
	w := httptest.NewRecorder()
	n.engine.ServeHTTP(w, r)
	out := nsmObject{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if w.Code != status {
		n.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
	}
	return out
}

func (n *nsmTest) rule(name string, configuration nsmObject) string {
	n.Helper()
	return n.call("POST", "/rules", nsmObject{"ruleName": name, "firewallType": "WAF", "ruleType": "CONFIGURATION", "configuration": configuration}, 201)["ruleArn"].(string)
}

func (n *nsmTest) action(action string) string {
	n.Helper()
	return n.rule(action, nsmObject{"DefaultAction": nsmObject{action: nsmObject{}}})
}

func nsmRules(arns ...string) (list []nsmObject) {
	for _, arn := range arns {
		list = append(list, nsmObject{"ruleIdentifier": arn})
	}
	return list
}

func (n *nsmTest) policy(name string, priority int, resolution string, remediate bool, rules ...string) string {
	n.Helper()
	return n.call("POST", "/policies", nsmObject{"policyName": name, "priority": priority, "firewallType": "WAF", "associatedTemplateAndRuleList": nsmRules(rules...),
		"policyConfiguration": nsmObject{"remediationEnabled": remediate, "resourcesCleanUp": true,
			"wafConfig": nsmObject{"existingCustomerWebACLResolution": resolution, "conflictResolution": "MERGE_WHERE_APPLICABLE"}}}, 201)["policyArn"].(string)
}

// remediate turns the remediation of a policy on or off.
func (n *nsmTest) remediate(policy string, enabled bool) {
	n.Helper()
	path := "/policies/" + url.PathEscape(policy)
	now := n.call("GET", path, nil, 200)
	configuration := now["policyConfiguration"].(nsmObject)
	configuration["remediationEnabled"] = enabled
	n.call("PATCH", path, nsmObject{"updateToken": now["updateToken"], "isPublished": true, "policyConfiguration": configuration}, 200)
}

// deploy puts a policy in force for the given stages, or for all.
func (n *nsmTest) deploy(name, policy string, stages ...string) string {
	n.Helper()
	selection := nsmObject{"includeAll": true}
	if len(stages) > 0 {
		selection = nsmObject{"include": nsmObject{"explicitArns": stages}}
	}
	return n.deployTo(name, policy, selection)
}

func (n *nsmTest) deployTo(name, policy string, selection nsmObject) string {
	n.Helper()
	scope := n.call("POST", "/scopes", nsmObject{"scopeName": name, "scopeConfiguration": nsmObject{"resourceScopes": nsmObject{"AWS::ApiGateway::Stage": selection}}}, 201)["scopeArn"]
	return n.call("POST", "/deployments", nsmObject{"deploymentName": name, "deploymentConfiguration": nsmObject{"enableCrossAccountVisibility": false},
		"associatedPolicyList": []nsmObject{{"policyIdentifier": policy}}, "associatedScopeList": []nsmObject{{"scopeIdentifier": scope}}}, 201)["deploymentArn"].(string)
}

func (n *nsmTest) remove(kind, arn string) {
	n.Helper()
	n.call("DELETE", "/"+kind+"/"+url.PathEscape(arn), nil, 204)
}

func (n *nsmTest) customers() WAFSummary {
	n.Helper()
	acl, err := n.waf.Create(n.Context(), wafTestRegion, wafTestACL())
	if err != nil {
		n.Fatal(err)
	}
	return acl
}

func (n *nsmTest) associate(stage, acl string) {
	n.Helper()
	if err := n.waf.Associate(n.Context(), wafTestRegion, stage, acl); err != nil {
		n.Fatal(err)
	}
}

func (n *nsmTest) evaluate() {
	n.Helper()
	if err := n.engine.EvaluateNetworkSecurityManager(n.Context()); err != nil {
		n.Fatal(err)
	}
}

// decides returns the web ACL of a stage, which must have this default action.
func (n *nsmTest) decides(stage, want string) *WAFWebACL {
	n.Helper()
	acl, err := n.waf.ForResource(n.Context(), wafTestRegion, stage)
	if err != nil {
		n.Fatal(err)
	}
	got := "none"
	if acl != nil {
		got, _ = wafAction(acl.DefaultAction, true)
	}
	if got != want {
		n.Fatalf("the stage has default action %s, want %s", got, want)
	}
	return acl
}

// left checks that exactly these web ACLs exist.
func (n *nsmTest) left(want ...string) {
	n.Helper()
	list, err := n.waf.List(n.Context(), wafTestRegion, "", 101)
	if err != nil {
		n.Fatal(err)
	}
	var arns []string
	for _, acl := range list {
		arns = append(arns, acl.ARN)
	}
	if !slices.Equal(arns, want) {
		n.Fatalf("web ACLs %v, want %v", arns, want)
	}
}

// status reports the stages of a deployment, or of all.
func (n *nsmTest) status(deployment string) string {
	n.Helper()
	path := "/aggregate-sync-statuses"
	if deployment != "" {
		path = "/resource-sync-statuses?deploymentIdentifier=" + url.QueryEscape(deployment)
	}
	var out []string
	for _, item := range n.call("GET", path, nil, 200)["resourceSynchronizationStatuses"].([]any) {
		view := item.(nsmObject)
		text := view["synchronizationStatus"].(string)
		if issues, ok := view["remediationIssues"].(nsmObject); ok {
			text += " " + issues["issues"].(nsmObject)["WAF"].(nsmObject)["issueType"].(string)
		}
		out = append(out, text)
	}
	return strings.Join(out, ", ")
}

// The merged configuration of the deployments must be what AWS WAF evaluates
// for the stage, no more and no less than what is published now.
func TestNetworkSecurityManagerDecidesTheStageWebACL(t *testing.T) {
	n := newNSMTest(t)
	allow, block := n.action("Allow"), n.action("Block")
	description := n.rule("description", nsmObject{"Description": "from a policy"})
	lower := n.policy("baseline", 2, "OVERRIDE_ASSOCIATION", true, n.visibility, allow)
	upper := n.call("GET", "/policies/"+url.PathEscape(n.policy("lockdown", 1, "RETROFIT", true, block, description)), nil, 200)

	customers := n.customers()
	n.associate(n.prod, customers.ARN)
	baseline := n.deploy("baseline", lower, n.prod)
	if made := n.decides(n.prod, "ALLOW"); made.ARN == customers.ARN {
		t.Fatal("OVERRIDE_ASSOCIATION kept the web ACL of the customer")
	}
	n.decides(n.beta, "none")
	lockdown := n.deploy("lockdown", upper["policyArn"].(string), n.prod)
	if made := n.decides(n.prod, "BLOCK"); made.VisibilityConfig.MetricName != "nsm" || made.Description != "from a policy" {
		t.Fatalf("the settings of two policies are not merged: %+v", made)
	}
	if got := n.status(baseline) + "; " + n.status(""); got != "OUT_OF_SYNC; IN_SYNC" {
		t.Fatal(got)
	}

	// What leaves a policy leaves the web ACL, and so do rules that nobody published.
	made := n.decides(n.prod, "BLOCK")
	token := func() string {
		_, token, err := n.waf.Get(t.Context(), wafTestRegion, made.ID, made.Name)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	foreign := *made
	foreign.Rules = wafTestACL().Rules
	if _, err := n.waf.Update(t.Context(), wafTestRegion, foreign, token()); err != nil {
		t.Fatal(err)
	}
	update := func(rules ...string) {
		t.Helper()
		upper = n.call("PATCH", "/policies/"+url.PathEscape(upper["policyArn"].(string)), nsmObject{"updateToken": upper["updateToken"], "isPublished": true, "associatedTemplateAndRuleList": nsmRules(rules...)}, 200)
	}
	update(block)
	if now := n.decides(n.prod, "BLOCK"); now.Description != "" || len(now.Rules) != 0 {
		t.Fatalf("the web ACL still has %+v", now)
	}
	before := token()
	n.evaluate()
	if token() != before {
		t.Fatal("an evaluation without a difference wrote the web ACL")
	}
	update(description)
	n.decides(n.prod, "ALLOW")
	n.remove("deployments", baseline)
	n.decides(n.prod, "none")
	if got := n.status(lockdown); got != "OUT_OF_SYNC INCOMPLETE_CONFIGURATION" {
		t.Fatal(got)
	}
	n.left(customers.ARN)
}

// Which web ACL two stages have for a policy that blocks, while the deployment is
// there and after it, when the customer's web ACL is on the first stage or both.
func TestNetworkSecurityManagerKeepsToTheResolution(t *testing.T) {
	for name, c := range map[string]struct {
		resolution        string
		remediate, shared bool
		prod, beta        string // the default action while deployed
		own               int    // how many stages have the service's web ACL
		after             string // the default action of the customer's web ACL
	}{
		"override":           {"OVERRIDE_ASSOCIATION", true, true, "BLOCK", "BLOCK", 2, "none"},
		"retrofit":           {"RETROFIT", true, false, "BLOCK", "BLOCK", 1, "BLOCK"},
		"retrofit, shared":   {"RETROFIT", true, true, "BLOCK", "BLOCK", 0, "BLOCK"},
		"no remediation":     {"NO_REMEDIATION", true, false, "ALLOW", "BLOCK", 1, "ALLOW"},
		"remediation is off": {"OVERRIDE_ASSOCIATION", false, false, "ALLOW", "none", 0, "ALLOW"},
	} {
		t.Run(name, func(t *testing.T) {
			n := newNSMTest(t)
			customers := n.customers()
			n.associate(n.prod, customers.ARN)
			if c.shared {
				n.associate(n.beta, customers.ARN)
			}
			deployment := n.deploy("all", n.policy("block", 1, c.resolution, c.remediate, n.visibility, n.action("Block")))
			own := map[string]int{}
			for _, acl := range []*WAFWebACL{n.decides(n.prod, c.prod), n.decides(n.beta, c.beta)} {
				if acl != nil && acl.ARN != customers.ARN {
					own[acl.ARN]++
				} else if acl != nil && len(acl.Rules) != 1 {
					t.Fatalf("the rules of the customer are gone: %+v", acl)
				}
			}
			for _, stages := range own {
				if stages != c.own {
					t.Fatalf("%d stages have the web ACL of the service, want %d", stages, c.own)
				}
			}
			if c.own == 0 && len(own) != 0 || c.own > 0 && len(own) != 1 {
				t.Fatalf("web ACLs of the service: %v", own)
			}
			n.remove("deployments", deployment)
			n.decides(n.prod, c.after)
			n.left(customers.ARN)
		})
	}
}

// A web ACL of the service goes with the policies it was made for, at the limit
// of web ACLs too, and never keeps a stage from being deleted.
func TestNetworkSecurityManagerTakesBackItsWebACLs(t *testing.T) {
	n := newNSMTest(t)
	block, allow := n.policy("block", 2, "OVERRIDE_ASSOCIATION", true, n.visibility, n.action("Block")), n.action("Allow")
	silent := n.policy("silent", 3, "OVERRIDE_ASSOCIATION", false, allow)
	upper := n.policy("allow", 1, "OVERRIDE_ASSOCIATION", true, allow)
	first := n.deploy("block", block)
	n.remediate(block, false)
	n.decides(n.prod, "BLOCK")
	second := n.deploy("silent", silent)
	n.decides(n.prod, "BLOCK") // one more policy that may not correct anything takes nothing away
	third := n.deploy("allow for one", upper, n.beta)
	n.evaluate()
	n.decides(n.prod, "BLOCK") // the web ACL that both stages had stays as it is
	n.decides(n.beta, "ALLOW")
	n.remove("deployments", third)
	n.remove("deployments", first)
	n.decides(n.prod, "none") // the policy that asked for the web ACL is gone
	n.remove("deployments", second)
	n.remediate(block, true)

	first = n.deploy("block again", block)
	made := n.decides(n.prod, "BLOCK")
	for i := range 99 {
		acl := wafTestACL()
		acl.Name = "filler-" + strconv.Itoa(i)
		if _, err := n.waf.Create(t.Context(), wafTestRegion, acl); err != nil {
			t.Fatal(err)
		}
	}
	// One stage would need a second web ACL, which AWS WAF refuses.
	third = n.deploy("allow", upper, n.prod)
	if kept := n.decides(n.prod, "BLOCK"); kept.ARN != made.ARN {
		t.Fatal("the stage has another web ACL")
	}
	if got := n.status(""); got != "IN_SYNC, OUT_OF_SYNC WEB_ACL_REFUSED" {
		t.Fatal(got)
	}
	// When no stage has the former policies, their web ACL is enough.
	n.remove("deployments", third)
	n.deploy("allow for all", upper)
	if now := n.decides(n.beta, "ALLOW"); now.ARN != made.ARN {
		t.Fatal("the web ACL of the former policies was not used")
	}

	filler, err := n.waf.List(t.Context(), wafTestRegion, "", 1)
	if err != nil {
		t.Fatal(err)
	}
	if filler[0].ARN == made.ARN {
		if filler, err = n.waf.List(t.Context(), wafTestRegion, made.ID, 1); err != nil {
			t.Fatal(err)
		}
	}
	if err := n.apis.DeleteStage(t.Context(), wafTestRegion, n.api, "beta"); err != nil {
		t.Fatal(err)
	}
	n.associate(n.prod, filler[0].ARN)
	if err := n.apis.DeleteStage(t.Context(), wafTestRegion, n.api, "prod"); err == nil {
		t.Fatal("a stage was deleted under the web ACL of the customer")
	}
}

// A deployment that replaced the association of a stack doesn't keep the stack.
func TestNetworkSecurityManagerLetsAStackGo(t *testing.T) {
	n := newNSMTest(t)
	stacks, err := NewStackStore(n.waf.db)
	if err != nil {
		t.Fatal(err)
	}
	record := compileWAFStack(t)
	if err := stacks.Create(record); err != nil {
		t.Fatal(err)
	}
	n.decides(record.Outputs["StageArn"], "ALLOW")
	block := n.policy("block", 1, "OVERRIDE_ASSOCIATION", true, n.visibility, n.action("Block"))
	n.deployTo("all but one", block, nsmObject{"exclude": nsmObject{"explicitArns": []string{n.beta}}})
	n.decides(n.beta, "none")
	made := n.decides(record.Outputs["StageArn"], "BLOCK")
	if err := stacks.Delete(record.Region, record.ID); err != nil {
		t.Fatal(err)
	}

	// A stack may name the web ACL of the service, and has an association then.
	resources := strings.Replace(wafStackResources, "!GetAtt Filter.Arn", made.ARN, 1)
	record, err = compileStack(wafTestRegion, "named", strings.Replace(apiStackTemplate, "Outputs:\n", resources+wafStackOutputs, 1), nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := stacks.Create(record); err != nil {
		t.Fatal(err)
	}
	n.decides(record.Outputs["StageArn"], "BLOCK")
	if err := stacks.Delete(record.Region, record.ID); err != nil {
		t.Fatal(err)
	}
	n.decides(n.prod, "BLOCK")
	n.left(made.ARN)
}
