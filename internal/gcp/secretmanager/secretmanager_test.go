package secretmanager

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/test/storagefault"
)

// service is an engine on a state file with a clock of its own.
type service struct {
	*testing.T
	engine *Engine
	db     *sql.DB
	serve  func(http.Handler, http.ResponseWriter, *http.Request)
	now    time.Time
	caller string
}

// start opens the state file, or without a path a new one that serves each
// request with the storage faults first.
func start(t *testing.T, path string, now time.Time) *service {
	t.Helper()
	s := &service{T: t, now: now, caller: "owner"}
	if path == "" {
		faults := storagefault.Open(t)
		s.db, s.serve = faults.DB, faults.Serve
	} else {
		store, err := core.New(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })
		s.db, s.serve = store.Database(), http.Handler.ServeHTTP
	}
	var err error
	s.engine, err = New(s.db, Config{Project: "p", Owner: "owner", Regions: []string{"us-east1", "europe-west1"},
		Subject: func(context.Context) (string, bool) { return s.caller, true }, Now: func() time.Time { return s.now }})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

type object = map[string]any

// call sends a request to Secret Manager, or to Parameter Manager for a path
// with parameters.
func (s *service) call(want int, method, path string, body object) object {
	s.Helper()
	raw := []byte{}
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	prefix := Prefix
	if strings.Contains(path, "/parameters") {
		prefix = ParameterPrefix
	}
	r := httptest.NewRequest(method, prefix+"projects/p/"+path, bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.serve(s.engine, w, r)
	reply := object{}
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || w.Code != want {
		s.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
	}
	return reply
}

func (s *service) refused(status, method, path string, body object) {
	s.Helper()
	code := map[string]int{"INVALID_ARGUMENT": 400, "FAILED_PRECONDITION": 400, "NOT_FOUND": 404, "ALREADY_EXISTS": 409, "PERMISSION_DENIED": 403, "UNIMPLEMENTED": 501}[status]
	if failure := s.call(code, method, path, body)["error"].(object); failure["status"] != status {
		s.Fatalf("%s %s: %v", method, path, failure)
	}
}

func (s *service) add(path, value string) object {
	s.Helper()
	return s.call(200, "POST", path+":addVersion", object{"payload": object{"data": []byte(value)}})
}

func (s *service) read(path string) string {
	s.Helper()
	return text(s, s.call(200, "GET", path+":access", nil)["payload"].(object)["data"])
}

func text(s *service, data any) string {
	raw, err := base64.StdEncoding.DecodeString(data.(string))
	if err != nil {
		s.Fatal(err)
	}
	return string(raw)
}

var (
	begin     = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	automatic = object{"replication": object{"automatic": object{}}}
)

func with(more object) object {
	body := object{"replication": automatic["replication"]}
	for name, value := range more {
		body[name] = value
	}
	return body
}

func TestVersionsOfASecret(t *testing.T) {
	s := start(t, "", begin)
	for _, base := range []string{"secrets", "locations/us-east1/secrets"} {
		body, a := automatic, base+"/a"
		if base != "secrets" {
			body = object{}
		}
		s.call(200, "POST", base+"?secretId=a", body)
		s.refused("ALREADY_EXISTS", "POST", base+"?secretId=a", body)
		s.refused("NOT_FOUND", "GET", a+"/versions/latest:access", nil)
		s.refused("INVALID_ARGUMENT", "POST", a+":addVersion", object{"payload": object{"data": "eA==", "dataCrc32c": "1"}})
		s.refused("INVALID_ARGUMENT", "POST", a+":addVersion", object{"payload": object{"data": make([]byte, maxValue+1)}})
		first := s.call(200, "POST", a+":addVersion", object{"payload": object{"data": []byte("one"), "dataCrc32c": sum([]byte("one"))}})
		if first["name"] != "projects/p/"+a+"/versions/1" || first["clientSpecifiedPayloadChecksum"] != true || (first["replicationStatus"] == nil) != (base != "secrets") {
			t.Fatal(first)
		}
		s.add(a, "two")
		got := s.call(200, "PATCH", a+"?updateMask=version_aliases,annotations", object{"versionAliases": object{"old": "1"}, "annotations": object{"a.b": "c"}})
		if s.read(a+"/versions/latest") != "two" || s.read(a+"/versions/old") != "one" || got["annotations"].(object)["a.b"] != "c" {
			t.Fatal(got)
		}
		s.refused("INVALID_ARGUMENT", "PATCH", a+"?updateMask=versionAliases", object{"versionAliases": object{"new": "1"}})
		s.refused("INVALID_ARGUMENT", "PATCH", a+"?updateMask=versionAliases", object{"versionAliases": object{"later": "3"}})
		s.refused("NOT_FOUND", "POST", a+"/versions/old:disable", nil) // An alias is only for reading.

		// Each change has a new etag, and an old one stops the next change.
		s.call(200, "POST", a+"/versions/1:disable", object{"etag": first["etag"]})
		s.refused("FAILED_PRECONDITION", "POST", a+"/versions/1:enable", object{"etag": first["etag"]})
		s.refused("FAILED_PRECONDITION", "GET", a+"/versions/1:access", nil)
		s.call(200, "POST", a+"/versions/1:enable", nil)
		s.refused("FAILED_PRECONDITION", "PATCH", a+"?updateMask=labels", object{"etag": `"old"`, "labels": object{"x": "y"}})
		if v := s.call(200, "POST", a+"/versions/2:destroy", nil); v["state"] != "DESTROYED" || v["destroyTime"] != "2026-03-01T00:00:00Z" {
			t.Fatal(v)
		}
		s.refused("FAILED_PRECONDITION", "GET", a+"/versions/latest:access", nil)
		s.refused("FAILED_PRECONDITION", "POST", a+"/versions/2:enable", nil)
		page := s.call(200, "GET", a+"/versions?pageSize=1", nil)
		if page["totalSize"] != 2.0 || page["versions"].([]any)[0].(object)["name"] != "projects/p/"+a+"/versions/2" {
			t.Fatal(page)
		}
		if page = s.call(200, "GET", a+"/versions?pageSize=1&pageToken="+page["nextPageToken"].(string), nil); page["versions"].([]any)[0].(object)["name"] != "projects/p/"+a+"/versions/1" {
			t.Fatal(page)
		}
		if all := s.call(200, "GET", base, nil); all["totalSize"] != 1.0 { // The two kinds of secrets do not mix.
			t.Fatal(all)
		}
	}
	for _, body := range []object{
		{}, {"replication": object{}}, {"replication": object{"userManaged": object{"replicas": []object{{"location": "moon1"}}}}},
		{"replication": object{"automatic": object{"customerManagedEncryption": object{"kmsKeyName": "k"}}}},
		with(object{"ttl": "59s"}), with(object{"ttl": "90s", "expireTime": "2027-01-01T00:00:00Z"}),
		with(object{"versionDestroyTtl": "3600s"}), with(object{"topics": []object{{"name": "projects/p/topics/t"}}}),
	} {
		s.refused("INVALID_ARGUMENT", "POST", "secrets?secretId=b", body)
	}
	s.refused("UNIMPLEMENTED", "POST", "secrets/a:rotateSecret", nil)

	// A caller who changes something else can send back an expiry that is near.
	soon := s.call(200, "POST", "secrets?secretId=soon", with(object{"ttl": "60s"}))
	s.now = s.now.Add(30 * time.Second)
	soon["labels"] = object{"team": "red"}
	changed := s.call(200, "PATCH", "secrets/soon?updateMask=labels", soon)
	if changed["expireTime"] != soon["expireTime"] {
		t.Fatal(changed)
	}
	soon = changed // Each change gives a new etag.
	s.refused("INVALID_ARGUMENT", "PATCH", "secrets/soon?updateMask=expire_time", soon)
	// Old versions go when they are destroyed, but not the aliases of them.
	s.add("secrets/soon", "x")
	soon["versionAliases"] = object{"a": "1"}
	soon = s.call(200, "PATCH", "secrets/soon?updateMask=versionAliases", soon)
	if _, err := s.db.Exec("DELETE FROM gcp_secret_versions WHERE seq=(SELECT max(seq) FROM gcp_secret_versions)"); err != nil {
		t.Fatal(err)
	}
	soon = s.call(200, "PATCH", "secrets/soon?updateMask=labels", soon)
	s.refused("INVALID_ARGUMENT", "PATCH", "secrets/soon?updateMask=version_aliases", soon)
	// A version that is destroyed at once does not keep the time it waited for.
	s.call(200, "POST", "secrets?secretId=late", with(object{"versionDestroyTtl": "86400s"}))
	s.add("secrets/late", "x")
	if v := s.call(200, "POST", "secrets/late/versions/1:destroy", nil); v["state"] != "DISABLED" || v["scheduledDestroyTime"] == nil {
		t.Fatal(v)
	}
	s.call(200, "PATCH", "secrets/late?updateMask=versionDestroyTtl", object{})
	gone := s.call(200, "POST", "secrets/late/versions/1:destroy", nil)
	s.now = s.now.Add(48 * time.Hour)
	if v := s.call(200, "GET", "secrets/late/versions/1", nil); v["state"] != "DESTROYED" || v["scheduledDestroyTime"] != nil || v["destroyTime"] != gone["destroyTime"] || v["etag"] != gone["etag"] {
		t.Fatal(gone, v)
	}
	s.caller = "guest"
	s.refused("PERMISSION_DENIED", "GET", "secrets/a/versions/1:access", nil)
}

// No value of a version that was destroyed or deleted, in each way there is, is
// in a byte of the state file.
func TestDestroyedValuesLeaveTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state")
	s := start(t, path, begin)
	value := func(name string) string { return strings.Repeat("value of "+name+" ", 400) } // on more than one page
	kept := func(name string) bool {
		file, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return bytes.Contains(file, []byte("value of "+name))
	}
	for name, more := range map[string]object{"destroyed": {}, "deleted": {}, "expired": {"ttl": "3600s"}, "delayed": {"versionDestroyTtl": "86400s"}, "restored": {"versionDestroyTtl": "86400s"}} {
		s.call(200, "POST", "secrets?secretId="+name, with(more))
		s.add("secrets/"+name, value(name))
	}
	const parameters = "locations/global/parameters"
	s.call(200, "POST", parameters+"?parameterId=p", nil)
	s.call(200, "POST", parameters+"/p/versions?parameterVersionId=v", object{"payload": object{"data": []byte(value("parameter"))}})
	names := []string{"destroyed", "deleted", "expired", "delayed", "restored", "parameter"}
	for _, name := range names {
		if !kept(name) {
			t.Fatal("the file does not have the value of", name)
		}
	}
	s.call(200, "POST", "secrets/destroyed/versions/1:destroy", nil)
	s.call(200, "DELETE", "secrets/deleted", nil)
	s.refused("FAILED_PRECONDITION", "DELETE", parameters+"/p", nil)
	s.call(200, "DELETE", parameters+"/p/versions/v", nil)
	s.call(200, "DELETE", parameters+"/p", nil)
	for _, name := range []string{"delayed", "restored"} {
		if v := s.call(200, "POST", "secrets/"+name+"/versions/1:destroy", nil); v["state"] != "DISABLED" || v["scheduledDestroyTime"] != "2026-03-02T00:00:00Z" {
			t.Fatal(v)
		}
	}
	if v := s.call(200, "POST", "secrets/restored/versions/1:enable", nil); v["scheduledDestroyTime"] != nil {
		t.Fatal(v)
	}
	s.db.Close()
	s = start(t, path, begin.Add(24*time.Hour))
	for _, name := range names {
		if kept(name) != (name == "restored") {
			t.Error("the value of", name, "is in the file:", kept(name))
		}
	}
	s.refused("NOT_FOUND", "GET", "secrets/expired", nil)
	if v := s.call(200, "GET", "secrets/delayed/versions/1", nil); v["state"] != "DESTROYED" || v["scheduledDestroyTime"] != nil {
		t.Fatal(v)
	}
	if s.read("secrets/restored/versions/1") != value("restored") {
		t.Fatal("restored")
	}
	// The first request after the time is refused, and still destroys.
	s.call(200, "POST", "secrets/restored/versions/1:destroy", nil)
	s.now = s.now.Add(24 * time.Hour)
	s.refused("FAILED_PRECONDITION", "GET", "secrets/restored/versions/1:access", nil)
	if kept("restored") {
		t.Error("the value of restored is in the file")
	}
}

