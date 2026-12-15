package catalog

import (
	"fmt"
	"strings"
	"testing"
)

func gdAccount(id, email string) map[string]any {
	return map[string]any{"accountId": id, "email": email}
}

func TestGuardDutyMembersLifecycleAndUnprocessedAccounts(t *testing.T) {
	h := guardDutyHarness(t)
	detector := h.gdDetector("us-east-1")
	base := "/detector/" + detector + "/member"
	created := h.gd("POST", base, map[string]any{"accountDetails": []any{
		gdAccount("111111111111", "one@example.com"), gdAccount("000000000000", "self@example.com"), gdAccount("111111111111", "again@example.com"), gdAccount("222222222222", "two@example.org"),
	}})
	expect(t, created, 200, "")
	unprocessed := created.body["unprocessedAccounts"].([]any)
	if len(unprocessed) != 2 || unprocessed[0].(map[string]any)["accountId"] != "000000000000" || unprocessed[1].(map[string]any)["accountId"] != "111111111111" ||
		!strings.Contains(unprocessed[0].(map[string]any)["result"].(string), "administrator account and member account") {
		t.Fatalf("unprocessed %v", unprocessed)
	}
	got := h.gd("POST", base+"/get", map[string]any{"accountIds": []any{"222222222222", "333333333333", "111111111111", "222222222222"}})
	expect(t, got, 200, "")
	members := got.body["members"].([]any)
	if len(members) != 2 || len(got.body["unprocessedAccounts"].([]any)) != 1 {
		t.Fatalf("get members %v", got.body)
	}
	one := members[1].(map[string]any)
	if one["accountId"] != "111111111111" || one["email"] != "one@example.com" || one["relationshipStatus"] != "Created" || one["masterId"] != "000000000000" ||
		one["administratorId"] != "000000000000" || one["updatedAt"] != "2026-11-06T12:00:00.123Z" {
		t.Fatalf("member %v", one)
	}
	if _, ok := one["invitedAt"]; ok {
		t.Fatalf("no invitation was sent: %v", one)
	}
	// Created members are not associated, so the default list is empty.
	listed := h.gd("GET", base, nil)
	expect(t, listed, 200, "")
	if len(listed.body["members"].([]any)) != 0 {
		t.Fatalf("default ListMembers %v", listed.body)
	}
	if listed := h.gd("GET", base+"?onlyAssociated=true", nil); len(listed.body["members"].([]any)) != 0 {
		t.Fatalf("associated %v", listed.body)
	}
	expect(t, h.gd("GET", base+"?onlyAssociated=yes", nil), 400, "BadRequestException")
	page := h.gd("GET", base+"?onlyAssociated=false&maxResults=1", nil)
	expect(t, page, 200, "")
	token := page.body["nextToken"].(string)
	if page.body["members"].([]any)[0].(map[string]any)["accountId"] != "111111111111" {
		t.Fatalf("first page %v", page.body)
	}
	expect(t, h.gd("GET", base+"?onlyAssociated=true&maxResults=1&nextToken="+token, nil), 400, "BadRequestException")
	second := h.gd("GET", base+"?onlyAssociated=false&maxResults=1&nextToken="+token, nil)
	expect(t, second, 200, "")
	if second.body["members"].([]any)[0].(map[string]any)["accountId"] != "222222222222" || second.body["nextToken"] != nil {
		t.Fatalf("second page %v", second.body)
	}
	deleted := h.gd("POST", base+"/delete", map[string]any{"accountIds": []any{"111111111111", "333333333333"}})
	expect(t, deleted, 200, "")
	if u := deleted.body["unprocessedAccounts"].([]any); len(u) != 1 || u[0].(map[string]any)["accountId"] != "333333333333" {
		t.Fatalf("delete unprocessed %v", u)
	}
	if n := gdCount(t, h.db, "aws_guardduty_members"); n != 1 {
		t.Fatalf("members left %d", n)
	}
	// Members belong to the detector of their Region.
	tokyo := h.gdDetector("ap-northeast-1")
	if got := h.gdIn("ap-northeast-1", "GET", "/detector/"+tokyo+"/member?onlyAssociated=false", nil); len(got.body["members"].([]any)) != 0 {
		t.Fatalf("Region isolation %v", got.body)
	}
	expect(t, h.gdIn("ap-northeast-1", "POST", base+"/get", map[string]any{"accountIds": []any{"222222222222"}}), 400, "BadRequestException")
}

