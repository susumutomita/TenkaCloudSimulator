package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/organizations"
)

// detectiveIn sends one Detective request signed for a Region.
func (h *harness) detectiveIn(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, h.binding("detective").signingName(), region)
	return h.do(req)
}

func (h *harness) detective(path string, input any) reply {
	h.t.Helper()
	return h.detectiveIn("us-east-1", "POST", path, input)
}

// detectiveHarness starts Detective beside a local Organizations ledger and
// returns a function that creates a ledger account and reports its ID.
func detectiveHarness(t *testing.T) (*harness, func(email string) string) {
	t.Helper()
	h := newHarness(t, detective)
	// A clock with milliseconds, so a timestamp cut to seconds is noticed.
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	allow := func(context.Context, string) (func(string, string) string, error) {
		return func(string, string) string { return "allowed" }, nil
	}
	org, err := organizations.New(h.db, h.engine.cfg.Account, nil, allow)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); org.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	call := func(op string, input map[string]any) map[string]any {
		t.Helper()
		out, code, err := org.Invoke(t.Context(), "management", "us-east-1", op, input)
		if err != nil {
			t.Fatalf("%s returned %s %v", op, code, err)
		}
		return out
	}
	created := false
	return h, func(email string) string {
		t.Helper()
		if !created {
			call("CreateOrganization", map[string]any{})
			created = true
		}
		job := call("CreateAccount", map[string]any{"Email": email, "AccountName": "Member"})["CreateAccountStatus"].(map[string]any)["Id"]
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			status := call("DescribeCreateAccountStatus", map[string]any{"CreateAccountRequestId": job})["CreateAccountStatus"].(map[string]any)
			if id, ok := status["AccountId"].(string); ok {
				return id
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("account request did not finish")
		return ""
	}
}

func detectiveNewGraph(t *testing.T, h *harness) string {
	t.Helper()
	created := h.detective("/graph", map[string]any{})
	expect(t, created, 200, "")
	return str(created.body["GraphArn"])
}

func detectiveInvite(graph string, accounts ...string) map[string]any {
	list := []any{}
	for i := 0; i < len(accounts); i += 2 {
		list = append(list, map[string]any{"AccountId": accounts[i], "EmailAddress": accounts[i+1]})
	}
	return map[string]any{"GraphArn": graph, "DisableEmailNotification": true, "Accounts": list}
}

// detectiveDump is every stored Detective row, to prove a refusal wrote nothing.
func detectiveDump(t *testing.T, db *sql.DB) string {
	t.Helper()
	var out strings.Builder
	for _, query := range []string{
		"SELECT arn||'|'||document||'|'||tags||'|'||generation FROM aws_catalog_resources WHERE service='detective' ORDER BY seq",
		"SELECT seq||'|'||graph_arn||'|'||account_id||'|'||email||'|'||status||'|'||coalesce(invited_ms,'-')||'|'||updated_ms FROM aws_detective_members ORDER BY seq",
	} {
		rows, err := db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			out.WriteString(line + "\n")
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return out.String()
}

func detectiveItems(t *testing.T, r reply, member string) []map[string]any {
	t.Helper()
	expect(t, r, 200, "")
	list, ok := r.body[member].([]any)
	if !ok {
		t.Fatalf("%s is missing: %s", member, r.raw)
	}
	out := make([]map[string]any, len(list))
	for i, item := range list {
		out[i] = item.(map[string]any)
	}
	return out
}

func TestDetectiveCreateGraphReturnsTheExistingGraph(t *testing.T) {
	h, _ := detectiveHarness(t)
	first := h.detective("/graph", map[string]any{"Tags": map[string]any{"team": "blue"}})
	expect(t, first, 200, "")
	arn := str(first.body["GraphArn"])
	if !regexp.MustCompile(`^arn:aws:detective:us-east-1:000000000000:graph:[0-9a-f]{32}$`).MatchString(arn) {
		t.Fatalf("graph ARN %q", arn)
	}
	before := detectiveDump(t, h.db)
	again := h.detective("/graph", map[string]any{"Tags": map[string]any{"team": "red"}})
	expect(t, again, 200, "")
	if again.body["GraphArn"] != arn {
		t.Fatalf("a repeated CreateGraph must return the same graph, got %s", again.raw)
	}
	if detectiveDump(t, h.db) != before {
		t.Fatal("a repeated CreateGraph changed stored state")
	}
	graphs := detectiveItems(t, h.detective("/graphs/list", map[string]any{}), "GraphList")
	if len(graphs) != 1 || graphs[0]["Arn"] != arn || graphs[0]["CreatedTime"] != "2026-11-06T12:00:00.123Z" {
		t.Fatalf("graph list %v", graphs)
	}
	tags := h.detectiveIn("us-east-1", "GET", "/tags/"+arn, nil)
	expect(t, tags, 200, "")
	if got := tags.body["Tags"].(map[string]any); len(got) != 1 || got["team"] != "blue" {
		t.Fatalf("tags after the repeated call %v", got)
	}
}

func TestDetectiveCreateGraphFromManyCallersCreatesOneGraph(t *testing.T) {
	h, _ := detectiveHarness(t)
	var wg sync.WaitGroup
	arns := make([]string, 24)
	statuses := make([]int, len(arns))
	for i := range arns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := h.detective("/graph", map[string]any{})
			arns[i], statuses[i] = str(r.body["GraphArn"]), r.status
		}()
	}
	wg.Wait()
	for i, arn := range arns {
		if statuses[i] != 200 || arn == "" || arn != arns[0] {
			t.Fatalf("caller %d got %d %q, first %q", i, statuses[i], arn, arns[0])
		}
	}
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='detective'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("stored graphs %d %v", n, err)
	}
}

