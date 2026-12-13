package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const dxFakeSchema = `CREATE TABLE IF NOT EXISTS dxtest_buckets(region TEXT NOT NULL, name TEXT NOT NULL, PRIMARY KEY(region,name));
CREATE TABLE IF NOT EXISTS dxtest_objects(region TEXT NOT NULL, bucket TEXT NOT NULL, key TEXT NOT NULL, data BLOB NOT NULL, PRIMARY KEY(region,bucket,key))`

var errDXStorageBroke = errors.New("storage broke")

// dxFakeS3 keeps objects in the same SQLite database, so the bridge shares the
// job transaction exactly like the real one. A bucket named "full" refuses
// writes as a quota and "broken" fails as an infrastructure fault.
func dxFakeS3() *DataExchangeObjects {
	return &DataExchangeObjects{
		Read: func(ctx context.Context, tx *sql.Tx, region, bucket, key string) ([]byte, error) {
			var data []byte
			err := tx.QueryRowContext(ctx, "SELECT data FROM dxtest_objects WHERE region=? AND bucket=? AND key=?", region, bucket, key).Scan(&data)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, ErrDataExchangeObjectMissing
			}
			return data, err
		},
		Write: func(ctx context.Context, tx *sql.Tx, region, bucket, key string, data []byte) error {
			var n int
			if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM dxtest_buckets WHERE region=? AND name=?", region, bucket).Scan(&n); err != nil {
				return err
			}
			switch {
			case n == 0:
				return ErrDataExchangeObjectMissing
			case bucket == "broken":
				return errDXStorageBroke
			case bucket == "full":
				return ErrDataExchangeStorageFull
			}
			_, err := tx.ExecContext(ctx, "INSERT INTO dxtest_objects(region,bucket,key,data) VALUES(?,?,?,?) ON CONFLICT(region,bucket,key) DO UPDATE SET data=excluded.data", region, bucket, key, data)
			return err
		},
	}
}

type dxEnv struct {
	t        *testing.T
	h        *harness
	implicit map[string]bool
	mu       sync.Mutex
}

func dxSnapshot(e *dxEnv) func(context.Context, string) (func(string, string) string, error) {
	return func(context.Context, string) (func(string, string) string, error) {
		return func(action, resource string) string {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.h.policy.mu.Lock()
			e.h.policy.calls = append(e.h.policy.calls, "snapshot "+action+" "+resource)
			denied := e.h.policy.deny[action] || e.h.policy.deny[action+" "+resource]
			e.h.policy.mu.Unlock()
			switch {
			case denied:
				return "explicit-deny"
			case e.implicit[action] || e.implicit[action+" "+resource]:
				return "implicitDeny"
			}
			return "allowed"
		}, nil
	}
}

func newDX(t *testing.T) *dxEnv {
	t.Helper()
	h := newHarness(t, dataExchange)
	e := &dxEnv{t: t, h: h, implicit: map[string]bool{}}
	h.engine.cfg.DataExchangeS3 = dxFakeS3()
	base := h.engine.cfg.Authorize
	h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		decision, err := base(ctx, principal, action, resource)
		e.mu.Lock()
		defer e.mu.Unlock()
		if err == nil && decision == "allowed" && (e.implicit[action] || e.implicit[action+" "+resource]) {
			return "implicitDeny", nil
		}
		return decision, err
	}
	h.engine.cfg.AuthorizeSnapshot = dxSnapshot(e)
	inject(t, h.db, dxFakeSchema)
	e.bucket("us-east-1", "src")
	e.bucket("us-east-1", "dst")
	return e
}

func (e *dxEnv) bucket(region, name string) {
	e.t.Helper()
	inject(e.t, e.h.db, fmt.Sprintf("INSERT OR IGNORE INTO dxtest_buckets VALUES('%s','%s')", region, name))
}

func (e *dxEnv) object(region, bucket, key string, data []byte) {
	e.t.Helper()
	if _, err := e.h.db.Exec("INSERT OR REPLACE INTO dxtest_objects VALUES(?,?,?,?)", region, bucket, key, data); err != nil {
		e.t.Fatal(err)
	}
}

func (e *dxEnv) read(region, bucket, key string) ([]byte, bool) {
	e.t.Helper()
	var data []byte
	err := e.h.db.QueryRow("SELECT data FROM dxtest_objects WHERE region=? AND bucket=? AND key=?", region, bucket, key).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false
	}
	if err != nil {
		e.t.Fatal(err)
	}
	return data, true
}

func (e *dxEnv) call(method, path string, body any, region string) reply {
	e.t.Helper()
	b := e.h.binding("dataexchange")
	var raw []byte
	if body != nil {
		raw = []byte(mustJSON(e.t, body))
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	sign(req, b.signingName(), region)
	return e.h.do(req)
}

func (e *dxEnv) api(method, path string, body any) reply {
	return e.call(method, path, body, "us-east-1")
}

func (e *dxEnv) ok(method, path string, body any, status int) reply {
	e.t.Helper()
	r := e.api(method, path, body)
	if r.status != status {
		e.t.Fatalf("%s %s: want %d got %d %s", method, path, status, r.status, r.raw)
	}
	return r
}

// dxTables is every table whose rows must not change when a call is refused.
func (e *dxEnv) dump() string {
	e.t.Helper()
	var out strings.Builder
	for _, query := range []string{
		"SELECT region,kind,parent,id,document,generation,seq FROM aws_catalog_resources ORDER BY seq",
		"SELECT * FROM aws_dx_assets ORDER BY seq",
		"SELECT * FROM aws_dx_jobs ORDER BY seq",
		"SELECT * FROM dxtest_objects ORDER BY region,bucket,key",
		"SELECT next FROM aws_catalog_sequence",
	} {
		rows, err := e.h.db.Query(query)
		if err != nil {
			e.t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(cols))
			ptr := make([]any, len(cols))
			for i := range values {
				ptr[i] = &values[i]
			}
			if err := rows.Scan(ptr...); err != nil {
				e.t.Fatal(err)
			}
			fmt.Fprintf(&out, "%v\n", values)
		}
		rows.Close()
	}
	return out.String()
}

func (e *dxEnv) unchanged(name string, do func() reply, status int, code string) reply {
	e.t.Helper()
	before := e.dump()
	r := do()
	expect(e.t, r, status, code)
	if after := e.dump(); after != before {
		e.t.Fatalf("%s changed state:\n%s\n---\n%s", name, before, after)
	}
	return r
}

type dxFixture struct {
	dataSet, revision string
}

func (e *dxEnv) dataSet(assetType string) string {
	e.t.Helper()
	return str(e.ok("POST", "/v1/data-sets", map[string]any{"AssetType": assetType, "Description": "local", "Name": "data-" + assetType}, 201).body["Id"])
}

func (e *dxEnv) fixture() dxFixture {
	e.t.Helper()
	ds := e.dataSet("S3_SNAPSHOT")
	rev := str(e.ok("POST", "/v1/data-sets/"+ds+"/revisions", map[string]any{"Comment": "first"}, 201).body["Id"])
	return dxFixture{ds, rev}
}

func (f dxFixture) importDetails(keys ...string) map[string]any {
	var sources []any
	for _, k := range keys {
		sources = append(sources, map[string]any{"Bucket": "src", "Key": k})
	}
	return map[string]any{"Type": "IMPORT_ASSETS_FROM_S3", "Details": map[string]any{"ImportAssetsFromS3": map[string]any{"AssetSources": sources, "DataSetId": f.dataSet, "RevisionId": f.revision}}}
}

func (f dxFixture) exportDetails(dests ...map[string]any) map[string]any {
	var list []any
	for _, d := range dests {
		list = append(list, d)
	}
	return map[string]any{"Type": "EXPORT_ASSETS_TO_S3", "Details": map[string]any{"ExportAssetsToS3": map[string]any{"AssetDestinations": list, "DataSetId": f.dataSet, "RevisionId": f.revision}}}
}

func (e *dxEnv) job(body map[string]any) string {
	e.t.Helper()
	return str(e.ok("POST", "/v1/jobs", body, 201).body["Id"])
}

func (e *dxEnv) run(f dxFixture, keys ...string) {
	e.t.Helper()
	id := e.job(f.importDetails(keys...))
	e.ok("PATCH", "/v1/jobs/"+id, nil, 202)
	if got := e.ok("GET", "/v1/jobs/"+id, nil, 200).body["State"]; got != "COMPLETED" {
		e.t.Fatalf("import job %v", got)
	}
}

func (f dxFixture) assetsPath() string {
	return "/v1/data-sets/" + f.dataSet + "/revisions/" + f.revision + "/assets"
}

func (e *dxEnv) assets(f dxFixture) []map[string]any {
	e.t.Helper()
	var out []map[string]any
	for _, a := range e.ok("GET", f.assetsPath(), nil, 200).body["Assets"].([]any) {
		out = append(out, a.(map[string]any))
	}
	return out
}

