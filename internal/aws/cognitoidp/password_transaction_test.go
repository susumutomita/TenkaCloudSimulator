package cognitoidp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// Compare every saved value, including password verifiers, keys and refresh digests,
// without emitting any of them in test output.
func passwordRowsDigest(t *testing.T, db *sql.DB) [32]byte {
	t.Helper()
	h := sha256.New()
	for _, table := range []string{"aws_cognito_user_pools", "aws_cognito_directory_subjects", "aws_cognito_native_users", "aws_cognito_groups", "aws_cognito_membership_groups", "aws_cognito_memberships", "aws_cognito_password_clients", "aws_cognito_password_keys", "aws_cognito_password_families"} {
		rows, err := db.Query("SELECT * FROM " + table + " ORDER BY rowid")
		if err != nil {
			t.Fatal(err)
		}
		names, err := rows.Columns()
		if err != nil {
			rows.Close()
			t.Fatal(err)
		}
		encoder := json.NewEncoder(h)
		if err := encoder.Encode(table); err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			row := make([]any, len(names))
			dest := make([]any, len(row))
			for i := range row {
				dest[i] = &row[i]
			}
			if err := rows.Scan(dest...); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			if err := encoder.Encode(row); err != nil {
				rows.Close()
				t.Fatal(err)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		rows.Close()
	}
	return [32]byte(h.Sum(nil))
}

func TestPasswordTransactionsAfterPhysicalWrite(t *testing.T) {
	for _, operation := range []string{"SignUp", "AdminConfirmSignUp", "InitiateAuth", "RevokeToken"} {
		for _, cause := range []string{"cancel", "deadline"} {
			t.Run(operation+"/"+cause, func(t *testing.T) {
				owner, _ := poolFixture(t)
				peer, _ := poolFixture(t)
				sc := Scope{"012345678901", "us-east-1"}
				const password = "Ordinary-local-Practice1"
				listener, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()
				// This test drives the handler directly on its actual listener address
				// so it can observe the server-side response after a transaction abort.
				ctx := context.WithValue(t.Context(), http.LocalAddrContextKey, listener.Addr())
				serve := func(ctx context.Context, s *Store, op string, fields map[string]any) *httptest.ResponseRecorder {
					t.Helper()
					raw, err := json.Marshal(fields)
					if err != nil {
						t.Fatal(err)
					}
					r := httptest.NewRequest(http.MethodPost, "http://"+listener.Addr().String()+"/", bytes.NewReader(raw)).WithContext(ctx)
					r.RemoteAddr = "127.0.0.1:12000"
					r.Header.Set("X-Amz-Target", TargetPrefix+op)
					r.Header.Set("Content-Type", JSONMediaType)
					w := httptest.NewRecorder()
					if op == "AdminConfirmSignUp" {
						NewHTTPHandler(s, sc, Actor{"tester", "allowed"}, func(context.Context, string, string) bool { return true }).ServeHTTP(w, r)
					} else {
						s.ServePasswordPublic(w, r, sc.Account)
					}
					return w
				}
				call := func(s *Store, op string, fields map[string]any) map[string]any {
					t.Helper()
					w := serve(ctx, s, op, fields)
					if w.Code != 200 {
						t.Fatalf("%s returned HTTP %d/%s", op, w.Code, w.Header().Get("X-Amzn-Errortype"))
					}
					if w.Body.Len() == 0 {
						return nil
					}
					var out map[string]any
					if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
						t.Fatal(err)
					}
					return out
				}
				makeClient := func(s *Store) (string, string) {
					t.Helper()
					p, err := s.create(ctx, sc, "same-name-pool")
					if err != nil {
						t.Fatal(err)
					}
					h := NewHTTPHandler(s, sc, Actor{"tester", "allowed"}, func(context.Context, string, string) bool { return true })
					c := groupWire(t, h, "CreateUserPoolClient", map[string]any{"UserPoolId": p.ID, "ClientName": "practice", "ExplicitAuthFlows": []string{passwordAuthFlow, refreshAuthFlow}}, 200, "")
					return p.ID, c["UserPoolClient"].(map[string]any)["ClientId"].(string)
				}
				signup := func(c, name string) map[string]any {
					return map[string]any{"ClientId": c, "Username": name, "Password": password}
				}
				confirm := func(p, name string) map[string]any { return map[string]any{"UserPoolId": p, "Username": name} }
				login := func(c, name string) map[string]any {
					return map[string]any{"ClientId": c, "AuthFlow": "USER_PASSWORD_AUTH", "AuthParameters": map[string]string{"USERNAME": name, "PASSWORD": password}}
				}
				seed := func(s *Store, p, c, name string) map[string]any {
					t.Helper()
					call(s, "SignUp", signup(c, name))
					call(s, "AdminConfirmSignUp", confirm(p, name))
					return call(s, "InitiateAuth", login(c, name))["AuthenticationResult"].(map[string]any)
				}
				p, c := makeClient(owner)
				pp, pc := makeClient(peer)
				peerFamily := seed(peer, pp, pc, "subject")
				sibling := seed(owner, p, c, "sibling")
				var fields map[string]any
				var first map[string]any
				var table string
				var event sqlite3.AuthorizerActionCode
				switch operation {
				case "SignUp":
					fields = signup(c, "subject")
					table = "aws_cognito_native_users"
					event = sqlite3.AUTH_INSERT
				case "AdminConfirmSignUp":
					call(owner, "SignUp", signup(c, "subject"))
					fields = confirm(p, "subject")
					table = "aws_cognito_native_users"
					event = sqlite3.AUTH_UPDATE
				case "InitiateAuth":
					call(owner, "SignUp", signup(c, "subject"))
					call(owner, "AdminConfirmSignUp", confirm(p, "subject"))
					fields = login(c, "subject")
					table = "aws_cognito_password_families"
					event = sqlite3.AUTH_INSERT
				case "RevokeToken":
					first = seed(owner, p, c, "subject")
					fields = map[string]any{"ClientId": c, "Token": first["RefreshToken"]}
					table = "aws_cognito_password_families"
					event = sqlite3.AUTH_UPDATE
				}
				before := passwordRowsDigest(t, owner.db)
				other := passwordRowsDigest(t, peer.db)
				txn, cancel := context.WithCancel(ctx)
				if cause == "deadline" {
					cancel()
					txn, cancel = context.WithTimeout(ctx, 2*time.Second)
				}
				defer cancel()
				var saw atomic.Bool
				groupHook(t, owner.db, func(actual sqlite3.AuthorizerActionCode, _, name string, _ int64) {
					if actual != event || name != table || txn.Err() != nil || !saw.CompareAndSwap(false, true) {
						return
					}
					if cause == "cancel" {
						cancel()
					} else {
						<-txn.Done()
					}
				})
				failed := serve(txn, owner, operation, fields)
				groupHook(t, owner.db, nil)
				expected := context.Canceled
				if cause == "deadline" {
					expected = context.DeadlineExceeded
				}
				if !saw.Load() || !errors.Is(txn.Err(), expected) || failed.Code != 500 || failed.Header().Get("X-Amzn-Errortype") != "InternalErrorException" || strings.Contains(failed.Body.String(), "Token") {
					t.Fatalf("staged %s status=%d observed=%t", cause, failed.Code, saw.Load())
				}
				if passwordRowsDigest(t, owner.db) != before || passwordRowsDigest(t, peer.db) != other {
					t.Fatal("aborted write changed a durable value")
				}
				if first != nil {
					call(owner, "GetUser", map[string]any{"AccessToken": first["AccessToken"]})
				}
				result := call(owner, operation, fields)
				switch operation {
				case "SignUp":
					if result["UserConfirmed"] != false || !subPattern.MatchString(result["UserSub"].(string)) {
						t.Fatal("retry did not create pending subject")
					}
				case "AdminConfirmSignUp":
					call(owner, "InitiateAuth", login(c, "subject"))
				case "InitiateAuth":
					call(owner, "GetUser", map[string]any{"AccessToken": result["AuthenticationResult"].(map[string]any)["AccessToken"]})
				case "RevokeToken":
					w := serve(ctx, owner, "GetUser", map[string]any{"AccessToken": first["AccessToken"]})
					if w.Code != 400 || w.Header().Get("X-Amzn-Errortype") != "NotAuthorizedException" {
						t.Fatal("retried revocation was not effective")
					}
				}
				call(owner, "GetUser", map[string]any{"AccessToken": sibling["AccessToken"]})
				call(peer, "GetUser", map[string]any{"AccessToken": peerFamily["AccessToken"]})
				if passwordRowsDigest(t, peer.db) != other {
					t.Fatal("retry changed peer")
				}
			})
		}
	}
}

