package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const rsdCaller = "arn:aws:iam::000000000000:user/analyst"

// rsdIn sends one Redshift Data API operation signed for region as principal.
func (h *harness) rsdIn(region, principal, op string, input map[string]any) reply {
	h.t.Helper()
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", "RedshiftData."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Simulator-Principal", principal)
	sign(req, "redshift-data", region)
	return h.do(req)
}

func (h *harness) rsd(op string, input map[string]any) reply {
	h.t.Helper()
	return h.rsdIn("us-east-1", rsdCaller, op, input)
}

// rsdHarness stores cluster app-wh (database dev, user dbadmin) and moves
// the clock past its provisioning time. The clock has non-zero milliseconds.
func rsdHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, redshift, redshiftData)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	h.warehouse("CreateCluster", "ClusterIdentifier", "app-wh", "NodeType", "ra3.xlplus", "MasterUsername", "dbadmin").result(t, "CreateCluster")
	h.now = h.now.Add(redshiftProvisioning)
	return h
}

func rsdRun(sql string, extra ...any) map[string]any {
	in := map[string]any{"ClusterIdentifier": "app-wh", "Database": "dev", "DbUser": "dbadmin", "Sql": sql}
	for i := 0; i+1 < len(extra); i += 2 {
		in[extra[i].(string)] = extra[i+1]
	}
	return in
}

func (h *harness) rsdExec(sql string, extra ...any) string {
	h.t.Helper()
	r := h.rsd("ExecuteStatement", rsdRun(sql, extra...))
	expect(h.t, r, 200, "")
	return str(r.body["Id"])
}

func (h *harness) rsdStatements() int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_redshift_data_statements").Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func TestRedshiftDataRunsSelectOneAndExposesItsResult(t *testing.T) {
	h := rsdHarness(t)
	r := h.rsd("ExecuteStatement", rsdRun("select 1", "StatementName", "probe"))
	expect(t, r, 200, "")
	id := str(r.body["Id"])
	if len(id) != 36 || r.body["ClusterIdentifier"] != "app-wh" || r.body["Database"] != "dev" || r.body["DbUser"] != "dbadmin" {
		t.Fatalf("execute %s", r.raw)
	}
	created, ok := r.body["CreatedAt"].(json.Number)
	if !ok || created.String() != fmt.Sprintf("%d.123", h.now.Unix()) {
		t.Fatalf("CreatedAt must be epoch seconds with milliseconds: %s", r.raw)
	}
	d := h.rsd("DescribeStatement", map[string]any{"Id": id})
	expect(t, d, 200, "")
	want := map[string]any{"Id": id, "Status": "FINISHED", "ClusterIdentifier": "app-wh", "Database": "dev", "DbUser": "dbadmin",
		"QueryString": "select 1", "HasResultSet": true, "ResultRows": json.Number("1"), "ResultSize": json.Number("-1"), "ResultFormat": "JSON"}
	for k, v := range want {
		if d.body[k] != v {
			t.Fatalf("%s = %v, want %v: %s", k, d.body[k], v, d.raw)
		}
	}
	for _, absent := range []string{"Error", "Duration", "RedshiftPid", "RedshiftQueryId", "SecretArn"} {
		if _, has := d.body[absent]; has {
			t.Fatalf("%s must not be reported: %s", absent, d.raw)
		}
	}
	if _, ok := d.body["UpdatedAt"].(json.Number); !ok {
		t.Fatalf("UpdatedAt wire type %s", d.raw)
	}
	g := h.rsd("GetStatementResult", map[string]any{"Id": id})
	expect(t, g, 200, "")
	var body struct {
		Records        [][]map[string]any `json:"Records"`
		ColumnMetadata []map[string]any   `json:"ColumnMetadata"`
		TotalNumRows   int64              `json:"TotalNumRows"`
		NextToken      *string            `json:"NextToken"`
	}
	if err := json.Unmarshal([]byte(g.raw), &body); err != nil {
		t.Fatal(err)
	}
	documented := `{"isCaseSensitive":false,"isCurrency":false,"isSigned":true,"label":"?column?","length":0,"name":"?column?","nullable":1,"precision":10,"scale":0,"schemaName":"","tableName":"","typeName":"int4"}`
	got, _ := json.Marshal(body.ColumnMetadata[0])
	if string(got) != documented || len(body.Records) != 1 || len(body.Records[0]) != 1 || body.Records[0][0]["longValue"] != float64(1) || body.TotalNumRows != 1 || body.NextToken != nil {
		t.Fatalf("result %s", g.raw)
	}
	l := h.rsd("ListStatements", map[string]any{})
	expect(t, l, 200, "")
	items, _ := l.body["Statements"].([]any)
	if len(items) != 1 {
		t.Fatalf("list %s", l.raw)
	}
	item := items[0].(map[string]any)
	if item["Id"] != id || item["StatementName"] != "probe" || item["Status"] != "FINISHED" || item["QueryString"] != "select 1" || item["IsBatchStatement"] != false {
		t.Fatalf("list item %s", l.raw)
	}
	c := h.rsd("CancelStatement", map[string]any{"Id": id})
	expect(t, c, 400, "ValidationException")
	if !strings.Contains(c.raw, "FINISHED") {
		t.Fatalf("cancel %s", c.raw)
	}
	expect(t, h.rsd("GetStatementResult", map[string]any{"Id": id, "NextToken": "x"}), 400, "ValidationException")

	// The statement and its result survive a restart of the engine.
	engine, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{redshift, redshiftData})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	again := h.rsd("GetStatementResult", map[string]any{"Id": id})
	if again.raw != g.raw {
		t.Fatalf("after restart %s, before %s", again.raw, g.raw)
	}
	expect(t, h.rsd("DescribeStatement", map[string]any{"Id": id}), 200, "")
}

