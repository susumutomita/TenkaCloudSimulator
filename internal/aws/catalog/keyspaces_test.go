package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const (
	ksSystem   = "arn:aws:cassandra:us-east-1:000000000000:/keyspace/system_schema_mcs/table/"
	ksShop     = "arn:aws:cassandra:us-east-1:000000000000:/keyspace/shop/"
	ksOrders   = "arn:aws:cassandra:us-east-1:000000000000:/keyspace/shop/table/orders"
	ksOtherARN = "arn:aws:cassandra:ap-northeast-1:000000000000:/keyspace/shop/"
)

// ksLab serves Amazon Keyspaces from one database that survives restarts.
type ksLab struct {
	t      *testing.T
	db     *sql.DB
	engine *Engine
	now    time.Time
	mu     sync.Mutex
	deny   map[string]string
	calls  []string
	// hook runs inside every authorization, before the decision.
	hook func(action, resource string)
}

func newKsLab(t *testing.T) *ksLab {
	t.Helper()
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	// The clock carries milliseconds so a timestamp truncated to seconds shows.
	l := &ksLab{t: t, db: store.Database(), now: time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC), deny: map[string]string{}}
	l.restart()
	return l
}

func (l *ksLab) authorize(_ context.Context, _ string, action, resource string) (string, error) {
	l.mu.Lock()
	l.calls = append(l.calls, action+" "+resource)
	hook := l.hook
	decision, ok := l.deny[action+" "+resource]
	if !ok {
		decision, ok = l.deny[action]
	}
	l.mu.Unlock()
	if hook != nil {
		hook(action, resource)
	}
	if ok {
		return decision, nil
	}
	return "allowed", nil
}

func (l *ksLab) restart() {
	l.t.Helper()
	engine, err := New(l.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: l.authorize, Now: func() time.Time { return l.now }}, []*Service{keyspaces})
	if err != nil {
		l.t.Fatal(err)
	}
	l.engine = engine
}

func (l *ksLab) in(region, op string, input any) reply {
	l.t.Helper()
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", "KeyspacesService."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.0")
	sign(req, "cassandra", region)
	if !l.engine.Owns(req) {
		l.t.Fatalf("engine does not own %s", op)
	}
	rec := httptest.NewRecorder()
	l.engine.ServeHTTP(rec, req)
	out := reply{status: rec.Code, header: rec.Header(), raw: rec.Body.String()}
	decoder := json.NewDecoder(bytes.NewReader(rec.Body.Bytes()))
	decoder.UseNumber()
	_ = decoder.Decode(&out.body)
	return out
}

func (l *ksLab) call(op string, input any) reply {
	l.t.Helper()
	return l.in("us-east-1", op, input)
}

func (l *ksLab) ok(op string, input any) map[string]any {
	l.t.Helper()
	r := l.call(op, input)
	expect(l.t, r, 200, "")
	return r.body
}

// state renders every stored row, so a refused request can be shown to have
// changed nothing.
func (l *ksLab) state() string {
	l.t.Helper()
	rows, err := l.db.Query("SELECT region, kind, parent, name, arn, document, tags, generation FROM aws_catalog_resources ORDER BY seq")
	if err != nil {
		l.t.Fatal(err)
	}
	defer rows.Close()
	var out strings.Builder
	for rows.Next() {
		var region, kind, parent, name, arn, document, tags string
		var generation int64
		if err := rows.Scan(&region, &kind, &parent, &name, &arn, &document, &tags, &generation); err != nil {
			l.t.Fatal(err)
		}
		fmt.Fprintln(&out, region, kind, parent, name, arn, document, tags, generation)
	}
	return out.String()
}

func ksColumn(name, kind string) map[string]any { return map[string]any{"name": name, "type": kind} }

func ksSchema(columns ...map[string]any) map[string]any {
	all := []any{ksColumn("id", "uuid")}
	for _, column := range columns {
		all = append(all, column)
	}
	return map[string]any{"allColumns": all, "partitionKeys": []any{map[string]any{"name": "id"}}}
}

func ksTags(pairs ...string) []any {
	out := []any{}
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, map[string]any{"key": pairs[i], "value": pairs[i+1]})
	}
	return out
}

func (l *ksLab) table(keyspace, name string, columns ...map[string]any) reply {
	l.t.Helper()
	return l.call("CreateTable", map[string]any{"keyspaceName": keyspace, "tableName": name, "schemaDefinition": ksSchema(columns...)})
}

func (l *ksLab) udt(keyspace, name string, fields ...map[string]any) reply {
	l.t.Helper()
	list := []any{}
	for _, field := range fields {
		list = append(list, field)
	}
	return l.call("CreateType", map[string]any{"keyspaceName": keyspace, "typeName": name, "fieldDefinitions": list})
}

func (l *ksLab) shop() {
	l.t.Helper()
	l.ok("CreateKeyspace", map[string]any{"keyspaceName": "shop"})
	expect(l.t, l.table("shop", "orders", ksColumn("title", "text")), 200, "")
}

func ksNames(value any) []string {
	out := []string{}
	items, _ := value.([]any)
	for _, item := range items {
		out = append(out, fmt.Sprint(item))
	}
	return out
}

func TestKeyspacesCQLTypes(t *testing.T) {
	cases := map[string]bool{
		"text": true, "INT": true, " uuid ": true, "list<text>": true, "set<int>": true, "map<text, int>": true, "tuple<int, text, boolean>": true,
		"frozen<address>": true, "list<frozen<address>>": true, "map<text, frozen<list<int>>>": true, "frozen<map<text,int>>": true,
		"address": false, "list<address>": false, "": false, "list<>": false, "list<text": false, "list<text>>": false,
		"map<text>": false, "list<text,int>": false, "frozen<int,int>": false, "vector<float>": false, "list<unknown>": false,
		"Address!": false, "frozen<1abc>": false,
	}
	for text, want := range cases {
		if got := keyspacesCQLType(text, false); got != want {
			t.Fatalf("%q: want %v", text, want)
		}
	}
	// A table column may be a user-defined type as a whole; a field may not.
	if !keyspacesCQLType("Address", true) || keyspacesCQLType("list<address>", true) || keyspacesCQLType("1abc", true) {
		t.Fatal("a column takes a bare type name, but not inside an unfrozen collection")
	}
	depths := map[string]int{"text": 0, "list<text>": 0, "frozen<list<text>>": 1, "FROZEN<LIST<FROZEN<SET<TEXT>>>>": 2,
		"map<frozen<list<int>>, frozen<set<frozen<list<int>>>>>": 2, "tuple<frozen<a>, frozen<b>>": 1, "frozen<a>>>": 1}
	for text, want := range depths {
		if got := keyspacesFrozenDepth(text); got != want {
			t.Fatalf("%q: depth %d, want %d", text, got, want)
		}
	}
	if refs := keyspacesTypeRefs("map<text, frozen<Address>>"); !slices.Equal(refs, []string{"address"}) {
		t.Fatalf("references %v", refs)
	}
	if refs := keyspacesTypeRefs("tuple<frozen<a>, frozen<b>, frozen<a>, int>"); !slices.Equal(refs, []string{"a", "b"}) {
		t.Fatalf("references %v", refs)
	}
}

