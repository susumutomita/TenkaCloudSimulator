package aws

import (
	"context"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/workload/guestsession"
	"github.com/susumutomita/TenkaCloudSimulator/internal/workload/guestvm"
)

type fixedRole struct{}

// lateProcess ends some time after its Close.
type lateProcess struct {
	vmNICProcess
	exited chan struct{}
}

func (p lateProcess) WaitCleanup(ctx context.Context) error {
	select {
	case <-p.exited:
		return p.vmNICProcess.WaitCleanup(ctx)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (fixedRole) answer(context.Context, string) (string, error) { return "player", nil }

// cloudShellRuntime has inert files, and no process runs. It names a machine once its
// start script is done.
func cloudShellRuntime(t *testing.T) (*EC2InstanceRuntime, *EC2VMBackend, chan string, context.Context) {
	t.Helper()
	b, _, _, _, _, _, ctx := vmBackendFixture(t)
	image, err := b.bundle.Info(b.layout.BaseDisk)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := NewEC2InstanceRuntime(b.db, b.networkLease.store, EC2InstanceRuntimeConfig{Lifetime: ctx, Bundle: b.bundle, Layout: b.layout, Directory: b.directory,
		ImageIDs: []string{"ami-pinned"}, SessionImageSHA256: image.SHA256, OnReady: func(*EC2VMProbeLaunch) error { t.Error("announced as an instance"); return nil }})
	if err != nil {
		t.Fatal(err)
	}
	runtime.operations = b.ops
	launched := make(chan string, 1)
	runtime.operations.launch = func(ctx context.Context, p *guestvm.Prepared, mac [6]byte) (vmNICProcess, error) {
		runtime.mu.Lock()
		defer runtime.mu.Unlock()
		for id, entry := range runtime.retained {
			launched <- id
			time.AfterFunc(20*time.Millisecond, func() { close(entry.plan.shell.ready) }) // Its start script is done.
		}
		return b.ops.launch(ctx, p, mac)
	}
	return runtime, b, launched, ctx
}

// shellRemains counts the records and lists the directories of machines.
func shellRemains(t *testing.T, b *EC2VMBackend) (rows int, directories []string) {
	t.Helper()
	for _, table := range shellMachineTables {
		var count int
		if err := b.db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&count); err != nil && !strings.Contains(err.Error(), "no such table") {
			t.Fatal(table, err)
		}
		rows += count
	}
	directories, _ = filepath.Glob(filepath.Join(b.directory, "guest-*", "prepared.json"))
	return rows, directories
}

func TestCloudShellMachineIsNoInstanceAndLeavesNothing(t *testing.T) {
	runtime, b, launched, ctx := cloudShellRuntime(t)
	launch, exited := runtime.operations.launch, make(chan struct{})
	runtime.operations.launch = func(ctx context.Context, p *guestvm.Prepared, mac [6]byte) (vmNICProcess, error) {
		process, err := launch(ctx, p, mac)
		return lateProcess{process, exited}, err
	}
	machine, err := runtime.LaunchShell(ctx, "us-east-1", fixedRole{})
	if err != nil {
		t.Fatal(err)
	}
	id := <-launched
	if rows, directories := shellRemains(t, b); rows != len(shellMachineTables) || len(directories) != 1 {
		t.Fatal("the machine did not start as one", rows, directories)
	}
	sessions, err := NewCanonicalSSMSessionBackend(runtime)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = sessions.ResolveSessionTarget(ctx, "us-east-1", id); err == nil {
		t.Fatal("Session Manager reaches the machine")
	}
	if _, _, err = (&CanonicalSSMCommandBackend{runtime: runtime}).target(ctx, "us-east-1", id); err == nil {
		t.Fatal("Run Command reaches the machine")
	}
	select {
	case <-machine.Ended():
		t.Fatal("ended before its stop")
	default:
	}
	sessions.dial = func(context.Context, string, string) (net.Conn, error) {
		host, guest := net.Pipe()
		uuid := runtime.retained[id].backend.Prepared().Record().UUID
		go func() {
			defer guest.Close()
			codec := guestsession.NewCodec(guest)
			_ = codec.Write(guestsession.Frame{Kind: guestsession.Hello, Payload: []byte(uuid)})
			if start, err := codec.Read(); err == nil {
				_ = codec.Write(guestsession.Frame{Kind: guestsession.Ready, Session: start.Session})
				_, _ = codec.Read()
			}
		}()
		return host, nil
	}
	if _, err = machine.Open(ctx, 24, 80); err != nil || len(sessions.attempts) != 1 {
		t.Fatal("no terminal", err)
	}
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err = machine.Stop(short); err == nil {
		t.Fatal("stopped while its process lives")
	}
	if rows, directories := shellRemains(t, b); rows != len(shellMachineTables) || len(directories) != 1 {
		t.Fatal("removed while its process lives", rows, directories)
	}
	close(exited)
	for range 2 { // A stop can be repeated.
		if err = machine.Stop(ctx); err != nil {
			t.Fatal(err)
		}
	}
	<-machine.Ended()
	if rows, directories := shellRemains(t, b); rows != 0 || len(directories) != 0 || runtime.reserved(id) {
		t.Fatal("the machine left something", rows, directories)
	}
	if len(sessions.attempts) != 0 || len(sessions.history) != 0 {
		t.Fatal("the machine still takes a place for terminals")
	}
}

// A start is cancelled at any moment, also in the middle of one of its records.
func TestCloudShellMachineLeavesNothingAfterAnInterruptedStart(t *testing.T) {
	for name, step := range map[string]string{
		"files":      `UPDATE OF prepared ON aws_ec2_vm_backend_intents`,
		"network":    `INSERT ON aws_ec2_guest_attachments`,
		"connection": `UPDATE OF state ON aws_ec2_guest_attachments`,
	} {
		t.Run(name, func(t *testing.T) {
			runtime, b, _, ctx := cloudShellRuntime(t)
			if _, err := b.db.Exec(`CREATE TRIGGER interrupted BEFORE ` + step + ` WHEN NEW.instance GLOB 'cloudshell-*' BEGIN SELECT RAISE(ABORT,'interrupted'); END`); err != nil {
				t.Fatal(err)
			}
			machine, err := runtime.LaunchShell(ctx, "us-east-1", fixedRole{})
			if err == nil || machine == nil {
				t.Fatal("the start was not interrupted", err)
			}
			if err = machine.Stop(ctx); err != nil {
				t.Fatal(err)
			}
			if rows, directories := shellRemains(t, b); rows != 0 || len(directories) != 0 {
				t.Fatal("the machine left something", rows, directories)
			}
		})
	}
}

// The machine is closed after its process began and before the launch takes it over.
func TestCloudShellMachineStopWaitsForAProcessThatNoLaunchTookOver(t *testing.T) {
	runtime, b, _, ctx := cloudShellRuntime(t)
	launch, exited := runtime.operations.launch, make(chan struct{})
	runtime.operations.launch = func(ctx context.Context, p *guestvm.Prepared, mac [6]byte) (vmNICProcess, error) {
		process, err := launch(ctx, p, mac)
		return lateProcess{process, exited}, err
	}
	runtime.operations.control = func(ctx context.Context, p *guestvm.Prepared) (vmNICControl, error) {
		runtime.mu.Lock()
		defer runtime.mu.Unlock()
		for _, entry := range runtime.retained {
			entry.backend.SealNIC()
		}
		return b.ops.control(ctx, p)
	}
	machine, err := runtime.LaunchShell(ctx, "us-east-1", fixedRole{})
	if err == nil || machine == nil {
		t.Fatal("the start was not interrupted", err)
	}
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err = machine.Stop(short); err == nil {
		t.Fatal("stopped while its process lives")
	}
	close(exited)
	if err = machine.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if rows, directories := shellRemains(t, b); rows != 0 || len(directories) != 0 {
		t.Fatal("the machine left something", rows, directories)
	}
}
