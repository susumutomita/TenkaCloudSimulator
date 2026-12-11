package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func (h *harness) lmIn(region, op string, input any) reply {
	h.t.Helper()
	b := h.binding("license-manager")
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+"."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, b.signingName(), region)
	return h.do(req)
}

func (h *harness) lm(op string, input any) reply {
	h.t.Helper()
	return h.lmIn("us-east-1", op, input)
}

func lmHarness(t *testing.T) *harness {
	h := newHarness(t, licenseManager)
	// A clock with milliseconds proves timestamps keep their fraction.
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	return h
}

func lmCreate(t *testing.T, h *harness, input map[string]any) string {
	t.Helper()
	r := h.lm("CreateLicenseConfiguration", input)
	expect(t, r, 200, "")
	return str(r.body["LicenseConfigurationArn"])
}

func lmInstanceARN(region string, n int) string {
	return fmt.Sprintf("arn:aws:ec2:%s:000000000000:instance/i-%017x", region, n)
}

func lmImageARN(region string, n int) string {
	return fmt.Sprintf("arn:aws:ec2:%s::image/ami-%017x", region, n)
}

func lmAdd(configs ...string) []any {
	out := []any{}
	for _, c := range configs {
		out = append(out, map[string]any{"LicenseConfigurationArn": c})
	}
	return out
}

func (h *harness) lmAssociate(resource string, configs ...string) reply {
	h.t.Helper()
	return h.lm("UpdateLicenseSpecificationsForResource", map[string]any{"ResourceArn": resource, "AddLicenseSpecifications": lmAdd(configs...)})
}

func (h *harness) lmDisassociate(resource string, configs ...string) reply {
	h.t.Helper()
	return h.lm("UpdateLicenseSpecificationsForResource", map[string]any{"ResourceArn": resource, "RemoveLicenseSpecifications": lmAdd(configs...)})
}

// lmState captures every stored row the service owns.
func lmState(t *testing.T, h *harness) string {
	t.Helper()
	var out strings.Builder
	for _, query := range []string{
		"SELECT id||'|'||region||'|'||configuration||'|'||resource||'|'||resource_type||'|'||owner||'|'||scope||'|'||created_ms FROM aws_license_manager_associations ORDER BY id",
		"SELECT arn||'|'||document||'|'||tags||'|'||generation FROM aws_catalog_resources WHERE service='license-manager' ORDER BY seq",
	} {
		rows, err := h.db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			out.WriteString(line + "\n")
		}
		rows.Close()
	}
	return out.String()
}

func TestLicenseManagerAssociationsCountInstancesAndEnforceAHardLimit(t *testing.T) {
	h := lmHarness(t)
	config := lmCreate(t, h, map[string]any{"Name": "windows", "LicenseCountingType": "Instance", "LicenseCount": 2, "LicenseCountHardLimit": true})
	first, second, third, image := lmInstanceARN("us-east-1", 1), lmInstanceARN("us-east-1", 2), lmInstanceARN("us-east-1", 3), lmImageARN("us-east-1", 9)
	expect(t, h.lmAssociate(first, config), 200, "")
	scoped := h.lm("UpdateLicenseSpecificationsForResource", map[string]any{"ResourceArn": image,
		"AddLicenseSpecifications": []any{map[string]any{"LicenseConfigurationArn": config, "AmiAssociationScope": "cross-account"}}})
	expect(t, scoped, 200, "")
	if scoped.raw != "{}" {
		t.Fatalf("empty output expected: %s", scoped.raw)
	}
	got := h.lm("GetLicenseConfiguration", map[string]any{"LicenseConfigurationArn": config})
	expect(t, got, 200, "")
	if asText(got.body["ConsumedLicenses"]) != "1" {
		t.Fatalf("consumed %v", got.body)
	}
	wantConsumed := []any{map[string]any{"ResourceType": "EC2_INSTANCE", "ConsumedLicenses": json.Number("1")}}
	wantManaged := []any{map[string]any{"ResourceType": "EC2_AMI", "AssociationCount": json.Number("1")}, map[string]any{"ResourceType": "EC2_INSTANCE", "AssociationCount": json.Number("1")}}
	if !reflect.DeepEqual(got.body["ConsumedLicenseSummaryList"], wantConsumed) || !reflect.DeepEqual(got.body["ManagedResourceSummaryList"], wantManaged) {
		t.Fatalf("summaries %v", got.body)
	}
	listed := h.lm("ListLicenseConfigurations", map[string]any{})
	if item := listed.body["LicenseConfigurations"].([]any)[0].(map[string]any); asText(item["ConsumedLicenses"]) != "1" || !reflect.DeepEqual(item["ManagedResourceSummaryList"], wantManaged) {
		t.Fatalf("list %v", listed.body)
	}

	assoc := h.lm("ListAssociationsForLicenseConfiguration", map[string]any{"LicenseConfigurationArn": config})
	expect(t, assoc, 200, "")
	wantAssoc := []any{
		map[string]any{"ResourceArn": first, "ResourceType": "EC2_INSTANCE", "ResourceOwnerId": "000000000000", "AssociationTime": json.Number("1793966400.123")},
		map[string]any{"ResourceArn": image, "ResourceType": "EC2_AMI", "AmiAssociationScope": "cross-account", "AssociationTime": json.Number("1793966400.123")},
	}
	if !reflect.DeepEqual(assoc.body["LicenseConfigurationAssociations"], wantAssoc) || assoc.body["NextToken"] != nil {
		t.Fatalf("associations %s", assoc.raw)
	}
	usage := h.lm("ListUsageForLicenseConfiguration", map[string]any{"LicenseConfigurationArn": config})
	wantUsage := []any{map[string]any{"ResourceArn": first, "ResourceType": "EC2_INSTANCE", "ResourceOwnerId": "000000000000", "AssociationTime": json.Number("1793966400.123"), "ConsumedLicenses": json.Number("1")}}
	if !reflect.DeepEqual(usage.body["LicenseConfigurationUsageList"], wantUsage) {
		t.Fatalf("usage %s", usage.raw)
	}
	specs := h.lm("ListLicenseSpecificationsForResource", map[string]any{"ResourceArn": image})
	if !reflect.DeepEqual(specs.body["LicenseSpecifications"], []any{map[string]any{"LicenseConfigurationArn": config, "AmiAssociationScope": "cross-account"}}) {
		t.Fatalf("specifications %s", specs.raw)
	}
	if none := h.lm("ListLicenseSpecificationsForResource", map[string]any{"ResourceArn": third}); !reflect.DeepEqual(none.body["LicenseSpecifications"], []any{}) {
		t.Fatalf("unassociated resource %s", none.raw)
	}

	expect(t, h.lmAssociate(second, config), 200, "")
	before := lmState(t, h)
	expect(t, h.lmAssociate(third, config), 400, "LicenseUsageException")
	if lmState(t, h) != before {
		t.Fatal("a refused association changed state")
	}
	// An AMI consumes nothing, so it is accepted at the limit.
	expect(t, h.lmAssociate(lmImageARN("us-east-1", 10), config), 200, "")
	// A removal in the same request frees the license first.
	move := h.lm("UpdateLicenseSpecificationsForResource", map[string]any{"ResourceArn": second, "RemoveLicenseSpecifications": lmAdd(config)})
	expect(t, move, 200, "")
	expect(t, h.lmAssociate(third, config), 200, "")

	expect(t, h.lm("DeleteLicenseConfiguration", map[string]any{"LicenseConfigurationArn": config}), 400, "InvalidParameterValueException")
	for _, resource := range []string{first, third, image, lmImageARN("us-east-1", 10)} {
		expect(t, h.lmDisassociate(resource, config), 200, "")
	}
	if got := h.lm("GetLicenseConfiguration", map[string]any{"LicenseConfigurationArn": config}); asText(got.body["ConsumedLicenses"]) != "0" || !reflect.DeepEqual(got.body["ManagedResourceSummaryList"], []any{}) {
		t.Fatalf("after disassociation %v", got.body)
	}
	expect(t, h.lm("DeleteLicenseConfiguration", map[string]any{"LicenseConfigurationArn": config}), 200, "")
}

