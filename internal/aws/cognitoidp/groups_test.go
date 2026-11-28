package cognitoidp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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

func groupWire(t *testing.T, h http.Handler, op string, in map[string]any, status int, code string) map[string]any {
	t.Helper()
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	r := poolRequest(t, h, op, string(b), status, code)
	if r.Body.Len() == 0 {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestNativeGroupManagementLifecycle(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.sqlite")
	load := func() (*Store, *core.Store) {
		db, err := core.New(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		s, err := NewStore(db.Database())
		if err != nil {
			t.Fatal(err)
		}
		return s, db
	}
	s, db := load()
	scope := Scope{"012345678901", "us-east-1"}
	actor := Actor{"signer", "member"}
	pool, err := s.create(ctx, scope, "primary")
	if err != nil {
		t.Fatal(err)
	}
	sibling, err := s.create(ctx, scope, "sibling")
	if err != nil {
		t.Fatal(err)
	}
	peer, _ := poolFixture(t)
	pPeer, err := peer.create(ctx, scope, "primary")
	if err != nil {
		t.Fatal(err)
	}
	var action, arn string
	allow := true
	authorize := func(_ context.Context, _, _ string) bool { return allow }
	handler := func(st *Store, a Actor) http.Handler {
		return NewHTTPHandler(st, scope, a, func(c context.Context, askedAction, askedARN string) bool {
			action, arn = askedAction, askedARN
			return authorize(c, action, arn)
		})
	}
	use := func(h http.Handler, id, op string, in map[string]any, status int, code string) map[string]any {
		in["UserPoolId"] = id
		action, arn = "", ""
		out := groupWire(t, h, op, in, status, code)
		if code != "InvalidParameterException" && (action != "cognito-idp:"+op || arn != scope.arn(id)) {
			t.Fatalf("unexpected IAM action %s or parent %s", action, arn)
		}
		return out
	}
	h := handler(s, actor)
	ph := handler(peer, actor)
	g := func(name string) map[string]any { return map[string]any{"GroupName": name} }
	name := "東京.1"
	own := use(h, pool.ID, "CreateGroup", map[string]any{"GroupName": name, "Description": "", "Precedence": 0}, 200, "")["Group"].(map[string]any)
	if own["Description"] != "" || own["Precedence"] != float64(0) || own["GroupName"] != name || own["UserPoolId"] != pool.ID ||
		own["LastModifiedDate"] != own["CreationDate"] || own["RoleArn"] != nil {
		t.Fatal("unexpected native group creation")
	}
	use(h, pool.ID, "CreateGroup", g(name), 400, "GroupExistsException")
	other := use(h, sibling.ID, "CreateGroup", g(name), 200, "")["Group"]
	private := use(ph, pPeer.ID, "CreateGroup", g(name), 200, "")["Group"]
	n := use(h, pool.ID, "CreateGroup", g("alpha"), 200, "")["Group"].(map[string]any)
	if _, ok := n["Description"]; ok {
		t.Fatal("invented description")
	}
	if _, ok := n["Precedence"]; ok {
		t.Fatal("invented precedence")
	}
	updated := use(h, pool.ID, "UpdateGroup", map[string]any{"GroupName": name, "Description": "更新"}, 200, "")["Group"].(map[string]any)
	if updated["Description"] != "更新" || updated["Precedence"] != float64(0) || updated["CreationDate"] != own["CreationDate"] {
		t.Fatal("group patch lost native values")
	}
	for _, bad := range []map[string]any{{"GroupName": name, "RoleArn": "arn:aws:iam::012345678901:role/sample"}, {"GroupName": name, "Precedence": -1}, {"GroupName": name, "Description": nil}, {"GroupName": "with space"}, {"GroupName": strings.Repeat("a", 129)}, {"GroupName": name, "Description": strings.Repeat("a", 2049)}} {
		use(h, pool.ID, "UpdateGroup", bad, 400, "InvalidParameterException")
	}
	if got := use(h, pool.ID, "GetGroup", g(name), 200, "")["Group"]; !reflect.DeepEqual(got, updated) {
		t.Fatal("rejected input mutated group")
	}
	empty := use(h, pool.ID, "ListGroups", map[string]any{"Limit": 0}, 200, "")
	if len(empty["Groups"].([]any)) != 0 || empty["NextToken"] != nil {
		t.Fatal("zero page returned data")
	}
	page := use(h, pool.ID, "ListGroups", map[string]any{"Limit": 1}, 200, "")
	if first := page["Groups"].([]any); len(first) != 1 || first[0].(map[string]any)["GroupName"] != "alpha" {
		t.Fatal("wrong first group")
	}
	cursor := page["NextToken"].(string)
	next := func() map[string]any { return map[string]any{"Limit": 1, "NextToken": cursor} }
	allow = false
	use(h, pool.ID, "ListGroups", next(), 403, "AccessDeniedException")
	use(h, pool.ID, "GetGroup", g("missing"), 403, "AccessDeniedException")
	allow = true
	second := use(h, pool.ID, "ListGroups", next(), 200, "")
	if !reflect.DeepEqual(second["Groups"], []any{updated}) || second["NextToken"] != nil {
		t.Fatal("incorrect final page")
	}
	use(h, sibling.ID, "ListGroups", next(), 400, "InvalidParameterException")
	use(h, pool.ID, "ListGroups", map[string]any{"Limit": 2, "NextToken": cursor}, 400, "InvalidParameterException")
	use(handler(s, Actor{"signer", "newActor"}), pool.ID, "ListGroups", next(), 400, "InvalidParameterException")
	use(ph, pPeer.ID, "ListGroups", next(), 400, "InvalidParameterException")
	use(h, pool.ID, "ListGroups", map[string]any{"Limit": 1, "NextToken": cursor + "\n"}, 400, "InvalidParameterException")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	current, _ := load()
	h = handler(current, actor)
	use(h, pool.ID, "ListGroups", next(), 400, "InvalidParameterException")
	if got := use(h, pool.ID, "GetGroup", g(name), 200, "")["Group"]; !reflect.DeepEqual(got, updated) {
		t.Fatal("group metadata changed on reopen")
	}
	if out := use(h, pool.ID, "DeleteGroup", g("alpha"), 200, ""); out != nil {
		t.Fatal("delete returned data")
	}
	use(h, pool.ID, "GetGroup", g("alpha"), 400, "ResourceNotFoundException")
	if err := current.delete(ctx, scope, pool.ID); err != nil {
		t.Fatal(err)
	}
	use(h, pool.ID, "ListGroups", map[string]any{}, 400, "ResourceNotFoundException")
	var left int
	if err := current.db.QueryRow("SELECT count(*) FROM aws_cognito_groups WHERE pool_id=?", pool.ID).Scan(&left); err != nil || left != 0 {
		t.Fatal("group survived physical parent deletion", err)
	}
	if got := use(h, sibling.ID, "GetGroup", g(name), 200, "")["Group"]; !reflect.DeepEqual(got, other) {
		t.Fatal("sibling changed")
	}
	if got := use(ph, pPeer.ID, "GetGroup", g(name), 200, "")["Group"]; !reflect.DeepEqual(got, private) {
		t.Fatal("independent peer changed")
	}
}

func TestNativeGroupCountLimit(t *testing.T) {
	s, _ := poolFixture(t)
	ctx := t.Context()
	scope := Scope{"012345678901", "us-east-1"}
	actor := Actor{"test", "sample"}
	p, err := s.create(ctx, scope, "quota")
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.create(ctx, scope, "other")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.db.Exec(`WITH RECURSIVE i(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM i WHERE n<?)
	INSERT INTO aws_cognito_groups(account,region,pool_id,name,created_ms,modified_ms)
	SELECT ?,?,?,printf('g%05d',n),1,1 FROM i`, GroupLimit-1, scope.Account, scope.Region, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	call := func(op, pool, name string, status int, code string) {
		groupWire(t, NewHTTPHandler(s, scope, actor, func(context.Context, string, string) bool { return true }), op, map[string]any{"UserPoolId": pool, "GroupName": name}, status, code)
	}
	call("CreateGroup", p.ID, "last", 200, "")
	call("CreateGroup", p.ID, "overflow", 400, "LimitExceededException")
	call("GetGroup", p.ID, "overflow", 400, "ResourceNotFoundException")
	call("CreateGroup", other.ID, "overflow", 200, "")
	call("DeleteGroup", p.ID, "last", 200, "")
	call("CreateGroup", p.ID, "overflow", 200, "")
}

func groupHook(t *testing.T, db *sql.DB, hook func(sqlite3.AuthorizerActionCode, string, string, int64)) {
	t.Helper()
	c, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Raw(func(raw any) error { raw.(driver.Conn).Raw().UpdateHook(hook); return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestNativeGroupInterruptedWrites(t *testing.T) {
	for _, op := range []string{"CreateGroup", "UpdateGroup", "DeleteGroup"} {
		for _, cause := range []string{"cancel", "deadline"} {
			t.Run(op+"/"+cause, func(t *testing.T) {
				s, _ := poolFixture(t)
				scope := Scope{"012345678901", "us-east-1"}
				actor := Actor{"tester", "allowed"}
				p, err := s.create(t.Context(), scope, "primary")
				if err != nil {
					t.Fatal(err)
				}
				allow := func(context.Context, string, string) bool { return true }
				h := NewHTTPHandler(s, scope, actor, allow)
				body := map[string]any{"UserPoolId": p.ID, "GroupName": "subject"}
				var original map[string]any
				if op != "CreateGroup" {
					original = groupWire(t, h, "CreateGroup", body, 200, "")
				}
				peer := map[string]any{"UserPoolId": p.ID, "GroupName": "sibling", "Description": "retain"}
				other := groupWire(t, h, "CreateGroup", peer, 200, "")
				query := map[string]any{"UserPoolId": p.ID, "GroupName": "subject"}
				if op == "UpdateGroup" {
					body["Precedence"] = 55
				}
				raw, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				if cause == "deadline" {
					cancel()
					ctx, cancel = context.WithTimeout(t.Context(), 450*time.Millisecond)
				}
				defer cancel()
				var staged atomic.Bool
				groupHook(t, s.db, func(_ sqlite3.AuthorizerActionCode, _, table string, _ int64) {
					if table != "aws_cognito_groups" || ctx.Err() != nil || !staged.CompareAndSwap(false, true) {
						return
					}
					if cause == "cancel" {
						cancel()
					} else {
						<-ctx.Done()
					}
				})
				req := httptest.NewRequest("POST", "/", strings.NewReader(string(raw))).WithContext(ctx)
				req.Header.Set("Content-Type", JSONMediaType)
				req.Header.Set("X-Amz-Target", TargetPrefix+op)
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				groupHook(t, s.db, nil)
				want := context.Canceled
				if cause == "deadline" {
					want = context.DeadlineExceeded
				}
				if !staged.Load() || !errors.Is(ctx.Err(), want) || w.Code != 500 || w.Header().Get("X-Amzn-Errortype") != "InternalErrorException" {
					t.Fatalf("post-write %s: staged=%t status=%d context=%v", cause, staged.Load(), w.Code, ctx.Err())
				}
				if op == "CreateGroup" {
					groupWire(t, h, "GetGroup", query, 400, "ResourceNotFoundException")
				} else if got := groupWire(t, h, "GetGroup", query, 200, ""); !reflect.DeepEqual(got, original) {
					t.Fatal("interrupted write changed original")
				}
				if got := groupWire(t, h, "GetGroup", map[string]any{"UserPoolId": p.ID, "GroupName": "sibling"}, 200, ""); !reflect.DeepEqual(got, other) {
					t.Fatal("interrupted write changed sibling")
				}
				groupWire(t, h, op, body, 200, "")
			})
		}
	}
}

func TestNativeGroupUnconfirmedWrite(t *testing.T) {
	s, _ := poolFixture(t)
	scope := Scope{"012345678901", "us-east-1"}
	p, err := s.create(t.Context(), scope, "pool")
	if err != nil {
		t.Fatal(err)
	}
	h := NewHTTPHandler(s, scope, Actor{"tester", "participant"}, func(context.Context, string, string) bool { return true })
	body := map[string]any{"UserPoolId": p.ID, "GroupName": "camera"}
	for _, tc := range []struct{ op, trigger string }{
		{"CreateGroup", "AFTER INSERT ON aws_cognito_groups BEGIN DELETE FROM aws_cognito_groups WHERE name=NEW.name; END"},
		{"UpdateGroup", "AFTER UPDATE ON aws_cognito_groups BEGIN UPDATE aws_cognito_groups SET precedence=100 WHERE name=NEW.name; END"},
		{"DeleteGroup", "BEFORE DELETE ON aws_cognito_groups BEGIN SELECT RAISE(IGNORE); END"},
	} {
		var original map[string]any
		if tc.op != "CreateGroup" {
			original = groupWire(t, h, "GetGroup", body, 200, "")
		}
		if _, err := s.db.Exec("CREATE TEMP TRIGGER fail_group " + tc.trigger); err != nil {
			t.Fatal(err)
		}
		in := map[string]any{"UserPoolId": p.ID, "GroupName": "camera"}
		if tc.op == "UpdateGroup" {
			in["Precedence"] = 77
		}
		groupWire(t, h, tc.op, in, 500, "InternalErrorException")
		if _, err := s.db.Exec("DROP TRIGGER fail_group"); err != nil {
			t.Fatal(err)
		}
		if original == nil {
			groupWire(t, h, "GetGroup", body, 400, "ResourceNotFoundException")
		} else if got := groupWire(t, h, "GetGroup", body, 200, ""); !reflect.DeepEqual(got, original) {
			t.Fatalf("unconfirmed %s changed original group", tc.op)
		}
		groupWire(t, h, tc.op, in, 200, "")
	}
}

func TestNativePopulatedGroupCascadeRefusalAndRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cascade.sqlite")
	s, db := directoryFileFixture(t, path)
	peer, _ := poolFixture(t)
	scope := Scope{"012345678901", "us-east-1"}
	actor := Actor{"fixture", "group-editor"}
	authorize := func(context.Context, string, string) bool { return true }
	setup := func(st *Store) (string, http.Handler) {
		p, err := st.create(t.Context(), scope, "populated")
		if err != nil {
			t.Fatal(err)
		}
		h := NewHTTPHandler(st, scope, actor, authorize)
		return p.ID, h
	}
	pool, h := setup(s)
	pp, ph := setup(peer)
	call := func(op string, in map[string]any, status int, code string) map[string]any {
		in["UserPoolId"] = pool
		return groupWire(t, h, op, in, status, code)
	}
	for _, name := range []string{"retire", "retain"} {
		call("CreateGroup", map[string]any{"GroupName": name}, 200, "")
	}
	for _, name := range []string{"alpha", "beta"} {
		call("AdminCreateUser", map[string]any{"Username": name, "MessageAction": "SUPPRESS"}, 200, "")
		for _, group := range []string{"retire", "retain"} {
			call("AdminAddUserToGroup", map[string]any{"Username": name, "GroupName": group}, 200, "")
		}
	}
	groupWire(t, ph, "CreateGroup", map[string]any{"UserPoolId": pp, "GroupName": "retire"}, 200, "")
	before, peerBefore := directoryTestFrame(t, s), directoryTestFrame(t, peer)
	var generation string
	if err := s.db.QueryRow("SELECT generation FROM aws_cognito_membership_groups WHERE pool_id=? AND name='retire'", pool).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TEMP TRIGGER refuse_populated_cascade BEFORE DELETE ON aws_cognito_memberships WHEN OLD.generation='` + generation + `' BEGIN SELECT RAISE(ABORT,'fixture cascade refusal'); END`); err != nil {
		t.Fatal(err)
	}
	call("DeleteGroup", map[string]any{"GroupName": "retire"}, 500, "InternalErrorException")
	if !reflect.DeepEqual(before, directoryTestFrame(t, s)) || !reflect.DeepEqual(peerBefore, directoryTestFrame(t, peer)) {
		t.Fatal("refused cascade changed populated group, user, edge or peer")
	}
	for _, group := range []string{"retire", "retain"} {
		got := call("ListUsersInGroup", map[string]any{"GroupName": group, "Limit": 10}, 200, "")
		if len(got["Users"].([]any)) != 2 {
			t.Fatal("refused cascade lost reverse membership")
		}
	}
	for _, user := range []string{"alpha", "beta"} {
		got := call("AdminListGroupsForUser", map[string]any{"Username": user, "Limit": 10}, 200, "")
		if len(got["Groups"].([]any)) != 2 {
			t.Fatal("refused cascade lost forward membership")
		}
	}
	if _, err := s.db.Exec("DROP TRIGGER refuse_populated_cascade"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, _ = directoryFileFixture(t, path)
	h = NewHTTPHandler(s, scope, actor, authorize)
	if !reflect.DeepEqual(before, directoryTestFrame(t, s)) {
		t.Fatal("refused populated cascade changed after reopen")
	}
	call("DeleteGroup", map[string]any{"GroupName": "retire"}, 200, "")
	call("GetGroup", map[string]any{"GroupName": "retire"}, 400, "ResourceNotFoundException")
	if got := call("ListUsersInGroup", map[string]any{"GroupName": "retain", "Limit": 10}, 200, ""); len(got["Users"].([]any)) != 2 {
		t.Fatal("healthy deletion changed sibling group's users")
	}
	for _, user := range []string{"alpha", "beta"} {
		got := call("AdminListGroupsForUser", map[string]any{"Username": user, "Limit": 10}, 200, "")
		groups := got["Groups"].([]any)
		if len(groups) != 1 || groups[0].(map[string]any)["GroupName"] != "retain" {
			t.Fatal("healthy cascade deleted the wrong membership")
		}
		call("AdminGetUser", map[string]any{"Username": user}, 200, "")
	}
	var remaining int
	if err := s.db.QueryRow("SELECT count(*) FROM aws_cognito_memberships WHERE generation=?", generation).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatal("retired group retained edges", err)
	}
	if !reflect.DeepEqual(peerBefore, directoryTestFrame(t, peer)) {
		t.Fatal("recovery changed independent peer")
	}
}

func TestNativeGroupWireTypesAndAcceptedBounds(t *testing.T) {
	s, _ := poolFixture(t)
	peer, _ := poolFixture(t)
	scope := Scope{"012345678901", "us-east-1"}
	authorize := func(context.Context, string, string) bool { return true }
	p, err := s.create(t.Context(), scope, "wire-groups")
	if err != nil {
		t.Fatal(err)
	}
	pp, err := peer.create(t.Context(), scope, "peer")
	if err != nil {
		t.Fatal(err)
	}
	h := NewHTTPHandler(s, scope, Actor{"wire", "reader"}, authorize)
	ph := NewHTTPHandler(peer, scope, Actor{"wire", "reader"}, authorize)
	for _, name := range []string{"alpha", "beta"} {
		groupWire(t, h, "CreateGroup", map[string]any{"UserPoolId": p.ID, "GroupName": name}, 200, "")
	}
	groupWire(t, ph, "CreateGroup", map[string]any{"UserPoolId": pp.ID, "GroupName": "peer"}, 200, "")
	page := groupWire(t, h, "ListGroups", map[string]any{"UserPoolId": p.ID, "Limit": 1}, 200, "")
	if page["Groups"].([]any)[0].(map[string]any)["GroupName"] != "alpha" {
		t.Fatal("wrong first group")
	}
	token := page["NextToken"].(string)
	before, peerBefore := directoryTestFrame(t, s), directoryTestFrame(t, peer)
	for _, tc := range []struct {
		name, op string
		in       map[string]any
	}{
		{"description type", "UpdateGroup", map[string]any{"GroupName": "alpha", "Description": 12}},
		{"precedence fraction", "UpdateGroup", map[string]any{"GroupName": "alpha", "Precedence": 1.5}},
		{"precedence overflow", "UpdateGroup", map[string]any{"GroupName": "alpha", "Precedence": int64(2147483648)}},
		{"get extra field", "GetGroup", map[string]any{"GroupName": "alpha", "Description": "extra"}},
		{"delete extra field", "DeleteGroup", map[string]any{"GroupName": "alpha", "Precedence": 0}},
		{"list extra selector", "ListGroups", map[string]any{"GroupName": "alpha"}},
		{"list limit type", "ListGroups", map[string]any{"Limit": "1"}},
		{"list token null", "ListGroups", map[string]any{"NextToken": nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.in["UserPoolId"] = p.ID
			rejected := groupWire(t, h, tc.op, tc.in, 400, "InvalidParameterException")
			for _, field := range []string{"Group", "Groups", "NextToken"} {
				if _, ok := rejected[field]; ok {
					t.Fatal("refusal exposed response field")
				}
			}
			if !reflect.DeepEqual(before, directoryTestFrame(t, s)) || !reflect.DeepEqual(peerBefore, directoryTestFrame(t, peer)) {
				t.Fatal("invalid group request changed native rows")
			}
			next := groupWire(t, h, "ListGroups", map[string]any{"UserPoolId": p.ID, "Limit": 1, "NextToken": token}, 200, "")
			groups := next["Groups"].([]any)
			if len(groups) != 1 || groups[0].(map[string]any)["GroupName"] != "beta" || next["NextToken"] != nil {
				t.Fatal("valid adjacent group page changed")
			}
			groupWire(t, h, "GetGroup", map[string]any{"UserPoolId": p.ID, "GroupName": "alpha"}, 200, "")
		})
	}
	name, description := strings.Repeat("g", 128), strings.Repeat("界", 2048)
	created := groupWire(t, h, "CreateGroup", map[string]any{"UserPoolId": p.ID, "GroupName": name, "Description": description, "Precedence": int64(2147483647)}, 200, "")
	read := groupWire(t, h, "GetGroup", map[string]any{"UserPoolId": p.ID, "GroupName": name}, 200, "")
	group := read["Group"].(map[string]any)
	if !reflect.DeepEqual(created, read) || group["Description"] != description || group["GroupName"] != name || group["Precedence"] != float64(2147483647) {
		t.Fatal("accepted group boundary was truncated or changed")
	}
	groupWire(t, h, "DeleteGroup", map[string]any{"UserPoolId": p.ID, "GroupName": name}, 200, "")
	if !reflect.DeepEqual(before, directoryTestFrame(t, s)) || !reflect.DeepEqual(peerBefore, directoryTestFrame(t, peer)) {
		t.Fatal("boundary group cleanup changed populated rows")
	}
}

func groupSQLControl(t *testing.T, s *Store, configure func(*sqlite3.Conn)) {
	t.Helper()
	conn, err := s.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.Raw(func(raw any) error { configure(raw.(driver.Conn).Raw()); return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestNativeGroupLatePageAndCommitFailureRecovery(t *testing.T) {
	for _, mode := range []string{"later list row", "update commit"} {
		t.Run(mode, func(t *testing.T) {
			s, _ := poolFixture(t)
			peer, _ := poolFixture(t)
			scope := Scope{"012345678901", "us-east-1"}
			p, err := s.create(t.Context(), scope, "group-integrity")
			if err != nil {
				t.Fatal(err)
			}
			pp, err := peer.create(t.Context(), scope, "peer")
			if err != nil {
				t.Fatal(err)
			}
			auth := func(context.Context, string, string) bool { return true }
			h := NewHTTPHandler(s, scope, Actor{"fixture", "editor"}, auth)
			ph := NewHTTPHandler(peer, scope, Actor{"fixture", "editor"}, auth)
			groupWire(t, ph, "CreateGroup", map[string]any{"UserPoolId": pp.ID, "GroupName": "peer"}, 200, "")
			call := func(op string, in map[string]any, status int, code string) map[string]any {
				in["UserPoolId"] = p.ID
				return groupWire(t, h, op, in, status, code)
			}
			for _, name := range []string{"alpha", "beta"} {
				call("CreateGroup", map[string]any{"GroupName": name, "Description": "saved"}, 200, "")
			}
			healthy := call("ListGroups", map[string]any{"Limit": 2}, 200, "")
			groups := healthy["Groups"].([]any)
			if len(groups) != 2 || groups[0].(map[string]any)["GroupName"] != "alpha" || groups[1].(map[string]any)["GroupName"] != "beta" {
				t.Fatal("missing ordered native group baseline")
			}
			peerBefore := passwordRowsDigest(t, peer.db)
			if mode == "later list row" {
				if _, err := s.db.Exec("UPDATE aws_cognito_groups SET precedence=-1 WHERE pool_id=? AND name='beta'", p.ID); err != nil {
					t.Fatal(err)
				}
				damaged := passwordRowsDigest(t, s.db)
				out := call("ListGroups", map[string]any{"Limit": 1}, 500, "InternalErrorException")
				if _, ok := out["Groups"]; ok {
					t.Fatal("later invalid row exposed first group")
				}
				if _, ok := out["NextToken"]; ok {
					t.Fatal("later invalid row exposed cursor")
				}
				if damaged != passwordRowsDigest(t, s.db) {
					t.Fatal("failed group page rewrote corrupt saved state")
				}
				if _, err := s.db.Exec("UPDATE aws_cognito_groups SET precedence=NULL WHERE pool_id=? AND name='beta'", p.ID); err != nil {
					t.Fatal(err)
				}
				if got := call("ListGroups", map[string]any{"Limit": 2}, 200, ""); !reflect.DeepEqual(got, healthy) {
					t.Fatal("repaired native group page differs")
				}
			} else {
				before := passwordRowsDigest(t, s.db)
				var staged, commit atomic.Bool
				groupHook(t, s.db, func(action sqlite3.AuthorizerActionCode, _, table string, _ int64) {
					if table == "aws_cognito_groups" && action == sqlite3.AUTH_UPDATE {
						staged.Store(true)
					}
				})
				groupSQLControl(t, s, func(c *sqlite3.Conn) { c.CommitHook(func() bool { commit.Store(true); return false }) })
				out := call("UpdateGroup", map[string]any{"GroupName": "alpha", "Description": "changed"}, 500, "InternalErrorException")
				groupSQLControl(t, s, func(c *sqlite3.Conn) { c.CommitHook(nil) })
				groupHook(t, s.db, nil)
				if _, ok := out["Group"]; ok {
					t.Fatal("failed commit returned confirmed group")
				}
				if !staged.Load() || !commit.Load() || before != passwordRowsDigest(t, s.db) {
					t.Fatal("real commit refusal did not rollback saved group update")
				}
				changed := call("UpdateGroup", map[string]any{"GroupName": "alpha", "Description": "changed"}, 200, "")
				if got := call("GetGroup", map[string]any{"GroupName": "alpha"}, 200, ""); !reflect.DeepEqual(got, changed) || got["Group"].(map[string]any)["Description"] != "changed" {
					t.Fatal("healthy update not saved")
				}
				if got := call("GetGroup", map[string]any{"GroupName": "beta"}, 200, "")["Group"]; !reflect.DeepEqual(got, groups[1]) {
					t.Fatal("commit recovery changed sibling")
				}
			}
			if peerBefore != passwordRowsDigest(t, peer.db) {
				t.Fatal("group integrity handling changed peer")
			}
		})
	}
}
