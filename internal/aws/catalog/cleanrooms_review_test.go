package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// Every Clean Rooms read and write is refused by an explicit denial of its
// own action before anything is disclosed or changed.
func TestCleanRoomsEachOperationIsRefusedByItsOwnDenial(t *testing.T) {
	h := newCRHarness(t)
	w := h.world(2)
	membership := "/memberships/" + w.membership
	association := membership + "/configuredTableAssociations/" + w.association
	rule := "/configuredTables/" + w.table + "/analysisRule"
	pq := h.query(w, "SELECT SUM(amount) FROM orders")
	for action, call := range map[string]func() reply{
		"DeleteCollaboration":               func() reply { return h.cr("DELETE", "/collaborations/"+w.collaboration, nil) },
		"ListMembers":                       func() reply { return h.cr("GET", "/collaborations/"+w.collaboration+"/members", nil) },
		"ListMemberships":                   func() reply { return h.cr("GET", "/memberships", nil) },
		"UpdateMembership":                  func() reply { return h.cr("PATCH", membership, map[string]any{"queryLogStatus": "ENABLED"}) },
		"CreateConfiguredTableAnalysisRule": func() reply { return h.cr("POST", rule, crAggregationRule(3)) },
		"GetConfiguredTableAnalysisRule":    func() reply { return h.cr("GET", rule+"/AGGREGATION", nil) },
		"DeleteConfiguredTableAnalysisRule": func() reply { return h.cr("DELETE", rule+"/AGGREGATION", nil) },
		"GetConfiguredTableAssociation":     func() reply { return h.cr("GET", association, nil) },
		"ListConfiguredTableAssociations":   func() reply { return h.cr("GET", membership+"/configuredTableAssociations", nil) },
		"DeleteConfiguredTableAssociation":  func() reply { return h.cr("DELETE", association, nil) },
		"GetProtectedQuery":                 func() reply { return h.cr("GET", membership+"/protectedQueries/"+str(pq["id"]), nil) },
		"ListProtectedQueries":              func() reply { return h.cr("GET", membership+"/protectedQueries", nil) },
		"CreateMembership": func() reply {
			return h.cr("POST", "/memberships", map[string]any{"collaborationIdentifier": w.collaboration, "queryLogStatus": "DISABLED"})
		},
	} {
		t.Run(action, func(t *testing.T) {
			h.policy.deny = map[string]bool{"cleanrooms:" + action: true}
			defer func() { h.policy.deny = map[string]bool{} }()
			r := call()
			expect(t, r, 403, "AccessDeniedException")
			if strings.Contains(r.raw, w.membership) || strings.Contains(r.raw, w.table) {
				t.Fatalf("a denial disclosed state: %s", r.raw)
			}
		})
	}
	if h.kinds("collaboration") != 1 || h.kinds("configuredTableAssociation") != 1 || h.count("aws_cleanrooms_rules") != 1 || h.count("aws_cleanrooms_queries") != 1 {
		t.Fatal("a denied request changed state")
	}
	if m := crObj(h.ok("GET", membership, nil)["membership"]); m["queryLogStatus"] != "DISABLED" {
		t.Fatalf("a denied update changed the membership: %v", m)
	}
}

func TestCleanRoomsMembershipWithAssociationsCannotBeDeleted(t *testing.T) {
	h := newCRHarness(t)
	w := h.world(2)
	h.ok("POST", "/memberships/"+w.membership+"/configuredTableAssociations", map[string]any{"name": "described", "description": "second view\nof orders",
		"configuredTableIdentifier": w.table, "roleArn": "arn:aws:iam::000000000000:role/clean-rooms-reader"})
	expect(t, h.cr("DELETE", "/collaborations/"+w.collaboration, nil), 204, "")
	// The collaboration is gone, so only the associations keep the membership.
	r := h.cr("DELETE", "/memberships/"+w.membership, nil)
	expect(t, r, 409, "ConflictException")
	if !strings.Contains(r.raw, "2 configured table associations") || h.kinds("membership") != 1 {
		t.Fatalf("refusal %s", r.raw)
	}
	listed := h.ok("GET", "/memberships/"+w.membership+"/configuredTableAssociations", nil)["configuredTableAssociationSummaries"].([]any)
	for _, item := range listed {
		a := crObj(item)
		expect(t, h.cr("DELETE", "/memberships/"+w.membership+"/configuredTableAssociations/"+str(a["id"]), nil), 204, "")
	}
	expect(t, h.cr("DELETE", "/memberships/"+w.membership, nil), 204, "")
}

