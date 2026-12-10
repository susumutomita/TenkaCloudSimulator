package aws

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestDataExchangeBridgeReadsAndWritesNativeS3InOneTransaction(t *testing.T) {
	state, s3 := s3TestState(t)
	ctx := context.Background()
	if err := s3.Create("dx-east", "us-east-1"); err != nil {
		t.Fatal(err)
	}
	if err := s3.Create("dx-west", "us-west-2"); err != nil {
		t.Fatal(err)
	}
	if _, err := s3.Put("dx-east", "obj", "text/plain", []byte("hello"), "", ""); err != nil {
		t.Fatal(err)
	}
	tx, err := state.Database().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	b := LocalDataExchangeS3
	if got, err := b.Read(ctx, tx, "us-east-1", "dx-east", "obj"); err != nil || string(got) != "hello" {
		t.Fatalf("read %q %v", got, err)
	}
	for name, call := range map[string]func() error{
		"missing key":       func() error { _, err := b.Read(ctx, tx, "us-east-1", "dx-east", "nope"); return err },
		"missing bucket":    func() error { _, err := b.Read(ctx, tx, "us-east-1", "absent", "obj"); return err },
		"other Region read": func() error { _, err := b.Read(ctx, tx, "us-east-1", "dx-west", "obj"); return err },
		"other Region put":  func() error { return b.Write(ctx, tx, "us-east-1", "dx-west", "obj", []byte("x")) },
		"missing put":       func() error { return b.Write(ctx, tx, "us-east-1", "absent", "obj", []byte("x")) },
	} {
		if err := call(); !errors.Is(err, catalog.ErrDataExchangeObjectMissing) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if err := b.Write(ctx, tx, "us-east-1", "dx-east", "out", []byte("copied")); err != nil {
		t.Fatal(err)
	}
	// Once the local S3 store is full a write is a storage-full refusal.
	full := make([]byte, core.MaxObjectBytes)
	err = nil
	for i := 0; i < core.MaxStoredBytes/core.MaxObjectBytes+1 && err == nil; i++ {
		err = b.Write(ctx, tx, "us-east-1", "dx-east", "fill"+string(rune('a'+i)), full)
	}
	if !errors.Is(err, catalog.ErrDataExchangeStorageFull) {
		t.Fatalf("full store: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := s3.Get("dx-east", "out", ""); err == nil {
		t.Fatal("a rolled back export left an object")
	}
	// A delete marker hides the object, and a version-less legacy object stays readable.
	if _, err := s3.Delete("dx-east", "obj", ""); err != nil {
		t.Fatal(err)
	}
	tx2, _ := state.Database().BeginTx(ctx, nil)
	defer tx2.Rollback()
	if _, err := b.Read(ctx, tx2, "us-east-1", "dx-east", "obj"); !errors.Is(err, catalog.ErrDataExchangeObjectMissing) {
		t.Fatalf("deleted object: %v", err)
	}
	if _, err := tx2.Exec("INSERT INTO objects(bucket,key,content_type,etag,modified,data) VALUES('dx-east','legacy','x','e','2026-01-01T00:00:00Z',?)", []byte("old")); err != nil {
		t.Fatal(err)
	}
	if got, err := b.Read(ctx, tx2, "us-east-1", "dx-east", "legacy"); err != nil || !bytes.Equal(got, []byte("old")) {
		t.Fatalf("legacy %q %v", got, err)
	}
}
