package server_test

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/sakura"
	"github.com/susumutomita/TenkaCloudSimulator/internal/sakura/iaas"
	"github.com/susumutomita/TenkaCloudSimulator/internal/server"
)

const sakuraServerPath = "/_simulator/providers/sakura/cloud/zone/is1a/api/cloud/1.1/disk"

var sakuraServerScope = sakura.Config{Environment: "team-a", Project: "practice", Zone: "is1a", Owner: "learner"}

func sakuraServerRequest(t *testing.T, h http.Handler, method, path, body string, auth bool, status int) map[string]any {
	t.Helper()
	r := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(body))
	r.SetBasicAuth("TCSIMSAKURA", "dummy-local-only")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Simulator-Principal", "learner")
	if auth {
		r.Header.Set("X-Simulator-Token", strings.Repeat("s", 64))
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s %s status%d wanted%d (body redacted)", method, path, w.Code, status)
	}
	var v map[string]any
	if strings.Contains(w.Header().Get("Content-Type"), "application/json") {
		if e := json.Unmarshal(w.Body.Bytes(), &v); e != nil {
			t.Fatal(e)
		}
	}
	return v
}
func sakuraServerObserver(t *testing.T, path string) *core.Store {
	t.Helper()
	s, e := core.New(path)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}
func sakuraServerFrame(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows, e := db.Query("SELECT name FROM sqlite_master WHERE type='table' ORDER BY name")
	if e != nil {
		t.Fatal(e)
	}
	var names []string
	for rows.Next() {
		var n string
		if e = rows.Scan(&n); e != nil {
			t.Fatal(e)
		}
		names = append(names, n)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		t.Fatal(e)
	}
	world := map[string]any{}
	for _, name := range names {
		query := "SELECT * FROM \"" + strings.ReplaceAll(name, "\"", "\"\"") + "\""
		rows, e = db.Query(query)
		if e != nil {
			t.Fatal(e)
		}
		cols, e := rows.Columns()
		if e != nil {
			t.Fatal(e)
		}
		encodedRows := []string{}
		for rows.Next() {
			values := make([]any, len(cols))
			p := make([]any, len(values))
			for i := range values {
				p[i] = &values[i]
			}
			if e = rows.Scan(p...); e != nil {
				t.Fatal(e)
			}
			b, e := json.Marshal(values)
			if e != nil {
				t.Fatal(e)
			}
			encodedRows = append(encodedRows, string(b))
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			t.Fatal(e)
		}
		sort.Strings(encodedRows)
		world[name] = encodedRows
	}
	b, e := json.Marshal(world)
	if e != nil {
		t.Fatal(e)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
func sakuraAssertPeerCapabilities(t *testing.T, caps map[string]any) {
	t.Helper()
	services, ok := caps["services"].(map[string]any)
	if !ok {
		t.Fatal("missing native AWS services")
	}
	kms, ok := services["kms"].(map[string]any)
	if !ok {
		t.Fatal("missing native KMS capability")
	}
	if !reflect.DeepEqual(kms["operations"], []any{"CreateKey", "DescribeKey", "ListKeys", "EnableKey", "DisableKey", "GetKeyPolicy", "Encrypt", "Decrypt", "CreateAlias", "ListAliases", "UpdateAlias", "DeleteAlias", "CreateGrant", "ListGrants", "RevokeGrant", "ScheduleKeyDeletion", "CancelKeyDeletion"}) {
		t.Fatal("unexpected KMS operation set")
	}
	storage, ok := caps["cloudStorage"].(map[string]any)
	if !ok || len(storage) != 3 || storage["gcp"] == nil || storage["azure"] == nil || storage["azure-queue"] == nil {
		t.Fatal("peer storage capabilities changed")
	}
}

func TestSakuraServerDefaultDisabledPreservesLegacyProviderSet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	h, closeState, e := server.New(path)
	if e != nil {
		t.Fatal(e)
	}
	defer closeState()
	caps := sakuraServerRequest(t, h, "GET", "/_simulator/v1/capabilities", "", false, 200)
	sakuraAssertPeerCapabilities(t, caps)
	if !reflect.DeepEqual(caps["providers"], []any{"aws", "azure", "azure-appconfig", "azure-arm", "azure-keyvault", "azure-queue", "azure-table", "gcp"}) {
		t.Fatal("default provider set changed")
	}
	for _, capability := range []string{"sakura", "sakuraServer"} {
		if _, ok := caps[capability]; ok {
			t.Fatalf("disabled provider advertised %s", capability)
		}
	}
	storage := caps["cloudStorage"].(map[string]any)
	if len(storage) != 3 || storage["gcp"] == nil || storage["azure"] == nil || storage["azure-queue"] == nil {
		t.Fatal("legacy cloud storage capability changed")
	}
	sakuraServerRequest(t, h, "GET", sakuraServerPath, "", false, 404)
	observer := sakuraServerObserver(t, path)
	var count int
	if e = observer.Database().QueryRow("SELECT count(*) FROM sqlite_master WHERE name IN ('sakura_disk_scope','sakura_disks')").Scan(&count); e != nil || count != 0 {
		t.Fatal("disabled provider initialized storage", e)
	}
}
func TestSakuraServerOptInUsesRegistryAuthenticationAndCopiedScope(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	scope := sakuraServerScope
	options := server.DefaultProviderConfig()
	options.SakuraDisks = &scope
	h, closeState, e := server.NewWithProviders(path, options)
	if e != nil {
		t.Fatal(e)
	}
	defer closeState()
	scope.Zone = "tk1a"
	scope.Owner = "changed"
	// Trusted embedding without host authentication must not synthesize an owner.
	sakuraServerRequest(t, h, "GET", sakuraServerPath, "", false, 403)
	access, e := server.NewAccess(h, strings.Repeat("s", 64), false)
	if e != nil {
		t.Fatal(e)
	}
	sakuraServerRequest(t, access, "GET", sakuraServerPath, "", false, 401)
	created := sakuraServerRequest(t, access, "POST", sakuraServerPath, `{"Disk":{"Name":"actual-root","Plan":{"ID":4},"SizeMB":20480}}`, true, 201)
	disk := created["Disk"].(map[string]any)
	if disk["ID"] != "1" || disk["Name"] != "actual-root" {
		t.Fatal("root did not create actual Disk")
	}
	if _, ok := disk["Availability"]; ok {
		t.Fatal("invented physical readiness")
	}
	caps := sakuraServerRequest(t, access, "GET", "/_simulator/v1/capabilities", "", true, 200)
	sakuraAssertPeerCapabilities(t, caps)
	if !reflect.DeepEqual(caps["providers"], []any{"aws", "azure", "azure-appconfig", "azure-arm", "azure-keyvault", "azure-queue", "azure-table", "gcp", "sakura"}) {
		t.Fatal("optional registry missing provider")
	}
	capability := caps["sakura"].(map[string]any)
	if capability["endpoint"] != sakuraServerPath || capability["availabilityReported"] != false || capability["console"] != true || capability["sdkVerified"] != false {
		t.Fatal("misleading optional capability")
	}
	if !reflect.DeepEqual(capability["operations"], []any{"GET /disk", "POST /disk", "GET /disk/{id}", "PUT /disk/{id}", "DELETE /disk/{id}"}) {
		t.Fatal("capability not exact HTTP subset")
	}
	if _, ok := capability["owner"]; ok {
		t.Fatal("capability leaked owner")
	}
	sakuraServerRequest(t, access, "GET", strings.Replace(sakuraServerPath, "is1a", "%69s1a", 1), "", true, 400)
	sakuraServerRequest(t, access, "GET", strings.Replace(sakuraServerPath, "is1a", "tk1a", 1), "", true, 404)
	observer := sakuraServerObserver(t, path)
	var name string
	if e = observer.Database().QueryRow("SELECT name FROM sakura_disks WHERE id=1").Scan(&name); e != nil || name != "actual-root" {
		t.Fatal("HTTP/SQLite state diverged", e)
	}
}
func TestSakuraServerListAndDetailCapability(t *testing.T) {
	scope := sakuraServerScope
	options := server.DefaultProviderConfig()
	options.SakuraDisks = &scope
	h, closeState, err := server.NewWithProviders(filepath.Join(t.TempDir(), "state.db"), options)
	if err != nil {
		t.Fatal(err)
	}
	defer closeState()
	access, err := server.NewAccess(h, strings.Repeat("s", 64), false)
	if err != nil {
		t.Fatal(err)
	}
	scope.Zone = "tk1a"
	caps := sakuraServerRequest(t, access, "GET", "/_simulator/v1/capabilities", "", true, 200)
	cap, ok := caps["sakuraServer"].(map[string]any)
	if !ok {
		t.Fatal("Server List/Get capability is absent")
	}
	endpoint, ok := cap["endpoint"].(string)
	if !ok || endpoint != strings.TrimSuffix(sakuraServerPath, "/disk")+"/server" || cap["zone"] != "is1a" {
		t.Fatal("Server endpoint or copied zone is incorrect")
	}
	if !reflect.DeepEqual(cap["operations"], []any{"GET /server", "GET /server/{id}"}) ||
		cap["console"] != false || cap["sdkVerified"] != false || cap["availabilityReported"] != false {
		t.Fatal("Server capability overstates its supported surface")
	}
	for _, private := range []string{"owner", "environment", "project"} {
		if _, ok := cap[private]; ok {
			t.Fatalf("Server capability disclosed %s", private)
		}
	}
	sakuraServerRequest(t, access, "GET", endpoint, "", false, 401)
	sakuraServerRequest(t, access, "GET", strings.Replace(endpoint, "is1a", "tk1a", 1), "", true, 404)
	created := sakuraServerRequest(t, access, "POST", endpoint, `{"Server":{"Name":"listed-local","ServerPlan":{"CPU":2,"MemoryMB":4096}}}`, true, 201)
	want, ok := created["Server"].(map[string]any)
	if !ok || want["Name"] != "listed-local" {
		t.Fatal("failed to create local server metadata")
	}
	id, ok := want["ID"].(string)
	if !ok || id == "" {
		t.Fatal("missing server ID")
	}
	listed := sakuraServerRequest(t, access, "GET", endpoint+"?%7B%22From%22%3A0%2C%22Count%22%3A1%7D", "", true, 200)
	detail := sakuraServerRequest(t, access, "GET", endpoint+"/"+id, "", true, 200)
	if !reflect.DeepEqual(listed["Servers"], []any{want}) || listed["Total"] != float64(1) ||
		!reflect.DeepEqual(detail["Server"], want) || detail["is_ok"] != true {
		t.Fatal("advertised List and Get disagree with the stored metadata")
	}
	for _, unsupported := range []string{"Availability", "Instance", "Disks", "Interfaces"} {
		if _, ok := want[unsupported]; ok {
			t.Fatalf("invented server runtime field %s", unsupported)
		}
	}
	disks := sakuraServerRequest(t, access, "GET", sakuraServerPath, "", true, 200)
	if !reflect.DeepEqual(disks["Disks"], []any{}) || disks["Total"] != float64(0) {
		t.Fatal("Server metadata flowed into Disk state")
	}
}

func TestSakuraServerConstructorFailurePreservesStateAndAllowsRepair(t *testing.T) {
	dir := t.TempDir()
	missingPath := filepath.Join(dir, "not-created", "state.db")
	invalid := server.DefaultProviderConfig()
	invalid.SakuraDisks = &sakura.Config{}
	if h, closeState, e := server.NewWithProviders(missingPath, invalid); h != nil || closeState != nil || !errors.Is(e, iaas.ErrInvalid) {
		t.Fatal("invalid preflight reached filesystem", e)
	}
	if _, e := os.Stat(filepath.Dir(missingPath)); !os.IsNotExist(e) {
		t.Fatal("invalid constructor created state directory")
	}
	path := filepath.Join(dir, "valid.db")
	scope := sakuraServerScope
	options := server.DefaultProviderConfig()
	options.SakuraDisks = &scope
	h, closeState, e := server.NewWithProviders(path, options)
	if e != nil {
		t.Fatal(e)
	}
	access, e := server.NewAccess(h, strings.Repeat("s", 64), false)
	if e != nil {
		t.Fatal(e)
	}
	sakuraServerRequest(t, access, "POST", sakuraServerPath, `{"Disk":{"Name":"retained","Plan":{"ID":4},"SizeMB":20480}}`, true, 201)
	if e = closeState(); e != nil {
		t.Fatal(e)
	}
	observer := sakuraServerObserver(t, path)
	before := sakuraServerFrame(t, observer.Database())
	for _, field := range []string{"environment", "project", "zone", "owner"} {
		changed := scope
		switch field {
		case "environment":
			changed.Environment = "other"
		case "project":
			changed.Project = "other"
		case "zone":
			changed.Zone = "tk1a"
		case "owner":
			changed.Owner = "other"
		}
		bad := options
		bad.SakuraDisks = &changed
		handler, closer, err := server.NewWithProviders(path, bad)
		if handler != nil || closer != nil || !errors.Is(err, iaas.ErrScope) {
			t.Fatalf("wrong %s adopted state: %v", field, err)
		}
		if e = observer.Database().Ping(); e != nil {
			t.Fatal(e)
		}
		if sakuraServerFrame(t, observer.Database()) != before {
			t.Fatal("failed startup changed any provider data")
		}
	}
	repaired, closer, e := server.NewWithProviders(path, options)
	if e != nil {
		t.Fatal(e)
	}
	defer closer()
	authenticated, e := server.NewAccess(repaired, strings.Repeat("s", 64), false)
	if e != nil {
		t.Fatal(e)
	}
	value := sakuraServerRequest(t, authenticated, "GET", sakuraServerPath+"/1", "", true, 200)
	if fmt.Sprint(value["Disk"].(map[string]any)["Name"]) != "retained" {
		t.Fatal("repair lost saved resource")
	}
}

func TestSakuraServerConsoleConditionalVisibility(t *testing.T) {
	scope := sakuraServerScope
	for _, enabled := range []bool{false, true} {
		options := server.DefaultProviderConfig()
		options.SakuraDisks = &scope
		options.SakuraServerConsole = enabled
		h, closeState, err := server.NewWithProviders(":memory:", options)
		if err != nil {
			t.Fatal(err)
		}
		defer closeState()
		access, err := server.NewAccess(h, strings.Repeat("s", 64), false)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			test, peer, principal  string
			wrapped, authenticated bool
			status                 int
			localOwner             bool
		}{
			{"typed local owner", "127.0.0.1:41123", scope.Owner, true, true, 200, true},
			{"typed wrong owner", "127.0.0.1:41123", "different", true, true, 200, false},
			{"typed remote owner", "192.0.2.10:41123", scope.Owner, true, true, 200, false},
			{"ipv6 local owner", "[::1]:41123", scope.Owner, true, true, 200, true},
			{"header-only owner", "127.0.0.1:41123", scope.Owner, false, false, 200, false},
			{"no credential", "127.0.0.1:41123", scope.Owner, true, false, 401, false},
		} {
			t.Run(tc.test, func(t *testing.T) {
				selected := h
				if tc.wrapped {
					selected = access
				}
				r := httptest.NewRequest("GET", "http://localhost/_simulator/v1/capabilities", nil)
				r.RemoteAddr = tc.peer
				r.Header.Set("X-Simulator-Principal", tc.principal)
				if tc.authenticated {
					r.Header.Set("X-Simulator-Token", strings.Repeat("s", 64))
				}
				w := httptest.NewRecorder()
				selected.ServeHTTP(w, r)
				if w.Code != tc.status {
					t.Fatalf("status %d want %d", w.Code, tc.status)
				}
				if w.Code != 200 {
					return
				}
				var out map[string]any
				if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
					t.Fatal(err)
				}
				network, ok := out["sakuraNetwork"].(map[string]any)
				if !ok || network["console"] != tc.localOwner || network["endpoint"] != "/_simulator/providers/sakura/cloud/zone/"+scope.Zone+"/api/cloud/1.1" {
					t.Fatalf("unexpected network capability: %v", network)
				}
				storage, ok := out["sakuraObjectStorage"].(map[string]any)
				if !ok || storage["console"] != tc.localOwner || storage["endpoint"] != "/_simulator/providers/sakura/cloud/zone/is1a/api/objectstorage/1.0/" {
					t.Fatalf("unexpected Object Storage capability: %v", storage)
				}
				cap, ok := out["sakuraServer"].(map[string]any)
				if !ok || cap["console"] != (enabled && tc.localOwner) || cap["availabilityReported"] != false || cap["sdkVerified"] != false ||
					!reflect.DeepEqual(cap["operations"], []any{"GET /server", "GET /server/{id}"}) {
					t.Fatalf("unexpected server capability: %v", cap)
				}
				if disk, ok := out["sakura"].(map[string]any); !ok || disk["console"] != true || disk["endpoint"] != sakuraServerPath {
					t.Fatal("Disk capability changed")
				}
			})
		}
	}
}

func TestSakuraServerConsoleRejectsMissingProviderBeforeState(t *testing.T) {
	options := server.DefaultProviderConfig()
	options.SakuraServerConsole = true
	path := filepath.Join(t.TempDir(), "not-created.db")
	if handler, closer, err := server.NewWithProviders(path, options); handler != nil || closer != nil || err == nil {
		t.Fatal("Server console opened without any trusted Sakura scope")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("preflight changed state path: %v", err)
	}
}
