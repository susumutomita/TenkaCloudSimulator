package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/organizations"
)

func (env *fmsEnv) member(email string) string {
	env.t.Helper()
	job := env.orgCall("CreateAccount", map[string]any{"Email": email, "AccountName": "Member"})["CreateAccountStatus"].(map[string]any)["Id"]
	go env.org.Run(env.t.Context())
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		status := env.orgCall("DescribeCreateAccountStatus", map[string]any{"CreateAccountRequestId": job})["CreateAccountStatus"].(map[string]any)
		if id, ok := status["AccountId"].(string); ok {
			return id
		}
		time.Sleep(5 * time.Millisecond)
	}
	env.t.Fatal("account request did not finish")
	return ""
}

func TestFMSRefusesAMemberAccountAsAdministratorBecauseNoLocalCallerIsInIt(t *testing.T) {
	env := newFMS(t)
	env.orgCall("CreateOrganization", map[string]any{})
	member := env.member("member@example.test")
	before := env.state()
	r := env.fms("AssociateAdminAccount", map[string]any{"AdminAccount": member})
	expect(t, r, 400, "InvalidOperationException")
	if !strings.Contains(r.raw, "no caller in a member account") || env.state() != before {
		t.Fatalf("member administrator %s", r.raw)
	}
	// An account that left the organization is no longer one of its accounts.
	env.orgCall("RemoveAccountFromOrganization", map[string]any{"AccountId": member})
	expect(t, env.fms("AssociateAdminAccount", map[string]any{"AdminAccount": member}), 400, "InvalidInputException")
}

func TestFMSWithoutAnOrganizationsLedgerReportsNoOrganization(t *testing.T) {
	h := newHarness(t, firewallManager)
	expect(t, h.json1("fms", "AssociateAdminAccount", map[string]any{"AdminAccount": fmsAccount}), 400, "InvalidOperationException")
	expect(t, h.json1("fms", "GetAdminAccount", map[string]any{}), 400, "ResourceNotFoundException")
	expect(t, h.json1("fms", "ListPolicies", map[string]any{}), 400, "InvalidOperationException")
}

func TestFMSAssociationDoesNotOutliveItsOrganization(t *testing.T) {
	env := newFMS(t)
	env.ready()
	id := env.put(fmsPolicyInput("edge", false))["PolicyId"].(string)
	arn := "arn:aws:fms:us-east-1:000000000000:policy/" + id
	env.orgCall("DeleteOrganization", map[string]any{})
	stale := env.state()
	expect(t, env.fms("GetAdminAccount", map[string]any{}), 400, "ResourceNotFoundException")
	expect(t, env.fms("DisassociateAdminAccount", map[string]any{}), 400, "ResourceNotFoundException")
	for op, input := range map[string]map[string]any{
		"GetPolicy": {"PolicyId": id}, "ListPolicies": {}, "DeletePolicy": {"PolicyId": id},
		"GetComplianceDetail": {"PolicyId": id, "MemberAccount": fmsAccount}, "PutPolicy": {"Policy": fmsPolicyInput("other", false)},
		"ListTagsForResource": {"ResourceArn": arn}, "TagResource": {"ResourceArn": arn, "TagList": []any{map[string]any{"Key": "k", "Value": "v"}}},
		"UntagResource": {"ResourceArn": arn, "TagKeys": []any{"k"}},
	} {
		expect(t, env.fms(op, input), 400, "InvalidOperationException")
	}
	// ListComplianceStatus models no InvalidOperationException.
	expect(t, env.fms("ListComplianceStatus", map[string]any{"PolicyId": id}), 400, "ResourceNotFoundException")
	// A new organization does not inherit the association or its policies.
	env.orgCall("CreateOrganization", map[string]any{})
	expect(t, env.fms("GetAdminAccount", map[string]any{}), 400, "ResourceNotFoundException")
	expect(t, env.fms("GetPolicy", map[string]any{"PolicyId": id}), 400, "InvalidOperationException")
	if env.state() != stale {
		t.Fatal("refused requests changed the stale association")
	}
	env.ok("AssociateAdminAccount", map[string]any{"AdminAccount": fmsAccount})
	if got := env.ok("ListPolicies", map[string]any{})["PolicyList"].([]any); len(got) != 0 {
		t.Fatalf("policies of the previous organization survived: %v", got)
	}
	expect(t, env.fms("GetPolicy", map[string]any{"PolicyId": id}), 400, "ResourceNotFoundException")
}

func TestFMSDisassociationDeletesThePoliciesOfEveryRegionAndKeepsOtherResources(t *testing.T) {
	env := newFMS(t)
	env.ready()
	env.put(fmsPolicyInput("virginia", false))
	if r := env.in("ap-northeast-1", "PutPolicy", map[string]any{"Policy": fmsPolicyInput("tokyo", false)}); r.status != 200 {
		t.Fatal(r.raw)
	}
	apps := env.ok("PutAppsList", map[string]any{"AppsList": map[string]any{"ListName": "web", "AppsList": []any{map[string]any{"AppName": "https", "Protocol": "tcp", "Port": 443}}}})
	env.ok("DisassociateAdminAccount", map[string]any{})
	var policies, lists int
	if err := env.db.QueryRow("SELECT count(CASE WHEN kind='policy' THEN 1 END),count(CASE WHEN kind='appsList' THEN 1 END) FROM aws_catalog_resources WHERE service='fms'").Scan(&policies, &lists); err != nil || policies != 0 || lists != 1 {
		t.Fatalf("policies %d, lists %d, %v", policies, lists, err)
	}
	env.ok("GetAppsList", map[string]any{"ListId": apps["AppsList"].(map[string]any)["ListId"]})
}

func TestFMSPutPolicyReturnsTheStoredPolicyWithDocumentedDefaults(t *testing.T) {
	env := newFMS(t)
	env.ready()
	input := fmsPolicyInput("edge", false)
	input["SecurityServicePolicyData"] = map[string]any{"Type": "SHIELD_ADVANCED", "ManagedServiceData": `{"type":"SHIELD_ADVANCED","automaticResponseConfiguration":{"automaticResponseStatus":"IGNORED","automaticResponseAction":"COUNT"},"overrideCustomerWebaclClassic":false,"optimizeUnassociatedWebACL":false}`}
	input["PolicyDescription"] = "Load balancers"
	input["ExcludeMap"] = map[string]any{"ACCOUNT": []any{"111111111111"}}
	input["ResourceTags"], input["ResourceTypeList"], input["ResourceSetIds"] = []any{}, []any{}, []any{}
	out := env.ok("PutPolicy", map[string]any{"Policy": input})
	policy := out["Policy"].(map[string]any)
	id := policy["PolicyId"].(string)
	if out["PolicyArn"] != "arn:aws:fms:us-east-1:000000000000:policy/"+id || len(id) != 36 || len(out) != 2 {
		t.Fatalf("output %v", out)
	}
	token := policy["PolicyUpdateToken"].(string)
	want := map[string]any{"PolicyId": id, "PolicyUpdateToken": token, "PolicyName": "edge", "PolicyDescription": "Load balancers", "PolicyStatus": "ACTIVE",
		"SecurityServicePolicyData": input["SecurityServicePolicyData"], "ResourceType": fmsLoadBalancerType, "ExcludeResourceTags": false, "RemediationEnabled": false,
		"DeleteUnusedFMManagedResources": false, "ResourceTagLogicalOperator": "AND", "ExcludeMap": input["ExcludeMap"],
		"ResourceTags": []any{}, "ResourceTypeList": []any{}, "ResourceSetIds": []any{}}
	if fmt.Sprint(policy) != fmt.Sprint(want) || !strings.HasPrefix(token, "1:") {
		t.Fatalf("policy\n%v\nwant\n%v", policy, want)
	}
	read := env.ok("GetPolicy", map[string]any{"PolicyId": id})
	if fmt.Sprint(read) != fmt.Sprint(out) {
		t.Fatalf("GetPolicy %v", read)
	}
	// Whatever GetPolicy returns is accepted again by PutPolicy.
	again := env.ok("PutPolicy", map[string]any{"Policy": read["Policy"]})["Policy"].(map[string]any)
	if again["PolicyUpdateToken"] == token || again["PolicyId"] != id {
		t.Fatalf("round trip %v", again)
	}
	summary := env.ok("ListPolicies", map[string]any{})["PolicyList"].([]any)[0]
	wantSummary := map[string]any{"PolicyArn": out["PolicyArn"], "PolicyId": id, "PolicyName": "edge", "ResourceType": fmsLoadBalancerType,
		"SecurityServiceType": "SHIELD_ADVANCED", "RemediationEnabled": false, "DeleteUnusedFMManagedResources": false, "PolicyStatus": "ACTIVE"}
	if fmt.Sprint(summary) != fmt.Sprint(wantSummary) {
		t.Fatalf("summary %v", summary)
	}
}

