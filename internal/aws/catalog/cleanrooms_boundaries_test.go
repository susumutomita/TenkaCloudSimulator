package catalog

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
)

func (h *crHarness) count(table string) int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func (h *crHarness) kinds(kind string) int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='cleanrooms' AND kind=?", kind).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func (h *crHarness) results() int {
	h.s3.mu.Lock()
	defer h.s3.mu.Unlock()
	n := 0
	for k := range h.s3.objects {
		if strings.HasPrefix(k, "results/") {
			n++
		}
	}
	return n
}

func crCollaborationBody(members ...any) map[string]any {
	return map[string]any{"name": "study", "description": "joint study", "members": append([]any{}, members...),
		"creatorMemberAbilities": []any{"CAN_QUERY", "CAN_RECEIVE_RESULTS"}, "creatorDisplayName": "Creator", "queryLogStatus": "DISABLED"}
}

func TestCleanRoomsMembershipActivatesTheCreatorAndReportsWireTimestamps(t *testing.T) {
	h := newCRHarness(t)
	partner := map[string]any{"accountId": "111122223333", "memberAbilities": []any{}, "displayName": "Partner"}
	c := crObj(h.ok("POST", "/collaborations", crCollaborationBody(partner))["collaboration"])
	id := str(c["id"])
	if c["memberStatus"] != "INVITED" || c["membershipId"] != nil {
		t.Fatalf("new collaboration %v", c)
	}
	if n, ok := c["createTime"].(json.Number); !ok || !strings.HasSuffix(string(n), ".123") {
		t.Fatalf("createTime is not epoch seconds with milliseconds: %#v", c["createTime"])
	}
	m := crObj(h.ok("POST", "/memberships", map[string]any{"collaborationIdentifier": id, "queryLogStatus": "ENABLED"})["membership"])
	if m["status"] != "ACTIVE" || m["collaborationName"] != "study" || m["collaborationCreatorAccountId"] != "000000000000" ||
		crObj(crObj(m["paymentConfiguration"])["queryCompute"])["isResponsible"] != true || m["arn"] != "arn:aws:cleanrooms:us-east-1:000000000000:membership/"+str(m["id"]) {
		t.Fatalf("membership %v", m)
	}
	if _, ok := m["updateTime"].(json.Number); !ok {
		t.Fatalf("updateTime %#v", m["updateTime"])
	}
	c = crObj(h.ok("GET", "/collaborations/"+id, nil)["collaboration"])
	if c["memberStatus"] != "ACTIVE" || c["membershipId"] != m["id"] || c["membershipArn"] != m["arn"] {
		t.Fatalf("collaboration after joining %v", c)
	}
	members := h.ok("GET", "/collaborations/"+id+"/members", nil)["memberSummaries"].([]any)
	creator, invited := crObj(members[0]), crObj(members[1])
	if len(members) != 2 || creator["status"] != "ACTIVE" || creator["membershipId"] != m["id"] || invited["status"] != "INVITED" || invited["accountId"] != "111122223333" ||
		crObj(crObj(invited["paymentConfiguration"])["queryCompute"])["isResponsible"] != false {
		t.Fatalf("members %v", members)
	}
	expect(t, h.cr("POST", "/memberships", map[string]any{"collaborationIdentifier": id, "queryLogStatus": "DISABLED"}), 409, "ConflictException")
	if h.kinds("membership") != 1 {
		t.Fatal("a repeated join stored a membership")
	}
	// A rename shows in the membership, which reads the collaboration.
	h.ok("PATCH", "/collaborations/"+id, map[string]any{"name": "renamed"})
	if got := crObj(h.ok("GET", "/memberships/"+str(m["id"]), nil)["membership"]); got["collaborationName"] != "renamed" {
		t.Fatalf("membership after rename %v", got)
	}
}

func TestCleanRoomsCollaborationRefusalsStoreNothing(t *testing.T) {
	h := newCRHarness(t)
	var many []any
	for i := 0; i <= crInvitedMembers; i++ {
		many = append(many, map[string]any{"accountId": fmt.Sprintf("1111222233%02d", i), "memberAbilities": []any{}, "displayName": "P"})
	}
	cases := map[string]struct {
		body   map[string]any
		status int
		code   string
	}{
		"eleven invited":  {crCollaborationBody(many...), 402, "ServiceQuotaExceededException"},
		"creator invited": {crCollaborationBody(map[string]any{"accountId": "000000000000", "memberAbilities": []any{}, "displayName": "Me"}), 400, "ValidationException"},
		"repeated member": {crCollaborationBody(many[0], many[0]), 400, "ValidationException"},
		"blank name":      {func() map[string]any { b := crCollaborationBody(); b["name"] = " \t "; return b }(), 400, "ValidationException"},
		"control char":    {func() map[string]any { b := crCollaborationBody(); b["creatorDisplayName"] = "a\u0007b"; return b }(), 400, "ValidationException"},
		"newline in name": {func() map[string]any { b := crCollaborationBody(); b["name"] = "a\nb"; return b }(), 400, "ValidationException"},
		"clean rooms sql": {func() map[string]any { b := crCollaborationBody(); b["analyticsEngine"] = "CLEAN_ROOMS_SQL"; return b }(), 400, "ValidationException"},
		"encryption": {func() map[string]any {
			b := crCollaborationBody()
			b["dataEncryptionMetadata"] = map[string]any{"allowCleartext": true, "allowDuplicates": true, "allowJoinsOnColumnsWithDifferentNames": true, "preserveNulls": true}
			return b
		}(), 400, "ValidationException"},
		"ml payment": {func() map[string]any {
			b := crCollaborationBody()
			b["creatorPaymentConfiguration"] = map[string]any{"queryCompute": map[string]any{"isResponsible": true}, "machineLearning": map[string]any{}}
			return b
		}(), 400, "ValidationException"},
		"two query payers": {func() map[string]any {
			b := crCollaborationBody(map[string]any{"accountId": "111122223333", "memberAbilities": []any{}, "displayName": "P", "paymentConfiguration": map[string]any{"queryCompute": map[string]any{"isResponsible": true}}})
			b["creatorPaymentConfiguration"] = map[string]any{"queryCompute": map[string]any{"isResponsible": true}}
			return b
		}(), 400, "ValidationException"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			expect(t, h.cr("POST", "/collaborations", tc.body), tc.status, tc.code)
			if h.kinds("collaboration") != 0 || h.count("aws_cleanrooms_members") != 0 {
				t.Fatal("a refused collaboration was stored")
			}
		})
	}
	ten := crCollaborationBody(many[:crInvitedMembers]...)
	ten["description"] = "line one\nline two"
	h.ok("POST", "/collaborations", ten)
	if h.count("aws_cleanrooms_members") != crInvitedMembers+1 {
		t.Fatal("ten invited members and the creator were not stored")
	}
}

