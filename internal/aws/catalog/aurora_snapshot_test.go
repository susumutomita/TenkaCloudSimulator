package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
)

// TestAuroraSnapshotHoldsAndRestoresTheSQLData follows the tables of a cluster
// through a snapshot, its copy, a restore and a final snapshot.
func TestAuroraSnapshotHoldsAndRestoresTheSQLData(t *testing.T) {
	h, _ := auroraHarness(t)
	h.auroraReady("shop")
	snapshot := func(name string) string { return "arn:aws:rds:us-east-1:000000000000:cluster-snapshot:" + name }
	restore := func(name, from string, extra ...string) queryReply {
		return h.query("RestoreDBClusterFromSnapshot", append([]string{"DBClusterIdentifier", name, "SnapshotIdentifier", from, "Engine", "aurora-postgresql"}, extra...)...)
	}
	reads := func(cluster, want string) {
		t.Helper()
		if r := h.sql(cluster, "SELECT name FROM items ORDER BY id"); r.status != 200 || fmt.Sprint(r.body["records"]) != want {
			t.Fatalf("%s reads %s, want %s", cluster, r.raw, want)
		}
	}
	// open makes the Data API of a restored cluster usable.
	open := func(name string) {
		t.Helper()
		h.query("CreateDBInstance", "DBInstanceIdentifier", name+"-writer", "DBClusterIdentifier", name, "Engine", "aurora-postgresql", "DBInstanceClass", "db.r6g.large").result(t, "CreateDBInstance")
		h.now = h.now.Add(auroraTransition)
		h.query("ModifyDBCluster", "DBClusterIdentifier", name, "EnableHttpEndpoint", "true").result(t, "ModifyDBCluster")
	}
	rows := func(where string) (n int) {
		t.Helper()
		if err := h.db.QueryRow("SELECT count(*) FROM " + where).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	expect(t, h.sql("shop", "CREATE TABLE items (id INT PRIMARY KEY, name TEXT)"), 200, "")
	expect(t, h.sql("shop", "INSERT INTO items VALUES (1, 'りんご')"), 200, "")
	h.query("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "before", "DBClusterIdentifier", "shop", "Tags.Tag.1.Key", "k", "Tags.Tag.1.Value", "v").result(t, "CreateDBClusterSnapshot")
	expect(t, h.sql("shop", "INSERT INTO items VALUES (2, 'later')"), 200, "")
	expectQuery(t, restore("back", "before"), 400, "InvalidDBClusterSnapshotStateFault")
	h.now = h.now.Add(auroraTransition)

	for _, refused := range [][]string{{"KmsKeyId", "k"}, {"EngineVersion", "16.6"}, {"DatabaseName", "other"}, {"MasterUserPassword", "x"}} {
		expectQuery(t, restore("back", "before", refused...), 400, "InvalidParameterValue")
	}
	expectQuery(t, restore("back", "arn:aws:rds:us-east-1:000000000000:snapshot:before"), 400, "InvalidParameterValue")
	expectQuery(t, restore("back", "missing"), 404, "DBClusterSnapshotNotFoundFault")
	expectQuery(t, restore("shop", "before"), 400, "DBClusterAlreadyExistsFault")
	for _, denied := range []string{"rds:RestoreDBClusterFromSnapshot " + snapshot("before"), "rds:RestoreDBClusterFromSnapshot " + auroraTestARN + "back", "rds:AddTagsToResource " + auroraTestARN + "back"} {
		h.policy.deny = map[string]bool{denied: true}
		expectQuery(t, restore("back", "before", "Tags.Tag.1.Key", "k", "Tags.Tag.1.Value", "v"), 403, "AccessDenied")
	}
	h.policy.deny = map[string]bool{}
	if rows("aws_catalog_resources WHERE kind='dbCluster'") != 1 || rows("aws_aurora_sql_tables") != 2 {
		t.Fatal("a refused restore stored something")
	}
	cluster := restore("Back", "BEFORE").result(t, "RestoreDBClusterFromSnapshot").get("DBCluster")
	for member, want := range map[string]string{"DBClusterIdentifier": "back", "Status": "creating", "MasterUsername": "admin", "DatabaseName": "app", "EngineVersion": "16.4", "HttpEndpointEnabled": "false"} {
		if got := nodeText(cluster, member); got != want {
			t.Fatalf("restored %s is %q, want %q", member, got, want)
		}
	}
	open("back")
	reads("back", "[[map[stringValue:りんご]]]")
	expect(t, h.sql("back", "DELETE FROM items"), 200, "")
	reads("shop", "[[map[stringValue:りんご]] [map[stringValue:later]]]")

	copied := h.query("CopyDBClusterSnapshot", "SourceDBClusterSnapshotIdentifier", snapshot("before"), "TargetDBClusterSnapshotIdentifier", "Copy", "CopyTags", "true").result(t, "CopyDBClusterSnapshot").get("DBClusterSnapshot")
	if nodeText(copied, "SourceDBClusterSnapshotArn") != snapshot("before") || nodeText(copied, "DBClusterSnapshotIdentifier") != "copy" || nodeText(copied, "Status") != "creating" || nodeText(copied, "TagList", "Tag", "Value") != "v" {
		t.Fatalf("copy %+v", copied)
	}
	h.now = h.now.Add(auroraTransition)
	h.query("DeleteDBClusterSnapshot", "DBClusterSnapshotIdentifier", "before").result(t, "DeleteDBClusterSnapshot")
	restore("second", "copy").result(t, "RestoreDBClusterFromSnapshot")
	open("second")
	reads("second", "[[map[stringValue:りんご]]]")

	// A final snapshot that cannot be stored leaves the cluster and its data.
	h.query("DeleteDBInstance", "DBInstanceIdentifier", "shop-writer", "SkipFinalSnapshot", "true").result(t, "DeleteDBInstance")
	expectQuery(t, h.query("DeleteDBCluster", "DBClusterIdentifier", "shop", "FinalDBSnapshotIdentifier", "copy"), 400, "DBClusterSnapshotAlreadyExistsFault")
	inject(t, h.db, `UPDATE aws_catalog_resources SET document=json_set(document,'$.SimulatorAuroraData.Bytes',67108864) WHERE name='copy'`)
	expectQuery(t, h.query("DeleteDBCluster", "DBClusterIdentifier", "shop", "FinalDBSnapshotIdentifier", "last"), 400, "SnapshotQuotaExceeded")
	expectQuery(t, restore("third", "copy"), 400, "InvalidDBClusterSnapshotStateFault")
	h.query("DeleteDBClusterSnapshot", "DBClusterSnapshotIdentifier", "copy").result(t, "DeleteDBClusterSnapshot")
	h.query("DeleteDBCluster", "DBClusterIdentifier", "shop", "FinalDBSnapshotIdentifier", "last").result(t, "DeleteDBCluster")
	h.now = h.now.Add(auroraTransition)

	// The key of an encrypted snapshot must be usable.
	inject(t, h.db, `UPDATE aws_catalog_resources SET document=json_set(document,'$.StorageEncrypted',json('true'),'$.KmsKeyId','key-1') WHERE name='last'`)
	expectQuery(t, restore("third", "last"), 400, "KMSKeyNotAccessibleFault")
	h.engine.cfg.KMSKeyOrAlias = func(_ context.Context, _ *sql.Tx, _, key string) (string, bool, bool, error) {
		return key, key == "key-1", true, nil
	}
	if got := restore("third", "last").result(t, "RestoreDBClusterFromSnapshot").get("DBCluster"); nodeText(got, "StorageEncrypted") != "true" || nodeText(got, "KmsKeyId") != "key-1" {
		t.Fatalf("restored encryption settings %+v", got)
	}
	// The final snapshot of a cluster whose key is unusable is refused.
	h.query("CreateDBCluster", "DBClusterIdentifier", "keyless", "Engine", "aurora-mysql", "MasterUsername", "admin", "KmsKeyId", "alias/x").result(t, "CreateDBCluster")
	open("third")
	expectQuery(t, h.query("DeleteDBCluster", "DBClusterIdentifier", "keyless", "FinalDBSnapshotIdentifier", "f"), 400, "KMSKeyNotAccessibleFault")
	h.query("DeleteDBCluster", "DBClusterIdentifier", "keyless", "SkipFinalSnapshot", "true").result(t, "DeleteDBCluster")
	reads("third", "[[map[stringValue:りんご]] [map[stringValue:later]]]")

	// Changed data and a snapshot of an earlier release are refused as they are.
	inject(t, h.db, `UPDATE aws_aurora_sql_rows SET data=replace(data,'later','other') WHERE cluster_seq=(SELECT seq FROM aws_catalog_resources WHERE name='last')`)
	expectRefusal(t, restore("fourth", "last"), 400, "InvalidDBClusterSnapshotStateFault", "damaged")
	inject(t, h.db, `UPDATE aws_catalog_resources SET document=json_remove(document,'$.SimulatorAuroraData') WHERE name='last'`)
	expectRefusal(t, h.query("CopyDBClusterSnapshot", "SourceDBClusterSnapshotIdentifier", "last", "TargetDBClusterSnapshotIdentifier", "copy"), 400, "InvalidDBClusterSnapshotStateFault", "no SQL data")
	if got := h.query("DeleteDBClusterSnapshot", "DBClusterSnapshotIdentifier", "last").result(t, "DeleteDBClusterSnapshot"); nodeText(got, "DBClusterSnapshot", "Status") != "available" {
		t.Fatalf("deleted snapshot %+v", got)
	}
	if n := rows("aws_aurora_sql_tables WHERE cluster_seq NOT IN (SELECT seq FROM aws_catalog_resources WHERE kind='dbCluster')"); n != 0 {
		t.Fatalf("%d tables of deleted snapshots and clusters remain", n)
	}
}