func TestFMSPutPolicyRefusesUnsupportedAndInvalidInputWithoutStoring(t *testing.T) {
	env := newFMS(t)
	env.ready()
	before := env.state()
	with := func(change func(policy map[string]any)) map[string]any {
		policy := fmsPolicyInput("edge", true)
		change(policy)
		return policy
	}
	data := func(text string) func(map[string]any) {
		return func(p map[string]any) {
			p["SecurityServicePolicyData"] = map[string]any{"Type": "SHIELD_ADVANCED", "ManagedServiceData": text}
		}
	}
	accounts := []any{}
	for i := 0; i <= fmsScopeAccountQuota; i++ {
		accounts = append(accounts, fmt.Sprintf("%012d", i+1))
	}
	cases := []struct {
		name   string
		policy map[string]any
		code   string
	}{
		{"another policy type", with(func(p map[string]any) { p["SecurityServicePolicyData"] = map[string]any{"Type": "WAFV2"} }), "InvalidInputException"},
		{"unknown policy type", with(func(p map[string]any) { p["SecurityServicePolicyData"] = map[string]any{"Type": "SHIELD"} }), "InvalidInputException"},
		{"policy option", with(func(p map[string]any) {
			p["SecurityServicePolicyData"] = map[string]any{"Type": "SHIELD_ADVANCED", "PolicyOption": map[string]any{}}
		}), "InvalidInputException"},
		{"data is not JSON", with(data("SHIELD_ADVANCED")), "InvalidInputException"},
		{"data is a JSON array", with(data(`["SHIELD_ADVANCED"]`)), "InvalidInputException"},
		{"data is null", with(data(`null`)), "InvalidInputException"},
		{"data followed by more input", with(data(`{"type":"SHIELD_ADVANCED"}]`)), "InvalidInputException"},
		{"data followed by a second object", with(data(`{"type":"SHIELD_ADVANCED"}{}`)), "InvalidInputException"},
		{"data with a line break", with(data("{\"type\":\"SHIELD_ADVANCED\"}\n")), "InvalidInputException"},
		{"data with a carriage return", with(data("{\"type\":\r\"SHIELD_ADVANCED\"}")), "InvalidInputException"},
		{"data with an escaped line break", with(data(`{"type":"SHIELD_ADVANCED","x":"a\nb"}`)), "InvalidInputException"},
		{"data with an escaped carriage return", with(data(`{"type":"SHIELD_ADVANCED","x":"a\rb"}`)), "InvalidInputException"},
		{"data of another type", with(data(`{"type":"WAFV2"}`)), "InvalidInputException"},
		{"data without a type", with(data(`{}`)), "InvalidInputException"},
		{"data with an unknown member", with(data(`{"type":"SHIELD_ADVANCED","webAcl":"x"}`)), "InvalidInputException"},
		{"web ACL override", with(data(`{"type":"SHIELD_ADVANCED","overrideCustomerWebaclClassic":true}`)), "InvalidInputException"},
		{"web ACL override that is not a boolean", with(data(`{"type":"SHIELD_ADVANCED","overrideCustomerWebaclClassic":"false"}`)), "InvalidInputException"},
		{"web ACL management", with(data(`{"type":"SHIELD_ADVANCED","optimizeUnassociatedWebACL":true}`)), "InvalidInputException"},
		{"web ACL management named twice, false last", with(data(`{"type":"SHIELD_ADVANCED","optimizeUnassociatedWebACL":true,"optimizeUnassociatedWebACL":false}`)), "InvalidInputException"},
		{"web ACL override named twice, false last", with(data(`{"type":"SHIELD_ADVANCED","overrideCustomerWebaclClassic":true,"overrideCustomerWebaclClassic":false}`)), "InvalidInputException"},
		{"type named twice", with(data(`{"type":"WAFV2","type":"SHIELD_ADVANCED"}`)), "InvalidInputException"},
		{"automatic response member named twice", with(data(`{"type":"SHIELD_ADVANCED","automaticResponseConfiguration":{"automaticResponseStatus":"ENABLED","automaticResponseStatus":"IGNORED"}}`)), "InvalidInputException"},
		{"automatic response enabled", with(data(`{"type":"SHIELD_ADVANCED","automaticResponseConfiguration":{"automaticResponseStatus":"ENABLED","automaticResponseAction":"COUNT"}}`)), "InvalidInputException"},
		{"automatic response disabled", with(data(`{"type":"SHIELD_ADVANCED","automaticResponseConfiguration":{"automaticResponseStatus":"DISABLED"}}`)), "InvalidInputException"},
		{"automatic response status unknown", with(data(`{"type":"SHIELD_ADVANCED","automaticResponseConfiguration":{"automaticResponseStatus":"ON"}}`)), "InvalidInputException"},
		{"automatic response action unknown", with(data(`{"type":"SHIELD_ADVANCED","automaticResponseConfiguration":{"automaticResponseAction":"ALLOW"}}`)), "InvalidInputException"},
		{"automatic response member unknown", with(data(`{"type":"SHIELD_ADVANCED","automaticResponseConfiguration":{"mode":"IGNORED"}}`)), "InvalidInputException"},
		{"automatic response that is not an object", with(data(`{"type":"SHIELD_ADVANCED","automaticResponseConfiguration":"IGNORED"}`)), "InvalidInputException"},
		{"empty data", with(data("")), "InvalidInputException"},
		{"resource type without a local store", with(func(p map[string]any) { p["ResourceType"] = "AWS::EC2::EIP" }), "InvalidInputException"},
		{"resource type list marker", with(func(p map[string]any) { p["ResourceType"] = "ResourceTypeList" }), "InvalidInputException"},
		{"resource type list", with(func(p map[string]any) { p["ResourceTypeList"] = []any{fmsDistributionType} }), "InvalidInputException"},
		{"resource tags", with(func(p map[string]any) { p["ResourceTags"] = []any{map[string]any{"Key": "env", "Value": "prod"}} }), "InvalidInputException"},
		{"resource sets", with(func(p map[string]any) { p["ResourceSetIds"] = []any{"abcdefghij0123456789ab"} }), "InvalidInputException"},
		{"managed resource cleanup", with(func(p map[string]any) { p["DeleteUnusedFMManagedResources"] = true }), "InvalidInputException"},
		{"status out of scope", with(func(p map[string]any) { p["PolicyStatus"] = "OUT_OF_ADMIN_SCOPE" }), "InvalidInputException"},
		{"organizational unit scope", with(func(p map[string]any) { p["IncludeMap"] = map[string]any{"ORG_UNIT": []any{"ou-ab12-cdefghij"}} }), "InvalidInputException"},
		{"excluded organizational unit", with(func(p map[string]any) { p["ExcludeMap"] = map[string]any{"ORG_UNIT": []any{"ou-ab12-cdefghij"}} }), "InvalidInputException"},
		{"short account ID", with(func(p map[string]any) { p["IncludeMap"] = map[string]any{"ACCOUNT": []any{"12345678901"}} }), "InvalidInputException"},
		{"long account ID", with(func(p map[string]any) { p["ExcludeMap"] = map[string]any{"ACCOUNT": []any{"1234567890123"}} }), "InvalidInputException"},
		{"account ID with a letter", with(func(p map[string]any) { p["IncludeMap"] = map[string]any{"ACCOUNT": []any{"12345678901a"}} }), "InvalidInputException"},
		{"too many accounts", with(func(p map[string]any) { p["IncludeMap"] = map[string]any{"ACCOUNT": accounts} }), "LimitExceededException"},
		{"update token without an ID", with(func(p map[string]any) { p["PolicyUpdateToken"] = "1:abc" }), "InvalidInputException"},
		{"ID without an update token", with(func(p map[string]any) { p["PolicyId"] = "00000000-0000-4000-8000-000000000000" }), "InvalidInputException"},
		{"missing name", with(func(p map[string]any) { delete(p, "PolicyName") }), "InvalidInputException"},
		{"missing remediation setting", with(func(p map[string]any) { delete(p, "RemediationEnabled") }), "InvalidInputException"},
		{"unknown member", with(func(p map[string]any) { p["Scope"] = "ALL" }), "InvalidInputException"},
		{"unknown tag operator", with(func(p map[string]any) { p["ResourceTagLogicalOperator"] = "XOR" }), "InvalidInputException"},
	}
	for _, c := range cases {
		r := env.fms("PutPolicy", map[string]any{"Policy": c.policy})
		if r.status != 400 || r.code() != c.code {
			t.Errorf("%s: %d %s", c.name, r.status, r.raw)
		}
	}
	if env.state() != before {
		t.Fatal("a refused policy stored state")
	}
	// The largest explicit scope the quota allows is accepted.
	env.put(with(func(p map[string]any) { p["IncludeMap"] = map[string]any{"ACCOUNT": accounts[:fmsScopeAccountQuota]} }))
	// A CloudFront policy belongs to the Global Region.
	cdn := with(func(p map[string]any) { p["ResourceType"] = fmsDistributionType })
	expect(t, env.in("ap-northeast-1", "PutPolicy", map[string]any{"Policy": cdn}), 400, "InvalidInputException")
	env.put(cdn)
}

