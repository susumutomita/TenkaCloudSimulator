package billingusage_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/billingusage"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestCurrentBytesAndOwnedReportGenerations(t *testing.T) {
	host, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { host.Close() })
	db := host.Database()
	s3, err := aws.NewS3Store(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for b, region := range map[string]string{"team-assets": "us-east-1", "team-exports": "eu-west-1", "team-zero": "us-east-1", "team-empty": "us-east-1"} {
		if err := s3.Create(b, region); err != nil {
			t.Fatal(err)
		}
	}
	put := func(bucket, key, data string) aws.S3Version {
		t.Helper()
		v, err := s3.Put(bucket, key, "text/plain", []byte(data), "", "")
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	put("team-assets", "input", "thirteen bytes here")
	put("team-assets", "input", "five!")
	put("team-assets", "removed", "old")
	if _, err := s3.Delete("team-assets", "removed", ""); err != nil {
		t.Fatal(err)
	}
	put("team-zero", "empty", "")
	put("team-exports", "unrelated", "123")
	put("team-exports", "manifest", "report")
	report, err := s3.Get("team-exports", "manifest", "")
	if err != nil || report.Sequence <= 0 {
		t.Fatalf("current report version: %d, %v", report.Sequence, err)
	}
	if err := s3.SetTags("team-assets", []aws.S3Tag{{Key: "owner", Value: "demo"}}); err != nil {
		t.Fatal(err)
	}
	measure := func(exclude string, want []billingusage.BucketUsage) {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		got, err := billingusage.Measure(ctx, tx, exclude)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("measurement: %+v, %v; want %+v", got, err, want)
		}
		tags, err := billingusage.BucketTags(ctx, tx, "team-assets")
		if err != nil || !reflect.DeepEqual(tags, map[string]string{"owner": "demo"}) {
			t.Fatalf("tag: %v, %v", tags, err)
		}
		if _, err := billingusage.BucketTags(ctx, tx, "missing"); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("missing bucket: %v", err)
		}
	}
	withExports := func(size int64) []billingusage.BucketUsage {
		return []billingusage.BucketUsage{{Bucket: "team-exports", Region: "eu-west-1", Bytes: size}, {Bucket: "team-assets", Region: "us-east-1", Bytes: 5}, {Bucket: "team-zero", Region: "us-east-1", Bytes: 0}}
	}
	measure("", withExports(9))
	if _, err := db.Exec("CREATE TABLE aws_cur_artifacts(bucket TEXT,key TEXT,version_seq INTEGER)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO aws_cur_artifacts VALUES(?,?,?)", "team-exports", "manifest", report.Sequence); err != nil {
		t.Fatal(err)
	}
	measure("", withExports(3))
	measure("team-exports", withExports(3)[1:])
	put("team-exports", "manifest", "new!")
	measure("", withExports(7))
	cancel, stop := context.WithCancel(ctx)
	stop()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := billingusage.Measure(cancel, tx, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled measurement: %v", err)
	}
}
