package functions

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/datatest"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

const (
	management = "2025-05-01"
	site       = "/app-1.azurewebsites.net"
	scm        = "/app-1.scm.azurewebsites.net/api/"
	resource   = datatest.Group + "/providers/Microsoft.Web/sites/app-1"
	version    = "?api-version=" + management
)

var interpreter = sync.OnceValues(func() (*pythonruntime.Runtime, error) { return pythonruntime.New(context.Background()) })

func python(context.Context) (*pythonruntime.Runtime, error) { return interpreter() }

func functionApp(more map[string]any) map[string]any {
	properties := map[string]any{"siteConfig": map[string]any{"linuxFxVersion": arm.FunctionRuntime}}
	for name, value := range more {
		properties[name] = value
	}
	return map[string]any{"location": "eastus", "kind": "functionapp,linux", "properties": properties}
}

func newHost(t *testing.T) *datatest.Host {
	t.Helper()
	h := datatest.NewIn(t, ResourceType, func(db *sql.DB, cfg dataplane.Config, catalog *arm.Engine) (http.Handler, error) {
		return New(db, Config{Config: cfg, Catalog: catalog, Python: python, Account: "account1"})
	})
	h.Resource(management, "app-1", functionApp(nil))
	return h
}

// archive makes a package of names and contents.
func archive(t *testing.T, files ...string) string {
	t.Helper()
	var data bytes.Buffer
	z := zip.NewWriter(&data)
	for i := 0; i < len(files); i += 2 {
		f, err := z.Create(files[i])
		if err == nil {
			_, err = f.Write([]byte(files[i+1]))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return data.String()
}

const plain = `{"version": "2.0"}`

const web = `
import asyncio, json, logging, os
import azure.functions as func

app = func.FunctionApp(http_auth_level=func.AuthLevel.ANONYMOUS)
logging.info("loaded with %s", os.environ.get("COLOR"))

@app.route(route="items/{id:int}", methods=["GET", "POST"])
async def items(req: func.HttpRequest, context: func.Context) -> func.HttpResponse:
    await asyncio.sleep(0.01)
    logging.warning("item %s", req.route_params["id"])
    body = {"id": req.route_params["id"], "q": req.params.get("q"), "color": os.environ.get("COLOR"), "body": req.get_body().decode(),
            "secrets": [name for name in req.headers if "token" in name.lower() or name.lower() in ("authorization", "cookie")]}
    return func.HttpResponse(json.dumps(body), status_code=201, mimetype="application/json", headers={"Set-Cookie": "a=b", "ETag": "x"})

@app.route(route="items/{*rest}")
def rest(req):
    return "rest " + req.route_params["rest"]

@app.route()
def fails(req):
    raise ValueError("on purpose")

@app.route()
def nothing(req):
    pass
`

// An app is deployed, called and read, and every step keeps to its owner.
func TestHTTPFunctions(t *testing.T) {
	h := newHost(t)
	h.Want("GET "+site+"/api/items/1", "", 404, "no enabled HTTP function")
	h.Want("GET "+site+"/", "", 200)
	h.Want("POST "+scm+"zipdeploy", archive(t, "host.json", plain, "function_app.py", web), 200)

	w := h.Call("POST "+site+"/api/items/7?q=a&q=b", "text", "Authorization: Bearer x", "X-Simulator-Token: y", "Cookie: z=1")
	datatest.Check(t, "items", w, 201, `"id": "7"`, `"q": "a,b"`, `"color": null`, `"body": "text"`, `"secrets": []`)
	if w.Header().Get("Set-Cookie") != "" || w.Header().Get("ETag") != "x" || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") || !strings.Contains(w.Header().Get("Content-Security-Policy"), "sandbox") {
		t.Fatal(w.Header())
	}
	h.Want("GET "+site+"/API/Items/x/y", "", 200, "rest x/y")
	h.Want("DELETE "+site+"/api/items/7", "", 200, "rest 7")
	h.Want("GET "+site+"/api/nothing", "", 204)
	if w := h.Want("GET "+site+"/api/fails", "", 500); w.Body.Len() != 0 {
		t.Fatal(w.Body)
	}
	h.Want("GET "+site+"/admin/functions", "", 501)

	h.Want("GET "+scm+"vfs/LogFiles/Application/Functions/Function/", "", 200, "fails", "items", "nothing", "rest")
	var files []struct{ Name string }
	if err := json.Unmarshal(h.Want("GET "+scm+"vfs/LogFiles/Application/Functions/Function/fails/", "", 200).Body.Bytes(), &files); err != nil || len(files) != 1 {
		t.Fatal(err, files)
	}
	h.Want("GET "+scm+"vfs/LogFiles/Application/Functions/Function/fails/"+files[0].Name, "", 200,
		"[Information] Executing 'Functions.fails'", "Traceback", "function_app.py", "ValueError: on purpose", "[Error] Executed 'Functions.fails' (Failed")

	// The code sees new settings, and a restart of the simulator loses nothing.
	if w := h.Manage("PUT", resource+"/config/appsettings"+version, map[string]any{"properties": map[string]any{"COLOR": "blue", "AzureWebJobs.rest.Disabled": "true"}}); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	h.Restart()
	h.Want("GET "+site+"/api/items/1", "", 201, `"color": "blue"`)
	h.Want("GET "+site+"/api/items/x", "", 404)
	datatest.Check(t, "list", h.Manage("GET", resource+"/functions"+version, nil), 200, `"fails"`, `"invoke_url_template":"https://app-1.azurewebsites.net/api/items/{id:int}"`, `"isDisabled":true`)
	datatest.Check(t, "deployments", h.Manage("GET", resource+"/deployments"+version, nil), 200, `"active":true`, `"status":4`)

	h.Manage("POST", resource+"/stop"+version, nil)
	h.Want("GET "+site+"/api/items/1", "", 403, "stopped")
	h.Manage("POST", resource+"/start"+version, nil)
	h.Want("GET "+site+"/api/items/1", "", 201)

	for subject, status := range map[string]int{"other": 403, "": 401} {
		h.Subject = subject
		h.Want("GET "+site+"/api/items/1", "", status)
		h.Want("POST "+scm+"zipdeploy", "x", status)
	}
	h.Subject = "owner"
	h.Delete(management, "app-1")
	h.Want("GET "+site+"/api/items/1", "", 404)
	var left int
	if err := h.DB().QueryRow("SELECT (SELECT count(*) FROM azure_function_apps)+(SELECT count(*) FROM azure_functions)+(SELECT count(*) FROM azure_function_runs)+(SELECT count(*) FROM azure_function_deployments)").Scan(&left); err != nil || left != 0 {
		t.Fatal(left, err)
	}
}

// A package that cannot run here is refused, and the code before it stays.
func TestRefusedPackages(t *testing.T) {
	h := newHost(t)
	function := func(binding string) string {
		return fmt.Sprintf(`{"bindings": [%s, {"type": "http", "direction": "out", "name": "$return"}]}`, binding)
	}
	const code = "def main(req): return 'old'"
	anonymous := function(`{"type": "httpTrigger", "authLevel": "anonymous", "name": "req", "route": "old"}`)
	h.Want("POST "+scm+"zipdeploy?isAsync=true", archive(t, "host.json", plain, "old/function.json", anonymous, "old/__init__.py", code), 202)
	for name, files := range map[string][]string{
		"no host.json":        {"function_app.py", web},
		`"version": "2.0"`:    {"host.json", `{"version": "1.0"}`, "function_app.py", web},
		"concurrency":         {"host.json", `{"version": "2.0", "concurrency": {}}`, "function_app.py", web},
		"no function":         {"host.json", plain, "main.py", ""},
		"local.settings.json": {"host.json", plain, "function_app.py", web, "local.settings.json", "{}"},
		"safe path":           {"host.json", plain, "function_app.py", web, "../x.py", ""},
		"only Python files":   {"host.json", plain, "function_app.py", web, "data.bin", ""},
		"installs no":         {"host.json", plain, "function_app.py", web, "requirements.txt", "azure-functions\nrequests==2\n"},
		"needs a key":         {"host.json", plain, "f/function.json", function(`{"type": "httpTrigger", "name": "req"}`), "f/__init__.py", code},
		"blobTrigger":         {"host.json", plain, "f/function.json", function(`{"type": "blobTrigger", "name": "req"}`), "f/__init__.py", code},
		"webHookType":         {"host.json", plain, "f/function.json", function(`{"type": "httpTrigger", "authLevel": "anonymous", "name": "req", "webHookType": "x"}`), "f/__init__.py", code},
		"regex":               {"host.json", plain, "f/function.json", function(`{"type": "httpTrigger", "authLevel": "anonymous", "name": "req", "route": "{id:regex(x)}"}`), "f/__init__.py", code},
		"no script":           {"host.json", plain, "f/function.json", anonymous},
		"SyntaxError":         {"host.json", plain, "function_app.py", "def"},
	} {
		h.Want("POST "+scm+"zipdeploy", archive(t, files...), 400, name)
	}
	h.Want("POST "+scm+"zipdeploy", archive(t, "host.json", plain, "function_app.py", strings.Replace(web, "http_auth_level=func.AuthLevel.ANONYMOUS", "", 1)), 400, "needs a key")
	h.Want("POST "+scm+"zipdeploy", strings.Repeat("x", maxPackage+1), 413)
	h.Want("GET "+site+"/api/old", "", 200, "old")

	settings := func(name, value string) int {
		return h.Manage("PATCH", resource+version, map[string]any{"properties": map[string]any{"siteConfig": map[string]any{"appSettings": []any{map[string]any{"name": name, "value": value}}}}}).Code
	}
	for name, value := range map[string]string{"AzureWebJobsStorage": "DefaultEndpointsProtocol=https;AccountName=a;AccountKey=eA==", "X": "@Microsoft.KeyVault(SecretUri=https://v.vault.azure.net/secrets/s)",
		"FUNCTIONS_WORKER_RUNTIME": "node", "bad name": "x", "LARGE": strings.Repeat("x", maxSettingBytes)} {
		if status := settings(name, value); status != 400 {
			t.Errorf("%s: %d", name, status)
		}
	}
	if settings("COLOR", "red") != 200 || h.Manage("PUT", resource+version, functionApp(nil)).Code != 200 {
		t.Fatal("the app cannot be changed")
	}
	datatest.Check(t, "settings", h.Manage("POST", resource+"/config/appsettings/list"+version, nil), 200, `"COLOR":"red"`)
	if h.Manage("GET", resource+version, nil).Code != 200 || strings.Contains(h.Manage("GET", resource+version, nil).Body.String(), "red") {
		t.Fatal("the app shows its settings")
	}
}

// The routes follow the precedence and the constraints of ASP.NET.
func TestRoutes(t *testing.T) {
	a := &app{hostFile: host{Prefix: "v1/api"}}
	for _, text := range []string{"items/{id}", "items/new", "items/{id:int:range(5,9)}", "items/{*rest}", "users/{name:alpha:length(2,4)?}"} {
		a.functions = append(a.functions, &function{Name: "f", Bindings: []map[string]any{{"type": "httpTrigger", "route": text}}})
	}
	for path, want := range map[string]string{"v1/api/items/NEW": "items/new", "V1/api/items/7": "items/{id:int:range(5,9)}", "v1/api/items/4": "items/{id}", "v1/api/items": "items/{*rest}",
		"v1/api/items/a/b": "items/{*rest}", "v1/api/users": "users/{name:alpha:length(2,4)?}", "v1/api/users/abc/": "users/{name:alpha:length(2,4)?}", "v1/api/users/abcde": "", "api/items/7": "", "v1/api": ""} {
		got := ""
		if f, _ := a.find("GET", strings.Split(path, "/")); f != nil {
			got = member(f.trigger(), "route")
		}
		if got != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
	}
}
