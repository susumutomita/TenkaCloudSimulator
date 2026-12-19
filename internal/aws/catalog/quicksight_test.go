package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const qsBase = "/accounts/000000000000"

type qsTest struct {
	*harness
	// decide overrides the decision for an action, or an action and resource.
	decide map[string]string
	// hook runs once per authorization, outside the policy lock.
	hook func(action, resource string)
}

func newQSTest(t *testing.T) *qsTest {
	t.Helper()
	h := newHarness(t, quickSight)
	h.engine.cfg.QuickSightObject = core.ReadObjectSnapshot
	// A clock with milliseconds, so a revert to second precision shows.
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	for _, bucket := range [][2]string{{"sales", "us-east-1"}, {"tokyo", "ap-northeast-1"}} {
		if _, err := h.db.Exec("INSERT INTO buckets(name,region,created) VALUES(?,?,?)", bucket[0], bucket[1], h.now.String()); err != nil {
			t.Fatal(err)
		}
	}
	s := &qsTest{harness: h, decide: map[string]string{}}
	h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if s.hook != nil {
			s.hook(action, resource)
		}
		h.policy.mu.Lock()
		d, ok := s.decide[action+" "+resource]
		if !ok {
			d, ok = s.decide[action]
		}
		h.policy.mu.Unlock()
		if ok {
			h.policy.mu.Lock()
			h.policy.calls = append(h.policy.calls, principal+" "+action+" "+resource)
			h.policy.mu.Unlock()
			return d, nil
		}
		return h.policy.authorize(ctx, principal, action, resource)
	}
	return s
}

func (s *qsTest) put(bucket, key, body string) {
	s.t.Helper()
	if _, err := s.db.Exec(`INSERT INTO objects(bucket,key,content_type,etag,modified,data) VALUES(?,?,'text/csv','etag','now',?)
		ON CONFLICT(bucket,key) DO UPDATE SET data=excluded.data`, bucket, key, []byte(body)); err != nil {
		s.t.Fatal(err)
	}
}

func (s *qsTest) call(method, path string, body any) reply {
	s.t.Helper()
	return s.rest("quicksight", method, qsBase+path, body)
}

// region sends one request signed for a Region.
func (s *qsTest) region(region, method, path string, body any) reply {
	s.t.Helper()
	var data []byte
	if body != nil {
		data, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, qsBase+path, bytes.NewReader(data))
	sign(req, "quicksight", region)
	return s.do(req)
}

func qsManifestText(uris ...string) string {
	quoted := make([]string, len(uris))
	for i, uri := range uris {
		quoted[i] = fmt.Sprintf("%q", uri)
	}
	return `{"fileLocations":[{"URIs":[` + strings.Join(quoted, ",") + `]}],"globalUploadSettings":{"format":"CSV","containsHeader":"true"}}`
}

func qsSourceBody(name, key string) map[string]any {
	return map[string]any{"DataSourceId": name, "Name": name, "Type": "S3",
		"DataSourceParameters": map[string]any{"S3Parameters": map[string]any{"ManifestFileLocation": map[string]any{"Bucket": "sales", "Key": key}}}}
}

func qsSetBody(id, source string, columns ...string) map[string]any {
	list := []any{}
	for _, c := range columns {
		list = append(list, map[string]any{"Name": c, "Type": "STRING"})
	}
	return map[string]any{"DataSetId": id, "Name": id, "ImportMode": "SPICE", "PhysicalTableMap": map[string]any{"orders": map[string]any{
		"S3Source": map[string]any{"DataSourceArn": "arn:aws:quicksight:us-east-1:000000000000:datasource/" + source, "InputColumns": list}}}}
}

func qsDefinitionBody(sets map[string]string, column string) map[string]any {
	declarations := []any{}
	identifiers := []string{}
	for identifier, id := range sets {
		declarations = append(declarations, map[string]any{"Identifier": identifier, "DataSetArn": "arn:aws:quicksight:us-east-1:000000000000:dataset/" + id})
		identifiers = append(identifiers, identifier)
	}
	sheet := map[string]any{"SheetId": "s1", "Name": "Overview"}
	if column != "" {
		field := map[string]any{"FieldId": "f1", "Column": map[string]any{"DataSetIdentifier": identifiers[0], "ColumnName": column}}
		wells := map[string]any{"TableUnaggregatedFieldWells": map[string]any{"Values": []any{field}}}
		visual := map[string]any{"TableVisual": map[string]any{"VisualId": "v1", "ChartConfiguration": map[string]any{"FieldWells": wells}}}
		sheet["Visuals"] = []any{visual}
	}
	return map[string]any{"DataSetIdentifierDeclarations": declarations, "Sheets": []any{sheet}}
}

