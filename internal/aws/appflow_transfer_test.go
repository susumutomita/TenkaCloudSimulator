package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

type appFlowRig struct {
	t      *testing.T
	s3     *S3Store
	engine *catalog.Engine
	denied map[string]bool
}

func newAppFlowRig(t *testing.T) *appFlowRig {
	t.Helper()
	state, s3 := s3TestState(t)
	rig := &appFlowRig{t: t, s3: s3, denied: map[string]bool{}}
	decide := func(action, resource string) string {
		if rig.denied[action] || rig.denied[action+" "+resource] {
			return "explicit-deny"
		}
		return "allowed"
	}
	cfg := catalog.Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "producer",
		Now: func() time.Time { return time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC) },
		Authorize: func(_ context.Context, _ string, action, arn string) (string, error) {
			return decide(action, arn), nil
		},
		AuthorizeSnapshot: func(context.Context, string) (func(string, string) string, error) { return decide, nil },
		AppFlowTransfer:   AppFlowTransfer}
	var services []*catalog.Service
	for _, svc := range catalog.Services() {
		if svc.Model == "appflow" {
			services = append(services, svc)
		}
	}
	engine, err := catalog.New(state.Database(), cfg, services)
	if err != nil {
		t.Fatal(err)
	}
	rig.engine = engine
	if err := s3.Create("flow-target", "us-east-1"); err != nil {
		t.Fatal(err)
	}
	return rig
}

func (r *appFlowRig) call(path string, input any, status int) map[string]any {
	r.t.Helper()
	raw, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20260315/us-east-1/appflow/aws4_request, SignedHeaders=host, Signature=0")
	w := httptest.NewRecorder()
	r.engine.ServeHTTP(w, req)
	if w.Code != status {
		r.t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
	}
	var out map[string]any
	if w.Body.Len() > 0 {
		_ = json.Unmarshal(w.Body.Bytes(), &out)
	}
	return out
}

func appFlowDefinition(name, srcBucket, srcPrefix, dstBucket, dstPrefix string) map[string]any {
	return map[string]any{"flowName": name, "triggerConfig": map[string]any{"triggerType": "OnDemand"},
		"sourceFlowConfig": map[string]any{"connectorType": "S3", "sourceConnectorProperties": map[string]any{"S3": map[string]any{
			"bucketName": srcBucket, "bucketPrefix": srcPrefix, "s3InputFormatConfig": map[string]any{"s3InputFileType": "CSV"}}}},
		"destinationFlowConfigList": []any{map[string]any{"connectorType": "S3", "destinationConnectorProperties": map[string]any{"S3": map[string]any{
			"bucketName": dstBucket, "bucketPrefix": dstPrefix, "s3OutputFormatConfig": map[string]any{"fileType": "CSV"}}}}},
		"tasks": []any{map[string]any{"taskType": "Map_all", "sourceFields": []any{}, "connectorOperator": map[string]any{"S3": "NO_OP"}}}}
}