func TestLicenseManagerSoftLimitAllowsConsumptionAboveTheCount(t *testing.T) {
	h := lmHarness(t)
	soft := lmCreate(t, h, map[string]any{"Name": "soft", "LicenseCountingType": "Instance", "LicenseCount": 1})
	hardWithoutCount := lmCreate(t, h, map[string]any{"Name": "uncounted", "LicenseCountingType": "Instance", "LicenseCountHardLimit": true})
	for i := 1; i <= 3; i++ {
		expect(t, h.lmAssociate(lmInstanceARN("us-east-1", i), soft, hardWithoutCount), 200, "")
	}
	if got := h.lm("GetLicenseConfiguration", map[string]any{"LicenseConfigurationArn": soft}); asText(got.body["ConsumedLicenses"]) != "3" || asText(got.body["LicenseCount"]) != "1" {
		t.Fatalf("soft limit %v", got.body)
	}
	// Lowering an enforced count below current use is accepted and only
	// blocks the next instance.
	hard := lmCreate(t, h, map[string]any{"Name": "hard", "LicenseCountingType": "Instance", "LicenseCount": 5, "LicenseCountHardLimit": true})
	expect(t, h.lmAssociate(lmInstanceARN("us-east-1", 1), hard), 200, "")
	expect(t, h.lmAssociate(lmInstanceARN("us-east-1", 2), hard), 200, "")
	expect(t, h.lm("UpdateLicenseConfiguration", map[string]any{"LicenseConfigurationArn": hard, "LicenseCount": 1}), 200, "")
	expect(t, h.lmAssociate(lmInstanceARN("us-east-1", 3), hard), 400, "LicenseUsageException")
	// Turning the hard limit off lets the instance in.
	expect(t, h.lm("UpdateLicenseConfiguration", map[string]any{"LicenseConfigurationArn": hard, "LicenseCountHardLimit": false}), 200, "")
	expect(t, h.lmAssociate(lmInstanceARN("us-east-1", 3), hard), 200, "")
}

