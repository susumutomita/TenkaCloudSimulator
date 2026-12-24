package profiler

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const base = "/cloudprofiler/v2/projects/profiler-local/profiles"

type actorKey struct{}

// pprof returns one gzip-compressed CPU profile of the function main. The
// sample refers to the given location; only location 1 exists.
func pprof(t *testing.T, location byte) string {
	t.Helper()
	var out bytes.Buffer
	zw := gzip.NewWriter(&out)
	raw := []byte{0x0a, 4, 8, 1, 16, 2, 0x12, 6, 0x0a, 1, location, 0x12, 1, 7, 0x22, 6, 8, 1, 0x22, 2, 8, 1, 0x2a, 4, 8, 1, 16, 3}
	for _, s := range []string{"", "cpu", "nanoseconds", "main"} {
		raw = append(append(raw, 0x32, byte(len(s))), s...)
	}
	if _, err := zw.Write(raw); err != nil || zw.Close() != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(out.Bytes())
}

func TestProfilesAreCollectedAndListed(t *testing.T) {
	db, err := core.New(filepath.Join(t.TempDir(), "team.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	cfg := Config{Project: "profiler-local", Owner: "owner", Now: func() time.Time { return now },
		Subject: func(ctx context.Context) (string, bool) { s, ok := ctx.Value(actorKey{}).(string); return s, ok }}
	e, err := New(db.Database(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	send := func(actor, method, path string, body any, want int) string {
		t.Helper()
		raw := []byte{}
		if body != nil {
			raw, _ = json.Marshal(body)
		}
		r := httptest.NewRequestWithContext(context.WithValue(t.Context(), actorKey{}, actor), method, path, bytes.NewReader(raw))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		e.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, want, w.Body)
		}
		return w.Body.String()
	}
	type object = map[string]any
	deployment := object{"projectId": "profiler-local", "target": "shop", "labels": object{"language": "go"}}
	offline := object{"profileType": "HEAP", "deployment": deployment, "profileBytes": pprof(t, 1), "labels": object{"instance": "vm-1"}}
	if got := send("owner", "POST", base+":createOffline", offline, 200); strings.Contains(got, "profileBytes") || strings.Contains(got, "startTime") {
		t.Fatalf("the answer repeats input-only members: %s", got)
	}
	// Bytes that only look like a profile, and a caller without permission.
	broken := object{"profileType": "HEAP", "deployment": deployment, "profileBytes": pprof(t, 2)}
	if got := send("owner", "POST", base+":createOffline", broken, 400); !strings.Contains(got, "refers to a missing") {
		t.Fatal(got)
	}
	if got := send("participant", "GET", base, nil, 403); !strings.Contains(got, "cloudprofiler.profiles.list") {
		t.Fatal(got)
	}

	// Two types make two sessions a minute; the third request backs off.
	now = now.Add(time.Second)
	request := object{"deployment": deployment, "profileType": []string{"CPU", "HEAP"}}
	var session profile
	for i, want := range []string{"CPU", "HEAP"} {
		var p profile
		if err := json.Unmarshal([]byte(send("owner", "POST", base, request, 200)), &p); err != nil || p.Type != want {
			t.Fatalf("session %d is %+v (%v), want %s", i, p, err, want)
		}
		if i == 0 {
			session = p
		}
	}
	now = now.Add(59500 * time.Millisecond)
	if got := send("owner", "POST", base, request, 409); !strings.Contains(got, `"status":"ABORTED"`) || !strings.Contains(got, `"retryDelay":"0.500s"`) {
		t.Fatal(got)
	}
	// Agents return the whole profile with the bytes added.
	member := "/cloudprofiler/v2/" + session.Name
	if session.Duration != "10s" {
		t.Fatalf("session duration %q", session.Duration)
	}
	sent := object{"name": session.Name, "profileType": "CPU", "deployment": deployment, "duration": "10s", "profileBytes": pprof(t, 1)}
	send("owner", "PATCH", member+"?updateMask=duration", sent, 400)
	send("owner", "PATCH", member, sent, 200)

	// The database keeps the profiles, newest first, one per page here. The
	// HEAP session has no bytes and is not listed.
	if e, err = New(db.Database(), cfg); err != nil {
		t.Fatal(err)
	}
	var first, second listResponse
	if err := json.Unmarshal([]byte(send("owner", "GET", base+"?pageSize=1", nil, 200)), &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(send("owner", "GET", base+"?pageSize=1&pageToken="+first.Next, nil, 200)), &second); err != nil {
		t.Fatal(err)
	}
	if first.Profiles[0].Name != session.Name || first.Profiles[0].Start != "2026-12-01T09:00:01.000000000Z" || second.Next != "" ||
		second.Profiles[0].Type != "HEAP" || base64.StdEncoding.EncodeToString(second.Profiles[0].Content) != pprof(t, 1) {
		t.Fatalf("pages %+v and %+v", first, second)
	}
	send("owner", "PATCH", "/cloudprofiler/v2/"+second.Profiles[0].Name, object{"profileBytes": pprof(t, 1)}, 400)
}