// These fixtures use independently owned file-backed stores; token/key bytes
// are compared by digest and are never included in failure messages.
type passwordRecoveryFixture struct {
	store *Store
	core  *core.Store
	path  string
	addr  net.Listener
}

func newPasswordRecoveryFixture(t *testing.T) *passwordRecoveryFixture {
	t.Helper()
	f := &passwordRecoveryFixture{path: filepath.Join(t.TempDir(), "password.db")}
	var err error
	f.addr, err = net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.open(t)
	t.Cleanup(func() { _ = f.core.Close(); _ = f.addr.Close() })
	return f
}
func (f *passwordRecoveryFixture) open(t *testing.T) {
	t.Helper()
	var err error
	f.core, err = core.New(f.path)
	if err != nil {
		t.Fatal(err)
	}
	f.store, err = NewStore(f.core.Database())
	if err != nil {
		t.Fatal(err)
	}
}
func (f *passwordRecoveryFixture) reopen(t *testing.T) {
	t.Helper()
	if err := f.core.Close(); err != nil {
		t.Fatal(err)
	}
	f.open(t)
}

var passwordRecoveryScope = Scope{"012345678901", "us-east-1"}

const passwordRecoverySecret = "Ordinary-Local-Practice1"

func (f *passwordRecoveryFixture) call(t *testing.T, op string, fields map[string]any, status int, code string) map[string]any {
	t.Helper()
	b, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(t.Context(), http.LocalAddrContextKey, f.addr.Addr())
	r := httptest.NewRequest("POST", "http://"+f.addr.Addr().String()+"/", bytes.NewReader(b)).WithContext(ctx)
	r.RemoteAddr = "127.0.0.1:12000"
	r.Header.Set("Content-Type", JSONMediaType)
	r.Header.Set("X-Amz-Target", TargetPrefix+op)
	w := httptest.NewRecorder()
	switch op {
	case "CreateUserPoolClient", "DescribeUserPoolClient", "DeleteUserPoolClient", "AdminConfirmSignUp", "AdminGetUser", "CreateGroup", "AdminAddUserToGroup":
		NewHTTPHandler(f.store, passwordRecoveryScope, Actor{"fixture", "owner"}, func(context.Context, string, string) bool { return true }).ServeHTTP(w, r)
	default:
		f.store.ServePasswordPublic(w, r, passwordRecoveryScope.Account)
	}
	if w.Code != status || w.Header().Get("X-Amzn-Errortype") != code {
		t.Fatalf("%s returned HTTP %d/%s, expected %d/%s", op, w.Code, w.Header().Get("X-Amzn-Errortype"), status, code)
	}
	if status == 200 && w.Body.Len() == 0 {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal("invalid native JSON response")
	}
	if status != 200 {
		message, ok := out["message"].(string)
		if len(out) != 2 || out["__type"] != code || !ok || message == "" {
			t.Fatal("native failure did not return only the typed error and message")
		}
	}
	return out
}
func passwordRecoveryClientFields(pool string) map[string]any {
	return map[string]any{"UserPoolId": pool, "ClientName": "local", "ExplicitAuthFlows": []string{passwordAuthFlow, refreshAuthFlow}}
}
func passwordRecoveryLogin(client string) map[string]any {
	return map[string]any{"ClientId": client, "AuthFlow": "USER_PASSWORD_AUTH", "AuthParameters": map[string]string{"USERNAME": "subject", "PASSWORD": passwordRecoverySecret}}
}
func (f *passwordRecoveryFixture) seed(t *testing.T, name string) (string, string, map[string]any) {
	t.Helper()
	p, err := f.store.create(t.Context(), passwordRecoveryScope, name)
	if err != nil {
		t.Fatal(err)
	}
	c := f.call(t, "CreateUserPoolClient", passwordRecoveryClientFields(p.ID), 200, "")["UserPoolClient"].(map[string]any)["ClientId"].(string)
	f.call(t, "SignUp", map[string]any{"ClientId": c, "Username": "subject", "Password": passwordRecoverySecret}, 200, "")
	f.call(t, "AdminConfirmSignUp", map[string]any{"UserPoolId": p.ID, "Username": "subject"}, 200, "")
	tokens := f.call(t, "InitiateAuth", passwordRecoveryLogin(c), 200, "")["AuthenticationResult"].(map[string]any)
	return p.ID, c, tokens
}
func passwordRecoveryRaw(t *testing.T, db *sql.DB, fn func(*sqlite3.Conn) error) {
	t.Helper()
	c, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err = c.Raw(func(v any) error { return fn(v.(driver.Conn).Raw()) }); err != nil {
		t.Fatal(err)
	}
}
func passwordRecoveryReset(t *testing.T, db *sql.DB) {
	t.Helper()
	passwordRecoveryRaw(t, db, func(c *sqlite3.Conn) error { c.UpdateHook(nil); c.CommitHook(nil); return c.SetAuthorizer(nil) })
}