// qsUpdateSetBody is qsSetBody without the identifier, which UpdateDataSet
// carries in its path.
func qsUpdateSetBody(id, source string, columns ...string) map[string]any {
	b := qsSetBody(id, source, columns...)
	delete(b, "DataSetId")
	return b
}

// seed creates the data source orders over a two-file manifest and the
// dataset sales with columns region and amount.
func (s *qsTest) seed() {
	s.t.Helper()
	s.put("sales", "manifest.json", qsManifestText("s3://sales/a.csv", "s3://sales/b.csv"))
	s.put("sales", "a.csv", "region,amount\neast,10\nwest,20\n")
	s.put("sales", "b.csv", "region,amount\r\nnorth,\"3,5\"\r\nbroken\r\n")
	expect(s.t, s.call("POST", "/data-sources", qsSourceBody("orders", "manifest.json")), 200, "")
	expect(s.t, s.call("POST", "/data-sets", qsSetBody("sales", "orders", "region", "amount")), 200, "")
}

func (s *qsTest) group(name string) string {
	s.t.Helper()
	r := s.call("POST", "/namespaces/default/groups", map[string]any{"GroupName": name})
	expect(s.t, r, 200, "")
	return r.body["Group"].(map[string]any)["Arn"].(string)
}

func (s *qsTest) dump() string {
	s.t.Helper()
	var out strings.Builder
	for _, table := range []string{"aws_qs_data_sources", "aws_qs_data_sets", "aws_qs_ingestions", "aws_qs_refreshes", "aws_qs_groups", "aws_qs_analyses", "aws_qs_dashboards", "aws_qs_dashboard_versions", "aws_qs_dashboard_grants"} {
		rows, err := s.db.Query("SELECT * FROM " + table + " ORDER BY 1,2")
		if err != nil {
			s.t.Fatal(err)
		}
		columns, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				s.t.Fatal(err)
			}
			fmt.Fprintln(&out, table, values)
		}
		rows.Close()
	}
	return out.String()
}

func (s *qsTest) restart() {
	s.t.Helper()
	engine, err := New(s.db, s.engine.cfg, []*Service{quickSight})
	if err != nil {
		s.t.Fatal(err)
	}
	s.engine = engine
}

func qsNum(v any) int64 {
	n, _ := v.(json.Number).Int64()
	return n
}

func TestQuickSightImportsABoundedDatasetFromS3(t *testing.T) {
	s := newQSTest(t)
	s.seed()
	described := s.call("GET", "/data-sources/orders", nil)
	expect(t, described, 200, "")
	source := described.body["DataSource"].(map[string]any)
	if source["Type"] != "S3" || source["Status"] != "CREATION_SUCCESSFUL" || described.body["RequestId"] == "" {
		t.Fatalf("data source %s", described.raw)
	}
	if _, ok := source["CreatedTime"].(json.Number); !ok {
		t.Fatalf("CreatedTime is not epoch seconds: %s", described.raw)
	}
	if !strings.Contains(described.raw, `"CreatedTime":1793966400.123`) {
		t.Fatalf("CreatedTime lost its milliseconds: %s", described.raw)
	}
	ingestions := s.call("GET", "/data-sets/sales/ingestions", nil)
	expect(t, ingestions, 200, "")
	list := ingestions.body["Ingestions"].([]any)
	if len(list) != 1 {
		t.Fatalf("ingestions %s", ingestions.raw)
	}
	first := list[0].(map[string]any)
	row := first["RowInfo"].(map[string]any)
	if first["IngestionStatus"] != "COMPLETED" || first["RequestType"] != "INITIAL_INGESTION" || qsNum(row["RowsIngested"]) != 3 || qsNum(row["RowsDropped"]) != 1 || qsNum(row["TotalRowsInDataset"]) != 3 {
		t.Fatalf("ingestion %s", ingestions.raw)
	}
	set := s.call("GET", "/data-sets/sales", nil)
	expect(t, set, 200, "")
	if cols := set.body["DataSet"].(map[string]any)["OutputColumns"].([]any); len(cols) != 2 {
		t.Fatalf("columns %s", set.raw)
	}
}

