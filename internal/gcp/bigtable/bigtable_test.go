package bigtable

import (
	"context"
	"encoding/base64"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// TestRowsLiveInTables follows one table from its instance to its deletion.
// Bytes are written as {text} in the requests.
func TestRowsLiveInTables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	subject, now := "owner", time.UnixMilli(1_800_000_000_000)
	var engine *Engine
	open := func() *core.Store {
		store, err := core.New(path)
		if err != nil {
			t.Fatal(err)
		}
		engine, err = New(store.Database(), Config{Project: "local-project", Owner: "owner", Zones: []string{"us-central1-a", "us-east1-b"},
			Subject: func(context.Context) (string, bool) { return subject, true }, Now: func() time.Time { return now }})
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	store := open()
	bytesOf := regexp.MustCompile(`\{([^{}":]+)\}`)
	encoded := func(text string) string {
		return bytesOf.ReplaceAllStringFunc(text, func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s[1 : len(s)-1])) })
	}
	call := func(method, path, body string, code int, parts ...string) string {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(encoded(body)))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		rest := w.Body.String()
		for _, part := range parts { // in this order
			_, after, found := strings.Cut(rest, encoded(part))
			if !found {
				t.Fatalf("%s %s: %q is not at its place in %s", method, path, part, w.Body)
			}
			rest = after
		}
		return w.Body.String()
	}
	const admin, project = "/bigtableadmin/v2/", "projects/local-project"
	const instance, table = project + "/instances/orders-1", project + "/instances/orders-1/tables/events"
	const rows = "/bigtable/v2/" + table
	const create = `{"instanceId":"orders-1","instance":{"displayName":"Orders"},"clusters":{"orders-c1":{"location":"projects/local-project/locations/us-central1-a","serveNodes":1}}}`

	subject = "other"
	call("POST", admin+project+"/instances", create, 403, "bigtable.instances.create")
	call("POST", rows+":readRows", `{}`, 403, "bigtable.tables.readRows") // before the table is looked for
	subject = "owner"
	operation := call("POST", admin+project+"/instances", create, 200, `"done":true`, `"metadata"`, `"response"`, `"READY"`)
	name := regexp.MustCompile(`"name":"(operations/[^"]+)"`).FindStringSubmatch(operation)[1]
	call("GET", admin+name, "", 200, `"done":true`)
	call("PATCH", admin+instance+"/appProfiles/default?updateMask=description", `{"description":"d"}`, 200, `UpdateAppProfileMetadata"}`, `"allowTransactionalWrites":true`)
	call("POST", admin+instance+"/tables", `{"tableId":"events","table":{"deletionProtection":true,"columnFamilies":{"keep":{},"last":{"gcRule":{"union":{"rules":[{"maxNumVersions":2},{"maxAge":"60s"}]}}}}}}`, 200, `"maxAge":"60s"`)

	// Rows are in the order of their bytes, cells newest first, and the rule of
	// the family "last" hides the third version.
	set := func(family, stamp, value string) string {
		return `{"setCell":{"familyName":"` + family + `","columnQualifier":"{q}","timestampMicros":"` + stamp + `","value":"{` + value + `}"}}`
	}
	call("POST", rows+":mutateRow", `{"rowKey":"{b}","mutations":[`+set("last", "1799999998000000", "v1")+`,`+set("last", "1799999999000000", "v2")+`,`+set("last", "-1", "v3")+`]}`, 200)
	call("POST", rows+":mutateRows", `{"entries":[{"rowKey":"{`+"\xff"+`}","mutations":[`+set("keep", "1000", "z")+`]},{"rowKey":"{a}","mutations":[`+set("keep", "1000", "x")+`,`+set("gone", "1000", "x")+`]},{"rowKey":"{B}","mutations":[`+set("keep", "0", "y\n")+`]}]}`, 200,
		`"index":"0","status":{"code":0}`, `"index":"1","status":{"code":5`, `"index":"2","status":{"code":0}`)
	all := call("POST", rows+":readRows", `{}`, 200, `"rowKey":"{B}"`, `"commitRow":true`, `"rowKey":"{b}"`, `"value":"{v3}"`, `"value":"{v2}","commitRow":true`, "\"rowKey\":\"{\xff}\"")
	if strings.Contains(all, encoded("{v1}")) || strings.Contains(all, encoded(`"rowKey":"{a}"`)) {
		t.Fatalf("garbage or a refused entry was read: %s", all)
	}
	filter := `{"rows":{"rowRanges":[{"startKeyOpen":"{B}"}]},"rowsLimit":"1","filter":{"chain":{"filters":[{"valueRegexFilter":"{\C[12]}"},{"cellsPerColumnLimitFilter":1}]}}}`
	if one := call("POST", rows+":readRows", filter, 200, `"rowKey":"{b}"`, `"value":"{v2}"`); strings.Contains(one, encoded("{v3}")) {
		t.Fatalf("the filter passed another value: %s", one)
	}
	call("POST", rows+":readRows", `{"filter":{"rowSampleFilter":0.5}}`, 400, "rowSampleFilter is not supported")

	// Both ends of a row key bound the index, so no other row is scanned.
	query, args := keySpan([]byte("b")).query(1)
	var plan [4]string
	if err := store.Database().QueryRow("EXPLAIN QUERY PLAN "+query, args...).Scan(&plan[0], &plan[1], &plan[2], &plan[3]); err != nil || !strings.Contains(plan[3], "key>? AND key<?") {
		t.Fatalf("the plan is %q: %v", plan[3], err)
	}

	// A condition and a counter change one row at once.
	check := `{"rowKey":"{b}","predicateFilter":{"valueRegexFilter":"{v3}"},"trueMutations":[{"deleteFromFamily":{"familyName":"last"}},` + set("keep", "1000", "new") + `]}`
	call("POST", rows+":checkAndMutateRow", check, 200, `"predicateMatched":true`)
	call("POST", rows+":checkAndMutateRow", check, 200, `"predicateMatched":false`)
	count := `{"rowKey":"{b}","rules":[{"familyName":"last","columnQualifier":"","incrementAmount":"5"},{"familyName":"last","columnQualifier":"","incrementAmount":"-2"}]}`
	// An empty value is a value, and no counter.
	call("POST", rows+":readModifyWriteRow", `{"rowKey":"{b}","rules":[{"familyName":"last","columnQualifier":"","appendValue":""},{"familyName":"last","columnQualifier":"","incrementAmount":"1"}]}`, 400, "FAILED_PRECONDITION")
	call("POST", rows+":readModifyWriteRow", count, 200, `"timestampMicros":"1800000000000000"`, "\"value\":\"{\x00\x00\x00\x00\x00\x00\x00\x03}\"")

	// The rows are there after a restart, until their rule or a caller ends them.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = open()
	defer store.Close()
	call("POST", rows+":readRows", `{"rows":{"rowKeys":["{b}"]}}`, 200, `"value":"{new}"`, "\"value\":\"{\x00\x00\x00\x00\x00\x00\x00\x03}\",\"commitRow\":true")
	now = now.Add(61 * time.Second)
	call("POST", rows+":readRows", `{"rows":{"rowKeys":["{b}"]}}`, 200, `"value":"{new}","commitRow":true`)
	call("GET", rows+":sampleRowKeys", "", 200, `[{"offsetBytes":"`, `"rowKey":""}]`)
	call("DELETE", admin+instance, "", 400, "deletionProtection")
	call("PATCH", admin+table+"?updateMask=deletionProtection", `{}`, 200, `"done":true`)
	call("POST", admin+table+":dropRowRange", `{"rowKeyPrefix":"{b}"}`, 200)
	if left := call("POST", rows+":readRows", `{}`, 200, `"rowKey":"{B}"`); strings.Contains(left, encoded("{new}")) {
		t.Fatalf("a dropped row was read: %s", left)
	}
	call("DELETE", admin+instance, "", 200)
	call("POST", rows+":readRows", `{}`, 404, "NOT_FOUND")
	var cells int
	if err := store.Database().QueryRow("SELECT count(*) FROM gcp_bigtable_cells").Scan(&cells); err != nil || cells != 0 {
		t.Fatalf("%d cells are left: %v", cells, err)
	}
}