func TestRedshiftDataEvaluatesOnlyTheBoundedSelectForm(t *testing.T) {
	h := rsdHarness(t)
	long := strings.Repeat("a", 127)
	items := strings.TrimSuffix(strings.Repeat("7,", 1600), ",")
	accepted := map[string][]string{
		"SELECT 1":                       {"?column?"},
		"  select\n42 ;  ":               {"?column?"},
		"SELECT -2147483648, 2147483647": {"?column?", "?column?"},
		"SELECT 007 AS Answer":           {"answer"},
		"select 1 as selected, 2 as _x$": {"selected", "_x$"},
		"SELECT 1 AS " + long:            {long},
		"SELECT " + items:                nil,
	}
	for sql, names := range accepted {
		id := h.rsdExec(sql)
		g := h.rsd("GetStatementResult", map[string]any{"Id": id})
		expect(t, g, 200, "")
		var body struct {
			Records        [][]map[string]any `json:"Records"`
			ColumnMetadata []map[string]any   `json:"ColumnMetadata"`
		}
		_ = json.Unmarshal([]byte(g.raw), &body)
		if names == nil {
			if len(body.ColumnMetadata) != 1600 {
				t.Fatalf("1600 items: %d", len(body.ColumnMetadata))
			}
			continue
		}
		for i, name := range names {
			if body.ColumnMetadata[i]["name"] != name || body.ColumnMetadata[i]["label"] != name {
				t.Fatalf("%q column %d: %s", sql, i, g.raw)
			}
		}
	}
	values := h.rsd("GetStatementResult", map[string]any{"Id": h.rsdExec("SELECT -2147483648, 2147483647")})
	if !strings.Contains(values.raw, `{"longValue":-2147483648},{"longValue":2147483647}`) {
		t.Fatalf("values %s", values.raw)
	}
	before := h.rsdStatements()
	refused := []string{
		"", "SELECT", "SELECT 1 FROM t", "SELECT 1; SELECT 2", "SELECT 1;;", "SELECT 2147483648", "SELECT -2147483649",
		"SELECT 1.5", "SELECT 1e3", "SELECT 'a'", "SELECT 1 x", "SELECT 1 AS \"X\"", "SELECT 1 AS", "SELECT 1 AS 9a",
		"SELECT 1 AS " + long + "a", "SELECT " + items + ",7", "SELECT 1 -- c", "SELECT /* c */ 1", "select1", "SELECT +1",
		"SELECT - 1", "SELECT 1,", "SELECT 1 AS é", "INSERT INTO t VALUES (1)", "SELECT current_user", "SELECT 1abc", "SELECT 1AS a",
	}
	for _, sql := range refused {
		expect(t, h.rsd("ExecuteStatement", rsdRun(sql)), 400, "ValidationException")
	}
	expect(t, h.rsd("ExecuteStatement", rsdRun("SELECT 1"+strings.Repeat(" ", 200*1024))), 400, "ValidationException")
	expect(t, h.rsd("ExecuteStatement", rsdRun("SELECT\x001")), 400, "ValidationException")
	if h.rsdStatements() != before {
		t.Fatal("a refused statement was stored")
	}
	h.rsdExec("SELECT\t1\r\n") // tabs and line breaks are whitespace
}