func TestQuickSightDashboardLifecycleAndSharing(t *testing.T) {
	s := newQSTest(t)
	s.seed()
	analysts := s.group("analysts")
	viewers := s.group("viewers")
	def := qsDefinitionBody(map[string]string{"sales": "sales"}, "amount")
	created := s.call("POST", "/dashboards/revenue", map[string]any{"Name": "Revenue", "Definition": def, "VersionDescription": "first",
		"Permissions": []any{map[string]any{"Principal": analysts, "Actions": []any{"quicksight:DescribeDashboard", qsOwnerAction}}}})
	expect(t, created, 200, "")
	if created.body["VersionArn"] != "arn:aws:quicksight:us-east-1:000000000000:dashboard/revenue/version/1" || created.body["CreationStatus"] != "CREATION_SUCCESSFUL" {
		t.Fatalf("created %s", created.raw)
	}
	got := s.call("GET", "/dashboards/revenue", nil)
	expect(t, got, 200, "")
	version := got.body["Dashboard"].(map[string]any)["Version"].(map[string]any)
	if qsNum(version["VersionNumber"]) != 1 || version["Description"] != "first" || version["DataSetArns"].([]any)[0] != "arn:aws:quicksight:us-east-1:000000000000:dataset/sales" {
		t.Fatalf("dashboard %s", got.raw)
	}
	// Update creates version 2 without publishing it.
	def2 := qsDefinitionBody(map[string]string{"sales": "sales"}, "region")
	updated := s.call("PUT", "/dashboards/revenue", map[string]any{"Name": "Revenue v2", "Definition": def2})
	expect(t, updated, 200, "")
	if updated.body["VersionArn"] != "arn:aws:quicksight:us-east-1:000000000000:dashboard/revenue/version/2" {
		t.Fatalf("updated %s", updated.raw)
	}
	if v := s.call("GET", "/dashboards/revenue", nil).body["Dashboard"].(map[string]any)["Version"].(map[string]any); qsNum(v["VersionNumber"]) != 1 {
		t.Fatalf("an update published itself: %v", v)
	}
	if v := s.call("GET", "/dashboards/revenue?alias-name=$LATEST", nil).body["Dashboard"].(map[string]any)["Version"].(map[string]any); qsNum(v["VersionNumber"]) != 2 {
		t.Fatalf("latest %v", v)
	}
	expect(t, s.call("PUT", "/dashboards/revenue/versions/2", nil), 200, "")
	summary := s.call("GET", "/dashboards", nil).body["DashboardSummaryList"].([]any)[0].(map[string]any)
	if qsNum(summary["PublishedVersionNumber"]) != 2 || summary["Name"] != "Revenue v2" {
		t.Fatalf("summary %v", summary)
	}
	definition := s.call("GET", "/dashboards/revenue/definition?version-number=1", nil)
	expect(t, definition, 200, "")
	if !strings.Contains(definition.raw, `"ColumnName":"amount"`) {
		t.Fatalf("definition %s", definition.raw)
	}
	expect(t, s.call("DELETE", "/dashboards/revenue?version-number=2", nil), 409, "ConflictException")
	expect(t, s.call("DELETE", "/dashboards/revenue?version-number=1", nil), 200, "")
	expect(t, s.call("GET", "/dashboards/revenue?version-number=1", nil), 404, "ResourceNotFoundException")

	// Sharing decides what a group finds.
	search := func(name, value string) []string {
		t.Helper()
		r := s.call("POST", "/search/dashboards", map[string]any{"Filters": []any{map[string]any{"Operator": "StringEquals", "Name": name, "Value": value}}})
		expect(t, r, 200, "")
		var ids []string
		for _, item := range r.body["DashboardSummaryList"].([]any) {
			ids = append(ids, item.(map[string]any)["DashboardId"].(string))
		}
		return ids
	}
	if got := search("DIRECT_QUICKSIGHT_OWNER", analysts); len(got) != 1 {
		t.Fatalf("owner search %v", got)
	}
	if got := search("QUICKSIGHT_VIEWER_OR_OWNER", viewers); len(got) != 0 {
		t.Fatalf("viewers see an unshared dashboard: %v", got)
	}
	shared := s.call("PUT", "/dashboards/revenue/permissions", map[string]any{"GrantPermissions": []any{map[string]any{"Principal": viewers, "Actions": []any{"quicksight:DescribeDashboard", "quicksight:QueryDashboard"}}}})
	expect(t, shared, 200, "")
	if got := search("DIRECT_QUICKSIGHT_VIEWER_OR_OWNER", viewers); len(got) != 1 {
		t.Fatalf("viewer search %v", got)
	}
	if got := search("DIRECT_QUICKSIGHT_OWNER", viewers); len(got) != 0 {
		t.Fatalf("a viewer is an owner: %v", got)
	}
	if got := search("DIRECT_QUICKSIGHT_SOLE_OWNER", analysts); len(got) != 1 {
		t.Fatalf("sole owner %v", got)
	}
	expect(t, s.call("PUT", "/dashboards/revenue/permissions", map[string]any{"GrantPermissions": []any{map[string]any{"Principal": viewers, "Actions": []any{qsOwnerAction}}}}), 200, "")
	if got := search("DIRECT_QUICKSIGHT_SOLE_OWNER", analysts); len(got) != 0 {
		t.Fatalf("sole owner with a co-owner %v", got)
	}
	revoked := s.call("PUT", "/dashboards/revenue/permissions", map[string]any{"RevokePermissions": []any{map[string]any{"Principal": viewers, "Actions": []any{"quicksight:DescribeDashboard", "quicksight:QueryDashboard", qsOwnerAction}}}})
	expect(t, revoked, 200, "")
	if perms := revoked.body["Permissions"].([]any); len(perms) != 1 {
		t.Fatalf("revoke left %s", revoked.raw)
	}
	if got := search("QUICKSIGHT_VIEWER_OR_OWNER", viewers); len(got) != 0 {
		t.Fatalf("revoked group still finds it: %v", got)
	}
	if got := search("DASHBOARD_NAME", "v2"); len(got) != 1 {
		t.Fatalf("name search %v", got)
	}
	// Deleting a group removes its grants.
	expect(t, s.call("DELETE", "/namespaces/default/groups/analysts", nil), 200, "")
	if perms := s.call("GET", "/dashboards/revenue/permissions", nil).body["Permissions"].([]any); len(perms) != 0 {
		t.Fatalf("grants of a deleted group remain: %v", perms)
	}
	s.restart()
	expect(t, s.call("GET", "/dashboards/revenue", nil), 200, "")
	expect(t, s.call("DELETE", "/dashboards/revenue", nil), 200, "")
	expect(t, s.call("GET", "/dashboards/revenue", nil), 404, "ResourceNotFoundException")
}