func TestParametersRenderSecrets(t *testing.T) {
	s := start(t, "", begin)
	s.call(200, "POST", "secrets?secretId=a", automatic)
	s.call(200, "POST", "locations/us-east1/secrets?secretId=b", object{})
	s.add("secrets/a", "pass")
	s.add("locations/us-east1/secrets/b", "word")
	const base = "locations/us-east1/parameters"
	for format, payload := range map[string]string{
		"YAML":        "x: __REF__(//secretmanager.googleapis.com/projects/p/secrets/a/versions/latest)\ny: __REF__(\"//secretmanager.googleapis.com/projects/p/locations/us-east1/secrets/b/versions/1\")\n",
		"JSON":        `{"x": "__REF__('//secretmanager.googleapis.com/projects/p/secrets/a/versions/1')", "y": "__REF__(\"//secretmanager.googleapis.com/projects/p/locations/us-east1/secrets/b/versions/1\")"}`,
		"UNFORMATTED": "__REF__(//secretmanager.googleapis.com/projects/p/secrets/a/versions/1)",
	} {
		p := base + "/" + strings.ToLower(format)
		s.call(200, "POST", base+"?parameterId="+strings.ToLower(format), object{"format": format})
		if v := s.call(200, "POST", p+"/versions?parameterVersionId=v1", object{"payload": object{"data": []byte(payload)}}); v["payload"] != nil {
			t.Fatal(v)
		}
		want := map[string]string{"YAML": "x: pass\ny: word\n", "JSON": `{"x": "pass", "y": "word"}`, "UNFORMATTED": payload}[format]
		got := s.call(200, "GET", p+"/versions/latest:render", nil)
		if text(s, got["renderedPayload"]) != want || text(s, got["payload"].(object)["data"]) != payload {
			t.Error(format, text(s, got["renderedPayload"]))
		}
	}
	yaml := base + "/yaml/versions"
	s.refused("INVALID_ARGUMENT", "POST", yaml+"?parameterVersionId=sum", object{"payload": object{"data": "eA==", "dataCrc32c": "1"}})
	if s.call(200, "POST", yaml+"?parameterVersionId=sum", object{"payload": object{"data": "eA==", "dataCrc32c": sum([]byte("x"))}}); s.call(200, "GET", yaml+"/sum", nil)["payload"].(object)["dataCrc32c"] == nil {
		t.Fatal("no checksum")
	}
	s.call(200, "DELETE", yaml+"/sum", nil)
	for id, payload := range map[string]string{
		"syntax": "a: [", "many": strings.Repeat("- __REF__(//secretmanager.googleapis.com/projects/p/secrets/a/versions/1)\n", maxReferences+1),
	} {
		s.refused("INVALID_ARGUMENT", "POST", yaml+"?parameterVersionId="+id, object{"payload": object{"data": []byte(payload)}})
	}
	for name, status := range map[string]string{"projects/other/secrets/a/versions/1": "INVALID_ARGUMENT", "projects/p/secrets/a/versions/2": "NOT_FOUND"} {
		id := strings.ToLower(status)
		s.call(200, "POST", yaml+"?parameterVersionId="+id, object{"payload": object{"data": fmt.Appendf(nil, "- __REF__(//secretmanager.googleapis.com/%s)", name)}})
		s.refused(status, "GET", yaml+"/"+id+":render", nil)
	}
	s.call(200, "POST", "secrets/a/versions/1:disable", nil)
	s.refused("FAILED_PRECONDITION", "GET", yaml+"/v1:render", nil)
	s.call(200, "POST", "secrets/a/versions/1:enable", nil)
	s.call(200, "PATCH", yaml+"/v1?updateMask=disabled", object{"disabled": true})
	s.refused("FAILED_PRECONDITION", "GET", yaml+"/v1:render", nil)
	if v := s.call(200, "GET", yaml+"/v1", nil); v["payload"] != nil || v["disabled"] != true {
		t.Fatal(v)
	}
	s.call(200, "PATCH", yaml+"/v1", object{})
	s.refused("FAILED_PRECONDITION", "GET", yaml+"/v1:render", nil)
	s.call(200, "PATCH", yaml+"/v1", object{"disabled": false})
	s.call(200, "GET", yaml+"/v1:render", nil)
	s.call(200, "PATCH", yaml+"/v1", object{"disabled": true})
	s.call(200, "PATCH", yaml+"/v1?updateMask=disabled", object{})
	if v := s.call(200, "GET", yaml+"/v1?view=BASIC", nil); v["payload"] != nil || s.call(200, "GET", yaml+"/v1", nil)["payload"] == nil {
		t.Fatal(v)
	}
	s.call(200, "PATCH", base+"/yaml?updateMask=labels", object{"labels": object{"team": "red"}})
	if p := s.call(200, "PATCH", base+"/yaml", object{}); p["labels"].(object)["team"] != "red" || p["format"] != "YAML" {
		t.Fatal(p)
	}
	if p := s.call(200, "PATCH", base+"/yaml", object{"labels": object{}}); p["labels"] != nil {
		t.Fatal(p)
	}
	// What cannot change is refused, unless the caller sends back what is there.
	s.refused("INVALID_ARGUMENT", "PATCH", base+"/yaml", object{"format": "JSON"})
	s.call(200, "PATCH", base+"/yaml", object{"format": "YAML"})
	s.refused("INVALID_ARGUMENT", "PATCH", yaml+"/v1", object{"payload": object{"data": "eA=="}})
	s.call(200, "PATCH", yaml+"/v1", s.call(200, "GET", yaml+"/v1", nil))
	s.refused("INVALID_ARGUMENT", "POST", base+"?parameterId=q", object{"format": "XML"})
	s.refused("INVALID_ARGUMENT", "POST", base+"?parameterId=Latest", nil)
}
