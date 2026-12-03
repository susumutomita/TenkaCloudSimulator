package licensemanager

import (
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func execLicense(t *testing.T, db *sql.DB, stmt string, args ...any) {
	t.Helper()
	if _, err := db.Exec(stmt, args...); err != nil {
		t.Fatal(err)
	}
}

func durableRows(t *testing.T, db *sql.DB) []string {
	t.Helper()
	var result []string
	for _, q := range []string{
		"SELECT json_array(project,number,owner,hex(page_key)) FROM gcp_lm_projects ORDER BY project",
		"SELECT json_array(project,product) FROM gcp_lm_products ORDER BY project,product",
		"SELECT json_array(name,scope,product,month,hex(doc)) FROM gcp_lm_configurations ORDER BY name",
		"SELECT json_array(name,scope,target,verb,created,ended,hex(result)) FROM gcp_lm_operations ORDER BY name",
		"SELECT json_array(name) FROM gcp_lm_hidden_operations ORDER BY name",
		"SELECT json_array(scope,request_id,fingerprint,op,retain_until) FROM gcp_lm_requests ORDER BY scope, request_id",
	} {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				t.Fatal(err)
			}
			result = append(result, v)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return result
}
func openLicense(t *testing.T, path string) *core.Store {
	t.Helper()
	store, err := core.New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func TestRegionalEnrollmentRollbackAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "enrollment.db")
	store := openLicense(t, path)
	db := store.Database()
	now := time.Now().UTC()
	other := project(t, db, "project-two", "123456789222", "two", true, &now)
	op := other.req("POST", other.scope+"/configurations?configurationId=training", form(other.scope, "office-2021", 3), 200)["name"].(string)
	// A second configured project without explicit enrollment must not inherit the first project's products.
	u := project(t, db, "project-one", "123456789111", "one", false, &now)
	if u.h.Enabled() || len(u.h.Products()) != 0 {
		t.Fatal("new project inherited existing enrollment")
	}
	u.req("GET", u.scope+"/configurations", "", 403)
	before := durableRows(t, db)
	u.cfg.Enable = true
	u.cfg.Products = []string{"training-addon"}
	for _, tc := range []struct{ name, trigger string }{
		{"project-registration", "BEFORE INSERT ON gcp_lm_projects WHEN NEW.project='project-one'"},
		{"additional-product", "BEFORE INSERT ON gcp_lm_products WHEN NEW.product='training-addon'"},
	} {
		execLicense(t, db, "CREATE TRIGGER failed_enrollment "+tc.trigger+" BEGIN SELECT RAISE(ABORT,'registration unavailable'); END")
		e, err := New(db, u.cfg)
		if err == nil || e != nil || !reflect.DeepEqual(before, durableRows(t, db)) {
			t.Fatalf("%s exposed a partial project enrollment: %v", tc.name, err)
		}
		if other.req("GET", op, "", 200)["done"] != true {
			t.Fatal("unrelated operation lost")
		}
		execLicense(t, db, "DROP TRIGGER failed_enrollment")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = openLicense(t, path)
	got, err := New(store.Database(), u.cfg)
	if err != nil || !got.Enabled() || !reflect.DeepEqual(got.Products(), []string{"office-2021", "training-addon"}) {
		t.Fatalf("explicit retry failed to enroll both products: %v", err)
	}
}

func TestRegionalExpiredReceiptCleanupIsAtomic(t *testing.T) {
	for _, table := range []string{"gcp_lm_requests", "gcp_lm_operations"} {
		t.Run(table, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "receipts.db")
			store := openLicense(t, path)
			db := store.Database()
			now := time.Now().UTC()
			h := project(t, db, "project-one", "123456789111", "one", true, &now)
			list := h.scope + "/configurations"
			body := form(h.scope, "office-2021", 7)
			const rid = "a5118a43-6c96-41f0-a198-0b17fb368f9b"
			first := h.req("POST", list+"?configurationId=example&requestId="+rid, body, 200)["name"].(string)
			h.req("DELETE", first, "", 200)
			h.req("GET", first, "", 404)
			now = now.Add(time.Hour + time.Second)
			other := list + "?configurationId=second&requestId=" + rid
			req := form(h.scope, "local-training-product", 2)
			before := durableRows(t, db)
			execLicense(t, db, "CREATE TRIGGER failed_expiry BEFORE DELETE ON "+table+" BEGIN SELECT RAISE(ABORT,'expiry interrupted'); END")
			if got := h.req("POST", other, req, 500); len(got) != 1 || got["error"] == nil || !reflect.DeepEqual(before, durableRows(t, db)) {
				t.Fatal("failed expiry changed the old receipt, handle or configuration")
			}
			execLicense(t, db, "DROP TRIGGER failed_expiry")
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			store = openLicense(t, path)
			db = store.Database()
			h = project(t, db, "project-one", "123456789111", "one", false, &now)
			if !reflect.DeepEqual(before, durableRows(t, db)) {
				t.Fatal("restart lost the prior receipt")
			}
			next := h.req("POST", other, req, 200)["name"].(string)
			if next == first || h.req("POST", other, req, 200)["name"] != next {
				t.Fatal("unexpected reused or duplicate operation after retry")
			}
			h.req("GET", first, "", 404)
			if len(h.req("GET", list, "", 200)["configurations"].([]any)) != 2 {
				t.Fatal("expiry changed configuration cardinality")
			}
		})
	}
}