func TestLicenseManagerRefusedAssociationsChangeNothing(t *testing.T) {
	h := lmHarness(t)
	instance := lmCreate(t, h, map[string]any{"Name": "instances", "LicenseCountingType": "Instance"})
	vcpu := lmCreate(t, h, map[string]any{"Name": "vcpu", "LicenseCountingType": "vCPU"})
	ruled := lmCreate(t, h, map[string]any{"Name": "ruled", "LicenseCountingType": "Instance", "LicenseRules": []any{"#allowedTenancy=EC2-Default"}})
	disabled := lmCreate(t, h, map[string]any{"Name": "disabled", "LicenseCountingType": "Instance"})
	expect(t, h.lm("UpdateLicenseConfiguration", map[string]any{"LicenseConfigurationArn": disabled, "LicenseConfigurationStatus": "DISABLED"}), 200, "")
	vm := lmInstanceARN("us-east-1", 1)
	expect(t, h.lmAssociate(vm, instance), 200, "")
	missing := "arn:aws:license-manager:us-east-1:000000000000:license-configuration:lic-" + strings.Repeat("0", 32)
	foreign := strings.Replace(instance, "us-east-1", "ap-northeast-1", 1)
	cases := map[string]map[string]any{
		"host":                 {"ResourceArn": "arn:aws:ec2:us-east-1:000000000000:dedicated-host/h-0123456789abcdef0", "AddLicenseSpecifications": lmAdd(instance)},
		"rds":                  {"ResourceArn": "arn:aws:rds:us-east-1:000000000000:db:orders", "AddLicenseSpecifications": lmAdd(instance)},
		"other account":        {"ResourceArn": "arn:aws:ec2:us-east-1:111111111111:instance/i-0123456789abcdef0", "AddLicenseSpecifications": lmAdd(instance)},
		"other Region":         {"ResourceArn": lmInstanceARN("ap-northeast-1", 2), "AddLicenseSpecifications": lmAdd(instance)},
		"image other Region":   {"ResourceArn": lmImageARN("ap-northeast-1", 2), "AddLicenseSpecifications": lmAdd(instance)},
		"short instance id":    {"ResourceArn": "arn:aws:ec2:us-east-1:000000000000:instance/i-0123", "AddLicenseSpecifications": lmAdd(instance)},
		"vCPU counting":        {"ResourceArn": lmInstanceARN("us-east-1", 2), "AddLicenseSpecifications": lmAdd(vcpu)},
		"license rules":        {"ResourceArn": lmInstanceARN("us-east-1", 2), "AddLicenseSpecifications": lmAdd(ruled)},
		"deactivated":          {"ResourceArn": lmImageARN("us-east-1", 2), "AddLicenseSpecifications": lmAdd(disabled)},
		"missing":              {"ResourceArn": lmInstanceARN("us-east-1", 2), "AddLicenseSpecifications": lmAdd(missing)},
		"configuration Region": {"ResourceArn": lmInstanceARN("us-east-1", 2), "AddLicenseSpecifications": lmAdd(foreign)},
		"configuration name":   {"ResourceArn": lmInstanceARN("us-east-1", 2), "AddLicenseSpecifications": lmAdd("instances")},
		"already associated":   {"ResourceArn": vm, "AddLicenseSpecifications": lmAdd(instance)},
		"not associated":       {"ResourceArn": lmInstanceARN("us-east-1", 2), "RemoveLicenseSpecifications": lmAdd(instance)},
		"repeated":             {"ResourceArn": lmImageARN("us-east-1", 2), "AddLicenseSpecifications": lmAdd(instance, instance)},
		"add and remove":       {"ResourceArn": vm, "AddLicenseSpecifications": lmAdd(instance), "RemoveLicenseSpecifications": lmAdd(instance)},
		"empty":                {"ResourceArn": vm},
		"empty lists":          {"ResourceArn": vm, "AddLicenseSpecifications": []any{}, "RemoveLicenseSpecifications": []any{}},
		"instance scope":       {"ResourceArn": lmInstanceARN("us-east-1", 2), "AddLicenseSpecifications": []any{map[string]any{"LicenseConfigurationArn": instance, "AmiAssociationScope": "cross-account"}}},
		"unknown scope":        {"ResourceArn": lmImageARN("us-east-1", 2), "AddLicenseSpecifications": []any{map[string]any{"LicenseConfigurationArn": instance, "AmiAssociationScope": "same-account"}}},
		"remove scope":         {"ResourceArn": vm, "RemoveLicenseSpecifications": []any{map[string]any{"LicenseConfigurationArn": instance, "AmiAssociationScope": "cross-account"}}},
		// The removal is valid; the failing addition rolls it back.
		"partial": {"ResourceArn": vm, "RemoveLicenseSpecifications": lmAdd(instance), "AddLicenseSpecifications": lmAdd(vcpu)},
	}
	before := lmState(t, h)
	for name, input := range cases {
		r := h.lm("UpdateLicenseSpecificationsForResource", input)
		if r.status != 400 || r.code() != "InvalidParameterValueException" {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
		if lmState(t, h) != before {
			t.Fatalf("%s changed state", name)
		}
	}
}

func TestLicenseManagerAllowsTenConfigurationsPerResource(t *testing.T) {
	h := lmHarness(t)
	var configs []string
	for i := 0; i < 11; i++ {
		configs = append(configs, lmCreate(t, h, map[string]any{"Name": fmt.Sprint("c", i), "LicenseCountingType": "Instance"}))
	}
	vm := lmInstanceARN("us-east-1", 1)
	expect(t, h.lmAssociate(vm, configs[:9]...), 200, "")
	before := lmState(t, h)
	expect(t, h.lmAssociate(vm, configs[9:]...), 400, "InvalidParameterValueException")
	if lmState(t, h) != before {
		t.Fatal("an association over the per-resource quota changed state")
	}
	expect(t, h.lmAssociate(vm, configs[9]), 200, "")
	if got := h.lm("ListLicenseSpecificationsForResource", map[string]any{"ResourceArn": vm}); len(got.body["LicenseSpecifications"].([]any)) != 10 {
		t.Fatal(got.raw)
	}
}

func TestLicenseManagerUpdatesProtectAssociatedInstances(t *testing.T) {
	h := lmHarness(t)
	config := lmCreate(t, h, map[string]any{"Name": "instances", "LicenseCountingType": "Instance"})
	images := lmCreate(t, h, map[string]any{"Name": "images", "LicenseCountingType": "Instance"})
	expect(t, h.lmAssociate(lmInstanceARN("us-east-1", 1), config), 200, "")
	expect(t, h.lmAssociate(lmImageARN("us-east-1", 1), images), 200, "")
	before := lmState(t, h)
	expect(t, h.lm("UpdateLicenseConfiguration", map[string]any{"LicenseConfigurationArn": config, "LicenseConfigurationStatus": "DISABLED"}), 400, "InvalidParameterValueException")
	expect(t, h.lm("UpdateLicenseConfiguration", map[string]any{"LicenseConfigurationArn": config, "LicenseRules": []any{"#licenseAffinityToHost=30"}}), 400, "InvalidParameterValueException")
	if lmState(t, h) != before {
		t.Fatal("a refused update changed state")
	}
	// Only instances block deactivation; an AMI association remains.
	expect(t, h.lm("UpdateLicenseConfiguration", map[string]any{"LicenseConfigurationArn": images, "LicenseConfigurationStatus": "DISABLED"}), 200, "")
	expect(t, h.lm("UpdateLicenseConfiguration", map[string]any{"LicenseConfigurationArn": images, "Description": "still disabled"}), 200, "")
	expect(t, h.lm("UpdateLicenseConfiguration", map[string]any{"LicenseConfigurationArn": config, "Description": "renamed"}), 200, "")
	expect(t, h.lmDisassociate(lmImageARN("us-east-1", 1), images), 200, "")
	expect(t, h.lmDisassociate(lmInstanceARN("us-east-1", 1), config), 200, "")
	expect(t, h.lm("UpdateLicenseConfiguration", map[string]any{"LicenseConfigurationArn": config, "LicenseConfigurationStatus": "DISABLED"}), 200, "")
}

func TestLicenseManagerConfigurationsAreNamedByTheirARNOnly(t *testing.T) {
	h := lmHarness(t)
	config := lmCreate(t, h, map[string]any{"Name": "named", "LicenseCountingType": "Instance"})
	id := config[strings.LastIndex(config, ":")+1:]
	// A second configuration named with the first one's ARN is never matched by it.
	decoy := lmCreate(t, h, map[string]any{"Name": config, "LicenseCountingType": "Instance"})
	for _, identifier := range []string{"named", id} {
		expect(t, h.lm("GetLicenseConfiguration", map[string]any{"LicenseConfigurationArn": identifier}), 400, "InvalidParameterValueException")
		expect(t, h.lm("DeleteLicenseConfiguration", map[string]any{"LicenseConfigurationArn": identifier}), 400, "InvalidParameterValueException")
		expect(t, h.lm("ListLicenseConfigurations", map[string]any{"LicenseConfigurationArns": []any{identifier}}), 400, "InvalidParameterValueException")
	}
	got := h.lm("ListLicenseConfigurations", map[string]any{"LicenseConfigurationArns": []any{config}})
	if items := got.body["LicenseConfigurations"].([]any); len(items) != 1 || items[0].(map[string]any)["LicenseConfigurationArn"] != config {
		t.Fatalf("list by ARN %s", got.raw)
	}
	if got := h.lm("GetLicenseConfiguration", map[string]any{"LicenseConfigurationArn": config}); got.body["Name"] != "named" {
		t.Fatalf("get by ARN %s", got.raw)
	}
	if got := h.lm("GetLicenseConfiguration", map[string]any{"LicenseConfigurationArn": decoy}); got.body["Name"] != config {
		t.Fatalf("decoy %s", got.raw)
	}
}

func TestLicenseManagerQuotaIsTwentyFiveConfigurationsPerRegion(t *testing.T) {
	h := lmHarness(t)
	for i := 0; i < 25; i++ {
		lmCreate(t, h, map[string]any{"Name": fmt.Sprint("c", i), "LicenseCountingType": "Core"})
	}
	expect(t, h.lm("CreateLicenseConfiguration", map[string]any{"Name": "over", "LicenseCountingType": "Core"}), 400, "ResourceLimitExceededException")
	expect(t, h.lmIn("ap-northeast-1", "CreateLicenseConfiguration", map[string]any{"Name": "other", "LicenseCountingType": "Core"}), 200, "")
}

func TestLicenseManagerAuthorizesEachLicenseConfiguration(t *testing.T) {
	h := lmHarness(t)
	first := lmCreate(t, h, map[string]any{"Name": "first", "LicenseCountingType": "Instance"})
	second := lmCreate(t, h, map[string]any{"Name": "second", "LicenseCountingType": "Instance"})
	vm := lmInstanceARN("us-east-1", 1)
	expect(t, h.lmAssociate(vm, first), 200, "")
	before := lmState(t, h)
	h.policy.deny["license-manager:UpdateLicenseSpecificationsForResource "+second] = true
	h.policy.calls = nil
	expect(t, h.lm("UpdateLicenseSpecificationsForResource", map[string]any{"ResourceArn": vm, "RemoveLicenseSpecifications": lmAdd(first), "AddLicenseSpecifications": lmAdd(second)}), 400, "AccessDeniedException")
	want := []string{"simulator-admin license-manager:UpdateLicenseSpecificationsForResource " + first, "simulator-admin license-manager:UpdateLicenseSpecificationsForResource " + second}
	if !reflect.DeepEqual(h.policy.calls, want) {
		t.Fatalf("authorization calls %v", h.policy.calls)
	}
	if lmState(t, h) != before {
		t.Fatal("a denied update changed state")
	}
	h.policy.calls = nil
	for _, op := range []string{"ListAssociationsForLicenseConfiguration", "ListUsageForLicenseConfiguration"} {
		expect(t, h.lm(op, map[string]any{"LicenseConfigurationArn": first}), 200, "")
	}
	expect(t, h.lm("ListLicenseSpecificationsForResource", map[string]any{"ResourceArn": vm}), 200, "")
	want = []string{
		"simulator-admin license-manager:ListAssociationsForLicenseConfiguration " + first,
		"simulator-admin license-manager:ListUsageForLicenseConfiguration " + first,
		"simulator-admin license-manager:ListLicenseSpecificationsForResource *",
	}
	if !reflect.DeepEqual(h.policy.calls, want) {
		t.Fatalf("list authorization calls %v", h.policy.calls)
	}
	// A denied caller learns nothing about a configuration that is missing.
	h.policy.deny["license-manager:ListAssociationsForLicenseConfiguration"] = true
	missing := "arn:aws:license-manager:us-east-1:000000000000:license-configuration:lic-" + strings.Repeat("0", 32)
	expect(t, h.lm("ListAssociationsForLicenseConfiguration", map[string]any{"LicenseConfigurationArn": missing}), 400, "AccessDeniedException")
	h.policy.deny["license-manager:ListLicenseSpecificationsForResource"] = true
	expect(t, h.lm("ListLicenseSpecificationsForResource", map[string]any{"ResourceArn": vm}), 400, "AccessDeniedException")
	h.policy.deny["license-manager:GetLicenseConfiguration"] = true
	expect(t, h.lm("GetLicenseConfiguration", map[string]any{"LicenseConfigurationArn": first}), 400, "AccessDeniedException")

	// An implicit denial is refused the same way.
	cfg := h.engine.cfg
	cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		if action == "license-manager:UpdateLicenseSpecificationsForResource" && resource == second {
			return "implicitDeny", nil
		}
		return "allowed", nil
	}
	engine, err := New(h.db, cfg, []*Service{licenseManager})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	expect(t, h.lmAssociate(vm, second), 400, "AccessDeniedException")
	expect(t, h.lmAssociate(lmImageARN("us-east-1", 1), first), 200, "")
}