func TestDataExchangeImportEditExportRoundTrip(t *testing.T) {
	e := newDX(t)
	f := e.fixture()
	one, two := bytes.Repeat([]byte{0, 1, 2, 0xff}, 40), []byte("second object")
	e.object("us-east-1", "src", "data/a.bin", one)
	e.object("us-east-1", "src", "data/b.txt", two)
	created := e.ok("POST", "/v1/jobs", f.importDetails("data/a.bin", "data/b.txt"), 201)
	id := str(created.body["Id"])
	if created.body["State"] != "WAITING" || created.body["Type"] != "IMPORT_ASSETS_FROM_S3" || len(id) != 32 || created.body["Errors"] != nil ||
		str(created.body["Arn"]) != "arn:aws:dataexchange:us-east-1:000000000000:jobs/"+id || created.body["CreatedAt"] != "2026-11-06T12:00:00.000Z" {
		t.Fatalf("created job %v", created.body)
	}
	src := created.body["Details"].(map[string]any)["ImportAssetsFromS3"].(map[string]any)
	if src["DataSetId"] != f.dataSet || src["RevisionId"] != f.revision || len(src["AssetSources"].([]any)) != 2 {
		t.Fatalf("details %v", src)
	}
	if len(e.assets(f)) != 0 {
		t.Fatal("assets exist before the job starts")
	}
	e.h.now = e.h.now.Add(time.Minute)
	start := e.ok("PATCH", "/v1/jobs/"+id, nil, 202)
	if strings.TrimSpace(start.raw) != "{}" && strings.TrimSpace(start.raw) != "" {
		t.Fatalf("start body %q", start.raw)
	}
	job := e.ok("GET", "/v1/jobs/"+id, nil, 200).body
	if job["State"] != "COMPLETED" || job["UpdatedAt"] != "2026-11-06T12:01:00.000Z" || job["Errors"] != nil {
		t.Fatalf("started job %v", job)
	}
	assets := e.assets(f)
	if len(assets) != 2 || assets[0]["Name"] != "data/b.txt" || assets[1]["Name"] != "data/a.bin" {
		t.Fatalf("assets must sort by name descending: %v", assets)
	}
	first := assets[1]
	if first["AssetType"] != "S3_SNAPSHOT" || first["DataSetId"] != f.dataSet || first["RevisionId"] != f.revision ||
		fmt.Sprint(first["AssetDetails"].(map[string]any)["S3SnapshotAsset"].(map[string]any)["Size"]) != fmt.Sprint(len(one)) ||
		!strings.HasPrefix(str(first["Arn"]), "arn:aws:dataexchange:us-east-1:000000000000:data-sets/"+f.dataSet+"/revisions/"+f.revision+"/assets/") {
		t.Fatalf("asset %v", first)
	}
	// The imported asset keeps its bytes when the source object changes or is removed.
	e.object("us-east-1", "src", "data/a.bin", []byte("changed"))
	assetID := str(first["Id"])
	renamed := e.ok("PATCH", f.assetsPath()+"/"+assetID, map[string]any{"Name": "renamed/a.bin"}, 200).body
	if renamed["Name"] != "renamed/a.bin" || renamed["Id"] != assetID {
		t.Fatalf("renamed %v", renamed)
	}
	if got := e.ok("GET", f.assetsPath()+"/"+assetID, nil, 200).body; got["Name"] != "renamed/a.bin" {
		t.Fatalf("get %v", got)
	}
	exportID := e.job(f.exportDetails(
		map[string]any{"AssetId": assetID, "Bucket": "dst"},
		map[string]any{"AssetId": str(assets[0]["Id"]), "Bucket": "dst", "Key": "out/b-copy.txt"}))
	e.ok("PATCH", "/v1/jobs/"+exportID, nil, 202)
	if got := e.ok("GET", "/v1/jobs/"+exportID, nil, 200).body["State"]; got != "COMPLETED" {
		t.Fatalf("export job %v", got)
	}
	if data, ok := e.read("us-east-1", "dst", "renamed/a.bin"); !ok || !bytes.Equal(data, one) {
		t.Fatalf("exported default key %v %x", ok, data)
	}
	if data, ok := e.read("us-east-1", "dst", "out/b-copy.txt"); !ok || !bytes.Equal(data, two) {
		t.Fatalf("exported explicit key %v %q", ok, data)
	}
	e.ok("DELETE", f.assetsPath()+"/"+assetID, nil, 204)
	expect(t, e.api("GET", f.assetsPath()+"/"+assetID, nil), 404, "ResourceNotFoundException")
	// Finalizing makes the revision read-only until it is de-finalized.
	revPath := "/v1/data-sets/" + f.dataSet + "/revisions/" + f.revision
	e.ok("PATCH", revPath, map[string]any{"Finalized": true}, 200)
	remaining := str(assets[0]["Id"])
	for name, call := range map[string]func() reply{
		"update": func() reply { return e.api("PATCH", f.assetsPath()+"/"+remaining, map[string]any{"Name": "x"}) },
		"delete": func() reply { return e.api("DELETE", f.assetsPath()+"/"+remaining, nil) },
		"import": func() reply { return e.api("POST", "/v1/jobs", f.importDetails("data/a.bin")) },
	} {
		r := e.unchanged(name, call, 409, "ConflictException")
		if r.body["ResourceType"] != "REVISION" {
			t.Fatalf("%s conflict members %v", name, r.body)
		}
	}
	// A finalized revision can still be exported.
	again := e.job(f.exportDetails(map[string]any{"AssetId": remaining, "Bucket": "dst", "Key": "again"}))
	e.ok("PATCH", "/v1/jobs/"+again, nil, 202)
	if _, ok := e.read("us-east-1", "dst", "again"); !ok {
		t.Fatal("finalized revision was not exported")
	}
	// De-finalizing makes the assets editable again; finalizing is repeatable.
	if got := e.ok("PATCH", revPath, map[string]any{"Finalized": false}, 200).body["Finalized"]; got != false {
		t.Fatalf("de-finalize %v", got)
	}
	e.ok("PATCH", f.assetsPath()+"/"+remaining, map[string]any{"Name": "edited"}, 200)
	e.run(f, "data/a.bin")
	e.ok("PATCH", revPath, map[string]any{"Finalized": true}, 200)
	e.unchanged("update after refinalize", func() reply { return e.api("PATCH", f.assetsPath()+"/"+remaining, map[string]any{"Name": "y"}) }, 409, "ConflictException")
}

func TestDataExchangeJobShapeRefusalsChangeNothing(t *testing.T) {
	e := newDX(t)
	f := e.fixture()
	other := e.dataSet("API_GATEWAY_API")
	otherRev := str(e.ok("POST", "/v1/data-sets/"+other+"/revisions", map[string]any{}, 201).body["Id"])
	e.object("us-east-1", "src", "k", []byte("x"))
	e.run(f, "k")
	assetID := str(e.assets(f)[0]["Id"])
	imp := func(mutate func(map[string]any)) map[string]any {
		body := f.importDetails("k")
		mutate(body["Details"].(map[string]any)["ImportAssetsFromS3"].(map[string]any))
		return body
	}
	tooMany := imp(func(m map[string]any) {
		m["AssetSources"] = slices.Repeat([]any{map[string]any{"Bucket": "src", "Key": "k"}}, 5)
	})
	cases := []struct {
		name   string
		body   map[string]any
		status int
		code   string
	}{
		{"unsupported type", map[string]any{"Type": "EXPORT_REVISIONS_TO_S3", "Details": map[string]any{"ExportRevisionsToS3": map[string]any{"DataSetId": f.dataSet, "RevisionDestinations": []any{map[string]any{"RevisionId": f.revision, "Bucket": "dst"}}}}}, 400, "ValidationException"},
		{"signed url", map[string]any{"Type": "IMPORT_ASSET_FROM_SIGNED_URL", "Details": map[string]any{"ImportAssetFromSignedUrl": map[string]any{"AssetName": "a", "DataSetId": f.dataSet, "Md5Hash": "1B2M2Y8AsgTpgAmY7PhCfg==", "RevisionId": f.revision}}}, 400, "ValidationException"},
		{"details of the other type", map[string]any{"Type": "IMPORT_ASSETS_FROM_S3", "Details": f.exportDetails(map[string]any{"AssetId": assetID, "Bucket": "dst"})["Details"]}, 400, "ValidationException"},
		{"two detail members", map[string]any{"Type": "IMPORT_ASSETS_FROM_S3", "Details": map[string]any{
			"ImportAssetsFromS3": f.importDetails("k")["Details"].(map[string]any)["ImportAssetsFromS3"],
			"ExportAssetsToS3":   f.exportDetails(map[string]any{"AssetId": assetID, "Bucket": "dst"})["Details"].(map[string]any)["ExportAssetsToS3"]}}, 400, "ValidationException"},
		{"no sources", imp(func(m map[string]any) { m["AssetSources"] = []any{} }), 400, "ValidationException"},
		{"five sources", tooMany, 400, "ValidationException"},
		{"empty key", imp(func(m map[string]any) { m["AssetSources"] = []any{map[string]any{"Bucket": "src", "Key": ""}} }), 400, "ValidationException"},
		{"control byte in key", imp(func(m map[string]any) { m["AssetSources"] = []any{map[string]any{"Bucket": "src", "Key": "a\u0001b"}} }), 400, "ValidationException"},
		{"long key", imp(func(m map[string]any) {
			m["AssetSources"] = []any{map[string]any{"Bucket": "src", "Key": strings.Repeat("k", 1025)}}
		}), 400, "ValidationException"},
		{"empty bucket", imp(func(m map[string]any) { m["AssetSources"] = []any{map[string]any{"Bucket": "", "Key": "k"}} }), 400, "ValidationException"},
		{"short data set id", imp(func(m map[string]any) { m["DataSetId"] = "short" }), 400, "ValidationException"},
		{"unknown member", imp(func(m map[string]any) { m["Extra"] = "x" }), 400, "ValidationException"},
		{"missing data set", imp(func(m map[string]any) { m["DataSetId"] = strings.Repeat("a", 32) }), 404, "ResourceNotFoundException"},
		{"missing revision", imp(func(m map[string]any) { m["RevisionId"] = strings.Repeat("b", 32) }), 404, "ResourceNotFoundException"},
		{"revision of another data set", imp(func(m map[string]any) { m["RevisionId"] = otherRev }), 404, "ResourceNotFoundException"},
		{"non S3 data set", imp(func(m map[string]any) { m["DataSetId"], m["RevisionId"] = other, otherRev }), 400, "ValidationException"},
		{"encryption", f.exportDetails(map[string]any{"AssetId": assetID, "Bucket": "dst"}), 400, "ValidationException"},
		{"export missing asset", f.exportDetails(map[string]any{"AssetId": strings.Repeat("c", 32), "Bucket": "dst"}), 404, "ResourceNotFoundException"},
		{"export same destination", f.exportDetails(map[string]any{"AssetId": assetID, "Bucket": "dst", "Key": "x"}, map[string]any{"AssetId": assetID, "Bucket": "dst", "Key": "x"}), 400, "ValidationException"},
		{"export empty key", f.exportDetails(map[string]any{"AssetId": assetID, "Bucket": "dst", "Key": ""}), 400, "ValidationException"},
	}
	cases[16].body["Details"].(map[string]any)["ExportAssetsToS3"].(map[string]any)["Encryption"] = map[string]any{"Type": "AES256"}
	for _, c := range cases {
		r := e.unchanged(c.name, func() reply { return e.api("POST", "/v1/jobs", c.body) }, c.status, c.code)
		if c.code == "ResourceNotFoundException" && r.body["ResourceType"] == nil {
			t.Fatalf("%s lacks ResourceType: %s", c.name, r.raw)
		}
	}
	// A request without the required members is refused by the model decoder.
	e.unchanged("no type", func() reply { return e.api("POST", "/v1/jobs", map[string]any{"Details": map[string]any{}}) }, 400, "ValidationException")
}