func TestDetectiveMembersAreVerifiedAgainstTheLocalAccountLedger(t *testing.T) {
	h, account := detectiveHarness(t)
	graph := detectiveNewGraph(t, h)
	known := account("member@example.test")
	other := account("other@example.test")

	// No ledger entry, a wrong address for a ledger account, and a ledger
	// account with its address in another letter case.
	created := h.detective("/graph/members", detectiveInvite(graph,
		known, "Member@Example.TEST",
		other, "member@example.test",
		"999999999999", "nobody@example.test",
		"000000000000", "root@example.test",
		known, "member@example.test"))
	members := detectiveItems(t, created, "Members")
	if len(members) != 3 {
		t.Fatalf("members %s", created.raw)
	}
	want := map[string]any{"AccountId": known, "EmailAddress": "Member@Example.TEST", "GraphArn": graph, "MasterId": "000000000000", "AdministratorId": "000000000000",
		"Status": "INVITED", "InvitationType": "INVITATION", "InvitedTime": "2026-11-06T12:00:00.123Z", "UpdatedTime": "2026-11-06T12:00:00.123Z"}
	if fmt.Sprint(members[0]) != fmt.Sprint(want) {
		t.Fatalf("invited member\n got %v\nwant %v", members[0], want)
	}
	for i, id := range []string{other, "999999999999"} {
		m := members[i+1]
		if _, invited := m["InvitedTime"]; m["AccountId"] != id || m["Status"] != "VERIFICATION_FAILED" || invited || m["UpdatedTime"] != "2026-11-06T12:00:00.123Z" {
			t.Fatalf("unverified member %v", m)
		}
	}
	unprocessed := detectiveItems(t, created, "UnprocessedAccounts")
	if len(unprocessed) != 2 || unprocessed[0]["AccountId"] != "000000000000" || unprocessed[0]["Reason"] != detectiveReasonAdministrator ||
		unprocessed[1]["AccountId"] != known || unprocessed[1]["Reason"] != detectiveReasonExists {
		t.Fatalf("unprocessed %v", unprocessed)
	}

	// An account that is already a member is not processed again and keeps
	// its stored state, whatever the new address is.
	before := detectiveDump(t, h.db)
	h.now = h.now.Add(time.Hour)
	repeat := h.detective("/graph/members", detectiveInvite(graph, other, "other@example.test"))
	if got := detectiveItems(t, repeat, "UnprocessedAccounts"); len(got) != 1 || got[0]["AccountId"] != other || len(detectiveItems(t, repeat, "Members")) != 0 {
		t.Fatalf("repeated invitation %s", repeat.raw)
	}
	if detectiveDump(t, h.db) != before {
		t.Fatal("a repeated invitation changed stored state")
	}

	got := h.detective("/graph/members/get", map[string]any{"GraphArn": graph, "AccountIds": []string{"999999999999", "123456789012", known, known, "000000000000"}})
	details := detectiveItems(t, got, "MemberDetails")
	if len(details) != 2 || details[0]["AccountId"] != "999999999999" || fmt.Sprint(details[1]) != fmt.Sprint(want) {
		t.Fatalf("member details %s", got.raw)
	}
	missing := detectiveItems(t, got, "UnprocessedAccounts")
	if len(missing) != 2 || missing[0]["AccountId"] != "123456789012" || missing[0]["Reason"] != detectiveReasonMissing ||
		missing[1]["AccountId"] != "000000000000" || missing[1]["Reason"] != detectiveReasonAdministrator {
		t.Fatalf("unprocessed details %v", missing)
	}

	// Removing a member makes room for a new invitation, which is verified
	// again at that time.
	removed := h.detective("/graph/members/removal", map[string]any{"GraphArn": graph, "AccountIds": []string{other, "123456789012", "000000000000", other}})
	expect(t, removed, 200, "")
	if ids := removed.body["AccountIds"].([]any); len(ids) != 1 || ids[0] != other {
		t.Fatalf("removed %s", removed.raw)
	}
	if left := detectiveItems(t, removed, "UnprocessedAccounts"); len(left) != 2 || left[0]["Reason"] != detectiveReasonMissing || left[1]["Reason"] != detectiveReasonAdministrator {
		t.Fatalf("unprocessed removals %v", left)
	}
	none := h.detective("/graph/members/removal", map[string]any{"GraphArn": graph, "AccountIds": []string{other}})
	expect(t, none, 200, "")
	if _, present := none.body["AccountIds"]; present {
		t.Fatalf("no account was removed, so AccountIds must be absent: %s", none.raw)
	}
	invited := detectiveItems(t, h.detective("/graph/members", detectiveInvite(graph, other, "other@example.test")), "Members")
	if len(invited) != 1 || invited[0]["Status"] != "INVITED" || invited[0]["InvitedTime"] != "2026-11-06T13:00:00.123Z" {
		t.Fatalf("second invitation %v", invited)
	}
}

func TestDetectiveMembersWithoutALedgerFailVerification(t *testing.T) {
	h := newHarness(t, detective)
	graph := detectiveNewGraph(t, h)
	members := detectiveItems(t, h.detective("/graph/members", detectiveInvite(graph, "111122223333", "a@example.test")), "Members")
	if len(members) != 1 || members[0]["Status"] != "VERIFICATION_FAILED" {
		t.Fatalf("members %v", members)
	}
}

