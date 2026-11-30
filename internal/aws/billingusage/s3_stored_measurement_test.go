package billingusage_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/billingusage"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func newBillingS3Store(t *testing.T) (*core.Store, *aws.S3Store) {
	t.Helper()
	store, err := core.New(t.TempDir() + "/state.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	s3, err := aws.NewS3Store(store.Database())
	if err != nil {
		t.Fatal(err)
	}
	return store, s3
}

func TestMeasurementRestoresOwnershipOfExposedCURVersion(t *testing.T) {
	store, s3 := newBillingS3Store(t)
	db := store.Database()
	const source = "legacy-input"
	const dest = "cur-archive"
	const region = "us-east-1"
	for _, name := range []string{source, dest} {
		if err := s3.Create(name, region); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("UPDATE aws_s3_config SET status='Enabled' WHERE bucket=?", dest); err != nil {
		t.Fatal(err)
	}
	// The older store wrote the current-object table before S3 version history existed.
	if _, err := store.Put(source, "legacy", "text/plain", []byte("seven!!"), "", ""); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	delivery := catalog.CURDelivery{
		Name: "billing", Bucket: dest, Prefix: "local", BucketRegion: region,
		Compression: "GZIP", Versioning: "OVERWRITE_REPORT", TimeUnit: "MONTHLY",
		At:      time.Date(2026, 1, 3, 5, 0, 0, 0, time.UTC),
		Account: "000000000000", DefinitionSeq: 1, Authorize: func(string, string) error { return nil },
	}
	if err := aws.DeliverCURReport(t.Context(), tx, delivery); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	const key = "local/billing/20260101-20260201/billing-Manifest.json"
	report, err := s3.Get(dest, key, "")
	if err != nil || report.ID == "null" || report.Sequence <= 0 {
		t.Fatalf("expected a versioned delivered manifest: %v, %v", report.ID, err)
	}
	legacy := billingusage.BucketUsage{Bucket: source, Region: region, Bytes: 7}
	foreign := billingusage.BucketUsage{Bucket: dest, Region: region, Bytes: 3}
	check := func(want ...billingusage.BucketUsage) {
		t.Helper()
		read, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer read.Rollback()
		got, err := billingusage.Measure(t.Context(), read, "")
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("usage = %+v, %v, want %+v", got, err, want)
		}
	}
	check(legacy)
	overwrite, err := s3.Put(dest, key, "text/plain", []byte("new"), "", "")
	if err != nil {
		t.Fatal(err)
	}
	check(foreign, legacy)
	marker, err := s3.Delete(dest, key, "")
	if err != nil || !marker.Marker {
		t.Fatalf("expected native delete marker: %v, %v", marker.Marker, err)
	}
	check(legacy)
	if _, err := s3.Delete(dest, key, marker.ID); err != nil {
		t.Fatal(err)
	}
	check(foreign, legacy)
	if _, err := s3.Delete(dest, key, overwrite.ID); err != nil {
		t.Fatal(err)
	}
	current, err := s3.Get(dest, key, "")
	if err != nil || current.ID != report.ID || current.Sequence != report.Sequence {
		t.Fatalf("expected original delivered generation %d, got %d, %v", report.Sequence, current.Sequence, err)
	}
	check(legacy)

	// Without an intact receipt schema the ownership of a visible object is unknown.
	tx, err = db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("ALTER TABLE aws_cur_artifacts RENAME COLUMN version_seq TO old_seq"); err != nil {
		t.Fatal(err)
	}
	if got, err := billingusage.Measure(t.Context(), tx, ""); err == nil || got != nil {
		t.Fatalf("unreadable report receipts returned usage %+v, %v", got, err)
	}
}

func TestBucketTagsRejectsInvalidPersistedDocuments(t *testing.T) {
	store, s3 := newBillingS3Store(t)
	const bucket = "tagged-input"
	if err := s3.Create(bucket, "us-east-1"); err != nil {
		t.Fatal(err)
	}
	db := store.Database()
	read := func(want map[string]string) {
		t.Helper()
		tx, err := db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		got, err := billingusage.BucketTags(t.Context(), tx, bucket)
		if err != nil || got == nil || !maps.Equal(got, want) {
			t.Fatalf("tag read = %v, %v, want %v", got, err, want)
		}
	}
	read(map[string]string{})
	var tags []aws.S3Tag
	want := make(map[string]string)
	for i := range 50 {
		key := fmt.Sprintf("tag-%02d", i)
		tags = append(tags, aws.S3Tag{Key: key, Value: ""})
		want[key] = ""
	}
	if err := s3.SetTags(bucket, tags); err != nil {
		t.Fatal(err)
	}
	read(want)
	excess, err := json.Marshal(append(tags, aws.S3Tag{Key: "extra", Value: "extra"}))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, document string }{
		{"malformed JSON", "["}, {"null set", "null"}, {"stored empty set", "[]"}, {"too many tags", string(excess)},
		{"duplicate key", `[{"Key":"team","Value":"a"},{"Key":"team","Value":"b"}]`},
		{"reserved key", `[{"Key":"AWS:system","Value":"x"}]`},
		{"invalid character", `[{"Key":"team","Value":"|"}]`},
		{"overlong key", fmt.Sprintf(`[{"Key":%q,"Value":""}]`, strings.Repeat("k", 129))},
		{"overlong value", fmt.Sprintf(`[{"Key":"team","Value":%q}]`, strings.Repeat("v", 257))},
		{"missing key after valid tag", `[{"Key":"team","Value":"a"},{"Value":"b"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.Exec("UPDATE aws_s3_tags SET document=? WHERE bucket=?", tc.document, bucket); err != nil {
				t.Fatal(err)
			}
			if got, err := billingusage.BucketTags(t.Context(), tx, bucket); err == nil || got != nil {
				t.Fatalf("invalid stored tags returned %v, %v", got, err)
			}
		})
	}
	read(want)
}