func TestPasswordStorageFailuresRetainClientsSubjectsAndSessions(t *testing.T) {
	owner, peer := newPasswordRecoveryFixture(t), newPasswordRecoveryFixture(t)
	_, _, sibling := owner.seed(t, "unaffected-pool")
	_, _, other := peer.seed(t, "same-named-peer")
	peerBefore := passwordRowsDigest(t, peer.store.db)
	for _, tc := range []struct {
		name, operation, table, mode string
		event                        sqlite3.AuthorizerActionCode
		late                         bool
	}{
		{"client insert", "CreateUserPoolClient", "aws_cognito_password_clients", "deny", sqlite3.AUTH_INSERT, false},
		{"client ignored", "CreateUserPoolClient", "aws_cognito_password_clients", "ignore", 0, false},
		{"client rewritten", "CreateUserPoolClient", "aws_cognito_password_clients", "rewrite", 0, false},
		{"key insert", "CreateUserPoolClient", "aws_cognito_password_keys", "deny", sqlite3.AUTH_INSERT, false},
		{"key readback", "CreateUserPoolClient", "aws_cognito_password_keys", "deny", sqlite3.AUTH_READ, true},
		{"client commit", "CreateUserPoolClient", "aws_cognito_password_clients", "commit", 0, true},
		{"client delete", "DeleteUserPoolClient", "aws_cognito_password_clients", "deny", sqlite3.AUTH_DELETE, false},
		{"client delete ignored", "DeleteUserPoolClient", "aws_cognito_password_clients", "ignore", 0, false},
		{"client deleted readback", "DeleteUserPoolClient", "aws_cognito_password_clients", "deny", sqlite3.AUTH_READ, true},
		{"signup user insert", "SignUp", "aws_cognito_native_users", "deny", sqlite3.AUTH_INSERT, false},
		{"signup user ignored", "SignUp", "aws_cognito_native_users", "ignore", 0, false},
		{"family prune", "InitiateAuth", "aws_cognito_password_families", "deny", sqlite3.AUTH_DELETE, false},
		{"family insert", "InitiateAuth", "aws_cognito_password_families", "deny", sqlite3.AUTH_INSERT, false},
		{"family ignored", "InitiateAuth", "aws_cognito_password_families", "ignore", 0, false},
		{"family readback", "InitiateAuth", "aws_cognito_password_families", "deny", sqlite3.AUTH_READ, true},
		{"signing keys unavailable", "InitiateAuth", "aws_cognito_password_keys", "deny", sqlite3.AUTH_READ, true},
		{"family commit", "InitiateAuth", "aws_cognito_password_families", "commit", 0, true},
		{"revoke write", "RevokeToken", "aws_cognito_password_families", "deny", sqlite3.AUTH_UPDATE, false},
		{"revoke ignored", "RevokeToken", "aws_cognito_password_families", "ignore", 0, false},
		{"revoke rewritten", "RevokeToken", "aws_cognito_password_families", "rewrite", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pool, client string
			var tokens map[string]any
			var fields map[string]any
			if tc.operation == "CreateUserPoolClient" {
				p, err := owner.store.create(t.Context(), passwordRecoveryScope, tc.name)
				if err != nil {
					t.Fatal(err)
				}
				pool = p.ID
				fields = passwordRecoveryClientFields(pool)
			} else {
				pool, client, tokens = owner.seed(t, tc.name)
				switch tc.operation {
				case "DeleteUserPoolClient":
					fields = map[string]any{"UserPoolId": pool, "ClientId": client}
				case "SignUp":
					fields = map[string]any{"ClientId": client, "Username": "new-subject", "Password": passwordRecoverySecret}
				case "InitiateAuth":
					fields = passwordRecoveryLogin(client)
				case "RevokeToken":
					fields = map[string]any{"ClientId": client, "Token": tokens["RefreshToken"]}
				}
			}
			before := passwordRowsDigest(t, owner.store.db)
			fired, staged := false, false
			if tc.mode == "ignore" || tc.mode == "rewrite" {
				event, statement := "INSERT", "SELECT RAISE(IGNORE)"
				if tc.operation == "DeleteUserPoolClient" {
					event = "DELETE"
				}
				if tc.operation == "RevokeToken" {
					event = "UPDATE"
				}
				phase := "BEFORE"
				if tc.mode == "rewrite" {
					phase = "AFTER"
					statement = "UPDATE aws_cognito_password_clients SET name='rewritten' WHERE id=NEW.id"
					if tc.operation == "RevokeToken" {
						statement = "UPDATE aws_cognito_password_families SET revoked=0 WHERE digest=NEW.digest"
					}
				}
				if _, err := owner.store.db.Exec("CREATE TEMP TRIGGER password_recovery_fault " + phase + " " + event + " ON " + tc.table + " BEGIN " + statement + "; END"); err != nil {
					t.Fatal(err)
				}
			}
			passwordRecoveryRaw(t, owner.store.db, func(c *sqlite3.Conn) error {
				c.UpdateHook(func(op sqlite3.AuthorizerActionCode, _, table string, _ int64) {
					if (tc.operation == "CreateUserPoolClient" && table == tc.table && op == sqlite3.AUTH_INSERT) || (tc.operation == "DeleteUserPoolClient" && table == tc.table && op == sqlite3.AUTH_DELETE) || (tc.operation == "InitiateAuth" && table == "aws_cognito_password_families" && op == sqlite3.AUTH_INSERT) {
						staged = true
					}
				})
				if tc.mode == "commit" {
					c.CommitHook(func() bool { fired = true; return false })
				}
				return c.SetAuthorizer(func(op sqlite3.AuthorizerActionCode, table, _, _, _ string) sqlite3.AuthorizerReturnCode {
					if tc.mode == "deny" && op == tc.event && table == tc.table && (!tc.late || staged) {
						fired = true
						return sqlite3.AUTH_DENY
					}
					return sqlite3.AUTH_OK
				})
			})
			owner.call(t, tc.operation, fields, 500, "InternalErrorException")
			passwordRecoveryReset(t, owner.store.db)
			if tc.mode == "ignore" || tc.mode == "rewrite" {
				if _, err := owner.store.db.Exec("DROP TRIGGER password_recovery_fault"); err != nil {
					t.Fatal(err)
				}
			} else if !fired || tc.late && !staged {
				t.Fatal("requested physical fault was not reached")
			}
			owner.reopen(t)
			if passwordRowsDigest(t, owner.store.db) != before || passwordRowsDigest(t, peer.store.db) != peerBefore {
				t.Fatal("failed native operation changed durable owner or peer")
			}
			result := owner.call(t, tc.operation, fields, 200, "")
			switch tc.operation {
			case "CreateUserPoolClient":
				id := result["UserPoolClient"].(map[string]any)["ClientId"].(string)
				owner.call(t, "DescribeUserPoolClient", map[string]any{"UserPoolId": pool, "ClientId": id}, 200, "")
			case "DeleteUserPoolClient":
				owner.call(t, "GetUser", map[string]any{"AccessToken": tokens["AccessToken"]}, 400, "NotAuthorizedException")
				owner.call(t, "DescribeUserPoolClient", map[string]any{"UserPoolId": pool, "ClientId": client}, 400, "ResourceNotFoundException")
			case "SignUp":
				sub, ok := result["UserSub"].(string)
				if result["UserConfirmed"] != false || !ok || !subPattern.MatchString(sub) {
					t.Fatal("retry did not return a valid pending subject")
				}
				saved := owner.call(t, "AdminGetUser", map[string]any{"UserPoolId": pool, "Username": "new-subject"}, 200, "")
				attrs, ok := saved["UserAttributes"].([]any)
				if !ok || len(attrs) != 1 || saved["Username"] != "new-subject" || saved["UserStatus"] != "UNCONFIRMED" || saved["Enabled"] != true {
					t.Fatal("saved pending native subject differs")
				}
				attr, ok := attrs[0].(map[string]any)
				if !ok || attr["Name"] != "sub" || attr["Value"] != sub {
					t.Fatal("saved native subject does not match signup receipt")
				}

			case "InitiateAuth":
				owner.call(t, "GetUser", map[string]any{"AccessToken": result["AuthenticationResult"].(map[string]any)["AccessToken"]}, 200, "")
			case "RevokeToken":
				owner.call(t, "GetUser", map[string]any{"AccessToken": tokens["AccessToken"]}, 400, "NotAuthorizedException")
			}
			owner.call(t, "GetUser", map[string]any{"AccessToken": sibling["AccessToken"]}, 200, "")
			peer.call(t, "GetUser", map[string]any{"AccessToken": other["AccessToken"]}, 200, "")
			if passwordRowsDigest(t, peer.store.db) != peerBefore {
				t.Fatal("healthy retry changed peer")
			}
		})
	}
}

func passwordPriorSchemaFrame(t *testing.T, db *sql.DB) [32]byte {
	t.Helper()
	h := sha256.New()
	enc := json.NewEncoder(h)
	rows, err := db.Query("SELECT name,sql FROM sqlite_schema WHERE type='table' AND name LIKE 'aws_cognito_%' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var name, ddl string
		if err := rows.Scan(&name, &ddl); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
		_ = enc.Encode([]string{name, ddl})
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	for _, name := range names {
		data, err := db.Query("SELECT * FROM " + name + " ORDER BY rowid")
		if err != nil {
			t.Fatal(err)
		}
		cols, err := data.Columns()
		if err != nil {
			t.Fatal(err)
		}
		for data.Next() {
			values := make([]any, len(cols))
			dest := make([]any, len(cols))
			for i := range values {
				dest[i] = &values[i]
			}
			if err := data.Scan(dest...); err != nil {
				t.Fatal(err)
			}
			if err := enc.Encode(values); err != nil {
				t.Fatal(err)
			}
		}
		if err := data.Err(); err != nil {
			t.Fatal(err)
		}
		data.Close()
	}
	return [32]byte(h.Sum(nil))
}

func TestPasswordPriorDirectoryMigrationRollbackAndReopen(t *testing.T) {
	peer := newPasswordRecoveryFixture(t)
	_, _, peerTokens := peer.seed(t, "healthy-peer")
	peerBefore := passwordRowsDigest(t, peer.store.db)
	for _, fault := range []string{"alter", "backfill", "password schema", "commit"} {
		t.Run(fault, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "prior.db")
			c, err := core.New(path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			// The exact pre-password table declarations are still directorySchema: no
			// modified_ms column or password tables. Seed only a synthetic saved native
			// directory row; no token, readiness, or successful password is manufactured.
			if _, err = c.Database().Exec(`CREATE TABLE aws_cognito_user_pools (
 account TEXT NOT NULL, region TEXT NOT NULL, pool_id TEXT NOT NULL,
 name TEXT NOT NULL, created_ms INTEGER NOT NULL, PRIMARY KEY(account,region,pool_id))`); err != nil {
				t.Fatal(err)
			}
			if _, err = c.Database().Exec(groupSchema); err != nil {
				t.Fatal(err)
			}
			for _, ddl := range directorySchema {
				if _, err = c.Database().Exec(ddl); err != nil {
					t.Fatal(err)
				}
			}
			const pool = "us-east-1_legacy123"
			const sub = "01234567-89ab-4cde-8fab-0123456789ab"
			const created = int64(1700000000123)
			if _, err = c.Database().Exec("INSERT INTO aws_cognito_user_pools VALUES(?,?,?,?,?)", passwordRecoveryScope.Account, passwordRecoveryScope.Region, pool, "prior", created); err != nil {
				t.Fatal(err)
			}
			if _, err = c.Database().Exec("INSERT INTO aws_cognito_native_users(account,region,pool_id,username,sub,created_ms,enabled,status,salt,verifier) VALUES(?,?,?,?,?,?,1,'FORCE_CHANGE_PASSWORD',?,?)", passwordRecoveryScope.Account, passwordRecoveryScope.Region, pool, "prior-user", sub, created, make([]byte, 16), make([]byte, 32)); err != nil {
				t.Fatal(err)
			}
			before := passwordPriorSchemaFrame(t, c.Database())
			fired, staged := false, false
			passwordRecoveryRaw(t, c.Database(), func(conn *sqlite3.Conn) error {
				conn.UpdateHook(func(op sqlite3.AuthorizerActionCode, _, table string, _ int64) {
					if op == sqlite3.AUTH_UPDATE && table == "aws_cognito_native_users" {
						staged = true
					}
				})
				if fault == "commit" {
					conn.CommitHook(func() bool { fired = true; return false })
				}
				return conn.SetAuthorizer(func(op sqlite3.AuthorizerActionCode, table, column, _, _ string) sqlite3.AuthorizerReturnCode {
					deny := fault == "alter" && op == sqlite3.AUTH_ALTER_TABLE || fault == "backfill" && op == sqlite3.AUTH_UPDATE && table == "aws_cognito_native_users" && column == "modified_ms" || fault == "password schema" && op == sqlite3.AUTH_CREATE_TABLE && table == "aws_cognito_password_clients"
					if deny {
						fired = true
						return sqlite3.AUTH_DENY
					}
					return sqlite3.AUTH_OK
				})
			})
			failed, err := NewStore(c.Database())
			passwordRecoveryReset(t, c.Database())
			if err == nil || failed != nil || !fired || (fault == "password schema" || fault == "commit") && !staged {
				t.Fatal("prior-schema failure did not hit the intended transaction phase")
			}
			if passwordPriorSchemaFrame(t, c.Database()) != before {
				t.Fatal("initialization refusal changed the original schema or saved row")
			}
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			c, err = core.New(path)
			if err != nil {
				t.Fatal(err)
			}
			if passwordPriorSchemaFrame(t, c.Database()) != before {
				t.Fatal("initialization rollback did not survive reopen")
			}
			recovered, err := NewStore(c.Database())
			if err != nil {
				t.Fatal("healthy migration retry", err)
			}
			var savedCreated, modified int64
			var savedSub, status string
			if err := c.Database().QueryRow("SELECT sub,created_ms,modified_ms,status FROM aws_cognito_native_users").Scan(&savedSub, &savedCreated, &modified, &status); err != nil {
				t.Fatal(err)
			}
			if savedSub != sub || savedCreated != created || modified != created || status != "FORCE_CHANGE_PASSWORD" {
				t.Fatal("migration changed original identity or timestamp")
			}
			var reserved int
			if err := c.Database().QueryRow("SELECT count(*) FROM aws_cognito_directory_subjects WHERE sub=?", sub).Scan(&reserved); err != nil || reserved != 1 {
				t.Fatal("saved original subject was not reserved exactly once", err)
			}
			h := NewHTTPHandler(recovered, passwordRecoveryScope, Actor{"fixture", "owner"}, func(context.Context, string, string) bool { return true })
			row := groupWire(t, h, "AdminGetUser", map[string]any{"UserPoolId": pool, "Username": "prior-user"}, 200, "")
			if row["UserCreateDate"] != float64(created)/1000 || row["UserLastModifiedDate"] != float64(created)/1000 {
				t.Fatal("native metadata did not preserve the old saved timestamps")
			}
			migrated := passwordRowsDigest(t, c.Database())
			if _, err := NewStore(c.Database()); err != nil || passwordRowsDigest(t, c.Database()) != migrated {
				t.Fatal("repeated migration changed the saved state", err)
			}
			peer.call(t, "GetUser", map[string]any{"AccessToken": peerTokens["AccessToken"]}, 200, "")
			if passwordRowsDigest(t, peer.store.db) != peerBefore {
				t.Fatal("migration changed the healthy peer")
			}
		})
	}
}

