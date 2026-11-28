package cognitoidp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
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
