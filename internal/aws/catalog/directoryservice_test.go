package catalog

import (
	"strings"
	"testing"
	"time"
)

const dirPassword, dirTrustPassword = "Ordinary.Synthetic8", "synthetic trust 1"

// Two directories verify their trust only with complementary records and the
// same password, no password reaches the database, and the accounts of a
// directory need data access, their own permission and leave with it.
func TestDirectoryServiceTrustsAndAccounts(t *testing.T) {
	h := newHarness(t, directoryService, directoryServiceData)
	h.engine.cfg.WorkSpacesReferences = (&wspNetwork{subnets: map[string]WorkSpacesSubnet{
		"us-east-1/subnet-0000000a": {ID: "subnet-0000000a", VPCID: "vpc-00000001", AvailabilityZone: "us-east-1a"},
		"us-east-1/subnet-0000000b": {ID: "subnet-0000000b", VPCID: "vpc-00000001", AvailabilityZone: "us-east-1b"},
		"us-east-1/subnet-0000000c": {ID: "subnet-0000000c", VPCID: "vpc-00000001", AvailabilityZone: "us-east-1a"},
	}}).read
	type in = map[string]any
	ds := func(op, code string, input in) in {
		t.Helper()
		status := 200
		if code != "" {
			status = 400
		}
		r := h.json1("ds", op, input)
		expect(t, r, status, code)
		return r.body
	}
	data := func(path string, status int, code, directory string, input in) in {
		t.Helper()
		r := h.rest("ds-data", "POST", path+"?DirectoryId="+directory, input)
		expect(t, r, status, code)
		return r.body
	}
	settings := func(second string) in {
		return in{"VpcId": "vpc-00000001", "SubnetIds": []any{"subnet-0000000a", second}}
	}
	ds("CreateMicrosoftAD", "InvalidParameterException", in{"Name": "corp.example.com", "Password": dirPassword, "VpcSettings": settings("subnet-0000000c")})
	ds("CreateMicrosoftAD", "InvalidParameterException", in{"Name": "corp.example.com", "Password": "Admin.Synthetic8", "VpcSettings": settings("subnet-0000000b")})
	create := func(name string) string {
		return str(ds("CreateMicrosoftAD", "", in{"Name": name, "Password": dirPassword, "VpcSettings": settings("subnet-0000000b"), "Tags": []any{in{"Key": "team", "Value": "a"}}})["DirectoryId"])
	}
	corp, lab := create("corp.example.com"), create("lab.example.org")
	if got := str(lookupPath(ds("DescribeDirectories", "", in{"DirectoryIds": []any{corp}, "Limit": 0})["DirectoryDescriptions"].([]any)[0].(in), "ShortName")); got != "CORP" {
		t.Fatalf("NetBIOS name %q", got)
	}
	if tags := ds("ListTagsForResource", "", in{"ResourceId": lab})["Tags"].([]any); len(tags) != 1 {
		t.Fatalf("tags %v", tags)
	}
	ds("CreateAlias", "", in{"DirectoryId": corp, "Alias": "corp-team"})
	ds("CreateAlias", "EntityAlreadyExistsException", in{"DirectoryId": lab, "Alias": "Corp-Team"})

	trust := func(directory, remote, password, direction string) string {
		return str(ds("CreateTrust", "", in{"DirectoryId": directory, "RemoteDomainName": remote, "TrustPassword": password, "TrustDirection": direction})["TrustId"])
	}
	verified := func(id, state, reason string) {
		t.Helper()
		ds("VerifyTrust", "", in{"TrustId": id})
		got := ds("DescribeTrusts", "", in{"DirectoryId": corp, "TrustIds": []any{id}})["Trusts"].([]any)[0].(in)
		if got["TrustState"] != state || !strings.Contains(str(got["TrustStateReason"]), reason) || got["Verifier"] != nil {
			t.Fatalf("trust %v", got)
		}
	}
	outgoing := trust(corp, "Lab.example.org.", dirTrustPassword, "One-Way: Outgoing")
	verified(outgoing, "VerifyFailed", "could not be contacted")
	wrong := trust(lab, "corp.example.com", dirTrustPassword+"x", "One-Way: Incoming")
	verified(outgoing, "VerifyFailed", "Access is denied")
	ds("DeleteTrust", "", in{"TrustId": wrong})
	incoming := trust(lab, "corp.example.com", dirTrustPassword, "One-Way: Incoming")
	verified(outgoing, "Verified", "No Kerberos or LDAP")
	ds("VerifyTrust", "UnsupportedOperationException", in{"TrustId": incoming})

	data("/Users/CreateUser", 403, "AccessDeniedException", corp, in{"SAMAccountName": "Ana"})
	ds("EnableDirectoryDataAccess", "", in{"DirectoryId": corp})
	ds("EnableDirectoryDataAccess", "DirectoryInDesiredStateException", in{"DirectoryId": corp})
	h.policy.deny["ds:AccessDSData arn:aws:ds:us-east-1:000000000000:directory/"+corp] = true
	if denied := data("/Users/ListUsers", 403, "AccessDeniedException", corp, in{}); denied["Reason"] != "IAM_AUTH" {
		t.Fatalf("denied %v", denied)
	}
	h.policy.deny = map[string]bool{}
	ana := in{"SAMAccountName": "Ana", "GivenName": "Ana", "ClientToken": "once"}
	sid := data("/Users/CreateUser", 200, "", corp, ana)["SID"]
	data("/Groups/CreateGroup", 409, "ConflictException", corp, in{"SAMAccountName": "ANA"})
	data("/Users/UpdateUser", 400, "ValidationException", corp, in{"SAMAccountName": "ana", "GivenName": "B", "UpdateType": "ADD"})
	ds("ResetUserPassword", "EntityDoesNotExistException", in{"DirectoryId": "d-0000000000", "UserName": "ana", "NewPassword": dirPassword})
	ds("ResetUserPassword", "InvalidPasswordException", in{"DirectoryId": corp, "UserName": "ana", "NewPassword": "short"})
	ds("ResetUserPassword", "", in{"DirectoryId": corp, "UserName": "ANA", "NewPassword": dirPassword})
	if user := data("/Users/DescribeUser", 200, "", corp, in{"SAMAccountName": "ana"}); user["Enabled"] != true || user["SID"] != sid || user["UserPrincipalName"] != "Ana@corp.example.com" {
		t.Fatalf("user %v", user)
	}
	data("/Groups/CreateGroup", 200, "", corp, in{"SAMAccountName": "Ops"})
	data("/Groups/CreateGroup", 200, "", corp, in{"SAMAccountName": "Staff"})
	data("/GroupMemberships/AddGroupMember", 200, "", corp, in{"GroupName": "ops", "MemberName": "ana"})
	data("/GroupMemberships/AddGroupMember", 409, "ConflictException", corp, in{"GroupName": "Ops", "MemberName": "Ana"})
	data("/GroupMemberships/AddGroupMember", 200, "", corp, in{"GroupName": "Staff", "MemberName": "Ops"})
	data("/Groups/UpdateGroup", 400, "ValidationException", corp, in{"SAMAccountName": "ops", "GroupScope": "Universal"})
	if of := data("/GroupMemberships/ListGroupsForMember", 200, "", corp, in{"SAMAccountName": "ana"}); len(of["Groups"].([]any)) != 1 || of["Realm"] != "corp.example.com" {
		t.Fatalf("groups %v", of)
	}
	data("/Users/DeleteUser", 200, "", corp, in{"SAMAccountName": "ana"})
	if left := data("/GroupMemberships/ListGroupMembers", 200, "", corp, in{"SAMAccountName": "ops"}); len(left["Members"].([]any)) != 0 {
		t.Fatalf("members %v", left)
	}
	// The token's user is gone and a group has its name; after 8 hours the
	// token is new again.
	data("/Groups/CreateGroup", 200, "", corp, in{"SAMAccountName": "ana"})
	data("/Users/CreateUser", 409, "ConflictException", corp, ana)
	data("/Groups/DeleteGroup", 200, "", corp, in{"SAMAccountName": "ana"})
	h.now = h.now.Add(8 * time.Hour)
	if again := data("/Users/CreateUser", 200, "", corp, ana); again["SID"] == sid {
		t.Fatalf("user %v has the SID of the deleted one", again)
	}
	var clear int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE instr(document,?) OR instr(document,?)", dirPassword, dirTrustPassword).Scan(&clear); err != nil || clear != 0 {
		t.Fatalf("%d rows hold a password: %v", clear, err)
	}
	ds("DeleteDirectory", "", in{"DirectoryId": corp})
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE instr(arn,?)", corp).Scan(&clear); err != nil || clear != 0 {
		t.Fatalf("%d rows outlive the directory: %v", clear, err)
	}
}
