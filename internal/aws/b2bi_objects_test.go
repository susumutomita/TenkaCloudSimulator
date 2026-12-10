package aws

import (
	"context"
	"errors"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

func TestB2BIObjectsWriteThroughNativeS3(t *testing.T) {
	db, store := s3TestState(t)
	if err := store.Create("b2bi-out", "us-east-1"); err != nil {
		t.Fatal(err)
	}
	if err := store.Create("b2bi-west", "us-west-2"); err != nil {
		t.Fatal(err)
	}
	hooks := LocalB2BIObjects()
	ctx := context.Background()
	write := func(region, bucket string, data []byte) error {
		tx, err := db.Database().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := hooks.Write(ctx, tx, region, bucket, "out/a.json", data); err != nil {
			return err
		}
		return tx.Commit()
	}
	if err := write("us-east-1", "b2bi-out", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	v, err := store.Get("b2bi-out", "out/a.json", "")
	if err != nil || string(v.Data) != "{}" || v.ContentType != "application/json" {
		t.Fatalf("%+v %v", v, err)
	}
	var refused *catalog.ObjectRefusal
	for name, err := range map[string]error{
		"missing bucket": write("us-east-1", "nope-bucket", nil),
		"other Region":   write("us-east-1", "b2bi-west", nil),
	} {
		if !errors.As(err, &refused) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := store.Get("b2bi-west", "out/a.json", ""); err == nil {
		t.Fatal("a refused write stored an object")
	}
	// Reading goes through the same current-object view S3 serves.
	tx, _ := db.Database().BeginTx(ctx, nil)
	defer tx.Rollback()
	data, err := hooks.Read(ctx, tx, "us-east-1", "b2bi-out", "out/a.json", 10)
	if err != nil || string(data) != "{}" {
		t.Fatalf("%q %v", data, err)
	}
}

// StartTransformerJob calls the Bucket hook before it parses the input: it
// accepts an output bucket in the job's Region and refuses one that is
// missing or lives in another Region.
func TestB2BIObjectsBucketHookRefusesAMissingOrOtherRegionBucket(t *testing.T) {
	db, store := s3TestState(t)
	if err := store.Create("b2bi-out", "us-east-1"); err != nil {
		t.Fatal(err)
	}
	if err := store.Create("b2bi-west", "us-west-2"); err != nil {
		t.Fatal(err)
	}
	hooks := LocalB2BIObjects()
	ctx := context.Background()
	check := func(region, bucket string) error {
		tx, err := db.Database().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		return hooks.Bucket(ctx, tx, region, bucket)
	}
	for _, home := range [][2]string{{"us-east-1", "b2bi-out"}, {"us-west-2", "b2bi-west"}} {
		if err := check(home[0], home[1]); err != nil {
			t.Fatalf("%s in %s: %v", home[1], home[0], err)
		}
	}
	for name, err := range map[string]error{
		"missing bucket":         check("us-east-1", "nope-bucket"),
		"bucket in us-west-2":    check("us-east-1", "b2bi-west"),
		"bucket in us-east-1":    check("us-west-2", "b2bi-out"),
		"missing in this Region": check("us-west-2", "nope-bucket"),
	} {
		var refused *catalog.ObjectRefusal
		if !errors.As(err, &refused) || refused.Message != "The output bucket must exist in this Region." {
			t.Errorf("%s: %v", name, err)
		}
	}
}