func TestCleanRoomsDescriptionIsStoredAndEmptyNamesAreRefused(t *testing.T) {
	h := newCRHarness(t)
	w := h.world(2)
	a := crObj(h.ok("POST", "/memberships/"+w.membership+"/configuredTableAssociations", map[string]any{"name": "second", "description": "line one\nline two",
		"configuredTableIdentifier": w.table, "roleArn": "arn:aws:iam::000000000000:role/clean-rooms-reader"})["configuredTableAssociation"])
	got := crObj(h.ok("GET", "/memberships/"+w.membership+"/configuredTableAssociations/"+str(a["id"]), nil)["configuredTableAssociation"])
	if got["description"] != "line one\nline two" {
		t.Fatalf("association %v", got)
	}
	expect(t, h.cr("POST", "/memberships/"+w.membership+"/configuredTableAssociations", map[string]any{"name": "",
		"configuredTableIdentifier": w.table, "roleArn": "arn:aws:iam::000000000000:role/clean-rooms-reader"}), 400, "ValidationException")
	if h.kinds("configuredTableAssociation") != 2 {
		t.Fatal("an empty association name was stored")
	}
}

func TestCleanRoomsDeprecatedEngineAndMLAreRefusedEverywhere(t *testing.T) {
	h := newCRHarness(t)
	id := str(crObj(h.ok("POST", "/collaborations", crCollaborationBody())["collaboration"])["id"])
	expect(t, h.cr("PATCH", "/collaborations/"+id, map[string]any{"analyticsEngine": "CLEAN_ROOMS_SQL", "name": "do not keep"}), 400, "ValidationException")
	expect(t, h.cr("PATCH", "/collaborations/"+id, map[string]any{"description": " \t"}), 400, "ValidationException")
	if c := crObj(h.ok("GET", "/collaborations/"+id, nil)["collaboration"]); c["analyticsEngine"] != nil || c["name"] != "study" || c["description"] != "joint study" {
		t.Fatalf("a refused update changed the collaboration: %v", c)
	}
	if c := crObj(h.ok("PATCH", "/collaborations/"+id, map[string]any{"analyticsEngine": "SPARK"})["collaboration"]); c["analyticsEngine"] != "SPARK" {
		t.Fatalf("SPARK update %v", c)
	}
	ml := crCollaborationBody(map[string]any{"accountId": "111122223333", "memberAbilities": []any{}, "displayName": "P",
		"mlMemberAbilities": map[string]any{"customMLMemberAbilities": []any{"CAN_RECEIVE_MODEL_OUTPUT"}}})
	expect(t, h.cr("POST", "/collaborations", ml), 400, "ValidationException")
	mlPay := crCollaborationBody(map[string]any{"accountId": "111122223333", "memberAbilities": []any{}, "displayName": "P",
		"paymentConfiguration": map[string]any{"queryCompute": map[string]any{"isResponsible": false}, "machineLearning": map[string]any{}}})
	expect(t, h.cr("POST", "/collaborations", mlPay), 400, "ValidationException")
	if h.kinds("collaboration") != 1 {
		t.Fatal("a refused collaboration was stored")
	}
}

func TestCleanRoomsJobPaymentAndLogStatusOnJoin(t *testing.T) {
	h := newCRHarness(t)
	body := crCollaborationBody()
	body["creatorPaymentConfiguration"] = map[string]any{"queryCompute": map[string]any{"isResponsible": true}, "jobCompute": map[string]any{"isResponsible": true}}
	id := str(crObj(h.ok("POST", "/collaborations", body)["collaboration"])["id"])
	join := map[string]any{"collaborationIdentifier": id, "queryLogStatus": "DISABLED", "jobLogStatus": "ENABLED",
		"paymentConfiguration": map[string]any{"queryCompute": map[string]any{"isResponsible": true}, "jobCompute": map[string]any{"isResponsible": false}}}
	expect(t, h.cr("POST", "/memberships", join), 400, "ValidationException")
	expect(t, h.cr("POST", "/memberships", map[string]any{"collaborationIdentifier": id, "queryLogStatus": "DISABLED",
		"defaultResultConfiguration": map[string]any{"outputConfiguration": map[string]any{}}}), 400, "ValidationException")
	if h.kinds("membership") != 0 {
		t.Fatal("a refused join stored a membership")
	}
	join["paymentConfiguration"] = map[string]any{"queryCompute": map[string]any{"isResponsible": true}, "jobCompute": map[string]any{"isResponsible": true}}
	m := crObj(h.ok("POST", "/memberships", join)["membership"])
	if m["jobLogStatus"] != "ENABLED" || lookupPath(m, "paymentConfiguration.jobCompute.isResponsible") != true {
		t.Fatalf("membership %v", m)
	}
}

