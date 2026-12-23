package aws

import (
	"context"
	"strings"
	"testing"
)

func TestLocalAuroraSecretReadsTheCurrentValueByFullARN(t *testing.T) {
	db, s := secretTestStore(t)
	ctx := context.Background()
	allow := func(string, string) error { return nil }
	value := `{"username":"admin","password":"` + strings.Repeat("z", 10) + `"}`
	created, err := s.Create(ctx, "us-east-1", "app-db", "", "00000000-0000-0000-0000-000000000001", newSecretMaterial(value), allow)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(ctx, "us-east-1", created.ARN, "00000000-0000-0000-0000-000000000002", newSecretMaterial(`{"username":"next","password":"p"}`), allow); err != nil {
		t.Fatal(err)
	}
	read := func(region, arn string) (string, bool) {
		t.Helper()
		tx, err := db.Database().Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		got, found, err := LocalAuroraSecret(ctx, tx, region, arn)
		if err != nil {
			t.Fatal(err)
		}
		return got, found
	}
	if got, found := read("us-east-1", created.ARN); !found || got != `{"username":"next","password":"p"}` {
		t.Fatalf("current value %q %v", got, found)
	}
	for _, c := range []struct{ region, arn string }{
		{"us-east-1", "app-db"},                               // a name is not resolved
		{"us-east-1", created.ARN[:len(created.ARN)-1] + "0"}, // another suffix: a real one has no 0
		{"ap-northeast-1", created.ARN},                       // another Region
		{"moon-1", created.ARN},
	} {
		if _, found := read(c.region, c.arn); found {
			t.Fatalf("%s %s resolved", c.region, c.arn)
		}
	}
}
