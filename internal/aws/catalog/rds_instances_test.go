package catalog

import (
	"strings"
	"testing"
	"time"
)

// A DB instance without an engine is stopped, started, snapshotted, copied and
// restored as a record: it is never available, and only an Aurora instance,
// whose lifecycle makes it available, can be rebooted.
func TestRDSInstanceStopStartRebootAndSnapshots(t *testing.T) {
	h := newHarness(t, rds)
	status := func(name string) string {
		t.Helper()
		reply := h.query("DescribeDBInstances", "DBInstanceIdentifier", name)
		noConnection(t, reply)
		return nodeText(reply.result(t, "DescribeDBInstances").get("DBInstances", "DBInstance"), "DBInstanceStatus")
	}
	expectStatus := func(name, want string) {
		t.Helper()
		if got := status(name); got != want {
			t.Fatalf("%s is %q, want %q", name, got, want)
		}
	}
	snapshot := func(name string) *xnode {
		t.Helper()
		return h.query("DescribeDBSnapshots", "DBSnapshotIdentifier", name).result(t, "DescribeDBSnapshots").get("DBSnapshots", "DBSnapshot")
	}
	expect := func(node *xnode, want map[string]string) {
		t.Helper()
		for path, value := range want {
			if got := nodeText(node, strings.Split(path, "/")...); got != value {
				t.Fatalf("%s = %q, want %q", path, got, value)
			}
		}
	}
	h.query("CreateDBInstance", "DBInstanceIdentifier", "app", "DBInstanceClass", "db.t3.micro", "Engine", "mysql", "EngineVersion", "8.0.40", "MasterUsername", "dbadmin",
		"AllocatedStorage", "20", "StorageEncrypted", "true", "DBParameterGroupName", "mine", "Tags.Tag.1.Key", "team", "Tags.Tag.1.Value", "a").result(t, "CreateDBInstance")

	// A stop takes its snapshot in the same transaction. Seven days later the instance is starting, never available.
	expectFault(t, h.query("RebootDBInstance", "DBInstanceIdentifier", "app"), 400, "InvalidDBInstanceState")
	expectFault(t, h.query("StartDBInstance", "DBInstanceIdentifier", "app"), 400, "InvalidDBInstanceState")
	stopped := h.query("StopDBInstance", "DBInstanceIdentifier", "APP", "DBSnapshotIdentifier", "Before-Stop").result(t, "StopDBInstance").get("DBInstance")
	expect(stopped, map[string]string{"DBInstanceStatus": "stopped", "AutomaticRestartTime": h.now.Add(rdsStopLimit).UTC().Format("2006-01-02T15:04:05.000Z")})
	expectFault(t, h.query("StopDBInstance", "DBInstanceIdentifier", "app"), 400, "InvalidDBInstanceState")
	expectFault(t, h.query("ModifyDBInstance", "DBInstanceIdentifier", "app", "AllocatedStorage", "30"), 400, "InvalidDBInstanceState")
	h.query("ModifyDBInstance", "DBInstanceIdentifier", "app", "DBInstanceClass", "db.t3.small").result(t, "ModifyDBInstance")
	started := h.query("StartDBInstance", "DBInstanceIdentifier", "app").result(t, "StartDBInstance").get("DBInstance")
	expect(started, map[string]string{"DBInstanceStatus": "starting", "AutomaticRestartTime": "", "DBInstanceClass": "db.t3.small"})
	h.query("StopDBInstance", "DBInstanceIdentifier", "app").result(t, "StopDBInstance")
	h.now = h.now.Add(rdsStopLimit - time.Second)
	expectStatus("app", "stopped")
	h.now = h.now.Add(time.Second)
	expectStatus("app", "starting")

	// The snapshot kept the configuration of its moment; a copy keeps its first creation time.
	expect(snapshot("before-stop"), map[string]string{"Status": "available", "PercentProgress": "100", "SnapshotType": "manual", "Engine": "mysql", "Encrypted": "true",
		"DBInstanceIdentifier": "app", "DBSnapshotArn": "arn:aws:rds:us-east-1:000000000000:snapshot:before-stop"})
	expectFault(t, h.query("CreateDBSnapshot", "DBInstanceIdentifier", "app", "DBSnapshotIdentifier", "before-stop"), 400, "DBSnapshotAlreadyExists")
	expectFault(t, h.query("CopyDBSnapshot", "SourceDBSnapshotIdentifier", "before-stop", "TargetDBSnapshotIdentifier", "copy", "KmsKeyId", "k"), 400, "InvalidParameterValue")
	expectFault(t, h.query("CopyDBSnapshot", "SourceDBSnapshotIdentifier", "arn:aws:rds:eu-west-1:000000000000:snapshot:x", "TargetDBSnapshotIdentifier", "copy"), 400, "InvalidParameterValue")
	copied := h.query("CopyDBSnapshot", "SourceDBSnapshotIdentifier", nodeText(snapshot("before-stop"), "DBSnapshotArn"), "TargetDBSnapshotIdentifier", "copy").result(t, "CopyDBSnapshot").get("DBSnapshot")
	expect(copied, map[string]string{"Status": "creating", "PercentProgress": "0", "OriginalSnapshotCreateTime": nodeText(snapshot("before-stop"), "SnapshotCreateTime")})
	restore := func(extra ...string) queryReply {
		return h.query("RestoreDBInstanceFromDBSnapshot", append([]string{"DBInstanceIdentifier", "back", "DBSnapshotIdentifier", "copy"}, extra...)...)
	}
	expectFault(t, restore(), 400, "InvalidDBSnapshotState")
	expectFault(t, h.query("DeleteDBSnapshot", "DBSnapshotIdentifier", "copy"), 400, "InvalidDBSnapshotState")
	h.now = h.now.Add(rdsSnapshotTransition)

	// A restore keeps what the source had, except its groups, and stays creating.
	expectFault(t, restore("Engine", "postgres"), 400, "InvalidParameterValue")
	expectFault(t, restore("AllocatedStorage", "10"), 400, "InvalidParameterValue")
	expectFault(t, restore("DBName", "x"), 400, "InvalidParameterValue")
	restored := restore("OptionGroupName", "own")
	noConnection(t, restored)
	expect(restored.result(t, "RestoreDBInstanceFromDBSnapshot").get("DBInstance"), map[string]string{"DBInstanceStatus": "creating", "DBInstanceClass": "db.t3.micro", "EngineVersion": "8.0.40",
		"AllocatedStorage": "20", "MasterUsername": "dbadmin", "StorageEncrypted": "true", "TagList/Tag/Value": "a", "DBParameterGroups/DBParameterGroup/DBParameterGroupName": "",
		"OptionGroupMemberships/OptionGroupMembership/OptionGroupName": "own"})
	h.now = h.now.Add(time.Hour)
	expectStatus("back", "creating")

	// A final snapshot that cannot be stored, or taken, leaves the instance.
	expectFault(t, h.query("DeleteDBInstance", "DBInstanceIdentifier", "back", "FinalDBSnapshotIdentifier", "copy"), 400, "DBSnapshotAlreadyExists")
	const db, target = "arn:aws:rds:us-east-1:000000000000:db:back", "arn:aws:rds:us-east-1:000000000000:snapshot:last"
	for denied, call := range map[string][]string{
		"rds:CreateDBSnapshot " + target:                {"DeleteDBInstance", "DBInstanceIdentifier", "back", "FinalDBSnapshotIdentifier", "last"},
		"rds:CreateDBSnapshot " + db:                    {"StopDBInstance", "DBInstanceIdentifier", "back", "DBSnapshotIdentifier", "last"},
		"rds:RestoreDBInstanceFromDBSnapshot " + target: {"RestoreDBInstanceFromDBSnapshot", "DBInstanceIdentifier", "new", "DBSnapshotIdentifier", "last"},
		"rds:AddTagsToResource " + target:               {"CreateDBSnapshot", "DBInstanceIdentifier", "back", "DBSnapshotIdentifier", "last", "Tags.Tag.1.Key", "k", "Tags.Tag.1.Value", "v"},
		"rds:CopyDBSnapshot " + target:                  {"CopyDBSnapshot", "SourceDBSnapshotIdentifier", "last", "TargetDBSnapshotIdentifier", "copy2"},
	} {
		h.policy.deny[denied] = true
		expectFault(t, h.query(call[0], call[1:]...), 403, "AccessDenied")
		delete(h.policy.deny, denied)
	}
	expectStatus("back", "creating")
	h.query("DeleteDBInstance", "DBInstanceIdentifier", "back", "SkipFinalSnapshot", "false", "FinalDBSnapshotIdentifier", "last").result(t, "DeleteDBInstance")
	expect(snapshot("last"), map[string]string{"DBInstanceIdentifier": "back", "Status": "creating"})
	expect(h.query("DeleteDBSnapshot", "DBSnapshotIdentifier", "copy").result(t, "DeleteDBSnapshot").get("DBSnapshot"), map[string]string{"Status": "deleted"})
	expectFault(t, h.query("DescribeDBSnapshots", "DBSnapshotIdentifier", "copy"), 404, "DBSnapshotNotFound")

	// An Aurora instance reboots once available and belongs to its cluster's stop, start and snapshots.
	h.query("CreateDBCluster", "DBClusterIdentifier", "c", "Engine", "aurora-mysql", "MasterUsername", "dbadmin").result(t, "CreateDBCluster")
	h.query("CreateDBInstance", "DBInstanceIdentifier", "c-1", "DBInstanceClass", "db.r6g.large", "Engine", "aurora-mysql", "DBClusterIdentifier", "c").result(t, "CreateDBInstance")
	expectFault(t, h.query("RebootDBInstance", "DBInstanceIdentifier", "c-1"), 400, "InvalidDBInstanceState")
	h.now = h.now.Add(auroraTransition)
	expectFault(t, h.query("RebootDBInstance", "DBInstanceIdentifier", "c-1", "ForceFailover", "true"), 400, "InvalidParameterValue")
	expect(h.query("RebootDBInstance", "DBInstanceIdentifier", "c-1").result(t, "RebootDBInstance").get("DBInstance"), map[string]string{"DBInstanceStatus": "rebooting"})
	h.now = h.now.Add(auroraTransition)
	expectStatus("c-1", "available")
	for _, action := range []string{"StopDBInstance", "StartDBInstance"} {
		expectFault(t, h.query(action, "DBInstanceIdentifier", "c-1"), 400, "InvalidParameterValue")
	}
	expectFault(t, h.query("CreateDBSnapshot", "DBInstanceIdentifier", "c-1", "DBSnapshotIdentifier", "s"), 400, "InvalidParameterValue")
}
