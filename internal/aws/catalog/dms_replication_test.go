package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// dmsFake is a stand-in for the trusted S3 bridge that keeps its objects in a
// table of the same database, so savepoints and rollbacks of the run apply to
// it exactly as they apply to the native S3 store.
type dmsFake struct {
	mu     sync.Mutex
	denied map[string]bool // "read:<bucket>" or "write:<key>"
	reads  int
}

func (f *dmsFake) read(ctx context.Context, tx *sql.Tx, r DMSRead) ([]DMSObject, error) {
	f.mu.Lock()
	f.reads++
	denied := f.denied["read:"+r.Bucket]
	f.mu.Unlock()
	if denied {
		return nil, &DMSProblem{Message: "Access denied: the service access role may not list bucket " + r.Bucket + "."}
	}
	rows, err := tx.QueryContext(ctx, "SELECT key,data FROM dms_fake_objects WHERE bucket=? AND substr(key,1,length(?))=? ORDER BY key", r.Bucket, r.Prefix, r.Prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DMSObject
	for rows.Next() {
		var o DMSObject
		if err := rows.Scan(&o.Key, &o.Data); err != nil {
			return nil, err
		}
		if !strings.Contains(strings.TrimPrefix(o.Key, r.Prefix), "/") {
			out = append(out, o)
		}
	}
	return out, rows.Err()
}

func (f *dmsFake) write(ctx context.Context, tx *sql.Tx, w DMSWrite) error {
	f.mu.Lock()
	denied := f.denied["write:"+w.Key]
	f.mu.Unlock()
	if denied {
		return &DMSProblem{Message: "Access denied: the service access role may not write " + w.Key + "."}
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO dms_fake_objects(bucket,key,data) VALUES(?,?,?) ON CONFLICT(bucket,key) DO UPDATE SET data=excluded.data", w.Bucket, w.Key, w.Data)
	f.mu.Lock()
	partial := f.denied["partial:"+w.Key]
	f.mu.Unlock()
	if err == nil && partial {
		// The store refuses after it has already written, as a full S3 store does.
		return &DMSProblem{Message: "Writing " + w.Key + " failed: storage limit reached."}
	}
	return err
}

type dmsHarness struct {
	*harness
	fake      *dmsFake
	decisions map[string]string // action or "action resource" -> decision
	mu        sync.Mutex
}

func newDMSHarness(t *testing.T) *dmsHarness {
	t.Helper()
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return newDMSHarnessOn(t, store.Database())
}

func newDMSHarnessOn(t *testing.T, db *sql.DB) *dmsHarness {
	t.Helper()
	h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 12, 1, 12, 0, 0, 123e6, time.UTC)}
	if _, err := h.db.Exec("CREATE TABLE dms_fake_objects(bucket TEXT NOT NULL, key TEXT NOT NULL, data BLOB NOT NULL, PRIMARY KEY(bucket,key))"); err != nil {
		t.Fatal(err)
	}
	d := &dmsHarness{harness: h, fake: &dmsFake{denied: map[string]bool{}}, decisions: map[string]string{}}
	d.open()
	return d
}

func (d *dmsHarness) authorize(ctx context.Context, principal, action, resource string) (string, error) {
	d.mu.Lock()
	decision, ok := d.decisions[action+" "+resource]
	if !ok {
		decision, ok = d.decisions[action]
	}
	d.mu.Unlock()
	if ok {
		return decision, nil
	}
	return d.policy.authorize(ctx, principal, action, resource)
}

func (d *dmsHarness) open() {
	engine, err := New(d.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: d.authorize, Now: func() time.Time { return d.now }, DMS: &DMSBridge{Read: d.fake.read, Write: d.fake.write}}, []*Service{databaseMigration})
	if err != nil {
		d.t.Fatal(err)
	}
	d.engine = engine
}

func (d *dmsHarness) in(region, op string, input any) reply {
	d.t.Helper()
	b := d.binding("dms")
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+"."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, b.signingName(), region)
	return d.do(req)
}

func (d *dmsHarness) call(op string, input any) reply { return d.in("us-east-1", op, input) }

func (d *dmsHarness) ok(op string, input any) map[string]any {
	d.t.Helper()
	r := d.call(op, input)
	expect(d.t, r, 200, "")
	return r.body
}

func (d *dmsHarness) put(bucket, key, data string) {
	d.t.Helper()
	if _, err := d.db.Exec("INSERT INTO dms_fake_objects(bucket,key,data) VALUES(?,?,?) ON CONFLICT(bucket,key) DO UPDATE SET data=excluded.data", bucket, key, []byte(data)); err != nil {
		d.t.Fatal(err)
	}
}

func (d *dmsHarness) object(bucket, key string) (string, bool) {
	var data []byte
	err := d.db.QueryRow("SELECT data FROM dms_fake_objects WHERE bucket=? AND key=?", bucket, key).Scan(&data)
	if err == sql.ErrNoRows {
		return "", false
	}
	if err != nil {
		d.t.Fatal(err)
	}
	return string(data), true
}

func (d *dmsHarness) count(table string) int {
	var n int
	if err := d.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		d.t.Fatal(err)
	}
	return n
}

const dmsRole = "arn:aws:iam::000000000000:role/dms-access"

func dmsDefinition() string {
	return `{"TableCount":"2","Tables":[
 {"TableName":"employee","TablePath":"hr/employee/","TableOwner":"hr","TableColumnsTotal":"3","TableColumns":[
  {"ColumnName":"Id","ColumnType":"INT8","ColumnNullable":"false","ColumnIsPk":"true"},
  {"ColumnName":"Name","ColumnType":"STRING","ColumnLength":"20"},
  {"ColumnName":"Hired","ColumnType":"DATE"}]},
 {"TableName":"dept","TablePath":"hr/dept/","TableOwner":"hr","TableColumnsTotal":2,"TableColumns":[
  {"ColumnName":"Id","ColumnType":"INT4"},{"ColumnName":"Budget","ColumnType":"NUMERIC","ColumnPrecision":"6","ColumnScale":"2"}]}]}`
}

const dmsAllTables = `{"rules":[{"rule-type":"selection","rule-id":"1","rule-name":"all","object-locator":{"schema-name":"hr","table-name":"%"},"rule-action":"include"}]}`

// fixture creates an instance, an S3 source and target endpoint and returns their ARNs.
func (d *dmsHarness) fixture() (instance, source, target string) {
	d.t.Helper()
	instance = str(d.ok("CreateReplicationInstance", map[string]any{"ReplicationInstanceIdentifier": "Rep1", "ReplicationInstanceClass": "dms.t3.medium"})["ReplicationInstance"].(map[string]any)["ReplicationInstanceArn"])
	source = str(d.ok("CreateEndpoint", map[string]any{"EndpointIdentifier": "src", "EndpointType": "source", "EngineName": "s3",
		"S3Settings": map[string]any{"ServiceAccessRoleArn": dmsRole, "BucketName": "dms-source", "BucketFolder": "landing", "ExternalTableDefinition": dmsDefinition()}})["Endpoint"].(map[string]any)["EndpointArn"])
	target = str(d.ok("CreateEndpoint", map[string]any{"EndpointIdentifier": "dst", "EndpointType": "target", "EngineName": "s3",
		"S3Settings": map[string]any{"ServiceAccessRoleArn": dmsRole, "BucketName": "dms-target", "BucketFolder": "out"}})["Endpoint"].(map[string]any)["EndpointArn"])
	return
}

