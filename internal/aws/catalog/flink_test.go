package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	flinkRole  = "arn:aws:iam::000000000000:role/flink-service"
	flinkRole2 = "arn:aws:iam::000000000000:role/flink-service-2"
)

type flinkTest struct{ *harness }

func newFlinkTest(t *testing.T) *flinkTest {
	t.Helper()
	return &flinkTest{newHarness(t, managedFlink)}
}

// send performs one JSON 1.1 request signed for a Region. It never calls
// t.Fatal, so it is safe in goroutines.
func (f *flinkTest) send(region, op string, input any) reply {
	b := f.binding(flinkModel)
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+"."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-"+b.model.Metadata.JSONVersion)
	sign(req, b.signingName(), region)
	recorder := httptest.NewRecorder()
	f.engine.ServeHTTP(recorder, req)
	out := reply{status: recorder.Code, header: recorder.Header(), raw: recorder.Body.String()}
	decoder := json.NewDecoder(bytes.NewReader(recorder.Body.Bytes()))
	decoder.UseNumber()
	_ = decoder.Decode(&out.body)
	return out
}

func (f *flinkTest) call(op string, input any) reply {
	f.t.Helper()
	return f.send("us-east-1", op, input)
}

func (f *flinkTest) create(name string, extra map[string]any) reply {
	f.t.Helper()
	input := map[string]any{"ApplicationName": name, "RuntimeEnvironment": "FLINK-1_20", "ServiceExecutionRole": flinkRole}
	for k, v := range extra {
		input[k] = v
	}
	return f.call("CreateApplication", input)
}

func (f *flinkTest) detail(r reply) map[string]any {
	f.t.Helper()
	detail, ok := r.body["ApplicationDetail"].(map[string]any)
	if !ok {
		f.t.Fatalf("no ApplicationDetail in %s", r.raw)
	}
	return detail
}

func (f *flinkTest) count(table string) int {
	f.t.Helper()
	var n int
	if err := f.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// dump renders every Flink table so a refused call can be compared with the
// state before it.
func (f *flinkTest) dump() string {
	f.t.Helper()
	var out strings.Builder
	for _, query := range []string{"SELECT * FROM aws_flink_applications ORDER BY arn", "SELECT * FROM aws_flink_versions ORDER BY arn,version"} {
		rows, err := f.db.Query(query)
		if err != nil {
			f.t.Fatal(err)
		}
		columns, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				f.t.Fatal(err)
			}
			fmt.Fprintln(&out, values...)
		}
		rows.Close()
	}
	return out.String()
}

func (f *flinkTest) restart() {
	f.t.Helper()
	engine, err := New(f.db, f.engine.cfg, []*Service{managedFlink})
	if err != nil {
		f.t.Fatal(err)
	}
	f.engine = engine
}

func TestFlinkApplicationLifecycleOverTheWire(t *testing.T) {
	f := newFlinkTest(t)
	created := f.create("orders", map[string]any{"ApplicationDescription": "order stream", "ApplicationMode": "STREAMING",
		"Tags": []any{map[string]any{"Key": "team", "Value": "data"}}})
	expect(t, created, 200, "")
	d := f.detail(created)
	if d["ApplicationARN"] != "arn:aws:kinesisanalytics:us-east-1:000000000000:application/orders" || d["ApplicationStatus"] != "READY" ||
		d["ApplicationVersionId"] != json.Number("1") || d["RuntimeEnvironment"] != "FLINK-1_20" || d["ServiceExecutionRole"] != flinkRole ||
		d["ApplicationDescription"] != "order stream" || d["ApplicationMode"] != "STREAMING" {
		t.Fatalf("unexpected detail %v", d)
	}
	for _, member := range []string{"CreateTimestamp", "LastUpdateTimestamp", "ApplicationVersionCreateTimestamp"} {
		if _, ok := d[member].(json.Number); !ok {
			t.Fatalf("%s must be epoch seconds on the wire, got %T %v", member, d[member], d[member])
		}
	}
	for _, absent := range []string{"ApplicationVersionUpdatedFrom", "ApplicationConfigurationDescription", "CloudWatchLoggingOptionDescriptions", "ConditionalToken"} {
		if _, ok := d[absent]; ok {
			t.Fatalf("%s must not be reported for a new application", absent)
		}
	}
	if got := f.detail(f.call("DescribeApplication", map[string]any{"ApplicationName": "orders", "IncludeAdditionalDetails": true})); fmt.Sprint(got) != fmt.Sprint(d) {
		t.Fatalf("describe differs from create:\n%v\n%v", got, d)
	}

	f.now = f.now.Add(time.Minute)
	updated := f.call("UpdateApplication", map[string]any{"ApplicationName": "orders", "CurrentApplicationVersionId": 1, "ServiceExecutionRoleUpdate": flinkRole2, "RuntimeEnvironmentUpdate": "FLINK-1_20"})
	expect(t, updated, 200, "")
	u := f.detail(updated)
	if u["ApplicationVersionId"] != json.Number("2") || u["ApplicationVersionUpdatedFrom"] != json.Number("1") || u["ServiceExecutionRole"] != flinkRole2 || u["CreateTimestamp"] != d["CreateTimestamp"] || u["LastUpdateTimestamp"] == d["LastUpdateTimestamp"] {
		t.Fatalf("unexpected updated detail %v", u)
	}
	v1 := f.call("DescribeApplicationVersion", map[string]any{"ApplicationName": "orders", "ApplicationVersionId": 1})
	expect(t, v1, 200, "")
	old := v1.body["ApplicationVersionDetail"].(map[string]any)
	if old["ServiceExecutionRole"] != flinkRole || old["ApplicationVersionId"] != json.Number("1") || old["LastUpdateTimestamp"] != d["LastUpdateTimestamp"] {
		t.Fatalf("version 1 must keep its role and timestamps: %v", old)
	}
	if _, ok := old["ApplicationVersionUpdatedFrom"]; ok {
		t.Fatal("version 1 has no predecessor")
	}
	if current := f.call("DescribeApplicationVersion", map[string]any{"ApplicationName": "orders", "ApplicationVersionId": 2}).body["ApplicationVersionDetail"].(map[string]any); current["ServiceExecutionRole"] != flinkRole2 || current["ApplicationVersionUpdatedFrom"] != json.Number("1") {
		t.Fatalf("version 2 detail %v", current)
	}
	versions := f.call("ListApplicationVersions", map[string]any{"ApplicationName": "orders"})
	expect(t, versions, 200, "")
	if fmt.Sprint(versions.body["ApplicationVersionSummaries"]) != "[map[ApplicationStatus:READY ApplicationVersionId:1] map[ApplicationStatus:READY ApplicationVersionId:2]]" {
		t.Fatalf("versions %v", versions.body)
	}
	if _, ok := versions.body["NextToken"]; ok {
		t.Fatal("a single page must carry no NextToken")
	}
	listed := f.call("ListApplications", map[string]any{})
	expect(t, listed, 200, "")
	if fmt.Sprint(listed.body["ApplicationSummaries"]) != "[map[ApplicationARN:arn:aws:kinesisanalytics:us-east-1:000000000000:application/orders ApplicationMode:STREAMING ApplicationName:orders ApplicationStatus:READY ApplicationVersionId:2 RuntimeEnvironment:FLINK-1_20]]" {
		t.Fatalf("summaries %v", listed.body)
	}

	arn := str(d["ApplicationARN"])
	expect(t, f.call("TagResource", map[string]any{"ResourceARN": arn, "Tags": []any{map[string]any{"Key": "stage", "Value": "prod"}, map[string]any{"Key": "team", "Value": "ml"}}}), 200, "")
	tags := f.call("ListTagsForResource", map[string]any{"ResourceARN": arn})
	if fmt.Sprint(tags.body["Tags"]) != "[map[Key:stage Value:prod] map[Key:team Value:ml]]" {
		t.Fatalf("tags %v", tags.raw)
	}
	expect(t, f.call("UntagResource", map[string]any{"ResourceARN": arn, "TagKeys": []any{"stage", "absent"}}), 200, "")
	if fmt.Sprint(f.call("ListTagsForResource", map[string]any{"ResourceARN": arn}).body["Tags"]) != "[map[Key:team Value:ml]]" {
		t.Fatal("untag must remove only the named key")
	}
	expect(t, f.call("UntagResource", map[string]any{"ResourceARN": arn, "TagKeys": []any{"team"}}), 200, "")
	if tags := f.call("ListTagsForResource", map[string]any{"ResourceARN": arn}); tags.status != 200 || fmt.Sprint(tags.body["Tags"]) != "[]" {
		t.Fatalf("an application without tags lists an empty array: %s", tags.raw)
	}

	stamp := d["CreateTimestamp"]
	// SDKs send whole epoch seconds, so a stamp one second away must fail and the
	// whole-second form of the real one must succeed.
	whole, _ := stamp.(json.Number).Float64()
	expect(t, f.call("DeleteApplication", map[string]any{"ApplicationName": "orders", "CreateTimestamp": int64(whole) + 1}), 400, "ConcurrentModificationException")
	if f.count("aws_flink_applications") != 1 {
		t.Fatal("a mismatching stamp must not delete")
	}
	stamp = int64(whole)
	deleted := f.call("DeleteApplication", map[string]any{"ApplicationName": "orders", "CreateTimestamp": stamp})
	expect(t, deleted, 200, "")
	if strings.TrimSpace(deleted.raw) != "{}" {
		t.Fatalf("delete returns an empty body, got %q", deleted.raw)
	}
	expect(t, f.call("DescribeApplication", map[string]any{"ApplicationName": "orders"}), 400, "ResourceNotFoundException")
	if f.count("aws_flink_applications") != 0 || f.count("aws_flink_versions") != 0 {
		t.Fatal("deleting an application must remove its versions")
	}
	if again := f.detail(f.create("orders", nil)); again["ApplicationVersionId"] != json.Number("1") {
		t.Fatalf("a recreated application starts at version 1: %v", again)
	}
}

