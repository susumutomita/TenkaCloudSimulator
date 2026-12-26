package catalog

import (
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"
)

func appStreamNewUser(name string) map[string]any {
	return map[string]any{"UserName": name, "AuthenticationType": "USERPOOL", "MessageAction": "SUPPRESS"}
}

func appStreamUserRef(op, name string) map[string]any {
	return map[string]any{"UserName": name, "AuthenticationType": "USERPOOL"}
}

func TestAppStreamUserPool(t *testing.T) {
	h, _ := appStreamHarness(t, filepath.Join(t.TempDir(), "state.db"))
	before := appStreamSnapshot(t, h.db)
	for name, c := range map[string]struct {
		input map[string]any
		code  string
	}{
		"welcome email":  {map[string]any{"UserName": "ana@example.com", "AuthenticationType": "USERPOOL"}, "OperationNotPermittedException"},
		"resend":         {with(appStreamNewUser("ana@example.com"), "MessageAction", "RESEND"), "OperationNotPermittedException"},
		"saml":           {with(appStreamNewUser("ana@example.com"), "AuthenticationType", "SAML"), "InvalidParameterCombinationException"},
		"control":        {with(appStreamNewUser("ana@example.com"), "FirstName", "A\u0000"), ""},
		"control name":   {appStreamNewUser("ana\u0001@example.com"), ""},
		"bad first name": {with(appStreamNewUser("ana@example.com"), "FirstName", "Ana!"), ""},
	} {
		if r := h.as("CreateUser", c.input); r.status != 400 || c.code != "" && r.code() != c.code {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if appStreamSnapshot(t, h.db) != before {
		t.Fatal("refused create stored a user")
	}
	h.asOK("CreateUser", with(appStreamNewUser("ana@example.com"), "FirstName", "Ana", "LastName", "Lima"))
	expect(t, h.as("CreateUser", appStreamNewUser("ana@example.com")), 400, "ResourceAlreadyExistsException")
	// "Users' email addresses are case-sensitive."
	h.asOK("CreateUser", appStreamNewUser("Ana@example.com"))
	users := h.asOK("DescribeUsers", map[string]any{"AuthenticationType": "USERPOOL"})["Users"].([]any)
	first := users[0].(map[string]any)
	if len(users) != 2 || first["UserName"] != "ana@example.com" || first["FirstName"] != "Ana" || first["Enabled"] != true || first["Status"] != "UNCONFIRMED" ||
		first["AuthenticationType"] != "USERPOOL" || first["CreatedTime"] != json.Number("1797154215.123") || first["Arn"] != nil {
		t.Fatal(users)
	}
	expect(t, h.as("DescribeUsers", map[string]any{"AuthenticationType": "API"}), 400, "InvalidParameterCombinationException")
	h.asOK("DisableUser", appStreamUserRef("DisableUser", "ana@example.com"))
	if u := h.asOK("DescribeUsers", map[string]any{"AuthenticationType": "USERPOOL"})["Users"].([]any)[0].(map[string]any); u["Enabled"] != false {
		t.Fatal(u)
	}
	h.asOK("EnableUser", appStreamUserRef("EnableUser", "ana@example.com"))
	for _, op := range []string{"EnableUser", "DisableUser", "DeleteUser"} {
		expect(t, h.as(op, appStreamUserRef(op, "ANA@example.com")), 400, "ResourceNotFoundException")
		expect(t, h.as(op, map[string]any{"UserName": "ana@example.com", "AuthenticationType": "SAML"}), 400, "")
	}
	h.asOK("DeleteUser", appStreamUserRef("DeleteUser", "Ana@example.com"))
	expect(t, h.as("DeleteUser", appStreamUserRef("DeleteUser", "Ana@example.com")), 400, "ResourceNotFoundException")
	// Fifty users per Region, the documented quota.
	for i := range 49 {
		h.asOK("CreateUser", appStreamNewUser(fmt.Sprintf("u%02d@example.com", i)))
	}
	expect(t, h.as("CreateUser", appStreamNewUser("late@example.com")), 400, "LimitExceededException")
	// Pages: the first page has no token, each token continues after the last user.
	seen := []string{}
	input := map[string]any{"AuthenticationType": "USERPOOL", "MaxResults": 20}
	for pages := 1; ; pages++ {
		page := h.asOK("DescribeUsers", input)
		for _, u := range page["Users"].([]any) {
			seen = append(seen, u.(map[string]any)["UserName"].(string))
		}
		token, ok := page["NextToken"].(string)
		if !ok {
			if pages != 3 {
				t.Fatalf("pages %d", pages)
			}
			break
		}
		input = map[string]any{"AuthenticationType": "USERPOOL", "MaxResults": 20, "NextToken": token}
	}
	if len(seen) != 50 || seen[0] != "ana@example.com" || seen[49] != "u48@example.com" {
		t.Fatal(len(seen), seen[0])
	}
	for _, token := range []string{"0", "x", "050", "50"} {
		expect(t, h.as("DescribeUsers", map[string]any{"AuthenticationType": "USERPOOL", "NextToken": token}), 400, "InvalidParameterCombinationException")
	}
	expect(t, h.as("DescribeUsers", map[string]any{"AuthenticationType": "USERPOOL", "MaxResults": 0}), 400, "InvalidParameterCombinationException")
	// A continuation with the largest MaxResults returns the rest instead of
	// overflowing the page end.
	if rest := h.asOK("DescribeUsers", map[string]any{"AuthenticationType": "USERPOOL", "MaxResults": int64(math.MaxInt64), "NextToken": "49"}); len(rest["Users"].([]any)) != 1 || rest["NextToken"] != nil {
		t.Fatal(rest)
	}
	// User operations name no resource in the service authorization reference.
	h.policy.calls = nil
	h.policy.deny = map[string]bool{"appstream:DeleteUser": true}
	before = appStreamSnapshot(t, h.db)
	expect(t, h.as("DeleteUser", appStreamUserRef("DeleteUser", "ana@example.com")), 403, "AccessDeniedException")
	expect(t, h.as("DeleteUser", appStreamUserRef("DeleteUser", "nobody@example.com")), 403, "AccessDeniedException")
	if appStreamSnapshot(t, h.db) != before || h.policy.calls[0] != "simulator-admin appstream:DeleteUser *" {
		t.Fatal(h.policy.calls)
	}
	h.policy.deny = map[string]bool{"appstream:DescribeUsers": true, "appstream:DescribeUserStackAssociations": true}
	expect(t, h.as("DescribeUsers", map[string]any{"AuthenticationType": "USERPOOL"}), 403, "AccessDeniedException")
	expect(t, h.as("DescribeUserStackAssociations", map[string]any{"UserName": "ana@example.com", "AuthenticationType": "USERPOOL"}), 403, "AccessDeniedException")
}

func TestAppStreamUserStackAssociations(t *testing.T) {
	h, _ := appStreamHarness(t, filepath.Join(t.TempDir(), "state.db"))
	h.asOK("CreateStack", map[string]any{"Name": "front"})
	h.asOK("CreateStack", map[string]any{"Name": "back"})
	for _, u := range []string{"ana@example.com", "bo@example.com"} {
		h.asOK("CreateUser", appStreamNewUser(u))
	}
	item := func(stack, user string) map[string]any {
		return map[string]any{"StackName": stack, "UserName": user, "AuthenticationType": "USERPOOL"}
	}
	r := h.asOK("BatchAssociateUserStack", map[string]any{"UserStackAssociations": []any{
		item("front", "ana@example.com"), item("front", "bo@example.com"), item("back", "ana@example.com"),
		item("absent", "ana@example.com"), item("front", "nobody@example.com"), item("front", "ana@example.com")}})
	errs := r["errors"].([]any)
	if len(errs) != 2 || errs[0].(map[string]any)["ErrorCode"] != "STACK_NOT_FOUND" || errs[1].(map[string]any)["ErrorCode"] != "USER_NAME_NOT_FOUND" ||
		errs[1].(map[string]any)["UserStackAssociation"].(map[string]any)["UserName"] != "nobody@example.com" {
		t.Fatal(r)
	}
	byStack := h.asOK("DescribeUserStackAssociations", map[string]any{"StackName": "front"})["UserStackAssociations"].([]any)
	if len(byStack) != 2 || byStack[0].(map[string]any)["UserName"] != "ana@example.com" {
		t.Fatal(byStack)
	}
	byUser := h.asOK("DescribeUserStackAssociations", map[string]any{"UserName": "ana@example.com", "AuthenticationType": "USERPOOL"})["UserStackAssociations"].([]any)
	if fmt.Sprint(byUser) != "[map[AuthenticationType:USERPOOL StackName:back UserName:ana@example.com] map[AuthenticationType:USERPOOL StackName:front UserName:ana@example.com]]" {
		t.Fatal(byUser)
	}
	both := h.asOK("DescribeUserStackAssociations", map[string]any{"StackName": "back", "UserName": "ana@example.com", "AuthenticationType": "USERPOOL"})["UserStackAssociations"].([]any)
	if len(both) != 1 {
		t.Fatal(both)
	}
	page := h.asOK("DescribeUserStackAssociations", map[string]any{"StackName": "front", "MaxResults": 1})
	if len(page["UserStackAssociations"].([]any)) != 1 || page["NextToken"] != "1" {
		t.Fatal(page)
	}
	if next := h.asOK("DescribeUserStackAssociations", map[string]any{"StackName": "front", "MaxResults": 1, "NextToken": "1"}); next["NextToken"] != nil ||
		next["UserStackAssociations"].([]any)[0].(map[string]any)["UserName"] != "bo@example.com" {
		t.Fatal(next)
	}
	for name, input := range map[string]map[string]any{
		"neither":      {},
		"user no type": {"UserName": "ana@example.com"},
		"saml":         {"UserName": "ana@example.com", "AuthenticationType": "SAML"},
	} {
		expect(t, h.as("DescribeUserStackAssociations", input), 400, "InvalidParameterCombinationException")
		_ = name
	}
	before := appStreamSnapshot(t, h.db)
	expect(t, h.as("BatchAssociateUserStack", map[string]any{"UserStackAssociations": []any{with(item("back", "bo@example.com"), "SendEmailNotification", true)}}), 400, "OperationNotPermittedException")
	expect(t, h.as("BatchAssociateUserStack", map[string]any{"UserStackAssociations": []any{item("ba\u0001ck", "bo@example.com")}}), 400, "InvalidParameterCombinationException")
	expect(t, h.as("BatchAssociateUserStack", map[string]any{"UserStackAssociations": []any{item("back", "bo@example.com"), with(item("back", "bo@example.com"), "AuthenticationType", "SAML")}}), 400, "InvalidParameterCombinationException")
	h.policy.deny = map[string]bool{"appstream:BatchAssociateUserStack arn:aws:appstream:us-east-1:000000000000:stack/back": true}
	h.policy.calls = nil
	expect(t, h.as("BatchAssociateUserStack", map[string]any{"UserStackAssociations": []any{item("front", "bo@example.com"), item("back", "bo@example.com")}}), 403, "AccessDeniedException")
	if strings.Join(h.policy.calls, ",") != "simulator-admin appstream:BatchAssociateUserStack arn:aws:appstream:us-east-1:000000000000:stack/back" {
		t.Fatal(h.policy.calls)
	}
	h.policy.deny = map[string]bool{}
	if appStreamSnapshot(t, h.db) != before {
		t.Fatal("refused batch changed state")
	}
	h.asOK("BatchAssociateUserStack", map[string]any{"UserStackAssociations": []any{with(item("back", "bo@example.com"), "SendEmailNotification", false)}})

	r = h.asOK("BatchDisassociateUserStack", map[string]any{"UserStackAssociations": []any{item("front", "ana@example.com"), item("absent", "ana@example.com")}})
	if errs := r["errors"].([]any); len(errs) != 1 || errs[0].(map[string]any)["ErrorCode"] != "STACK_NOT_FOUND" {
		t.Fatal(r)
	}
	// A deleted stack or user takes its assignments with it.
	h.asOK("DeleteStack", map[string]any{"Name": "back"})
	h.asOK("DeleteUser", appStreamUserRef("DeleteUser", "bo@example.com"))
	if all := h.asOK("DescribeUserStackAssociations", map[string]any{"StackName": "front"})["UserStackAssociations"].([]any); len(all) != 0 {
		t.Fatal(all)
	}
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_appstream_user_stacks").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}
