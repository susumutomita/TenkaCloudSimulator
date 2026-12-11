package aws

import (
	"context"
	"errors"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

func TestForecastBridgeResolvesTrustedRolesAndReadsBoundedObjects(t *testing.T) {
	state, s3 := s3TestState(t)
	ctx := context.Background()
	roles, err := NewIAMRoleStore(state.Database())
	if err != nil {
		t.Fatal(err)
	}
	trust := func(service string) string {
		return `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"` + service + `"}}]}`
	}
	for name, service := range map[string]string{"fc-role": "forecast.amazonaws.com", "fc-bare": "forecast.amazonaws.com", "ds-role": "datasync.amazonaws.com"} {
		if _, err := roles.Create(ctx, name, trust(service), "", 3600); err != nil {
			t.Fatal(err)
		}
	}
	if err := roles.PutPolicy(ctx, "fc-role", "s3", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::data/*"}]}`); err != nil {
		t.Fatal(err)
	}
	if err := s3.Create("data", "us-east-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s3.Put("data", "sales.csv", "text/csv", []byte("a,1\n"), "", ""); err != nil {
		t.Fatal(err)
	}
	tx, err := state.Database().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	b := LocalForecastS3
	allow, err := b.Role(ctx, tx, "arn:aws:iam::000000000000:role/fc-role")
	if err != nil || !allow("s3:GetObject", "arn:aws:s3:::data/sales.csv") || allow("s3:GetObject", "arn:aws:s3:::other/x") {
		t.Fatalf("role policy evaluation: %v", err)
	}
	if bare, err := b.Role(ctx, tx, "arn:aws:iam::000000000000:role/fc-bare"); err != nil || bare("s3:GetObject", "arn:aws:s3:::data/sales.csv") {
		t.Fatalf("a role without a policy is allowed nothing: %v", err)
	}
	for _, arn := range []string{"arn:aws:iam::000000000000:role/ds-role", "arn:aws:iam::000000000000:role/absent", "arn:aws:iam::111111111111:role/fc-role", "arn:aws:iam::000000000000:role/bad name"} {
		if _, err := b.Role(ctx, tx, arn); !errors.Is(err, catalog.ErrForecastRoleUnusable) {
			t.Fatalf("%s: %v", arn, err)
		}
	}
	if data, found, err := b.Read(ctx, tx, "data", "sales.csv", 1<<20); err != nil || !found || string(data) != "a,1\n" {
		t.Fatalf("read %q %v %v", data, found, err)
	}
	for _, c := range []struct {
		bucket, key string
		max         int
	}{{"data", "none.csv", 1 << 20}, {"none", "sales.csv", 1 << 20}, {"data", "sales.csv", 3}} {
		if _, found, err := b.Read(ctx, tx, c.bucket, c.key, c.max); err != nil || found {
			t.Fatalf("%v: found %v %v", c, found, err)
		}
	}
	if _, err := tx.Exec("UPDATE identity_policies SET document='{' WHERE name='fc-role'"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Role(ctx, tx, "arn:aws:iam::000000000000:role/fc-role"); err == nil || errors.Is(err, catalog.ErrForecastRoleUnusable) {
		t.Fatalf("a damaged policy is an infrastructure fault: %v", err)
	}
}