func TestFlinkRefusalsLeaveNoTrace(t *testing.T) {
	f := newFlinkTest(t)
	expect(t, f.create("keep", nil), 200, "")
	before := f.dump()
	cases := []struct {
		name  string
		reply reply
		code  string
	}{
		{"duplicate", f.create("keep", nil), "ResourceInUseException"},
		{"configuration", f.create("cfg", map[string]any{"ApplicationConfiguration": map[string]any{}}), "UnsupportedOperationException"},
		{"logging", f.create("log", map[string]any{"CloudWatchLoggingOptions": []any{map[string]any{"LogStreamARN": "arn:aws:logs:us-east-1:000000000000:log-group:g:log-stream:s"}}}), "UnsupportedOperationException"},
		{"name pattern", f.create("bad name", nil), "InvalidRequestException"},
		{"runtime", f.create("rt", map[string]any{"RuntimeEnvironment": "FLINK-9_9"}), "InvalidRequestException"},
		{"role pattern", f.create("role", map[string]any{"ServiceExecutionRole": "not-an-arn"}), "InvalidRequestException"},
		{"mode", f.create("mode", map[string]any{"ApplicationMode": "BATCH"}), "InvalidRequestException"},
		{"missing role", f.call("CreateApplication", map[string]any{"ApplicationName": "x", "RuntimeEnvironment": "FLINK-1_20"}), "InvalidRequestException"},
		{"unknown member", f.create("unk", map[string]any{"Surprise": 1}), "InvalidRequestException"},
		{"too many tags", f.create("tags", map[string]any{"Tags": manyFlinkTags(51)}), "TooManyTagsException"},
		{"no version", f.call("UpdateApplication", map[string]any{"ApplicationName": "keep"}), "InvalidArgumentException"},
		{"conditional token", f.call("UpdateApplication", map[string]any{"ApplicationName": "keep", "ConditionalToken": "abc", "CurrentApplicationVersionId": 1}), "InvalidArgumentException"},
		{"update configuration", f.call("UpdateApplication", map[string]any{"ApplicationName": "keep", "CurrentApplicationVersionId": 1, "ApplicationConfigurationUpdate": map[string]any{}}), "InvalidArgumentException"},
		{"update run configuration", f.call("UpdateApplication", map[string]any{"ApplicationName": "keep", "CurrentApplicationVersionId": 1, "RunConfigurationUpdate": map[string]any{}}), "InvalidArgumentException"},
		{"update logging", f.call("UpdateApplication", map[string]any{"ApplicationName": "keep", "CurrentApplicationVersionId": 1, "CloudWatchLoggingOptionUpdates": []any{}}), "InvalidArgumentException"},
		{"stale version", f.call("UpdateApplication", map[string]any{"ApplicationName": "keep", "CurrentApplicationVersionId": 7}), "ConcurrentModificationException"},
		{"runtime to Studio", f.call("UpdateApplication", map[string]any{"ApplicationName": "keep", "CurrentApplicationVersionId": 1, "RuntimeEnvironmentUpdate": "ZEPPELIN-FLINK-3_0"}), "InvalidArgumentException"},
		{"runtime to SQL", f.call("UpdateApplication", map[string]any{"ApplicationName": "keep", "CurrentApplicationVersionId": 1, "RuntimeEnvironmentUpdate": "SQL-1_0"}), "InvalidArgumentException"},
		{"runtime to a closed Flink version", f.call("UpdateApplication", map[string]any{"ApplicationName": "keep", "CurrentApplicationVersionId": 1, "RuntimeEnvironmentUpdate": "FLINK-1_11"}), "InvalidArgumentException"},
		{"runtime not in the model", f.call("UpdateApplication", map[string]any{"ApplicationName": "keep", "CurrentApplicationVersionId": 1, "RuntimeEnvironmentUpdate": "FLINK-2_2"}), "InvalidRequestException"},
		{"update missing", f.call("UpdateApplication", map[string]any{"ApplicationName": "ghost", "CurrentApplicationVersionId": 1}), "ResourceNotFoundException"},
		{"delete stamp", f.call("DeleteApplication", map[string]any{"ApplicationName": "keep", "CreateTimestamp": 1}), "ConcurrentModificationException"},
		{"delete missing", f.call("DeleteApplication", map[string]any{"ApplicationName": "ghost", "CreateTimestamp": 1}), "ResourceNotFoundException"},
		{"describe missing", f.call("DescribeApplication", map[string]any{"ApplicationName": "ghost"}), "ResourceNotFoundException"},
		{"version missing", f.call("DescribeApplicationVersion", map[string]any{"ApplicationName": "keep", "ApplicationVersionId": 2}), "ResourceNotFoundException"},
		{"version of missing app", f.call("DescribeApplicationVersion", map[string]any{"ApplicationName": "ghost", "ApplicationVersionId": 1}), "ResourceNotFoundException"},
		{"versions of missing app", f.call("ListApplicationVersions", map[string]any{"ApplicationName": "ghost"}), "ResourceNotFoundException"},
		{"tag too many", f.call("TagResource", map[string]any{"ResourceARN": f.arn("keep"), "Tags": manyFlinkTags(51)}), "TooManyTagsException"},
		{"tag missing", f.call("TagResource", map[string]any{"ResourceARN": f.arn("ghost"), "Tags": manyFlinkTags(1)}), "ResourceNotFoundException"},
		{"tag snapshot", f.call("ListTagsForResource", map[string]any{"ResourceARN": "arn:aws:kinesisanalytics:us-east-1:000000000000:snapshot/s1"}), "ResourceNotFoundException"},
		{"tag other region", f.call("ListTagsForResource", map[string]any{"ResourceARN": "arn:aws:kinesisanalytics:ap-northeast-1:000000000000:application/keep"}), "ResourceNotFoundException"},
		{"tag other account", f.call("ListTagsForResource", map[string]any{"ResourceARN": "arn:aws:kinesisanalytics:us-east-1:111111111111:application/keep"}), "ResourceNotFoundException"},
		{"tag malformed", f.call("ListTagsForResource", map[string]any{"ResourceARN": "arn:aws:s3:::bucket"}), "InvalidArgumentException"},
		{"untag malformed", f.call("UntagResource", map[string]any{"ResourceARN": "arn:aws:s3:::bucket", "TagKeys": []any{"a"}}), "InvalidArgumentException"},
		{"page limit", f.call("ListApplications", map[string]any{"Limit": 51}), "InvalidRequestException"},
		{"page token", f.call("ListApplications", map[string]any{"NextToken": "keep"}), "InvalidRequestException"},
		{"versions page token", f.call("ListApplicationVersions", map[string]any{"ApplicationName": "keep", "NextToken": "bogus"}), "InvalidArgumentException"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			expect(t, c.reply, 400, c.code)
			if c.code == "UnsupportedOperationException" && !strings.Contains(c.reply.raw, "is not supported") {
				t.Fatalf("a refusal must say what is not supported: %s", c.reply.raw)
			}
		})
	}
	if after := f.dump(); after != before {
		t.Fatalf("refused calls changed state:\n%s\n%s", before, after)
	}
}