func TestLicenseManagerCreateAndListAreAuthorizedOnTheWildcard(t *testing.T) {
	h := lmHarness(t)
	h.policy.calls = nil
	lmCreate(t, h, map[string]any{"Name": "wildcard", "LicenseCountingType": "Instance"})
	expect(t, h.lm("ListLicenseConfigurations", map[string]any{}), 200, "")
	want := []string{"simulator-admin license-manager:CreateLicenseConfiguration *", "simulator-admin license-manager:ListLicenseConfigurations *"}
	if !reflect.DeepEqual(h.policy.calls, want) {
		t.Fatalf("authorization calls %v", h.policy.calls)
	}
	h.policy.deny["license-manager:CreateLicenseConfiguration *"] = true
	before := lmState(t, h)
	expect(t, h.lm("CreateLicenseConfiguration", map[string]any{"Name": "denied", "LicenseCountingType": "Instance"}), 400, "AccessDeniedException")
	if lmState(t, h) != before {
		t.Fatal("a denied create stored a configuration")
	}
}

func TestLicenseManagerAssociationListsPage(t *testing.T) {
	h := lmHarness(t)
	config := lmCreate(t, h, map[string]any{"Name": "paged", "LicenseCountingType": "Instance"})
	other := lmCreate(t, h, map[string]any{"Name": "other", "LicenseCountingType": "Instance"})
	var resources []string
	for i := 1; i <= 3; i++ {
		resources = append(resources, lmInstanceARN("us-east-1", i))
		expect(t, h.lmAssociate(resources[i-1], config, other), 200, "")
	}
	for _, op := range []string{"ListAssociationsForLicenseConfiguration", "ListUsageForLicenseConfiguration"} {
		member := map[string]string{"ListAssociationsForLicenseConfiguration": "LicenseConfigurationAssociations", "ListUsageForLicenseConfiguration": "LicenseConfigurationUsageList"}[op]
		var seen []string
		input := map[string]any{"LicenseConfigurationArn": config, "MaxResults": 2}
		for page := 0; ; page++ {
			r := h.lm(op, input)
			expect(t, r, 200, "")
			for _, item := range r.body[member].([]any) {
				seen = append(seen, item.(map[string]any)["ResourceArn"].(string))
			}
			token, more := r.body["NextToken"].(string)
			if !more {
				break
			}
			if page > 3 {
				t.Fatal("paging did not end")
			}
			input["NextToken"] = token
			// A token is bound to its operation and request.
			expect(t, h.lm(op, map[string]any{"LicenseConfigurationArn": other, "NextToken": token}), 400, "InvalidParameterValueException")
			expect(t, h.lm("ListLicenseSpecificationsForResource", map[string]any{"ResourceArn": resources[0], "NextToken": token}), 400, "InvalidParameterValueException")
		}
		if !reflect.DeepEqual(seen, resources) {
			t.Fatalf("%s pages %v", op, seen)
		}
		expect(t, h.lm(op, map[string]any{"LicenseConfigurationArn": config, "MaxResults": 0}), 400, "InvalidParameterValueException")
		expect(t, h.lm(op, map[string]any{"LicenseConfigurationArn": config, "NextToken": "garbage"}), 400, "InvalidParameterValueException")
	}
	first := h.lm("ListLicenseSpecificationsForResource", map[string]any{"ResourceArn": resources[0], "MaxResults": 1})
	token, _ := first.body["NextToken"].(string)
	second := h.lm("ListLicenseSpecificationsForResource", map[string]any{"ResourceArn": resources[0], "MaxResults": 1, "NextToken": token})
	if token == "" || second.body["NextToken"] != nil || first.body["LicenseSpecifications"].([]any)[0].(map[string]any)["LicenseConfigurationArn"] != config || second.body["LicenseSpecifications"].([]any)[0].(map[string]any)["LicenseConfigurationArn"] != other {
		t.Fatalf("specification pages %s %s", first.raw, second.raw)
	}
}

