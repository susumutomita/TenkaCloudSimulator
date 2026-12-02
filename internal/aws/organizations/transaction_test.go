package organizations

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ncruces/go-sqlite3"
	sqlitedriver "github.com/ncruces/go-sqlite3/driver"
)

// Capture each actual provider relation, including stable IDs, timestamps and
// history. Comparing just the public tree would miss orphaned attachments.
func (h *harness) state() string {
	h.Helper()
	out := make(map[string][][]any)
	for _, table := range []string{"accounts", "directory", "units", "members", "events", "policies", "attached", "requests", "principals"} {
		rows, e := h.s.db.Query("SELECT * FROM aws_org_" + table + " ORDER BY rowid")
		if e != nil {
			h.Fatal(e)
		}
		cols, e := rows.Columns()
		if e != nil {
			rows.Close()
			h.Fatal(e)
		}
		for rows.Next() {
			r := make([]any, len(cols))
			ptr := make([]any, len(cols))
			for i := range r {
				ptr[i] = &r[i]
			}
			if e := rows.Scan(ptr...); e != nil {
				rows.Close()
				h.Fatal(e)
			}
			out[table] = append(out[table], r)
		}
		if e := rows.Err(); e != nil {
			rows.Close()
			h.Fatal(e)
		}
		rows.Close()
	}
	body, e := json.Marshal(out)
	if e != nil {
		h.Fatal(e)
	}
	return string(body)
}
func TestDetachAllTargetsMustBeAtomic(t *testing.T) {
	for _, op := range []string{"DeleteOrganizationalUnit", "RemoveAccountFromOrganization"} {
		t.Run(op, func(t *testing.T) {
			h := fixture(t)
			_, r := h.start()
			var target string
			var args values
			if op == "DeleteOrganizationalUnit" {
				target = h.unit(r, "Target")
				args = values{"OrganizationalUnitId": target}
			} else {
				target = h.account("target@example.test")
				args = values{"AccountId": target}
			}
			p := h.policy("Bound", managedContent)
			h.ok("AttachPolicy", values{"PolicyId": p, "TargetId": target})
			prior := h.state()
			// One policy is removed, while SQLite explicitly ignores the other row.
			h.sql("CREATE TRIGGER fail_one_detach BEFORE DELETE ON aws_org_attached WHEN OLD.policy='p-FullAWSAccess' BEGIN SELECT RAISE(IGNORE); END")
			h.fail("manager", op, args, "")
			if h.state() != prior {
				t.Fatal("partial detach changed the directory or history")
			}
			h.sql("DROP TRIGGER fail_one_detach")
			h.ok(op, args)
			if len(h.ok("ListTargetsForPolicy", values{"PolicyId": p})["Targets"].([]any)) != 0 {
				t.Fatal("retired target remained visible")
			}
		})
	}
}
func TestDirectoryTransactionFaultsAndExplicitRetries(t *testing.T) {
	type scenario struct {
		name, sql string
		prepare   func(*harness) (string, values)
	}
	organization := func(h *harness) (string, values) { return "CreateOrganization", nil }
	membership := func(h *harness) (string, values) {
		_, r := h.start()
		return "CreateOrganizationalUnit", values{"ParentId": r, "Name": "Ops"}
	}
	removeOrganization := func(h *harness) (string, values) { h.start(); return "DeleteOrganization", nil }
	removeUnit := func(h *harness) (string, values) {
		_, r := h.start()
		return "DeleteOrganizationalUnit", values{"OrganizationalUnitId": h.unit(r, "Test")}
	}
	removeMember := func(h *harness) (string, values) {
		h.start()
		return "RemoveAccountFromOrganization", values{"AccountId": h.account("member@example.test")}
	}
	moveMember := func(h *harness) (string, values) {
		_, r := h.start()
		return "MoveAccount", values{"AccountId": h.account("member@example.test"), "SourceParentId": r, "DestinationParentId": h.unit(r, "Test")}
	}
	submit := func(h *harness) (string, values) {
		h.start()
		return "CreateAccount", values{"Email": "member@example.test", "AccountName": "Real"}
	}
	createPolicy := func(h *harness) (string, values) {
		h.start()
		return "CreatePolicy", values{"Name": "Retry", "Description": "Exercise", "Type": policyType, "Content": managedContent}
	}
	tests := []scenario{
		{"management account", "INSERT ON aws_org_accounts", organization}, {"directory", "INSERT ON aws_org_directory", organization}, {"managed policy", "INSERT ON aws_org_policies", organization}, {"default root attachment", "INSERT ON aws_org_attached", organization}, {"management membership", "INSERT ON aws_org_members", organization}, {"management join history", "INSERT ON aws_org_events", organization},
		{"OU insertion", "INSERT ON aws_org_units", membership}, {"OU default policy", "INSERT ON aws_org_attached", membership}, {"delete empty OU", "DELETE ON aws_org_units", removeUnit}, {"delete OU attachments", "DELETE ON aws_org_attached", removeUnit},
		{"account submission", "INSERT ON aws_org_requests", submit}, {"create customer policy", "INSERT ON aws_org_policies", createPolicy},
		{"remove member", "DELETE ON aws_org_members", removeMember}, {"remove member attachments", "DELETE ON aws_org_attached", removeMember}, {"member leave history", "INSERT ON aws_org_events", removeMember}, {"member move", "UPDATE ON aws_org_members", moveMember},
		{"management exit event", "INSERT ON aws_org_events", removeOrganization}, {"remove directory", "DELETE ON aws_org_directory", removeOrganization},
	}
	for _, s := range tests {
		t.Run(s.name, func(t *testing.T) {
			h := fixture(t)
			op, args := s.prepare(h)
			prior := h.state()
			h.sql("CREATE TRIGGER storage_failure BEFORE " + s.sql + " BEGIN SELECT RAISE(ABORT,'exercise transaction failure'); END")
			h.fail("management", op, args, "")
			if prior != h.state() {
				t.Fatal("failed transition changed persisted facts")
			}
			h.sql("DROP TRIGGER storage_failure")
			h.ok(op, args)
			if h.state() == prior {
				t.Fatal("explicit retry did not change state")
			}
		})
	}
}
func TestDeferredCommitFailureAndReceiptWriteRecovery(t *testing.T) {
	h := fixture(t)
	_, r := h.start()
	h.sql("CREATE TABLE org_test_parents(id INTEGER PRIMARY KEY)")
	h.sql("CREATE TABLE org_test_children(id INTEGER REFERENCES org_test_parents(id) DEFERRABLE INITIALLY DEFERRED)")
	h.sql("CREATE TRIGGER late_fault AFTER INSERT ON aws_org_units BEGIN INSERT INTO org_test_children VALUES(777); END")
	prior := h.state()
	h.fail("manager", "CreateOrganizationalUnit", values{"ParentId": r, "Name": "Unit"}, "")
	if h.state() != prior || h.count("SELECT count(*) FROM org_test_children") != 0 {
		t.Fatal("failed commit published an OU")
	}
	h.sql("DROP TRIGGER late_fault")
	h.unit(r, "Unit")
	for _, table := range []string{"accounts", "members", "attached", "events", "requests"} {
		t.Run(table, func(t *testing.T) {
			h := fixture(t)
			h.start()
			j := h.request("member@example.test")
			state := h.state()
			verb := "INSERT"
			if table == "requests" {
				verb = "UPDATE"
			}
			h.sql("CREATE TRIGGER write_fault BEFORE " + verb + " ON aws_org_" + table + " BEGIN SELECT RAISE(ABORT,'late account fault'); END")
			if err := h.s.complete(h.Context(), j); err == nil || h.status(j)["State"] != "IN_PROGRESS" || h.state() != state {
				t.Fatal("partial background completion")
			}
			h.sql("DROP TRIGGER write_fault")
			if e := h.s.complete(h.Context(), j); e != nil || h.status(j)["State"] != "SUCCEEDED" {
				t.Fatal(e, h.status(j))
			}
		})
	}
}
func TestRejectedPolicyDocumentsAndNoPhantomWrites(t *testing.T) {
	h := fixture(t)
	h.start()
	prior := h.state()
	for _, body := range []string{
		`{"Version":"2012-10-17","Statement":{}}`, `{"Version":"2012-10-17","Statement":42}`, `{"Version":"2012-10-17","Statement":[]}`,
		`{"Version":"2012-10-17","Statement":{"Effect":"Allow","Action":4,"Resource":"*"}}`,
		`{"Version":"2012-10-17","Statement":{"Effect":"Allow","Action":[],"Resource":"*"}}`,
		`{"Version":"2012-10-17","Statement":{"Effect":"Allow","Action":"*","Resource":"arn:aws:s3:::objects"}}`,
		`{"Version":"2012-10-17","Statement":{"Resource":"*","Action":"*","Effect":"Permit"}}`,
		strings.Repeat("[", 16) + strings.Repeat("]", 16),
	} {
		h.fail("manager", "CreatePolicy", values{"Name": "Rejected", "Type": policyType, "Content": body}, "MalformedPolicyDocumentException")
		if prior != h.state() {
			t.Fatal("rejected policy changed stored state")
		}
	}
	valid := `{"Version":"2012-10-17","Statement":{"Sid":"Reader","Effect":"Allow","Action":["organizations:DescribeAccount","organizations:DescribeOrganization"],"Resource":"*"}}`
	id := h.policy("Readers", valid)
	if h.ok("DescribePolicy", values{"PolicyId": id})["Policy"].(values)["Content"] != valid {
		t.Fatal("lost supplied policy text")
	}
}