func TestRegionalStoredOperationCannotLeakAnotherResource(t *testing.T) {
	store := openLicense(t, filepath.Join(t.TempDir(), "operations.db"))
	db := store.Database()
	now := time.Now().UTC()
	h := project(t, db, "project-one", "123456789111", "one", true, &now)
	list := h.scope + "/configurations"
	create := list + "?configurationId=example&requestId=01b252ba-9afc-4e3b-a2ad-ed1c886c2157"
	input := form(h.scope, "office-2021", 8)
	handle := h.req("POST", create, input, 200)["name"].(string)
	removed := h.req("DELETE", list+"/example", "", 200)["name"].(string)
	peer := project(t, db, "project-two", "123456789222", "two", true, &now)
	peerTarget := peer.scope + "/configurations/example"
	peerOp := peer.req("POST", peer.scope+"/configurations?configurationId=example", form(peer.scope, "office-2021", 2), 200)["name"].(string)
	peerVersion := peer.req("GET", peerOp, "", 200)
	for _, tc := range []struct {
		kind, res, col string
		value          any
	}{
		{"cross-project-target", handle, "target", peerTarget},
		{"unreadable-result", handle, "result", []byte("{incomplete")},
		{"wrong-protobuf-type", handle, "result", []byte(`{"@type":"type.googleapis.com/google.protobuf.Empty"}`)},
		{"wrong-result-name", handle, "result", []byte(`{"@type":"` + protobuf + `Configuration","name":"` + peerTarget + `"}`)},
		{"delete-returns-resource", removed, "result", []byte(`{"@type":"` + protobuf + `Configuration","name":"` + peerTarget + `"}`)},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			var original any
			if err := db.QueryRow("SELECT "+tc.col+" FROM gcp_lm_operations WHERE name=?", tc.res).Scan(&original); err != nil {
				t.Fatal(err)
			}
			execLicense(t, db, "UPDATE gcp_lm_operations SET "+tc.col+"=? WHERE name=?", tc.value, tc.res)
			before := durableRows(t, db)
			for _, path := range []string{tc.res, h.scope + "/operations"} {
				if r := h.req("GET", path, "", 500); len(r) != 1 || r["error"] == nil {
					t.Fatal("invalid receipt exposed partial data", r)
				}
			}
			if tc.res == handle {
				h.req("POST", create, input, 500)
			}
			if !reflect.DeepEqual(before, durableRows(t, db)) || !reflect.DeepEqual(peerVersion, peer.req("GET", peerOp, "", 200)) {
				t.Fatal("invalid receipt changed the peer or the stored generation")
			}
			execLicense(t, db, "UPDATE gcp_lm_operations SET "+tc.col+"=? WHERE name=?", original, tc.res)
			if h.req("GET", tc.res, "", 200)["done"] != true {
				t.Fatal("operation did not recover after restoring its result")
			}
		})
	}
}

