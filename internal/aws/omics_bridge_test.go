package aws

import (
	"errors"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

const omicsTrust = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"omics.amazonaws.com"}}]}`

func TestOmicsObjectReadsWithTheImportRole(t *testing.T) {
	state, s3 := s3TestState(t)
	iam, err := NewIAMRoleStore(state.Database())
	if err != nil {
		t.Fatal(err)
	}
	role, err := iam.Create(t.Context(), "omics-import", omicsTrust, "", 3600)
	if err != nil {
		t.Fatal(err)
	}
	other, err := iam.Create(t.Context(), "pipeline", dpTrust, "", 3600)
	if err != nil {
		t.Fatal(err)
	}
	if err := iam.PutPolicy(t.Context(), role.RoleName, "read", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":["arn:aws:s3:::versions-test/ref/*","arn:aws:s3:::absent-bucket/*"]},{"Effect":"Deny","Action":"s3:GetObject","Resource":"arn:aws:s3:::versions-test/ref/secret.fa"},{"Effect":"Allow","Action":"s3:PutObject","Resource":"arn:aws:s3:::versions-test/out/*"},{"Effect":"Deny","Action":"s3:PutObject","Resource":"arn:aws:s3:::versions-test/out/secret/*"}]}`); err != nil {
		t.Fatal(err)
	}
	body := ">chr1\nACGT\n"
	for _, key := range []string{"ref/a.fa", "ref/secret.fa", "other/b.fa", "ref/big.fa"} {
		data := body
		if key == "ref/big.fa" {
			data = ">x\n" + strings.Repeat("A", 64) + "\n"
		}
		if _, err := s3.Put("versions-test", key, "text/plain", []byte(data), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	read := func(req catalog.OmicsObjectRequest) ([]byte, error) {
		tx, err := state.Database().BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		return OmicsObject(t.Context(), tx, req)
	}
	base := catalog.OmicsObjectRequest{Region: "us-east-1", RoleARN: role.Arn, Bucket: "versions-test", Key: "ref/a.fa", MaxBytes: 32}
	if data, err := read(base); err != nil || string(data) != body {
		t.Fatalf("%q %v", data, err)
	}
	for name, c := range map[string]struct {
		change func(*catalog.OmicsObjectRequest)
		want   string
	}{
		"bad name":     {func(r *catalog.OmicsObjectRequest) { r.RoleARN = "arn:aws:iam::000000000000:role/bad name" }, "not a local IAM role"},
		"missing role": {func(r *catalog.OmicsObjectRequest) { r.RoleARN = "arn:aws:iam::000000000000:role/absent" }, "does not exist"},
		"other path":   {func(r *catalog.OmicsObjectRequest) { r.RoleARN = strings.Replace(role.Arn, "role/", "role/x/", 1) }, "does not exist"},
		"not trusted":  {func(r *catalog.OmicsObjectRequest) { r.RoleARN = other.Arn }, "does not trust"},
		"not allowed":  {func(r *catalog.OmicsObjectRequest) { r.Key = "other/b.fa" }, "not allowed s3:GetObject"},
		"denied":       {func(r *catalog.OmicsObjectRequest) { r.Key = "ref/secret.fa" }, "denied s3:GetObject"},
		"other region": {func(r *catalog.OmicsObjectRequest) { r.Region = "ap-northeast-1" }, "does not exist in ap-northeast-1"},
		"no bucket":    {func(r *catalog.OmicsObjectRequest) { r.Bucket, r.Key = "absent-bucket", "a.fa" }, "does not exist in us-east-1"},
		"missing file": {func(r *catalog.OmicsObjectRequest) { r.Key = "ref/none.fa" }, "source file does not exist"},
		"too large":    {func(r *catalog.OmicsObjectRequest) { r.Key = "ref/big.fa" }, "larger than 32 bytes"},
	} {
		req := base
		c.change(&req)
		_, err := read(req)
		var problem *catalog.OmicsProblem
		if !errors.As(err, &problem) || !strings.Contains(problem.Message, c.want) {
			t.Fatalf("%s: %v, want %q", name, err, c.want)
		}
	}
	// The role check of a run and the write of an export use the same role.
	tx, err := state.Database().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for arn, want := range map[string]string{role.Arn: "", other.Arn: "does not trust", role.Arn + "-absent": "does not exist"} {
		var problem *catalog.OmicsProblem
		if err := OmicsRole(t.Context(), tx, arn); want == "" && err != nil || want != "" && (!errors.As(err, &problem) || !strings.Contains(problem.Message, want)) {
			t.Fatalf("%s: %v, want %q", arn, err, want)
		}
	}
	for key, want := range map[string]string{"out/a.gz": "", "out/secret/a.gz": "denied s3:PutObject", "ref/new.gz": "not allowed s3:PutObject"} {
		var refusal *catalog.ObjectRefusal
		err := OmicsExport(t.Context(), tx, catalog.OmicsObjectRequest{Region: "us-east-1", RoleARN: role.Arn, Bucket: "versions-test", Key: key}, []byte("x"))
		if want == "" && err != nil || want != "" && (!errors.As(err, &refusal) || !strings.Contains(refusal.Message, want)) {
			t.Fatalf("%s: %v, want %q", key, err, want)
		}
		written := 0
		if err := tx.QueryRow("SELECT count(*) FROM objects WHERE key=?", key).Scan(&written); err != nil || (written == 1) != (want == "") {
			t.Fatalf("%s: %d objects, %v", key, written, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// A multipart object and a policy document damaged in storage are refused.
	if _, err := state.Database().Exec(`UPDATE aws_s3_versions SET etag='"abc-2"' WHERE bucket='versions-test' AND key='ref/a.fa'`); err != nil {
		t.Fatal(err)
	}
	if _, err := state.Database().Exec(`UPDATE objects SET etag='"abc-2"' WHERE bucket='versions-test' AND key='ref/a.fa'`); err != nil {
		t.Fatal(err)
	}
	var problem *catalog.OmicsProblem
	if _, err := read(base); !errors.As(err, &problem) || !strings.Contains(problem.Message, "several parts") {
		t.Fatalf("multipart: %v", err)
	}
	if _, err := state.Database().Exec(`UPDATE identity_policies SET document='not json' WHERE name='omics-import'`); err != nil {
		t.Fatal(err)
	}
	if _, err := read(base); !errors.As(err, &problem) || !strings.Contains(problem.Message, "unreadable policy") {
		t.Fatalf("damaged policy: %v", err)
	}
}