func (h *crHarness) table(name string, extra map[string]any) string {
	h.t.Helper()
	body := map[string]any{"name": name, "analysisMethod": "DIRECT_QUERY", "allowedColumns": []any{"customer", "region", "amount"},
		"tableReference": map[string]any{"glue": map[string]any{"databaseName": "sales", "tableName": "orders"}}}
	for k, v := range extra {
		body[k] = v
	}
	return str(crObj(h.ok("POST", "/configuredTables", body)["configuredTable"])["id"])
}

func (h *crHarness) associate(w crWorld, name, table string) {
	h.t.Helper()
	h.ok("POST", "/memberships/"+w.membership+"/configuredTableAssociations", map[string]any{"name": name, "configuredTableIdentifier": table,
		"roleArn": "arn:aws:iam::000000000000:role/clean-rooms-reader"})
}

func crFailure(pq map[string]any) string {
	return str(crObj(pq["error"])["code"]) + " " + str(crObj(pq["error"])["message"])
}

func TestCleanRoomsQueriesNeedADirectQueryTableWithARuleAndALocalGlueTable(t *testing.T) {
	h := newCRHarness(t)
	w := h.world(2)
	both := h.table("both", map[string]any{"analysisMethod": "MULTIPLE", "selectedAnalysisMethods": []any{"DIRECT_JOB", "DIRECT_QUERY"}})
	multiple := h.table("multiple", map[string]any{"analysisMethod": "MULTIPLE"})
	job := h.table("job", map[string]any{"analysisMethod": "DIRECT_JOB"})
	bare := h.table("bare", nil)
	for _, id := range []string{both, multiple, job} {
		h.ok("POST", "/configuredTables/"+id+"/analysisRule", crAggregationRule(2))
	}
	h.associate(w, "both", both)
	h.associate(w, "multiple", multiple)
	h.associate(w, "job", job)
	h.associate(w, "bare", bare)
	if pq := h.query(w, "SELECT SUM(amount) FROM both"); pq["status"] != "SUCCESS" {
		t.Fatalf("MULTIPLE with DIRECT_QUERY selected: %v", pq)
	}
	for table, want := range map[string]string{"multiple": "does not allow direct queries", "job": "does not allow direct queries", "bare": "no analysis rule"} {
		if got := crFailure(h.query(w, "SELECT SUM(amount) FROM "+table)); !strings.HasPrefix(got, "INVALID_RESOURCE") || !strings.Contains(got, want) {
			t.Fatalf("%s: %s", table, got)
		}
	}
	// An Athena reference is stored unresolved and cannot be queried.
	athena := h.table("athena", map[string]any{"tableReference": map[string]any{"athena": map[string]any{"workGroup": "primary", "databaseName": "sales", "tableName": "orders"}}})
	h.ok("POST", "/configuredTables/"+athena+"/analysisRule", crAggregationRule(2))
	h.associate(w, "athena", athena)
	if got := crFailure(h.query(w, "SELECT SUM(amount) FROM athena")); !strings.Contains(got, "Glue table can be queried") {
		t.Fatalf("athena: %s", got)
	}
	// A Glue table of another Region exists, but the query runs in its own Region.
	h.glueIn("ap-northeast-1", "sales", "orders")
	tokyo := h.table("tokyo", map[string]any{"tableReference": map[string]any{"glue": map[string]any{"region": "ap-northeast-1", "databaseName": "sales", "tableName": "orders"}}})
	h.ok("POST", "/configuredTables/"+tokyo+"/analysisRule", crAggregationRule(2))
	h.associate(w, "tokyo", tokyo)
	if got := crFailure(h.query(w, "SELECT SUM(amount) FROM tokyo")); !strings.Contains(got, "must be in the collaboration's Region us-east-1") {
		t.Fatalf("tokyo: %s", got)
	}
	// A rule that requires the query runner to join cannot be met.
	joined := crAggregationRule(2)
	crObj(lookupPath(joined, "analysisRulePolicy.v1.aggregation"))["joinRequired"] = "QUERY_RUNNER"
	joinTable := h.table("joined", nil)
	h.ok("POST", "/configuredTables/"+joinTable+"/analysisRule", joined)
	h.associate(w, "joined", joinTable)
	if got := crFailure(h.query(w, "SELECT SUM(amount) FROM joined")); !strings.HasPrefix(got, "MALFORMED_QUERY") || !strings.Contains(got, "requires a join") {
		t.Fatalf("joinRequired: %s", got)
	}
	// A deleted rule leaves the associated table unqueryable.
	expect(t, h.cr("DELETE", "/configuredTables/"+both+"/analysisRule/AGGREGATION", nil), 204, "")
	if got := crFailure(h.query(w, "SELECT SUM(amount) FROM both")); !strings.Contains(got, "no analysis rule") {
		t.Fatalf("after the rule was deleted: %s", got)
	}
}