func TestPasswordDamagedSigningKeysDoNotPublishPartialFamily(t *testing.T) {
	owner, peer := newPasswordRecoveryFixture(t), newPasswordRecoveryFixture(t)
	pool, client, tokens := owner.seed(t, "damaged-pool")
	_, _, sibling := owner.seed(t, "healthy-pool")
	_, _, other := peer.seed(t, "independent-peer")
	var originalID, originalAccess []byte
	var originalRow int64
	if err := owner.store.db.QueryRow("SELECT rowid,id_der,access_der FROM aws_cognito_password_keys WHERE pool_id=?", pool).Scan(&originalRow, &originalID, &originalAccess); err != nil {
		t.Fatal(err)
	}
	small, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	peerBefore := passwordRowsDigest(t, peer.store.db)
	for _, damage := range []string{"missing", "id encoding", "access encoding", "same modulus", "wrong width"} {
		t.Run(damage, func(t *testing.T) {
			before := passwordRowsDigest(t, owner.store.db)
			switch damage {
			case "missing":
				_, err = owner.store.db.Exec("DELETE FROM aws_cognito_password_keys WHERE pool_id=?", pool)
			case "id encoding":
				_, err = owner.store.db.Exec("UPDATE aws_cognito_password_keys SET id_der=? WHERE pool_id=?", []byte{0}, pool)
			case "access encoding":
				_, err = owner.store.db.Exec("UPDATE aws_cognito_password_keys SET access_der=? WHERE pool_id=?", []byte{0}, pool)
			case "same modulus":
				_, err = owner.store.db.Exec("UPDATE aws_cognito_password_keys SET access_der=id_der WHERE pool_id=?", pool)
			case "wrong width":
				_, err = owner.store.db.Exec("UPDATE aws_cognito_password_keys SET id_der=? WHERE pool_id=?", x509.MarshalPKCS1PrivateKey(small), pool)
			}
			if err != nil {
				t.Fatal(err)
			}
			damaged := passwordRowsDigest(t, owner.store.db)
			if damaged == before {
				t.Fatal("signing key fault did not change the selected row")
			}
			owner.call(t, "InitiateAuth", passwordRecoveryLogin(client), 500, "InternalErrorException")
			status, code := 500, "InternalErrorException"
			if damage == "missing" {
				status, code = 400, "NotAuthorizedException"
			}
			owner.call(t, "GetUser", map[string]any{"AccessToken": tokens["AccessToken"]}, status, code)
			owner.reopen(t)
			if passwordRowsDigest(t, owner.store.db) != damaged || passwordRowsDigest(t, peer.store.db) != peerBefore {
				t.Fatal("bad key caused a partial issue or changed a peer")
			}
			owner.call(t, "GetUser", map[string]any{"AccessToken": sibling["AccessToken"]}, 200, "")
			peer.call(t, "GetUser", map[string]any{"AccessToken": other["AccessToken"]}, 200, "")
			if damage == "missing" {
				_, err = owner.store.db.Exec("INSERT INTO aws_cognito_password_keys(rowid,account,region,pool_id,id_der,access_der) VALUES(?,?,?,?,?,?)", originalRow, passwordRecoveryScope.Account, passwordRecoveryScope.Region, pool, originalID, originalAccess)
			} else {
				_, err = owner.store.db.Exec("UPDATE aws_cognito_password_keys SET id_der=?,access_der=? WHERE pool_id=?", originalID, originalAccess, pool)
			}
			if err != nil {
				t.Fatal(err)
			}
			if passwordRowsDigest(t, owner.store.db) != before {
				t.Fatal("key repair failed to restore the exact prior state")
			}
			owner.reopen(t)
			owner.call(t, "GetUser", map[string]any{"AccessToken": tokens["AccessToken"]}, 200, "")
			issued := owner.call(t, "InitiateAuth", passwordRecoveryLogin(client), 200, "")["AuthenticationResult"].(map[string]any)
			owner.call(t, "GetUser", map[string]any{"AccessToken": issued["AccessToken"]}, 200, "")
			if passwordRowsDigest(t, peer.store.db) != peerBefore {
				t.Fatal("repair changed independent peer")
			}
		})
	}
}

func TestPasswordUnavailableStoreDoesNotAcknowledgeOrRevoke(t *testing.T) {
	owner, peer := newPasswordRecoveryFixture(t), newPasswordRecoveryFixture(t)
	pool, client, tokens := owner.seed(t, "closed-owner")
	_, _, other := peer.seed(t, "healthy-peer")
	before, otherBefore := passwordRowsDigest(t, owner.store.db), passwordRowsDigest(t, peer.store.db)
	if err := owner.core.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		op     string
		fields map[string]any
	}{
		{"CreateUserPoolClient", passwordRecoveryClientFields(pool)},
		{"DescribeUserPoolClient", map[string]any{"UserPoolId": pool, "ClientId": client}},
		{"DeleteUserPoolClient", map[string]any{"UserPoolId": pool, "ClientId": client}},
		{"AdminConfirmSignUp", map[string]any{"UserPoolId": pool, "Username": "subject"}},
		{"SignUp", map[string]any{"ClientId": client, "Username": "new-subject", "Password": passwordRecoverySecret}},
		{"InitiateAuth", passwordRecoveryLogin(client)},
		{"GetUser", map[string]any{"AccessToken": tokens["AccessToken"]}},
		{"RevokeToken", map[string]any{"ClientId": client, "Token": tokens["RefreshToken"]}},
	} {
		t.Run(tc.op, func(t *testing.T) { owner.call(t, tc.op, tc.fields, 500, "InternalErrorException") })
	}
	peer.call(t, "GetUser", map[string]any{"AccessToken": other["AccessToken"]}, 200, "")
	owner.open(t)
	if passwordRowsDigest(t, owner.store.db) != before || passwordRowsDigest(t, peer.store.db) != otherBefore {
		t.Fatal("unavailable owner changed persisted data or its independent peer")
	}
	owner.call(t, "GetUser", map[string]any{"AccessToken": tokens["AccessToken"]}, 200, "")
	refreshed := owner.call(t, "InitiateAuth", map[string]any{"ClientId": client, "AuthFlow": "REFRESH_TOKEN_AUTH", "AuthParameters": map[string]any{"REFRESH_TOKEN": tokens["RefreshToken"]}}, 200, "")["AuthenticationResult"].(map[string]any)
	owner.call(t, "GetUser", map[string]any{"AccessToken": refreshed["AccessToken"]}, 200, "")
	owner.call(t, "RevokeToken", map[string]any{"ClientId": client, "Token": tokens["RefreshToken"]}, 200, "")
	owner.call(t, "GetUser", map[string]any{"AccessToken": refreshed["AccessToken"]}, 400, "NotAuthorizedException")
	if passwordRowsDigest(t, peer.store.db) != otherBefore {
		t.Fatal("healthy recovery changed the peer")
	}
}