func TestCleanRoomsPaymentMustMatchWhatTheCreatorConfigured(t *testing.T) {
	h := newCRHarness(t)
	body := crCollaborationBody()
	body["creatorMemberAbilities"] = []any{"CAN_RECEIVE_RESULTS"}
	body["creatorPaymentConfiguration"] = map[string]any{"queryCompute": map[string]any{"isResponsible": true}}
	id := str(crObj(h.ok("POST", "/collaborations", body)["collaboration"])["id"])
	join := map[string]any{"collaborationIdentifier": id, "queryLogStatus": "DISABLED"}
	expect(t, h.cr("POST", "/memberships", join), 400, "ValidationException")
	join["paymentConfiguration"] = map[string]any{"queryCompute": map[string]any{"isResponsible": false}}
	expect(t, h.cr("POST", "/memberships", join), 400, "ValidationException")
	if h.kinds("membership") != 0 {
		t.Fatal("a refused join stored a membership")
	}
	join["paymentConfiguration"] = map[string]any{"queryCompute": map[string]any{"isResponsible": true}}
	h.ok("POST", "/memberships", join)
}

func TestCleanRoomsResultConfigurationIsValidated(t *testing.T) {
	h := newCRHarness(t)
	id := str(crObj(h.ok("POST", "/collaborations", crCollaborationBody())["collaboration"])["id"])
	for name, s3 := range map[string]map[string]any{
		"parquet":      {"resultFormat": "PARQUET", "bucket": "results"},
		"ip bucket":    {"resultFormat": "CSV", "bucket": "192.168.1.1"},
		"underscore":   {"resultFormat": "CSV", "bucket": "has_underscore"},
		"edge hyphen":  {"resultFormat": "CSV", "bucket": "-results"},
		"empty label":  {"resultFormat": "CSV", "bucket": "a..b"},
		"upper bucket": {"resultFormat": "CSV", "bucket": "Results"},
	} {
		expect(t, h.cr("POST", "/memberships", map[string]any{"collaborationIdentifier": id, "queryLogStatus": "DISABLED",
			"defaultResultConfiguration": map[string]any{"outputConfiguration": map[string]any{"s3": s3}}}), 400, "ValidationException")
		if h.kinds("membership") != 0 {
			t.Fatalf("%s: a refused join stored a membership", name)
		}
	}
	expect(t, h.cr("POST", "/memberships", map[string]any{"collaborationIdentifier": id, "queryLogStatus": "DISABLED",
		"defaultJobResultConfiguration": map[string]any{"outputConfiguration": map[string]any{"s3": map[string]any{"bucket": "results"}}, "roleArn": "arn:aws:iam::000000000000:role/results-writer"}}), 400, "ValidationException")
	h.ok("POST", "/memberships", map[string]any{"collaborationIdentifier": id, "queryLogStatus": "DISABLED",
		"defaultResultConfiguration": map[string]any{"outputConfiguration": map[string]any{"s3": map[string]any{"resultFormat": "CSV", "bucket": "my.results-1"}}}})
}

func TestCleanRoomsAnalysisRuleIsValidatedAndUnique(t *testing.T) {
	h := newCRHarness(t)
	h.glueTable("customer:string", "region:string", "amount:bigint")
	table := str(crObj(h.ok("POST", "/configuredTables", map[string]any{"name": "orders", "analysisMethod": "DIRECT_QUERY",
		"tableReference": map[string]any{"glue": map[string]any{"databaseName": "sales", "tableName": "orders"}},
		"allowedColumns": []any{"customer", "region", "amount"}})["configuredTable"])["id"])
	path := "/configuredTables/" + table + "/analysisRule"
	notAllowed := crAggregationRule(2)
	crObj(lookupPath(notAllowed, "analysisRulePolicy.v1.aggregation"))["dimensionColumns"] = []any{"country"}
	overlap := crAggregationRule(2)
	crObj(lookupPath(overlap, "analysisRulePolicy.v1.aggregation"))["dimensionColumns"] = []any{"amount"}
	required := crAggregationRule(2)
	crObj(lookupPath(required, "analysisRulePolicy.v1.aggregation"))["additionalAnalyses"] = "REQUIRED"
	list := map[string]any{"analysisRuleType": "LIST", "analysisRulePolicy": map[string]any{"v1": map[string]any{"list": map[string]any{"joinColumns": []any{"customer"}, "listColumns": []any{"region"}}}}}
	mismatch := crAggregationRule(2)
	mismatch["analysisRuleType"] = "CUSTOM"
	for name, body := range map[string]map[string]any{"column not allowed": notAllowed, "dimension also aggregated": overlap, "required additional analyses": required, "list": list, "type mismatch": mismatch} {
		expect(t, h.cr("POST", path, body), 400, "ValidationException")
		if h.count("aws_cleanrooms_rules") != 0 {
			t.Fatalf("%s: a refused rule was stored", name)
		}
	}
	rule := crObj(h.ok("POST", path, crAggregationRule(2))["analysisRule"])
	if rule["type"] != "AGGREGATION" || rule["configuredTableId"] != table {
		t.Fatalf("rule %v", rule)
	}
	expect(t, h.cr("POST", path, crAggregationRule(3)), 409, "ConflictException")
	got := crObj(h.ok("GET", path+"/AGGREGATION", nil)["analysisRule"])
	if crObj(crObj(lookupPath(got, "policy.v1.aggregation").(map[string]any)["outputConstraints"].([]any)[0]))["minimum"] != json.Number("2") {
		t.Fatalf("rule read back %v", got)
	}
	expect(t, h.cr("GET", path+"/LIST", nil), 404, "ResourceNotFoundException")
	if types := crObj(h.ok("GET", "/configuredTables/"+table, nil)["configuredTable"])["analysisRuleTypes"].([]any); len(types) != 1 || types[0] != "AGGREGATION" {
		t.Fatalf("analysisRuleTypes %v", types)
	}
	// The rule names amount, so allowedColumns cannot drop it.
	expect(t, h.cr("PATCH", "/configuredTables/"+table, map[string]any{"allowedColumns": []any{"customer", "region"}}), 409, "ConflictException")
	if cols := crObj(h.ok("GET", "/configuredTables/"+table, nil)["configuredTable"])["allowedColumns"].([]any); len(cols) != 3 {
		t.Fatalf("a refused update changed allowedColumns: %v", cols)
	}
	h.ok("PATCH", "/configuredTables/"+table, map[string]any{"allowedColumns": []any{"customer", "region", "amount", "extra"}})
	expect(t, h.cr("DELETE", path+"/LIST", nil), 404, "ResourceNotFoundException")
	expect(t, h.cr("DELETE", path+"/AGGREGATION", nil), 204, "")
	if types := crObj(h.ok("GET", "/configuredTables/"+table, nil)["configuredTable"])["analysisRuleTypes"].([]any); len(types) != 0 || h.count("aws_cleanrooms_rules") != 0 {
		t.Fatalf("analysisRuleTypes after delete %v", types)
	}
	h.ok("PATCH", "/configuredTables/"+table, map[string]any{"allowedColumns": []any{"customer"}})
	var wide []any
	for i := 0; i <= crAllowedColumns; i++ {
		wide = append(wide, fmt.Sprintf("c%d", i))
	}
	expect(t, h.cr("PATCH", "/configuredTables/"+table, map[string]any{"allowedColumns": wide}), 402, "ServiceQuotaExceededException")
}

