package catalog

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

const rssRole = "arn:aws:iam::000000000000:role/warehouse"

func TestRedshiftServerlessStoresNamespacesAndWorkgroups(t *testing.T) {
	h := newHarness(t, redshiftServerless)
	call := func(op string, input map[string]any) reply { return h.json1(rssModel, op, input) }
	record := func(r reply, kind string) map[string]any {
		t.Helper()
		expect(t, r, 200, "")
		return r.body[kind].(map[string]any)
	}
	secret := call("CreateNamespace", map[string]any{"namespaceName": "sales-ns", "adminUsername": "owner", "adminUserPassword": "Synthetic-1"})
	expect(t, secret, 400, "ValidationException")
	if strings.Contains(secret.raw, "Synthetic") || len(h.policy.calls) != 0 {
		t.Fatalf("a refused password was echoed or authorized: %s %v", secret.raw, h.policy.calls)
	}
	input := map[string]any{"namespaceName": "sales-ns", "adminUsername": "owner", "dbName": "sales", "iamRoles": []any{rssRole}, "defaultIamRoleArn": rssRole,
		"tags": []any{map[string]any{"key": "team", "value": "a"}}}
	for _, action := range []string{"iam:PassRole " + rssRole, "redshift-serverless:CreateNamespace", "redshift-serverless:TagResource"} {
		h.policy.deny = map[string]bool{action: true}
		expect(t, call("CreateNamespace", input), 403, "AccessDeniedException")
	}
	h.policy.deny = nil
	namespace := record(call("CreateNamespace", input), "namespace")
	if namespace["status"] != "AVAILABLE" || namespace["namespaceArn"] != "arn:aws:redshift-serverless:us-east-1:000000000000:namespace/"+str(namespace["namespaceId"]) || namespace["dbName"] != "sales" {
		t.Fatalf("namespace %v", namespace)
	}
	expect(t, call("CreateNamespace", input), 400, "ConflictException")
	expect(t, call("CreateWorkgroup", map[string]any{"workgroupName": "sales-wg", "namespaceName": "absent"}), 400, "ResourceNotFoundException")
	expect(t, call("CreateWorkgroup", map[string]any{"workgroupName": "sales-wg", "namespaceName": "sales-ns", "port": 5439}), 400, "ValidationException")
	workgroup := record(call("CreateWorkgroup", map[string]any{"workgroupName": "sales-wg", "namespaceName": "sales-ns"}), "workgroup")
	if workgroup["status"] != "AVAILABLE" || fmt.Sprint(workgroup["baseCapacity"]) != "128" || workgroup["endpoint"] != nil || workgroup["port"] != nil {
		t.Fatalf("workgroup %v", workgroup)
	}
	// A namespace has one workgroup, and keeps existing while it does.
	expect(t, call("CreateWorkgroup", map[string]any{"workgroupName": "second-wg", "namespaceName": "sales-ns"}), 400, "ConflictException")
	expect(t, call("DeleteNamespace", map[string]any{"namespaceName": "sales-ns"}), 400, "ConflictException")

	expect(t, call("UpdateWorkgroup", map[string]any{"workgroupName": "sales-wg", "baseCapacity": 16, "maxCapacity": 64}), 400, "ValidationException")
	expect(t, call("UpdateWorkgroup", map[string]any{"workgroupName": "sales-wg", "baseCapacity": 12}), 400, "ValidationException")
	record(call("UpdateWorkgroup", map[string]any{"workgroupName": "sales-wg", "baseCapacity": 16}), "workgroup")
	expect(t, call("UpdateNamespace", map[string]any{"namespaceName": "sales-ns", "iamRoles": []any{}}), 400, "ValidationException")
	if cleared := record(call("UpdateNamespace", map[string]any{"namespaceName": "sales-ns", "iamRoles": []any{}, "defaultIamRoleArn": ""}), "namespace"); cleared["defaultIamRoleArn"] != nil {
		t.Fatalf("cleared %v", cleared)
	}
	listed := call("ListWorkgroups", map[string]any{"ownerAccount": "000000000000"})
	expect(t, listed, 200, "")
	if items := listed.body["workgroups"].([]any); len(items) != 1 || fmt.Sprint(items[0].(map[string]any)["baseCapacity"]) != "16" {
		t.Fatalf("listed %s", listed.raw)
	}
	if deleted := record(call("DeleteWorkgroup", map[string]any{"workgroupName": "sales-wg"}), "workgroup"); deleted["status"] != "DELETING" {
		t.Fatalf("deleted %v", deleted)
	}
	record(call("DeleteNamespace", map[string]any{"namespaceName": "sales-ns"}), "namespace")
	expect(t, call("GetNamespace", map[string]any{"namespaceName": "sales-ns"}), 400, "ResourceNotFoundException")
}