func TestKeyspacesCheckHooksApplyDocumentedRules(t *testing.T) {
	column := func(name, kind string) any { return map[string]any{"name": name, "type": kind} }
	named := func(names ...string) []any {
		out := []any{}
		for _, name := range names {
			out = append(out, map[string]any{"name": name})
		}
		return out
	}
	schema := func(mutate func(map[string]any)) map[string]any {
		s := map[string]any{"allColumns": []any{column("id", "uuid"), column("Name", "text"), column("tags", "set<text>"), column("note", "text")},
			"partitionKeys": named("id"), "clusteringKeys": named("name"), "staticColumns": named("note")}
		if mutate != nil {
			mutate(s)
		}
		return s
	}
	cases := []struct {
		name   string
		schema map[string]any
		ok     bool
	}{
		{"valid", schema(nil), true},
		{"no partition key", schema(func(s map[string]any) { s["partitionKeys"] = []any{} }), false},
		{"duplicate column", schema(func(s map[string]any) { s["allColumns"] = append(s["allColumns"].([]any), column("ID", "int")) }), false},
		{"bad type", schema(func(s map[string]any) { s["allColumns"] = append(s["allColumns"].([]any), column("x", "list<string>")) }), false},
		{"unknown partition key", schema(func(s map[string]any) { s["partitionKeys"] = named("missing") }), false},
		{"unknown clustering key", schema(func(s map[string]any) { s["clusteringKeys"] = named("missing") }), false},
		{"unknown static column", schema(func(s map[string]any) { s["staticColumns"] = named("missing") }), false},
		{"key twice", schema(func(s map[string]any) { s["clusteringKeys"] = named("id") }), false},
		{"static key", schema(func(s map[string]any) { s["staticColumns"] = named("id") }), false},
		{"no clustering or static", schema(func(s map[string]any) { delete(s, "clusteringKeys"); delete(s, "staticColumns") }), true},
	}
	for _, c := range cases {
		err := keyspacesCreateTable(map[string]any{"schemaDefinition": c.schema})
		var f *fault
		if c.ok && err != nil || !c.ok && (!errors.As(err, &f) || f.code != "ValidationException") {
			t.Fatalf("%s: %v", c.name, err)
		}
	}
	options := []struct {
		name  string
		input map[string]any
		ok    bool
	}{
		{"on demand", map[string]any{"capacitySpecification": map[string]any{"throughputMode": "PAY_PER_REQUEST"}}, true},
		{"on demand with units", map[string]any{"capacitySpecification": map[string]any{"throughputMode": "PAY_PER_REQUEST", "readCapacityUnits": int64(1)}}, false},
		{"on demand with write units", map[string]any{"capacitySpecification": map[string]any{"throughputMode": "PAY_PER_REQUEST", "writeCapacityUnits": int64(1)}}, false},
		{"provisioned", map[string]any{"capacitySpecification": map[string]any{"throughputMode": "PROVISIONED", "readCapacityUnits": int64(1), "writeCapacityUnits": int64(1)}}, true},
		{"provisioned without write", map[string]any{"capacitySpecification": map[string]any{"throughputMode": "PROVISIONED", "readCapacityUnits": int64(1)}}, false},
		{"provisioned without units", map[string]any{"capacitySpecification": map[string]any{"throughputMode": "PROVISIONED"}}, false},
		{"owned key", map[string]any{"encryptionSpecification": map[string]any{"type": "AWS_OWNED_KMS_KEY"}}, true},
		{"owned key with identifier", map[string]any{"encryptionSpecification": map[string]any{"type": "AWS_OWNED_KMS_KEY", "kmsKeyIdentifier": "arn"}}, false},
		{"customer key", map[string]any{"encryptionSpecification": map[string]any{"type": "CUSTOMER_MANAGED_KMS_KEY", "kmsKeyIdentifier": "arn"}}, true},
		{"customer key without identifier", map[string]any{"encryptionSpecification": map[string]any{"type": "CUSTOMER_MANAGED_KMS_KEY"}}, false},
		{"replicas", map[string]any{"replicaSpecifications": []any{}}, false},
		{"change stream", map[string]any{"cdcSpecification": map[string]any{"status": "ENABLED"}}, false},
		{"auto scaling", map[string]any{"autoScalingSpecification": map[string]any{}}, false},
		{"nothing", map[string]any{}, true},
	}
	for _, c := range options {
		err := keyspacesTableOptions(c.input)
		var f *fault
		if c.ok && err != nil || !c.ok && (!errors.As(err, &f) || f.code != "ValidationException") {
			t.Fatalf("%s: %v", c.name, err)
		}
	}
	if err := keyspacesCreateTable(map[string]any{"schemaDefinition": schema(nil), "cdcSpecification": map[string]any{}}); err == nil {
		t.Fatal("create refuses change streams")
	}
	if err := keyspacesUpdateTable(map[string]any{"ttl": map[string]any{"status": "ENABLED"}}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"system", "System_Schema", "system_schema_mcs", "system_multiregion_info"} {
		var f *fault
		if err := keyspacesCreateKeyspace(map[string]any{"keyspaceName": name}); !errors.As(err, &f) || f.code != "ConflictException" {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for _, spec := range []map[string]any{{"replicationStrategy": "MULTI_REGION", "regionList": []any{"us-east-1", "us-west-2"}}, {"replicationStrategy": "SINGLE_REGION", "regionList": []any{"us-east-1"}}} {
		var f *fault
		if err := keyspacesCreateKeyspace(map[string]any{"keyspaceName": "ks", "replicationSpecification": spec}); !errors.As(err, &f) || f.code != "ValidationException" {
			t.Fatalf("%v: %v", spec, err)
		}
	}
	if err := keyspacesCreateKeyspace(map[string]any{"keyspaceName": "ks", "replicationSpecification": map[string]any{"replicationStrategy": "SINGLE_REGION"}}); err != nil {
		t.Fatal(err)
	}
	typeCases := []struct {
		name  string
		input map[string]any
		ok    bool
	}{
		{"valid", map[string]any{"typeName": "Address", "fieldDefinitions": []any{column("Street", "text"), column("zip", "int")}}, true},
		{"longest name", map[string]any{"typeName": "a" + strings.Repeat("b", 47), "fieldDefinitions": []any{column("street", "text")}}, true},
		{"quoted", map[string]any{"typeName": `"Address"`, "fieldDefinitions": []any{column("street", "text")}}, false},
		{"digit first", map[string]any{"typeName": "1address", "fieldDefinitions": []any{column("street", "text")}}, false},
		{"underscore first", map[string]any{"typeName": "_address", "fieldDefinitions": []any{column("street", "text")}}, false},
		{"hyphen", map[string]any{"typeName": "home-address", "fieldDefinitions": []any{column("street", "text")}}, false},
		{"no fields", map[string]any{"typeName": "address", "fieldDefinitions": []any{}}, false},
		{"duplicate fields", map[string]any{"typeName": "address", "fieldDefinitions": []any{column("a", "text"), column("A", "int")}}, false},
		{"bad field type", map[string]any{"typeName": "address", "fieldDefinitions": []any{column("a", "string")}}, false},
		{"nested type is frozen", map[string]any{"typeName": "address", "fieldDefinitions": []any{column("a", "frozen<city>")}}, true},
	}
	for _, c := range typeCases {
		err := keyspacesCreateType(c.input)
		var f *fault
		if c.ok && err != nil || !c.ok && (!errors.As(err, &f) || f.code != "ValidationException") {
			t.Fatalf("%s: %v", c.name, err)
		}
	}
	named2 := map[string]any{"typeName": "Mixed"}
	if err := keyspacesTypeName(named2); err != nil || named2["typeName"] != "mixed" {
		t.Fatalf("lowercased %v %v", named2, err)
	}
}

func TestKeyspacesLifecycleProjectsOfficialShapes(t *testing.T) {
	l := newKsLab(t)
	created := l.call("CreateKeyspace", map[string]any{"keyspaceName": "shop", "tags": ksTags("team", "a")})
	expect(t, created, 200, "")
	if created.body["resourceArn"] != ksShop {
		t.Fatalf("created %v", created.body)
	}
	expect(t, l.call("CreateKeyspace", map[string]any{"keyspaceName": "shop"}), 400, "ConflictException")
	expect(t, l.call("CreateKeyspace", map[string]any{"keyspaceName": "system"}), 400, "ConflictException")
	expect(t, l.call("CreateKeyspace", map[string]any{"keyspaceName": "_bad"}), 400, "ValidationException")
	expect(t, l.call("CreateKeyspace", map[string]any{"keyspaceName": "multi", "replicationSpecification": map[string]any{"replicationStrategy": "MULTI_REGION", "regionList": []any{"us-east-1", "eu-west-1"}}}), 400, "ValidationException")
	l.ok("CreateKeyspace", map[string]any{"keyspaceName": "single", "replicationSpecification": map[string]any{"replicationStrategy": "SINGLE_REGION"}})

	got := l.ok("GetKeyspace", map[string]any{"keyspaceName": "shop"})
	if got["keyspaceName"] != "shop" || got["resourceArn"] != ksShop || got["replicationStrategy"] != "SINGLE_REGION" || len(got) != 3 {
		t.Fatalf("keyspace %v", got)
	}
	// A keyspace is named by its name only, never by its ARN.
	expect(t, l.call("GetKeyspace", map[string]any{"keyspaceName": ksShop}), 400, "ValidationException")
	expect(t, l.call("GetKeyspace", map[string]any{"keyspaceName": "nothing"}), 400, "ResourceNotFoundException")
	list := l.ok("ListKeyspaces", map[string]any{})
	if items := list["keyspaces"].([]any); len(items) != 2 || items[0].(map[string]any)["keyspaceName"] != "shop" || items[0].(map[string]any)["replicationStrategy"] != "SINGLE_REGION" || list["nextToken"] != nil {
		t.Fatalf("keyspaces %v", list)
	}
	first := l.ok("ListKeyspaces", map[string]any{"maxResults": 1})
	if len(first["keyspaces"].([]any)) != 1 || str(first["nextToken"]) == "" {
		t.Fatalf("page %v", first)
	}
	second := l.ok("ListKeyspaces", map[string]any{"maxResults": 1, "nextToken": first["nextToken"]})
	if items := second["keyspaces"].([]any); len(items) != 1 || items[0].(map[string]any)["keyspaceName"] != "single" || second["nextToken"] != nil {
		t.Fatalf("second page %v", second)
	}
	expect(t, l.call("ListKeyspaces", map[string]any{"nextToken": "0123456789abcdef0123456789abcdef"}), 400, "ValidationException")
	expect(t, l.call("ListTables", map[string]any{"keyspaceName": "shop", "nextToken": first["nextToken"]}), 400, "ValidationException")

	schema := map[string]any{"allColumns": []any{ksColumn("id", "uuid"), ksColumn("title", "text")},
		"partitionKeys": []any{map[string]any{"name": "id"}}, "clusteringKeys": []any{map[string]any{"name": "title", "orderBy": "DESC"}}}
	table := l.call("CreateTable", map[string]any{"keyspaceName": "shop", "tableName": "orders", "schemaDefinition": schema, "comment": map[string]any{"message": "orders"},
		"tags": ksTags("stage", "dev"), "ttl": map[string]any{"status": "ENABLED"}, "defaultTimeToLive": 3600})
	expect(t, table, 200, "")
	if table.body["resourceArn"] != ksOrders {
		t.Fatalf("table %v", table.body)
	}
	expect(t, l.call("CreateTable", map[string]any{"keyspaceName": "shop", "tableName": "orders", "schemaDefinition": schema}), 400, "ConflictException")
	expect(t, l.call("CreateTable", map[string]any{"keyspaceName": "missing", "tableName": "orders", "schemaDefinition": schema}), 400, "ResourceNotFoundException")
	expect(t, l.call("CreateTable", map[string]any{"keyspaceName": "shop", "tableName": "other", "schemaDefinition": map[string]any{"allColumns": []any{}, "partitionKeys": []any{}}}), 400, "ValidationException")
	expect(t, l.call("CreateTable", map[string]any{"keyspaceName": "shop", "tableName": "auto", "schemaDefinition": schema, "autoScalingSpecification": map[string]any{}}), 400, "ValidationException")

	info := l.ok("GetTable", map[string]any{"keyspaceName": "shop", "tableName": "orders"})
	// The json protocol carries a timestamp as epoch seconds with milliseconds.
	if info["creationTimestamp"] != json.Number("1793966400.123") {
		t.Fatalf("creation timestamp %v (%T)", info["creationTimestamp"], info["creationTimestamp"])
	}
	if info["status"] != "ACTIVE" || info["keyspaceName"] != "shop" || info["tableName"] != "orders" || info["resourceArn"] != ksOrders ||
		info["capacitySpecification"].(map[string]any)["throughputMode"] != "PAY_PER_REQUEST" ||
		info["encryptionSpecification"].(map[string]any)["type"] != "AWS_OWNED_KMS_KEY" ||
		info["pointInTimeRecovery"].(map[string]any)["status"] != "DISABLED" || info["defaultTimeToLive"] != json.Number("3600") ||
		info["ttl"].(map[string]any)["status"] != "ENABLED" || info["comment"].(map[string]any)["message"] != "orders" ||
		info["schemaDefinition"].(map[string]any)["clusteringKeys"].([]any)[0].(map[string]any)["orderBy"] != "DESC" {
		t.Fatalf("table %v", info)
	}
	for _, absent := range []string{"tags", "latestStreamArn", "cdcSpecification", "replicaSpecifications", "clientSideTimestamps"} {
		if _, present := info[absent]; present {
			t.Fatalf("GetTable reports %s", absent)
		}
	}
	expect(t, l.call("GetTable", map[string]any{"keyspaceName": "shop", "tableName": "none"}), 400, "ResourceNotFoundException")
	expect(t, l.call("GetTable", map[string]any{"keyspaceName": "none", "tableName": "orders"}), 400, "ResourceNotFoundException")
	expect(t, l.call("GetTable", map[string]any{"keyspaceName": "single", "tableName": "orders"}), 400, "ResourceNotFoundException")
	tables := l.ok("ListTables", map[string]any{"keyspaceName": "shop"})
	if items := tables["tables"].([]any); len(items) != 1 || items[0].(map[string]any)["tableName"] != "orders" || items[0].(map[string]any)["resourceArn"] != ksOrders || items[0].(map[string]any)["keyspaceName"] != "shop" {
		t.Fatalf("tables %v", tables)
	}
	if items := l.ok("ListTables", map[string]any{"keyspaceName": "single"})["tables"].([]any); len(items) != 0 {
		t.Fatalf("tables of another keyspace %v", items)
	}
	expect(t, l.call("ListTables", map[string]any{"keyspaceName": "missing"}), 400, "ResourceNotFoundException")

	made := l.udt("shop", "Address", ksColumn("street", "text"), ksColumn("zip", "int"))
	expect(t, made, 200, "")
	if made.body["typeName"] != "address" || made.body["keyspaceArn"] != ksShop {
		t.Fatalf("type %v", made.body)
	}
	expect(t, l.udt("shop", "address", ksColumn("a", "text")), 400, "ConflictException")
	expect(t, l.udt("missing", "address", ksColumn("a", "text")), 400, "ResourceNotFoundException")
	described := l.ok("GetType", map[string]any{"keyspaceName": "shop", "typeName": "ADDRESS"})
	if described["status"] != "ACTIVE" || described["keyspaceArn"] != ksShop || described["keyspaceName"] != "shop" || described["typeName"] != "address" ||
		len(described["fieldDefinitions"].([]any)) != 2 || len(described["directReferringTables"].([]any)) != 0 || len(described["directParentTypes"].([]any)) != 0 ||
		described["lastModifiedTimestamp"] != json.Number("1793966400.123") {
		t.Fatalf("type %v", described)
	}
	if _, reported := described["maxNestingDepth"]; reported {
		t.Fatal("maxNestingDepth is not reported")
	}
	if types := l.ok("ListTypes", map[string]any{"keyspaceName": "shop"})["types"].([]any); len(types) != 1 || types[0] != "address" {
		t.Fatalf("types %v", types)
	}
	expect(t, l.call("GetType", map[string]any{"keyspaceName": "shop", "typeName": "nothing"}), 400, "ResourceNotFoundException")
	expect(t, l.call("GetType", map[string]any{"keyspaceName": "nothing", "typeName": "address"}), 400, "ResourceNotFoundException")
	expect(t, l.call("GetType", map[string]any{"keyspaceName": "single", "typeName": "address"}), 400, "ResourceNotFoundException")

	deletedType := l.ok("DeleteType", map[string]any{"keyspaceName": "shop", "typeName": "ADDRESS"})
	if deletedType["typeName"] != "address" || deletedType["keyspaceArn"] != ksShop {
		t.Fatalf("deleted type %v", deletedType)
	}
	expect(t, l.call("DeleteType", map[string]any{"keyspaceName": "shop", "typeName": "address"}), 400, "ResourceNotFoundException")
	expect(t, l.udt("shop", "address", ksColumn("street", "text")), 200, "")

	// A keyspace deletes its tables and types with it.
	l.ok("DeleteKeyspace", map[string]any{"keyspaceName": "shop"})
	expect(t, l.call("GetTable", map[string]any{"keyspaceName": "shop", "tableName": "orders"}), 400, "ResourceNotFoundException")
	expect(t, l.call("GetType", map[string]any{"keyspaceName": "shop", "typeName": "address"}), 400, "ResourceNotFoundException")
	expect(t, l.call("DeleteKeyspace", map[string]any{"keyspaceName": "shop"}), 400, "ResourceNotFoundException")
	l.ok("CreateKeyspace", map[string]any{"keyspaceName": "shop"})
	if items := l.ok("ListTables", map[string]any{"keyspaceName": "shop"})["tables"].([]any); len(items) != 0 {
		t.Fatalf("a recreated keyspace has tables %v", items)
	}
	expect(t, l.table("shop", "orders"), 200, "")
	l.ok("DeleteTable", map[string]any{"keyspaceName": "shop", "tableName": "orders"})
	expect(t, l.call("DeleteTable", map[string]any{"keyspaceName": "shop", "tableName": "orders"}), 400, "ResourceNotFoundException")
}

func TestKeyspacesUpdateTableChangesOneSettingOrAddsColumns(t *testing.T) {
	l := newKsLab(t)
	l.shop()
	update := func(input map[string]any) reply {
		input["keyspaceName"], input["tableName"] = "shop", "orders"
		return l.call("UpdateTable", input)
	}
	get := func() map[string]any {
		return l.ok("GetTable", map[string]any{"keyspaceName": "shop", "tableName": "orders"})
	}
	provisioned := map[string]any{"throughputMode": "PROVISIONED", "readCapacityUnits": 5, "writeCapacityUnits": 7}
	updated := update(map[string]any{"capacitySpecification": provisioned})
	expect(t, updated, 200, "")
	if updated.body["resourceArn"] != ksOrders || len(updated.body) != 1 {
		t.Fatalf("updated %v", updated.body)
	}
	capacity := get()["capacitySpecification"].(map[string]any)
	if capacity["readCapacityUnits"] != json.Number("5") || capacity["writeCapacityUnits"] != json.Number("7") || capacity["lastUpdateToPayPerRequestTimestamp"] != nil {
		t.Fatalf("capacity %v", capacity)
	}
	// The model documents that one operation updates one setting.
	before := l.state()
	both := update(map[string]any{"capacitySpecification": provisioned, "pointInTimeRecovery": map[string]any{"status": "ENABLED"}})
	expect(t, both, 400, "ValidationException")
	expect(t, update(map[string]any{"ttl": map[string]any{"status": "ENABLED"}, "defaultTimeToLive": 60}), 400, "ValidationException")
	expect(t, update(map[string]any{"addColumns": []any{ksColumn("x", "int")}, "clientSideTimestamps": map[string]any{"status": "ENABLED"}}), 400, "ValidationException")
	for _, refused := range []map[string]any{
		{"capacitySpecification": map[string]any{"throughputMode": "PROVISIONED"}},
		{"cdcSpecification": map[string]any{"status": "ENABLED"}},
		{"replicaSpecifications": []any{map[string]any{"region": "us-west-2"}}},
		{"autoScalingSpecification": map[string]any{"readCapacityAutoScaling": map[string]any{"minimumUnits": 1}}},
		{"comment": map[string]any{"message": "x"}},
		{"defaultTimeToLive": 630720001},
		{"ttl": map[string]any{"status": "DISABLED"}},
		{"addColumns": []any{}},
		{"addColumns": []any{ksColumn("a", "int"), ksColumn("A", "text")}},
		{"addColumns": []any{ksColumn("a", "list<string>")}},
		{"addColumns": []any{ksColumn("Title", "int")}},
		{"addColumns": []any{ksColumn("a", "frozen<ghost>")}},
		{"addColumns": []any{ksColumn("a", "ghost")}},
	} {
		if r := update(refused); r.status != 400 || r.code() != "ValidationException" {
			t.Fatalf("%v: %d %s", refused, r.status, r.raw)
		}
	}
	if l.state() != before {
		t.Fatal("a refused update changed the table")
	}
	for _, input := range []map[string]any{
		{"pointInTimeRecovery": map[string]any{"status": "ENABLED"}},
		{"ttl": map[string]any{"status": "ENABLED"}},
		{"defaultTimeToLive": 60},
		{"clientSideTimestamps": map[string]any{"status": "ENABLED"}},
		{"encryptionSpecification": map[string]any{"type": "CUSTOMER_MANAGED_KMS_KEY", "kmsKeyIdentifier": "arn:aws:kms:us-east-1:000000000000:key/k"}},
	} {
		expect(t, update(input), 200, "")
	}
	after := get()
	if after["pointInTimeRecovery"].(map[string]any)["status"] != "ENABLED" || after["defaultTimeToLive"] != json.Number("60") ||
		after["clientSideTimestamps"].(map[string]any)["status"] != "ENABLED" || after["ttl"].(map[string]any)["status"] != "ENABLED" ||
		after["encryptionSpecification"].(map[string]any)["kmsKeyIdentifier"] != "arn:aws:kms:us-east-1:000000000000:key/k" ||
		after["capacitySpecification"].(map[string]any)["readCapacityUnits"] != json.Number("5") {
		t.Fatalf("updated table %v", after)
	}
	// Everything GetTable returns as a setting goes back through UpdateTable.
	for _, member := range []string{"encryptionSpecification", "pointInTimeRecovery", "ttl", "defaultTimeToLive", "clientSideTimestamps"} {
		expect(t, update(map[string]any{member: after[member]}), 200, "")
	}

	// Switching to on-demand records when, and the time survives later changes.
	l.now = l.now.Add(90 * time.Minute)
	expect(t, update(map[string]any{"capacitySpecification": map[string]any{"throughputMode": "PAY_PER_REQUEST"}}), 200, "")
	capacity = get()["capacitySpecification"].(map[string]any)
	if capacity["throughputMode"] != "PAY_PER_REQUEST" || capacity["readCapacityUnits"] != nil || capacity["lastUpdateToPayPerRequestTimestamp"] != json.Number("1793971800.123") {
		t.Fatalf("on-demand capacity %v", capacity)
	}
	l.now = l.now.Add(time.Hour)
	expect(t, update(map[string]any{"capacitySpecification": map[string]any{"throughputMode": "PAY_PER_REQUEST"}}), 200, "")
	expect(t, update(map[string]any{"capacitySpecification": provisioned}), 200, "")
	if capacity = get()["capacitySpecification"].(map[string]any); capacity["lastUpdateToPayPerRequestTimestamp"] != json.Number("1793971800.123") || capacity["writeCapacityUnits"] != json.Number("7") {
		t.Fatalf("capacity after returning to provisioned %v", capacity)
	}

	expect(t, l.udt("shop", "address", ksColumn("street", "text")), 200, "")
	expect(t, update(map[string]any{"addColumns": []any{ksColumn("Qty", "int"), ksColumn("ship_to", "frozen<Address>"), ksColumn("bill_to", "address")}}), 200, "")
	columns := get()["schemaDefinition"].(map[string]any)["allColumns"].([]any)
	if len(columns) != 5 || columns[2].(map[string]any)["name"] != "Qty" || columns[3].(map[string]any)["type"] != "frozen<Address>" || columns[4].(map[string]any)["type"] != "address" {
		t.Fatalf("columns %v", columns)
	}
	expect(t, update(map[string]any{"addColumns": []any{ksColumn("qty", "bigint")}}), 400, "ValidationException")
	expect(t, l.call("UpdateTable", map[string]any{"keyspaceName": "shop", "tableName": "none", "ttl": map[string]any{"status": "ENABLED"}}), 400, "ResourceNotFoundException")
	expect(t, l.call("UpdateTable", map[string]any{"keyspaceName": "none", "tableName": "orders", "ttl": map[string]any{"status": "ENABLED"}}), 400, "ResourceNotFoundException")
	// An update without a setting changes nothing but is accepted.
	expect(t, l.call("UpdateTable", map[string]any{"keyspaceName": "shop", "tableName": "orders"}), 200, "")
}

func TestKeyspacesUserDefinedTypesResolveReferences(t *testing.T) {
	l := newKsLab(t)
	l.ok("CreateKeyspace", map[string]any{"keyspaceName": "shop"})
	l.ok("CreateKeyspace", map[string]any{"keyspaceName": "other"})
	expect(t, l.udt("other", "city", ksColumn("name", "text")), 200, "")
	before := l.state()
	// A type must exist in the same keyspace before it is named.
	expect(t, l.udt("shop", "address", ksColumn("city", "frozen<city>")), 400, "ValidationException")
	expect(t, l.udt("shop", "loop", ksColumn("self", "frozen<loop>")), 400, "ValidationException")
	expect(t, l.table("shop", "orders", ksColumn("ship_to", "frozen<city>")), 400, "ValidationException")
	expect(t, l.table("shop", "orders", ksColumn("ship_to", "city")), 400, "ValidationException")
	expect(t, l.table("shop", "orders", ksColumn("ship_to", "string")), 400, "ValidationException")
	// A nested type has to be frozen, in a field and inside a collection.
	expect(t, l.udt("other", "address", ksColumn("city", "city")), 400, "ValidationException")
	expect(t, l.table("other", "orders", ksColumn("cities", "list<city>")), 400, "ValidationException")
	if l.state() != before {
		t.Fatal("a refused definition was stored")
	}
	expect(t, l.udt("shop", "city", ksColumn("name", "text")), 200, "")
	expect(t, l.udt("shop", "address", ksColumn("city", "frozen<City>"), ksColumn("cities", "list<frozen<city>>")), 200, "")
	expect(t, l.udt("shop", "person", ksColumn("home", "frozen<address>"), ksColumn("born", "frozen<city>")), 200, "")
	expect(t, l.table("shop", "orders", ksColumn("ship_to", "frozen<address>"), ksColumn("tags", "set<text>")), 200, "")
	expect(t, l.table("shop", "people", ksColumn("who", "person"), ksColumn("visited", "map<text, frozen<city>>")), 200, "")
	expect(t, l.table("shop", "plain", ksColumn("n", "int")), 200, "")
	users := func(name string) ([]string, []string) {
		got := l.ok("GetType", map[string]any{"keyspaceName": "shop", "typeName": name})
		return ksNames(got["directReferringTables"]), ksNames(got["directParentTypes"])
	}
	for name, want := range map[string][2][]string{
		"city":    {{"people"}, {"address", "person"}},
		"address": {{"orders"}, {"person"}},
		"person":  {{"people"}, {}},
	} {
		tables, parents := users(name)
		if !slices.Equal(tables, want[0]) || !slices.Equal(parents, want[1]) {
			t.Fatalf("%s is used by tables %v and types %v", name, tables, parents)
		}
	}
	// The same name in another keyspace is another type.
	if tables, parents := l.ok("GetType", map[string]any{"keyspaceName": "other", "typeName": "city"}), 0; len(tables["directReferringTables"].([]any)) != parents || len(tables["directParentTypes"].([]any)) != 0 {
		t.Fatalf("other.city %v", tables)
	}

	before = l.state()
	for _, name := range []string{"city", "address", "person"} {
		expect(t, l.call("DeleteType", map[string]any{"keyspaceName": "shop", "typeName": name}), 400, "ConflictException")
	}
	if l.state() != before {
		t.Fatal("a refused deletion changed state")
	}
	l.ok("DeleteTable", map[string]any{"keyspaceName": "shop", "tableName": "people"})
	l.ok("DeleteType", map[string]any{"keyspaceName": "shop", "typeName": "person"})
	expect(t, l.call("DeleteType", map[string]any{"keyspaceName": "shop", "typeName": "address"}), 400, "ConflictException")
	l.ok("DeleteTable", map[string]any{"keyspaceName": "shop", "tableName": "orders"})
	l.ok("DeleteType", map[string]any{"keyspaceName": "shop", "typeName": "address"})
	l.ok("DeleteType", map[string]any{"keyspaceName": "shop", "typeName": "city"})
	l.ok("DeleteType", map[string]any{"keyspaceName": "other", "typeName": "city"})
}

func TestKeyspacesDocumentedQuotas(t *testing.T) {
	quota := func(t *testing.T, r reply) {
		t.Helper()
		expect(t, r, 400, "ServiceQuotaExceededException")
	}
	t.Run("256 keyspaces per Region", func(t *testing.T) {
		l := newKsLab(t)
		for i := range 256 {
			l.ok("CreateKeyspace", map[string]any{"keyspaceName": fmt.Sprintf("ks%d", i)})
		}
		quota(t, l.call("CreateKeyspace", map[string]any{"keyspaceName": "over"}))
		expect(t, l.in("ap-northeast-1", "CreateKeyspace", map[string]any{"keyspaceName": "over"}), 200, "")
		l.ok("DeleteKeyspace", map[string]any{"keyspaceName": "ks0"})
		l.ok("CreateKeyspace", map[string]any{"keyspaceName": "over"})
	})
	t.Run("256 tables and 256 types per Region across keyspaces", func(t *testing.T) {
		l := newKsLab(t)
		l.ok("CreateKeyspace", map[string]any{"keyspaceName": "a"})
		l.ok("CreateKeyspace", map[string]any{"keyspaceName": "b"})
		expect(t, l.in("ap-northeast-1", "CreateKeyspace", map[string]any{"keyspaceName": "a"}), 200, "")
		for i := range 256 {
			keyspace := []string{"a", "b"}[i%2]
			expect(t, l.table(keyspace, fmt.Sprintf("t%d", i)), 200, "")
			expect(t, l.udt(keyspace, fmt.Sprintf("u%d", i), ksColumn("f", "int")), 200, "")
		}
		before := l.state()
		quota(t, l.table("a", "over"))
		quota(t, l.table("b", "over"))
		quota(t, l.udt("a", "over", ksColumn("f", "int")))
		quota(t, l.udt("b", "over", ksColumn("f", "int")))
		if l.state() != before {
			t.Fatal("a refused creation was stored")
		}
		// Another Region has its own count.
		expect(t, l.in("ap-northeast-1", "CreateTable", map[string]any{"keyspaceName": "a", "tableName": "over", "schemaDefinition": ksSchema()}), 200, "")
		expect(t, l.in("ap-northeast-1", "CreateType", map[string]any{"keyspaceName": "a", "typeName": "over", "fieldDefinitions": []any{ksColumn("f", "int")}}), 200, "")
		l.ok("DeleteTable", map[string]any{"keyspaceName": "a", "tableName": "t0"})
		l.ok("DeleteType", map[string]any{"keyspaceName": "a", "typeName": "u0"})
		expect(t, l.table("b", "over"), 200, "")
		expect(t, l.udt("b", "over", ksColumn("f", "int")), 200, "")
	})
	t.Run("50 types per table and 100 tables per type", func(t *testing.T) {
		l := newKsLab(t)
		l.ok("CreateKeyspace", map[string]any{"keyspaceName": "shop"})
		columns := []map[string]any{}
		for i := range 51 {
			expect(t, l.udt("shop", fmt.Sprintf("u%d", i), ksColumn("f", "int")), 200, "")
			columns = append(columns, ksColumn(fmt.Sprintf("c%d", i), fmt.Sprintf("frozen<u%d>", i)))
		}
		quota(t, l.table("shop", "wide", columns...))
		expect(t, l.table("shop", "wide", columns[:49]...), 200, "")
		add := func(columns ...map[string]any) reply {
			list := []any{}
			for _, column := range columns {
				list = append(list, column)
			}
			return l.call("UpdateTable", map[string]any{"keyspaceName": "shop", "tableName": "wide", "addColumns": list})
		}
		before := l.state()
		quota(t, add(columns[49], columns[50]))
		if l.state() != before {
			t.Fatal("a refused column was stored")
		}
		expect(t, add(columns[49]), 200, "")
		quota(t, add(columns[50]))
		// A second column of a type the table already uses is not another type.
		expect(t, add(ksColumn("again", "list<frozen<u0>>")), 200, "")
		for i := range 99 {
			expect(t, l.table("shop", fmt.Sprintf("t%d", i), ksColumn("c", "u0")), 200, "")
		}
		quota(t, l.table("shop", "over", ksColumn("c", "frozen<u0>")))
		expect(t, l.table("shop", "late", ksColumn("c", "int")), 200, "")
		quota(t, l.call("UpdateTable", map[string]any{"keyspaceName": "shop", "tableName": "late", "addColumns": []any{ksColumn("d", "u0")}}))
		expect(t, l.call("UpdateTable", map[string]any{"keyspaceName": "shop", "tableName": "t0", "addColumns": []any{ksColumn("d", "frozen<u0>")}}), 200, "")
		l.ok("DeleteTable", map[string]any{"keyspaceName": "shop", "tableName": "t1"})
		expect(t, l.table("shop", "over", ksColumn("c", "frozen<u0>")), 200, "")
	})
	t.Run("8 levels of nested types, 10 child types and 10 parent types", func(t *testing.T) {
		l := newKsLab(t)
		l.ok("CreateKeyspace", map[string]any{"keyspaceName": "shop"})
		expect(t, l.udt("shop", "level1", ksColumn("f", "int")), 200, "")
		for i := 2; i <= 8; i++ {
			expect(t, l.udt("shop", fmt.Sprintf("level%d", i), ksColumn("inner", fmt.Sprintf("frozen<level%d>", i-1))), 200, "")
		}
		before := l.state()
		quota(t, l.udt("shop", "level9", ksColumn("inner", "frozen<level8>")))
		quota(t, l.udt("shop", "level9", ksColumn("flat", "frozen<level1>"), ksColumn("inner", "list<frozen<level8>>")))
		fields := []map[string]any{}
		for i := range 11 {
			expect(t, l.udt("shop", fmt.Sprintf("child%d", i), ksColumn("f", "int")), 200, "")
			fields = append(fields, ksColumn(fmt.Sprintf("f%d", i), fmt.Sprintf("frozen<child%d>", i)))
		}
		state := l.state()
		quota(t, l.udt("shop", "wide", fields...))
		if l.state() != state || !strings.HasPrefix(state, before) {
			t.Fatal("a refused type was stored")
		}
		expect(t, l.udt("shop", "wide", fields[:10]...), 200, "")
		for i := 1; i < 10; i++ {
			expect(t, l.udt("shop", fmt.Sprintf("parent%d", i), ksColumn("a", "frozen<child0>"), ksColumn("b", "set<frozen<child0>>")), 200, "")
		}
		quota(t, l.udt("shop", "parent10", ksColumn("a", "frozen<child0>")))
		expect(t, l.udt("shop", "parent10", ksColumn("a", "frozen<child1>")), 200, "")
	})
	t.Run("8 nested frozen collections", func(t *testing.T) {
		l := newKsLab(t)
		l.ok("CreateKeyspace", map[string]any{"keyspaceName": "shop"})
		nested := func(levels int) string {
			return strings.Repeat("frozen<list<", levels) + "int" + strings.Repeat(">>", levels)
		}
		expect(t, l.table("shop", "deep", ksColumn("c", nested(8))), 200, "")
		quota(t, l.table("shop", "deeper", ksColumn("c", nested(9))))
		quota(t, l.udt("shop", "deeper", ksColumn("c", nested(9))))
		expect(t, l.udt("shop", "deep", ksColumn("c", nested(8))), 200, "")
		quota(t, l.call("UpdateTable", map[string]any{"keyspaceName": "shop", "tableName": "deep", "addColumns": []any{ksColumn("d", nested(9))}}))
		expect(t, l.call("UpdateTable", map[string]any{"keyspaceName": "shop", "tableName": "deep", "addColumns": []any{ksColumn("d", nested(8))}}), 200, "")
	})
}

func TestKeyspacesTagsFollowDocumentedRestrictions(t *testing.T) {
	l := newKsLab(t)
	l.ok("CreateKeyspace", map[string]any{"keyspaceName": "shop", "tags": ksTags("team", "a", "cost center", "R+D = 1.5_x:/y-z")})
	expect(t, l.table("shop", "orders"), 200, "")
	expect(t, l.udt("shop", "address", ksColumn("street", "text")), 200, "")
	tag := func(arn string, pairs ...string) reply {
		return l.call("TagResource", map[string]any{"resourceArn": arn, "tags": ksTags(pairs...)})
	}
	listed := func(arn string) map[string]string {
		out := map[string]string{}
		for _, item := range l.ok("ListTagsForResource", map[string]any{"resourceArn": arn})["tags"].([]any) {
			out[str(item.(map[string]any)["key"])] = str(item.(map[string]any)["value"])
		}
		return out
	}
	if got := listed(ksShop); len(got) != 2 || got["team"] != "a" || got["cost center"] != "R+D = 1.5_x:/y-z" {
		t.Fatalf("keyspace tags %v", got)
	}
	if got := listed(ksOrders); len(got) != 0 {
		t.Fatalf("a table does not inherit keyspace tags: %v", got)
	}
	before := l.state()
	for name, pairs := range map[string][]string{
		"reserved prefix": {"aws:owner", "x"}, "at sign in key": {"k@x", "v"}, "at sign in value": {"k", "v@x"}, "comma": {"a,b", "v"},
		"tab": {"a\tb", "v"}, "one bad pair": {"good", "v", "bad!", "v"}, "empty value": {"k", ""},
		"long key": {strings.Repeat("k", 129), "v"}, "long value": {"k", strings.Repeat("v", 257)},
	} {
		if r := tag(ksOrders, pairs...); r.status != 400 || r.code() != "ValidationException" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
		if r := l.call("CreateKeyspace", map[string]any{"keyspaceName": "tagged", "tags": ksTags(pairs...)}); r.status != 400 || r.code() != "ValidationException" {
			t.Fatalf("keyspace with %s: %d %s", name, r.status, r.raw)
		}
		if r := l.call("CreateTable", map[string]any{"keyspaceName": "shop", "tableName": "tagged", "schemaDefinition": ksSchema(), "tags": ksTags(pairs...)}); r.status != 400 || r.code() != "ValidationException" {
			t.Fatalf("table with %s: %d %s", name, r.status, r.raw)
		}
	}
	// A user-defined type has no ARN, and nothing else is taggable.
	for _, arn := range []string{
		"arn:aws:cassandra:us-east-1:000000000000:/keyspace/shop/type/address",
		"arn:aws:cassandra:us-east-1:000000000000:/keyspace/shop/table/orders/stream/2026",
		"arn:aws:cassandra:us-east-1:000000000000:/keyspace/shop",
		"arn:aws:cassandra:us-east-1:000000000000:/keyspace/shop/table/",
		"arn:aws:cassandra:us-east-1:000000000000:keyspace/shop/",
	} {
		expect(t, tag(arn, "k", "v"), 400, "ValidationException")
		expect(t, l.call("ListTagsForResource", map[string]any{"resourceArn": arn}), 400, "ValidationException")
		expect(t, l.call("UntagResource", map[string]any{"resourceArn": arn, "tags": ksTags("k", "v")}), 400, "ValidationException")
	}
	if l.state() != before {
		t.Fatal("a refused tag request changed state")
	}
	missing := "arn:aws:cassandra:us-east-1:000000000000:/keyspace/shop/table/none"
	expect(t, tag(missing, "k", "v"), 400, "ResourceNotFoundException")
	expect(t, l.call("ListTagsForResource", map[string]any{"resourceArn": missing}), 400, "ResourceNotFoundException")
	expect(t, l.call("UntagResource", map[string]any{"resourceArn": missing, "tags": ksTags("k", "v")}), 400, "ResourceNotFoundException")

	expect(t, tag(ksOrders, "stage", "dev", "Stage", "prod", "owner", "me"), 200, "")
	expect(t, tag(ksOrders, "stage", "test"), 200, "")
	if got := listed(ksOrders); len(got) != 3 || got["stage"] != "test" || got["Stage"] != "prod" {
		t.Fatalf("table tags %v", got)
	}
	untag := func(pairs ...string) reply {
		return l.call("UntagResource", map[string]any{"resourceArn": ksOrders, "tags": ksTags(pairs...)})
	}
	before = l.state()
	// Each pair must be a tag of the resource: nothing is removed otherwise.
	expect(t, untag("owner", "me", "stage", "dev"), 400, "ValidationException")
	expect(t, untag("owner", "me", "absent", "x"), 400, "ValidationException")
	expect(t, untag("STAGE", "prod"), 400, "ValidationException")
	if l.state() != before {
		t.Fatal("a refused untag removed a tag")
	}
	removed := untag("owner", "me", "stage", "test")
	expect(t, removed, 200, "")
	if removed.raw != "{}" {
		t.Fatalf("untag body %q", removed.raw)
	}
	if got := listed(ksOrders); len(got) != 1 || got["Stage"] != "prod" {
		t.Fatalf("tags after untag %v", got)
	}
	if got := listed(ksShop); len(got) != 2 {
		t.Fatalf("keyspace tags changed: %v", got)
	}

	// 50 tags per resource.
	pairs := []string{}
	for i := range 49 {
		pairs = append(pairs, fmt.Sprintf("k%02d", i), "v")
	}
	expect(t, tag(ksOrders, pairs...), 200, "")
	before = l.state()
	over := tag(ksOrders, "one more", "v")
	if over.status != 400 || over.code() != "ValidationException" || l.state() != before {
		t.Fatalf("51st tag: %d %s", over.status, over.raw)
	}
	expect(t, tag(ksOrders, "k00", "replaced"), 200, "")

	// Tags are listed by key; a token continues after the last key of its page.
	page := l.ok("ListTagsForResource", map[string]any{"resourceArn": ksOrders, "maxResults": 20})
	if len(page["tags"].([]any)) != 20 || page["tags"].([]any)[0].(map[string]any)["key"] != "Stage" || str(page["nextToken"]) == "" {
		t.Fatalf("first page %v", page)
	}
	seen := len(page["tags"].([]any))
	last := str(page["tags"].([]any)[19].(map[string]any)["key"])
	token := page["nextToken"]
	expect(t, l.call("ListTagsForResource", map[string]any{"resourceArn": ksShop, "nextToken": token}), 400, "ValidationException")
	expect(t, l.in("ap-northeast-1", "ListTagsForResource", map[string]any{"resourceArn": ksOrders, "nextToken": token}), 400, "")
	expect(t, l.call("ListTagsForResource", map[string]any{"resourceArn": ksOrders, "nextToken": "0123456789abcdef0123456789abcdef"}), 400, "ValidationException")
	expect(t, l.call("ListTagsForResource", map[string]any{"resourceArn": ksOrders, "nextToken": pageToken("ListTagsForResource", "us-east-1", ksOrders, 51)}), 400, "ValidationException")
	expect(t, l.call("ListTagsForResource", map[string]any{"resourceArn": ksOrders, "maxResults": 0}), 400, "ValidationException")
	for token != nil {
		page = l.ok("ListTagsForResource", map[string]any{"resourceArn": ksOrders, "maxResults": 20, "nextToken": token})
		for _, item := range page["tags"].([]any) {
			key := str(item.(map[string]any)["key"])
			if key <= last {
				t.Fatalf("key %s repeats or is out of order after %s", key, last)
			}
			last = key
			seen++
		}
		token = page["nextToken"]
	}
	if seen != 50 {
		t.Fatalf("pages held %d tags", seen)
	}
	if all := l.ok("ListTagsForResource", map[string]any{"resourceArn": ksOrders}); len(all["tags"].([]any)) != 50 || all["nextToken"] != nil {
		t.Fatalf("a request without maxResults returns every tag: %v", all)
	}
	if exact := l.ok("ListTagsForResource", map[string]any{"resourceArn": ksOrders, "maxResults": 50}); len(exact["tags"].([]any)) != 50 || exact["nextToken"] != nil {
		t.Fatalf("an exact page has no token: %v", exact)
	}
}

// ksAuthorizations lists, per operation, the request and the IAM checks the
// service authorization reference and the API reference document for it.
func ksAuthorizations() []struct {
	op     string
	input  map[string]any
	checks []string
} {
	schema := ksSchema()
	return []struct {
		op     string
		input  map[string]any
		checks []string
	}{
		{"CreateKeyspace", map[string]any{"keyspaceName": "fresh"}, []string{"cassandra:Create arn:aws:cassandra:us-east-1:000000000000:/keyspace/fresh/"}},
		{"CreateKeyspace", map[string]any{"keyspaceName": "fresh", "tags": ksTags("k", "v")},
			[]string{"cassandra:Create arn:aws:cassandra:us-east-1:000000000000:/keyspace/fresh/", "cassandra:TagResource arn:aws:cassandra:us-east-1:000000000000:/keyspace/fresh/"}},
		{"GetKeyspace", map[string]any{"keyspaceName": "shop"}, []string{"cassandra:Select " + ksSystem + "keyspaces"}},
		{"ListKeyspaces", map[string]any{}, []string{"cassandra:Select " + ksSystem + "keyspaces"}},
		{"DeleteKeyspace", map[string]any{"keyspaceName": "shop"}, []string{"cassandra:Drop " + ksShop}},
		{"CreateTable", map[string]any{"keyspaceName": "shop", "tableName": "fresh", "schemaDefinition": schema}, []string{"cassandra:Create " + ksShop + "table/fresh"}},
		{"CreateTable", map[string]any{"keyspaceName": "shop", "tableName": "fresh", "schemaDefinition": schema, "tags": ksTags("k", "v")},
			[]string{"cassandra:Create " + ksShop + "table/fresh", "cassandra:TagResource " + ksShop + "table/fresh"}},
		{"GetTable", map[string]any{"keyspaceName": "shop", "tableName": "orders"}, []string{"cassandra:Select " + ksSystem + "tables", "cassandra:Select " + ksOrders}},
		{"ListTables", map[string]any{"keyspaceName": "shop"}, []string{"cassandra:Select " + ksSystem + "tables"}},
		{"UpdateTable", map[string]any{"keyspaceName": "shop", "tableName": "orders", "defaultTimeToLive": 60}, []string{"cassandra:Alter " + ksOrders}},
		{"UpdateTable", map[string]any{"keyspaceName": "shop", "tableName": "orders", "addColumns": []any{ksColumn("n", "int")}}, []string{"cassandra:Alter " + ksOrders}},
		{"DeleteTable", map[string]any{"keyspaceName": "shop", "tableName": "orders"}, []string{"cassandra:Drop " + ksOrders}},
		{"CreateType", map[string]any{"keyspaceName": "shop", "typeName": "fresh", "fieldDefinitions": []any{ksColumn("f", "int")}}, []string{"cassandra:Create " + ksShop}},
		{"GetType", map[string]any{"keyspaceName": "shop", "typeName": "address"}, []string{"cassandra:Select " + ksSystem + "types"}},
		{"ListTypes", map[string]any{"keyspaceName": "shop"}, []string{"cassandra:Select " + ksSystem + "types"}},
		{"DeleteType", map[string]any{"keyspaceName": "shop", "typeName": "address"}, []string{"cassandra:Drop " + ksShop}},
		{"TagResource", map[string]any{"resourceArn": ksOrders, "tags": ksTags("k", "v")}, []string{"cassandra:Alter " + ksOrders, "cassandra:TagResource " + ksOrders}},
		{"TagResource", map[string]any{"resourceArn": ksShop, "tags": ksTags("k", "v")}, []string{"cassandra:Alter " + ksShop, "cassandra:TagResource " + ksShop}},
		{"UntagResource", map[string]any{"resourceArn": ksOrders, "tags": ksTags("stage", "dev")}, []string{"cassandra:Alter " + ksOrders, "cassandra:UntagResource " + ksOrders}},
		{"ListTagsForResource", map[string]any{"resourceArn": ksOrders}, []string{"cassandra:Select " + ksSystem + "tags", "cassandra:Select " + ksOrders}},
	}
}

func ksAuthorizationLab(t *testing.T) *ksLab {
	l := newKsLab(t)
	l.shop()
	expect(t, l.udt("shop", "address", ksColumn("street", "text")), 200, "")
	expect(t, l.call("TagResource", map[string]any{"resourceArn": ksOrders, "tags": ksTags("stage", "dev")}), 200, "")
	l.calls = nil
	return l
}

func TestKeyspacesAuthorizesExactlyTheDocumentedActions(t *testing.T) {
	for _, c := range ksAuthorizations() {
		l := ksAuthorizationLab(t)
		r := l.call(c.op, c.input)
		expect(t, r, 200, "")
		if !slices.Equal(l.calls, c.checks) || r.header.Get("X-Simulator-IAM-Decision") != "allowed" {
			t.Fatalf("%s %v: authorized %v, want %v", c.op, c.input, l.calls, c.checks)
		}
		// Denying any one of the checks refuses the request and changes nothing,
		// whether the policy says so explicitly or allows nothing.
		for _, check := range c.checks {
			for _, decision := range []string{"explicitDeny", "implicitDeny"} {
				l := ksAuthorizationLab(t)
				before := l.state()
				l.deny[check] = decision
				denied := l.call(c.op, c.input)
				// The API reference documents AccessDeniedException as HTTP 400.
				expect(t, denied, 400, "AccessDeniedException")
				if denied.header.Get("X-Simulator-IAM-Decision") != decision || l.state() != before {
					t.Fatalf("%s denied on %s: decision %q or changed state", c.op, check, denied.header.Get("X-Simulator-IAM-Decision"))
				}
				if strings.Contains(denied.raw, "orders") || strings.Contains(denied.raw, "address") || strings.Contains(denied.raw, "keyspaces\":") {
					t.Fatalf("%s denied on %s discloses %s", c.op, check, denied.raw)
				}
			}
		}
	}
}

func TestKeyspacesAuthorizationPrecedesDisclosure(t *testing.T) {
	l := ksAuthorizationLab(t)
	for action := range map[string]bool{"cassandra:Select": true, "cassandra:Create": true, "cassandra:Alter": true, "cassandra:Drop": true, "cassandra:TagResource": true, "cassandra:UntagResource": true} {
		l.deny[action] = "implicitDeny"
	}
	before := l.state()
	schema := ksSchema()
	missing := "arn:aws:cassandra:us-east-1:000000000000:/keyspace/shop/table/none"
	// A denied caller gets the same answer for a resource that exists and for
	// one that does not, and for a request that would otherwise conflict.
	for op, inputs := range map[string][]map[string]any{
		"GetKeyspace":         {{"keyspaceName": "shop"}, {"keyspaceName": "none"}},
		"DeleteKeyspace":      {{"keyspaceName": "shop"}, {"keyspaceName": "none"}},
		"CreateKeyspace":      {{"keyspaceName": "shop"}, {"keyspaceName": "none"}},
		"GetTable":            {{"keyspaceName": "shop", "tableName": "orders"}, {"keyspaceName": "shop", "tableName": "none"}, {"keyspaceName": "none", "tableName": "orders"}},
		"ListTables":          {{"keyspaceName": "shop"}, {"keyspaceName": "none"}},
		"CreateTable":         {{"keyspaceName": "shop", "tableName": "orders", "schemaDefinition": schema}, {"keyspaceName": "none", "tableName": "orders", "schemaDefinition": schema}},
		"UpdateTable":         {{"keyspaceName": "shop", "tableName": "orders", "defaultTimeToLive": 1}, {"keyspaceName": "shop", "tableName": "none", "defaultTimeToLive": 1}},
		"DeleteTable":         {{"keyspaceName": "shop", "tableName": "orders"}, {"keyspaceName": "shop", "tableName": "none"}, {"keyspaceName": "none", "tableName": "orders"}},
		"GetType":             {{"keyspaceName": "shop", "typeName": "address"}, {"keyspaceName": "shop", "typeName": "none"}, {"keyspaceName": "none", "typeName": "address"}},
		"ListTypes":           {{"keyspaceName": "shop"}, {"keyspaceName": "none"}},
		"CreateType":          {{"keyspaceName": "shop", "typeName": "address", "fieldDefinitions": []any{ksColumn("f", "int")}}, {"keyspaceName": "none", "typeName": "address", "fieldDefinitions": []any{ksColumn("f", "int")}}},
		"DeleteType":          {{"keyspaceName": "shop", "typeName": "address"}, {"keyspaceName": "shop", "typeName": "none"}, {"keyspaceName": "none", "typeName": "address"}},
		"TagResource":         {{"resourceArn": ksOrders, "tags": ksTags("k", "v")}, {"resourceArn": missing, "tags": ksTags("k", "v")}},
		"UntagResource":       {{"resourceArn": ksOrders, "tags": ksTags("stage", "dev")}, {"resourceArn": missing, "tags": ksTags("stage", "dev")}},
		"ListTagsForResource": {{"resourceArn": ksOrders}, {"resourceArn": missing}},
	} {
		for _, input := range inputs {
			r := l.call(op, input)
			if r.status != 400 || r.code() != "AccessDeniedException" || r.body["message"] != "IAM evaluation: implicitDeny" {
				t.Fatalf("%s %v: %d %s", op, input, r.status, r.raw)
			}
		}
	}
	if l.state() != before {
		t.Fatal("a denied request changed state")
	}
}

func TestKeyspacesStateSurvivesRestartAndRegionsAreIsolated(t *testing.T) {
	l := newKsLab(t)
	l.ok("CreateKeyspace", map[string]any{"keyspaceName": "shop", "tags": ksTags("team", "a")})
	expect(t, l.udt("shop", "address", ksColumn("street", "text")), 200, "")
	expect(t, l.table("shop", "orders", ksColumn("ship_to", "frozen<address>")), 200, "")
	expect(t, l.call("UpdateTable", map[string]any{"keyspaceName": "shop", "tableName": "orders", "addColumns": []any{ksColumn("qty", "int")}}), 200, "")
	expect(t, l.call("UpdateTable", map[string]any{"keyspaceName": "shop", "tableName": "orders", "pointInTimeRecovery": map[string]any{"status": "ENABLED"}}), 200, "")
	expect(t, l.call("TagResource", map[string]any{"resourceArn": ksOrders, "tags": ksTags("stage", "dev")}), 200, "")
	read := func(region string) string {
		var out strings.Builder
		for _, c := range []struct {
			op    string
			input map[string]any
		}{
			{"ListKeyspaces", map[string]any{}},
			{"GetKeyspace", map[string]any{"keyspaceName": "shop"}},
			{"ListTables", map[string]any{"keyspaceName": "shop"}},
			{"GetTable", map[string]any{"keyspaceName": "shop", "tableName": "orders"}},
			{"ListTypes", map[string]any{"keyspaceName": "shop"}},
			{"GetType", map[string]any{"keyspaceName": "shop", "typeName": "address"}},
			{"ListTagsForResource", map[string]any{"resourceArn": ksOrders}},
			{"ListTagsForResource", map[string]any{"resourceArn": ksShop}},
		} {
			r := l.in(region, c.op, c.input)
			fmt.Fprintln(&out, c.op, r.status, r.raw)
		}
		return out.String()
	}
	before, state := read("us-east-1"), l.state()
	if !strings.Contains(before, `"directReferringTables":["orders"]`) || !strings.Contains(before, `"name":"qty"`) || !strings.Contains(before, `"status":"ENABLED"`) {
		t.Fatalf("state before restart: %s", before)
	}
	l.now = l.now.Add(48 * time.Hour)
	l.restart()
	if after := read("us-east-1"); after != before || l.state() != state {
		t.Fatalf("a restart changed state:\n%s\n%s", before, after)
	}

	// Another Region holds nothing, takes the same names and keeps them apart.
	other := func(op string, input map[string]any) reply { return l.in("ap-northeast-1", op, input) }
	if items := other("ListKeyspaces", map[string]any{}).body["keyspaces"].([]any); len(items) != 0 {
		t.Fatalf("keyspaces of another Region %v", items)
	}
	for op, input := range map[string]map[string]any{
		"GetKeyspace":         {"keyspaceName": "shop"},
		"GetTable":            {"keyspaceName": "shop", "tableName": "orders"},
		"ListTables":          {"keyspaceName": "shop"},
		"GetType":             {"keyspaceName": "shop", "typeName": "address"},
		"DeleteKeyspace":      {"keyspaceName": "shop"},
		"DeleteTable":         {"keyspaceName": "shop", "tableName": "orders"},
		"DeleteType":          {"keyspaceName": "shop", "typeName": "address"},
		"UpdateTable":         {"keyspaceName": "shop", "tableName": "orders", "defaultTimeToLive": 5},
		"ListTagsForResource": {"resourceArn": ksOrders},
		"TagResource":         {"resourceArn": ksOrders, "tags": ksTags("k", "v")},
		"UntagResource":       {"resourceArn": ksOrders, "tags": ksTags("stage", "dev")},
	} {
		expect(t, other(op, input), 400, "ResourceNotFoundException")
	}
	if l.state() != state {
		t.Fatal("a request in another Region changed this one")
	}
	created := other("CreateKeyspace", map[string]any{"keyspaceName": "shop"})
	expect(t, created, 200, "")
	if created.body["resourceArn"] != ksOtherARN {
		t.Fatalf("keyspace of another Region %v", created.body)
	}
	// A type of this Region does not resolve in the other one.
	expect(t, other("CreateTable", map[string]any{"keyspaceName": "shop", "tableName": "orders", "schemaDefinition": ksSchema(ksColumn("ship_to", "frozen<address>"))}), 400, "ValidationException")
	expect(t, other("CreateTable", map[string]any{"keyspaceName": "shop", "tableName": "orders", "schemaDefinition": ksSchema()}), 200, "")
	expect(t, other("DeleteKeyspace", map[string]any{"keyspaceName": "shop"}), 200, "")
	if after := read("us-east-1"); after != before {
		t.Fatalf("another Region changed this one:\n%s\n%s", before, after)
	}
}

// Rows as the release before this one stored them: 50-resource limits, type
// references that were never resolved, and tags on a type's internal ARN.
func ksLegacyRows(t *testing.T, db *sql.DB) {
	t.Helper()
	ks := "arn:aws:cassandra:us-east-1:000000000000:/keyspace/Legacy/"
	insert := "INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('keyspaces','us-east-1',"
	inject(t, db,
		insert+`'keyspace','','Legacy','Legacy','`+ks+`','{"keyspaceName":"Legacy","replicationStrategy":"SINGLE_REGION","resourceArn":"`+ks+`"}','{"team":"a"}',1,1)`,
		insert+`'table','Legacy','orders','orders','`+ks+`table/orders','{"capacitySpecification":{"readCapacityUnits":5,"throughputMode":"PROVISIONED","writeCapacityUnits":5},"creationTimestamp":"2026-11-06T12:00:00Z","encryptionSpecification":{"type":"AWS_OWNED_KMS_KEY"},"keyspaceName":"Legacy","pointInTimeRecovery":{"status":"ENABLED"},"resourceArn":"`+ks+`table/orders","schemaDefinition":{"allColumns":[{"name":"id","type":"uuid"},{"name":"ship_to","type":"frozen<address>"},{"name":"ghost","type":"list<frozen<Ghost>>"}],"partitionKeys":[{"name":"id"}]},"status":"ACTIVE","tableName":"orders"}','{"k@x":"old value"}',2,3)`,
		insert+`'type','Legacy','address','address','`+ks+`type/address','{"directParentTypes":[],"directReferringTables":[],"fieldDefinitions":[{"name":"street","type":"text"},{"name":"city","type":"frozen<nowhere>"}],"keyspaceArn":"`+ks+`","keyspaceName":"Legacy","lastModifiedTimestamp":"2026-11-06T12:00:00Z","status":"ACTIVE","typeName":"address"}','{"owner":"me"}',3,2)`,
		`UPDATE aws_catalog_sequence SET next=4 WHERE id=1`)
}

func TestKeyspacesReadsRowsStoredByThePreviousRelease(t *testing.T) {
	l := newKsLab(t)
	ksLegacyRows(t, l.db)
	l.restart()
	table := l.ok("GetTable", map[string]any{"keyspaceName": "Legacy", "tableName": "orders"})
	columns := table["schemaDefinition"].(map[string]any)["allColumns"].([]any)
	if len(columns) != 3 || columns[2].(map[string]any)["type"] != "list<frozen<Ghost>>" || table["creationTimestamp"] != json.Number("1793966400") ||
		table["capacitySpecification"].(map[string]any)["readCapacityUnits"] != json.Number("5") {
		t.Fatalf("legacy table %v", table)
	}
	udt := l.ok("GetType", map[string]any{"keyspaceName": "Legacy", "typeName": "address"})
	if !slices.Equal(ksNames(udt["directReferringTables"]), []string{"orders"}) || len(udt["directParentTypes"].([]any)) != 0 || len(udt["fieldDefinitions"].([]any)) != 2 {
		t.Fatalf("legacy type %v", udt)
	}
	if keyspaces := l.ok("ListKeyspaces", map[string]any{})["keyspaces"].([]any); len(keyspaces) != 1 {
		t.Fatalf("legacy keyspaces %v", keyspaces)
	}
	// Stored tags stay readable and removable although today's rules refuse the key.
	tableARN := "arn:aws:cassandra:us-east-1:000000000000:/keyspace/Legacy/table/orders"
	if tags := l.ok("ListTagsForResource", map[string]any{"resourceArn": tableARN})["tags"].([]any); len(tags) != 1 || tags[0].(map[string]any)["key"] != "k@x" {
		t.Fatalf("legacy tags %v", tags)
	}
	expect(t, l.call("TagResource", map[string]any{"resourceArn": tableARN, "tags": ksTags("k@x", "new")}), 400, "ValidationException")
	expect(t, l.call("UntagResource", map[string]any{"resourceArn": tableARN, "tags": ksTags("k@x", "old value")}), 200, "")
	// The tags of a type are no longer reachable: a type has no ARN.
	expect(t, l.call("ListTagsForResource", map[string]any{"resourceArn": "arn:aws:cassandra:us-east-1:000000000000:/keyspace/Legacy/type/address"}), 400, "ValidationException")

	// A reference that never resolved is reported when the schema next changes,
	// not silently accepted; settings still update.
	before := l.state()
	add := l.call("UpdateTable", map[string]any{"keyspaceName": "Legacy", "tableName": "orders", "addColumns": []any{ksColumn("qty", "int")}})
	expect(t, add, 400, "ValidationException")
	if !strings.Contains(add.raw, "ghost") || l.state() != before {
		t.Fatalf("legacy reference: %s", add.raw)
	}
	expect(t, l.call("UpdateTable", map[string]any{"keyspaceName": "Legacy", "tableName": "orders", "defaultTimeToLive": 60}), 200, "")
	expect(t, l.udt("Legacy", "ghost", ksColumn("f", "int")), 200, "")
	expect(t, l.call("UpdateTable", map[string]any{"keyspaceName": "Legacy", "tableName": "orders", "addColumns": []any{ksColumn("qty", "int")}}), 200, "")
	// The legacy type is usable by new types and protected while in use.
	expect(t, l.udt("Legacy", "person", ksColumn("home", "frozen<address>")), 200, "")
	expect(t, l.call("DeleteType", map[string]any{"keyspaceName": "Legacy", "typeName": "address"}), 400, "ConflictException")
	expect(t, l.call("DeleteKeyspace", map[string]any{"keyspaceName": "Legacy"}), 200, "")
	if l.state() != "" {
		t.Fatalf("deleting the keyspace left rows: %s", l.state())
	}
}

// Earlier versions changed the capacity mode without recording when, so a
// table they changed from PROVISIONED to PAY_PER_REQUEST reports its creation
// time, as docs/aws-keyspaces.md says.
func TestKeyspacesEarlierCapacityChangeReportsTheCreationTime(t *testing.T) {
	l := newKsLab(t)
	ksLegacyRows(t, l.db)
	inject(t, l.db, `UPDATE aws_catalog_resources SET document=json_set(document,'$.capacitySpecification',json('{"throughputMode":"PAY_PER_REQUEST"}')), generation=generation+1 WHERE kind='table'`)
	l.restart()
	table := l.ok("GetTable", map[string]any{"keyspaceName": "Legacy", "tableName": "orders"})
	capacity := table["capacitySpecification"].(map[string]any)
	if capacity["throughputMode"] != "PAY_PER_REQUEST" || capacity["lastUpdateToPayPerRequestTimestamp"] != table["creationTimestamp"] || table["creationTimestamp"] != json.Number("1793966400") {
		t.Fatalf("legacy on-demand table %v", table)
	}
}

func TestKeyspacesDamagedRowsAreReportedNotServed(t *testing.T) {
	l := newKsLab(t)
	l.shop()
	inject(t, l.db, `UPDATE aws_catalog_resources SET document='{"keyspaceName":"shop","status":"ACTIVE"}' WHERE kind='table'`)
	before := l.state()
	r := l.call("UpdateTable", map[string]any{"keyspaceName": "shop", "tableName": "orders", "addColumns": []any{ksColumn("qty", "int")}})
	if r.status != 500 || l.state() != before {
		t.Fatalf("a table without a schema: %d %s", r.status, r.raw)
	}
	expect(t, l.call("GetTable", map[string]any{"keyspaceName": "shop", "tableName": "orders"}), 200, "")
	expect(t, l.table("shop", "fine", ksColumn("n", "int")), 200, "")
	// Types that name each other cannot be created; if rows say so anyway, the
	// depth walk ends and the request is refused.
	for i, pair := range [][2]string{{"a", "b"}, {"b", "a"}} {
		inject(t, l.db, fmt.Sprintf(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('keyspaces','us-east-1','type','shop','%[1]s','%[1]s','arn:aws:cassandra:us-east-1:000000000000:/keyspace/shop/type/%[1]s','{"fieldDefinitions":[{"name":"f","type":"frozen<%[2]s>"}],"keyspaceName":"shop","status":"ACTIVE"}','{}',%d,1)`, pair[0], pair[1], 100+i))
	}
	expect(t, l.udt("shop", "c", ksColumn("f", "frozen<a>")), 400, "ServiceQuotaExceededException")
	got := l.ok("GetType", map[string]any{"keyspaceName": "shop", "typeName": "a"})
	if !slices.Equal(ksNames(got["directParentTypes"]), []string{"b"}) {
		t.Fatalf("cyclic type %v", got)
	}
}

func TestKeyspacesUnboundAndUnknownOperations(t *testing.T) {
	l := newKsLab(t)
	l.shop()
	before := l.state()
	for op, input := range map[string]map[string]any{
		"UpdateKeyspace":              {"keyspaceName": "shop", "replicationSpecification": map[string]any{"replicationStrategy": "MULTI_REGION", "regionList": []any{"us-east-1", "us-west-2"}}},
		"RestoreTable":                {"sourceKeyspaceName": "shop", "sourceTableName": "orders", "targetKeyspaceName": "shop", "targetTableName": "copy"},
		"GetTableAutoScalingSettings": {"keyspaceName": "shop", "tableName": "orders"},
	} {
		expect(t, l.call(op, input), 501, "UnknownOperationException")
	}
	// The pinned model has no CQL statement operation; an unknown name is not 501.
	for _, op := range []string{"ExecuteStatement", "BatchExecuteStatement", "AlterType"} {
		if r := l.call(op, map[string]any{}); r.status != 400 {
			t.Fatalf("%s: %d %s", op, r.status, r.raw)
		}
	}
	if l.state() != before || len(l.calls) != 2 {
		t.Fatalf("an unbound operation authorized or wrote: %v", l.calls)
	}
}

func TestKeyspacesConcurrentWritesNeverFailInternally(t *testing.T) {
	l := newKsLab(t)
	l.shop()
	expect(t, l.udt("shop", "address", ksColumn("street", "text")), 200, "")
	const workers = 24
	run := func(request func(i int) reply) (int, []reply) {
		replies := make([]reply, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				replies[i] = request(i)
			}()
		}
		wg.Wait()
		succeeded := 0
		for _, r := range replies {
			switch {
			case r.status == 200:
				succeeded++
			case r.status != 400 || r.code() != "ConflictException" && r.code() != "ValidationException" && r.code() != "ServiceQuotaExceededException" && r.code() != "ResourceNotFoundException":
				t.Fatalf("concurrent request: %d %s", r.status, r.raw)
			}
		}
		return succeeded, replies
	}
	added, _ := run(func(i int) reply {
		return l.call("UpdateTable", map[string]any{"keyspaceName": "shop", "tableName": "orders", "addColumns": []any{ksColumn(fmt.Sprintf("c%d", i), "frozen<address>")}})
	})
	columns := l.ok("GetTable", map[string]any{"keyspaceName": "shop", "tableName": "orders"})["schemaDefinition"].(map[string]any)["allColumns"].([]any)
	if added == 0 || len(columns) != 2+added {
		t.Fatalf("%d updates succeeded but the table has %d columns", added, len(columns))
	}
	same, _ := run(func(int) reply {
		return l.call("UpdateTable", map[string]any{"keyspaceName": "shop", "tableName": "orders", "addColumns": []any{ksColumn("once", "int")}})
	})
	if same != 1 {
		t.Fatalf("the same column was added %d times", same)
	}
	tagged, _ := run(func(i int) reply {
		return l.call("TagResource", map[string]any{"resourceArn": ksOrders, "tags": ksTags(fmt.Sprintf("k%d", i), "v")})
	})
	if tags := l.ok("ListTagsForResource", map[string]any{"resourceArn": ksOrders})["tags"].([]any); len(tags) != tagged {
		t.Fatalf("%d tag requests succeeded but %d tags are stored", tagged, len(tags))
	}
	removed, _ := run(func(int) reply {
		return l.call("UntagResource", map[string]any{"resourceArn": ksOrders, "tags": ksTags("k0", "v")})
	})
	if removed > 1 {
		t.Fatalf("one tag was removed %d times", removed)
	}
	// A type and the table that uses it: either the table exists and the
	// deletion was refused, or the type is gone and the table was refused.
	for round := range 8 {
		name := fmt.Sprintf("t%d", round)
		expect(t, l.udt("shop", name, ksColumn("f", "int")), 200, "")
		_, replies := run(func(i int) reply {
			if i%2 == 0 {
				return l.table("shop", fmt.Sprintf("%s_%d", name, i), ksColumn("c", "frozen<"+name+">"))
			}
			return l.call("DeleteType", map[string]any{"keyspaceName": "shop", "typeName": name})
		})
		tables, deleted := 0, 0
		for i, r := range replies {
			if r.status == 200 && i%2 == 0 {
				tables++
			} else if r.status == 200 {
				deleted++
			}
		}
		if deleted > 1 || deleted == 1 && tables > 0 {
			t.Fatalf("round %d: %d tables use a type that was deleted %d times", round, tables, deleted)
		}
	}
}

// A row replaced between the authorization and the write is not the row the
// caller was authorized for: the write fails and the new row is untouched.
func TestKeyspacesWritesRefuseARowReplacedAfterAuthorization(t *testing.T) {
	for op, input := range map[string]map[string]any{
		"UntagResource": {"resourceArn": ksOrders, "tags": ksTags("stage", "dev")},
		"TagResource":   {"resourceArn": ksOrders, "tags": ksTags("k", "v")},
		"DeleteTable":   {"keyspaceName": "shop", "tableName": "orders"},
	} {
		l := newKsLab(t)
		l.shop()
		expect(t, l.call("TagResource", map[string]any{"resourceArn": ksOrders, "tags": ksTags("stage", "dev")}), 200, "")
		swapped := false
		l.hook = func(action, _ string) {
			if swapped || action == "cassandra:Alter" && op == "TagResource" {
				return
			}
			swapped = true
			inject(t, l.db, `UPDATE aws_catalog_resources SET seq=seq+100, generation=1, tags='{"stage":"dev","new":"row"}' WHERE kind='table'`)
		}
		r := l.call(op, input)
		l.hook = nil
		if op == "UntagResource" {
			// UntagResource reads the row after its authorizations.
			expect(t, r, 200, "")
			continue
		}
		expect(t, r, 400, "ConflictException")
		if tags := l.ok("ListTagsForResource", map[string]any{"resourceArn": ksOrders})["tags"].([]any); len(tags) != 2 {
			t.Fatalf("%s wrote to the replaced row: %v", op, tags)
		}
	}
}

func TestKeyspacesWritesAreAtomicUnderStorageFaults(t *testing.T) {
	inputs := map[string]map[string]any{
		"UpdateTable add columns": {"keyspaceName": "shop", "tableName": "orders", "addColumns": []any{ksColumn("ship_to", "frozen<address>")}},
		"UpdateTable setting":     {"keyspaceName": "shop", "tableName": "orders", "capacitySpecification": map[string]any{"throughputMode": "PROVISIONED", "readCapacityUnits": int64(1), "writeCapacityUnits": int64(1)}},
		"UntagResource":           {"resourceArn": ksOrders, "tags": ksTags("stage", "dev")},
		"TagResource":             {"resourceArn": ksOrders, "tags": ksTags("k", "v")},
		"CreateTable":             {"keyspaceName": "shop", "tableName": "fresh", "schemaDefinition": ksSchema(ksColumn("ship_to", "frozen<address>")), "tags": ksTags("k", "v")},
		"CreateType":              {"keyspaceName": "shop", "typeName": "person", "fieldDefinitions": []any{ksColumn("home", "frozen<address>")}},
		"DeleteType":              {"keyspaceName": "shop", "typeName": "unused"},
		"DeleteKeyspace":          {"keyspaceName": "shop"},
		// A read that cannot reach the store fails; it never answers "not found".
		"read GetTable":            {"keyspaceName": "shop", "tableName": "orders"},
		"read GetType":             {"keyspaceName": "shop", "typeName": "address"},
		"read ListTagsForResource": {"resourceArn": ksOrders},
	}
	for name, input := range inputs {
		fields := strings.Fields(name)
		op := fields[0]
		if op == "read" {
			op = fields[1]
		}
		setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
			now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
			e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
				Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}, []*Service{keyspaces})
			if err != nil {
				t.Fatal(err)
			}
			call := func(op string, input map[string]any) error {
				data, _ := json.Marshal(input)
				req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
				req.Header.Set("X-Amz-Target", "KeyspacesService."+op)
				req.Header.Set("Content-Type", "application/x-amz-json-1.0")
				sign(req, "cassandra", "us-east-1")
				rec := httptest.NewRecorder()
				e.ServeHTTP(rec, req)
				if rec.Code == 200 {
					return nil
				}
				if strings.Contains(rec.Body.String(), "NotFound") {
					t.Fatalf("a storage fault was answered as %s", rec.Body.String())
				}
				return errors.New(rec.Body.String())
			}
			for _, seed := range []struct {
				op    string
				input map[string]any
			}{
				{"CreateKeyspace", map[string]any{"keyspaceName": "shop"}},
				{"CreateType", map[string]any{"keyspaceName": "shop", "typeName": "address", "fieldDefinitions": []any{ksColumn("street", "text")}}},
				{"CreateType", map[string]any{"keyspaceName": "shop", "typeName": "unused", "fieldDefinitions": []any{ksColumn("f", "int")}}},
				{"CreateTable", map[string]any{"keyspaceName": "shop", "tableName": "orders", "schemaDefinition": ksSchema(), "tags": ksTags("stage", "dev")}},
			} {
				if err := call(seed.op, seed.input); err != nil {
					t.Fatal(err)
				}
			}
			return func(context.Context) error { return call(op, input) }
		}
		t.Run(name, func(t *testing.T) {
			mode := faultAtomic
			if strings.HasPrefix(name, "read ") {
				mode = faultReported
			}
			sweepFaultsMode(t, mode, setup)
		})
	}
}

func TestKeyspacesServedReferenceMatchesTheWire(t *testing.T) {
	l := newKsLab(t)
	b := l.engine.bindings[0]
	doc := b.openAPI()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"403"`) || !strings.Contains(string(raw), "AccessDeniedException") {
		t.Fatal("the served reference must document AccessDeniedException as HTTP 400, as the wire answers")
	}
	l.deny["cassandra:Select"] = "explicitDeny"
	expect(t, l.call("ListKeyspaces", map[string]any{}), 400, "AccessDeniedException")
	if got := b.status("AccessDeniedException", "denied"); got != 400 {
		t.Fatalf("AccessDeniedException status %d", got)
	}
}

// A UDT may be called by a collection keyword; the name is resolved wherever
// it is not followed by "<", so it is checked, reported and protected.
func TestKeyspacesTypesNamedLikeCollectionsResolve(t *testing.T) {
	l := newKsLab(t)
	l.ok("CreateKeyspace", map[string]any{"keyspaceName": "shop"})
	before := l.state()
	for _, word := range []string{"list", "set", "map", "tuple", "frozen"} {
		expect(t, l.table("shop", "t", ksColumn("c", word)), 400, "ValidationException")
		expect(t, l.table("shop", "t", ksColumn("c", "frozen<"+word+">")), 400, "ValidationException")
		expect(t, l.table("shop", "t", ksColumn("c", "list<frozen < "+word+" >>")), 400, "ValidationException")
		expect(t, l.udt("shop", "u", ksColumn("f", "frozen<"+word+">")), 400, "ValidationException")
	}
	if l.state() != before {
		t.Fatal("a reference to a missing type was stored")
	}
	for _, word := range []string{"list", "set", "map", "tuple", "frozen"} {
		expect(t, l.udt("shop", word, ksColumn("f", "int")), 200, "")
	}
	expect(t, l.table("shop", "t", ksColumn("a", "map"), ksColumn("b", "frozen<list>"), ksColumn("c", "map<text, frozen<set>>")), 200, "")
	expect(t, l.udt("shop", "u", ksColumn("f", "frozen<tuple>")), 200, "")
	expect(t, l.call("UpdateTable", map[string]any{"keyspaceName": "shop", "tableName": "t", "addColumns": []any{ksColumn("d", "frozen<frozen>")}}), 200, "")
	for name, want := range map[string][2][]string{
		"map": {{"t"}, {}}, "list": {{"t"}, {}}, "set": {{"t"}, {}}, "tuple": {{}, {"u"}}, "frozen": {{"t"}, {}},
	} {
		got := l.ok("GetType", map[string]any{"keyspaceName": "shop", "typeName": name})
		if tables, parents := ksNames(got["directReferringTables"]), ksNames(got["directParentTypes"]); !slices.Equal(tables, want[0]) || !slices.Equal(parents, want[1]) {
			t.Fatalf("%s is used by tables %v and types %v", name, tables, parents)
		}
		expect(t, l.call("DeleteType", map[string]any{"keyspaceName": "shop", "typeName": name}), 400, "ConflictException")
	}
	l.ok("DeleteTable", map[string]any{"keyspaceName": "shop", "tableName": "t"})
	l.ok("DeleteType", map[string]any{"keyspaceName": "shop", "typeName": "u"})
	for _, word := range []string{"list", "set", "map", "tuple", "frozen"} {
		l.ok("DeleteType", map[string]any{"keyspaceName": "shop", "typeName": word})
	}
}

// Eight levels of ten types, each naming the ten below, stay inside every
// documented quota; each creation visits every type once, so the ninth level
// is refused with the quota error at once instead of walking every path.
func TestKeyspacesNestingDepthIsComputedOncePerType(t *testing.T) {
	l := newKsLab(t)
	l.ok("CreateKeyspace", map[string]any{"keyspaceName": "shop"})
	below := []map[string]any{}
	for level := 1; level <= 8; level++ {
		fields := below
		if level == 1 {
			fields = []map[string]any{ksColumn("f", "int")}
		}
		next := []map[string]any{}
		for i := range 10 {
			name := fmt.Sprintf("l%dt%d", level, i)
			start := time.Now()
			expect(t, l.udt("shop", name, fields...), 200, "")
			if elapsed := time.Since(start); elapsed > 3*time.Second {
				t.Fatalf("creating %s took %s", name, elapsed)
			}
			next = append(next, ksColumn("f"+name, "frozen<"+name+">"))
		}
		below = next
	}
	start := time.Now()
	expect(t, l.udt("shop", "level9", below...), 400, "ServiceQuotaExceededException")
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("the refused ninth level took %s", elapsed)
	}
	start = time.Now()
	expect(t, l.table("shop", "wide", below...), 200, "")
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("the table took %s", elapsed)
	}
}

// Types stored by the previous release may name themselves or each other.
// Each creation over them finishes, a cycle counts as over the nesting quota,
// and a type that only names itself can still be deleted.
func TestKeyspacesLegacyTypeCycles(t *testing.T) {
	l := newKsLab(t)
	l.ok("CreateKeyspace", map[string]any{"keyspaceName": "old"})
	ks := "arn:aws:cassandra:us-east-1:000000000000:/keyspace/old/"
	insert := "INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('keyspaces','us-east-1','type','old',"
	udt := func(name, field string, seq int) string {
		return fmt.Sprintf(`%s'%s','%s','%stype/%s','{"fieldDefinitions":[{"name":"f","type":"%s"}],"keyspaceName":"old","typeName":"%s","status":"ACTIVE"}','{}',%d,1)`, insert, name, name, ks, name, field, name, seq)
	}
	statements := []string{udt("me", "frozen<me>", 10), udt("a", "frozen<b>", 11), udt("b", "frozen<a>", 12)}
	for i := range 19 {
		statements = append(statements, udt(fmt.Sprintf("x%d", i), "int", 13+i))
	}
	inject(t, l.db, append(statements, `UPDATE aws_catalog_sequence SET next=40 WHERE id=1`)...)
	l.restart()
	start := time.Now()
	expect(t, l.udt("old", "over", ksColumn("f", "frozen<a>")), 400, "ServiceQuotaExceededException")
	expect(t, l.udt("old", "selfish", ksColumn("f", "frozen<me>")), 400, "ServiceQuotaExceededException")
	expect(t, l.udt("old", "fine", ksColumn("f", "frozen<x0>")), 200, "")
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("creations over a cycle took %s", elapsed)
	}
	got := l.ok("GetType", map[string]any{"keyspaceName": "old", "typeName": "me"})
	if !slices.Equal(ksNames(got["directParentTypes"]), []string{"me"}) {
		t.Fatalf("me %v", got)
	}
	l.ok("DeleteType", map[string]any{"keyspaceName": "old", "typeName": "me"})
	expect(t, l.call("DeleteType", map[string]any{"keyspaceName": "old", "typeName": "a"}), 400, "ConflictException")
	l.ok("DeleteKeyspace", map[string]any{"keyspaceName": "old"})
}

// An earlier release could store a type that names a type which was never
// created. Creating that type later counts the stored row: it may not close a
// cycle, make the stored chain deeper than 8 levels, or give the new type more
// than 10 direct parents.
func TestKeyspacesCreateTypeCountsStoredTypesThatAlreadyNameIt(t *testing.T) {
	l := newKsLab(t)
	l.ok("CreateKeyspace", map[string]any{"keyspaceName": "old"})
	ks := "arn:aws:cassandra:us-east-1:000000000000:/keyspace/old/"
	insert := "INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('keyspaces','us-east-1','type','old',"
	udt := func(name, field string, seq int) string {
		return fmt.Sprintf(`%s'%s','%s','%stype/%s','{"fieldDefinitions":[{"name":"f","type":"%s"}],"keyspaceName":"old","typeName":"%s","status":"ACTIVE"}','{}',%d,1)`, insert, name, name, ks, name, field, name, seq)
	}
	// p names the missing q; c1 to c8 are a chain whose last type names the
	// missing deep; eleven types name the missing popular, ten the missing ten.
	statements := []string{udt("p", "frozen<q>", 10)}
	for i := 1; i <= 8; i++ {
		next := fmt.Sprintf("frozen<c%d>", i+1)
		if i == 8 {
			next = "frozen<deep>"
		}
		statements = append(statements, udt(fmt.Sprintf("c%d", i), next, 10+i))
	}
	for i := range 11 {
		statements = append(statements, udt(fmt.Sprintf("fan%d", i), "frozen<popular>", 20+i))
	}
	for i := range 10 {
		statements = append(statements, udt(fmt.Sprintf("ten%d", i), "frozen<ten>", 40+i))
	}
	inject(t, l.db, append(statements, `UPDATE aws_catalog_sequence SET next=60 WHERE id=1`)...)
	l.restart()
	before := l.state()
	// q naming p would close the cycle p -> q -> p.
	expect(t, l.udt("old", "q", ksColumn("f", "frozen<p>")), 400, "ServiceQuotaExceededException")
	// deep would be the ninth level under c1.
	expect(t, l.udt("old", "deep", ksColumn("f", "int")), 400, "ServiceQuotaExceededException")
	// popular would have eleven direct parents.
	expect(t, l.udt("old", "popular", ksColumn("f", "int")), 400, "ServiceQuotaExceededException")
	if l.state() != before {
		t.Fatal("a refused type was stored")
	}
	// Within the limits the stored rows simply resolve.
	expect(t, l.udt("old", "q", ksColumn("f", "int")), 200, "")
	expect(t, l.udt("old", "ten", ksColumn("f", "int")), 200, "")
	got := l.ok("GetType", map[string]any{"keyspaceName": "old", "typeName": "q"})
	if !slices.Equal(ksNames(got["directParentTypes"]), []string{"p"}) {
		t.Fatalf("q %v", got)
	}
	expect(t, l.call("DeleteType", map[string]any{"keyspaceName": "old", "typeName": "q"}), 400, "ConflictException")
	l.ok("DeleteType", map[string]any{"keyspaceName": "old", "typeName": "p"})
	l.ok("DeleteType", map[string]any{"keyspaceName": "old", "typeName": "q"})
}

// The type check accepts white space around the words of a CQL type, as CQL
// does: tabs and line breaks separate words like spaces, and a collection
// keyword may be followed by white space before "<". The references a column
// or field makes are read the same way.
func TestKeyspacesTypeReferencesReadWhiteSpaceLikeTheTypeCheck(t *testing.T) {
	l := newKsLab(t)
	l.ok("CreateKeyspace", map[string]any{"keyspaceName": "ws"})
	expect(t, l.udt("ws", "a", ksColumn("f", "int")), 200, "")
	kinds := []string{"frozen <a>", "map <text, frozen <a>>", "frozen<\ta>", "list<frozen<\na>>", "frozen<a\r>", "set\t<frozen<a>>"}
	for i, kind := range kinds {
		expect(t, l.table("ws", fmt.Sprintf("t%d", i), ksColumn("c", kind)), 200, "")
	}
	expect(t, l.udt("ws", "b", ksColumn("f", "frozen <\ta>")), 200, "")
	got := l.ok("GetType", map[string]any{"keyspaceName": "ws", "typeName": "a"})
	if tables := ksNames(got["directReferringTables"]); len(tables) != len(kinds) || !slices.Equal(ksNames(got["directParentTypes"]), []string{"b"}) {
		t.Fatalf("a %v", got)
	}
	expect(t, l.call("DeleteType", map[string]any{"keyspaceName": "ws", "typeName": "a"}), 400, "ConflictException")
}

// Column and field names are refused when empty or carrying a control
// character, before anything is stored.
func TestKeyspacesColumnAndFieldNamesRefuseControlCharacters(t *testing.T) {
	l := newKsLab(t)
	l.shop()
	before := l.state()
	for _, name := range []string{"", "a\x00b", "tab\there", "line\n"} {
		expect(t, l.table("shop", "t", ksColumn(name, "int")), 400, "ValidationException")
		expect(t, l.call("UpdateTable", map[string]any{"keyspaceName": "shop", "tableName": "orders", "addColumns": []any{ksColumn(name, "int")}}), 400, "ValidationException")
		if name != "" {
			expect(t, l.udt("shop", "u", ksColumn(name, "int")), 400, "ValidationException")
		}
	}
	if l.state() != before {
		t.Fatal("a refused name was stored")
	}
	expect(t, l.table("shop", "t", ksColumn("Ünïcode name", "int")), 200, "")
	expect(t, l.udt("shop", "u", ksColumn("Ünïcode field", "int")), 200, "")
}

// GetTable reports the members of the get-table example in "Create a table in
// Amazon Keyspaces" for a table created without them, and keeps what was set.
func TestKeyspacesGetTableReportsDocumentedDefaults(t *testing.T) {
	l := newKsLab(t)
	l.shop()
	got := l.ok("GetTable", map[string]any{"keyspaceName": "shop", "tableName": "orders"})
	capacity := got["capacitySpecification"].(map[string]any)
	if capacity["lastUpdateToPayPerRequestTimestamp"] != got["creationTimestamp"] || got["creationTimestamp"] != json.Number("1793966400.123") {
		t.Fatalf("capacity %v created %v", capacity, got["creationTimestamp"])
	}
	if got["defaultTimeToLive"] != json.Number("0") || got["comment"].(map[string]any)["message"] != "" {
		t.Fatalf("defaults %v", got)
	}
	if static, ok := got["schemaDefinition"].(map[string]any)["staticColumns"].([]any); !ok || len(static) != 0 {
		t.Fatalf("static columns %v", got["schemaDefinition"])
	}
	stored := l.state()
	if strings.Contains(stored, "lastUpdateToPayPerRequestTimestamp") || strings.Contains(stored, "comment") {
		t.Fatalf("defaults were stored: %s", stored)
	}
	l.ok("CreateTable", map[string]any{"keyspaceName": "shop", "tableName": "set", "schemaDefinition": ksSchema(), "comment": map[string]any{"message": "hi"}, "defaultTimeToLive": 60,
		"capacitySpecification": map[string]any{"throughputMode": "PROVISIONED", "readCapacityUnits": 1, "writeCapacityUnits": 1}})
	got = l.ok("GetTable", map[string]any{"keyspaceName": "shop", "tableName": "set"})
	if got["defaultTimeToLive"] != json.Number("60") || got["comment"].(map[string]any)["message"] != "hi" {
		t.Fatalf("set members %v", got)
	}
	if _, ok := got["capacitySpecification"].(map[string]any)["lastUpdateToPayPerRequestTimestamp"]; ok {
		t.Fatalf("a provisioned table reports a change to on-demand: %v", got)
	}
}