func (f *flinkTest) arn(name string) string {
	return "arn:aws:kinesisanalytics:us-east-1:000000000000:application/" + name
}

func manyFlinkTags(n int) []any {
	tags := make([]any, n)
	for i := range tags {
		tags[i] = map[string]any{"Key": fmt.Sprintf("k%02d", i), "Value": "v"}
	}
	return tags
}

func TestFlinkTagLimitIsFiftyAcrossCreateAndTagResource(t *testing.T) {
	f := newFlinkTest(t)
	expect(t, f.create("fifty", map[string]any{"Tags": manyFlinkTags(50)}), 200, "")
	arn := f.arn("fifty")
	expect(t, f.call("TagResource", map[string]any{"ResourceARN": arn, "Tags": manyFlinkTags(50)}), 200, "") // replaces values only
	before := f.dump()
	expect(t, f.call("TagResource", map[string]any{"ResourceARN": arn, "Tags": []any{map[string]any{"Key": "one-more", "Value": "v"}}}), 400, "TooManyTagsException")
	if f.dump() != before {
		t.Fatal("a refused TagResource must change nothing")
	}
	tags := f.call("ListTagsForResource", map[string]any{"ResourceARN": arn}).body["Tags"].([]any)
	if len(tags) != 50 {
		t.Fatalf("expected 50 tags, got %d", len(tags))
	}
	expect(t, f.call("UntagResource", map[string]any{"ResourceARN": arn, "TagKeys": []any{"k00"}}), 200, "")
	expect(t, f.call("TagResource", map[string]any{"ResourceARN": arn, "Tags": []any{map[string]any{"Key": "one-more", "Value": "v"}}}), 200, "")
	// A duplicate key in one request keeps the last value and counts once.
	expect(t, f.call("TagResource", map[string]any{"ResourceARN": arn, "Tags": []any{map[string]any{"Key": "one-more", "Value": "a"}, map[string]any{"Key": "one-more", "Value": "b"}}}), 200, "")
	for _, tag := range f.call("ListTagsForResource", map[string]any{"ResourceARN": arn}).body["Tags"].([]any) {
		if tag.(map[string]any)["Key"] == "one-more" && tag.(map[string]any)["Value"] != "b" {
			t.Fatal("the last duplicate must win")
		}
	}
}

func TestFlinkPaginationTokensAreBoundToTheirRequest(t *testing.T) {
	f := newFlinkTest(t)
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		expect(t, f.create(name, nil), 200, "")
	}
	var names []string
	token := ""
	pages := 0
	for {
		input := map[string]any{"Limit": 2}
		if token != "" {
			input["NextToken"] = token
		}
		page := f.call("ListApplications", input)
		expect(t, page, 200, "")
		for _, item := range page.body["ApplicationSummaries"].([]any) {
			names = append(names, str(item.(map[string]any)["ApplicationName"]))
		}
		pages++
		next, ok := page.body["NextToken"].(string)
		if !ok {
			break
		}
		if len(next) > 128 || strings.Trim(next, "abcdef0123456789") != "" {
			t.Fatalf("NextToken must satisfy the official pattern: %q", next)
		}
		token = next
	}
	if strings.Join(names, "") != "abcde" || pages != 3 {
		t.Fatalf("paged %v over %d pages", names, pages)
	}
	// An exactly full last page carries no token.
	if page := f.call("ListApplications", map[string]any{"Limit": 5}); page.body["NextToken"] != nil {
		t.Fatalf("a final full page must not offer another: %s", page.raw)
	}
	first := f.call("ListApplications", map[string]any{"Limit": 2}).body["NextToken"].(string)
	expect(t, f.send("ap-northeast-1", "ListApplications", map[string]any{"NextToken": first}), 400, "InvalidRequestException")
	versions := f.call("ListApplicationVersions", map[string]any{"ApplicationName": "a", "NextToken": first})
	expect(t, versions, 400, "InvalidArgumentException")
	for i := 1; i <= 3; i++ {
		expect(t, f.call("UpdateApplication", map[string]any{"ApplicationName": "a", "CurrentApplicationVersionId": i}), 200, "")
	}
	var seen []string
	token = ""
	for {
		input := map[string]any{"ApplicationName": "a", "Limit": 3}
		if token != "" {
			input["NextToken"] = token
		}
		page := f.call("ListApplicationVersions", input)
		expect(t, page, 200, "")
		for _, item := range page.body["ApplicationVersionSummaries"].([]any) {
			seen = append(seen, fmt.Sprint(item.(map[string]any)["ApplicationVersionId"]))
		}
		next, ok := page.body["NextToken"].(string)
		if !ok {
			break
		}
		token = next
	}
	if strings.Join(seen, ",") != "1,2,3,4" {
		t.Fatalf("versions %v", seen)
	}
	// A token of one application is refused for another.
	expect(t, f.call("ListApplicationVersions", map[string]any{"ApplicationName": "b", "NextToken": token}), 400, "InvalidArgumentException")
	other := f.call("ListApplicationVersions", map[string]any{"ApplicationName": "a", "Limit": 1}).body["NextToken"].(string)
	expect(t, f.call("ListApplicationVersions", map[string]any{"ApplicationName": "b", "NextToken": other}), 400, "InvalidArgumentException")
}