func TestDetectiveRefusalsChangeNothing(t *testing.T) {
	h, account := detectiveHarness(t)
	graph := detectiveNewGraph(t, h)
	known := account("member@example.test")
	expect(t, h.detective("/graph/members", detectiveInvite(graph, known, "member@example.test")), 200, "")
	before := detectiveDump(t, h.db)
	missing := "arn:aws:detective:us-east-1:000000000000:graph:" + strings.Repeat("0", 32)
	invite := func(change func(map[string]any)) map[string]any {
		in := detectiveInvite(graph, "111122223333", "a@example.test")
		change(in)
		return in
	}
	long := make([]any, 51)
	for i := range long {
		long[i] = map[string]any{"AccountId": fmt.Sprintf("%012d", i+1), "EmailAddress": "a@example.test"}
	}
	for name, c := range map[string]struct {
		path   string
		input  map[string]any
		status int
		code   string
	}{
		"email notification left enabled": {"/graph/members", invite(func(in map[string]any) { delete(in, "DisableEmailNotification") }), 400, "ValidationException"},
		"email notification enabled":      {"/graph/members", invite(func(in map[string]any) { in["DisableEmailNotification"] = false }), 400, "ValidationException"},
		"invitation message":              {"/graph/members", invite(func(in map[string]any) { in["Message"] = "hello" }), 400, "ValidationException"},
		"no accounts":                     {"/graph/members", invite(func(in map[string]any) { in["Accounts"] = []any{} }), 400, "ValidationException"},
		"too many accounts":               {"/graph/members", invite(func(in map[string]any) { in["Accounts"] = long }), 400, "ValidationException"},
		"short account id":                {"/graph/members", detectiveInvite(graph, "12345", "a@example.test"), 400, "ValidationException"},
		"account id with a letter":        {"/graph/members", detectiveInvite(graph, "12345678901a", "a@example.test"), 400, "ValidationException"},
		"address without a domain":        {"/graph/members", detectiveInvite(graph, "111122223333", "a@localhost"), 400, "ValidationException"},
		"address that is only a NUL":      {"/graph/members", detectiveInvite(graph, "444455556666", "ok@example.test", "111122223333", "\x00@example.test"), 400, "ValidationException"},
		"address with an inner NUL":       {"/graph/members", detectiveInvite(graph, "111122223333", "a\x00b@example.test"), 400, "ValidationException"},
		"second address is malformed":     {"/graph/members", detectiveInvite(graph, "111122223333", "a@example.test", "111122224444", "b"), 400, "ValidationException"},
		"unknown member":                  {"/graph/members", invite(func(in map[string]any) { in["Force"] = true }), 400, "ValidationException"},
		"malformed graph ARN":             {"/graph/members", detectiveInvite("arn:aws:detective:us-east-1:000000000000:graph:xyz", "111122223333", "a@example.test"), 400, "ValidationException"},
		"missing graph on invite":         {"/graph/members", detectiveInvite(missing, "111122223333", "a@example.test"), 404, "ResourceNotFoundException"},
		"missing graph on get":            {"/graph/members/get", map[string]any{"GraphArn": missing, "AccountIds": []string{known}}, 404, "ResourceNotFoundException"},
		"missing graph on list":           {"/graph/members/list", map[string]any{"GraphArn": missing}, 404, "ResourceNotFoundException"},
		"missing graph on removal":        {"/graph/members/removal", map[string]any{"GraphArn": missing, "AccountIds": []string{known}}, 404, "ResourceNotFoundException"},
		"missing graph on delete":         {"/graph/removal", map[string]any{"GraphArn": missing}, 404, "ResourceNotFoundException"},
		"get without accounts":            {"/graph/members/get", map[string]any{"GraphArn": graph}, 400, "ValidationException"},
		"removal of 51 accounts":          {"/graph/members/removal", map[string]any{"GraphArn": graph, "AccountIds": strings.Split(strings.Repeat("111122223333,", 50)+"111122223333", ",")}, 400, "ValidationException"},
		"page size zero":                  {"/graph/members/list", map[string]any{"GraphArn": graph, "MaxResults": 0}, 400, "ValidationException"},
		"page size above the maximum":     {"/graph/members/list", map[string]any{"GraphArn": graph, "MaxResults": 201}, 400, "ValidationException"},
		"forged token":                    {"/graph/members/list", map[string]any{"GraphArn": graph, "NextToken": strings.Repeat("0", 32)}, 400, "ValidationException"},
		"tag key with a space":            {"/graph", map[string]any{"Tags": map[string]any{"has space": "v"}}, 400, "ValidationException"},
	} {
		t.Run(name, func(t *testing.T) {
			expect(t, h.detective(c.path, c.input), c.status, c.code)
			if after := detectiveDump(t, h.db); after != before {
				t.Fatalf("a refused request changed stored state:\n%s\n%s", before, after)
			}
		})
	}
}

func TestDetectiveEmailAddressesFollowTheOfficialPattern(t *testing.T) {
	for address, want := range map[string]bool{
		"a@example.test":                         true,
		"a@b@example.test":                       true,
		"first last@sub-1.example.com":           true,
		"a@1.example.io":                         true,
		"a@" + strings.Repeat("x", 63) + ".test": true,
		"a@" + strings.Repeat("x", 64) + ".test": false,
		"a@example." + strings.Repeat("t", 63):   true,
		"a@example." + strings.Repeat("t", 64):   false,
		"@example.test":                          false,
		"a.example.test":                         false,
		"a@example":                              false,
		"a@example.t":                            false,
		"a@example.t3st":                         false,
		"a@-example.test":                        false,
		"a@example-.test":                        false,
		"a@exa_mple.test":                        false,
		"a@.test":                                false,
		"a@example..test":                        false,
		"a\nb@example.test":                      false,
		"a\rb@example.test":                      false,
		"\x00@example.test":                      false,
		"a\x00b@example.test":                    false,
		"a\tb@example.test":                      false,
		"a\x1fb@example.test":                    false,
		"a\x7fb@example.test":                    false,
		"a\u0085b@example.test":                  false,
		"a\u2028b@example.test":                  false,
		"a\u2029b@example.test":                  false,
		"a\u0080b@example.test":                  true,
		"a\u00a0b@example.test":                  true,
		"a\u2027b\u202ac@example.test":           true,
		"a b\u00e9@example.test":                 true,
		"a@example.test\n":                       false,
	} {
		if got := detectiveEmail(address); got != want {
			t.Errorf("detectiveEmail(%q) = %v, want %v", address, got, want)
		}
	}
}

