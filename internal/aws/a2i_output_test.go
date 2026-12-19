package aws

import (
	"errors"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const a2iTrust = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"sagemaker.amazonaws.com"}}]}`

func TestA2IOutputWritesWithTheFlowRoleAndRefusesOtherwise(t *testing.T) {
	state, s3 := s3TestState(t)
	iam, err := NewIAMRoleStore(state.Database())
	if err != nil {
		t.Fatal(err)
	}
	if err := s3.Create("a2i-tokyo", "ap-northeast-1"); err != nil {
		t.Fatal(err)
	}
	role, err := iam.Create(t.Context(), "a2i-flow", a2iTrust, "", 3600)
	if err != nil {
		t.Fatal(err)
	}
	if err := iam.PutPolicy(t.Context(), role.RoleName, "out", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:PutObject","Resource":"arn:aws:s3:::versions-test/out/*"}]}`); err != nil {
		t.Fatal(err)
	}
	write := func(req catalog.A2IOutput) error {
		tx, err := state.Database().BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := LocalA2IOutput(t.Context(), tx, req); err != nil {
			return err
		}
		return tx.Commit()
	}
	ok := catalog.A2IOutput{Region: "us-east-1", Role: role.Arn, Bucket: "versions-test", Key: "out/f/2026/12/01/00/00/00/loop/output.json", Data: []byte(`{"a":1}`)}
	if err := write(ok); err != nil {
		t.Fatal(err)
	}
	got, err := s3.Get("versions-test", ok.Key, "")
	if err != nil || string(got.Data) != `{"a":1}` || got.ContentType != "application/json" {
		t.Fatalf("output %v %q", err, got.Data)
	}
	refused := func(req catalog.A2IOutput, want string) {
		t.Helper()
		err := write(req)
		var problem *catalog.A2IProblem
		if !errors.As(err, &problem) || !strings.Contains(problem.Message, want) {
			t.Fatalf("error %v, want a problem containing %q", err, want)
		}
	}
	with := func(change func(*catalog.A2IOutput)) catalog.A2IOutput { r := ok; change(&r); return r }
	refused(with(func(r *catalog.A2IOutput) { r.Role = "arn:aws:iam::111111111111:role/a2i-flow" }), "not a role of this simulator account")
	refused(with(func(r *catalog.A2IOutput) { r.Role = "arn:aws:iam::000000000000:role/missing" }), "does not exist")
	refused(with(func(r *catalog.A2IOutput) { r.Bucket = "nobucket" }), "Bucket nobucket does not exist in us-east-1")
	refused(with(func(r *catalog.A2IOutput) { r.Bucket = "a2i-tokyo" }), "Bucket a2i-tokyo does not exist in us-east-1")
	refused(with(func(r *catalog.A2IOutput) { r.Key = "elsewhere/output.json" }), "may not write")
	refused(with(func(r *catalog.A2IOutput) { r.Data = make([]byte, core.MaxObjectBytes+1) }), "size limit")
	if _, err := state.Database().Exec("UPDATE identity_policies SET document='{' WHERE name='a2i-flow'"); err != nil {
		t.Fatal(err)
	}
	refused(ok, "cannot be evaluated")
	if _, err := state.Database().Exec(`UPDATE identity_policies SET document='{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"*"}]}' WHERE name='a2i-flow'`); err != nil {
		t.Fatal(err)
	}
	if err := iam.DeletePolicy(t.Context(), role.RoleName, "out"); err != nil {
		t.Fatal(err)
	}
	refused(ok, "no policy")
	if err := iam.UpdateTrust(t.Context(), role.RoleName, dpTrust); err != nil {
		t.Fatal(err)
	}
	refused(ok, "does not trust sagemaker.amazonaws.com")
	// A full store refuses the write as a problem, not a storage error.
	if err := iam.UpdateTrust(t.Context(), role.RoleName, a2iTrust); err != nil {
		t.Fatal(err)
	}
	if err := iam.PutPolicy(t.Context(), role.RoleName, "out", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:PutObject","Resource":"arn:aws:s3:::versions-test/out/*"}]}`); err != nil {
		t.Fatal(err)
	}
	var used int
	if err := state.Database().QueryRow(`SELECT
 (SELECT coalesce(sum(length(data)),0) FROM aws_s3_parts)+(SELECT coalesce(sum(length(data)),0) FROM aws_s3_versions)+(SELECT coalesce(sum(length(data)),0) FROM objects o WHERE NOT EXISTS(SELECT 1 FROM aws_s3_versions v WHERE v.bucket=o.bucket AND v.key=o.key))`).Scan(&used); err != nil {
		t.Fatal(err)
	}
	if _, err := state.Database().Exec(`INSERT INTO objects(bucket,key,content_type,etag,modified,data) VALUES('versions-test','filler','x','"e"','2026-12-01T00:00:00Z',zeroblob(?))`, core.MaxStoredBytes-used-2); err != nil {
		t.Fatal(err)
	}
	refused(with(func(r *catalog.A2IOutput) { r.Key = "out/second.json" }), "storage limit")
	// Store faults are errors, not refusals.
	for _, fault := range []string{"ALTER TABLE aws_iam_roles RENAME TO broken_roles", "ALTER TABLE identity_policies RENAME TO broken_policies", "ALTER TABLE buckets RENAME TO broken_buckets"} {
		tx, err := state.Database().BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(fault); err != nil {
			t.Fatal(err)
		}
		err = LocalA2IOutput(t.Context(), tx, ok)
		var problem *catalog.A2IProblem
		if err == nil || errors.As(err, &problem) {
			t.Fatalf("%s: want a store error, got %v", fault, err)
		}
		_ = tx.Rollback()
	}
}