func TestDataExchangeJobLifecycleAndConflicts(t *testing.T) {
	e := newDX(t)
	f := e.fixture()
	e.object("us-east-1", "src", "k", []byte("x"))
	id := e.job(f.importDetails("k"))
	// Unknown, malformed and other-Region jobs are not found.
	e.unchanged("missing job", func() reply { return e.api("PATCH", "/v1/jobs/"+strings.Repeat("d", 32), nil) }, 404, "ResourceNotFoundException")
	for _, op := range []string{"GET", "PATCH", "DELETE"} {
		expect(t, e.call(op, "/v1/jobs/"+id, nil, "ap-northeast-1"), 404, "ResourceNotFoundException")
	}
	e.ok("DELETE", "/v1/jobs/"+id, nil, 204)
	if got := e.ok("GET", "/v1/jobs/"+id, nil, 200).body["State"]; got != "CANCELLED" {
		t.Fatalf("cancelled job %v", got)
	}
	e.unchanged("start cancelled", func() reply { return e.api("PATCH", "/v1/jobs/"+id, nil) }, 409, "ConflictException")
	e.unchanged("cancel cancelled", func() reply { return e.api("DELETE", "/v1/jobs/"+id, nil) }, 409, "ConflictException")
	done := e.job(f.importDetails("k"))
	e.ok("PATCH", "/v1/jobs/"+done, nil, 202)
	for name, call := range map[string]func() reply{
		"restart": func() reply { return e.api("PATCH", "/v1/jobs/"+done, nil) },
		"cancel":  func() reply { return e.api("DELETE", "/v1/jobs/"+done, nil) },
	} {
		if r := e.unchanged(name, call, 409, "ConflictException"); r.body["ResourceType"] != "JOB" {
			t.Fatalf("%s %v", name, r.body)
		}
	}
	if len(e.assets(f)) != 1 {
		t.Fatal("a refused restart imported again")
	}
}

func TestDataExchangeFailedTransfersStoreNoBytes(t *testing.T) {
	e := newDX(t)
	f := e.fixture()
	e.bucket("us-east-1", "full")
	e.bucket("us-east-1", "broken")
	e.object("us-east-1", "src", "ok", []byte("fine"))
	e.object("us-east-1", "src", "huge", make([]byte, dxMaxAssetBytes+1))
	e.object("us-east-1", "src", "limit", make([]byte, dxMaxAssetBytes))
	e.object("ap-northeast-1", "src", "elsewhere", []byte("other region"))
	e.bucket("ap-northeast-1", "src")
	failing := func(name, wantCode string, keys ...string) map[string]any {
		t.Helper()
		id := e.job(f.importDetails(keys...))
		before := e.dump()
		e.ok("PATCH", "/v1/jobs/"+id, nil, 202)
		job := e.ok("GET", "/v1/jobs/"+id, nil, 200).body
		errs, _ := job["Errors"].([]any)
		if job["State"] != "ERROR" || len(errs) != 1 || errs[0].(map[string]any)["Code"] != wantCode || errs[0].(map[string]any)["Message"] == "" {
			t.Fatalf("%s: job %v", name, job)
		}
		if n := len(e.assets(f)); n != 0 {
			t.Fatalf("%s stored %d assets", name, n)
		}
		after := e.dump()
		if strings.Count(after, "aws_dx_assets") != 0 && before == after {
			t.Fatalf("%s did not record the error", name)
		}
		return errs[0].(map[string]any)
	}
	failing("missing object", "RESOURCE_NOT_FOUND_EXCEPTION", "ok", "absent")
	failing("other region object", "RESOURCE_NOT_FOUND_EXCEPTION", "ok", "elsewhere")
	over := failing("oversize", "SERVICE_QUOTA_EXCEEDED_EXCEPTION", "ok", "huge")
	if over["LimitName"] != "Asset size in GB" || fmt.Sprint(over["LimitValue"]) != "0.0009765625" {
		t.Fatalf("oversize limit members %v", over)
	}
	e.h.policy.deny["s3:GetObject arn:aws:s3:::src/ok"] = true
	failing("explicit s3 deny", "ACCESS_DENIED_EXCEPTION", "ok")
	delete(e.h.policy.deny, "s3:GetObject arn:aws:s3:::src/ok")
	e.implicit["s3:GetObject"] = true
	failing("implicit s3 deny", "ACCESS_DENIED_EXCEPTION", "ok")
	delete(e.implicit, "s3:GetObject")
	detail := e.ok("GET", "/v1/jobs?maxResults=1", nil, 200).body["Jobs"].([]any)[0].(map[string]any)["Errors"].([]any)[0].(map[string]any)["Details"].(map[string]any)
	if got := detail["ImportAssetsFromS3JobErrorDetails"].([]any)[0].(map[string]any); got["Bucket"] != "src" || got["Key"] != "ok" {
		t.Fatalf("error details %v", got)
	}
	// An asset of exactly the limit imports; the limit is per asset.
	e.run(f, "limit")
	// A revision holds at most 32 assets.
	for i := 0; i < 7; i++ {
		e.run(f, "ok", "ok", "ok", "ok")
	}
	if n := len(e.assets(f)); n != 29 {
		t.Fatalf("assets %d", n)
	}
	id := e.job(f.importDetails("ok", "ok", "ok", "ok"))
	e.ok("PATCH", "/v1/jobs/"+id, nil, 202)
	job := e.ok("GET", "/v1/jobs/"+id, nil, 200).body
	if job["State"] != "ERROR" || job["Errors"].([]any)[0].(map[string]any)["Code"] != "SERVICE_QUOTA_EXCEEDED_EXCEPTION" || len(e.assets(f)) != 29 {
		t.Fatalf("revision capacity %v", job)
	}
	if limit := job["Errors"].([]any)[0].(map[string]any); limit["LimitName"] != "Assets per revision" || fmt.Sprint(limit["LimitValue"]) != "32" {
		t.Fatalf("capacity limit members %v", limit)
	}
	// Finalizing between creation and start fails the job and keeps the revision unchanged.
	small := e.fixture()
	pending := e.job(small.importDetails("ok"))
	e.ok("PATCH", "/v1/data-sets/"+small.dataSet+"/revisions/"+small.revision, map[string]any{"Finalized": true}, 200)
	e.ok("PATCH", "/v1/jobs/"+pending, nil, 202)
	job = e.ok("GET", "/v1/jobs/"+pending, nil, 200).body
	if job["State"] != "ERROR" || job["Errors"].([]any)[0].(map[string]any)["Code"] != "VALIDATION_EXCEPTION" || len(e.assets(small)) != 0 {
		t.Fatalf("finalized before start %v", job)
	}
}