func TestGuardDutyMemberValidationRefusesTheWholeRequest(t *testing.T) {
	h := guardDutyHarness(t)
	detector := h.gdDetector("us-east-1")
	base := "/detector/" + detector + "/member"
	for _, email := range []string{
		"a@b.co",                           // valid minimum, checked below
		"a@b.c",                            // shorter than 6
		strings.Repeat("a", 59) + "@b.com", // longer than 64
		"ab@c@d.com",                       // two @
		"abcdef.com",                       // no @
		"ä1@example.com",                   // not 7-bit ASCII
		"a b@example.com",                  // whitespace in the local name
		"a(b@example.com",                  // forbidden local character
		"a%b@example.com",                  // forbidden local character
		".ab@example.com",                  // local name begins with a dot
		"ab@exa_mple.com",                  // forbidden domain character
		"ab@.example.com",                  // domain begins with a dot
		"ab@example.com-",                  // domain ends with a hyphen
		"ab@examplecom",                    // domain without a dot
		"@abcdexample.com",                 // empty local name
	} {
		r := h.gd("POST", base, map[string]any{"accountDetails": []any{gdAccount("111111111111", "one@example.com"), gdAccount("222222222222", email)}})
		if email == "a@b.co" {
			expect(t, r, 200, "")
			expect(t, h.gd("POST", base+"/delete", map[string]any{"accountIds": []any{"111111111111", "222222222222"}}), 200, "")
			continue
		}
		if r.status != 400 || r.code() != "BadRequestException" {
			t.Fatalf("email %q accepted: %d %s", email, r.status, r.raw)
		}
	}
	expect(t, h.gd("POST", base, map[string]any{"accountDetails": []any{gdAccount("11111111111a", "one@example.com")}}), 400, "BadRequestException")
	if n := gdCount(t, h.db, "aws_guardduty_members"); n != 0 {
		t.Fatalf("refused requests stored %d members", n)
	}
}

func TestGuardDutyMemberQuotaIsDocumentedFiveThousand(t *testing.T) {
	h := guardDutyHarness(t)
	detector := h.gdDetector("us-east-1")
	arn := "arn:aws:guardduty:us-east-1:000000000000:detector/" + detector
	for i := 0; i < guardDutyMemberLimit-1; i++ {
		inject(t, h.db, fmt.Sprintf("INSERT INTO aws_guardduty_members(detector_arn,account_id,email,updated_ms) VALUES('%s','%012d','m@example.com',0)", arn, 100000+i))
	}
	base := "/detector/" + detector + "/member"
	expect(t, h.gd("POST", base, map[string]any{"accountDetails": []any{gdAccount("900000000001", "a@example.com"), gdAccount("900000000002", "b@example.com")}}), 400, "BadRequestException")
	if n := gdCount(t, h.db, "aws_guardduty_members"); n != guardDutyMemberLimit-1 {
		t.Fatalf("refused request stored members: %d", n)
	}
	// An existing member does not count twice.
	expect(t, h.gd("POST", base, map[string]any{"accountDetails": []any{gdAccount("000000100000", "a@example.com"), gdAccount("900000000001", "a@example.com")}}), 200, "")
	if n := gdCount(t, h.db, "aws_guardduty_members"); n != guardDutyMemberLimit {
		t.Fatalf("members %d", n)
	}
}

// GetMembers and DeleteMembers refuse what is not an account ID, as
// CreateMembers does, and OnlyAssociated is the lowercase text true or false.
func TestGuardDutyMemberReadsRefuseInvalidAccountIDs(t *testing.T) {
	h := guardDutyHarness(t)
	detector := h.gdDetector("us-east-1")
	base := "/detector/" + detector + "/member"
	expect(t, h.gd("POST", base, map[string]any{"accountDetails": []any{gdAccount("111111111111", "one@example.com")}}), 200, "")
	for _, path := range []string{"/get", "/delete"} {
		expect(t, h.gd("POST", base+path, map[string]any{"accountIds": []any{"111111111111", "abcdefghijkl"}}), 400, "BadRequestException")
	}
	if n := gdCount(t, h.db, "aws_guardduty_members"); n != 1 {
		t.Fatalf("a refused delete removed members: %d left", n)
	}
	for _, value := range []string{"TRUE", "False", "1"} {
		expect(t, h.gd("GET", base+"?onlyAssociated="+value, nil), 400, "BadRequestException")
	}
}
