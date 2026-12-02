package organizations

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func (h *harness) subtest(t *testing.T) *harness {
	sub := *h
	sub.T = t
	return &sub
}

// An unavailable provider relation must never turn a failed query into an
// empty successful list, an allowed read or a partially committed update.
func TestUnavailableDirectoryRelations(t *testing.T) {
	h := fixture(t)
	d, root := h.start()
	ou := h.unit(root, "Engineering")
	acct := h.account("member@example.test")
	pol := h.policy("Group", managedContent)
	h.ok("AttachPolicy", values{"PolicyId": pol, "TargetId": ou})
	job := h.request("pending@example.test")
	type attempt struct {
		op   string
		args values
	}
	directory := []attempt{{"CreateOrganization", nil}}
	unit := values{"OrganizationalUnitId": ou}
	member := values{"AccountId": acct}
	policy := values{"PolicyId": pol}
	newPolicy := values{"Type": policyType, "Name": "Another", "Content": managedContent}
	scoped := values{"ParentId": root, "Name": "New"}
	attach := values{"PolicyId": pol, "TargetId": acct}
	request := values{"Email": "new@example.test", "AccountName": "New"}
	receipt := values{"CreateAccountRequestId": job}
	cases := map[string][]attempt{
		"principals": {{"DescribeOrganization", nil}}, "directory": directory,
		"units":    {{"DeleteOrganization", nil}, {"CreateOrganizationalUnit", scoped}, {"DescribeOrganizationalUnit", unit}, {"ListOrganizationalUnitsForParent", values{"ParentId": root}}, {"ListParents", values{"ChildId": ou}}, {"AttachPolicy", values{"PolicyId": pol, "TargetId": ou}}},
		"members":  {{"DescribeAccount", member}, {"ListAccounts", nil}, {"ListParents", values{"ChildId": acct}}, {"DeleteOrganizationalUnit", unit}, {"MoveAccount", values{"AccountId": acct, "SourceParentId": root, "DestinationParentId": ou}}, {"RemoveAccountFromOrganization", member}, {"AttachPolicy", attach}},
		"accounts": {{"DescribeAccount", member}, {"ListAccounts", nil}},
		"policies": {{"DescribePolicy", policy}, {"CreatePolicy", newPolicy}, {"DeletePolicy", policy}, {"ListPolicies", values{"Filter": policyType}}, {"AttachPolicy", attach}, {"ListPoliciesForTarget", values{"TargetId": root, "Filter": policyType}}},
		"attached": {{"AttachPolicy", attach}, {"DeletePolicy", policy}, {"ListPoliciesForTarget", values{"TargetId": acct, "Filter": policyType}}, {"ListTargetsForPolicy", policy}, {"DeleteOrganizationalUnit", unit}, {"RemoveAccountFromOrganization", member}},
		"events":   {{"MoveAccount", values{"AccountId": acct, "SourceParentId": root, "DestinationParentId": ou}}},
		"requests": {{"CreateAccount", request}, {"DescribeCreateAccountStatus", receipt}},
		"key":      {{"ListRoots", nil}, {"ListAccounts", nil}},
	}
	for table, reads := range cases {
		t.Run(table, func(t *testing.T) {
			h := h.subtest(t)
			prior := h.state()
			h.sql("ALTER TABLE aws_org_" + table + " RENAME TO org_test_offline")
			for _, c := range reads {
				h.fail("management", c.op, c.args, "")
			}
			h.sql("ALTER TABLE org_test_offline RENAME TO aws_org_" + table)
			if h.state() != prior || h.current(acct).OrganizationID != d.org {
				t.Fatal("storage outage changed the directory")
			}
			h.ok("DescribeAccount", member)
			h.ok("DescribePolicy", policy)
		})
	}
}
func TestPendingAccountJobsSurviveUnavailableRelations(t *testing.T) {
	h := fixture(t)
	h.start()
	job := h.request("member@example.test")
	prior := h.state()
	for _, table := range []string{"directory", "requests", "accounts", "members", "attached", "events"} {
		t.Run(table, func(t *testing.T) {
			h := h.subtest(t)
			h.sql("ALTER TABLE aws_org_" + table + " RENAME TO org_test_offline")
			if e := h.s.complete(h.Context(), job); e == nil {
				t.Fatal("missing storage reported completion")
			}
			h.sql("ALTER TABLE org_test_offline RENAME TO aws_org_" + table)
			if h.state() != prior || h.status(job)["State"] != "IN_PROGRESS" {
				t.Fatal("storage failure changed the account request")
			}
		})
	}
	if e := h.s.complete(h.Context(), job); e != nil {
		t.Fatal(e)
	}
	account := h.status(job)["AccountId"].(string)
	if !h.current(account).Active {
		t.Fatal("retry did not create a native member")
	}
	if e := h.s.complete(h.Context(), job); e != nil {
		t.Fatal(e)
	}
	if h.count("SELECT count(*) FROM aws_org_events WHERE account=?", account) != 1 {
		t.Fatal("replayed completion added another join event")
	}
	duplicate := h.request("member@example.test")
	prior = h.state()
	h.sql("CREATE TRIGGER org_test_fail_duplicate BEFORE UPDATE ON aws_org_requests WHEN NEW.failure IS NOT NULL BEGIN SELECT RAISE(IGNORE); END")
	if e := h.s.complete(h.Context(), duplicate); e == nil || prior != h.state() {
		t.Fatal("failed terminal update changed duplicate request")
	}
	h.sql("DROP TRIGGER org_test_fail_duplicate")
	if err := h.s.complete(h.Context(), duplicate); err != nil || h.status(duplicate)["FailureReason"] != "EMAIL_ALREADY_EXISTS" {
		t.Fatal(err)
	}
}
func TestIAMDenialsBeforeUnsupportedWritesAndAbsentOrgLookup(t *testing.T) {
	h := fixture(t)
	h.fail("nobody", "DescribeOrganization", nil, "AccessDeniedException")
	h.fail("nobody", "CreateOrganization", nil, "AccessDeniedException")
	_, root := h.start()
	ou := h.unit(root, "Engineering")
	acct := h.account("member@example.test")
	p := h.policy("Customer", managedContent)
	job := h.request("waiting@example.test")
	prior := h.state()
	for _, a := range []struct {
		op   string
		args values
	}{
		{"DescribeOrganizationalUnit", values{"OrganizationalUnitId": ou}}, {"CreateOrganizationalUnit", values{"ParentId": root, "Name": "Not created"}}, {"DeleteOrganizationalUnit", values{"OrganizationalUnitId": ou}}, {"DescribeAccount", values{"AccountId": acct}}, {"RemoveAccountFromOrganization", values{"AccountId": acct}}, {"CreateAccount", values{"Email": "no@example.test", "AccountName": "X"}}, {"DescribeCreateAccountStatus", values{"CreateAccountRequestId": job}},
		{"DescribePolicy", values{"PolicyId": p}}, {"DeletePolicy", values{"PolicyId": p}}, {"CreatePolicy", values{"Name": "x", "Type": policyType, "Content": managedContent}}, {"DeleteOrganization", nil},
	} {
		h.fail("nobody", a.op, a.args, "AccessDeniedException")
	}
	if h.state() != prior {
		t.Fatal("denials changed native data")
	}
}
func TestUntrustedOrUnavailableIAMSnapshotAndStartup(t *testing.T) {
	h := fixture(t)
	saved := h.s.auth
	prior := h.state()
	cause := errors.New("identity snapshot unavailable")
	h.s.auth = func(context.Context, string) (func(string, string) string, error) { return nil, cause }
	if out, c, e := h.s.Invoke(h.Context(), "management", homeRegion, "CreateOrganization", nil); out != nil || c != "" || !errors.Is(e, cause) {
		t.Fatal(out, c, e)
	}
	h.s.auth = func(context.Context, string) (func(string, string) string, error) { return nil, nil }
	h.fail("management", "CreateOrganization", nil, "")
	h.s.auth = saved
	ctx, cancel := context.WithCancel(h.Context())
	cancel()
	if out, c, e := h.s.Invoke(ctx, "management", homeRegion, "CreateOrganization", nil); out != nil || c != "" || !errors.Is(e, context.Canceled) {
		t.Fatal(out, c, e)
	}
	if e := h.s.complete(ctx, "pending"); !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
	tx, e := h.s.db.Begin()
	if e != nil {
		t.Fatal(e)
	}
	tx.Rollback()
	if _, e := ReadAccountMembership(ctx, tx, payer); e == nil {
		t.Fatal("closed transaction provided membership")
	}
	_, e = New(h.s.db, payer, []string{"first@example.test=reader", "second@example.test=member"}, saved)
	if e == nil || h.state() != prior {
		t.Fatal("failed host enrollment created a partial binding")
	}
	h.s.db.Close()
	if _, e := New(h.s.db, payer, nil, saved); e == nil {
		t.Fatal("closed provider started")
	}
}
func TestMalformedCreationReceiptCannotPublishIdentity(t *testing.T) {
	h := fixture(t)
	_, root := h.start()
	job := h.request("member@example.test")
	h.sql("UPDATE aws_org_requests SET completed=requested WHERE id=?", job)
	h.fail("management", "DescribeCreateAccountStatus", values{"CreateAccountRequestId": job}, "")
	if h.count("SELECT count(*) FROM aws_org_members WHERE parent=?", root) != 1 {
		t.Fatal("corrupted receipt created an account")
	}
	h.sql("UPDATE aws_org_requests SET completed=NULL WHERE id=?", job)
	if e := h.s.complete(h.Context(), job); e != nil || h.status(job)["State"] != "SUCCEEDED" {
		t.Fatal(e)
	}
}
func TestBoundedCreateAndInvalidStoredPolicy(t *testing.T) {
	h := fixture(t)
	_, r := h.start()
	for i := 0; i < 64; i++ {
		h.unit(r, fmt.Sprintf("ou-%d", i))
	}
	h.fail("management", "CreateOrganizationalUnit", values{"ParentId": r, "Name": "overflow"}, "ConstraintViolationException")
	h.fail("management", "CreateOrganizationalUnit", values{"ParentId": r, "Name": " trailing "}, "InvalidInputException")
	h.fail("management", "CreateAccount", values{"AccountName": "Member", "Email": "not-mail"}, "InvalidInputException")
	h.fail("management", "CreatePolicy", values{"Name": "Work", "Description": strings.Repeat("x", 513), "Content": managedContent, "Type": policyType}, "InvalidInputException")
	for i := 0; i < 256; i++ {
		h.request(fmt.Sprintf("member%d@example.test", i))
	}
	h.fail("management", "CreateAccount", values{"AccountName": "Overflow", "Email": "overflow@example.test"}, "ConstraintViolationException")
	if h.count("SELECT count(*) FROM aws_org_requests") != 256 || h.count("SELECT count(*) FROM aws_org_units") != 64 {
		t.Fatal("failed boundary wrote state")
	}
}
func TestPersistentPolicyAndHierarchyFaultRecovery(t *testing.T) {
	h := fixture(t)
	_, r := h.start()
	ou := h.unit(r, "Nested")
	a := h.account("member@example.test")
	h.ok("MoveAccount", values{"AccountId": a, "SourceParentId": r, "DestinationParentId": ou})
	h.sql("UPDATE aws_org_units SET parent=id WHERE id=?", ou)
	h.fail("member", "DescribeOrganization", nil, "")
	h.fail("management", "ListChildren", values{"ParentId": ou, "ChildType": "ACCOUNT"}, "ParentNotFoundException")
	h.sql("UPDATE aws_org_units SET parent=? WHERE id=?", r, ou)
	h.call("member", "DescribeOrganization", nil)
	h.sql("UPDATE aws_org_members SET parent='ou-unknown-12345678' WHERE account=?", a)
	h.fail("member", "DescribeOrganization", nil, "")
	h.sql("UPDATE aws_org_members SET parent=? WHERE account=?", ou, a)
	h.sql("ALTER TABLE aws_org_policies RENAME TO org_test_offline")
	h.fail("member", "DescribeOrganization", nil, "")
	h.sql("ALTER TABLE org_test_offline RENAME TO aws_org_policies")
	h.call("member", "DescribeOrganization", nil)
	h.sql("INSERT INTO aws_org_attached VALUES(?,?)", managedPolicy, "untyped-target")
	h.fail("management", "ListTargetsForPolicy", values{"PolicyId": managedPolicy}, "")
	h.sql("DELETE FROM aws_org_attached WHERE target='untyped-target'")
	h.sql("DELETE FROM aws_org_attached WHERE target=?", a)
	h.fail("member", "DescribeOrganization", nil, "AccessDeniedException")
	h.fail("management", "RemoveAccountFromOrganization", values{"AccountId": a}, "")
	h.sql("INSERT INTO aws_org_attached VALUES(?,?)", managedPolicy, a)
	h.call("member", "DescribeOrganization", nil)
}
