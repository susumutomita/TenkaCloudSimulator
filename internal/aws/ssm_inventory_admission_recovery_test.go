//go:build linux

package aws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestSSMInventoryAbsentSchemaAndExactReplay(t *testing.T) {
	f, peer := inventoryFaultSeed(t, "owner"), inventoryFaultSeed(t, "peer")
	peerBefore := inventoryFaultFrame(t, peer.api.db)
	// Recreate the real state of an existing, eligible node which predates inventory.
	_, err := f.api.db.Exec("DROP TRIGGER aws_ssm_inventory_lease_change; DROP TRIGGER aws_ssm_inventory_lease_delete; DROP TABLE aws_ssm_inventory")
	if err != nil {
		t.Fatal(err)
	}
	f.reopen(t)
	exists := func() int {
		t.Helper()
		var count int
		if err := f.api.db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name LIKE 'aws_ssm_inventory%'").Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	run := func(in inventoryRequest) (any, error) {
		return f.api.inventory(t.Context(), inventoryNode{f.lease, "{}"}, "role-one", in)
	}
	key := "Custom:Independent"
	q := inventoryRequest{TypeName: key, MaxResults: 1}
	empty := map[string]any{"InstanceId": f.lease.Owner.Instance, "TypeName": key, "Entries": []map[string]string{}}
	first, err := run(q)
	if err != nil || !reflect.DeepEqual(first, empty) || exists() != 0 {
		t.Fatal("first read initialized storage or disclosed a snapshot", err)
	}
	q.NextToken = "obsolete"
	if out, err := run(q); !errors.Is(err, invalidInventoryToken) || out != nil || exists() != 0 {
		t.Fatal("missing snapshot accepted a cursor", err)
	}
	q.NextToken = ""
	input := inventoryFaultWrite(key, "first")
	input.Item.Content = append(input.Item.Content, map[string]string{"Name": "second", "Version": "2"})
	for _, tc := range []struct {
		name    string
		op      sqlite3.AuthorizerActionCode
		table   string
		request inventoryRequest
	}{
		{"discover", sqlite3.AUTH_READ, "sqlite_master", q}, {"initialize", sqlite3.AUTH_CREATE_TABLE, "aws_ssm_inventory", input},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seen := false
			inventoryFaultRaw(t, f.api.db, func(c *sqlite3.Conn) error {
				return c.SetAuthorizer(func(op sqlite3.AuthorizerActionCode, table, _, _, _ string) sqlite3.AuthorizerReturnCode {
					if op == tc.op && table == tc.table {
						seen = true
						return sqlite3.AUTH_DENY
					}
					return sqlite3.AUTH_OK
				})
			})
			out, err := run(tc.request)
			inventoryFaultRaw(t, f.api.db, func(c *sqlite3.Conn) error { return c.SetAuthorizer(nil) })
			f.reopen(t)
			if !seen || err == nil || out != nil || exists() != 0 {
				t.Fatal("fault admitted or initialized inventory", seen, err)
			}
			if !reflect.DeepEqual(peerBefore, inventoryFaultFrame(t, peer.api.db)) {
				t.Fatal("peer changed")
			}
		})
	}
	if _, err = run(input); err != nil {
		t.Fatal(err)
	}
	first, err = run(q)
	if err != nil {
		t.Fatal(err)
	}
	page := first.(map[string]any)
	cursor, ok := page["NextToken"].(string)
	if !ok || cursor == "" || !reflect.DeepEqual(page["Entries"], input.Item.Content[:1]) {
		t.Fatal("first persisted page differs")
	}
	before := inventoryFaultFrame(t, f.api.db)
	if _, err = run(input); err != nil {
		t.Fatal(err)
	}
	f.reopen(t)
	q.NextToken = cursor
	next, err := run(q)
	if err != nil || !reflect.DeepEqual(next.(map[string]any)["Entries"], input.Item.Content[1:]) || !reflect.DeepEqual(before, inventoryFaultFrame(t, f.api.db)) {
		t.Fatal("exact replay changed snapshot or nonce", err)
	}
	input.Item.CaptureTime = "2026-11-28T01:02:04Z"
	if _, err = run(input); err != nil {
		t.Fatal(err)
	}
	if out, err := run(q); !errors.Is(err, invalidInventoryToken) || out != nil {
		t.Fatal("changed capture retained previous cursor")
	}
	after := inventoryFaultFrame(t, f.api.db)
	clear := inventoryFaultWrite("Custom:Missing", "unused")
	clear.Item.Content = []map[string]string{}
	if _, err = run(clear); err != nil || !reflect.DeepEqual(after, inventoryFaultFrame(t, f.api.db)) {
		t.Fatal("clearing an absent type changed state", err)
	}
	clear.TypeName, clear.Item.TypeName = key, key
	if _, err = run(clear); err != nil {
		t.Fatal(err)
	}
	f.reopen(t)
	q.NextToken = ""
	v, err := run(q)
	if err != nil || !reflect.DeepEqual(v, empty) || !reflect.DeepEqual(peerBefore, inventoryFaultFrame(t, peer.api.db)) {
		t.Fatal("cleared snapshot or peer differs after restart", err)
	}
}