func TestCleanRoomsQueriesFailWithMalformedQueryWhenTheRuleDoesNotAllowThem(t *testing.T) {
	h := newCRHarness(t)
	w := h.world(2)
	for sql, fragment := range map[string]string{
		"SELECT customer, SUM(amount) FROM orders GROUP BY customer":              "cannot be selected",
		"SELECT region, SUM(amount) FROM orders":                                  "must appear in GROUP BY",
		"SELECT region FROM orders GROUP BY region":                               "at least one aggregate",
		"SELECT region, COUNT(amount) FROM orders GROUP BY region":                "does not allow COUNT",
		"SELECT region, SUM(DISTINCT amount) FROM orders GROUP BY region":         "does not allow SUM_DISTINCT",
		"SELECT SUM(amount) FROM orders WHERE customer = 'c1'":                    "cannot be filtered",
		"SELECT SUM(amount) FROM orders GROUP BY customer":                        "cannot be grouped",
		"SELECT SUM(amount) FROM other":                                           "No configured table association named other",
		"SELECT SUM(amount) FROM orders ORDER BY region":                          "ORDER",
		"SELECT SUM(amount) FROM orders JOIN orders ON region = region":           "JOIN",
		"SELECT COUNT(*) FROM orders":                                             "COUNT(*)",
		"SELECT SUM(amount amount) FROM orders":                                   "Expected )",
		"DELETE FROM orders":                                                      "Only a SELECT",
		"SELECT SUM(amount) FROM orders WHERE region = 5":                         "cannot be compared",
		"SELECT SUM(amount) FROM orders LIMIT 1":                                  "LIMIT",
		"SELECT SUM(amount) FROM orders WHERE region = 'east' OR region = 'west'": "OR",
	} {
		pq := h.query(w, sql)
		failure := crObj(pq["error"])
		if pq["status"] != "FAILED" || failure["code"] != "MALFORMED_QUERY" || !strings.Contains(str(failure["message"]), fragment) {
			t.Fatalf("%s: %v", sql, pq)
		}
		if pq["result"] != nil {
			t.Fatalf("%s reported a result", sql)
		}
	}
	if h.results() != 0 {
		t.Fatalf("failed queries wrote %d results", h.results())
	}
}

func TestCleanRoomsOutputConstraintAppliesEvenWhenTheQueryDoesNotUseTheColumn(t *testing.T) {
	h := newCRHarness(t)
	w := h.world(3)
	pq := h.query(w, "SELECT region, SUM(amount) AS total FROM orders WHERE region <> 'north' GROUP BY region;")
	got, _ := h.s3.object(strings.TrimPrefix(str(crObj(crObj(crObj(pq["result"])["output"])["s3"])["location"]), "s3://"))
	if pq["status"] != "SUCCESS" || got != "region,total\neast,60\n" {
		t.Fatalf("query %v result %q", pq, got)
	}
	// Without GROUP BY all rows form one group: six rows, five customers.
	pq = h.query(w, "select count(distinct customer), sum(amount) from ORDERS where region = 'east'")
	got, _ = h.s3.object(strings.TrimPrefix(str(crObj(crObj(crObj(pq["result"])["output"])["s3"])["location"]), "s3://"))
	if got != "count(DISTINCT customer),sum(amount)\n3,60\n" {
		t.Fatalf("result %q", got)
	}
	pq = h.query(w, "SELECT SUM(amount) FROM orders WHERE region = 'north'")
	got, _ = h.s3.object(strings.TrimPrefix(str(crObj(crObj(crObj(pq["result"])["output"])["s3"])["location"]), "s3://"))
	if got != "sum(amount)\n" {
		t.Fatalf("a group below the minimum was released: %q", got)
	}
}

func TestCleanRoomsDataIsReadAsHiveTextWithinTheSimulatorLimits(t *testing.T) {
	h := newCRHarness(t)
	w := h.world(2)
	h.s3.objects["data-bucket/orders/part-1.csv"] = []byte("customer,region,amount\nc6,west,x\nc7,west,\\N\nc8,west\n")
	h.s3.objects["data-bucket/orders/_SUCCESS"] = []byte("c9,west,1000\n")
	h.s3.objects["data-bucket/orders/.hidden"] = []byte("c9,west,1000\n")
	h.s3.objects["data-bucket/orders/nested/part"] = []byte("c9,west,1000\n")
	pq := h.query(w, "SELECT region, COUNT(DISTINCT customer), SUM(amount), AVG(amount) FROM orders GROUP BY region")
	got, _ := h.s3.object(strings.TrimPrefix(str(crObj(crObj(crObj(pq["result"])["output"])["s3"])["location"]), "s3://"))
	if got != "region,count(DISTINCT customer),sum(amount),avg(amount)\neast,3,60,20\nwest,5,12,6\n" {
		t.Fatalf("result %q %v", got, pq)
	}
	h.s3.objects["data-bucket/orders/bad.csv"] = []byte("c1,east,1\r\n")
	pq = h.query(w, "SELECT SUM(amount) FROM orders")
	if crObj(pq["error"])["code"] != "INVALID_RESOURCE" {
		t.Fatalf("carriage return: %v", pq)
	}
	h.s3.objects["data-bucket/orders/bad.csv"] = []byte{0xff, '\n'}
	if pq = h.query(w, "SELECT SUM(amount) FROM orders"); crObj(pq["error"])["code"] != "INVALID_RESOURCE" {
		t.Fatalf("invalid UTF-8: %v", pq)
	}
	delete(h.s3.objects, "data-bucket/orders/bad.csv")
	for i := 0; i < crMaxObjects; i++ {
		h.s3.objects[fmt.Sprintf("data-bucket/orders/many-%03d", i)] = []byte("")
	}
	if pq = h.query(w, "SELECT SUM(amount) FROM orders"); crObj(pq["error"])["code"] != "INSUFFICIENT_COMPUTE" {
		t.Fatalf("more than %d objects: %v", crMaxObjects, pq)
	}
	for i := 0; i < crMaxObjects; i++ {
		delete(h.s3.objects, fmt.Sprintf("data-bucket/orders/many-%03d", i))
	}
	h.s3.objects["data-bucket/orders/big"] = []byte(strings.Repeat("c,east,1\n", crMaxRows+1))
	if pq = h.query(w, "SELECT SUM(amount) FROM orders"); crObj(pq["error"])["code"] != "INSUFFICIENT_COMPUTE" {
		t.Fatalf("more than %d rows: %v", crMaxRows, pq)
	}
	h.s3.objects["data-bucket/orders/big"] = []byte("customer,region,amount\nc1,east,9223372036854775807\n")
	if pq = h.query(w, "SELECT SUM(amount) FROM orders"); !strings.Contains(str(crObj(pq["error"])["message"]), "overflows") {
		t.Fatalf("overflow: %v", pq)
	}
	if h.results() != 1 {
		t.Fatalf("%d results, want only the successful one", h.results())
	}
}