func (d *dmsHarness) task(instance, source, target string) string {
	d.t.Helper()
	return str(d.ok("CreateReplicationTask", map[string]any{"ReplicationTaskIdentifier": "load-hr", "SourceEndpointArn": source, "TargetEndpointArn": target,
		"ReplicationInstanceArn": instance, "MigrationType": "full-load", "TableMappings": dmsAllTables})["ReplicationTask"].(map[string]any)["ReplicationTaskArn"])
}

func (d *dmsHarness) seed() {
	d.put("dms-source", "landing/hr/employee/LOAD001.csv", "101,Smith,2014-06-04\n102,\"Lee, Ann\",2015-01-31\n")
	d.put("dms-source", "landing/hr/employee/LOAD002.csv", "103,,2016-02-29\n")
	d.put("dms-source", "landing/hr/employee/nested/ignored.csv", "not,a,row,at,all\n")
	d.put("dms-source", "landing/hr/dept/LOAD001.csv", "1,1234.56\n2,99999.999\n")
}

func (d *dmsHarness) tableStates(task string) map[string]map[string]any {
	d.t.Helper()
	out := map[string]map[string]any{}
	for _, item := range d.ok("DescribeTableStatistics", map[string]any{"ReplicationTaskArn": task})["TableStatistics"].([]any) {
		s := item.(map[string]any)
		out[str(s["TableName"])] = s
	}
	return out
}

func TestDMSFullLoadMigratesTablesAndResumesFromTheTableCheckpoint(t *testing.T) {
	d := newDMSHarness(t)
	instance, source, target := d.fixture()
	task := d.task(instance, source, target)
	d.seed()

	run := d.ok("StartReplicationTask", map[string]any{"ReplicationTaskArn": task, "StartReplicationTaskType": "start-replication"})["ReplicationTask"].(map[string]any)
	stats := run["ReplicationTaskStats"].(map[string]any)
	if run["Status"] != "stopped" || run["StopReason"] != "Stop Reason FULL_LOAD_ONLY_FINISHED" || fmt.Sprint(stats["TablesLoaded"]) != "1" || fmt.Sprint(stats["TablesErrored"]) != "1" || fmt.Sprint(stats["FullLoadProgressPercent"]) != "50" {
		t.Fatalf("first run %v", run)
	}
	if _, finished := stats["FullLoadFinishDate"]; finished {
		t.Fatalf("a run with an errored table reported FullLoadFinishDate: %v", stats)
	}
	got, ok := d.object("dms-target", "out/hr/employee/LOAD00000001.csv")
	if want := "101,Smith,2014-06-04\n102,\"Lee, Ann\",2015-01-31\n103,,2016-02-29\n"; !ok || got != want {
		t.Fatalf("employee target %q, want %q", got, want)
	}
	if _, ok := d.object("dms-target", "out/hr/dept/LOAD00000001.csv"); ok {
		t.Fatal("the errored dept table wrote a target object")
	}
	states := d.tableStates(task)
	if states["employee"]["TableState"] != "Table completed" || fmt.Sprint(states["employee"]["FullLoadRows"]) != "3" || states["dept"]["TableState"] != "Table error" {
		t.Fatalf("table statistics %v", states)
	}
	if _, isNumber := states["employee"]["FullLoadEndTime"].(json.Number); !isNumber {
		t.Fatalf("FullLoadEndTime is not epoch seconds on the wire: %#v", states["employee"]["FullLoadEndTime"])
	}

	// A second start-replication is refused; the first run's checkpoint holds.
	expect(t, d.call("StartReplicationTask", map[string]any{"ReplicationTaskArn": task, "StartReplicationTaskType": "start-replication"}), 400, "InvalidResourceStateFault")

	// Fix the dept data and change the completed employee source: resume
	// loads only the table that was not completed.
	d.put("dms-source", "landing/hr/dept/LOAD001.csv", "1,1234.56\n2,9999.99\n")
	d.put("dms-source", "landing/hr/employee/LOAD002.csv", "104,Changed,2020-01-01\n")
	d.now = d.now.Add(time.Minute)
	resumed := d.ok("StartReplicationTask", map[string]any{"ReplicationTaskArn": task, "StartReplicationTaskType": "resume-processing"})["ReplicationTask"].(map[string]any)
	rs := resumed["ReplicationTaskStats"].(map[string]any)
	if fmt.Sprint(rs["TablesLoaded"]) != "2" || fmt.Sprint(rs["FullLoadProgressPercent"]) != "100" || rs["FreshStartDate"] == rs["StartDate"] {
		t.Fatalf("resume %v", resumed)
	}
	if got, _ := d.object("dms-target", "out/hr/employee/LOAD00000001.csv"); strings.Contains(got, "Changed") {
		t.Fatalf("resume-processing reloaded a completed table: %q", got)
	}
	if got, _ := d.object("dms-target", "out/hr/dept/LOAD00000001.csv"); got != "1,1234.56\n2,9999.99\n" {
		t.Fatalf("dept target %q", got)
	}

	// reload-target loads every selected table again.
	d.ok("StartReplicationTask", map[string]any{"ReplicationTaskArn": task, "StartReplicationTaskType": "reload-target"})
	if got, _ := d.object("dms-target", "out/hr/employee/LOAD00000001.csv"); !strings.Contains(got, "104,Changed") {
		t.Fatalf("reload-target kept the old employee rows: %q", got)
	}

	// The task survives a restart with its checkpoint.
	d.open()
	if states := d.tableStates(task); states["dept"]["TableState"] != "Table completed" || fmt.Sprint(states["employee"]["FullLoadRows"]) != "3" {
		t.Fatalf("after restart %v", states)
	}
}

func TestDMSRunWithoutAnyLoadedTableFailsAndWritesNothing(t *testing.T) {
	d := newDMSHarness(t)
	instance, source, target := d.fixture()
	task := d.task(instance, source, target)
	d.seed()
	d.fake.denied["write:out/hr/employee/LOAD00000001.csv"] = true
	d.put("dms-source", "landing/hr/dept/LOAD001.csv", "x,1\n")
	run := d.ok("StartReplicationTask", map[string]any{"ReplicationTaskArn": task, "StartReplicationTaskType": "start-replication"})["ReplicationTask"].(map[string]any)
	if run["Status"] != "failed" || run["StopReason"] != "Stop Reason FATAL_ERROR" || !strings.Contains(str(run["LastFailureMessage"]), "Access denied") {
		t.Fatalf("run %v", run)
	}
	if n := d.count("dms_fake_objects WHERE bucket='dms-target'"); n != 0 {
		t.Fatalf("a failed run wrote %d target objects", n)
	}
	// Nothing selected is a failure too.
	d.ok("ModifyReplicationTask", map[string]any{"ReplicationTaskArn": task,
		"TableMappings": `{"rules":[{"rule-type":"selection","rule-id":"1","rule-name":"n","object-locator":{"schema-name":"sales","table-name":"%"},"rule-action":"include"}]}`})
	run = d.ok("StartReplicationTask", map[string]any{"ReplicationTaskArn": task, "StartReplicationTaskType": "reload-target"})["ReplicationTask"].(map[string]any)
	if run["Status"] != "failed" || !strings.Contains(str(run["LastFailureMessage"]), "No tables were selected") {
		t.Fatalf("empty selection %v", run)
	}
}

