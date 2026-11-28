package cognitoidp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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
	case "CreateUserPoolClient", "DescribeUserPoolClient", "DeleteUserPoolClient", "AdminConfirmSignUp", "AdminGetUser":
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
