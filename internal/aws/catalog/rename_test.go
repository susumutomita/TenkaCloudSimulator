package catalog

import (
	"strings"
	"testing"
)

// An update that writes the name of a resource moves the name by which later
// requests find it and by which a duplicate is refused.
func TestUpdateRenamesTheResource(t *testing.T) {
	h := newHarness(t, databaseMigration)
	call := func(op string, input map[string]any) reply { return h.json1("dms", op, input) }
	create := func(name string) reply {
		return call("CreateInstanceProfile", map[string]any{"InstanceProfileName": name})
	}
	modify := func(id string, changes map[string]any) reply {
		changes["InstanceProfileIdentifier"] = id
		return call("ModifyInstanceProfile", changes)
	}
	names := func() string {
		var out []string
		for _, item := range call("DescribeInstanceProfiles", map[string]any{}).body["InstanceProfiles"].([]any) {
			out = append(out, str(item.(map[string]any)["InstanceProfileName"]))
		}
		return strings.Join(out, " ")
	}
	one, two := create("one"), create("two")
	expect(t, one, 200, "")
	expect(t, two, 200, "")
	arn := str(member(t, one.body, "InstanceProfile")["InstanceProfileArn"])

	renamed := modify("one", map[string]any{"InstanceProfileName": "three"})
	expect(t, renamed, 200, "")
	if profile := member(t, renamed.body, "InstanceProfile"); profile["InstanceProfileName"] != "three" || profile["InstanceProfileArn"] != arn {
		t.Fatalf("renamed %v", profile)
	}
	expect(t, modify("three", map[string]any{"Description": "by the new name"}), 200, "")
	expect(t, modify("one", map[string]any{"Description": "by the old name"}), 400, "ResourceNotFoundFault")
	expect(t, create("three"), 400, "ResourceAlreadyExistsFault")
	expect(t, create("one"), 200, "")

	// A used name is refused and nothing of the request is stored.
	expect(t, modify("three", map[string]any{"InstanceProfileName": "two", "Description": "lost"}), 400, "InvalidResourceStateFault")
	if got := names(); got != "three two one" {
		t.Fatalf("names %q", got)
	}
	expect(t, modify(arn, map[string]any{"InstanceProfileName": "three"}), 200, "")
	if profile := member(t, modify("three", map[string]any{"PubliclyAccessible": false}).body, "InstanceProfile"); profile["Description"] != "by the new name" {
		t.Fatalf("profile %v", profile)
	}

	// Earlier versions renamed only the document. The next update corrects the
	// name, and leaves it when another resource has taken it since.
	stale := func(name string) {
		if _, err := h.db.Exec("UPDATE aws_catalog_resources SET name=? WHERE arn=?", name, arn); err != nil {
			t.Fatal(err)
		}
	}
	stale("before")
	expect(t, modify("before", map[string]any{"Description": "corrected"}), 200, "")
	expect(t, modify("three", map[string]any{"Description": "found"}), 200, "")
	expect(t, modify("before", map[string]any{"Description": "x"}), 400, "ResourceNotFoundFault")
	stale("before")
	expect(t, create("three"), 200, "")
	expect(t, modify("before", map[string]any{"Description": "still served"}), 200, "")
	expect(t, modify("before", map[string]any{"InstanceProfileName": "three"}), 200, "") // It has that name already.
	expect(t, modify("before", map[string]any{"InstanceProfileName": "two"}), 400, "InvalidResourceStateFault")
	expect(t, modify("before", map[string]any{"InstanceProfileName": "four"}), 200, "")
	expect(t, modify("four", map[string]any{"Description": "found"}), 200, "")
}

// A kind whose names may repeat stays free to repeat them after an update.
func TestUpdateKeepsRepeatableNames(t *testing.T) {
	h := newHarness(t, appConfig)
	a := h.rest("appconfig", "POST", "/applications", map[string]any{"Name": "a"})
	b := h.rest("appconfig", "POST", "/applications", map[string]any{"Name": "b"})
	expect(t, a, 201, "")
	expect(t, b, 201, "")
	expect(t, h.rest("appconfig", "PATCH", "/applications/"+str(b.body["Id"]), map[string]any{"Name": "a"}), 200, "")
	for _, id := range []string{str(a.body["Id"]), str(b.body["Id"])} {
		got := h.rest("appconfig", "GET", "/applications/"+id, nil)
		if expect(t, got, 200, ""); got.body["Name"] != "a" || got.body["Id"] != id {
			t.Fatalf("application %v", got.body)
		}
	}
}

// Each of these operations documents its own error for a used name, or none.
func TestUpdateRefusesAUsedName(t *testing.T) {
	provider := map[string]any{"Engine": "postgres", "Settings": map[string]any{"PostgreSqlSettings": map[string]any{"ServerName": "db.example.test", "Port": 5432, "DatabaseName": "app", "SslMode": "none"}}}
	h := newHarness(t, databaseMigration, billingConductor, dataZone)
	for _, name := range []string{"a", "b"} {
		provider["DataProviderName"] = name
		expect(t, h.json1("dms", "CreateDataProvider", provider), 200, "")
		expect(t, h.rest("billingconductor", "POST", "/create-pricing-rule", map[string]any{"Name": name, "Scope": "GLOBAL", "Type": "MARKUP", "ModifierPercentage": 10}), 200, "")
	}
	expect(t, h.json1("dms", "ModifyDataProvider", map[string]any{"DataProviderIdentifier": "b", "DataProviderName": "a"}), 400, "InvalidResourceStateFault")
	rules := h.rest("billingconductor", "POST", "/list-pricing-rules", map[string]any{}).body["PricingRules"].([]any)
	for _, item := range rules {
		if rule := item.(map[string]any); rule["Name"] == "b" {
			expect(t, h.rest("billingconductor", "PUT", "/update-pricing-rule", map[string]any{"Arn": rule["Arn"], "Name": "a"}), 409, "ConflictException")
			expect(t, h.rest("billingconductor", "PUT", "/update-pricing-rule", map[string]any{"Arn": rule["Arn"], "Name": "c"}), 200, "")
		}
	}
	expect(t, h.rest("billingconductor", "POST", "/create-pricing-rule", map[string]any{"Name": "c", "Scope": "GLOBAL", "Type": "MARKUP", "ModifierPercentage": 10}), 409, "ConflictException")
	expect(t, h.rest("billingconductor", "POST", "/create-pricing-rule", map[string]any{"Name": "b", "Scope": "GLOBAL", "Type": "MARKUP", "ModifierPercentage": 10}), 200, "")

	domain := func(name string) string {
		made := h.rest("datazone", "POST", "/v2/domains", map[string]any{"name": name, "domainExecutionRole": "arn:aws:iam::000000000000:role/dz"})
		expect(t, made, 201, "")
		return str(made.body["id"])
	}
	domain("a")
	other := domain("b")
	expect(t, h.rest("datazone", "PUT", "/v2/domains/"+other, map[string]any{"name": "a"}), 409, "ConflictException")
	expect(t, h.rest("datazone", "PUT", "/v2/domains/"+other, map[string]any{"name": "c"}), 200, "")
	domain("b")
}
