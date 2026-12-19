package aws

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

func TestMacieObjectsReadTheCurrentNativeS3ObjectsOfOneRegion(t *testing.T) {
	db, store := s3TestState(t)
	if err := store.Create("macie-west", "us-west-2"); err != nil {
		t.Fatal(err)
	}
	if err := store.Create("macie-empty", "us-east-1"); err != nil {
		t.Fatal(err)
	}
	s3Enable(t, store, "Enabled")
	put := func(bucket, key, data string) S3Version {
		t.Helper()
		v, err := store.Put(bucket, key, "text/plain", []byte(data), "", "")
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	put("versions-test", "b/old.txt", "first version")
	current := put("versions-test", "b/old.txt", "second")
	put("versions-test", "a.txt", "alpha")
	put("versions-test", "gone.txt", "deleted")
	if _, err := store.Delete("versions-test", "gone.txt", ""); err != nil {
		t.Fatal(err)
	}
	put("macie-west", "west.txt", "west")

	source := LocalMacieObjects()
	ctx := context.Background()
	tx, err := db.Database().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	buckets, err := source.Buckets(ctx, tx, "us-east-1")
	if err != nil || len(buckets) != 2 || buckets[0].Name != "macie-empty" || buckets[1].Name != "versions-test" || time.Since(buckets[1].Created) > time.Hour || buckets[1].Created.IsZero() {
		t.Fatalf("buckets %+v %v", buckets, err)
	}
	if west, err := source.Buckets(ctx, tx, "us-west-2"); err != nil || len(west) != 1 || west[0].Name != "macie-west" {
		t.Fatalf("west %+v %v", west, err)
	}
	if none, err := source.Buckets(ctx, tx, "eu-west-1"); err != nil || len(none) != 0 {
		t.Fatalf("eu %+v %v", none, err)
	}

	objects, err := source.Objects(ctx, tx, "us-east-1", "versions-test")
	if err != nil || len(objects) != 2 {
		t.Fatalf("objects %+v %v", objects, err)
	}
	// The delete marker hides gone.txt, and the overwritten key lists its latest version only.
	if got := fmt.Sprint(objects[0].Key, objects[0].Size, objects[1].Key, objects[1].Size); got != "a.txt5b/old.txt6" {
		t.Fatalf("objects %s", got)
	}
	if objects[1].ETag != current.ETag || !objects[1].Modified.Equal(current.Modified) {
		t.Fatalf("object %+v, version %+v", objects[1], current)
	}
	if empty, err := source.Objects(ctx, tx, "us-east-1", "macie-empty"); err != nil || len(empty) != 0 {
		t.Fatalf("empty bucket %+v %v", empty, err)
	}
	for name, call := range map[string][2]string{"bucket of another Region": {"us-east-1", "macie-west"}, "missing bucket": {"us-east-1", "absent"}, "own bucket from another Region": {"us-west-2", "versions-test"}} {
		if _, err := source.Objects(ctx, tx, call[0], call[1]); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("%s: %v", name, err)
		}
	}

	data, err := source.Read(ctx, tx, "us-east-1", "versions-test", "b/old.txt", 6)
	if err != nil || string(data) != "second" {
		t.Fatalf("read %q %v", data, err)
	}
	for name, call := range map[string][3]any{"over the size bound": {"us-east-1", "b/old.txt", 5}, "another Region": {"us-west-2", "b/old.txt", 100}, "deleted object": {"us-east-1", "gone.txt", 100}} {
		if _, err := source.Read(ctx, tx, call[0].(string), "versions-test", call[1].(string), call[2].(int)); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("%s: %v", name, err)
		}
	}
	var _ catalog.MacieObjects = source
}

func TestMacieObjectsReportDamagedTimesInsteadOfInventingThem(t *testing.T) {
	db, store := s3TestState(t)
	if _, err := store.Put("versions-test", "a.txt", "text/plain", []byte("a"), "", ""); err != nil {
		t.Fatal(err)
	}
	source := LocalMacieObjects()
	ctx := context.Background()
	list := func() (error, error) {
		tx, err := db.Database().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		_, bucketErr := source.Buckets(ctx, tx, "us-east-1")
		_, objectErr := source.Objects(ctx, tx, "us-east-1", "versions-test")
		return bucketErr, objectErr
	}
	if b, o := list(); b != nil || o != nil {
		t.Fatal(b, o)
	}
	if _, err := db.Database().Exec("UPDATE objects SET modified='yesterday'"); err != nil {
		t.Fatal(err)
	}
	if b, o := list(); b != nil || o == nil {
		t.Fatalf("damaged object time: %v %v", b, o)
	}
	if _, err := db.Database().Exec("UPDATE buckets SET created='long ago'"); err != nil {
		t.Fatal(err)
	}
	if b, _ := list(); b == nil {
		t.Fatal("damaged bucket time was accepted")
	}
}

func TestMacieObjectsReportStorageFailures(t *testing.T) {
	db, store := s3TestState(t)
	if _, err := store.Put("versions-test", "a.txt", "text/plain", []byte("a"), "", ""); err != nil {
		t.Fatal(err)
	}
	source := LocalMacieObjects()
	tx, err := db.Database().BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := source.Buckets(cancelled, tx, "us-east-1"); err == nil {
		t.Fatal("a failed bucket query returned buckets")
	}
	if _, err := source.Objects(cancelled, tx, "us-east-1", "versions-test"); err == nil || errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("a failed object query reads as a missing bucket: %v", err)
	}
}