func TestRegionalPartialSchemaPreservesConfigurationsAndReceipts(t *testing.T) {
	store := openLicense(t, filepath.Join(t.TempDir(), "schema.db"))
	db := store.Database()
	now := time.Now().UTC()
	h := project(t, db, "project-one", "123456789111", "one", true, &now)
	list := h.scope + "/configurations"
	body := form(h.scope, "office-2021", 2)
	create := list + "?configurationId=example&requestId=995ba584-5b8b-4113-92fb-ed77866cd83d"
	op := h.req("POST", create, body, 200)["name"].(string)
	before := durableRows(t, db)
	for _, tc := range []struct{ table, column, method, path, body string }{
		{"gcp_lm_requests", "fingerprint", "POST", create, body},
		{"gcp_lm_configurations", "product", "POST", list + "?configurationId=second", form(h.scope, "local-training-product", 3)},
		{"gcp_lm_configurations", "month", "GET", list + "/example", ""},
		{"gcp_lm_operations", "target", "GET", op, ""},
		{"gcp_lm_operations", "scope", "GET", h.scope + "/operations", ""},
	} {
		t.Run(tc.table+"-"+tc.column, func(t *testing.T) {
			execLicense(t, db, "ALTER TABLE "+tc.table+" RENAME COLUMN "+tc.column+" TO saved_column")
			if r := h.req(tc.method, tc.path, tc.body, 500); len(r) != 1 || r["error"] == nil {
				t.Fatal("incomplete schema returned a provisional result", r)
			}
			execLicense(t, db, "ALTER TABLE "+tc.table+" RENAME COLUMN saved_column TO "+tc.column)
			if !reflect.DeepEqual(before, durableRows(t, db)) || h.req("POST", create, body, 200)["name"] != op {
				t.Fatal("schema recovery replaced the old receipt")
			}
		})
	}
	pending := h.req("POST", list+"?configurationId=second", form(h.scope, "local-training-product", 3), 200)["name"].(string)
	if h.req("GET", pending, "", 200)["done"] != true {
		t.Fatal("paired resource admission did not recover")
	}
}

func TestRegionalStartupRequiresReadableEnrollmentAndPendingPublication(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pending.db")
	store := openLicense(t, path)
	db := store.Database()
	now := time.Now().UTC()
	h := project(t, db, "project-one", "123456789111", "one", true, &now)
	execLicense(t, db, "CREATE TRIGGER interrupted_publication BEFORE UPDATE OF ended ON gcp_lm_operations BEGIN SELECT RAISE(ABORT,'publication unavailable'); END")
	handle := h.req("POST", h.scope+"/configurations?configurationId=example", form(h.scope, "office-2021", 2), 200)["name"].(string)
	cfg := h.cfg
	cfg.Enable = false
	cfg.Products = nil
	before := durableRows(t, db)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = openLicense(t, path)
	db = store.Database()
	if e, err := New(db, cfg); e != nil || err == nil || !reflect.DeepEqual(before, durableRows(t, db)) {
		t.Fatalf("unrecoverable publication yielded a live engine: %v", err)
	}
	execLicense(t, db, "DROP TRIGGER interrupted_publication")
	for _, tc := range []struct{ table, column string }{{"gcp_lm_projects", "page_key"}, {"gcp_lm_products", "product"}} {
		execLicense(t, db, "ALTER TABLE "+tc.table+" RENAME COLUMN "+tc.column+" TO saved_column")
		if e, err := New(db, cfg); err == nil || e != nil {
			t.Fatalf("missing %s yielded an enrolled service", tc.column)
		}
		execLicense(t, db, "ALTER TABLE "+tc.table+" RENAME COLUMN saved_column TO "+tc.column)
		if !reflect.DeepEqual(before, durableRows(t, db)) {
			t.Fatal("failed reopen changed original admission")
		}
	}
	h = project(t, db, "project-one", "123456789111", "one", false, &now)
	original := h.req("GET", handle, "", 200)
	if original["done"] != true || original["response"].(map[string]any)["name"] != h.scope+"/configurations/example" {
		t.Fatal(original)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	for _, enabled := range []bool{false, true} {
		cfg.Enable = enabled
		if e, err := New(db, cfg); err == nil || e != nil {
			t.Fatal("unavailable database advertised an operation engine")
		}
	}
}

func TestRegionalResourceWriteFailureKeepsPreviousBillingAndHandle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "license.db")
	store := openLicense(t, path)
	db := store.Database()
	now := time.Now().UTC()
	h := project(t, db, "project-one", "123456789111", "one", true, &now)
	coll := h.scope + "/configurations"
	name := coll + "/staff"
	first := h.req("POST", coll+"?configurationId=staff", form(h.scope, "office-2021", 2), 200)["name"].(string)
	old := h.req("GET", name, "", 200)
	before := durableRows(t, db)
	execLicense(t, db, "CREATE TRIGGER failed_quantity BEFORE UPDATE OF doc ON gcp_lm_configurations BEGIN SELECT RAISE(ABORT,'quantity unavailable'); END")
	request := name + "?updateMask=nextBillingInfo&requestId=7d239900-5e47-4b2e-97dc-6d81819a35c3"
	body := `{"nextBillingInfo":{"userCountBilling":{"userCount":9}}}`
	failed := h.req("PATCH", request, body, 500)
	if len(failed) != 1 || failed["error"] == nil || !reflect.DeepEqual(before, durableRows(t, db)) {
		t.Fatal("refused write published a new quantity, handle or request receipt")
	}
	execLicense(t, db, "DROP TRIGGER failed_quantity")
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	outage := h.req("GET", name, "", 500)
	if len(outage) != 1 || outage["error"] == nil {
		t.Fatal("unavailable storage returned cached billing")
	}
	store = openLicense(t, path)
	h = project(t, store.Database(), "project-one", "123456789111", "one", false, &now)
	if !reflect.DeepEqual(old, h.req("GET", name, "", 200)) || h.req("GET", first, "", 200)["done"] != true {
		t.Fatal("reopen lost previous generation or operation")
	}
	next := h.req("PATCH", request, body, 200)["name"].(string)
	confirmed := h.req("GET", next, "", 200)["response"].(map[string]any)
	if next == first || confirmed["nextBillingInfo"].(map[string]any)["userCountBilling"].(map[string]any)["userCount"] != float64(9) || h.req("PATCH", request, body, 200)["name"] != next {
		t.Fatal("retry failed to apply one quantity update")
	}
}

