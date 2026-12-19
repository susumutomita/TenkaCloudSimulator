package aws

import (
	"errors"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

func TestLocalGameLiftBuildObjectChecksTheStorageRoleAndObject(t *testing.T) {
	state, s3 := s3TestState(t)
	s3Enable(t, s3, "Enabled")
	iam, err := NewIAMRoleStore(state.Database())
	if err != nil {
		t.Fatal(err)
	}
	trust := func(service string) string {
		return `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"` + service + `"}}]}`
	}
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:GetObject","s3:GetObjectVersion"],"Resource":"arn:aws:s3:::versions-test/builds/*"}]}`
	onlyCurrent := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::versions-test/builds/*"}]}`
	roles := map[string][2]string{"gl-role": {"gamelift.amazonaws.com", policy}, "glue-role": {"glue.amazonaws.com", policy},
		"no-policy": {"gamelift.amazonaws.com", ""}, "current-only": {"gamelift.amazonaws.com", onlyCurrent}}
	for name, spec := range roles {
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
	first, err := s3.Put("versions-test", "builds/game.zip", "application/zip", []byte("PK first"), "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s3.Put("versions-test", "builds/game.zip", "application/zip", []byte("PK second"), "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s3.Put("versions-test", "other/game.zip", "application/zip", []byte("PK"), "", ""); err != nil {
		t.Fatal(err)
	}
	gone, err := s3.Put("versions-test", "builds/gone.zip", "application/zip", []byte("PK"), "", "")
	if err != nil {
		t.Fatal(err)
	}
	marker, err := s3.Delete("versions-test", "builds/gone.zip", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s3.Create("tokyo", "ap-northeast-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s3.Put("tokyo", "builds/game.zip", "application/zip", []byte("PK"), "", ""); err != nil {
		t.Fatal(err)
	}
	check := func(mutate func(*catalog.GameLiftBuildObjectRequest)) error {
		t.Helper()
		req := catalog.GameLiftBuildObjectRequest{Region: "us-east-1", Role: "arn:aws:iam::000000000000:role/gl-role", Bucket: "versions-test", Key: "builds/game.zip"}
		mutate(&req)
		tx, err := state.Database().Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		return LocalGameLiftBuildObject(t.Context(), tx, req)
	}
	if err := check(func(*catalog.GameLiftBuildObjectRequest) {}); err != nil {
		t.Fatalf("readable current object refused: %v", err)
	}
	if err := check(func(r *catalog.GameLiftBuildObjectRequest) { r.Version = first.ID }); err != nil {
		t.Fatalf("readable older version refused: %v", err)
	}
	refusals := map[string]func(*catalog.GameLiftBuildObjectRequest){
		"does not trust":        func(r *catalog.GameLiftBuildObjectRequest) { r.Role = "arn:aws:iam::000000000000:role/glue-role" },
		"has no policy":         func(r *catalog.GameLiftBuildObjectRequest) { r.Role = "arn:aws:iam::000000000000:role/no-policy" },
		"role missing does not": func(r *catalog.GameLiftBuildObjectRequest) { r.Role = "arn:aws:iam::000000000000:role/missing" },
		"not a role":            func(r *catalog.GameLiftBuildObjectRequest) { r.Role = "arn:aws:iam::111111111111:role/gl-role" },
		"s3:GetObject on":       func(r *catalog.GameLiftBuildObjectRequest) { r.Key = "other/game.zip" },
		"s3:GetObjectVersion on": func(r *catalog.GameLiftBuildObjectRequest) {
			r.Role, r.Version = "arn:aws:iam::000000000000:role/current-only", first.ID
		},
		"object missing":           func(r *catalog.GameLiftBuildObjectRequest) { r.Key = "builds/none.zip" },
		"deleted current":          func(r *catalog.GameLiftBuildObjectRequest) { r.Key = "builds/gone.zip" },
		"delete marker version":    func(r *catalog.GameLiftBuildObjectRequest) { r.Key, r.Version = "builds/gone.zip", marker.ID },
		"unknown version":          func(r *catalog.GameLiftBuildObjectRequest) { r.Version = "nope" },
		"bucket of another Region": func(r *catalog.GameLiftBuildObjectRequest) { r.Bucket = "tokyo" },
		"missing bucket":           func(r *catalog.GameLiftBuildObjectRequest) { r.Bucket = "absent" },
	}
	for name, mutate := range refusals {
		err := check(mutate)
		var refused *catalog.GameLiftBuildObjectError
		if !errors.As(err, &refused) {
			t.Fatalf("%s: want a refusal, got %v", name, err)
		}
		if strings.Contains(name, "s3:") && !strings.Contains(err.Error(), strings.Fields(name)[0]) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// The older version of the deleted object is still readable by version.
	if err := check(func(r *catalog.GameLiftBuildObjectRequest) { r.Key, r.Version = "builds/gone.zip", gone.ID }); err != nil {
		t.Fatalf("noncurrent version of a deleted object refused: %v", err)
	}
}
