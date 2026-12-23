package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// qsFaultEngine serves Quick Sight on a fault-injecting database with the
// two native S3 tables an ingestion reads.
func qsFaultEngine(t *testing.T, db *sql.DB) func(ctx context.Context, method, path string, body any) error {
	t.Helper()
	for _, statement := range []string{
		"CREATE TABLE IF NOT EXISTS buckets(name TEXT PRIMARY KEY, region TEXT NOT NULL)",
		"CREATE TABLE IF NOT EXISTS objects(bucket TEXT NOT NULL, key TEXT NOT NULL, data BLOB NOT NULL, PRIMARY KEY(bucket,key))",
		"INSERT INTO buckets VALUES('sales','us-east-1')",
		"INSERT INTO objects VALUES('sales','manifest.json','" + `{"fileLocations":[{"URIs":["s3://sales/a.csv"]}]}` + "')",
		"INSERT INTO objects VALUES('sales','a.csv','region,amount\nx,1\n')",
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: (&policy{deny: map[string]bool{}}).authorize, QuickSightObject: core.ReadObjectSnapshot,
		Now: func() time.Time { return time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC) }}, []*Service{quickSight})
	if err != nil {
		t.Fatal(err)
	}
	return func(ctx context.Context, method, path string, body any) error {
		var data []byte
		if body != nil {
			data, _ = json.Marshal(body)
		}
		req := httptest.NewRequest(method, qsBase+path, bytes.NewReader(data)).WithContext(ctx)
		sign(req, "quicksight", "us-east-1")
		recorder := httptest.NewRecorder()
		e.ServeHTTP(recorder, req)
		if recorder.Code != 200 {
			return fmt.Errorf("%s %s: %d %s", method, path, recorder.Code, recorder.Body.String())
		}
		return nil
	}
}

// qsFaultSeed stores a data source, a dataset, a group, an analysis and a
// dashboard shared with the group.
func qsFaultSeed(t *testing.T, call func(context.Context, string, string, any) error) {
	t.Helper()
	ctx := context.Background()
	def := qsDefinitionBody(map[string]string{"s": "sales"}, "amount")
	for _, step := range []struct {
		method, path string
		body         any
	}{
		{"POST", "/data-sources", qsSourceBody("orders", "manifest.json")},
		{"POST", "/data-sets", qsSetBody("sales", "orders", "region", "amount")},
		{"POST", "/namespaces/default/groups", map[string]any{"GroupName": "team", "Description": "d"}},
		{"POST", "/analyses/a1", map[string]any{"Name": "A", "Definition": def}},
		{"POST", "/dashboards/d1", map[string]any{"Name": "D", "Definition": def, "VersionDescription": "v1",
			"Permissions": []any{map[string]any{"Principal": qsARNPrefix + "group/default/team", "Actions": []any{qsOwnerAction}}}}},
		{"PUT", "/dashboards/d1", map[string]any{"Name": "D", "Definition": def}},
	} {
		if err := call(ctx, step.method, step.path, step.body); err != nil {
			t.Fatal(err)
		}
	}
}

