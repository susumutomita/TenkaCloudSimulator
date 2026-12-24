package cloudsql

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const project = "/sqladmin/v1/projects/tenkacloud-local"

func TestInstancesWaitForADatabaseServer(t *testing.T) {
	directory := t.TempDir()
	subject := "owner"
	var engine *Engine
	open := func() (stop func()) {
		t.Helper()
		store, err := core.New(filepath.Join(directory, "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		if engine, err = New(store.Database(), Config{Project: "tenkacloud-local", Owner: "owner", Regions: []string{"us-central1", "us-east1"},
			Subject: func(context.Context) (string, bool) { return subject, true },
			Network: func(_ *sql.Tx, name string) (bool, error) { return strings.HasSuffix(name, "/default"), nil }}); err != nil {
			t.Fatal(err)
		}
		return func() { store.Close() }
	}
	stop := open()
	defer func() { stop() }()
	// call checks that the reply, whose members are in a fixed order, has the parts.
	call := func(method, path, body string, code int, parts ...string) string {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		for _, part := range parts {
			if !strings.Contains(w.Body.String(), part) {
				t.Fatalf("%s %s: no %s in %s", method, path, part, w.Body)
			}
		}
		return w.Body.String()
	}
	operation := func(reply string) string {
		t.Helper()
		var op struct{ Name string }
		if err := json.Unmarshal([]byte(reply), &op); err != nil || op.Name == "" {
			t.Fatal(err, reply)
		}
		return project + "/operations/" + op.Name
	}

	instance, tier := project+"/instances/orders", `"tier":"db-custom-1-3840"`
	created := operation(call("POST", project+"/instances", `{"name":"orders","databaseVersion":"POSTGRES_15","rootPassword":"root-secret","settings":{`+tier+`,
		"userLabels":{"team":"red","stage":"test"},"ipConfiguration":{"authorizedNetworks":[{"value":"0.0.0.0/0"}]}}}`, 200, `"operationType":"CREATE"`, `"status":"PENDING"`, noServer))
	call("GET", instance, "", 200, `"state":"PENDING_CREATE"`, `"edition":"ENTERPRISE"`, `"region":"us-central1"`, `"settingsVersion":"1"`, `"connectionName":"tenkacloud-local:us-central1:orders"`)

	// A patch merges objects and maps, replaces lists and removes what is null.
	call("PATCH", instance, `{"settings":{"settingsVersion":"1","deletionProtectionEnabled":true,"userLabels":{"stage":null},"databaseFlags":[{"name":"log_connections","value":"on"}],
		"ipConfiguration":{"ipv4Enabled":false,"privateNetwork":"projects/tenkacloud-local/global/networks/default","authorizedNetworks":[]}}}`, 200, `"operationType":"UPDATE"`, `"status":"DONE"`, storedOnly)
	if reply := call("GET", instance, "", 200, `"settingsVersion":"2"`, tier, `"userLabels":{"team":"red"}`, `"ipv4Enabled":false`, `"value":"on"`); strings.Contains(reply, "0.0.0.0") {
		t.Fatal("the authorized network is still there", reply)
	}
	call("PATCH", instance, `{"settings":{"settingsVersion":"1"}}`, 412, "conditionNotMet")
	call("PATCH", instance, `{"settings":{"dataDiskSizeGb":"x"}}`, 400, "instance.settings.dataDiskSizeGb must be a 64-bit integer.")
	call("DELETE", instance, "", 400, "protected")

	// What needs the server waits, and deleting it ends the operation that waits.
	waiting := operation(call("POST", instance+"/databases", `{"name":"app/one"}`, 200, `"operationType":"CREATE_DATABASE"`, `"status":"PENDING"`))
	call("POST", instance+"/databases", `{"name":"app/one"}`, 409, "alreadyExists")
	call("GET", instance+"/databases/app%2Fone", "", 200, `"charset":"UTF8"`, `"collation":"en_US.UTF8"`, `/databases/app%2Fone"`)
	user := call("POST", instance+"/users", `{"name":"web","password":"user-secret"}`, 200, `"operationType":"CREATE_USER"`, `"status":"PENDING"`)
	user += call("GET", instance+"/users", "", 200, `"name":"web"`, `"type":"BUILT_IN"`)
	call("POST", instance+"/backupRuns", `{"description":"before"}`, 200, `"BACKUP_VOLUME"`, `"PENDING"`)
	call("POST", instance+"/backupRuns", `{"description":"after"}`, 200)
	token := func(path string) string {
		t.Helper()
		var page struct{ NextPageToken string }
		if err := json.Unmarshal([]byte(call("GET", path+"maxResults=1", "", 200, `"nextPageToken"`)), &page); err != nil {
			t.Fatal(err)
		}
		return "pageToken=" + page.NextPageToken
	}
	runs, operations := token(instance+"/backupRuns?"), token(project+"/operations?instance=orders&")
	call("GET", instance+"/backupRuns?"+runs, "", 200, `"description":"before"`, `"status":"ENQUEUED"`)
	call("GET", project+"/operations?instance=orders&"+operations, "", 200, `"CREATE_USER"`)

	// A MySQL instance keeps no null of a new object, and takes no token of another list.
	mysql := project + "/instances/mysql"
	call("POST", project+"/instances", `{"name":"mysql","databaseVersion":"MYSQL_8_4","settings":{"tier":"db-perf-optimized-N-2","userLabels":{"stage":null}}}`, 200, `"PENDING"`)
	call("PATCH", mysql, `{"settings":{"userLabels":{"stage":null}}}`, 200)
	call("POST", mysql+"/databases", `{"name":"app"}`, 200, `"CREATE_DATABASE"`)
	call("POST", mysql+"/users", `{"name":"web","password":"user-secret"}`, 400, "needs a host")
	call("POST", mysql+"/users", `{"name":"web","host":"10.0.0.%","password":"user-secret"}`, 200, `"CREATE_USER"`)
	call("GET", mysql+"/backupRuns?"+runs, "", 400, "pageToken")
	call("GET", project+"/operations?instance=mysql&"+operations, "", 400, "pageToken")
	call("GET", project+"/operations?"+operations, "", 400, "pageToken")

	// Everything is still there after a restart.
	stop()
	stop = open()
	if reply := call("GET", mysql, "", 200, `"edition":"ENTERPRISE_PLUS"`, `"settingsVersion":"2"`, `"PENDING_CREATE"`); strings.Contains(reply, "stage") {
		t.Fatal("a null became a label", reply)
	}
	call("GET", mysql+"/databases/app", "", 200, `"charset":"utf8mb4"`, `"collation":"utf8mb4_0900_ai_ci"`)
	user += call("GET", mysql+"/users/web?host=10.0.0.%25", "", 200, `"host":"10.0.0.%"`)
	call("GET", waiting, "", 200, `"status":"PENDING"`)

	call("DELETE", instance+"/databases/app%2Fone", "", 200, `"DELETE_DATABASE"`, `"DONE"`)
	call("GET", waiting, "", 200, `"status":"DONE"`, `"code":"WITHDRAWN"`)
	call("DELETE", instance+"/users?name=web", "", 200, `"DELETE_USER"`)
	call("GET", instance+"/users/web", "", 404)
	if err := filepath.WalkDir(directory, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			content, _ := os.ReadFile(path)
			user += string(content)
		}
		return err
	}); err != nil || strings.Contains(user, "-secret") {
		t.Fatal("a password was kept or returned", err)
	}

	// Refusals name their reason and change nothing.
	plus := `{"name":"plus","databaseVersion":"POSTGRES_16","settings":{` + tier + `}}`
	call("POST", project+"/instances", plus, 400, "for the ENTERPRISE_PLUS edition")
	call("POST", project+"/instances", strings.Replace(plus, `"settings":{`, `"settings":{"dataCacheConfig":{},`, 1), 400, "instance.settings.dataCacheConfig is not supported")
	call("PATCH", instance, `{"settings":{"Tier":"db-f1-micro"}}`, 400, "instance.settings.Tier is not supported")
	call("POST", instance+"/restart", "", 501)
	subject = "somebody"
	call("GET", instance, "", 403, "cloudsql.instances.get")
	call("GET", "/sqladmin/v1/flags?databaseVersion=MYSQL_8_4", "", 200, `"name":"general_log"`)
	subject = "owner"

	call("PATCH", instance, `{"settings":{"deletionProtectionEnabled":false}}`, 200)
	call("DELETE", instance, "", 200, `"operationType":"DELETE"`)
	call("GET", created, "", 200, `"status":"DONE"`, `"code":"WITHDRAWN"`)
	call("GET", instance, "", 404, "instanceDoesNotExist")
	if reply := call("GET", project+"/operations?instance=orders", "", 200, `"kind":"sql#operationsList"`); strings.Contains(reply, "PENDING") {
		t.Fatal("an operation still waits for a deleted instance", reply)
	}
}
