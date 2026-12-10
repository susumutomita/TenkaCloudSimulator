package aws

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// S3 Glacier storage classes are an Amazon S3 feature; Amazon Glacier vaults
// are a separate service with its own API. This test runs both on one SQLite
// database and checks that neither creates, lists or removes state of the other.
func TestS3GlacierStorageClassesAndGlacierVaultArchivesShareNoState(t *testing.T) {
	state, store := s3TestState(t)
	db := state.Database()
	var service *catalog.Service
	for _, candidate := range catalog.Services() {
		if candidate.Model == "glacier" {
			service = candidate
		}
	}
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	engine, err := catalog.New(db, catalog.Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "archivist",
		Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil },
		Now:       func() time.Time { return now }}, []*catalog.Service{service})
	if err != nil {
		t.Fatal(err)
	}
	gateway := &Gateway{Store: state, S3: store}
	vault := func(method, path string, body []byte, status int, headers ...string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("X-Simulator-Service", "glacier")
		req.Header.Set("X-Simulator-Region", "us-east-1")
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("glacier %s %s = %d %s", method, path, w.Code, w.Body.String())
		}
		return w
	}
	bucket := func(method, path, body string, status int, class string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if class != "" {
			req.Header.Set("X-Amz-Storage-Class", class)
		}
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("s3 %s %s (%s) = %d %s", method, path, class, w.Code, w.Body.String())
		}
		return w
	}
	count := func(table string) int {
		t.Helper()
		var n int
		if err := db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	inventory := func() string {
		t.Helper()
		job := vault("POST", "/-/vaults/versions-test/jobs", []byte(`{"Type":"inventory-retrieval"}`), http.StatusAccepted).Header().Get("x-amz-job-id")
		now = now.Add(time.Minute)
		return vault("GET", "/-/vaults/versions-test/jobs/"+job+"/output", nil, http.StatusOK).Body.String()
	}

	// A vault and a bucket may carry the same name without meeting.
	vault("PUT", "/-/vaults/versions-test", nil, http.StatusCreated)
	bucket("PUT", "/versions-test/report.txt", "bucket bytes", http.StatusOK, "")
	listing := bucket("GET", "/versions-test?list-type=2", "", http.StatusOK, "").Body.String()

	// S3 does not implement the Glacier storage classes: the write is refused
	// in S3 and is not redirected into the vault of the same name.
	for _, class := range []string{"GLACIER", "GLACIER_IR", "DEEP_ARCHIVE"} {
		for _, write := range [][2]string{{"PUT", "/versions-test/cold.txt"}, {"POST", "/versions-test/cold.txt?uploads"}} {
			if w := bucket(write[0], write[1], "cold bytes", http.StatusNotImplemented, class); !strings.Contains(w.Body.String(), "<Code>NotImplemented</Code>") {
				t.Fatalf("%s %s with %s: %s", write[0], write[1], class, w.Body.String())
			}
		}
	}
	if count("aws_glacier_archives") != 0 || count("aws_glacier_jobs") != 0 || count("aws_glacier_vault_writes") != 0 {
		t.Fatal("an S3 storage class request wrote Glacier vault state")
	}
	if out := inventory(); !strings.Contains(out, `"ArchiveList":[]`) {
		t.Fatalf("vault inventory after S3 requests %s", out)
	}
	if after := bucket("GET", "/versions-test?list-type=2", "", http.StatusOK, "").Body.String(); after != listing {
		t.Fatalf("refused storage classes changed the bucket: %s", after)
	}

	// A vault archive is not an S3 object: no key, version or bucket appears.
	body := []byte("vault bytes")
	sum := sha256.Sum256(body) // below 1 MiB the tree hash is the SHA-256 hash
	archive := vault("POST", "/-/vaults/versions-test/archives", body, http.StatusCreated, "x-amz-sha256-tree-hash", hex.EncodeToString(sum[:])).Header().Get("x-amz-archive-id")
	if after := bucket("GET", "/versions-test?list-type=2", "", http.StatusOK, "").Body.String(); after != listing || strings.Contains(after, archive) {
		t.Fatalf("a vault archive changed the bucket listing: %s", after)
	}
	bucket("GET", "/versions-test/"+archive, "", http.StatusNotFound, "")
	if versions, err := store.Versions("versions-test"); err != nil || len(versions) != 1 {
		t.Fatalf("bucket versions after a vault upload: %d %v", len(versions), err)
	}
	if buckets := bucket("GET", "/", "", http.StatusOK, "").Body.String(); strings.Count(buckets, "<Bucket>") != 1 {
		t.Fatalf("a vault appeared as a bucket: %s", buckets)
	}

	// Removing the S3 object leaves the vault archive in place.
	bucket("DELETE", "/versions-test/report.txt", "", http.StatusNoContent, "")
	if out := inventory(); count("aws_glacier_archives") != 1 || !strings.Contains(out, archive) {
		t.Fatalf("an S3 delete changed the vault: %s", out)
	}
}
