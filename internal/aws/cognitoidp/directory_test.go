package cognitoidp

import (
	"bytes"
	"context"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
)

func TestNativeDirectoryMemberships(t *testing.T) {
	s, _ := poolFixture(t)
	peer, _ := poolFixture(t)
	ctx := t.Context()
	scope := Scope{"012345678901", "us-east-1"}
	actor := Actor{"signer", "member"}
	allow := true
	var action, resource string
	handler := func(store *Store, a Actor) http.Handler {
		return NewHTTPHandler(store, scope, a, func(_ context.Context, op, arn string) bool { action, resource = op, arn; return allow })
	}
	pool := func(st *Store) string {
		p, e := st.create(ctx, scope, "directory")
		if e != nil {
			t.Fatal(e)
		}
		return p.ID
	}
	primary, other, remote := pool(s), pool(s), pool(peer)
	h, ph := handler(s, actor), handler(peer, actor)
	call := func(target http.Handler, pool, op string, in map[string]any, status int, code string) map[string]any {
		in["UserPoolId"] = pool
		return groupWire(t, target, op, in, status, code)
	}
	create := func(target http.Handler, pool, name string) map[string]any {
		return call(target, pool, "AdminCreateUser", map[string]any{"Username": name, "MessageAction": "SUPPRESS", "TemporaryPassword": "Ordinary.Synthetic8"}, 200, "")["User"].(map[string]any)
	}
	sub := func(u map[string]any) string { return u["Attributes"].([]any)[0].(map[string]any)["Value"].(string) }
	get := func(target http.Handler, pool, name string) map[string]any {
		return call(target, pool, "AdminGetUser", map[string]any{"Username": name}, 200, "")
	}
	group := func(target http.Handler, pool, name string) {
		call(target, pool, "CreateGroup", map[string]any{"GroupName": name}, 200, "")
	}
	edge := func(target http.Handler, pool, op, user, g string, status int, code string) {
		if out := call(target, pool, op, map[string]any{"Username": user, "GroupName": g}, status, code); status == 200 && out != nil {
			t.Fatal("nonempty acknowledgement")
		}
	}
	a := create(h, primary, "alpha")
	b := create(h, primary, "beta")
	foreign := create(h, other, "alpha")
	far := create(ph, remote, "alpha")
	if sub(a) == sub(b) || sub(a) == sub(far) || sub(a) == sub(foreign) || a["UserStatus"] != "FORCE_CHANGE_PASSWORD" || a["Enabled"] != true {
		t.Fatal("wrong physical subject")
	}
	if u := get(h, primary, sub(a)); u["Username"] != "alpha" || u["UserCreateDate"] != a["UserCreateDate"] || !reflect.DeepEqual(u["UserAttributes"], a["Attributes"]) {
		t.Fatal("lookup projection mismatch")
	}
	var salt1, salt2, hash1, hash2 []byte
	for i, u := range []map[string]any{a, b} {
		var salt, hash []byte
		if err := s.db.QueryRow("SELECT salt,verifier FROM aws_cognito_native_users WHERE sub=?", sub(u)).Scan(&salt, &hash); err != nil {
			t.Fatal(err)
		}
		want, err := pbkdf2.Key(sha256.New, "Ordinary.Synthetic8", salt, 600000, 32)
		if err != nil || len(salt) != 16 || !bytes.Equal(want, hash) {
			t.Fatal("incorrect saved verifier")
		}
		if i == 0 {
			salt1, hash1 = salt, hash
		} else {
			salt2, hash2 = salt, hash
		}
	}
	if bytes.Equal(salt1, salt2) || bytes.Equal(hash1, hash2) {
		t.Fatal("credential material reused")
	}
	call(h, primary, "AdminCreateUser", map[string]any{"Username": sub(a), "MessageAction": "SUPPRESS"}, 400, "UsernameExistsException")
	for _, bad := range []map[string]any{{"Username": "missing-action"}, {"Username": "mail", "MessageAction": "RESEND"}, {"Username": "attrs", "MessageAction": "SUPPRESS", "UserAttributes": []map[string]string{{"Name": "sub", "Value": sub(a)}}}} {
		call(h, primary, "AdminCreateUser", bad, 400, "InvalidParameterException")
	}
	call(h, primary, "AdminCreateUser", map[string]any{"Username": "weak", "MessageAction": "SUPPRESS", "TemporaryPassword": "short"}, 400, "InvalidPasswordException")
	for _, p := range []string{primary, other} {
		group(h, p, "engineers")
	}
	group(h, primary, "mentors")
	group(ph, remote, "engineers")
	edge(ph, remote, "AdminAddUserToGroup", sub(far), "engineers", 200, "")
	for _, g := range []string{"engineers", "mentors"} {
		edge(h, primary, "AdminAddUserToGroup", sub(a), g, 200, "")
	}
	edge(h, primary, "AdminAddUserToGroup", "beta", "engineers", 200, "")
	edge(h, primary, "AdminAddUserToGroup", "beta", "engineers", 200, "")
	page := func(target http.Handler, pool, op, selector, name string, limit int, token string, status int, code string) map[string]any {
		in := map[string]any{selector: name, "Limit": limit}
		if token != "" {
			in["NextToken"] = token
		}
		return call(target, pool, op, in, status, code)
	}
	listUsers, listGroups := "ListUsersInGroup", "AdminListGroupsForUser"
	up := page(h, primary, listUsers, "GroupName", "engineers", 1, "", 200, "")
	if !reflect.DeepEqual(up["Users"], []any{a}) {
		t.Fatal("first users page")
	}
	ut := up["NextToken"].(string)
	gp := page(h, primary, listGroups, "Username", "alpha", 1, "", 200, "")
	if gp["Groups"].([]any)[0].(map[string]any)["GroupName"] != "engineers" {
		t.Fatal("first groups page")
	}
	gt := gp["NextToken"].(string)
	next := page(h, primary, listUsers, "GroupName", "engineers", 1, ut, 200, "")
	if !reflect.DeepEqual(next["Users"], []any{b}) || next["NextToken"] != nil {
		t.Fatal("last users page")
	}
	next = page(h, primary, listGroups, "Username", sub(a), 1, gt, 200, "")
	if next["Groups"].([]any)[0].(map[string]any)["GroupName"] != "mentors" || next["NextToken"] != nil {
		t.Fatal("last groups page")
	}
	page(h, primary, listGroups, "Username", "alpha", 1, ut, 400, "InvalidParameterException")
	page(ph, remote, listUsers, "GroupName", "engineers", 1, ut, 400, "InvalidParameterException")
	page(h, other, listUsers, "GroupName", "engineers", 1, ut, 400, "InvalidParameterException")
	page(handler(s, Actor{"other", "member"}), primary, listUsers, "GroupName", "engineers", 1, ut, 400, "InvalidParameterException")
	page(h, primary, listUsers, "GroupName", "engineers", 2, ut, 400, "InvalidParameterException")
	page(h, primary, listGroups, "Username", "alpha", 61, "", 400, "InvalidParameterException")
	if x := page(h, primary, listUsers, "GroupName", "engineers", 0, "", 200, ""); len(x["Users"].([]any)) != 0 || x["NextToken"] != nil {
		t.Fatal("limit zero")
	}
	allow = false
	page(h, primary, listUsers, "GroupName", "engineers", 1, ut, 403, "AccessDeniedException")
	edge(h, primary, "AdminAddUserToGroup", "missing", "engineers", 403, "AccessDeniedException")
	if action != "cognito-idp:AdminAddUserToGroup" || resource != scope.arn(primary) {
		t.Fatal(action, resource)
	}
	allow = true
	edge(h, primary, "AdminAddUserToGroup", "missing", "engineers", 400, "UserNotFoundException")
	edge(h, primary, "AdminAddUserToGroup", "alpha", "missing", 400, "ResourceNotFoundException")
	edge(h, primary, "AdminRemoveUserFromGroup", "beta", "engineers", 200, "")
	edge(h, primary, "AdminRemoveUserFromGroup", "beta", "engineers", 200, "")
	fresh := page(h, primary, listUsers, "GroupName", "engineers", 1, "", 200, "")
	if !reflect.DeepEqual(fresh["Users"], []any{a}) || fresh["NextToken"] != nil {
		t.Fatal("stale reverse projection")
	}
	call(h, primary, "DeleteGroup", map[string]any{"GroupName": "engineers"}, 200, "")
	group(h, primary, "engineers")
	page(h, primary, listUsers, "GroupName", "engineers", 1, ut, 400, "InvalidParameterException")
	if x := page(h, primary, listGroups, "Username", sub(a), 2, "", 200, ""); len(x["Groups"].([]any)) != 1 || x["Groups"].([]any)[0].(map[string]any)["GroupName"] != "mentors" {
		t.Fatal("group removal affected sibling")
	}
	call(h, primary, "AdminDeleteUser", map[string]any{"Username": sub(a)}, 200, "")
	call(h, primary, "AdminGetUser", map[string]any{"Username": sub(a)}, 400, "UserNotFoundException")
	call(h, primary, "AdminCreateUser", map[string]any{"Username": sub(a), "MessageAction": "SUPPRESS"}, 400, "UsernameExistsException")
	call(h, primary, "AdminGetUser", map[string]any{"Username": sub(a)}, 400, "UserNotFoundException")
	manual := create(h, primary, "12345678-0000-4000-8000-000000000987")
	if sub(manual) == "12345678-0000-4000-8000-000000000987" {
		t.Fatal("service subject and caller-chosen name collided")
	}
	a2 := create(h, primary, "alpha")
	if sub(a2) == sub(a) {
		t.Fatal("rebound sub")
	}
	page(h, primary, listGroups, "Username", "alpha", 1, gt, 400, "InvalidParameterException")
	if x := page(h, primary, listGroups, "Username", "alpha", 2, "", 200, ""); len(x["Groups"].([]any)) != 0 {
		t.Fatal("rebound memberships")
	}
	if x := page(ph, remote, listUsers, "GroupName", "engineers", 2, "", 200, ""); !reflect.DeepEqual(x["Users"], []any{far}) {
		t.Fatal("peer changed")
	}
	if get(h, other, "alpha")["Username"] != "alpha" {
		t.Fatal("sibling changed")
	}
}

