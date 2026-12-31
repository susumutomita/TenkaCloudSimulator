package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/susumutomita/TenkaCloudSimulator/internal/workload/guestvm"
)

// Only the original owner after WaitCleanup, or a restart check after the
// one permitted exec, can write a terminal receipt for this exact launch.
const stoppedVM = "stopped:"

type stackVM struct {
	state, plan string
	prepared    guestvm.Record
}

func readStackVM(ctx context.Context, tx *sql.Tx, stack StackRecord, instance StackResource) (stackVM, error) {
	var vm stackVM
	err := tx.QueryRowContext(ctx, `SELECT state,plan FROM aws_ec2_instance_runtime WHERE region=? AND stack_id=? AND instance=?`, stack.Region, stack.ID, instance.PhysicalID).Scan(&vm.state, &vm.plan)
	if err != nil {
		return vm, err
	}
	// Older plans have no MetadataHops. Bind identity without re-planning
	// against today's AMI aliases, bundle or runtime configuration.
	var plan struct{ StackID, Region, LogicalID, InstanceID, ProfileName string }
	if json.Unmarshal([]byte(vm.plan), &plan) != nil || plan.StackID != stack.ID || plan.Region != stack.Region || plan.LogicalID != instance.LogicalID || plan.InstanceID != instance.PhysicalID || plan.ProfileName != stringValue(instance.Properties["IamInstanceProfile"]) {
		return vm, errGuestLease
	}
	id, err := compileStackInstance(stack.ID, instance.LogicalID, instance.Properties, map[string]string{})
	if err != nil || id != instance.PhysicalID {
		return vm, errGuestLease
	}
	var claimed bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM aws_cfn_ownership WHERE namespace=? AND kind=? AND physical_id=? AND stack_id=?)`, stackResourceNamespace(stack.Region, instance.Type), instance.Type, id, stack.ID).Scan(&claimed); err != nil || !claimed {
		return vm, errGuestLease
	}
	var raw, intent, leaseRaw string
	err = tx.QueryRowContext(ctx, `SELECT b.prepared,b.intent,l.record FROM aws_ec2_vm_backend_intents b JOIN aws_ec2_guest_leases l USING(account,region,instance)
 WHERE b.account='000000000000' AND b.region=? AND b.instance=?`, stack.Region, id).Scan(&raw, &intent, &leaseRaw)
	if err != nil {
		return vm, err
	}
	var lease EC2GuestLease
	if json.Unmarshal([]byte(leaseRaw), &lease) != nil || lease.Owner.Region != stack.Region || lease.Owner.Instance != id || lease.Owner.Deployment != stack.ID || lease.Owner.ProfileName != plan.ProfileName {
		return vm, errGuestLease
	}
	current, _, err := guestLeaseRead(ctx, tx, lease.Owner)
	if err != nil || current != lease || json.Unmarshal([]byte(raw), &vm.prepared) != nil || !vm.prepared.Valid() || ssmEncode(vm.prepared) != raw || ssmEncode(vm.prepared.Intent) != intent || vm.prepared.Intent.Fence != lease.Intent.Fence {
		return vm, errGuestLease
	}
	if lease.State != "held" || lease.Intent.Lease != vm.prepared.Lease {
		// Only a retained owner can settle a launch that never reached QMP.
		if lease.State == "acquire_pending" && vm.state == stoppedVM+vm.prepared.UUID {
			return vm, nil
		}
		return vm, errGuestLease
	}
	// Both the NIC reservation and attachment pin this same acquisition.
	// These rows need not exist until the respective steps of a failed launch.
	o := lease.Owner
	var nic, attachment, profile, profileID, attachedLease string
	// Admission can stop after acquisition, even before reserveVMNIC
	// creates its table. Only a failed stack with this launch's terminal
	// receipt and no attachment can retire without a reservation.
	var table bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='aws_ec2_vm_nic_launches' AND type='table')`).Scan(&table); err != nil {
		return vm, err
	}
	if table {
		err = tx.QueryRowContext(ctx, `SELECT record,profile_name,profile_id FROM aws_ec2_vm_nic_launches WHERE account=? AND region=? AND instance=?`, o.Account, o.Region, id).Scan(&nic, &profile, &profileID)
	}
	missing := !table || errors.Is(err, sql.ErrNoRows)
	if missing {
		if stack.Status != "CREATE_FAILED" || vm.state != stoppedVM+vm.prepared.UUID {
			return vm, errGuestLease
		}
	} else if err != nil || nic != raw || profile != o.ProfileName || profileID != o.ProfileID {
		return vm, errGuestLease
	}
	err = tx.QueryRowContext(ctx, `SELECT record,profile_name,profile_id,lease FROM aws_ec2_guest_attachments WHERE account=? AND region=? AND instance=?`, o.Account, o.Region, id).Scan(&attachment, &profile, &profileID, &attachedLease)
	if errors.Is(err, sql.ErrNoRows) && stack.Status != "CREATE_COMPLETE" {
		return vm, nil
	}
	if missing {
		return vm, errGuestLease
	}
	a, decodeErr := decodeEC2AttachmentRecord(attachment)
	if err != nil || decodeErr != nil || a.Issuance.Lease != lease || profile != o.ProfileName || profileID != o.ProfileID || attachedLease != lease.Intent.Lease {
		return vm, errGuestLease
	}
	return vm, nil
}