func TestSSMInventoryTypedStorageFaults(t *testing.T) {
	for _, tc := range []struct {
		name, column string
		occurrence   int
	}{{"regional schema", "attributes", 2}, {"storage accounting", "content", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			f, peer := inventoryFaultSeed(t, "owner"), inventoryFaultSeed(t, "peer")
			prior := inventoryFaultFrame(t, f.api.db)
			other := inventoryFaultFrame(t, peer.api.db)
			in := inventoryFaultWrite("Custom:Recovery", "added")
			hits := 0
			inventoryFaultRaw(t, f.api.db, func(c *sqlite3.Conn) error {
				return c.SetAuthorizer(func(op sqlite3.AuthorizerActionCode, table, col, _, _ string) sqlite3.AuthorizerReturnCode {
					if op == sqlite3.AUTH_READ && table == "aws_ssm_inventory" && col == tc.column {
						hits++
						if hits == tc.occurrence {
							return sqlite3.AUTH_DENY
						}
					}
					return sqlite3.AUTH_OK
				})
			})
			out, err := f.api.inventory(t.Context(), inventoryNode{f.lease, "{}"}, "role-one", in)
			inventoryFaultRaw(t, f.api.db, func(c *sqlite3.Conn) error { return c.SetAuthorizer(nil) })
			f.reopen(t)
			if hits < tc.occurrence || err == nil || out != nil || !reflect.DeepEqual(prior, inventoryFaultFrame(t, f.api.db)) || !reflect.DeepEqual(other, inventoryFaultFrame(t, peer.api.db)) {
				t.Fatal("refusal did not retain owner and peer", hits, err)
			}
			f.put(t, in.TypeName, "added")
			q := inventoryRequest{TypeName: in.TypeName, MaxResults: 1}
			if v := inventoryFaultRead(t, f, "role-one", q); !reflect.DeepEqual(v["Entries"], in.Item.Content) {
				t.Fatal("retry did not persist the requested snapshot")
			}
			if !reflect.DeepEqual(other, inventoryFaultFrame(t, peer.api.db)) {
				t.Fatal("retry changed peer")
			}
		})
	}
}

