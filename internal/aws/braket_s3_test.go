package aws

import (
	"errors"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

func TestLocalBraketResultWritesOnlyValidKeysOfTheTaskRegion(t *testing.T) {
	state, s3 := s3TestState(t)
	if err := s3.Create("tokyo-results", "ap-northeast-1"); err != nil {
		t.Fatal(err)
	}
	call := func(req catalog.BraketResultRequest, commit bool) error {
		t.Helper()
		tx, err := state.Database().Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		err = LocalBraketResult(t.Context(), tx, req)
		if err == nil && commit {
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		return err
	}
	refused := func(err error) bool { var f *catalog.BraketResultError; return errors.As(err, &f) }
	ok := catalog.BraketResultRequest{Region: "us-east-1", Bucket: "versions-test", Key: "tasks/id/results.json", Data: []byte(`{"a":1}`)}
	if err := call(ok, true); err != nil {
		t.Fatal(err)
	}
	if obj, err := s3.Get("versions-test", "tasks/id/results.json", ""); err != nil || string(obj.Data) != `{"a":1}` || obj.ContentType != "application/json" {
		t.Fatalf("stored %+v %v", obj, err)
	}
	for name, mutate := range map[string]func(*catalog.BraketResultRequest){
		"bucket missing":           func(r *catalog.BraketResultRequest) { r.Bucket = "ghost-bucket" },
		"bucket in another Region": func(r *catalog.BraketResultRequest) { r.Bucket = "tokyo-results" },
		"invalid bucket name":      func(r *catalog.BraketResultRequest) { r.Bucket = "Bad_Bucket" },
		"key too long":             func(r *catalog.BraketResultRequest) { r.Key = strings.Repeat("k", 1025) },
		"key with control":         func(r *catalog.BraketResultRequest) { r.Key = "a\x01b" },
		"object too large":         func(r *catalog.BraketResultRequest) { r.Data = make([]byte, 8<<20+1) },
	} {
		req := ok
		req.Key = "tasks/other/results.json"
		mutate(&req)
		if err := call(req, true); !refused(err) {
			t.Fatalf("%s: want a refusal, got %v", name, err)
		}
	}
	other := ok
	other.Key = "tasks/rolled/results.json"
	if err := call(other, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s3.Get("versions-test", "tasks/rolled/results.json", ""); err == nil {
		t.Fatal("a rolled back result is visible")
	}
}

func TestLocalBraketResultSurfacesEveryStorageFault(t *testing.T) {
	db := newFaultDB(t)
	s3, err := NewS3Store(db.DB)
	if err != nil {
		t.Fatal(err)
	}
	if err := s3.Create("amazon-braket-results", "us-east-1"); err != nil {
		t.Fatal(err)
	}
	req := catalog.BraketResultRequest{Region: "us-east-1", Bucket: "amazon-braket-results", Key: "t/r.json", Data: []byte("{}")}
	run := func() error {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		return LocalBraketResult(t.Context(), tx, req)
	}
	db.arm(1 << 62)
	if err := run(); err != nil {
		t.Fatal(err)
	}
	total := db.faults.seen.Load()
	db.disarm()
	failed := 0
	for at := int64(1); at <= total; at++ {
		db.arm(at)
		err := run()
		db.disarm()
		if err != nil {
			failed++
		}
	}
	if failed == 0 {
		t.Fatal("no injected fault surfaced")
	}
}