func TestRedshiftDataRefusesConnectionFormsItDoesNotSimulate(t *testing.T) {
	h := rsdHarness(t)
	h.policy.calls = nil
	for member, value := range map[string]any{
		"WorkgroupName": "analytics", "SecretArn": "arn:aws:secretsmanager:us-east-1:000000000000:secret:x", "Parameters": []any{map[string]any{"name": "a", "value": "1"}},
		"SessionKeepAliveSeconds": 60, "SessionId": "abcdefgh-abcd-abcd-abcd-abcdefghijkl", "WithEvent": true, "ResultFormat": "CSV",
		"StatementName": "a\x01", "Database": "d\x00ev", "DbUser": "db\nadmin", "ClientToken": "token\x7f",
	} {
		expect(t, h.rsd("ExecuteStatement", rsdRun("SELECT 1", member, value)), 400, "ValidationException")
	}
	for _, member := range []string{"ClusterIdentifier", "Database", "DbUser"} {
		in := rsdRun("SELECT 1")
		delete(in, member)
		expect(t, h.rsd("ExecuteStatement", in), 400, "ValidationException")
	}
	if h.rsdStatements() != 0 || len(h.policy.calls) != 0 {
		t.Fatalf("refused requests stored %d statements or reached IAM: %v", h.rsdStatements(), h.policy.calls)
	}
	h.rsdExec("SELECT 1", "WithEvent", false, "ResultFormat", "JSON")

	missing := h.rsd("ExecuteStatement", rsdRun("SELECT 1", "ClusterIdentifier", "other-wh"))
	expect(t, missing, 400, "ResourceNotFoundException")
	if missing.body["ResourceId"] != "other-wh" || missing.body["Message"] == nil {
		t.Fatalf("modeled members %s", missing.raw)
	}
	h.warehouse("CreateCluster", "ClusterIdentifier", "new-wh", "NodeType", "ra3.xlplus", "MasterUsername", "dbadmin").result(t, "CreateCluster")
	expect(t, h.rsd("ExecuteStatement", rsdRun("SELECT 1", "ClusterIdentifier", "new-wh")), 400, "ValidationException")
	h.now = h.now.Add(redshiftProvisioning - time.Millisecond)
	expect(t, h.rsd("ExecuteStatement", rsdRun("SELECT 1", "ClusterIdentifier", "new-wh")), 400, "ValidationException")
	h.now = h.now.Add(time.Millisecond)
	h.rsdExec("SELECT 1", "ClusterIdentifier", "new-wh")
	if h.rsdStatements() != 2 {
		t.Fatalf("statements %d", h.rsdStatements())
	}
	expect(t, h.rsdIn("ap-northeast-1", rsdCaller, "ExecuteStatement", rsdRun("SELECT 1")), 400, "ResourceNotFoundException")
}

func TestRedshiftDataRecordsFailedStatementsForUnknownDatabaseOrUser(t *testing.T) {
	h := rsdHarness(t)
	for member, value := range map[string]string{"Database": "sales", "DbUser": "reader"} {
		id := h.rsdExec("SELECT 1", member, value)
		d := h.rsd("DescribeStatement", map[string]any{"Id": id})
		expect(t, d, 200, "")
		if d.body["Status"] != "FAILED" || !strings.Contains(str(d.body["Error"]), value) || d.body["HasResultSet"] != false || d.body["ResultRows"] != json.Number("-1") {
			t.Fatalf("%s: %s", member, d.raw)
		}
		expect(t, h.rsd("GetStatementResult", map[string]any{"Id": id}), 400, "ValidationException")
		expect(t, h.rsd("CancelStatement", map[string]any{"Id": id}), 400, "ValidationException")
	}
	listed := h.rsd("ListStatements", map[string]any{"Status": "FAILED"})
	if items, _ := listed.body["Statements"].([]any); len(items) != 2 {
		t.Fatalf("failed list %s", listed.raw)
	}
	if items, _ := h.rsd("ListStatements", map[string]any{}).body["Statements"].([]any); len(items) != 0 {
		t.Fatalf("default list shows only finished statements: %v", items)
	}
}

func TestRedshiftDataStatementsBelongToTheirCallerAndRegion(t *testing.T) {
	h := rsdHarness(t)
	id := h.rsdExec("SELECT 1")
	other := "arn:aws:iam::000000000000:user/other"
	for _, op := range []string{"DescribeStatement", "GetStatementResult", "CancelStatement"} {
		for _, r := range []reply{
			h.rsdIn("us-east-1", other, op, map[string]any{"Id": id}),
			h.rsdIn("ap-northeast-1", rsdCaller, op, map[string]any{"Id": id}),
			h.rsd(op, map[string]any{"Id": id + ":1"}),
			h.rsd(op, map[string]any{"Id": "00000000-0000-0000-0000-000000000000"}),
		} {
			expect(t, r, 400, "ResourceNotFoundException")
			if r.body["ResourceId"] == nil {
				t.Fatalf("%s ResourceId missing %s", op, r.raw)
			}
		}
	}
	if items, _ := h.rsdIn("us-east-1", other, "ListStatements", map[string]any{"Status": "ALL"}).body["Statements"].([]any); len(items) != 0 {
		t.Fatalf("another caller lists %v", items)
	}
	if items, _ := h.rsdIn("ap-northeast-1", rsdCaller, "ListStatements", map[string]any{"Status": "ALL"}).body["Statements"].([]any); len(items) != 0 {
		t.Fatalf("another Region lists %v", items)
	}
}

func TestRedshiftDataForgetsStatementsAfterTwentyFourHours(t *testing.T) {
	h := rsdHarness(t)
	id := h.rsdExec("SELECT 1")
	h.now = h.now.Add(rsdRetention - time.Millisecond)
	expect(t, h.rsd("DescribeStatement", map[string]any{"Id": id}), 200, "")
	h.now = h.now.Add(time.Millisecond)
	for _, op := range []string{"DescribeStatement", "GetStatementResult", "CancelStatement"} {
		expect(t, h.rsd(op, map[string]any{"Id": id}), 400, "ResourceNotFoundException")
	}
	if items, _ := h.rsd("ListStatements", map[string]any{"Status": "ALL"}).body["Statements"].([]any); len(items) != 0 {
		t.Fatalf("expired statement listed %v", items)
	}
	h.now = h.now.Add(3 * rsdRetention)
	fresh := h.rsdExec("SELECT 2")
	if h.rsdStatements() != 1 {
		t.Fatalf("the expired statement was not deleted: %d rows", h.rsdStatements())
	}
	h.now = h.now.Add(rsdRetention / 2)
	expect(t, h.rsd("DescribeStatement", map[string]any{"Id": fresh}), 200, "")
}