func TestDetectiveTagKeysFollowTheOfficialPattern(t *testing.T) {
	h, _ := detectiveHarness(t)
	graph := detectiveNewGraph(t, h)
	path := "/tags/" + graph
	for key, want := range map[string]int{
		"Team": 204, "cost-center_1": 204, "a+b,c.d/e:f;g<h=i": 204, "AWS:upper": 204, "awsome": 204,
		"aws:reserved": 400, "has space": 400, "k@x": 400, "k*": 400, "k>": 400, "k`": 400, "k[": 400, "k{": 400, "k!": 400, "キー": 400,
	} {
		r := h.detectiveIn("us-east-1", "POST", path, map[string]any{"Tags": map[string]any{key: "v"}})
		code := ""
		if want == 400 {
			code = "ValidationException"
		}
		expect(t, r, want, code)
	}
	expect(t, h.detective("/graph", map[string]any{"Tags": map[string]any{"aws:reserved": "v"}}), 400, "ValidationException")
	// The previous release stored any key. Such a key stays listed and can
	// still be removed, so UntagResource does not apply the pattern.
	inject(t, h.db, `UPDATE aws_catalog_resources SET tags=json_set(tags,'$."has space"','old','$."aws:legacy"','old') WHERE service='detective'`)
	if stored := h.detectiveIn("us-east-1", "GET", path, nil).body["Tags"].(map[string]any); stored["has space"] != "old" || stored["aws:legacy"] != "old" {
		t.Fatalf("tags stored by the previous release %v", stored)
	}
	expect(t, h.detectiveIn("us-east-1", "POST", path, map[string]any{"Tags": map[string]any{"has space": "new"}}), 400, "ValidationException")
	expect(t, h.detectiveIn("us-east-1", "DELETE", path+"?tagKeys=has%20space&tagKeys=aws%3Alegacy&tagKeys=never%20stored", nil), 204, "")
	expect(t, h.detectiveIn("us-east-1", "DELETE", path+"?tagKeys=Team&tagKeys=awsome", nil), 204, "")
	tags := h.detectiveIn("us-east-1", "GET", path, nil).body["Tags"].(map[string]any)
	if len(tags) != 3 || tags["a+b,c.d/e:f;g<h=i"] != "v" {
		t.Fatalf("stored tags %v", tags)
	}
}

func TestDetectiveMemberQuotaRefusesTheWholeRequest(t *testing.T) {
	h, _ := detectiveHarness(t)
	graph := detectiveNewGraph(t, h)
	for i := 0; i < detectiveMemberQuota-1; i++ {
		inject(t, h.db, fmt.Sprintf("INSERT INTO aws_detective_members(graph_arn,account_id,email,status,invited_ms,updated_ms) VALUES('%s','%012d','a@example.test','VERIFICATION_FAILED',NULL,1)", graph, 100000000000+i))
	}
	before := detectiveDump(t, h.db)
	over := h.detective("/graph/members", detectiveInvite(graph, "200000000001", "a@example.test", "200000000002", "a@example.test"))
	expect(t, over, 402, "ServiceQuotaExceededException")
	if detectiveDump(t, h.db) != before {
		t.Fatal("a request over the quota stored a member")
	}
	// Accounts that are not processed do not count against the quota.
	fits := h.detective("/graph/members", detectiveInvite(graph, "200000000001", "a@example.test", "100000000000", "a@example.test", "000000000000", "a@example.test"))
	if len(detectiveItems(t, fits, "Members")) != 1 || len(detectiveItems(t, fits, "UnprocessedAccounts")) != 2 {
		t.Fatalf("request at the quota %s", fits.raw)
	}
	expect(t, h.detective("/graph/members", detectiveInvite(graph, "200000000002", "a@example.test")), 402, "ServiceQuotaExceededException")
	expect(t, h.detective("/graph/members/removal", map[string]any{"GraphArn": graph, "AccountIds": []string{"200000000001"}}), 200, "")
	expect(t, h.detective("/graph/members", detectiveInvite(graph, "200000000002", "a@example.test")), 200, "")
}

func TestDetectiveListMembersPagesInInvitationOrder(t *testing.T) {
	h, _ := detectiveHarness(t)
	graph := detectiveNewGraph(t, h)
	var ids []string
	for i := 0; i < 5; i++ {
		ids = append(ids, fmt.Sprintf("%012d", 500000000000-i))
		expect(t, h.detective("/graph/members", detectiveInvite(graph, ids[i], "a@example.test")), 200, "")
	}
	list := func(input map[string]any) ([]string, string) {
		t.Helper()
		input["GraphArn"] = graph
		r := h.detective("/graph/members/list", input)
		var got []string
		for _, m := range detectiveItems(t, r, "MemberDetails") {
			got = append(got, str(m["AccountId"]))
		}
		return got, str(r.body["NextToken"])
	}
	all, token := list(map[string]any{})
	if strings.Join(all, ",") != strings.Join(ids, ",") || token != "" {
		t.Fatalf("whole list %v token %q", all, token)
	}
	exact, token := list(map[string]any{"MaxResults": 5})
	if len(exact) != 5 || token != "" {
		t.Fatalf("a page that ends the list must not carry a token: %v %q", exact, token)
	}
	first, token := list(map[string]any{"MaxResults": 2})
	if strings.Join(first, ",") != strings.Join(ids[:2], ",") || token == "" {
		t.Fatalf("first page %v token %q", first, token)
	}
	second, next := list(map[string]any{"MaxResults": 2, "NextToken": token})
	if strings.Join(second, ",") != strings.Join(ids[2:4], ",") || next == "" {
		t.Fatalf("second page %v token %q", second, next)
	}
	// A member removed between pages is skipped, never repeated.
	expect(t, h.detective("/graph/members/removal", map[string]any{"GraphArn": graph, "AccountIds": []string{ids[3]}}), 200, "")
	third, last := list(map[string]any{"MaxResults": 2, "NextToken": next})
	if strings.Join(third, ",") != ids[4] || last != "" {
		t.Fatalf("third page %v token %q", third, last)
	}

	// A token belongs to the operation, Region and graph that issued it.
	expect(t, h.detective("/graphs/list", map[string]any{"NextToken": token}), 400, "ValidationException")
	expect(t, h.detective("/graph/removal", map[string]any{"GraphArn": graph}), 200, "")
	replaced := detectiveNewGraph(t, h)
	expect(t, h.detective("/graph/members/list", map[string]any{"GraphArn": replaced, "NextToken": token}), 400, "ValidationException")
	expect(t, h.detective("/graph/members/list", map[string]any{"GraphArn": graph, "NextToken": token}), 404, "ResourceNotFoundException")
}

