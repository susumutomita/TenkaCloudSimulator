package firebasestorage

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/storage"
	"github.com/susumutomita/TenkaCloudSimulator/test/storagefault"
)

type actorKey struct{}

// caller goes away when source is canceled, before database/sql has seen it.
type caller struct {
	context.Context
	source context.Context
}

func (c caller) Err() error { return c.source.Err() }

// TestLinkFollowsItsBucket links a stored bucket, reads the link after a
// restart without the flag, and shows that unlinking keeps the object while
// deleting the bucket ends the link.
func TestLinkFollowsItsBucket(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state.db")
	subject := func(ctx context.Context) (string, bool) { s, ok := ctx.Value(actorKey{}).(string); return s, ok }
	var buckets, links http.Handler
	var db *sql.DB
	start := func(enable bool) func() {
		store := storagefault.OpenAt(t, file)
		var err error
		db = store.Database()
		buckets, err = storage.NewProjectHandler(db, storage.FactoryConfig{Environment: "local", ExtractSubject: subject,
			Projects: []storage.ProjectBinding{{Project: storage.Project{ID: "team-one", Number: "100000000001"}, OwnerSubject: "owner"}}})
		if err != nil {
			t.Fatal(err)
		}
		links, err = New(db, Config{Environment: "local", Project: "team-one", Number: "100000000001", Owner: "owner", Enable: enable, Subject: subject})
		if err != nil {
			t.Fatal(err)
		}
		return func() { _ = store.Close() }
	}
	send := func(ctx context.Context, h http.Handler, method, path, body string) (int, string) {
		w := httptest.NewRecorder()
		storagefault.Serve(db, h, w, httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body)))
		return w.Code, strings.TrimSpace(w.Body.String())
	}
	owner := context.WithValue(t.Context(), actorKey{}, "owner")
	want := func(h http.Handler, method, path, body string, code int, part string) {
		t.Helper()
		if got, text := send(owner, h, method, path, body); got != code || !strings.Contains(text, part) {
			t.Fatalf("%s %s: %d %s, want %d with %q", method, path, got, text, code, part)
		}
	}
	// The caller goes away after the last statement and before the commit.
	canceledAfter := func(statement, path string) {
		t.Helper()
		source, cancel := context.WithCancel(owner)
		conn, err := db.Conn(owner)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.Raw(func(raw any) error {
			return raw.(driver.Conn).Raw().Trace(sqlite3.TRACE_PROFILE, func(_ sqlite3.TraceEvent, s, _ any) error {
				if strings.HasPrefix(s.(*sqlite3.Stmt).SQL(), statement) {
					cancel()
				}
				return nil
			})
		})
		_ = conn.Close()
		if code, text := send(caller{owner, source}, links, "POST", path, "{}"); code != 500 || source.Err() == nil {
			t.Fatalf("a canceled request was answered with %d %s", code, text)
		}
	}
	const (
		all    = "/firebasestorage/v1beta/projects/team-one/buckets"
		one    = all + "/photos"
		linked = `{"name":"projects/100000000001/buckets/photos"}`
		object = "/storage/v1/b/photos/o/cat.txt"
	)
	closeStore := start(false)
	want(links, "POST", one+":addFirebase", "{}", 403, "--enable-firebase-storage")
	closeStore()
	closeStore = start(true)
	want(links, "POST", one+":addFirebase", "{}", 404, "NOT_FOUND")
	for _, name := range []string{"photos", "albums"} {
		want(buckets, "POST", "/storage/v1/b?project=team-one", `{"name":"`+name+`"}`, 200, name)
	}
	want(buckets, "POST", "/upload/storage/v1/b/photos/o?uploadType=media&name=cat.txt", "meow", 200, `"generation":"1"`)
	want(links, "GET", one, "", 404, "NOT_FOUND")
	if code, text := send(context.WithValue(owner, actorKey{}, "guest"), links, "POST", one+":addFirebase", "{}"); code != 403 || !strings.Contains(text, "firebasestorage.buckets.addFirebase") {
		t.Fatalf("a participant who does not own the project linked a bucket: %d %s", code, text)
	}
	canceledAfter("INSERT", one+":addFirebase")
	want(links, "GET", all, "", 200, `{"buckets":[]}`)
	want(links, "POST", one+":addFirebase", "{}", 200, linked)
	want(links, "POST", one+":addFirebase", "", 200, linked)
	want(links, "POST", all+"/albums:addFirebase", "{}", 200, "albums")
	closeStore()

	defer start(false)()
	want(links, "GET", "/firebasestorage/v1beta/projects/100000000001/buckets/photos", "", 200, linked)
	const next = "NTAvYWxidW1z" // the page size 50 and the last name "albums"
	want(links, "GET", all+"?pageSize=1", "", 200, `"nextPageToken":"MS9hbGJ1bXM"`)
	want(links, "GET", all+"?pageSize=1&pageToken=MS9hbGJ1bXM", "", 200, `{"buckets":[`+linked+`]}`)
	want(links, "GET", all+"?pageToken="+next, "", 200, `{"buckets":[`+linked+`]}`)
	want(links, "GET", all+"?pageSize=2&pageToken="+next, "", 400, "INVALID_ARGUMENT")
	want(links, "POST", one+":addFirebase", `{"location":"US"}`, 400, "INVALID_ARGUMENT")
	want(links, "GET", "/firebasestorage/v1beta/projects/team-two/buckets", "", 403, "Permission firebasestorage.buckets.list denied")
	want(links, "POST", "/firebasestorage/v1beta/projects/team-one/defaultBucket", "{}", 501, "default bucket")
	want(links, "GET", "/firebasestorage/v0/b/photos/o/cat.txt", "", 501, "Security Rules")

	canceledAfter("DELETE", one+":removeFirebase")
	want(links, "POST", one+":removeFirebase", "{}", 200, "{}")
	want(links, "POST", one+":removeFirebase", "{}", 404, "NOT_FOUND")
	want(buckets, "GET", object+"?generation=1&alt=media", "", 200, "meow")

	want(links, "POST", one+":addFirebase", "{}", 200, linked)
	want(buckets, "DELETE", object, "", 204, "")
	want(buckets, "DELETE", "/storage/v1/b/photos", "", 204, "")
	want(buckets, "POST", "/storage/v1/b?project=team-one", `{"name":"photos"}`, 200, "photos")
	want(links, "GET", one, "", 404, "NOT_FOUND")
}