func TestRedshiftDataClientTokenReturnsTheOriginalStatementForEightHours(t *testing.T) {
	h := rsdHarness(t)
	first := h.rsdExec("SELECT 1", "ClientToken", "token-1")
	h.now = h.now.Add(rsdTokenLifetime - time.Millisecond)
	if again := h.rsdExec("SELECT 1", "ClientToken", "token-1"); again != first || h.rsdStatements() != 1 {
		t.Fatalf("replay %s != %s or %d rows", again, first, h.rsdStatements())
	}
	expect(t, h.rsd("ExecuteStatement", rsdRun("SELECT 2", "ClientToken", "token-1")), 400, "ValidationException")
	if other := h.rsdIn("us-east-1", "arn:aws:iam::000000000000:user/other", "ExecuteStatement", rsdRun("SELECT 1", "ClientToken", "token-1")); str(other.body["Id"]) == first {
		t.Fatalf("another caller shares the token: %s", other.raw)
	}
	h.now = h.now.Add(time.Millisecond)
	if renewed := h.rsdExec("SELECT 1", "ClientToken", "token-1"); renewed == first {
		t.Fatal("an expired client token replayed the old statement")
	}
	h.now = h.now.Add(rsdTokenLifetime)
	third := h.rsdExec("SELECT 1", "ClientToken", "token-1")
	if third == first || h.rsd("DescribeStatement", map[string]any{"Id": third}).status != 200 {
		t.Fatal("the token after a second lifetime")
	}
}

func TestRedshiftDataConcurrentExecutionsNeverFail(t *testing.T) {
	h := rsdHarness(t)
	var wg sync.WaitGroup
	statuses := make(chan string, 40)
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			in := rsdRun("SELECT 1")
			if i%2 == 0 {
				in["ClientToken"] = "shared"
			}
			r := h.rsd("ExecuteStatement", in)
			statuses <- fmt.Sprintf("%d %s", r.status, r.body["Id"])
		}()
	}
	wg.Wait()
	close(statuses)
	shared := map[string]bool{}
	for s := range statuses {
		if !strings.HasPrefix(s, "200 ") {
			t.Fatalf("concurrent execution answered %s", s)
		}
	}
	rows, err := h.db.Query("SELECT id FROM aws_redshift_data_statements WHERE client_token='shared'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		shared[id] = true
	}
	if len(shared) != 1 || h.rsdStatements() != 21 {
		t.Fatalf("shared token rows %d, total %d", len(shared), h.rsdStatements())
	}
}

func TestRedshiftDataAuthorizesExactlyTheDocumentedActions(t *testing.T) {
	h := rsdHarness(t)
	h.policy.calls = nil
	id := h.rsdExec("SELECT 1")
	want := []string{
		rsdCaller + " redshift-data:ExecuteStatement arn:aws:redshift:us-east-1:000000000000:cluster:app-wh",
		rsdCaller + " redshift:GetClusterCredentials arn:aws:redshift:us-east-1:000000000000:dbuser:app-wh/dbadmin",
	}
	if strings.Join(h.policy.calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("execute calls %v", h.policy.calls)
	}
	for _, op := range []string{"DescribeStatement", "GetStatementResult", "ListStatements"} {
		h.policy.calls = nil
		in := map[string]any{"Id": id}
		if op == "ListStatements" {
			in = map[string]any{}
		}
		h.rsd(op, in)
		if len(h.policy.calls) != 1 || h.policy.calls[0] != rsdCaller+" redshift-data:"+op+" *" {
			t.Fatalf("%s calls %v", op, h.policy.calls)
		}
	}
	for _, deny := range []string{"redshift-data:ExecuteStatement", "redshift-data:ExecuteStatement arn:aws:redshift:us-east-1:000000000000:cluster:app-wh",
		"redshift:GetClusterCredentials", "redshift:GetClusterCredentials arn:aws:redshift:us-east-1:000000000000:dbuser:app-wh/dbadmin"} {
		h.policy.deny = map[string]bool{deny: true}
		before := h.rsdStatements()
		r := h.rsd("ExecuteStatement", rsdRun("SELECT 1"))
		expect(t, r, 403, "AccessDeniedException")
		if r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" || h.rsdStatements() != before {
			t.Fatalf("%s: %s", deny, r.raw)
		}
		if strings.Contains(deny, " ") {
			continue
		}
		// A denied caller learns nothing about a missing cluster either.
		expect(t, h.rsd("ExecuteStatement", rsdRun("SELECT 1", "ClusterIdentifier", "missing-wh")), 403, "AccessDeniedException")
	}
	h.policy.deny = map[string]bool{"redshift-data:ExecuteStatement arn:aws:redshift:us-east-1:000000000000:cluster:other": true}
	h.rsdExec("SELECT 1")
	for _, op := range []string{"DescribeStatement", "GetStatementResult", "CancelStatement", "ListStatements"} {
		h.policy.deny = map[string]bool{"redshift-data:" + op: true}
		if op == "ListStatements" {
			expect(t, h.rsd(op, map[string]any{}), 403, "AccessDeniedException")
			continue
		}
		expect(t, h.rsd(op, map[string]any{"Id": id}), 403, "AccessDeniedException")
		expect(t, h.rsd(op, map[string]any{"Id": "00000000-0000-0000-0000-000000000000"}), 403, "AccessDeniedException")
	}
}