func TestFlinkRegionsAreIsolatedAndStateSurvivesRestart(t *testing.T) {
	f := newFlinkTest(t)
	expect(t, f.send("us-east-1", "CreateApplication", map[string]any{"ApplicationName": "twin", "RuntimeEnvironment": "FLINK-1_18", "ServiceExecutionRole": flinkRole}), 200, "")
	expect(t, f.send("ap-northeast-1", "CreateApplication", map[string]any{"ApplicationName": "twin", "RuntimeEnvironment": "FLINK-1_20", "ServiceExecutionRole": flinkRole2}), 200, "")
	expect(t, f.send("ap-northeast-1", "CreateApplication", map[string]any{"ApplicationName": "tokyo-only", "RuntimeEnvironment": "FLINK-1_20", "ServiceExecutionRole": flinkRole}), 200, "")
	expect(t, f.send("us-east-1", "DescribeApplication", map[string]any{"ApplicationName": "tokyo-only"}), 400, "ResourceNotFoundException")
	expect(t, f.send("us-east-1", "UpdateApplication", map[string]any{"ApplicationName": "twin", "CurrentApplicationVersionId": 1}), 200, "")
	tokyo := f.detail(f.send("ap-northeast-1", "DescribeApplication", map[string]any{"ApplicationName": "twin"}))
	if tokyo["ApplicationVersionId"] != json.Number("1") || tokyo["RuntimeEnvironment"] != "FLINK-1_20" || !strings.Contains(str(tokyo["ApplicationARN"]), ":ap-northeast-1:") {
		t.Fatalf("an update in one Region must not touch the other: %v", tokyo)
	}
	// Tagging by the ARN of one Region from another Region finds nothing.
	expect(t, f.send("us-east-1", "TagResource", map[string]any{"ResourceARN": str(tokyo["ApplicationARN"]), "Tags": manyFlinkTags(1)}), 400, "ResourceNotFoundException")
	expect(t, f.send("us-east-1", "DeleteApplication", map[string]any{"ApplicationName": "tokyo-only", "CreateTimestamp": tokyo["CreateTimestamp"]}), 400, "ResourceNotFoundException")
	if n := len(f.send("us-east-1", "ListApplications", map[string]any{}).body["ApplicationSummaries"].([]any)); n != 1 {
		t.Fatalf("us-east-1 lists %d applications", n)
	}
	if n := len(f.send("ap-northeast-1", "ListApplications", map[string]any{}).body["ApplicationSummaries"].([]any)); n != 2 {
		t.Fatalf("ap-northeast-1 lists %d applications", n)
	}

	before := f.dump()
	f.restart()
	if f.dump() != before {
		t.Fatal("opening the store again must not rewrite Flink state")
	}
	if got := f.detail(f.send("us-east-1", "DescribeApplication", map[string]any{"ApplicationName": "twin"})); got["ApplicationVersionId"] != json.Number("2") || got["RuntimeEnvironment"] != "FLINK-1_18" {
		t.Fatalf("state must survive a restart: %v", got)
	}
	expect(t, f.send("us-east-1", "UpdateApplication", map[string]any{"ApplicationName": "twin", "CurrentApplicationVersionId": 2, "ServiceExecutionRoleUpdate": flinkRole2}), 200, "")
	if rows := opsRows(t, f.harness, flinkModel); rows != 0 {
		t.Fatalf("Flink must not write rows into aws_catalog_resources, found %d", rows)
	}
}

func TestFlinkAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	f := newFlinkTest(t)
	created := f.detail(f.create("guarded", map[string]any{"Tags": manyFlinkTags(1)}))
	before := f.dump()
	arn := str(created["ApplicationARN"])
	ghost := f.arn("ghost")
	calls := []struct {
		op     string
		input  map[string]any
		action string
	}{
		{"CreateApplication", map[string]any{"ApplicationName": "fresh", "RuntimeEnvironment": "FLINK-1_20", "ServiceExecutionRole": flinkRole}, "kinesisanalytics:CreateApplication"},
		{"DescribeApplication", map[string]any{"ApplicationName": "guarded"}, "kinesisanalytics:DescribeApplication"},
		{"DescribeApplication", map[string]any{"ApplicationName": "ghost"}, "kinesisanalytics:DescribeApplication"},
		{"ListApplications", map[string]any{}, "kinesisanalytics:ListApplications"},
		{"UpdateApplication", map[string]any{"ApplicationName": "guarded", "CurrentApplicationVersionId": 1}, "kinesisanalytics:UpdateApplication"},
		{"UpdateApplication", map[string]any{"ApplicationName": "ghost", "CurrentApplicationVersionId": 1}, "kinesisanalytics:UpdateApplication"},
		{"DeleteApplication", map[string]any{"ApplicationName": "guarded", "CreateTimestamp": created["CreateTimestamp"]}, "kinesisanalytics:DeleteApplication"},
		{"DeleteApplication", map[string]any{"ApplicationName": "ghost", "CreateTimestamp": 1}, "kinesisanalytics:DeleteApplication"},
		{"DescribeApplicationVersion", map[string]any{"ApplicationName": "guarded", "ApplicationVersionId": 1}, "kinesisanalytics:DescribeApplicationVersion"},
		{"DescribeApplicationVersion", map[string]any{"ApplicationName": "ghost", "ApplicationVersionId": 1}, "kinesisanalytics:DescribeApplicationVersion"},
		{"ListApplicationVersions", map[string]any{"ApplicationName": "guarded"}, "kinesisanalytics:ListApplicationVersions"},
		{"ListApplicationVersions", map[string]any{"ApplicationName": "ghost"}, "kinesisanalytics:ListApplicationVersions"},
		{"TagResource", map[string]any{"ResourceARN": arn, "Tags": manyFlinkTags(1)}, "kinesisanalytics:TagResource"},
		{"TagResource", map[string]any{"ResourceARN": ghost, "Tags": manyFlinkTags(1)}, "kinesisanalytics:TagResource"},
		{"UntagResource", map[string]any{"ResourceARN": arn, "TagKeys": []any{"k00"}}, "kinesisanalytics:UntagResource"},
		{"UntagResource", map[string]any{"ResourceARN": ghost, "TagKeys": []any{"k00"}}, "kinesisanalytics:UntagResource"},
		{"ListTagsForResource", map[string]any{"ResourceARN": arn}, "kinesisanalytics:ListTagsForResource"},
		{"ListTagsForResource", map[string]any{"ResourceARN": ghost}, "kinesisanalytics:ListTagsForResource"},
	}
	for _, c := range calls {
		t.Run(c.op+fmt.Sprint(c.input), func(t *testing.T) {
			f.policy.deny[c.action] = true
			defer delete(f.policy.deny, c.action)
			denied := f.call(c.op, c.input)
			expect(t, denied, 403, "AccessDeniedException")
			if denied.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" {
				t.Fatalf("decision header %q", denied.header.Get("X-Simulator-IAM-Decision"))
			}
			if f.dump() != before {
				t.Fatal("a denied call changed state")
			}
		})
	}

	// The reference lists iam:PassRole and kinesisanalytics:TagResource beside
	// CreateApplication and iam:PassRole beside UpdateApplication.
	f.policy.calls = nil
	expect(t, f.create("withtags", map[string]any{"Tags": manyFlinkTags(1)}), 200, "")
	want := []string{"simulator-admin kinesisanalytics:CreateApplication *", "simulator-admin iam:PassRole " + flinkRole, "simulator-admin kinesisanalytics:TagResource " + f.arn("withtags")}
	if fmt.Sprint(f.policy.calls) != fmt.Sprint(want) {
		t.Fatalf("create authorization calls %v", f.policy.calls)
	}
	f.policy.calls = nil
	expect(t, f.create("notags", nil), 200, "")
	if len(f.policy.calls) != 2 {
		t.Fatalf("TagResource is checked only when tags are sent: %v", f.policy.calls)
	}
	for _, action := range []string{"iam:PassRole", "kinesisanalytics:TagResource"} {
		f.policy.deny[action] = true
		before := f.dump()
		expect(t, f.create("blocked", map[string]any{"Tags": manyFlinkTags(1)}), 403, "AccessDeniedException")
		if f.dump() != before {
			t.Fatalf("%s denial changed state", action)
		}
		delete(f.policy.deny, action)
	}
	f.policy.calls = nil
	expect(t, f.call("UpdateApplication", map[string]any{"ApplicationName": "guarded", "CurrentApplicationVersionId": 1, "ServiceExecutionRoleUpdate": flinkRole2}), 200, "")
	if fmt.Sprint(f.policy.calls) != fmt.Sprint([]string{"simulator-admin kinesisanalytics:UpdateApplication " + arn, "simulator-admin iam:PassRole " + flinkRole2}) {
		t.Fatalf("update authorization calls %v", f.policy.calls)
	}
	f.policy.deny["iam:PassRole"] = true
	before = f.dump()
	expect(t, f.call("UpdateApplication", map[string]any{"ApplicationName": "guarded", "CurrentApplicationVersionId": 2, "ServiceExecutionRoleUpdate": flinkRole}), 403, "AccessDeniedException")
	if f.dump() != before {
		t.Fatal("a PassRole denial changed state")
	}
	delete(f.policy.deny, "iam:PassRole")
	// Without a new role no PassRole check is made.
	f.policy.deny["iam:PassRole"] = true
	expect(t, f.call("UpdateApplication", map[string]any{"ApplicationName": "guarded", "CurrentApplicationVersionId": 2}), 200, "")
	delete(f.policy.deny, "iam:PassRole")
	// An authorizer error is an internal failure, not a disclosure.
	f.policy.err = errors.New("policy store unavailable")
	expect(t, f.call("DescribeApplication", map[string]any{"ApplicationName": "guarded"}), 500, "")
}