func TestDMSSelectionRulesExcludeAndOrderTables(t *testing.T) {
	defs, err := dmsParseTables(dmsDefinition())
	if err != nil {
		t.Fatal(err)
	}
	rules, err := dmsParseMappings(`{"rules":[
 {"rule-type":"selection","rule-id":"1","rule-name":"a","object-locator":{"schema-name":"hr","table-name":"%"},"rule-action":"include"},
 {"rule-type":"selection","rule-id":"2","rule-name":"b","object-locator":{"schema-name":"hr","table-name":"dept"},"rule-action":"include","load-order":5}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := dmsSelect(defs, rules); len(got) != 2 || got[0].Name != "dept" {
		t.Fatalf("load-order: %v", got)
	}
	rules, _ = dmsParseMappings(`{"rules":[
 {"rule-type":"selection","rule-id":"1","rule-name":"a","object-locator":{"schema-name":"h%","table-name":"%"},"rule-action":"include"},
 {"rule-type":"selection","rule-id":"2","rule-name":"b","object-locator":{"schema-name":"hr","table-name":"emp%"},"rule-action":"exclude"}]}`)
	if got := dmsSelect(defs, rules); len(got) != 1 || got[0].Name != "dept" {
		t.Fatalf("exclude: %v", got)
	}
	rules, _ = dmsParseMappings(`{"rules":[{"rule-type":"selection","rule-id":"1","rule-name":"a","object-locator":{"schema-name":"hr","table-name":"e.ployee"},"rule-action":"include"}]}`)
	if got := dmsSelect(defs, rules); len(got) != 0 {
		t.Fatalf("a dot matched as a wildcard: %v", got)
	}
}

func TestDMSTargetSettingsShapeTheCSV(t *testing.T) {
	def := dmsTableDef{Schema: "hr", Name: "t", Columns: []dmsColumn{{Name: "a", Type: "STRING", Length: 9}, {Name: "b", Type: "INT4"}}}
	one, two := "x;y", "7"
	rows := [][]*string{{&one, &two}, {nil, &two}}
	got := string(dmsTarget(def, map[string]any{"CsvDelimiter": ";", "AddColumnName": true, "CsvNullValue": "NULL"}, rows))
	if got != "a;b\n\"x;y\";7\nNULL;7\n" {
		t.Fatalf("header and null: %q", got)
	}
	got = string(dmsTarget(def, map[string]any{"CsvDelimiter": ",", "IncludeOpForFullLoad": true}, rows))
	if got != "I,x;y,7\nI,,7\n" {
		t.Fatalf("operation column: %q", got)
	}
}

func TestDMSSourceRowsHonourHeaderNullAndTypes(t *testing.T) {
	def := dmsTableDef{Columns: []dmsColumn{{Name: "id", Type: "UINT1"}, {Name: "v", Type: "STRING", Length: 3}}}
	settings := map[string]any{"CsvDelimiter": "|", "IgnoreHeaderRows": int64(1), "CsvNullValue": `\N`}
	rows, err := dmsRows(def, settings, "b", []DMSObject{{Key: "k", Data: []byte("id|v\n1|\n2|\\N\n")}})
	if err != nil || len(rows) != 2 || rows[0][1] == nil || *rows[0][1] != "" || rows[1][1] != nil {
		t.Fatalf("rows %v %v", rows, err)
	}
	for name, data := range map[string]string{
		"out of range":   "256|a\n",
		"too long":       "1|abcd\n",
		"column count":   "1\n",
		"bare quote":     "1|a\"b\n",
		"byte order":     "\xef\xbb\xbf1|a\n",
		"carriage":       "1|a\r\n",
		"nul":            "1|a\x00\n",
		"invalid utf8":   "1|\xff\n",
		"header kept":    "1|a\n",
		"negative uint1": "-1|a\n",
	} {
		s := settings
		switch name {
		case "header kept":
			s = map[string]any{"CsvDelimiter": "|"}
			data = "id|v\n"
		case "byte order":
		default:
			data = "id|v\n" + data
		}
		if _, err := dmsRows(def, s, "b", []DMSObject{{Key: "k", Data: []byte(data)}}); err == nil {
			t.Errorf("%s: accepted %q", name, data)
		}
	}
}

func TestDMSColumnTypesRefuseValuesOutsideTheirRange(t *testing.T) {
	cases := []struct {
		col      dmsColumn
		ok, fail []string
	}{
		{dmsColumn{Type: "INT1"}, []string{"-128", "127"}, []string{"128", "1.0"}},
		{dmsColumn{Type: "INT2"}, []string{"32767"}, []string{"32768"}},
		{dmsColumn{Type: "INT4"}, []string{"-2147483648"}, []string{"2147483648"}},
		{dmsColumn{Type: "INT8"}, []string{"-9223372036854775808"}, []string{"9223372036854775808"}},
		{dmsColumn{Type: "UINT2"}, []string{"65535"}, []string{"65536"}},
		{dmsColumn{Type: "UINT4"}, []string{"4294967295"}, []string{"4294967296"}},
		{dmsColumn{Type: "UINT8"}, []string{"18446744073709551615"}, []string{"18446744073709551616"}},
		{dmsColumn{Type: "REAL4"}, []string{"1.5", "-3e5"}, []string{"1e39", "NaN", "0x1p3", "1_0"}},
		{dmsColumn{Type: "REAL8"}, []string{"1e300"}, []string{"1e400", "Inf"}},
		{dmsColumn{Type: "NUMERIC", Precision: 5, Scale: 2}, []string{"123.45", "-0001.5", "999"}, []string{"1234.5", "1.234", "1.", ".5", "1e2"}},
		{dmsColumn{Type: "STRING", Length: 3}, []string{"abc"}, []string{"abcd"}},
		{dmsColumn{Type: "BOOLEAN"}, []string{"TRUE", "0"}, []string{"yes", "2"}},
		{dmsColumn{Type: "DATE"}, []string{"2024-02-29"}, []string{"2023-02-29", "2024-2-1"}},
		{dmsColumn{Type: "DATETIME"}, []string{"2024-02-29 23:59:59", "2024-02-29 23:59:59.123456789"}, []string{"2024-02-29T23:59:59", "2024-02-29 24:00:00", "2024-02-29 23:59:59.1234567890"}},
	}
	for _, c := range cases {
		for _, v := range c.ok {
			if !dmsCheckValue(c.col, v) {
				t.Errorf("%s refused %q", c.col.Type, v)
			}
		}
		for _, v := range c.fail {
			if dmsCheckValue(c.col, v) {
				t.Errorf("%s accepted %q", c.col.Type, v)
			}
		}
	}
}

func TestDMSTableDefinitionAndMappingsRefuseWhatTheRunCannotHonour(t *testing.T) {
	col := `{"ColumnName":"a","ColumnType":"INT4"}`
	table := func(columns string, extra string) string {
		return `{"TableCount":1,"Tables":[{"TableName":"t","TablePath":"s/t/","TableOwner":"s","TableColumnsTotal":1,"TableColumns":[` + columns + `]` + extra + `}]}`
	}
	if _, err := dmsParseTables(table(col, "")); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"trailing":        table(col, "") + "]",
		"count mismatch":  `{"TableCount":2,"Tables":[]}`,
		"columns total":   strings.Replace(table(col, ""), `"TableColumnsTotal":1`, `"TableColumnsTotal":2`, 1),
		"unknown key":     table(col, `,"Extra":1`),
		"time":            table(`{"ColumnName":"a","ColumnType":"TIME"}`, ""),
		"undocumented":    table(`{"ColumnName":"a","ColumnType":"VARCHAR"}`, ""),
		"string length":   table(`{"ColumnName":"a","ColumnType":"STRING"}`, ""),
		"numeric scale":   table(`{"ColumnName":"a","ColumnType":"NUMERIC","ColumnPrecision":"3","ColumnScale":"4"}`, ""),
		"numeric max":     table(`{"ColumnName":"a","ColumnType":"NUMERIC","ColumnPrecision":"39"}`, ""),
		"precision":       table(`{"ColumnName":"a","ColumnType":"INT4","ColumnPrecision":"3"}`, ""),
		"scale only":      table(`{"ColumnName":"a","ColumnType":"INT4","ColumnScale":"3"}`, ""),
		"date format":     table(`{"ColumnName":"a","ColumnType":"DATE","ColumnDateFormat":"YYYYMMDD"}`, ""),
		"nullable":        table(`{"ColumnName":"a","ColumnType":"INT4","ColumnNullable":"maybe"}`, ""),
		"duplicate col":   strings.Replace(table(col+","+col, ""), `"TableColumnsTotal":1`, `"TableColumnsTotal":2`, 1),
		"slash name":      strings.Replace(table(col, ""), `"TableName":"t"`, `"TableName":"a/b"`, 1),
		"absolute path":   strings.Replace(table(col, ""), `"TablePath":"s/t/"`, `"TablePath":"/s/t/"`, 1),
		"control in name": strings.Replace(table(col, ""), `"TableOwner":"s"`, `"TableOwner":"s\u0001"`, 1),
		"too many tables": `{"TableCount":11,"Tables":[` + strings.Repeat(`{},`, 10) + `{}]}`,
	} {
		if _, err := dmsParseTables(text); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	rule := func(body string) string {
		return `{"rules":[{"rule-type":"selection","rule-id":"1","rule-name":"r","object-locator":{"schema-name":"s","table-name":"%"},"rule-action":"include"` + body + `}]}`
	}
	if _, err := dmsParseMappings(rule("")); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"transformation": `{"rules":[{"rule-type":"transformation","rule-id":"1","rule-name":"r"}]}`,
		"exclude only":   strings.Replace(rule(""), `"include"`, `"exclude"`, 1),
		"filters":        rule(`,"filters":[]`),
		"bad action":     strings.Replace(rule(""), `"include"`, `"keep"`, 1),
		"load order":     rule(`,"load-order":0`),
		"text id":        strings.Replace(rule(""), `"rule-id":"1"`, `"rule-id":"one"`, 1),
		"explicit wild":  strings.Replace(rule(""), `"include"`, `"explicit"`, 1),
		"view":           strings.Replace(rule(""), `"table-name":"%"`, `"table-name":"%","table-type":"view"`, 1),
		"other key":      `{"rules":[],"x":1}`,
		"no rules":       `{"rules":[]}`,
		"nul":            "{\"rules\":[]}\x00",
		"duplicate id":   `{"rules":[{"rule-type":"selection","rule-id":"1","rule-name":"a","object-locator":{"schema-name":"s","table-name":"%"},"rule-action":"include"},{"rule-type":"selection","rule-id":"1","rule-name":"b","object-locator":{"schema-name":"s","table-name":"%"},"rule-action":"include"}]}`,
	} {
		if _, err := dmsParseMappings(text); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestDMSRefusedRequestsChangeNothing(t *testing.T) {
	d := newDMSHarness(t)
	instance, source, target := d.fixture()
	s3 := func(extra map[string]any) map[string]any {
		s := map[string]any{"ServiceAccessRoleArn": dmsRole, "BucketName": "dms-target"}
		for k, v := range extra {
			s[k] = v
		}
		return map[string]any{"EndpointIdentifier": "t2", "EndpointType": "target", "EngineName": "s3", "S3Settings": s}
	}
	for name, input := range map[string]map[string]any{
		"engine":          {"EndpointIdentifier": "m", "EndpointType": "source", "EngineName": "mysql", "ServerName": "db", "Port": 3306},
		"identifier":      s3(nil),
		"password":        s3(map[string]any{}),
		"parquet":         s3(map[string]any{"DataFormat": "parquet"}),
		"gzip":            s3(map[string]any{"CompressionType": "gzip"}),
		"row delimiter":   s3(map[string]any{"CsvRowDelimiter": ";"}),
		"delimiter":       s3(map[string]any{"CsvDelimiter": "ab"}),
		"quote delimiter": s3(map[string]any{"CsvDelimiter": "\""}),
		"rfc4180 off":     s3(map[string]any{"Rfc4180": false}),
		"header and op":   s3(map[string]any{"AddColumnName": true, "IncludeOpForFullLoad": true}),
		"date partition":  s3(map[string]any{"DatePartitionEnabled": true}),
		"source setting":  s3(map[string]any{"IgnoreHeaderRows": 1}),
		"bucket":          s3(map[string]any{"BucketName": "Bad_Bucket"}),
		"role":            s3(map[string]any{"ServiceAccessRoleArn": "arn:aws:iam::000000000000:user/x"}),
		"other account":   s3(map[string]any{"ServiceAccessRoleArn": "arn:aws:iam::111111111111:role/x"}),
		"null value":      s3(map[string]any{"CsvNullValue": "a,b"}),
		"folder nul":      s3(map[string]any{"BucketFolder": "a\x00b"}),
		"folder empty":    s3(map[string]any{"BucketFolder": "a//b"}),
		"tags": func() map[string]any {
			m := s3(nil)
			m["EndpointIdentifier"] = "x"
			m["Tags"] = []any{map[string]any{"Key": "k", "Value": "v"}}
			return m
		}(),
		"ssl": func() map[string]any { m := s3(nil); m["EndpointIdentifier"] = "x"; m["SslMode"] = "require"; return m }(),
		"definition": func() map[string]any {
			m := s3(nil)
			m["EndpointIdentifier"] = "x"
			m["ExternalTableDefinition"] = dmsDefinition()
			return m
		}(),
		"no definition":   {"EndpointIdentifier": "x", "EndpointType": "source", "EngineName": "s3", "S3Settings": map[string]any{"ServiceAccessRoleArn": dmsRole, "BucketName": "dms-source"}},
		"differs":         {"EndpointIdentifier": "x", "EndpointType": "target", "EngineName": "s3", "ServiceAccessRoleArn": dmsRole + "2", "S3Settings": map[string]any{"ServiceAccessRoleArn": dmsRole, "BucketName": "b12"}},
		"double hyphen":   func() map[string]any { m := s3(nil); m["EndpointIdentifier"] = "a--b"; return m }(),
		"trailing hyphen": func() map[string]any { m := s3(nil); m["EndpointIdentifier"] = "ab-"; return m }(),
		"digit first":     func() map[string]any { m := s3(nil); m["EndpointIdentifier"] = "1ab"; return m }(),
		"long identifier": func() map[string]any { m := s3(nil); m["EndpointIdentifier"] = strings.Repeat("a", 256); return m }(),
		"resource id": func() map[string]any {
			m := s3(nil)
			m["EndpointIdentifier"] = "x"
			m["ResourceIdentifier"] = strings.Repeat("a", 32)
			return m
		}(),
	} {
		if name == "identifier" {
			input["EndpointIdentifier"] = "dst" // already exists
			expect(t, d.call("CreateEndpoint", input), 400, "ResourceAlreadyExistsFault")
			continue
		}
		if name == "password" {
			input["EndpointIdentifier"] = "x"
			input["Password"] = "p"
		}
		r := d.call("CreateEndpoint", input)
		if r.status != 400 || r.code() != "ValidationException" {
			t.Errorf("%s: %d %s %s", name, r.status, r.code(), r.raw)
		}
	}
	if n := d.count("aws_dms_endpoints"); n != 2 {
		t.Fatalf("refused endpoints were stored: %d", n)
	}
	task := map[string]any{"ReplicationTaskIdentifier": "t", "SourceEndpointArn": source, "TargetEndpointArn": target, "ReplicationInstanceArn": instance,
		"MigrationType": "full-load", "TableMappings": dmsAllTables}
	with := func(k string, v any) map[string]any {
		m := map[string]any{}
		for key, value := range task {
			m[key] = value
		}
		if v == nil {
			delete(m, k)
		} else {
			m[k] = v
		}
		return m
	}
	for name, c := range map[string]struct {
		input map[string]any
		code  string
	}{
		"cdc":          {with("MigrationType", "cdc"), "ValidationException"},
		"both":         {with("MigrationType", "full-load-and-cdc"), "ValidationException"},
		"settings":     {with("ReplicationTaskSettings", `{"Logging":{"EnableLogging":true}}`), "ValidationException"},
		"cdc start":    {with("CdcStartPosition", "checkpoint:x"), "ValidationException"},
		"task data":    {with("TaskData", "{}"), "ValidationException"},
		"swapped":      {with("SourceEndpointArn", target), "ValidationException"},
		"no instance":  {with("ReplicationInstanceArn", strings.Replace(instance, "rep:", "rep:X", 1)), "ResourceNotFoundFault"},
		"no endpoint":  {with("TargetEndpointArn", target+"X"), "ResourceNotFoundFault"},
		"other region": {with("SourceEndpointArn", strings.Replace(source, "us-east-1", "ap-northeast-1", 1)), "ResourceNotFoundFault"},
		"bad mappings": {with("TableMappings", "{}"), "ValidationException"},
	} {
		expect(t, d.call("CreateReplicationTask", c.input), 400, c.code)
		_ = name
	}
	if n := d.count("aws_dms_tasks"); n != 0 {
		t.Fatalf("refused tasks were stored: %d", n)
	}
	taskARN := d.task(instance, source, target)
	expect(t, d.call("DeleteEndpoint", map[string]any{"EndpointArn": source}), 400, "InvalidResourceStateFault")
	expect(t, d.call("DeleteReplicationInstance", map[string]any{"ReplicationInstanceArn": instance}), 400, "InvalidResourceStateFault")
	expect(t, d.call("StopReplicationTask", map[string]any{"ReplicationTaskArn": taskARN}), 400, "InvalidResourceStateFault")
	expect(t, d.call("ModifyReplicationTask", map[string]any{"ReplicationTaskArn": taskARN, "MigrationType": "cdc"}), 400, "ValidationException")
	expect(t, d.call("StartReplicationTask", map[string]any{"ReplicationTaskArn": taskARN, "StartReplicationTaskType": "start-replication", "CdcStopPosition": "server_time:2026-01-01T00:00:00"}), 400, "ValidationException")
	if n := d.count("aws_dms_endpoints") + d.count("aws_dms_instances"); n != 3 {
		t.Fatalf("refused deletes removed rows: %d", n)
	}
	for name, input := range map[string]map[string]any{
		"class":   {"ReplicationInstanceIdentifier": "r2", "ReplicationInstanceClass": "m5.large"},
		"version": {"ReplicationInstanceIdentifier": "r2", "ReplicationInstanceClass": "dms.t3.small", "EngineVersion": "3.6.0"},
		"multiaz": {"ReplicationInstanceIdentifier": "r2", "ReplicationInstanceClass": "dms.t3.small", "MultiAZ": true},
		"subnet":  {"ReplicationInstanceIdentifier": "r2", "ReplicationInstanceClass": "dms.t3.small", "ReplicationSubnetGroupIdentifier": "g"},
		"storage": {"ReplicationInstanceIdentifier": "r2", "ReplicationInstanceClass": "dms.t3.small", "AllocatedStorage": 30001},
		"ident":   {"ReplicationInstanceIdentifier": strings.Repeat("r", 64), "ReplicationInstanceClass": "dms.t3.small"},
	} {
		if r := d.call("CreateReplicationInstance", input); r.status != 400 {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	expect(t, d.call("CreateReplicationInstance", map[string]any{"ReplicationInstanceIdentifier": "REP1", "ReplicationInstanceClass": "dms.t3.small"}), 400, "ResourceAlreadyExistsFault")
	if n := d.count("aws_dms_instances"); n != 1 {
		t.Fatalf("refused instances were stored: %d", n)
	}
}

func TestDMSDescribeOperationsFilterPageAndReportNoMatch(t *testing.T) {
	d := newDMSHarness(t)
	expect(t, d.call("DescribeEndpoints", map[string]any{}), 400, "ResourceNotFoundFault")
	for i := 0; i < 21; i++ {
		d.ok("CreateEndpoint", map[string]any{"EndpointIdentifier": fmt.Sprintf("e%02d", i), "EndpointType": "target", "EngineName": "s3",
			"S3Settings": map[string]any{"ServiceAccessRoleArn": dmsRole, "BucketName": "dms-target"}})
	}
	first := d.ok("DescribeEndpoints", map[string]any{"MaxRecords": 20})
	marker := str(first["Marker"])
	if len(first["Endpoints"].([]any)) != 20 || marker == "" {
		t.Fatalf("first page %v", first)
	}
	second := d.ok("DescribeEndpoints", map[string]any{"MaxRecords": 20, "Marker": marker})
	if items := second["Endpoints"].([]any); len(items) != 1 || items[0].(map[string]any)["EndpointIdentifier"] != "e20" || second["Marker"] != nil {
		t.Fatalf("second page %v", second)
	}
	expect(t, d.call("DescribeEndpoints", map[string]any{"MaxRecords": 20, "Marker": marker, "Filters": []any{map[string]any{"Name": "endpoint-type", "Values": []any{"target"}}}}), 400, "ValidationException")
	expect(t, d.call("DescribeEndpoints", map[string]any{"Marker": "garbage"}), 400, "ValidationException")
	expect(t, d.call("DescribeEndpoints", map[string]any{"MaxRecords": 19}), 400, "ValidationException")
	expect(t, d.call("DescribeEndpoints", map[string]any{"MaxRecords": 101}), 400, "ValidationException")
	expect(t, d.call("DescribeEndpoints", map[string]any{"Filters": []any{map[string]any{"Name": "status", "Values": []any{"active"}}}}), 400, "ValidationException")
	byID := d.ok("DescribeEndpoints", map[string]any{"Filters": []any{map[string]any{"Name": "endpoint-id", "Values": []any{"e03", "e04"}}}})
	if len(byID["Endpoints"].([]any)) != 2 {
		t.Fatalf("endpoint-id filter %v", byID)
	}
	expect(t, d.call("DescribeEndpoints", map[string]any{"Filters": []any{map[string]any{"Name": "endpoint-type", "Values": []any{"source"}}}}), 400, "ResourceNotFoundFault")
	expect(t, d.call("DescribeEndpoints", map[string]any{"Filters": []any{map[string]any{"Name": "engine-name", "Values": []any{"mysql"}}}}), 400, "ResourceNotFoundFault")
	expect(t, d.call("DescribeEndpoints", map[string]any{"Filters": []any{map[string]any{"Name": "endpoint-arn", "Values": []any{}}}}), 400, "ResourceNotFoundFault")
	// Region isolation: the other Region sees nothing.
	expect(t, d.in("ap-northeast-1", "DescribeEndpoints", map[string]any{}), 400, "ResourceNotFoundFault")
}

func TestDMSTaskFiltersMatchEveryDocumentedName(t *testing.T) {
	d := newDMSHarness(t)
	instance, source, target := d.fixture()
	task := d.task(instance, source, target)
	f := func(name, value string) reply {
		return d.call("DescribeReplicationTasks", map[string]any{"Filters": []any{map[string]any{"Name": name, "Values": []any{value}}}})
	}
	for name, value := range map[string]string{"replication-task-arn": task, "replication-task-id": "load-hr", "migration-type": "full-load",
		"endpoint-arn": target, "replication-instance-arn": instance} {
		expect(t, f(name, value), 200, "")
		expect(t, f(name, "nope"), 400, "ResourceNotFoundFault")
	}
	expect(t, f("endpoint-arn", source), 200, "")
	without := d.ok("ModifyReplicationTask", map[string]any{"ReplicationTaskArn": task, "ReplicationTaskSettings": "{}"})
	if without["ReplicationTask"].(map[string]any)["ReplicationTaskSettings"] != "{}" {
		t.Fatalf("settings not stored: %v", without)
	}
	listed := d.ok("DescribeReplicationTasks", map[string]any{"WithoutSettings": true})["ReplicationTasks"].([]any)[0].(map[string]any)
	if _, has := listed["ReplicationTaskSettings"]; has {
		t.Fatalf("WithoutSettings returned settings: %v", listed)
	}
	instances := func(name, value string) reply {
		return d.call("DescribeReplicationInstances", map[string]any{"Filters": []any{map[string]any{"Name": name, "Values": []any{value}}}})
	}
	for name, value := range map[string]string{"replication-instance-arn": instance, "replication-instance-id": "rep1", "replication-instance-class": "dms.t3.medium", "engine-version": "3.5.4"} {
		expect(t, instances(name, value), 200, "")
		expect(t, instances(name, "x"), 400, "ResourceNotFoundFault")
	}
	got := d.ok("DescribeReplicationInstances", map[string]any{})["ReplicationInstances"].([]any)[0].(map[string]any)
	if got["ReplicationInstanceIdentifier"] != "rep1" || got["ReplicationInstanceStatus"] != "available" || got["AutoMinorVersionUpgrade"] != true || got["PubliclyAccessible"] != true {
		t.Fatalf("instance defaults %v", got)
	}
	if _, isNumber := got["InstanceCreateTime"].(json.Number); !isNumber {
		t.Fatalf("InstanceCreateTime wire type %#v", got["InstanceCreateTime"])
	}
}

func TestDMSAuthorizationPrecedesDisclosureAndChange(t *testing.T) {
	d := newDMSHarness(t)
	instance, source, target := d.fixture()
	for _, decision := range []string{"explicit-deny", "implicitDeny"} {
		d.decisions["dms:CreateEndpoint"] = decision
		r := d.call("CreateEndpoint", map[string]any{"EndpointIdentifier": "z", "EndpointType": "target", "EngineName": "s3",
			"S3Settings": map[string]any{"ServiceAccessRoleArn": dmsRole, "BucketName": "dms-target"}})
		expect(t, r, 403, "AccessDeniedException")
		delete(d.decisions, "dms:CreateEndpoint")
		d.decisions["iam:PassRole "+dmsRole] = decision
		expect(t, d.call("CreateEndpoint", map[string]any{"EndpointIdentifier": "z", "EndpointType": "target", "EngineName": "s3",
			"S3Settings": map[string]any{"ServiceAccessRoleArn": dmsRole, "BucketName": "dms-target"}}), 403, "AccessDeniedException")
		expect(t, d.call("ModifyEndpoint", map[string]any{"EndpointArn": target, "ServiceAccessRoleArn": dmsRole}), 403, "AccessDeniedException")
		delete(d.decisions, "iam:PassRole "+dmsRole)
		// Denied on one of the three resources CreateReplicationTask names.
		d.decisions["dms:CreateReplicationTask "+target] = decision
		expect(t, d.call("CreateReplicationTask", map[string]any{"ReplicationTaskIdentifier": "t", "SourceEndpointArn": source, "TargetEndpointArn": target,
			"ReplicationInstanceArn": instance, "MigrationType": "full-load", "TableMappings": dmsAllTables}), 403, "AccessDeniedException")
		delete(d.decisions, "dms:CreateReplicationTask "+target)
	}
	if d.count("aws_dms_endpoints") != 2 || d.count("aws_dms_tasks") != 0 {
		t.Fatal("a denied request changed state")
	}
	// A denied caller learns nothing about whether a resource exists.
	d.decisions["dms:DeleteEndpoint"] = "explicit-deny"
	expect(t, d.call("DeleteEndpoint", map[string]any{"EndpointArn": target}), 403, "AccessDeniedException")
	expect(t, d.call("DeleteEndpoint", map[string]any{"EndpointArn": target + "X"}), 403, "AccessDeniedException")
	delete(d.decisions, "dms:DeleteEndpoint")
	task := d.task(instance, source, target)
	d.seed()
	d.decisions["dms:StartReplicationTask"] = "explicit-deny"
	expect(t, d.call("StartReplicationTask", map[string]any{"ReplicationTaskArn": task, "StartReplicationTaskType": "start-replication"}), 403, "AccessDeniedException")
	if d.fake.reads != 0 || d.count("dms_fake_objects WHERE bucket='dms-target'") != 0 {
		t.Fatal("a denied start read or wrote S3")
	}
	delete(d.decisions, "dms:StartReplicationTask")
	d.decisions["dms:DescribeTableStatistics"] = "explicit-deny"
	expect(t, d.call("DescribeTableStatistics", map[string]any{"ReplicationTaskArn": task}), 403, "AccessDeniedException")
	delete(d.decisions, "dms:DescribeTableStatistics")
	// Allowed: every listed action was evaluated on the right resource.
	d.policy.calls = nil
	d.ok("StartReplicationTask", map[string]any{"ReplicationTaskArn": task, "StartReplicationTaskType": "start-replication"})
	if len(d.policy.calls) != 1 || d.policy.calls[0] != "simulator-admin dms:StartReplicationTask "+task {
		t.Fatalf("authorization calls %v", d.policy.calls)
	}
}

func TestDMSUnboundOperationsAnswerNotImplemented(t *testing.T) {
	d := newDMSHarness(t)
	for _, op := range []string{"TestConnection", "ReloadTables", "AddTagsToResource", "CreateDataMigration", "ModifyReplicationInstance", "MoveReplicationTask"} {
		expect(t, d.call(op, map[string]any{}), 501, "UnknownOperationException")
	}
}

func TestDMSIdentifiersRegionsAndLimits(t *testing.T) {
	d := newDMSHarness(t)
	instance, source, target := d.fixture()
	// An ARN of this Region sent to another Region is not found there.
	expect(t, d.in("ap-northeast-1", "DeleteEndpoint", map[string]any{"EndpointArn": source}), 400, "ResourceNotFoundFault")
	expect(t, d.in("ap-northeast-1", "DescribeTableStatistics", map[string]any{"ReplicationTaskArn": strings.Replace(source, "endpoint", "task", 1)}), 400, "ResourceNotFoundFault")
	// The same identifiers can be used in another Region.
	r := d.in("ap-northeast-1", "CreateEndpoint", map[string]any{"EndpointIdentifier": "src", "EndpointType": "target", "EngineName": "s3", "ResourceIdentifier": "Tokyo-1",
		"S3Settings": map[string]any{"ServiceAccessRoleArn": dmsRole, "BucketName": "dms-target"}})
	expect(t, r, 200, "")
	if arn := str(r.body["Endpoint"].(map[string]any)["EndpointArn"]); arn != "arn:aws:dms:ap-northeast-1:000000000000:endpoint:Tokyo-1" {
		t.Fatalf("ResourceIdentifier ARN %s", arn)
	}
	// Documented quotas count inside the write transaction.
	for i := 0; i < dmsMaxInstances-1; i++ {
		inject(t, d.db, fmt.Sprintf("INSERT INTO aws_dms_instances(region,ident,arn,doc) VALUES('us-east-1','i%d','arn:i%d','{}')", i, i))
	}
	expect(t, d.call("CreateReplicationInstance", map[string]any{"ReplicationInstanceIdentifier": "one-more", "ReplicationInstanceClass": "dms.t3.small"}), 400, "ResourceQuotaExceededFault")
	expect(t, d.in("ap-northeast-1", "CreateReplicationInstance", map[string]any{"ReplicationInstanceIdentifier": "one-more", "ReplicationInstanceClass": "dms.t3.small"}), 200, "")
	var instSeq, srcSeq, dstSeq int64
	_ = d.db.QueryRow("SELECT seq FROM aws_dms_instances WHERE arn=?", instance).Scan(&instSeq)
	_ = d.db.QueryRow("SELECT seq FROM aws_dms_endpoints WHERE arn=?", source).Scan(&srcSeq)
	_ = d.db.QueryRow("SELECT seq FROM aws_dms_endpoints WHERE arn=?", target).Scan(&dstSeq)
	for i := 0; i < dmsMaxTasksPerInstance; i++ {
		inject(t, d.db, fmt.Sprintf("INSERT INTO aws_dms_tasks(region,ident,arn,instance,source,target,doc) VALUES('us-east-1','t%d','arn:t%d',%d,%d,%d,'{}')", i, i, instSeq, srcSeq, dstSeq))
	}
	expect(t, d.call("CreateReplicationTask", map[string]any{"ReplicationTaskIdentifier": "extra", "SourceEndpointArn": source, "TargetEndpointArn": target,
		"ReplicationInstanceArn": instance, "MigrationType": "full-load", "TableMappings": dmsAllTables}), 400, "ResourceQuotaExceededFault")
	inject(t, d.db, "DELETE FROM aws_dms_tasks")
	for i := 0; i < dmsMaxConfigs; i++ {
		inject(t, d.db, fmt.Sprintf("INSERT INTO aws_dms_configs(region,ident,arn,source,target,doc,replication) VALUES('us-east-1','c%d','arn:c%d',%d,%d,'{}','{}')", i, i, srcSeq, dstSeq))
	}
	expect(t, d.call("CreateReplicationConfig", map[string]any{"ReplicationConfigIdentifier": "extra", "SourceEndpointArn": source, "TargetEndpointArn": target,
		"ComputeConfig": map[string]any{"MaxCapacityUnits": 2}, "ReplicationType": "full-load", "TableMappings": dmsAllTables}), 400, "ResourceQuotaExceededFault")
	inject(t, d.db, "DELETE FROM aws_dms_configs")
	for i := 0; i < dmsMaxEndpoints-2; i++ {
		inject(t, d.db, fmt.Sprintf("INSERT INTO aws_dms_endpoints(region,ident,arn,doc) VALUES('us-east-1','x%d','arn:x%d','{}')", i, i))
	}
	expect(t, d.call("CreateEndpoint", map[string]any{"EndpointIdentifier": "last", "EndpointType": "target", "EngineName": "s3",
		"S3Settings": map[string]any{"ServiceAccessRoleArn": dmsRole, "BucketName": "dms-target"}}), 400, "ResourceQuotaExceededFault")
	for i := 0; i < dmsMaxTasks; i++ {
		inject(t, d.db, fmt.Sprintf("INSERT INTO aws_dms_tasks(region,ident,arn,instance,source,target,doc) VALUES('us-east-1','q%d','arn:q%d',%d,%d,%d,'{}')", i, i, i%dmsMaxInstances+1, srcSeq, dstSeq))
	}
	expect(t, d.call("CreateReplicationTask", map[string]any{"ReplicationTaskIdentifier": "extra", "SourceEndpointArn": source, "TargetEndpointArn": target,
		"ReplicationInstanceArn": instance, "MigrationType": "full-load", "TableMappings": dmsAllTables}), 400, "ResourceQuotaExceededFault")
}

func TestDMSServerlessReplicationRunsOnceThenReloads(t *testing.T) {
	d := newDMSHarness(t)
	_, source, target := d.fixture()
	d.seed()
	d.put("dms-source", "landing/hr/dept/LOAD001.csv", "1,1.5\n")
	base := map[string]any{"ReplicationConfigIdentifier": "hr-serverless", "SourceEndpointArn": source, "TargetEndpointArn": target,
		"ComputeConfig": map[string]any{"MaxCapacityUnits": 4}, "ReplicationType": "full-load", "TableMappings": dmsAllTables}
	for name, change := range map[string]map[string]any{
		"dcu":      {"ComputeConfig": map[string]any{"MaxCapacityUnits": 3}},
		"min":      {"ComputeConfig": map[string]any{"MaxCapacityUnits": 2, "MinCapacityUnits": 4}},
		"kms":      {"ComputeConfig": map[string]any{"MaxCapacityUnits": 2, "KmsKeyId": "k"}},
		"cdc":      {"ReplicationType": "cdc"},
		"settings": {"ReplicationSettings": `{"a":1}`},
		"supp":     {"SupplementalSettings": "{}"},
		"ident":    {"ReplicationConfigIdentifier": "-x"},
	} {
		input := map[string]any{}
		for k, v := range base {
			input[k] = v
		}
		for k, v := range change {
			input[k] = v
		}
		if r := d.call("CreateReplicationConfig", input); r.status != 400 {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	config := d.ok("CreateReplicationConfig", base)["ReplicationConfig"].(map[string]any)
	arn := str(config["ReplicationConfigArn"])
	if fmt.Sprint(config["ComputeConfig"].(map[string]any)["MinCapacityUnits"]) != "1" {
		t.Fatalf("MinCapacityUnits default %v", config)
	}
	expect(t, d.call("CreateReplicationConfig", base), 400, "ResourceAlreadyExistsFault")
	expect(t, d.call("DeleteEndpoint", map[string]any{"EndpointArn": target}), 400, "InvalidResourceStateFault")
	rep := d.ok("DescribeReplications", map[string]any{})["Replications"].([]any)[0].(map[string]any)
	if rep["Status"] != "created" || rep["ReplicationConfigArn"] != arn {
		t.Fatalf("created replication %v", rep)
	}
	expect(t, d.call("StartReplication", map[string]any{"ReplicationConfigArn": arn, "StartReplicationType": "reload-target"}), 400, "InvalidResourceStateFault")
	expect(t, d.call("StartReplication", map[string]any{"ReplicationConfigArn": arn, "StartReplicationType": "resume-processing"}), 400, "ValidationException")
	expect(t, d.call("StartReplication", map[string]any{"ReplicationConfigArn": arn, "StartReplicationType": "go"}), 400, "ValidationException")
	d.ok("ModifyReplicationConfig", map[string]any{"ReplicationConfigArn": arn, "ComputeConfig": map[string]any{"MaxCapacityUnits": 8, "MultiAZ": true}})
	started := d.ok("StartReplication", map[string]any{"ReplicationConfigArn": arn, "StartReplicationType": "start-replication"})["Replication"].(map[string]any)
	if started["Status"] != "stopped" || started["StopReason"] != "Stop Reason FULL_LOAD_ONLY_FINISHED" || fmt.Sprint(started["ReplicationStats"].(map[string]any)["TablesLoaded"]) != "2" {
		t.Fatalf("started %v", started)
	}
	if got, _ := d.object("dms-target", "out/hr/dept/LOAD00000001.csv"); got != "1,1.5\n" {
		t.Fatalf("dept %q", got)
	}
	expect(t, d.call("StartReplication", map[string]any{"ReplicationConfigArn": arn, "StartReplicationType": "start-replication"}), 400, "InvalidResourceStateFault")
	expect(t, d.call("StopReplication", map[string]any{"ReplicationConfigArn": arn}), 400, "InvalidResourceStateFault")
	expect(t, d.call("ModifyReplicationConfig", map[string]any{"ReplicationConfigArn": arn, "TableMappings": dmsAllTables}), 400, "InvalidResourceStateFault")
	stats := d.ok("DescribeReplicationTableStatistics", map[string]any{"ReplicationConfigArn": arn, "Filters": []any{map[string]any{"Name": "table-state", "Values": []any{"Table completed"}}}})
	if len(stats["ReplicationTableStatistics"].([]any)) != 2 {
		t.Fatalf("statistics %v", stats)
	}
	d.put("dms-source", "landing/hr/dept/LOAD001.csv", "2,2.5\n")
	d.ok("StartReplication", map[string]any{"ReplicationConfigArn": arn, "StartReplicationType": "reload-target"})
	if got, _ := d.object("dms-target", "out/hr/dept/LOAD00000001.csv"); got != "2,2.5\n" {
		t.Fatalf("reloaded dept %q", got)
	}
	d.open()
	listed := d.ok("DescribeReplicationConfigs", map[string]any{"Filters": []any{map[string]any{"Name": "replication-config-id", "Values": []any{"hr-serverless"}}}})
	if len(listed["ReplicationConfigs"].([]any)) != 1 {
		t.Fatalf("after restart %v", listed)
	}
	for _, op := range []string{"DescribeReplicationConfigs", "DescribeReplications"} {
		for name, value := range map[string]string{"replication-config-id": "hr-serverless", "replication-config-arn": arn} {
			expect(t, d.call(op, map[string]any{"Filters": []any{map[string]any{"Name": name, "Values": []any{value}}}}), 200, "")
			expect(t, d.call(op, map[string]any{"Filters": []any{map[string]any{"Name": name, "Values": []any{"nope"}}}}), 400, "ResourceNotFoundFault")
		}
	}
	deleted := d.ok("DeleteReplicationConfig", map[string]any{"ReplicationConfigArn": arn})["ReplicationConfig"].(map[string]any)
	if deleted["ReplicationConfigArn"] != arn {
		t.Fatalf("deleted %v", deleted)
	}
	expect(t, d.call("DescribeReplications", map[string]any{"Filters": []any{map[string]any{"Name": "replication-config-arn", "Values": []any{arn}}}}), 400, "ResourceNotFoundFault")
	d.ok("DeleteEndpoint", map[string]any{"EndpointArn": target})
}

func TestDMSServerlessModifyAfterAFailedRunAndEndpointChanges(t *testing.T) {
	d := newDMSHarness(t)
	_, source, target := d.fixture()
	d.fake.denied["read:dms-source"] = true
	arn := str(d.ok("CreateReplicationConfig", map[string]any{"ReplicationConfigIdentifier": "c1", "SourceEndpointArn": source, "TargetEndpointArn": target,
		"ComputeConfig": map[string]any{"MaxCapacityUnits": 1}, "ReplicationType": "full-load", "TableMappings": dmsAllTables})["ReplicationConfig"].(map[string]any)["ReplicationConfigArn"])
	failed := d.ok("StartReplication", map[string]any{"ReplicationConfigArn": arn, "StartReplicationType": "start-replication"})["Replication"].(map[string]any)
	if failed["Status"] != "failed" || len(failed["FailureMessages"].([]any)) != 1 {
		t.Fatalf("failed %v", failed)
	}
	// A failed replication can be modified; endpoint roles are checked.
	expect(t, d.call("ModifyReplicationConfig", map[string]any{"ReplicationConfigArn": arn, "SourceEndpointArn": target}), 400, "ValidationException")
	expect(t, d.call("ModifyReplicationConfig", map[string]any{"ReplicationConfigArn": arn, "TargetEndpointArn": target + "X"}), 400, "ResourceNotFoundFault")
	other := str(d.ok("CreateEndpoint", map[string]any{"EndpointIdentifier": "dst2", "EndpointType": "target", "EngineName": "s3",
		"S3Settings": map[string]any{"ServiceAccessRoleArn": dmsRole, "BucketName": "dms-other"}})["Endpoint"].(map[string]any)["EndpointArn"])
	d.ok("CreateReplicationConfig", map[string]any{"ReplicationConfigIdentifier": "c2", "SourceEndpointArn": source, "TargetEndpointArn": target,
		"ComputeConfig": map[string]any{"MaxCapacityUnits": 1}, "ReplicationType": "full-load", "TableMappings": dmsAllTables})
	expect(t, d.call("ModifyReplicationConfig", map[string]any{"ReplicationConfigArn": arn, "ReplicationConfigIdentifier": "c2"}), 400, "ValidationException")
	modified := d.ok("ModifyReplicationConfig", map[string]any{"ReplicationConfigArn": arn, "ReplicationConfigIdentifier": "c1b", "TargetEndpointArn": other, "ReplicationSettings": "{}"})["ReplicationConfig"].(map[string]any)
	if modified["TargetEndpointArn"] != other || modified["ReplicationConfigIdentifier"] != "c1b" {
		t.Fatalf("modified %v", modified)
	}
	expect(t, d.call("DeleteEndpoint", map[string]any{"EndpointArn": other}), 400, "InvalidResourceStateFault")
}
