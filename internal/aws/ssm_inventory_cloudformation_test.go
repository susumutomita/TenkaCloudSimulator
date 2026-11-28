package aws

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/ncruces/go-sqlite3"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// These exercise the real StackStore.Delete SQL path. Its physical owner is an
// explicit memory-only receipt; only the separate paired VM run proves a guest.
type inventoryCFNAttempt struct {
	t                 *testing.T
	f                 *inventoryFaultFixture
	record            StackRecord
	seals             int
	afterSeal         string
	retainedAtSeal    bool
	onSeal            func()
	beforeTransaction func()
	waitErr           error
}

func (a *inventoryCFNAttempt) Launch(context.Context) error {
	return errors.New("not a physical launch fixture")
}
func (a *inventoryCFNAttempt) Seal(ctx context.Context) error {
	a.seals++
	before := inventoryCFNRows(a.t, a.f.api.db, a.f.lease.Owner.Region, a.f.lease.Owner.Instance, true)
	if _, err := a.f.api.db.ExecContext(ctx, "UPDATE aws_ec2_instance_runtime SET state='seal_pending' WHERE region=? AND stack_id=? AND instance=?", a.record.Region, a.record.ID, a.f.lease.Owner.Instance); err != nil {
		return err
	}
	a.retainedAtSeal = reflect.DeepEqual(before, inventoryCFNRows(a.t, a.f.api.db, a.f.lease.Owner.Region, a.f.lease.Owner.Instance, true))
	if a.onSeal != nil {
		a.onSeal()
	}
	a.afterSeal = cleanupACKFrame(a.t, a.f.api.db)
	if a.beforeTransaction != nil {
		a.beforeTransaction()
	}
	return nil
}
func (a *inventoryCFNAttempt) WaitCleanup(context.Context) error { return a.waitErr }
func inventoryCFNRows(t *testing.T, db *sql.DB, region, instance string, selected bool) []string {
	t.Helper()
	op := "NOT "
	if selected {
		op = ""
	}
	rows, err := db.Query("SELECT json_array(region,instance,type,fence,nonce,attributes,content) FROM aws_ssm_inventory WHERE "+op+"(region=? AND instance=?) ORDER BY region,instance,type", region, instance)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err = rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
func inventoryCFNSeed(t *testing.T) (*inventoryFaultFixture, *inventoryFaultFixture, *StackStore, StackRecord, *inventoryCFNAttempt) {
	t.Helper()
	f, peer := inventoryFaultSeed(t, "cfn-owner"), inventoryFaultSeed(t, "cfn-peer")
	f.put(t, "Custom:One", "first")
	f.put(t, "Custom:Two", "second")
	sibling := inventorySiblingLease(t, f, 1)
	if _, err := f.api.inventory(t.Context(), inventoryNode{sibling, "{}"}, "sibling-role", inventoryFaultWrite("Custom:Sibling", "kept")); err != nil {
		t.Fatal(err)
	}
	// An inert historical address in another region must not be collected here.
	if _, err := f.api.db.Exec("INSERT INTO aws_ssm_inventory SELECT 'us-west-2',instance,type,fence,nonce,attributes,content FROM aws_ssm_inventory WHERE region=? AND instance=? AND type='Custom:One'", f.lease.Owner.Region, f.lease.Owner.Instance); err != nil {
		t.Fatal(err)
	}
	stack, err := NewStackStore(f.api.db)
	if err != nil {
		t.Fatal(err)
	}
	records, err := stack.Records(f.lease.Owner.Region, f.lease.Owner.Deployment)
	if err != nil || len(records) != 1 {
		t.Fatal("missing owned stack", err)
	}
	a := &inventoryCFNAttempt{t: t, f: f, record: records[0]}
	stack.instanceAttempts.Store(records[0].ID, &stackInstanceAttempt{attempt: a, resource: records[0].Resources[0]})
	return f, peer, stack, records[0], a
}
func inventoryCFNAssertRetired(t *testing.T, f, peer *inventoryFaultFixture, peerBefore string, otherBefore []string) {
	t.Helper()
	if got := inventoryCFNRows(t, f.api.db, f.lease.Owner.Region, f.lease.Owner.Instance, true); len(got) != 0 {
		t.Fatalf("DeleteStack acknowledged with %d retained target inventory types", len(got))
	}
	if !reflect.DeepEqual(otherBefore, inventoryCFNRows(t, f.api.db, f.lease.Owner.Region, f.lease.Owner.Instance, false)) {
		t.Fatal("another node/region changed")
	}
	if cleanupACKFrame(t, peer.api.db) != peerBefore {
		t.Fatal("peer team changed")
	}
	var raw string
	if err := f.api.db.QueryRow("SELECT record FROM aws_ec2_guest_leases WHERE account=? AND region=? AND instance=?", f.lease.Owner.Account, f.lease.Owner.Region, f.lease.Owner.Instance).Scan(&raw); err != nil || raw != ssmEncode(f.lease) {
		t.Fatal("cleanup changed the irreversible lease journal", err)
	}
}
func TestSSMInventoryRealCFNDeleteRetiresOwnedSnapshots(t *testing.T) {
	f, peer, stack, r, a := inventoryCFNSeed(t)
	beforePeer := cleanupACKFrame(t, peer.api.db)
	others := inventoryCFNRows(t, f.api.db, r.Region, f.lease.Owner.Instance, false)
	if err := stack.Delete(r.Region, r.ID); err != nil {
		t.Fatal(err)
	}
	if a.seals != 1 || !a.retainedAtSeal {
		t.Fatal("inventory was removed before final owner-checked deletion")
	}
	inventoryCFNAssertRetired(t, f, peer, beforePeer, others)
	after := cleanupACKFrame(t, f.api.db)
	if err := stack.Delete(r.Region, r.ID); err == nil {
		t.Fatal("missing stack unexpectedly adopted")
	}
	if a.seals != 1 || after != cleanupACKFrame(t, f.api.db) {
		t.Fatal("terminal retry changed state")
	}
	f.reopen(t)
	inventoryCFNAssertRetired(t, f, peer, beforePeer, others)
}
func TestSSMInventoryRefusedCFNDeletePreservesAfterSeal(t *testing.T) {
	for _, phase := range []string{"authorization", "physical-cleanup"} {
		t.Run(phase, func(t *testing.T) {
			f, peer, stack, r, a := inventoryCFNSeed(t)
			original := inventoryCFNRows(t, f.api.db, r.Region, f.lease.Owner.Instance, true)
			peerBefore := cleanupACKFrame(t, peer.api.db)
			calls := 0
			auth := func(StackRecord) error {
				calls++
				if phase == "authorization" && calls == 2 {
					return errors.New("denied final owner check")
				}
				return nil
			}
			if phase == "physical-cleanup" {
				a.waitErr = errors.New("owned cleanup incomplete")
			}
			if err := stack.deleteChecked(r.Region, r.ID, auth); err == nil {
				t.Fatal("refused teardown acknowledged")
			}
			if !a.retainedAtSeal || !reflect.DeepEqual(original, inventoryCFNRows(t, f.api.db, r.Region, f.lease.Owner.Instance, true)) {
				t.Fatal("refused teardown erased inventory")
			}
			if a.afterSeal != cleanupACKFrame(t, f.api.db) || peerBefore != cleanupACKFrame(t, peer.api.db) {
				t.Fatal("refused teardown changed SQL frames")
			}
			if out, err := f.api.inventory(t.Context(), inventoryNode{f.lease, "{}"}, "role-one", inventoryRequest{TypeName: "Custom:Preserved", MaxResults: 1}); err == nil || out != nil {
				t.Fatal("preserved snapshots made a sealed node readable")
			}
			a.waitErr = nil
			if err := stack.Delete(r.Region, r.ID); err != nil {
				t.Fatal("healthy retry", err)
			}
			inventoryCFNAssertRetired(t, f, peer, peerBefore, inventoryCFNRows(t, f.api.db, r.Region, f.lease.Owner.Instance, false))
		})
	}
}
func TestSSMInventoryCFNDeleteFaultsRollbackLateWrites(t *testing.T) {
	for _, phase := range []string{"ignored", "partial", "rewritten", "stack-delete", "completion-event", "history", "lease-drift", "foreign-fence"} {
		t.Run(phase, func(t *testing.T) {
			f, peer, stack, r, a := inventoryCFNSeed(t)
			peerBefore := cleanupACKFrame(t, peer.api.db)
			others := inventoryCFNRows(t, f.api.db, r.Region, f.lease.Owner.Instance, false)
			if _, err := f.api.db.Exec("CREATE TABLE inventory_retire_backup AS SELECT * FROM aws_ssm_inventory WHERE region=? AND instance=?", r.Region, f.lease.Owner.Instance); err != nil {
				t.Fatal(err)
			}
			quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
			where := "OLD.region=" + quote(r.Region) + " AND OLD.instance=" + quote(f.lease.Owner.Instance)
			trigger := "BEFORE DELETE ON aws_ssm_inventory WHEN " + where
			action := "SELECT RAISE(IGNORE);"
			switch phase {
			case "partial":
				trigger += " AND OLD.type='Custom:Two'"
			case "rewritten":
				trigger = "AFTER DELETE ON aws_ssm_inventory WHEN " + where + " AND OLD.type='Custom:One'"
				action = "INSERT INTO aws_ssm_inventory VALUES(OLD.region,OLD.instance,'Custom:Rewritten',OLD.fence,OLD.nonce,OLD.attributes,OLD.content);"
			case "stack-delete":
				trigger = "AFTER DELETE ON aws_cfn_stacks WHEN OLD.id=" + quote(r.ID)
				action = "INSERT INTO aws_ssm_inventory SELECT * FROM inventory_retire_backup;"
			case "completion-event":
				trigger = "AFTER INSERT ON aws_cfn_events WHEN NEW.stack_id=" + quote(r.ID) + " AND NEW.status='DELETE_COMPLETE' AND NEW.resource_type='AWS::CloudFormation::Stack'"
				action = "INSERT INTO aws_ssm_inventory SELECT * FROM inventory_retire_backup;"
			case "history":
				trigger = "AFTER UPDATE OF deleted ON aws_cfn_event_history WHEN NEW.stack_id=" + quote(r.ID) + " AND NEW.deleted=1"
				action = "INSERT INTO aws_ssm_inventory SELECT * FROM inventory_retire_backup;"
			case "lease-drift":
				trigger = "AFTER UPDATE OF deleted ON aws_cfn_event_history WHEN NEW.stack_id=" + quote(r.ID) + " AND NEW.deleted=1"
				next := strings.Repeat("a", 64)
				if next == f.lease.Intent.Fence {
					next = strings.Repeat("b", 64)
				}
				action = "UPDATE aws_ec2_guest_leases SET record=json_set(record,'$.Intent.Fence'," + quote(next) + ") WHERE region=" + quote(r.Region) + " AND instance=" + quote(f.lease.Owner.Instance) + ";"
			case "foreign-fence":
				if _, err := f.api.db.Exec("UPDATE aws_ssm_inventory SET fence=? WHERE region=? AND instance=? AND type='Custom:Two'", strings.Repeat("0", 64), r.Region, f.lease.Owner.Instance); err != nil {
					t.Fatal(err)
				}
			}
			if phase != "foreign-fence" {
				if _, err := f.api.db.Exec("CREATE TRIGGER inventory_retire_fault " + trigger + " BEGIN " + action + " END"); err != nil {
					t.Fatal(err)
				}
			}
			original := inventoryCFNRows(t, f.api.db, r.Region, f.lease.Owner.Instance, true)
			if err := stack.Delete(r.Region, r.ID); err == nil {
				t.Fatal("faulty cleanup acknowledged")
			}
			if !a.retainedAtSeal || !reflect.DeepEqual(original, inventoryCFNRows(t, f.api.db, r.Region, f.lease.Owner.Instance, true)) {
				t.Fatal("failed cleanup lost the complete inventory frame")
			}
			if a.afterSeal != cleanupACKFrame(t, f.api.db) || peerBefore != cleanupACKFrame(t, peer.api.db) {
				t.Fatal("failed cleanup changed full SQL/peer frame")
			}
			if phase == "foreign-fence" {
				if _, err := f.api.db.Exec("UPDATE aws_ssm_inventory SET fence=? WHERE region=? AND instance=? AND type='Custom:Two'", f.lease.Intent.Fence, r.Region, f.lease.Owner.Instance); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := f.api.db.Exec("DROP TRIGGER inventory_retire_fault"); err != nil {
					t.Fatal(err)
				}
			}
			if err := stack.Delete(r.Region, r.ID); err != nil {
				t.Fatal("healthy retry", err)
			}
			inventoryCFNAssertRetired(t, f, peer, peerBefore, others)
		})
	}
}

func TestSSMInventoryCFNDeleteSQLiteFaultsPreserveDurableFrame(t *testing.T) {
	for _, phase := range []string{"inventory-read", "lease-read", "delete", "inventory-readback", "lease-readback", "commit"} {
		t.Run(phase, func(t *testing.T) {
			f, peer, stack, r, a := inventoryCFNSeed(t)
			original := inventoryCFNRows(t, f.api.db, r.Region, f.lease.Owner.Instance, true)
			others := inventoryCFNRows(t, f.api.db, r.Region, f.lease.Owner.Instance, false)
			peerBefore := cleanupACKFrame(t, peer.api.db)
			fired, staged := false, false
			a.beforeTransaction = func() {
				inventoryFaultRaw(t, f.api.db, func(c *sqlite3.Conn) error {
					c.UpdateHook(func(op sqlite3.AuthorizerActionCode, _, table string, _ int64) {
						if op == sqlite3.AUTH_DELETE && table == "aws_ssm_inventory" {
							staged = true
						}
					})
					if phase == "commit" {
						c.CommitHook(func() bool { fired = true; return false })
						return nil
					}
					return c.SetAuthorizer(func(op sqlite3.AuthorizerActionCode, table, _, _, _ string) sqlite3.AuthorizerReturnCode {
						match := phase == "inventory-read" && op == sqlite3.AUTH_READ && table == "aws_ssm_inventory" || phase == "lease-read" && op == sqlite3.AUTH_READ && table == "aws_ec2_guest_leases" || phase == "delete" && op == sqlite3.AUTH_DELETE && table == "aws_ssm_inventory" || phase == "inventory-readback" && staged && op == sqlite3.AUTH_READ && table == "aws_ssm_inventory" || phase == "lease-readback" && staged && op == sqlite3.AUTH_READ && table == "aws_ec2_guest_leases"
						if match {
							fired = true
							return sqlite3.AUTH_DENY
						}
						return sqlite3.AUTH_OK
					})
				})
			}
			err := stack.Delete(r.Region, r.ID)
			inventoryFaultRaw(t, f.api.db, func(c *sqlite3.Conn) error { c.UpdateHook(nil); c.CommitHook(nil); return c.SetAuthorizer(nil) })
			if err == nil || !fired {
				t.Fatal("real SQLite fault did not refuse cleanup", phase, fired, staged)
			}
			if (strings.Contains(phase, "readback") || phase == "commit") && !staged {
				t.Fatal("fault did not follow actual inventory deletion")
			}
			if !a.retainedAtSeal || !reflect.DeepEqual(original, inventoryCFNRows(t, f.api.db, r.Region, f.lease.Owner.Instance, true)) {
				t.Fatal("failed transaction erased inventory")
			}
			if a.afterSeal != cleanupACKFrame(t, f.api.db) || peerBefore != cleanupACKFrame(t, peer.api.db) {
				t.Fatal("fault changed complete SQL or peer frame")
			}
			// Independent file reopen observes the rollback without claiming that a new
			// process can adopt the retained physical runtime or its credentials.
			reopened, openErr := core.New(f.path)
			if openErr != nil {
				t.Fatal(openErr)
			}
			persisted := cleanupACKFrame(t, reopened.Database())
			if closeErr := reopened.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			if persisted != a.afterSeal {
				t.Fatal("rollback did not survive another store opening")
			}
			a.beforeTransaction = nil
			if err = stack.Delete(r.Region, r.ID); err != nil {
				t.Fatal("healthy cleanup retry", err)
			}
			inventoryCFNAssertRetired(t, f, peer, peerBefore, others)
		})
	}
}

func TestSSMInventoryCFNDeleteDoesNotAdoptReplacementStack(t *testing.T) {
	f, peer, stack, r, a := inventoryCFNSeed(t)
	original := inventoryCFNRows(t, f.api.db, r.Region, f.lease.Owner.Instance, true)
	peerBefore := cleanupACKFrame(t, peer.api.db)
	replacement := r
	replacement.ID = r.ID + "-replacement"
	replacement.Resources = append([]StackResource(nil), r.Resources...)
	id, err := compileStackInstance(replacement.ID, replacement.Resources[0].LogicalID, replacement.Resources[0].Properties, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	replacement.Resources[0].PhysicalID = id
	a.onSeal = func() {
		// This is a persistence race fixture, not a claim that a replacement guest
		// was provisioned. A captured old delete must not adopt this new identity.
		tx, e := f.api.db.Begin()
		if e != nil {
			t.Fatal(e)
		}
		defer tx.Rollback()
		if _, e = tx.Exec("DELETE FROM aws_cfn_ownership WHERE stack_id=?", r.ID); e != nil {
			t.Fatal(e)
		}
		if _, e = tx.Exec("UPDATE aws_cfn_stacks SET id=?,document=? WHERE id=?", replacement.ID, ssmEncode(replacement), r.ID); e != nil {
			t.Fatal(e)
		}
		if _, e = tx.Exec("INSERT INTO aws_cfn_ownership VALUES(?,?,?,?)", stackResourceNamespace(r.Region, "AWS::EC2::Instance"), "AWS::EC2::Instance", id, replacement.ID); e != nil {
			t.Fatal(e)
		}
		if e = tx.Commit(); e != nil {
			t.Fatal(e)
		}
	}
	if err = stack.Delete(r.Region, r.Name); err == nil {
		t.Fatal("captured delete adopted a replacement stack")
	}
	if !a.retainedAtSeal || !reflect.DeepEqual(original, inventoryCFNRows(t, f.api.db, r.Region, f.lease.Owner.Instance, true)) {
		t.Fatal("stale teardown erased original inventory")
	}
	if a.afterSeal != cleanupACKFrame(t, f.api.db) || peerBefore != cleanupACKFrame(t, peer.api.db) {
		t.Fatal("stale teardown changed replacement or peer state")
	}
	got, err := stack.Records(r.Region, r.Name)
	if err != nil || len(got) != 1 || got[0].ID != replacement.ID {
		t.Fatal("replacement identity was lost", err)
	}
}

func TestSSMInventoryCFNDeleteLegacyNoSnapshots(t *testing.T) {
	for _, absent := range []bool{false, true} {
		t.Run(map[bool]string{false: "empty-target", true: "no-inventory-schema"}[absent], func(t *testing.T) {
			f, _, stack, r, a := inventoryCFNSeed(t)
			if _, err := f.api.db.Exec("DELETE FROM aws_ssm_inventory WHERE region=? AND instance=?", r.Region, f.lease.Owner.Instance); err != nil {
				t.Fatal(err)
			}
			if absent {
				if _, err := f.api.db.Exec("DROP TABLE aws_ssm_inventory"); err != nil {
					t.Fatal(err)
				}
			}
			// The explicit memory-only receipt does not inspect an absent schema.
			// This checks legacy SQL compatibility, not physical containment.
			stack.instanceAttempts.Store(r.ID, &stackInstanceAttempt{attempt: &fixtureStackInstanceAttempt{}, resource: r.Resources[0]})
			if err := stack.Delete(r.Region, r.ID); err != nil {
				t.Fatal("legacy deletion", err)
			}
			if absent {
				var n int
				if err := f.api.db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name='aws_ssm_inventory'").Scan(&n); err != nil || n != 0 {
					t.Fatal("legacy cleanup created inventory schema", err)
				}
			}
			if a.seals != 0 {
				t.Fatal("unexpected synthetic owner call")
			}
		})
	}
}

func TestSSMInventoryCFNDeleteRefusesUnknownLeaseProvenance(t *testing.T) {
	for _, phase := range []string{"missing", "malformed", "different-stack", "ambiguous-account"} {
		t.Run(phase, func(t *testing.T) {
			f, peer, stack, r, a := inventoryCFNSeed(t)
			peerBefore := cleanupACKFrame(t, peer.api.db)
			if _, err := f.api.db.Exec("CREATE TABLE inventory_orphan_backup AS SELECT * FROM aws_ssm_inventory WHERE region=? AND instance=?", r.Region, f.lease.Owner.Instance); err != nil {
				t.Fatal(err)
			}
			switch phase {
			case "missing":
				if _, err := f.api.db.Exec("DELETE FROM aws_ec2_guest_leases WHERE region=? AND instance=?", r.Region, f.lease.Owner.Instance); err != nil {
					t.Fatal(err)
				}
			case "malformed":
				if _, err := f.api.db.Exec("UPDATE aws_ec2_guest_leases SET record='{}' WHERE region=? AND instance=?", r.Region, f.lease.Owner.Instance); err != nil {
					t.Fatal(err)
				}
			case "different-stack":
				other := f.lease
				other.Owner.Deployment += "-other"
				if _, err := f.api.db.Exec("UPDATE aws_ec2_guest_leases SET record=? WHERE region=? AND instance=?", ssmEncode(other), r.Region, f.lease.Owner.Instance); err != nil {
					t.Fatal(err)
				}
			case "ambiguous-account":
				if _, err := f.api.db.Exec("INSERT INTO aws_ec2_guest_leases SELECT '111111111111',region,instance,record,lease||'-foreign' FROM aws_ec2_guest_leases WHERE account=? AND region=? AND instance=?", f.lease.Owner.Account, r.Region, f.lease.Owner.Instance); err != nil {
					t.Fatal(err)
				}
			}
			// Restore an orphaned historical row only as an explicit corruption fixture.
			// Do not claim it is still readable by an eligible managed-node API.
			if _, err := f.api.db.Exec("INSERT OR IGNORE INTO aws_ssm_inventory SELECT * FROM inventory_orphan_backup"); err != nil {
				t.Fatal(err)
			}
			original := inventoryCFNRows(t, f.api.db, r.Region, f.lease.Owner.Instance, true)
			if err := stack.Delete(r.Region, r.ID); err == nil {
				t.Fatal("unknown lease authority adopted")
			}
			if !a.retainedAtSeal || !reflect.DeepEqual(original, inventoryCFNRows(t, f.api.db, r.Region, f.lease.Owner.Instance, true)) || a.afterSeal != cleanupACKFrame(t, f.api.db) {
				t.Fatal("unknown generation was erased or changed")
			}
			if peerBefore != cleanupACKFrame(t, peer.api.db) {
				t.Fatal("peer changed")
			}
		})
	}
}
