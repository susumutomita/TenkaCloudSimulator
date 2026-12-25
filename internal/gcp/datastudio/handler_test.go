package datastudio

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const sampleFile = `{"user":"Ana@Example.com","assets":[
 {"name":"r1","assetType":"REPORT","title":"Sales north","description":"Weekly","owner":"ana@example.com","creator":"ben@example.com","createTime":"2026-11-01T09:00:00+09:00","updateTime":"2026-11-02T00:00:00Z"},
 {"name":"r2","assetType":"REPORT","title":"Sales south","owner":"ben@example.com","creator":"ben@example.com","createTime":"2026-10-01T00:00:00Z","updateTime":"2026-11-02T00:00:00Z","permissions":{"EDITOR":{"members":["user:ana@example.com"]}}},
 {"name":"r3","assetType":"REPORT","title":"Budget","owner":"ben@example.com","creator":"ben@example.com","createTime":"2026-09-01T00:00:00Z","updateTime":"2026-11-02T00:00:00Z","permissions":{"VIEWER":{"members":["domain:example.com"]}}},
 {"name":"r4","assetType":"REPORT","title":"Hidden sales","owner":"ben@example.com","creator":"ben@example.com","createTime":"2026-09-01T00:00:00Z","updateTime":"2026-11-02T00:00:00Z","permissions":{"EDITOR":{"members":["group:all@example.com"]}}},
 {"name":"r5","assetType":"REPORT","title":"Linked sales","owner":"ben@example.com","creator":"ben@example.com","createTime":"2026-09-01T00:00:00Z","updateTime":"2026-11-02T00:00:00Z","permissions":{"LINK_VIEWER":{"members":["allUsers"]}}},
 {"name":"d1","assetType":"DATA_SOURCE","title":"Orders","owner":"ana@example.com","creator":"ana@example.com","createTime":"2026-09-01T00:00:00Z","updateTime":"2026-11-02T00:00:00Z"}]}`