func TestPasswordPendingConfirmationStorageRecovery(t *testing.T) {
	owner, peer := newPasswordRecoveryFixture(t), newPasswordRecoveryFixture(t)
	pool, client, healthy := owner.seed(t, "confirmation-owner")
	_, _, other := peer.seed(t, "confirmation-peer")
	peerBefore := passwordRowsDigest(t, peer.store.db)
	for _, mode := range []string{"invalid field", "write denied", "write ignored", "write rewritten", "readback denied", "commit denied"} {
		t.Run(mode, func(t *testing.T) {
			name := "pending-" + strings.ReplaceAll(mode, " ", "-")
			signed := owner.call(t, "SignUp", map[string]any{"ClientId": client, "Username": name, "Password": passwordRecoverySecret}, 200, "")
			sub, ok := signed["UserSub"].(string)
			if !ok || !subPattern.MatchString(sub) {
				t.Fatal("missing actual pending subject")
			}
			before := passwordRowsDigest(t, owner.store.db)
			fields := map[string]any{"UserPoolId": pool, "Username": name}
			expectedStatus, expectedCode := 500, "InternalErrorException"
			fired, staged := false, false
			if mode == "invalid field" {
				fields["Unsupported"] = true
				expectedStatus, expectedCode = 400, "InvalidParameterException"
			}
			if mode == "write ignored" || mode == "write rewritten" {
				phase, statement := "BEFORE", "SELECT RAISE(IGNORE)"
				if mode == "write rewritten" {
					phase = "AFTER"
					statement = "UPDATE aws_cognito_native_users SET modified_ms=modified_ms+1 WHERE sub='" + sub + "'"
				}
				if _, err := owner.store.db.Exec("CREATE TEMP TRIGGER password_confirm_fault " + phase + " UPDATE ON aws_cognito_native_users WHEN OLD.sub='" + sub + "' BEGIN " + statement + "; END"); err != nil {
					t.Fatal(err)
				}
			}
			passwordRecoveryRaw(t, owner.store.db, func(c *sqlite3.Conn) error {
				c.UpdateHook(func(op sqlite3.AuthorizerActionCode, _, table string, _ int64) {
					if op == sqlite3.AUTH_UPDATE && table == "aws_cognito_native_users" {
						staged = true
					}
				})
				if mode == "commit denied" {
					c.CommitHook(func() bool { fired = true; return false })
				}
				return c.SetAuthorizer(func(op sqlite3.AuthorizerActionCode, table, _, _, _ string) sqlite3.AuthorizerReturnCode {
					if table == "aws_cognito_native_users" && (mode == "write denied" && op == sqlite3.AUTH_UPDATE || mode == "readback denied" && op == sqlite3.AUTH_READ && staged) {
						fired = true
						return sqlite3.AUTH_DENY
					}
					return sqlite3.AUTH_OK
				})
			})
			owner.call(t, "AdminConfirmSignUp", fields, expectedStatus, expectedCode)
			passwordRecoveryReset(t, owner.store.db)
			if mode == "write ignored" || mode == "write rewritten" {
				if _, err := owner.store.db.Exec("DROP TRIGGER password_confirm_fault"); err != nil {
					t.Fatal(err)
				}
			}
			if (mode == "write denied" || mode == "readback denied" || mode == "commit denied") && !fired || (mode == "readback denied" || mode == "commit denied") && !staged {
				t.Fatal("confirmation fault did not reach intended native SQL phase")
			}
			owner.reopen(t)
			if passwordRowsDigest(t, owner.store.db) != before || passwordRowsDigest(t, peer.store.db) != peerBefore {
				t.Fatal("refused confirmation changed saved data")
			}
			pending := owner.call(t, "AdminGetUser", map[string]any{"UserPoolId": pool, "Username": name}, 200, "")
			pendingAttrs := pending["UserAttributes"].([]any)
			if pending["Username"] != name || pending["UserStatus"] != "UNCONFIRMED" || pending["Enabled"] != true || len(pendingAttrs) != 1 || pendingAttrs[0].(map[string]any)["Name"] != "sub" || pendingAttrs[0].(map[string]any)["Value"] != sub {
				t.Fatal("refused confirmation changed the actual pending subject")
			}
			owner.call(t, "GetUser", map[string]any{"AccessToken": healthy["AccessToken"]}, 200, "")
			peer.call(t, "GetUser", map[string]any{"AccessToken": other["AccessToken"]}, 200, "")
			delete(fields, "Unsupported")
			owner.call(t, "AdminConfirmSignUp", fields, 200, "")
			owner.reopen(t)
			confirmed := owner.call(t, "AdminGetUser", map[string]any{"UserPoolId": pool, "Username": name}, 200, "")
			attrs := confirmed["UserAttributes"].([]any)
			if confirmed["Username"] != name || confirmed["UserStatus"] != "CONFIRMED" || confirmed["Enabled"] != true || len(attrs) != 1 || attrs[0].(map[string]any)["Name"] != "sub" || attrs[0].(map[string]any)["Value"] != sub {
				t.Fatal("repaired confirmation changed actual subject identity")
			}
			issued := owner.call(t, "InitiateAuth", map[string]any{"ClientId": client, "AuthFlow": "USER_PASSWORD_AUTH", "AuthParameters": map[string]string{"USERNAME": name, "PASSWORD": passwordRecoverySecret}}, 200, "")["AuthenticationResult"].(map[string]any)
			if owner.call(t, "GetUser", map[string]any{"AccessToken": issued["AccessToken"]}, 200, "")["Username"] != name {
				t.Fatal("confirmed subject could not use its actual issued session")
			}
			if passwordRowsDigest(t, peer.store.db) != peerBefore {
				t.Fatal("confirmation repair changed peer")
			}
		})
	}
}

