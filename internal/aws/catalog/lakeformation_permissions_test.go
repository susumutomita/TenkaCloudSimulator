package catalog

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"testing"
)

// Grants on Data Catalog objects decide who may read a table with Glue
// GetTable, and the documented default leaves IAM alone in charge.
func TestLakeFormationPermissionsGuardGlueTables(t *testing.T) {
	h := newHarness(t, glue, lakeFormation)
	as := func(principal, op string, input map[string]any) reply {
		body, _ := json.Marshal(input)
		req, service := httptest.NewRequest("POST", "/"+op, bytes.NewReader(body)), "lakeformation"
		if op == "GetTable" || op == "CreateTable" || op == "CreateDatabase" || op == "DeleteTable" {
			req, service = httptest.NewRequest("POST", "/", bytes.NewReader(body)), "glue"
			req.Header.Set("X-Amz-Target", "AWSGlue."+op)
			req.Header.Set("Content-Type", "application/x-amz-json-1.1")
		}
		sign(req, service, "us-east-1")
		req.Header.Set("X-Simulator-Principal", principal)
		return h.do(req)
	}
	const admin = "simulator-admin"
	object := func(name string) map[string]any { return map[string]any{"DatabaseName": "sales", "Name": name} }
	table := func(name string) map[string]any { return map[string]any{"Table": object(name)} }
	every := map[string]any{"Table": map[string]any{"DatabaseName": "sales", "TableWildcard": map[string]any{}}}
	change := func(principal string, resource map[string]any, permissions, grantable []any) map[string]any {
		if principal != lakeFormationEveryone {
			principal = "arn:aws:iam::000000000000:" + principal
		}
		return map[string]any{"Principal": map[string]any{"DataLakePrincipalIdentifier": principal}, "Resource": resource, "Permissions": permissions, "PermissionsWithGrantOption": grantable}
	}
	listed := func(principal string, input map[string]any) []any {
		t.Helper()
		got := as(principal, "ListPermissions", input)
		expect(t, got, 200, "")
		return got.body["PrincipalResourcePermissions"].([]any)
	}
	newTable := map[string]any{"DatabaseName": "sales", "TableInput": map[string]any{"Name": "orders"}}
	expect(t, as(admin, "CreateDatabase", map[string]any{"DatabaseInput": map[string]any{"Name": "sales"}}), 200, "")
	expect(t, as(admin, "CreateTable", newTable), 200, "")

	// A row an earlier version stored has no grants and keeps the AWS default.
	expect(t, as("alice", "GetTable", object("orders")), 200, "")
	if _, err := h.db.Exec("UPDATE aws_catalog_resources SET document=json_remove(document,'$." + lakeFormationGrants + "','$.CreateTableDefaultPermissions')"); err != nil {
		t.Fatal(err)
	}
	read := as("alice", "GetTable", object("orders"))
	expect(t, read, 200, "")
	if _, leaked := read.body["Table"].(map[string]any)[lakeFormationGrants]; leaked {
		t.Fatal("GetTable returned the stored grants")
	}
	all := change(lakeFormationEveryone, table("orders"), []any{"ALL"}, []any{})
	expect(t, as("alice", "RevokePermissions", all), 403, "AccessDeniedException")
	expect(t, as(admin, "RevokePermissions", all), 200, "")
	expect(t, as(admin, "RevokePermissions", all), 400, "InvalidInputException")
	expect(t, as("alice", "GetTable", object("orders")), 403, "AccessDeniedException")
	expect(t, as(admin, "GetTable", object("orders")), 200, "")

	// A role grant on every table reaches the table, and only its grant option
	// lets the holder pass SELECT, and nothing else, on.
	expect(t, as(admin, "GrantPermissions", change("role/alice", every, []any{"SELECT", "INSERT"}, []any{"SELECT"})), 200, "")
	expect(t, as("alice", "GetTable", object("orders")), 200, "")
	expect(t, as("bob", "GetTable", object("orders")), 403, "AccessDeniedException")
	expect(t, as("alice", "GrantPermissions", change("user/bob", table("orders"), []any{"INSERT"}, []any{})), 403, "AccessDeniedException")
	expect(t, as("alice", "GrantPermissions", change("user/bob", table("orders"), []any{"SELECT"}, []any{})), 200, "")
	expect(t, as("bob", "GetTable", object("orders")), 200, "")
	if own, seen := listed("bob", map[string]any{}), listed(admin, map[string]any{"ResourceType": "TABLE", "MaxResults": 1}); len(own) != 2 || len(seen) != 1 {
		t.Fatalf("bob lists %v, a page of one is %v", own, seen)
	}
	effective := map[string]any{"Principal": change("role/alice", nil, nil, nil)["Principal"], "Resource": table("orders")}
	if got := listed(admin, effective); len(got) != 1 || len(got[0].(map[string]any)["Permissions"].([]any)) != 2 {
		t.Fatalf("effective permissions %v", got)
	}

	columns := map[string]any{"TableWithColumns": map[string]any{"DatabaseName": "sales", "Name": "orders", "ColumnNames": []any{"id"}}}
	expect(t, as(admin, "GrantPermissions", change("user/bob", columns, []any{"SELECT"}, []any{})), 400, "InvalidInputException")
	expect(t, as(admin, "GrantPermissions", change("user/bob", table("orders"), []any{"CREATE_TABLE"}, []any{})), 400, "InvalidInputException")
	expect(t, as(admin, "GrantPermissions", change("user/bob", table("missing"), []any{"SELECT"}, []any{})), 404, "EntityNotFoundException")
	h.policy.deny["glue:GetTable"] = true
	expect(t, as(admin, "GrantPermissions", change("user/bob", table("orders"), []any{"SELECT"}, []any{})), 403, "AccessDeniedException")
	delete(h.policy.deny, "glue:GetTable")

	// Grants leave with their table; one created again starts from the defaults.
	expect(t, as(admin, "DeleteTable", object("orders")), 200, "")
	expect(t, as(admin, "CreateTable", newTable), 200, "")
	if got := listed(admin, map[string]any{"Resource": table("orders")}); len(got) != 2 {
		t.Fatalf("permissions of the new table %v", got)
	}
}
