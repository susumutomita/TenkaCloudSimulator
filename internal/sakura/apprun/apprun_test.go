package apprun

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

type harness struct {
	*testing.T
	*Handler
	owner string
}

func (h *harness) send(method, path, body string, status int) map[string]any {
	h.Helper()
	r := httptest.NewRequest(method, Path+path, strings.NewReader(body))
	r.SetBasicAuth("TCSIMSAKURA", "dummy-local-only")
	r = r.WithContext(provider.WithActor(r.Context(), provider.Actor{CredentialIdentity: h.owner, ExerciseIdentity: h.owner, CredentialRole: provider.CredentialParticipant}))
	r.URL.RawPath = r.URL.EscapedPath() // as the provider registry does
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != status {
		h.Fatalf("%s %s: %d, want %d: %s", method, path, w.Code, status, w.Body)
	}
	var out map[string]any
	if w.Body.Len() != 0 {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			h.Fatal(err)
		}
	}
	if strings.Contains(w.Body.String(), "hidden") {
		h.Fatal("a secret or password was answered")
	}
	return out
}

func oneComponent(image, more string) string {
	return `"components":[{"name":"c","max_cpu":"0.5","max_memory":"1Gi","deploy_source":{"container_registry":{"image":"` + image + `"` + more + `}}`
}

func TestApplicationsVersionsAndTraffic(t *testing.T) {
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	handler, err := New(store.Database(), "learner")
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t, handler, "learner"}
	h.send("GET", "applications", "", 403)
	h.send("GET", "user", "", 404)
	h.send("POST", "user", "", 201)
	h.send("POST", "user", "", 409)

	base := `{"name":"web","timeout_seconds":60,"port":8080,"min_scale":0,"max_scale":2,`
	credentials := `,"server":"r.example","username":"u","password":"hidden"`
	for body, location := range map[string]string{
		strings.Replace(base, "8080", "8012", 1) + oneComponent("a:1", "") + "}]}": "port",
		base + oneComponent("a:1", "") + `,"secret":[{"key":"K"}]}]}`:              "components.secret",
		base + oneComponent("a:1", `,"server":"r.example"`) + "}]}":                "components.deploy_source.container_registry",
		base + oneComponent("a:1", "") + `,"volumes":[]}]}`:                        "",
	} {
		refused := h.send("POST", "applications", body, 400)["error"].(map[string]any)["errors"].([]any)[0].(map[string]any)
		if refused["location"] != location {
			t.Fatalf("%v, want a refusal of %q", refused, location)
		}
	}
	created := h.send("POST", "applications", base+oneComponent("a:1", credentials)+`,"secret":[{"key":"K","value":"hidden"}]}]}`, 201)
	if created["status"] != "UnHealthy" || created["public_url"] != "" || created["scale_target_concurrency"] != 100. {
		t.Fatalf("created %v", created)
	}
	h.send("POST", "applications", base+oneComponent("a:1", "")+"}]}", 409)
	app := "applications/" + created["id"].(string)

	versions := func() []any { return h.send("GET", app+"/versions?sort_order=asc", "", 200)["data"].([]any) }
	id := func(i int) string { return versions()[i].(map[string]any)["id"].(string) }
	name := func(i int) string { return versions()[i].(map[string]any)["name"].(string) }
	keep := oneComponent("a:1", `,"action":"keep"`) + `,"secret":[{"key":"K"}]}]}`
	h.send("PATCH", app, "{"+keep, 200)
	h.send("PATCH", app, `{"port":8080}`, 200)
	if n := len(versions()); n != 1 {
		t.Fatalf("the same configuration made %d versions", n)
	}
	h.send("PATCH", app, `{"PORT":8081}`, 400)
	h.send("PATCH", app, `{"port":8081,"port":8082}`, 400)
	h.send("PATCH", app, `{"port":8081}`, 200)
	h.send("PUT", app+"/traffics", `[{"is_latest_version":true,"percent":60},{"version_name":"`+name(0)+`","percent":30}]`, 400)
	h.send("PUT", app+"/traffics", `[{"is_latest_version":true,"percent":60},{"version_name":"`+name(0)+`","percent":40}]`, 200)
	h.send("DELETE", app+"/versions/"+id(0), "", 400) // has traffic
	h.send("DELETE", app+"/versions/"+id(1), "", 400) // is the latest
	pinned := id(0)
	for _, port := range []string{"8082", "8083", "8084", "8085"} {
		h.send("PATCH", app, `{"port":`+port+`}`, 200)
	}
	if n := len(versions()); n != maxVersions || id(0) != pinned {
		t.Fatalf("%d versions, the first %s", n, id(0))
	}
	traffic := h.send("GET", app+"/traffics", "", 200)["data"].([]any)[0].(map[string]any)
	if traffic["version_name"] != name(4) {
		t.Fatal("the latest share does not follow the latest version")
	}
	if page := h.send("GET", app+"/versions?page_size=2&page_num=3", "", 200); len(page["data"].([]any)) != 1 || page["meta"].(map[string]any)["object_total"] != 5. {
		t.Fatalf("page %v", page)
	}
	h.send("GET", app+"/versions?page_size=0", "", 400)

	h.send("PATCH", app+"/packet_filter", `{"is_enabled":true}`, 400)
	h.send("PATCH", app+"/packet_filter", `{"is_enabled":true,"settings":[{"from_ip":"192.0.2.0","from_ip_prefix_length":24}]}`, 200)
	h.owner = "other"
	h.send("GET", app, "", 403)
	h.owner = "learner"
	h.send("DELETE", app, "", 204)
	h.send("GET", app, "", 404)

	// A failure of the store is no missing user.
	if _, err = store.Database().Exec("DROP TABLE sakura_apprun_user"); err != nil {
		t.Fatal(err)
	}
	h.send("GET", "user", "", 500)
	h.send("POST", "user", "", 500)
}