func TestFMSPutPolicyUpdatesOnlyWithTheCurrentToken(t *testing.T) {
	env := newFMS(t)
	env.ready()
	policy := env.put(fmsPolicyInput("edge", false))
	id, first := policy["PolicyId"].(string), policy["PolicyUpdateToken"].(string)
	policy["PolicyName"], policy["PolicyDescription"] = "renamed", "second version"
	second := env.put(policy)
	if second["PolicyUpdateToken"] == first || second["PolicyName"] != "renamed" {
		t.Fatalf("update %v", second)
	}
	if got := env.ok("ListPolicies", map[string]any{})["PolicyList"].([]any); len(got) != 1 || got[0].(map[string]any)["PolicyName"] != "renamed" {
		t.Fatalf("list after rename %v", got)
	}
	var name string
	if err := env.db.QueryRow("SELECT name FROM aws_catalog_resources WHERE service='fms' AND id=?", id).Scan(&name); err != nil || name != "renamed" {
		t.Fatalf("stored name %q %v", name, err)
	}
	before := env.state()
	// The token of the replaced version no longer updates the policy.
	policy["PolicyDescription"] = "stale"
	expect(t, env.fms("PutPolicy", map[string]any{"Policy": policy}), 400, "InvalidInputException")
	missing := fmsPolicyInput("ghost", false)
	missing["PolicyId"], missing["PolicyUpdateToken"] = "00000000-0000-4000-8000-000000000000", "1:abc"
	expect(t, env.fms("PutPolicy", map[string]any{"Policy": missing}), 400, "ResourceNotFoundException")
	// An update never crosses Regions.
	second["PolicyDescription"] = "tokyo"
	expect(t, env.in("ap-northeast-1", "PutPolicy", map[string]any{"Policy": second}), 400, "ResourceNotFoundException")
	if env.state() != before {
		t.Fatal("a refused update changed state")
	}
	// A description the update omits is removed, not kept from the old version.
	delete(second, "PolicyDescription")
	if third := env.put(second); third["PolicyDescription"] != nil {
		t.Fatalf("omitted description survived: %v", third)
	}
}

func TestFMSPolicyQuotaIsFiftyPerRegion(t *testing.T) {
	env := newFMS(t)
	env.ready()
	for i := 0; i < 50; i++ {
		env.put(fmsPolicyInput(fmt.Sprintf("p%d", i), false))
	}
	before := env.state()
	expect(t, env.fms("PutPolicy", map[string]any{"Policy": fmsPolicyInput("p50", false)}), 400, "LimitExceededException")
	if env.state() != before {
		t.Fatal("a policy over the quota stored state")
	}
	// The quota is per Region, and an update of an existing policy is not a new one.
	if r := env.in("ap-northeast-1", "PutPolicy", map[string]any{"Policy": fmsPolicyInput("tokyo", false)}); r.status != 200 {
		t.Fatal(r.raw)
	}
	first := env.ok("ListPolicies", map[string]any{"MaxResults": 1})["PolicyList"].([]any)[0].(map[string]any)
	current := env.ok("GetPolicy", map[string]any{"PolicyId": first["PolicyId"]})["Policy"].(map[string]any)
	env.put(current)
	// Policies with one name are separate policies.
	env.ok("DeletePolicy", map[string]any{"PolicyId": first["PolicyId"]})
	env.put(fmsPolicyInput("p1", false))
}

func TestFMSListPoliciesPagesWithTokensBoundToTheRequest(t *testing.T) {
	env := newFMS(t)
	env.ready()
	want := []string{}
	for i := 0; i < 5; i++ {
		want = append(want, env.put(fmsPolicyInput(fmt.Sprintf("p%d", i), false))["PolicyId"].(string))
	}
	env.in("ap-northeast-1", "PutPolicy", map[string]any{"Policy": fmsPolicyInput("tokyo", false)})
	got, token, pages := []string{}, "", 0
	for {
		input := map[string]any{"MaxResults": 2}
		if token != "" {
			input["NextToken"] = token
		}
		page := env.ok("ListPolicies", input)
		for _, p := range page["PolicyList"].([]any) {
			got = append(got, p.(map[string]any)["PolicyId"].(string))
		}
		pages++
		if len(page["PolicyList"].([]any)) > 2 {
			t.Fatalf("page larger than MaxResults: %v", page)
		}
		next, more := page["NextToken"].(string)
		if !more {
			break
		}
		if pages == 1 {
			// A token of one Region does not continue a list of another.
			expect(t, env.in("ap-northeast-1", "ListPolicies", map[string]any{"NextToken": next}), 400, "ValidationException")
		}
		token = next
	}
	if fmt.Sprint(got) != fmt.Sprint(want) || pages != 3 {
		t.Fatalf("pages %d: %v, want %v", pages, got, want)
	}
	if all := env.ok("ListPolicies", map[string]any{}); len(all["PolicyList"].([]any)) != 5 || all["NextToken"] != nil {
		t.Fatalf("unpaged list %v", all)
	}
	// An exact last page carries no token.
	if last := env.ok("ListPolicies", map[string]any{"MaxResults": 5}); last["NextToken"] != nil {
		t.Fatalf("token after the last policy: %v", last)
	}
	for _, input := range []map[string]any{{"NextToken": "0000000000000000" + "0000000000000001"}, {"NextToken": "x"}, {"MaxResults": 0}, {"MaxResults": 101}} {
		// ListPolicies models no InvalidInputException: the common validation error answers.
		expect(t, env.fms("ListPolicies", input), 400, "ValidationException")
	}
}

