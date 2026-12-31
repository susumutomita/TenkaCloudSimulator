package aws

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The repository's inert guest exercises the canonical runtime journals.
// A separate real child holds the QEMU UUID to test crash recovery without
// granting the simulator permission to signal an unrelated process.
func TestDeleteStackAfterVMRestart(t *testing.T) {
	for _, state := range []string{"retained", "shutdown", "before_nic", "seal_pending", "ready"} {
		t.Run(state, func(t *testing.T) {
			b, _, _, _, _, _, ctx := vmBackendFixture(t)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			stacks, err := NewStackStore(b.db)
			must(err)
			runtime, err := NewEC2InstanceRuntime(b.db, b.networkLease.store, EC2InstanceRuntimeConfig{
				Lifetime: ctx, Bundle: b.bundle, Layout: b.layout, Directory: b.directory,
				ImageIDs: []string{"ami-local-pinned"}, OnReady: func(*EC2VMProbeLaunch) error { return nil },
			})
			must(err)
			runtime.operations = b.ops
			must(stacks.ConfigureInstanceRuntime(runtime))
			raw, err := os.ReadFile("testdata/hello-world-battle-original.yaml")
			must(err)
			stack, err := compileStackWithParameters("us-east-1", "restart", string(raw), map[string]string{"NamePrefix": "tc-hello-team", "TenkaCloudAccountId": "000000000000", "ExternalId": "fixture-external-id-only"}, "CAPABILITY_NAMED_IAM", func(_ string, keys map[string]string) (map[string]string, error) {
				for key := range keys {
					keys[key] = "ami-local-pinned"
				}
				return keys, nil
			})
			must(err)
			if state == "before_nic" {
				// Interrupt admission at the first NIC reservation after acquiring the lease.
				_, err = b.db.Exec(`CREATE TABLE IF NOT EXISTS aws_ec2_vm_nic_launches(account TEXT NOT NULL,region TEXT NOT NULL,instance TEXT NOT NULL,record TEXT NOT NULL,profile_name TEXT NOT NULL,profile_id TEXT NOT NULL,PRIMARY KEY(account,region,instance));
 CREATE TRIGGER interrupt_nic BEFORE INSERT ON aws_ec2_vm_nic_launches BEGIN SELECT RAISE(ABORT,'interrupted NIC reservation'); END`)
				must(err)
				if err = stacks.Create(stack); err == nil {
					t.Fatal("expected interrupted admission")
				}
				var held, reservations int
				must(b.db.QueryRow("SELECT count(*) FROM aws_ec2_guest_leases WHERE json_extract(record,'$.State')='held'").Scan(&held))
				must(b.db.QueryRow("SELECT count(*) FROM aws_ec2_vm_nic_launches").Scan(&reservations))
				if held != 1 || reservations != 0 {
					t.Fatalf("held %d, reserved %d", held, reservations)
				}
			} else {
				must(stacks.Create(stack))
			}
			if state == "retained" {
				must(stacks.Delete(stack.Region, stack.ID))
				must(runtime.Shutdown(ctx))
				return
			}
			must(runtime.Shutdown(ctx))
			id := stack.instance().PhysicalID
			var uuid, exit string
			must(b.db.QueryRow("SELECT json_extract(prepared,'$.uuid'),state FROM aws_ec2_vm_backend_intents JOIN aws_ec2_instance_runtime USING(region,instance) WHERE instance=?", id).Scan(&uuid, &exit))
			if exit != stoppedVM+uuid {
				t.Fatal("no exit receipt", exit)
			}
			if state != "shutdown" && state != "before_nic" {
				// v0.2.0 had no MetadataHops. Neither version persisted a process wait.
				_, err = b.db.Exec("UPDATE aws_ec2_instance_runtime SET state=?,plan=json_remove(plan,'$.MetadataHops') WHERE instance=?", state, id)
				must(err)
				if state == "ready" {
					_, err = b.db.Exec("UPDATE aws_ec2_guest_attachments SET state='attached' WHERE instance=?", id)
					must(err)
				}
			}
			path := filepath.Join(b.directory, "db")
			must(b.db.Close())
			g, store := eventFixture(t, path)
			defer store.Close()
			db := store.Database()
			remove := func() (int, string) {
				w := cleanupACKQuery(g, "DeleteStack", stack.Name, "")
				return w.Code, w.Body.String()
			}
			if state != "shutdown" && state != "before_nic" {
				child := exec.CommandContext(t.Context(), "/bin/sh", "-c", "read line", "guest", "-uuid", uuid)
				input, err := child.StdinPipe()
				must(err)
				must(child.Start())
				defer input.Close()
				before := cleanupACKFrame(t, db)
				if code, body := remove(); code != 400 || !strings.Contains(body, id) || !strings.Contains(body, uuid) || !strings.Contains(body, "retry DeleteStack") || before != cleanupACKFrame(t, db) {
					t.Fatal("unsafe or opaque refusal", code, body)
				}
				_, err = input.Write([]byte("stop\n"))
				must(err)
				must(child.Wait())
			}
			if state == "ready" {
				var prepared string
				must(db.QueryRow("SELECT prepared FROM aws_ec2_vm_backend_intents").Scan(&prepared))
				_, err = db.Exec("UPDATE aws_ec2_vm_backend_intents SET prepared=NULL")
				must(err)
				before := cleanupACKFrame(t, db)
				if code, body := remove(); code != 400 || !strings.Contains(body, "missing or inconsistent") || !strings.Contains(body, id) || before != cleanupACKFrame(t, db) {
					t.Fatal(code, body)
				}
				_, err = db.Exec("UPDATE aws_ec2_vm_backend_intents SET prepared=?", prepared)
				must(err)
			}
			if state == "before_nic" {
				// An existing reservation must still match, even with an exit receipt.
				_, err = db.Exec(`DROP TRIGGER interrupt_nic;
 INSERT INTO aws_ec2_vm_nic_launches SELECT account,region,instance,'other','other','other' FROM aws_ec2_guest_leases`)
				must(err)
				before := cleanupACKFrame(t, db)
				if code, _ := remove(); code != 400 || before != cleanupACKFrame(t, db) {
					t.Fatal("accepted mismatched reservation")
				}
				_, err = db.Exec("DELETE FROM aws_ec2_vm_nic_launches WHERE instance=?", id)
				must(err)
			}
			if state == "shutdown" {
				_, err = db.Exec("CREATE TRIGGER refuse_cleanup BEFORE DELETE ON aws_ec2_guest_leases BEGIN SELECT RAISE(IGNORE); END")
				must(err)
				before := cleanupACKFrame(t, db)
				if code, body := remove(); code != 400 || !strings.Contains(body, id) || !strings.Contains(body, "retrying DeleteStack") || before != cleanupACKFrame(t, db) {
					t.Fatal("partial or unexplained cleanup", code, body)
				}
				_, err = db.Exec("DROP TRIGGER refuse_cleanup")
				must(err)
			}
			if code, body := remove(); code != 200 {
				t.Fatal(code, body)
			}
			for _, table := range append([]string{"aws_cfn_stacks", "aws_cfn_ownership", "aws_iam_roles WHERE deleted=0", "aws_iam_instance_profiles WHERE deleted=0", "aws_iam_instance_profile_roles", "aws_iam_role_managed_policies"}, stackVMTables...) {
				var n int
				must(db.QueryRow("SELECT count(*) FROM " + table).Scan(&n))
				if n != 0 {
					t.Fatal(table, n)
				}
			}
			var n int
			must(db.QueryRow("SELECT count(*) FROM aws_ec2_network_resources WHERE stack_id=?", stack.ID).Scan(&n))
			if n != 0 {
				t.Fatal("network remains")
			}
		})
	}
}