// The served reference makes Scalar send X-Simulator-Service on every Quick
// Sight path, because an unsigned /accounts/... request is otherwise claimed
// by the S3 router, and documents AccessDeniedException as HTTP 401, the status
// the engine answers.
func TestQuickSightReferenceRoutesUnsignedSendAndDocumentsTheWire(t *testing.T) {
	s := newQSTest(t)
	paths := s.engine.OpenAPI()["quicksight"]["paths"].(map[string]any)
	if len(paths) < 25 {
		t.Fatalf("only %d paths", len(paths))
	}
	for path, item := range paths {
		for method, raw := range item.(map[string]any) {
			op := raw.(map[string]any)
			header := op["parameters"].([]any)[0].(map[string]any)
			if header["name"] != "X-Simulator-Service" || header["required"] != true || header["example"] != "quicksight" || header["schema"].(map[string]any)["default"] != "quicksight" {
				t.Fatalf("%s %s route header: %v", method, path, header)
			}
			responses := op["responses"].(map[string]any)
			if responses["401"] == nil || responses["403"] != nil || responses["409"] == nil {
				t.Fatalf("%s %s responses: %v", method, path, responses)
			}
		}
	}
	s.decide["quicksight:ListDashboards"] = "explicit-deny"
	expect(t, s.call("GET", "/dashboards", nil), 401, "AccessDeniedException")
	// An unsigned request routed by the header reaches Quick Sight.
	req := httptest.NewRequest("GET", qsBase+"/data-sources", nil)
	req.Header.Set("X-Simulator-Service", "quicksight")
	expect(t, s.do(req), 200, "")
}
