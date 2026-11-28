package aws

import (
	"errors"
	"testing"

	"github.com/ncruces/go-sqlite3"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestSSMInventoryRetirementReadFailures(t *testing.T) {
	for _, tc := range []struct {
		name, table, column string
		occurrence          int
		afterDelete         bool
	}{
		{"captured lease", "aws_ec2_guest_leases", "record", 1, false},
		{"managed owner lease", "aws_ec2_guest_leases", "record", 2, false},
		{"confirmed lease", "aws_ec2_guest_leases", "record", 3, false},
		{"managed stack document", "aws_cfn_stacks", "document", 1, false},
		{"managed resource claim", "aws_cfn_ownership", "physical_id", 1, false},
		{"retired inventory table", "sqlite_master", "name", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, peer, stack, rec, attempt := inventoryCFNSeed(t)
			others := inventoryCFNRows(t, f.api.db, rec.Region, f.lease.Owner.Instance, false)
			peerBefore := cleanupACKFrame(t, peer.api.db)
			reached, staged, fired := false, false, false
			readCount := 0
			attempt.beforeTransaction = func() {
				inventoryFaultRaw(t, f.api.db, func(c *sqlite3.Conn) error {
					c.UpdateHook(func(op sqlite3.AuthorizerActionCode, _, table string, _ int64) {
						if op == sqlite3.AUTH_DELETE && table == "aws_ssm_inventory" {
							staged = true
						}
					})
					return c.SetAuthorizer(func(op sqlite3.AuthorizerActionCode, table, col, _, _ string) sqlite3.AuthorizerReturnCode {
						if op != sqlite3.AUTH_READ {
							return sqlite3.AUTH_OK
						}
						if table == "aws_ssm_inventory" && col == "fence" {
							reached = true
						}
						if reached && staged == tc.afterDelete && table == tc.table && col == tc.column {
							readCount++
							if readCount == tc.occurrence {
								fired = true
								return sqlite3.AUTH_DENY
							}
						}
						return sqlite3.AUTH_OK
					})
				})
			}
			err := stack.Delete(rec.Region, rec.ID)
			inventoryFaultRaw(t, f.api.db, func(c *sqlite3.Conn) error { c.UpdateHook(nil); return c.SetAuthorizer(nil) })
			if err == nil || !fired || staged != tc.afterDelete || !attempt.retainedAtSeal {
				t.Fatalf("retirement refusal missing at requested read: fired=%v staged=%v reads=%d error=%v", fired, staged, readCount, err)
			}
			reopened, err := core.New(f.path)
			if err != nil {
				t.Fatal(err)
			}
			durable := cleanupACKFrame(t, reopened.Database())
			if err := reopened.Close(); err != nil {
				t.Fatal(err)
			}
			if durable != attempt.afterSeal || cleanupACKFrame(t, f.api.db) != durable || cleanupACKFrame(t, peer.api.db) != peerBefore {
				t.Fatal("failed retirement changed an owner, sibling or peer")
			}
			attempt.beforeTransaction = nil
			if err := stack.Delete(rec.Region, rec.ID); err != nil {
				t.Fatal("healthy retry failed", err)
			}
			inventoryCFNAssertRetired(t, f, peer, peerBefore, others)
		})
	}
}

// Exercise the final verifier at its transaction boundary. The regular stack
// deletion path cannot issue DDL from a SQLite trigger.
func TestSSMInventoryRetirementTableMustSurvivePostcheck(t *testing.T) {
	f, peer, stack, rec, _ := inventoryCFNSeed(t)
	ctx := t.Context()
	ownerBefore, peerBefore := cleanupACKFrame(t, f.api.db), cleanupACKFrame(t, peer.api.db)
	others := inventoryCFNRows(t, f.api.db, rec.Region, f.lease.Owner.Instance, false)
	tx, err := f.api.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	proof, err := retireStackInventory(ctx, tx, rec, rec.Resources[0])
	if err != nil || !proof.tablePresent || !proof.checkLease {
		t.Fatal("did not stage a real retirement", err)
	}
	if _, err = tx.ExecContext(ctx, "DROP TABLE aws_ssm_inventory"); err != nil {
		t.Fatal(err)
	}
	if err = checkStackInventoryRetired(ctx, tx, proof); !errors.Is(err, errInventoryStorage) {
		t.Fatal("missing table accepted as a completed retirement", err)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if cleanupACKFrame(t, f.api.db) != ownerBefore || cleanupACKFrame(t, peer.api.db) != peerBefore {
		t.Fatal("table loss escaped rollback")
	}
	if err = stack.Delete(rec.Region, rec.ID); err != nil {
		t.Fatal(err)
	}
	inventoryCFNAssertRetired(t, f, peer, peerBefore, others)
}
