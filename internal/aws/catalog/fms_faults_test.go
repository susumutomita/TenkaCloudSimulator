package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/organizations"
)

// newFMSOn builds the Firewall Manager environment on a given database.
func newFMSOn(t *testing.T, db *sql.DB) *fmsEnv {
	t.Helper()
	env := &fmsEnv{harness: &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)}, resources: map[string][]string{}}
	engine, err := New(db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: fmsAccount, DefaultPrincipal: "simulator-admin", Authorize: env.policy.authorize, Now: func() time.Time { return env.now },
		FirewallManagerResources: func(_ context.Context, _ *sql.Tx, kind, region string) ([]string, error) {
			return env.resources[kind+"|"+region], nil
		}}, []*Service{firewallManager, shield})
	if err != nil {
		t.Fatal(err)
	}
	env.engine = engine
	if env.org, err = organizations.New(db, fmsAccount, nil, fmsAllowAll); err != nil {
		t.Fatal(err)
	}
	return env
}

func TestFMSStorageFaultsAreReportedAndWritesAreAllOrNothing(t *testing.T) {
	tag := []any{map[string]any{"Key": "k", "Value": "v"}}
	cases := []struct {
		name  string
		mode  faultMode
		ready bool
		op    string
		input func(policy map[string]any, arn string) map[string]any
	}{
		{"AssociateAdminAccount", faultAtomic, false, "AssociateAdminAccount", func(map[string]any, string) map[string]any { return map[string]any{"AdminAccount": fmsAccount} }},
		{"DisassociateAdminAccount", faultAtomic, true, "DisassociateAdminAccount", func(map[string]any, string) map[string]any { return map[string]any{} }},
		{"PutPolicy creates and remediates", faultAtomic, true, "PutPolicy", func(map[string]any, string) map[string]any {
			return map[string]any{"Policy": fmsPolicyInput("new", true), "TagList": tag}
		}},
		{"PutPolicy updates and remediates", faultAtomic, true, "PutPolicy", func(policy map[string]any, _ string) map[string]any {
			policy["RemediationEnabled"], policy["PolicyName"] = true, "renamed"
			return map[string]any{"Policy": policy, "TagList": tag}
		}},
		{"DeletePolicy", faultAtomic, true, "DeletePolicy", func(policy map[string]any, _ string) map[string]any {
			return map[string]any{"PolicyId": policy["PolicyId"]}
		}},
		{"TagResource", faultAtomic, true, "TagResource", func(_ map[string]any, arn string) map[string]any {
			return map[string]any{"ResourceArn": arn, "TagList": tag}
		}},
		{"UntagResource", faultAtomic, true, "UntagResource", func(_ map[string]any, arn string) map[string]any {
			return map[string]any{"ResourceArn": arn, "TagKeys": []any{"team"}}
		}},
		{"GetAdminAccount", faultReported, true, "GetAdminAccount", func(map[string]any, string) map[string]any { return map[string]any{} }},
		{"GetPolicy", faultReported, true, "GetPolicy", func(policy map[string]any, _ string) map[string]any {
			return map[string]any{"PolicyId": policy["PolicyId"]}
		}},
		{"ListPolicies", faultReported, true, "ListPolicies", func(map[string]any, string) map[string]any { return map[string]any{} }},
		{"ListComplianceStatus", faultReported, true, "ListComplianceStatus", func(policy map[string]any, _ string) map[string]any {
			return map[string]any{"PolicyId": policy["PolicyId"]}
		}},
		{"GetComplianceDetail", faultReported, true, "GetComplianceDetail", func(policy map[string]any, _ string) map[string]any {
			return map[string]any{"PolicyId": policy["PolicyId"], "MemberAccount": fmsAccount}
		}},
		{"ListTagsForResource", faultReported, true, "ListTagsForResource", func(_ map[string]any, arn string) map[string]any { return map[string]any{"ResourceArn": arn} }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sweepFaultsMode(t, c.mode, func(t *testing.T, db *sql.DB) func(context.Context) error {
				env := newFMSOn(t, db)
				env.resources[fmsLoadBalancerType+"|us-east-1"] = []string{fmsALB, fmsALB2}
				var policy map[string]any
				var arn string
				if c.ready {
					env.ready()
					out := env.ok("PutPolicy", map[string]any{"Policy": fmsPolicyInput("edge", false), "TagList": []any{map[string]any{"Key": "team", "Value": "a"}}})
					policy, arn = out["Policy"].(map[string]any), out["PolicyArn"].(string)
				} else {
					env.orgCall("CreateOrganization", map[string]any{})
				}
				input := c.input(policy, arn)
				return func(context.Context) error {
					r := env.fms(c.op, input)
					switch {
					case r.status == 200:
						return nil
					case r.status == 500 && !strings.Contains(r.raw, errInjectedStorage.Error()):
						return fmt.Errorf("%s: %d %s", c.op, r.status, r.raw)
					}
					t.Fatalf("storage fault misreported by %s: %d %s", c.op, r.status, r.raw)
					return nil
				}
			})
		})
	}
}

