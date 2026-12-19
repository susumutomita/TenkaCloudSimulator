package aws

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestDataSyncBridgeResolvesTrustedRolesAndTheirPolicies(t *testing.T) {
	state, _ := s3TestState(t)
	ctx := context.Background()
	roles, err := NewIAMRoleStore(state.Database())
	if err != nil {
		t.Fatal(err)
	}
	trust := func(service string) string {
		return `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"` + service + `"}}]}`
	}
	if _, err := roles.Create(ctx, "ds-role", trust("datasync.amazonaws.com"), "", 3600); err != nil {
		t.Fatal(err)
	}
	if _, err := roles.Create(ctx, "ds-bare", trust("datasync.amazonaws.com"), "", 3600); err != nil {
		t.Fatal(err)
	}
	if _, err := roles.Create(ctx, "lambda-role", trust("lambda.amazonaws.com"), "", 3600); err != nil {
		t.Fatal(err)
	}
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:ListBucket","s3:GetObject"],"Resource":["arn:aws:s3:::src","arn:aws:s3:::src/*"]}]}`
	if err := roles.PutPolicy(ctx, "ds-role", "s3", policy); err != nil {
		t.Fatal(err)
	}
	tx, err := state.Database().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	b := LocalDataSyncS3
	allow, err := b.Role(ctx, tx, "arn:aws:iam::000000000000:role/ds-role")
	if err != nil {
		t.Fatal(err)
	}
	if !allow("s3:GetObject", "arn:aws:s3:::src/a") || !allow("s3:ListBucket", "arn:aws:s3:::src") || allow("s3:PutObject", "arn:aws:s3:::src/a") || allow("s3:GetObject", "arn:aws:s3:::dst/a") {
		t.Fatal("role policy evaluation")
	}
	bare, err := b.Role(ctx, tx, "arn:aws:iam::000000000000:role/ds-bare")
	if err != nil || bare("s3:ListBucket", "arn:aws:s3:::src") {
		t.Fatalf("a role without a policy is allowed nothing: %v", err)
	}
	for _, arn := range []string{
		"arn:aws:iam::000000000000:role/lambda-role",
		"arn:aws:iam::000000000000:role/absent",
		"arn:aws:iam::111111111111:role/ds-role",
		"arn:aws:iam::000000000000:role/bad name",
	} {
		if _, err := b.Role(ctx, tx, arn); !errors.Is(err, catalog.ErrDataSyncRoleUnusable) {
			t.Fatalf("%s: %v", arn, err)
		}
	}
	if _, err := tx.Exec("UPDATE identity_policies SET document='{' WHERE name='ds-role'"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Role(ctx, tx, "arn:aws:iam::000000000000:role/ds-role"); err == nil || errors.Is(err, catalog.ErrDataSyncRoleUnusable) {
		t.Fatalf("a damaged policy is an infrastructure fault: %v", err)
	}
}

func TestDataSyncBridgeListsReadsAndWritesNativeS3InOneTransaction(t *testing.T) {
	state, s3 := s3TestState(t)
	ctx := context.Background()
	for _, bucket := range []string{"src", "dst"} {
		if err := s3.Create(bucket, "us-east-1"); err != nil {
			t.Fatal(err)
		}
	}
	for key, data := range map[string]string{"data/a": "alpha", "data/b": "bravo", "other": "x", "data/gone": "deleted"} {
		if _, err := s3.Put("src", key, "text/plain", []byte(data), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s3.Delete("src", "data/gone", ""); err != nil {
		t.Fatal(err)
	}
	tx, err := state.Database().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	b := LocalDataSyncS3
	listed, err := b.List(ctx, tx, "src", "data/", 1)
	if err != nil || len(listed) != 2 || listed[0].Key != "data/a" || string(listed[1].Data) != "bravo" || listed[0].ContentType != "text/plain" {
		t.Fatalf("list %v %v", listed, err)
	}
	if all, _ := b.List(ctx, tx, "src", "", 10); len(all) != 3 {
		t.Fatalf("a deleted object is listed: %v", all)
	}
	if o, found, err := b.Read(ctx, tx, "src", "data/a"); err != nil || !found || string(o.Data) != "alpha" {
		t.Fatalf("read %v %v %v", o, found, err)
	}
	if _, found, err := b.Read(ctx, tx, "src", "data/gone"); err != nil || found {
		t.Fatalf("deleted read %v %v", found, err)
	}
	if err := b.Bucket(ctx, tx, "src"); err != nil {
		t.Fatalf("existing bucket: %v", err)
	}
	for name, call := range map[string]func() error{
		"bucket": func() error { return b.Bucket(ctx, tx, "absent") },
		"list":   func() error { _, err := b.List(ctx, tx, "absent", "", 1); return err },
		"read":   func() error { _, _, err := b.Read(ctx, tx, "absent", "k"); return err },
		"write":  func() error { return b.Write(ctx, tx, "absent", "k", "text/plain", "STANDARD", []byte("x")) },
	} {
		if err := call(); !errors.Is(err, catalog.ErrDataSyncBucketMissing) {
			t.Fatalf("%s on a missing bucket: %v", name, err)
		}
	}
	if err := b.Write(ctx, tx, "dst", "copy/a", "text/csv", "INTELLIGENT_TIERING", []byte("alpha")); err != nil {
		t.Fatal(err)
	}
	var class, ct string
	if err := tx.QueryRow("SELECT storage_class,content_type FROM aws_s3_versions WHERE bucket='dst' AND key='copy/a'").Scan(&class, &ct); err != nil || class != "INTELLIGENT_TIERING" || ct != "text/csv" {
		t.Fatalf("written version %s %s %v", class, ct, err)
	}
	full := make([]byte, core.MaxObjectBytes)
	err = nil
	for i := 0; i < core.MaxStoredBytes/core.MaxObjectBytes+1 && err == nil; i++ {
		err = b.Write(ctx, tx, "dst", "fill"+string(rune('a'+i)), "application/octet-stream", "STANDARD", full)
	}
	if !errors.Is(err, catalog.ErrDataSyncStorageFull) {
		t.Fatalf("full store: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := s3.Get("dst", "copy/a", ""); err == nil {
		t.Fatal("a rolled back execution left an object")
	}
}

func TestDataSyncBridgeReportsStorageFaultsAsFaultsNotRefusals(t *testing.T) {
	state, s3 := s3TestState(t)
	ctx := context.Background()
	if err := s3.Create("src", "us-east-1"); err != nil {
		t.Fatal(err)
	}
	roles, err := NewIAMRoleStore(state.Database())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := roles.Create(ctx, "ds-role", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"datasync.amazonaws.com"}}]}`, "", 3600); err != nil {
		t.Fatal(err)
	}
	refusal := func(err error) bool {
		return err == nil || errors.Is(err, catalog.ErrDataSyncRoleUnusable) || errors.Is(err, catalog.ErrDataSyncBucketMissing)
	}
	b := LocalDataSyncS3
	cancelled, cancel := context.WithCancel(ctx)
	tx, err := state.Database().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	cancel()
	if _, err := b.Role(cancelled, tx, "arn:aws:iam::000000000000:role/ds-role"); refusal(err) {
		t.Fatalf("role read fault: %v", err)
	}
	if _, err := b.List(cancelled, tx, "src", "", 1); refusal(err) {
		t.Fatalf("bucket read fault: %v", err)
	}
	for _, statement := range []string{"ALTER TABLE identity_policies RENAME TO ds_unavailable_policies", "ALTER TABLE objects RENAME TO ds_unavailable_objects"} {
		if _, err := tx.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.Role(ctx, tx, "arn:aws:iam::000000000000:role/ds-role"); refusal(err) {
		t.Fatalf("policy read fault: %v", err)
	}
	if _, err := b.List(ctx, tx, "src", "", 1); refusal(err) {
		t.Fatalf("object list fault: %v", err)
	}
}

func TestDataSyncBridgeMatchesPrefixBytesAndRefusesKeysS3Refuses(t *testing.T) {
	state, s3 := s3TestState(t)
	ctx := context.Background()
	for _, bucket := range []string{"src", "dst"} {
		if err := s3.Create(bucket, "us-east-1"); err != nil {
			t.Fatal(err)
		}
	}
	// A subdirectory may hold any space separator (\p{Zs}): "a\u00a0/" is four
	// bytes but three characters, and "a\u3000/" five bytes.
	for key, data := range map[string]string{"a\u00a0/x": "nbsp", "a\u3000/y": "ideographic", "a /z": "space", "a\u00a0": "bare"} {
		if _, err := s3.Put("src", key, "text/plain", []byte(data), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := state.Database().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	b := LocalDataSyncS3
	for prefix, want := range map[string][]string{
		"a\u00a0/": {"a\u00a0/x"}, "a\u3000/": {"a\u3000/y"}, "a /": {"a /z"},
		"a\u00a0": {"a\u00a0", "a\u00a0/x"}, "a": {"a /z", "a\u00a0", "a\u00a0/x", "a\u3000/y"},
	} {
		listed, err := b.List(ctx, tx, "src", prefix, 10)
		if err != nil {
			t.Fatal(err)
		}
		keys := make([]string, len(listed))
		for i, o := range listed {
			keys[i] = o.Key
		}
		if strings.Join(keys, "|") != strings.Join(want, "|") {
			t.Fatalf("prefix %q listed %q, want %q", prefix, keys, want)
		}
	}
	// A destination key the S3 handlers would refuse is not written.
	for _, key := range []string{strings.Repeat("k", 1025), "copy/" + strings.Repeat("\u3000", 340)} {
		if err := b.Write(ctx, tx, "dst", key, "text/plain", "STANDARD", []byte("x")); !errors.Is(err, catalog.ErrDataSyncKeyInvalid) {
			t.Fatalf("a key of %d bytes: %v", len(key), err)
		}
	}
	edge := strings.Repeat("k", 1024)
	if err := b.Write(ctx, tx, "dst", edge, "text/plain", "STANDARD", []byte("x")); err != nil {
		t.Fatalf("a key of 1024 bytes: %v", err)
	}
	var stored []string
	rows, err := tx.Query("SELECT key FROM aws_s3_versions WHERE bucket='dst'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			t.Fatal(err)
		}
		stored = append(stored, key)
	}
	if err := rows.Err(); err != nil || len(stored) != 1 || stored[0] != edge {
		t.Fatalf("stored keys %d %v", len(stored), err)
	}
}
