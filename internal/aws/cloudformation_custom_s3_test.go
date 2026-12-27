package aws

import (
	"context"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestStackS3HistoryRequiresTheOriginalWriterAndBucket(t *testing.T) {
	c := newCustomStacks(t, ":memory:")
	record := c.create("ownership", "good", "60")
	call, err := c.g.Stacks.advance(t.Context(), record.ID, stackRun{})
	c.check(err)
	c.check(c.g.Stacks.callbacks.Start(t.Context(), call.request.Ref, time.Minute))
	ctx := context.WithValue(t.Context(), stackS3RequestKey{}, call.request)
	s3, db := c.g.S3, c.g.Store.Database()
	const bucket, key = "custom-data", "same-key"
	put := func(ctx context.Context) (S3Version, error) {
		return s3.PutContext(ctx, bucket, key, "text/plain", []byte("same bytes"), "", "")
	}

	// If the provenance row cannot be saved, the object cannot be published.
	_, err = db.Exec(`CREATE TRIGGER lost_claim BEFORE INSERT ON aws_cfn_custom_versions BEGIN SELECT RAISE(IGNORE); END`)
	c.check(err)
	if _, err = put(ctx); err == nil {
		t.Fatal("a missing claim committed a version")
	}
	history, err := s3.Versions(bucket)
	c.check(err)
	if len(history) != 0 {
		t.Fatal("the S3 write outlived the failed ownership write")
	}
	_, err = db.Exec("DROP TRIGGER lost_claim")
	c.check(err)
	owned, err := put(ctx)
	c.check(err)
	external, err := put(t.Context())
	c.check(err)
	for _, id := range []string{"", external.ID} {
		if _, err := s3.DeleteContext(ctx, bucket, key, id); core.Code(err) != "AccessDenied" {
			t.Fatal("the function could hide or remove an external write", id, err)
		}
	}
	current, err := s3.Get(bucket, key, "")
	c.check(err)
	if current.ID != external.ID {
		t.Fatal("identical bytes do not establish ownership")
	}
	_, err = s3.Delete(bucket, key, external.ID)
	c.check(err)
	marker, err := s3.DeleteContext(ctx, bucket, key, "")
	c.check(err)
	remove := func() error {
		tx, err := db.Begin()
		c.check(err)
		defer tx.Rollback()
		return removeStackBucket(tx, record.ID, bucket)
	}
	if err = remove(); core.Code(err) != "BucketNotEmpty" {
		t.Fatal("a Create marker is not a successful Delete", err)
	}

	// A suspended bucket can have an unrelated null row hidden under a
	// newer, owned version. Neither a PUT nor a delete may discard it.
	status := func(state string) {
		_, err := db.Exec("UPDATE aws_s3_config SET status=? WHERE bucket=?", state, bucket)
		c.check(err)
	}
	status("Suspended")
	_, err = put(t.Context())
	c.check(err)
	status("Enabled")
	newer, err := put(ctx)
	c.check(err)
	status("Suspended")
	if _, err = put(ctx); core.Code(err) != "AccessDenied" {
		t.Fatal("overwrote the unrelated null row", err)
	}
	if _, err = s3.DeleteContext(ctx, bucket, key, ""); core.Code(err) != "AccessDenied" {
		t.Fatal("deleted the unrelated null row", err)
	}

	// A later bucket with this name must not be adopted, even when empty.
	for _, id := range []string{owned.ID, marker.ID, newer.ID, "null"} {
		_, err = s3.Delete(bucket, key, id)
		c.check(err)
	}
	c.check(s3.DeleteBucket(bucket))
	c.check(s3.Create(bucket, record.Region))
	if _, err = put(ctx); core.Code(err) != "AccessDenied" {
		t.Fatal("a new bucket accepted an old stack's write", err)
	}
	if err = remove(); iamCode(err) != "ValidationError" {
		t.Fatal("a new bucket could be deleted", err)
	}
}