func TestRedshiftDataListsWithFiltersAndSignedPages(t *testing.T) {
	h := rsdHarness(t)
	h.warehouse("CreateCluster", "ClusterIdentifier", "b-wh", "NodeType", "ra3.xlplus", "MasterUsername", "dbadmin", "DBName", "sales").result(t, "CreateCluster")
	h.now = h.now.Add(redshiftProvisioning)
	var ids []string
	for i := range 5 {
		h.now = h.now.Add(time.Second)
		ids = append(ids, h.rsdExec(fmt.Sprintf("SELECT %d", i), "StatementName", fmt.Sprintf("Report-%d", i)))
	}
	h.now = h.now.Add(time.Second)
	h.rsdExec("SELECT 9", "ClusterIdentifier", "b-wh", "Database", "sales", "StatementName", "report-x")
	list := func(in map[string]any) ([]string, reply) {
		r := h.rsd("ListStatements", in)
		expect(t, r, 200, "")
		var out []string
		items, _ := r.body["Statements"].([]any)
		for _, item := range items {
			out = append(out, str(item.(map[string]any)["Id"]))
		}
		return out, r
	}
	if got, _ := list(map[string]any{"StatementName": "Report-"}); len(got) != 5 || got[0] != ids[4] || got[4] != ids[0] {
		t.Fatalf("case-sensitive prefix, newest first: %v", got)
	}
	if got, _ := list(map[string]any{"StatementName": "report"}); len(got) != 1 {
		t.Fatalf("prefix %v", got)
	}
	if got, _ := list(map[string]any{"ClusterIdentifier": "b-wh"}); len(got) != 1 {
		t.Fatalf("cluster filter %v", got)
	}
	if got, _ := list(map[string]any{"Database": "dev"}); len(got) != 5 {
		t.Fatalf("database filter %v", got)
	}
	if got, _ := list(map[string]any{"WorkgroupName": "analytics"}); len(got) != 0 {
		t.Fatalf("workgroup filter %v", got)
	}
	if got, _ := list(map[string]any{"MaxResults": 0}); len(got) != 6 {
		t.Fatalf("MaxResults 0 %v", got)
	}
	expect(t, h.rsd("ListStatements", map[string]any{"ClusterIdentifier": "b-wh", "WorkgroupName": "analytics"}), 400, "ValidationException")
	expect(t, h.rsd("ListStatements", map[string]any{"RoleLevel": false}), 400, "ValidationException")
	expect(t, h.rsd("ListStatements", map[string]any{"MaxResults": 101}), 400, "ValidationException")
	list(map[string]any{"RoleLevel": true})

	var paged []string
	in := map[string]any{"MaxResults": 2, "Status": "ALL"}
	var tokens []string
	for {
		got, r := list(in)
		paged = append(paged, got...)
		token, ok := r.body["NextToken"].(string)
		if !ok {
			break
		}
		tokens = append(tokens, token)
		in = map[string]any{"MaxResults": 2, "Status": "ALL", "NextToken": token}
	}
	if len(paged) != 6 || len(tokens) != 2 || paged[1] != ids[4] || paged[5] != ids[0] {
		t.Fatalf("pages %v tokens %v", paged, tokens)
	}
	for _, bad := range []map[string]any{
		{"MaxResults": 2, "Status": "ALL", "NextToken": tokens[0] + "0"},
		{"MaxResults": 2, "Status": "FINISHED", "NextToken": tokens[0]},
		{"MaxResults": 2, "Status": "ALL", "NextToken": "1.x.00"},
	} {
		expect(t, h.rsd("ListStatements", bad), 400, "ValidationException")
	}
	expect(t, h.rsdIn("us-east-1", "arn:aws:iam::000000000000:user/other", "ListStatements", map[string]any{"MaxResults": 2, "Status": "ALL", "NextToken": tokens[0]}), 400, "ValidationException")
}

func TestRedshiftDataLeavesOtherOperationsUnimplemented(t *testing.T) {
	h := rsdHarness(t)
	for _, op := range []string{"BatchExecuteStatement", "GetStatementResultV2", "DescribeTable", "ListDatabases", "ListSchemas", "ListTables"} {
		expect(t, h.rsd(op, map[string]any{"Database": "dev", "Sqls": []any{"SELECT 1"}, "Id": "00000000-0000-0000-0000-000000000000"}), 501, "UnknownOperationException")
	}
}

