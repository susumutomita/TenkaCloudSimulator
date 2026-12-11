package aws

import (
	"errors"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

func TestLocalPersonalizeObjectUsesTheServiceRole(t *testing.T) {
	state, s3 := s3TestState(t)
	iam, err := NewIAMRoleStore(state.Database())
	if err != nil {
		t.Fatal(err)
	}
	trust := func(service string) string {
		return `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"` + service + `"}}]}`
	}
	full := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::versions-test/in/*"},{"Effect":"Allow","Action":"s3:ListBucket","Resource":["arn:aws:s3:::versions-test","arn:aws:s3:::tokyo"]}]}`
	getOnly := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::versions-test/*"}]}`
	for name, spec := range map[string][2]string{
		"personalize-role": {"personalize.amazonaws.com", full},
		"glue-role":        {"glue.amazonaws.com", full},
		"get-only":         {"personalize.amazonaws.com", getOnly},
		"no-policy":        {"personalize.amazonaws.com", ""},
	} {
		role, err := iam.Create(t.Context(), name, trust(spec[0]), "", 3600)
		if err != nil {
			t.Fatal(err)
		}
		if spec[1] != "" {
			if err := iam.PutPolicy(t.Context(), role.RoleName, "p", spec[1]); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := s3.Put("versions-test", "in/a.csv", "text/csv", []byte("USER_ID\n1\n"), "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s3.Put("versions-test", "secret/b.csv", "text/csv", []byte("x"), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := s3.Create("tokyo", "ap-northeast-1"); err != nil {
		t.Fatal(err)
	}
	call := func(mutate func(*catalog.PersonalizeObjectRequest)) ([]byte, error) {
		t.Helper()
		req := catalog.PersonalizeObjectRequest{Region: "us-east-1", Role: "arn:aws:iam::000000000000:role/personalize-role", Bucket: "versions-test", Key: "in/a.csv", Max: 1 << 10}
		mutate(&req)
		tx, err := state.Database().Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		return LocalPersonalizeObject(t.Context(), tx, req)
	}
	if data, err := call(func(*catalog.PersonalizeObjectRequest) {}); err != nil || string(data) != "USER_ID\n1\n" {
		t.Fatalf("read %q %v", data, err)
	}
	for name, mutate := range map[string]func(*catalog.PersonalizeObjectRequest){
		"bare role name":       func(r *catalog.PersonalizeObjectRequest) { r.Role = "personalize-role" },
		"other account":        func(r *catalog.PersonalizeObjectRequest) { r.Role = "arn:aws:iam::111111111111:role/personalize-role" },
		"missing role":         func(r *catalog.PersonalizeObjectRequest) { r.Role = "arn:aws:iam::000000000000:role/none" },
		"role not trusted":     func(r *catalog.PersonalizeObjectRequest) { r.Role = "arn:aws:iam::000000000000:role/glue-role" },
		"no list permission":   func(r *catalog.PersonalizeObjectRequest) { r.Role = "arn:aws:iam::000000000000:role/get-only" },
		"no policy":            func(r *catalog.PersonalizeObjectRequest) { r.Role = "arn:aws:iam::000000000000:role/no-policy" },
		"object outside grant": func(r *catalog.PersonalizeObjectRequest) { r.Key = "secret/b.csv" },
		"missing object":       func(r *catalog.PersonalizeObjectRequest) { r.Key = "in/none.csv" },
		"missing bucket":       func(r *catalog.PersonalizeObjectRequest) { r.Bucket = "none" },
		"bucket of another Region": func(r *catalog.PersonalizeObjectRequest) {
			r.Bucket = "tokyo"
		},
		"object too large": func(r *catalog.PersonalizeObjectRequest) { r.Max = 4 },
	} {
		_, err := call(mutate)
		var refused *catalog.PersonalizeObjectError
		if !errors.As(err, &refused) || refused.Message == "" {
			t.Fatalf("%s: want a job failure, got %v", name, err)
		}
	}
}
