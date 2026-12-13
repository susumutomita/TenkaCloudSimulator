package catalog

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// workMailHarness serves WorkMail with a clock that has milliseconds, so a
// timestamp truncated to seconds would be noticed.
func workMailHarness(t *testing.T) (*harness, func(op string, input map[string]any) reply, string) {
	t.Helper()
	h := newHarness(t, workMail)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 345_000_000, time.UTC)
	call := func(op string, input map[string]any) reply { return h.json1("workmail", op, input) }
	created := call("CreateOrganization", map[string]any{"Alias": "Acme"})
	expect(t, created, 200, "")
	return h, call, str(created.body["OrganizationId"])
}

func workMailRows(t *testing.T, h *harness) string {
	t.Helper()
	var n int
	var docs string
	if err := h.db.QueryRow("SELECT count(*), coalesce(group_concat(document || generation, '|'), '') FROM aws_catalog_resources WHERE service='workmail'").Scan(&n, &docs); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(n, docs)
}

func workMailUserID(t *testing.T, call func(string, map[string]any) reply, org, name string) string {
	t.Helper()
	made := call("CreateUser", map[string]any{"OrganizationId": org, "Name": name, "DisplayName": "User " + name})
	expect(t, made, 200, "")
	return str(made.body["UserId"])
}

var workMailUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func TestWorkMailOrganizationIsActiveWithItsTestMailDomain(t *testing.T) {
	h, call, org := workMailHarness(t)
	got := call("DescribeOrganization", map[string]any{"OrganizationId": org})
	expect(t, got, 200, "")
	if got.body["State"] != "Active" || got.body["DefaultMailDomain"] != "acme.awsapps.com" || got.body["DirectoryId"] != nil || got.body["DirectoryType"] != nil {
		t.Fatalf("organization %v", got.body)
	}
	if !strings.Contains(got.raw, `"CompletedDate":1793966400.345`) {
		t.Fatalf("CompletedDate must be epoch seconds with milliseconds: %s", got.raw)
	}
	summary := items(t, call("ListOrganizations", map[string]any{}), "OrganizationSummaries")[0].(map[string]any)
	if summary["State"] != "Active" || summary["DefaultMailDomain"] != "acme.awsapps.com" {
		t.Fatalf("summary %v", summary)
	}
	_ = h
}

