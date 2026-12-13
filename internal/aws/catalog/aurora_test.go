package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const (
	auroraTestSecret = "arn:aws:secretsmanager:us-east-1:000000000000:secret:app-db-AbCdEf"
	auroraTestARN    = "arn:aws:rds:us-east-1:000000000000:cluster:"
)

// auroraHarness binds rds and rds-data with a fake Secrets Manager.
func auroraHarness(t *testing.T) (*harness, map[string]string) {
	t.Helper()
	h := newHarness(t, rds, rdsData)
	h.now = h.now.Add(123 * time.Millisecond)
	secrets := map[string]string{}
	var mu sync.Mutex
	h.engine.cfg.AuroraSecret = func(_ context.Context, tx *sql.Tx, region, arn string) (string, bool, error) {
		if tx == nil {
			return "", false, fmt.Errorf("no transaction")
		}
		mu.Lock()
		defer mu.Unlock()
		value, ok := secrets[region+" "+arn]
		return value, ok, nil
	}
	secrets["us-east-1 "+auroraTestSecret] = `{"username":"admin","password":"` + strings.Repeat("x", 12) + `"}`
	return h, secrets
}

func (h *harness) queryIn(region, action string, pairs ...string) queryReply {
	h.t.Helper()
	form := url.Values{"Action": {action}, "Version": {"2014-10-31"}}
	for i := 0; i+1 < len(pairs); i += 2 {
		form.Add(pairs[i], pairs[i+1])
	}
	req := httptest.NewRequest("POST", "/", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	sign(req, "rds", region)
	return h.send(req)
}

func (h *harness) dataIn(region string, input map[string]any) reply {
	h.t.Helper()
	body, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/Execute", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	sign(req, "rds-data", region)
	return h.do(req)
}

func (h *harness) sql(cluster, statement string, extra ...any) reply {
	h.t.Helper()
	input := map[string]any{"resourceArn": auroraTestARN + cluster, "secretArn": auroraTestSecret, "sql": statement}
	for i := 0; i+1 < len(extra); i += 2 {
		input[extra[i].(string)] = extra[i+1]
	}
	return h.dataIn("us-east-1", input)
}

// auroraReady creates an available Aurora PostgreSQL cluster with the Data
// API enabled and one available writer.
func (h *harness) auroraReady(name string) {
	h.t.Helper()
	h.query("CreateDBCluster", "DBClusterIdentifier", name, "Engine", "aurora-postgresql", "EngineVersion", "16.4",
		"MasterUsername", "admin", "EnableHttpEndpoint", "true", "DatabaseName", "app").result(h.t, "CreateDBCluster")
	h.query("CreateDBInstance", "DBInstanceIdentifier", name+"-writer", "DBClusterIdentifier", name, "Engine", "aurora-postgresql",
		"DBInstanceClass", "db.r6g.large").result(h.t, "CreateDBInstance")
	h.now = h.now.Add(auroraTransition)
}

func clusterNode(t *testing.T, h *harness, name string) *xnode {
	t.Helper()
	return h.query("DescribeDBClusters", "DBClusterIdentifier", name).result(t, "DescribeDBClusters").get("DBClusters", "DBCluster")
}

func TestAuroraClusterInstanceAndSnapshotLifecycle(t *testing.T) {
	h, _ := auroraHarness(t)
	created := h.query("CreateDBCluster", "DBClusterIdentifier", "Orders", "Engine", "aurora-mysql", "MasterUsername", "admin")
	cluster := created.result(t, "CreateDBCluster").get("DBCluster")
	if nodeText(cluster, "Status") != "creating" || nodeText(cluster, "EngineMode") != "provisioned" || nodeText(cluster, "HttpEndpointEnabled") != "false" {
		t.Fatalf("created cluster %s", created.raw)
	}
	expectQuery(t, h.query("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "early", "DBClusterIdentifier", "orders"), 400, "InvalidDBClusterStateFault")
	// Instances need a tracked Aurora cluster of the same engine.
	expectQuery(t, h.query("CreateDBInstance", "DBInstanceIdentifier", "lonely", "Engine", "aurora-mysql", "DBInstanceClass", "db.r6g.large"), 400, "InvalidParameterValue")
	expectQuery(t, h.query("CreateDBInstance", "DBInstanceIdentifier", "lost", "Engine", "aurora-mysql", "DBInstanceClass", "db.r6g.large", "DBClusterIdentifier", "missing"), 404, "DBClusterNotFoundFault")
	expectQuery(t, h.query("CreateDBInstance", "DBInstanceIdentifier", "other", "Engine", "aurora-postgresql", "DBInstanceClass", "db.r6g.large", "DBClusterIdentifier", "orders"), 400, "InvalidParameterValue")
	expectQuery(t, h.query("CreateDBInstance", "DBInstanceIdentifier", "plain", "Engine", "mysql", "DBInstanceClass", "db.r6g.large", "DBClusterIdentifier", "orders"), 400, "InvalidParameterValue")
	h.query("CreateDBInstance", "DBInstanceIdentifier", "orders-1", "Engine", "aurora-mysql", "DBInstanceClass", "db.r6g.large", "DBClusterIdentifier", "orders").result(t, "CreateDBInstance")
	h.now = h.now.Add(time.Second)
	h.query("CreateDBInstance", "DBInstanceIdentifier", "orders-2", "Engine", "aurora-mysql", "DBInstanceClass", "db.r6g.large", "DBClusterIdentifier", "orders", "PromotionTier", "3").result(t, "CreateDBInstance")
	expectQuery(t, h.query("ModifyDBInstance", "DBInstanceIdentifier", "orders-1", "DBInstanceClass", "db.r6g.xlarge"), 400, "InvalidDBInstanceState")
	expectQuery(t, h.query("ModifyDBCluster", "DBClusterIdentifier", "orders", "BackupRetentionPeriod", "5"), 400, "InvalidDBClusterStateFault")
	h.now = h.now.Add(auroraTransition - time.Second - time.Millisecond)
	if nodeText(clusterNode(t, h, "orders"), "Status") != "creating" {
		t.Fatal("cluster must stay creating for the whole transition")
	}
	h.now = h.now.Add(time.Millisecond)
	cluster = clusterNode(t, h, "orders")
	members := cluster.get("DBClusterMembers").all("DBClusterMember")
	if nodeText(cluster, "Status") != "available" || len(members) != 2 || nodeText(members[0], "DBInstanceIdentifier") != "orders-1" ||
		nodeText(members[0], "IsClusterWriter") != "true" || nodeText(members[1], "IsClusterWriter") != "false" || nodeText(members[1], "PromotionTier") != "3" {
		t.Fatalf("members %+v", cluster)
	}
	instances := h.query("DescribeDBInstances", "DBInstanceIdentifier", "orders-2").result(t, "DescribeDBInstances")
	if nodeText(instances.get("DBInstances", "DBInstance"), "DBInstanceStatus") != "creating" {
		t.Fatal("the second instance is still creating")
	}
	h.query("ModifyDBInstance", "DBInstanceIdentifier", "orders-1", "DBInstanceClass", "db.r6g.xlarge").result(t, "ModifyDBInstance")
	expectQuery(t, h.query("ModifyDBInstance", "DBInstanceIdentifier", "orders-1", "EngineVersion", "8.0.mysql_aurora.3.08.0"), 400, "InvalidParameterValue")
	h.query("ModifyDBCluster", "DBClusterIdentifier", "orders", "BackupRetentionPeriod", "5").result(t, "ModifyDBCluster")
	expectQuery(t, h.query("ModifyDBCluster", "DBClusterIdentifier", "orders", "EngineVersion", "8.0.mysql_aurora.3.08.0"), 400, "InvalidParameterValue")
	expectQuery(t, h.query("DeleteDBCluster", "DBClusterIdentifier", "orders", "SkipFinalSnapshot", "true"), 400, "InvalidDBClusterStateFault")

	snap := h.query("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "Orders-Snap", "DBClusterIdentifier", "ORDERS", "Tags.Tag.1.Key", "team", "Tags.Tag.1.Value", "a")
	node := snap.result(t, "CreateDBClusterSnapshot").get("DBClusterSnapshot")
	if nodeText(node, "DBClusterSnapshotIdentifier") != "orders-snap" || nodeText(node, "Status") != "creating" || nodeText(node, "PercentProgress") != "0" ||
		nodeText(node, "Engine") != "aurora-mysql" || nodeText(node, "MasterUsername") != "admin" || nodeText(node, "SnapshotType") != "manual" ||
		nodeText(node, "DBClusterSnapshotArn") != "arn:aws:rds:us-east-1:000000000000:cluster-snapshot:orders-snap" || nodeText(node, "TagList", "Tag", "Key") != "team" {
		t.Fatalf("snapshot %s", snap.raw)
	}
	if !strings.HasSuffix(nodeText(node, "SnapshotCreateTime"), ".123Z") {
		t.Fatalf("snapshot time keeps milliseconds: %s", nodeText(node, "SnapshotCreateTime"))
	}
	expectQuery(t, h.query("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "orders-snap", "DBClusterIdentifier", "orders"), 400, "DBClusterSnapshotAlreadyExistsFault")
	expectQuery(t, h.query("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "x", "DBClusterIdentifier", "missing"), 404, "DBClusterNotFoundFault")
	for _, bad := range []string{"1abc", "a--b", "a-", "a_b", strings.Repeat("a", 64)} {
		expectQuery(t, h.query("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", bad, "DBClusterIdentifier", "orders"), 400, "InvalidParameterValue")
	}
	expectQuery(t, h.query("DeleteDBClusterSnapshot", "DBClusterSnapshotIdentifier", "orders-snap"), 400, "InvalidDBClusterSnapshotStateFault")
	h.now = h.now.Add(auroraTransition)
	listed := h.query("DescribeDBClusterSnapshots", "DBClusterIdentifier", "orders").result(t, "DescribeDBClusterSnapshots").get("DBClusterSnapshots").all("DBClusterSnapshot")
	if len(listed) != 1 || nodeText(listed[0], "Status") != "available" || nodeText(listed[0], "PercentProgress") != "100" {
		t.Fatalf("snapshots %+v", listed)
	}
	for _, kind := range []string{"automated", "shared", "public"} {
		if got := h.query("DescribeDBClusterSnapshots", "SnapshotType", kind).result(t, "DescribeDBClusterSnapshots").get("DBClusterSnapshots").all("DBClusterSnapshot"); len(got) != 0 {
			t.Fatalf("%s lists %d snapshots", kind, len(got))
		}
	}
	if got := h.query("DescribeDBClusterSnapshots", "SnapshotType", "manual", "IncludeShared", "true").result(t, "DescribeDBClusterSnapshots").get("DBClusterSnapshots").all("DBClusterSnapshot"); len(got) != 1 {
		t.Fatal("manual lists the manual snapshot")
	}
	expectQuery(t, h.query("DescribeDBClusterSnapshots", "DBClusterIdentifier", "orders", "DBClusterSnapshotIdentifier", "orders-snap"), 400, "InvalidParameterValue")
	expectQuery(t, h.query("DescribeDBClusterSnapshots", "DbClusterResourceId", "cluster-x"), 400, "InvalidParameterValue")
	expectQuery(t, h.query("DescribeDBClusterSnapshots", "DBClusterSnapshotIdentifier", "nope"), 404, "DBClusterSnapshotNotFoundFault")

	h.query("DeleteDBInstance", "DBInstanceIdentifier", "orders-1", "SkipFinalSnapshot", "true").result(t, "DeleteDBInstance")
	h.query("DeleteDBInstance", "DBInstanceIdentifier", "orders-2", "SkipFinalSnapshot", "true").result(t, "DeleteDBInstance")
	h.query("DeleteDBCluster", "DBClusterIdentifier", "orders", "SkipFinalSnapshot", "true").result(t, "DeleteDBCluster")
	if got := h.query("DescribeDBClusterSnapshots", "DBClusterIdentifier", "orders").result(t, "DescribeDBClusterSnapshots").get("DBClusterSnapshots").all("DBClusterSnapshot"); len(got) != 1 {
		t.Fatal("a snapshot outlives its cluster")
	}
	h.query("DeleteDBClusterSnapshot", "DBClusterSnapshotIdentifier", "orders-snap").result(t, "DeleteDBClusterSnapshot")
	expectQuery(t, h.query("DeleteDBClusterSnapshot", "DBClusterSnapshotIdentifier", "orders-snap"), 404, "DBClusterSnapshotNotFoundFault")
}

func TestAuroraCreateValidatesMasterUserEngineModeAndDataAPIVersions(t *testing.T) {
	h, _ := auroraHarness(t)
	for _, c := range []struct {
		pairs []string
		ok    bool
	}{
		{[]string{"Engine", "aurora-postgresql"}, false},
		{[]string{"Engine", "aurora-postgresql", "MasterUsername", "1admin"}, false},
		{[]string{"Engine", "aurora-postgresql", "MasterUsername", "a_b"}, false},
		{[]string{"Engine", "aurora-postgresql", "MasterUsername", strings.Repeat("a", 17)}, false},
		{[]string{"Engine", "aurora-postgresql", "MasterUsername", strings.Repeat("a", 16)}, true},
		{[]string{"Engine", "aurora-postgresql", "MasterUsername", "admin", "EngineMode", "serverless"}, false},
		{[]string{"Engine", "aurora-postgresql", "MasterUsername", "admin", "EngineMode", "provisioned"}, true},
		{[]string{"Engine", "aurora-postgresql", "MasterUsername", "admin", "EnableHttpEndpoint", "true"}, true},
		{[]string{"Engine", "aurora-postgresql", "MasterUsername", "admin", "EnableHttpEndpoint", "true", "EngineVersion", "13.10"}, false},
		{[]string{"Engine", "aurora-postgresql", "MasterUsername", "admin", "EnableHttpEndpoint", "true", "EngineVersion", "13.11"}, true},
		{[]string{"Engine", "aurora-postgresql", "MasterUsername", "admin", "EnableHttpEndpoint", "true", "EngineVersion", "12.22"}, false},
		{[]string{"Engine", "aurora-postgresql", "MasterUsername", "admin", "EnableHttpEndpoint", "true", "EngineVersion", "18.3"}, true},
		{[]string{"Engine", "aurora-postgresql", "MasterUsername", "admin", "EnableHttpEndpoint", "true", "EngineVersion", "16"}, false},
		{[]string{"Engine", "aurora-postgresql", "MasterUsername", "admin", "EnableHttpEndpoint", "false", "EngineVersion", "12.22"}, true},
		{[]string{"Engine", "aurora-mysql", "MasterUsername", "admin", "EnableHttpEndpoint", "true", "EngineVersion", "8.0.mysql_aurora.3.06.0"}, false},
		{[]string{"Engine", "aurora-mysql", "MasterUsername", "admin", "EnableHttpEndpoint", "true", "EngineVersion", "8.0.mysql_aurora.3.07.1"}, true},
		{[]string{"Engine", "aurora-mysql", "MasterUsername", "admin", "EnableHttpEndpoint", "true", "EngineVersion", "5.7.mysql_aurora.2.12.0"}, false},
	} {
		name := fmt.Sprintf("c%d", time.Now().UnixNano()%1_000_000_000)
		r := h.query("CreateDBCluster", append([]string{"DBClusterIdentifier", name}, c.pairs...)...)
		if c.ok {
			r.result(t, "CreateDBCluster")
		} else {
			expectQuery(t, r, 400, "InvalidParameterValue")
		}
	}
	// ModifyDBCluster enables the Data API only on a supported version.
	h.query("CreateDBCluster", "DBClusterIdentifier", "legacy-pg", "Engine", "aurora-postgresql", "MasterUsername", "admin", "EngineVersion", "13.9").result(t, "CreateDBCluster")
	h.now = h.now.Add(auroraTransition)
	expectQuery(t, h.query("ModifyDBCluster", "DBClusterIdentifier", "legacy-pg", "EnableHttpEndpoint", "true"), 400, "InvalidParameterValue")
	h.query("ModifyDBCluster", "DBClusterIdentifier", "legacy-pg", "EnableHttpEndpoint", "false").result(t, "ModifyDBCluster")
}

func TestAuroraInstanceQuotaAndSnapshotQuotaAndPaging(t *testing.T) {
	h, _ := auroraHarness(t)
	h.auroraReady("big")
	for i := 1; i < auroraInstancesPerCluster; i++ {
		h.query("CreateDBInstance", "DBInstanceIdentifier", fmt.Sprintf("big-r%d", i), "DBClusterIdentifier", "big", "Engine", "aurora-postgresql", "DBInstanceClass", "db.r6g.large").result(t, "CreateDBInstance")
	}
	expectQuery(t, h.query("CreateDBInstance", "DBInstanceIdentifier", "big-r99", "DBClusterIdentifier", "big", "Engine", "aurora-postgresql", "DBInstanceClass", "db.r6g.large"), 400, "InstanceQuotaExceeded")
	for i := 0; i < auroraSnapshotLimit; i++ {
		h.query("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", fmt.Sprintf("s%03d", i), "DBClusterIdentifier", "big").result(t, "CreateDBClusterSnapshot")
	}
	expectQuery(t, h.query("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "s-over", "DBClusterIdentifier", "big"), 400, "SnapshotQuotaExceeded")
	seen, marker := 0, ""
	for page := 0; ; page++ {
		pairs := []string{"MaxRecords", "40"}
		if marker != "" {
			pairs = append(pairs, "Marker", marker)
		}
		result := h.query("DescribeDBClusterSnapshots", pairs...).result(t, "DescribeDBClusterSnapshots")
		seen += len(result.get("DBClusterSnapshots").all("DBClusterSnapshot"))
		marker = nodeText(result, "Marker")
		if marker == "" {
			if page != 2 {
				t.Fatalf("100 snapshots in pages of 40 need three pages, got %d", page+1)
			}
			break
		}
	}
	if seen != auroraSnapshotLimit {
		t.Fatalf("paged %d snapshots", seen)
	}
}

func TestAuroraDataAPIRunsTheLocalSQLSubset(t *testing.T) {
	h, _ := auroraHarness(t)
	h.auroraReady("shop")
	expect(t, h.sql("shop", "CREATE TABLE Items (id BIGINT PRIMARY KEY, name VARCHAR(8) NOT NULL, note TEXT, active BOOLEAN)"), 200, "")
	inserted := h.sql("shop", "insert into items (id, name, note, active) values (1, 'apple', 'it''s red', true), (2, 'pear', NULL, false), (:id, :name, :note, :active);",
		"parameters", []any{
			map[string]any{"name": "id", "value": map[string]any{"longValue": -9223372036854775808}},
			map[string]any{"name": "NAME", "value": map[string]any{"stringValue": "fig"}},
			map[string]any{"name": "note", "value": map[string]any{"isNull": true}},
			map[string]any{"name": "active", "value": map[string]any{"booleanValue": true}},
		})
	expect(t, inserted, 200, "")
	if inserted.body["numberOfRecordsUpdated"] != json.Number("3") {
		t.Fatalf("insert %s", inserted.raw)
	}
	selected := h.sql("shop", "SELECT id, name, note FROM items WHERE active = TRUE ORDER BY id DESC LIMIT 5", "includeResultMetadata", true)
	expect(t, selected, 200, "")
	records := selected.body["records"].([]any)
	if len(records) != 2 || fmt.Sprint(records[0]) != "[map[longValue:1] map[stringValue:apple] map[stringValue:it's red]]" ||
		fmt.Sprint(records[1]) != "[map[longValue:-9223372036854775808] map[stringValue:fig] map[isNull:true]]" {
		t.Fatalf("records %s", selected.raw)
	}
	meta := selected.body["columnMetadata"].([]any)
	if fmt.Sprint(meta[0]) != "map[isSigned:true label:id name:id nullable:0 schemaName: tableName:items type:-5 typeName:BIGINT]" ||
		fmt.Sprint(meta[1].(map[string]any)["typeName"]) != "VARCHAR" || fmt.Sprint(meta[2].(map[string]any)["nullable"]) != "1" {
		t.Fatalf("metadata %v", meta)
	}
	asJSON := h.sql("shop", "SELECT * FROM items WHERE id >= 1 ORDER BY id", "formatRecordsAs", "JSON", "resultSetOptions", map[string]any{"longReturnType": "STRING", "decimalReturnType": "DOUBLE_OR_LONG"})
	expect(t, asJSON, 200, "")
	if asJSON.body["formattedRecords"] != `[{"id":"1","name":"apple","note":"it's red","active":true},{"id":"2","name":"pear","note":null,"active":false}]` || asJSON.body["records"] != nil {
		t.Fatalf("json %s", asJSON.raw)
	}
	asString := h.sql("shop", "SELECT id FROM items WHERE id = 2", "resultSetOptions", map[string]any{"longReturnType": "STRING"})
	if fmt.Sprint(asString.body["records"]) != "[[map[stringValue:2]]]" {
		t.Fatalf("long as string %s", asString.raw)
	}
	nulls := h.sql("shop", "SELECT id FROM items WHERE note IS NULL")
	if fmt.Sprint(nulls.body["records"]) != "[[map[longValue:2]] [map[longValue:-9223372036854775808]]]" {
		t.Fatalf("is null %s", nulls.raw)
	}
	ordered := h.sql("shop", "SELECT id FROM items ORDER BY note")
	if fmt.Sprint(ordered.body["records"]) != "[[map[longValue:1]] [map[longValue:2]] [map[longValue:-9223372036854775808]]]" {
		t.Fatalf("PostgreSQL orders NULL last: %s", ordered.raw)
	}
	notEqual := h.sql("shop", "SELECT id FROM items WHERE name != 'apple' AND id > 0")
	if fmt.Sprint(notEqual.body["records"]) != "[[map[longValue:2]]]" {
		t.Fatalf("where %s", notEqual.raw)
	}
	if r := h.sql("shop", "SELECT id FROM items WHERE note = NULL"); fmt.Sprint(r.body["records"]) != "[]" {
		t.Fatalf("= NULL matches nothing: %s", r.raw)
	}
	updated := h.sql("shop", "UPDATE items SET note = 'ripe', active = false WHERE id = 1")
	if updated.body["numberOfRecordsUpdated"] != json.Number("1") {
		t.Fatalf("update %s", updated.raw)
	}
	deleted := h.sql("shop", "DELETE FROM items WHERE active = false")
	if deleted.body["numberOfRecordsUpdated"] != json.Number("2") {
		t.Fatalf("delete %s", deleted.raw)
	}
	if r := h.sql("shop", "SELECT * FROM items"); len(r.body["records"].([]any)) != 1 {
		t.Fatalf("one row left %s", r.raw)
	}
	expect(t, h.sql("shop", "SELECT * FROM items", "database", "app"), 200, "")
	expect(t, h.sql("shop", "DROP TABLE items"), 200, "")
	expect(t, h.sql("shop", "DROP TABLE IF EXISTS items"), 200, "")
	expect(t, h.sql("shop", "DROP TABLE items"), 400, "DatabaseErrorException")
}

func TestAuroraSQLRefusalsChangeNothing(t *testing.T) {
	h, _ := auroraHarness(t)
	h.auroraReady("shop")
	expect(t, h.sql("shop", "CREATE TABLE t (id INT PRIMARY KEY, name VARCHAR(3), flag BOOL)"), 200, "")
	expect(t, h.sql("shop", "INSERT INTO t VALUES (1, 'a', true)"), 200, "")
	before := h.sql("shop", "SELECT * FROM t").raw
	for _, statement := range []string{
		"INSERT INTO t VALUES (2, 'b', true), (1, 'c', false)", // duplicate key in the second row
		"INSERT INTO t VALUES (3, 'abcd', true)",               // varchar(3)
		"INSERT INTO t VALUES ('3', 'a', true)",                // strict types
		"INSERT INTO t VALUES (NULL, 'a', true)",               // primary key is not null
		"INSERT INTO t VALUES (3, 'a')",                        // arity
		"INSERT INTO t (id, id) VALUES (3, 4)",
		"INSERT INTO t (nope) VALUES (3)",
		"INSERT INTO t VALUES (99999999999999999999, 'a', true)",
		"UPDATE t SET id = 1 WHERE id = 5 OR id = 1",
		"UPDATE t SET flag = 1",
		"UPDATE t SET id = 1, id = 2",
		"UPDATE t SET nope = 1",
		"SELECT * FROM t WHERE flag < true",
		"SELECT * FROM t WHERE name = 1",
		"SELECT nope FROM t",
		"SELECT * FROM t ORDER BY nope",
		"SELECT * FROM t WHERE nope = 1",
		"SELECT * FROM missing",
		"SELECT * FROM t; DELETE FROM t",
		"SELECT * FROM t WHERE id = 1 OR id = 2",
		"SELECT count(*) FROM t",
		"SELECT * FROM t LIMIT -1",
		"SELECT * FROM t -- comment",
		"SELECT * FROM \"t\"",
		"SELECT * FROM t WHERE name = 'open",
		"SELECT * FROM t WHERE id = :missing",
		"SELECT * FROM t WHERE id ! 1",
		"SELECT * FROM t extra",
		"CREATE TABLE t (id INT)",
		"CREATE TABLE u (a INT, a INT)",
		"CREATE TABLE u (a INT PRIMARY KEY, b INT PRIMARY KEY)",
		"CREATE TABLE u (a VARCHAR(0))",
		"CREATE TABLE u (a FLOAT)",
		"CREATE TABLE select (a INT)",
		"CREATE TABLE " + strings.Repeat("a", 64) + " (a INT)",
		"DELETE FROM t WHERE nope = 1",
		"TRUNCATE t",
		"",
	} {
		expect(t, h.sql("shop", statement), 400, "DatabaseErrorException")
	}
	if after := h.sql("shop", "SELECT * FROM t").raw; after != before {
		t.Fatalf("a refused statement changed data: %s -> %s", before, after)
	}
	expect(t, h.sql("shop", "SELECT * FROM t", "transactionId", "tx-1"), 404, "TransactionNotFoundException")
	expect(t, h.sql("shop", "SELECT * FROM t", "schema", "public"), 400, "BadRequestException")
	expect(t, h.sql("shop", "SELECT * FROM t", "database", "other"), 400, "DatabaseErrorException")
	expect(t, h.sql("shop", "SELECT * FROM t\x00"), 400, "BadRequestException")
	for _, p := range []map[string]any{
		{"name": "x", "value": map[string]any{"doubleValue": 1.5}},
		{"name": "x", "value": map[string]any{"blobValue": "YQ=="}},
		{"name": "x", "value": map[string]any{"arrayValue": map[string]any{"longValues": []any{1}}}},
		{"name": "x", "value": map[string]any{"longValue": 1}, "typeHint": "DATE"},
		{"value": map[string]any{"longValue": 1}},
		{"name": "x", "value": map[string]any{"isNull": false}},
		{"name": "x", "value": map[string]any{"stringValue": "a\x00"}},
	} {
		expect(t, h.sql("shop", "SELECT * FROM t WHERE id = :x", "parameters", []any{p}), 400, "BadRequestException")
	}
	expect(t, h.sql("shop", "SELECT * FROM t WHERE id = :x", "parameters", []any{
		map[string]any{"name": "x", "value": map[string]any{"longValue": 1}}, map[string]any{"name": "X", "value": map[string]any{"longValue": 2}}}), 400, "BadRequestException")
	if after := h.sql("shop", "SELECT * FROM t").raw; after != before {
		t.Fatal("refused requests changed data")
	}
}

func TestAuroraSQLLimits(t *testing.T) {
	h, _ := auroraHarness(t)
	h.auroraReady("lim")
	for i := 0; i < auroraMaxTables; i++ {
		expect(t, h.sql("lim", fmt.Sprintf("CREATE TABLE t%d (a INT)", i)), 200, "")
	}
	expect(t, h.sql("lim", "CREATE TABLE over (a INT)"), 400, "DatabaseErrorException")
	columns := make([]string, auroraMaxColumns+1)
	for i := range columns {
		columns[i] = fmt.Sprintf("c%d INT", i)
	}
	expect(t, h.sql("lim", "DROP TABLE t0"), 200, "")
	expect(t, h.sql("lim", "CREATE TABLE wide ("+strings.Join(columns, ", ")+")"), 400, "DatabaseErrorException")
	expect(t, h.sql("lim", "CREATE TABLE wide ("+strings.Join(columns[1:], ", ")+")"), 200, "")
	values := make([]string, auroraMaxRows)
	for i := range values {
		values[i] = fmt.Sprintf("(%d)", i)
	}
	expect(t, h.sql("lim", "INSERT INTO t1 VALUES "+strings.Join(values, ", ")), 200, "")
	expect(t, h.sql("lim", "INSERT INTO t1 VALUES (1)"), 400, "DatabaseErrorException")
	for i := 2; i < 12; i++ {
		expect(t, h.sql("lim", fmt.Sprintf("DROP TABLE t%d", i)), 200, "")
	}
	expect(t, h.sql("lim", "CREATE TABLE big (a TEXT)"), 200, "")
	expect(t, h.sql("lim", "INSERT INTO big VALUES (:v)", "parameters", []any{map[string]any{"name": "v", "value": map[string]any{"stringValue": strings.Repeat("x", auroraMaxTextBytes+1)}}}), 400, "DatabaseErrorException")
	// The 1 MiB result limit and the per-cluster data budget.
	chunk := strings.Repeat("y", auroraMaxTextBytes)
	params := []any{map[string]any{"name": "v", "value": map[string]any{"stringValue": chunk}}}
	for i := 0; i < 70; i++ {
		expect(t, h.sql("lim", "INSERT INTO big VALUES (:v)", "parameters", params), 200, "")
	}
	expect(t, h.sql("lim", "SELECT * FROM big"), 400, "UnsupportedResultException")
	expect(t, h.sql("lim", "SELECT * FROM big", "formatRecordsAs", "JSON"), 400, "UnsupportedResultException")
	for i := 0; i < 8; i++ {
		expect(t, h.sql("lim", fmt.Sprintf("CREATE TABLE fill%d (a TEXT)", i)), 200, "")
	}
	failed := false
	for i := 0; i < 8 && !failed; i++ {
		for j := 0; j < 70; j++ {
			r := h.sql("lim", fmt.Sprintf("INSERT INTO fill%d VALUES (:v)", i), "parameters", params)
			if r.status != 200 {
				expect(t, r, 400, "DatabaseErrorException")
				failed = true
				break
			}
		}
	}
	if !failed {
		t.Fatal("the per-cluster data budget was never reached")
	}
	var total int64
	if err := h.db.QueryRow("SELECT sum(length(data)) FROM aws_aurora_sql_rows").Scan(&total); err != nil || total > auroraMaxClusterData {
		t.Fatalf("stored %d bytes: %v", total, err)
	}
}

func TestAuroraDataAPIClusterStateAndSecretErrors(t *testing.T) {
	h, secrets := auroraHarness(t)
	expect(t, h.sql("ghost", "SELECT * FROM t"), 400, "HttpEndpointNotEnabledException")
	h.query("CreateDBCluster", "DBClusterIdentifier", "off", "Engine", "aurora-postgresql", "MasterUsername", "admin").result(t, "CreateDBCluster")
	h.query("CreateDBCluster", "DBClusterIdentifier", "plain", "Engine", "postgres", "MasterUsername", "admin", "EnableHttpEndpoint", "true").result(t, "CreateDBCluster")
	h.query("CreateDBCluster", "DBClusterIdentifier", "on", "Engine", "aurora-postgresql", "MasterUsername", "admin", "EnableHttpEndpoint", "true").result(t, "CreateDBCluster")
	expect(t, h.sql("on", "SELECT 1"), 400, "InvalidResourceStateException")
	h.now = h.now.Add(auroraTransition)
	expect(t, h.sql("off", "SELECT * FROM t"), 400, "HttpEndpointNotEnabledException")
	expect(t, h.sql("plain", "SELECT * FROM t"), 400, "HttpEndpointNotEnabledException")
	empty := h.sql("on", "SELECT * FROM t")
	expect(t, empty, 404, "DatabaseNotFoundException")
	h.query("CreateDBInstance", "DBInstanceIdentifier", "on-1", "DBClusterIdentifier", "on", "Engine", "aurora-postgresql", "DBInstanceClass", "db.t4g.medium").result(t, "CreateDBInstance")
	unavailable := h.sql("on", "SELECT * FROM t")
	expect(t, unavailable, 504, "DatabaseUnavailableException")
	h.now = h.now.Add(auroraTransition)
	expect(t, h.sql("on", "SELECT * FROM t"), 400, "InvalidResourceStateException")
	h.query("ModifyDBInstance", "DBInstanceIdentifier", "on-1", "DBInstanceClass", "db.r6g.large").result(t, "ModifyDBInstance")
	expect(t, h.sql("on", "CREATE TABLE t (a INT)"), 200, "")
	// Secrets.
	expect(t, h.dataIn("us-east-1", map[string]any{"resourceArn": auroraTestARN + "on", "secretArn": auroraTestSecret + "x", "sql": "SELECT * FROM t"}), 400, "SecretsErrorException")
	expect(t, h.dataIn("us-east-1", map[string]any{"resourceArn": auroraTestARN + "on", "secretArn": "app-db-by-name", "sql": "SELECT * FROM t"}), 400, "SecretsErrorException")
	for value, code := range map[string]string{
		`not json`:                            "InvalidSecretException",
		`{"username":"admin"}`:                "InvalidSecretException",
		`{"username":"admin","password":1}`:   "InvalidSecretException",
		`{"username":"other","password":"p"}`: "DatabaseErrorException",
	} {
		secrets["us-east-1 "+auroraTestSecret] = value
		expect(t, h.sql("on", "SELECT * FROM t"), 400, code)
	}
	secrets["us-east-1 "+auroraTestSecret] = `{"username":"admin","password":"p"}`
	expect(t, h.sql("on", "SELECT * FROM t"), 200, "")
	h.engine.cfg.AuroraSecret = nil
	expect(t, h.sql("on", "SELECT * FROM t"), 400, "SecretsErrorException")
}

func TestAuroraDataAPIAuthorizesBeforeReading(t *testing.T) {
	h, _ := auroraHarness(t)
	h.auroraReady("shop")
	expect(t, h.sql("shop", "CREATE TABLE t (a INT)"), 200, "")
	h.policy.calls = nil
	expect(t, h.sql("shop", "INSERT INTO t VALUES (1)"), 200, "")
	want := []string{"simulator-admin rds-data:ExecuteStatement " + auroraTestARN + "shop", "simulator-admin secretsmanager:GetSecretValue " + auroraTestSecret}
	if fmt.Sprint(h.policy.calls) != fmt.Sprint(want) {
		t.Fatalf("calls %v", h.policy.calls)
	}
	for _, deny := range []string{"rds-data:ExecuteStatement", "rds-data:ExecuteStatement " + auroraTestARN + "shop", "secretsmanager:GetSecretValue", "secretsmanager:GetSecretValue " + auroraTestSecret} {
		h.policy.deny = map[string]bool{deny: true}
		expect(t, h.sql("shop", "INSERT INTO t VALUES (2)"), 403, "AccessDeniedException")
	}
	// A denied caller learns nothing about a cluster that does not exist either.
	for _, deny := range []string{"rds-data:ExecuteStatement", "rds-data:ExecuteStatement " + auroraTestARN + "ghost", "secretsmanager:GetSecretValue"} {
		h.policy.deny = map[string]bool{deny: true}
		expect(t, h.dataIn("us-east-1", map[string]any{"resourceArn": auroraTestARN + "ghost", "secretArn": auroraTestSecret, "sql": "x"}), 403, "AccessDeniedException")
	}
	h.policy.deny = map[string]bool{}
	if r := h.sql("shop", "SELECT * FROM t"); fmt.Sprint(r.body["records"]) != "[[map[longValue:1]]]" {
		t.Fatalf("denied statements wrote rows: %s", r.raw)
	}
}

func TestAuroraRDSAuthorizationOfSnapshotsAndInstances(t *testing.T) {
	h, _ := auroraHarness(t)
	h.auroraReady("db")
	clusterARN := auroraTestARN + "db"
	snapARN := "arn:aws:rds:us-east-1:000000000000:cluster-snapshot:snap"
	h.policy.calls = nil
	h.query("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "snap", "DBClusterIdentifier", "db").result(t, "CreateDBClusterSnapshot")
	if fmt.Sprint(h.policy.calls) != fmt.Sprint([]string{"simulator-admin rds:CreateDBClusterSnapshot " + clusterARN, "simulator-admin rds:CreateDBClusterSnapshot " + snapARN}) {
		t.Fatalf("untagged snapshot calls %v", h.policy.calls)
	}
	for _, deny := range []string{"rds:CreateDBClusterSnapshot " + clusterARN, "rds:CreateDBClusterSnapshot arn:aws:rds:us-east-1:000000000000:cluster-snapshot:other", "rds:AddTagsToResource"} {
		h.policy.deny = map[string]bool{deny: true}
		expectQuery(t, h.query("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "other", "DBClusterIdentifier", "db", "Tags.Tag.1.Key", "k", "Tags.Tag.1.Value", "v"), 403, "AccessDenied")
	}
	h.policy.deny = map[string]bool{"rds:AddTagsToResource": true}
	h.query("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "untagged", "DBClusterIdentifier", "db").result(t, "CreateDBClusterSnapshot")
	h.policy.deny = map[string]bool{"rds:CreateDBInstance " + clusterARN: true}
	expectQuery(t, h.query("CreateDBInstance", "DBInstanceIdentifier", "db-2", "DBClusterIdentifier", "db", "Engine", "aurora-postgresql", "DBInstanceClass", "db.r6g.large"), 403, "AccessDenied")
	h.policy.deny = map[string]bool{"rds:DeleteDBClusterSnapshot": true}
	expectQuery(t, h.query("DeleteDBClusterSnapshot", "DBClusterSnapshotIdentifier", "untagged"), 403, "AccessDenied")
	h.policy.deny = map[string]bool{}
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE kind IN ('dbClusterSnapshot','dbInstance')").Scan(&n); err != nil || n != 3 {
		t.Fatalf("denied requests changed rows: %d %v", n, err)
	}
}

func TestAuroraRegionsAreIsolated(t *testing.T) {
	h, secrets := auroraHarness(t)
	h.auroraReady("shop")
	expect(t, h.sql("shop", "CREATE TABLE t (a INT)"), 200, "")
	if got := h.queryIn("ap-northeast-1", "DescribeDBClusters").result(t, "DescribeDBClusters").get("DBClusters").all("DBCluster"); len(got) != 0 {
		t.Fatal("another Region lists the cluster")
	}
	expectQuery(t, h.queryIn("ap-northeast-1", "CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "s", "DBClusterIdentifier", "shop"), 404, "DBClusterNotFoundFault")
	expectQuery(t, h.queryIn("ap-northeast-1", "CreateDBInstance", "DBInstanceIdentifier", "x", "DBClusterIdentifier", "shop", "Engine", "aurora-postgresql", "DBInstanceClass", "db.r6g.large"), 404, "DBClusterNotFoundFault")
	tokyo := "arn:aws:secretsmanager:ap-northeast-1:000000000000:secret:app-db-AbCdEf"
	secrets["ap-northeast-1 "+tokyo] = `{"username":"admin","password":"p"}`
	// The us-east-1 cluster ARN sent to the Tokyo endpoint is not a cluster there.
	expect(t, h.dataIn("ap-northeast-1", map[string]any{"resourceArn": auroraTestARN + "shop", "secretArn": tokyo, "sql": "SELECT * FROM t"}), 400, "HttpEndpointNotEnabledException")
	// A secret of another Region is not found.
	expect(t, h.dataIn("us-east-1", map[string]any{"resourceArn": auroraTestARN + "shop", "secretArn": tokyo, "sql": "SELECT * FROM t"}), 400, "SecretsErrorException")
}

func TestAuroraClusterDeleteRemovesItsSQLData(t *testing.T) {
	h, _ := auroraHarness(t)
	h.auroraReady("shop")
	h.auroraReady("other")
	expect(t, h.sql("shop", "CREATE TABLE t (a INT)"), 200, "")
	expect(t, h.sql("shop", "INSERT INTO t VALUES (1)"), 200, "")
	expect(t, h.sql("other", "CREATE TABLE t (a INT)"), 200, "")
	expect(t, h.sql("other", "INSERT INTO t VALUES (2)"), 200, "")
	h.query("DeleteDBInstance", "DBInstanceIdentifier", "shop-writer", "SkipFinalSnapshot", "true").result(t, "DeleteDBInstance")
	h.query("DeleteDBCluster", "DBClusterIdentifier", "shop", "SkipFinalSnapshot", "true").result(t, "DeleteDBCluster")
	var tables, rows int
	_ = h.db.QueryRow("SELECT count(*) FROM aws_aurora_sql_tables").Scan(&tables)
	_ = h.db.QueryRow("SELECT count(*) FROM aws_aurora_sql_rows").Scan(&rows)
	if tables != 1 || rows != 1 {
		t.Fatalf("left %d tables and %d rows", tables, rows)
	}
	h.auroraReady("shop")
	expect(t, h.sql("shop", "SELECT * FROM t"), 400, "DatabaseErrorException")
	if r := h.sql("other", "SELECT * FROM t"); fmt.Sprint(r.body["records"]) != "[[map[longValue:2]]]" {
		t.Fatalf("other cluster lost its data: %s", r.raw)
	}
}

func TestAuroraRecordsOfTheEarlierReleaseStayLoadable(t *testing.T) {
	h, _ := auroraHarness(t)
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	// Exactly what the earlier generic create stored for an Aurora cluster and instance.
	old := row{Service: "rds", Region: "us-east-1", Kind: "dbCluster", ID: "legacy", Name: "legacy", ARN: auroraTestARN + "legacy",
		Document: map[string]any{"DBClusterArn": auroraTestARN + "legacy", "DBClusterIdentifier": "legacy", "Engine": "aurora-mysql", "MasterUsername": "admin",
			"HttpEndpointEnabled": true, "Status": "creating", "ClusterCreateTime": "2026-11-01T00:00:00Z"}, Tags: map[string]string{}}
	instance := row{Service: "rds", Region: "us-east-1", Kind: "dbInstance", ID: "legacy-1", Name: "legacy-1", ARN: "arn:aws:rds:us-east-1:000000000000:db:legacy-1",
		Document: map[string]any{"DBInstanceArn": "arn:aws:rds:us-east-1:000000000000:db:legacy-1", "DBInstanceIdentifier": "legacy-1", "Engine": "aurora-mysql",
			"DBClusterIdentifier": "legacy", "DBInstanceClass": "db.r6g.large", "DBInstanceStatus": "creating", "InstanceCreateTime": "2026-11-01T00:00:00Z"}, Tags: map[string]string{}}
	for _, r := range []*row{&old, &instance} {
		if err := insertNewResource(tx, rds.resource(r.Kind), r, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(48 * time.Hour)
	cluster := clusterNode(t, h, "legacy")
	if nodeText(cluster, "Status") != "creating" || cluster.get("DBClusterMembers", "DBClusterMember") != nil {
		t.Fatalf("an old cluster keeps its stored state: %+v", cluster)
	}
	expectQuery(t, h.query("CreateDBInstance", "DBInstanceIdentifier", "legacy-2", "DBClusterIdentifier", "legacy", "Engine", "aurora-mysql", "DBInstanceClass", "db.r6g.large"), 400, "InvalidDBClusterStateFault")
	expectQuery(t, h.query("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "s", "DBClusterIdentifier", "legacy"), 400, "InvalidDBClusterStateFault")
	expect(t, h.dataIn("us-east-1", map[string]any{"resourceArn": auroraTestARN + "legacy", "secretArn": auroraTestSecret, "sql": "SELECT * FROM t"}), 400, "InvalidResourceStateException")
	h.query("ModifyDBCluster", "DBClusterIdentifier", "legacy", "BackupRetentionPeriod", "3").result(t, "ModifyDBCluster")
	h.query("ModifyDBInstance", "DBInstanceIdentifier", "legacy-1", "DBInstanceClass", "db.r6g.xlarge").result(t, "ModifyDBInstance")
	// Earlier rules still remove them, in either order.
	h.query("DeleteDBCluster", "DBClusterIdentifier", "legacy", "SkipFinalSnapshot", "true").result(t, "DeleteDBCluster")
	h.query("DeleteDBInstance", "DBInstanceIdentifier", "legacy-1", "SkipFinalSnapshot", "true").result(t, "DeleteDBInstance")
}

func TestAuroraDamagedLifecycleFailsWithoutChange(t *testing.T) {
	h, _ := auroraHarness(t)
	h.auroraReady("shop")
	if _, err := h.db.Exec(`UPDATE aws_catalog_resources SET document=json_set(document, '$.SimulatorAuroraSince', 'garbage') WHERE name='shop'`); err != nil {
		t.Fatal(err)
	}
	var before string
	_ = h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE name='shop'").Scan(&before)
	expectQuery(t, h.query("DescribeDBClusters", "DBClusterIdentifier", "shop"), 500, "InternalFailure")
	expectQuery(t, h.query("ModifyDBCluster", "DBClusterIdentifier", "shop", "BackupRetentionPeriod", "3"), 500, "InternalFailure")
	expectQuery(t, h.query("DeleteDBCluster", "DBClusterIdentifier", "shop", "SkipFinalSnapshot", "true"), 500, "InternalFailure")
	expectQuery(t, h.query("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "s", "DBClusterIdentifier", "shop"), 500, "InternalFailure")
	expect(t, h.sql("shop", "SELECT 1"), 500, "InternalServerErrorException")
	var after string
	_ = h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE name='shop'").Scan(&after)
	if after != before {
		t.Fatal("a damaged record was rewritten")
	}
}

func TestAuroraStateSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "aurora.db")
	p := &policy{deny: map[string]bool{}}
	now := time.Date(2026, 12, 1, 9, 0, 0, 456_000_000, time.UTC)
	open := func() *harness {
		store, err := core.New(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		h := &harness{t: t, db: store.Database(), policy: p, now: now}
		engine, err := New(store.Database(), Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: p.authorize,
			Now: func() time.Time { return h.now }, AuroraSecret: func(context.Context, *sql.Tx, string, string) (string, bool, error) {
				return `{"username":"admin","password":"p"}`, true, nil
			}}, []*Service{rds, rdsData})
		if err != nil {
			t.Fatal(err)
		}
		h.engine = engine
		return h
	}
	h := open()
	h.auroraReady("shop")
	expect(t, h.sql("shop", "CREATE TABLE t (a INT, b TEXT)"), 200, "")
	expect(t, h.sql("shop", "INSERT INTO t VALUES (7, 'kept')"), 200, "")
	h.query("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "snap", "DBClusterIdentifier", "shop").result(t, "CreateDBClusterSnapshot")
	now = h.now
	h = open()
	if r := h.sql("shop", "SELECT * FROM t"); fmt.Sprint(r.body["records"]) != "[[map[longValue:7] map[stringValue:kept]]]" {
		t.Fatalf("after restart %s", r.raw)
	}
	snap := h.query("DescribeDBClusterSnapshots", "DBClusterSnapshotIdentifier", "snap").result(t, "DescribeDBClusterSnapshots").get("DBClusterSnapshots", "DBClusterSnapshot")
	if nodeText(snap, "Status") != "creating" {
		t.Fatal("the snapshot keeps its creating time across a restart")
	}
	h.now = h.now.Add(auroraTransition)
	if nodeText(clusterNode(t, h, "shop"), "Status") != "available" || len(clusterNode(t, h, "shop").get("DBClusterMembers").all("DBClusterMember")) != 1 {
		t.Fatal("cluster after restart")
	}
}

func TestAuroraConcurrentStatementsNeverFailInternally(t *testing.T) {
	h, _ := auroraHarness(t)
	h.auroraReady("shop")
	expect(t, h.sql("shop", "CREATE TABLE t (id INT PRIMARY KEY)"), 200, "")
	var wg sync.WaitGroup
	statuses := make([]int, 40)
	for i := range statuses {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			statuses[i] = h.sql("shop", fmt.Sprintf("INSERT INTO t VALUES (%d)", i%20)).status
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, s := range statuses {
		if s == 200 {
			ok++
		} else if s != 400 {
			t.Fatalf("status %d", s)
		}
	}
	if ok != 20 {
		t.Fatalf("%d inserts succeeded; the primary key admits exactly 20", ok)
	}
}

func TestAuroraUnboundOperationsAnswer501(t *testing.T) {
	h, _ := auroraHarness(t)
	for _, action := range []string{"RestoreDBClusterFromSnapshot", "CopyDBClusterSnapshot", "FailoverDBCluster", "EnableHttpEndpoint", "StartDBCluster"} {
		expectQuery(t, h.query(action), 501, "UnknownOperationException")
	}
	req := httptest.NewRequest("POST", "/BeginTransaction", strings.NewReader(`{}`))
	sign(req, "rds-data", "us-east-1")
	expect(t, h.do(req), 501, "UnknownOperationException")
}

func TestAuroraSQLParserRules(t *testing.T) {
	for text, want := range map[string]string{
		"select a, b from t where a = 1 and b <> 'x' order by a desc, b limit 3":  "select",
		"CREATE TABLE t (a BIGINT NOT NULL, b VARCHAR(5) PRIMARY KEY, c BOOLEAN)": "create",
		"drop table if exists t;":                 "drop",
		"update t set a = -5 where b is not null": "update",
		"delete from t":                           "delete",
		"insert into t values (1), (2)":           "insert",
	} {
		s, err := parseSQL(text)
		if err != nil || s.verb != want {
			t.Fatalf("%q: %v %+v", text, err, s)
		}
	}
	for _, text := range []string{"select * from t where a = 1 or", "insert into t values ()", "select * from t limit", "update t set", "create table t ()",
		"create table t (a varchar)", "create table t (a varchar(x))", "drop t", "select * from t;;", "select * from t where a is 1", "select * from t where a = -",
		"select * from t where a = :", "select * from t order a", "create table t (a int primary)", "create table t (a int not)", "insert t values (1)",
		"select * t", "delete t", "update t a = 1", "select * from t where a = 1 and",
		"create t", "create table (", "create table t (a int", "create table t a int)", "create table t (a varchar(5", "drop table if t", "drop table",
		"insert into", "insert into t (a", "insert into t (a) (1)", "insert into t values 1", "insert into t values (1", "insert into t (select) values (1)",
		"select from t", "select a from", "select a, from t", "select * from 'x'", "select * from t where a", "select * from t order by",
		"update", "update t set a", "update t set a = ", "update t set a = 1 where", "update t set a = 1 where b", "delete from", "delete from t where",
		"select * from t where and"} {
		if _, err := parseSQL(text); err == nil {
			t.Fatalf("%q parsed", text)
		}
	}
}

func TestAuroraSQLOrderingLimitsAndKeyUpdates(t *testing.T) {
	h, _ := auroraHarness(t)
	h.query("CreateDBCluster", "DBClusterIdentifier", "my", "Engine", "aurora-mysql", "MasterUsername", "admin", "EnableHttpEndpoint", "true").result(t, "CreateDBCluster")
	h.query("CreateDBInstance", "DBInstanceIdentifier", "my-1", "DBClusterIdentifier", "my", "Engine", "aurora-mysql", "DBInstanceClass", "db.r6g.large").result(t, "CreateDBInstance")
	h.now = h.now.Add(auroraTransition)
	expect(t, h.sql("my", "CREATE TABLE t (id INT PRIMARY KEY, n INT, b BOOL)"), 200, "")
	expect(t, h.sql("my", "INSERT INTO t (id, n, b) VALUES (1, 5, true), (2, NULL, false), (3, -1, NULL)"), 200, "")
	if r := h.sql("my", "SELECT id FROM t ORDER BY n"); fmt.Sprint(r.body["records"]) != "[[map[longValue:2]] [map[longValue:3]] [map[longValue:1]]]" {
		t.Fatalf("MySQL orders NULL first ascending: %s", r.raw)
	}
	if r := h.sql("my", "SELECT id FROM t ORDER BY n DESC"); fmt.Sprint(r.body["records"]) != "[[map[longValue:1]] [map[longValue:3]] [map[longValue:2]]]" {
		t.Fatalf("and last descending: %s", r.raw)
	}
	if r := h.sql("my", "SELECT id FROM t ORDER BY b, id DESC LIMIT 2"); fmt.Sprint(r.body["records"]) != "[[map[longValue:3]] [map[longValue:2]]]" {
		t.Fatalf("limit and boolean order: %s", r.raw)
	}
	if r := h.sql("my", "SELECT id FROM t LIMIT 0"); fmt.Sprint(r.body["records"]) != "[]" {
		t.Fatalf("limit 0: %s", r.raw)
	}
	if r := h.sql("my", "SELECT id FROM t WHERE n IS NOT NULL AND b <> false"); fmt.Sprint(r.body["records"]) != "[[map[longValue:1]]]" {
		t.Fatalf("is not null: %s", r.raw)
	}
	expect(t, h.sql("my", "UPDATE t SET id = 1 WHERE id = 2"), 400, "DatabaseErrorException")
	expect(t, h.sql("my", "UPDATE t SET id = 4 WHERE id = 2"), 200, "")
	if r := h.sql("my", "SELECT id FROM t ORDER BY id"); fmt.Sprint(r.body["records"]) != "[[map[longValue:1]] [map[longValue:3]] [map[longValue:4]]]" {
		t.Fatalf("a refused key update changed nothing: %s", r.raw)
	}
}

func TestAuroraRefusesMalformedRequestMembers(t *testing.T) {
	h, _ := auroraHarness(t)
	h.auroraReady("db")
	h.query("CreateDBCluster", "DBClusterIdentifier", "plain", "Engine", "mysql").result(t, "CreateDBCluster")
	// Instances of other engines may still name missing or non-Aurora clusters.
	h.query("CreateDBInstance", "DBInstanceIdentifier", "m1", "Engine", "mysql", "DBInstanceClass", "db.r6g.large", "DBClusterIdentifier", "nowhere").result(t, "CreateDBInstance")
	h.query("CreateDBInstance", "DBInstanceIdentifier", "m2", "Engine", "mysql", "DBInstanceClass", "db.r6g.large", "DBClusterIdentifier", "plain").result(t, "CreateDBInstance")
	expectQuery(t, h.query("DescribeDBClusterSnapshots", "SnapshotType", "daily"), 400, "InvalidParameterValue")
	expectQuery(t, h.query("DescribeDBClusterSnapshots", "MaxRecords", "19"), 400, "InvalidParameterValue")
	pairs := []string{"DBClusterSnapshotIdentifier", "many", "DBClusterIdentifier", "db"}
	for i := 1; i <= maxTagsPerResource+1; i++ {
		pairs = append(pairs, fmt.Sprintf("Tags.Tag.%d.Key", i), fmt.Sprintf("k%d", i), fmt.Sprintf("Tags.Tag.%d.Value", i), "v")
	}
	expectQuery(t, h.query("CreateDBClusterSnapshot", pairs...), 400, "InvalidParameterValue")
	expect(t, h.sql("db", "SELECT * FROM t WHERE a = :x", "parameters", []any{map[string]any{"name": "x", "value": map[string]any{"longValue": 1, "stringValue": "1"}}}), 400, "BadRequestException")
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE kind='dbClusterSnapshot'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("refused snapshot stored: %d %v", n, err)
	}
}

func TestAuroraMySQLDataAPIVersionBoundary(t *testing.T) {
	h, _ := auroraHarness(t)
	expectQuery(t, h.query("CreateDBCluster", "DBClusterIdentifier", "old", "Engine", "aurora-mysql", "MasterUsername", "admin",
		"EnableHttpEndpoint", "true", "EngineVersion", "8.0.mysql_aurora.3.06.1"), 400, "InvalidParameterValue")
	created := h.query("CreateDBCluster", "DBClusterIdentifier", "low", "Engine", "aurora-mysql", "MasterUsername", "admin",
		"EnableHttpEndpoint", "true", "EngineVersion", "8.0.mysql_aurora.3.07.0").result(t, "CreateDBCluster").get("DBCluster")
	if nodeText(created, "HttpEndpointEnabled") != "true" || nodeText(created, "EngineVersion") != "8.0.mysql_aurora.3.07.0" {
		t.Fatalf("3.07.0 is the lowest Data API version: %+v", created)
	}
	// ModifyDBCluster applies the same boundary to a stored version.
	h.query("CreateDBCluster", "DBClusterIdentifier", "m306", "Engine", "aurora-mysql", "MasterUsername", "admin", "EngineVersion", "8.0.mysql_aurora.3.06.1").result(t, "CreateDBCluster")
	h.query("CreateDBCluster", "DBClusterIdentifier", "m307", "Engine", "aurora-mysql", "MasterUsername", "admin", "EngineVersion", "8.0.mysql_aurora.3.07.0").result(t, "CreateDBCluster")
	h.now = h.now.Add(auroraTransition)
	expectQuery(t, h.query("ModifyDBCluster", "DBClusterIdentifier", "m306", "EnableHttpEndpoint", "true"), 400, "InvalidParameterValue")
	if got := nodeText(h.query("ModifyDBCluster", "DBClusterIdentifier", "m307", "EnableHttpEndpoint", "true").result(t, "ModifyDBCluster").get("DBCluster"), "HttpEndpointEnabled"); got != "true" {
		t.Fatalf("enable on 3.07.0: %q", got)
	}
	if nodeText(clusterNode(t, h, "m306"), "HttpEndpointEnabled") != "false" {
		t.Fatal("a refused enable changed the cluster")
	}
}

func TestAuroraModifyOfAConcurrentlyChangedRowNeverReadsTheNewRow(t *testing.T) {
	h, _ := auroraHarness(t)
	h.auroraReady("shop")
	var swapped string
	allow := h.engine.cfg.Authorize
	h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if action == "rds:ModifyDBCluster" && swapped == "" {
			// Another writer replaces the row after the request read it and
			// before its transaction: its lifecycle time is unreadable, so a
			// guard that evaluated the new row would answer HTTP 500.
			if _, err := h.db.Exec(`UPDATE aws_catalog_resources SET document=json_set(document, '$.SimulatorAuroraSince', 'replaced'), generation=generation+1 WHERE name='shop' AND kind='dbCluster'`); err != nil {
				return "", err
			}
			_ = h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE name='shop' AND kind='dbCluster'").Scan(&swapped)
		}
		return allow(ctx, principal, action, resource)
	}
	r := h.query("ModifyDBCluster", "DBClusterIdentifier", "shop", "BackupRetentionPeriod", "9")
	if r.status != 400 || r.code() == "InternalFailure" {
		t.Fatalf("a concurrent change must fail as a conflict, not %d %s: %s", r.status, r.code(), r.raw)
	}
	var after string
	_ = h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE name='shop' AND kind='dbCluster'").Scan(&after)
	if swapped == "" || after != swapped {
		t.Fatal("the request overwrote the concurrently written row")
	}
}

func TestAuroraHooksIgnoreOtherServices(t *testing.T) {
	h, _ := auroraHarness(t)
	q := &request{e: h.engine}
	// A record of another service that happens to carry an Aurora engine
	// member is not an Aurora cluster: no MasterUsername rule, no lifecycle.
	r := row{Service: "neptune-graph", Kind: "dbCluster", Document: map[string]any{"Engine": "aurora-mysql"}}
	if err := q.auroraCreating(nil, r); err != nil || auroraTracked(r.Document) {
		t.Fatalf("other service: %v %v", err, r.Document)
	}
	if err := q.auroraUpdating(nil, row{Service: "neptune-graph", Document: map[string]any{auroraSince: "x"}}); err != nil {
		t.Fatal(err)
	}
}

func TestAuroraDamagedClusterAndSnapshotRefuseWithoutChange(t *testing.T) {
	h, _ := auroraHarness(t)
	h.auroraReady("shop")
	h.query("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "snap", "DBClusterIdentifier", "shop").result(t, "CreateDBClusterSnapshot")
	if _, err := h.db.Exec(`UPDATE aws_catalog_resources SET document=json_set(document, '$.SimulatorAuroraSince', 'garbage') WHERE name IN ('shop', 'snap')`); err != nil {
		t.Fatal(err)
	}
	expectQuery(t, h.query("CreateDBInstance", "DBInstanceIdentifier", "shop-2", "DBClusterIdentifier", "shop", "Engine", "aurora-postgresql", "DBInstanceClass", "db.r6g.large"), 500, "InternalFailure")
	expectQuery(t, h.query("DeleteDBClusterSnapshot", "DBClusterSnapshotIdentifier", "snap"), 500, "InternalFailure")
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE name IN ('shop-2') OR (name='snap' AND document LIKE '%garbage%')").Scan(&n); err != nil || n != 1 {
		t.Fatalf("a damaged record changed or an instance joined it: %d %v", n, err)
	}
}