func TestDataExchangeExportFailuresAreAtomic(t *testing.T) {
	e := newDX(t)
	f := e.fixture()
	e.bucket("us-east-1", "full")
	e.bucket("us-east-1", "broken")
	e.object("us-east-1", "src", "one", []byte("1"))
	e.object("us-east-1", "src", "two", []byte("2"))
	e.run(f, "one", "two")
	ids := map[string]string{}
	for _, a := range e.assets(f) {
		ids[str(a["Name"])] = str(a["Id"])
	}
	dest := func(name, bucket string) map[string]any {
		return map[string]any{"AssetId": ids[name], "Bucket": bucket, "Key": "out/" + name}
	}
	state := func(id string) map[string]any {
		t.Helper()
		e.ok("PATCH", "/v1/jobs/"+id, nil, 202)
		return e.ok("GET", "/v1/jobs/"+id, nil, 200).body
	}
	for name, c := range map[string]struct {
		second, code string
	}{
		"missing destination bucket": {"nowhere", "RESOURCE_NOT_FOUND_EXCEPTION"},
		"refused write":              {"full", "SERVICE_QUOTA_EXCEEDED_EXCEPTION"},
	} {
		job := state(e.job(f.exportDetails(dest("one", "dst"), dest("two", c.second))))
		errs, _ := job["Errors"].([]any)
		if job["State"] != "ERROR" || len(errs) != 1 || errs[0].(map[string]any)["Code"] != c.code {
			t.Fatalf("%s: %v", name, job)
		}
		if _, written := e.read("us-east-1", "dst", "out/one"); written {
			t.Fatalf("%s left the first destination written", name)
		}
	}
	// An infrastructure fault is a 500 and the job stays WAITING and retryable.
	id := e.job(f.exportDetails(dest("one", "dst"), dest("two", "broken")))
	before := e.dump()
	expect(t, e.api("PATCH", "/v1/jobs/"+id, nil), 500, "")
	if e.dump() != before {
		t.Fatal("a storage fault changed state")
	}
	if got := e.ok("GET", "/v1/jobs/"+id, nil, 200).body["State"]; got != "WAITING" {
		t.Fatalf("job after fault %v", got)
	}
	e.ok("DELETE", "/v1/jobs/"+id, nil, 204)
	// IAM on the destination object: deny PutObject for one of the targets.
	e.h.policy.deny["s3:PutObject arn:aws:s3:::dst/out/two"] = true
	job := state(e.job(f.exportDetails(dest("one", "dst"), dest("two", "dst"))))
	if job["State"] != "ERROR" || job["Errors"].([]any)[0].(map[string]any)["Code"] != "ACCESS_DENIED_EXCEPTION" {
		t.Fatalf("put denied %v", job)
	}
	if _, written := e.read("us-east-1", "dst", "out/one"); written {
		t.Fatal("a denied destination left another written")
	}
	delete(e.h.policy.deny, "s3:PutObject arn:aws:s3:::dst/out/two")
	// An asset deleted before the job starts fails the job without writing.
	gone := e.job(f.exportDetails(dest("one", "dst"), dest("two", "dst")))
	e.ok("DELETE", f.assetsPath()+"/"+ids["two"], nil, 204)
	job = state(gone)
	if job["State"] != "ERROR" || job["Errors"].([]any)[0].(map[string]any)["Code"] != "RESOURCE_NOT_FOUND_EXCEPTION" {
		t.Fatalf("deleted asset %v", job)
	}
	if _, written := e.read("us-east-1", "dst", "out/one"); written {
		t.Fatal("a failed export wrote an object")
	}
	// An asset renamed onto another destination makes the effective keys collide.
	e.object("us-east-1", "src", "three", []byte("3"))
	e.run(f, "three")
	var three string
	for _, a := range e.assets(f) {
		if a["Name"] == "three" {
			three = str(a["Id"])
		}
	}
	pair := e.job(f.exportDetails(map[string]any{"AssetId": ids["one"], "Bucket": "dst"}, map[string]any{"AssetId": three, "Bucket": "dst"}))
	e.ok("PATCH", f.assetsPath()+"/"+three, map[string]any{"Name": "one"}, 200)
	job = state(pair)
	if job["State"] != "ERROR" || job["Errors"].([]any)[0].(map[string]any)["Code"] != "VALIDATION_EXCEPTION" {
		t.Fatalf("collision %v", job)
	}
}

func TestDataExchangeAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	e := newDX(t)
	f := e.fixture()
	e.object("us-east-1", "src", "k", []byte("x"))
	e.run(f, "k")
	assetID := str(e.assets(f)[0]["Id"])
	waiting := e.job(f.importDetails("k"))
	unknown := strings.Repeat("e", 32)
	type call struct {
		action string
		do     func(ds, rev, asset, job string) reply
	}
	calls := []call{
		{"CreateJob", func(string, string, string, string) reply { return e.api("POST", "/v1/jobs", f.importDetails("k")) }},
		{"GetJob", func(_, _, _, job string) reply { return e.api("GET", "/v1/jobs/"+job, nil) }},
		{"ListJobs", func(string, string, string, string) reply { return e.api("GET", "/v1/jobs", nil) }},
		{"StartJob", func(_, _, _, job string) reply { return e.api("PATCH", "/v1/jobs/"+job, nil) }},
		{"CancelJob", func(_, _, _, job string) reply { return e.api("DELETE", "/v1/jobs/"+job, nil) }},
		{"GetAsset", func(ds, rev, a, _ string) reply {
			return e.api("GET", "/v1/data-sets/"+ds+"/revisions/"+rev+"/assets/"+a, nil)
		}},
		{"ListRevisionAssets", func(ds, rev, _, _ string) reply {
			return e.api("GET", "/v1/data-sets/"+ds+"/revisions/"+rev+"/assets", nil)
		}},
		{"UpdateAsset", func(ds, rev, a, _ string) reply {
			return e.api("PATCH", "/v1/data-sets/"+ds+"/revisions/"+rev+"/assets/"+a, map[string]any{"Name": "n"})
		}},
		{"DeleteAsset", func(ds, rev, a, _ string) reply {
			return e.api("DELETE", "/v1/data-sets/"+ds+"/revisions/"+rev+"/assets/"+a, nil)
		}},
	}
	for _, c := range calls {
		for _, decision := range []string{"explicit-deny", "implicitDeny"} {
			if decision == "explicit-deny" {
				e.h.policy.deny["dataexchange:"+c.action] = true
			} else {
				e.implicit["dataexchange:"+c.action] = true
			}
			e.unchanged(c.action+" "+decision+" on existing", func() reply { return c.do(f.dataSet, f.revision, assetID, waiting) }, 403, "AccessDeniedException")
			// Existence is not disclosed to a caller that is denied.
			e.unchanged(c.action+" "+decision+" on unknown", func() reply { return c.do(unknown, unknown, unknown, unknown) }, 403, "AccessDeniedException")
			delete(e.h.policy.deny, "dataexchange:"+c.action)
			delete(e.implicit, "dataexchange:"+c.action)
		}
	}
	// The ARNs match the service authorization reference.
	for _, want := range []string{
		"dataexchange:GetAsset arn:aws:dataexchange:us-east-1:000000000000:data-sets/" + f.dataSet + "/revisions/" + f.revision + "/assets/" + assetID,
		"dataexchange:ListRevisionAssets arn:aws:dataexchange:us-east-1:000000000000:data-sets/" + f.dataSet + "/revisions/" + f.revision,
		"dataexchange:StartJob arn:aws:dataexchange:us-east-1:000000000000:jobs/" + waiting,
		"dataexchange:ListJobs *",
	} {
		if !slices.ContainsFunc(e.h.policy.calls, func(c string) bool { return strings.HasSuffix(c, want) }) {
			t.Fatalf("no authorization call %q in %v", want, e.h.policy.calls)
		}
	}
	// The job's own accesses are evaluated at start: CreateAsset on the revision.
	e.h.policy.deny["dataexchange:CreateAsset"] = true
	e.unchanged("start import without CreateAsset", func() reply { return e.api("PATCH", "/v1/jobs/"+waiting, nil) }, 403, "AccessDeniedException")
	if e.ok("GET", "/v1/jobs/"+waiting, nil, 200).body["State"] != "WAITING" {
		t.Fatal("a refused start changed the job")
	}
	delete(e.h.policy.deny, "dataexchange:CreateAsset")
	exp := e.job(f.exportDetails(map[string]any{"AssetId": assetID, "Bucket": "dst", "Key": "k"}))
	e.implicit["dataexchange:GetAsset"] = true
	e.unchanged("start export without GetAsset", func() reply { return e.api("PATCH", "/v1/jobs/"+exp, nil) }, 403, "AccessDeniedException")
	delete(e.implicit, "dataexchange:GetAsset")
	e.ok("PATCH", "/v1/jobs/"+exp, nil, 202)
	if !slices.ContainsFunc(e.h.policy.calls, func(c string) bool { return c == "snapshot s3:PutObject arn:aws:s3:::dst/k" }) {
		t.Fatalf("export did not evaluate s3:PutObject: %v", e.h.policy.calls)
	}
}