func TestLicenseManagerUsageFilters(t *testing.T) {
	h := lmHarness(t)
	config := lmCreate(t, h, map[string]any{"Name": "filtered", "LicenseCountingType": "Instance"})
	a, b := lmInstanceARN("us-east-1", 1), lmInstanceARN("us-east-1", 2)
	expect(t, h.lmAssociate(a, config), 200, "")
	expect(t, h.lmAssociate(b, config), 200, "")
	expect(t, h.lmAssociate(lmImageARN("us-east-1", 1), config), 200, "")
	count := func(filters ...any) int {
		t.Helper()
		input := map[string]any{"LicenseConfigurationArn": config}
		if len(filters) > 0 {
			input["Filters"] = filters
		}
		r := h.lm("ListUsageForLicenseConfiguration", input)
		expect(t, r, 200, "")
		return len(r.body["LicenseConfigurationUsageList"].([]any))
	}
	filter := func(name, value string) any { return map[string]any{"Name": name, "Values": []any{value}} }
	if n := count(); n != 2 {
		t.Fatalf("unfiltered usage %d", n)
	}
	if n := count(filter("resourceArn", b)); n != 1 {
		t.Fatalf("resourceArn %d", n)
	}
	if n := count(filter("resourceType", "EC2_AMI")); n != 0 {
		t.Fatalf("resourceType %d", n)
	}
	if n := count(filter("resourceType", "EC2_INSTANCE"), filter("resourceAccount", "000000000000")); n != 2 {
		t.Fatalf("combined %d", n)
	}
	if n := count(filter("resourceAccount", "111111111111")); n != 0 {
		t.Fatalf("resourceAccount %d", n)
	}
	expect(t, h.lm("ListUsageForLicenseConfiguration", map[string]any{"LicenseConfigurationArn": config, "Filters": []any{map[string]any{"Name": "resourceArn", "Values": []any{a, b}}}}), 400, "FilterLimitExceededException")
	expect(t, h.lm("ListUsageForLicenseConfiguration", map[string]any{"LicenseConfigurationArn": config, "Filters": []any{filter("resourceArn", a), filter("resourceArn", b)}}), 400, "FilterLimitExceededException")
	expect(t, h.lm("ListUsageForLicenseConfiguration", map[string]any{"LicenseConfigurationArn": config, "Filters": []any{filter("status", "running")}}), 400, "InvalidParameterValueException")
}

