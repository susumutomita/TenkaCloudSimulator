package aws

import (
	"bytes"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

func TestLocalGlueObjectUsesTheJobRoleNotTheCaller(t *testing.T) {
	state, s3 := s3TestState(t)
	iam, err := NewIAMRoleStore(state.Database())
	if err != nil {
		t.Fatal(err)
	}
	trust := func(service string) string {
		return `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"` + service + `"}}]}`
	}
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::versions-test/in/*"},{"Effect":"Allow","Action":"s3:PutObject","Resource":["arn:aws:s3:::versions-test/out/*","arn:aws:s3:::tokyo/out/*"]}]}`
	for name, service := range map[string]string{"glue-role": "glue.amazonaws.com", "lambda-role": "lambda.amazonaws.com", "no-policy": "glue.amazonaws.com"} {
		role, err := iam.Create(t.Context(), name, trust(service), "", 3600)
		if err != nil {
			t.Fatal(err)
		}
		if name != "no-policy" {
			if err := iam.PutPolicy(t.Context(), role.RoleName, "p", policy); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := s3.Put("versions-test", "in/a.csv", "text/csv", []byte("id\n1\n"), "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s3.Put("versions-test", "secret/b.csv", "text/csv", []byte("x"), "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s3.Put("versions-test", "in/big.csv", "text/csv", bytes.Repeat([]byte("a"), 64), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := s3.Create("tokyo", "ap-northeast-1"); err != nil {
		t.Fatal(err)
	}
	call := func(req catalog.GlueObjectRequest) ([]byte, error) {
		t.Helper()
		tx, err := state.Database().Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		data, err := LocalGlueObject(t.Context(), tx, req)
		if err == nil {
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		return data, err
	}
	base := catalog.GlueObjectRequest{Region: "us-east-1", Role: "arn:aws:iam::000000000000:role/glue-role", Bucket: "versions-test", Max: 1 << 10}
	read := func(mutate func(*catalog.GlueObjectRequest)) error {
		req := base
		req.Key = "in/a.csv"
		mutate(&req)
		_, err := call(req)
		return err
	}
	isRun := func(err error) bool { var f *catalog.GlueObjectError; return errors.As(err, &f) }
	req := base
	req.Key = "in/a.csv"
	if data, err := call(req); err != nil || string(data) != "id\n1\n" {
		t.Fatalf("read %q %v", data, err)
	}
	req.Role = "glue-role"
	if _, err := call(req); err != nil {
		t.Fatalf("a bare role name must work: %v", err)
	}
	for name, mutate := range map[string]func(*catalog.GlueObjectRequest){
		"role not trusted":           func(r *catalog.GlueObjectRequest) { r.Role = "lambda-role" },
		"role has no policy":         func(r *catalog.GlueObjectRequest) { r.Role = "no-policy" },
		"role missing":               func(r *catalog.GlueObjectRequest) { r.Role = "ghost" },
		"role is another account":    func(r *catalog.GlueObjectRequest) { r.Role = "arn:aws:iam::111111111111:role/glue-role" },
		"role path escape":           func(r *catalog.GlueObjectRequest) { r.Role = "../glue-role" },
		"key outside policy":         func(r *catalog.GlueObjectRequest) { r.Key = "secret/b.csv" },
		"object missing":             func(r *catalog.GlueObjectRequest) { r.Key = "in/none.csv" },
		"object too large":           func(r *catalog.GlueObjectRequest) { r.Key = "in/big.csv"; r.Max = 8 },
		"bucket missing":             func(r *catalog.GlueObjectRequest) { r.Bucket = "ghost" },
		"bucket in another region":   func(r *catalog.GlueObjectRequest) { r.Region = "ap-northeast-1" },
		"write with read-only grant": func(r *catalog.GlueObjectRequest) { r.Write, r.Key, r.Data = true, "in/new.csv", []byte("x") },
	} {
		if err := read(mutate); !isRun(err) {
			t.Fatalf("%s: want a run failure, got %v", name, err)
		}
	}
	// The role may write to the tokyo bucket, but a run in us-east-1 may not: only the Region check refuses it.
	if err := read(func(r *catalog.GlueObjectRequest) {
		r.Bucket, r.Write, r.Key, r.Data = "tokyo", true, "out/x", []byte("x")
	}); !isRun(err) {
		t.Fatalf("cross-Region write: %v", err)
	}
	if _, err := s3.Get("tokyo", "out/x", ""); err == nil {
		t.Fatal("a cross-Region write stored an object")
	}
	if _, err := s3.Get("versions-test", "in/new.csv", ""); err == nil {
		t.Fatal("denied write stored an object")
	}
	write := base
	write.Write, write.Key, write.Data = true, "out/p/run-1", []byte("a,b\n1,2\n")
	if _, err := call(write); err != nil {
		t.Fatal(err)
	}
	if obj, err := s3.Get("versions-test", "out/p/run-1", ""); err != nil || string(obj.Data) != "a,b\n1,2\n" {
		t.Fatalf("stored %v %v", obj, err)
	}
	// Overwriting is a documented non-event: run IDs are unique, so a second
	// write of the same key is refused rather than replacing an object.
	if _, err := call(write); !isRun(err) || !strings.Contains(err.Error(), "failed") {
		t.Fatalf("second write: %v", err)
	}
	// A roll back undoes the write.
	tx, err := state.Database().Begin()
	if err != nil {
		t.Fatal(err)
	}
	other := write
	other.Key = "out/p/run-2"
	if _, err := LocalGlueObject(t.Context(), tx, other); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback()
	if _, err := s3.Get("versions-test", "out/p/run-2", ""); err == nil {
		t.Fatal("rolled back write is visible")
	}
	var _ *sql.Tx
}
