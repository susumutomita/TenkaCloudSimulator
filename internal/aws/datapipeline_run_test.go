package aws

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// dpStack is the Data Pipeline service over the real S3 and IAM tables, with
// an authorizer that evaluates a real identity policy per principal.
type dpStack struct {
	t        *testing.T
	engine   *catalog.Engine
	db       *sql.DB
	s3       *S3Store
	iam      *IAMRoleStore
	now      time.Time
	policies map[string]string
}

func newDPStack(t *testing.T) *dpStack {
	state, s3 := s3TestState(t)
	iam, err := NewIAMRoleStore(state.Database())
	if err != nil {
		t.Fatal(err)
	}
	st := &dpStack{t: t, db: state.Database(), s3: s3, iam: iam, now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC), policies: map[string]string{}}
	cfg := catalog.Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: core.Administrator,
		Now: func() time.Time { return st.now }, DataPipelineRole: DataPipelineRole, DataPipelineCopy: DataPipelineCopy,
		Authorize: func(_ context.Context, principal, action, resource string) (string, error) {
			if principal == core.Administrator {
				return "allowed", nil
			}
			document, ok := st.policies[principal]
			if !ok {
				return "implicitDeny", nil
			}
			policy, err := core.ParsePolicy([]byte(document))
			if err != nil {
				return "", err
			}
			return core.Evaluate(policy, action, resource), nil
		}}
	var services []*catalog.Service
	for _, svc := range catalog.Services() {
		if svc.Model == "datapipeline" {
			services = append(services, svc)
		}
	}
	st.engine, err = catalog.New(state.Database(), cfg, services)
	if err != nil {
		t.Fatal(err)
	}
	role, err := iam.Create(t.Context(), "pipeline-role", dpTrust, "", 3600)
	if err != nil {
		t.Fatal(err)
	}
	if err = iam.PutPolicy(t.Context(), role.RoleName, "copy", dpPolicy("versions-test/in/*", "versions-test/out/*")); err != nil {
		t.Fatal(err)
	}
	return st
}

func (st *dpStack) call(principal, op string, input any) (int, map[string]any) {
	st.t.Helper()
	raw, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", "DataPipeline."+op)
	req.Header.Set("X-Simulator-Region", "us-east-1")
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=TCSIM/20261201/us-east-1/datapipeline/aws4_request, SignedHeaders=host, Signature=0")
	w := httptest.NewRecorder()
	req.Header.Set("X-Simulator-Principal", principal)
	st.engine.ServeHTTP(w, req)
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body
}

func dpDefinition(role string) []any {
	sv := func(k, v string) map[string]any { return map[string]any{"key": k, "stringValue": v} }
	rv := func(k, v string) map[string]any { return map[string]any{"key": k, "refValue": v} }
	return []any{
		map[string]any{"id": "Default", "name": "Default", "fields": []any{sv("scheduleType", "ondemand"), sv("role", role)}},
		map[string]any{"id": "In", "name": "In", "fields": []any{sv("type", "S3DataNode"), sv("filePath", "s3://versions-test/in/a.csv"), sv("s3EncryptionType", "NONE")}},
		map[string]any{"id": "Out", "name": "Out", "fields": []any{sv("type", "S3DataNode"), sv("filePath", "s3://versions-test/out/b.csv"), sv("s3EncryptionType", "NONE")}},
		map[string]any{"id": "Copy", "name": "Copy", "fields": []any{sv("type", "CopyActivity"), rv("input", "In"), rv("output", "Out"), sv("workerGroup", "local-copy")}},
	}
}