func (h *crHarness) glueIn(region, database, table string) {
	h.t.Helper()
	b := h.binding("glue")
	for target, input := range map[string]any{
		"CreateDatabase": map[string]any{"DatabaseInput": map[string]any{"Name": database}},
	} {
		h.glueCall(b, region, target, input)
	}
	h.glueCall(b, region, "CreateTable", map[string]any{"DatabaseName": database, "TableInput": map[string]any{"Name": table,
		"StorageDescriptor": map[string]any{"Location": "s3://data-bucket/orders/", "Columns": []any{map[string]any{"Name": "amount", "Type": "bigint"}},
			"SerdeInfo": map[string]any{"SerializationLibrary": crLazySimpleSerDe}}}})
}

func (h *crHarness) glueCall(b *binding, region, op string, input any) {
	h.t.Helper()
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+"."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-"+b.model.Metadata.JSONVersion)
	sign(req, b.signingName(), region)
	expect(h.t, h.do(req), 200, "")
}

func TestCleanRoomsConfiguredTableMustReferenceAnExistingGlueTable(t *testing.T) {
	h := newCRHarness(t)
	h.glueTable("customer:string", "region:string", "amount:bigint")
	missing := map[string]any{"name": "missing", "analysisMethod": "DIRECT_QUERY", "allowedColumns": []any{"customer"},
		"tableReference": map[string]any{"glue": map[string]any{"databaseName": "nodb", "tableName": "orders"}}}
	expect(t, h.cr("POST", "/configuredTables", missing), 404, "ResourceNotFoundException")
	crObj(lookupPath(missing, "tableReference"))["glue"] = map[string]any{"region": "ap-northeast-1", "databaseName": "sales", "tableName": "orders"}
	expect(t, h.cr("POST", "/configuredTables", missing), 404, "ResourceNotFoundException")
	if h.kinds("configuredTable") != 0 {
		t.Fatal("a configured table naming a missing Glue table was stored")
	}
	id := h.table("orders", nil)
	expect(t, h.cr("PATCH", "/configuredTables/"+id, map[string]any{"tableReference": map[string]any{"glue": map[string]any{"databaseName": "sales", "tableName": "nothere"}}}), 404, "ResourceNotFoundException")
	if ref := lookupPath(crObj(h.ok("GET", "/configuredTables/"+id, nil)["configuredTable"]), "tableReference.glue.tableName"); ref != "orders" {
		t.Fatalf("a refused update changed the reference: %v", ref)
	}
	// Once the Glue table is gone, updates that keep the reference still work.
	expect(t, h.json1("glue", "DeleteTable", map[string]any{"DatabaseName": "sales", "Name": "orders"}), 200, "")
	h.ok("PATCH", "/configuredTables/"+id, map[string]any{"description": "kept reference"})
	snowflake := map[string]any{"name": "snow", "analysisMethod": "DIRECT_QUERY", "allowedColumns": []any{"c"}, "tableReference": map[string]any{"snowflake": map[string]any{
		"secretArn": "arn:aws:secretsmanager:us-east-1:000000000000:secret:s", "accountIdentifier": "acct", "databaseName": "d", "tableName": "t", "schemaName": "s",
		"tableSchema": map[string]any{"v1": []any{map[string]any{"columnName": "c", "columnType": "VARCHAR"}}}}}}
	r := h.cr("POST", "/configuredTables", snowflake)
	expect(t, r, 400, "ValidationException")
	if !strings.Contains(r.raw, "Snowflake") || h.kinds("configuredTable") != 1 {
		t.Fatalf("snowflake %s", r.raw)
	}
}