func TestDataExchangeListsPageWithTokensAndFilters(t *testing.T) {
	e := newDX(t)
	f, g := e.fixture(), e.fixture()
	e.object("us-east-1", "src", "k", []byte("x"))
	var ids []string
	for i := 0; i < 5; i++ {
		ids = append(ids, e.job(f.importDetails("k")))
		e.h.now = e.h.now.Add(time.Second)
	}
	other := e.job(g.importDetails("k"))
	collect := func(path string) []string {
		t.Helper()
		var seen []string
		token := ""
		for pages := 0; pages < 10; pages++ {
			q := path + "maxResults=2"
			if token != "" {
				q += "&nextToken=" + token
			}
			r := e.ok("GET", q, nil, 200)
			for _, j := range r.body["Jobs"].([]any) {
				seen = append(seen, str(j.(map[string]any)["Id"]))
			}
			if r.body["NextToken"] == nil {
				return seen
			}
			token = str(r.body["NextToken"])
		}
		t.Fatal("pagination did not end")
		return nil
	}
	all := collect("/v1/jobs?")
	want := []string{other}
	for i := len(ids) - 1; i >= 0; i-- {
		want = append(want, ids[i])
	}
	if !slices.Equal(all, want) {
		t.Fatalf("ListJobs order %v want newest first %v", all, want)
	}
	if got := collect("/v1/jobs?dataSetId=" + f.dataSet + "&"); len(got) != 5 || slices.Contains(got, other) {
		t.Fatalf("data set filter %v", got)
	}
	if got := collect("/v1/jobs?revisionId=" + g.revision + "&"); !slices.Equal(got, []string{other}) {
		t.Fatalf("revision filter %v", got)
	}
	if got := e.ok("GET", "/v1/jobs?dataSetId=unknown", nil, 200).body["Jobs"]; len(got.([]any)) != 0 {
		t.Fatalf("unknown filter %v", got)
	}
	if r := e.ok("GET", "/v1/jobs", nil, 200); len(r.body["Jobs"].([]any)) != 6 || r.body["NextToken"] != nil {
		t.Fatalf("default page %s", r.raw)
	}
	first := e.ok("GET", "/v1/jobs?maxResults=1", nil, 200)
	token := str(first.body["NextToken"])
	for name, path := range map[string]string{
		"garbage":       "/v1/jobs?nextToken=zzz",
		"other filter":  "/v1/jobs?maxResults=1&dataSetId=" + f.dataSet + "&nextToken=" + token,
		"other Region":  "",
		"too small":     "/v1/jobs?maxResults=0",
		"too large":     "/v1/jobs?maxResults=201",
		"not a number":  "/v1/jobs?maxResults=x",
		"asset on jobs": "/v1/jobs?nextToken=" + strings.Repeat("0", 32),
	} {
		if path == "" {
			expect(t, e.call("GET", "/v1/jobs?nextToken="+token, nil, "ap-northeast-1"), 400, "ValidationException")
			continue
		}
		expect(t, e.api("GET", path, nil), 400, "ValidationException")
		_ = name
	}
	// Assets: names sort descending and the cursor survives deletion of its own row.
	for i := 0; i < 6; i++ {
		e.object("us-east-1", "src", fmt.Sprintf("n%d", i), []byte{byte(i)})
	}
	e.run(f, "n0", "n1", "n2", "n3")
	e.run(f, "n4", "n5")
	var names []string
	token = ""
	deleted := false
	for pages := 0; pages < 10; pages++ {
		path := f.assetsPath() + "?maxResults=2"
		if token != "" {
			path += "&nextToken=" + token
		}
		r := e.ok("GET", path, nil, 200)
		page := r.body["Assets"].([]any)
		for _, a := range page {
			names = append(names, str(a.(map[string]any)["Name"]))
		}
		if r.body["NextToken"] == nil {
			break
		}
		token = str(r.body["NextToken"])
		if !deleted {
			deleted = true
			e.ok("DELETE", f.assetsPath()+"/"+str(page[len(page)-1].(map[string]any)["Id"]), nil, 204)
		}
	}
	if !slices.Equal(names, []string{"n5", "n4", "n3", "n2", "n1", "n0"}) {
		t.Fatalf("asset pages %v", names)
	}
	for _, path := range []string{f.assetsPath() + "?nextToken=zzz", f.assetsPath() + "?nextToken=" + strings.Repeat("0", 34), "/v1/data-sets/" + g.dataSet + "/revisions/" + g.revision + "/assets?nextToken=" + token, f.assetsPath() + "?maxResults=0"} {
		expect(t, e.api("GET", path, nil), 400, "ValidationException")
	}
	expect(t, e.call("GET", f.assetsPath(), nil, "ap-northeast-1"), 404, "ResourceNotFoundException")
	expect(t, e.api("GET", "/v1/data-sets/"+f.dataSet+"/revisions/"+g.revision+"/assets", nil), 404, "ResourceNotFoundException")
}

func TestDataExchangeJobsExpireAfterNinetyDays(t *testing.T) {
	e := newDX(t)
	f := e.fixture()
	e.object("us-east-1", "src", "k", []byte("x"))
	old := e.job(f.importDetails("k"))
	e.ok("PATCH", "/v1/jobs/"+old, nil, 202)
	e.h.now = e.h.now.Add(90*24*time.Hour - time.Second)
	e.ok("GET", "/v1/jobs/"+old, nil, 200)
	e.h.now = e.h.now.Add(time.Second)
	expect(t, e.api("GET", "/v1/jobs/"+old, nil), 404, "ResourceNotFoundException")
	expect(t, e.api("PATCH", "/v1/jobs/"+old, nil), 404, "ResourceNotFoundException")
	if jobs := e.ok("GET", "/v1/jobs", nil, 200).body["Jobs"].([]any); len(jobs) != 0 {
		t.Fatalf("expired job listed %v", jobs)
	}
	// Expired jobs do not count toward the revision's cap, in any later period.
	for period := 0; period < 3; period++ {
		for i := 0; i < dxMaxRevisionJobs; i++ {
			e.job(f.importDetails("k"))
		}
		expect(t, e.api("POST", "/v1/jobs", f.importDetails("k")), 409, "ConflictException")
		e.h.now = e.h.now.Add(91 * 24 * time.Hour)
	}
	var rows int
	if err := e.h.db.QueryRow("SELECT count(*) FROM aws_dx_jobs").Scan(&rows); err != nil || rows > dxMaxRevisionJobs+1 {
		t.Fatalf("expired rows were never removed: %d %v", rows, err)
	}
	e.ok("POST", "/v1/jobs", f.importDetails("k"), 201)
}

func TestDataExchangeOperationsAreRegionIsolated(t *testing.T) {
	e := newDX(t)
	f := e.fixture()
	e.object("us-east-1", "src", "k", []byte("x"))
	e.run(f, "k")
	asset := str(e.assets(f)[0]["Id"])
	tokyo := "ap-northeast-1"
	for name, r := range map[string]reply{
		"list assets": e.call("GET", f.assetsPath(), nil, tokyo),
		"get asset":   e.call("GET", f.assetsPath()+"/"+asset, nil, tokyo),
		"update":      e.call("PATCH", f.assetsPath()+"/"+asset, map[string]any{"Name": "n"}, tokyo),
		"delete":      e.call("DELETE", f.assetsPath()+"/"+asset, nil, tokyo),
		"create job":  e.call("POST", "/v1/jobs", f.importDetails("k"), tokyo),
	} {
		if r.status != 404 || r.code() != "ResourceNotFoundException" {
			t.Fatalf("%s from another Region: %d %s", name, r.status, r.raw)
		}
	}
	if jobs := e.call("GET", "/v1/jobs", nil, tokyo).body["Jobs"].([]any); len(jobs) != 0 {
		t.Fatalf("jobs leak across Regions: %v", jobs)
	}
	// The same ids in another Region are a separate data set; its job reads only its own S3.
	e.bucket(tokyo, "src")
	e.object(tokyo, "src", "k", []byte("tokyo"))
	ds := str(e.call("POST", "/v1/data-sets", map[string]any{"AssetType": "S3_SNAPSHOT", "Description": "d", "Name": "tokyo"}, tokyo).body["Id"])
	rev := str(e.call("POST", "/v1/data-sets/"+ds+"/revisions", map[string]any{}, tokyo).body["Id"])
	g := dxFixture{ds, rev}
	r := e.call("POST", "/v1/jobs", g.importDetails("k"), tokyo)
	expect(t, r, 201, "")
	e.call("PATCH", "/v1/jobs/"+str(r.body["Id"]), nil, tokyo)
	list := e.call("GET", g.assetsPath(), nil, tokyo).body["Assets"].([]any)
	if len(list) != 1 || !strings.Contains(str(list[0].(map[string]any)["Arn"]), ":ap-northeast-1:") {
		t.Fatalf("tokyo assets %v", list)
	}
}

func TestDataExchangeUnboundOperationsAnswer501(t *testing.T) {
	e := newDX(t)
	f := e.fixture()
	for _, c := range []struct{ method, path string }{
		{"POST", "/v1/data-sets/" + f.dataSet + "/revisions/" + f.revision + "/revoke"},
		{"POST", "/v1"},
		{"POST", "/v1/data-grants"},
		{"POST", "/v1/event-actions"},
		{"GET", "/v1/event-actions"},
		{"POST", "/v1/data-sets/" + f.dataSet + "/notification"},
		{"GET", "/v1/data-grants"},
	} {
		r := e.api(c.method, c.path, map[string]any{})
		if r.status != 501 || r.code() != "UnknownOperationException" {
			t.Fatalf("%s %s: %d %s", c.method, c.path, r.status, r.raw)
		}
	}
}

func TestDataExchangeStateSurvivesRestartAndKeepsCascade(t *testing.T) {
	e := newDX(t)
	f := e.fixture()
	e.object("us-east-1", "src", "k", []byte("persist"))
	e.run(f, "k")
	waiting := e.job(f.importDetails("k"))
	asset := str(e.assets(f)[0]["Id"])
	engine, err := New(e.h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: e.h.policy.authorize, Now: func() time.Time { return e.h.now },
		AuthorizeSnapshot: dxSnapshot(e), DataExchangeS3: dxFakeS3()}, []*Service{dataExchange})
	if err != nil {
		t.Fatal(err)
	}
	e.h.engine = engine
	if got := e.ok("GET", "/v1/jobs/"+waiting, nil, 200).body["State"]; got != "WAITING" {
		t.Fatalf("job after restart %v", got)
	}
	e.ok("GET", f.assetsPath()+"/"+asset, nil, 200)
	e.ok("PATCH", "/v1/jobs/"+waiting, nil, 202)
	if len(e.assets(f)) != 2 {
		t.Fatal("a job started after restart did not import")
	}
	// A revision removes its assets and jobs; nothing carries to a new revision.
	e.ok("DELETE", "/v1/data-sets/"+f.dataSet+"/revisions/"+f.revision, nil, 204)
	var assets, jobs int
	if err := e.h.db.QueryRow("SELECT (SELECT count(*) FROM aws_dx_assets),(SELECT count(*) FROM aws_dx_jobs)").Scan(&assets, &jobs); err != nil || assets != 0 || jobs != 0 {
		t.Fatalf("orphans %d %d %v", assets, jobs, err)
	}
	again := str(e.ok("POST", "/v1/data-sets/"+f.dataSet+"/revisions", map[string]any{}, 201).body["Id"])
	if len(e.assets(dxFixture{f.dataSet, again})) != 0 {
		t.Fatal("a re-created revision inherited assets")
	}
	expect(t, e.api("GET", "/v1/jobs/"+waiting, nil), 404, "ResourceNotFoundException")
	// Deleting the data set (after its revisions) leaves no job or asset either.
	e.ok("DELETE", "/v1/data-sets/"+f.dataSet+"/revisions/"+again, nil, 204)
	e.ok("DELETE", "/v1/data-sets/"+f.dataSet, nil, 204)
}

