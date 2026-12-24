package aws

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

func TestLocalComprehendS3UsesTheDataAccessRoleNotTheCaller(t *testing.T) {
	state, s3 := s3TestState(t)
	iam, err := NewIAMRoleStore(state.Database())
	if err != nil {
		t.Fatal(err)
	}
	trust := func(service string) string {
		return `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"` + service + `"}}]}`
	}
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:ListBucket","Resource":"arn:aws:s3:::versions-test"},{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::versions-test/in/*"},{"Effect":"Allow","Action":"s3:PutObject","Resource":["arn:aws:s3:::versions-test/out/*","arn:aws:s3:::tokyo/out/*"]}]}`
	noList := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"*"}]}`
	for name, setup := range map[string][2]string{"data": {"comprehend.amazonaws.com", policy}, "glue": {"glue.amazonaws.com", policy}, "nolist": {"comprehend.amazonaws.com", noList}, "bare": {"comprehend.amazonaws.com", ""}} {
		role, err := iam.Create(t.Context(), name, trust(setup[0]), "", 3600)
		if err != nil {
			t.Fatal(err)
		}
		if setup[1] != "" {
			if err := iam.PutPolicy(t.Context(), role.RoleName, "p", setup[1]); err != nil {
				t.Fatal(err)
			}
		}
	}
	for key, data := range map[string]string{"in/a.csv": "a", "in/b.csv": "bb", "in/folder/": "", "in2/c.csv": "c", "secret/d.csv": "d"} {
		if _, err := s3.Put("versions-test", key, "text/csv", []byte(data), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := s3.Create("tokyo", "ap-northeast-1"); err != nil {
		t.Fatal(err)
	}
	call := func(req catalog.ComprehendS3Request) ([]catalog.ComprehendS3Object, error) {
		t.Helper()
		tx, err := state.Database().Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		out, err := LocalComprehendS3(t.Context(), tx, req)
		if err == nil {
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		return out, err
	}
	base := catalog.ComprehendS3Request{Region: "us-east-1", Role: "arn:aws:iam::000000000000:role/data", Bucket: "versions-test", Key: "in/", MaxObjects: 10, MaxBytes: 100}
	objects, err := call(base)
	if err != nil || fmt.Sprint(len(objects)) != "2" || objects[0].Key != "in/a.csv" || string(objects[1].Data) != "bb" {
		t.Fatalf("read %v %v", objects, err)
	}
	refused := func(err error) bool { var f *catalog.ComprehendS3Error; return errors.As(err, &f) }
	for name, mutate := range map[string]func(*catalog.ComprehendS3Request){
		"prefix covers an object outside the policy": func(r *catalog.ComprehendS3Request) { r.Key = "" },
		"role not trusted":                           func(r *catalog.ComprehendS3Request) { r.Role = "arn:aws:iam::000000000000:role/glue" },
		"role without s3:ListBucket":                 func(r *catalog.ComprehendS3Request) { r.Role = "arn:aws:iam::000000000000:role/nolist" },
		"role without policy":                        func(r *catalog.ComprehendS3Request) { r.Role = "arn:aws:iam::000000000000:role/bare" },
		"role missing":                               func(r *catalog.ComprehendS3Request) { r.Role = "arn:aws:iam::000000000000:role/ghost" },
		"role of another account":                    func(r *catalog.ComprehendS3Request) { r.Role = "arn:aws:iam::111111111111:role/data" },
		"bare role name":                             func(r *catalog.ComprehendS3Request) { r.Role = "data" },
		"no object under the prefix":                 func(r *catalog.ComprehendS3Request) { r.Key = "none/" },
		"too many objects":                           func(r *catalog.ComprehendS3Request) { r.MaxObjects = 1 },
		"too many bytes":                             func(r *catalog.ComprehendS3Request) { r.MaxBytes = 2 },
		"bucket missing":                             func(r *catalog.ComprehendS3Request) { r.Bucket = "ghost" },
		"bucket in another Region":                   func(r *catalog.ComprehendS3Request) { r.Region = "ap-northeast-1" },
		"write outside the policy":                   func(r *catalog.ComprehendS3Request) { r.Write, r.Key, r.Data = true, "in/new", []byte("x") },
		"write to a key over 1024 bytes": func(r *catalog.ComprehendS3Request) {
			r.Write, r.Key, r.Data = true, "out/"+strings.Repeat("k", 1021), []byte("x")
		},
		"cross-Region write": func(r *catalog.ComprehendS3Request) {
			r.Bucket, r.Write, r.Key, r.Data = "tokyo", true, "out/x", []byte("x")
		},
	} {
		req := base
		mutate(&req)
		if _, err := call(req); !refused(err) {
			t.Fatalf("%s: want a refusal, got %v", name, err)
		}
	}
	// A stored policy that cannot be evaluated refuses the access.
	if _, err := state.Database().Exec("UPDATE identity_policies SET document='{' WHERE name='data'"); err != nil {
		t.Fatal(err)
	}
	if _, err := call(base); !refused(err) {
		t.Fatalf("unevaluable policy: %v", err)
	}
	if _, err := state.Database().Exec("UPDATE identity_policies SET document=? WHERE name='data'", policy); err != nil {
		t.Fatal(err)
	}
	// "in" without a slash also covers in2/.
	req := base
	req.Key = "in"
	req.Role = "arn:aws:iam::000000000000:role/nolist"
	if _, err := call(req); !refused(err) {
		t.Fatal("listing without s3:ListBucket")
	}
	write := base
	write.Write, write.Key, write.Data = true, "out/job/output.tar.gz", []byte("archive")
	if _, err := call(write); err != nil {
		t.Fatal(err)
	}
	if obj, err := s3.Get("versions-test", "out/job/output.tar.gz", ""); err != nil || string(obj.Data) != "archive" {
		t.Fatalf("stored %v %v", obj, err)
	}
	// A rolled back transaction leaves no object.
	tx, err := state.Database().Begin()
	if err != nil {
		t.Fatal(err)
	}
	other := write
	other.Key = "out/job2/output.tar.gz"
	if _, err := LocalComprehendS3(t.Context(), tx, other); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback()
	if _, err := s3.Get("versions-test", "out/job2/output.tar.gz", ""); err == nil {
		t.Fatal("rolled back write is visible")
	}
}

// Every storage operation of a read and a write is failed once; the bridge
// must surface each failure as an error and never return a partial listing.
func TestLocalComprehendS3SurfacesEveryStorageFault(t *testing.T) {
	for _, write := range []bool{false, true} {
		db := newFaultDB(t)
		s3, err := NewS3Store(db.DB)
		if err != nil {
			t.Fatal(err)
		}
		iam, err := NewIAMRoleStore(db.DB)
		if err != nil {
			t.Fatal(err)
		}
		if err := s3.Create("corpus", "us-east-1"); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"in/a", "in/b"} {
			if _, err := s3.Put("corpus", key, "text/plain", []byte(key), "", ""); err != nil {
				t.Fatal(err)
			}
		}
		role, err := iam.Create(t.Context(), "data", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"comprehend.amazonaws.com"}}]}`, "", 3600)
		if err != nil {
			t.Fatal(err)
		}
		if err := iam.PutPolicy(t.Context(), role.RoleName, "p", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:ListBucket","s3:GetObject","s3:PutObject"],"Resource":"*"}]}`); err != nil {
			t.Fatal(err)
		}
		req := catalog.ComprehendS3Request{Region: "us-east-1", Role: "arn:aws:iam::000000000000:role/data", Bucket: "corpus", Key: "in/", MaxObjects: 10, MaxBytes: 100}
		if write {
			req.Write, req.Key, req.Data = true, "out/x", []byte("x")
		}
		run := func() ([]catalog.ComprehendS3Object, error) {
			tx, err := db.Begin()
			if err != nil {
				return nil, err
			}
			defer tx.Rollback()
			return LocalComprehendS3(t.Context(), tx, req)
		}
		db.arm(1 << 62)
		objects, err := run()
		total := db.faults.seen.Load()
		db.disarm()
		if err != nil || !write && len(objects) != 2 {
			t.Fatalf("fault-free run: %v %v", objects, err)
		}
		failed := 0
		for at := int64(1); at <= total; at++ {
			db.arm(at)
			objects, err := run()
			db.disarm()
			if err == nil {
				if !write && len(objects) != 2 {
					t.Fatalf("fault %d/%d returned a partial listing %v", at, total, objects)
				}
				continue
			}
			failed++
		}
		if failed == 0 {
			t.Fatalf("write=%v: no injected fault surfaced", write)
		}
	}
}
