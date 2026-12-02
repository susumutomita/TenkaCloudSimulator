package server

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"
)

func TestOrganizationsComposedMemberTree(t *testing.T) {
	first, second := instance(t), instance(t)
	var reference struct {
		Paths map[string]map[string]struct {
			Responses map[string]json.RawMessage `json:"responses"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(status(t, first, "GET", "/_simulator/docs/catalog/organizations.json", "", 200, nil), &reference); err != nil {
		t.Fatal(err)
	}
	responses := reference.Paths["/"]["post"].Responses
	if responses["403"] != nil || responses["400"] == nil || responses["500"] == nil {
		t.Fatal("Organizations reference must match native IAM and transaction refusal statuses")
	}
	type obj = map[string]any
	call := func(team *httptest.Server, op string, input obj, code int, principal string) obj {
		t.Helper()
		if input == nil {
			input = obj{}
		}
		payload, e := json.Marshal(input)
		if e != nil {
			t.Fatal(e)
		}
		headers := map[string]string{"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "AWSOrganizationsV20161128." + op, "X-Simulator-Region": "us-east-1"}
		if principal != "" {
			headers["X-Simulator-Principal"] = principal
		}
		body := status(t, team, "POST", "/", string(payload), code, headers)
		var value obj
		if e := json.Unmarshal(body, &value); e != nil {
			t.Fatalf("%s returned %s", op, body)
		}
		return value
	}
	if v := call(first, "CreateOrganization", nil, 400, "no-grant"); v["__type"] != "AccessDeniedException" {
		t.Fatal(v)
	}
	org := call(first, "CreateOrganization", nil, 200, "")["Organization"].(obj)
	if org["MasterAccountId"] != "000000000000" {
		t.Fatal(org)
	}
	if got := call(second, "DescribeOrganization", nil, 400, ""); got["__type"] != "AWSOrganizationsNotInUseException" {
		t.Fatal(got)
	}
	roots := call(first, "ListRoots", nil, 200, "")["Roots"].([]any)
	root := roots[0].(obj)["Id"]
	unit := call(first, "CreateOrganizationalUnit", obj{"ParentId": root, "Name": "Integration"}, 200, "")["OrganizationalUnit"].(obj)["Id"]
	job := call(first, "CreateAccount", obj{"Email": "integration@example.test", "AccountName": "Integration member"}, 200, "")["CreateAccountStatus"].(obj)
	if job["State"] != "IN_PROGRESS" {
		t.Fatal(job)
	}
	end := time.Now().Add(5 * time.Second)
	for job["State"] == "IN_PROGRESS" && time.Now().Before(end) {
		job = call(first, "DescribeCreateAccountStatus", obj{"CreateAccountRequestId": job["Id"]}, 200, "")["CreateAccountStatus"].(obj)
		if job["State"] == "IN_PROGRESS" {
			time.Sleep(5 * time.Millisecond)
		}
	}
	account := job["AccountId"]
	if job["State"] != "SUCCEEDED" || account == nil {
		t.Fatal(job)
	}
	call(first, "MoveAccount", obj{"SourceParentId": root, "DestinationParentId": unit, "AccountId": account}, 200, "")
	parents := call(first, "ListParents", obj{"ChildId": account}, 200, "")["Parents"].([]any)
	if len(parents) != 1 || parents[0].(obj)["Id"] != unit {
		t.Fatal(parents)
	}
	const document = `{"Version":"2012-10-17","Statement":{"Effect":"Deny","Action":"organizations:DescribeOrganization","Resource":"*"}}`
	p := call(first, "CreatePolicy", obj{"Type": "SERVICE_CONTROL_POLICY", "Description": "Integration", "Content": document, "Name": "Guard"}, 200, "")["Policy"].(obj)
	id := p["PolicySummary"].(obj)["Id"]
	attachment := obj{"PolicyId": id, "TargetId": unit}
	call(first, "AttachPolicy", attachment, 200, "")
	targets := call(first, "ListTargetsForPolicy", obj{"PolicyId": id}, 200, "")["Targets"].([]any)
	if len(targets) != 1 || targets[0].(obj)["TargetId"] != unit {
		t.Fatal(targets)
	}
	call(first, "DetachPolicy", attachment, 200, "")
	call(first, "DeletePolicy", obj{"PolicyId": id}, 200, "")
	call(first, "RemoveAccountFromOrganization", obj{"AccountId": account}, 200, "")
	call(first, "DeleteOrganizationalUnit", obj{"OrganizationalUnitId": unit}, 200, "")
	call(first, "DeleteOrganization", nil, 200, "")
	if v := call(first, "ListRoots", nil, 400, ""); v["__type"] != "AWSOrganizationsNotInUseException" {
		t.Fatal(v)
	}
	if v := call(first, "ListAccountsForParent", obj{"ParentId": root}, 400, ""); v["__type"] != "AWSOrganizationsNotInUseException" {
		t.Fatal(v)
	}
}
