package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/ncruces/go-sqlite3"
	sqlitedriver "github.com/ncruces/go-sqlite3/driver"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestStandaloneAccountSavedProfile(t *testing.T) {
	h := newHarness(t, accountManagement)
	call := func(path string, input map[string]any) reply {
		if input == nil {
			input = map[string]any{}
		}
		return h.rest("account", "POST", "/"+path, input)
	}
	first := call("getAccountInformation", nil)
	expect(t, first, 200, "")
	stamp := first.body["AccountCreatedDate"]
	if stamp != h.now.Format(time.RFC3339Nano) || first.body["AccountId"] != "000000000000" || first.body["AccountName"] != "Local simulator account" {
		t.Fatalf("initial standalone account: %v", first.body)
	}
	// The wire response retains the milliseconds recorded in SQLite.
	created := h.now.Add(123 * time.Millisecond)
	if _, err := h.db.Exec("UPDATE aws_account_profile SET created_ms=?", created.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	stamp = created.Format(time.RFC3339Nano)
	if got := call("getAccountInformation", nil).body["AccountCreatedDate"]; got != stamp {
		t.Fatalf("creation timestamp on the wire = %v, want %s", got, stamp)
	}
	expect(t, call("getContactInformation", nil), 404, "ResourceNotFoundException")
	contact := map[string]any{"AddressLine1": "1 Example St", "FullName": "Example", "PhoneNumber": "+1 206 555 0100", "CountryCode": "US", "PostalCode": "98101", "City": "Seattle", "CompanyName": "Example Group"}
	put := func() reply { return call("putContactInformation", map[string]any{"ContactInformation": contact}) }
	expect(t, put(), 200, "")
	delete(contact, "CompanyName")
	contact["City"] = "Tacoma"
	expect(t, put(), 200, "")
	expect(t, call("putAccountName", map[string]any{"AccountName": "First local name"}), 200, "")
	expect(t, call("putAccountName", map[string]any{"AccountName": "Second local name"}), 200, "")
	h.now = h.now.Add(24 * time.Hour)
	reopened, err := New(h.db, h.engine.cfg, []*Service{accountManagement})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	obs := call("getAccountInformation", nil)
	expect(t, obs, 200, "")
	if obs.body["AccountName"] != "Second local name" || obs.body["AccountCreatedDate"] != stamp {
		t.Fatal(obs.body)
	}
	copy := call("getContactInformation", nil)
	expect(t, copy, 200, "")
	if !reflect.DeepEqual(copy.body["ContactInformation"], contact) {
		t.Fatalf("replacement contact was not preserved: %v", copy.body)
	}
	h.policy.deny["account:PutAccountName arn:aws:account::000000000000:account"] = true
	expect(t, call("putAccountName", map[string]any{"AccountName": "Denied"}), 403, "AccessDeniedException")
	expect(t, call("getAccountInformation", map[string]any{"AccountId": "000000000000"}), 400, "ValidationException")
	delete(contact, "FullName")
	expect(t, put(), 400, "ValidationException")
	if call("getAccountInformation", nil).body["AccountName"] != "Second local name" || !reflect.DeepEqual(call("getContactInformation", nil).body, copy.body) {
		t.Fatal("failed writes changed the profile")
	}
	if _, err := h.db.Exec("CREATE TRIGGER reject_contact BEFORE UPDATE OF contact ON aws_account_profile BEGIN SELECT RAISE(ABORT, 'injected local failure'); END"); err != nil {
		t.Fatal(err)
	}
	contact["FullName"] = "Example replacement"
	expect(t, put(), 500, "InternalServerException")
	if !reflect.DeepEqual(call("getContactInformation", nil).body, copy.body) {
		t.Fatal("failed storage write changed the contact")
	}
}

// CloudFormation's ECS adapter opens catalog storage before the Account service
// is installed in the normal CLI. That first committed creation is its origin.
func TestStandaloneAccountRecordsOriginWhenECSInitializesFirst(t *testing.T) {
	coreStore, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coreStore.Close() })
	db := coreStore.Database()
	before := time.Now().UnixMilli()
	if err := InitECSTaskStorage(db); err != nil {
		t.Fatal(err)
	}
	after := time.Now().UnixMilli()
	var first int64
	if err := db.QueryRow("SELECT created_ms FROM aws_catalog_origin WHERE id=1").Scan(&first); err != nil {
		t.Fatal(err)
	}
	if first < before || first > after {
		t.Fatalf("catalog creation %d outside [%d, %d]", first, before, after)
	}
	// Reopening the first adapter and initializing the service a day later
	// must retain the first transaction's date.
	if err := InitECSTaskStorage(db); err != nil {
		t.Fatal(err)
	}
	clock := time.UnixMilli(after).Add(24 * time.Hour)
	config := Config{Account: "000000000000", Regions: []string{"us-east-1"}, DefaultPrincipal: "simulator-admin", Authorize: (&policy{}).authorize, Now: func() time.Time { return clock }}
	if _, err := New(db, config, []*Service{accountManagement}); err != nil {
		t.Fatal(err)
	}
	var recorded int64
	if err := db.QueryRow("SELECT created_ms FROM aws_account_profile WHERE account_id=?", config.Account).Scan(&recorded); err != nil {
		t.Fatal(err)
	}
	if recorded != first {
		t.Fatalf("profile has %d, first transaction recorded %d", recorded, first)
	}
}

