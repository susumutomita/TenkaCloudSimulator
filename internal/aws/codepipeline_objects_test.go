package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// The native stores behind a pipeline: versioned S3 buckets and an IAM role
// that trusts CodePipeline and carries one policy.
func TestCodePipelineRunsOnNativeS3AsItsServiceRole(t *testing.T) {
	state, s3 := s3TestState(t)
	db := state.Database()
	iam, err := NewIAMRoleStore(db)
	if err != nil {
		t.Fatal(err)
	}
	for bucket, region := range map[string]string{"cp-source": "us-east-1", "cp-artifacts": "us-east-1", "cp-site": "us-east-1", "cp-plain": "us-east-1", "cp-tokyo": "ap-northeast-1"} {
		if err := s3.Create(bucket, region); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("INSERT INTO aws_s3_config(bucket,status) VALUES('cp-source','Enabled') ON CONFLICT(bucket) DO UPDATE SET status='Enabled'"); err != nil {
		t.Fatal(err)
	}
	if _, err := s3.Put("cp-source", "app.zip", "application/zip", []byte("first release"), "", ""); err != nil {
		t.Fatal(err)
	}
	second, err := s3.Put("cp-source", "app.zip", "application/zip", []byte("second release"), "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s3.Put("cp-site", "live/app.zip", "text/plain", []byte("previous"), "", ""); err != nil {
		t.Fatal(err)
	}
	trust := func(service string) string {
		return `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"` + service + `"}}]}`
	}
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:GetBucketVersioning","s3:GetObject","s3:GetObjectVersion"],"Resource":["arn:aws:s3:::cp-source","arn:aws:s3:::cp-source/*","arn:aws:s3:::cp-plain","arn:aws:s3:::cp-plain/*"]},
 {"Effect":"Allow","Action":["s3:PutObject","s3:GetObject"],"Resource":"arn:aws:s3:::cp-artifacts/*"},{"Effect":"Allow","Action":"s3:PutObject","Resource":"arn:aws:s3:::cp-site/live/*"}]}`
	for name, service := range map[string]string{"cp-role": "codepipeline.amazonaws.com", "cp-other": "lambda.amazonaws.com", "cp-empty": "codepipeline.amazonaws.com"} {
		role, err := iam.Create(t.Context(), name, trust(service), "", 3600)
		if err != nil {
			t.Fatal(err)
		}
		if name != "cp-empty" {
			if err := iam.PutPolicy(t.Context(), role.RoleName, "pipeline", policy); err != nil {
				t.Fatal(err)
			}
		}
	}
	now := time.Date(2026, 11, 6, 12, 0, 0, 250_000_000, time.UTC)
	var services []*catalog.Service
	for _, svc := range catalog.Services() {
		if svc.Model == "codepipeline" {
			services = append(services, svc)
		}
	}
	engine, err := catalog.New(db, catalog.Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "tester",
		Now: func() time.Time { return now }, CodePipelineS3: LocalCodePipelineS3,
		Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}, services)
	if err != nil {
		t.Fatal(err)
	}
	call := func(op string, input any) map[string]any {
		t.Helper()
		data, _ := json.Marshal(input)
		req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
		req.Header.Set("X-Amz-Target", "CodePipeline_20150709."+op)
		req.Header.Set("Content-Type", "application/x-amz-json-1.1")
		req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20261106/us-east-1/codepipeline/aws4_request, SignedHeaders=host, Signature=0")
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, req)
		if recorder.Code != 200 {
			t.Fatalf("%s: %d %s", op, recorder.Code, recorder.Body)
		}
		var out map[string]any
		if err := json.Unmarshal(recorder.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	declare := func(name, role, source, site, key string) {
		t.Helper()
		action := func(name, category string, more map[string]any) map[string]any {
			more["name"], more["actionTypeId"] = name, map[string]any{"category": category, "owner": "AWS", "provider": "S3", "version": "1"}
			return more
		}
		call("CreatePipeline", map[string]any{"pipeline": map[string]any{"name": name, "roleArn": "arn:aws:iam::000000000000:role/" + role,
			"artifactStore": map[string]any{"type": "S3", "location": "cp-artifacts"},
			"stages": []any{
				map[string]any{"name": "Source", "actions": []any{action("Fetch", "Source", map[string]any{"outputArtifacts": []any{map[string]any{"name": "app"}},
					"configuration": map[string]any{"S3Bucket": source, "S3ObjectKey": "app.zip", "PollForSourceChanges": "false"}})}},
				map[string]any{"name": "Release", "actions": []any{action("Publish", "Deploy", map[string]any{"inputArtifacts": []any{map[string]any{"name": "app"}},
					"configuration": map[string]any{"BucketName": site, "Extract": "false", "ObjectKey": key}})}},
			}}})
	}
	// run starts the pipeline and returns its status and the error of its last action.
	run := func(name string) (string, string) {
		t.Helper()
		id := call("StartPipelineExecution", map[string]any{"name": name})["pipelineExecutionId"]
		status := call("GetPipelineExecution", map[string]any{"pipelineName": name, "pipelineExecutionId": id})["pipelineExecution"].(map[string]any)["status"].(string)
		last := call("ListActionExecutions", map[string]any{"pipelineName": name, "maxResults": 1})["actionExecutionDetails"].([]any)[0].(map[string]any)
		result, _ := last["output"].(map[string]any)["executionResult"].(map[string]any)
		details, _ := result["errorDetails"].(map[string]any)
		message, _ := details["message"].(string)
		code, _ := details["code"].(string)
		return status, code + ": " + message
	}
	declare("good", "cp-role", "cp-source", "cp-site", "live/app.zip")
	if status, failure := run("good"); status != "Succeeded" {
		t.Fatal(status, failure)
	}
	deployed, err := s3.Get("cp-site", "live/app.zip", "")
	if err != nil || string(deployed.Data) != "second release" {
		t.Fatalf("deployed %q %v", deployed.Data, err)
	}
	// The execution reports the version it read, and the artifact is an object.
	execution := call("ListPipelineExecutions", map[string]any{"pipelineName": "good"})["pipelineExecutionSummaries"].([]any)[0].(map[string]any)
	if execution["sourceRevisions"].([]any)[0].(map[string]any)["revisionId"] != second.ID || second.ID == "" {
		t.Fatalf("revision %v, version %q", execution["sourceRevisions"], second.ID)
	}
	fetch := call("ListActionExecutions", map[string]any{"pipelineName": "good"})["actionExecutionDetails"].([]any)[1].(map[string]any)
	variables := fetch["output"].(map[string]any)["outputVariables"].(map[string]any)
	if variables["ETag"] != strings.Trim(second.ETag, `"`) || variables["VersionId"] != second.ID {
		t.Fatalf("variables %v", variables)
	}
	key := fetch["output"].(map[string]any)["outputArtifacts"].([]any)[0].(map[string]any)["s3location"].(map[string]any)["key"].(string)
	if artifact, err := s3.Get("cp-artifacts", key, ""); err != nil || string(artifact.Data) != "second release" {
		t.Fatalf("artifact %q %v", artifact.Data, err)
	}
	for name, c := range map[string]struct{ role, source, site, key, failure string }{
		"role of another service": {"cp-other", "cp-source", "cp-site", "live/app.zip", "PermissionError: The pipeline role arn:aws:iam::000000000000:role/cp-other does not exist"},
		"missing role":            {"cp-absent", "cp-source", "cp-site", "live/app.zip", "PermissionError: The pipeline role arn:aws:iam::000000000000:role/cp-absent does not exist"},
		"role without a policy":   {"cp-empty", "cp-source", "cp-site", "live/app.zip", "does not allow s3:GetBucketVersioning on arn:aws:s3:::cp-source."},
		"key outside the policy":  {"cp-role", "cp-source", "cp-site", "other/app.zip", "does not allow s3:PutObject on arn:aws:s3:::cp-site/other/app.zip."},
		"unversioned source":      {"cp-role", "cp-plain", "cp-site", "live/app.zip", "ConfigurationError: The source bucket cp-plain does not have versioning enabled."},
	} {
		pipeline := strings.ReplaceAll(name, " ", "-")
		declare(pipeline, c.role, c.source, c.site, c.key)
		if status, failure := run(pipeline); status != "Failed" || !strings.Contains(failure, c.failure) {
			t.Fatalf("%s: %s %s", name, status, failure)
		}
	}
	if deployed, _ := s3.Get("cp-site", "live/app.zip", ""); string(deployed.Data) != "second release" {
		t.Fatal("a failed execution changed the destination")
	}
	// The bridge itself: Region isolation, versioning, markers and a full store.
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	b := LocalCodePipelineS3
	if _, err := b.Role(ctx, tx, "arn:aws:iam::111111111111:role/cp-role"); !errors.Is(err, catalog.ErrCodePipelineRole) {
		t.Fatalf("role of another account: %v", err)
	}
	for bucket, want := range map[string]bool{"cp-source": true, "cp-plain": false} {
		if got, err := b.Versioned(ctx, tx, "us-east-1", bucket); err != nil || got != want {
			t.Fatalf("versioned %s: %v %v", bucket, got, err)
		}
	}
	for name, call := range map[string]func() error{
		"versioning in another Region": func() error { _, err := b.Versioned(ctx, tx, "us-east-1", "cp-tokyo"); return err },
		"versioning of no bucket":      func() error { _, err := b.Versioned(ctx, tx, "us-east-1", "absent"); return err },
		"read in another Region":       func() error { _, err := b.Read(ctx, tx, "ap-northeast-1", "cp-source", "app.zip"); return err },
		"write in another Region":      func() error { return b.Write(ctx, tx, "us-east-1", "cp-tokyo", "k", []byte("x")) },
	} {
		if err := call(); !errors.Is(err, catalog.ErrCodePipelineBucketMissing) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if _, err := b.Read(ctx, tx, "us-east-1", "cp-source", "absent"); !errors.Is(err, catalog.ErrCodePipelineObjectMissing) {
		t.Fatalf("missing key: %v", err)
	}
	// Keys follow the native PutObject rule, so what the bridge stores can be
	// read and deleted through S3.
	longest := strings.Repeat("\u3042", 341) + "a"
	for name, key := range map[string]string{"1,025 bytes": longest + "b", "3,000 bytes": strings.Repeat("\u3042", 1000), "NUL": "a\x00b", "control": "x\ny\x01", "noncharacter": "a\ufffeb", "empty": "", "invalid UTF-8": "a\xffb"} {
		if err := b.Write(ctx, tx, "us-east-1", "cp-site", key, []byte("x")); !errors.Is(err, catalog.ErrCodePipelineKeyInvalid) {
			t.Fatalf("key of %s: %v", name, err)
		}
	}
	if err := b.Write(ctx, tx, "us-east-1", "cp-site", longest, []byte("kept")); err != nil {
		t.Fatal(err)
	}
	var kept int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM objects WHERE bucket='cp-site' AND length(CAST(key AS BLOB))>1024").Scan(&kept); err != nil || kept != 0 {
		t.Fatalf("oversized keys stored: %d %v", kept, err)
	}
	full := make([]byte, core.MaxObjectBytes)
	err = nil
	for i := 0; i < core.MaxStoredBytes/core.MaxObjectBytes+1 && err == nil; i++ {
		err = b.Write(ctx, tx, "us-east-1", "cp-plain", "fill"+string(rune('a'+i)), full)
	}
	if !errors.Is(err, catalog.ErrCodePipelineStoreFull) {
		t.Fatalf("full store: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	// A delete marker hides the source object from the next execution.
	if _, err := s3.Delete("cp-source", "app.zip", ""); err != nil {
		t.Fatal(err)
	}
	if status, failure := run("good"); status != "Failed" || failure != "ConfigurationError: The source object app.zip does not exist in bucket cp-source." {
		t.Fatal(status, failure)
	}
	// A damaged role policy is an infrastructure fault, not a permission answer.
	if _, err := db.Exec("UPDATE identity_policies SET document='{' WHERE name='cp-role'"); err != nil {
		t.Fatal(err)
	}
	tx, _ = db.BeginTx(ctx, nil)
	defer tx.Rollback()
	if _, err := b.Role(ctx, tx, "arn:aws:iam::000000000000:role/cp-role"); err == nil || errors.Is(err, catalog.ErrCodePipelineRole) {
		t.Fatalf("damaged policy: %v", err)
	}
}