func TestWorkMailUserAndMailboxLifecycle(t *testing.T) {
	h, call, org := workMailHarness(t)
	id := workMailUserID(t, call, org, "alice")
	if !workMailUUID.MatchString(id) {
		t.Fatalf("UserId %q", id)
	}
	// A new user exists without a mailbox.
	for _, identifier := range []string{id, "alice"} {
		got := call("DescribeUser", map[string]any{"OrganizationId": org, "UserId": identifier})
		expect(t, got, 200, "")
		if got.body["UserId"] != id || got.body["Name"] != "alice" || got.body["State"] != "DISABLED" || got.body["UserRole"] != "USER" ||
			got.body["DisplayName"] != "User alice" || got.body["Email"] != nil || got.body["EnabledDate"] != nil || got.body["MailboxQuota"] != nil {
			t.Fatalf("new user %v", got.body)
		}
	}
	expect(t, call("GetMailboxDetails", map[string]any{"OrganizationId": org, "UserId": id}), 400, "EntityNotFoundException")
	expect(t, call("UpdateMailboxQuota", map[string]any{"OrganizationId": org, "UserId": id, "MailboxQuota": 10}), 400, "EntityStateException")
	expect(t, call("DeregisterFromWorkMail", map[string]any{"OrganizationId": org, "EntityId": id}), 400, "EntityStateException")

	// Enabling takes an address on the organization's mail domain.
	before := workMailRows(t, h)
	expect(t, call("RegisterToWorkMail", map[string]any{"OrganizationId": org, "EntityId": id, "Email": "alice@example.com"}), 400, "MailDomainNotFoundException")
	expect(t, call("RegisterToWorkMail", map[string]any{"OrganizationId": org, "EntityId": id, "Email": "alice@sub.acme.awsapps.com"}), 400, "MailDomainNotFoundException")
	if workMailRows(t, h) != before {
		t.Fatal("a refused registration changed state")
	}
	registered := call("RegisterToWorkMail", map[string]any{"OrganizationId": org, "EntityId": "alice", "Email": "alice@ACME.awsapps.com"})
	expect(t, registered, 200, "")
	if strings.TrimSpace(registered.raw) != "{}" {
		t.Fatalf("RegisterToWorkMail returns an empty JSON object: %q", registered.raw)
	}
	got := call("DescribeUser", map[string]any{"OrganizationId": org, "UserId": "alice@ACME.awsapps.com"})
	expect(t, got, 200, "")
	if got.body["State"] != "ENABLED" || got.body["Email"] != "alice@ACME.awsapps.com" || got.body["DisabledDate"] != nil {
		t.Fatalf("enabled user %v", got.body)
	}
	for _, member := range []string{"EnabledDate", "MailboxProvisionedDate"} {
		if !strings.Contains(got.raw, `"`+member+`":1793966400.345`) {
			t.Fatalf("%s must be epoch seconds with milliseconds: %s", member, got.raw)
		}
	}
	expect(t, call("RegisterToWorkMail", map[string]any{"OrganizationId": org, "EntityId": id, "Email": "other@acme.awsapps.com"}), 400, "EntityAlreadyRegisteredException")
	bob := workMailUserID(t, call, org, "bob")
	remote := call("CreateUser", map[string]any{"OrganizationId": org, "Name": "remote", "DisplayName": "R", "Role": "REMOTE_USER", "FirstName": "Re", "HiddenFromGlobalAddressList": true})
	expect(t, remote, 200, "")
	if got := call("DescribeUser", map[string]any{"OrganizationId": org, "UserId": "remote"}); got.body["UserRole"] != "REMOTE_USER" || got.body["FirstName"] != "Re" || got.body["HiddenFromGlobalAddressList"] != true {
		t.Fatalf("a created role and attributes: %v", got.body)
	}
	expect(t, call("DeleteUser", map[string]any{"OrganizationId": org, "UserId": "remote"}), 200, "")
	expect(t, call("RegisterToWorkMail", map[string]any{"OrganizationId": org, "EntityId": bob, "Email": "alice@ACME.awsapps.com"}), 400, "EmailAddressInUseException")
	expect(t, call("RegisterToWorkMail", map[string]any{"OrganizationId": org, "EntityId": bob, "Email": "ALICE@acme.AWSAPPS.com"}), 400, "EmailAddressInUseException")
	if got := call("DescribeUser", map[string]any{"OrganizationId": org, "UserId": "Alice@Acme.AwsApps.com"}); got.body["UserId"] != id {
		t.Fatalf("lookup by address ignores case: %s", got.raw)
	}
	expect(t, call("DescribeUser", map[string]any{"OrganizationId": org, "UserId": "ALICE"}), 400, "EntityNotFoundException")

	// The mailbox holds no mail; its quota is the 50 GB hard quota until changed.
	details := call("GetMailboxDetails", map[string]any{"OrganizationId": org, "UserId": "alice@ACME.awsapps.com"})
	expect(t, details, 200, "")
	if fmt.Sprint(details.body["MailboxQuota"]) != "51200" || fmt.Sprint(details.body["MailboxSize"]) != "0" {
		t.Fatalf("mailbox %s", details.raw)
	}
	expect(t, call("UpdateMailboxQuota", map[string]any{"OrganizationId": org, "UserId": id, "MailboxQuota": 51201}), 400, "InvalidParameterException")
	expect(t, call("UpdateMailboxQuota", map[string]any{"OrganizationId": org, "UserId": id, "MailboxQuota": 0}), 400, "")
	expect(t, call("UpdateMailboxQuota", map[string]any{"OrganizationId": org, "UserId": "alice", "MailboxQuota": 51200}), 200, "")
	expect(t, call("UpdateMailboxQuota", map[string]any{"OrganizationId": org, "UserId": id, "MailboxQuota": 1024}), 200, "")
	if details := call("GetMailboxDetails", map[string]any{"OrganizationId": org, "UserId": id}); fmt.Sprint(details.body["MailboxQuota"]) != "1024" {
		t.Fatalf("quota %s", details.raw)
	}

	// UpdateUser changes the attributes it is given and nothing else.
	expect(t, call("UpdateUser", map[string]any{"OrganizationId": org, "UserId": id, "DisplayName": "Alice A.", "JobTitle": "Ops", "HiddenFromGlobalAddressList": true, "Role": "REMOTE_USER"}), 200, "")
	got = call("DescribeUser", map[string]any{"OrganizationId": org, "UserId": id})
	if got.body["DisplayName"] != "Alice A." || got.body["JobTitle"] != "Ops" || got.body["HiddenFromGlobalAddressList"] != true || got.body["UserRole"] != "REMOTE_USER" || got.body["Email"] != "alice@ACME.awsapps.com" {
		t.Fatalf("updated user %v", got.body)
	}
	expect(t, call("UpdateUser", map[string]any{"OrganizationId": org, "UserId": id, "IdentityProviderUserId": ""}), 200, "")

	// An enabled user cannot be deleted; disabling removes the mailbox address.
	expect(t, call("DeleteUser", map[string]any{"OrganizationId": org, "UserId": id}), 400, "EntityStateException")
	h.now = h.now.Add(90 * time.Second)
	expect(t, call("DeregisterFromWorkMail", map[string]any{"OrganizationId": org, "EntityId": "alice@ACME.awsapps.com"}), 200, "")
	got = call("DescribeUser", map[string]any{"OrganizationId": org, "UserId": id})
	if got.body["State"] != "DISABLED" || got.body["Email"] != nil || !strings.Contains(got.raw, `"DisabledDate":1793966490.345`) ||
		!strings.Contains(got.raw, `"MailboxDeprovisionedDate":1793966490.345`) || !strings.Contains(got.raw, `"EnabledDate":1793966400.345`) {
		t.Fatalf("disabled user %s", got.raw)
	}
	expect(t, call("GetMailboxDetails", map[string]any{"OrganizationId": org, "UserId": id}), 400, "EntityNotFoundException")
	// The released address can be used again, and enabling again restores the mailbox.
	expect(t, call("RegisterToWorkMail", map[string]any{"OrganizationId": org, "EntityId": bob, "Email": "alice@ACME.awsapps.com"}), 200, "")
	expect(t, call("RegisterToWorkMail", map[string]any{"OrganizationId": org, "EntityId": id, "Email": "alice2@acme.awsapps.com"}), 200, "")
	got = call("DescribeUser", map[string]any{"OrganizationId": org, "UserId": id})
	if got.body["State"] != "ENABLED" || got.body["DisabledDate"] != nil || got.body["MailboxDeprovisionedDate"] != nil {
		t.Fatalf("re-enabled user %v", got.body)
	}
	if details := call("GetMailboxDetails", map[string]any{"OrganizationId": org, "UserId": id}); fmt.Sprint(details.body["MailboxQuota"]) != "1024" {
		t.Fatalf("the quota survives a disable and enable: %s", details.raw)
	}
	expect(t, call("DeregisterFromWorkMail", map[string]any{"OrganizationId": org, "EntityId": id}), 200, "")

	// DeleteUser takes the ID or the user name, not the email address.
	expect(t, call("DeregisterFromWorkMail", map[string]any{"OrganizationId": org, "EntityId": bob}), 200, "")
	expect(t, call("DeleteUser", map[string]any{"OrganizationId": org, "UserId": "alice"}), 200, "")
	expect(t, call("DescribeUser", map[string]any{"OrganizationId": org, "UserId": id}), 400, "EntityNotFoundException")
	before = workMailRows(t, h)
	expect(t, call("DeleteUser", map[string]any{"OrganizationId": org, "UserId": "alice"}), 200, "")
	if workMailRows(t, h) != before {
		t.Fatal("deleting a missing user changed state")
	}
	expect(t, call("DeleteUser", map[string]any{"OrganizationId": org, "UserId": bob}), 200, "")
	if users := items(t, call("ListUsers", map[string]any{"OrganizationId": org}), "Users"); len(users) != 0 {
		t.Fatalf("users after delete %v", users)
	}
}