func TestDetectiveListMembersDefaultPageHoldsTwoHundred(t *testing.T) {
	h, _ := detectiveHarness(t)
	graph := detectiveNewGraph(t, h)
	for i := 0; i < detectiveMemberPage+1; i++ {
		inject(t, h.db, fmt.Sprintf("INSERT INTO aws_detective_members(graph_arn,account_id,email,status,invited_ms,updated_ms) VALUES('%s','%012d','a@example.test','VERIFICATION_FAILED',NULL,1)", graph, 100000000000+i))
	}
	page := h.detective("/graph/members/list", map[string]any{"GraphArn": graph})
	if got := detectiveItems(t, page, "MemberDetails"); len(got) != detectiveMemberPage || str(page.body["NextToken"]) == "" {
		t.Fatalf("default page holds %d members, token %q", len(got), page.body["NextToken"])
	}
	rest := h.detective("/graph/members/list", map[string]any{"GraphArn": graph, "NextToken": page.body["NextToken"]})
	if got := detectiveItems(t, rest, "MemberDetails"); len(got) != 1 || got[0]["AccountId"] != "100000000200" || rest.body["NextToken"] != nil {
		t.Fatalf("last page %s", rest.raw)
	}
}

func TestDetectiveDeleteGraphRemovesItsMembers(t *testing.T) {
	h, account := detectiveHarness(t)
	graph := detectiveNewGraph(t, h)
	known := account("member@example.test")
	expect(t, h.detective("/graph/members", detectiveInvite(graph, known, "member@example.test")), 200, "")
	expect(t, h.detective("/graph/removal", map[string]any{"GraphArn": graph}), 200, "")
	if left := detectiveDump(t, h.db); left != "" {
		t.Fatalf("rows left after DeleteGraph:\n%s", left)
	}
	// Enabling Detective again creates a new, empty graph.
	next := detectiveNewGraph(t, h)
	if next == graph {
		t.Fatal("a deleted graph's ARN was reused")
	}
	if got := detectiveItems(t, h.detective("/graph/members/list", map[string]any{"GraphArn": next}), "MemberDetails"); len(got) != 0 {
		t.Fatalf("new graph has members %v", got)
	}
	expect(t, h.detective("/graph/members/list", map[string]any{"GraphArn": graph}), 404, "ResourceNotFoundException")
}

func TestDetectiveRegionsAreIsolated(t *testing.T) {
	h, account := detectiveHarness(t)
	known := account("member@example.test")
	east := detectiveNewGraph(t, h)
	tokyo := h.detectiveIn("ap-northeast-1", "POST", "/graph", map[string]any{})
	expect(t, tokyo, 200, "")
	west := str(tokyo.body["GraphArn"])
	if west == east || !strings.Contains(west, ":ap-northeast-1:") {
		t.Fatalf("Tokyo graph %q", west)
	}
	expect(t, h.detective("/graph/members", detectiveInvite(east, known, "member@example.test")), 200, "")
	if got := detectiveItems(t, h.detectiveIn("ap-northeast-1", "POST", "/graph/members/list", map[string]any{"GraphArn": west}), "MemberDetails"); len(got) != 0 {
		t.Fatalf("Tokyo members %v", got)
	}
	// A graph is reachable only through its own Region.
	before := detectiveDump(t, h.db)
	for path, input := range map[string]map[string]any{
		"/graph/members":         detectiveInvite(east, "111122223333", "a@example.test"),
		"/graph/members/get":     {"GraphArn": east, "AccountIds": []string{known}},
		"/graph/members/list":    {"GraphArn": east},
		"/graph/members/removal": {"GraphArn": east, "AccountIds": []string{known}},
		"/graph/removal":         {"GraphArn": east},
	} {
		expect(t, h.detectiveIn("ap-northeast-1", "POST", path, input), 404, "ResourceNotFoundException")
	}
	expect(t, h.detectiveIn("ap-northeast-1", "GET", "/tags/"+east, nil), 404, "ResourceNotFoundException")
	// The same graph identifier under another account is another, unknown graph.
	foreign := strings.Replace(east, ":000000000000:", ":111122223333:", 1)
	expect(t, h.detective("/graph/members/list", map[string]any{"GraphArn": foreign}), 404, "ResourceNotFoundException")
	expect(t, h.detective("/graph/removal", map[string]any{"GraphArn": foreign}), 404, "ResourceNotFoundException")
	expect(t, h.detectiveIn("us-east-1", "GET", "/tags/"+foreign, nil), 404, "ResourceNotFoundException")
	if detectiveDump(t, h.db) != before {
		t.Fatal("a request through another Region changed stored state")
	}
	expect(t, h.detectiveIn("ap-northeast-1", "POST", "/graph/removal", map[string]any{"GraphArn": west}), 200, "")
	if got := detectiveItems(t, h.detective("/graph/members/list", map[string]any{"GraphArn": east}), "MemberDetails"); len(got) != 1 {
		t.Fatalf("deleting the Tokyo graph changed the Virginia members: %v", got)
	}
}