func TestAppFlowTransferCopiesThroughTheNativeS3Store(t *testing.T) {
	rig := newAppFlowRig(t)
	s3 := rig.s3
	s3Enable(t, s3, "Enabled")
	for key, body := range map[string]string{"in/a.csv": "id\n1\n", "in/dir/b.csv": "id\n22\n", "elsewhere.csv": "x"} {
		if _, err := s3.Put("versions-test", key, "text/csv", []byte(body), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	rig.call("/create-flow", appFlowDefinition("copy", "versions-test", "in/", "flow-target", "out/"), 200)
	run := rig.call("/start-flow", map[string]any{"flowName": "copy"}, 200)
	if run["executionId"] == "" {
		t.Fatal(run)
	}
	for key, want := range map[string]string{"out/a.csv": "id\n1\n", "out/dir/b.csv": "id\n22\n"} {
		got, err := s3.Get("flow-target", key, "")
		if err != nil || string(got.Data) != want || got.ContentType != "text/csv" || got.StorageClass != "STANDARD" {
			t.Fatalf("%s: %+v %v", key, got, err)
		}
	}
	if _, err := s3.Get("flow-target", "out/elsewhere.csv", ""); err == nil {
		t.Fatal("an object outside the source prefix was copied")
	}
	// A destination in a versioned bucket keeps its history through a second run.
	if _, err := s3.db.Exec("UPDATE aws_s3_config SET status='Enabled' WHERE bucket='flow-target'"); err != nil {
		if _, err = s3.db.Exec("INSERT INTO aws_s3_config(bucket,status) VALUES('flow-target','Enabled')"); err != nil {
			t.Fatal(err)
		}
	}
	rig.call("/start-flow", map[string]any{"flowName": "copy"}, 200)
	rig.call("/start-flow", map[string]any{"flowName": "copy"}, 200)
	versions, err := s3.Versions("flow-target")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, v := range versions {
		if v.Key == "out/a.csv" {
			n++
		}
	}
	if n != 3 {
		t.Fatalf("versions of out/a.csv: %d", n)
	}
	records := rig.call("/describe-flow-execution-records", map[string]any{"flowName": "copy"}, 200)
	if list := records["flowExecutions"].([]any); len(list) != 3 {
		t.Fatalf("%v", records)
	}
}

func TestAppFlowTransferRefusalsLeaveTheBucketsUntouched(t *testing.T) {
	rig := newAppFlowRig(t)
	if _, err := rig.s3.Put("versions-test", "in/a.csv", "text/csv", []byte("1"), "", ""); err != nil {
		t.Fatal(err)
	}
	empty := func() {
		if v, err := rig.s3.Versions("flow-target"); err != nil || len(v) != 0 {
			t.Fatalf("destination changed: %v %v", v, err)
		}
	}
	rig.call("/create-flow", appFlowDefinition("missing", "versions-test", "in/", "no-such-bucket", ""), 200)
	rig.call("/start-flow", map[string]any{"flowName": "missing"}, 404)
	rig.call("/create-flow", appFlowDefinition("nosource", "no-such-bucket", "", "flow-target", ""), 200)
	rig.call("/start-flow", map[string]any{"flowName": "nosource"}, 404)
	rig.call("/create-flow", appFlowDefinition("loop", "versions-test", "in/", "versions-test", "in/copy/"), 200)
	rig.call("/start-flow", map[string]any{"flowName": "loop"}, 409)
	rig.call("/create-flow", appFlowDefinition("emptykey", "versions-test", "in/a.csv", "flow-target", ""), 200)
	rig.call("/start-flow", map[string]any{"flowName": "emptykey"}, 409)
	if _, err := rig.s3.Put("versions-test", "long/"+strings.Repeat("k", 600), "text/csv", []byte("1"), "", ""); err != nil {
		t.Fatal(err)
	}
	rig.call("/create-flow", appFlowDefinition("deep", "versions-test", "long/", "flow-target", strings.Repeat("d", 500)), 200)
	rig.call("/start-flow", map[string]any{"flowName": "deep"}, 409)
	empty()
	rig.call("/create-flow", appFlowDefinition("copy", "versions-test", "in/", "flow-target", "out/"), 200)
	for _, deny := range []string{"s3:ListBucket", "s3:GetObject", "s3:PutObject"} {
		rig.denied = map[string]bool{deny: true}
		rig.call("/start-flow", map[string]any{"flowName": "copy"}, 403)
		empty()
	}
	rig.denied = map[string]bool{}
	// The size cap counts bytes, and a refused run stores no execution record.
	big := bytes.Repeat([]byte("x"), 5<<20)
	for _, key := range []string{"in/big1", "in/big2", "in/big3", "in/big4"} {
		if _, err := rig.s3.Put("versions-test", key, "text/csv", big, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	rig.call("/start-flow", map[string]any{"flowName": "copy"}, 402)
	empty()
	records := rig.call("/describe-flow-execution-records", map[string]any{"flowName": "copy"}, 200)
	if len(records["flowExecutions"].([]any)) != 0 {
		t.Fatalf("%v", records)
	}
}

func TestAppFlowTransferRefusesBucketsOfAnotherRegion(t *testing.T) {
	rig := newAppFlowRig(t)
	if err := rig.s3.Create("elsewhere", "ap-northeast-1"); err != nil {
		t.Fatal(err)
	}
	rig.call("/create-flow", appFlowDefinition("far", "elsewhere", "", "flow-target", ""), 200)
	rig.call("/start-flow", map[string]any{"flowName": "far"}, 404)
	rig.call("/create-flow", appFlowDefinition("far-dst", "versions-test", "", "elsewhere", ""), 200)
	rig.call("/start-flow", map[string]any{"flowName": "far-dst"}, 404)
}

func TestAppFlowTransferReportsAFullNativeStoreAsAQuotaError(t *testing.T) {
	rig := newAppFlowRig(t)
	if _, err := rig.s3.Put("versions-test", "in/a.csv", "text/csv", []byte("1"), "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.s3.db.Exec(`INSERT INTO aws_s3_versions(bucket,key,version,marker,content_type,etag,modified,data) VALUES('flow-target','filler','null',0,'x','e','2026-01-01T00:00:00Z',zeroblob(67108864))`); err != nil {
		t.Fatal(err)
	}
	rig.call("/create-flow", appFlowDefinition("full", "versions-test", "in/", "flow-target", "out/"), 200)
	rig.call("/start-flow", map[string]any{"flowName": "full"}, 402)
	if len(rig.call("/describe-flow-execution-records", map[string]any{"flowName": "full"}, 200)["flowExecutions"].([]any)) != 0 {
		t.Fatal("a refused run left a record")
	}
}
