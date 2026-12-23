package catalog

import (
	"net/url"
	"reflect"
	"strings"
	"testing"
)

// A landing zone is stored, listed and deleted like any resource, but neither
// it nor its operations ever claim that a part of the manifest was set up.
func TestLandingZoneOperationsClaimNoDeployment(t *testing.T) {
	f := ctNewFixture(t)
	type object = map[string]any
	call := func(op string, input object, status int, code string) object {
		t.Helper()
		r := f.ct(op, input)
		expect(t, r, status, code)
		return r.body
	}
	// ended reads the operation that a write reports.
	ended := func(write object, kind, status string, missing ...string) {
		t.Helper()
		got := call("get-landingzone-operation", object{"operationIdentifier": write["operationIdentifier"]}, 200, "")["operationDetails"].(object)
		message := str(got["statusMessage"])
		for _, part := range missing {
			if !strings.Contains(message, part) {
				t.Errorf("the reason %q does not name %s", message, part)
			}
		}
		if got["operationType"] != kind || got["status"] != status || (message == "") != (len(missing) == 0) {
			t.Errorf("operation: %v", got)
		}
	}
	owner := object{"accountId": "111122223333"}
	three := object{"centralizedLogging": owner, "securityRoles": owner, "organizationStructure": object{"security": object{"name": "Security"}}, "governedRegions": []string{"us-east-1"}}
	for _, input := range []object{
		{"version": "3.3"}, {"version": "9.9"}, {"version": "4.0", "manifest": three}, {"version": "4.0", "manifest": object{"config": object{"enabled": true}}},
		{"version": "4.0", "manifest": object{"accessManagement": object{"enabled": true}}},
	} {
		call("create-landingzone", input, 400, "ValidationException")
	}
	for _, action := range []string{"controltower:CreateLandingZone", "controltower:TagResource"} {
		f.policy.deny[action] = true
		call("create-landingzone", object{"version": "4.0", "tags": object{"team": "blue"}}, 403, "AccessDeniedException")
		delete(f.policy.deny, action)
	}
	made := call("create-landingzone", object{"version": "4.0", "tags": object{"team": "blue"}}, 200, "")
	id := object{"landingZoneIdentifier": made["arn"]}
	zone := func() object { t.Helper(); return call("get-landingzone", id, 200, "")["landingZone"].(object) }
	ended(made, "CREATE", "SUCCEEDED")
	if got := zone(); got["status"] != "ACTIVE" || got["version"] != "4.0" || !reflect.DeepEqual(got["manifest"], object{}) || got["driftStatus"] != nil {
		t.Errorf("landing zone: %v", got)
	}
	// One landing zone per account: other Regions list it and cannot add one.
	expect(t, f.ctIn("ap-northeast-1", "controltower", "POST", "/create-landingzone", object{"version": "4.0"}), 409, "ConflictException")
	expect(t, f.ctIn("ap-northeast-1", "controltower", "POST", "/get-landingzone", id), 404, "ResourceNotFoundException")
	if r := f.ctIn("ap-northeast-1", "controltower", "POST", "/list-landingzones", object{}); !strings.Contains(r.raw, str(made["arn"])) {
		t.Errorf("list from another Region: %s", r.raw)
	}
	change := object{"landingZoneIdentifier": made["arn"], "version": "4.0", "manifest": object{"config": object{"enabled": false}, "centralizedLogging": object{"enabled": true, "accountId": "111122223333"}}}
	ended(call("update-landingzone", change, 200, ""), "UPDATE", "FAILED", "centralizedLogging")
	change["version"], change["manifest"] = "3.3", three
	call("update-landingzone", change, 400, "ValidationException")
	ctRestart(t, f.harness, "")
	if got := zone(); got["status"] != "FAILED" || got["version"] != "4.0" {
		t.Errorf("after the update and a restart: %v", got)
	}
	expect(t, f.ctIn("us-east-1", "controltower", "POST", "/tags/"+url.PathEscape(str(made["arn"])), object{"tags": ctManyTags(200)}), 400, "ValidationException")
	if r := f.ctIn("us-east-1", "controltower", "GET", "/tags/"+url.PathEscape(str(made["arn"])), nil); !reflect.DeepEqual(r.body["tags"], object{"team": "blue"}) {
		t.Errorf("tags: %s", r.raw)
	}
	ended(call("delete-landingzone", id, 200, ""), "DELETE", "SUCCEEDED")
	call("get-landingzone", id, 404, "ResourceNotFoundException")
	ended(call("create-landingzone", object{"version": "3.3", "manifest": three}, 200, ""), "CREATE", "FAILED", "centralizedLogging", "organizationStructure", "securityRoles")
	var kinds []string
	for _, item := range call("list-landingzone-operations", object{}, 200, "")["landingZoneOperations"].([]any) {
		kinds = append(kinds, str(item.(object)["operationType"])+" "+str(item.(object)["status"]))
	}
	if got := strings.Join(kinds, ", "); got != "CREATE FAILED, DELETE SUCCEEDED, UPDATE FAILED, CREATE SUCCEEDED" {
		t.Errorf("operations, newest first: %s", got)
	}
}

