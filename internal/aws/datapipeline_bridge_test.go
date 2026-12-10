package aws

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

const dpTrust = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"datapipeline.amazonaws.com"}}]}`

func dpPolicy(read, write string) string {
	return `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::` + read + `"},{"Effect":"Allow","Action":"s3:PutObject","Resource":"arn:aws:s3:::` + write + `"}]}`
}

type dpFixture struct {
	t    *testing.T
	iam  *IAMRoleStore
	s3   *S3Store
	role IAMRole
	req  catalog.DataPipelineCopyRequest
	run  func(catalog.DataPipelineCopyRequest) (catalog.DataPipelineCopyResult, error)
}

func newDPFixture(t *testing.T) *dpFixture {
	state, s3 := s3TestState(t)
	iam, err := NewIAMRoleStore(state.Database())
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
	f := &dpFixture{t: t, iam: iam, s3: s3, role: role}
	f.req = catalog.DataPipelineCopyRequest{Region: "us-east-1", Role: role.RoleName, RoleID: role.RoleID,
		InputBucket: "versions-test", InputKey: "in/a.csv", OutputBucket: "versions-test", OutputKey: "out/b.csv", MaxBytes: 8 << 20}
	f.run = func(r catalog.DataPipelineCopyRequest) (catalog.DataPipelineCopyResult, error) {
		tx, err := state.Database().BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		out, err := DataPipelineCopy(t.Context(), tx, r)
		if err != nil {
			return out, err
		}
		return out, tx.Commit()
	}
	return f
}

func (f *dpFixture) refused(want string) {
	f.t.Helper()
	_, err := f.run(f.req)
	var problem *catalog.DataPipelineProblem
	if !errors.As(err, &problem) || !strings.Contains(problem.Message, want) {
		f.t.Fatalf("error %v, want a problem containing %q", err, want)
	}
	if _, err := f.s3.Get("versions-test", "out/b.csv", ""); err == nil {
		f.t.Fatalf("a refused copy wrote the output")
	}
}

func TestDataPipelineCopyWritesExactBytesAndVersion(t *testing.T) {
	f := newDPFixture(t)
	s3Enable(t, f.s3, "Enabled")
	for _, body := range []string{"id,name\n1,héllo 日本\n", ""} {
		if _, err := f.s3.Put("versions-test", "in/a.csv", "text/csv", []byte(body), "", ""); err != nil {
			t.Fatal(err)
		}
		before, _ := f.s3.Versions("versions-test")
		got, err := f.run(f.req)
		if err != nil || got.Bytes != len(body) {
			t.Fatalf("%v %+v", err, got)
		}
		out, err := f.s3.Get("versions-test", "out/b.csv", "")
		if err != nil || string(out.Data) != body || out.ContentType != "text/csv" {
			t.Fatalf("%v %q", err, out.Data)
		}
		after, _ := f.s3.Versions("versions-test")
		if len(after) != len(before)+1 {
			t.Fatalf("versions %d -> %d", len(before), len(after))
		}
	}
}