func TestCleanRoomsGlueTableLayoutsTheSimulatorCannotReadFailTheQuery(t *testing.T) {
	for name, change := range map[string]func(map[string]any){
		"partitioned": func(d map[string]any) { d["PartitionKeys"] = []any{map[string]any{"Name": "dt", "Type": "string"}} },
		"parquet": func(d map[string]any) {
			crObj(crObj(d["StorageDescriptor"])["SerdeInfo"])["SerializationLibrary"] = "org.apache.hadoop.hive.ql.io.parquet.serde.ParquetHiveSerDe"
		},
		"input format": func(d map[string]any) {
			crObj(d["StorageDescriptor"])["InputFormat"] = "org.apache.hadoop.hive.ql.io.parquet.MapredParquetInputFormat"
		},
		"timestamp": func(d map[string]any) {
			crObj(d["StorageDescriptor"])["Columns"].([]any)[2].(map[string]any)["Type"] = "timestamp"
		},
		"no location": func(d map[string]any) { crObj(d["StorageDescriptor"])["Location"] = "hdfs://x" },
		"long delim": func(d map[string]any) {
			crObj(crObj(crObj(d["StorageDescriptor"])["SerdeInfo"])["Parameters"])["field.delim"] = ",,"
		},
		"serde param": func(d map[string]any) {
			crObj(crObj(crObj(d["StorageDescriptor"])["SerdeInfo"])["Parameters"])["escape.delim"] = "\\"
		},
		"header two": func(d map[string]any) { crObj(d["Parameters"])["skip.header.line.count"] = "2" },
	} {
		t.Run(name, func(t *testing.T) {
			h := newCRHarness(t)
			w := h.world(2)
			r, err := findBy(h.db, "glue", "us-east-1", "table", "sales", "orders", "name")
			if err != nil {
				t.Fatal(err)
			}
			change(r.Document)
			raw, _ := json.Marshal(r.Document)
			if _, err := h.db.Exec("UPDATE aws_catalog_resources SET document=? WHERE arn=?", string(raw), r.ARN); err != nil {
				t.Fatal(err)
			}
			pq := h.query(w, "SELECT SUM(amount) FROM orders")
			if pq["status"] != "FAILED" || crObj(pq["error"])["code"] != "INVALID_RESOURCE" || h.results() != 0 {
				t.Fatalf("query %v", pq)
			}
		})
	}
	h := newCRHarness(t)
	w := h.world(2)
	expect(t, h.json1("glue", "DeleteTable", map[string]any{"DatabaseName": "sales", "Name": "orders"}), 200, "")
	if pq := h.query(w, "SELECT SUM(amount) FROM orders"); crObj(pq["error"])["code"] != "RESOURCE_NOT_FOUND" {
		t.Fatalf("missing Glue table: %v", pq)
	}
}

func TestCleanRoomsBridgeFailuresFailTheQueryAndWriteNothing(t *testing.T) {
	for _, op := range []string{"table", "list", "get", "put"} {
		t.Run(op, func(t *testing.T) {
			h := newCRHarness(t)
			w := h.world(2)
			h.s3.deny[op] = true
			pq := h.query(w, "SELECT region, SUM(amount) FROM orders GROUP BY region")
			if pq["status"] != "FAILED" || crObj(pq["error"])["code"] != "RESOURCE_ACCESS_DENIED" || h.results() != 0 {
				t.Fatalf("query %v", pq)
			}
			if h.count("aws_cleanrooms_queries") != 1 {
				t.Fatal("the failed query was not recorded")
			}
		})
	}
	// A storage fault is not a query failure: the request fails and nothing is recorded.
	h := newCRHarness(t)
	w := h.world(2)
	h.s3.fault = errors.New("disk I/O error")
	r := h.cr("POST", "/memberships/"+w.membership+"/protectedQueries", map[string]any{"type": "SQL", "sqlParameters": map[string]any{"queryString": "SELECT SUM(amount) FROM orders"}})
	if r.status != 500 || h.count("aws_cleanrooms_queries") != 0 {
		t.Fatalf("storage fault %d %s", r.status, r.raw)
	}
}

func TestCleanRoomsStartProtectedQueryRefusesBeforeRecording(t *testing.T) {
	h := newCRHarness(t)
	w := h.world(2)
	start := func(body map[string]any) reply {
		return h.cr("POST", "/memberships/"+w.membership+"/protectedQueries", body)
	}
	sqlp := map[string]any{"queryString": "SELECT SUM(amount) FROM orders"}
	for name, body := range map[string]map[string]any{
		"empty query": {"type": "SQL", "sqlParameters": map[string]any{"queryString": "  "}},
		"template":    {"type": "SQL", "sqlParameters": map[string]any{"analysisTemplateArn": "arn:aws:cleanrooms:us-east-1:000000000000:membership/" + w.membership + "/analysistemplate/x"}},
		"member out":  {"type": "SQL", "sqlParameters": sqlp, "resultConfiguration": map[string]any{"outputConfiguration": map[string]any{"member": map[string]any{"accountId": "000000000000"}}}},
		"parquet out": {"type": "SQL", "sqlParameters": sqlp, "resultConfiguration": map[string]any{"outputConfiguration": map[string]any{"s3": map[string]any{"resultFormat": "PARQUET", "bucket": "results"}}}},
	} {
		expect(t, start(body), 400, "ValidationException")
		if h.count("aws_cleanrooms_queries") != 0 {
			t.Fatalf("%s: a refused query was recorded", name)
		}
	}
	expect(t, h.cr("POST", "/memberships/00000000-0000-4000-8000-000000000000/protectedQueries", map[string]any{"type": "SQL", "sqlParameters": sqlp}), 404, "ResourceNotFoundException")
	// An explicit result configuration overrides the membership default.
	pq := crObj(h.ok("POST", "/memberships/"+w.membership+"/protectedQueries", map[string]any{"type": "SQL", "sqlParameters": sqlp,
		"computeConfiguration": map[string]any{"worker": map[string]any{"type": "CR.1X", "number": 2}},
		"resultConfiguration":  map[string]any{"outputConfiguration": map[string]any{"s3": map[string]any{"resultFormat": "CSV", "bucket": "elsewhere", "keyPrefix": "/a/b/"}}}})["protectedQuery"])
	if str(crObj(crObj(crObj(pq["result"])["output"])["s3"])["location"]) != "s3://elsewhere/a/b/"+str(pq["id"])+"/result.csv" || crObj(crObj(pq["computeConfiguration"])["worker"])["type"] != "CR.1X" {
		t.Fatalf("query %v", pq)
	}
}

func TestCleanRoomsQueryNeedsAbilitiesAndAnAllowedResultRegion(t *testing.T) {
	h := newCRHarness(t)
	h.glueTable("customer:string", "region:string", "amount:bigint")
	run := func(abilities []any, regions []any) reply {
		body := crCollaborationBody()
		body["creatorMemberAbilities"] = abilities
		if regions != nil {
			body["allowedResultRegions"] = regions
		}
		c := str(crObj(h.ok("POST", "/collaborations", body)["collaboration"])["id"])
		m := str(crObj(h.ok("POST", "/memberships", map[string]any{"collaborationIdentifier": c, "queryLogStatus": "DISABLED"})["membership"])["id"])
		return h.cr("POST", "/memberships/"+m+"/protectedQueries", map[string]any{"type": "SQL", "sqlParameters": map[string]any{"queryString": "SELECT SUM(amount) FROM orders"},
			"resultConfiguration": map[string]any{"outputConfiguration": map[string]any{"s3": map[string]any{"resultFormat": "CSV", "bucket": "results"}}}})
	}
	expect(t, run([]any{"CAN_RECEIVE_RESULTS"}, nil), 400, "ValidationException")
	expect(t, run([]any{"CAN_QUERY"}, nil), 400, "ValidationException")
	expect(t, run([]any{"CAN_QUERY", "CAN_RECEIVE_RESULTS"}, []any{"eu-west-1"}), 400, "ValidationException")
	// With both abilities the query runs; this membership has no association, so it fails as a query.
	if r := run([]any{"CAN_QUERY", "CAN_RECEIVE_RESULTS"}, nil); r.status != 200 || crObj(crObj(r.body["protectedQuery"])["error"])["code"] != "MALFORMED_QUERY" {
		t.Fatalf("query %d %s", r.status, r.raw)
	}
	if h.count("aws_cleanrooms_queries") != 1 {
		t.Fatalf("%d queries recorded, want only the allowed one", h.count("aws_cleanrooms_queries"))
	}
}

func TestCleanRoomsAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	h := newCRHarness(t)
	w := h.world(2)
	membershipARN := "arn:aws:cleanrooms:us-east-1:000000000000:membership/" + w.membership
	associationARN := membershipARN + "/configuredtableassociation/" + w.association
	start := map[string]any{"type": "SQL", "sqlParameters": map[string]any{"queryString": "SELECT SUM(amount) FROM orders"}}
	for _, mode := range []string{"explicit", "implicit"} {
		deny := func(key string) {
			if mode == "explicit" {
				h.policy.deny[key] = true
			} else {
				h.implicit[strings.Fields(key)[0]] = true
			}
		}
		reset := func() { h.policy.deny = map[string]bool{}; h.implicit = map[string]bool{} }
		deny("cleanrooms:StartProtectedQuery " + membershipARN)
		expect(t, h.cr("POST", "/memberships/"+w.membership+"/protectedQueries", start), 403, "AccessDeniedException")
		reset()
		if mode == "explicit" {
			deny("cleanrooms:StartProtectedQuery " + associationARN)
			expect(t, h.cr("POST", "/memberships/"+w.membership+"/protectedQueries", start), 403, "AccessDeniedException")
			reset()
		}
		deny("cleanrooms:GetMembership " + membershipARN)
		expect(t, h.cr("GET", "/memberships/00000000-0000-4000-8000-000000000000", nil), func() int {
			if mode == "implicit" {
				return 403
			}
			return 404
		}(), "")
		expect(t, h.cr("GET", "/memberships/"+w.membership, nil), 403, "AccessDeniedException")
		reset()
		deny("cleanrooms:DeleteMembership")
		expect(t, h.cr("DELETE", "/memberships/"+w.membership, nil), 403, "AccessDeniedException")
		reset()
		deny("cleanrooms:CreateConfiguredTableAssociation " + membershipARN)
		expect(t, h.cr("POST", "/memberships/"+w.membership+"/configuredTableAssociations", map[string]any{"name": "second", "configuredTableIdentifier": w.table, "roleArn": "arn:aws:iam::000000000000:role/clean-rooms-reader"}), 403, "AccessDeniedException")
		reset()
		deny("iam:PassRole arn:aws:iam::000000000000:role/clean-rooms-reader")
		expect(t, h.cr("POST", "/memberships/"+w.membership+"/configuredTableAssociations", map[string]any{"name": "second", "configuredTableIdentifier": w.table, "roleArn": "arn:aws:iam::000000000000:role/clean-rooms-reader"}), 403, "AccessDeniedException")
		deny("iam:PassRole arn:aws:iam::000000000000:role/results-writer")
		expect(t, h.cr("PATCH", "/memberships/"+w.membership, map[string]any{"defaultResultConfiguration": map[string]any{"roleArn": "arn:aws:iam::000000000000:role/results-writer",
			"outputConfiguration": map[string]any{"s3": map[string]any{"resultFormat": "CSV", "bucket": "other"}}}}), 403, "AccessDeniedException")
		reset()
		deny("cleanrooms:UpdateConfiguredTableAllowedColumns")
		expect(t, h.cr("PATCH", "/configuredTables/"+w.table, map[string]any{"allowedColumns": []any{"customer", "region", "amount", "x"}}), 403, "AccessDeniedException")
		h.ok("PATCH", "/configuredTables/"+w.table, map[string]any{"description": "allowed without the dependent action"})
		reset()
		deny("cleanrooms:UpdateConfiguredTableReference")
		expect(t, h.cr("PATCH", "/configuredTables/"+w.table, map[string]any{"tableReference": map[string]any{"glue": map[string]any{"databaseName": "sales", "tableName": "other"}}}), 403, "AccessDeniedException")
		reset()
		deny("cleanrooms:TagResource")
		expect(t, h.cr("POST", "/configuredTables", map[string]any{"name": "tagged", "analysisMethod": "DIRECT_QUERY", "tags": map[string]any{"k": "v"},
			"tableReference": map[string]any{"glue": map[string]any{"databaseName": "sales", "tableName": "orders"}}, "allowedColumns": []any{"customer"}}), 403, "AccessDeniedException")
		expect(t, h.cr("POST", "/collaborations", func() map[string]any { b := crCollaborationBody(); b["tags"] = map[string]any{"k": "v"}; return b }()), 403, "AccessDeniedException")
		// Without tags the dependent action is not needed.
		h.ok("POST", "/collaborations", crCollaborationBody())
		reset()
	}
	if h.kinds("configuredTableAssociation") != 1 || h.kinds("configuredTable") != 1 || h.count("aws_cleanrooms_queries") != 0 || h.kinds("membership") != 1 || h.kinds("collaboration") != 3 {
		t.Fatalf("denied requests changed state: associations %d tables %d queries %d", h.kinds("configuredTableAssociation"), h.kinds("configuredTable"), h.count("aws_cleanrooms_queries"))
	}
	if m := crObj(h.ok("GET", "/memberships/"+w.membership, nil)["membership"]); lookupPath(m, "defaultResultConfiguration.outputConfiguration.s3.bucket") != "results" {
		t.Fatalf("a denied update changed the membership: %v", m)
	}
	h.policy.deny["iam:PassRole"] = true
	expect(t, h.cr("POST", "/memberships", map[string]any{"collaborationIdentifier": w.collaboration, "queryLogStatus": "DISABLED",
		"defaultResultConfiguration": map[string]any{"roleArn": "arn:aws:iam::000000000000:role/results-writer", "outputConfiguration": map[string]any{"s3": map[string]any{"resultFormat": "CSV", "bucket": "res1"}}}}), 403, "AccessDeniedException")
}

// The association a query names is re-read in the write transaction: one
// replaced after it was authorized is not used.
func TestCleanRoomsAssociationReplacedAfterAuthorizationIsNotQueried(t *testing.T) {
	h := newCRHarness(t)
	w := h.world(2)
	associationARN := "arn:aws:cleanrooms:us-east-1:000000000000:membership/" + w.membership + "/configuredtableassociation/" + w.association
	swapped := false
	h.onAuth = func(action, resource string) {
		if action == "cleanrooms:StartProtectedQuery" && resource == associationARN && !swapped {
			swapped = true
			expect(t, h.cr("DELETE", "/memberships/"+w.membership+"/configuredTableAssociations/"+w.association, nil), 204, "")
			h.ok("POST", "/memberships/"+w.membership+"/configuredTableAssociations", map[string]any{"name": "orders", "configuredTableIdentifier": w.table,
				"roleArn": "arn:aws:iam::000000000000:role/clean-rooms-reader"})
		}
	}
	expect(t, h.cr("POST", "/memberships/"+w.membership+"/protectedQueries", map[string]any{"type": "SQL", "sqlParameters": map[string]any{"queryString": "SELECT SUM(amount) FROM orders"}}), 400, "ValidationException")
	if !swapped || h.count("aws_cleanrooms_queries") != 0 || h.results() != 0 {
		t.Fatal("a query ran against a replaced association")
	}
}