func TestDataPipelineFailedCopyOnAFullStoreLeavesTheExistingOutput(t *testing.T) {
	st := newDPStack(t)
	if _, err := st.s3.Put("versions-test", "out/b.csv", "text/csv", []byte("o"), "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.s3.Put("versions-test", "in/a.csv", "text/csv", []byte("123456789"), "", ""); err != nil {
		t.Fatal(err)
	}
	// Leave less room than the copy needs: the store refuses the new version
	// after the bridge has already replaced the output's null version.
	var used int
	if err := st.db.QueryRow(`SELECT
 (SELECT coalesce(sum(length(data)),0) FROM aws_s3_parts)+(SELECT coalesce(sum(length(data)),0) FROM aws_s3_versions)+(SELECT coalesce(sum(length(data)),0) FROM objects o WHERE NOT EXISTS(SELECT 1 FROM aws_s3_versions v WHERE v.bucket=o.bucket AND v.key=o.key))`).Scan(&used); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO objects(bucket,key,content_type,etag,modified,data) VALUES('versions-test','filler','x','"e"','2026-12-01T00:00:00Z',zeroblob(?))`, core.MaxStoredBytes-used-5); err != nil {
		t.Fatal(err)
	}
	var pid string
	_, out := st.call(core.Administrator, "CreatePipeline", map[string]any{"name": "full", "uniqueId": "u"})
	pid = out["pipelineId"].(string)
	if code, body := st.call(core.Administrator, "PutPipelineDefinition", map[string]any{"pipelineId": pid, "pipelineObjects": dpDefinition("pipeline-role")}); code != 200 || body["errored"] != false {
		t.Fatal(code, body)
	}
	if code, _ := st.call(core.Administrator, "ActivatePipeline", map[string]any{"pipelineId": pid}); code != 200 {
		t.Fatal(code)
	}
	st.now = st.now.Add(time.Minute)
	code, body := st.call(core.Administrator, "DescribeObjects", map[string]any{"pipelineId": pid, "objectIds": []any{"@Copy_run1_Attempt=1"}})
	if code != 200 || !strings.Contains(toJSON(body), "storage limit") || !strings.Contains(toJSON(body), `"FAILED"`) {
		t.Fatalf("attempt: %d %s", code, toJSON(body))
	}
	got, err := st.s3.Get("versions-test", "out/b.csv", "")
	if err != nil || string(got.Data) != "o" {
		t.Fatalf("the failed copy changed the output: %v %q", err, got.Data)
	}
	var current int
	if err = st.db.QueryRow("SELECT count(*) FROM objects WHERE bucket='versions-test' AND key='out/b.csv'").Scan(&current); err != nil || current != 1 {
		t.Fatalf("current view of the output: %d %v", current, err)
	}
}

func toJSON(v any) string { raw, _ := json.Marshal(v); return string(raw) }

func TestDataPipelineWithoutPassRoleCannotUseARoleItDoesNotHold(t *testing.T) {
	st := newDPStack(t)
	if _, err := st.s3.Put("versions-test", "in/a.csv", "text/csv", []byte("TOPSECRET"), "", ""); err != nil {
		t.Fatal(err)
	}
	roleARN := "arn:aws:iam::000000000000:role/pipeline-role"
	statement := func(effect, action, resource string) string {
		return `{"Effect":"` + effect + `","Action":"` + action + `","Resource":"` + resource + `"}`
	}
	policy := func(statements ...string) string {
		return `{"Version":"2012-10-17","Statement":[` + strings.Join(statements, ",") + `]}`
	}
	st.call(core.Administrator, "CreatePipeline", map[string]any{"name": "p", "uniqueId": "u"})
	_, list := st.call(core.Administrator, "ListPipelines", map[string]any{})
	pid := list["pipelineIdList"].([]any)[0].(map[string]any)["id"].(string)
	base := statement("Allow", "datapipeline:*", "*")
	cases := map[string]struct {
		policy string
		status int
	}{
		"no PassRole is an implicit deny": {policy(base), 403},
		"PassRole on another role":        {policy(base, statement("Allow", "iam:PassRole", "arn:aws:iam::000000000000:role/other")), 403},
		"an explicit deny wins":           {policy(base, statement("Allow", "iam:PassRole", "*"), statement("Deny", "iam:PassRole", roleARN)), 403},
		"PassRole on the role":            {policy(base, statement("Allow", "iam:PassRole", roleARN)), 200},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			st.policies["dev"] = tc.policy
			var runsBefore int
			_ = st.db.QueryRow("SELECT count(*) FROM aws_dp_runs").Scan(&runsBefore)
			var before string
			_ = st.db.QueryRow("SELECT coalesce(group_concat(coalesce(latest,'')||activated),'') FROM aws_dp_pipelines").Scan(&before)
			code, body := st.call("dev", "PutPipelineDefinition", map[string]any{"pipelineId": pid, "pipelineObjects": dpDefinition("pipeline-role")})
			if code != tc.status {
				t.Fatalf("put: %d %v", code, body)
			}
			if tc.status == 403 {
				var after string
				_ = st.db.QueryRow("SELECT coalesce(group_concat(coalesce(latest,'')||activated),'') FROM aws_dp_pipelines").Scan(&after)
				if after != before {
					t.Fatal("a refused put stored a definition")
				}
				// A stored definition from a more privileged caller still cannot be activated.
				st.call(core.Administrator, "PutPipelineDefinition", map[string]any{"pipelineId": pid, "pipelineObjects": dpDefinition("pipeline-role")})
				if code, _ = st.call("dev", "ActivatePipeline", map[string]any{"pipelineId": pid}); code != 403 {
					t.Fatalf("activate: %d", code)
				}
				var runs int
				_ = st.db.QueryRow("SELECT count(*) FROM aws_dp_runs").Scan(&runs)
				if runs != runsBefore {
					t.Fatal("a refused activation recorded a run")
				}
				return
			}
			if code, _ = st.call("dev", "ActivatePipeline", map[string]any{"pipelineId": pid}); code != 200 {
				t.Fatalf("activate: %d", code)
			}
		})
	}
	if _, err := st.s3.Get("versions-test", "out/b.csv", ""); err == nil {
		t.Fatal("a refused or not-yet-due pipeline wrote the output")
	}
}
