package aws

import (
	"context"
	"testing"
)

func TestGameLiftStreamsContentReadsTheCurrentObjectView(t *testing.T) {
	db, store := s3TestState(t)
	for bucket, region := range map[string]string{"games-east": "us-east-2", "games-west": "us-west-2"} {
		if err := store.Create(bucket, region); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []string{"demo/game.exe", "gone/game.exe"} {
		if _, err := store.Put("games-east", key, "application/octet-stream", []byte("MZ"), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	// A deleted object leaves the current view.
	if _, err := store.Delete("games-east", "gone/game.exe", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put("games-west", "demo/game.exe", "application/octet-stream", []byte("MZ"), "", ""); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	tx, err := db.Database().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, c := range []struct {
		region, bucket, key string
		bucketFound, found  bool
	}{
		{"us-east-2", "games-east", "demo/game.exe", true, true},
		{"us-east-2", "games-east", "demo/other.exe", true, false},
		{"us-east-2", "games-east", "gone/game.exe", true, false},
		{"us-east-2", "games-west", "demo/game.exe", false, false},
		{"us-east-2", "no-such-bucket", "demo/game.exe", false, false},
	} {
		bucketFound, found, err := LocalGameLiftStreamsContent(ctx, tx, c.region, c.bucket, c.key)
		if err != nil || bucketFound != c.bucketFound || found != c.found {
			t.Errorf("%s/%s in %s: bucket %v object %v err %v", c.bucket, c.key, c.region, bucketFound, found, err)
		}
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	// Storage failures are reported, never read as a missing object.
	closed, err := db.Database().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = closed.Rollback()
	if _, _, err := LocalGameLiftStreamsContent(ctx, closed, "us-east-2", "games-east", "demo/game.exe"); err == nil {
		t.Fatal("a finished transaction answered without an error")
	}
}