func TestStandaloneAccountUpgradePreservesUnknownDate(t *testing.T) {
	// A different catalog binding creates the same catalog tables as the old binary without creating the newer profile table.
	h := newHarness(t, chatbot)
	// Reproduce the old schema: it has all catalog tables but no origin record.
	if _, err := h.db.Exec("DROP TABLE aws_catalog_origin"); err != nil {
		t.Fatal(err)
	}
	install, err := New(h.db, h.engine.cfg, []*Service{accountManagement})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = install
	for i := 0; i < 2; i++ {
		s := h.rest("account", "POST", "/getAccountInformation", nil)
		expect(t, s, 200, "")
		if _, ok := s.body["AccountCreatedDate"]; ok {
			t.Fatal("upgrade invented a historical date", s.body)
		}
		expect(t, h.rest("account", "POST", "/putAccountName", map[string]any{"AccountName": "Upgraded team"}), 200, "")
	}
	if _, err = h.db.Exec("UPDATE aws_account_profile SET contact='{}'"); err != nil {
		t.Fatal(err)
	}
	res := h.rest("account", "POST", "/getContactInformation", nil)
	expect(t, res, 500, "InternalServerException")
	if _, err = h.db.Exec("DELETE FROM aws_account_profile"); err != nil {
		t.Fatal(err)
	}
	expect(t, h.rest("account", "POST", "/putAccountName", map[string]any{"AccountName": "Absent"}), 500, "InternalServerException")
}

func TestStandaloneAccountAlternateContactDecision(t *testing.T) {
	h := newHarness(t, accountManagement)
	full := "arn:aws:account::000000000000:account"
	kind := full + "/alternate-contact/SECURITY"
	for _, tc := range []struct {
		account, legacy string
		allowed         bool
	}{{"allowed", "implicitDeny", true}, {"implicitDeny", "allowed", true}, {"explicitDeny", "allowed", false}, {"allowed", "explicitDeny", false}, {"implicitDeny", "implicitDeny", false}, {"allowed", "unknown", false}} {
		t.Run(tc.account+"-"+tc.legacy, func(t *testing.T) {
			called := map[string]bool{}
			h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) {
				return func(action, resource string) string {
					if action != "account:GetAlternateContact" {
						t.Fatal(action)
					}
					called[resource] = true
					if resource == full {
						return tc.account
					}
					if resource == kind {
						return tc.legacy
					}
					t.Fatal("unexpected IAM target", resource)
					return ""
				}, nil
			}
			result := h.rest("account", "POST", "/getAlternateContact", map[string]any{"AlternateContactType": "SECURITY"})
			if tc.allowed {
				expect(t, result, 404, "ResourceNotFoundException")
			} else {
				expect(t, result, 403, "AccessDeniedException")
			}
			if !called[kind] || !called[full] {
				t.Fatal(called)
			}
		})
	}
	h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) {
		return nil, errors.New("policy read unavailable")
	}
	got := h.rest("account", "POST", "/getAlternateContact", map[string]any{"AlternateContactType": "SECURITY"})
	expect(t, got, 500, "InternalServerException")
	if strings.Contains(got.raw, "policy read unavailable") {
		t.Fatal("internal failure was disclosed")
	}
}