func TestRedshiftClusterBecomesAvailableOneSecondAfterCreation(t *testing.T) {
	h := newHarness(t, redshift, redshiftData)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 500_000_000, time.UTC)
	created := h.warehouse("CreateCluster", "ClusterIdentifier", "app-wh", "NodeType", "ra3.xlplus", "MasterUsername", "dbadmin")
	if status := nodeText(created.result(t, "CreateCluster").get("Cluster"), "ClusterStatus"); status != "creating" {
		t.Fatalf("create %s", created.raw)
	}
	status := func(id string) string {
		return nodeText(h.warehouse("DescribeClusters", "ClusterIdentifier", id).result(t, "DescribeClusters").get("Clusters").get("Cluster"), "ClusterStatus")
	}
	h.now = h.now.Add(redshiftProvisioning - time.Millisecond)
	if got := status("app-wh"); got != "creating" {
		t.Fatalf("before provisioning %s", got)
	}
	h.now = h.now.Add(time.Millisecond)
	if got := status("app-wh"); got != "available" {
		t.Fatalf("after provisioning %s", got)
	}
	// A row written by the previous release, which kept every cluster in the
	// creating state, is read as available and stays stored as written.
	inject(t, h.db, `INSERT INTO aws_catalog_resources VALUES('redshift','us-east-1','cluster','','old-wh','old-wh','arn:aws:redshift:us-east-1:000000000000:cluster:old-wh',
		'{"ClusterIdentifier":"old-wh","ClusterStatus":"creating","ClusterCreateTime":"2026-11-01T00:00:00.5Z","DBName":"dev","MasterUsername":"dbadmin","NodeType":"ra3.xlplus","NumberOfNodes":1}','{}',99,1)`)
	if got := status("old-wh"); got != "available" {
		t.Fatalf("stored row %s", got)
	}
	h.rsdExec("SELECT 1", "ClusterIdentifier", "old-wh")
	var document string
	if err := h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE id='old-wh'").Scan(&document); err != nil || !strings.Contains(document, `"creating"`) {
		t.Fatalf("stored document changed: %s %v", document, err)
	}
	// A row with an unreadable create time stays creating and refuses SQL.
	inject(t, h.db, `INSERT INTO aws_catalog_resources VALUES('redshift','us-east-1','cluster','','odd-wh','odd-wh','arn:aws:redshift:us-east-1:000000000000:cluster:odd-wh',
		'{"ClusterIdentifier":"odd-wh","ClusterStatus":"creating","DBName":"dev","MasterUsername":"dbadmin"}','{}',100,1)`)
	if got := status("odd-wh"); got != "creating" {
		t.Fatalf("odd row %s", got)
	}
	expect(t, h.rsd("ExecuteStatement", rsdRun("SELECT 1", "ClusterIdentifier", "odd-wh")), 400, "ValidationException")
	deleted := h.warehouse("DeleteCluster", "ClusterIdentifier", "app-wh", "SkipFinalClusterSnapshot", "true")
	if got := nodeText(deleted.result(t, "DeleteCluster").get("Cluster"), "ClusterStatus"); got != "deleting" {
		t.Fatalf("delete %s", deleted.raw)
	}
	expect(t, h.rsd("ExecuteStatement", rsdRun("SELECT 1")), 400, "ResourceNotFoundException")
}

func TestRedshiftDataListsStatementsOfOneMillisecondLatestFirstAcrossPages(t *testing.T) {
	h := rsdHarness(t)
	var ids []string
	for i := range 3 {
		ids = append(ids, h.rsdExec(fmt.Sprintf("SELECT %d", i)))
	}
	var paged []string
	in := map[string]any{"MaxResults": 1}
	for {
		r := h.rsd("ListStatements", in)
		expect(t, r, 200, "")
		for _, item := range r.body["Statements"].([]any) {
			paged = append(paged, str(item.(map[string]any)["Id"]))
		}
		token, ok := r.body["NextToken"].(string)
		if !ok {
			break
		}
		in = map[string]any{"MaxResults": 1, "NextToken": token}
	}
	if strings.Join(paged, ",") != strings.Join([]string{ids[2], ids[1], ids[0]}, ",") {
		t.Fatalf("paged %v, submitted %v", paged, ids)
	}
}

// rsdFaultEngine serves both models on db with a stored available cluster, an
// expired statement, a live statement and a client token in use.
func rsdFaultEngine(t *testing.T, db *sql.DB) *Engine {
	t.Helper()
	now := time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: rsdCaller,
		Authorize: (&policy{deny: map[string]bool{}}).authorize, Now: func() time.Time { return now }}, []*Service{redshift, redshiftData})
	if err != nil {
		t.Fatal(err)
	}
	inject(t, db, `INSERT INTO aws_catalog_resources VALUES('redshift','us-east-1','cluster','','app-wh','app-wh','arn:aws:redshift:us-east-1:000000000000:cluster:app-wh',
		'{"ClusterIdentifier":"app-wh","ClusterStatus":"creating","ClusterCreateTime":"2026-11-01T00:00:00Z","DBName":"dev","MasterUsername":"dbadmin","NodeType":"ra3.xlplus"}','{}',1,1)`,
		fmt.Sprintf(`INSERT INTO aws_redshift_data_statements(id, region, principal, cluster, database, db_user, query, status, result, result_rows, created_ms, updated_ms, client_token, fingerprint)
		VALUES('11111111-1111-1111-1111-111111111111','us-east-1','%s','app-wh','dev','dbadmin','SELECT 1','FINISHED','[{"name":"?column?","value":1}]',1,%d,%d,'old','x'),
		('22222222-2222-2222-2222-222222222222','us-east-1','%s','app-wh','dev','dbadmin','SELECT 2','FINISHED','[{"name":"?column?","value":2}]',1,%d,%d,'live','y')`,
			rsdCaller, now.Add(-rsdRetention).UnixMilli(), now.Add(-rsdRetention).UnixMilli(), rsdCaller, now.Add(-time.Hour).UnixMilli(), now.Add(-time.Hour).UnixMilli()))
	return e
}

