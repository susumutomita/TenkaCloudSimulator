package organizations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const payer = "000000000000"

type values = map[string]any
type harness struct {
	*testing.T
	s      *Store
	now    time.Time
	denied string
}

func fixture(t *testing.T) *harness {
	t.Helper()
	db, err := core.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	h := &harness{T: t, now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	h.s, err = New(db.Database(), payer, []string{"member@example.test=member"}, func(ctx context.Context, principal string) (func(string, string) string, error) {
		return func(action, resource string) string {
			if resource == h.denied || principal == "nobody" {
				return "implicitDeny"
			}
			return "allowed"
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	h.s.now = func() time.Time { return h.now }
	return h
}
func (h *harness) call(who, op string, in values) values {
	h.Helper()
	val, c, e := h.s.Invoke(h.Context(), who, homeRegion, op, in)
	if e != nil {
		h.Fatalf("%s [%s]: %v", op, c, e)
	}
	return val
}
func (h *harness) ok(op string, in values) values { h.Helper(); return h.call("management", op, in) }
func (h *harness) fail(who, op string, in values, want string) {
	h.Helper()
	out, c, e := h.s.Invoke(h.Context(), who, homeRegion, op, in)
	if out != nil || e == nil || c != want {
		h.Fatalf("%s got %v %q %v, want failure %q", op, out, c, e, want)
	}
}
func (h *harness) sql(query string, args ...any) {
	h.Helper()
	if _, e := h.s.db.Exec(query, args...); e != nil {
		h.Fatal(e)
	}
}
func (h *harness) count(query string, args ...any) int {
	h.Helper()
	var n int
	if e := h.s.db.QueryRow(query, args...).Scan(&n); e != nil {
		h.Fatal(e)
	}
	return n
}
func (h *harness) start() (directory, string) {
	h.Helper()
	org := h.ok("CreateOrganization", nil)["Organization"].(values)["Id"].(string)
	rows := h.ok("ListRoots", nil)["Roots"].([]any)
	root := rows[0].(values)["Id"].(string)
	return directory{org, root, payer}, root
}
func (h *harness) unit(parent, name string) string {
	h.Helper()
	return h.ok("CreateOrganizationalUnit", values{"ParentId": parent, "Name": name})["OrganizationalUnit"].(values)["Id"].(string)
}
func (h *harness) request(email string) string {
	h.Helper()
	return h.ok("CreateAccount", values{"Email": email, "AccountName": "Training"})["CreateAccountStatus"].(values)["Id"].(string)
}
func (h *harness) status(job string) values {
	h.Helper()
	return h.ok("DescribeCreateAccountStatus", values{"CreateAccountRequestId": job})["CreateAccountStatus"].(values)
}
func (h *harness) account(email string) string {
	h.Helper()
	j := h.request(email)
	if e := h.s.complete(h.Context(), j); e != nil {
		h.Fatal(e)
	}
	return h.status(j)["AccountId"].(string)
}
func (h *harness) policy(name, content string) string {
	h.Helper()
	p := h.ok("CreatePolicy", values{"Name": name, "Content": content, "Type": policyType, "Description": "Test scope"})
	return p["Policy"].(values)["PolicySummary"].(values)["Id"].(string)
}
func (h *harness) memberAt(account string, at time.Time) (AccountMembership, error) {
	h.Helper()
	tx, e := h.s.db.Begin()
	if e != nil {
		h.Fatal(e)
	}
	defer tx.Rollback()
	return ReadAccountMembershipAt(h.Context(), tx, account, at)
}
func (h *harness) current(account string) AccountMembership {
	h.Helper()
	tx, e := h.s.db.Begin()
	if e != nil {
		h.Fatal(e)
	}
	defer tx.Rollback()
	m, e := ReadAccountMembership(h.Context(), tx, account)
	if e != nil {
		h.Fatal(e)
	}
	return m
}
func TestMembershipEffectiveTimesAndAtomicMove(t *testing.T) {
	h := fixture(t)
	d, root := h.start()
	u := h.unit(root, "Engineering")
	child := h.unit(u, "Platform")
	joined := h.now
	acct := h.account("member@example.test")
	if _, e := h.memberAt(acct, joined.Add(-time.Millisecond)); !errors.Is(e, sql.ErrNoRows) {
		t.Fatal(e)
	}
	first := h.current(acct)
	if !first.Active || first.Management || first.Generation == "" || first.ParentID != root || first.OrganizationID != d.org || first.ManagementID != payer || first.JoinedAt != joined {
		t.Fatal(first)
	}
	move := values{"AccountId": acct, "SourceParentId": root, "DestinationParentId": child}
	for _, resource := range []string{d.arn("account", acct), d.arn("root", root), d.arn("ou", child)} {
		h.denied = resource
		h.fail("operator", "MoveAccount", move, "AccessDeniedException")
		if h.current(acct) != first {
			t.Fatal("denied move changed history")
		}
	}
	h.denied = ""
	h.now = h.now.Add(time.Hour)
	moved := h.now
	h.sql("CREATE TRIGGER fail_move BEFORE INSERT ON aws_org_events WHEN NEW.event='MOVE' BEGIN SELECT RAISE(IGNORE); END")
	h.fail("management", "MoveAccount", move, "")
	if h.current(acct) != first || h.ok("ListParents", values{"ChildId": acct})["Parents"].([]any)[0].(values)["Id"] != root {
		t.Fatal("failed history insert committed reparenting")
	}
	h.sql("DROP TRIGGER fail_move")
	h.ok("MoveAccount", move)
	h.fail("management", "MoveAccount", move, "SourceParentNotFoundException")
	h.fail("management", "DeleteOrganizationalUnit", values{"OrganizationalUnitId": u}, "OrganizationalUnitNotEmptyException")
	h.fail("management", "DeleteOrganization", nil, "OrganizationNotEmptyException")
	h.now = h.now.Add(time.Hour)
	left := h.now
	h.ok("RemoveAccountFromOrganization", values{"AccountId": acct})
	for _, v := range []struct {
		at     time.Time
		parent string
		active bool
		change time.Time
	}{{joined, root, true, joined}, {moved.Add(-time.Millisecond), root, true, joined}, {moved, child, true, moved}, {left, child, false, left}} {
		got, e := h.memberAt(acct, v.at)
		if e != nil || got.Generation != first.Generation || got.ParentID != v.parent || got.Active != v.active || got.JoinedAt != joined || got.ChangedAt != v.change {
			t.Fatal(v, got, e)
		}
	}
	h.ok("DeleteOrganizationalUnit", values{"OrganizationalUnitId": child})
	h.ok("DeleteOrganizationalUnit", values{"OrganizationalUnitId": u})
	h.ok("DeleteOrganization", nil)
	if h.current(acct).Active || h.current(payer).Active || !h.current(payer).Management {
		t.Fatal("stale current membership")
	}
	d2, _ := h.start()
	if d2.org == d.org || !h.current(payer).Active || h.current(payer).OrganizationID != d2.org {
		t.Fatal("new management generation bound to wrong organization")
	}
}
func TestAccountReceiptRecoveryAndQuotas(t *testing.T) {
	h := fixture(t)
	_, root := h.start()
	j := h.request("member@example.test")
	if h.status(j)["State"] != "IN_PROGRESS" {
		t.Fatal(j)
	}
	h.sql("CREATE TRIGGER fail_receipt BEFORE UPDATE ON aws_org_requests WHEN NEW.account IS NOT NULL BEGIN SELECT RAISE(IGNORE); END")
	if h.s.complete(h.Context(), j) == nil || h.status(j)["State"] != "IN_PROGRESS" || h.count("SELECT count(*) FROM aws_org_members") != 1 || h.count("SELECT count(*) FROM aws_org_accounts") != 1 {
		t.Fatal("partial account or terminal request")
	}
	// A fault on the first job does not change its state. The same database can
	// process admitted work on restart without another create call.
	h.sql("DROP TRIGGER fail_receipt")
	ctx, stop := context.WithCancel(h.Context())
	end := make(chan struct{})
	go func() { defer close(end); h.s.Run(ctx) }()
	deadline := time.Now().Add(2 * time.Second)
	for h.status(j)["State"] == "IN_PROGRESS" && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	stop()
	<-end
	if h.status(j)["State"] != "SUCCEEDED" || h.count("SELECT count(*) FROM aws_org_events WHERE event='JOIN'") != 2 {
		t.Fatal(h.status(j))
	}
	dupe := h.request("Member@example.test")
	if e := h.s.complete(h.Context(), dupe); e != nil || h.status(dupe)["FailureReason"] != "EMAIL_ALREADY_EXISTS" {
		t.Fatal(e, h.status(dupe))
	}
	for i := 1; i < 32; i++ {
		h.account(fmt.Sprintf("extra%d@example.test", i))
	}
	capped := h.request("full@example.test")
	if e := h.s.complete(h.Context(), capped); e != nil || h.status(capped)["FailureReason"] != "ACCOUNT_LIMIT_EXCEEDED" {
		t.Fatal(e, h.status(capped))
	}
	if h.count("SELECT count(*) FROM aws_org_members WHERE parent=?", root) != 33 {
		t.Fatal("limits changed list")
	}
	for _, key := range []string{"RoleName", "IamUserAccessToBilling", "Tags"} {
		h.fail("manager", "CreateAccount", values{"Email": "a@b.test", "AccountName": "A", key: "x"}, "InvalidInputException")
	}
}
func TestInheritedPolicyRealMemberAndFallback(t *testing.T) {
	h := fixture(t)
	d, r := h.start()
	ou := h.unit(r, "division")
	child := h.unit(ou, "nested")
	acct := h.account("member@example.test")
	self := values{"AccountId": acct}
	h.call("member", "DescribeAccount", self)
	boundary := h.policy("DenySelf", strings.Replace(managedContent, `"Allow","Action":"*"`, `"Deny","Action":"organizations:DescribeAccount"`, 1))
	attachment := values{"PolicyId": boundary, "TargetId": ou}
	h.denied = d.arn("policy", boundary)
	h.fail("operator", "AttachPolicy", attachment, "AccessDeniedException")
	h.denied = d.arn("ou", ou)
	h.fail("operator", "AttachPolicy", attachment, "AccessDeniedException")
	h.denied = ""
	h.ok("AttachPolicy", attachment)
	h.call("member", "DescribeAccount", self)
	h.ok("MoveAccount", values{"AccountId": acct, "SourceParentId": r, "DestinationParentId": child})
	h.fail("member", "DescribeAccount", self, "AccessDeniedException")
	h.call("member", "DescribeOrganization", nil)
	h.ok("DescribeAccount", self)
	h.fail("member", "DescribeAccount", values{"AccountId": payer}, "AccessDeniedException")
	h.fail("member", "ListAccounts", nil, "AccessDeniedException")
	h.fail("management", "DeletePolicy", values{"PolicyId": boundary}, "PolicyInUseException")
	h.fail("management", "AttachPolicy", attachment, "DuplicatePolicyAttachmentException")
	h.denied = d.arn("ou", ou)
	h.fail("operator", "DetachPolicy", attachment, "AccessDeniedException")
	h.denied = ""
	h.ok("DetachPolicy", attachment)
	h.call("member", "DescribeAccount", self)
	h.fail("management", "DetachPolicy", attachment, "PolicyNotAttachedException")
	only := h.policy("OrgReadOnly", strings.Replace(managedContent, `"Action":"*"`, `"Action":"organizations:DescribeOrganization"`, 1))
	h.ok("AttachPolicy", values{"PolicyId": only, "TargetId": r})
	h.ok("DetachPolicy", values{"PolicyId": managedPolicy, "TargetId": r})
	h.fail("member", "DescribeAccount", self, "AccessDeniedException")
	h.call("member", "DescribeOrganization", nil)
	h.fail("management", "DetachPolicy", values{"PolicyId": only, "TargetId": r}, "ConstraintViolationException")
	h.fail("nobody", "DescribeOrganization", nil, "AccessDeniedException")
	h.ok("RemoveAccountFromOrganization", self)
	h.fail("member", "DescribeOrganization", nil, "AccessDeniedException")
}
func TestPolicySyntaxAndPaginationScope(t *testing.T) {
	h := fixture(t)
	_, root := h.start()
	for _, bad := range []string{strings.Replace(managedContent, "Effect", "effect", 1), strings.Replace(managedContent, `"Effect"`, `"Effect":"Deny","Effect"`, 1), strings.Replace(managedContent, "Action", "NotAction", 1), strings.Replace(managedContent, `"Action":"*"`, `"Action":"s3:*"`, 1), strings.Replace(managedContent, "Resource", "Condition", 1), managedContent + " {}", strings.Repeat("x", 5121)} {
		h.fail("management", "CreatePolicy", values{"Name": "Invalid", "Type": policyType, "Content": bad}, "MalformedPolicyDocumentException")
	}
	for _, n := range []string{"C", "A", "B"} {
		h.unit(root, n)
	}
	args := values{"ParentId": root, "MaxResults": int64(1)}
	first := h.ok("ListOrganizationalUnitsForParent", args)
	token := first["NextToken"].(string)
	args["NextToken"] = token
	var ids []string
	ids = append(ids, first["OrganizationalUnits"].([]any)[0].(values)["Id"].(string))
	for {
		out := h.ok("ListOrganizationalUnitsForParent", args)
		ids = append(ids, out["OrganizationalUnits"].([]any)[0].(values)["Id"].(string))
		next, ok := out["NextToken"].(string)
		if !ok {
			break
		}
		args["NextToken"] = next
	}
	if len(ids) != 3 || !slices.IsSorted(ids) || len(slices.Compact(ids)) != 3 {
		t.Fatal(ids)
	}
	args["NextToken"] = token
	h.fail("other", "ListOrganizationalUnitsForParent", args, "InvalidInputException")
	h.fail("management", "ListAccountsForParent", args, "InvalidInputException")
	h.now = h.now.Add(time.Hour)
	h.fail("management", "ListOrganizationalUnitsForParent", args, "InvalidInputException")
	p := root
	for i := 0; i < 5; i++ {
		p = h.unit(p, "nested")
	}
	h.fail("management", "CreateOrganizationalUnit", values{"ParentId": p, "Name": "six"}, "ConstraintViolationException")
}

func TestDirectoryListingsRefusalsAndPolicyQuotas(t *testing.T) {
	h := fixture(t)
	h.fail("member", "DescribeOrganization", nil, "AccessDeniedException")
	h.fail("manager", "DescribeOrganization", nil, "AWSOrganizationsNotInUseException")
	h.fail("manager", "CreateOrganization", values{"FeatureSet": "CONSOLIDATED_BILLING"}, "InvalidInputException")
	d, r := h.start()
	u := h.unit(r, "Lab")
	a := h.account("member@example.test")
	ref := values{"AccountId": a}
	unit := values{"OrganizationalUnitId": u}
	pid := values{"PolicyId": managedPolicy}
	if got := h.ok("DescribeOrganizationalUnit", unit)["OrganizationalUnit"].(values); got["Arn"] != d.arn("ou", u) || got["Name"] != "Lab" {
		t.Fatal(got)
	}
	if got := h.ok("DescribeAccount", ref)["Account"].(values); got["Email"] != "member@example.test" || got["Arn"] != d.arn("account", a) {
		t.Fatal(got)
	}
	if got := h.ok("DescribePolicy", pid)["Policy"].(values); got["Content"] != managedContent || got["PolicySummary"].(values)["AwsManaged"] != true {
		t.Fatal(got)
	}
	for _, c := range []struct {
		op    string
		args  values
		field string
		n     int
	}{
		{"ListAccounts", nil, "Accounts", 2}, {"ListAccountsForParent", values{"ParentId": u}, "Accounts", 0}, {"ListAccountsForParent", values{"ParentId": r}, "Accounts", 2},
		{"ListChildren", values{"ParentId": r, "ChildType": "ORGANIZATIONAL_UNIT"}, "Children", 1}, {"ListChildren", values{"ParentId": r, "ChildType": "ACCOUNT"}, "Children", 2},
		{"ListParents", values{"ChildId": u}, "Parents", 1}, {"ListPolicies", values{"Filter": policyType}, "Policies", 1}, {"ListPoliciesForTarget", values{"TargetId": a, "Filter": policyType}, "Policies", 1}, {"ListTargetsForPolicy", pid, "Targets", 4},
	} {
		if got := h.ok(c.op, c.args)[c.field].([]any); len(got) != c.n {
			t.Fatal(c, got)
		}
		h.fail("nobody", c.op, c.args, "AccessDeniedException")
	}
	targets := h.ok("ListTargetsForPolicy", pid)["Targets"].([]any)
	for _, cell := range targets {
		item := cell.(values)
		id := item["TargetId"].(string)
		if item["Arn"] != d.arn(d.kind(id), id) {
			t.Fatal(item)
		}
	}
	h.fail("manager", "CreateOrganization", nil, "AlreadyInOrganizationException")
	h.fail("manager", "CreateOrganizationalUnit", values{"ParentId": r, "Name": "Lab"}, "DuplicateOrganizationalUnitException")
	for _, c := range []struct {
		op   string
		args values
		code string
	}{
		{"ListChildren", values{"ParentId": r, "ChildType": "UNKNOWN"}, "InvalidInputException"},
		{"ListParents", values{"ChildId": r}, "InvalidInputException"}, {"ListParents", values{"ChildId": "111111111111"}, "ChildNotFoundException"},
		{"ListPolicies", values{"Filter": "TAG_POLICY"}, "InvalidInputException"}, {"ListPoliciesForTarget", values{"TargetId": u, "Filter": "TAG_POLICY"}, "InvalidInputException"}, {"ListPoliciesForTarget", values{"TargetId": "bad", "Filter": policyType}, "InvalidInputException"},
		{"ListPoliciesForTarget", values{"TargetId": "111111111111", "Filter": policyType}, "TargetNotFoundException"},
		{"ListOrganizationalUnitsForParent", values{"ParentId": "ou-test-12345678"}, "ParentNotFoundException"},
		{"DescribeOrganizationalUnit", values{"OrganizationalUnitId": "ou-test-12345678"}, "OrganizationalUnitNotFoundException"},
		{"DescribeAccount", values{"AccountId": "111111111111"}, "AccountNotFoundException"},
		{"DescribeCreateAccountStatus", values{"CreateAccountRequestId": "car-12345678"}, "CreateAccountStatusNotFoundException"},
		{"DescribePolicy", values{"PolicyId": "p-missing"}, "PolicyNotFoundException"}, {"DeletePolicy", pid, "InvalidInputException"},
		{"AttachPolicy", values{"PolicyId": managedPolicy, "TargetId": "q-bad"}, "InvalidInputException"},
		{"MoveAccount", values{"AccountId": a, "SourceParentId": r, "DestinationParentId": r}, "DuplicateAccountException"},
		{"MoveAccount", values{"AccountId": a, "SourceParentId": "ou-test-01234567", "DestinationParentId": u}, "SourceParentNotFoundException"},
		{"MoveAccount", values{"AccountId": a, "SourceParentId": r, "DestinationParentId": "ou-test-01234567"}, "DestinationParentNotFoundException"},
		{"MoveAccount", values{"AccountId": "111111111111", "SourceParentId": r, "DestinationParentId": u}, "AccountNotFoundException"},
		{"MoveAccount", values{"AccountId": payer, "SourceParentId": r, "DestinationParentId": u}, "InvalidInputException"},
		{"RemoveAccountFromOrganization", values{"AccountId": payer}, "MasterCannotLeaveOrganizationException"}, {"RemoveAccountFromOrganization", values{"AccountId": "111111111111"}, "AccountNotFoundException"},
		{"ListRoots", values{"MaxResults": int64(21)}, "InvalidInputException"}, {"ListRoots", values{"NextToken": "untrusted"}, "InvalidInputException"},
	} {
		h.fail("manager", c.op, c.args, c.code)
	}
	for i := 0; i < 32; i++ {
		name := fmt.Sprintf("SCP%d", i)
		id := h.policy(name, managedContent)
		att := values{"PolicyId": id, "TargetId": u}
		if i < 4 {
			h.ok("AttachPolicy", att)
		} else if i == 4 {
			h.fail("manager", "AttachPolicy", att, "ConstraintViolationException")
		}
	}
	if len(h.ok("ListPoliciesForTarget", values{"TargetId": u, "Filter": policyType})["Policies"].([]any)) != 5 {
		t.Fatal("attachment cap changed target")
	}
	h.fail("manager", "CreatePolicy", values{"Content": managedContent, "Name": "overflow", "Type": policyType}, "ConstraintViolationException")
	for _, sz := range []int64{1, 20} {
		got := h.ok("ListPolicies", values{"Filter": policyType, "MaxResults": sz})
		if int64(len(got["Policies"].([]any))) != sz || got["NextToken"] == nil {
			t.Fatal(got)
		}
	}
}
func TestMemberEnrollmentAndCorruptPolicyFailClosed(t *testing.T) {
	h := fixture(t)
	db := h.s.db
	for _, bad := range [][]string{{"invalid"}, {"plain=member"}, {"valid@example.test=simulator-admin"}, {"second@example.test=member"}, {"member@example.test=another"}} {
		if _, e := New(db, payer, bad, h.s.auth); e == nil {
			t.Fatal(bad)
		}
	}
	if _, e := New(nil, payer, nil, h.s.auth); e == nil {
		t.Fatal("nil database")
	}
	if _, e := New(db, "bad", nil, h.s.auth); e == nil {
		t.Fatal("invalid management")
	}
	if _, e := New(db, payer, []string{"member@example.test=member"}, h.s.auth); e != nil {
		t.Fatal(e)
	}
	if _, _, e := h.s.Invoke(h.Context(), "manager", "eu-west-1", "CreateOrganization", nil); e == nil {
		t.Fatal("wrong region")
	}
	_, root := h.start()
	account := h.account("member@example.test")
	q := values{"AccountId": account}
	h.call("member", "DescribeAccount", q)
	h.sql("UPDATE aws_org_policies SET content='invalid' WHERE id=?", managedPolicy)
	h.fail("member", "DescribeAccount", q, "")
	if h.current(account).ParentID != root {
		t.Fatal("incomplete reads changed owner")
	}
	h.sql("UPDATE aws_org_policies SET content=? WHERE id=?", managedContent, managedPolicy)
	h.call("member", "DescribeAccount", q)
	policy := h.policy("Transient", managedContent)
	p := values{"PolicyId": policy}
	h.fail("manager", "CreatePolicy", values{"Name": "Transient", "Type": policyType, "Content": managedContent}, "DuplicatePolicyException")
	h.sql("CREATE TRIGGER fail_attach BEFORE INSERT ON aws_org_attached BEGIN SELECT RAISE(IGNORE); END")
	h.fail("manager", "AttachPolicy", values{"PolicyId": policy, "TargetId": root}, "")
	if len(h.ok("ListTargetsForPolicy", p)["Targets"].([]any)) != 0 {
		t.Fatal("failure changed policy targets")
	}
	h.sql("DROP TRIGGER fail_attach")
	h.ok("AttachPolicy", values{"PolicyId": policy, "TargetId": root})
	h.ok("DetachPolicy", values{"PolicyId": policy, "TargetId": root})
	h.ok("DeletePolicy", p)
	h.fail("manager", "DescribePolicy", p, "PolicyNotFoundException")
}