func TestStandaloneAccountMissingSnapshotPreservesAlternateContact(t *testing.T) {
	h := newHarness(t, accountManagement)
	input := map[string]any{"AlternateContactType": "SECURITY", "EmailAddress": "ops@example.com", "Name": "Ops", "PhoneNumber": "+1 555 0100", "Title": "Operations"}
	kind := map[string]any{"AlternateContactType": "SECURITY"}
	allowed := func(context.Context, string) (func(string, string) string, error) {
		return func(string, string) string { return "allowed" }, nil
	}
	h.engine.cfg.AuthorizeSnapshot = allowed
	expect(t, h.rest("account", "POST", "/putAlternateContact", input), 200, "")
	saved := h.rest("account", "POST", "/getAlternateContact", kind)
	expect(t, saved, 200, "")
	for _, tc := range []struct {
		name     string
		snapshot func(context.Context, string) (func(string, string) string, error)
	}{
		{"unconfigured", nil},
		{"empty", func(context.Context, string) (func(string, string) string, error) { return nil, nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.engine.cfg.AuthorizeSnapshot = tc.snapshot
			expect(t, h.rest("account", "POST", "/deleteAlternateContact", kind), 500, "InternalServerException")
			expect(t, h.rest("account", "POST", "/getAlternateContact", kind), 500, "InternalServerException")
			h.engine.cfg.AuthorizeSnapshot = allowed
			got := h.rest("account", "POST", "/getAlternateContact", kind)
			expect(t, got, 200, "")
			if !reflect.DeepEqual(saved.body, got.body) {
				t.Fatal("failed policy snapshot changed the saved contact")
			}
		})
	}
}

func TestStandaloneAccountProvisioningFailureLeavesNoPartialHistory(t *testing.T) {
	stamp := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	t.Run("first catalog creation", func(t *testing.T) {
		sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
			return func(context.Context) error {
				_, err := newStoreAt(db, stamp)
				return err
			}
		})
	})
	t.Run("first account profile", func(t *testing.T) {
		sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
			if _, err := newStoreAt(db, stamp); err != nil {
				t.Fatal(err)
			}
			return func(context.Context) error { return initStandaloneAccount(db, "000000000000") }
		})
	})
}

func TestStandaloneAccountDamagedStoredProfileCanBeRepaired(t *testing.T) {
	h := newHarness(t, accountManagement)
	inject(t, h.db, "UPDATE aws_account_profile SET contact='null'")
	expect(t, h.rest("account", "POST", "/getContactInformation", map[string]any{}), 500, "InternalServerException")
	contact := map[string]any{"AddressLine1": "1 Main", "FullName": "Test", "PhoneNumber": "+1 555 0100", "CountryCode": "US", "PostalCode": "98101", "City": "Seattle"}
	expect(t, h.rest("account", "POST", "/putContactInformation", map[string]any{"ContactInformation": contact}), 200, "")
	actual := h.rest("account", "POST", "/getContactInformation", map[string]any{})
	expect(t, actual, 200, "")
	if !reflect.DeepEqual(actual.body["ContactInformation"], contact) {
		t.Fatal(actual.body)
	}
	inject(t, h.db, "DELETE FROM aws_account_profile")
	for _, path := range []string{"/getAccountInformation", "/getContactInformation"} {
		expect(t, h.rest("account", "POST", path, map[string]any{}), 500, "InternalServerException")
	}
}

// The submitting HTTP request is canceled at the last SQLite write. Delaying
// the child notification makes the database/sql Commit race deterministic.
type accountCommitContext struct {
	context.Context
	request context.Context
	release <-chan struct{}
}