func TestCleanRoomsDeleteRulesKeepReferencesConsistent(t *testing.T) {
	h := newCRHarness(t)
	w := h.world(2)
	expect(t, h.cr("DELETE", "/configuredTables/"+w.table, nil), 409, "ConflictException")
	expect(t, h.cr("DELETE", "/memberships/"+w.membership, nil), 409, "ConflictException")
	if h.kinds("configuredTable") != 1 || h.kinds("membership") != 1 {
		t.Fatal("a refused delete removed a resource")
	}
	pq := h.query(w, "SELECT SUM(amount) FROM orders")
	expect(t, h.cr("DELETE", "/collaborations/"+w.collaboration, nil), 204, "")
	m := crObj(h.ok("GET", "/memberships/"+w.membership, nil)["membership"])
	if m["status"] != "COLLABORATION_DELETED" || m["collaborationName"] != "study" {
		t.Fatalf("membership after the collaboration was deleted %v", m)
	}
	if listed := h.ok("GET", "/memberships?status=COLLABORATION_DELETED", nil)["membershipSummaries"].([]any); len(listed) != 1 {
		t.Fatalf("listed %v", listed)
	}
	if listed := h.ok("GET", "/memberships?status=ACTIVE", nil)["membershipSummaries"].([]any); len(listed) != 0 {
		t.Fatalf("listed %v", listed)
	}
	expect(t, h.cr("POST", "/memberships/"+w.membership+"/protectedQueries", map[string]any{"type": "SQL", "sqlParameters": map[string]any{"queryString": "SELECT SUM(amount) FROM orders"}}), 400, "ValidationException")
	expect(t, h.cr("PATCH", "/memberships/"+w.membership, map[string]any{"queryLogStatus": "ENABLED"}), 409, "ConflictException")
	expect(t, h.cr("POST", "/memberships/"+w.membership+"/configuredTableAssociations", map[string]any{"name": "x", "configuredTableIdentifier": w.table, "roleArn": "arn:aws:iam::000000000000:role/clean-rooms-reader"}), 409, "ConflictException")
	h.ok("GET", "/memberships/"+w.membership+"/protectedQueries/"+str(pq["id"]), nil)
	expect(t, h.cr("DELETE", "/memberships/"+w.membership+"/configuredTableAssociations/"+w.association, nil), 204, "")
	expect(t, h.cr("GET", "/memberships/"+w.membership+"/configuredTableAssociations/"+w.association, nil), 404, "ResourceNotFoundException")
	expect(t, h.cr("DELETE", "/memberships/"+w.membership, nil), 204, "")
	if h.count("aws_cleanrooms_queries") != 0 || h.count("aws_cleanrooms_members") != 0 {
		t.Fatal("deleting the membership kept its queries or the collaboration kept its members")
	}
	expect(t, h.cr("DELETE", "/configuredTables/"+w.table, nil), 204, "")
	if h.count("aws_cleanrooms_rules") != 0 {
		t.Fatal("the rule outlived its table")
	}
	expect(t, h.cr("DELETE", "/collaborations/"+w.collaboration, nil), 400, "ValidationException")
}

func TestCleanRoomsListsPageWithBoundTokens(t *testing.T) {
	h := newCRHarness(t)
	w := h.world(2)
	ids := map[string]bool{}
	for i := 0; i < 3; i++ {
		ids[str(h.query(w, "SELECT SUM(amount) FROM orders")["id"])] = true
	}
	path := "/memberships/" + w.membership + "/protectedQueries"
	first := h.ok("GET", path+"?maxResults=2", nil)
	page := first["protectedQueries"].([]any)
	token := str(first["nextToken"])
	if len(page) != 2 || token == "" {
		t.Fatalf("first page %v", first)
	}
	second := h.ok("GET", path+"?maxResults=2&nextToken="+url.QueryEscape(token), nil)
	rest := second["protectedQueries"].([]any)
	if len(rest) != 1 || second["nextToken"] != nil {
		t.Fatalf("second page %v", second)
	}
	all := append(page, rest...)
	for i, item := range all {
		q := crObj(item)
		if !ids[str(q["id"])] || len(q["receiverConfigurations"].([]any)) != 1 {
			t.Fatalf("item %d %v", i, q)
		}
		delete(ids, str(q["id"]))
	}
	// Newest first: the sequence is strictly decreasing.
	var seqs []int64
	for _, item := range all {
		var seq int64
		if err := h.db.QueryRow("SELECT seq FROM aws_cleanrooms_queries WHERE id=?", crObj(item)["id"]).Scan(&seq); err != nil {
			t.Fatal(err)
		}
		seqs = append(seqs, seq)
	}
	if !(seqs[0] > seqs[1] && seqs[1] > seqs[2]) {
		t.Fatalf("not newest first: %v", seqs)
	}
	expect(t, h.cr("GET", path+"?status=FAILED&nextToken="+url.QueryEscape(token), nil), 400, "ValidationException")
	expect(t, h.cr("GET", "/memberships?nextToken="+url.QueryEscape(token), nil), 400, "ValidationException")
	if got := h.ok("GET", path+"?status=FAILED", nil)["protectedQueries"].([]any); len(got) != 0 {
		t.Fatalf("status filter %v", got)
	}
	c2 := str(crObj(h.ok("POST", "/collaborations", crCollaborationBody())["collaboration"])["id"])
	h.ok("POST", "/memberships", map[string]any{"collaborationIdentifier": c2, "queryLogStatus": "DISABLED"})
	one := h.ok("GET", "/memberships?maxResults=1", nil)
	two := h.ok("GET", "/memberships?maxResults=1&nextToken="+url.QueryEscape(str(one["nextToken"])), nil)
	if a, b := crObj(one["membershipSummaries"].([]any)[0])["id"], crObj(two["membershipSummaries"].([]any)[0])["id"]; a == b || two["nextToken"] != nil {
		t.Fatalf("membership pages %v %v", one, two)
	}
	partner := map[string]any{"accountId": "111122223333", "memberAbilities": []any{}, "displayName": "Partner"}
	c3 := str(crObj(h.ok("POST", "/collaborations", crCollaborationBody(partner))["collaboration"])["id"])
	m1 := h.ok("GET", "/collaborations/"+c3+"/members?maxResults=1", nil)
	m2 := h.ok("GET", "/collaborations/"+c3+"/members?maxResults=1&nextToken="+url.QueryEscape(str(m1["nextToken"])), nil)
	if crObj(m2["memberSummaries"].([]any)[0])["accountId"] != "111122223333" || m2["nextToken"] != nil {
		t.Fatalf("member pages %v %v", m1, m2)
	}
	h.ok("POST", "/memberships/"+w.membership+"/configuredTableAssociations", map[string]any{"name": "second", "configuredTableIdentifier": w.table, "roleArn": "arn:aws:iam::000000000000:role/clean-rooms-reader"})
	a1 := h.ok("GET", "/memberships/"+w.membership+"/configuredTableAssociations?maxResults=1", nil)
	a2 := h.ok("GET", "/memberships/"+w.membership+"/configuredTableAssociations?maxResults=1&nextToken="+url.QueryEscape(str(a1["nextToken"])), nil)
	if crObj(a2["configuredTableAssociationSummaries"].([]any)[0])["name"] != "second" || a2["nextToken"] != nil {
		t.Fatalf("association pages %v %v", a1, a2)
	}
	expect(t, h.cr("POST", "/memberships/"+w.membership+"/configuredTableAssociations", map[string]any{"name": "SECOND", "configuredTableIdentifier": w.table, "roleArn": "arn:aws:iam::000000000000:role/clean-rooms-reader"}), 409, "ConflictException")
}

