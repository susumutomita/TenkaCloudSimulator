//go:build linux || darwin

package aws

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/susumutomita/TenkaCloudSimulator/internal/workload/guestsession"
)

// shellReadyPath is where the start script of the machine reports its end.
const shellReadyPath = "/_simulator/cloudshell"

// shellMachinePrefix begins the ID of a machine. No instance of Amazon EC2 has such an ID.
const shellMachinePrefix = "cloudshell-"

// cloudShellSetup is the start script. It needs only what every bundle has.
//
//go:embed cloudshell_setup.sh
var cloudShellSetup string

var errCloudShellSetup = errors.New("the machine of CloudShell did not finish its start script")

// shellMachine is what a machine of AWS CloudShell has instead of a stack: the
// credentials of the participant, and a start script that reports its end.
type shellMachine struct {
	role  MetadataRole
	once  sync.Once
	ready chan struct{}
}

// serve answers a request of the machine that has a valid metadata token.
func (m *shellMachine) serve(w http.ResponseWriter, r *http.Request) {
	if m == nil || r.Method != http.MethodPut {
		http.NotFound(w, r)
		return
	}
	m.once.Do(func() { close(m.ready) })
	w.WriteHeader(http.StatusNoContent)
}

// wait returns when the start script is done. machine ends with the metadata
// service, which nothing can report to any more.
func (m *shellMachine) wait(ctx, machine context.Context) error {
	if m == nil {
		return nil
	}
	select {
	case <-m.ready:
		return nil
	case <-machine.Done():
		return errors.Join(errCloudShellSetup, machine.Err())
	case <-ctx.Done():
		return errors.Join(errCloudShellSetup, ctx.Err())
	}
}

// LaunchShell starts a machine that belongs to no stack and no VPC. No operation of
// Amazon EC2 or Systems Manager shows or reaches it. The machine that comes with an
// error is still to be stopped.
func (r *EC2InstanceRuntime) LaunchShell(ctx context.Context, region string, role MetadataRole) (CloudShellMachine, error) {
	if r == nil || ctx == nil || role == nil || r.config.SessionImageSHA256 == "" {
		return nil, errGuestLease
	}
	sessions, err := NewCanonicalSSMSessionBackend(r)
	if err != nil {
		return nil, err
	}
	var random [16]byte
	_, _ = rand.Read(random[:])
	id := shellMachinePrefix + hex.EncodeToString(random[:])
	plan := &EC2InstancePlan{runtime: r, shell: &shellMachine{role: role, ready: make(chan struct{})},
		StackID: id, InstanceID: id, Region: region, LogicalID: "CloudShell", ImageID: r.config.ImageIDs[0], InstanceType: "t3.micro",
		UserData: []byte(strings.ReplaceAll(cloudShellSetup, "@REGION@", region)), MetadataHops: 1}
	canonical, err := json.Marshal(plan)
	if err != nil {
		return nil, err
	}
	plan.canonical = string(canonical)
	machine := &cloudShellGuest{runtime: r, sessions: sessions, target: SSMSessionTarget{Region: region, StackID: id, InstanceID: id}}
	_, err = r.Launch(ctx, plan)
	return machine, err
}

// cloudShellGuest is the machine of one environment.
type cloudShellGuest struct {
	runtime  *EC2InstanceRuntime
	sessions *CanonicalSSMSessionBackend
	target   SSMSessionTarget
}

func (g *cloudShellGuest) Open(ctx context.Context, rows, cols uint16) (*guestsession.Driver, error) {
	driver, err := g.sessions.OpenSessionChannel(ctx, g.target)
	if err != nil {
		return nil, err
	}
	var id guestsession.ID
	_, _ = rand.Read(id[:])
	opening, cancel := context.WithTimeout(ctx, cloudShellOpenTime)
	defer cancel()
	if err = driver.Open(opening, id, rows, cols); err != nil {
		driver.Revoke()
		return nil, err
	}
	return driver, nil
}

func (g *cloudShellGuest) Ended() <-chan struct{} {
	g.runtime.mu.Lock()
	defer g.runtime.mu.Unlock()
	if entry := g.runtime.retained[g.target.InstanceID]; entry != nil && entry.receipt != nil {
		entry.receipt.mu.Lock()
		defer entry.receipt.mu.Unlock()
		if entry.receipt.resource != nil {
			return entry.receipt.resource.closed
		}
	}
	ended := make(chan struct{})
	close(ended)
	return ended
}

// waitShellEnd returns nil when no connection of the machine and no process that the
// launch has taken over is left. For the machine of a stack, WaitCleanup also needs the
// records of each step. A start that is cancelled may lack some, and this machine is
// stopped at any moment, so it does not depend on them: its records are deleted.
func (r *EC2VMProbeLaunch) waitShellEnd(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-r.done:
	}
	_ = r.Close()
	r.mu.Lock()
	resource, attachment := r.resource, r.attachment
	r.mu.Unlock()
	if attachment != nil {
		e := attachment.entry
		e.mu.Lock()
		owner, network := e.owner, e.attachment
		e.mu.Unlock()
		var err error
		if network != nil {
			err = network.CloseContext(ctx)
		} else if owner != nil {
			owner.Revoke()
			err = owner.Wait(ctx)
		}
		if err != nil {
			return err
		}
	}
	if resource == nil {
		return nil // The process, if there is one, is still with the backend.
	}
	return resource.launch.WaitCleanup(ctx)
}

func (g *cloudShellGuest) Stop(ctx context.Context) error {
	id := g.target.InstanceID
	if !g.runtime.reserved(id) {
		return nil // Its launch did not get as far as a file or a process.
	}
	if err := g.runtime.WaitCleanup(ctx, g.target.Region, id, id); err != nil {
		return fmt.Errorf("the machine of CloudShell still runs: %w", err)
	}
	g.runtime.mu.Lock()
	entry := g.runtime.retained[id]
	backend := entry.backend
	g.runtime.mu.Unlock()
	if backend != nil && backend.Prepared() != nil {
		if err := backend.Prepared().Discard(); err != nil {
			return err
		}
	}
	if err := g.sessions.forget(ctx, entry); err != nil {
		return err
	}
	return g.runtime.forgetShells(ctx, id)
}

// shellMachineTables have a row for every machine that has ever started, up to a limit.
var shellMachineTables = []string{"aws_ec2_vm_nic_launches", "aws_ec2_guest_attachments", "aws_ec2_guest_leases", "aws_ec2_vm_backend_intents", "aws_ec2_instance_runtime"}

// forgetShells removes the records of the machine, and those of machines that an
// earlier process of the simulator could not remove. Nothing refers to them.
func (r *EC2InstanceRuntime) forgetShells(ctx context.Context, id string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, table := range shellMachineTables {
		var there int
		if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&there); err != nil {
			return err
		}
		if there == 0 {
			continue // The launch did not get as far.
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE instance GLOB ?`, shellMachinePrefix+"*"); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.retained, id)
	return nil
}

var _ CloudShellMachines = (*EC2InstanceRuntime)(nil)
