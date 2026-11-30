package aws

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	sqlitedriver "github.com/ncruces/go-sqlite3/driver"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// These are real SQLite persistence-component tests. The held/ready fixture is
// not a VM or a claim that a physical managed-node runtime was exercised.
type inventoryFaultFixture struct {
	path  string
	store *core.Store
	api   *SSMCommandAPI
	lease EC2GuestLease
}

func inventoryFaultSeed(t *testing.T, name string) *inventoryFaultFixture {
	t.Helper()
	f := &inventoryFaultFixture{path: filepath.Join(t.TempDir(), name+".db")}
	var err error
	f.store, err = core.New(f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if f.store != nil {
			_ = f.store.Close()
		}
	})
	db := f.store.Database()
	leases := faultLeaseStore(t, db)
	iam, err := NewIAMRoleStore(db)
	if err != nil {
		t.Fatal(err)
	}
	profile := profileCreate(t, iam, "InventoryProfile")
	if _, err = NewStackStore(db); err != nil {
		t.Fatal(err)
	}
	owner := leaseOwner()
	owner.ProfileName = profile.InstanceProfileName
	owner.ProfileID = profile.InstanceProfileID
	props := map[string]any{"ImageId": "ami-local", "InstanceType": "t3.micro", "IamInstanceProfile": owner.ProfileName, "SubnetId": "subnet-local", "SecurityGroupIds": []any{"sg-local"}, "UserData": "dHJ1ZQ=="}
	owner.Instance, err = compileStackInstance(owner.Deployment, "VM", props, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	f.lease, err = leases.Acquire(t.Context(), owner)
	if err == nil {
		f.lease, err = leases.Reconcile(t.Context(), f.lease)
	}
	if err != nil {
		t.Fatal(err)
	}
	record := StackRecord{Name: "inventory", ID: owner.Deployment, Region: owner.Region, Status: "CREATE_COMPLETE", Resources: []StackResource{{LogicalID: "VM", Type: "AWS::EC2::Instance", PhysicalID: owner.Instance, Properties: props}}}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO aws_cfn_stacks(region,name,id,document) VALUES(?,?,?,?)`, []any{owner.Region, record.Name, record.ID, ssmEncode(record)}},
		{`INSERT INTO aws_cfn_ownership VALUES(?,?,?,?)`, []any{stackResourceNamespace(owner.Region, "AWS::EC2::Instance"), "AWS::EC2::Instance", owner.Instance, owner.Deployment}},
		{`CREATE TABLE aws_ec2_instance_runtime(region TEXT NOT NULL,stack_id TEXT NOT NULL,instance TEXT NOT NULL,plan TEXT NOT NULL,state TEXT NOT NULL,PRIMARY KEY(region,instance),UNIQUE(region,stack_id))`, nil},
		{`INSERT INTO aws_ec2_instance_runtime VALUES(?,?,?,'{}','ready')`, []any{owner.Region, owner.Deployment, owner.Instance}},
	} {
		if _, err = db.Exec(q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	f.api = &SSMCommandAPI{db: db}
	f.put(t, "Custom:Preserved", name+"-sibling")
	return f
}
func (f *inventoryFaultFixture) put(t *testing.T, name, value string) {
	t.Helper()
	_, err := f.api.inventory(t.Context(), inventoryNode{f.lease, "{}"}, "role-one", inventoryFaultWrite(name, value))
	if err != nil {
		t.Fatal(err)
	}
}
func inventoryFaultWrite(name, value string) inventoryRequest {
	return inventoryRequest{InstanceID: "", TypeName: name, Item: &inventoryItem{TypeName: name, SchemaVersion: "1.0", CaptureTime: "2026-11-28T01:02:03Z", Content: []map[string]string{{"Name": value, "Version": "1"}}}}
}
func (f *inventoryFaultFixture) reopen(t *testing.T) {
	t.Helper()
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	f.store = nil
	s, err := core.New(f.path)
	if err != nil {
		t.Fatal(err)
	}
	f.store = s
	f.api = &SSMCommandAPI{db: s.Database()}
}
func inventoryFaultFrame(t *testing.T, db *sql.DB) []string {
	t.Helper()
	var out []string
	for _, q := range []string{
		`SELECT json_array(region,instance,type,fence,nonce,attributes,content) FROM aws_ssm_inventory ORDER BY region,instance,type`,
		`SELECT json_array(account,region,instance,record,lease) FROM aws_ec2_guest_leases ORDER BY account,region,instance`,
		`SELECT json_array(region,stack_id,instance,plan,state) FROM aws_ec2_instance_runtime ORDER BY region,instance`,
		`SELECT json_array(region,name,id,document) FROM aws_cfn_stacks ORDER BY region,name`,
		`SELECT json_array(namespace,kind,physical_id,stack_id) FROM aws_cfn_ownership ORDER BY namespace,kind,physical_id`,
	} {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var s string
			if err = rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, q+":"+s)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}
func inventoryFaultRaw(t *testing.T, db *sql.DB, fn func(*sqlite3.Conn) error) {
	t.Helper()
	c, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	err = c.Raw(func(raw any) error { return fn(raw.(sqlitedriver.Conn).Raw()) })
	c.Close()
	if err != nil {
		t.Fatal(err)
	}
}
func TestSSMInventoryStorageStagedInterruption(t *testing.T) {
	for _, op := range []string{"create", "replace", "clear"} {
		for _, deadline := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/deadline-%t", op, deadline), func(t *testing.T) {
				own, peer := inventoryFaultSeed(t, "owner"), inventoryFaultSeed(t, "peer")
				peer.put(t, "Custom:Target", "peer-data")
				in := inventoryFaultWrite("Custom:Target", "new-data")
				event := sqlite3.AUTH_INSERT
				if op != "create" {
					own.put(t, "Custom:Target", "prior-data")
					event = sqlite3.AUTH_UPDATE
				}
				if op == "clear" {
					in.Item.Content = []map[string]string{}
					event = sqlite3.AUTH_DELETE
				}
				before, other := inventoryFaultFrame(t, own.api.db), inventoryFaultFrame(t, peer.api.db)
				ctx, cancel := context.WithCancel(t.Context())
				if deadline {
					cancel()
					ctx, cancel = context.WithTimeout(t.Context(), time.Second)
				}
				defer cancel()
				fired := false
				inventoryFaultRaw(t, own.api.db, func(c *sqlite3.Conn) error {
					c.UpdateHook(func(code sqlite3.AuthorizerActionCode, _, table string, _ int64) {
						if !fired && table == "aws_ssm_inventory" && code == event {
							fired = true
							if deadline {
								<-ctx.Done()
							} else {
								cancel()
							}
						}
					})
					return nil
				})
				out, err := own.api.inventory(ctx, inventoryNode{own.lease, "{}"}, "role-one", in)
				inventoryFaultRaw(t, own.api.db, func(c *sqlite3.Conn) error { c.UpdateHook(nil); return nil })
				cause := error(context.Canceled)
				if deadline {
					cause = context.DeadlineExceeded
				}
				if !fired || err == nil || out != nil || !errors.Is(ctx.Err(), cause) {
					t.Fatal("physical staged interruption not witnessed", fired, out, err, ctx.Err())
				}
				if !reflect.DeepEqual(before, inventoryFaultFrame(t, own.api.db)) || !reflect.DeepEqual(other, inventoryFaultFrame(t, peer.api.db)) {
					t.Fatal("interrupted write changed owner/peer frame")
				}
				own.reopen(t)
				if !reflect.DeepEqual(before, inventoryFaultFrame(t, own.api.db)) {
					t.Fatal("rollback did not survive real SQLite reopen")
				}
				if _, err = own.api.inventory(t.Context(), inventoryNode{own.lease, "{}"}, "role-one", in); err != nil {
					t.Fatal("healthy retry", err)
				}
				if !reflect.DeepEqual(other, inventoryFaultFrame(t, peer.api.db)) {
					t.Fatal("retry changed peer")
				}
			})
		}
	}
}
func TestSSMInventoryStorageIgnoredAndRewrittenWrites(t *testing.T) {
	for _, mode := range []string{"ignore-create", "ignore-replace", "ignore-clear", "rewrite-create", "rewrite-replace", "restore-clear"} {
		t.Run(mode, func(t *testing.T) {
			own, peer := inventoryFaultSeed(t, "owner"), inventoryFaultSeed(t, "peer")
			in := inventoryFaultWrite("Custom:Target", "new")
			if strings.Contains(mode, "replace") || strings.Contains(mode, "clear") {
				own.put(t, "Custom:Target", "old")
			}
			if strings.Contains(mode, "clear") {
				in.Item.Content = []map[string]string{}
			}
			before, other := inventoryFaultFrame(t, own.api.db), inventoryFaultFrame(t, peer.api.db)
			var trigger string
			switch mode {
			case "ignore-create":
				trigger = `BEFORE INSERT ON aws_ssm_inventory BEGIN SELECT RAISE(IGNORE); END`
			case "ignore-replace":
				trigger = `BEFORE UPDATE ON aws_ssm_inventory BEGIN SELECT RAISE(IGNORE); END`
			case "ignore-clear":
				trigger = `BEFORE DELETE ON aws_ssm_inventory BEGIN SELECT RAISE(IGNORE); END`
			case "rewrite-create":
				trigger = `AFTER INSERT ON aws_ssm_inventory BEGIN UPDATE aws_ssm_inventory SET content='{}' WHERE region=NEW.region AND instance=NEW.instance AND type=NEW.type; END`
			case "rewrite-replace":
				trigger = `AFTER UPDATE ON aws_ssm_inventory BEGIN UPDATE aws_ssm_inventory SET content='{}' WHERE region=NEW.region AND instance=NEW.instance AND type=NEW.type; END`
			case "restore-clear":
				trigger = `AFTER DELETE ON aws_ssm_inventory BEGIN INSERT INTO aws_ssm_inventory VALUES(OLD.region,OLD.instance,OLD.type,OLD.fence,OLD.nonce,OLD.attributes,OLD.content); END`
			}
			if _, err := own.api.db.Exec("CREATE TRIGGER inventory_fault " + trigger); err != nil {
				t.Fatal(err)
			}
			out, err := own.api.inventory(t.Context(), inventoryNode{own.lease, "{}"}, "role-one", in)
			if err == nil || out != nil {
				t.Fatal("unacknowledged physical write returned success", out, err)
			}
			if !reflect.DeepEqual(before, inventoryFaultFrame(t, own.api.db)) || !reflect.DeepEqual(other, inventoryFaultFrame(t, peer.api.db)) {
				t.Fatal("ignored/rewritten write partially committed")
			}
			if _, err = own.api.db.Exec("DROP TRIGGER inventory_fault"); err != nil {
				t.Fatal(err)
			}
			own.reopen(t)
			if _, err = own.api.inventory(t.Context(), inventoryNode{own.lease, "{}"}, "role-one", in); err != nil {
				t.Fatal("healthy retry", err)
			}
		})
	}
}
func TestSSMInventoryStorageFaultsAndReadback(t *testing.T) {
	for _, mode := range []string{"lease-read", "runtime-read", "inventory-read", "insert", "update", "delete", "readback", "commit"} {
		t.Run(mode, func(t *testing.T) {
			own, peer := inventoryFaultSeed(t, "owner"), inventoryFaultSeed(t, "peer")
			in := inventoryFaultWrite("Custom:Target", "new")
			if mode == "update" || mode == "delete" {
				own.put(t, "Custom:Target", "old")
			}
			if mode == "delete" {
				in.Item.Content = []map[string]string{}
			}
			before, other := inventoryFaultFrame(t, own.api.db), inventoryFaultFrame(t, peer.api.db)
			fired, staged := false, false
			inventoryFaultRaw(t, own.api.db, func(c *sqlite3.Conn) error {
				c.UpdateHook(func(_ sqlite3.AuthorizerActionCode, _, table string, _ int64) {
					if table == "aws_ssm_inventory" {
						staged = true
					}
				})
				if mode == "commit" {
					c.CommitHook(func() bool { fired = true; return false })
					return nil
				}
				return c.SetAuthorizer(func(a sqlite3.AuthorizerActionCode, table, _, _, _ string) sqlite3.AuthorizerReturnCode {
					match := mode == "lease-read" && a == sqlite3.AUTH_READ && table == "aws_ec2_guest_leases" || mode == "runtime-read" && a == sqlite3.AUTH_READ && table == "aws_ec2_instance_runtime" || mode == "inventory-read" && a == sqlite3.AUTH_READ && table == "aws_ssm_inventory" || mode == "insert" && a == sqlite3.AUTH_INSERT && table == "aws_ssm_inventory" || mode == "update" && a == sqlite3.AUTH_UPDATE && table == "aws_ssm_inventory" || mode == "delete" && a == sqlite3.AUTH_DELETE && table == "aws_ssm_inventory" || mode == "readback" && staged && a == sqlite3.AUTH_READ && table == "aws_ssm_inventory"
					if match {
						fired = true
						return sqlite3.AUTH_DENY
					}
					return sqlite3.AUTH_OK
				})
			})
			out, err := own.api.inventory(t.Context(), inventoryNode{own.lease, "{}"}, "role-one", in)
			inventoryFaultRaw(t, own.api.db, func(c *sqlite3.Conn) error { c.UpdateHook(nil); c.CommitHook(nil); return c.SetAuthorizer(nil) })
			if !fired || err == nil || out != nil {
				t.Fatal("actual SQLite fault not refused", mode, fired, staged, out, err)
			}
			if !reflect.DeepEqual(before, inventoryFaultFrame(t, own.api.db)) || !reflect.DeepEqual(other, inventoryFaultFrame(t, peer.api.db)) {
				t.Fatal("fault changed committed frame")
			}
			own.reopen(t)
			if _, err = own.api.inventory(t.Context(), inventoryNode{own.lease, "{}"}, "role-one", in); err != nil {
				t.Fatal("healthy retry", err)
			}
		})
	}
}

func inventoryFaultRead(t *testing.T, f *inventoryFaultFixture, principal string, in inventoryRequest) map[string]any {
	t.Helper()
	out, err := f.api.inventory(t.Context(), inventoryNode{f.lease, "{}"}, principal, in)
	if err != nil {
		t.Fatal(err)
	}
	return out.(map[string]any)
}
func TestSSMInventoryStorageCursorScopeAndReopen(t *testing.T) {
	own, peer := inventoryFaultSeed(t, "owner"), inventoryFaultSeed(t, "peer")
	in := inventoryFaultWrite("Custom:Target", "unused")
	in.Item.Content = []map[string]string{{"Name": "same ✓", "Version": "1"}, {"Name": "middle <>&", "Version": "2"}, {"Name": "same ✓", "Version": "1"}}
	if _, err := own.api.inventory(t.Context(), inventoryNode{own.lease, "{}"}, "role-one", in); err != nil {
		t.Fatal(err)
	}
	peer.put(t, "Custom:Target", "peer")
	query := inventoryRequest{TypeName: in.TypeName, MaxResults: 1}
	first := inventoryFaultRead(t, own, "role-one", query)
	token, ok := first["NextToken"].(string)
	if !ok || token == "" {
		t.Fatal("no real continuation")
	}
	before, other := inventoryFaultFrame(t, own.api.db), inventoryFaultFrame(t, peer.api.db)
	own.reopen(t)
	query.NextToken = token
	second := inventoryFaultRead(t, own, "role-one", query)
	if !reflect.DeepEqual(second["Entries"], in.Item.Content[1:2]) || second["CaptureTime"] != in.Item.CaptureTime {
		t.Fatal("reopened page differs", second)
	}
	query.NextToken = second["NextToken"].(string)
	last := inventoryFaultRead(t, own, "role-one", query)
	if _, ok := last["NextToken"]; ok || !reflect.DeepEqual(last["Entries"], in.Item.Content[2:]) {
		t.Fatal("last page or multiplicity incorrect", last)
	}
	for _, kind := range []string{"principal", "type", "limit", "tampered", "peer"} {
		t.Run(kind, func(t *testing.T) {
			q := inventoryRequest{TypeName: in.TypeName, MaxResults: 1, NextToken: token}
			f, who := own, "role-one"
			switch kind {
			case "principal":
				who = "role-two"
			case "type":
				q.TypeName = "Custom:Preserved"
			case "limit":
				q.MaxResults = 2
			case "tampered":
				q.NextToken = "9." + strings.Repeat("0", 64)
			case "peer":
				f = peer
			}
			out, err := f.api.inventory(t.Context(), inventoryNode{f.lease, "{}"}, who, q)
			if err == nil || out != nil {
				t.Fatal("foreign cursor accepted", out, err)
			}
		})
	}
	if !reflect.DeepEqual(before, inventoryFaultFrame(t, own.api.db)) || !reflect.DeepEqual(other, inventoryFaultFrame(t, peer.api.db)) {
		t.Fatal("reads changed stored owner/peer")
	}
	own.put(t, "Custom:Target", "replacement")
	if out, err := own.api.inventory(t.Context(), inventoryNode{own.lease, "{}"}, "role-one", inventoryRequest{TypeName: in.TypeName, MaxResults: 1, NextToken: token}); err == nil || out != nil {
		t.Fatal("old revision token accepted", out, err)
	}
}
func TestSSMInventoryStorageLeaseRetirementAtomic(t *testing.T) {
	for _, operation := range []string{"replace", "delete"} {
		t.Run(operation, func(t *testing.T) {
			own, peer := inventoryFaultSeed(t, "owner"), inventoryFaultSeed(t, "peer")
			own.put(t, "Custom:Target", "old")
			peer.put(t, "Custom:Target", "peer")
			old := own.lease
			next := old
			next.Intent.Fence = strings.Repeat("f", 64)
			if next.Intent.Fence == old.Intent.Fence {
				next.Intent.Fence = strings.Repeat("e", 64)
			}
			next.Intent.Lease = "replacement-" + next.Intent.Fence
			before, other := inventoryFaultFrame(t, own.api.db), inventoryFaultFrame(t, peer.api.db)
			mutate := func() error {
				var err error
				if operation == "replace" {
					_, err = own.api.db.Exec(`UPDATE aws_ec2_guest_leases SET record=?,lease=? WHERE account=? AND region=? AND instance=?`, ssmEncode(next), next.Intent.Lease, old.Owner.Account, old.Owner.Region, old.Owner.Instance)
				} else {
					_, err = own.api.db.Exec(`DELETE FROM aws_ec2_guest_leases WHERE account=? AND region=? AND instance=?`, old.Owner.Account, old.Owner.Region, old.Owner.Instance)
				}
				return err
			}
			if _, err := own.api.db.Exec(`CREATE TRIGGER inventory_retirement_ignore BEFORE DELETE ON aws_ssm_inventory BEGIN SELECT RAISE(IGNORE); END`); err != nil {
				t.Fatal(err)
			}
			if err := mutate(); err == nil {
				t.Fatal("retirement acknowledged despite ignored inventory cleanup")
			}
			if !reflect.DeepEqual(before, inventoryFaultFrame(t, own.api.db)) {
				t.Fatal("failed retirement changed lease or inventory")
			}
			if _, err := own.api.db.Exec(`DROP TRIGGER inventory_retirement_ignore`); err != nil {
				t.Fatal(err)
			}
			if err := mutate(); err != nil {
				t.Fatal("retirement retry", err)
			}
			var count int
			if err := own.api.db.QueryRow(`SELECT count(*) FROM aws_ssm_inventory WHERE region=? AND instance=?`, old.Owner.Region, old.Owner.Instance).Scan(&count); err != nil || count != 0 {
				t.Fatal("old generation inventory retained", count, err)
			}
			out, err := own.api.inventory(t.Context(), inventoryNode{old, "{}"}, "role-one", inventoryRequest{TypeName: "Custom:Target", MaxResults: 1})
			if err == nil || out != nil {
				t.Fatal("retired lease observed content", out, err)
			}
			if operation == "replace" {
				own.lease = next
				own.put(t, "Custom:Target", "new-generation")
				page := inventoryFaultRead(t, own, "role-one", inventoryRequest{TypeName: "Custom:Target", MaxResults: 1})
				if !reflect.DeepEqual(page["Entries"], []map[string]string{{"Name": "new-generation", "Version": "1"}}) {
					t.Fatal("replacement adopted prior content", page)
				}
			}
			own.reopen(t)
			if !reflect.DeepEqual(other, inventoryFaultFrame(t, peer.api.db)) {
				t.Fatal("retirement changed populated peer")
			}
		})
	}
}
func TestSSMInventoryStorageQueuedContext(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		t.Run(fmt.Sprintf("deadline-%t", deadline), func(t *testing.T) {
			own, peer := inventoryFaultSeed(t, "owner"), inventoryFaultSeed(t, "peer")
			before, other := inventoryFaultFrame(t, own.api.db), inventoryFaultFrame(t, peer.api.db)
			held, err := own.api.db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer held.Close()
			ctx, cancel := context.WithCancel(t.Context())
			if deadline {
				cancel()
				ctx, cancel = context.WithTimeout(t.Context(), time.Second)
			}
			defer cancel()
			waiting := own.api.db.Stats().WaitCount
			done := make(chan error, 1)
			go func() {
				out, err := own.api.inventory(ctx, inventoryNode{own.lease, "{}"}, "role-one", inventoryFaultWrite("Custom:Target", "queued"))
				if out != nil {
					done <- fmt.Errorf("returned a result while DB held")
					return
				}
				done <- err
			}()
			end := time.Now().Add(2 * time.Second)
			for own.api.db.Stats().WaitCount == waiting && time.Now().Before(end) {
				time.Sleep(time.Millisecond)
			}
			if own.api.db.Stats().WaitCount <= waiting {
				t.Fatal("operation never queued on actual database/sql pool")
			}
			if !deadline {
				cancel()
			}
			cause := error(context.Canceled)
			if deadline {
				cause = context.DeadlineExceeded
			}
			select {
			case err = <-done:
				if !errors.Is(err, cause) {
					t.Fatal("original queued cause lost", err, cause)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("queued operation waited for connection release")
			}
			held.Close()
			if !reflect.DeepEqual(before, inventoryFaultFrame(t, own.api.db)) || !reflect.DeepEqual(other, inventoryFaultFrame(t, peer.api.db)) {
				t.Fatal("canceled pool wait changed state")
			}
			own.put(t, "Custom:Target", "healthy")
		})
	}
}
func TestSSMInventoryStorageCorruptionNoReadReceipt(t *testing.T) {
	for _, damage := range []string{"capture-time", "nonce", "attributes", "unknown-content"} {
		t.Run(damage, func(t *testing.T) {
			own, peer := inventoryFaultSeed(t, "owner"), inventoryFaultSeed(t, "peer")
			own.put(t, "Custom:Target", "saved")
			column, value := "content", ssmEncode(inventoryFaultWrite("Custom:Target", "saved").Item)
			switch damage {
			case "capture-time":
				bad := *inventoryFaultWrite("Custom:Target", "saved").Item
				bad.CaptureTime = "not-a-time"
				value = ssmEncode(bad)
			case "nonce":
				column, value = "nonce", "not-hex"
			case "attributes":
				column, value = "attributes", `{"version":"Version"}`
			case "unknown-content":
				value = `{"Unexpected":"field"}`
			}
			if _, err := own.api.db.Exec(`UPDATE aws_ssm_inventory SET `+column+`=? WHERE type='Custom:Target'`, value); err != nil {
				t.Fatal(err)
			}
			before, other := inventoryFaultFrame(t, own.api.db), inventoryFaultFrame(t, peer.api.db)
			out, err := own.api.inventory(t.Context(), inventoryNode{own.lease, "{}"}, "role-one", inventoryRequest{TypeName: "Custom:Target", MaxResults: 1})
			if err == nil || out != nil {
				t.Fatal("corrupt saved inventory produced successful read", damage, out, err)
			}
			if !reflect.DeepEqual(before, inventoryFaultFrame(t, own.api.db)) || !reflect.DeepEqual(other, inventoryFaultFrame(t, peer.api.db)) {
				t.Fatal("failed read rewrote corruption or peer")
			}
		})
	}
}

func TestSSMInventoryStoragePostWriteEligibility(t *testing.T) {
	for _, mode := range []string{"runtime-withdrawal", "ownership-withdrawal"} {
		t.Run(mode, func(t *testing.T) {
			own, peer := inventoryFaultSeed(t, "owner"), inventoryFaultSeed(t, "peer")
			before, other := inventoryFaultFrame(t, own.api.db), inventoryFaultFrame(t, peer.api.db)
			statement := `UPDATE aws_ec2_instance_runtime SET state='retired' WHERE region=NEW.region AND instance=NEW.instance;`
			if mode == "ownership-withdrawal" {
				statement = `DELETE FROM aws_cfn_ownership WHERE physical_id=NEW.instance AND kind='AWS::EC2::Instance';`
			}
			if _, err := own.api.db.Exec(`CREATE TRIGGER inventory_withdraw_after_insert AFTER INSERT ON aws_ssm_inventory WHEN NEW.type='Custom:Target' BEGIN ` + statement + ` END`); err != nil {
				t.Fatal(err)
			}
			fired := false
			inventoryFaultRaw(t, own.api.db, func(c *sqlite3.Conn) error {
				c.UpdateHook(func(code sqlite3.AuthorizerActionCode, _, table string, _ int64) {
					if mode == "runtime-withdrawal" && table == "aws_ec2_instance_runtime" && code == sqlite3.AUTH_UPDATE || mode == "ownership-withdrawal" && table == "aws_cfn_ownership" && code == sqlite3.AUTH_DELETE {
						fired = true
					}
				})
				return nil
			})
			out, err := own.api.inventory(t.Context(), inventoryNode{own.lease, "{}"}, "role-one", inventoryFaultWrite("Custom:Target", "staged"))
			inventoryFaultRaw(t, own.api.db, func(c *sqlite3.Conn) error { c.UpdateHook(nil); return nil })
			if !fired || err == nil || out != nil {
				t.Fatal("inventory acknowledged after physical authority withdrawal", fired, out, err)
			}
			if !reflect.DeepEqual(before, inventoryFaultFrame(t, own.api.db)) || !reflect.DeepEqual(other, inventoryFaultFrame(t, peer.api.db)) {
				t.Fatal("authority withdrawal partly committed")
			}
			if _, err = own.api.db.Exec(`DROP TRIGGER inventory_withdraw_after_insert`); err != nil {
				t.Fatal(err)
			}
			own.reopen(t)
			own.put(t, "Custom:Target", "healthy")
		})
	}
}
