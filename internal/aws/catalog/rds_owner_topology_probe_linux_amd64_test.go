//go:build linux && amd64

package catalog

import (
	"context"
	"errors"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/rdsruntime"
)

// The two catalog engines share one real SQLite handle. All metadata writes
// go through native RDS Query; only the host process and its fixed proof are
// test doubles. This is not a connection or SQL acceptance test.
func TestPrivatePostgresOwnerProbeRequiresCurrentSubnetGroup(t *testing.T) {
	const group, instance = "private-group", "private-pg"
	for _, test := range []string{"stable", "unrelated write", "same group revised", "replaced before probe", "replaced during probe"} {
		t.Run(test, func(t *testing.T) {
			db, cfg := guardDB(t), guardConfig()
			reader, owner, err := NewWithOwnedPrivatePostgres(db, cfg, guardOptions(t))
			if err != nil {
				t.Fatal(err)
			}
			writer, err := New(db, cfg, Services())
			if err != nil {
				t.Fatal(err)
			}
			h := &harness{t: t, engine: writer}
			read := &harness{t: t, engine: reader}
			query := func(ctx context.Context, action string, pairs ...string) *xnode {
				t.Helper()
				form := url.Values{"Action": {action}, "Version": {"2014-10-31"}}
				for i := 0; i < len(pairs); i += 2 {
					form.Set(pairs[i], pairs[i+1])
				}
				req := httptest.NewRequestWithContext(ctx, "POST", "/", strings.NewReader(form.Encode()))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				sign(req, "rds", guardRegion)
				return h.send(req).result(t, action)
			}
			saveGroup := func(ctx context.Context, action, name, description string) {
				t.Helper()
				query(ctx, action, "DBSubnetGroupName", name, "DBSubnetGroupDescription", description,
					"SubnetIds.SubnetIdentifier.1", "subnet-01234567", "SubnetIds.SubnetIdentifier.2", "subnet-12345678")
			}
			recreate := func(ctx context.Context) {
				t.Helper()
				query(ctx, "DeleteDBSubnetGroup", "DBSubnetGroupName", group)
				saveGroup(ctx, "CreateDBSubnetGroup", group, "initial")
			}
			ctx := t.Context()
			saveGroup(ctx, "CreateDBSubnetGroup", group, "initial")
			query(ctx, "CreateDBInstance", "DBInstanceIdentifier", instance, "Engine", "postgres", "EngineVersion", "15.20",
				"DBInstanceClass", "db.t3.micro", "PubliclyAccessible", "false", "DBSubnetGroupName", group,
				"VpcSecurityGroupIds.VpcSecurityGroupId.1", "sg-01234567")
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			row, err := find(tx, "rds", guardRegion, "dbInstance", "", instance)
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := owner.reserve(tx, row); err != nil || !ok {
				t.Fatalf("reserve existing fixture row: %t, %v", ok, err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			owner.used, owner.key = true, generationOf(row)
			child := &peerProbeFixture{run: func(ctx context.Context) error {
				switch test {
				case "unrelated write":
					saveGroup(ctx, "CreateDBSubnetGroup", "other-group", "unrelated")
				case "same group revised":
					saveGroup(ctx, "ModifyDBSubnetGroup", group, "edited in place")
				case "replaced during probe":
					recreate(ctx)
				}
				return nil
			}}
			owner.child = child
			t.Cleanup(func() {
				if err := owner.Close(); err != nil || child.closes != 1 {
					t.Errorf("close exact owner: err=%v, calls=%d", err, child.closes)
				}
				var n int
				if err := db.QueryRow("SELECT count(*) FROM aws_catalog_owned_postgres").Scan(&n); err != nil || n != 0 {
					t.Errorf("owned fence not cleanly retired: count=%d, err=%v", n, err)
				}
			})
			checkProbe := func(want error, probes, closes, fences int) {
				t.Helper()
				err := owner.Probe(ctx)
				var n int
				if readErr := db.QueryRow("SELECT count(*) FROM aws_catalog_owned_postgres WHERE arn=? AND seq=? AND generation=? AND owner=?",
					row.ARN, row.Seq, row.Generation, owner.owner).Scan(&n); readErr != nil {
					t.Fatal(readErr)
				}
				if !errors.Is(err, want) || child.probes != probes || child.closes != closes || n != fences {
					t.Fatalf("got err=%v, probes=%d, closes=%d, fences=%d; want %v, %d, %d, %d", err, child.probes, child.closes, n, want, probes, closes, fences)
				}
				item := read.query("DescribeDBInstances", "DBInstanceIdentifier", instance).result(t, "DescribeDBInstances").get("DBInstances", "DBInstance")
				if nodeText(item, "DBInstanceArn") != row.ARN || nodeText(item, "DBInstanceStatus") != "creating" || item.get("Endpoint") != nil {
					t.Fatal("Internal witness altered ordinary RDS metadata")
				}
			}
			switch test {
			case "stable", "unrelated write":
				checkProbe(nil, 1, 0, 1)
			case "same group revised":
				checkProbe(rdsruntime.ErrNotReady, 1, 0, 1)
				child.run = func(context.Context) error { return nil }
				checkProbe(nil, 2, 0, 1) // the original subnet group may be revalidated
			case "replaced before probe":
				recreate(ctx)
				checkProbe(rdsruntime.ErrNotReady, 0, 1, 0)
			case "replaced during probe":
				checkProbe(rdsruntime.ErrNotReady, 1, 0, 1)
				checkProbe(rdsruntime.ErrNotReady, 1, 1, 0) // never adopt the replacement
			}
			// Retirement doesn't remove the current configuration or replacement.
			if got := nodeText(read.query("DescribeDBSubnetGroups", "DBSubnetGroupName", group).result(t, "DescribeDBSubnetGroups"),
				"DBSubnetGroups", "DBSubnetGroup", "DBSubnetGroupName"); got != group {
				t.Fatalf("unrelated catalog data changed: group=%q", got)
			}
		})
	}
}