func TestDataStudio(t *testing.T) {
	store, err := core.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	start := func(file string) *Handler {
		cfg := Config{Project: "demo", Owner: "owner", Subject: func(context.Context) (string, bool) { return "owner", true }}
		if file != "" {
			if cfg.Assets, err = parseAssets([]byte(file)); err != nil {
				t.Fatal(err)
			}
		}
		h, err := New(store.Database(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	h := start("")
	// send returns the status and the body; want is a part of the body's JSON.
	send := func(code int, method, path, body, want string) map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, Prefix+path, strings.NewReader(body)))
		if w.Code != code || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("%s %s %s: %d %s, want %d with %s", method, path, body, w.Code, w.Body, code, want)
		}
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	found := func(query string) (string, map[string]any) {
		t.Helper()
		out, names := send(200, "GET", "assets:search?assetTypes="+query, "", ""), ""
		for _, a := range out["assets"].([]any) {
			names += a.(map[string]any)["name"].(string) + " "
		}
		return strings.TrimSpace(names), out
	}
	send(403, "GET", "assets:search?assetTypes=REPORT", "", "organization")
	h = start(sampleFile)

	// Only assets that the user owns or has by name or domain are found.
	for query, want := range map[string]string{
		"REPORT": "r1 r2 r3", "DATA_SOURCE": "d1", "REPORT&title=SALES": "r1 r2", "REPORT&title=weekly": "r1",
		"REPORT&title=owner:me": "r1", "REPORT&title=creator:ben@example.com+south": "r2", "REPORT&owner=BEN@example.com": "r2 r3",
		"REPORT&orderBy=create_time": "r3 r2 r1", "REPORT&orderBy=title": "r3 r1 r2", "REPORT&includeTrashed=true": "",
	} {
		if got, _ := found(query); got != want {
			t.Errorf("search %s = %q, want %q", query, got, want)
		}
	}
	first, out := found("REPORT&pageSize=2")
	second, out := found("REPORT&pageSize=2&pageToken=" + out["nextPageToken"].(string))
	back, _ := found("REPORT&pageSize=2&pageToken=" + out["previousPageToken"].(string))
	if first != "r1 r2" || second != "r3" || back != first || out["nextPageToken"] != nil {
		t.Errorf("pages %q, %q, back %q", first, second, back)
	}
	send(400, "GET", "assets:search?assetTypes=DATA_SOURCE&pageToken="+out["previousPageToken"].(string), "", "another search")
	send(400, "GET", "assets:search", "", "assetTypes")
	send(501, "GET", "assets:search?assetTypes=REPORT&title=from:me", "", "UNIMPLEMENTED")
	send(400, "GET", "assets:search?assetTypes=REPORT&title=a"+strings.Repeat("+a", maxWords), "", "at most 50 words")

	// The role decides: an unknown asset and an unreachable one look the same.
	send(404, "GET", "assets/r4/permissions", "", "does not exist")
	send(404, "GET", "assets/none/permissions", "", "does not exist")
	send(403, "GET", "assets/r3/permissions", "", "EDITOR")
	send(403, "DELETE", "assets/r5", "", "EDITOR")
	send(200, "DELETE", "assets/r2", "", `"trashed":true`)
	// r3 leaves the reach of its viewers with the trash.
	h.user = "ben@example.com"
	send(200, "DELETE", "assets/r3", "", `"trashed":true`)
	h.user = "ana@example.com"
	if got, _ := found("REPORT&includeTrashed=true"); got != "r2" {
		t.Errorf("trash = %q", got)
	}
	h.user = "ben@example.com"
	send(200, "POST", "assets/r3:undelete", "", `"trashed":false`)
	h.user = "ana@example.com"
	purge := func(name string, force bool) string {
		return fmt.Sprintf(`{"filter":"name = \"assets/%s\"","force":%v}`, name, force)
	}
	send(403, "POST", "assets:purge", purge("r2", true), "OWNER")
	send(200, "POST", "assets/r2:undelete", "", `"trashed":false`)

	// Sharing never makes a second role, a second link role or another owner.
	etag := send(200, "GET", "assets/r1/permissions", "", `"OWNER":{"members":["user:ana@example.com"]}`)["etag"].(string)
	add := "assets/r1/permissions:addMembers"
	send(200, "POST", add, `{"role":"VIEWER","members":["user:Cy@example.com","group:all@example.com"]}`, `"VIEWER":{"members":["group:all@example.com","user:cy@example.com"]}`)
	send(400, "POST", add, `{"role":"EDITOR","members":["user:cy@example.com"]}`, "another role")
	send(400, "POST", add, `{"role":"OWNER","members":["user:cy@example.com"]}`, "OWNER")
	send(200, "POST", add, `{"role":"LINK_VIEWER","members":["allUsers"]}`, "LINK_VIEWER")
	send(400, "POST", add, `{"role":"LINK_EDITOR","members":["domain:example.com"]}`, "not both")
	send(409, "PATCH", "assets/r1/permissions", `{"permissions":{"permissions":{},"etag":"`+etag+`"}}`, "ABORTED")
	send(200, "POST", "assets/r1/permissions:revokeAllPermissions", `{"members":["user:cy@example.com","user:ana@example.com","nonsense"]}`, `"OWNER"`)
	kept := send(200, "GET", "assets/r1/permissions", "", "group:all@example.com")
	if text := fmt.Sprint(kept); strings.Contains(text, "cy@") || !strings.Contains(text, "allUsers") {
		t.Errorf("after revoke: %s", text)
	}
	send(200, "PATCH", "assets/r1/permissions", `{"permissions":{"permissions":{"EDITOR":{"members":["user:cy@example.com"]}}}}`, `"EDITOR":{"members":["user:cy@example.com"]}`)
	send(200, "POST", "assets/r2/permissions:revokeAllPermissions", `{"members":["user:ana@example.com"]}`, `"EDITOR":{"members":["user:ana@example.com"]}`)

	// What GET returns can be sent back, also with the most members.
	crowd := make([]string, maxMembers-1) // ana has a role already
	for i := range crowd {
		crowd[i] = fmt.Sprintf("user:u%d@example.com", i)
	}
	members, _ := json.Marshal(crowd)
	full, _ := json.Marshal(send(200, "POST", "assets/r2/permissions:addMembers", `{"role":"VIEWER","members":`+string(members)+`}`, "u98@"))
	send(200, "PATCH", "assets/r2/permissions", `{"permissions":`+string(full)+`}`, `"OWNER":{"members":["user:ben@example.com"]}`)
	send(400, "POST", "assets/r2/permissions:addMembers", `{"role":"VIEWER","members":["user:cy@example.com"]}`, "at most 100 members")

	// A purge without force changes nothing; with it the asset stays away, also
	// after a start with the same file.
	send(200, "POST", "assets:purge", purge("r1", false), `"purgeSample":["assets/r1"]`)
	send(200, "POST", "assets:purge", purge("r1", true), `"purgeCount":1`)
	send(404, "POST", "assets/r1:undelete", "", "does not exist")
	for _, file := range []string{sampleFile, ""} {
		h = start(file)
		if got, _ := found("REPORT"); got != "r2 r3" {
			t.Errorf("after a restart = %q", got)
		}
	}
	h.cfg.Owner = "someone-else"
	send(403, "GET", "assets:search?assetTypes=REPORT", "", "owner")
}

func TestAssetsFileIsRefusedWhole(t *testing.T) {
	for name, change := range map[string][2]string{
		"unknown member":        {`"title":"Orders"`, `"title":"Orders","url":"x"`},
		"unknown type":          {`"DATA_SOURCE"`, `"DASHBOARD"`},
		"name used twice":       {`"name":"d1"`, `"name":"r1"`},
		"data source described": {`"title":"Orders"`, `"title":"Orders","description":"x"`},
		"owner by role":         {`"VIEWER"`, `"OWNER"`},
		"unknown role":          {`"VIEWER"`, `"COMMENTER"`},
		"link to a person":      {`"allUsers"`, `"user:ana@example.com"`},
		"owner is an editor":    {`user:ana@example.com`, `user:ben@example.com`},
		"no time":               {`2026-11-01T09:00:00+09:00`, `yesterday`},
	} {
		if _, err := parseAssets([]byte(strings.Replace(sampleFile, change[0], change[1], 1))); err == nil {
			t.Errorf("%s: the file was accepted", name)
		}
	}
}