func TestDataPipelineCopyRefusalsLeaveOutputUntouched(t *testing.T) {
	f := newDPFixture(t)
	f.refused("input object does not exist")
	put := func(data []byte) {
		if _, err := f.s3.Put("versions-test", "in/a.csv", "text/csv", data, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	put([]byte("a\x00b"))
	f.refused("NUL")
	put([]byte{0xff, 0xfe})
	f.refused("UTF-8")
	put([]byte("a\r\nb\r\n"))
	f.refused("CR")
	put(make([]byte, 0))
	big := f.req
	big.MaxBytes = 0
	put([]byte("x"))
	if _, err := f.run(big); err == nil || !strings.Contains(err.Error(), "larger") {
		t.Fatalf("oversize: %v", err)
	}
	put([]byte("ok\n"))
	other := f.req
	other.Region = "ap-northeast-1"
	if _, err := f.run(other); err == nil || !strings.Contains(err.Error(), "not in Region") {
		t.Fatalf("region: %v", err)
	}
	if err := f.iam.PutPolicy(t.Context(), f.role.RoleName, "copy", dpPolicy("versions-test/in/*", "no-such-bucket/out/*")); err != nil {
		t.Fatal(err)
	}
	missing := f.req
	missing.OutputBucket = "no-such-bucket"
	if _, err := f.run(missing); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("bucket: %v", err)
	}
	if err := f.iam.PutPolicy(t.Context(), f.role.RoleName, "copy", dpPolicy("versions-test/in/*", "versions-test/out/*")); err != nil {
		t.Fatal(err)
	}
	// Permissions: both directions, evaluated from the role's own policy.
	if err := f.iam.PutPolicy(t.Context(), f.role.RoleName, "copy", dpPolicy("versions-test/elsewhere/*", "versions-test/out/*")); err != nil {
		t.Fatal(err)
	}
	f.refused("s3:GetObject")
	if err := f.iam.PutPolicy(t.Context(), f.role.RoleName, "copy", dpPolicy("versions-test/in/*", "versions-test/elsewhere/*")); err != nil {
		t.Fatal(err)
	}
	f.refused("s3:PutObject")
	if err := f.iam.DeletePolicy(t.Context(), f.role.RoleName, "copy"); err != nil {
		t.Fatal(err)
	}
	f.refused("no permissions")
	if err := f.iam.PutPolicy(t.Context(), f.role.RoleName, "copy", dpPolicy("versions-test/in/*", "versions-test/out/*")); err != nil {
		t.Fatal(err)
	}
	// Trust and identity of the role.
	if err := f.iam.UpdateTrust(t.Context(), f.role.RoleName, strings.ReplaceAll(dpTrust, "datapipeline", "lambda")); err != nil {
		t.Fatal(err)
	}
	f.refused("does not trust")
	if err := f.iam.UpdateTrust(t.Context(), f.role.RoleName, dpTrust); err != nil {
		t.Fatal(err)
	}
	stale := f.req
	stale.RoleID = "another"
	if _, err := f.run(stale); err == nil || !strings.Contains(err.Error(), "replaced") {
		t.Fatalf("stale role: %v", err)
	}
	if err := f.iam.DeletePolicy(t.Context(), f.role.RoleName, "copy"); err != nil {
		t.Fatal(err)
	}
	if err := f.iam.Delete(t.Context(), f.role.RoleName); err != nil {
		t.Fatal(err)
	}
	f.refused("does not exist")
}

func TestDataPipelineCopyRefusesMultipartAndDeleteMarkers(t *testing.T) {
	f := newDPFixture(t)
	up, err := f.s3.CreateUpload(t.Context(), "versions-test", "in/a.csv", "text/csv")
	if err != nil {
		t.Fatal(err)
	}
	part, err := f.s3.UploadPart(t.Context(), "versions-test", "in/a.csv", up.ID, 1, []byte("a,b\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.s3.CompleteUpload(t.Context(), "versions-test", "in/a.csv", up.ID, []S3Part{part}); err != nil {
		t.Fatal(err)
	}
	f.refused("several parts")
}

func TestDataPipelineRoleResolution(t *testing.T) {
	f := newDPFixture(t)
	tx, err := f.s3.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	role, err := DataPipelineRole(t.Context(), tx, "pipeline-role")
	if err != nil || role.ID != f.role.RoleID || role.ARN != f.role.Arn {
		t.Fatalf("%v %+v", err, role)
	}
	for _, name := range []string{"missing", "bad name!"} {
		_, err := DataPipelineRole(t.Context(), tx, name)
		var problem *catalog.DataPipelineProblem
		if !errors.As(err, &problem) {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestDataPipelineCopyReportsStoreFaultsAsErrorsNotRefusals(t *testing.T) {
	// A store fault is not a reason for the run to fail: the bridge returns it
	// as an error, so the engine answers 500 and rolls the read back, instead
	// of a *DataPipelineProblem that would be recorded as the run's failure.
	for name, fault := range map[string]string{
		"role table":    "ALTER TABLE aws_iam_roles RENAME TO broken_roles",
		"policy table":  "ALTER TABLE identity_policies RENAME TO broken_policies",
		"bucket table":  "ALTER TABLE buckets RENAME TO broken_buckets",
		"version table": "ALTER TABLE aws_s3_versions RENAME TO broken_versions",
		"damaged input": "UPDATE aws_s3_versions SET modified='damaged' WHERE key='in/a.csv'",
		"output write":  "CREATE TRIGGER broken_write BEFORE INSERT ON aws_s3_versions WHEN NEW.key='out/b.csv' BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END",
	} {
		t.Run(name, func(t *testing.T) {
			f := newDPFixture(t)
			if _, err := f.s3.Put("versions-test", "in/a.csv", "text/csv", []byte("a,b\n"), "", ""); err != nil {
				t.Fatal(err)
			}
			if _, err := f.s3.db.Exec(fault); err != nil {
				t.Fatal(err)
			}
			_, err := f.run(f.req)
			var problem *catalog.DataPipelineProblem
			if err == nil || errors.As(err, &problem) {
				t.Fatalf("want a store error, got %v", err)
			}
			var written int
			if err := f.s3.db.QueryRow("SELECT count(*) FROM objects WHERE key='out/b.csv'").Scan(&written); err != nil || written != 0 {
				t.Fatalf("output rows %d: %v", written, err)
			}
		})
	}
	// A stored policy that no longer parses grants nothing: the run fails.
	f := newDPFixture(t)
	if _, err := f.s3.Put("versions-test", "in/a.csv", "text/csv", []byte("a,b\n"), "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s3.db.Exec("UPDATE identity_policies SET document='{' WHERE name=?", f.role.RoleName); err != nil {
		t.Fatal(err)
	}
	f.refused("unreadable policy")
}