func TestWorkMailUserInputIsRefusedWithoutSideEffects(t *testing.T) {
	h, call, org := workMailHarness(t)
	id := workMailUserID(t, call, org, "alice")
	before := workMailRows(t, h)
	refused := rand.Text() // generated per run; never a stored credential
	for name, input := range map[string]map[string]any{
		"password":         {"Name": "p", "DisplayName": "P", "Password": refused},
		"identity center":  {"Name": "i", "DisplayName": "I", "IdentityProviderUserId": "12345678-1234-1234-1234-123456789012"},
		"system user role": {"Name": "s", "DisplayName": "S", "Role": "SYSTEM_USER"},
		"resource role":    {"Name": "r", "DisplayName": "R", "Role": "RESOURCE"},
		"control in name":  {"Name": "a\x00b", "DisplayName": "X"},
		"control display":  {"Name": "c", "DisplayName": "line\nbreak"},
		"delete character": {"Name": "d", "DisplayName": "x\x7f"},
		"control in city":  {"Name": "e", "DisplayName": "E", "City": "a\tb"},
		"bad role":         {"Name": "f", "DisplayName": "F", "Role": "ADMIN"},
		"no display name":  {"Name": "g"},
		"name too long":    {"Name": strings.Repeat("n", 65), "DisplayName": "N"},
	} {
		input["OrganizationId"] = org
		if r := call("CreateUser", input); r.status != 400 {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	expect(t, call("CreateUser", map[string]any{"OrganizationId": org, "Name": "alice", "DisplayName": "again"}), 400, "NameAvailabilityException")
	expect(t, call("UpdateUser", map[string]any{"OrganizationId": org, "UserId": id, "IdentityProviderUserId": "12345678-1234-1234-1234-123456789012"}), 400, "InvalidParameterException")
	expect(t, call("UpdateUser", map[string]any{"OrganizationId": org, "UserId": id, "Role": "SYSTEM_USER"}), 400, "InvalidParameterException")
	expect(t, call("UpdateUser", map[string]any{"OrganizationId": org, "UserId": id, "Office": "a\x01b"}), 400, "InvalidParameterException")
	expect(t, call("UpdateUser", map[string]any{"OrganizationId": org, "UserId": "nobody", "Office": "x"}), 400, "EntityNotFoundException")
	expect(t, call("RegisterToWorkMail", map[string]any{"OrganizationId": org, "EntityId": id, "Email": "not-an-address"}), 400, "")
	expect(t, call("RegisterToWorkMail", map[string]any{"OrganizationId": org, "EntityId": "nobody", "Email": "n@acme.awsapps.com"}), 400, "EntityNotFoundException")
	expect(t, call("DescribeUser", map[string]any{"OrganizationId": org, "UserId": "nobody"}), 400, "EntityNotFoundException")
	if workMailRows(t, h) != before {
		t.Fatal("a refused call changed state")
	}
}

func TestWorkMailOrganizationGatesUserOperations(t *testing.T) {
	h, call, org := workMailHarness(t)
	missing := "m-" + strings.Repeat("0", 32)
	for _, c := range []struct {
		op    string
		input map[string]any
	}{
		{"CreateUser", map[string]any{"Name": "a", "DisplayName": "A"}}, {"ListUsers", map[string]any{}},
		{"DescribeUser", map[string]any{"UserId": "a"}}, {"UpdateUser", map[string]any{"UserId": "a"}}, {"DeleteUser", map[string]any{"UserId": "a"}},
		{"RegisterToWorkMail", map[string]any{"EntityId": "a", "Email": "a@acme.awsapps.com"}}, {"DeregisterFromWorkMail", map[string]any{"EntityId": "a"}},
		{"GetMailboxDetails", map[string]any{"UserId": "a"}}, {"UpdateMailboxQuota", map[string]any{"UserId": "a", "MailboxQuota": 5}},
	} {
		input := map[string]any{"OrganizationId": missing}
		for k, v := range c.input {
			input[k] = v
		}
		expect(t, call(c.op, input), 400, "OrganizationNotFoundException")
		// Another Region's organization is not found here.
		input["OrganizationId"] = org
		other := h.jsonIn("ap-northeast-1", "workmail", c.op, input)
		expect(t, other, 400, "OrganizationNotFoundException")
	}
	// An organization an earlier release stored stays in state Creating, and its users cannot be managed.
	legacy := "m-" + strings.Repeat("a", 32)
	workMailLegacyOrganization(t, h, legacy)
	expect(t, call("CreateUser", map[string]any{"OrganizationId": legacy, "Name": "a", "DisplayName": "A"}), 400, "OrganizationStateException")
	expect(t, call("ListUsers", map[string]any{"OrganizationId": legacy}), 400, "OrganizationStateException")
	got := call("DescribeOrganization", map[string]any{"OrganizationId": legacy})
	if got.body["State"] != "Creating" || got.body["DefaultMailDomain"] != nil {
		t.Fatalf("an earlier organization is reported as stored: %v", got.body)
	}
	expect(t, call("DeleteOrganization", map[string]any{"OrganizationId": legacy, "DeleteDirectory": true}), 200, "")
}

// workMailLegacyOrganization writes an organization exactly as the previous
// release stored it: state Creating and no mail domain or completion date.
func workMailLegacyOrganization(t *testing.T, h *harness, id string) {
	t.Helper()
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	seq, err := nextSeq(tx)
	if err != nil {
		t.Fatal(err)
	}
	arn := "arn:aws:workmail:us-east-1:000000000000:organization/" + id
	if err := insertRow(tx, row{Service: "workmail", Region: "us-east-1", Kind: "organization", ID: id, Name: "legacy", ARN: arn, Tags: map[string]string{}, Seq: seq,
		Document: map[string]any{"OrganizationId": id, "ARN": arn, "Alias": "legacy", "State": "Creating", "InteroperabilityEnabled": false}}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestWorkMailUserAuthorization(t *testing.T) {
	h, call, org := workMailHarness(t)
	id := workMailUserID(t, call, org, "alice")
	arn := "arn:aws:workmail:us-east-1:000000000000:organization/" + org
	missing := "m-" + strings.Repeat("0", 32)
	missingARN := "arn:aws:workmail:us-east-1:000000000000:organization/" + missing
	cases := map[string]map[string]any{
		"CreateUser": {"Name": "z", "DisplayName": "Z"}, "ListUsers": {}, "DescribeUser": {"UserId": id}, "UpdateUser": {"UserId": id, "Office": "x"},
		"RegisterToWorkMail": {"EntityId": id, "Email": "alice@acme.awsapps.com"}, "GetMailboxDetails": {"UserId": id},
		"UpdateMailboxQuota": {"UserId": id, "MailboxQuota": 5}, "DeregisterFromWorkMail": {"EntityId": id}, "DeleteUser": {"UserId": "z"},
	}
	order := []string{"CreateUser", "ListUsers", "DescribeUser", "UpdateUser", "RegisterToWorkMail", "GetMailboxDetails", "UpdateMailboxQuota", "DeregisterFromWorkMail", "DeleteUser"}
	input := func(op, organization string) map[string]any {
		out := map[string]any{"OrganizationId": organization}
		for k, v := range cases[op] {
			out[k] = v
		}
		return out
	}
	for _, op := range order {
		action := "workmail:" + op
		// Denied first, on the stored and on a missing organization alike, with nothing changed.
		before := workMailRows(t, h)
		h.policy.deny[action] = true
		for _, organization := range []string{org, missing} {
			r := call(op, input(op, organization))
			expect(t, r, 403, "AccessDeniedException")
			if r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" {
				t.Fatalf("%s decision %q", op, r.header.Get("X-Simulator-IAM-Decision"))
			}
		}
		delete(h.policy.deny, action)
		h.policy.deny[action+" "+arn] = true
		expect(t, call(op, input(op, org)), 403, "AccessDeniedException")
		delete(h.policy.deny, action+" "+arn)
		allow := h.engine.cfg.Authorize
		h.engine.cfg.Authorize = func(ctx context.Context, principal, a, resource string) (string, error) {
			if a == action {
				return "implicit-deny", nil
			}
			return allow(ctx, principal, a, resource)
		}
		expect(t, call(op, input(op, org)), 403, "AccessDeniedException")
		h.engine.cfg.Authorize = allow
		if workMailRows(t, h) != before {
			t.Fatalf("a denied %s changed state", op)
		}
		// A deny on another organization does not apply; exactly the operation's own action is checked, on the organization.
		h.policy.deny[action+" "+missingARN] = true
		h.policy.calls = nil
		expect(t, call(op, input(op, org)), 200, "")
		delete(h.policy.deny, action+" "+missingARN)
		if len(h.policy.calls) != 1 || h.policy.calls[0] != "simulator-admin "+action+" "+arn {
			t.Fatalf("%s authorization: %v", op, h.policy.calls)
		}
	}
}

func TestWorkMailListUsersPagesAndFilters(t *testing.T) {
	_, call, org := workMailHarness(t)
	ids := []string{}
	for _, name := range []string{"ann", "anna", "bert", "bob", "carl"} {
		ids = append(ids, workMailUserID(t, call, org, name))
	}
	expect(t, call("RegisterToWorkMail", map[string]any{"OrganizationId": org, "EntityId": "anna", "Email": "anna@acme.awsapps.com"}), 200, "")
	names := func(r reply) []string {
		out := []string{}
		for _, u := range items(t, r, "Users") {
			out = append(out, str(u.(map[string]any)["Name"]))
		}
		return out
	}
	// Every user once, in creation order, two per page.
	seen, token, pages := []string{}, "", 0
	for {
		input := map[string]any{"OrganizationId": org, "MaxResults": 2}
		if token != "" {
			input["NextToken"] = token
		}
		r := call("ListUsers", input)
		expect(t, r, 200, "")
		seen = append(seen, names(r)...)
		pages++
		token = str(r.body["NextToken"])
		if token == "" {
			break
		}
	}
	if strings.Join(seen, ",") != "ann,anna,bert,bob,carl" || pages != 3 {
		t.Fatalf("pages %d %v", pages, seen)
	}
	first := call("ListUsers", map[string]any{"OrganizationId": org, "MaxResults": 2})
	next := str(first.body["NextToken"])
	// A token belongs to the request that issued it.
	expect(t, call("ListUsers", map[string]any{"OrganizationId": org, "NextToken": next, "Filters": map[string]any{"State": "DISABLED"}}), 400, "InvalidParameterException")
	expect(t, call("ListUsers", map[string]any{"OrganizationId": org, "NextToken": "not-a-token"}), 400, "InvalidParameterException")
	other := call("CreateOrganization", map[string]any{"Alias": "other"})
	expect(t, call("ListUsers", map[string]any{"OrganizationId": str(other.body["OrganizationId"]), "NextToken": next}), 400, "InvalidParameterException")
	expect(t, call("ListUsers", map[string]any{"OrganizationId": org, "MaxResults": 101}), 400, "")

	for filters, want := range map[string]map[string]any{
		"ann,anna":               {"UsernamePrefix": "an"},
		"bert,bob":               {"DisplayNamePrefix": "User b"},
		"anna":                   {"PrimaryEmailPrefix": "anna@"},
		"ann,bert,bob,carl":      {"State": "DISABLED"},
		"anna ":                  {"State": "ENABLED", "UsernamePrefix": "a"},
		"":                       {"IdentityProviderUserIdPrefix": "1234"},
		"ann,anna,bert,bob,carl": {},
		"none":                   {"UsernamePrefix": "An"},
	} {
		got := strings.Join(names(call("ListUsers", map[string]any{"OrganizationId": org, "Filters": want})), ",")
		expected := strings.TrimSpace(filters)
		if expected == "none" {
			expected = ""
		}
		if got != expected {
			t.Fatalf("filters %v: %q, want %q", want, got, expected)
		}
	}
	summary := items(t, call("ListUsers", map[string]any{"OrganizationId": org, "Filters": map[string]any{"State": "ENABLED"}}), "Users")[0].(map[string]any)
	if summary["Id"] != ids[1] || summary["Email"] != "anna@acme.awsapps.com" || summary["UserRole"] != "USER" || summary["EnabledDate"] == nil {
		t.Fatalf("summary %v", summary)
	}
}

func TestWorkMailUsersSurviveARestartStayInTheirRegionAndGoWithTheOrganization(t *testing.T) {
	h, call, org := workMailHarness(t)
	id := workMailUserID(t, call, org, "alice")
	expect(t, call("RegisterToWorkMail", map[string]any{"OrganizationId": org, "EntityId": id, "Email": "alice@acme.awsapps.com"}), 200, "")
	expect(t, call("UpdateMailboxQuota", map[string]any{"OrganizationId": org, "UserId": id, "MailboxQuota": 2048}), 200, "")
	page := call("ListUsers", map[string]any{"OrganizationId": org, "MaxResults": 1})
	workMailUserID(t, call, org, "bob")
	page = call("ListUsers", map[string]any{"OrganizationId": org, "MaxResults": 1})
	token := str(page.body["NextToken"])
	reopened, err := New(h.db, h.engine.cfg, []*Service{workMail})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	got := call("DescribeUser", map[string]any{"OrganizationId": org, "UserId": "alice@acme.awsapps.com"})
	if got.body["State"] != "ENABLED" || got.body["UserId"] != id {
		t.Fatalf("after restart %v", got.body)
	}
	if details := call("GetMailboxDetails", map[string]any{"OrganizationId": org, "UserId": id}); fmt.Sprint(details.body["MailboxQuota"]) != "2048" {
		t.Fatalf("quota after restart %s", details.raw)
	}
	if next := call("ListUsers", map[string]any{"OrganizationId": org, "MaxResults": 1, "NextToken": token}); strings.Join([]string{str(items(t, next, "Users")[0].(map[string]any)["Name"])}, "") != "bob" {
		t.Fatalf("a token issued before the restart continues: %s", next.raw)
	}
	// The other Region holds no organization of that ID.
	expect(t, h.jsonIn("ap-northeast-1", "workmail", "DescribeUser", map[string]any{"OrganizationId": org, "UserId": id}), 400, "OrganizationNotFoundException")
	// Deleting the organization deletes its users.
	expect(t, call("DeleteOrganization", map[string]any{"OrganizationId": org, "DeleteDirectory": true, "ForceDelete": true}), 200, "")
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='workmail' AND kind='user'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("users left after the organization: %d %v", n, err)
	}
}

func TestWorkMailUserQuotaAndConcurrency(t *testing.T) {
	h, call, org := workMailHarness(t)
	// Concurrent creates of one name: exactly one succeeds, the rest are refused, none fails.
	var wg sync.WaitGroup
	results := make([]reply, 16)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = call("CreateUser", map[string]any{"OrganizationId": org, "Name": "same", "DisplayName": "S"})
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, r := range results {
		switch {
		case r.status == 200:
			ok++
		case r.code() != "NameAvailabilityException":
			t.Fatalf("concurrent create: %d %s", r.status, r.raw)
		}
	}
	if ok != 1 {
		t.Fatalf("%d concurrent creates of one name succeeded", ok)
	}
	// Concurrent registrations of one address to different users: exactly one wins.
	users := []string{}
	for i := 0; i < 8; i++ {
		users = append(users, workMailUserID(t, call, org, fmt.Sprintf("u%d", i)))
	}
	for i := range users {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = call("RegisterToWorkMail", map[string]any{"OrganizationId": org, "EntityId": users[i], "Email": "shared@acme.awsapps.com"})
		}(i)
	}
	wg.Wait()
	ok = 0
	for _, r := range results[:len(users)] {
		switch {
		case r.status == 200:
			ok++
		case r.code() != "EmailAddressInUseException":
			t.Fatalf("concurrent register: %d %s", r.status, r.raw)
		}
	}
	if ok != 1 {
		t.Fatalf("%d concurrent registrations of one address succeeded", ok)
	}
	// The documented default quota of 1,000 users per organization.
	for i := len(users) + 1; i < workMailUserLimit; i++ {
		workMailUserID(t, call, org, fmt.Sprintf("q%d", i))
	}
	before := workMailRows(t, h)
	over := call("CreateUser", map[string]any{"OrganizationId": org, "Name": "overflow", "DisplayName": "O"})
	if over.status != 400 || over.code() != "InvalidParameterException" || !strings.Contains(over.raw, "1000") {
		t.Fatalf("the 1,001st user: %d %s", over.status, over.raw)
	}
	if workMailRows(t, h) != before {
		t.Fatal("a refused create changed state")
	}
	if n := len(items(t, call("ListUsers", map[string]any{"OrganizationId": org, "MaxResults": 100}), "Users")); n != 100 {
		t.Fatalf("page of %d", n)
	}
	expect(t, call("DeregisterFromWorkMail", map[string]any{"OrganizationId": org, "EntityId": "same"}), 400, "EntityStateException")
	expect(t, call("DeleteUser", map[string]any{"OrganizationId": org, "UserId": "same"}), 200, "")
	workMailUserID(t, call, org, "after-delete")
}

// workMailFaultSetup prepares an organization with a disabled user "dis" and
// an enabled user "on" on a database whose driver can fail any storage
// operation, and returns one WorkMail request to run against it.
func workMailFaultSetup(op string, input map[string]any) func(t *testing.T, db *sql.DB) func(context.Context) error {
	return func(t *testing.T, db *sql.DB) func(context.Context) error {
		e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
			Authorize: (&policy{deny: map[string]bool{}}).authorize, Now: func() time.Time { return time.Date(2026, 11, 6, 12, 0, 0, 345_000_000, time.UTC) }}, []*Service{workMail})
		if err != nil {
			t.Fatal(err)
		}
		send := func(ctx context.Context, op string, input map[string]any) (map[string]any, error) {
			data, _ := json.Marshal(input)
			req := httptest.NewRequest("POST", "/", strings.NewReader(string(data))).WithContext(ctx)
			req.Header.Set("X-Amz-Target", "WorkMailService."+op)
			req.Header.Set("Content-Type", "application/x-amz-json-1.1")
			sign(req, "workmail", "us-east-1")
			recorder := httptest.NewRecorder()
			e.ServeHTTP(recorder, req)
			out := map[string]any{}
			_ = json.Unmarshal(recorder.Body.Bytes(), &out)
			if recorder.Code != 200 {
				return out, fmt.Errorf("%s: status %d: %s", op, recorder.Code, recorder.Body.String())
			}
			return out, nil
		}
		org, err := send(context.Background(), "CreateOrganization", map[string]any{"Alias": "faults"})
		if err != nil {
			t.Fatal(err)
		}
		id := org["OrganizationId"].(string)
		for _, step := range []struct {
			op    string
			input map[string]any
		}{
			{"CreateUser", map[string]any{"Name": "dis", "DisplayName": "D"}}, {"CreateUser", map[string]any{"Name": "on", "DisplayName": "O"}},
			{"RegisterToWorkMail", map[string]any{"EntityId": "on", "Email": "on@faults.awsapps.com"}},
		} {
			step.input["OrganizationId"] = id
			if _, err := send(context.Background(), step.op, step.input); err != nil {
				t.Fatal(err)
			}
		}
		return func(ctx context.Context) error {
			request := map[string]any{"OrganizationId": id}
			for k, v := range input {
				request[k] = v
			}
			_, err := send(ctx, op, request)
			return err
		}
	}
}

