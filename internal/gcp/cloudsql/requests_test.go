package cloudsql

import (
	"context"
	"database/sql"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// The limits that Cloud SQL sets for an instance and for what is in it.
func TestResourcesAreChecked(t *testing.T) {
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	e, err := New(store.Database(), Config{Project: "tenkacloud-local", Owner: "owner", Regions: []string{"us-central1", "us-east1"},
		Subject: func(context.Context) (string, bool) { return "owner", true },
		Network: func(_ *sql.Tx, name string) (bool, error) { return strings.HasSuffix(name, "/default"), nil }})
	if err != nil {
		t.Fatal(err)
	}
	send := func(code int, method, path, body, want string) string {
		t.Helper()
		r, w := httptest.NewRequest(method, path, strings.NewReader(body)), httptest.NewRecorder()
		r.Header.Set("Content-Type", "application/json")
		if e.ServeHTTP(w, r); w.Code != code || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s %s %.400s: %d %.500s, want %d with %s", method, path, body, w.Code, w.Body, code, want)
		}
		return w.Body.String()
	}
	const instances, small = project + "/instances", `"tier":"db-f1-micro"`
	with := func(version, settings string) string {
		return `{"name":"one","databaseVersion":"` + version + `","settings":{` + settings + `}}`
	}
	pg := func(settings string) string { return with("POSTGRES_15", small+","+settings) }
	const network, recovery = "projects/tenkacloud-local/global/networks/", `"enabled":true,"pointInTimeRecoveryEnabled":true`
	for body, want := range map[string]string{
		`{"name":"one","databaseVersion":"POSTGRES_15","instanceType":"READ_REPLICA_INSTANCE"}`:           "the simulator has no replicas",
		`{"name":"one","databaseVersion":"POSTGRES_15","project":"other"}`:                                "must be the project of the request.",
		`{"name":"One","databaseVersion":"POSTGRES_15"}`:                                                  "instance.name must have lowercase letters",
		`{"name":"one","databaseVersion":"SQLSERVER_2022_EXPRESS"}`:                                       "instance.databaseVersion must be a MySQL version",
		`{"name":"one","databaseVersion":"POSTGRES_15","region":"asia-east1"}`:                            "instance.region must be us-central1 or us-east1",
		`{"name":"one","databaseVersion":"POSTGRES_15","rootPassword":""}`:                                "A password must be a text of 1 to 1024 bytes.",
		with("POSTGRES_11", `"edition":"ENTERPRISE_PLUS"`):                                                "POSTGRES_11 has no Enterprise Plus edition.",
		with("POSTGRES_15", `"tier":"db-custom-3-3840"`):                                                  "Invalid settings.tier",
		pg(`"dataDiskSizeGb":"9"`):                                                                        "settings.dataDiskSizeGb must be from 10 to 3054",
		pg(`"dataDiskSizeGb":"20","storageAutoResizeLimit":"15"`):                                         "storageAutoResizeLimit must be 0 or from the disk size",
		pg(`"locationPreference":{"zone":"us-east1-b"}`):                                                  "needs a zone of the region of the instance",
		pg(`"maintenanceWindow":{"day":8,"hour":1}`):                                                      "needs a day from 1 to 7",
		pg(`"databaseFlags":[{"name":"general_log","value":"on"}]`):                                       "does not support the database flag",
		pg(`"databaseFlags":[{"name":"log_duration","value":"on"},{"name":"log_duration","value":"on"}]`): "appears twice.",
		pg(`"databaseFlags":[{"name":"work_mem","value":"1"}]`):                                           "is not one that flags.list allows.",
		pg(`"databaseFlags":[{"name":"log_statement","value":"some"}]`):                                   "is not one that flags.list allows.",
		pg(`"userLabels":{"Team":"a"}`):                                                                   "A key and a value of settings.userLabels",
		pg(`"backupConfiguration":{"startTime":"25:00"}`):                                                 "24 hour format HH:MM.",
		pg(`"backupConfiguration":{"enabled":true,"binaryLogEnabled":true}`):                              "binaryLogEnabled is for MySQL only.",
		pg(`"backupConfiguration":{"pointInTimeRecoveryEnabled":true}`):                                   "need backupConfiguration.enabled.",
		pg(`"availabilityType":"REGIONAL"`):                                                               "A REGIONAL instance needs automated backups",
		pg(`"backupConfiguration":{` + recovery + `,"transactionLogRetentionDays":8}`):                    "transactionLogRetentionDays must be from 1 to 7",
		pg(`"backupConfiguration":{"enabled":true,"backupRetentionSettings":{"retainedBackups":366}}`):    "retainedBackups must be from 1 to 365.",
		pg(`"ipConfiguration":{"privateNetwork":"default"}`):                                              "must have the form projects/PROJECT/global/networks/NETWORK.",
		pg(`"ipConfiguration":{"privateNetwork":"` + network + `none"}`):                                  "is not a VPC network of the simulator.",
		pg(`"ipConfiguration":{"ipv4Enabled":false}`):                                                     "needs ipConfiguration.ipv4Enabled or a privateNetwork.",
		pg(`"ipConfiguration":{"authorizedNetworks":[{"value":"10.0.0.0/8"}]}`):                           "not in the RFC 1918 ranges.",
	} {
		send(400, "POST", instances, body, want)
	}

	send(200, "POST", instances, with("POSTGRES_15", `"tier":"db-custom-2-7680","availabilityType":"REGIONAL","dataDiskSizeGb":"20",
		"backupConfiguration":{`+recovery+`,"startTime":"03:00","backupRetentionSettings":{"retainedBackups":7}},
		"locationPreference":{"zone":"us-central1-a","secondaryZone":"us-central1-b"},"maintenanceWindow":{"day":7,"hour":3,"updateTrack":"stable"},
		"databaseFlags":[{"name":"work_mem","value":"64"},{"name":"pgaudit.log","value":"all, -misc"},{"name":"log_statement","value":"ddl"}],
		"ipConfiguration":{"privateNetwork":"`+network+`default"}`), `"PENDING"`)
	send(200, "POST", instances, `{"name":"two","databaseVersion":"MYSQL_5_7","settings":{`+small+`,"databaseFlags":[{"name":"long_query_time","value":"0.5"},{"name":"log_output","value":"FILE,TABLE"}]}}`, `"PENDING"`)
	send(409, "POST", instances, pg(`"pricingPlan":"PER_USE"`), "instanceAlreadyExists")
	const one, two = instances + "/one", instances + "/two"
	for _, step := range []struct {
		code                     int
		method, path, body, want string
	}{
		{200, "GET", instances, "", `"kind":"sql#instancesList"`},
		{200, "GET", project + "/tiers", "", `"tier":"db-perf-optimized-N-128"`},
		{400, "GET", instances + "?maxResults=x", "", "maxResults must be a positive integer."},
		{400, "GET", instances + "?why=1", "", "is repeated or not supported by this method"},
		{400, "GET", instances, "{}", "The request body must be empty."},
		{400, "GET", "/sqladmin/v1/flags?databaseVersion=X", "", "is not a version that the simulator knows."},
		{404, "GET", project + "/operations/none", "", "operationDoesNotExist"},
		{400, "PATCH", one, `{"region":"us-east1"}`, "The name and the region of an instance cannot be changed."},
		{400, "PATCH", one, `{"databaseVersion":"POSTGRES_16"}`, "a version upgrade needs the database server."},
		{400, "PATCH", one, `{"rootPassword":"x"}`, "rootPassword is for the creation of an instance only."},
		{400, "PATCH", one, `{"settings":{"dataDiskSizeGb":"10"}}`, "it cannot shrink or change its type."},
		{400, "PATCH", one, `{"settings":{"ipConfiguration":{"privateNetwork":null}}}`, "it cannot be removed."},
		{400, "PATCH", one, `[]`, "invalid"},
		{400, "POST", one + "/databases", `{"name":".."}`, "database.name must have 1 to 64 printable characters"},
		{400, "POST", one + "/databases", `{"name":"Postgres"}`, "creates the database Postgres itself."},
		{400, "POST", one + "/databases", `{"name":"app","charset":"LATIN1"}`, "than UTF8 and en_US.UTF8 for PostgreSQL."},
		{400, "POST", one + "/databases", `{"name":"app","instance":"two"}`, "must be those of the path."},
		{400, "POST", two + "/databases", `{"name":"app","charset":"utf8mb4","collation":"latin1_bin"}`, "must be a collation of database.charset."},
		{200, "POST", two + "/databases", `{"name":"app"}`, `"CREATE_DATABASE"`},
		{200, "GET", two + "/databases/app", "", `"collation":"utf8_general_ci"`},
		{400, "POST", one + "/users", `{"name":""}`, "user.name must have 1 to 63 printable characters."},
		{400, "POST", one + "/users", `{"name":"postgres"}`, "creates the user postgres itself."},
		{400, "POST", one + "/users", `{"name":"web","host":"%"}`, "A PostgreSQL user has no host."},
		{400, "DELETE", one + "/users", "", "Name the user with the query parameter name."},
		{400, "POST", one + "/backupRuns", `{"description":"` + strings.Repeat("x", 1025) + `"}`, "at most 1024 bytes"},
	} {
		send(step.code, step.method, step.path, step.body, step.want)
	}
}
