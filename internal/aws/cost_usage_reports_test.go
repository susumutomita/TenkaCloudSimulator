package aws

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

func TestCURNativeAssembliesAndForeignGeneration(t *testing.T) {
	db, store := s3TestState(t)
	const source = "versions-test"
	const dest = "report-outputs"
	if err := store.Create(dest, "us-east-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(source, "visible", "text/plain", []byte("seven!!"), "", ""); err != nil {
		t.Fatal(err)
	}
	policy := func(string, string) error { return nil }
	d := catalog.CURDelivery{Name: "local", Bucket: dest, Prefix: "exports", BucketRegion: "us-east-1", Compression: "ZIP", Versioning: "CREATE_NEW_REPORT", TimeUnit: "DAILY", Account: "000000000000", At: time.Date(2026, 1, 31, 23, 50, 0, 0, time.UTC), IncludeResources: true, DefinitionSeq: 1, Authorize: policy}
	run := func(d catalog.CURDelivery) error {
		ctx := context.Background()
		tx, err := db.Database().BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err = DeliverCURReport(ctx, tx, d); err != nil {
			return err
		}
		return tx.Commit()
	}
	if err := run(d); err != nil {
		t.Fatal(err)
	}
	stable := "exports/local/20260101-20260201/local-Manifest.json"
	read := func(key string) S3Version {
		t.Helper()
		v, err := store.Get(dest, key, "")
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := read(stable)
	var manifest struct{ ReportKeys []string }
	if err := json.Unmarshal(before.Data, &manifest); err != nil || len(manifest.ReportKeys) != 1 {
		t.Fatal(manifest, err)
	}
	csvFile := read(manifest.ReportKeys[0])
	z, err := zip.NewReader(bytes.NewReader(csvFile.Data), int64(len(csvFile.Data)))
	if err != nil || len(z.File) != 1 {
		t.Fatal(z, err)
	}
	reader, err := z.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(reader)
	reader.Close()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(bytes.NewReader(raw)).ReadAll()
	if err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
	if rows[1][slices.Index(rows[0], "lineItem/UsageAmount")] != "7" || rows[1][slices.Index(rows[0], "lineItem/ResourceId")] != "arn:aws:s3:::"+source {
		t.Fatal(rows)
	}
	if err = run(d); err != nil || read(stable).Sequence != before.Sequence || read(manifest.ReportKeys[0]).Sequence != csvFile.Sequence {
		t.Fatal("identical snapshot wrote a new version", err)
	}
	deny := d
	deny.Authorize = func(action, resource string) error {
		if action == "s3:PutObject" && strings.HasSuffix(resource, "Manifest.json") {
			return errors.New("denied")
		}
		return nil
	}
	if _, err = store.Put(source, "visible", "text/plain", []byte("eight!!!"), "", ""); err != nil {
		t.Fatal(err)
	}
	if err = run(deny); err == nil {
		t.Fatal("manifest write authorized without permission")
	}
	list, err := store.Versions(dest)
	if err != nil || len(list) != 3 || read(stable).Sequence != before.Sequence {
		t.Fatal(list, err)
	}
	if err = run(d); err != nil {
		t.Fatal(err)
	}
	if got := read(stable); got.Sequence == before.Sequence || bytes.Equal(got.Data, before.Data) {
		t.Fatal("new real usage not published")
	}
	if _, err = store.Put(dest, stable, "text/plain", []byte("independent"), "", ""); err != nil {
		t.Fatal(err)
	}
	if err = run(d); err == nil || string(read(stable).Data) != "independent" {
		t.Fatal("foreign object changed", err)
	}
}

func TestCURDestinationQuotaAndCurrentUsageProjection(t *testing.T) {
	db, s := s3TestState(t)
	ctx := context.Background()
	if err := s.Create("report-output", "us-east-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.Create("work-second", "us-east-1"); err != nil {
		t.Fatal(err)
	}
	for _, bucket := range []string{"work-second", "versions-test"} {
		if _, err := s.Put(bucket, "a", "text/plain", []byte("123"), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	d := catalog.CURDelivery{Name: "test", Bucket: "report-output", Prefix: "p", BucketRegion: "us-east-1", Compression: "GZIP", Versioning: "OVERWRITE_REPORT", TimeUnit: "MONTHLY", At: time.Now().UTC(), DefinitionSeq: 1, Account: "000000000000", Authorize: func(string, string) error { return nil }}
	tx, err := db.Database().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, curArtifactsSchema); err != nil {
		t.Fatal(err)
	}
	usage, err := curUsageRows(ctx, tx, d)
	if err != nil || len(usage) != 1 || usage[0].size != 6 {
		t.Fatal(usage, err)
	}
	files, err := curArtifacts(d, usage)
	if err != nil || len(files) != 2 || !strings.HasSuffix(files[0].key, ".csv.gz") {
		t.Fatal(files, err)
	}
	if _, err = tx.Exec("CREATE TEMP TRIGGER refuse_cur_manifest BEFORE INSERT ON aws_s3_versions WHEN NEW.content_type='application/json' BEGIN SELECT RAISE(IGNORE); END"); err != nil {
		t.Fatal(err)
	}
	if err = DeliverCURReport(ctx, tx, d); err == nil {
		t.Fatal("ignored native manifest write acknowledged")
	}
	tx.Rollback()
	var count int
	if err = db.Database().QueryRow("SELECT count(*) FROM objects WHERE bucket=?", d.Bucket).Scan(&count); err != nil || count != 0 {
		t.Fatal("partial delivery", count, err)
	}
	tx, err = db.Database().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	d.BucketRegion = "ap-northeast-1"
	if err = DeliverCURReport(ctx, tx, d); err == nil || errors.Is(err, sql.ErrNoRows) {
		t.Fatal("region mismatch", err)
	}
}
