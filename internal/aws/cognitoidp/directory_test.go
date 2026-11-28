package cognitoidp

import (
	"bytes"
	"context"
	"crypto/pbkdf2"
	"crypto/sha256"
	"fmt"
	"net/http"
	"reflect"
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