func rsdServe(ctx context.Context, e *Engine, op, body string) error {
	req := httptest.NewRequest("POST", "/", strings.NewReader(body)).WithContext(ctx)
	req.Header.Set("X-Amz-Target", "RedshiftData."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, "redshift-data", "us-east-1")
	recorder := httptest.NewRecorder()
	e.ServeHTTP(recorder, req)
	if recorder.Code != 200 {
		return fmt.Errorf("status %d: %s", recorder.Code, recorder.Body.String())
	}
	return nil
}

func TestRedshiftDataExecutionIsAtomicUnderStorageFaults(t *testing.T) {
	setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
		e := rsdFaultEngine(t, db)
		return func(ctx context.Context) error {
			return rsdServe(ctx, e, "ExecuteStatement", `{"ClusterIdentifier":"app-wh","Database":"dev","DbUser":"dbadmin","Sql":"SELECT 3","ClientToken":"fresh"}`)
		}
	}
	t.Run("all writes survive failure", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
	t.Run("explicit retry", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setup) })
	replay := func(t *testing.T, db *sql.DB) func(context.Context) error {
		e := rsdFaultEngine(t, db)
		inject(t, db, `UPDATE aws_redshift_data_statements SET fingerprint='`+fingerprint(map[string]any{"ClusterIdentifier": "app-wh", "Database": "dev", "DbUser": "dbadmin", "Sql": "SELECT 2"})+`' WHERE client_token='live'`)
		return func(ctx context.Context) error {
			return rsdServe(ctx, e, "ExecuteStatement", `{"ClusterIdentifier":"app-wh","Database":"dev","DbUser":"dbadmin","Sql":"SELECT 2","ClientToken":"live"}`)
		}
	}
	t.Run("replay survives failure", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, replay) })
}

func TestRedshiftDataReadsReportStorageFaults(t *testing.T) {
	for op, body := range map[string]string{
		"DescribeStatement":  `{"Id":"22222222-2222-2222-2222-222222222222"}`,
		"GetStatementResult": `{"Id":"22222222-2222-2222-2222-222222222222"}`,
		"ListStatements":     `{"Status":"ALL"}`,
	} {
		t.Run(op, func(t *testing.T) {
			sweepFaultsMode(t, faultRecover, func(t *testing.T, db *sql.DB) func(context.Context) error {
				e := rsdFaultEngine(t, db)
				return func(ctx context.Context) error { return rsdServe(ctx, e, op, body) }
			})
		})
	}
}

func TestRedshiftDataDamagedResultAnswersInternalErrorAndKeepsTheRow(t *testing.T) {
	h := rsdHarness(t)
	id := h.rsdExec("SELECT 1")
	inject(t, h.db, `UPDATE aws_redshift_data_statements SET result='{not json' WHERE id='`+id+`'`)
	expect(t, h.rsd("GetStatementResult", map[string]any{"Id": id}), 500, "")
	var result string
	if err := h.db.QueryRow("SELECT result FROM aws_redshift_data_statements WHERE id=?", id).Scan(&result); err != nil || result != "{not json" {
		t.Fatalf("damaged row changed: %q %v", result, err)
	}
	expect(t, h.rsd("DescribeStatement", map[string]any{"Id": id}), 200, "")
}

func TestRedshiftDataFailsStatementsWhoseAliasIsAReservedWord(t *testing.T) {
	h := rsdHarness(t)
	for sql, word := range map[string]string{"SELECT 1 AS from": "from", "select 1 AS a, 2 as Select": "Select", "SELECT 1 AS user;": "user"} {
		id := h.rsdExec(sql)
		d := h.rsd("DescribeStatement", map[string]any{"Id": id})
		expect(t, d, 200, "")
		if d.body["Status"] != "FAILED" || d.body["Error"] != fmt.Sprintf("syntax error at or near %q", word) || d.body["HasResultSet"] != false {
			t.Fatalf("%q: %s", sql, d.raw)
		}
		expect(t, h.rsd("GetStatementResult", map[string]any{"Id": id}), 400, "ValidationException")
	}
	// START and CONNECT are not reserved words and serve as aliases after AS.
	h.rsdExec("SELECT 1 AS start, 2 AS connect, 3 AS fromage")
	if items, _ := h.rsd("ListStatements", map[string]any{}).body["Statements"].([]any); len(items) != 1 {
		t.Fatalf("finished statements %v", items)
	}
	// A database or user error comes first: the connection fails before parsing.
	d := h.rsd("DescribeStatement", map[string]any{"Id": h.rsdExec("SELECT 1 AS from", "DbUser", "reader")})
	if d.body["Error"] != `user "reader" does not exist` {
		t.Fatalf("connection error first: %s", d.raw)
	}
}