func TestCleanRoomsStateSurvivesRestartAndRegionsAreIsolated(t *testing.T) {
	h := newCRHarness(t)
	w := h.world(2)
	pq := h.query(w, "SELECT region, SUM(amount) FROM orders GROUP BY region")
	h.start()
	got := crObj(h.ok("GET", "/memberships/"+w.membership+"/protectedQueries/"+str(pq["id"]), nil)["protectedQuery"])
	if got["status"] != "SUCCESS" || got["createTime"] == nil || crObj(got["sqlParameters"])["queryString"] != "SELECT region, SUM(amount) FROM orders GROUP BY region" {
		t.Fatalf("after restart %v", got)
	}
	if a := crObj(h.ok("GET", "/memberships/"+w.membership+"/configuredTableAssociations/"+w.association, nil)["configuredTableAssociation"]); a["name"] != "orders" {
		t.Fatalf("association after restart %v", a)
	}
	if again := h.query(w, "SELECT region, SUM(amount) FROM orders GROUP BY region"); again["status"] != "SUCCESS" {
		t.Fatalf("query after restart %v", again)
	}
	other := func(method, path string, input any) reply { return h.in("ap-northeast-1", method, path, input) }
	expect(t, other("GET", "/memberships/"+w.membership, nil), 404, "ResourceNotFoundException")
	expect(t, other("GET", "/memberships/"+w.membership+"/protectedQueries/"+str(pq["id"]), nil), 404, "ResourceNotFoundException")
	expect(t, other("POST", "/memberships", map[string]any{"collaborationIdentifier": w.collaboration, "queryLogStatus": "DISABLED"}), 404, "ResourceNotFoundException")
	expect(t, other("GET", "/collaborations/"+w.collaboration+"/members", nil), 404, "ResourceNotFoundException")
	expect(t, other("POST", "/configuredTables/"+w.table+"/analysisRule", crAggregationRule(2)), 404, "ResourceNotFoundException")
	if listed := other("GET", "/memberships", nil).body["membershipSummaries"].([]any); len(listed) != 0 {
		t.Fatalf("other Region lists %v", listed)
	}
	expect(t, other("GET", "/memberships/"+w.membership+"/configuredTableAssociations", nil), 404, "ResourceNotFoundException")
}