func TestFMSRegionsHoldSeparatePoliciesAndResources(t *testing.T) {
	env := newFMS(t)
	env.ready()
	env.resources[fmsLoadBalancerType+"|us-east-1"] = []string{fmsALB}
	env.resources[fmsLoadBalancerType+"|ap-northeast-1"] = []string{fmsTokyo}
	virginia := env.put(fmsPolicyInput("virginia", false))["PolicyId"].(string)
	expect(t, env.in("ap-northeast-1", "GetPolicy", map[string]any{"PolicyId": virginia}), 400, "ResourceNotFoundException")
	expect(t, env.in("ap-northeast-1", "DeletePolicy", map[string]any{"PolicyId": virginia}), 400, "ResourceNotFoundException")
	expect(t, env.in("ap-northeast-1", "ListComplianceStatus", map[string]any{"PolicyId": virginia}), 400, "ResourceNotFoundException")
	expect(t, env.in("ap-northeast-1", "GetComplianceDetail", map[string]any{"PolicyId": virginia, "MemberAccount": fmsAccount}), 400, "ResourceNotFoundException")
	if got := env.in("ap-northeast-1", "ListPolicies", map[string]any{}); got.status != 200 || len(got.body["PolicyList"].([]any)) != 0 {
		t.Fatalf("another Region lists the policy: %s", got.raw)
	}
	tokyo := env.in("ap-northeast-1", "PutPolicy", map[string]any{"Policy": fmsPolicyInput("tokyo", true)})
	if tokyo.status != 200 || !strings.HasPrefix(tokyo.body["PolicyArn"].(string), "arn:aws:fms:ap-northeast-1:000000000000:policy/") {
		t.Fatal(tokyo.raw)
	}
	// The Tokyo policy protected the Tokyo load balancer only.
	detail := env.ok("GetComplianceDetail", map[string]any{"PolicyId": virginia, "MemberAccount": fmsAccount})["PolicyComplianceDetail"].(map[string]any)
	if v := detail["Violators"].([]any); len(v) != 1 || v[0].(map[string]any)["ResourceId"] != fmsALB {
		t.Fatalf("violators %v", v)
	}
	tokyoID := tokyo.body["Policy"].(map[string]any)["PolicyId"]
	far := env.in("ap-northeast-1", "GetComplianceDetail", map[string]any{"PolicyId": tokyoID, "MemberAccount": fmsAccount})
	if far.status != 200 || len(far.body["PolicyComplianceDetail"].(map[string]any)["Violators"].([]any)) != 0 {
		t.Fatal(far.raw)
	}
	expect(t, env.in("eu-west-9", "ListPolicies", map[string]any{}), 400, "ValidationException")
}

func TestFMSCloudFrontPolicyCoversDistributions(t *testing.T) {
	env := newFMS(t)
	env.ready()
	env.resources[fmsDistributionType+"|us-east-1"] = []string{fmsCDN}
	env.resources[fmsLoadBalancerType+"|us-east-1"] = []string{fmsALB}
	policy := fmsPolicyInput("cdn", false)
	policy["ResourceType"] = fmsDistributionType
	policy = env.put(policy)
	id := policy["PolicyId"].(string)
	detail := env.ok("GetComplianceDetail", map[string]any{"PolicyId": id, "MemberAccount": fmsAccount})["PolicyComplianceDetail"].(map[string]any)
	if v := detail["Violators"].([]any); len(v) != 1 || fmt.Sprint(v[0]) != fmt.Sprint(map[string]any{"ResourceId": fmsCDN, "ViolationReason": "RESOURCE_MISSING_SHIELD_PROTECTION", "ResourceType": fmsDistributionType}) {
		t.Fatalf("violators %v", v)
	}
	policy["RemediationEnabled"] = true
	env.put(policy)
	protections := env.json1("shield", "ListProtections", map[string]any{}).body["Protections"].([]any)
	if len(protections) != 1 || protections[0].(map[string]any)["ResourceArn"] != fmsCDN {
		t.Fatalf("protections %v", protections)
	}
	if got := fmsResult(env.compliance(id)); got != "COMPLIANT 0 false" {
		t.Fatal(got)
	}
}

func TestFMSProtectionMatchesOneCreatedThroughShield(t *testing.T) {
	env := newFMS(t)
	env.ready()
	env.engine.cfg.ShieldResource = func(context.Context, *sql.Tx, string, string) (bool, error) { return true, nil }
	expect(t, env.json1("shield", "CreateProtection", map[string]any{"Name": "manual", "ResourceArn": fmsALB2}), 200, "")
	env.resources[fmsLoadBalancerType+"|us-east-1"] = []string{fmsALB, fmsALB2}
	id := env.put(fmsPolicyInput("edge", true))["PolicyId"].(string)
	rows, err := list(env.db, "shield", "aws-global", "protection", "")
	if err != nil || len(rows) != 2 {
		t.Fatalf("protections %v %v", rows, err)
	}
	manual, managed := rows[0], rows[1]
	if manual.Name != fmsALB2 || managed.Name != fmsALB || managed.Document["Name"] != "FMManagedShieldProtection-"+id {
		t.Fatalf("rows %v %v", manual, managed)
	}
	// The row Firewall Manager writes has the members and the shape of a row
	// Shield Advanced writes itself, so every Shield operation serves it.
	for key := range manual.Document {
		if _, ok := managed.Document[key]; !ok {
			t.Errorf("managed protection lacks %s", key)
		}
	}
	if len(managed.Document) != len(manual.Document) || managed.ARN != "arn:aws:shield::000000000000:protection/"+managed.ID || managed.Document["ProtectionArn"] != managed.ARN || managed.Document["Id"] != managed.ID {
		t.Fatalf("managed protection %v, manual %v", managed, manual)
	}
	described := env.json1("shield", "DescribeProtection", map[string]any{"ResourceArn": fmsALB})
	if described.status != 200 || described.body["Protection"].(map[string]any)["Id"] != managed.ID {
		t.Fatal(described.raw)
	}
	expect(t, env.json1("shield", "DeleteProtection", map[string]any{"ProtectionId": managed.ID}), 200, "")
	if got := fmsResult(env.compliance(id)); got != "NON_COMPLIANT 1 false" {
		t.Fatalf("after the protection was deleted: %s", got)
	}
}