func TestLicenseManagerAssociationsSurviveARestartAndStayInTheirRegion(t *testing.T) {
	h := lmHarness(t)
	config := lmCreate(t, h, map[string]any{"Name": "durable", "LicenseCountingType": "Instance", "LicenseCount": 1, "LicenseCountHardLimit": true})
	tokyo := lmIn(t, h, "ap-northeast-1")
	vm := lmInstanceARN("us-east-1", 1)
	expect(t, h.lmAssociate(vm, config), 200, "")
	engine, err := New(h.db, h.engine.cfg, []*Service{licenseManager})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	if got := h.lm("GetLicenseConfiguration", map[string]any{"LicenseConfigurationArn": config}); asText(got.body["ConsumedLicenses"]) != "1" {
		t.Fatalf("after restart %s", got.raw)
	}
	expect(t, h.lmAssociate(lmInstanceARN("us-east-1", 2), config), 400, "LicenseUsageException")
	// The Tokyo configuration and resource names are invisible from us-east-1 and back.
	expect(t, h.lmIn("ap-northeast-1", "GetLicenseConfiguration", map[string]any{"LicenseConfigurationArn": config}), 400, "InvalidParameterValueException")
	expect(t, h.lmIn("ap-northeast-1", "ListAssociationsForLicenseConfiguration", map[string]any{"LicenseConfigurationArn": config}), 400, "InvalidParameterValueException")
	if got := h.lmIn("ap-northeast-1", "ListLicenseSpecificationsForResource", map[string]any{"ResourceArn": vm}); len(got.body["LicenseSpecifications"].([]any)) != 0 {
		t.Fatalf("specifications leaked across Regions %s", got.raw)
	}
	tokyoVM := lmInstanceARN("ap-northeast-1", 1)
	expect(t, h.lmIn("ap-northeast-1", "UpdateLicenseSpecificationsForResource", map[string]any{"ResourceArn": tokyoVM, "AddLicenseSpecifications": lmAdd(tokyo)}), 200, "")
	expect(t, h.lmIn("ap-northeast-1", "UpdateLicenseSpecificationsForResource", map[string]any{"ResourceArn": tokyoVM, "AddLicenseSpecifications": lmAdd(config)}), 400, "InvalidParameterValueException")
	expect(t, h.lm("ListAssociationsForLicenseConfiguration", map[string]any{"LicenseConfigurationArn": tokyo}), 400, "InvalidParameterValueException")
}

func lmIn(t *testing.T, h *harness, region string) string {
	t.Helper()
	r := h.lmIn(region, "CreateLicenseConfiguration", map[string]any{"Name": "regional", "LicenseCountingType": "Instance"})
	expect(t, r, 200, "")
	return str(r.body["LicenseConfigurationArn"])
}

// A database written before associations existed has configurations whose
// stored documents carry the old fixed consumption members and no
// association table; both load and the derived members replace the old ones.
func TestLicenseManagerReadsConfigurationsStoredByThePreviousRelease(t *testing.T) {
	h := lmHarness(t)
	config := lmCreate(t, h, map[string]any{"Name": "legacy", "LicenseCountingType": "Instance"})
	if _, err := h.db.Exec("DROP TABLE aws_license_manager_associations"); err != nil {
		t.Fatal(err)
	}
	// The previous release stored these generated members in the document.
	if _, err := h.db.Exec(`UPDATE aws_catalog_resources SET document=json_set(document,'$.ConsumedLicenses',0,'$.ConsumedLicenseSummaryList',json('[]'),'$.ManagedResourceSummaryList',json('[]')) WHERE arn=?`, config); err != nil {
		t.Fatal(err)
	}
	engine, err := New(h.db, h.engine.cfg, []*Service{licenseManager})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	expect(t, h.lmAssociate(lmInstanceARN("us-east-1", 1), config), 200, "")
	if got := h.lm("GetLicenseConfiguration", map[string]any{"LicenseConfigurationArn": config}); asText(got.body["ConsumedLicenses"]) != "1" {
		t.Fatalf("legacy configuration %s", got.raw)
	}
}

func TestLicenseManagerUnboundOperationsAnswer501(t *testing.T) {
	h := lmHarness(t)
	for _, op := range []string{"ListFailuresForLicenseConfigurationOperations", "GetServiceSettings", "CreateLicense", "ListResourceInventory", "CreateGrant"} {
		expect(t, h.lm(op, map[string]any{}), 501, "UnknownOperationException")
	}
}

func TestLicenseManagerConcurrentAssociationsRespectTheHardLimit(t *testing.T) {
	h := lmHarness(t)
	config := lmCreate(t, h, map[string]any{"Name": "contended", "LicenseCountingType": "Instance", "LicenseCount": 5, "LicenseCountHardLimit": true})
	var wg sync.WaitGroup
	var mu sync.Mutex
	statuses := map[string]int{}
	for i := 1; i <= 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := h.lmAssociate(lmInstanceARN("us-east-1", i), config)
			mu.Lock()
			statuses[fmt.Sprint(r.status, r.code())]++
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	if statuses["200"] != 5 || statuses["400LicenseUsageException"] != 15 {
		t.Fatalf("statuses %v", statuses)
	}
	if got := h.lm("GetLicenseConfiguration", map[string]any{"LicenseConfigurationArn": config}); asText(got.body["ConsumedLicenses"]) != "5" {
		t.Fatal(got.raw)
	}
}

// The foreign key is a second guard: a configuration with associations cannot
// be removed even by a delete that skips the in-use check.
func TestLicenseManagerAssociationsKeepTheirConfiguration(t *testing.T) {
	h := lmHarness(t)
	config := lmCreate(t, h, map[string]any{"Name": "kept", "LicenseCountingType": "Instance"})
	expect(t, h.lmAssociate(lmInstanceARN("us-east-1", 1), config), 200, "")
	if _, err := h.db.Exec("DELETE FROM aws_catalog_resources WHERE arn=?", config); err == nil {
		t.Fatal("a configuration with associations was deleted")
	}
	if _, err := h.db.Exec("INSERT INTO aws_license_manager_associations(region,configuration,resource,resource_type,owner,scope,created_ms) VALUES('us-east-1','arn:none','r','EC2_HOST','','',0)"); err == nil {
		t.Fatal("an association of an unsupported type or missing configuration was stored")
	}
}