func TestPasswordClaimsReadFailureKeepsExistingFamilies(t *testing.T) {
	owner, peer := newPasswordRecoveryFixture(t), newPasswordRecoveryFixture(t)
	pool, client, tokens := owner.seed(t, "claims-owner")
	_, _, sibling := owner.seed(t, "claims-sibling")
	_, _, other := peer.seed(t, "claims-peer")
	for _, name := range []string{"alpha", "zulu"} {
		owner.call(t, "CreateGroup", map[string]any{"UserPoolId": pool, "GroupName": name}, 200, "")
		owner.call(t, "AdminAddUserToGroup", map[string]any{"UserPoolId": pool, "Username": "subject", "GroupName": name}, 200, "")
	}
	peerBefore := passwordRowsDigest(t, peer.store.db)
	for _, fault := range []string{"query unavailable", "later malformed membership"} {
		t.Run(fault, func(t *testing.T) {
			healthyBefore := passwordRowsDigest(t, owner.store.db)
			const badName = "zz damaged"
			if fault == "later malformed membership" {
				// Simulate a damaged saved third group, preserving real FK integrity.
				// The two actual native groups sort first, so this is not an empty-read test.
				tx, err := owner.store.db.Begin()
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				gen := newDirectoryID()
				now := time.Now().UnixMilli()
				for _, query := range []struct {
					sql  string
					args []any
				}{
					{"INSERT INTO aws_cognito_groups(account,region,pool_id,name,created_ms,modified_ms) VALUES(?,?,?,?,?,?)", []any{passwordRecoveryScope.Account, passwordRecoveryScope.Region, pool, badName, now, now}},
					{"INSERT INTO aws_cognito_membership_groups(account,region,pool_id,name,generation) VALUES(?,?,?,?,?)", []any{passwordRecoveryScope.Account, passwordRecoveryScope.Region, pool, badName, gen}},
					{"INSERT INTO aws_cognito_memberships(account,region,pool_id,generation,sub) SELECT account,region,pool_id,?,sub FROM aws_cognito_native_users WHERE pool_id=? AND username='subject'", []any{gen, pool}},
				} {
					if _, err := tx.Exec(query.sql, query.args...); err != nil {
						t.Fatal(err)
					}
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			before := passwordRowsDigest(t, owner.store.db)
			fired, staged := false, false
			passwordRecoveryRaw(t, owner.store.db, func(c *sqlite3.Conn) error {
				c.UpdateHook(func(op sqlite3.AuthorizerActionCode, _, table string, _ int64) {
					if op == sqlite3.AUTH_INSERT && table == "aws_cognito_password_families" {
						staged = true
					}
				})
				return c.SetAuthorizer(func(op sqlite3.AuthorizerActionCode, table, _, _, _ string) sqlite3.AuthorizerReturnCode {
					if fault == "query unavailable" && staged && op == sqlite3.AUTH_READ && table == "aws_cognito_membership_groups" {
						fired = true
						return sqlite3.AUTH_DENY
					}
					return sqlite3.AUTH_OK
				})
			})
			owner.call(t, "InitiateAuth", passwordRecoveryLogin(client), 500, "InternalErrorException")
			passwordRecoveryReset(t, owner.store.db)
			if !staged || fault == "query unavailable" && !fired {
				t.Fatal("claims refusal did not occur after real family insertion")
			}
			owner.reopen(t)
			if passwordRowsDigest(t, owner.store.db) != before || passwordRowsDigest(t, peer.store.db) != peerBefore {
				t.Fatal("claims failure published a partial family or changed peer")
			}
			owner.call(t, "GetUser", map[string]any{"AccessToken": tokens["AccessToken"]}, 200, "")
			owner.call(t, "GetUser", map[string]any{"AccessToken": sibling["AccessToken"]}, 200, "")
			peer.call(t, "GetUser", map[string]any{"AccessToken": other["AccessToken"]}, 200, "")
			if fault == "later malformed membership" {
				res, err := owner.store.db.Exec("DELETE FROM aws_cognito_groups WHERE pool_id=? AND name=?", pool, badName)
				if err != nil {
					t.Fatal(err)
				}
				if n, err := res.RowsAffected(); err != nil || n != 1 {
					t.Fatal("damaged group repair did not address exactly one row")
				}
			}
			if passwordRowsDigest(t, owner.store.db) != healthyBefore {
				t.Fatal("repair did not restore the original two valid memberships")
			}
			issued := owner.call(t, "InitiateAuth", passwordRecoveryLogin(client), 200, "")["AuthenticationResult"].(map[string]any)
			access := issued["AccessToken"].(string)
			owner.call(t, "GetUser", map[string]any{"AccessToken": access}, 200, "") // Native signature/family verification precedes metadata inspection.
			parts := strings.Split(access, ".")
			if len(parts) != 3 {
				t.Fatal("issued token shape differs")
			}
			payload, err := base64.RawURLEncoding.DecodeString(parts[1])
			if err != nil {
				t.Fatal(err)
			}
			var claims map[string]any
			if err := json.Unmarshal(payload, &claims); err != nil {
				t.Fatal(err)
			}
			names, ok := claims["cognito:groups"].([]any)
			if !ok || len(names) != 2 || names[0] != "alpha" || names[1] != "zulu" {
				t.Fatal("repaired issuance omitted or fabricated real saved group claims")
			}
			if passwordRowsDigest(t, peer.store.db) != peerBefore {
				t.Fatal("claims recovery changed peer")
			}
		})
	}
}

func TestPasswordRejectedSavedUserAndClientReadsRecover(t *testing.T) {
	owner, peer := newPasswordRecoveryFixture(t), newPasswordRecoveryFixture(t)
	pool, client, tokens := owner.seed(t, "saved-user-owner")
	identity := owner.call(t, "GetUser", map[string]any{"AccessToken": tokens["AccessToken"]}, 200, "")
	_, _, sibling := owner.seed(t, "saved-user-sibling")
	_, _, other := peer.seed(t, "saved-user-peer")
	var salt, verifier []byte
	var status, clientName string
	var modified, clientCreated int64
	if err := owner.store.db.QueryRow("SELECT salt,verifier,status,modified_ms FROM aws_cognito_native_users WHERE pool_id=? AND username='subject'", pool).Scan(&salt, &verifier, &status, &modified); err != nil {
		t.Fatal(err)
	}
	if err := owner.store.db.QueryRow("SELECT name,created_ms FROM aws_cognito_password_clients WHERE id=?", client).Scan(&clientName, &clientCreated); err != nil {
		t.Fatal(err)
	}
	peerBefore := passwordRowsDigest(t, peer.store.db)
	for _, damage := range []string{"salt width", "verifier width", "status malformed", "status no longer confirmed", "modified before creation", "user read unavailable", "password proof read unavailable", "client name malformed", "client creation malformed"} {
		t.Run(damage, func(t *testing.T) {
			before := passwordRowsDigest(t, owner.store.db)
			var err error
			switch damage {
			case "salt width":
				_, err = owner.store.db.Exec("UPDATE aws_cognito_native_users SET salt=? WHERE pool_id=? AND username='subject'", []byte{0}, pool)
			case "verifier width":
				_, err = owner.store.db.Exec("UPDATE aws_cognito_native_users SET verifier=? WHERE pool_id=? AND username='subject'", []byte{0}, pool)
			case "status malformed":
				_, err = owner.store.db.Exec("UPDATE aws_cognito_native_users SET status='CORRUPT' WHERE pool_id=? AND username='subject'", pool)
			case "status no longer confirmed":
				_, err = owner.store.db.Exec("UPDATE aws_cognito_native_users SET status='UNCONFIRMED' WHERE pool_id=? AND username='subject'", pool)
			case "modified before creation":
				_, err = owner.store.db.Exec("UPDATE aws_cognito_native_users SET modified_ms=created_ms-1 WHERE pool_id=? AND username='subject'", pool)
			case "client name malformed":
				_, err = owner.store.db.Exec("UPDATE aws_cognito_password_clients SET name=? WHERE id=?", "invalid\nname", client)
			case "client creation malformed":
				_, err = owner.store.db.Exec("UPDATE aws_cognito_password_clients SET created_ms=0 WHERE id=?", client)
			}
			if err != nil {
				t.Fatal(err)
			}
			damaged := passwordRowsDigest(t, owner.store.db)
			fired := false
			passwordRecoveryRaw(t, owner.store.db, func(c *sqlite3.Conn) error {
				return c.SetAuthorizer(func(op sqlite3.AuthorizerActionCode, table, col, _, _ string) sqlite3.AuthorizerReturnCode {
					if op == sqlite3.AUTH_READ && table == "aws_cognito_native_users" && (damage == "user read unavailable" || damage == "password proof read unavailable" && col == "salt") {
						fired = true
						return sqlite3.AUTH_DENY
					}
					return sqlite3.AUTH_OK
				})
			})
			loginStatus, loginCode := 500, "InternalErrorException"
			if damage == "status no longer confirmed" {
				loginStatus, loginCode = 400, "UserNotConfirmedException"
			}
			owner.call(t, "InitiateAuth", passwordRecoveryLogin(client), loginStatus, loginCode)
			// Existing real access sessions do not re-check password verifiers or app
			// client display metadata, but must reject invalid saved subject state.
			getStatus, getCode := 200, ""
			switch damage {
			case "status malformed", "modified before creation", "user read unavailable":
				getStatus, getCode = 500, "InternalErrorException"
			case "status no longer confirmed":
				getStatus, getCode = 400, "NotAuthorizedException"
			}
			owner.call(t, "GetUser", map[string]any{"AccessToken": tokens["AccessToken"]}, getStatus, getCode)
			passwordRecoveryReset(t, owner.store.db)
			if (damage == "user read unavailable" || damage == "password proof read unavailable") && !fired {
				t.Fatal("requested user read fault was not observed")
			}
			if strings.HasPrefix(damage, "client ") {
				owner.call(t, "DescribeUserPoolClient", map[string]any{"UserPoolId": pool, "ClientId": client}, 500, "InternalErrorException")
			}
			owner.reopen(t)
			if passwordRowsDigest(t, owner.store.db) != damaged || passwordRowsDigest(t, peer.store.db) != peerBefore {
				t.Fatal("failed stored-data read published a family or changed adjacent data")
			}
			owner.call(t, "GetUser", map[string]any{"AccessToken": sibling["AccessToken"]}, 200, "")
			peer.call(t, "GetUser", map[string]any{"AccessToken": other["AccessToken"]}, 200, "")
			if _, err := owner.store.db.Exec("UPDATE aws_cognito_native_users SET salt=?,verifier=?,status=?,modified_ms=? WHERE pool_id=? AND username='subject'", salt, verifier, status, modified, pool); err != nil {
				t.Fatal(err)
			}
			if _, err := owner.store.db.Exec("UPDATE aws_cognito_password_clients SET name=?,created_ms=? WHERE id=?", clientName, clientCreated, client); err != nil {
				t.Fatal(err)
			}
			if passwordRowsDigest(t, owner.store.db) != before {
				t.Fatal("targeted repair did not restore original saved data")
			}
			owner.reopen(t)
			if restored := owner.call(t, "GetUser", map[string]any{"AccessToken": tokens["AccessToken"]}, 200, ""); !reflect.DeepEqual(restored, identity) {
				t.Fatal("repaired original access changed actual subject identity")
			}
			issued := owner.call(t, "InitiateAuth", passwordRecoveryLogin(client), 200, "")["AuthenticationResult"].(map[string]any)
			if current := owner.call(t, "GetUser", map[string]any{"AccessToken": issued["AccessToken"]}, 200, ""); !reflect.DeepEqual(current, identity) {
				t.Fatal("repaired newly issued access changed actual subject identity")
			}
			if passwordRowsDigest(t, peer.store.db) != peerBefore {
				t.Fatal("saved-data repair changed peer")
			}
		})
	}
}

func TestPasswordMalformedActualRefreshFamilyReadRecovery(t *testing.T) {
	owner, peer := newPasswordRecoveryFixture(t), newPasswordRecoveryFixture(t)
	_, client, tokens := owner.seed(t, "family-owner")
	identity := owner.call(t, "GetUser", map[string]any{"AccessToken": tokens["AccessToken"]}, 200, "")
	_, _, sibling := owner.seed(t, "family-sibling")
	_, _, other := peer.seed(t, "family-peer")
	digest := sha256.Sum256([]byte(tokens["RefreshToken"].(string)))
	var issued int64
	if err := owner.store.db.QueryRow("SELECT issued FROM aws_cognito_password_families WHERE digest=?", digest[:]).Scan(&issued); err != nil || issued <= 0 {
		t.Fatal("missing actual saved family", err)
	}
	before, peerBefore := passwordRowsDigest(t, owner.store.db), passwordRowsDigest(t, peer.store.db)
	// This is malformed durable metadata, not a simulated expiry or fabricated token.
	if _, err := owner.store.db.Exec("UPDATE aws_cognito_password_families SET issued=0 WHERE digest=?", digest[:]); err != nil {
		t.Fatal(err)
	}
	damaged := passwordRowsDigest(t, owner.store.db)
	refresh := map[string]any{"ClientId": client, "AuthFlow": "REFRESH_TOKEN_AUTH", "AuthParameters": map[string]any{"REFRESH_TOKEN": tokens["RefreshToken"]}}
	owner.call(t, "InitiateAuth", refresh, 500, "InternalErrorException")
	owner.call(t, "GetUser", map[string]any{"AccessToken": tokens["AccessToken"]}, 500, "InternalErrorException")
	owner.reopen(t)
	if passwordRowsDigest(t, owner.store.db) != damaged || passwordRowsDigest(t, peer.store.db) != peerBefore {
		t.Fatal("bad family read mutated stored data")
	}
	owner.call(t, "GetUser", map[string]any{"AccessToken": sibling["AccessToken"]}, 200, "")
	peer.call(t, "GetUser", map[string]any{"AccessToken": other["AccessToken"]}, 200, "")
	if _, err := owner.store.db.Exec("UPDATE aws_cognito_password_families SET issued=? WHERE digest=?", issued, digest[:]); err != nil {
		t.Fatal(err)
	}
	if passwordRowsDigest(t, owner.store.db) != before {
		t.Fatal("actual family repair changed unrelated persisted values")
	}
	recovered := owner.call(t, "InitiateAuth", refresh, 200, "")["AuthenticationResult"].(map[string]any)
	if current := owner.call(t, "GetUser", map[string]any{"AccessToken": recovered["AccessToken"]}, 200, ""); !reflect.DeepEqual(current, identity) {
		t.Fatal("recovered refresh changed the actual original subject identity")
	}
	if passwordRowsDigest(t, owner.store.db) != before || passwordRowsDigest(t, peer.store.db) != peerBefore {
		t.Fatal("healthy refresh should retain the same actual family and peer")
	}
}

func TestPasswordClientRefusedFamilyCascadePreservesBothSessions(t *testing.T) {
	owner, peer := newPasswordRecoveryFixture(t), newPasswordRecoveryFixture(t)
	pool, client, first := owner.seed(t, "cascade-owner")
	_, _, other := peer.seed(t, "cascade-peer")
	second := owner.call(t, "InitiateAuth", passwordRecoveryLogin(client), 200, "")["AuthenticationResult"].(map[string]any)
	siblingClient := owner.call(t, "CreateUserPoolClient", passwordRecoveryClientFields(pool), 200, "")["UserPoolClient"].(map[string]any)["ClientId"].(string)
	sibling := owner.call(t, "InitiateAuth", passwordRecoveryLogin(siblingClient), 200, "")["AuthenticationResult"].(map[string]any)
	var count int
	if err := owner.store.db.QueryRow("SELECT count(*) FROM aws_cognito_password_families WHERE client_id=?", client).Scan(&count); err != nil || count != 2 {
		t.Fatal("two actual target families were not persisted", err)
	}
	before, peerBefore := passwordRowsDigest(t, owner.store.db), passwordRowsDigest(t, peer.store.db)
	if _, err := owner.store.db.Exec("CREATE TEMP TRIGGER password_child_delete_fault BEFORE DELETE ON aws_cognito_password_families WHEN OLD.client_id='" + client + "' BEGIN SELECT RAISE(IGNORE); END"); err != nil {
		t.Fatal(err)
	}
	fields := map[string]any{"UserPoolId": pool, "ClientId": client}
	owner.call(t, "DeleteUserPoolClient", fields, 500, "InternalErrorException")
	if _, err := owner.store.db.Exec("DROP TRIGGER password_child_delete_fault"); err != nil {
		t.Fatal(err)
	}
	owner.reopen(t)
	if passwordRowsDigest(t, owner.store.db) != before || passwordRowsDigest(t, peer.store.db) != peerBefore {
		t.Fatal("refused child cascade changed clients, families or peer")
	}
	for _, family := range []map[string]any{first, second, sibling} {
		owner.call(t, "GetUser", map[string]any{"AccessToken": family["AccessToken"]}, 200, "")
	}
	owner.call(t, "DeleteUserPoolClient", fields, 200, "")
	owner.reopen(t)
	owner.call(t, "DescribeUserPoolClient", fields, 400, "ResourceNotFoundException")
	for _, family := range []map[string]any{first, second} {
		owner.call(t, "GetUser", map[string]any{"AccessToken": family["AccessToken"]}, 400, "NotAuthorizedException")
	}
	owner.call(t, "DescribeUserPoolClient", map[string]any{"UserPoolId": pool, "ClientId": siblingClient}, 200, "")
	owner.call(t, "GetUser", map[string]any{"AccessToken": sibling["AccessToken"]}, 200, "")
	peer.call(t, "GetUser", map[string]any{"AccessToken": other["AccessToken"]}, 200, "")
	if passwordRowsDigest(t, peer.store.db) != peerBefore {
		t.Fatal("healthy cascade recovery changed peer")
	}
}

func TestPasswordMatchedCountStillRequiresExactSavedReadback(t *testing.T) {
	owner, peer := newPasswordRecoveryFixture(t), newPasswordRecoveryFixture(t)
	_, _, sibling := owner.seed(t, "matched-count-sibling")
	_, _, other := peer.seed(t, "matched-count-peer")
	peerBefore := passwordRowsDigest(t, peer.store.db)
	for _, operation := range []string{"CreateUserPoolClient", "AdminConfirmSignUp", "InitiateAuth"} {
		t.Run(operation, func(t *testing.T) {
			var pool, client, sub string
			var originalIdentity map[string]any
			var fields map[string]any
			if operation == "CreateUserPoolClient" {
				p, err := owner.store.create(t.Context(), passwordRecoveryScope, "matched-client")
				if err != nil {
					t.Fatal(err)
				}
				pool = p.ID
				fields = passwordRecoveryClientFields(pool)
			} else {
				var initial map[string]any
				pool, client, initial = owner.seed(t, "matched-"+operation)
				originalIdentity = owner.call(t, "GetUser", map[string]any{"AccessToken": initial["AccessToken"]}, 200, "")
				if operation == "AdminConfirmSignUp" {
					result := owner.call(t, "SignUp", map[string]any{"ClientId": client, "Username": "pending", "Password": passwordRecoverySecret}, 200, "")
					sub = result["UserSub"].(string)
					fields = map[string]any{"UserPoolId": pool, "Username": "pending"}
				} else {
					fields = passwordRecoveryLogin(client)
					if err := owner.store.db.QueryRow("SELECT sub FROM aws_cognito_native_users WHERE pool_id=? AND username='subject'", pool).Scan(&sub); err != nil {
						t.Fatal(err)
					}
				}
			}
			// This trusted clock fixes only expected metadata. No keys, tokens, digests,
			// generated physical IDs or authorization decisions are replaced.
			instant := time.Now().Add(time.Second)
			owner.store.authClock = func() time.Time { return instant }
			var trigger string
			switch operation {
			case "CreateUserPoolClient":
				trigger = `CREATE TEMP TRIGGER password_matched_fault BEFORE INSERT ON aws_cognito_password_clients WHEN NEW.pool_id='` + pool + `' BEGIN
INSERT INTO aws_cognito_password_clients(account,region,pool_id,id,name,created_ms,prevent)
VALUES(NEW.account,NEW.region,NEW.pool_id,NEW.id,'substituted',NEW.created_ms,NEW.prevent);
SELECT RAISE(IGNORE); END`
			case "AdminConfirmSignUp":
				trigger = `CREATE TEMP TRIGGER password_matched_fault BEFORE UPDATE OF status ON aws_cognito_native_users WHEN OLD.sub='` + sub + `' BEGIN
UPDATE aws_cognito_native_users SET status=NEW.status,modified_ms=NEW.modified_ms+1 WHERE sub=OLD.sub;
SELECT RAISE(IGNORE); END`
			case "InitiateAuth":
				trigger = `CREATE TEMP TRIGGER password_matched_fault BEFORE INSERT ON aws_cognito_password_families WHEN NEW.client_id='` + client + `' BEGIN
INSERT INTO aws_cognito_password_families(account,region,pool_id,client_id,sub,origin_jti,issued,expires,revoked,digest)
VALUES(NEW.account,NEW.region,NEW.pool_id,NEW.client_id,NEW.sub,NEW.origin_jti,NEW.issued+1,NEW.expires+1,NEW.revoked,NEW.digest);
SELECT RAISE(IGNORE); END`
			}
			if _, err := owner.store.db.Exec(trigger); err != nil {
				t.Fatal(err)
			}
			before := passwordRowsDigest(t, owner.store.db)
			raw, err := json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			var f map[string]json.RawMessage
			if err := json.Unmarshal(raw, &f); err != nil {
				t.Fatal(err)
			}
			tx, err := owner.store.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			countBefore, err := directoryChanges(t.Context(), tx)
			if err != nil {
				t.Fatal(err)
			}
			var out any
			switch operation {
			case "CreateUserPoolClient":
				out, err = owner.store.createPasswordClient(t.Context(), tx, passwordRecoveryScope, pool, f)
			case "AdminConfirmSignUp":
				err = owner.store.confirmNativeUser(t.Context(), tx, passwordRecoveryScope, pool, f)
			case "InitiateAuth":
				var c passwordClient
				c, err = getPasswordClient(t.Context(), tx, passwordRecoveryScope.Account, client)
				if err != nil {
					t.Fatal(err)
				}
				out, err = owner.store.userGrant(t.Context(), tx, c, "http://"+owner.addr.Addr().String()+PasswordIssuerPath+pool, operation, f)
			}
			// userGrant's any result can hold a typed nil map from issuance.
			// It contains no output; a non-nil map must still fail this oracle.
			if typed, ok := out.(map[string]any); ok && typed == nil {
				out = nil
			}
			if !errors.Is(err, errDirectoryMutation) || out != nil {
				t.Fatalf("matching-count readback refusal differs: error type=%T expected=%t output type=%T", err, errors.Is(err, errDirectoryMutation), out)
			}
			countAfter, err := directoryChanges(t.Context(), tx)
			if err != nil {
				t.Fatal(err)
			}
			var outerChanges int
			if err := tx.QueryRow("SELECT changes()").Scan(&outerChanges); err != nil {
				t.Fatal(err)
			}
			// The real inner write satisfies the production total-change guard (one).
			// The ignored outer statement reports zero; do not mislabel its RowsAffected.
			if countAfter-countBefore != 1 || outerChanges != 0 {
				t.Fatal("same-count SQL replacement was not actually staged")
			}
			switch operation {
			case "CreateUserPoolClient":
				var id, name string
				if err := tx.QueryRow("SELECT id,name FROM aws_cognito_password_clients WHERE pool_id=?", pool).Scan(&id, &name); err != nil {
					t.Fatal(err)
				}
				if !passwordClientID.MatchString(id) || name != "substituted" {
					t.Fatal("transaction did not contain the wrong real client metadata")
				}
			case "AdminConfirmSignUp":
				var savedSub, status string
				var modified int64
				if err := tx.QueryRow("SELECT sub,status,modified_ms FROM aws_cognito_native_users WHERE pool_id=? AND username='pending'", pool).Scan(&savedSub, &status, &modified); err != nil {
					t.Fatal(err)
				}
				if savedSub != sub || status != "CONFIRMED" || modified != instant.UnixMilli()+1 {
					t.Fatal("transaction did not contain the wrong confirmation metadata")
				}
			case "InitiateAuth":
				var savedSub string
				var issued, expires int64
				var families int
				if err := tx.QueryRow("SELECT sub,issued,expires FROM aws_cognito_password_families WHERE client_id=? ORDER BY rowid DESC LIMIT 1", client).Scan(&savedSub, &issued, &expires); err != nil {
					t.Fatal(err)
				}
				if err := tx.QueryRow("SELECT count(*) FROM aws_cognito_password_families WHERE client_id=?", client).Scan(&families); err != nil {
					t.Fatal(err)
				}
				if savedSub != sub || issued != instant.Unix()+1 || expires-issued != passwordRefreshSeconds || families != 2 {
					t.Fatal("transaction did not contain the wrong new family metadata")
				}
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			if passwordRowsDigest(t, owner.store.db) != before || passwordRowsDigest(t, peer.store.db) != peerBefore {
				t.Fatal("private readback probe escaped rollback")
			}
			// The ordinary native entry point must also refuse without returning any
			// proposed identifier or credential, and owns its own rollback transaction.
			owner.call(t, operation, fields, 500, "InternalErrorException")
			if _, err := owner.store.db.Exec("DROP TRIGGER password_matched_fault"); err != nil {
				t.Fatal(err)
			}
			owner.reopen(t)
			if passwordRowsDigest(t, owner.store.db) != before || passwordRowsDigest(t, peer.store.db) != peerBefore {
				t.Fatal("native readback refusal changed persisted data")
			}
			result := owner.call(t, operation, fields, 200, "")
			switch operation {
			case "CreateUserPoolClient":
				c := result["UserPoolClient"].(map[string]any)
				if c["ClientName"] != "local" || c["UserPoolId"] != pool {
					t.Fatal("healthy retry did not save requested client metadata")
				}
				owner.call(t, "DescribeUserPoolClient", map[string]any{"UserPoolId": pool, "ClientId": c["ClientId"]}, 200, "")
			case "AdminConfirmSignUp":
				saved := owner.call(t, "AdminGetUser", fields, 200, "")
				attrs := saved["UserAttributes"].([]any)
				if saved["Username"] != "pending" || saved["UserStatus"] != "CONFIRMED" || len(attrs) != 1 || attrs[0].(map[string]any)["Value"] != sub {
					t.Fatal("healthy confirmation changed actual pending identity")
				}
				issued := owner.call(t, "InitiateAuth", map[string]any{"ClientId": client, "AuthFlow": "USER_PASSWORD_AUTH", "AuthParameters": map[string]string{"USERNAME": "pending", "PASSWORD": passwordRecoverySecret}}, 200, "")["AuthenticationResult"].(map[string]any)
				if owner.call(t, "GetUser", map[string]any{"AccessToken": issued["AccessToken"]}, 200, "")["Username"] != "pending" {
					t.Fatal("healthy confirmed session differs")
				}
			case "InitiateAuth":
				issued := result["AuthenticationResult"].(map[string]any)
				if got := owner.call(t, "GetUser", map[string]any{"AccessToken": issued["AccessToken"]}, 200, ""); !reflect.DeepEqual(got, originalIdentity) {
					t.Fatal("healthy family retry changed the original subject")
				}
			}
			owner.call(t, "GetUser", map[string]any{"AccessToken": sibling["AccessToken"]}, 200, "")
			peer.call(t, "GetUser", map[string]any{"AccessToken": other["AccessToken"]}, 200, "")
			if passwordRowsDigest(t, peer.store.db) != peerBefore {
				t.Fatal("readback recovery changed peer")
			}
		})
	}
}