// Rows written by the previous release: a collaboration and a configured
// table stored by the generic catalog create, with no member rows.
func TestCleanRoomsRowsOfThePreviousReleaseStillLoad(t *testing.T) {
	h := newCRHarness(t)
	insert := func(kind, id, name, arn, document string) {
		t.Helper()
		if _, err := h.db.Exec(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('cleanrooms','us-east-1',?,'',?,?,?,?,'{"team":"a"}',(SELECT next FROM aws_catalog_sequence),1)`, kind, id, name, arn, document); err != nil {
			t.Fatal(err)
		}
		if _, err := h.db.Exec("UPDATE aws_catalog_sequence SET next=next+1"); err != nil {
			t.Fatal(err)
		}
	}
	cid := "11111111-2222-4333-8444-555555555555"
	carn := "arn:aws:cleanrooms:us-east-1:000000000000:collaboration/" + cid
	insert("collaboration", cid, "legacy", carn, `{"arn":"`+carn+`","createTime":"2026-11-01T00:00:00Z","creatorAccountId":"000000000000","creatorDisplayName":"Creator","description":"old","id":"`+cid+`","memberStatus":"ACTIVE","name":"legacy","queryLogStatus":"DISABLED","updateTime":"2026-11-01T00:00:00Z"}`)
	tid := "66666666-7777-4888-8999-000000000000"
	tarn := "arn:aws:cleanrooms:us-east-1:000000000000:configuredtable/" + tid
	insert("configuredTable", tid, "legacy", tarn, `{"allowedColumns":["customer","region","amount"],"analysisMethod":"DIRECT_QUERY","analysisRuleTypes":[],"arn":"`+tarn+`","createTime":"2026-11-01T00:00:00Z","id":"`+tid+`","name":"legacy","tableReference":{"glue":{"databaseName":"sales","tableName":"orders"}},"updateTime":"2026-11-01T00:00:00Z"}`)
	h.start()
	c := crObj(h.ok("GET", "/collaborations/"+cid, nil)["collaboration"])
	if c["memberStatus"] != "ACTIVE" || c["name"] != "legacy" {
		t.Fatalf("legacy collaboration %v", c)
	}
	members := h.ok("GET", "/collaborations/"+cid+"/members", nil)["memberSummaries"].([]any)
	if len(members) != 1 || crObj(members[0])["status"] != "ACTIVE" || len(crObj(members[0])["abilities"].([]any)) != 0 {
		t.Fatalf("legacy members %v", members)
	}
	expect(t, h.cr("POST", "/memberships", map[string]any{"collaborationIdentifier": cid, "queryLogStatus": "DISABLED"}), 400, "ValidationException")
	if h.kinds("membership") != 0 {
		t.Fatal("a legacy collaboration was joined")
	}
	h.ok("POST", "/configuredTables/"+tid+"/analysisRule", crAggregationRule(2))
	if tags := h.ok("GET", "/tags/"+url.PathEscape(tarn), nil)["tags"].(map[string]any); tags["team"] != "a" {
		t.Fatalf("legacy tags %v", tags)
	}
	expect(t, h.cr("DELETE", "/collaborations/"+cid, nil), 204, "")
}

func TestCleanRoomsOperationsOutsideTheScopeAreNotImplemented(t *testing.T) {
	h := newCRHarness(t)
	w := h.world(2)
	for _, r := range []reply{
		h.cr("PATCH", "/memberships/"+w.membership+"/protectedQueries/"+w.association, map[string]any{"targetStatus": "CANCELLED"}),
		h.cr("DELETE", "/collaborations/"+w.collaboration+"/member/111122223333", nil),
		h.cr("PATCH", "/memberships/"+w.membership+"/configuredTableAssociations/"+w.association, map[string]any{"description": "x"}),
		h.cr("GET", "/collaborations/"+w.collaboration+"/schemas", nil),
		h.cr("POST", "/memberships/"+w.membership+"/protectedJobs", map[string]any{"type": "PYSPARK", "jobParameters": map[string]any{"analysisTemplateArn": "arn:aws:cleanrooms:us-east-1:000000000000:membership/" + w.membership + "/analysistemplate/x"}}),
	} {
		expect(t, r, 501, "UnknownOperationException")
	}
}

func TestCleanRoomsConcurrentRequestsNeverFailInternally(t *testing.T) {
	h := newCRHarness(t)
	w := h.world(2)
	c2 := str(crObj(h.ok("POST", "/collaborations", crCollaborationBody())["collaboration"])["id"])
	var wg sync.WaitGroup
	statuses := make(chan int, 40)
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			statuses <- h.cr("POST", "/memberships/"+w.membership+"/protectedQueries", map[string]any{"type": "SQL", "sqlParameters": map[string]any{"queryString": "SELECT region, SUM(amount) FROM orders GROUP BY region"}}).status
		}()
		go func() {
			defer wg.Done()
			statuses <- h.cr("POST", "/memberships", map[string]any{"collaborationIdentifier": c2, "queryLogStatus": "DISABLED"}).status
		}()
	}
	wg.Wait()
	close(statuses)
	counts := map[int]int{}
	for s := range statuses {
		counts[s]++
	}
	if counts[500] != 0 || counts[200] != 21 || counts[409] != 19 {
		t.Fatalf("statuses %v", counts)
	}
	if h.kinds("membership") != 2 || h.count("aws_cleanrooms_queries") != 20 {
		t.Fatalf("memberships %d queries %d", h.kinds("membership"), h.count("aws_cleanrooms_queries"))
	}
}

func TestCleanRoomsProtectedQueryCapIsEnforced(t *testing.T) {
	h := newCRHarness(t)
	w := h.world(2)
	var arn string
	if err := h.db.QueryRow("SELECT arn FROM aws_catalog_resources WHERE kind='membership'").Scan(&arn); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < crQueriesPerMembership; i++ {
		if _, err := h.db.Exec("INSERT INTO aws_cleanrooms_queries VALUES(?,?,?,?,?,?)", fmt.Sprintf("q%04d", i), arn, -i-1, "FAILED", "{}", 0); err != nil {
			t.Fatal(err)
		}
	}
	expect(t, h.cr("POST", "/memberships/"+w.membership+"/protectedQueries", map[string]any{"type": "SQL", "sqlParameters": map[string]any{"queryString": "SELECT SUM(amount) FROM orders"}}), 402, "ServiceQuotaExceededException")
	if h.results() != 0 || h.count("aws_cleanrooms_queries") != crQueriesPerMembership {
		t.Fatal("a query over the cap ran")
	}
}

func TestCleanRoomsQuotasOfMembershipsAndAssociations(t *testing.T) {
	h := newCRHarness(t)
	w := h.world(2)
	for i := 1; i < crAssociations; i++ {
		h.ok("POST", "/memberships/"+w.membership+"/configuredTableAssociations", map[string]any{"name": fmt.Sprintf("t%d", i), "configuredTableIdentifier": w.table, "roleArn": "arn:aws:iam::000000000000:role/clean-rooms-reader"})
	}
	expect(t, h.cr("POST", "/memberships/"+w.membership+"/configuredTableAssociations", map[string]any{"name": "over", "configuredTableIdentifier": w.table, "roleArn": "arn:aws:iam::000000000000:role/clean-rooms-reader"}), 402, "ServiceQuotaExceededException")
	if h.kinds("configuredTableAssociation") != crAssociations {
		t.Fatalf("%d associations", h.kinds("configuredTableAssociation"))
	}
	expect(t, h.cr("POST", "/memberships/"+w.membership+"/configuredTableAssociations", map[string]any{"name": "missing", "configuredTableIdentifier": "00000000-0000-4000-8000-000000000000", "roleArn": "arn:aws:iam::000000000000:role/clean-rooms-reader"}), 404, "ResourceNotFoundException")
	expect(t, h.cr("POST", "/memberships/"+w.membership+"/configuredTableAssociations", map[string]any{"name": "bad", "description": "a\u0001", "configuredTableIdentifier": w.table, "roleArn": "arn:aws:iam::000000000000:role/clean-rooms-reader"}), 400, "ValidationException")
}

func TestCleanRoomsUpdateMembershipReplacesTheResultDefault(t *testing.T) {
	h := newCRHarness(t)
	w := h.world(2)
	h.now = h.now.Add(1500 * 1e6)
	m := crObj(h.ok("PATCH", "/memberships/"+w.membership, map[string]any{"queryLogStatus": "ENABLED", "jobLogStatus": "DISABLED",
		"defaultResultConfiguration": map[string]any{"roleArn": "arn:aws:iam::000000000000:role/results-writer",
			"outputConfiguration": map[string]any{"s3": map[string]any{"resultFormat": "CSV", "bucket": "other", "keyPrefix": "p"}}}})["membership"])
	if m["queryLogStatus"] != "ENABLED" || m["jobLogStatus"] != "DISABLED" || lookupPath(m, "defaultResultConfiguration.outputConfiguration.s3.bucket") != "other" ||
		lookupPath(m, "defaultResultConfiguration.roleArn") != "arn:aws:iam::000000000000:role/results-writer" || m["updateTime"] == m["createTime"] {
		t.Fatalf("updated %v", m)
	}
	if !strings.HasSuffix(string(m["updateTime"].(json.Number)), ".623") {
		t.Fatalf("updateTime %v", m["updateTime"])
	}
	h.start()
	if got := crObj(h.ok("GET", "/memberships/"+w.membership, nil)["membership"]); lookupPath(got, "defaultResultConfiguration.outputConfiguration.s3.keyPrefix") != "p" {
		t.Fatalf("after restart %v", got)
	}
	expect(t, h.cr("PATCH", "/memberships/00000000-0000-4000-8000-000000000000", map[string]any{"queryLogStatus": "ENABLED"}), 404, "ResourceNotFoundException")
	expect(t, h.cr("PATCH", "/memberships/"+w.membership, map[string]any{"defaultJobResultConfiguration": map[string]any{"outputConfiguration": map[string]any{"s3": map[string]any{"bucket": "jobs"}}, "roleArn": "arn:aws:iam::000000000000:role/results-writer"}}), 400, "ValidationException")
	body := crCollaborationBody()
	body["creatorMemberAbilities"] = []any{"CAN_QUERY"}
	c := str(crObj(h.ok("POST", "/collaborations", body)["collaboration"])["id"])
	expect(t, h.cr("POST", "/memberships", map[string]any{"collaborationIdentifier": c, "queryLogStatus": "DISABLED",
		"defaultResultConfiguration": map[string]any{"outputConfiguration": map[string]any{"s3": map[string]any{"resultFormat": "CSV", "bucket": "other"}}}}), 400, "ValidationException")
	querier := str(crObj(h.ok("POST", "/memberships", map[string]any{"collaborationIdentifier": c, "queryLogStatus": "DISABLED"})["membership"])["id"])
	expect(t, h.cr("PATCH", "/memberships/"+querier, map[string]any{"defaultResultConfiguration": map[string]any{"outputConfiguration": map[string]any{"s3": map[string]any{"resultFormat": "CSV", "bucket": "other"}}}}), 400, "ValidationException")
	if got := crObj(h.ok("GET", "/memberships/"+querier, nil)["membership"]); got["defaultResultConfiguration"] != nil {
		t.Fatalf("a refused update stored a result default: %v", got)
	}
}