func TestCleanRoomsAnalysisRuleOverTheDocumentedSizeIsRefused(t *testing.T) {
	h := newCRHarness(t)
	h.glueTable("customer:string", "region:string", "amount:bigint")
	id := h.table("orders", nil)
	big := crAggregationRule(2)
	// Long column names in many aggregate columns push the policy over 100 KB
	// while every list stays inside the request bounds.
	agg := crObj(lookupPath(big, "analysisRulePolicy.v1.aggregation"))
	columns := agg["aggregateColumns"].([]any)
	for i := 0; len(columns) < 800; i++ {
		columns = append(columns, map[string]any{"columnNames": []any{fmt.Sprintf("c%03d", i) + strings.Repeat("x", 120)}, "function": "SUM"})
	}
	agg["aggregateColumns"] = columns
	raw, _ := json.Marshal(big["analysisRulePolicy"])
	if len(raw) <= crRuleBytes {
		t.Fatalf("test policy is only %d bytes", len(raw))
	}
	expect(t, h.cr("POST", "/configuredTables/"+id+"/analysisRule", big), 402, "ServiceQuotaExceededException")
	if h.count("aws_cleanrooms_rules") != 0 {
		t.Fatal("an oversized rule was stored")
	}
}

func TestCleanRoomsResultDefaultIsRequiredWithoutARequestConfiguration(t *testing.T) {
	h := newCRHarness(t)
	h.glueTable("customer:string", "region:string", "amount:bigint")
	c := str(crObj(h.ok("POST", "/collaborations", crCollaborationBody())["collaboration"])["id"])
	m := str(crObj(h.ok("POST", "/memberships", map[string]any{"collaborationIdentifier": c, "queryLogStatus": "DISABLED"})["membership"])["id"])
	r := h.cr("POST", "/memberships/"+m+"/protectedQueries", map[string]any{"type": "SQL", "sqlParameters": map[string]any{"queryString": "SELECT SUM(amount) FROM orders"}})
	expect(t, r, 400, "ValidationException")
	if !strings.Contains(r.raw, "resultConfiguration is required") || h.count("aws_cleanrooms_queries") != 0 {
		t.Fatalf("refusal %s", r.raw)
	}
}

// The membership is re-read in the write transaction: one changed after it
// was planned and authorized is not queried.
func TestCleanRoomsMembershipChangedAfterPlanningIsNotQueried(t *testing.T) {
	h := newCRHarness(t)
	w := h.world(2)
	associationARN := "arn:aws:cleanrooms:us-east-1:000000000000:membership/" + w.membership + "/configuredtableassociation/" + w.association
	changed := false
	h.onAuth = func(action, resource string) {
		if action == "cleanrooms:StartProtectedQuery" && resource == associationARN && !changed {
			changed = true
			h.ok("PATCH", "/memberships/"+w.membership, map[string]any{"queryLogStatus": "ENABLED"})
		}
	}
	r := h.cr("POST", "/memberships/"+w.membership+"/protectedQueries", map[string]any{"type": "SQL", "sqlParameters": map[string]any{"queryString": "SELECT SUM(amount) FROM orders"}})
	expect(t, r, 400, "ValidationException")
	if !changed || !strings.Contains(r.raw, "changed while the query was prepared") || h.count("aws_cleanrooms_queries") != 0 || h.results() != 0 {
		t.Fatalf("a query ran against a changed membership: %s", r.raw)
	}
}

// NULL values do not count toward the COUNT_DISTINCT minimum of an output
// constraint: a group with one customer and NULL customers is removed.
func TestCleanRoomsNullValuesDoNotMeetTheMinimum(t *testing.T) {
	h := newCRHarness(t)
	w := h.world(2)
	h.s3.objects["data-bucket/orders/part-0.csv"] = []byte("customer,region,amount\nc1,east,10\n\\N,east,20\n\\N,east,30\nc2,west,1\nc3,west,2\n")
	pq := h.query(w, "SELECT region, SUM(amount) FROM orders GROUP BY region")
	got, _ := h.s3.object(strings.TrimPrefix(str(crObj(crObj(crObj(pq["result"])["output"])["s3"])["location"]), "s3://"))
	if got != "region,sum(amount)\nwest,3\n" {
		t.Fatalf("result %q", got)
	}
}