func TestLicenseManagerAssociationUpdatesAreAtomicUnderStorageFaults(t *testing.T) {
	setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
		e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
			Authorize: (&policy{deny: map[string]bool{}}).authorize, Now: func() time.Time { return time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC) }}, []*Service{licenseManager})
		if err != nil {
			t.Fatal(err)
		}
		call := func(ctx context.Context, op string, input map[string]any) (map[string]any, error) {
			data, _ := json.Marshal(input)
			req := httptest.NewRequest("POST", "/", bytes.NewReader(data)).WithContext(ctx)
			req.Header.Set("X-Amz-Target", "AWSLicenseManager."+op)
			req.Header.Set("Content-Type", "application/x-amz-json-1.1")
			sign(req, "license-manager", "us-east-1")
			recorder := httptest.NewRecorder()
			e.ServeHTTP(recorder, req)
			var out map[string]any
			_ = json.Unmarshal(recorder.Body.Bytes(), &out)
			if recorder.Code != 200 {
				return nil, fmt.Errorf("%s status %d: %s", op, recorder.Code, recorder.Body.String())
			}
			return out, nil
		}
		var configs []string
		for _, name := range []string{"old", "new"} {
			out, err := call(context.Background(), "CreateLicenseConfiguration", map[string]any{"Name": name, "LicenseCountingType": "Instance", "LicenseCount": 1, "LicenseCountHardLimit": true})
			if err != nil {
				t.Fatal(err)
			}
			configs = append(configs, out["LicenseConfigurationArn"].(string))
		}
		vm := lmInstanceARN("us-east-1", 1)
		if _, err := call(context.Background(), "UpdateLicenseSpecificationsForResource", map[string]any{"ResourceArn": vm, "AddLicenseSpecifications": lmAdd(configs[0])}); err != nil {
			t.Fatal(err)
		}
		return func(ctx context.Context) error {
			_, err := call(ctx, "UpdateLicenseSpecificationsForResource", map[string]any{"ResourceArn": vm, "RemoveLicenseSpecifications": lmAdd(configs[0]), "AddLicenseSpecifications": lmAdd(configs[1])})
			return err
		}
	}
	t.Run("all writes survive failure", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
	t.Run("explicit retry", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setup) })
}