func TestDetectiveStateSurvivesARestart(t *testing.T) {
	h, account := detectiveHarness(t)
	graph := detectiveNewGraph(t, h)
	known := account("member@example.test")
	expect(t, h.detective("/graph/members", detectiveInvite(graph, known, "member@example.test", "999999999999", "a@example.test", "888888888888", "a@example.test")), 200, "")
	page := h.detective("/graph/members/list", map[string]any{"GraphArn": graph, "MaxResults": 1})
	before := detectiveDump(t, h.db)

	reopened, err := New(h.db, h.engine.cfg, []*Service{detective})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	if detectiveDump(t, h.db) != before {
		t.Fatal("start-up changed stored state")
	}
	if again := h.detective("/graph", map[string]any{}); again.body["GraphArn"] != graph {
		t.Fatalf("graph after restart %s", again.raw)
	}
	rest := detectiveItems(t, h.detective("/graph/members/list", map[string]any{"GraphArn": graph, "MaxResults": 1, "NextToken": page.body["NextToken"]}), "MemberDetails")
	if len(rest) != 1 || rest[0]["AccountId"] != "999999999999" {
		t.Fatalf("a token issued before the restart must continue: %v", rest)
	}
	got := detectiveItems(t, h.detective("/graph/members/get", map[string]any{"GraphArn": graph, "AccountIds": []string{known}}), "MemberDetails")
	if len(got) != 1 || got[0]["Status"] != "INVITED" || got[0]["InvitedTime"] != "2026-11-06T12:00:00.123Z" {
		t.Fatalf("member after restart %v", got)
	}
}