func TestCleanRoomsTagsFollowTheModelLimitAndRefuseReservedKeys(t *testing.T) {
	h := newCRHarness(t)
	h.glueTable("customer:string", "region:string", "amount:bigint")
	many := map[string]any{}
	for i := 0; i < crTagLimit; i++ {
		many[fmt.Sprintf("k%03d", i)] = "v"
	}
	id := h.table("orders", map[string]any{"tags": many})
	arn := "arn:aws:cleanrooms:us-east-1:000000000000:configuredtable/" + id
	if tags := h.ok("GET", "/tags/"+url.PathEscape(arn), nil)["tags"].(map[string]any); len(tags) != crTagLimit {
		t.Fatalf("%d tags stored, want %d", len(tags), crTagLimit)
	}
	expect(t, h.cr("POST", "/tags/"+url.PathEscape(arn), map[string]any{"tags": map[string]any{"one-more": "v"}}), 400, "ValidationException")
	for _, key := range []string{"aws:team", "AWS:team", "Aws:x"} {
		expect(t, h.cr("POST", "/tags/"+url.PathEscape(arn), map[string]any{"tags": map[string]any{key: "v"}}), 400, "ValidationException")
		expect(t, h.cr("POST", "/collaborations", func() map[string]any { b := crCollaborationBody(); b["tags"] = map[string]any{key: "v"}; return b }()), 400, "ValidationException")
		expect(t, h.cr("POST", "/configuredTables", map[string]any{"name": "t", "analysisMethod": "DIRECT_QUERY", "allowedColumns": []any{"customer"}, "tags": map[string]any{key: "v"},
			"tableReference": map[string]any{"glue": map[string]any{"databaseName": "sales", "tableName": "orders"}}}), 400, "ValidationException")
	}
	if tags := h.ok("GET", "/tags/"+url.PathEscape(arn), nil)["tags"].(map[string]any); len(tags) != crTagLimit || h.kinds("collaboration") != 0 || h.kinds("configuredTable") != 1 {
		t.Fatalf("a refused tag request changed state: %d tags", len(tags))
	}
	// A key that only contains aws: later is an ordinary key.
	c := crCollaborationBody()
	c["tags"] = map[string]any{"team:aws:x": "v"}
	h.ok("POST", "/collaborations", c)
}

func TestCleanRoomsQueryNeedsTheBridgeAndTheCallersWritePermission(t *testing.T) {
	h := newCRHarness(t)
	w := h.world(2)
	h.policy.deny["s3:PutObject"] = true
	pq := h.query(w, "SELECT SUM(amount) FROM orders")
	if got := crFailure(pq); !strings.HasPrefix(got, "RESOURCE_ACCESS_DENIED The caller may not write s3://results/out/"+str(pq["id"])) || h.results() != 0 {
		t.Fatalf("caller without s3:PutObject: %s", got)
	}
	delete(h.policy.deny, "s3:PutObject")
	expect(t, h.cr("GET", "/memberships/"+w.membership+"/protectedQueries/00000000-0000-4000-8000-000000000000", nil), 404, "ResourceNotFoundException")
	// A row damaged outside the API is reported, not repaired.
	if _, err := h.db.Exec("UPDATE aws_cleanrooms_queries SET document='{' WHERE id=?", pq["id"]); err != nil {
		t.Fatal(err)
	}
	expect(t, h.cr("GET", "/memberships/"+w.membership+"/protectedQueries/"+str(pq["id"]), nil), 500, "")
	expect(t, h.cr("GET", "/memberships/"+w.membership+"/protectedQueries", nil), 500, "")
	// An engine composed without the S3 bridge refuses queries and records nothing.
	h.s3 = nil
	engine, err := New(h.db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: h.authorize, Now: func() time.Time { return h.now }}, []*Service{glue, cleanRooms})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	r := h.cr("POST", "/memberships/"+w.membership+"/protectedQueries", map[string]any{"type": "SQL", "sqlParameters": map[string]any{"queryString": "SELECT SUM(amount) FROM orders"}})
	expect(t, r, 400, "ValidationException")
	if !strings.Contains(r.raw, "local S3 bridge") || h.count("aws_cleanrooms_queries") != 1 {
		t.Fatalf("without a bridge: %s", r.raw)
	}
	if (&CleanRoomsS3Error{Message: "m"}).Error() != "m" || crMalformed("x %d", 1).Error() != "x 1" {
		t.Fatal("error text")
	}
}