func TestFlinkOperationsWithoutExecutionAreNotBound(t *testing.T) {
	f := newFlinkTest(t)
	expect(t, f.create("idle", nil), 200, "")
	before := f.dump()
	for _, op := range []string{"StartApplication", "StopApplication", "RollbackApplication", "CreateApplicationSnapshot", "DescribeApplicationSnapshot",
		"ListApplicationSnapshots", "DeleteApplicationSnapshot", "DescribeApplicationOperation", "ListApplicationOperations", "UpdateApplicationMaintenanceConfiguration",
		"AddApplicationOutput", "DeleteApplicationVpcConfiguration", "DiscoverInputSchema", "CreateApplicationPresignedUrl"} {
		reply := f.call(op, map[string]any{"ApplicationName": "idle"})
		expect(t, reply, 501, "UnknownOperationException")
	}
	if got := f.detail(f.call("DescribeApplication", map[string]any{"ApplicationName": "idle"})); got["ApplicationStatus"] != "READY" {
		t.Fatalf("an application never leaves READY: %v", got)
	}
	if f.dump() != before {
		t.Fatal("unbound operations changed state")
	}
}

func TestFlinkConcurrentUpdatesNeverFailWithServerErrors(t *testing.T) {
	f := newFlinkTest(t)
	expect(t, f.create("race", nil), 200, "")
	const workers = 24
	var wg sync.WaitGroup
	statuses := make([]reply, workers)
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses[i] = f.send("us-east-1", "UpdateApplication", map[string]any{"ApplicationName": "race", "CurrentApplicationVersionId": 1, "ServiceExecutionRoleUpdate": fmt.Sprintf("arn:aws:iam::000000000000:role/r%d", i)})
		}()
	}
	wg.Wait()
	won := 0
	for _, r := range statuses {
		switch {
		case r.status == 200:
			won++
		case r.status == 400 && r.code() == "ConcurrentModificationException":
		default:
			t.Fatalf("unexpected reply %d %s", r.status, r.raw)
		}
	}
	if won != 1 {
		t.Fatalf("exactly one concurrent update may use version 1, %d did", won)
	}
	if got := f.detail(f.call("DescribeApplication", map[string]any{"ApplicationName": "race"})); got["ApplicationVersionId"] != json.Number("2") {
		t.Fatalf("version %v", got["ApplicationVersionId"])
	}

	creates := make([]reply, workers)
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			creates[i] = f.send("us-east-1", "CreateApplication", map[string]any{"ApplicationName": "same", "RuntimeEnvironment": "FLINK-1_20", "ServiceExecutionRole": flinkRole,
				"Tags": []any{map[string]any{"Key": "n", "Value": fmt.Sprint(i)}}})
		}()
	}
	wg.Wait()
	won = 0
	for _, r := range creates {
		switch {
		case r.status == 200:
			won++
		case r.status == 400 && r.code() == "ResourceInUseException":
		default:
			t.Fatalf("unexpected create reply %d %s", r.status, r.raw)
		}
	}
	if won != 1 {
		t.Fatalf("exactly one concurrent create may win, %d did", won)
	}

	arn := f.arn("same")
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses[i] = f.send("us-east-1", "TagResource", map[string]any{"ResourceARN": arn, "Tags": []any{map[string]any{"Key": fmt.Sprintf("t%02d", i), "Value": "v"}}})
		}()
	}
	wg.Wait()
	for _, r := range statuses {
		if r.status != 200 {
			t.Fatalf("concurrent tagging must not fail: %d %s", r.status, r.raw)
		}
	}
	if n := len(f.call("ListTagsForResource", map[string]any{"ResourceARN": arn}).body["Tags"].([]any)); n != workers+1 {
		t.Fatalf("every concurrent tag must be kept, found %d", n)
	}
}