func TestSSMInventoryNativeAdmissionWithoutHeldBackend(t *testing.T) {
	f, peer := inventoryFaultSeed(t, "owner"), inventoryFaultSeed(t, "peer")
	prior := inventoryFaultFrame(t, f.api.db)
	other := inventoryFaultFrame(t, peer.api.db)
	authority := NewSTSAuthority("")
	ids := core.NewIdentities(f.store)
	const role = "inventory-test-role"
	set := func(actions ...string) {
		t.Helper()
		if err := ids.Set(role, core.Policy{Version: "2012-10-17", Statement: core.Statements{{Effect: "Allow", Action: core.StringList(actions), Resource: core.StringList{"*"}}}}); err != nil {
			t.Fatal(err)
		}
	}
	set("ssm:StartSession")
	creds, err := authority.Issue(STSSessionRequest{Principal: "operator", RoleARN: "arn:aws:iam::000000000000:role/inventory-test-role", RoleID: "AROAABCDEFGHIJKLMNOP", SessionName: "admission", Duration: 15 * time.Minute, Validate: func(context.Context) error { return nil }, Snapshot: func(ctx context.Context) (core.Policy, error) {
		p, ok, e := ids.PolicyContext(ctx, role)
		if !ok && e == nil {
			return p, errors.New("role policy missing")
		}
		return p, e
	}})
	if err != nil {
		t.Fatal(err)
	}
	instance := f.lease.Owner.Instance
	body := fmt.Sprintf(`{"InstanceId":%q,"TypeName":"Custom:Preserved"}`, instance)
	signed := func(op, body string) *http.Request {
		t.Helper()
		r, _, err := authority.Authenticate(positiveCommandSigned(creds, op, body))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	assertError := func(r *http.Request, code string, status int) {
		t.Helper()
		w := httptest.NewRecorder()
		f.api.serveInventory(w, r)
		var out map[string]any
		if json.Unmarshal(w.Body.Bytes(), &out) != nil || w.Code != status || out["__type"] != code || len(out) != 2 {
			t.Fatalf("got HTTP %d, expected %d %s", w.Code, status, code)
		}
	}
	const list = "ListInventoryEntries"
	r := signed(list, body)
	assertError(r, "AccessDeniedException", 403)
	if b, e := f.api.InventoryConsoleBinding(signed(list, body), authority, "us-east-1", instance); e == nil || b != nil {
		t.Fatal("session-only grant admitted an inventory handoff")
	}
	for _, bind := range []func(*http.Request, string, string) (func(*http.Request) (*http.Request, SDKIdentity, error), error){authority.TerminalBinding, authority.ConsoleInstanceBinding} {
		binding, e := bind(signed(list, body), "us-east-1", instance)
		if e != nil {
			t.Fatal(e)
		}
		scoped, _, e := binding(httptest.NewRequest("POST", "/", nil))
		if e != nil {
			t.Fatal(e)
		}
		assertError(scoped, "AccessDeniedException", 403)
	}
	set("ssm:ListInventoryEntries", "ssm:PutInventory")
	assertError(httptest.NewRequest("POST", "/", nil), "AccessDeniedException", 403)
	wrongRegion := signed(list, body)
	wrongRegion.Header.Set("X-Simulator-Region", "us-west-2")
	assertError(wrongRegion, "ValidationException", 400)
	wrongTarget := signed(list, body)
	wrongTarget.URL.RawQuery = "page=1"
	assertError(wrongTarget, "AccessDeniedException", 403)
	duplicateContentType := signed(list, body)
	duplicateContentType.Header.Add("Content-Type", "application/x-amz-json-1.1")
	assertError(duplicateContentType, "ValidationException", 400)
	assertError(signed(list, fmt.Sprintf(`{"InstanceId":%q,"TypeName":1}`, instance)), "InvalidTypeNameException", 400)
	assertError(signed("PutInventory", fmt.Sprintf(`{"InstanceId":%q,"Items":[]}`, instance)), "ValidationException", 400)
	assertError(signed(list, body), "InvalidInstanceId", 400)
	if b, e := f.api.InventoryConsoleBinding(signed(list, body), authority, "us-east-1", instance); e == nil || b != nil {
		t.Fatal("unavailable runtime issued a handoff")
	}
	f.reopen(t)
	if !reflect.DeepEqual(prior, inventoryFaultFrame(t, f.api.db)) || !reflect.DeepEqual(other, inventoryFaultFrame(t, peer.api.db)) {
		t.Fatal("an admission failure changed durable owner or peer data")
	}
}

// A readable snapshot and a durable stack row are insufficient when either
// record names a different held generation or ambiguously claims this instance.
func TestSSMInventoryRejectsInconsistentDurableOwner(t *testing.T) {
	for _, fault := range []string{"snapshot fence", "duplicate physical ID", "profile changed"} {
		t.Run(fault, func(t *testing.T) {
			f, peer := inventoryFaultSeed(t, "owner"), inventoryFaultSeed(t, "peer")
			before := cleanupACKFrame(t, f.api.db)
			peerBefore := cleanupACKFrame(t, peer.api.db)
			lease := f.lease
			owner := lease.Owner
			var raw string
			if err := f.api.db.QueryRow("SELECT document FROM aws_cfn_stacks WHERE region=? AND id=?", owner.Region, owner.Deployment).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			setDocument := func(document string) {
				t.Helper()
				res, err := f.api.db.Exec("UPDATE aws_cfn_stacks SET document=? WHERE region=? AND id=?", document, owner.Region, owner.Deployment)
				if err != nil {
					t.Fatal(err)
				}
				if n, err := res.RowsAffected(); err != nil || n != 1 {
					t.Fatal("stack repair/fault did not address exactly one owner", n, err)
				}
			}
			setFence := func(fence string) {
				t.Helper()
				res, err := f.api.db.Exec("UPDATE aws_ssm_inventory SET fence=? WHERE region=? AND instance=? AND type='Custom:Preserved'", fence, owner.Region, owner.Instance)
				if err != nil {
					t.Fatal(err)
				}
				if n, err := res.RowsAffected(); err != nil || n != 1 {
					t.Fatal("snapshot repair/fault did not address one row", n, err)
				}
			}
			var expected error = ErrSSMCommandInvalid
			if fault == "snapshot fence" {
				setFence(peer.lease.Intent.Fence)
				if peer.lease.Intent.Fence == lease.Intent.Fence {
					t.Fatal("two fixture owners received the same generation fence")
				}
				expected = invalidInventoryNode
			} else {
				var record StackRecord
				if err := json.Unmarshal([]byte(raw), &record); err != nil || len(record.Resources) != 1 {
					t.Fatal("missing seeded CFN resource", err)
				}
				if fault == "duplicate physical ID" {
					sibling := record.Resources[0]
					sibling.LogicalID = "OtherLogical"
					record.Resources = append(record.Resources, sibling)
				} else {
					record.Resources[0].Properties["IamInstanceProfile"] = "UnrelatedProfile"
				}
				setDocument(ssmEncode(record))
			}
			damaged := cleanupACKFrame(t, f.api.db)
			if damaged == before {
				t.Fatal("injected durable fault did not affect selected database")
			}
			for _, request := range []inventoryRequest{{TypeName: "Custom:Preserved", MaxResults: 1}, inventoryFaultWrite("Custom:Preserved", "repaired")} {
				receipt, err := f.api.inventory(t.Context(), inventoryNode{lease, "{}"}, "role-one", request)
				if !errors.Is(err, expected) || receipt != nil {
					t.Fatal("invalid owner disclosed or replaced a snapshot", err)
				}
			}
			f.reopen(t)
			if cleanupACKFrame(t, f.api.db) != damaged || cleanupACKFrame(t, peer.api.db) != peerBefore {
				t.Fatal("refused access mutated durable state")
			}
			if fault == "snapshot fence" {
				setFence(lease.Intent.Fence)
			} else {
				setDocument(raw)
			}
			if cleanupACKFrame(t, f.api.db) != before {
				t.Fatal("repair failed to restore original owner")
			}
			f.put(t, "Custom:Preserved", "repaired")
			f.reopen(t)
			got := inventoryFaultRead(t, f, "role-one", inventoryRequest{TypeName: "Custom:Preserved", MaxResults: 1})
			if !reflect.DeepEqual(got["Entries"], inventoryFaultWrite("Custom:Preserved", "repaired").Item.Content) || cleanupACKFrame(t, peer.api.db) != peerBefore {
				t.Fatal("healthy retry or independent peer failed")
			}
		})
	}
}