func TestLicenseManagerStoresAtMostTenThousandAssociationsPerRegion(t *testing.T) {
	h := lmHarness(t)
	config := lmCreate(t, h, map[string]any{"Name": "bounded", "LicenseCountingType": "Instance"})
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= lmRegionAssociations; n++ {
		if _, err := tx.Exec("INSERT INTO aws_license_manager_associations(region,configuration,resource,resource_type,owner,scope,created_ms) VALUES('us-east-1',?,?,'EC2_AMI','','',0)", config, lmImageARN("us-east-1", n)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	before := lmState(t, h)
	expect(t, h.lmAssociate(lmInstanceARN("us-east-1", 1), config), 400, "InvalidParameterValueException")
	if lmState(t, h) != before {
		t.Fatal("an association over the Region bound was stored")
	}
	// The bound is per Region and a removal makes room again.
	tokyo := lmIn(t, h, "ap-northeast-1")
	expect(t, h.lmIn("ap-northeast-1", "UpdateLicenseSpecificationsForResource", map[string]any{"ResourceArn": lmInstanceARN("ap-northeast-1", 1), "AddLicenseSpecifications": lmAdd(tokyo)}), 200, "")
	expect(t, h.lmDisassociate(lmImageARN("us-east-1", 1), config), 200, "")
	expect(t, h.lmAssociate(lmInstanceARN("us-east-1", 1), config), 200, "")
}

// Damaged association storage is reported as an internal error and never
// changes the configuration or the remaining rows.
func TestLicenseManagerDamagedAssociationStorageFailsWithoutChanges(t *testing.T) {
	h := lmHarness(t)
	config := lmCreate(t, h, map[string]any{"Name": "damaged", "LicenseCountingType": "Instance"})
	vm := lmInstanceARN("us-east-1", 1)
	expect(t, h.lmAssociate(vm, config), 200, "")
	if _, err := h.db.Exec("UPDATE aws_license_manager_associations SET created_ms='not a time'"); err != nil {
		t.Fatal(err)
	}
	before := lmState(t, h)
	expect(t, h.lm("ListAssociationsForLicenseConfiguration", map[string]any{"LicenseConfigurationArn": config}), 500, "")
	expect(t, h.lm("ListLicenseSpecificationsForResource", map[string]any{"ResourceArn": vm}), 500, "")
	if lmState(t, h) != before {
		t.Fatal("a failed read changed state")
	}
	if _, err := h.db.Exec("PRAGMA foreign_keys=OFF; DROP TABLE aws_license_manager_associations; PRAGMA foreign_keys=ON"); err != nil {
		t.Fatal(err)
	}
	configuration := func() string {
		var doc string
		if err := h.db.QueryRow("SELECT document||generation FROM aws_catalog_resources WHERE arn=?", config).Scan(&doc); err != nil {
			t.Fatal(err)
		}
		return doc
	}
	stored := configuration()
	expect(t, h.lm("GetLicenseConfiguration", map[string]any{"LicenseConfigurationArn": config}), 500, "")
	expect(t, h.lm("ListLicenseConfigurations", map[string]any{}), 500, "")
	expect(t, h.lm("ListUsageForLicenseConfiguration", map[string]any{"LicenseConfigurationArn": config}), 500, "ServerInternalException")
	expect(t, h.lm("UpdateLicenseConfiguration", map[string]any{"LicenseConfigurationArn": config, "Description": "changed"}), 500, "")
	expect(t, h.lm("DeleteLicenseConfiguration", map[string]any{"LicenseConfigurationArn": config}), 500, "")
	if configuration() != stored {
		t.Fatal("a failed request changed the configuration")
	}
}

// The served API reference lists the statuses the wire answers: client errors,
// AccessDeniedException included, are HTTP 400 and storage failures HTTP 500.
func TestLicenseManagerServedReferenceMatchesTheWireStatuses(t *testing.T) {
	h := lmHarness(t)
	doc := h.engine.OpenAPI()["license-manager"]
	responses := doc["paths"].(map[string]any)["/"].(map[string]any)["post"].(map[string]any)["responses"].(map[string]any)
	if _, ok := responses["403"]; ok {
		t.Fatalf("the reference still lists 403: %v", responses)
	}
	for _, status := range []string{"200", "400", "500", "501"} {
		if _, ok := responses[status]; !ok {
			t.Fatalf("the reference omits %s: %v", status, responses)
		}
	}
	if !strings.Contains(responses["400"].(map[string]any)["description"].(string), "AccessDeniedException") || !strings.Contains(responses["500"].(map[string]any)["description"].(string), "ServerInternalException") {
		t.Fatalf("descriptions %v", responses)
	}
	h.policy.deny["license-manager:ListLicenseConfigurations"] = true
	expect(t, h.lm("ListLicenseConfigurations", map[string]any{}), 400, "AccessDeniedException")
	if _, err := h.db.Exec("PRAGMA foreign_keys=OFF; DROP TABLE aws_license_manager_associations; PRAGMA foreign_keys=ON"); err != nil {
		t.Fatal(err)
	}
	expect(t, h.lm("ListLicenseSpecificationsForResource", map[string]any{"ResourceArn": lmInstanceARN("us-east-1", 1)}), 500, "ServerInternalException")
}

func TestLicenseManagerCreateWithTagsRequiresTagResource(t *testing.T) {
	h := lmHarness(t)
	tags := []any{map[string]any{"Key": "team", "Value": "a"}}
	count := func() int {
		var n int
		if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='license-manager'").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	h.policy.calls = nil
	arn := lmCreate(t, h, map[string]any{"Name": "tagged", "LicenseCountingType": "Instance", "Tags": tags})
	want := []string{"simulator-admin license-manager:CreateLicenseConfiguration *", "simulator-admin license-manager:TagResource " + arn}
	if !reflect.DeepEqual(h.policy.calls, want) {
		t.Fatalf("authorization calls %v", h.policy.calls)
	}
	// Without tags, TagResource is not needed.
	h.policy.deny["license-manager:TagResource"] = true
	lmCreate(t, h, map[string]any{"Name": "untagged", "LicenseCountingType": "Instance"})
	before := count()
	expect(t, h.lm("CreateLicenseConfiguration", map[string]any{"Name": "denied", "LicenseCountingType": "Instance", "Tags": tags}), 400, "AccessDeniedException")
	cfg := h.engine.cfg
	cfg.Authorize = func(_ context.Context, _, action, _ string) (string, error) {
		if action == "license-manager:TagResource" {
			return "implicitDeny", nil
		}
		return "allowed", nil
	}
	engine, err := New(h.db, cfg, []*Service{licenseManager})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	expect(t, h.lm("CreateLicenseConfiguration", map[string]any{"Name": "implicit", "LicenseCountingType": "Instance", "Tags": tags}), 400, "AccessDeniedException")
	if count() != before {
		t.Fatal("a create refused for its tags stored a configuration")
	}
}

func TestLicenseManagerRefusesDeletingAConfigurationWithOneAssociation(t *testing.T) {
	h := lmHarness(t)
	config := lmCreate(t, h, map[string]any{"Name": "single", "LicenseCountingType": "Instance"})
	expect(t, h.lmAssociate(lmImageARN("us-east-1", 1), config), 200, "")
	before := lmState(t, h)
	expect(t, h.lm("DeleteLicenseConfiguration", map[string]any{"LicenseConfigurationArn": config}), 400, "InvalidParameterValueException")
	if lmState(t, h) != before {
		t.Fatal("a refused delete changed state")
	}
}

func TestLicenseManagerPagesHoldAtMostOneHundredItems(t *testing.T) {
	h := lmHarness(t)
	config := lmCreate(t, h, map[string]any{"Name": "large", "LicenseCountingType": "Instance"})
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 101; n++ {
		if _, err := tx.Exec("INSERT INTO aws_license_manager_associations(region,configuration,resource,resource_type,owner,scope,created_ms) VALUES('us-east-1',?,?,'EC2_INSTANCE','000000000000','',0)", config, lmInstanceARN("us-east-1", n)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"ListAssociationsForLicenseConfiguration", "ListUsageForLicenseConfiguration"} {
		member := map[string]string{"ListAssociationsForLicenseConfiguration": "LicenseConfigurationAssociations", "ListUsageForLicenseConfiguration": "LicenseConfigurationUsageList"}[op]
		first := h.lm(op, map[string]any{"LicenseConfigurationArn": config, "MaxResults": 500})
		token, _ := first.body["NextToken"].(string)
		if len(first.body[member].([]any)) != 100 || token == "" {
			t.Fatalf("%s first page %d items, token %q", op, len(first.body[member].([]any)), token)
		}
		rest := h.lm(op, map[string]any{"LicenseConfigurationArn": config, "MaxResults": 500, "NextToken": token})
		if items := rest.body[member].([]any); len(items) != 1 || items[0].(map[string]any)["ResourceArn"] != lmInstanceARN("us-east-1", 101) || rest.body["NextToken"] != nil {
			t.Fatalf("%s second page %s", op, rest.raw)
		}
	}
}

func TestLicenseManagerSpecificationsOfAResourceNeedAnARN(t *testing.T) {
	h := lmHarness(t)
	for _, resource := range []string{"not-an-arn", "i-0123456789abcdef0", "arn:aws:ec2"} {
		expect(t, h.lm("ListLicenseSpecificationsForResource", map[string]any{"ResourceArn": resource}), 400, "InvalidParameterValueException")
	}
	for _, resource := range []string{lmImageARN("us-east-1", 1), "arn:aws:ec2:us-east-1:000000000000:dedicated-host/h-0123456789abcdef0"} {
		if got := h.lm("ListLicenseSpecificationsForResource", map[string]any{"ResourceArn": resource}); got.status != 200 || len(got.body["LicenseSpecifications"].([]any)) != 0 {
			t.Fatalf("%s: %s", resource, got.raw)
		}
	}
}