func TestFMSPolicyNeedsAShieldSubscriptionThatExists(t *testing.T) {
	env := newFMS(t)
	env.orgCall("CreateOrganization", map[string]any{})
	env.ok("AssociateAdminAccount", map[string]any{"AdminAccount": fmsAccount})
	before := env.state()
	r := env.fms("PutPolicy", map[string]any{"Policy": fmsPolicyInput("edge", true)})
	expect(t, r, 400, "InvalidOperationException")
	if !strings.Contains(r.raw, "Shield Advanced subscription") || env.state() != before {
		t.Fatalf("policy without a subscription: %s", r.raw)
	}
}

func TestFMSTagResourceStopsAtTheCatalogTagLimit(t *testing.T) {
	env := newFMS(t)
	env.ready()
	arn := env.ok("PutPolicy", map[string]any{"Policy": fmsPolicyInput("edge", false), "TagList": []any{map[string]any{"Key": "first", "Value": "v"}}})["PolicyArn"].(string)
	many := []any{}
	for i := 0; i < maxTagsPerResource; i++ {
		many = append(many, map[string]any{"Key": fmt.Sprintf("t%d", i), "Value": "v"})
	}
	before := env.state()
	expect(t, env.fms("TagResource", map[string]any{"ResourceArn": arn, "TagList": many}), 400, "LimitExceededException")
	if env.state() != before {
		t.Fatal("a refused TagResource stored tags")
	}
	env.ok("TagResource", map[string]any{"ResourceArn": arn, "TagList": many[:maxTagsPerResource-1]})
	// An ARN that names a list, not a policy, is never served as a policy.
	apps := env.ok("PutAppsList", map[string]any{"AppsList": map[string]any{"ListName": "web", "AppsList": []any{map[string]any{"AppName": "https", "Protocol": "tcp", "Port": 443}}}})
	fake := strings.Replace(apps["AppsListArn"].(string), ":applications-list/", ":policy/", 1)
	expect(t, env.fms("ListTagsForResource", map[string]any{"ResourceArn": fake}), 400, "ResourceNotFoundException")
}

func TestFMSAFailingResourceStoreIsReportedAndNothingIsStored(t *testing.T) {
	env := newFMS(t)
	env.ready()
	policy := env.put(fmsPolicyInput("edge", false))
	env.engine.cfg.FirewallManagerResources = func(context.Context, *sql.Tx, string, string) ([]string, error) {
		return nil, fmt.Errorf("native store unavailable")
	}
	before := env.state()
	id := policy["PolicyId"]
	policy["RemediationEnabled"] = true
	for op, input := range map[string]map[string]any{"ListComplianceStatus": {"PolicyId": id}, "GetComplianceDetail": {"PolicyId": id, "MemberAccount": fmsAccount},
		"PutPolicy": {"Policy": policy}} {
		if r := env.fms(op, input); r.status != 500 || strings.Contains(r.raw, "native store") {
			t.Fatalf("%s with a failing store: %d %s", op, r.status, r.raw)
		}
	}
	if env.state() != before {
		t.Fatal("a failed remediation stored state")
	}
}

func TestFMSListsAndResourceSetsStopAtTheDocumentedQuotas(t *testing.T) {
	env := newFMS(t)
	apps := func(n int) map[string]any {
		list := []any{}
		for i := 0; i < n; i++ {
			list = append(list, map[string]any{"AppName": fmt.Sprintf("app%d", i), "Protocol": "tcp", "Port": 1000 + i})
		}
		return map[string]any{"AppsList": map[string]any{"ListName": fmt.Sprintf("apps%d", n), "AppsList": list}}
	}
	protocols := func(name string, values ...any) map[string]any {
		return map[string]any{"ProtocolsList": map[string]any{"ListName": name, "ProtocolsList": values}}
	}
	// 50 applications and 5 protocols fit in one list; one more does not.
	env.ok("PutAppsList", apps(50))
	env.ok("PutProtocolsList", protocols("five", "tcp", "udp", "icmp", "gre", "esp"))
	before := env.state()
	expect(t, env.fms("PutAppsList", apps(51)), 400, "LimitExceededException")
	expect(t, env.fms("PutProtocolsList", protocols("six", "tcp", "udp", "icmp", "gre", "esp", "ah")), 400, "LimitExceededException")
	if env.state() != before {
		t.Fatal("a list over its quota was stored")
	}
	// 10 lists of each kind and 20 resource sets per Region.
	for i := 1; i < 10; i++ {
		env.ok("PutAppsList", apps(i))
		env.ok("PutProtocolsList", protocols(fmt.Sprintf("p%d", i), "tcp"))
	}
	for i := 0; i < 20; i++ {
		env.ok("PutResourceSet", map[string]any{"ResourceSet": map[string]any{"Name": fmt.Sprintf("set%d", i), "ResourceTypeList": []any{"AWS::EC2::Instance"}}})
	}
	before = env.state()
	expect(t, env.fms("PutAppsList", apps(11)), 400, "LimitExceededException")
	expect(t, env.fms("PutProtocolsList", protocols("eleventh", "tcp")), 400, "LimitExceededException")
	expect(t, env.fms("PutResourceSet", map[string]any{"ResourceSet": map[string]any{"Name": "set20", "ResourceTypeList": []any{"AWS::EC2::Instance"}}}), 400, "LimitExceededException")
	if env.state() != before {
		t.Fatal("a resource over its quota was stored")
	}
	if r := env.in("ap-northeast-1", "PutAppsList", apps(1)); r.status != 200 {
		t.Fatalf("the quota is per Region: %s", r.raw)
	}
}
