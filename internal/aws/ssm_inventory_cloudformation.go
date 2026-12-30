package aws

import (
	"context"
	"database/sql"
	"encoding/json"
)

// A retained physical owner may be sealed even when final stack deletion fails.
// Inventory is retired only in the successful owner-checked deletion transaction;
// a VM lease is retired only with the verified launch it belongs to.
type stackInventoryRetirement struct {
	region, instance string
	tablePresent     bool
	lease            EC2GuestLease
	leaseRaw         string
	checkLease       bool
	vmTables         []string
}

func stackInventoryTable(ctx context.Context, tx *sql.Tx) (bool, error) {
	var exists int
	err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='aws_ssm_inventory')").Scan(&exists)
	return exists == 1, err
}
func retireStackInventory(ctx context.Context, tx *sql.Tx, record StackRecord, resource StackResource) (stackInventoryRetirement, error) {
	proof := stackInventoryRetirement{region: record.Region, instance: resource.PhysicalID}
	exists, err := stackInventoryTable(ctx, tx)
	if err != nil || !exists {
		return proof, err
	}
	proof.tablePresent = true
	var count int
	var first, last string
	if err = tx.QueryRowContext(ctx, "SELECT count(*),coalesce(min(fence),''),coalesce(max(fence),'') FROM aws_ssm_inventory WHERE region=? AND instance=?", proof.region, proof.instance).Scan(&count, &first, &last); err != nil {
		return proof, err
	}
	if count == 0 {
		return proof, nil
	}
	// A row from an unknown/replaced lifetime is not this stack's cleanup data.
	var leaseCount int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM aws_ec2_guest_leases WHERE region=? AND instance=?", proof.region, proof.instance).Scan(&leaseCount); err != nil {
		return proof, err
	}
	if leaseCount != 1 {
		return proof, errInventoryStorage
	}
	var raw string
	if err = tx.QueryRowContext(ctx, "SELECT record FROM aws_ec2_guest_leases WHERE account='000000000000' AND region=? AND instance=?", proof.region, proof.instance).Scan(&raw); err != nil {
		return proof, err
	}
	var lease EC2GuestLease
	if json.Unmarshal([]byte(raw), &lease) != nil || !validGuestRecord(lease) || lease.State != "held" || lease.Owner.Account != "000000000000" || lease.Owner.Region != record.Region || lease.Owner.Instance != resource.PhysicalID || lease.Owner.Deployment != record.ID {
		return proof, errInventoryStorage
	}
	// This reuses the canonical record/profile/physical-ID/CFN-claim checks but
	// intentionally does not require 'ready' after positive physical containment.
	status := "CREATE_COMPLETE"
	if hasStackCustom(record) {
		status = record.Status // A driver saves the removal before it removes anything.
	}
	if _, err = stackInstanceTags(ctx, tx, lease, status); err != nil {
		return proof, err
	}
	current, canonical, err := guestLeaseRead(ctx, tx, lease.Owner)
	if err != nil {
		return proof, err
	}
	if current != lease || canonical != raw || first != lease.Intent.Fence || last != first {
		return proof, errInventoryStorage
	}
	proof.lease, proof.leaseRaw, proof.checkLease = lease, raw, true
	removed, err := tx.ExecContext(ctx, "DELETE FROM aws_ssm_inventory WHERE region=? AND instance=? AND fence=?", proof.region, proof.instance, lease.Intent.Fence)
	if err != nil {
		return proof, err
	}
	n, err := removed.RowsAffected()
	if err != nil {
		return proof, err
	}
	if n != int64(count) {
		return proof, errInventoryStorage
	}
	return proof, checkStackInventoryRetired(ctx, tx, proof)
}

// Only commit may follow the final call: completion/history/pruning triggers
// must not resurrect inventory or exchange the captured physical lifetime.
func checkStackInventoryRetired(ctx context.Context, tx *sql.Tx, proof stackInventoryRetirement) error {
	exists, err := stackInventoryTable(ctx, tx)
	if err != nil {
		return err
	}
	if proof.tablePresent && !exists {
		return errInventoryStorage
	}
	if exists {
		var remaining int
		if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM aws_ssm_inventory WHERE region=? AND instance=?", proof.region, proof.instance).Scan(&remaining); err != nil {
			return err
		}
		if remaining != 0 {
			return errInventoryStorage
		}
	}
	if len(proof.vmTables) > 0 {
		for _, table := range proof.vmTables {
			var left bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM "+table+" WHERE region=? AND instance=?)", proof.region, proof.instance).Scan(&left); err != nil || left {
				return errGuestLease
			}
		}
	} else if proof.checkLease {
		current, raw, err := guestLeaseRead(ctx, tx, proof.lease.Owner)
		if err != nil {
			return err
		}
		if current != proof.lease || raw != proof.leaseRaw {
			return errInventoryStorage
		}
	}
	return nil
}