// database/sql observes its child transaction context asynchronously. Keep the
// child notification pending while the original caller has already canceled.
type delayedOrganizationCancellation struct {
	context.Context
	request context.Context
	release <-chan struct{}
}

func (c delayedOrganizationCancellation) Done() <-chan struct{} { return c.request.Done() }
func (c delayedOrganizationCancellation) Err() error            { return c.request.Err() }
func (c delayedOrganizationCancellation) AfterFunc(f func()) func() bool {
	return context.AfterFunc(c.request, func() { <-c.release; f() })
}

func TestCanceledOrganizationPublication(t *testing.T) {
	for _, scenario := range []string{"move", "join", "duplicate email"} {
		t.Run(scenario, func(t *testing.T) {
			h := fixture(t)
			h.s.db.SetMaxOpenConns(1)
			_, root := h.start()
			var operation func(context.Context) error
			trigger := "AFTER UPDATE OF completed ON aws_org_requests"
			if scenario == "move" {
				account := h.account("member@example.test")
				unit := h.unit(root, "destination")
				trigger = "AFTER INSERT ON aws_org_events WHEN NEW.event='MOVE'"
				operation = func(ctx context.Context) error {
					_, _, err := h.s.Invoke(ctx, "management", homeRegion, "MoveAccount", values{"AccountId": account, "SourceParentId": root, "DestinationParentId": unit})
					return err
				}
			} else {
				if scenario == "duplicate email" {
					h.account("member@example.test")
				}
				receipt := h.request("member@example.test")
				operation = func(ctx context.Context) error { return h.s.complete(ctx, receipt) }
			}
			before := h.state()
			caller, cancel := context.WithCancel(t.Context())
			defer cancel()
			release := make(chan struct{})
			defer close(release)
			ctx := delayedOrganizationCancellation{context.Background(), caller, release}
			conn, err := h.s.db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			err = conn.Raw(func(raw any) error {
				return raw.(sqlitedriver.Conn).Raw().CreateFunction("cancel_organization", 0, 0, func(res sqlite3.Context, _ ...sqlite3.Value) { calls++; cancel(); res.ResultNull() })
			})
			if err == nil {
				_, err = conn.ExecContext(t.Context(), "CREATE TEMP TRIGGER cancel_publication "+trigger+" BEGIN SELECT cancel_organization(); END")
			}
			if closeErr := conn.Close(); err != nil || closeErr != nil {
				t.Fatal(err, closeErr)
			}
			err = operation(ctx)
			if calls != 1 || !errors.Is(err, context.Canceled) || h.state() != before {
				t.Fatalf("canceled final write: hits %d, error %v, state unchanged %t", calls, err, h.state() == before)
			}
			h.sql("DROP TRIGGER cancel_publication")
			if err := operation(t.Context()); err != nil || h.state() == before {
				t.Fatalf("explicit retry did not commit: %v", err)
			}
		})
	}
}