func (c accountCommitContext) Done() <-chan struct{} { return c.request.Done() }
func (c accountCommitContext) Err() error            { return c.request.Err() }
func (c accountCommitContext) AfterFunc(f func()) func() bool {
	return context.AfterFunc(c.request, func() { <-c.release; f() })
}
func TestStandaloneAccountCanceledAtFinalWrite(t *testing.T) {
	for _, which := range []string{"name", "primary", "alternate-create", "alternate-update", "alternate-delete"} {
		t.Run(which, func(t *testing.T) {
			h := newHarness(t, accountManagement)
			h.db.SetMaxOpenConns(1)
			h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) {
				return func(string, string) string { return "allowed" }, nil
			}
			contact := map[string]any{"AlternateContactType": "SECURITY", "EmailAddress": "ops@example.test", "Name": "Ops", "PhoneNumber": "+1 555 0100", "Title": "Operations"}
			path, event, body := "/putAlternateContact", "INSERT ON aws_catalog_resources", contact
			switch which {
			case "name":
				path, event, body = "/putAccountName", "UPDATE OF name ON aws_account_profile", map[string]any{"AccountName": "Local replacement"}
			case "primary":
				path, event, body = "/putContactInformation", "UPDATE OF contact ON aws_account_profile", map[string]any{"ContactInformation": map[string]any{"AddressLine1": "1 Example St", "FullName": "Example", "PhoneNumber": "+1 206 555 0100", "CountryCode": "US", "PostalCode": "98101", "City": "Seattle"}}
			case "alternate-update", "alternate-delete":
				expect(t, h.rest("account", "POST", path, contact), 200, "")
				contact["Name"] = "Updated"
				event = "UPDATE ON aws_catalog_resources"
				if which == "alternate-delete" {
					path, event, body = "/deleteAlternateContact", "DELETE ON aws_catalog_resources", map[string]any{"AlternateContactType": "SECURITY"}
				}
			}
			var seq int
			var dbName, dbPath string
			if err := h.db.QueryRow("PRAGMA database_list").Scan(&seq, &dbName, &dbPath); err != nil {
				t.Fatal(err)
			}
			observerURL := url.URL{Scheme: "file", Path: dbPath, RawQuery: "mode=ro"}
			observer, err := sql.Open("sqlite3", observerURL.String())
			if err != nil {
				t.Fatal(err)
			}
			defer observer.Close()
			saved := &faultDB{DB: observer, faults: &faultCounter{}}
			before := saved.dump(t)
			source, cancel := context.WithCancel(context.Background())
			defer cancel()
			release := make(chan struct{})
			defer close(release)
			ctx := accountCommitContext{Context: context.Background(), request: source, release: release}
			conn, err := h.db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			err = conn.Raw(func(raw any) error {
				return raw.(sqlitedriver.Conn).Raw().CreateFunction("account_final_interrupt", 0, 0, func(result sqlite3.Context, _ ...sqlite3.Value) { calls++; cancel(); result.ResultNull() })
			})
			if err == nil {
				_, err = conn.ExecContext(t.Context(), "CREATE TEMP TRIGGER cancel_account AFTER "+event+" BEGIN SELECT account_final_interrupt(); END")
			}
			closeErr := conn.Close()
			if err != nil || closeErr != nil {
				t.Fatal(err, closeErr)
			}
			wire, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequestWithContext(ctx, "POST", path, bytes.NewReader(wire))
			sign(req, "account", "us-east-1")
			reply := h.do(req)
			if calls != 1 || source.Err() != context.Canceled {
				t.Fatalf("final SQLite interruption did not fire, calls=%d error=%v", calls, source.Err())
			}
			if reply.status < 400 {
				t.Errorf("HTTP %d for canceled %s", reply.status, which)
			}
			if after := saved.dump(t); after != before {
				t.Fatalf("canceled %s changed durable account state", which)
			}
			if _, err := h.db.Exec("DROP TRIGGER cancel_account"); err != nil {
				t.Fatal(err)
			}
			expect(t, h.rest("account", "POST", path, body), 200, "")
			if after := saved.dump(t); after == before {
				t.Fatal("retry did not publish the requested contact or account name")
			}
		})
	}
}
