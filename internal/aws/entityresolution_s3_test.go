package aws

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

func TestLocalEntityResolutionObjectUsesTheWorkflowRole(t *testing.T) {
	state, s3 := s3TestState(t)
	iam, err := NewIAMRoleStore(state.Database())
	if err != nil {
		t.Fatal(err)
	}
	trust := func(service string) string {
		return `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"` + service + `"}}]}`
	}
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:ListBucket","Resource":"arn:aws:s3:::versions-test"},` +
		`{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::versions-test/in/*"},` +
		`{"Effect":"Allow","Action":"s3:PutObject","Resource":["arn:aws:s3:::versions-test/out/*","arn:aws:s3:::tokyo/out/*"]}]}`
	for name, service := range map[string]string{"er-role": "entityresolution.amazonaws.com", "glue-role": "glue.amazonaws.com", "no-policy": "entityresolution.amazonaws.com", "bad-policy": "entityresolution.amazonaws.com"} {
		role, err := iam.Create(t.Context(), name, trust(service), "", 3600)
		if err != nil {
			t.Fatal(err)
		}
		switch name {
		case "no-policy":
		case "bad-policy":
			if _, err := state.Database().Exec("INSERT INTO identity_policies(name,document) VALUES(?,?)", role.RoleName, "not json"); err != nil {
				t.Fatal(err)
			}
		default:
			if err := iam.PutPolicy(t.Context(), role.RoleName, "p", policy); err != nil {
				t.Fatal(err)
			}
		}
	}
	for key, body := range map[string]string{"in/a.csv": "id\n1\n", "in/b.csv": "id\n2\n", "in/": "", "in/0/": "", "in/folder/": "", "inside.csv": "x", "secret/c.csv": "x"} {
		if _, err := s3.Put("versions-test", key, "text/csv", []byte(body), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s3.Put("versions-test", "in/big.csv", "text/csv", bytes.Repeat([]byte("a"), 64), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := s3.Create("tokyo", "ap-northeast-1"); err != nil {
		t.Fatal(err)
	}
	call := func(req catalog.EntityResolutionObjectRequest) (catalog.EntityResolutionObjectResult, error) {
		t.Helper()
		tx, err := state.Database().Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		out, err := LocalEntityResolutionObject(t.Context(), tx, req)
		if err == nil {
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		return out, err
	}
	base := catalog.EntityResolutionObjectRequest{Region: "us-east-1", Role: "arn:aws:iam::000000000000:role/er-role", Bucket: "versions-test", Max: 1 << 10}
	refused := func(err error) bool { var f *catalog.EntityResolutionObjectError; return errors.As(err, &f) }

	// A prefix lists its objects in key order and leaves out folder markers.
	list := base
	list.Key, list.List = "in/", true
	if out, err := call(list); err != nil || !slices.Equal(out.Keys, []string{"in/a.csv", "in/b.csv", "in/big.csv"}) {
		t.Fatalf("list %v %v", out.Keys, err)
	}
	list.Key = "in/a.csv"
	if out, err := call(list); err != nil || !slices.Equal(out.Keys, []string{"in/a.csv"}) {
		t.Fatalf("exact location %v %v", out.Keys, err)
	}
	if _, err := s3.Put("versions-test", "in/a.csv/", "text/csv", nil, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := call(list); !refused(err) {
		t.Fatalf("same-named empty folder: %v", err)
	}
	list.Key = "in"
	list.Max = 1
	if out, err := call(list); err != nil || len(out.Keys) != 2 {
		t.Fatalf("a list stops one key past Max: %v %v", out.Keys, err)
	}
	read := base
	read.Key = "in/a.csv"
	if out, err := call(read); err != nil || string(out.Data) != "id\n1\n" {
		t.Fatalf("read %q %v", out.Data, err)
	}
	write := base
	write.Key, write.Write, write.Data = "out/job/success/part-00000.csv", true, []byte("a,b\n")
	if _, err := call(write); err != nil {
		t.Fatalf("write %v", err)
	}
	if obj, err := s3.Get("versions-test", "out/job/success/part-00000.csv", ""); err != nil || string(obj.Data) != "a,b\n" || obj.ContentType != "text/csv" {
		t.Fatalf("written %v %v", obj, err)
	}
	for name, mutate := range map[string]func(*catalog.EntityResolutionObjectRequest){
		"bare role name":      func(r *catalog.EntityResolutionObjectRequest) { r.Role = "er-role" },
		"bad role name":       func(r *catalog.EntityResolutionObjectRequest) { r.Role = "arn:aws:iam::000000000000:role/bad name" },
		"missing role":        func(r *catalog.EntityResolutionObjectRequest) { r.Role = "arn:aws:iam::000000000000:role/missing" },
		"role not trusted":    func(r *catalog.EntityResolutionObjectRequest) { r.Role = "arn:aws:iam::000000000000:role/glue-role" },
		"role without policy": func(r *catalog.EntityResolutionObjectRequest) { r.Role = "arn:aws:iam::000000000000:role/no-policy" },
		"broken policy":       func(r *catalog.EntityResolutionObjectRequest) { r.Role = "arn:aws:iam::000000000000:role/bad-policy" },
		"missing bucket":      func(r *catalog.EntityResolutionObjectRequest) { r.Bucket = "missing" },
		"bucket of a peer Region": func(r *catalog.EntityResolutionObjectRequest) {
			r.Bucket = "tokyo"
		},
		"read denied":    func(r *catalog.EntityResolutionObjectRequest) { r.Key = "secret/c.csv" },
		"missing object": func(r *catalog.EntityResolutionObjectRequest) { r.Key = "in/none.csv" },
		"object too big": func(r *catalog.EntityResolutionObjectRequest) { r.Key, r.Max = "in/big.csv", 8 },
		"list denied": func(r *catalog.EntityResolutionObjectRequest) {
			r.List, r.Bucket = true, "tokyo"
			r.Region = "ap-northeast-1"
		},
		"write denied": func(r *catalog.EntityResolutionObjectRequest) { r.Write, r.Key = true, "in/new.csv" },
		"invalid key": func(r *catalog.EntityResolutionObjectRequest) {
			r.Write, r.Key = true, "out/"+strings.Repeat("k", 1100)
		},
		"existing object": func(r *catalog.EntityResolutionObjectRequest) {
			r.Write, r.Key = true, "out/job/success/part-00000.csv"
		},
		"oversized output": func(r *catalog.EntityResolutionObjectRequest) {
			r.Write, r.Key, r.Data = true, "out/huge.csv", make([]byte, 9<<20)
		},
	} {
		req := base
		req.Key = "in/a.csv"
		mutate(&req)
		if _, err := call(req); !refused(err) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// The listing in a peer Region with a role allowed to list it: the role's
	// policy names only versions-test, so tokyo is refused above; versions-test
	// itself is not visible from the peer Region.
	peer := list
	peer.Region, peer.Max = "ap-northeast-1", 10
	if _, err := call(peer); !refused(err) || !strings.Contains(fmt.Sprint(err), "does not exist in ap-northeast-1") {
		t.Fatalf("peer list %v", err)
	}
}
