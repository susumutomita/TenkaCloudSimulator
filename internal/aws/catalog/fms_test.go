package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/organizations"
)

const (
	fmsAccount = "000000000000"
	fmsALB     = "arn:aws:elasticloadbalancing:us-east-1:000000000000:loadbalancer/app/web/50dc6c495c0c9188"
	fmsALB2    = "arn:aws:elasticloadbalancing:us-east-1:000000000000:loadbalancer/app/api/60dc6c495c0c9188"
	fmsTokyo   = "arn:aws:elasticloadbalancing:ap-northeast-1:000000000000:loadbalancer/app/web/70dc6c495c0c9188"
	fmsCDN     = "arn:aws:cloudfront::000000000000:distribution/E2EXAMPLE"
)

// fmsEnv is a catalog with Firewall Manager and Shield Advanced, a real local
// Organizations ledger and a native resource store the test controls.
type fmsEnv struct {
	*harness
	org       *organizations.Store
	resources map[string][]string
}

func fmsAllowAll(context.Context, string) (func(string, string) string, error) {
	return func(string, string) string { return "allowed" }, nil
}

func newFMS(t *testing.T) *fmsEnv {
	t.Helper()
	env := &fmsEnv{harness: newHarness(t, firewallManager, shield), resources: map[string][]string{}}
	// A clock with milliseconds, so a timestamp cut to seconds would show.
	env.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	env.engine.cfg.FirewallManagerResources = func(_ context.Context, _ *sql.Tx, kind, region string) ([]string, error) {
		return env.resources[kind+"|"+region], nil
	}
	org, err := organizations.New(env.db, fmsAccount, nil, fmsAllowAll)
	if err != nil {
		t.Fatal(err)
	}
	env.org = org
	return env
}

func (env *fmsEnv) orgCall(op string, input map[string]any) map[string]any {
	env.t.Helper()
	out, code, err := env.org.Invoke(env.t.Context(), "management", "us-east-1", op, input)
	if err != nil {
		env.t.Fatalf("%s returned %s %v", op, code, err)
	}
	return out
}

// in sends one Firewall Manager operation to a Region.
func (env *fmsEnv) in(region, op string, input any) reply {
	env.t.Helper()
	b := env.binding("fms")
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+"."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, "fms", region)
	return env.do(req)
}

func (env *fmsEnv) fms(op string, input any) reply {
	env.t.Helper()
	return env.in("us-east-1", op, input)
}

func (env *fmsEnv) ok(op string, input any) map[string]any {
	env.t.Helper()
	r := env.fms(op, input)
	if r.status != 200 {
		env.t.Fatalf("%s returned %d %s", op, r.status, r.raw)
	}
	return r.body
}

// ready creates the organization, subscribes to Shield Advanced and sets the
// default administrator.
func (env *fmsEnv) ready() {
	env.t.Helper()
	env.orgCall("CreateOrganization", map[string]any{})
	expect(env.t, env.json1("shield", "CreateSubscription", map[string]any{}), 200, "")
	env.ok("AssociateAdminAccount", map[string]any{"AdminAccount": fmsAccount})
}

func fmsPolicyInput(name string, remediate bool) map[string]any {
	return map[string]any{"PolicyName": name, "SecurityServicePolicyData": map[string]any{"Type": "SHIELD_ADVANCED"},
		"ResourceType": fmsLoadBalancerType, "ExcludeResourceTags": false, "RemediationEnabled": remediate}
}

func (env *fmsEnv) put(policy map[string]any) map[string]any {
	env.t.Helper()
	return env.ok("PutPolicy", map[string]any{"Policy": policy})["Policy"].(map[string]any)
}

// state is every row Firewall Manager and Shield Advanced own, for checks that
// a refused request changed nothing.
func (env *fmsEnv) state() string {
	env.t.Helper()
	out := ""
	for _, query := range []string{
		"SELECT service||'|'||region||'|'||kind||'|'||id||'|'||name||'|'||document||'|'||tags||'|'||generation FROM aws_catalog_resources ORDER BY arn",
		"SELECT account||'|'||organization||'|'||associated_ms FROM aws_fms_admin",
	} {
		rows, err := env.db.Query(query)
		if err != nil {
			env.t.Fatal(err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				env.t.Fatal(err)
			}
			out += line + "\n"
		}
		rows.Close()
	}
	return out
}

func (env *fmsEnv) compliance(id string) map[string]any {
	env.t.Helper()
	list := env.ok("ListComplianceStatus", map[string]any{"PolicyId": id})["PolicyComplianceStatusList"].([]any)
	if len(list) != 1 {
		env.t.Fatalf("compliance list %v", list)
	}
	return list[0].(map[string]any)
}

func fmsResult(status map[string]any) string {
	result := status["EvaluationResults"].([]any)[0].(map[string]any)
	return fmt.Sprintf("%v %v %v", result["ComplianceStatus"], result["ViolatorCount"], result["EvaluationLimitExceeded"])
}