// A database written before this service owned assets holds data sets and
// revisions only. They keep their identifiers and accept the new operations.
func TestDataExchangeRowsWrittenBeforeAssetsStillWork(t *testing.T) {
	e := newDX(t)
	f := e.fixture()
	inject(t, e.h.db, "DROP TABLE aws_dx_jobs", "DROP TABLE aws_dx_assets")
	if _, err := New(e.h.db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: e.h.policy.authorize, DataExchangeS3: dxFakeS3()}, []*Service{dataExchange}); err != nil {
		t.Fatal(err)
	}
	e.object("us-east-1", "src", "k", []byte("legacy"))
	if ds := e.ok("GET", "/v1/data-sets/"+f.dataSet, nil, 200).body; ds["AssetType"] != "S3_SNAPSHOT" {
		t.Fatalf("legacy data set %v", ds)
	}
	e.run(f, "k")
	if a := e.assets(f); len(a) != 1 || a[0]["Name"] != "k" {
		t.Fatalf("assets %v", a)
	}
	// A data set of another asset type written by the earlier version stays readable
	// and is refused for S3 jobs rather than promoted.
	odd := e.dataSet("S3_DATA_ACCESS")
	rev := str(e.ok("POST", "/v1/data-sets/"+odd+"/revisions", map[string]any{}, 201).body["Id"])
	e.unchanged("legacy non S3 data set", func() reply { return e.api("POST", "/v1/jobs", dxFixture{odd, rev}.importDetails("k")) }, 400, "ValidationException")
	e.ok("GET", "/v1/data-sets/"+odd+"/revisions/"+rev, nil, 200)
	// A revision finalized before this release stays read-only.
	fin := e.fixture()
	e.ok("PATCH", "/v1/data-sets/"+fin.dataSet+"/revisions/"+fin.revision, map[string]any{"Finalized": true}, 200)
	e.unchanged("legacy finalized import", func() reply { return e.api("POST", "/v1/jobs", fin.importDetails("k")) }, 409, "ConflictException")
}

func TestDataExchangeConcurrentStartsAndCreatesNeverFail(t *testing.T) {
	e := newDX(t)
	f := e.fixture()
	e.object("us-east-1", "src", "k", []byte("x"))
	id := e.job(f.importDetails("k"))
	var wg sync.WaitGroup
	statuses := make([]int, 12)
	for i := range statuses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses[i] = e.api("PATCH", "/v1/jobs/"+id, nil).status
		}()
	}
	wg.Wait()
	counts := map[int]int{}
	for _, s := range statuses {
		counts[s]++
	}
	if counts[202] != 1 || counts[409] != len(statuses)-1 || len(e.assets(f)) != 1 {
		t.Fatalf("one start must win: %v, assets %d", counts, len(e.assets(f)))
	}
	created := make([]int, dxMaxRevisionJobs+8)
	for i := range created {
		wg.Add(1)
		go func() {
			defer wg.Done()
			created[i] = e.api("POST", "/v1/jobs", f.importDetails("k")).status
		}()
	}
	wg.Wait()
	counts = map[int]int{}
	for _, s := range created {
		counts[s]++
	}
	// One job already exists for the revision.
	if counts[201] != dxMaxRevisionJobs-1 || counts[409] != 9 {
		t.Fatalf("job cap under concurrency: %v", counts)
	}
	// Finalizing races with imports: every response is a clean 2xx or a job error.
	g := e.fixture()
	var jobs []string
	for i := 0; i < 8; i++ {
		jobs = append(jobs, e.job(g.importDetails("k")))
	}
	for i, job := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if i == 4 {
				e.api("PATCH", "/v1/data-sets/"+g.dataSet+"/revisions/"+g.revision, map[string]any{"Finalized": true})
				return
			}
			if s := e.api("PATCH", "/v1/jobs/"+job, nil).status; s != 202 {
				t.Errorf("start %d", s)
			}
		}()
	}
	wg.Wait()
	states := map[string]int{}
	for _, job := range jobs {
		states[str(e.ok("GET", "/v1/jobs/"+job, nil, 200).body["State"])]++
	}
	if n := len(e.assets(g)); n != states["COMPLETED"] || states["WAITING"] != 1 {
		t.Fatalf("assets %d, states %v", n, states)
	}
}

func TestDataExchangeDamagedRowsAreReportedNotRepaired(t *testing.T) {
	e := newDX(t)
	f := e.fixture()
	e.object("us-east-1", "src", "k", []byte("x"))
	id := e.job(f.importDetails("k"))
	inject(t, e.h.db, "UPDATE aws_dx_jobs SET details='not json'")
	before := e.dump()
	for _, call := range []func() reply{
		func() reply { return e.api("GET", "/v1/jobs/"+id, nil) },
		func() reply { return e.api("GET", "/v1/jobs", nil) },
		func() reply { return e.api("PATCH", "/v1/jobs/"+id, nil) },
	} {
		if r := call(); r.status != 500 {
			t.Fatalf("damaged job: %d %s", r.status, r.raw)
		}
	}
	if e.dump() != before {
		t.Fatal("a damaged row was changed")
	}
	inject(t, e.h.db, "UPDATE aws_dx_jobs SET details='{\"ImportAssetsFromS3\":{}}', errors='nope'")
	if r := e.api("GET", "/v1/jobs/"+id, nil); r.status != 500 {
		t.Fatalf("damaged errors: %d", r.status)
	}
}

func TestDataExchangeRefusesTransfersWithoutLocalS3(t *testing.T) {
	e := newDX(t)
	f := e.fixture()
	e.h.engine.cfg.DataExchangeS3 = nil
	e.unchanged("create without S3", func() reply { return e.api("POST", "/v1/jobs", f.importDetails("k")) }, 400, "ValidationException")
}