func TestFlinkRetainsTheSimulatorLimits(t *testing.T) {
	f := newFlinkTest(t)
	for i := range flinkMaxApplications {
		expect(t, f.create(fmt.Sprintf("app%03d", i), nil), 200, "")
	}
	before := f.dump()
	expect(t, f.create("one-too-many", nil), 400, "LimitExceededException")
	if f.dump() != before {
		t.Fatal("a refused create changed state")
	}
	// The cap is per Region.
	expect(t, f.send("ap-northeast-1", "CreateApplication", map[string]any{"ApplicationName": "elsewhere", "RuntimeEnvironment": "FLINK-1_20", "ServiceExecutionRole": flinkRole}), 200, "")
	page := f.call("ListApplications", map[string]any{})
	if n := len(page.body["ApplicationSummaries"].([]any)); n != flinkDefaultPage || page.body["NextToken"] == nil {
		t.Fatalf("the default page holds %d applications and must offer a NextToken", n)
	}

	expect(t, f.create("versions", nil), 400, "LimitExceededException") // 100 per Region
	expect(t, f.send("ap-northeast-1", "CreateApplication", map[string]any{"ApplicationName": "versions", "RuntimeEnvironment": "FLINK-1_20", "ServiceExecutionRole": flinkRole}), 200, "")
	for v := 1; v < flinkMaxVersions; v++ {
		if _, err := f.db.Exec(`INSERT INTO aws_flink_versions(arn,version,role,created_ms) VALUES(?,?,?,0)`, strings.Replace(f.arn("versions"), "us-east-1", "ap-northeast-1", 1), v+1, flinkRole); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.db.Exec(`UPDATE aws_flink_applications SET version=? WHERE name='versions'`, flinkMaxVersions); err != nil {
		t.Fatal(err)
	}
	expect(t, f.send("ap-northeast-1", "UpdateApplication", map[string]any{"ApplicationName": "versions", "CurrentApplicationVersionId": flinkMaxVersions}), 400, "LimitExceededException")
}

// The quotas page documents 100 applications per Region in an account. The
// count is written out here, not taken from flinkMaxApplications, so a changed
// constant fails this test.
func TestFlinkAllowsExactlyTheDocumentedHundredApplicationsPerRegion(t *testing.T) {
	f := newFlinkTest(t)
	for i := 1; i <= 99; i++ {
		expect(t, f.create(fmt.Sprintf("app%03d", i), nil), 200, "")
	}
	expect(t, f.create("app100", nil), 200, "")
	before := f.dump()
	refused := f.create("app101", nil)
	expect(t, refused, 400, "LimitExceededException")
	if !strings.Contains(refused.raw, "at most 100 Managed Service for Apache Flink applications per Region") {
		t.Fatalf("the refusal must name the documented quota: %s", refused.raw)
	}
	if f.dump() != before {
		t.Fatal("the refused 101st create changed state")
	}
	if n := f.count("aws_flink_applications"); n != 100 {
		t.Fatalf("want 100 stored applications, found %d", n)
	}
}

func TestFlinkDamagedRowsAreReportedAndLeftAlone(t *testing.T) {
	f := newFlinkTest(t)
	expect(t, f.create("fine", nil), 200, "")
	expect(t, f.create("tags", nil), 200, "")
	expect(t, f.create("noversion", nil), 200, "")
	inject(t, f.db, `UPDATE aws_flink_applications SET tags='not json' WHERE name='tags'`,
		`DELETE FROM aws_flink_versions WHERE arn LIKE '%/noversion'`)
	f.restart() // start-up never fails on a stored row
	before := f.dump()
	for _, name := range []string{"tags", "noversion"} {
		expect(t, f.call("DescribeApplication", map[string]any{"ApplicationName": name}), 500, "")
		expect(t, f.call("UpdateApplication", map[string]any{"ApplicationName": name, "CurrentApplicationVersionId": 1}), 500, "")
		expect(t, f.call("DescribeApplicationVersion", map[string]any{"ApplicationName": name, "ApplicationVersionId": 1}), 500, "")
		expect(t, f.call("TagResource", map[string]any{"ResourceARN": f.arn(name), "Tags": manyFlinkTags(1)}), 500, "")
		expect(t, f.call("ListApplicationVersions", map[string]any{"ApplicationName": name}), 500, "")
	}
	if f.dump() != before {
		t.Fatal("a damaged row must be left as it was")
	}
	if got := f.detail(f.call("DescribeApplication", map[string]any{"ApplicationName": "fine"})); got["ApplicationName"] != "fine" {
		t.Fatalf("a healthy row stays readable beside damaged rows: %v", got)
	}
	if list := f.call("ListApplications", map[string]any{}); list.status != 200 || len(list.body["ApplicationSummaries"].([]any)) != 3 {
		t.Fatalf("listing must not depend on versions or tags: %s", list.raw)
	}
}

func TestFlinkEveryWriteIsAtomicUnderStorageFaults(t *testing.T) {
	type step struct {
		name  string
		op    string
		input func(arn string, stamp any) map[string]any
		write bool
	}
	steps := []step{
		{"CreateApplication", "CreateApplication", func(string, any) map[string]any {
			return map[string]any{"ApplicationName": "second", "RuntimeEnvironment": "FLINK-1_20", "ServiceExecutionRole": flinkRole, "Tags": manyFlinkTags(2)}
		}, true},
		{"UpdateApplication", "UpdateApplication", func(string, any) map[string]any {
			return map[string]any{"ApplicationName": "first", "CurrentApplicationVersionId": 1, "ServiceExecutionRoleUpdate": flinkRole2}
		}, true},
		{"DeleteApplication", "DeleteApplication", func(_ string, stamp any) map[string]any {
			return map[string]any{"ApplicationName": "first", "CreateTimestamp": stamp}
		}, true},
		{"TagResource", "TagResource", func(arn string, _ any) map[string]any {
			return map[string]any{"ResourceARN": arn, "Tags": manyFlinkTags(3)}
		}, true},
		{"UntagResource", "UntagResource", func(arn string, _ any) map[string]any {
			return map[string]any{"ResourceARN": arn, "TagKeys": []any{"k00"}}
		}, true},
		{"DescribeApplication", "DescribeApplication", func(string, any) map[string]any { return map[string]any{"ApplicationName": "first"} }, false},
		{"ListApplications", "ListApplications", func(string, any) map[string]any { return map[string]any{} }, false},
		{"DescribeApplicationVersion", "DescribeApplicationVersion", func(string, any) map[string]any {
			return map[string]any{"ApplicationName": "first", "ApplicationVersionId": 1}
		}, false},
		{"ListApplicationVersions", "ListApplicationVersions", func(string, any) map[string]any { return map[string]any{"ApplicationName": "first"} }, false},
		{"ListTagsForResource", "ListTagsForResource", func(arn string, _ any) map[string]any { return map[string]any{"ResourceARN": arn} }, false},
	}
	for _, s := range steps {
		t.Run(s.name, func(t *testing.T) {
			setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
				cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC) },
					Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
				e, err := New(db, cfg, []*Service{managedFlink})
				if err != nil {
					t.Fatal(err)
				}
				send := func(ctx context.Context, op string, input any) (map[string]any, error) {
					data, _ := json.Marshal(input)
					req := httptest.NewRequest("POST", "/", bytes.NewReader(data)).WithContext(ctx)
					req.Header.Set("X-Amz-Target", "KinesisAnalytics_20180523."+op)
					req.Header.Set("Content-Type", "application/x-amz-json-1.1")
					sign(req, "kinesisanalytics", "us-east-1")
					w := httptest.NewRecorder()
					e.ServeHTTP(w, req)
					var out map[string]any
					_ = json.Unmarshal(w.Body.Bytes(), &out)
					if w.Code >= 400 {
						return nil, errors.New(w.Body.String())
					}
					return out, nil
				}
				created, err := send(context.Background(), "CreateApplication", map[string]any{"ApplicationName": "first", "RuntimeEnvironment": "FLINK-1_20", "ServiceExecutionRole": flinkRole, "Tags": manyFlinkTags(2)})
				if err != nil {
					t.Fatal(err)
				}
				detail := created["ApplicationDetail"].(map[string]any)
				return func(ctx context.Context) error {
					_, err := send(ctx, s.op, s.input(detail["ApplicationARN"].(string), detail["CreateTimestamp"]))
					return err
				}
			}
			mode := faultReported
			if s.write {
				mode = faultAtomic
			}
			sweepFaultsMode(t, mode, setup)
			if s.write {
				sweepFaultsMode(t, faultRecover, setup)
			}
		})
	}
}

func TestFlinkACanceledRequestChangesNothing(t *testing.T) {
	f := newFlinkTest(t)
	expect(t, f.create("steady", nil), 200, "")
	before := f.dump()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	data, _ := json.Marshal(map[string]any{"ApplicationName": "steady", "CurrentApplicationVersionId": 1, "ServiceExecutionRoleUpdate": flinkRole2})
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data)).WithContext(ctx)
	req.Header.Set("X-Amz-Target", "KinesisAnalytics_20180523.UpdateApplication")
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, "kinesisanalytics", "us-east-1")
	recorder := httptest.NewRecorder()
	f.engine.ServeHTTP(recorder, req)
	if recorder.Code == 200 || f.dump() != before {
		t.Fatalf("a canceled update must not commit: %d", recorder.Code)
	}
}