func TestRedshiftDataRunsOnlyOnTheDocumentedNodeTypes(t *testing.T) {
	h := rsdHarness(t)
	for i, node := range []string{"dc2.large", "dc2.8xlarge", "ds2.xlarge", "ra3.xlplus ", "RA3.XLPLUS"} {
		cluster := fmt.Sprintf("old-%d", i)
		h.warehouse("CreateCluster", "ClusterIdentifier", cluster, "NodeType", node, "MasterUsername", "dbadmin").result(t, "CreateCluster")
		h.now = h.now.Add(redshiftProvisioning)
		r := h.rsd("ExecuteStatement", rsdRun("SELECT 1", "ClusterIdentifier", cluster))
		expect(t, r, 400, "ValidationException")
		if !strings.Contains(str(r.body["Message"]), "node type") {
			t.Fatalf("%s: %s", node, r.raw)
		}
	}
	for i, node := range []string{"rg.large", "rg.xlarge", "rg.4xlarge", "rg.12xlarge", "ra3.large", "ra3.xlplus", "ra3.4xlarge", "ra3.16xlarge"} {
		cluster := fmt.Sprintf("new-%d", i)
		h.warehouse("CreateCluster", "ClusterIdentifier", cluster, "NodeType", node, "MasterUsername", "dbadmin").result(t, "CreateCluster")
		h.now = h.now.Add(redshiftProvisioning)
		h.rsdExec("SELECT 1", "ClusterIdentifier", cluster)
	}
	if h.rsdStatements() != 8 {
		t.Fatalf("statements %d", h.rsdStatements())
	}
}

func TestRedshiftDataListMatchesNonASCIIStatementNamePrefixes(t *testing.T) {
	h := rsdHarness(t)
	id := h.rsdExec("SELECT 1", "StatementName", "日本語テスト")
	h.rsdExec("SELECT 2", "StatementName", "日本")
	h.rsdExec("SELECT 3", "StatementName", "日")
	h.rsdExec("SELECT 4", "StatementName", "abc")
	names := func(prefix string) int {
		items, _ := h.rsd("ListStatements", map[string]any{"StatementName": prefix, "Status": "ALL"}).body["Statements"].([]any)
		return len(items)
	}
	for prefix, want := range map[string]int{"日本": 2, "日本語": 1, "日本語テスト": 1, "日": 3, "日本語テストX": 0, "本": 0, "a": 1, "ABC": 0} {
		if got := names(prefix); got != want {
			t.Fatalf("prefix %q: %d statements, want %d", prefix, got, want)
		}
	}
	items, _ := h.rsd("ListStatements", map[string]any{"StatementName": "日本語"}).body["Statements"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["Id"] != id {
		t.Fatalf("listed %v", items)
	}
}

func TestRedshiftDataBoundsStoredStatementBytesPerRegion(t *testing.T) {
	h := rsdHarness(t)
	sql := "SELECT 1" + strings.Repeat(" ", rsdMaxSQL-len("SELECT 1"))
	full := 0
	for {
		if full > rsdMaxStoredBytes/rsdMaxSQL {
			t.Fatalf("%d statements of 200 KB were stored without reaching the budget", full)
		}
		r := h.rsd("ExecuteStatement", rsdRun(sql))
		if r.status != 200 {
			expect(t, r, 400, "ValidationException")
			if !strings.Contains(str(r.body["Message"]), "bytes") {
				t.Fatalf("limit message %s", r.raw)
			}
			break
		}
		full++
	}
	var stored int64
	if err := h.db.QueryRow("SELECT SUM(length(query) + length(result)) FROM aws_redshift_data_statements").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if want := rsdMaxStoredBytes / (rsdMaxSQL + 20); full < want-1 || stored > rsdMaxStoredBytes {
		t.Fatalf("%d statements, %d bytes stored", full, stored)
	}
	// The budget is per Region, a short statement still fits, and expiry frees the budget.
	h.rsdExec("SELECT 1")
	expect(t, h.rsdIn("ap-northeast-1", rsdCaller, "ExecuteStatement", rsdRun(sql)), 400, "ResourceNotFoundException")
	h.now = h.now.Add(rsdRetention)
	h.rsdExec(sql)
	if h.rsdStatements() != 1 {
		t.Fatalf("expired statements kept: %d", h.rsdStatements())
	}
	// A replayed token does not store anything new, so it is answered even at the limit.
	h.rsdExec(sql, "ClientToken", "replay-1")
	for i := 0; h.rsd("ExecuteStatement", rsdRun(sql)).status == 200; i++ {
		if i > rsdMaxStoredBytes/rsdMaxSQL {
			t.Fatal("the budget was not reached again")
		}
	}
	h.rsdExec(sql, "ClientToken", "replay-1")
}