func TestNativeDirectoryQuotaAndRollback(t *testing.T) {
	s, _ := poolFixture(t)
	ctx := t.Context()
	scope := Scope{"012345678901", "us-east-1"}
	actor := Actor{"signer", "member"}
	pool, err := s.create(ctx, scope, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	h := NewHTTPHandler(s, scope, actor, func(context.Context, string, string) bool { return true })
	call := func(op string, fields map[string]any, status int, code string) map[string]any {
		fields["UserPoolId"] = pool.ID
		return groupWire(t, h, op, fields, status, code)
	}
	call("AdminCreateUser", map[string]any{"Username": "reader", "MessageAction": "SUPPRESS"}, 200, "")
	for i := 0; i <= MembershipLimit; i++ {
		name := fmt.Sprintf("group%03d", i)
		call("CreateGroup", map[string]any{"GroupName": name}, 200, "")
		if i < MembershipLimit {
			call("AdminAddUserToGroup", map[string]any{"Username": "reader", "GroupName": name}, 200, "")
		}
	}
	link := func(op, group string, status int, code string) {
		call(op, map[string]any{"Username": "reader", "GroupName": group}, status, code)
	}
	link("AdminAddUserToGroup", "group000", 200, "")
	link("AdminAddUserToGroup", "group100", 400, "InvalidParameterException")
	link("AdminRemoveUserFromGroup", "group000", 200, "")
	link("AdminAddUserToGroup", "group100", 200, "")
	for _, op := range []string{"AdminRemoveUserFromGroup", "AdminAddUserToGroup", "AdminDeleteUser", "AdminCreateUser"} {
		for _, cause := range []string{"cancel", "deadline"} {
			t.Run(op+"/"+cause, func(t *testing.T) {
				in := directoryInput{pool: pool.ID, username: "reader", group: "group001"}
				table := "aws_cognito_memberships"
				if op == "AdminAddUserToGroup" {
					link("AdminRemoveUserFromGroup", "group001", 200, "")
				}
				if op == "AdminDeleteUser" || op == "AdminCreateUser" {
					table = "aws_cognito_native_users"
					in.group = ""
					if op == "AdminCreateUser" {
						in.username = "new-user"
					}
				}
				snapshot := func() string {
					var all strings.Builder
					for _, q := range []string{"SELECT quote(sub) FROM aws_cognito_directory_subjects ORDER BY sub", "SELECT quote(username)||quote(sub)||quote(created_ms)||quote(enabled)||quote(status)||hex(salt)||hex(verifier) FROM aws_cognito_native_users ORDER BY sub", "SELECT quote(name)||quote(generation) FROM aws_cognito_membership_groups ORDER BY name", "SELECT quote(generation)||quote(sub) FROM aws_cognito_memberships ORDER BY generation,sub"} {
						rows, e := s.db.Query(q)
						if e != nil {
							t.Fatal(e)
						}
						for rows.Next() {
							var z string
							if e := rows.Scan(&z); e != nil {
								t.Fatal(e)
							}
							all.WriteString(z)
						}
						if e = rows.Err(); e != nil {
							t.Fatal(e)
						}
						rows.Close()
					}
					return all.String()
				}
				before := snapshot()
				var staged atomic.Bool
				var held context.Context
				var cancel context.CancelFunc
				if cause == "cancel" {
					held, cancel = context.WithCancel(t.Context())
				} else {
					held, cancel = context.WithTimeout(t.Context(), 1800*time.Millisecond)
				}
				defer cancel()
				groupHook(t, s.db, func(_ sqlite3.AuthorizerActionCode, _, got string, _ int64) {
					if got == table && held.Err() == nil && staged.CompareAndSwap(false, true) {
						if cause == "cancel" {
							cancel()
						} else {
							<-held.Done()
						}
					}
				})
				out, err := s.directory(held, scope, actor, op, in)
				groupHook(t, s.db, nil)
				if err == nil || out != nil || !staged.Load() || before != snapshot() {
					t.Fatal("interrupted staged mutation changed directory")
				}
				if _, err = s.directory(t.Context(), scope, actor, op, in); err != nil {
					t.Fatal(err)
				}
				switch op {
				case "AdminRemoveUserFromGroup":
					link("AdminAddUserToGroup", "group001", 200, "")
				case "AdminCreateUser":
					call("AdminDeleteUser", map[string]any{"Username": "new-user"}, 200, "")
				case "AdminDeleteUser":
					call("AdminCreateUser", map[string]any{"Username": "reader", "MessageAction": "SUPPRESS"}, 200, "")
					link("AdminAddUserToGroup", "group001", 200, "")
				}
			})
		}
	}
}

// Preserve the complete populated directory, including retired subject names,
// credentials, group incarnations and edges rather than only row counts.
func directoryTestFrame(t *testing.T, s *Store) map[string][]string {
	t.Helper()
	out := make(map[string][]string)
	for _, table := range []string{"aws_cognito_user_pools", "aws_cognito_directory_subjects", "aws_cognito_native_users", "aws_cognito_groups", "aws_cognito_membership_groups", "aws_cognito_memberships"} {
		rows, err := s.db.Query("SELECT * FROM " + table)
		if err != nil {
			t.Fatal(err)
		}
		cols, err := rows.Columns()
		if err != nil {
			rows.Close()
			t.Fatal(err)
		}
		for rows.Next() {
			values := make([]any, len(cols))
			dest := make([]any, len(cols))
			for i := range values {
				dest[i] = &values[i]
			}
			if err := rows.Scan(dest...); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			data, err := json.Marshal(values)
			if err != nil {
				rows.Close()
				t.Fatal(err)
			}
			out[table] = append(out[table], string(data))
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		sort.Strings(out[table])
	}
	return out
}

func directoryFileFixture(t *testing.T, path string) (*Store, *core.Store) {
	t.Helper()
	c, err := core.New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	s, err := NewStore(c.Database())
	if err != nil {
		t.Fatal(err)
	}
	return s, c
}

func TestNativeDirectoryRefusedInsertAfterSubjectReservation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reservation.sqlite")
	s, db := directoryFileFixture(t, path)
	peer, _ := poolFixture(t)
	scope := Scope{"012345678901", "us-east-1"}
	actor := Actor{"fixture", "directory-reader"}
	setup := func(st *Store) (string, http.Handler) {
		p, err := st.create(t.Context(), scope, "reserved")
		if err != nil {
			t.Fatal(err)
		}
		h := NewHTTPHandler(st, scope, actor, func(context.Context, string, string) bool { return true })
		groupWire(t, h, "AdminCreateUser", map[string]any{"UserPoolId": p.ID, "Username": "existing", "MessageAction": "SUPPRESS"}, 200, "")
		return p.ID, h
	}
	pool, h := setup(s)
	_, _ = setup(peer)
	before, peerBefore := directoryTestFrame(t, s), directoryTestFrame(t, peer)
	if _, err := s.db.Exec(`CREATE TEMP TRIGGER refuse_reserved_user BEFORE INSERT ON aws_cognito_native_users BEGIN SELECT RAISE(ABORT,'fixture user refusal'); END`); err != nil {
		t.Fatal(err)
	}
	var reserved atomic.Bool
	groupHook(t, s.db, func(_ sqlite3.AuthorizerActionCode, _, table string, _ int64) {
		if table == "aws_cognito_directory_subjects" {
			reserved.Store(true)
		}
	})
	in := map[string]any{"UserPoolId": pool, "Username": "recoverable", "MessageAction": "SUPPRESS"}
	groupWire(t, h, "AdminCreateUser", in, 500, "InternalErrorException")
	groupHook(t, s.db, nil)
	if !reserved.Load() || !reflect.DeepEqual(before, directoryTestFrame(t, s)) || !reflect.DeepEqual(peerBefore, directoryTestFrame(t, peer)) {
		t.Fatal("refused insert leaked reservation or changed populated directory")
	}
	groupWire(t, h, "AdminGetUser", map[string]any{"UserPoolId": pool, "Username": "recoverable"}, 400, "UserNotFoundException")
	if _, err := s.db.Exec("DROP TRIGGER refuse_reserved_user"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, _ = directoryFileFixture(t, path)
	h = NewHTTPHandler(s, scope, actor, func(context.Context, string, string) bool { return true })
	if !reflect.DeepEqual(before, directoryTestFrame(t, s)) {
		t.Fatal("refused reservation changed after reopen")
	}
	created := groupWire(t, h, "AdminCreateUser", in, 200, "")["User"].(map[string]any)
	sub := created["Attributes"].([]any)[0].(map[string]any)["Value"].(string)
	got := groupWire(t, h, "AdminGetUser", map[string]any{"UserPoolId": pool, "Username": sub}, 200, "")
	if got["Username"] != "recoverable" || !subPattern.MatchString(sub) {
		t.Fatal("repaired insertion did not save actual new user")
	}
	if !reflect.DeepEqual(peerBefore, directoryTestFrame(t, peer)) {
		t.Fatal("recovery changed peer")
	}
}

func TestNativeMembershipPaginationRejectsLaterCorruptRows(t *testing.T) {
	for _, direction := range []string{"ListUsersInGroup", "AdminListGroupsForUser"} {
		t.Run(direction, func(t *testing.T) {
			s, _ := poolFixture(t)
			peer, _ := poolFixture(t)
			scope := Scope{"012345678901", "us-east-1"}
			pool, err := s.create(t.Context(), scope, "pages")
			if err != nil {
				t.Fatal(err)
			}
			pp, err := peer.create(t.Context(), scope, "peer")
			if err != nil {
				t.Fatal(err)
			}
			authorize := func(context.Context, string, string) bool { return true }
			h := NewHTTPHandler(s, scope, Actor{"fixture", "reader"}, authorize)
			ph := NewHTTPHandler(peer, scope, Actor{"fixture", "reader"}, authorize)
			groupWire(t, ph, "CreateGroup", map[string]any{"UserPoolId": pp.ID, "GroupName": "peer"}, 200, "")
			call := func(op string, in map[string]any, status int, code string) map[string]any {
				in["UserPoolId"] = pool.ID
				return groupWire(t, h, op, in, status, code)
			}
			for _, name := range []string{"alpha", "beta"} {
				call("AdminCreateUser", map[string]any{"Username": name, "MessageAction": "SUPPRESS"}, 200, "")
				call("CreateGroup", map[string]any{"GroupName": name}, 200, "")
			}
			for _, edge := range [][2]string{{"alpha", "alpha"}, {"beta", "alpha"}, {"alpha", "beta"}} {
				call("AdminAddUserToGroup", map[string]any{"Username": edge[0], "GroupName": edge[1]}, 200, "")
			}
			in := map[string]any{"Limit": 2}
			field, selector := "Users", "GroupName"
			if direction == "AdminListGroupsForUser" {
				field, selector = "Groups", "Username"
			}
			in[selector] = "alpha"
			original := call(direction, in, 200, "")
			values := original[field].([]any)
			key := "Username"
			if field == "Groups" {
				key = "GroupName"
			}
			if len(values) != 2 || values[0].(map[string]any)[key] != "alpha" || values[1].(map[string]any)[key] != "beta" || original["NextToken"] != nil {
				t.Fatal("healthy native page did not order alpha before beta")
			}
			peerBefore := directoryTestFrame(t, peer)
			var restore func()
			if field == "Users" {
				var old int64
				if err := s.db.QueryRow("SELECT modified_ms FROM aws_cognito_native_users WHERE pool_id=? AND username='beta'", pool.ID).Scan(&old); err != nil {
					t.Fatal(err)
				}
				if _, err := s.db.Exec("UPDATE aws_cognito_native_users SET modified_ms=-1 WHERE pool_id=? AND username='beta'", pool.ID); err != nil {
					t.Fatal(err)
				}
				restore = func() {
					if _, err := s.db.Exec("UPDATE aws_cognito_native_users SET modified_ms=? WHERE pool_id=? AND username='beta'", old, pool.ID); err != nil {
						t.Fatal(err)
					}
				}
			} else {
				if _, err := s.db.Exec("UPDATE aws_cognito_groups SET precedence=-1 WHERE pool_id=? AND name='beta'", pool.ID); err != nil {
					t.Fatal(err)
				}
				restore = func() {
					if _, err := s.db.Exec("UPDATE aws_cognito_groups SET precedence=NULL WHERE pool_id=? AND name='beta'", pool.ID); err != nil {
						t.Fatal(err)
					}
				}
			}
			damaged := directoryTestFrame(t, s)
			rejected := call(direction, in, 500, "InternalErrorException")
			_, hasPage := rejected[field]
			_, hasCursor := rejected["NextToken"]
			if hasPage || hasCursor {
				t.Fatal("corrupt later row exposed a partial page or cursor field")
			}
			if !reflect.DeepEqual(damaged, directoryTestFrame(t, s)) || !reflect.DeepEqual(peerBefore, directoryTestFrame(t, peer)) {
				t.Fatal("failed read changed directory or peer")
			}
			restore()
			if got := call(direction, in, 200, ""); !reflect.DeepEqual(got, original) {
				t.Fatal("repair did not restore full native page")
			}
		})
	}
}

func TestNativeDirectoryWireShapesPreserveAdjacentPage(t *testing.T) {
	s, _ := poolFixture(t)
	peer, _ := poolFixture(t)
	scope := Scope{"012345678901", "us-east-1"}
	actor := Actor{"wire", "reader"}
	authorize := func(context.Context, string, string) bool { return true }
	setup := func(st *Store) (string, http.Handler) {
		p, err := st.create(t.Context(), scope, "wire-directory")
		if err != nil {
			t.Fatal(err)
		}
		h := NewHTTPHandler(st, scope, actor, authorize)
		groupWire(t, h, "CreateGroup", map[string]any{"UserPoolId": p.ID, "GroupName": "members"}, 200, "")
		for _, name := range []string{"alpha", "beta"} {
			groupWire(t, h, "AdminCreateUser", map[string]any{"UserPoolId": p.ID, "Username": name, "MessageAction": "SUPPRESS"}, 200, "")
			groupWire(t, h, "AdminAddUserToGroup", map[string]any{"UserPoolId": p.ID, "Username": name, "GroupName": "members"}, 200, "")
		}
		return p.ID, h
	}
	pool, h := setup(s)
	_, _ = setup(peer)
	first := groupWire(t, h, "ListUsersInGroup", map[string]any{"UserPoolId": pool, "GroupName": "members", "Limit": 1}, 200, "")
	if first["Users"].([]any)[0].(map[string]any)["Username"] != "alpha" {
		t.Fatal("wrong first native member")
	}
	token := first["NextToken"].(string)
	body, mac, ok := strings.Cut(token, ".")
	if !ok {
		t.Fatal("missing real continuation signature")
	}
	signature, err := base64.RawURLEncoding.Strict().DecodeString(mac)
	if err != nil || len(signature) == 0 {
		t.Fatal("invalid actual continuation signature")
	}
	signature[0] ^= 1
	tampered := body + "." + base64.RawURLEncoding.EncodeToString(signature)
	before, peerBefore := directoryTestFrame(t, s), directoryTestFrame(t, peer)
	cases := []struct {
		name, op string
		in       map[string]any
		code     string
	}{
		{"pool type", "AdminGetUser", map[string]any{"UserPoolId": 12, "Username": "alpha"}, "InvalidParameterException"},
		{"pool region", "AdminGetUser", map[string]any{"UserPoolId": "ap-northeast-1_other", "Username": "alpha"}, "InvalidParameterException"},
		{"username type", "AdminGetUser", map[string]any{"Username": 12}, "InvalidParameterException"},
		{"group type", "AdminAddUserToGroup", map[string]any{"Username": "alpha", "GroupName": true}, "InvalidParameterException"},
		{"password null", "AdminCreateUser", map[string]any{"Username": "new", "MessageAction": "SUPPRESS", "TemporaryPassword": nil}, "InvalidParameterException"},
		{"password numeric", "AdminCreateUser", map[string]any{"Username": "new", "MessageAction": "SUPPRESS", "TemporaryPassword": 12345678}, "InvalidParameterException"},
		{"attribute object", "AdminCreateUser", map[string]any{"Username": "new", "MessageAction": "SUPPRESS", "UserAttributes": map[string]any{}}, "InvalidParameterException"},
		{"attributes null", "AdminCreateUser", map[string]any{"Username": "new", "MessageAction": "SUPPRESS", "UserAttributes": nil}, "InvalidParameterException"},
		{"opposite user selector", "ListUsersInGroup", map[string]any{"GroupName": "members", "Username": "alpha"}, "InvalidParameterException"},
		{"opposite group selector", "AdminListGroupsForUser", map[string]any{"Username": "alpha", "GroupName": "members"}, "InvalidParameterException"},
		{"fractional limit", "ListUsersInGroup", map[string]any{"GroupName": "members", "Limit": 1.5}, "InvalidParameterException"},
		{"negative limit", "ListUsersInGroup", map[string]any{"GroupName": "members", "Limit": -1}, "InvalidParameterException"},
		{"token type", "ListUsersInGroup", map[string]any{"GroupName": "members", "NextToken": 1}, "InvalidParameterException"},
		{"empty token", "ListUsersInGroup", map[string]any{"GroupName": "members", "NextToken": ""}, "InvalidParameterException"},
		{"changed signature", "ListUsersInGroup", map[string]any{"GroupName": "members", "Limit": 1, "NextToken": tampered}, "InvalidParameterException"},
		{"get extra field", "AdminGetUser", map[string]any{"Username": "alpha", "Limit": 1}, "InvalidParameterException"},
		{"delete extra field", "AdminDeleteUser", map[string]any{"Username": "alpha", "GroupName": "members"}, "InvalidParameterException"},
		{"missing pool", "AdminGetUser", map[string]any{"UserPoolId": "us-east-1_missing", "Username": "alpha"}, "ResourceNotFoundException"},
		{"missing user", "AdminGetUser", map[string]any{"Username": "missing"}, "UserNotFoundException"},
		{"missing group", "ListUsersInGroup", map[string]any{"GroupName": "missing"}, "ResourceNotFoundException"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, ok := tc.in["UserPoolId"]; !ok {
				tc.in["UserPoolId"] = pool
			}
			rejected := groupWire(t, h, tc.op, tc.in, 400, tc.code)
			for _, field := range []string{"User", "Users", "Groups", "NextToken"} {
				if _, ok := rejected[field]; ok {
					t.Fatal("error exposed native response field", field)
				}
			}
			if !reflect.DeepEqual(before, directoryTestFrame(t, s)) || !reflect.DeepEqual(peerBefore, directoryTestFrame(t, peer)) {
				t.Fatal("refused wire request changed populated bindings")
			}
			next := groupWire(t, h, "ListUsersInGroup", map[string]any{"UserPoolId": pool, "GroupName": "members", "Limit": 1, "NextToken": token}, 200, "")
			users := next["Users"].([]any)
			if len(users) != 1 || users[0].(map[string]any)["Username"] != "beta" || next["NextToken"] != nil {
				t.Fatal("refusal invalidated genuine adjacent continuation")
			}
			groupWire(t, h, "AdminGetUser", map[string]any{"UserPoolId": pool, "Username": "alpha"}, 200, "")
		})
	}
	subjects := make(map[string]bool)
	for i, password := range []string{"Aa1!aaaa", "Aa1!" + strings.Repeat("a", 252)} {
		name := strings.Repeat(string(rune('x'+i)), 128)
		created := groupWire(t, h, "AdminCreateUser", map[string]any{"UserPoolId": pool, "Username": name, "MessageAction": "SUPPRESS", "TemporaryPassword": password, "UserAttributes": []any{}}, 200, "")["User"].(map[string]any)
		if created["Username"] != name {
			t.Fatal("accepted boundary username not retained")
		}
		sub := created["Attributes"].([]any)[0].(map[string]any)["Value"].(string)
		if !subPattern.MatchString(sub) || subjects[sub] {
			t.Fatal("boundary creation did not issue a distinct physical subject")
		}
		subjects[sub] = true
		got := groupWire(t, h, "AdminGetUser", map[string]any{"UserPoolId": pool, "Username": sub}, 200, "")
		if got["Username"] != name || got["UserStatus"] != "FORCE_CHANGE_PASSWORD" || got["Enabled"] != true || got["UserCreateDate"] != created["UserCreateDate"] || !reflect.DeepEqual(got["UserAttributes"], created["Attributes"]) {
			t.Fatal("boundary lookup did not match the acknowledged physical user")
		}
		groupWire(t, h, "AdminDeleteUser", map[string]any{"UserPoolId": pool, "Username": sub}, 200, "")
	}
	if !reflect.DeepEqual(peerBefore, directoryTestFrame(t, peer)) {
		t.Fatal("boundary requests changed peer")
	}
}

func TestNativeMembershipSQLRefusalsAndGenerationRepair(t *testing.T) {
	for _, tc := range []struct {
		name, op, trigger string
		attached          bool
	}{
		{"generation insertion abort", "AdminAddUserToGroup", `BEFORE INSERT ON aws_cognito_membership_groups BEGIN SELECT RAISE(ABORT,'generation unavailable'); END`, false},
		{"edge insertion abort", "AdminAddUserToGroup", `BEFORE INSERT ON aws_cognito_memberships BEGIN SELECT RAISE(ABORT,'edge unavailable'); END`, false},
		{"ignored insertion", "AdminAddUserToGroup", `BEFORE INSERT ON aws_cognito_memberships BEGIN SELECT RAISE(IGNORE); END`, false},
		{"ignored removal", "AdminRemoveUserFromGroup", `BEFORE DELETE ON aws_cognito_memberships BEGIN SELECT RAISE(IGNORE); END`, true},
		{"restored removed edge", "AdminRemoveUserFromGroup", `AFTER DELETE ON aws_cognito_memberships BEGIN INSERT INTO aws_cognito_memberships VALUES(OLD.account,OLD.region,OLD.pool_id,OLD.generation,OLD.sub); END`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := poolFixture(t)
			peer, _ := poolFixture(t)
			scope := Scope{"012345678901", "us-east-1"}
			p, err := s.create(t.Context(), scope, "membership")
			if err != nil {
				t.Fatal(err)
			}
			pp, err := peer.create(t.Context(), scope, "peer")
			if err != nil {
				t.Fatal(err)
			}
			auth := func(context.Context, string, string) bool { return true }
			h := NewHTTPHandler(s, scope, Actor{"fixture", "member"}, auth)
			ph := NewHTTPHandler(peer, scope, Actor{"fixture", "member"}, auth)
			groupWire(t, ph, "CreateGroup", map[string]any{"UserPoolId": pp.ID, "GroupName": "peer"}, 200, "")
			call := func(op string, in map[string]any, status int, code string) map[string]any {
				in["UserPoolId"] = p.ID
				return groupWire(t, h, op, in, status, code)
			}
			call("AdminCreateUser", map[string]any{"Username": "alpha", "MessageAction": "SUPPRESS"}, 200, "")
			for _, name := range []string{"target", "sibling"} {
				call("CreateGroup", map[string]any{"GroupName": name}, 200, "")
			}
			edge := map[string]any{"Username": "alpha", "GroupName": "target"}
			call("AdminAddUserToGroup", map[string]any{"Username": "alpha", "GroupName": "sibling"}, 200, "")
			if tc.attached {
				call("AdminAddUserToGroup", edge, 200, "")
			}
			before, peerBefore := passwordRowsDigest(t, s.db), passwordRowsDigest(t, peer.db)
			if _, err := s.db.Exec("CREATE TEMP TRIGGER reject_membership " + tc.trigger); err != nil {
				t.Fatal(err)
			}
			var reserved, removed, restored atomic.Bool
			groupHook(t, s.db, func(action sqlite3.AuthorizerActionCode, _, table string, _ int64) {
				if table == "aws_cognito_membership_groups" && action == sqlite3.AUTH_INSERT {
					reserved.Store(true)
				}
				if table == "aws_cognito_memberships" && action == sqlite3.AUTH_DELETE {
					removed.Store(true)
				}
				if table == "aws_cognito_memberships" && action == sqlite3.AUTH_INSERT {
					restored.Store(true)
				}
			})
			rejected := call(tc.op, edge, 500, "InternalErrorException")
			groupHook(t, s.db, nil)
			if (tc.name == "edge insertion abort" || tc.name == "ignored insertion") && !reserved.Load() {
				t.Fatal("edge refusal did not follow physical generation reservation")
			}
			if tc.name == "restored removed edge" && (!removed.Load() || !restored.Load()) {
				t.Fatal("replacement fault did not physically remove and restore edge")
			}
			if _, ok := rejected["Groups"]; ok {
				t.Fatal("refused write returned groups")
			}
			if before != passwordRowsDigest(t, s.db) || peerBefore != passwordRowsDigest(t, peer.db) {
				t.Fatal("unconfirmed edge changed reserved generation, user or peer")
			}
			if _, err := s.db.Exec("DROP TRIGGER reject_membership"); err != nil {
				t.Fatal(err)
			}
			call(tc.op, edge, 200, "")
			users := call("ListUsersInGroup", map[string]any{"GroupName": "target", "Limit": 10}, 200, "")["Users"].([]any)
			groups := call("AdminListGroupsForUser", map[string]any{"Username": "alpha", "Limit": 10}, 200, "")["Groups"].([]any)
			expected := 1
			if tc.attached {
				expected = 0
			}
			if len(users) != expected || len(groups) != 1+expected {
				t.Fatal("repaired operation did not update both native membership axes")
			}
			if expected == 1 && users[0].(map[string]any)["Username"] != "alpha" {
				t.Fatal("repaired edge linked wrong user")
			}
			names := make([]string, len(groups))
			for i, g := range groups {
				names[i] = g.(map[string]any)["GroupName"].(string)
			}
			want := []string{"sibling"}
			if expected == 1 {
				want = append(want, "target")
			}
			if !reflect.DeepEqual(names, want) {
				t.Fatal("repaired membership did not preserve exact target and sibling groups")
			}
			if peerBefore != passwordRowsDigest(t, peer.db) {
				t.Fatal("edge recovery changed peer")
			}
		})
	}
}