func (s *StackStore) recoverStackVM(ctx context.Context, stack StackRecord, instance StackResource) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	vm, err := readStackVM(ctx, tx, stack, instance)
	tx.Rollback()
	if err != nil {
		return errors.Join(errInstanceNotRetained, err)
	}
	switch vm.state {
	case stoppedVM + vm.prepared.UUID:
		return nil
	case "seal_pending", "ready", "launch_pending":
	default:
		return errInstanceNotRetained
	}
	// No SQLite transaction during the host check. Neither seal_pending nor
	// locally_drained proves the process wait completed.
	if err = vm.prepared.CheckExited(ctx); err != nil {
		slog.Warn("Cannot confirm VM exit", "instance", instance.PhysicalID, "uuid", vm.prepared.UUID, "error", err)
		return ssmFailure{"ValidationError", fmt.Sprintf("Instance %s and its stack were kept. Check QEMU with UUID %s on the original host, stop it if still running and retry DeleteStack with process visibility.", instance.PhysicalID, vm.prepared.UUID)}
	}
	tx, err = s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	again, err := readStackVM(ctx, tx, stack, instance)
	if err != nil || again != vm {
		return errInstanceNotRetained
	}
	if _, err = tx.ExecContext(ctx, `UPDATE aws_ec2_instance_runtime SET state=? WHERE region=? AND instance=? AND stack_id=?`, stoppedVM+vm.prepared.UUID, stack.Region, instance.PhysicalID, stack.ID); err != nil {
		return err
	}
	return tx.Commit()
}

var stackVMTables = []string{"aws_ec2_vm_nic_launches", "aws_ec2_guest_attachments", "aws_ec2_guest_leases", "aws_ec2_vm_backend_intents", "aws_ec2_instance_runtime"}

// The inventory proof needs the lease up to this point. Standalone leases
// (without a VM exit receipt) remain irreversible journals.
func retireStackVM(ctx context.Context, tx *sql.Tx, stack StackRecord, instance StackResource, proof *stackInventoryRetirement) error {
	var present bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='aws_ec2_vm_backend_intents' AND type='table')`).Scan(&present); err != nil || !present {
		return err
	}
	var prepared bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM aws_ec2_vm_backend_intents WHERE region=? AND instance=? AND prepared IS NOT NULL)`, stack.Region, instance.PhysicalID).Scan(&prepared); err != nil || !prepared {
		return err
	}
	vm, err := readStackVM(ctx, tx, stack, instance)
	if err != nil || vm.state != stoppedVM+vm.prepared.UUID {
		return errGuestLease
	}
	for _, table := range stackVMTables {
		// The very first exec can fail before the attachment coordinator
		// and NIC reservation have created their tables.
		if table == "aws_ec2_vm_nic_launches" || table == "aws_ec2_guest_attachments" {
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name=?)", table).Scan(&present); err != nil {
				return err
			}
			if !present {
				continue
			}
		}
		key, value := "account", "000000000000"
		if table == "aws_ec2_instance_runtime" {
			key, value = "stack_id", stack.ID
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE region=? AND instance=? AND "+key+"=?", stack.Region, instance.PhysicalID, value); err != nil {
			return err
		}
		proof.vmTables = append(proof.vmTables, table)
	}
	return nil
}