func TestConfigurationAndOperationReceiptsSurviveSilentWrites(t *testing.T) {
	const requestID = "48cbb4d0-c197-4315-951a-56fc185215ce"
	for _, test := range []struct {
		name, action, trigger string
	}{
		{"missing configuration", "create", "BEFORE INSERT ON gcp_lm_configurations BEGIN SELECT RAISE(IGNORE); END"},
		{"missing operation", "create", "BEFORE INSERT ON gcp_lm_operations BEGIN SELECT RAISE(IGNORE); END"},
		{"missing request", "create", "BEFORE INSERT ON gcp_lm_requests BEGIN SELECT RAISE(IGNORE); END"},
		{"late resource deletion", "create", "AFTER INSERT ON gcp_lm_requests BEGIN DELETE FROM gcp_lm_configurations; END"},
		{"late result change", "create", "AFTER INSERT ON gcp_lm_requests BEGIN UPDATE gcp_lm_operations SET result='{}' WHERE name=NEW.op; END"},
		{"unapplied billing", "update", "BEFORE UPDATE ON gcp_lm_configurations BEGIN SELECT RAISE(IGNORE); END"},
		{"undeleted configuration", "delete", "BEFORE DELETE ON gcp_lm_configurations BEGIN SELECT RAISE(IGNORE); END"},
		{"still visible pinned handle", "hide", "BEFORE INSERT ON gcp_lm_hidden_operations BEGIN SELECT RAISE(IGNORE); END"},
		{"lost retry", "hide", "AFTER INSERT ON gcp_lm_hidden_operations BEGIN DELETE FROM gcp_lm_requests WHERE op=NEW.name; END"},
		{"undeleted handle", "forget", "BEFORE DELETE ON gcp_lm_operations BEGIN SELECT RAISE(IGNORE); END"},
		{"incomplete result", "get", "BEFORE UPDATE OF ended ON gcp_lm_operations BEGIN SELECT RAISE(IGNORE); END"},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := openLicense(t, filepath.Join(t.TempDir(), "receipt.db"))
			db := store.Database()
			now := time.Now().UTC()
			h := project(t, db, "project-one", "123456789111", "one", true, &now)
			coll := h.scope + "/configurations"
			create := coll + "?configurationId=staff&requestId=" + requestID
			body := form(h.scope, "office-2021", 2)
			method, path, payload := "POST", create, body
			if test.action != "create" {
				if test.action == "forget" {
					create = coll + "?configurationId=staff"
				}
				operation := h.req("POST", create, body, 200)["name"].(string)
				switch test.action {
				case "update":
					method, path, payload = "PATCH", coll+"/staff?updateMask=displayName", `{"displayName":"New name"}`
				case "delete":
					method, path, payload = "DELETE", coll+"/staff", ""
				case "hide", "forget":
					method, path, payload = "DELETE", operation, ""
				case "get":
					execLicense(t, db, "UPDATE gcp_lm_operations SET ended='' WHERE name=?", operation)
					method, path, payload = "GET", operation, ""
				}
			}
			before := durableRows(t, db)
			execLicense(t, db, "CREATE TRIGGER interrupted_write "+test.trigger)
			h.req(method, path, payload, 500)
			if !reflect.DeepEqual(before, durableRows(t, db)) {
				t.Fatal("failed operation changed previously committed rows")
			}
			execLicense(t, db, "DROP TRIGGER interrupted_write")
			h.req(method, path, payload, 200)
		})
	}
}