func TestWorkMailUserWritesAreAtomicUnderStorageFaults(t *testing.T) {
	for _, c := range []struct {
		op    string
		input map[string]any
	}{
		{"CreateUser", map[string]any{"Name": "new", "DisplayName": "N"}},
		{"RegisterToWorkMail", map[string]any{"EntityId": "dis", "Email": "dis@faults.awsapps.com"}},
		{"DeregisterFromWorkMail", map[string]any{"EntityId": "on"}},
		{"UpdateMailboxQuota", map[string]any{"UserId": "on", "MailboxQuota": 10}},
		{"UpdateUser", map[string]any{"UserId": "dis", "Office": "x"}},
		{"DeleteUser", map[string]any{"UserId": "dis"}},
	} {
		setup := workMailFaultSetup(c.op, c.input)
		t.Run(c.op+" leaves no partial write", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
		t.Run(c.op+" succeeds on retry", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setup) })
	}
	for _, op := range []string{"ListUsers", "DescribeUser", "GetMailboxDetails"} {
		input := map[string]any{"UserId": "on"}
		if op == "ListUsers" {
			input = map[string]any{}
		}
		t.Run(op+" reports a storage failure", func(t *testing.T) { sweepFaultsMode(t, faultReported, workMailFaultSetup(op, input)) })
	}
	// Deleting the organization removes its users in the same transaction.
	setup := workMailFaultSetup("DeleteOrganization", map[string]any{"DeleteDirectory": true, "ForceDelete": true})
	t.Run("DeleteOrganization leaves no partial write", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
}