func TestRedshiftDataRunsOnAServerlessWorkgroup(t *testing.T) {
	h := newHarness(t, redshift, redshiftServerless, redshiftData)
	// A database of an earlier version has no workgroup columns.
	if _, err := h.db.Exec("DROP TABLE aws_redshift_data_statements;" + rsdSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(`INSERT INTO aws_redshift_data_statements(id, region, principal, cluster, database, db_user, query, status, result, result_rows, created_ms, updated_ms, fingerprint)
		VALUES('old','us-east-1',?,'app-wh','dev','dbadmin','SELECT 1','FINISHED','[{"name":"?column?","value":1}]',1,?,?,'x')`, rsdCaller, h.now.UnixMilli(), h.now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	engine, err := New(h.db, h.engine.cfg, []*Service{redshift, redshiftServerless, redshiftData})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	expect(t, h.json1(rssModel, "CreateNamespace", map[string]any{"namespaceName": "sales-ns"}), 200, "")
	created := h.json1(rssModel, "CreateWorkgroup", map[string]any{"workgroupName": "sales-wg", "namespaceName": "sales-ns"})
	expect(t, created, 200, "")
	arn := str(created.body["workgroup"].(map[string]any)["workgroupArn"])
	run := func(warehouse, database string) reply {
		return h.rsd("ExecuteStatement", map[string]any{"WorkgroupName": warehouse, "Database": database, "Sql": "SELECT 7 AS answer"})
	}
	h.policy.calls = nil
	first := run("sales-wg", "dev")
	expect(t, first, 200, "")
	if want := []string{rsdCaller + " redshift-data:ExecuteStatement " + arn, rsdCaller + " redshift-serverless:GetCredentials " + arn}; !slices.Equal(h.policy.calls, want) {
		t.Fatalf("authorized %v", h.policy.calls)
	}
	described := h.rsd("DescribeStatement", map[string]any{"Id": first.body["Id"]})
	if first.body["WorkgroupName"] != "sales-wg" || described.body["WorkgroupName"] != "sales-wg" || described.body["Status"] != "FINISHED" || described.body["ClusterIdentifier"] != nil || described.body["DbUser"] != nil {
		t.Fatalf("described %s", described.raw)
	}
	if result := h.rsd("GetStatementResult", map[string]any{"Id": first.body["Id"]}); !strings.Contains(result.raw, `"Records":[[{"longValue":7}]]`) {
		t.Fatalf("result %s", result.raw)
	}
	failed := run(arn, "absent")
	expect(t, failed, 200, "")
	if d := h.rsd("DescribeStatement", map[string]any{"Id": failed.body["Id"]}); d.body["Status"] != "FAILED" {
		t.Fatalf("unknown database %s", d.raw)
	}
	for filter, count := range map[[2]string]int{{"WorkgroupName", "sales-wg"}: 2, {"WorkgroupName", arn}: 2, {"ClusterIdentifier", "app-wh"}: 1} {
		l := h.rsd("ListStatements", map[string]any{"Status": "ALL", filter[0]: filter[1]})
		if items, _ := l.body["Statements"].([]any); len(items) != count {
			t.Fatalf("%v listed %s", filter, l.raw)
		}
	}
	h.policy.deny = map[string]bool{"redshift-serverless:GetCredentials " + arn: true}
	expect(t, run("sales-wg", "dev"), 403, "AccessDeniedException")
	h.policy.deny = nil
	expect(t, h.rsd("ExecuteStatement", rsdRun("SELECT 1", "WorkgroupName", "sales-wg")), 400, "ValidationException")
	expect(t, h.json1(rssModel, "DeleteWorkgroup", map[string]any{"workgroupName": "sales-wg"}), 200, "")
	for _, warehouse := range []string{"sales-wg", arn} {
		expect(t, run(warehouse, "dev"), 400, "ResourceNotFoundException")
	}
	if h.rsdStatements() != 3 {
		t.Fatalf("a refused statement was stored: %d", h.rsdStatements())
	}
}