func TestControlCatalogListsTheOperatorsHierarchy(t *testing.T) {
	const dates = `"Description":"Synthetic","CreateTime":"2024-05-01T00:00:00Z","LastUpdateTime":"2024-05-01T00:00:00Z"`
	const arn, domain = `"Arn":"arn:aws:controlcatalog:::`, `"Domain":{"Arn":"arn:aws:controlcatalog:::domain/d1","Name":"Domain 1"}`
	file := strings.Replace(ctCatalogJSON(), `{"controls"`, `{"domains":[{`+arn+`domain/d2","Name":"Domain 2",`+dates+`},{`+arn+`domain/d1","Name":"Domain 1",`+dates+`}],
 "objectives":[{`+arn+`objective/o1","Name":"Objective 1",`+domain+`,`+dates+`}],
 "commonControls":[{`+arn+`common-control/c1","Name":"Common 1",`+domain+`,"Objective":{`+arn+`objective/o1","Name":"Objective 1"},`+dates+`}],"controls"`, 1)
	for name, bad := range map[string]string{
		"unknown domain": strings.Replace(file, `"Domain":{"Arn":"arn:aws:controlcatalog:::domain/d1"`, `"Domain":{"Arn":"arn:aws:controlcatalog:::domain/d3"`, 1),
		"other domain":   strings.Replace(file, `"Name":"Common 1",`+domain, `"Name":"Common 1",`+strings.ReplaceAll(strings.ReplaceAll(domain, "d1", "d2"), "Domain 1", "Domain 2"), 1),
	} {
		if _, err := ParseControlCatalog([]byte(bad)); err == nil || bad == file {
			t.Errorf("%s: accepted", name)
		}
	}
	h := newHarness(t, controlTower, controlCatalog)
	ctRestart(t, h, file)
	names := func(path, list string, input map[string]any) string {
		t.Helper()
		r := h.ctIn("us-east-1", "controlcatalog", "POST", path, input)
		expect(t, r, 200, "")
		var out []string
		for _, item := range r.body[list].([]any) {
			out = append(out, str(item.(map[string]any)["Name"]))
		}
		return strings.Join(out, ",")
	}
	filter := func(member, list, arn string) map[string]any {
		return map[string]any{member: map[string]any{list: []any{map[string]any{"Arn": "arn:aws:controlcatalog:::" + arn}}}}
	}
	got := strings.Join([]string{
		names("/domains", "Domains", map[string]any{}),
		names("/objectives", "Objectives", filter("ObjectiveFilter", "Domains", "domain/d1")), names("/objectives", "Objectives", filter("ObjectiveFilter", "Domains", "domain/d2")),
		names("/common-controls", "CommonControls", filter("CommonControlFilter", "Objectives", "objective/o1")),
	}, ";")
	if got != "Domain 1,Domain 2;Objective 1;;Common 1" {
		t.Errorf("lists: %s", got)
	}
}