func TestFMSDefaultAdministratorNeedsTheLocalOrganizationAndIsOneAccount(t *testing.T) {
	env := newFMS(t)
	empty := env.state()
	expect(t, env.fms("GetAdminAccount", map[string]any{}), 400, "ResourceNotFoundException")
	expect(t, env.fms("DisassociateAdminAccount", map[string]any{}), 400, "ResourceNotFoundException")
	expect(t, env.fms("AssociateAdminAccount", map[string]any{"AdminAccount": fmsAccount}), 400, "InvalidOperationException")
	if env.state() != empty {
		t.Fatal("a refused association stored state")
	}
	env.orgCall("CreateOrganization", map[string]any{})
	expect(t, env.fms("AssociateAdminAccount", map[string]any{"AdminAccount": "123456789012"}), 400, "InvalidInputException")
	expect(t, env.fms("AssociateAdminAccount", map[string]any{"AdminAccount": "12ab"}), 400, "InvalidInputException")
	expect(t, env.fms("AssociateAdminAccount", map[string]any{}), 400, "InvalidInputException")
	if env.state() != empty {
		t.Fatal("a refused association stored state")
	}
	r := env.fms("AssociateAdminAccount", map[string]any{"AdminAccount": fmsAccount})
	if r.status != 200 || r.raw != "{}" {
		t.Fatalf("association %d %q", r.status, r.raw)
	}
	if got := env.ok("GetAdminAccount", map[string]any{}); got["AdminAccount"] != fmsAccount || got["RoleStatus"] != "READY" || len(got) != 2 {
		t.Fatalf("administrator %v", got)
	}
	// The association is one for the account, whatever Region asks.
	if got := env.in("ap-northeast-1", "GetAdminAccount", map[string]any{}); got.status != 200 || got.body["AdminAccount"] != fmsAccount {
		t.Fatalf("administrator in another Region %d %s", got.status, got.raw)
	}
	associated := env.state()
	expect(t, env.fms("AssociateAdminAccount", map[string]any{"AdminAccount": fmsAccount}), 400, "InvalidOperationException")
	if env.state() != associated {
		t.Fatal("a repeated association changed state")
	}
	if r := env.fms("DisassociateAdminAccount", map[string]any{}); r.status != 200 || r.raw != "{}" {
		t.Fatalf("disassociation %d %q", r.status, r.raw)
	}
	expect(t, env.fms("GetAdminAccount", map[string]any{}), 400, "ResourceNotFoundException")
	if env.state() != empty {
		t.Fatal("disassociation left state")
	}
}

func TestFMSShieldPolicyReportsAndProtectsLocalLoadBalancers(t *testing.T) {
	env := newFMS(t)
	env.ready()
	env.resources[fmsLoadBalancerType+"|us-east-1"] = []string{fmsALB2, fmsALB}
	policy := env.put(fmsPolicyInput("edge", false))
	id := policy["PolicyId"].(string)
	status := env.compliance(id)
	if fmsResult(status) != "NON_COMPLIANT 2 false" || status["MemberAccount"] != fmsAccount || status["PolicyOwner"] != fmsAccount || status["PolicyName"] != "edge" {
		t.Fatalf("status %v", status)
	}
	if want := json.Number(fmt.Sprintf("%d.123", env.now.Unix())); status["LastUpdated"] != want {
		t.Fatalf("LastUpdated is not epoch seconds with milliseconds: %v", status["LastUpdated"])
	}
	detail := env.ok("GetComplianceDetail", map[string]any{"PolicyId": id, "MemberAccount": fmsAccount})["PolicyComplianceDetail"].(map[string]any)
	violators := detail["Violators"].([]any)
	if len(violators) != 2 || fmt.Sprint(violators[0]) != fmt.Sprint(map[string]any{"ResourceId": fmsALB2, "ViolationReason": "RESOURCE_MISSING_SHIELD_PROTECTION", "ResourceType": fmsLoadBalancerType}) || violators[1].(map[string]any)["ResourceId"] != fmsALB {
		t.Fatalf("violators %v", violators)
	}
	if detail["EvaluationLimitExceeded"] != false || detail["PolicyOwner"] != fmsAccount || detail["ExpiredAt"] != nil {
		t.Fatalf("detail %v", detail)
	}
	// Without remediation nothing was protected.
	if got := env.json1("shield", "ListProtections", map[string]any{}).body["Protections"].([]any); len(got) != 0 {
		t.Fatalf("protections %v", got)
	}
	policy["RemediationEnabled"] = true
	policy = env.put(policy)
	protections := env.json1("shield", "ListProtections", map[string]any{}).body["Protections"].([]any)
	if len(protections) != 2 || protections[0].(map[string]any)["Name"] != "FMManagedShieldProtection-"+id {
		t.Fatalf("protections %v", protections)
	}
	if got := fmsResult(env.compliance(id)); got != "COMPLIANT 0 false" {
		t.Fatalf("after remediation %s", got)
	}
	// A load balancer created later is reported, and protected by the next PutPolicy.
	later := "arn:aws:elasticloadbalancing:us-east-1:000000000000:loadbalancer/app/later/80dc6c495c0c9188"
	env.resources[fmsLoadBalancerType+"|us-east-1"] = append(env.resources[fmsLoadBalancerType+"|us-east-1"], later)
	if got := fmsResult(env.compliance(id)); got != "NON_COMPLIANT 1 false" {
		t.Fatalf("after a new load balancer %s", got)
	}
	env.put(policy)
	if got := fmsResult(env.compliance(id)); got != "COMPLIANT 0 false" {
		t.Fatalf("after the second remediation %s", got)
	}
	// Deleting the policy leaves the Shield Advanced protections in place.
	if r := env.fms("DeletePolicy", map[string]any{"PolicyId": id, "DeleteAllPolicyResources": true}); r.status != 200 || r.raw != "{}" {
		t.Fatalf("delete %d %q", r.status, r.raw)
	}
	expect(t, env.fms("GetPolicy", map[string]any{"PolicyId": id}), 400, "ResourceNotFoundException")
	expect(t, env.fms("DeletePolicy", map[string]any{"PolicyId": id}), 400, "ResourceNotFoundException")
	if got := env.json1("shield", "ListProtections", map[string]any{}).body["Protections"].([]any); len(got) != 3 {
		t.Fatalf("protections after delete %v", got)
	}
}