func TestFMSScopeDecidesWhetherTheLocalAccountIsEvaluated(t *testing.T) {
	env := newFMS(t)
	env.ready()
	env.resources[fmsLoadBalancerType+"|us-east-1"] = []string{fmsALB}
	scoped := func(include, exclude []any) string {
		policy := fmsPolicyInput("scope", true)
		if include != nil {
			policy["IncludeMap"] = map[string]any{"ACCOUNT": include}
		}
		if exclude != nil {
			policy["ExcludeMap"] = map[string]any{"ACCOUNT": exclude}
		}
		return env.put(policy)["PolicyId"].(string)
	}
	outside := func(id string) {
		t.Helper()
		if got := env.ok("ListComplianceStatus", map[string]any{"PolicyId": id})["PolicyComplianceStatusList"].([]any); len(got) != 0 {
			t.Fatalf("an out-of-scope account is reported: %v", got)
		}
		expect(t, env.fms("GetComplianceDetail", map[string]any{"PolicyId": id, "MemberAccount": fmsAccount}), 400, "ResourceNotFoundException")
		if got := env.json1("shield", "ListProtections", map[string]any{}).body["Protections"].([]any); len(got) != 0 {
			t.Fatalf("an out-of-scope account was remediated: %v", got)
		}
	}
	outside(scoped([]any{"111111111111"}, nil))
	outside(scoped(nil, []any{"111111111111", fmsAccount}))
	// An IncludeMap that names accounts decides alone.
	outside(scoped([]any{"111111111111"}, []any{"222222222222"}))
	inside := scoped([]any{"111111111111", fmsAccount}, []any{fmsAccount})
	if got := fmsResult(env.compliance(inside)); got != "COMPLIANT 0 false" {
		t.Fatal(got)
	}
	// An IncludeMap without accounts is no inclusion, so the ExcludeMap applies.
	outside2 := scoped([]any{}, []any{fmsAccount})
	if got := env.ok("ListComplianceStatus", map[string]any{"PolicyId": outside2})["PolicyComplianceStatusList"].([]any); len(got) != 0 {
		t.Fatalf("status %v", got)
	}
	// Compliance is held for the local account only.
	expect(t, env.fms("GetComplianceDetail", map[string]any{"PolicyId": inside, "MemberAccount": "111111111111"}), 400, "ResourceNotFoundException")
	expect(t, env.fms("GetComplianceDetail", map[string]any{"PolicyId": inside}), 400, "InvalidInputException")
	expect(t, env.fms("ListComplianceStatus", map[string]any{"PolicyId": "00000000-0000-4000-8000-000000000000"}), 400, "ResourceNotFoundException")
	expect(t, env.fms("GetComplianceDetail", map[string]any{"PolicyId": "00000000-0000-4000-8000-000000000000", "MemberAccount": fmsAccount}), 400, "ResourceNotFoundException")
	expect(t, env.fms("ListComplianceStatus", map[string]any{"PolicyId": "short"}), 400, "ValidationException")
	token := env.fms("ListComplianceStatus", map[string]any{"PolicyId": inside, "NextToken": "0000000000000000" + "0000000000000001"})
	if token.status != 400 || token.code() != "ValidationException" {
		t.Fatalf("a NextToken that was never issued: %d %s", token.status, token.raw)
	}
	if got := env.ok("ListComplianceStatus", map[string]any{"PolicyId": inside, "MaxResults": 1})["NextToken"]; got != nil {
		t.Fatalf("token %v", got)
	}
}

func TestFMSEvaluatesOnlyLocalResourcesOfThePolicyTypeAndAccount(t *testing.T) {
	env := newFMS(t)
	env.ready()
	env.resources[fmsLoadBalancerType+"|us-east-1"] = []string{
		fmsALB, fmsALB, // one resource listed twice is one violator
		"arn:aws:elasticloadbalancing:us-east-1:111111111111:loadbalancer/app/other/50dc6c495c0c9188", // another account
		"arn:aws:elasticloadbalancing:us-east-1:000000000000:loadbalancer/net/tcp/50dc6c495c0c9188",   // not an Application Load Balancer
		fmsCDN,       // another resource type
		"not-an-arn", // nothing Shield Advanced can protect
	}
	id := env.put(fmsPolicyInput("edge", true))["PolicyId"].(string)
	protections := env.json1("shield", "ListProtections", map[string]any{}).body["Protections"].([]any)
	if len(protections) != 1 || protections[0].(map[string]any)["ResourceArn"] != fmsALB {
		t.Fatalf("protections %v", protections)
	}
	if got := fmsResult(env.compliance(id)); got != "COMPLIANT 0 false" {
		t.Fatal(got)
	}
	// Without the provider hook there are no resources to evaluate.
	env.engine.cfg.FirewallManagerResources = nil
	other := env.put(fmsPolicyInput("empty", true))["PolicyId"].(string)
	if got := fmsResult(env.compliance(other)); got != "COMPLIANT 0 false" {
		t.Fatal(got)
	}
}

func TestFMSComplianceDetailListsAtMostOneHundredViolators(t *testing.T) {
	env := newFMS(t)
	env.ready()
	arns := []string{}
	for i := 0; i < 101; i++ {
		arns = append(arns, fmt.Sprintf("arn:aws:elasticloadbalancing:us-east-1:000000000000:loadbalancer/app/lb%03d/50dc6c495c0c9188", i))
	}
	id := env.put(fmsPolicyInput("edge", false))["PolicyId"].(string)
	env.resources[fmsLoadBalancerType+"|us-east-1"] = arns[:100]
	detail := env.ok("GetComplianceDetail", map[string]any{"PolicyId": id, "MemberAccount": fmsAccount})["PolicyComplianceDetail"].(map[string]any)
	if len(detail["Violators"].([]any)) != 100 || detail["EvaluationLimitExceeded"] != false || fmsResult(env.compliance(id)) != "NON_COMPLIANT 100 false" {
		t.Fatalf("one hundred violators: %v %s", detail["EvaluationLimitExceeded"], fmsResult(env.compliance(id)))
	}
	env.resources[fmsLoadBalancerType+"|us-east-1"] = arns
	detail = env.ok("GetComplianceDetail", map[string]any{"PolicyId": id, "MemberAccount": fmsAccount})["PolicyComplianceDetail"].(map[string]any)
	violators := detail["Violators"].([]any)
	if len(violators) != 100 || detail["EvaluationLimitExceeded"] != true || violators[99].(map[string]any)["ResourceId"] != arns[99] || fmsResult(env.compliance(id)) != "NON_COMPLIANT 101 true" {
		t.Fatalf("one hundred and one violators: %d %v %s", len(violators), detail["EvaluationLimitExceeded"], fmsResult(env.compliance(id)))
	}
}