func TestFlinkRefusesRuntimesAwsNoLongerCreates(t *testing.T) {
	f := newFlinkTest(t)
	before := f.dump()
	for _, runtime := range []string{"SQL-1_0", "FLINK-1_6", "FLINK-1_8", "FLINK-1_11"} {
		refused := f.create("old", map[string]any{"RuntimeEnvironment": runtime})
		expect(t, refused, 400, "UnsupportedOperationException")
		if !strings.Contains(refused.raw, runtime) || !strings.Contains(refused.raw, "20") {
			t.Fatalf("the refusal must name the runtime and the documented date: %s", refused.raw)
		}
	}
	if f.dump() != before {
		t.Fatal("a refused runtime changed state")
	}
	for _, runtime := range []string{"FLINK-1_13", "FLINK-1_15", "FLINK-1_18", "FLINK-1_19", "FLINK-1_20", "ZEPPELIN-FLINK-3_0"} {
		expect(t, f.create("ok-"+strings.ToLower(strings.ReplaceAll(runtime, "_", "-")), map[string]any{"RuntimeEnvironment": runtime}), 200, "")
	}
}

// A SQL application cannot be created any more, but a stored one must still
// answer: the version operations refuse it as the model says, and every other
// operation reads it.
func TestFlinkVersionOperationsRefuseAStoredSQLApplication(t *testing.T) {
	f := newFlinkTest(t)
	arn := f.arn("legacy-sql")
	inject(t, f.db,
		`INSERT INTO aws_flink_applications(arn,region,name,description,runtime,mode,version,created_ms,tags,seq) VALUES('`+arn+`','us-east-1','legacy-sql',NULL,'SQL-1_0',NULL,1,1000,'{}',900)`,
		`INSERT INTO aws_flink_versions(arn,version,role,created_ms) VALUES('`+arn+`',1,'`+flinkRole+`',1000)`)
	before := f.dump()
	if got := f.detail(f.call("DescribeApplication", map[string]any{"ApplicationName": "legacy-sql"})); got["RuntimeEnvironment"] != "SQL-1_0" {
		t.Fatalf("a stored SQL application stays readable: %v", got)
	}
	expect(t, f.call("DescribeApplicationVersion", map[string]any{"ApplicationName": "legacy-sql", "ApplicationVersionId": 1}), 400, "UnsupportedOperationException")
	expect(t, f.call("ListApplicationVersions", map[string]any{"ApplicationName": "legacy-sql"}), 400, "UnsupportedOperationException")
	if f.dump() != before {
		t.Fatal("refused version operations changed state")
	}
	// A Flink application beside it is unaffected.
	expect(t, f.create("flink", nil), 200, "")
	expect(t, f.call("ListApplicationVersions", map[string]any{"ApplicationName": "flink"}), 200, "")
}

// SDKs send CreateTimestamp as whole epoch seconds. With an engine clock that
// has milliseconds the stored stamp is not a whole second, so comparing at
// millisecond resolution would refuse every SDK delete.
func TestFlinkDeleteMatchesTheCreateTimestampAtSecondResolution(t *testing.T) {
	f := newFlinkTest(t)
	f.now = f.now.Add(789 * time.Millisecond)
	d := f.detail(f.create("millis", nil))
	exact, _ := d["CreateTimestamp"].(json.Number).Float64()
	if exact == float64(int64(exact)) {
		t.Fatalf("the clock must give a fractional stamp: %v", exact)
	}
	whole := int64(exact)
	expect(t, f.call("DeleteApplication", map[string]any{"ApplicationName": "millis", "CreateTimestamp": whole + 1}), 400, "ConcurrentModificationException")
	expect(t, f.call("DeleteApplication", map[string]any{"ApplicationName": "millis", "CreateTimestamp": whole - 1}), 400, "ConcurrentModificationException")
	expect(t, f.call("DeleteApplication", map[string]any{"ApplicationName": "millis", "CreateTimestamp": whole}), 200, "")
	d = f.detail(f.create("millis", nil))
	expect(t, f.call("DeleteApplication", map[string]any{"ApplicationName": "millis", "CreateTimestamp": d["CreateTimestamp"]}), 200, "")
}

// The page "Upgrade your application to a new Apache Flink version" says "You
// can update the runtime of your applications in READY state to any Flink
// version"; every simulated application is READY. Each version keeps the
// runtime it was created with.
func TestFlinkInPlaceRuntimeUpgradeOfAReadyApplication(t *testing.T) {
	f := newFlinkTest(t)
	f.now = f.now.Add(123 * time.Millisecond)
	expect(t, f.create("upgrade", map[string]any{"RuntimeEnvironment": "FLINK-1_15"}), 200, "")
	f.now = f.now.Add(time.Minute)
	up := f.call("UpdateApplication", map[string]any{"ApplicationName": "upgrade", "CurrentApplicationVersionId": 1, "RuntimeEnvironmentUpdate": "FLINK-1_20"})
	expect(t, up, 200, "")
	if d := f.detail(up); d["RuntimeEnvironment"] != "FLINK-1_20" || d["ApplicationVersionId"] != json.Number("2") || d["ApplicationStatus"] != "READY" || d["ServiceExecutionRole"] != flinkRole {
		t.Fatalf("upgraded detail %v", d)
	}
	// Any Flink version, older ones included, is documented for a READY application.
	expect(t, f.call("UpdateApplication", map[string]any{"ApplicationName": "upgrade", "CurrentApplicationVersionId": 2, "RuntimeEnvironmentUpdate": "FLINK-1_13"}), 200, "")
	f.restart()
	if d := f.detail(f.call("DescribeApplication", map[string]any{"ApplicationName": "upgrade"})); d["RuntimeEnvironment"] != "FLINK-1_13" || d["ApplicationVersionId"] != json.Number("3") {
		t.Fatalf("after restart %v", d)
	}
	list := f.call("ListApplications", map[string]any{})
	if s := list.body["ApplicationSummaries"].([]any)[0].(map[string]any); s["RuntimeEnvironment"] != "FLINK-1_13" {
		t.Fatalf("summary %v", s)
	}
	for version, runtime := range map[int]string{1: "FLINK-1_15", 2: "FLINK-1_20", 3: "FLINK-1_13"} {
		r := f.call("DescribeApplicationVersion", map[string]any{"ApplicationName": "upgrade", "ApplicationVersionId": version})
		if got := r.body["ApplicationVersionDetail"].(map[string]any)["RuntimeEnvironment"]; got != runtime {
			t.Fatalf("version %d reports %v, want %s", version, got, runtime)
		}
	}
	// A refused upgrade changes nothing and creates no version.
	before := f.dump()
	for _, target := range []string{"ZEPPELIN-FLINK-2_0", "SQL-1_0", "FLINK-1_6", "FLINK-1_8", "FLINK-1_11"} {
		expect(t, f.call("UpdateApplication", map[string]any{"ApplicationName": "upgrade", "CurrentApplicationVersionId": 3, "RuntimeEnvironmentUpdate": target}), 400, "InvalidArgumentException")
	}
	// A stale version is refused before the runtime rule is applied.
	expect(t, f.call("UpdateApplication", map[string]any{"ApplicationName": "upgrade", "CurrentApplicationVersionId": 2, "RuntimeEnvironmentUpdate": "FLINK-1_19"}), 400, "ConcurrentModificationException")
	if f.dump() != before {
		t.Fatal("a refused upgrade changed state")
	}
	// A Studio application cannot use in-place version upgrades, even between Studio runtimes.
	expect(t, f.create("studio", map[string]any{"RuntimeEnvironment": "ZEPPELIN-FLINK-3_0", "ApplicationMode": "INTERACTIVE"}), 200, "")
	before = f.dump()
	for _, target := range []string{"ZEPPELIN-FLINK-2_0", "FLINK-1_20"} {
		expect(t, f.call("UpdateApplication", map[string]any{"ApplicationName": "studio", "CurrentApplicationVersionId": 1, "RuntimeEnvironmentUpdate": target}), 400, "InvalidArgumentException")
	}
	if f.dump() != before {
		t.Fatal("a refused Studio upgrade changed state")
	}
	// Naming the runtime it already has is an ordinary update.
	expect(t, f.call("UpdateApplication", map[string]any{"ApplicationName": "studio", "CurrentApplicationVersionId": 1, "RuntimeEnvironmentUpdate": "ZEPPELIN-FLINK-3_0"}), 200, "")
}

