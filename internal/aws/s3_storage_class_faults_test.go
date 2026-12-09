package aws

import (
	"context"
	"encoding/xml"
	"errors"
	"reflect"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func s3FailureCode(err error) string {
	var f *core.Error
	if errors.As(err, &f) {
		return f.Code
	}
	return ""
}

// A saved class outside the supported set is drift, not a value to serve or
// inherit: reads and omitted-class writes fail closed and keep the saved bytes.
func TestS3SavedStorageClassDriftFailsClosed(t *testing.T) {
	db, store := s3TestState(t)
	g := &Gateway{Store: db, S3: store}
	c := s3ClassWire{t, g}
	const bucket = "versions-test"
	c.setDefault(bucket, "INTELLIGENT_TIERING")
	c.ok("PUT", "/"+bucket+"/kept", "kept bytes", nil)
	listing := c.ok("GET", "/"+bucket+"?list-type=2", "", nil).Body.String()

	s3SQL(t, db, `PRAGMA ignore_check_constraints=ON; UPDATE aws_s3_config SET default_storage_class='GLACIER'; PRAGMA ignore_check_constraints=OFF`)
	s3Wire(t, g, "GET", "/"+bucket+"?default-storage-class", "", 500)
	// An omitted-class write would inherit the drifted default, so it is refused.
	s3Wire(t, g, "PUT", "/"+bucket+"/kept", "replacement", 500)
	if _, err := store.CreateUploadClass(t.Context(), bucket, "staged", "text/plain", ""); s3FailureCode(err) != "InternalError" {
		t.Fatalf("upload under a drifted default = %v", err)
	}
	// An explicit supported class does not depend on the default.
	c.ok("PUT", "/"+bucket+"/explicit", "explicit", s3ClassHeader("STANDARD"))
	c.ok("DELETE", "/"+bucket+"/explicit", "", nil)
	s3SQL(t, db, `UPDATE aws_s3_config SET default_storage_class='INTELLIGENT_TIERING'`)
	if got := c.ok("GET", "/"+bucket+"/kept", "", nil).Body.String(); got != "kept bytes" {
		t.Fatalf("refused write changed the object: %q", got)
	}

	for _, drift := range []string{
		`PRAGMA ignore_check_constraints=ON; UPDATE aws_s3_versions SET storage_class='GLACIER' WHERE key='kept'; PRAGMA ignore_check_constraints=OFF`,
		`UPDATE objects SET modified='not a timestamp' WHERE key='kept'`,
		`UPDATE buckets SET created='not a timestamp' WHERE name='` + bucket + `'`,
	} {
		t.Run(drift, func(t *testing.T) {
			image := s3Image(t, db)
			s3SQL(t, db, drift)
			s3Wire(t, g, "GET", "/"+bucket+"?list-type=2", "", 500)
			if _, _, err := store.CurrentObjectsContext(t.Context(), bucket); err == nil {
				t.Fatal("a drifted current-object view was served")
			}
			s3Restore(t, db, image)
			if got := c.ok("GET", "/"+bucket+"?list-type=2", "", nil).Body.String(); got != listing {
				t.Fatalf("listing after restore:\n%s\nwant\n%s", got, listing)
			}
		})
	}
}

// s3Image keeps the class, timestamp and bucket fields the drift cases change.
func s3Image(t *testing.T, db *core.Store) [3]string {
	t.Helper()
	var image [3]string
	if err := db.Database().QueryRow(`SELECT (SELECT storage_class FROM aws_s3_versions WHERE key='kept'),
 (SELECT modified FROM objects WHERE key='kept'),(SELECT created FROM buckets WHERE name='versions-test')`).Scan(&image[0], &image[1], &image[2]); err != nil {
		t.Fatal(err)
	}
	return image
}

func s3Restore(t *testing.T, db *core.Store, image [3]string) {
	t.Helper()
	for i, restore := range []string{
		`UPDATE aws_s3_versions SET storage_class=? WHERE key='kept'`,
		`UPDATE objects SET modified=? WHERE key='kept'`,
		`UPDATE buckets SET created=? WHERE name='versions-test'`,
	} {
		if _, err := db.Database().Exec(restore, image[i]); err != nil {
			t.Fatal(err)
		}
	}
}

// The store API repeats the wire validation for callers that skip the header
// parser, and its current-object view reports a missing or unreadable bucket.
func TestS3StoreRefusesUnsupportedClassAndUnreadableCurrentView(t *testing.T) {
	db, store := s3TestState(t)
	for _, class := range []string{"GLACIER", "standard"} {
		if _, err := store.PutClassContext(t.Context(), "versions-test", "k", "text/plain", []byte("x"), "", "", class); s3FailureCode(err) != "InvalidStorageClass" {
			t.Fatalf("PutClassContext(%s) = %v", class, err)
		}
		if _, err := store.CreateUploadClass(t.Context(), "versions-test", "k", "text/plain", class); s3FailureCode(err) != "InvalidStorageClass" {
			t.Fatalf("CreateUploadClass(%s) = %v", class, err)
		}
	}
	if b, err := db.BucketContext(t.Context(), "versions-test"); err != nil || len(b.Objects) != 0 {
		t.Fatalf("refused class writes saved objects: %+v %v", b.Objects, err)
	}
	if _, _, err := store.CurrentObjectsContext(t.Context(), "missing-bucket"); s3FailureCode(err) != "NoSuchBucket" {
		t.Fatalf("missing bucket = %v", err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := store.CurrentObjectsContext(canceled, "versions-test"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled read = %v", err)
	}
	// Without the version history the class of the current objects is unknown.
	s3SQL(t, db, `DROP TABLE aws_s3_versions`)
	if _, _, err := store.CurrentObjectsContext(t.Context(), "versions-test"); err == nil {
		t.Fatal("current objects were listed without their classes")
	}
}

// A gateway composed without the version store has only STANDARD objects; its
// listing reports that class from the shared current-object view.
func TestS3ListingWithoutVersionStoreReportsStandard(t *testing.T) {
	db, err := core.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err = db.Create("plain-bucket", "us-east-1"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Put("plain-bucket", "a", "text/plain", []byte("one"), "", ""); err != nil {
		t.Fatal(err)
	}
	c := s3ClassWire{t, &Gateway{Store: db}}
	var listing struct {
		Contents []struct{ Key, StorageClass string }
	}
	if err = xml.Unmarshal(c.ok("GET", "/plain-bucket?list-type=2", "", nil).Body.Bytes(), &listing); err != nil {
		t.Fatal(err)
	}
	if want := []struct{ Key, StorageClass string }{{"a", "STANDARD"}}; !reflect.DeepEqual(listing.Contents, want) {
		t.Fatalf("listing = %+v", listing.Contents)
	}
	c.refused("GET", "/missing-bucket?list-type=2", "", nil, 404, "NoSuchBucket")
}

// A bucket saved before bucket configuration existed has no configuration row.
// Its default is STANDARD, the only class that existed when it was written.
func TestS3BucketWithoutConfigurationRowDefaultsToStandard(t *testing.T) {
	db, store := s3TestState(t)
	if err := db.Create("legacy-bucket", "us-east-1"); err != nil {
		t.Fatal(err)
	}
	c := s3ClassWire{t, &Gateway{Store: db, S3: store}}
	if got := c.defaultClass("legacy-bucket"); got != "STANDARD" {
		t.Fatalf("legacy bucket default = %s", got)
	}
	c.ok("PUT", "/legacy-bucket/object", "inherits", nil)
	if got := c.objectClass("legacy-bucket", "object"); got != "STANDARD" {
		t.Fatalf("legacy bucket object class = %s", got)
	}
}