func TestQuickSightWritesAreAtomicUnderStorageFaults(t *testing.T) {
	def := qsDefinitionBody(map[string]string{"s": "sales"}, "region")
	writes := []struct {
		name, method, path string
		body               any
	}{
		{"create data source", "POST", "/data-sources", qsSourceBody("more", "manifest.json")},
		{"update data source", "PUT", "/data-sources/orders", map[string]any{"Name": "o", "DataSourceParameters": qsSourceBody("x", "manifest.json")["DataSourceParameters"]}},
		{"delete data source", "DELETE", "/data-sources/orders", nil},
		{"create data set", "POST", "/data-sets", qsSetBody("more", "orders", "region", "amount")},
		{"update data set", "PUT", "/data-sets/sales", qsUpdateSetBody("sales", "orders", "region", "amount")},
		{"delete data set", "DELETE", "/data-sets/sales", nil},
		{"create ingestion", "PUT", "/data-sets/sales/ingestions/i1", map[string]any{}},
		{"create group", "POST", "/namespaces/default/groups", map[string]any{"GroupName": "more"}},
		{"delete group", "DELETE", "/namespaces/default/groups/team", nil},
		{"create analysis", "POST", "/analyses/a2", map[string]any{"Name": "A", "Definition": def}},
		{"update analysis", "PUT", "/analyses/a1", map[string]any{"Name": "B", "Definition": def}},
		{"delete analysis", "DELETE", "/analyses/a1", nil},
		{"force delete analysis", "DELETE", "/analyses/a1?force-delete-without-recovery=true", nil},
		{"create dashboard", "POST", "/dashboards/d2", map[string]any{"Name": "D", "Definition": def,
			"Permissions": []any{map[string]any{"Principal": qsARNPrefix + "group/default/team", "Actions": []any{"quicksight:DescribeDashboard"}}}}},
		{"update dashboard", "PUT", "/dashboards/d1", map[string]any{"Name": "E", "Definition": def}},
		{"publish version", "PUT", "/dashboards/d1/versions/2", nil},
		{"delete version", "DELETE", "/dashboards/d1?version-number=2", nil},
		{"delete dashboard", "DELETE", "/dashboards/d1", nil},
		{"share", "PUT", "/dashboards/d1/permissions", map[string]any{"GrantPermissions": []any{map[string]any{"Principal": qsARNPrefix + "group/default/team", "Actions": []any{"quicksight:DescribeDashboard"}}},
			"RevokePermissions": []any{}}},
	}
	for _, w := range writes {
		t.Run(w.name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				call := qsFaultEngine(t, db)
				qsFaultSeed(t, call)
				return func(ctx context.Context) error { return call(ctx, w.method, w.path, w.body) }
			})
		})
	}
	t.Run("restore analysis", func(t *testing.T) {
		sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
			call := qsFaultEngine(t, db)
			qsFaultSeed(t, call)
			if err := call(context.Background(), "DELETE", "/analyses/a1", nil); err != nil {
				t.Fatal(err)
			}
			return func(ctx context.Context) error { return call(ctx, "POST", "/restore/analyses/a1", nil) }
		})
	})
}

// Every read reports a storage fault instead of answering from partial data.
func TestQuickSightReadsReportStorageFaults(t *testing.T) {
	reads := []string{"/data-sources", "/data-sources/orders", "/data-sets", "/data-sets/sales", "/data-sets/sales/ingestions",
		"/namespaces/default/groups", "/namespaces/default/groups/team", "/analyses", "/analyses/a1", "/analyses/a1/definition",
		"/dashboards", "/dashboards/d1", "/dashboards/d1?alias-name=$LATEST", "/dashboards/d1/definition", "/dashboards/d1/versions", "/dashboards/d1/permissions"}
	for _, path := range reads {
		t.Run(path, func(t *testing.T) {
			sweepFaultsMode(t, faultReported, func(t *testing.T, db *sql.DB) func(context.Context) error {
				call := qsFaultEngine(t, db)
				qsFaultSeed(t, call)
				return func(ctx context.Context) error { return call(ctx, "GET", path, nil) }
			})
		})
	}
	t.Run("search", func(t *testing.T) {
		sweepFaultsMode(t, faultReported, func(t *testing.T, db *sql.DB) func(context.Context) error {
			call := qsFaultEngine(t, db)
			qsFaultSeed(t, call)
			return func(ctx context.Context) error {
				return call(ctx, "POST", "/search/dashboards", map[string]any{"Filters": []any{map[string]any{"Operator": "StringEquals", "Name": "QUICKSIGHT_OWNER", "Value": qsARNPrefix + "group/default/team"}}})
			}
		})
	})
	t.Run("describe ingestion", func(t *testing.T) {
		sweepFaultsMode(t, faultReported, func(t *testing.T, db *sql.DB) func(context.Context) error {
			call := qsFaultEngine(t, db)
			qsFaultSeed(t, call)
			if err := call(context.Background(), "PUT", "/data-sets/sales/ingestions/i1", map[string]any{}); err != nil {
				t.Fatal(err)
			}
			return func(ctx context.Context) error { return call(ctx, "GET", "/data-sets/sales/ingestions/i1", nil) }
		})
	})
}