// Versions written by the previous release have no runtime column value. They
// keep reporting the application's runtime, and an upgrade fixes their
// runtime before the application's runtime changes.
func TestFlinkVersionsOfThePreviousReleaseKeepTheirRuntime(t *testing.T) {
	f := newFlinkTest(t)
	arn := f.arn("old")
	inject(t, f.db,
		`INSERT INTO aws_flink_applications(arn,region,name,description,runtime,mode,version,created_ms,tags,seq) VALUES('`+arn+`','us-east-1','old',NULL,'FLINK-1_18',NULL,2,1000,'{}',900)`,
		`INSERT INTO aws_flink_versions(arn,version,role,created_ms) VALUES('`+arn+`',1,'`+flinkRole+`',1000)`,
		`INSERT INTO aws_flink_versions(arn,version,role,created_ms) VALUES('`+arn+`',2,'`+flinkRole2+`',2000)`)
	f.restart()
	before := f.dump()
	if d := f.detail(f.call("DescribeApplication", map[string]any{"ApplicationName": "old"})); d["RuntimeEnvironment"] != "FLINK-1_18" {
		t.Fatalf("old row %v", d)
	}
	v1 := f.call("DescribeApplicationVersion", map[string]any{"ApplicationName": "old", "ApplicationVersionId": 1})
	if got := v1.body["ApplicationVersionDetail"].(map[string]any)["RuntimeEnvironment"]; got != "FLINK-1_18" {
		t.Fatalf("an old version without a stored runtime reports %v", got)
	}
	if f.dump() != before {
		t.Fatal("reading an old row rewrote it")
	}
	expect(t, f.call("UpdateApplication", map[string]any{"ApplicationName": "old", "CurrentApplicationVersionId": 2, "RuntimeEnvironmentUpdate": "FLINK-1_20"}), 200, "")
	for version, runtime := range map[int]string{1: "FLINK-1_18", 2: "FLINK-1_18", 3: "FLINK-1_20"} {
		r := f.call("DescribeApplicationVersion", map[string]any{"ApplicationName": "old", "ApplicationVersionId": version})
		if got := r.body["ApplicationVersionDetail"].(map[string]any)["RuntimeEnvironment"]; got != runtime {
			t.Fatalf("version %d reports %v, want %s", version, got, runtime)
		}
	}
	expect(t, f.call("DeleteApplication", map[string]any{"ApplicationName": "old", "CreateTimestamp": 1}), 200, "")
}

// A database of the previous release has no runtime column; start-up adds it
// and writes no row.
func TestFlinkStartUpAddsTheRuntimeColumnToAnOlderDatabase(t *testing.T) {
	f := newFlinkTest(t)
	arn := f.arn("before")
	inject(t, f.db,
		`DROP TABLE aws_flink_versions`,
		`CREATE TABLE aws_flink_versions(arn TEXT NOT NULL REFERENCES aws_flink_applications(arn) ON DELETE CASCADE, version INTEGER NOT NULL CHECK(version>=1), role TEXT NOT NULL, created_ms INTEGER NOT NULL, PRIMARY KEY(arn,version))`,
		`INSERT INTO aws_flink_applications(arn,region,name,description,runtime,mode,version,created_ms,tags,seq) VALUES('`+arn+`','us-east-1','before',NULL,'FLINK-1_19',NULL,1,1000,'{}',900)`,
		`INSERT INTO aws_flink_versions(arn,version,role,created_ms) VALUES('`+arn+`',1,'`+flinkRole+`',1000)`)
	f.restart()
	f.restart()
	var runtime sql.NullString
	if err := f.db.QueryRow("SELECT runtime FROM aws_flink_versions WHERE arn=?", arn).Scan(&runtime); err != nil || runtime.Valid {
		t.Fatalf("start-up must add the column and write nothing: %v %v", runtime, err)
	}
	expect(t, f.call("UpdateApplication", map[string]any{"ApplicationName": "before", "CurrentApplicationVersionId": 1, "RuntimeEnvironmentUpdate": "FLINK-1_20"}), 200, "")
	v1 := f.call("DescribeApplicationVersion", map[string]any{"ApplicationName": "before", "ApplicationVersionId": 1})
	if got := v1.body["ApplicationVersionDetail"].(map[string]any)["RuntimeEnvironment"]; got != "FLINK-1_19" {
		t.Fatalf("version 1 %v", got)
	}
}

// Concurrent upgrades of one version: exactly one commits, the others answer
// ConcurrentModificationException, and the stored runtime matches the winner.
func TestFlinkConcurrentRuntimeUpgradesCommitOnce(t *testing.T) {
	f := newFlinkTest(t)
	expect(t, f.create("race", map[string]any{"RuntimeEnvironment": "FLINK-1_15"}), 200, "")
	targets := []string{"FLINK-1_18", "FLINK-1_19", "FLINK-1_20", "FLINK-1_13"}
	replies := make([]reply, 16)
	var wg sync.WaitGroup
	for i := range replies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			replies[i] = f.send("us-east-1", "UpdateApplication", map[string]any{"ApplicationName": "race", "CurrentApplicationVersionId": 1, "RuntimeEnvironmentUpdate": targets[i%len(targets)]})
		}()
	}
	wg.Wait()
	winner := ""
	for _, r := range replies {
		switch {
		case r.status == 200:
			if winner != "" {
				t.Fatal("two upgrades of version 1 committed")
			}
			winner = r.body["ApplicationDetail"].(map[string]any)["RuntimeEnvironment"].(string)
		case r.status == 400 && r.code() == "ConcurrentModificationException":
		default:
			t.Fatalf("unexpected reply %d %s", r.status, r.raw)
		}
	}
	if d := f.detail(f.call("DescribeApplication", map[string]any{"ApplicationName": "race"})); d["RuntimeEnvironment"] != winner || d["ApplicationVersionId"] != json.Number("2") {
		t.Fatalf("stored %v, winner %s", d, winner)
	}
}

// A stored application whose runtime disagrees with its current version is
// damaged: it is reported, never repaired silently.
func TestFlinkRuntimeDisagreementIsReported(t *testing.T) {
	f := newFlinkTest(t)
	expect(t, f.create("split", nil), 200, "")
	inject(t, f.db, `UPDATE aws_flink_versions SET runtime='FLINK-1_13'`)
	before := f.dump()
	expect(t, f.call("DescribeApplication", map[string]any{"ApplicationName": "split"}), 500, "InternalFailure")
	if f.dump() != before {
		t.Fatal("a damaged row was changed")
	}
}
