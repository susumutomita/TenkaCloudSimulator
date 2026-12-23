package catalog

import (
	"fmt"
	"strings"
	"testing"
)

// Registering a unit lists its member accounts as governed and says that
// nothing was set up in them; accounts that move show as inheritance drift.
func TestEnabledBaselinesFollowTheOrganization(t *testing.T) {
	f := ctNewFixture(t)
	type object = map[string]any
	call := func(op string, input object, status int, code string) object {
		t.Helper()
		r := f.ct(op, input)
		expect(t, r, status, code)
		return r.body
	}
	id := func(arn string) string { return arn[strings.LastIndex(arn, "/")+1:] }
	org := strings.Split(f.root, "/")[1]
	for i, unit := range []string{f.ou, f.ou, f.otherRoot} {
		account := fmt.Sprintf("11112222333%d", i+1)
		_, err := f.db.Exec(`INSERT INTO aws_org_accounts(id, generation, created) VALUES(?, ?, 1)`, account, account)
		if err == nil {
			_, err = f.db.Exec(`INSERT INTO aws_org_members(account, org, parent, joined, changed) VALUES(?, ?, ?, 1, 1)`, account, org, id(unit))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	account := func(n int) string {
		return fmt.Sprintf("arn:aws:organizations::%s:account/%s/11112222333%d", f.engine.cfg.Account, org, n)
	}
	// governed lists "target status drift parent" for the enabled baselines of accounts.
	governed := func() string {
		t.Helper()
		var out []string
		for _, item := range call("list-enabled-baselines", object{"includeChildren": true}, 200, "")["enabledBaselines"].([]any) {
			one := item.(object)
			if target := str(one["targetIdentifier"]); strings.Contains(target, ":account/"+org+"/1") {
				out = append(out, fmt.Sprint(target[len(target)-1:], " ", lookupPath(one, "statusSummary.status"), " ", lookupPath(one, "driftStatusSummary.types.inheritance.status"), " ", one["parentIdentifier"] != nil))
			}
		}
		return strings.Join(out, ", ")
	}
	baseline := "arn:aws:controltower:us-east-1::baseline/" + ctUnitBaseline
	enable := func(unit string) object {
		return object{"baselineIdentifier": baseline, "baselineVersion": "5.0", "targetIdentifier": unit}
	}
	if got := call("get-baseline", object{"baselineIdentifier": baseline}, 200, ""); got["name"] != "AWSControlTowerBaseline" {
		t.Errorf("baseline: %v", got)
	}
	call("enable-baseline", enable(f.ou), 400, "ValidationException") // no landing zone
	integration := object{"enabled": true, "accountId": "111122223333"}
	zone := call("create-landingzone", object{"version": "4.0", "manifest": object{"config": integration, "securityRoles": integration, "accessManagement": object{"enabled": true}}}, 200, "")
	call("enable-baseline", enable(f.ou), 400, "ValidationException") // no parameter
	center := call("list-enabled-baselines", object{}, 200, "")["enabledBaselines"].([]any)[0].(object)
	with := func(input object) object {
		input["parameters"] = []any{object{"key": "IdentityCenterEnabledBaselineArn", "value": center["arn"]}}
		return input
	}
	call("enable-baseline", with(enable(f.child)), 400, "ValidationException")     // parent not registered
	call("enable-baseline", with(enable(f.otherRoot)), 400, "ValidationException") // Security unit
	f.policy.deny["controltower:ManageOrganizationalUnit"] = true
	call("enable-baseline", with(enable(f.ou)), 403, "AccessDeniedException")
	delete(f.policy.deny, "controltower:ManageOrganizationalUnit")
	if got := governed(); got != "" {
		t.Errorf("refusals left %s", got)
	}
	made := call("enable-baseline", with(enable(f.ou)), 200, "")
	call("enable-baseline", with(enable(f.ou)), 409, "ConflictException")
	done := call("get-baseline-operation", object{"operationIdentifier": made["operationIdentifier"]}, 200, "")["baselineOperation"].(object)
	if done["operationType"] != "ENABLE_BASELINE" || done["status"] != "FAILED" || done["statusMessage"] != ctNothingDeployed {
		t.Errorf("operation: %v", done)
	}
	if got := governed(); got != "1 FAILED <nil> true, 2 FAILED <nil> true" {
		t.Errorf("governed accounts: %s", got)
	}
	unit := object{"enabledBaselineIdentifier": made["arn"]}
	call("disable-baseline", unit, 409, "ConflictException") // accounts in the unit
	child := call("list-enabled-baselines", object{"filter": object{"targetIdentifiers": []string{account(1)}}}, 200, "")["enabledBaselines"].([]any)[0].(object)
	first := object{"enabledBaselineIdentifier": child["arn"]}
	call("reset-enabled-baseline", first, 400, "ValidationException")
	call("disable-baseline", first, 409, "ConflictException")

	enrolled := call("enable-baseline", with(enable(f.child)), 200, "")
	move := func(n int, from, to string) {
		t.Helper()
		f.orgCall("MoveAccount", object{"AccountId": fmt.Sprintf("11112222333%d", n), "SourceParentId": id(from), "DestinationParentId": id(to)})
	}
	move(1, f.ou, f.child)
	ctRestart(t, f.harness, "")
	if got := governed(); got != "1 FAILED DRIFTED false, 2 FAILED <nil> true" {
		t.Errorf("after the move: %s", got)
	}
	behind := object{"enabledBaselineIdentifier": enrolled["arn"]}
	if got := call("get-enabled-baseline", behind, 200, ""); lookupPath(got, "enabledBaselineDetails.driftStatusSummary.types.inheritance.status") != "DRIFTED" {
		t.Errorf("unit with a new account: %v", got)
	}
	call("reset-enabled-baseline", behind, 200, "")
	if got := call("get-enabled-baseline", first, 200, "")["enabledBaselineDetails"].(object); got["parentIdentifier"] != enrolled["arn"] || got["driftStatusSummary"] != nil {
		t.Errorf("enrolled in the new unit: %v", got)
	}
	call("update-enabled-baseline", object{"enabledBaselineIdentifier": made["arn"], "baselineVersion": "4.0"}, 400, "ValidationException")
	call("disable-baseline", object{"enabledBaselineIdentifier": center["arn"]}, 400, "ValidationException") // part of the landing zone
	move(2, f.ou, f.root)
	call("disable-baseline", unit, 409, "ConflictException") // registered child unit
	move(1, f.child, f.root)
	call("disable-baseline", behind, 200, "")
	call("disable-baseline", unit, 200, "")
	if got := governed(); got != "" {
		t.Errorf("after both units were disabled: %s", got)
	}
	unit["enabledBaselineIdentifier"] = call("enable-baseline", with(enable(f.ou)), 200, "")["arn"]
	call("update-landingzone", object{"landingZoneIdentifier": zone["arn"], "version": "4.0", "manifest": object{"config": integration, "securityRoles": integration, "accessManagement": object{"enabled": false}}}, 200, "")
	call("update-enabled-baseline", object{"enabledBaselineIdentifier": unit["enabledBaselineIdentifier"], "baselineVersion": "5.0"}, 200, "")
	if got := call("get-enabled-baseline", unit, 200, "")["enabledBaselineDetails"].(object); got["parameters"] != nil {
		t.Errorf("parameters without accessManagement: %v", got)
	}
	call("delete-landingzone", object{"landingZoneIdentifier": zone["arn"]}, 200, "")
	if got := call("list-enabled-baselines", object{}, 200, "")["enabledBaselines"].([]any); len(got) != 0 {
		t.Errorf("after the landing zone was deleted: %v", got)
	}
}
