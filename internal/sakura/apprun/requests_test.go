package apprun

import (
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/test/storagefault"
)

func TestApplicationsAreCheckedAndListed(t *testing.T) {
	db := storagefault.Open(t)
	handler, err := New(db.DB, "learner")
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t, handler, db, "learner"}
	h.send("POST", "user", "", 201)
	const settings, component = `"timeout_seconds":60,"port":8080,"min_scale":0,"max_scale":2,`, `"name":"c","max_cpu":"0.5","max_memory":"1Gi"`
	image := func(more string) string { return `"deploy_source":{"container_registry":{"image":"a:1"` + more + `}}` }
	with := func(more string) string { // an application whose component has more members
		return `{"name":"web",` + settings + `"components":[{` + component + `,` + image("") + more + `}]}`
	}
	from := func(source string) string {
		return `{"name":"web",` + settings + `"components":[{` + component + `,` + source + `}]}`
	}
	whole := with("")
	for body, location := range map[string]string{
		strings.Replace(whole, `"timeout_seconds":60,`, "", 1):                                                       "timeout_seconds",
		strings.Replace(whole, `"web"`, `""`, 1):                                                                     "name",
		strings.Replace(whole, `:60`, `:0`, 1):                                                                       "timeout_seconds",
		strings.Replace(whole, `"min_scale":0`, `"min_scale":3`, 1):                                                  "min_scale",
		strings.Replace(whole, `[{`, `[{},{`, 1):                                                                     "components",
		strings.Replace(whole, `"c"`, `""`, 1):                                                                       "components.name",
		strings.Replace(whole, `"1Gi"`, `"9Gi"`, 1):                                                                  "components.max_cpu",
		strings.Replace(whole, `"a:1"`, `""`, 1):                                                                     "components.deploy_source",
		from(image(`,"action":"new"`)):                                                                               "components.deploy_source.container_registry.action",
		from(image(`,"server":"s","username":"","password":"p"`)):                                                    "components.deploy_source.container_registry",
		with(`,"env":[{"key":"PORT","value":"1"}]`):                                                                  "components.env",
		with(`,"env":[{"key":"A","value":"1"},{"key":"A","value":"2"}]`):                                             "components.env",
		with(`,"env":[{"key":"A","value":""}]`):                                                                      "components.env",
		with(`,"secret":[{"key":"A","value":""}]`):                                                                   "components.secret",
		with(`,"env":[` + strings.TrimSuffix(strings.Repeat(`{"key":"A","value":"1"},`, maxVariables+1), ",") + `]`): "components.env",
		with(`,"probe":{"http_get":{"path":"up","port":8080}}`):                                                      "components.probe",
		with(`,"probe":{"http_get":{"path":"/","port":8080,"headers":[{"name":"","value":"x"}]}}`):                   "components.probe",
	} {
		refused := h.send("POST", "applications", body, 400)["error"].(map[string]any)["errors"].([]any)[0].(map[string]any)
		if refused["location"] != location {
			t.Errorf("%.300s: %v, want a refusal of %q", body, refused, location)
		}
	}
	created := h.send("POST", "applications", with(`,"env":[{"key":"A","value":"1"}],"probe":{"http_get":{"path":"/up","port":8080,"headers":[{"name":"X","value":"y"}]}}`), 201)
	h.send("POST", "applications", strings.Replace(whole, `"web"`, `"api"`, 1), 201)
	app := "applications/" + created["id"].(string)
	for query, first := range map[string]string{"": "api", "?sort_field=name&sort_order=desc": "web", "?sort_field=created_at&sort_order=asc": "web", "?page_size=1&page_num=2": "web"} {
		if all := h.send("GET", "applications"+query, "", 200)["data"].([]any); all[0].(map[string]any)["name"] != first {
			t.Errorf("%s: %v, want %s first", query, all, first)
		}
	}
	version := h.send("GET", app+"/versions", "", 200)["data"].([]any)[0].(map[string]any)["id"].(string)
	if v := h.send("GET", app+"/versions/"+version, "", 200); v["port"] != 8080. {
		t.Errorf("version %v", v)
	}
	for _, path := range []string{app, app + "/status", app + "/versions/" + version + "/status", app + "/packet_filter", app + "/traffics"} {
		h.send("GET", path, "", 200)
	}
	source := func(n int, one string) string {
		return `{"is_enabled":true,"settings":[` + strings.TrimSuffix(strings.Repeat(one+",", n), ",") + `]}`
	}
	for _, c := range []struct {
		status             int
		method, path, body string
	}{
		{400, "GET", "applications?sort_field=size", ""},
		{400, "GET", "applications?color=red", ""},
		{400, "GET", app + "?all=1", ""},
		{404, "GET", "applications/none/status", ""},
		{404, "GET", "applications/none/packet_filter", ""},
		{404, "GET", "applications/none/versions", ""},
		{404, "GET", app + "/versions/none", ""},
		{404, "GET", app + "/versions/none/status", ""},
		{404, "DELETE", app + "/versions/none", ""},
		{404, "PATCH", "applications/none", `{"port":8081}`},
		{404, "PUT", "applications/none/traffics", `[{"is_latest_version":true,"percent":100}]`},
		{404, "PATCH", "applications/none/packet_filter", source(1, `{"from_ip":"192.0.2.0","from_ip_prefix_length":24}`)},
		{400, "PUT", app + "/traffics", `[]`},
		{400, "PUT", app + "/traffics", `[{"percent":100}]`},
		{400, "PUT", app + "/traffics", `[{"version_name":"none","percent":100}]`},
		{400, "PUT", app + "/traffics", `[{"is_latest_version":true,"percent":50},{"is_latest_version":true,"percent":50}]`},
		{400, "PATCH", app + "/packet_filter", source(1, `{"from_ip":"::1","from_ip_prefix_length":24}`)},
		{400, "PATCH", app, `{"components":[{` + component + `,` + image(`,"action":"keep"`) + `}]}`},
		{200, "PATCH", app, `{"port":8081,"all_traffic_available":true}`},
		{204, "DELETE", app + "/versions/" + version, ""},
	} {
		h.send(c.method, c.path, c.body, c.status)
	}
	for i := 2; i < maxApplications; i++ {
		h.send("POST", "applications", strings.Replace(whole, `"web"`, `"web`+strings.Repeat("x", i)+`"`, 1), 201)
	}
	h.send("POST", "applications", strings.Replace(whole, `"web"`, `"more"`, 1), 409)
}