func TestNativeMembershipInvalidSavedGenerationRefusesWithoutRewrite(t *testing.T) {
	s, _ := poolFixture(t)
	peer, _ := poolFixture(t)
	scope := Scope{"012345678901", "us-east-1"}
	p, err := s.create(t.Context(), scope, "generation")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := peer.create(t.Context(), scope, "peer"); err != nil {
		t.Fatal(err)
	}
	h := NewHTTPHandler(s, scope, Actor{"fixture", "member"}, func(context.Context, string, string) bool { return true })
	call := func(op string, in map[string]any, status int, code string) map[string]any {
		in["UserPoolId"] = p.ID
		return groupWire(t, h, op, in, status, code)
	}
	call("AdminCreateUser", map[string]any{"Username": "alpha", "MessageAction": "SUPPRESS"}, 200, "")
	call("CreateGroup", map[string]any{"GroupName": "target"}, 200, "")
	edge := map[string]any{"Username": "alpha", "GroupName": "target"}
	call("AdminAddUserToGroup", edge, 200, "")
	call("AdminRemoveUserFromGroup", edge, 200, "")
	var original string
	if err := s.db.QueryRow("SELECT generation FROM aws_cognito_membership_groups WHERE pool_id=? AND name='target'", p.ID).Scan(&original); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE aws_cognito_membership_groups SET generation='damaged' WHERE pool_id=? AND name='target'", p.ID); err != nil {
		t.Fatal(err)
	}
	before, peerBefore := passwordRowsDigest(t, s.db), passwordRowsDigest(t, peer.db)
	for _, op := range []string{"AdminAddUserToGroup", "AdminRemoveUserFromGroup", "ListUsersInGroup", "DeleteGroup"} {
		in := map[string]any{"GroupName": "target"}
		if op == "AdminAddUserToGroup" || op == "AdminRemoveUserFromGroup" {
			in["Username"] = "alpha"
		}
		call(op, in, 500, "InternalErrorException")
		if before != passwordRowsDigest(t, s.db) || peerBefore != passwordRowsDigest(t, peer.db) {
			t.Fatal("invalid generation was silently rebound")
		}
	}
	if _, err := s.db.Exec("UPDATE aws_cognito_membership_groups SET generation=? WHERE pool_id=? AND name='target'", original, p.ID); err != nil {
		t.Fatal(err)
	}
	call("AdminAddUserToGroup", edge, 200, "")
	if got := call("ListUsersInGroup", map[string]any{"GroupName": "target"}, 200, "")["Users"].([]any); len(got) != 1 || got[0].(map[string]any)["Username"] != "alpha" {
		t.Fatal("generation repair failed native readback")
	}
	if got := call("AdminListGroupsForUser", map[string]any{"Username": "alpha"}, 200, "")["Groups"].([]any); len(got) != 1 || got[0].(map[string]any)["GroupName"] != "target" {
		t.Fatal("generation repair failed reverse readback")
	}
}

