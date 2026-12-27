package rosa

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

const sample = `{"name":"lab","region":{"id":"us-east-1"},"product":{"id":"rosa"},"aws":{"account_id":"000000000000","sts":{"role_arn":"arn:aws:iam::000000000000:role/local"}}}`

func TestClusterAdmissionAndRollback(t *testing.T) {
	s, err := core.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	db := s.Database()
	p, err := New(db, "learner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = New(db, "another"); err == nil {
		t.Fatal("changing owner must not transfer the store")
	}
	owner := provider.WithActor(t.Context(), provider.Actor{CredentialIdentity: "learner", ExerciseIdentity: "learner", CredentialRole: provider.CredentialParticipant})
	send := func(ctx context.Context, method, path, body string) (int, string) {
		r := httptest.NewRequestWithContext(ctx, method, Path+path, strings.NewReader(body))
		r.Header.Set("X-Simulator-Principal", "learner")
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	check := func(status int, method, path, body string) string {
		t.Helper()
		got, data := send(owner, method, path, body)
		if status != got {
			t.Fatalf("%s %s: wanted %d got %d %s", method, path, status, got, data)
		}
		return data
	}
	if code, _ := send(t.Context(), "GET", "", ""); code != 403 {
		t.Fatal("header granted access")
	}
	for _, bad := range []string{
		sample + sample, sample + " trailing", "null", "[]", strings.Replace(sample, `"name"`, `"Name"`, 1),
		strings.Replace(sample, `"id":"rosa"`, `"id":"rosa","id":"rosa"`, 1),
		strings.Replace(sample, `"aws":`, `"state":"ready","aws":`, 1),
		strings.Replace(sample, `"region":`, `"multi_az":null,"region":`, 1),
		strings.Replace(sample, "us-east-1", "unknown", 1),
		strings.Replace(sample, "000000000000", "111111111111", 1),
		strings.Replace(sample, `"sts":`, `"unexpected":"unsupported","sts":`, 1),
	} {
		check(400, "POST", "", bad)
	}
	check(413, "POST", "", strings.Repeat(" ", maxBody+1))
	check(400, "POST", "?dryRun=true&dry_run=false", sample)
	for _, q := range []string{"?size=0", "?page=1&page=1", "?size=101", "?search=x", "?page=bad%FF", "?x=%"} {
		check(400, "GET", q, "")
	}
	check(400, "GET", "", "{}")
	check(400, "GET", "/bad", "")
	check(501, "POST", "/nested/action", sample)
	cancelled, cancel := context.WithCancel(owner)
	cancel()
	if code, _ := send(cancelled, "POST", "", sample); code < 400 {
		t.Fatal("canceled create succeeded")
	}
	var page struct{ Total int }
	if err = json.Unmarshal([]byte(check(200, "GET", "", "")), &page); err != nil || page.Total != 0 {
		t.Fatalf("expected empty list after cancellation, got %+v, %v", page, err)
	}
	if _, err = db.Exec("CREATE TRIGGER rosa_abort AFTER INSERT ON rosa_clusters BEGIN SELECT RAISE(ABORT,'test failure'); END;"); err != nil {
		t.Fatal(err)
	}
	check(500, "POST", "", sample)
	if _, err = db.Exec("DROP TRIGGER rosa_abort"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var created []string
	var mu sync.Mutex
	for range 8 {
		wg.Go(func() {
			code, out := send(owner, "POST", "", sample)
			if code == 201 {
				mu.Lock()
				created = append(created, out)
				mu.Unlock()
			} else if code != 409 {
				t.Errorf("concurrent creation returned %d", code)
			}
		})
	}
	wg.Wait()
	if len(created) != 1 {
		t.Fatalf("created %d copies", len(created))
	}
	var first struct{ ID string }
	if err = json.Unmarshal([]byte(created[0]), &first); err != nil {
		t.Fatal(err)
	}
	path := "/" + first.ID
	check(400, "PATCH", path, `{"nodes":{"compute":6},"name":"other"}`)
	check(400, "PATCH", path, `{"nodes":{"compute":0}}`)
	if check(200, "GET", path, "") != created[0] {
		t.Fatal("rejected patch changed the record")
	}
	check(204, "DELETE", path, "")
	check(201, "POST", "", sample)
	check(404, "DELETE", path, "")
	check(404, "PATCH", path, `{"nodes":{"compute":3}}`)
	for i := 1; i <= limit; i++ {
		status := 201
		if i == limit {
			status = 409
		}
		check(status, "POST", "", strings.Replace(sample, "lab", fmt.Sprintf("cluster-%d", i), 1))
	}
	var all struct {
		Items []struct{ ID string }
		Total int
	}
	if err = json.Unmarshal([]byte(check(200, "GET", "", "")), &all); err != nil || all.Total != limit || len(all.Items) != limit {
		t.Fatal("wrong cluster count")
	}
	for _, c := range all.Items {
		check(204, "DELETE", "/"+c.ID, "")
	}
}