func TestDataExchangeStartFaultsLeaveStateUntouched(t *testing.T) {
	for _, kind := range []string{"import", "export"} {
		t.Run(kind, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
				cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
					Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil },
					AuthorizeSnapshot: func(context.Context, string) (func(string, string) string, error) {
						return func(string, string) string { return "allowed" }, nil
					},
					DataExchangeS3: dxFakeS3()}
				engine, err := New(db, cfg, []*Service{dataExchange})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec(dxFakeSchema + "; INSERT INTO dxtest_buckets VALUES('us-east-1','src'),('us-east-1','dst'); INSERT INTO dxtest_objects VALUES('us-east-1','src','k',x'0102')"); err != nil {
					t.Fatal(err)
				}
				binding := engine.byTarget[""]
				for _, b := range engine.bindings {
					if b.spec.Model == "dataexchange" {
						binding = b
					}
				}
				run := func(ctx context.Context, name string, input map[string]any) (map[string]any, error) {
					q := &request{e: engine, b: binding, op: binding.ops[name], official: binding.model.Operations[name], principal: "simulator-admin", ctx: ctx, w: httptest.NewRecorder(), region: "us-east-1", input: input}
					if q.op.Check != nil {
						if err := q.op.Check(input); err != nil {
							return nil, err
						}
					}
					return q.execute()
				}
				must := func(name string, input map[string]any) map[string]any {
					t.Helper()
					out, err := run(t.Context(), name, input)
					if err != nil {
						t.Fatal(err)
					}
					return out
				}
				ds := must("CreateDataSet", map[string]any{"AssetType": "S3_SNAPSHOT", "Description": "d", "Name": "n"})["Id"].(string)
				rev := must("CreateRevision", map[string]any{"DataSetId": ds})["Id"].(string)
				f := dxFixture{ds, rev}
				body := func(m map[string]any) map[string]any { return m }
				job := must("CreateJob", body(f.importDetails("k")))["Id"].(string)
				if kind == "import" {
					return func(ctx context.Context) error {
						_, err := run(ctx, "StartJob", map[string]any{"JobId": job})
						return err
					}
				}
				must("StartJob", map[string]any{"JobId": job})
				var asset string
				if err := db.QueryRow("SELECT id FROM aws_dx_assets").Scan(&asset); err != nil {
					t.Fatal(err)
				}
				export := must("CreateJob", body(f.exportDetails(map[string]any{"AssetId": asset, "Bucket": "dst", "Key": "out"})))["Id"].(string)
				return func(ctx context.Context) error {
					_, err := run(ctx, "StartJob", map[string]any{"JobId": export})
					return err
				}
			})
		})
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The Region budget covers asset bytes and job records: the call that would
// pass it ends in ERROR and stores nothing, while smaller work still fits.
func TestDataExchangeRegionBudgetBoundsAssetsAndJobs(t *testing.T) {
	e := newDX(t)
	big := bytes.Repeat([]byte{7}, dxMaxAssetBytes)
	keys := []string{"big0", "big1", "big2", "big3"}
	for _, key := range keys {
		e.object("us-east-1", "src", key, big)
	}
	e.object("us-east-1", "src", "tiny", []byte("x"))
	stored := func() int64 {
		var n int64
		if err := e.h.db.QueryRow("SELECT coalesce(sum(size),0) FROM aws_dx_assets").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	first := e.fixture()
	for i := 0; i < dxMaxRevisionAssets/4-1; i++ {
		e.run(first, keys...)
	}
	filled := stored()
	second := e.fixture()
	id := e.job(second.importDetails(keys...))
	e.ok("PATCH", "/v1/jobs/"+id, nil, 202)
	job := e.ok("GET", "/v1/jobs/"+id, nil, 200).body
	errs, _ := job["Errors"].([]any)
	if job["State"] != "ERROR" || len(errs) != 1 || errs[0].(map[string]any)["Code"] != "SERVICE_QUOTA_EXCEEDED_EXCEPTION" || !strings.Contains(str(errs[0].(map[string]any)["Message"]), "per Region") {
		t.Fatalf("budget refusal %v", job)
	}
	if stored() != filled || len(e.assets(second)) != 0 {
		t.Fatal("a refused import stored bytes")
	}
	// A small asset still fits in the remaining room, up to but never beyond the budget.
	e.run(second, "tiny")
	var used int64
	if err := e.h.db.QueryRow("SELECT (SELECT coalesce(sum(size),0) FROM aws_dx_assets)+(SELECT coalesce(sum(length(CAST(details AS BLOB))+CASE WHEN state='WAITING' THEN ? ELSE length(CAST(errors AS BLOB)) END),0) FROM aws_dx_jobs)", dxJobErrorReserve).Scan(&used); err != nil || used > dxRegionBytes {
		t.Fatalf("budget exceeded: %d %v", used, err)
	}
	// Job records are charged too, to the byte: one byte over is refused and changes nothing.
	third := e.fixture()
	probe := e.job(third.importDetails("tiny"))
	var size, arn string
	if err := e.h.db.QueryRow("SELECT length(CAST(details AS BLOB)),revision FROM aws_dx_jobs WHERE id=?", probe).Scan(&size, &arn); err != nil {
		t.Fatal(err)
	}
	var detail int64
	fmt.Sscan(size, &detail)
	spent := func() int64 {
		var n int64
		if err := e.h.db.QueryRow("SELECT (SELECT coalesce(sum(size),0) FROM aws_dx_assets)+(SELECT coalesce(sum(length(CAST(details AS BLOB))+CASE WHEN state='WAITING' THEN ? ELSE length(CAST(errors AS BLOB)) END),0) FROM aws_dx_jobs)", dxJobErrorReserve).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// Leave room for exactly one more job of this size plus one byte less than it needs.
	filler := int64(dxRegionBytes) - spent() - (detail + dxJobErrorReserve) + 1 - dxJobErrorReserve
	inject(t, e.h.db, fmt.Sprintf("INSERT INTO aws_dx_jobs(id,region,revision,dataset,revid,type,state,details,errors,created_ms,updated_ms) VALUES('%s','us-east-1','%s','d','r','IMPORT_ASSETS_FROM_S3','WAITING',printf('%%.*c',%d,'x'),'[]',%d,%d)",
		strings.Repeat("f", 32), arn, filler, e.h.now.UnixMilli(), e.h.now.UnixMilli()))
	e.unchanged("job one byte over the budget", func() reply { return e.api("POST", "/v1/jobs", third.importDetails("tiny")) }, 400, "ValidationException")
	inject(t, e.h.db, "UPDATE aws_dx_jobs SET details=substr(details,2) WHERE id='"+strings.Repeat("f", 32)+"'")
	e.ok("POST", "/v1/jobs", third.importDetails("tiny"), 201)
	if spent() != dxRegionBytes {
		t.Fatalf("the budget is not used to the byte: %d", spent())
	}
}

// A job error is stored within its reserve and charged to the budget, even when
// the source names are as long as allowed and every byte escapes to six.
func TestDataExchangeOversizeErrorsStayInsideTheBudget(t *testing.T) {
	e := newDX(t)
	f := e.fixture()
	long := map[string]any{"Type": "IMPORT_ASSETS_FROM_S3", "Details": map[string]any{"ImportAssetsFromS3": map[string]any{
		"DataSetId": f.dataSet, "RevisionId": f.revision, "AssetSources": slices.Repeat([]any{map[string]any{"Bucket": strings.Repeat("<", 255), "Key": strings.Repeat("<", 1024)}}, 4)}}}
	id := e.job(long)
	e.ok("PATCH", "/v1/jobs/"+id, nil, 202)
	job := e.ok("GET", "/v1/jobs/"+id, nil, 200).body
	if job["State"] != "ERROR" {
		t.Fatalf("job %v", job)
	}
	var errBytes, charged int64
	if err := e.h.db.QueryRow("SELECT length(CAST(errors AS BLOB)) FROM aws_dx_jobs WHERE id=?", id).Scan(&errBytes); err != nil || errBytes > dxJobErrorReserve {
		t.Fatalf("stored error %d bytes (reserve %d) %v", errBytes, dxJobErrorReserve, err)
	}
	if err := e.h.db.QueryRow("SELECT sum(length(CAST(details AS BLOB))+CASE WHEN state='WAITING' THEN ? ELSE length(CAST(errors AS BLOB)) END) FROM aws_dx_jobs", dxJobErrorReserve).Scan(&charged); err != nil {
		t.Fatal(err)
	}
	var waiting int64
	if err := e.h.db.QueryRow("SELECT sum(length(CAST(details AS BLOB))+?) FROM aws_dx_jobs", dxJobErrorReserve).Scan(&waiting); err != nil || charged > waiting {
		t.Fatalf("an error is charged more than its reserve: %d > %d %v", charged, waiting, err)
	}
	// Multi-byte text is charged by bytes, not characters.
	multi := map[string]any{"Type": "IMPORT_ASSETS_FROM_S3", "Details": map[string]any{"ImportAssetsFromS3": map[string]any{
		"DataSetId": f.dataSet, "RevisionId": f.revision, "AssetSources": []any{map[string]any{"Bucket": "src", "Key": strings.Repeat("\u00e9", 500)}}}}}
	mid := e.job(multi)
	var chars, bytesN int64
	if err := e.h.db.QueryRow("SELECT length(details),length(CAST(details AS BLOB)) FROM aws_dx_jobs WHERE id=?", mid).Scan(&chars, &bytesN); err != nil || bytesN <= chars {
		t.Fatalf("multi-byte details %d %d %v", chars, bytesN, err)
	}
	var used int64
	if err := e.h.db.QueryRow("SELECT sum(length(CAST(details AS BLOB))+CASE WHEN state='WAITING' THEN ? ELSE length(CAST(errors AS BLOB)) END) FROM aws_dx_jobs", dxJobErrorReserve).Scan(&used); err != nil {
		t.Fatal(err)
	}
	if err := e.h.db.QueryRow("SELECT ?-?", int64(dxRegionBytes), used).Scan(&chars); err != nil || chars < 0 {
		t.Fatal("budget exceeded")
	}
}

// The budget is per Region: a full Region does not refuse another Region.
func TestDataExchangeBudgetIsPerRegion(t *testing.T) {
	e := newDX(t)
	f := e.fixture()
	var arn string
	if err := e.h.db.QueryRow("SELECT arn FROM aws_catalog_resources WHERE kind='revision'").Scan(&arn); err != nil {
		t.Fatal(err)
	}
	inject(t, e.h.db, fmt.Sprintf("INSERT INTO aws_dx_jobs(id,region,revision,dataset,revid,type,state,details,errors,created_ms,updated_ms) VALUES('%s','us-east-1','%s','d','r','IMPORT_ASSETS_FROM_S3','CANCELLED',printf('%%.*c',%d,'x'),'[]',%d,%d)",
		strings.Repeat("e", 32), arn, dxRegionBytes-100, e.h.now.UnixMilli(), e.h.now.UnixMilli()))
	e.object("us-east-1", "src", "k", []byte("x"))
	e.unchanged("full Region", func() reply { return e.api("POST", "/v1/jobs", f.importDetails("k")) }, 400, "ValidationException")
	tokyo := "ap-northeast-1"
	e.bucket(tokyo, "src")
	e.object(tokyo, "src", "k", []byte("tokyo"))
	ds := str(e.call("POST", "/v1/data-sets", map[string]any{"AssetType": "S3_SNAPSHOT", "Description": "d", "Name": "t"}, tokyo).body["Id"])
	rev := str(e.call("POST", "/v1/data-sets/"+ds+"/revisions", map[string]any{}, tokyo).body["Id"])
	g := dxFixture{ds, rev}
	r := e.call("POST", "/v1/jobs", g.importDetails("k"), tokyo)
	expect(t, r, 201, "")
	expect(t, e.call("PATCH", "/v1/jobs/"+str(r.body["Id"]), nil, tokyo), 202, "")
	if len(e.call("GET", g.assetsPath(), nil, tokyo).body["Assets"].([]any)) != 1 {
		t.Fatal("a full Region blocked another Region's import")
	}
	// Nor do the Tokyo asset's bytes take room here: with room for exactly one
	// more job in us-east-1, the job still fits to the byte.
	inject(t, e.h.db, "DELETE FROM aws_dx_jobs WHERE id='"+strings.Repeat("e", 32)+"'")
	need := e.jobCharge(f.importDetails("k"))
	e.fillTo("us-east-1", arn, strings.Repeat("e", 32), need)
	e.job(f.importDetails("k"))
	if e.spent("us-east-1") != dxRegionBytes {
		t.Fatalf("us-east-1 budget used %d of %d", e.spent("us-east-1"), dxRegionBytes)
	}
}

// The budget charges stored job text by its bytes, not its characters: with
// room for one more job less one byte, a stored job whose details, and after
// it fails its errors, hold 500 two-byte characters leaves no room for it.
func TestDataExchangeBudgetChargesMultiByteJobTextInBytes(t *testing.T) {
	e := newDX(t)
	f := e.fixture()
	multi := e.job(f.importDetails(strings.Repeat("é", 500)))
	var arn string
	var chars, size int64
	if err := e.h.db.QueryRow("SELECT revision,length(details),length(CAST(details AS BLOB)) FROM aws_dx_jobs WHERE id=?", multi).Scan(&arn, &chars, &size); err != nil || size-chars != 500 {
		t.Fatalf("details of %d bytes and %d characters %v", size, chars, err)
	}
	need := e.jobCharge(f.importDetails("tiny"))
	boundary := func(stage string) {
		t.Helper()
		filler := strings.Repeat("f", 32)
		e.fillTo("us-east-1", arn, filler, need-1)
		e.unchanged(stage+": one byte short", func() reply { return e.api("POST", "/v1/jobs", f.importDetails("tiny")) }, 400, "ValidationException")
		e.fillTo("us-east-1", arn, filler, need)
		id := e.job(f.importDetails("tiny"))
		if e.spent("us-east-1") != dxRegionBytes {
			t.Fatalf("%s: budget used %d of %d", stage, e.spent("us-east-1"), dxRegionBytes)
		}
		inject(t, e.h.db, "DELETE FROM aws_dx_jobs WHERE id IN ('"+id+"','"+filler+"')")
	}
	boundary("multi-byte details")
	// Started without its object, the job fails with errors that quote the key.
	e.ok("PATCH", "/v1/jobs/"+multi, nil, 202)
	if err := e.h.db.QueryRow("SELECT length(errors),length(CAST(errors AS BLOB)) FROM aws_dx_jobs WHERE id=? AND state='ERROR'", multi).Scan(&chars, &size); err != nil || size-chars < 500 {
		t.Fatalf("errors of %d bytes and %d characters %v", size, chars, err)
	}
	boundary("multi-byte errors")
}

// spent is a Region's charge as the budget documents it: its asset bytes, plus
// for each of its jobs the bytes of the details and either the error reserve
// (WAITING) or the bytes of the stored errors.
func (e *dxEnv) spent(region string) int64 {
	e.t.Helper()
	var n int64
	if err := e.h.db.QueryRow(`SELECT
 (SELECT coalesce(sum(a.size),0) FROM aws_dx_assets a JOIN aws_catalog_resources r ON r.arn=a.revision WHERE r.region=?)
 +(SELECT coalesce(sum(length(CAST(details AS BLOB))+CASE WHEN state='WAITING' THEN ? ELSE length(CAST(errors AS BLOB)) END),0) FROM aws_dx_jobs WHERE region=?)`,
		region, dxJobErrorReserve, region).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// jobCharge is what a WAITING job created with body is charged in us-east-1.
// It creates the job to measure it and deletes it again.
func (e *dxEnv) jobCharge(body map[string]any) int64 {
	e.t.Helper()
	id := e.job(body)
	var n int64
	if err := e.h.db.QueryRow("SELECT length(CAST(details AS BLOB)) FROM aws_dx_jobs WHERE id=?", id).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	inject(e.t, e.h.db, "DELETE FROM aws_dx_jobs WHERE id='"+id+"'")
	return n + dxJobErrorReserve
}

// fillTo leaves exactly room bytes of a Region's budget free by (re)writing
// the ASCII details of one injected WAITING job of the given revision.
func (e *dxEnv) fillTo(region, revisionARN, id string, room int64) {
	e.t.Helper()
	inject(e.t, e.h.db, "DELETE FROM aws_dx_jobs WHERE id='"+id+"'")
	filler := dxRegionBytes - e.spent(region) - room - dxJobErrorReserve
	if filler < 0 {
		e.t.Fatalf("no room for a filler: %d", filler)
	}
	inject(e.t, e.h.db, fmt.Sprintf("INSERT INTO aws_dx_jobs(id,region,revision,dataset,revid,type,state,details,errors,created_ms,updated_ms) VALUES('%s','%s','%s','d','r','IMPORT_ASSETS_FROM_S3','WAITING',printf('%%.*c',%d,'x'),'[]',%d,%d)",
		id, region, revisionARN, filler, e.h.now.UnixMilli(), e.h.now.UnixMilli()))
}

// The REST paths of Data Exchange (/v1/jobs, /v1/data-sets/...) are also valid
// S3 bucket paths, so an unsigned Send from the embedded reference reaches Data
// Exchange only when it carries X-Simulator-Service. Scalar sends an optional
// header only after the user ticks it; the reference must require it with the
// service as default, as it does for the other shared REST paths.
func TestDataExchangeReferenceRequiresTheRoutingHeader(t *testing.T) {
	h := newHarness(t, dataExchange)
	paths := h.engine.OpenAPI()["dataexchange"]["paths"].(map[string]any)
	seen := 0
	for path, methods := range paths {
		for method, raw := range methods.(map[string]any) {
			var header map[string]any
			for _, p := range raw.(map[string]any)["parameters"].([]any) {
				if p.(map[string]any)["name"] == "X-Simulator-Service" {
					header = p.(map[string]any)
				}
			}
			if header == nil || header["in"] != "header" || header["required"] != true || header["example"] != "dataexchange" ||
				header["schema"].(map[string]any)["default"] != "dataexchange" {
				t.Fatalf("%s %s: routing header %v", method, path, header)
			}
			seen++
		}
	}
	if seen != 19 {
		t.Fatalf("bound operations in the reference: %d", seen)
	}
}

// A client that goes away while StartJob is moving bytes (its HTTP deadline
// expires, or it cancels the request) leaves nothing half-written: the import
// stores no asset, the export removes the object it had already written, and
// the job stays WAITING. A retry then completes the job exactly once. The
// request runs through a real HTTP server, so the disconnect reaches the
// handler as the request context, not as an injected error.
func TestDataExchangeClientDisconnectDuringTransferWritesNothing(t *testing.T) {
	for _, c := range []struct{ kind, client string }{
		{"import", "deadline"}, {"import", "cancel"}, {"export", "deadline"}, {"export", "cancel"},
	} {
		t.Run(c.kind+"/"+c.client, func(t *testing.T) {
			e := newDX(t)
			f := e.fixture()
			e.object("us-east-1", "src", "a", []byte("first"))
			e.object("us-east-1", "src", "b", []byte("second"))
			job := e.job(f.importDetails("a", "b"))
			if c.kind == "export" {
				e.ok("PATCH", "/v1/jobs/"+job, nil, 202)
				var dests []map[string]any
				for _, a := range e.assets(f) {
					dests = append(dests, map[string]any{"AssetId": a["Id"], "Bucket": "dst", "Key": "out/" + str(a["Name"])})
				}
				job = e.job(f.exportDetails(dests...))
			}
			// The second read (import) or write (export) waits for the client to
			// leave; the first one has already happened inside the transaction.
			reached := make(chan struct{})
			var calls atomic.Int32
			hold := func(ctx context.Context) {
				if calls.Add(1) == 2 {
					close(reached)
					// Bounded, so a handler that ignores the client fails the
					// assertions below instead of hanging.
					select {
					case <-ctx.Done():
					case <-time.After(5 * time.Second):
					}
				}
			}
			fake := dxFakeS3()
			e.h.engine.cfg.DataExchangeS3 = &DataExchangeObjects{
				Read: func(ctx context.Context, tx *sql.Tx, region, bucket, key string) ([]byte, error) {
					if c.kind == "import" {
						hold(ctx)
					}
					// The bridge does not watch the client: the engine must.
					return fake.Read(context.Background(), tx, region, bucket, key)
				},
				Write: func(ctx context.Context, tx *sql.Tx, region, bucket, key string, data []byte) error {
					if c.kind == "export" {
						hold(ctx)
					}
					return fake.Write(context.Background(), tx, region, bucket, key, data)
				},
			}
			before := e.dump()
			server := httptest.NewServer(e.h.engine)
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			client := &http.Client{}
			wantRequestErr := error(context.Canceled)
			if c.client == "deadline" {
				client.Timeout = 300 * time.Millisecond
				wantRequestErr = context.DeadlineExceeded
			} else {
				go func() {
					select {
					case <-reached:
						cancel()
					case <-ctx.Done():
					}
				}()
			}
			req, err := http.NewRequestWithContext(ctx, "PATCH", server.URL+"/v1/jobs/"+job, nil)
			if err != nil {
				t.Fatal(err)
			}
			sign(req, "dataexchange", "us-east-1")
			resp, err := client.Do(req)
			if err == nil {
				resp.Body.Close()
				t.Fatalf("the client received %d although it left during the transfer", resp.StatusCode)
			}
			select {
			case <-reached:
			default:
				t.Fatalf("the client left before the second transfer began: %v", err)
			}
			if !errors.Is(err, wantRequestErr) {
				t.Fatalf("client error: got %v, want %v", err, wantRequestErr)
			}
			server.Close() // waits for the handler to return before state assertions
			if after := e.dump(); after != before {
				t.Fatalf("a disconnected StartJob changed state:\n%s\n---\n%s", before, after)
			}
			if _, ok := e.read("us-east-1", "dst", "out/a"); ok {
				t.Fatal("the export left the first object written")
			}
			if got := e.ok("GET", "/v1/jobs/"+job, nil, 200).body["State"]; got != "WAITING" {
				t.Fatalf("state after disconnect %v", got)
			}
			e.h.engine.cfg.DataExchangeS3 = fake
			e.ok("PATCH", "/v1/jobs/"+job, nil, 202)
			if got := e.ok("GET", "/v1/jobs/"+job, nil, 200).body["State"]; got != "COMPLETED" {
				t.Fatalf("retry state %v", got)
			}
			if assets := e.assets(f); len(assets) != 2 {
				t.Fatalf("assets after retry %v", assets)
			}
			if c.kind == "export" {
				for key, want := range map[string]string{"out/a": "first", "out/b": "second"} {
					if data, ok := e.read("us-east-1", "dst", key); !ok || string(data) != want {
						t.Fatalf("%s after retry: %q %v", key, data, ok)
					}
				}
			}
		})
	}
}