// The previous release stored a graph through the generic catalog create and
// had no member table.
func TestDetectiveGraphStoredByThePreviousReleaseStillServes(t *testing.T) {
	h, _ := detectiveHarness(t)
	arn := "arn:aws:detective:us-east-1:000000000000:graph:0123456789abcdef0123456789abcdef"
	inject(t, h.db, "DROP TABLE aws_detective_members")
	inject(t, h.db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
		VALUES('detective','us-east-1','graph','','0123456789abcdef0123456789abcdef','0123456789abcdef0123456789abcdef','`+arn+`',
		'{"Arn":"`+arn+`","CreatedTime":"2026-10-01T08:30:00.5Z","GraphArn":"`+arn+`"}','{"team":"a"}',7,1)`)
	reopened, err := New(h.db, h.engine.cfg, []*Service{detective})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	graphs := detectiveItems(t, h.detective("/graphs/list", map[string]any{}), "GraphList")
	if len(graphs) != 1 || graphs[0]["Arn"] != arn || graphs[0]["CreatedTime"] != "2026-10-01T08:30:00.500Z" {
		t.Fatalf("stored graph %v", graphs)
	}
	if again := h.detective("/graph", map[string]any{}); again.body["GraphArn"] != arn {
		t.Fatalf("CreateGraph must return the stored graph: %s", again.raw)
	}
	if got := detectiveItems(t, h.detective("/graph/members/list", map[string]any{"GraphArn": arn}), "MemberDetails"); len(got) != 0 {
		t.Fatalf("members of a graph stored before members existed: %v", got)
	}
	expect(t, h.detective("/graph/members", detectiveInvite(arn, "111122223333", "a@example.test")), 200, "")
	expect(t, h.detective("/graph/removal", map[string]any{"GraphArn": arn}), 200, "")
	if left := detectiveDump(t, h.db); left != "" {
		t.Fatalf("rows left:\n%s", left)
	}
}

func TestDetectiveAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	h, account := detectiveHarness(t)
	graph := detectiveNewGraph(t, h)
	known := account("member@example.test")
	expect(t, h.detective("/graph/members", detectiveInvite(graph, known, "member@example.test")), 200, "")
	missing := "arn:aws:detective:us-east-1:000000000000:graph:" + strings.Repeat("0", 32)
	before := detectiveDump(t, h.db)
	type call struct {
		action, path string
		input        func(string) map[string]any
	}
	calls := []call{
		{"CreateMembers", "/graph/members", func(arn string) map[string]any { return detectiveInvite(arn, "111122223333", "a@example.test") }},
		{"GetMembers", "/graph/members/get", func(arn string) map[string]any {
			return map[string]any{"GraphArn": arn, "AccountIds": []string{known}}
		}},
		{"ListMembers", "/graph/members/list", func(arn string) map[string]any { return map[string]any{"GraphArn": arn} }},
		{"DeleteMembers", "/graph/members/removal", func(arn string) map[string]any {
			return map[string]any{"GraphArn": arn, "AccountIds": []string{known}}
		}},
		{"DeleteGraph", "/graph/removal", func(arn string) map[string]any { return map[string]any{"GraphArn": arn} }},
	}
	for _, c := range calls {
		t.Run(c.action, func(t *testing.T) {
			// An explicit deny on the graph answers 403 for a stored and a
			// missing graph alike, and the action is checked on the graph ARN.
			for _, arn := range []string{graph, missing} {
				h.policy.deny = map[string]bool{"detective:" + c.action + " " + arn: true}
				h.policy.calls = nil
				r := h.detective(c.path, c.input(arn))
				expect(t, r, 403, "AccessDeniedException")
				if want := "simulator-admin detective:" + c.action + " " + arn; len(h.policy.calls) != 1 || h.policy.calls[0] != want {
					t.Fatalf("authorization calls %v, want only %q", h.policy.calls, want)
				}
				if strings.Contains(r.raw, known) || strings.Contains(r.raw, "does not exist") {
					t.Fatalf("a denied caller learned about stored state: %s", r.raw)
				}
			}
			// A deny on another graph, or on another action, does not apply.
			h.policy.deny = map[string]bool{"detective:" + c.action + " " + missing: true, "detective:Other": true}
			if c.action != "DeleteGraph" && c.action != "DeleteMembers" && c.action != "CreateMembers" {
				expect(t, h.detective(c.path, c.input(graph)), 200, "")
			}
			h.policy.deny = map[string]bool{}
			if detectiveDump(t, h.db) != before {
				t.Fatal("a denied request changed stored state")
			}
		})
	}
	// Account-level actions are authorized on "*".
	for action, path := range map[string]string{"CreateGraph": "/graph", "ListGraphs": "/graphs/list"} {
		h.policy.deny = map[string]bool{"detective:" + action + " *": true}
		h.policy.calls = nil
		expect(t, h.detective(path, map[string]any{}), 403, "AccessDeniedException")
		if want := "simulator-admin detective:" + action + " *"; len(h.policy.calls) != 1 || h.policy.calls[0] != want {
			t.Fatalf("authorization calls %v, want only %q", h.policy.calls, want)
		}
	}
	// CreateGraph with tags also needs TagResource on the graph it would
	// create; without tags it needs CreateGraph only.
	tagged := map[string]any{"Tags": map[string]any{"team": "a"}}
	for _, deny := range []string{"detective:TagResource", "detective:CreateGraph"} {
		h.policy.deny = map[string]bool{deny: true}
		expect(t, h.detectiveIn("ap-northeast-1", "POST", "/graph", tagged), 403, "AccessDeniedException")
	}
	h.policy.deny = map[string]bool{"detective:TagResource": true}
	h.policy.calls = nil
	if detectiveDump(t, h.db) != before {
		t.Fatal("a denied CreateGraph stored a graph")
	}
	plain := h.detectiveIn("ap-northeast-1", "POST", "/graph", map[string]any{})
	expect(t, plain, 200, "")
	if len(h.policy.calls) != 1 || h.policy.calls[0] != "simulator-admin detective:CreateGraph *" {
		t.Fatalf("CreateGraph authorization calls %v", h.policy.calls)
	}
	expect(t, h.detectiveIn("ap-northeast-1", "POST", "/graph/removal", map[string]any{"GraphArn": plain.body["GraphArn"]}), 200, "")
	h.policy.deny = map[string]bool{}
	h.policy.calls = nil
	created := h.detectiveIn("ap-northeast-1", "POST", "/graph", tagged)
	expect(t, created, 200, "")
	if want := []string{"simulator-admin detective:CreateGraph *", "simulator-admin detective:TagResource " + str(created.body["GraphArn"])}; fmt.Sprint(h.policy.calls) != fmt.Sprint(want) {
		t.Fatalf("tagged CreateGraph authorization calls %v, want %v", h.policy.calls, want)
	}
	for action, r := range map[string]func() reply{
		"TagResource": func() reply {
			return h.detectiveIn("us-east-1", "POST", "/tags/"+graph, map[string]any{"Tags": map[string]any{"k": "v"}})
		},
		"UntagResource":       func() reply { return h.detectiveIn("us-east-1", "DELETE", "/tags/"+graph+"?tagKeys=k", nil) },
		"ListTagsForResource": func() reply { return h.detectiveIn("us-east-1", "GET", "/tags/"+graph, nil) },
	} {
		h.policy.deny = map[string]bool{"detective:" + action + " " + graph: true}
		expect(t, r(), 403, "AccessDeniedException")
	}
	h.policy.deny = map[string]bool{}
}

// A deny that is not explicit (no matching allow) is refused like an explicit one.
func TestDetectiveImplicitDenyIsRefused(t *testing.T) {
	h, _ := detectiveHarness(t)
	graph := detectiveNewGraph(t, h)
	h.engine.cfg.Authorize = func(_ context.Context, _, action, _ string) (string, error) {
		if action == "detective:ListMembers" {
			return "allowed", nil
		}
		return "implicit-deny", nil
	}
	expect(t, h.detective("/graph/members/list", map[string]any{"GraphArn": graph}), 200, "")
	denied := h.detective("/graph/members", detectiveInvite(graph, "111122223333", "a@example.test"))
	expect(t, denied, 403, "AccessDeniedException")
	if denied.header.Get("X-Simulator-IAM-Decision") != "implicit-deny" {
		t.Fatalf("decision header %q", denied.header.Get("X-Simulator-IAM-Decision"))
	}
	expect(t, h.detective("/graph", map[string]any{}), 403, "AccessDeniedException")
}

func TestDetectiveUnboundOperationsAnswer501(t *testing.T) {
	h, _ := detectiveHarness(t)
	graph := detectiveNewGraph(t, h)
	before := detectiveDump(t, h.db)
	g := map[string]any{"GraphArn": graph}
	for name, c := range map[string]struct {
		method, path string
		input        map[string]any
	}{
		"AcceptInvitation":                  {"PUT", "/invitation", g},
		"RejectInvitation":                  {"POST", "/invitation/removal", g},
		"DisassociateMembership":            {"POST", "/membership/removal", g},
		"ListInvitations":                   {"POST", "/invitations/list", map[string]any{}},
		"StartMonitoringMember":             {"POST", "/graph/member/monitoringstate", map[string]any{"GraphArn": graph, "AccountId": "111122223333"}},
		"ListDatasourcePackages":            {"POST", "/graph/datasources/list", g},
		"UpdateDatasourcePackages":          {"POST", "/graph/datasources/update", map[string]any{"GraphArn": graph, "DatasourcePackages": []string{"EKS_AUDIT"}}},
		"BatchGetGraphMemberDatasources":    {"POST", "/graph/datasources/get", map[string]any{"GraphArn": graph, "AccountIds": []string{"111122223333"}}},
		"BatchGetMembershipDatasources":     {"POST", "/membership/datasources/get", map[string]any{"GraphArns": []string{graph}}},
		"StartInvestigation":                {"POST", "/investigations/startInvestigation", map[string]any{"GraphArn": graph, "EntityArn": "arn:aws:iam::000000000000:role/r", "ScopeStartTime": "2026-11-01T00:00:00Z", "ScopeEndTime": "2026-11-02T00:00:00Z"}},
		"GetInvestigation":                  {"POST", "/investigations/getInvestigation", map[string]any{"GraphArn": graph, "InvestigationId": strings.Repeat("1", 21)}},
		"ListInvestigations":                {"POST", "/investigations/listInvestigations", g},
		"ListIndicators":                    {"POST", "/investigations/listIndicators", map[string]any{"GraphArn": graph, "InvestigationId": strings.Repeat("1", 21)}},
		"UpdateInvestigationState":          {"POST", "/investigations/updateInvestigationState", map[string]any{"GraphArn": graph, "InvestigationId": strings.Repeat("1", 21), "State": "ARCHIVED"}},
		"EnableOrganizationAdminAccount":    {"POST", "/orgs/enableAdminAccount", map[string]any{"AccountId": "111122223333"}},
		"DisableOrganizationAdminAccount":   {"POST", "/orgs/disableAdminAccount", nil},
		"ListOrganizationAdminAccounts":     {"POST", "/orgs/adminAccountslist", map[string]any{}},
		"DescribeOrganizationConfiguration": {"POST", "/orgs/describeOrganizationConfiguration", g},
		"UpdateOrganizationConfiguration":   {"POST", "/orgs/updateOrganizationConfiguration", map[string]any{"GraphArn": graph, "AutoEnable": true}},
	} {
		t.Run(name, func(t *testing.T) {
			h.policy.calls = nil
			expect(t, h.detectiveIn("us-east-1", c.method, c.path, c.input), 501, "UnknownOperationException")
			if len(h.policy.calls) != 0 {
				t.Fatalf("an unbound operation reached authorization: %v", h.policy.calls)
			}
		})
	}
	if detectiveDump(t, h.db) != before {
		t.Fatal("an unbound operation changed stored state")
	}
	// Every operation of the pinned model is either bound or listed above.
	b := h.binding("detective")
	if got, want := len(b.model.Routes), 19+len(detective.Ops); got != want {
		t.Fatalf("the pinned model has %d operations, the test covers %d", got, want)
	}
}

func TestDetectiveInvitationsOfOneAccountFromManyCallers(t *testing.T) {
	h, account := detectiveHarness(t)
	graph := detectiveNewGraph(t, h)
	known := account("member@example.test")
	var wg sync.WaitGroup
	replies := make([]reply, 24)
	for i := range replies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			replies[i] = h.detective("/graph/members", detectiveInvite(graph, known, "member@example.test", fmt.Sprintf("%012d", 300000000000+i), "a@example.test"))
		}()
	}
	wg.Wait()
	invited := 0
	for i, r := range replies {
		if r.status != 200 {
			t.Fatalf("caller %d got %d: %s", i, r.status, r.raw)
		}
		for _, m := range detectiveItems(t, r, "Members") {
			if m["AccountId"] == known {
				invited++
			}
		}
	}
	var stored int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_detective_members WHERE graph_arn=?", graph).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if invited != 1 || stored != len(replies)+1 {
		t.Fatalf("%d callers were told they invited the account, %d members stored", invited, stored)
	}
}

func TestDetectiveDamagedMemberRowIsReportedAndKept(t *testing.T) {
	h, _ := detectiveHarness(t)
	graph := detectiveNewGraph(t, h)
	expect(t, h.detective("/graph/members", detectiveInvite(graph, "111122223333", "a@example.test")), 200, "")
	inject(t, h.db, "PRAGMA ignore_check_constraints=ON")
	inject(t, h.db, "UPDATE aws_detective_members SET updated_ms='soon'")
	inject(t, h.db, "PRAGMA ignore_check_constraints=OFF")
	before := detectiveDump(t, h.db)
	reopened, err := New(h.db, h.engine.cfg, []*Service{detective})
	if err != nil {
		t.Fatal("start-up must not fail on a damaged member row:", err)
	}
	h.engine = reopened
	expect(t, h.detective("/graph/members/list", map[string]any{"GraphArn": graph}), 500, "InternalServerException")
	expect(t, h.detective("/graph/members/get", map[string]any{"GraphArn": graph, "AccountIds": []string{"111122223333"}}), 500, "InternalServerException")
	if detectiveDump(t, h.db) != before {
		t.Fatal("a damaged row was changed")
	}
}

func TestDetectiveWritesStayConsistentUnderStorageFaults(t *testing.T) {
	for _, name := range []string{"CreateGraph", "CreateMembers", "DeleteMembers", "DeleteGraph"} {
		setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
			now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
			cfg := Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
				Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
			e, err := New(db, cfg, []*Service{detective})
			if err != nil {
				t.Fatal(err)
			}
			call := func(region, op string, input map[string]any) (map[string]any, error) {
				b := e.bindings[0]
				return (&request{e: e, b: b, op: b.ops[op], official: b.model.Operations[op], principal: "simulator-admin", ctx: t.Context(), w: httptest.NewRecorder(), region: region, input: input}).execute()
			}
			created, err := call("us-east-1", "CreateGraph", map[string]any{})
			if err != nil {
				t.Fatal(err)
			}
			graph := created["GraphArn"].(string)
			if _, err := call("us-east-1", "CreateMembers", detectiveInvite(graph, "111122223333", "a@example.test")); err != nil {
				t.Fatal(err)
			}
			region := "us-east-1"
			inputs := map[string]map[string]any{
				"CreateGraph":   {"Tags": map[string]any{"a": "b"}},
				"CreateMembers": {"GraphArn": graph, "DisableEmailNotification": true, "Accounts": []any{map[string]any{"AccountId": "444455556666", "EmailAddress": "a@example.test"}, map[string]any{"AccountId": "777788889999", "EmailAddress": "a@example.test"}}},
				"DeleteMembers": {"GraphArn": graph, "AccountIds": []any{"111122223333"}},
				"DeleteGraph":   {"GraphArn": graph},
			}
			if name == "CreateGraph" {
				region = "ap-northeast-1"
			}
			return func(context.Context) error {
				_, err := call(region, name, inputs[name])
				return err
			}
		}
		t.Run(name, func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
	}
}