func TestNativeDirectorySavedVerifierReadFailureRollsBackInsertedUser(t *testing.T) {
	path := filepath.Join(t.TempDir(), "verifier-read.sqlite")
	s, db := directoryFileFixture(t, path)
	peer, _ := poolFixture(t)
	scope := Scope{"012345678901", "us-east-1"}
	p, err := s.create(t.Context(), scope, "readback")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := peer.create(t.Context(), scope, "peer"); err != nil {
		t.Fatal(err)
	}
	h := NewHTTPHandler(s, scope, Actor{"fixture", "writer"}, func(context.Context, string, string) bool { return true })
	groupWire(t, h, "CreateGroup", map[string]any{"UserPoolId": p.ID, "GroupName": "sibling"}, 200, "")
	before, peerBefore := passwordRowsDigest(t, s.db), passwordRowsDigest(t, peer.db)
	var inserted, denied atomic.Bool
	groupHook(t, s.db, func(action sqlite3.AuthorizerActionCode, _, table string, _ int64) {
		if table == "aws_cognito_native_users" && action == sqlite3.AUTH_INSERT {
			inserted.Store(true)
		}
	})
	groupSQLControl(t, s, func(c *sqlite3.Conn) {
		if err := c.SetAuthorizer(func(action sqlite3.AuthorizerActionCode, table, column, _, _ string) sqlite3.AuthorizerReturnCode {
			if inserted.Load() && action == sqlite3.AUTH_READ && table == "aws_cognito_native_users" && (column == "salt" || column == "verifier") {
				denied.Store(true)
				return sqlite3.AUTH_DENY
			}
			return sqlite3.AUTH_OK
		}); err != nil {
			t.Fatal(err)
		}
	})
	in := map[string]any{"UserPoolId": p.ID, "Username": "recoverable", "MessageAction": "SUPPRESS"}
	groupWire(t, h, "AdminCreateUser", in, 500, "InternalErrorException")
	groupSQLControl(t, s, func(c *sqlite3.Conn) {
		if err := c.SetAuthorizer(nil); err != nil {
			t.Fatal(err)
		}
	})
	groupHook(t, s.db, nil)
	if !inserted.Load() || !denied.Load() || before != passwordRowsDigest(t, s.db) || peerBefore != passwordRowsDigest(t, peer.db) {
		t.Fatal("failed actual saved-verifier read published user or reservation")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, _ = directoryFileFixture(t, path)
	h = NewHTTPHandler(s, scope, Actor{"fixture", "writer"}, func(context.Context, string, string) bool { return true })
	if before != passwordRowsDigest(t, s.db) {
		t.Fatal("failed verifier read changed persistent state on reopen")
	}
	created := groupWire(t, h, "AdminCreateUser", in, 200, "")["User"].(map[string]any)
	sub := created["Attributes"].([]any)[0].(map[string]any)["Value"].(string)
	if !subPattern.MatchString(sub) {
		t.Fatal("recovered user lacks actual UUID")
	}
	if got := groupWire(t, h, "AdminGetUser", map[string]any{"UserPoolId": p.ID, "Username": sub}, 200, ""); got["Username"] != "recoverable" {
		t.Fatal("healthy verifier read did not persist correct user")
	}
}

func TestNativeDirectoryUnavailableTablesAndRecovery(t *testing.T) {
	owner, peer := newPasswordRecoveryFixture(t), newPasswordRecoveryFixture(t)
	pool, client, tokens := owner.seed(t, "directory")
	peerPool, _, peerTokens := peer.seed(t, "directory")
	scope := passwordRecoveryScope
	type fields = map[string]any
	admin := func(t *testing.T, f *passwordRecoveryFixture, pool, op string, in fields, status int, code string) fields {
		t.Helper()
		h := NewHTTPHandler(f.store, scope, Actor{"fixture", "owner"}, func(_ context.Context, action, resource string) bool {
			return action == "cognito-idp:"+op && resource == scope.arn(pool)
		})
		req := fields{"UserPoolId": pool}
		for k, v := range in {
			req[k] = v
		}
		return groupWire(t, h, op, req, status, code)
	}
	for _, fixture := range []struct {
		f    *passwordRecoveryFixture
		pool string
	}{{owner, pool}, {peer, peerPool}} {
		for _, name := range []string{"blue", "red", "vacant"} {
			admin(t, fixture.f, fixture.pool, "CreateGroup", fields{"GroupName": name}, 200, "")
			if name != "vacant" {
				admin(t, fixture.f, fixture.pool, "AdminAddUserToGroup", fields{"Username": "subject", "GroupName": name}, 200, "")
			}
		}
	}
	user, group := fields{"Username": "subject"}, fields{"GroupName": "blue"}
	edge := fields{"GroupName": "blue", "Username": "subject"}
	newUser := fields{"Username": "new", "MessageAction": "SUPPRESS"}
	app := fields{"ClientId": client}
	admin(t, owner, pool, "AdminGetUser", fields{"Username": "absent"}, 400, "UserNotFoundException")
	admin(t, owner, pool, "GetGroup", fields{"GroupName": "absent"}, 400, "ResourceNotFoundException")
	empty := admin(t, owner, pool, "ListUsersInGroup", fields{"GroupName": "vacant"}, 200, "")
	if !reflect.DeepEqual(empty, fields{"Users": []any{}}) {
		t.Fatal("an existing group without members must return an empty page")
	}
	noKeys, err := owner.store.create(t.Context(), scope, "without-client")
	if err != nil {
		t.Fatal(err)
	}
	keyServer := func(store *Store) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			store.ServePasswordPublic(w, r, scope.Account)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	srv := keyServer(owner.store)
	passwordPublicKeys(t, srv, noKeys.ID, http.StatusNotFound)
	keys := passwordPublicKeys(t, srv, pool, http.StatusOK)
	wantError := func(t *testing.T, out fields) {
		t.Helper()
		message, ok := out["message"].(string)
		if len(out) != 2 || out["__type"] != "InternalErrorException" || !ok || message == "" {
			t.Fatal("storage failure returned a partial result or an untyped error")
		}
	}
	keyFailure := func(t *testing.T) {
		t.Helper()
		resp, err := srv.Client().Get(srv.URL + PasswordIssuerPath + pool + "/.well-known/jwks.json")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		var out fields
		if resp.StatusCode != 500 || resp.Header.Get("X-Amzn-Errortype") != "InternalErrorException" || json.Unmarshal(raw, &out) != nil {
			t.Fatal("unavailable signing-key store did not return a typed 500")
		}
		wantError(t, out)
	}
	first := fields{"Username": "subject", "Limit": 1}
	firstPage := func(t *testing.T) string {
		t.Helper()
		page := admin(t, owner, pool, "AdminListGroupsForUser", first, 200, "")
		groups := page["Groups"].([]any)
		token, ok := page["NextToken"].(string)
		if len(groups) != 1 || groups[0].(fields)["GroupName"] != "blue" || !ok || token == "" {
			t.Fatal("first membership page did not identify blue and a continuation")
		}
		return token
	}
	next := func(token string) fields { return fields{"Username": "subject", "Limit": 1, "NextToken": token} }
	lastPage := func(t *testing.T, token string) {
		t.Helper()
		page := admin(t, owner, pool, "AdminListGroupsForUser", next(token), 200, "")
		groups := page["Groups"].([]any)
		if len(groups) != 1 || groups[0].(fields)["GroupName"] != "red" || page["NextToken"] != nil {
			t.Fatal("previously issued continuation lost the adjacent membership")
		}
	}
	cursor := firstPage(t)
	lastPage(t, cursor)
	ownerBefore := passwordRowsDigest(t, owner.store.db)
	peerBefore := passwordRowsDigest(t, peer.store.db)
	checkPeer := func(t *testing.T) {
		t.Helper()
		page := admin(t, peer, peerPool, "ListUsersInGroup", group, 200, "")
		members := page["Users"].([]any)
		subject := peer.call(t, "GetUser", fields{"AccessToken": peerTokens["AccessToken"]}, 200, "")
		if len(members) != 1 || members[0].(fields)["Username"] != "subject" || subject["Username"] != "subject" || passwordRowsDigest(t, peer.store.db) != peerBefore {
			t.Fatal("separate populated team changed or became unavailable")
		}
	}
	type request struct {
		op string
		in fields
	}
	for _, tc := range []struct {
		table    string
		requests []request
	}{
		{"user_pools", []request{{"AdminGetUser", user}, {"GetGroup", group}}},
		{"native_users", []request{{"AdminCreateUser", newUser}, {"AdminGetUser", user}}},
		{"directory_subjects", []request{{"AdminCreateUser", newUser}}},
		{"groups", []request{{"GetGroup", group}, {"ListGroups", nil}, {"ListUsersInGroup", group}}},
		{"membership_groups", []request{{"DeleteGroup", group}, {"AdminAddUserToGroup", edge}, {"ListUsersInGroup", group}}},
		{"memberships", []request{{"AdminDeleteUser", user}, {"AdminRemoveUserFromGroup", edge}, {"AdminListGroupsForUser", next(cursor)}}},
		{"password_families", []request{{"AdminDeleteUser", user}, {"DeleteUserPoolClient", app}}},
		{"password_clients", []request{{"DescribeUserPoolClient", app}}},
		{"password_keys", nil},
	} {
		t.Run(tc.table, func(t *testing.T) {
			table := "aws_cognito_" + tc.table
			db := owner.store.db
			if _, err := db.Exec("ALTER TABLE " + table + " RENAME TO unavailable_cognito_table"); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := db.Exec("ALTER TABLE unavailable_cognito_table RENAME TO " + table); err != nil {
					t.Fatal(err)
				}
				if passwordRowsDigest(t, db) != ownerBefore {
					t.Fatal("restoring the table exposed a changed owner row")
				}
				lastPage(t, cursor)
			})
			var count int
			if err := db.QueryRow("SELECT COUNT(*) FROM unavailable_cognito_table").Scan(&count); err != nil || count == 0 {
				t.Fatal("expected an occupied table under its temporary name")
			}
			for _, r := range tc.requests {
				wantError(t, admin(t, owner, pool, r.op, r.in, 500, "InternalErrorException"))
			}
			if tc.table == "password_keys" {
				keyFailure(t)
			}
			checkPeer(t)
		})
	}
	if err := owner.core.Close(); err != nil {
		t.Fatal(err)
	}
	for _, r := range []request{{"AdminGetUser", user}, {"ListGroups", nil}, {"ListUsersInGroup", group}} {
		wantError(t, admin(t, owner, pool, r.op, r.in, 500, "InternalErrorException"))
	}
	keyFailure(t)
	checkPeer(t)
	srv.Close()
	owner.open(t)
	srv = keyServer(owner.store)
	admin(t, owner, pool, "AdminListGroupsForUser", next(cursor), 400, "InvalidParameterException")
	lastPage(t, firstPage(t))
	savedUser := owner.call(t, "GetUser", fields{"AccessToken": tokens["AccessToken"]}, 200, "")
	if savedUser["Username"] != "subject" || !reflect.DeepEqual(passwordPublicKeys(t, srv, pool, 200), keys) || passwordRowsDigest(t, owner.store.db) != ownerBefore {
		t.Fatal("reopened store did not retain the original grant, keys and directory rows")
	}
	// Retry the refused administration operations against the restored tables.
	created := admin(t, owner, pool, "AdminCreateUser", newUser, 200, "")["User"].(fields)
	attrs := created["Attributes"].([]any)
	sub := attrs[0].(fields)["Value"].(string)
	if len(attrs) != 1 || attrs[0].(fields)["Name"] != "sub" || !subPattern.MatchString(sub) || created["Username"] != "new" {
		t.Fatal("successful retry did not return the new user and subject")
	}
	recovered := admin(t, owner, pool, "AdminGetUser", fields{"Username": sub}, 200, "")
	if recovered["Username"] != "new" || !reflect.DeepEqual(recovered["UserAttributes"], attrs) {
		t.Fatal("new subject did not resolve to the same saved user after recovery")
	}
	admin(t, owner, pool, "DeleteUserPoolClient", app, 200, "")
	admin(t, owner, pool, "DescribeUserPoolClient", app, 400, "ResourceNotFoundException")
	admin(t, owner, pool, "AdminDeleteUser", user, 200, "")
	admin(t, owner, pool, "AdminGetUser", user, 400, "UserNotFoundException")
	if members := admin(t, owner, pool, "ListUsersInGroup", group, 200, ""); !reflect.DeepEqual(members, empty) {
		t.Fatal("retired user is still a member of the retained group")
	}
	admin(t, owner, pool, "AdminGetUser", fields{"Username": "new"}, 200, "")
	checkPeer(t)
}