func TestFMSRemediationStopsAtTheShieldProtectionQuota(t *testing.T) {
	env := newFMS(t)
	env.ready()
	// 999 protected load balancers and one protected distribution, written the
	// way Shield Advanced stores them.
	inject(t, env.db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<999)
		INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
		SELECT 'shield','aws-global','protection','','id'||i,
			'arn:aws:elasticloadbalancing:us-east-1:000000000000:loadbalancer/app/old'||i||'/50dc6c495c0c9188',
			'arn:aws:shield::000000000000:protection/id'||i,
			json_object('Id','id'||i,'ResourceArn','arn:aws:elasticloadbalancing:us-east-1:000000000000:loadbalancer/app/old'||i||'/50dc6c495c0c9188'),
			'{}',100000+i,1 FROM n`,
		`INSERT INTO aws_catalog_resources VALUES('shield','aws-global','protection','','cdn','`+fmsCDN+`','arn:aws:shield::000000000000:protection/cdn','{"Id":"cdn","ResourceArn":"`+fmsCDN+`"}','{}',200000,1)`)
	env.resources[fmsLoadBalancerType+"|us-east-1"] = []string{fmsALB2, fmsALB}
	id := env.put(fmsPolicyInput("edge", true))["PolicyId"].(string)
	var protected int
	if err := env.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='shield' AND name LIKE '%loadbalancer%'").Scan(&protected); err != nil || protected != shieldResourceQuota {
		t.Fatalf("protected load balancers %d %v", protected, err)
	}
	detail := env.ok("GetComplianceDetail", map[string]any{"PolicyId": id, "MemberAccount": fmsAccount})["PolicyComplianceDetail"].(map[string]any)
	if v := detail["Violators"].([]any); len(v) != 1 || v[0].(map[string]any)["ResourceId"] != fmsALB {
		t.Fatalf("violators %v", v)
	}
}

func TestFMSComplianceFollowsTheShieldSubscriptionOverTime(t *testing.T) {
	env := newFMS(t)
	env.ready()
	env.resources[fmsLoadBalancerType+"|us-east-1"] = []string{fmsALB}
	policy := env.put(fmsPolicyInput("edge", true))
	id := policy["PolicyId"].(string)
	day := 24 * time.Hour
	// A subscription that renews stays in force through later terms.
	env.now = env.now.Add(800 * day)
	if status := env.compliance(id); fmsResult(status) != "COMPLIANT 0 false" || len(status["IssueInfoMap"].(map[string]any)) != 0 {
		t.Fatalf("third term %v", status)
	}
	policy = env.put(policy)
	// 20 days before the end of the third term AutoRenew is turned off.
	env.now = env.now.Add(275 * day)
	expect(t, env.json1("shield", "UpdateSubscription", map[string]any{"AutoRenew": "DISABLED"}), 200, "")
	if got := fmsResult(env.compliance(id)); got != "COMPLIANT 0 false" {
		t.Fatalf("before the term ends: %s", got)
	}
	for _, later := range []time.Duration{21 * day, 800 * day} {
		env.now = env.now.Add(later)
		status := env.compliance(id)
		if fmsResult(status) != "NON_COMPLIANT 1 false" || fmt.Sprint(status["IssueInfoMap"]) != fmt.Sprint(map[string]any{"AWSSHIELD_ADVANCED": fmsShieldIssue}) {
			t.Fatalf("after the subscription ended: %v", status)
		}
		detail := env.ok("GetComplianceDetail", map[string]any{"PolicyId": id, "MemberAccount": fmsAccount})["PolicyComplianceDetail"].(map[string]any)
		if len(detail["Violators"].([]any)) != 1 || detail["IssueInfoMap"].(map[string]any)["AWSSHIELD_ADVANCED"] != fmsShieldIssue {
			t.Fatalf("detail %v", detail)
		}
	}
	before := env.state()
	expect(t, env.fms("PutPolicy", map[string]any{"Policy": policy}), 400, "InvalidOperationException")
	expect(t, env.fms("PutPolicy", map[string]any{"Policy": fmsPolicyInput("new", false)}), 400, "InvalidOperationException")
	if env.state() != before {
		t.Fatal("a policy was stored without a subscription")
	}
	env.ok("GetPolicy", map[string]any{"PolicyId": id})
	env.ok("DeletePolicy", map[string]any{"PolicyId": id})
}

func TestFMSPolicyTagsNeedTagResourceAndMergeOnUpdate(t *testing.T) {
	env := newFMS(t)
	env.ready()
	tags := func(arn string) string {
		t.Helper()
		return fmt.Sprint(env.ok("ListTagsForResource", map[string]any{"ResourceArn": arn})["TagList"])
	}
	out := env.ok("PutPolicy", map[string]any{"Policy": fmsPolicyInput("edge", false), "TagList": []any{map[string]any{"Key": "team", "Value": "a"}}})
	arn, policy := out["PolicyArn"].(string), out["Policy"].(map[string]any)
	if got := tags(arn); got != "[map[Key:team Value:a]]" {
		t.Fatal(got)
	}
	policy = env.ok("PutPolicy", map[string]any{"Policy": policy, "TagList": []any{map[string]any{"Key": "env", "Value": "prod"}, map[string]any{"Key": "team", "Value": "b"}}})["Policy"].(map[string]any)
	if got := tags(arn); got != "[map[Key:env Value:prod] map[Key:team Value:b]]" {
		t.Fatal(got)
	}
	// An update without TagList keeps the tags.
	policy = env.put(policy)
	env.ok("TagResource", map[string]any{"ResourceArn": arn, "TagList": []any{map[string]any{"Key": "k", "Value": ""}}})
	env.ok("UntagResource", map[string]any{"ResourceArn": arn, "TagKeys": []any{"team"}})
	if got := tags(arn); got != "[map[Key:env Value:prod] map[Key:k Value:]]" {
		t.Fatal(got)
	}
	many := []any{}
	for i := 0; i < maxTagsPerResource; i++ {
		many = append(many, map[string]any{"Key": fmt.Sprintf("t%d", i), "Value": "v"})
	}
	before := env.state()
	expect(t, env.fms("PutPolicy", map[string]any{"Policy": policy, "TagList": many}), 400, "LimitExceededException")
	expect(t, env.fms("PutPolicy", map[string]any{"Policy": fmsPolicyInput("new", false), "TagList": append(many, map[string]any{"Key": "one", "Value": "more"})}), 400, "LimitExceededException")
	if env.state() != before {
		t.Fatal("a policy with too many tags stored state")
	}
	expect(t, env.fms("ListTagsForResource", map[string]any{"ResourceArn": "arn:aws:fms:us-east-1:000000000000:policy/00000000-0000-4000-8000-000000000000"}), 400, "ResourceNotFoundException")
	expect(t, env.in("ap-northeast-1", "ListTagsForResource", map[string]any{"ResourceArn": arn}), 400, "ResourceNotFoundException")
}

// fmsDecisions is an authorizer that answers each action and resource from a
// table and records what it was asked.
type fmsDecisions struct {
	mu     sync.Mutex
	answer map[string]string
	asked  []string
}

func (d *fmsDecisions) authorize(_ context.Context, _, action, resource string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.asked = append(d.asked, action+" "+resource)
	if answer, ok := d.answer[action]; ok {
		return answer, nil
	}
	return "allowed", nil
}

func TestFMSChecksExactlyTheListedActionsBeforeAnyDisclosure(t *testing.T) {
	env := newFMS(t)
	env.faults = nil // The test counts what its doubles are asked.
	env.ready()
	env.resources[fmsLoadBalancerType+"|us-east-1"] = []string{fmsALB}
	policy := env.put(fmsPolicyInput("edge", false))
	id := policy["PolicyId"].(string)
	arn := "arn:aws:fms:us-east-1:000000000000:policy/" + id
	missing := "00000000-0000-4000-8000-000000000000"
	missingARN := "arn:aws:fms:us-east-1:000000000000:policy/" + missing
	decisions := &fmsDecisions{answer: map[string]string{}}
	env.engine.cfg.Authorize = decisions.authorize
	tag := []any{map[string]any{"Key": "k", "Value": "v"}}
	cases := []struct {
		op     string
		input  map[string]any
		asked  []string
		absent map[string]any // the same request for a policy that does not exist
	}{
		{"GetAdminAccount", map[string]any{}, []string{"fms:GetAdminAccount *"}, nil},
		{"AssociateAdminAccount", map[string]any{"AdminAccount": fmsAccount}, []string{"fms:AssociateAdminAccount *"}, nil},
		{"ListPolicies", map[string]any{}, []string{"fms:ListPolicies *"}, nil},
		{"GetPolicy", map[string]any{"PolicyId": id}, []string{"fms:GetPolicy " + arn}, map[string]any{"PolicyId": missing}},
		{"ListComplianceStatus", map[string]any{"PolicyId": id}, []string{"fms:ListComplianceStatus " + arn}, map[string]any{"PolicyId": missing}},
		{"GetComplianceDetail", map[string]any{"PolicyId": id, "MemberAccount": fmsAccount}, []string{"fms:GetComplianceDetail " + arn}, map[string]any{"PolicyId": missing, "MemberAccount": fmsAccount}},
		{"PutPolicy", map[string]any{"Policy": policy}, []string{"fms:PutPolicy " + arn}, nil},
		{"PutPolicy", map[string]any{"Policy": policy, "TagList": tag}, []string{"fms:PutPolicy " + arn, "fms:TagResource " + arn}, nil},
		{"PutPolicy", map[string]any{"Policy": policy, "TagList": []any{}}, []string{"fms:PutPolicy " + arn}, nil},
		{"TagResource", map[string]any{"ResourceArn": arn, "TagList": tag}, []string{"fms:TagResource " + arn}, map[string]any{"ResourceArn": missingARN, "TagList": tag}},
		{"UntagResource", map[string]any{"ResourceArn": arn, "TagKeys": []any{"k"}}, []string{"fms:UntagResource " + arn}, map[string]any{"ResourceArn": missingARN, "TagKeys": []any{"k"}}},
		{"ListTagsForResource", map[string]any{"ResourceArn": arn}, []string{"fms:ListTagsForResource " + arn}, map[string]any{"ResourceArn": missingARN}},
		{"DeletePolicy", map[string]any{"PolicyId": id}, []string{"fms:DeletePolicy " + arn}, map[string]any{"PolicyId": missing}},
		{"DisassociateAdminAccount", map[string]any{}, []string{"fms:DisassociateAdminAccount *"}, nil},
	}
	before := env.state()
	for _, c := range cases {
		name := fmt.Sprintf("%s %v", c.op, len(c.asked))
		for _, decision := range []string{"implicitDeny", "explicitDeny"} {
			// Each listed action alone is enough to refuse the request.
			for _, required := range c.asked {
				action, _, _ := strings.Cut(required, " ")
				decisions.answer = map[string]string{action: decision}
				for _, input := range []map[string]any{c.input, c.absent} {
					if input == nil {
						continue
					}
					r := env.fms(c.op, input)
					if r.status != 403 || r.code() != "AccessDeniedException" || r.header.Get("X-Simulator-IAM-Decision") != decision {
						t.Fatalf("%s with %s %s: %d %s", name, action, decision, r.status, r.raw)
					}
				}
			}
		}
		if env.state() != before {
			t.Fatalf("%s: a denied request changed state", name)
		}
	}
	// Allowed, every operation asks for exactly its listed actions. The
	// update token is read again because each PutPolicy replaces it.
	decisions.answer = map[string]string{}
	for _, c := range cases {
		if c.op == "PutPolicy" {
			c.input["Policy"] = env.ok("GetPolicy", map[string]any{"PolicyId": id})["Policy"]
		}
		if c.op == "AssociateAdminAccount" {
			// Already associated: the call is authorized, then refused.
			decisions.asked = nil
			expect(t, env.fms(c.op, c.input), 400, "InvalidOperationException")
		} else {
			decisions.asked = nil
			if r := env.fms(c.op, c.input); r.status != 200 {
				t.Fatalf("%s allowed: %d %s", c.op, r.status, r.raw)
			}
		}
		if fmt.Sprint(decisions.asked) != fmt.Sprint(c.asked) {
			t.Errorf("%s %v asked %v, want %v", c.op, c.input, decisions.asked, c.asked)
		}
	}
}

func TestFMSCreatingAPolicyAuthorizesItsNewARNAndTagsOnlyWhenSent(t *testing.T) {
	env := newFMS(t)
	env.faults = nil // The test counts what its doubles are asked.
	env.ready()
	decisions := &fmsDecisions{answer: map[string]string{}}
	env.engine.cfg.Authorize = decisions.authorize
	out := env.ok("PutPolicy", map[string]any{"Policy": fmsPolicyInput("plain", false)})
	if want := []string{"fms:PutPolicy " + out["PolicyArn"].(string)}; fmt.Sprint(decisions.asked) != fmt.Sprint(want) {
		t.Fatalf("asked %v, want %v", decisions.asked, want)
	}
	before := env.state()
	tagged := map[string]any{"Policy": fmsPolicyInput("tagged", false), "TagList": []any{map[string]any{"Key": "k", "Value": "v"}}}
	for _, decision := range []string{"implicitDeny", "explicitDeny"} {
		decisions.answer = map[string]string{"fms:TagResource": decision}
		expect(t, env.fms("PutPolicy", tagged), 403, "AccessDeniedException")
		// The same caller may still create a policy without tags.
		env.ok("DeletePolicy", map[string]any{"PolicyId": env.put(fmsPolicyInput("untagged", false))["PolicyId"]})
	}
	if env.state() != before {
		t.Fatal("a create denied for its tags stored state")
	}
	decisions.answer, decisions.asked = map[string]string{}, nil
	out = env.ok("PutPolicy", tagged)
	arn := out["PolicyArn"].(string)
	if want := []string{"fms:PutPolicy " + arn, "fms:TagResource " + arn}; fmt.Sprint(decisions.asked) != fmt.Sprint(want) {
		t.Fatalf("asked %v, want %v", decisions.asked, want)
	}
	// The lists and resource sets take TagResource as a dependent action too.
	lists := []struct {
		op    string
		input map[string]any
	}{
		{"PutAppsList", map[string]any{"AppsList": map[string]any{"ListName": "web", "AppsList": []any{map[string]any{"AppName": "https", "Protocol": "tcp", "Port": 443}}}}},
		{"PutProtocolsList", map[string]any{"ProtocolsList": map[string]any{"ListName": "ip", "ProtocolsList": []any{"tcp"}}}},
		{"PutResourceSet", map[string]any{"ResourceSet": map[string]any{"Name": "set", "ResourceTypeList": []any{"AWS::EC2::Instance"}}}},
	}
	for _, c := range lists {
		before := env.state()
		withTags := map[string]any{"TagList": []any{map[string]any{"Key": "k", "Value": "v"}}}
		for key, value := range c.input {
			withTags[key] = value
		}
		for _, decision := range []string{"implicitDeny", "explicitDeny"} {
			decisions.answer = map[string]string{"fms:TagResource": decision}
			expect(t, env.fms(c.op, withTags), 403, "AccessDeniedException")
		}
		if env.state() != before {
			t.Fatalf("%s denied for its tags stored state", c.op)
		}
		decisions.asked = nil
		env.ok(c.op, c.input)
		if len(decisions.asked) != 1 || !strings.HasPrefix(decisions.asked[0], "fms:"+c.op+" ") {
			t.Fatalf("%s without tags asked %v", c.op, decisions.asked)
		}
		decisions.answer, decisions.asked = map[string]string{}, nil
		env.ok(c.op, withTags)
		if len(decisions.asked) != 2 || !strings.HasPrefix(decisions.asked[1], "fms:TagResource ") {
			t.Fatalf("%s with tags asked %v", c.op, decisions.asked)
		}
	}
}

func TestFMSConcurrentPolicyWritesNeverFailInternally(t *testing.T) {
	env := newFMS(t)
	env.ready()
	env.resources[fmsLoadBalancerType+"|us-east-1"] = []string{fmsALB, fmsALB2}
	policy := env.put(fmsPolicyInput("edge", false))
	policy["RemediationEnabled"] = true
	var wg sync.WaitGroup
	results := make([]reply, 24)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				// Updates that all hold the same token: one wins.
				results[i] = env.fms("PutPolicy", map[string]any{"Policy": policy})
			} else {
				results[i] = env.fms("PutPolicy", map[string]any{"Policy": fmsPolicyInput(fmt.Sprintf("new%d", i), true)})
			}
		}()
	}
	wg.Wait()
	updated := 0
	for i, r := range results {
		switch {
		case r.status == 200 && i%2 == 0:
			updated++
		case r.status == 200:
		case i%2 == 0 && r.status == 400 && r.code() == "InvalidInputException":
		default:
			t.Fatalf("request %d: %d %s", i, r.status, r.raw)
		}
	}
	if updated != 1 {
		t.Fatalf("%d updates held the current token", updated)
	}
	// Every writer remediated the same two load balancers: two protections.
	if got := env.json1("shield", "ListProtections", map[string]any{}).body["Protections"].([]any); len(got) != 2 {
		t.Fatalf("protections %v", got)
	}
}

func TestFMSStateSurvivesARestart(t *testing.T) {
	env := newFMS(t)
	env.ready()
	env.resources[fmsLoadBalancerType+"|us-east-1"] = []string{fmsALB}
	out := env.ok("PutPolicy", map[string]any{"Policy": fmsPolicyInput("edge", true), "TagList": []any{map[string]any{"Key": "k", "Value": "v"}}})
	id := out["Policy"].(map[string]any)["PolicyId"].(string)
	before := env.ok("GetPolicy", map[string]any{"PolicyId": id})
	engine, err := New(env.db, env.engine.cfg, []*Service{firewallManager, shield})
	if err != nil {
		t.Fatal(err)
	}
	env.engine = engine
	if _, err := organizations.New(env.db, fmsAccount, nil, fmsAllowAll); err != nil {
		t.Fatal(err)
	}
	if got := env.ok("GetAdminAccount", map[string]any{}); got["AdminAccount"] != fmsAccount {
		t.Fatalf("administrator %v", got)
	}
	if after := env.ok("GetPolicy", map[string]any{"PolicyId": id}); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("policy after restart %v", after)
	}
	if got := fmsResult(env.compliance(id)); got != "COMPLIANT 0 false" {
		t.Fatal(got)
	}
	if got := fmt.Sprint(env.ok("ListTagsForResource", map[string]any{"ResourceArn": out["PolicyArn"]})["TagList"]); got != "[map[Key:k Value:v]]" {
		t.Fatal(got)
	}
}

func TestFMSServesRowsWrittenBeforePoliciesExisted(t *testing.T) {
	env := newFMS(t)
	// Rows exactly as the previous release stored a list and a resource set,
	// before it had an administrator table or policies.
	inject(t, env.db,
		`INSERT INTO aws_catalog_resources VALUES('fms','us-east-1','appsList','','11111111-1111-4111-8111-111111111111','web','arn:aws:fms:us-east-1:000000000000:applications-list/11111111-1111-4111-8111-111111111111','{"AppsList":[{"AppName":"https","Port":443,"Protocol":"tcp"}],"CreateTime":"2026-11-01T00:00:00Z","DefaultList":false,"LastUpdateTime":"2026-11-01T00:00:00Z","ListArn":"arn:aws:fms:us-east-1:000000000000:applications-list/11111111-1111-4111-8111-111111111111","ListId":"11111111-1111-4111-8111-111111111111","ListName":"web"}','{"team":"a"}',1,1)`,
		`INSERT INTO aws_catalog_resources VALUES('fms','us-east-1','resourceSet','','abcdefghij0123456789ab','set','arn:aws:fms:us-east-1:000000000000:resource-set/abcdefghij0123456789ab','{"Id":"abcdefghij0123456789ab","LastUpdateTime":"2026-11-01T00:00:00Z","Name":"set","ResourceSetStatus":"ACTIVE","ResourceTypeList":["AWS::EC2::Instance"]}','{}',2,1)`,
		`UPDATE aws_catalog_sequence SET next=3`)
	got := env.ok("GetAppsList", map[string]any{"ListId": "11111111-1111-4111-8111-111111111111"})
	if got["AppsList"].(map[string]any)["ListName"] != "web" {
		t.Fatalf("list %v", got)
	}
	if got := env.ok("ListResourceSets", map[string]any{})["ResourceSets"].([]any); len(got) != 1 {
		t.Fatalf("resource sets %v", got)
	}
	if got := fmt.Sprint(env.ok("ListTagsForResource", map[string]any{"ResourceArn": "arn:aws:fms:us-east-1:000000000000:applications-list/11111111-1111-4111-8111-111111111111"})["TagList"]); got != "[map[Key:team Value:a]]" {
		t.Fatal(got)
	}
	// Old rows are not policies and no administrator is implied by them.
	expect(t, env.fms("GetAdminAccount", map[string]any{}), 400, "ResourceNotFoundException")
	env.ready()
	if got := env.ok("ListPolicies", map[string]any{})["PolicyList"].([]any); len(got) != 0 {
		t.Fatalf("policies %v", got)
	}
	env.ok("DisassociateAdminAccount", map[string]any{})
	env.ok("GetAppsList", map[string]any{"ListId": "11111111-1111-4111-8111-111111111111"})
}

func TestFMSDamagedRowsAreReportedAndLeftInPlace(t *testing.T) {
	env := newFMS(t)
	env.ready()
	id := env.put(fmsPolicyInput("edge", false))["PolicyId"].(string)
	inject(t, env.db, `UPDATE aws_catalog_resources SET document='{' WHERE service='fms' AND kind='policy'`)
	damaged := env.state()
	for op, input := range map[string]map[string]any{"GetPolicy": {"PolicyId": id}, "ListPolicies": {}, "DeletePolicy": {"PolicyId": id},
		"ListComplianceStatus": {"PolicyId": id}, "GetComplianceDetail": {"PolicyId": id, "MemberAccount": fmsAccount}} {
		if r := env.fms(op, input); r.status != 500 {
			t.Fatalf("%s on a damaged policy: %d %s", op, r.status, r.raw)
		}
	}
	if env.state() != damaged {
		t.Fatal("a damaged row was changed")
	}
}

func TestFMSUnboundOperationsAnswer501(t *testing.T) {
	env := newFMS(t)
	env.ready()
	for _, op := range []string{"PutAdminAccount", "GetAdminScope", "ListAdminAccountsForOrganization", "ListAdminsManagingAccount", "ListMemberAccounts",
		"GetViolationDetails", "GetProtectionStatus", "PutNotificationChannel", "GetNotificationChannel", "DeleteNotificationChannel",
		"BatchAssociateResource", "BatchDisassociateResource", "ListResourceSetResources", "ListDiscoveredResources",
		"AssociateThirdPartyFirewall", "DisassociateThirdPartyFirewall", "GetThirdPartyFirewallAssociationStatus", "ListThirdPartyFirewallFirewallPolicies"} {
		expect(t, env.fms(op, map[string]any{}), 501, "UnknownOperationException")
	}
	// A name the pinned model does not have is not an operation at all.
	if r := env.fms("ListViolations", map[string]any{}); r.status == 501 || r.status == 200 {
		t.Fatalf("an operation outside the model: %d %s", r.status, r.raw)
	}
}
