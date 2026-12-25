package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// The DocumentDB tests drive the RDS Query API the boto3 docdb client uses
// (Version 2014-10-31, signing name rds) with Engine docdb.

func (h *harness) docdbIn(region, action string, pairs ...string) queryReply {
	h.t.Helper()
	form := url.Values{"Action": {action}, "Version": {"2014-10-31"}}
	for i := 0; i+1 < len(pairs); i += 2 {
		form.Add(pairs[i], pairs[i+1])
	}
	req := httptest.NewRequest("POST", "/", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	sign(req, "rds", region)
	return h.send(req)
}

func (h *harness) docdb(action string, pairs ...string) queryReply {
	h.t.Helper()
	return h.docdbIn("us-east-1", action, pairs...)
}

func newDocDBHarness(t *testing.T) *harness {
	h := newHarness(t, rds)
	// Non-zero milliseconds, so a timestamp compared at second precision fails.
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 345_000_000, time.UTC)
	return h
}

// docdbReady creates a docdb cluster with one instance and waits until both
// are available.
func (h *harness) docdbReady(cluster string, instances ...string) {
	h.t.Helper()
	h.docdb("CreateDBCluster", "DBClusterIdentifier", cluster, "Engine", "docdb", "MasterUsername", "admin1").result(h.t, "CreateDBCluster")
	for _, name := range instances {
		h.docdb("CreateDBInstance", "DBInstanceIdentifier", name, "DBInstanceClass", "db.r6g.large", "Engine", "docdb", "DBClusterIdentifier", cluster).result(h.t, "CreateDBInstance")
	}
	h.now = h.now.Add(docdbTransition())
}

func (h *harness) docdbClusterStatus(name string) string {
	h.t.Helper()
	return nodeText(h.docdb("DescribeDBClusters", "DBClusterIdentifier", name).result(h.t, "DescribeDBClusters"), "DBClusters", "DBCluster", "Status")
}

func (h *harness) instanceStatus(name string) string {
	h.t.Helper()
	return nodeText(h.docdb("DescribeDBInstances", "DBInstanceIdentifier", name).result(h.t, "DescribeDBInstances"), "DBInstances", "DBInstance", "DBInstanceStatus")
}

func (h *harness) docdbSnapshotStatus(name string) string {
	h.t.Helper()
	return nodeText(h.docdb("DescribeDBClusterSnapshots", "DBClusterSnapshotIdentifier", name).result(h.t, "DescribeDBClusterSnapshots"), "DBClusterSnapshots", "DBClusterSnapshot", "Status")
}

func TestDocDBClusterInstanceAndSnapshotLifecycleOverTheWire(t *testing.T) {
	h := newDocDBHarness(t)
	created := h.docdb("CreateDBCluster", "DBClusterIdentifier", "Docs-1", "Engine", "docdb", "MasterUsername", "admin1").result(t, "CreateDBCluster")
	cluster := created.get("DBCluster")
	if nodeText(cluster, "Status") != "creating" || nodeText(cluster, "DBClusterIdentifier") != "docs-1" || nodeText(cluster, "DBClusterArn") != "arn:aws:rds:us-east-1:000000000000:cluster:docs-1" {
		t.Fatalf("create %v", created)
	}
	if strings.Contains(h.docdb("DescribeDBClusters").raw, "Simulator") {
		t.Fatal("hidden lifecycle members leaked")
	}
	expectFault(t, h.docdb("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "early", "DBClusterIdentifier", "docs-1"), 400, "InvalidDBClusterStateFault")
	h.docdb("CreateDBInstance", "DBInstanceIdentifier", "docs-1-a", "DBInstanceClass", "db.r6g.large", "Engine", "docdb", "DBClusterIdentifier", "DOCS-1").result(t, "CreateDBInstance")
	h.docdb("CreateDBInstance", "DBInstanceIdentifier", "docs-1-b", "DBInstanceClass", "db.r6g.large", "Engine", "docdb", "DBClusterIdentifier", "docs-1", "PromotionTier", "3").result(t, "CreateDBInstance")
	if got := h.instanceStatus("docs-1-a"); got != "creating" {
		t.Fatalf("instance %s", got)
	}
	h.now = h.now.Add(docdbTransition() - time.Millisecond)
	if h.docdbClusterStatus("docs-1") != "creating" {
		t.Fatal("cluster left creating early")
	}
	h.now = h.now.Add(time.Millisecond)
	described := h.docdb("DescribeDBClusters", "DBClusterIdentifier", "docs-1").result(t, "DescribeDBClusters").get("DBClusters", "DBCluster")
	members := described.get("DBClusterMembers").all("DBClusterMember")
	if nodeText(described, "Status") != "available" || len(members) != 2 || nodeText(members[0], "DBInstanceIdentifier") != "docs-1-a" ||
		nodeText(members[0], "IsClusterWriter") != "true" || nodeText(members[1], "IsClusterWriter") != "false" || nodeText(members[1], "PromotionTier") != "3" {
		t.Fatalf("members %v", described)
	}
	if h.instanceStatus("docs-1-b") != "available" {
		t.Fatal("instance not available")
	}

	snap := h.docdb("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "Snap-1", "DBClusterIdentifier", "docs-1", "Tags.Tag.1.Key", "team", "Tags.Tag.1.Value", "a").result(t, "CreateDBClusterSnapshot").get("DBClusterSnapshot")
	if nodeText(snap, "Status") != "creating" || nodeText(snap, "DBClusterSnapshotIdentifier") != "snap-1" || nodeText(snap, "SnapshotType") != "manual" ||
		nodeText(snap, "Engine") != "docdb" || nodeText(snap, "MasterUsername") != "admin1" || nodeText(snap, "DBClusterIdentifier") != "docs-1" ||
		nodeText(snap, "DBClusterSnapshotArn") != "arn:aws:rds:us-east-1:000000000000:cluster-snapshot:snap-1" || nodeText(snap, "SnapshotCreateTime") != "2026-11-06T12:00:03.345Z" {
		t.Fatalf("snapshot %v", snap)
	}
	expectFault(t, h.docdb("DeleteDBClusterSnapshot", "DBClusterSnapshotIdentifier", "snap-1"), 400, "InvalidDBClusterSnapshotStateFault")
	expectFault(t, h.docdb("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "snap-1", "DBClusterIdentifier", "docs-1"), 400, "DBClusterSnapshotAlreadyExistsFault")
	h.now = h.now.Add(docdbTransition())
	if h.docdbSnapshotStatus("snap-1") != "available" {
		t.Fatal("snapshot not available")
	}
	tags := h.docdb("ListTagsForResource", "ResourceName", "arn:aws:rds:us-east-1:000000000000:cluster-snapshot:snap-1").result(t, "ListTagsForResource")
	if nodeText(tags, "TagList", "Tag", "Key") != "team" {
		t.Fatalf("tags %v", tags)
	}

	// Stop, stopped, then start again.
	stopped := h.docdb("StopDBCluster", "DBClusterIdentifier", "DOCS-1").result(t, "StopDBCluster")
	if nodeText(stopped, "DBCluster", "Status") != "stopping" || h.instanceStatus("docs-1-a") != "stopping" {
		t.Fatalf("stop %v", stopped)
	}
	expectFault(t, h.docdb("StopDBCluster", "DBClusterIdentifier", "docs-1"), 400, "InvalidDBClusterStateFault")
	expectFault(t, h.docdb("StartDBCluster", "DBClusterIdentifier", "docs-1"), 400, "InvalidDBClusterStateFault")
	h.now = h.now.Add(docdbTransition())
	if h.docdbClusterStatus("docs-1") != "stopped" || h.instanceStatus("docs-1-b") != "stopped" {
		t.Fatal("not stopped")
	}
	expectFault(t, h.docdb("ModifyDBCluster", "DBClusterIdentifier", "docs-1", "BackupRetentionPeriod", "3"), 400, "InvalidDBClusterStateFault")
	expectFault(t, h.docdb("ModifyDBInstance", "DBInstanceIdentifier", "docs-1-a", "PromotionTier", "2"), 400, "InvalidDBClusterStateFault")
	expectFault(t, h.docdb("DeleteDBInstance", "DBInstanceIdentifier", "docs-1-a"), 400, "InvalidDBClusterStateFault")
	expectFault(t, h.docdb("CreateDBInstance", "DBInstanceIdentifier", "docs-1-c", "DBInstanceClass", "db.r6g.large", "Engine", "docdb", "DBClusterIdentifier", "docs-1"), 400, "InvalidDBClusterStateFault")
	expectFault(t, h.docdb("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "snap-2", "DBClusterIdentifier", "docs-1"), 400, "InvalidDBClusterStateFault")
	expectFault(t, h.docdb("DeleteDBCluster", "DBClusterIdentifier", "docs-1", "SkipFinalSnapshot", "true"), 400, "InvalidDBClusterStateFault")
	started := h.docdb("StartDBCluster", "DBClusterIdentifier", "docs-1").result(t, "StartDBCluster")
	if nodeText(started, "DBCluster", "Status") != "starting" || h.instanceStatus("docs-1-a") != "starting" {
		t.Fatalf("start %v", started)
	}
	h.now = h.now.Add(docdbTransition())
	if h.docdbClusterStatus("docs-1") != "available" || h.instanceStatus("docs-1-a") != "available" {
		t.Fatal("not started")
	}

	// Modify keeps the lifecycle; the engine version is not upgraded.
	modified := h.docdb("ModifyDBCluster", "DBClusterIdentifier", "docs-1", "BackupRetentionPeriod", "3").result(t, "ModifyDBCluster")
	if nodeText(modified, "DBCluster", "Status") != "available" || nodeText(modified, "DBCluster", "BackupRetentionPeriod") != "3" {
		t.Fatalf("modify %v", modified)
	}
	expectFault(t, h.docdb("ModifyDBCluster", "DBClusterIdentifier", "docs-1", "EngineVersion", "5.0.0"), 400, "InvalidParameterValue")
	h.docdb("ModifyDBInstance", "DBInstanceIdentifier", "docs-1-a", "PromotionTier", "2").result(t, "ModifyDBInstance")

	// Delete: instances first, then the cluster with a final snapshot.
	expectFault(t, h.docdb("DeleteDBCluster", "DBClusterIdentifier", "docs-1", "SkipFinalSnapshot", "true"), 400, "InvalidDBClusterStateFault")
	for _, name := range []string{"docs-1-a", "docs-1-b"} {
		gone := h.docdb("DeleteDBInstance", "DBInstanceIdentifier", name).result(t, "DeleteDBInstance")
		if nodeText(gone, "DBInstance", "DBInstanceStatus") != "deleting" {
			t.Fatalf("delete instance %v", gone)
		}
	}
	deleted := h.docdb("DeleteDBCluster", "DBClusterIdentifier", "docs-1", "FinalDBSnapshotIdentifier", "Final-1").result(t, "DeleteDBCluster")
	if nodeText(deleted, "DBCluster", "Status") != "deleting" {
		t.Fatalf("delete %v", deleted)
	}
	expectFault(t, h.docdb("DescribeDBClusters", "DBClusterIdentifier", "docs-1"), 404, "DBClusterNotFoundFault")
	if h.docdbSnapshotStatus("final-1") != "creating" {
		t.Fatal("final snapshot")
	}
	listed := h.docdb("DescribeDBClusterSnapshots", "DBClusterIdentifier", "docs-1").result(t, "DescribeDBClusterSnapshots").get("DBClusterSnapshots").all("DBClusterSnapshot")
	if len(listed) != 2 {
		t.Fatalf("snapshots outlive their cluster: %d", len(listed))
	}
	for kind, want := range map[string]int{"manual": 2, "automated": 0, "shared": 0, "public": 0} {
		got := h.docdb("DescribeDBClusterSnapshots", "SnapshotType", kind).result(t, "DescribeDBClusterSnapshots").get("DBClusterSnapshots").all("DBClusterSnapshot")
		if len(got) != want {
			t.Fatalf("%s: %d", kind, len(got))
		}
	}
	h.now = h.now.Add(docdbTransition())
	removed := h.docdb("DeleteDBClusterSnapshot", "DBClusterSnapshotIdentifier", "SNAP-1").result(t, "DeleteDBClusterSnapshot")
	if nodeText(removed, "DBClusterSnapshot", "DBClusterSnapshotIdentifier") != "snap-1" || nodeText(removed, "DBClusterSnapshot", "Status") != "available" {
		t.Fatalf("delete snapshot %v", removed)
	}
	expectFault(t, h.docdb("DescribeDBClusterSnapshots", "DBClusterSnapshotIdentifier", "snap-1"), 404, "DBClusterSnapshotNotFoundFault")
	expectFault(t, h.docdb("DeleteDBClusterSnapshot", "DBClusterSnapshotIdentifier", "snap-1"), 404, "DBClusterSnapshotNotFoundFault")
}

func TestDocDBStoppedClusterStartsAgainAfterSevenDays(t *testing.T) {
	h := newDocDBHarness(t)
	h.docdbReady("auto", "auto-1")
	for round := 0; round < 2; round++ {
		h.docdb("StopDBCluster", "DBClusterIdentifier", "auto").result(t, "StopDBCluster")
		h.now = h.now.Add(docdbTransition() + docdbAutoStart - time.Millisecond)
		if h.docdbClusterStatus("auto") != "stopped" {
			t.Fatalf("round %d: started before seven days", round)
		}
		h.now = h.now.Add(time.Millisecond)
		if h.docdbClusterStatus("auto") != "starting" || h.instanceStatus("auto-1") != "starting" {
			t.Fatalf("round %d: not starting after seven days", round)
		}
		h.now = h.now.Add(docdbTransition())
		if h.docdbClusterStatus("auto") != "available" {
			t.Fatalf("round %d: not available", round)
		}
		// Well past a second period it stays available.
		h.now = h.now.Add(3 * docdbAutoStart)
		if h.docdbClusterStatus("auto") != "available" || h.instanceStatus("auto-1") != "available" {
			t.Fatalf("round %d: lifecycle did not settle", round)
		}
	}
}

func TestDocDBStopNeedsAnAvailableInstance(t *testing.T) {
	h := newDocDBHarness(t)
	h.docdbReady("lonely")
	expectFault(t, h.docdb("StopDBCluster", "DBClusterIdentifier", "lonely"), 400, "InvalidDBInstanceState")
	h.docdb("CreateDBInstance", "DBInstanceIdentifier", "lonely-1", "DBInstanceClass", "db.r6g.large", "Engine", "docdb", "DBClusterIdentifier", "lonely").result(t, "CreateDBInstance")
	expectFault(t, h.docdb("StopDBCluster", "DBClusterIdentifier", "lonely"), 400, "InvalidDBInstanceState")
	expectFault(t, h.docdb("ModifyDBInstance", "DBInstanceIdentifier", "lonely-1", "PromotionTier", "2"), 400, "InvalidDBInstanceState")
	h.now = h.now.Add(docdbTransition())
	h.docdb("StopDBCluster", "DBClusterIdentifier", "lonely").result(t, "StopDBCluster")
	expectFault(t, h.docdb("StopDBCluster", "DBClusterIdentifier", "missing"), 404, "DBClusterNotFoundFault")
	expectFault(t, h.docdb("StartDBCluster", "DBClusterIdentifier", "missing"), 404, "DBClusterNotFoundFault")
}

func TestDocDBInstancesBelongToADocDBCluster(t *testing.T) {
	h := newDocDBHarness(t)
	instance := func(name, engine, cluster string) queryReply {
		pairs := []string{"DBInstanceIdentifier", name, "DBInstanceClass", "db.r6g.large", "Engine", engine}
		if cluster != "" {
			pairs = append(pairs, "DBClusterIdentifier", cluster)
		}
		return h.docdb("CreateDBInstance", pairs...)
	}
	expectRefusal(t, instance("i1", "docdb", ""), 400, "InvalidParameterValue", "DBClusterIdentifier")
	expectFault(t, instance("i1", "docdb", "nowhere"), 404, "DBClusterNotFoundFault")
	h.docdb("CreateDBCluster", "DBClusterIdentifier", "aurora", "Engine", "aurora-mysql", "MasterUsername", "admin").result(t, "CreateDBCluster")
	expectRefusal(t, instance("i1", "docdb", "aurora"), 400, "InvalidParameterValue", "does not run the docdb engine")
	h.docdbReady("docs")
	expectRefusal(t, instance("i1", "aurora-mysql", "docs"), 400, "InvalidParameterValue", "only a docdb instance")
	instance("i1", "aurora-mysql", "aurora").result(t, "CreateDBInstance")
	for i := 0; i < docdbInstancesPerCluster; i++ {
		instance(fmt.Sprintf("m%d", i), "docdb", "docs").result(t, "CreateDBInstance")
	}
	expectFault(t, instance("m99", "docdb", "docs"), 400, "InstanceQuotaExceeded")
	if n := h.rows("SELECT count(*) FROM aws_catalog_resources WHERE kind='dbInstance'"); n != docdbInstancesPerCluster+1 {
		t.Fatalf("refused creates stored rows: %d", n)
	}
	// An Aurora cluster follows the Aurora lifecycle, not DocumentDB's: the
	// DocumentDB stop rules do not apply to it.
	h.now = h.now.Add(docdbTransition())
	expectFault(t, h.docdb("StopDBCluster", "DBClusterIdentifier", "aurora"), 400, "InvalidDBClusterStateFault")
	expectRefusal(t, h.docdb("DeleteDBCluster", "DBClusterIdentifier", "aurora", "FinalDBSnapshotIdentifier", "f"), 400, "InvalidDBClusterStateFault", "still contains DB instances")
	h.docdb("DeleteDBInstance", "DBInstanceIdentifier", "i1", "SkipFinalSnapshot", "true").result(t, "DeleteDBInstance")
	h.docdb("DeleteDBCluster", "DBClusterIdentifier", "aurora", "SkipFinalSnapshot", "true").result(t, "DeleteDBCluster")
}

func TestDocDBInputRulesAreEnforced(t *testing.T) {
	h := newDocDBHarness(t)
	h.docdbReady("docs", "docs-1")
	for _, name := range []string{"1snap", "snap-", "sn--ap", "sn_ap", "has space", strings.Repeat("a", 64), "", "snäp"} {
		expectFault(t, h.docdb("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", name, "DBClusterIdentifier", "docs"), 400, "InvalidParameterValue")
	}
	h.docdb("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", strings.Repeat("a", 63), "DBClusterIdentifier", "docs").result(t, "CreateDBClusterSnapshot")
	expectFault(t, h.docdb("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "s", "DBClusterIdentifier", "missing"), 404, "DBClusterNotFoundFault")
	expectFault(t, h.docdb("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "s", "DBClusterIdentifier", "docs", "Tags.Tag.1.Key", "aws:x", "Tags.Tag.1.Value", "v"), 400, "InvalidParameterValue")
	expectFault(t, h.docdb("DescribeDBClusterSnapshots", "DBClusterIdentifier", "docs", "DBClusterSnapshotIdentifier", "s"), 400, "InvalidParameterValue")
	expectFault(t, h.docdb("DescribeDBClusterSnapshots", "SnapshotType", "awsbackup"), 400, "InvalidParameterValue")
	expectFault(t, h.docdb("DescribeDBClusterSnapshots", "MaxRecords", "19"), 400, "InvalidParameterValue")
	expectFault(t, h.docdb("DescribeDBClusterSnapshots", "DbClusterResourceId", "cluster-x"), 400, "InvalidParameterValue")
	h.docdb("DescribeDBClusterSnapshots", "IncludeShared", "true", "IncludePublic", "true").result(t, "DescribeDBClusterSnapshots")
	h.docdb("DeleteDBInstance", "DBInstanceIdentifier", "docs-1").result(t, "DeleteDBInstance")
	expectRefusal(t, h.docdb("DeleteDBCluster", "DBClusterIdentifier", "docs"), 400, "InvalidParameterValue", "FinalDBSnapshotIdentifier is required")
	expectRefusal(t, h.docdb("DeleteDBCluster", "DBClusterIdentifier", "docs", "SkipFinalSnapshot", "true", "FinalDBSnapshotIdentifier", "f"), 400, "InvalidParameterValue", "cannot be combined")
	expectFault(t, h.docdb("DeleteDBCluster", "DBClusterIdentifier", "docs", "FinalDBSnapshotIdentifier", "f--x"), 400, "InvalidParameterValue")
	expectFault(t, h.docdb("DeleteDBCluster", "DBClusterIdentifier", "docs", "FinalDBSnapshotIdentifier", strings.Repeat("a", 256)), 400, "InvalidParameterValue")
	expectFault(t, h.docdb("DeleteDBCluster", "DBClusterIdentifier", "docs", "FinalDBSnapshotIdentifier", strings.Repeat("a", 63)), 400, "DBClusterSnapshotAlreadyExistsFault")
	if h.docdbClusterStatus("docs") != "available" {
		t.Fatal("a refused delete removed the cluster")
	}
	h.docdb("DeleteDBCluster", "DBClusterIdentifier", "docs", "FinalDBSnapshotIdentifier", strings.Repeat("b", 255)).result(t, "DeleteDBCluster")
}

// TestDocDBSnapshotsHoldDocuments follows the databases of a cluster through a
// snapshot, its copy, two restores, a clone and a final snapshot.
func TestDocDBSnapshotsHoldDocuments(t *testing.T) {
	h := newDocDBHarness(t)
	h.docdbReady("docs", "docs-1")
	h.docdbReady("empty")
	h.docdb("ModifyDBCluster", "DBClusterIdentifier", "docs", "BackupRetentionPeriod", "9", "StorageType", "iopt1",
		"CopyTagsToSnapshot", "true", "EnableIAMDatabaseAuthentication", "true", "VpcSecurityGroupIds.VpcSecurityGroupId.1", "sg-0123456789abcdef0").result(t, "ModifyDBCluster")
	const owner = "(SELECT CASE kind WHEN 'dbCluster' THEN seq ELSE -seq END FROM aws_catalog_resources WHERE name=%s)"
	// Equal names, _ids and keys in two databases, and an empty collection.
	inject(t, h.db, fmt.Sprintf(`INSERT INTO aws_docdb_collections(id,owner,db,name) SELECT column1,`+owner+`,column2,column3 FROM (VALUES(1,'a','c'),(2,'b','c'),(3,'b','none'));
		INSERT INTO aws_docdb_indexes(id,collection,name,spec) VALUES(1,2,'i',x'01'),(2,2,'j',x'02'),(3,1,'i',x'03');
		INSERT INTO aws_docdb_documents(id,owner,collection,key,size,document) SELECT column1,`+owner+`,column2,column3,10,column4 FROM (VALUES(1,1,x'01',x'11'),(2,2,x'01',x'12'),(3,2,x'02',x'13'));
		INSERT INTO aws_docdb_keys(idx,key,document) VALUES(1,x'01',2),(1,x'02',3),(2,x'01',3),(3,x'01',1)`, "'docs'", "'docs'"))
	holds := func(name, want string) {
		t.Helper()
		var got string
		if err := h.db.QueryRow(fmt.Sprintf(`SELECT coalesce(group_concat(line,' '),'') FROM (SELECT c.db||c.name||coalesce(hex(d.key)||'='||hex(d.document)||d.size||'['||
			coalesce((SELECT group_concat(line,' ') FROM (SELECT i.name||hex(i.spec)||hex(k.key) AS line FROM aws_docdb_keys k JOIN aws_docdb_indexes i ON i.id=k.idx AND i.collection=c.id WHERE k.document=d.id ORDER BY 1)),'')||']','') AS line
			FROM aws_docdb_collections c LEFT JOIN aws_docdb_documents d ON d.collection=c.id AND d.owner=c.owner WHERE c.owner=`+owner+` ORDER BY 1)`, "?"), name).Scan(&got); err != nil || got != want {
			t.Fatalf("%s holds %s %v, want %s", name, got, err, want)
		}
	}
	const all, later = "ac01=1110[i0301] bc01=1210[i0101] bc02=1310[i0102 j0201] bnone", "ac01=1110[i0301] bc02=1310[i0102 j0201] bnone"
	holds("docs", all)
	arn := func(kind, name string) string { return "arn:aws:rds:us-east-1:000000000000:" + kind + ":" + name }
	restore := func(name, from string, extra ...string) queryReply {
		return h.docdb("RestoreDBClusterFromSnapshot", append([]string{"DBClusterIdentifier", name, "SnapshotIdentifier", from, "Engine", "docdb"}, extra...)...)
	}
	h.docdb("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "before", "DBClusterIdentifier", "docs", "Tags.Tag.1.Key", "k", "Tags.Tag.1.Value", "v").result(t, "CreateDBClusterSnapshot")
	inject(t, h.db, "DELETE FROM aws_docdb_documents WHERE id=2")
	expectFault(t, restore("back", "before"), 400, "InvalidDBClusterSnapshotStateFault")
	h.now = h.now.Add(docdbTransition())

	expectFault(t, restore("back", "before", "EngineVersion", "5.0.0"), 400, "InvalidParameterValue")
	expectFault(t, h.docdb("RestoreDBClusterFromSnapshot", "DBClusterIdentifier", "back", "SnapshotIdentifier", "before", "Engine", "neptune"), 400, "InvalidParameterValue")
	expectFault(t, h.docdb("RestoreDBClusterFromSnapshot", "DBClusterIdentifier", "back", "SnapshotIdentifier", "before", "Engine", "aurora-mysql"), 400, "InvalidParameterValue")
	for _, denied := range []string{"rds:RestoreDBClusterFromSnapshot " + arn("cluster-snapshot", "before"), "rds:RestoreDBClusterFromSnapshot " + arn("cluster", "back"), "rds:AddTagsToResource " + arn("cluster", "back")} {
		h.policy.deny = map[string]bool{denied: true}
		expectFault(t, restore("back", "before", "Tags.Tag.1.Key", "k", "Tags.Tag.1.Value", "v"), 403, "AccessDenied")
	}
	h.policy.deny = map[string]bool{}
	if back := restore("Back", "BEFORE").result(t, "RestoreDBClusterFromSnapshot").get("DBCluster"); nodeText(back, "Status") != "creating" || nodeText(back, "MasterUsername") != "admin1" ||
		nodeText(back, "BackupRetentionPeriod") != "9" || nodeText(back, "StorageType") != "" {
		t.Fatalf("restored %+v", back)
	}
	h.docdb("CopyDBClusterSnapshot", "SourceDBClusterSnapshotIdentifier", arn("cluster-snapshot", "before"), "TargetDBClusterSnapshotIdentifier", "copy", "CopyTags", "true").result(t, "CopyDBClusterSnapshot")
	h.docdb("DeleteDBClusterSnapshot", "DBClusterSnapshotIdentifier", "before").result(t, "DeleteDBClusterSnapshot")
	expectFault(t, restore("second", "copy"), 400, "InvalidDBClusterSnapshotStateFault")
	h.now = h.now.Add(docdbTransition())
	restore("second", "copy").result(t, "RestoreDBClusterFromSnapshot")
	holds("back", all)
	holds("second", all)
	holds("docs", later)

	clone := func(from string, extra ...string) queryReply {
		return h.docdb("RestoreDBClusterToPointInTime", append([]string{"DBClusterIdentifier", "twin", "SourceDBClusterIdentifier", from}, extra...)...)
	}
	latest := []string{"UseLatestRestorableTime", "true", "RestoreType", "copy-on-write"}
	expectRefusal(t, clone("docs", "RestoreToTime", "2026-11-06T12:00:00Z"), 400, "InvalidParameterValue", "keeps no earlier state")
	expectRefusal(t, clone("docs", append(latest, "RestoreToTime", "2026-11-06T12:00:00Z")...), 400, "InvalidParameterValue", "keeps no earlier state")
	expectFault(t, clone("docs", "UseLatestRestorableTime", "true", "RestoreType", "x"), 400, "InvalidParameterValue")
	expectFault(t, clone("missing", latest...), 404, "DBClusterNotFoundFault")
	expectRefusal(t, clone("empty", latest...), 400, "InvalidDBClusterStateFault", "no instance")
	h.policy.deny = map[string]bool{"rds:RestoreDBClusterToPointInTime " + arn("cluster", "docs"): true}
	expectFault(t, clone("docs", latest...), 403, "AccessDenied")
	h.policy.deny = map[string]bool{}
	if twin := clone("docs", latest...).result(t, "RestoreDBClusterToPointInTime").get("DBCluster"); nodeText(twin, "DBClusterIdentifier") != "twin" || nodeText(twin, "Engine") != "docdb" ||
		nodeText(twin, "Status") != "creating" || nodeText(twin, "BackupRetentionPeriod") != "9" ||
		nodeText(twin, "StorageType")+nodeText(twin, "CopyTagsToSnapshot")+nodeText(twin, "IAMDatabaseAuthenticationEnabled")+nodeText(twin, "VpcSecurityGroups", "VpcSecurityGroupMembership", "VpcSecurityGroupId") != "" {
		t.Fatalf("clone %+v", twin)
	}
	holds("twin", later)

	// Clusters and snapshots each have a limit, and what cannot be stored changes nothing.
	h.docdb("DeleteDBInstance", "DBInstanceIdentifier", "docs-1").result(t, "DeleteDBInstance")
	inject(t, h.db, "INSERT INTO aws_docdb_documents(id,owner,collection,key,size,document) VALUES(90,1<<40,-1,x'01',(64<<20)-60,x''),(91,-(1<<40),-1,x'02',(64<<20)-30,x'')")
	expectFault(t, restore("third", "copy"), 400, "StorageQuotaExceeded")
	expectFault(t, h.docdb("DeleteDBCluster", "DBClusterIdentifier", "docs", "FinalDBSnapshotIdentifier", "last"), 400, "SnapshotQuotaExceeded")
	holds("docs", later)
	inject(t, h.db, "DELETE FROM aws_docdb_documents WHERE id=91") // full clusters leave room for a snapshot
	inject(t, h.db, `UPDATE aws_catalog_resources SET document=json_set(document,'$.KmsKeyId','key-1') WHERE name='docs'`)
	expectFault(t, h.docdb("DeleteDBCluster", "DBClusterIdentifier", "docs", "FinalDBSnapshotIdentifier", "last"), 400, "KMSKeyNotAccessibleFault")
	h.engine.cfg.KMSKeyOrAlias = func(_ context.Context, _ *sql.Tx, _, key string) (string, bool, bool, error) {
		return key, true, true, nil
	}
	h.docdb("DeleteDBCluster", "DBClusterIdentifier", "docs", "FinalDBSnapshotIdentifier", "last").result(t, "DeleteDBCluster")
	holds("last", later)
	inject(t, h.db, "DELETE FROM aws_docdb_documents WHERE id=90")
	h.now = h.now.Add(docdbTransition())

	// A snapshot that an earlier release stored has none.
	inject(t, h.db, `UPDATE aws_catalog_resources SET document=json_remove(document,'$.SimulatorDocDBDocuments') WHERE name='last'`)
	expectRefusal(t, restore("third", "last"), 400, "InvalidDBClusterSnapshotStateFault", "no SQL data or documents")
	for _, name := range []string{"last", "copy"} {
		h.docdb("DeleteDBClusterSnapshot", "DBClusterSnapshotIdentifier", name).result(t, "DeleteDBClusterSnapshot")
	}
	for _, name := range []string{"back", "second", "twin"} {
		h.docdb("DeleteDBCluster", "DBClusterIdentifier", name, "SkipFinalSnapshot", "true").result(t, "DeleteDBCluster")
	}
	for _, table := range []string{"collections", "indexes", "documents", "keys"} {
		var left int
		if err := h.db.QueryRow("SELECT count(*) FROM aws_docdb_" + table).Scan(&left); err != nil || left != 0 {
			t.Fatal("deleted clusters and snapshots leave data:", table, left, err)
		}
	}
}

func TestDocDBSnapshotQuotaIsPerRegion(t *testing.T) {
	h := newDocDBHarness(t)
	h.docdbReady("docs")
	for i := 0; i < docdbSnapshotLimit; i++ {
		h.docdb("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", fmt.Sprintf("s%d", i), "DBClusterIdentifier", "docs").result(t, "CreateDBClusterSnapshot")
	}
	expectFault(t, h.docdb("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "over", "DBClusterIdentifier", "docs"), 400, "SnapshotQuotaExceeded")
	expectFault(t, h.docdb("DeleteDBCluster", "DBClusterIdentifier", "docs", "FinalDBSnapshotIdentifier", "over"), 400, "SnapshotQuotaExceeded")
	if h.docdbClusterStatus("docs") != "available" {
		t.Fatal("cluster deleted although its final snapshot failed")
	}
	// Pages of 20 with a Marker, in creation order.
	seen := map[string]bool{}
	marker := ""
	for page := 0; ; page++ {
		pairs := []string{"MaxRecords", "20"}
		if marker != "" {
			pairs = append(pairs, "Marker", marker)
		}
		result := h.docdb("DescribeDBClusterSnapshots", pairs...).result(t, "DescribeDBClusterSnapshots")
		for _, s := range result.get("DBClusterSnapshots").all("DBClusterSnapshot") {
			seen[nodeText(s, "DBClusterSnapshotIdentifier")] = true
		}
		if marker = nodeText(result, "Marker"); marker == "" {
			if page != 4 {
				t.Fatalf("pages %d", page)
			}
			break
		}
	}
	if len(seen) != docdbSnapshotLimit {
		t.Fatalf("listed %d", len(seen))
	}
	expectFault(t, h.docdb("DescribeDBClusterSnapshots", "Marker", "bogus"), 400, "InvalidParameterValue")
	// The other Region has its own quota and sees none of these.
	other := h.docdbIn("ap-northeast-1", "DescribeDBClusterSnapshots").result(t, "DescribeDBClusterSnapshots")
	if len(other.get("DBClusterSnapshots").all("DBClusterSnapshot")) != 0 {
		t.Fatal("snapshots leaked across Regions")
	}
	expectFault(t, h.docdbIn("ap-northeast-1", "CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "s1", "DBClusterIdentifier", "docs"), 404, "DBClusterNotFoundFault")
	expectFault(t, h.docdbIn("ap-northeast-1", "StopDBCluster", "DBClusterIdentifier", "docs"), 404, "DBClusterNotFoundFault")
	expectFault(t, h.docdbIn("ap-northeast-1", "DeleteDBClusterSnapshot", "DBClusterSnapshotIdentifier", "s1"), 404, "DBClusterSnapshotNotFoundFault")
}

func TestDocDBAuthorizationPrecedesDisclosureAndChange(t *testing.T) {
	h := newDocDBHarness(t)
	h.docdbReady("docs", "docs-1")
	h.docdb("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "keep", "DBClusterIdentifier", "docs").result(t, "CreateDBClusterSnapshot")
	h.now = h.now.Add(docdbTransition())
	cluster := "arn:aws:rds:us-east-1:000000000000:cluster:docs"
	snapshot := func(name string) string { return "arn:aws:rds:us-east-1:000000000000:cluster-snapshot:" + name }
	before := h.rows("SELECT count(*) FROM aws_catalog_resources")
	for _, c := range []struct {
		deny   string
		action string
		pairs  []string
	}{
		{"rds:CreateDBClusterSnapshot " + cluster, "CreateDBClusterSnapshot", []string{"DBClusterSnapshotIdentifier", "s2", "DBClusterIdentifier", "docs"}},
		{"rds:CreateDBClusterSnapshot " + snapshot("s2"), "CreateDBClusterSnapshot", []string{"DBClusterSnapshotIdentifier", "s2", "DBClusterIdentifier", "docs"}},
		{"rds:AddTagsToResource " + snapshot("s2"), "CreateDBClusterSnapshot", []string{"DBClusterSnapshotIdentifier", "s2", "DBClusterIdentifier", "docs", "Tags.Tag.1.Key", "k", "Tags.Tag.1.Value", "v"}},
		// A denied caller learns nothing about a cluster that does not exist.
		{"rds:CreateDBClusterSnapshot arn:aws:rds:us-east-1:000000000000:cluster:missing", "CreateDBClusterSnapshot", []string{"DBClusterSnapshotIdentifier", "s2", "DBClusterIdentifier", "missing"}},
		{"rds:StopDBCluster arn:aws:rds:us-east-1:000000000000:cluster:missing", "StopDBCluster", []string{"DBClusterIdentifier", "missing"}},
		{"rds:StopDBCluster " + cluster, "StopDBCluster", []string{"DBClusterIdentifier", "docs"}},
		{"rds:StartDBCluster " + cluster, "StartDBCluster", []string{"DBClusterIdentifier", "docs"}},
		{"rds:DeleteDBClusterSnapshot " + snapshot("keep"), "DeleteDBClusterSnapshot", []string{"DBClusterSnapshotIdentifier", "keep"}},
		{"rds:DeleteDBCluster " + cluster, "DeleteDBCluster", []string{"DBClusterIdentifier", "docs", "SkipFinalSnapshot", "true"}},
		{"rds:DeleteDBCluster " + snapshot("fin"), "DeleteDBCluster", []string{"DBClusterIdentifier", "docs", "FinalDBSnapshotIdentifier", "fin"}},
		{"rds:CreateDBClusterSnapshot " + cluster, "DeleteDBCluster", []string{"DBClusterIdentifier", "docs", "FinalDBSnapshotIdentifier", "fin"}},
		{"rds:CreateDBClusterSnapshot " + snapshot("fin"), "DeleteDBCluster", []string{"DBClusterIdentifier", "docs", "FinalDBSnapshotIdentifier", "fin"}},
	} {
		h.policy.deny = map[string]bool{c.deny: true}
		expectFault(t, h.docdb(c.action, c.pairs...), 403, "AccessDenied")
		if after := h.rows("SELECT count(*) FROM aws_catalog_resources"); after != before {
			t.Fatalf("denied %s changed state", c.deny)
		}
	}
	if h.docdbClusterStatus("docs") != "available" {
		t.Fatal("denied stop changed the cluster")
	}
	// Implicit deny is refused like an explicit one.
	h.policy.deny = map[string]bool{}
	h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if action == "rds:StopDBCluster" {
			return "implicit-deny", nil
		}
		return h.policy.authorize(ctx, principal, action, resource)
	}
	expectFault(t, h.docdb("StopDBCluster", "DBClusterIdentifier", "docs"), 403, "AccessDenied")
	h.policy.calls = nil
	h.docdb("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "s3", "DBClusterIdentifier", "docs", "Tags.Tag.1.Key", "k", "Tags.Tag.1.Value", "v").result(t, "CreateDBClusterSnapshot")
	want := []string{"simulator-admin rds:CreateDBClusterSnapshot " + cluster, "simulator-admin rds:CreateDBClusterSnapshot " + snapshot("s3"), "simulator-admin rds:AddTagsToResource " + snapshot("s3")}
	if fmt.Sprint(h.policy.calls) != fmt.Sprint(want) {
		t.Fatalf("calls %v", h.policy.calls)
	}
	h.policy.calls = nil
	h.docdb("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "s4", "DBClusterIdentifier", "docs").result(t, "CreateDBClusterSnapshot")
	if len(h.policy.calls) != 2 {
		t.Fatalf("untagged create checked %v", h.policy.calls)
	}
}

func TestDocDBStateSurvivesRestartAndOldRowsStayAsStored(t *testing.T) {
	h := newDocDBHarness(t)
	h.docdbReady("docs", "docs-1")
	h.docdb("StopDBCluster", "DBClusterIdentifier", "docs").result(t, "StopDBCluster")
	// A docdb cluster and instance exactly as the previous release stored them.
	inject(t, h.db,
		`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('rds','us-east-1','dbCluster','','legacy','legacy','arn:aws:rds:us-east-1:000000000000:cluster:legacy','{"ClusterCreateTime":"2026-11-01T00:00:00Z","DBClusterArn":"arn:aws:rds:us-east-1:000000000000:cluster:legacy","DBClusterIdentifier":"legacy","Engine":"docdb","Status":"creating"}','{}',900,1)`,
		`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('rds','us-east-1','dbInstance','','legacy-1','legacy-1','arn:aws:rds:us-east-1:000000000000:db:legacy-1','{"DBClusterIdentifier":"legacy","DBInstanceArn":"arn:aws:rds:us-east-1:000000000000:db:legacy-1","DBInstanceClass":"db.r6g.large","DBInstanceIdentifier":"legacy-1","DBInstanceStatus":"creating","Engine":"docdb","InstanceCreateTime":"2026-11-01T00:00:00Z"}','{}',901,1)`)
	// A new engine on the same database is a restart of the simulator.
	restarted := &harness{t: t, db: h.db, policy: &policy{deny: map[string]bool{}}, now: h.now.Add(docdbTransition())}
	engine, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: restarted.policy.authorize, Now: func() time.Time { return restarted.now }}, []*Service{rds})
	if err != nil {
		t.Fatal(err)
	}
	restarted.engine = engine
	if restarted.docdbClusterStatus("docs") != "stopped" || restarted.instanceStatus("docs-1") != "stopped" {
		t.Fatal("stop did not survive a restart")
	}
	if restarted.docdbClusterStatus("legacy") != "creating" || restarted.instanceStatus("legacy-1") != "creating" {
		t.Fatal("an old row was promoted")
	}
	described := restarted.docdb("DescribeDBClusters", "DBClusterIdentifier", "legacy").result(t, "DescribeDBClusters")
	if described.get("DBClusters", "DBCluster", "DBClusterMembers") != nil {
		t.Fatalf("legacy members %v", described)
	}
	// Old rows stay removable with the previous rules.
	restarted.docdb("DeleteDBInstance", "DBInstanceIdentifier", "legacy-1").result(t, "DeleteDBInstance")
	expectFault(t, restarted.docdb("StopDBCluster", "DBClusterIdentifier", "legacy"), 400, "InvalidDBClusterStateFault")
	restarted.docdb("DeleteDBCluster", "DBClusterIdentifier", "legacy", "SkipFinalSnapshot", "true").result(t, "DeleteDBCluster")
}

func TestDocDBDamagedLifecycleIsReportedNotGuessed(t *testing.T) {
	h := newDocDBHarness(t)
	h.docdbReady("docs", "docs-1")
	h.docdb("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "s1", "DBClusterIdentifier", "docs").result(t, "CreateDBClusterSnapshot")
	for _, damage := range []string{
		`UPDATE aws_catalog_resources SET document=json_set(document,'$.SimulatorDocDBState','melting') WHERE name='docs'`,
		`UPDATE aws_catalog_resources SET document=json_set(document,'$.SimulatorDocDBSince','yesterday') WHERE name='docs'`,
	} {
		inject(t, h.db, damage)
		for _, r := range []queryReply{h.docdb("DescribeDBClusters"), h.docdb("DescribeDBInstances", "DBInstanceIdentifier", "docs-1"),
			h.docdb("StopDBCluster", "DBClusterIdentifier", "docs"), h.docdb("ModifyDBInstance", "DBInstanceIdentifier", "docs-1", "PromotionTier", "1"),
			h.docdb("ModifyDBCluster", "DBClusterIdentifier", "docs", "BackupRetentionPeriod", "2"),
			h.docdb("CreateDBInstance", "DBInstanceIdentifier", "docs-2", "DBInstanceClass", "db.r6g.large", "Engine", "docdb", "DBClusterIdentifier", "docs")} {
			expectFault(t, r, 500, "InternalFailure")
		}
		inject(t, h.db, `UPDATE aws_catalog_resources SET document=json_set(document,'$.SimulatorDocDBState','creating','$.SimulatorDocDBSince','2026-11-06T12:00:00Z') WHERE name='docs'`)
	}
	inject(t, h.db, `UPDATE aws_catalog_resources SET document=json_set(document,'$.SimulatorDocDBState','lost') WHERE name='docs-1'`)
	expectFault(t, h.docdb("DescribeDBInstances", "DBInstanceIdentifier", "docs-1"), 500, "InternalFailure")
	if h.rows("SELECT count(*) FROM aws_catalog_resources WHERE name='docs-2'") != 0 {
		t.Fatal("an instance was added to a damaged cluster")
	}
	inject(t, h.db, `UPDATE aws_catalog_resources SET document=json_remove(document,'$.SimulatorDocDBSince') WHERE name='s1'`)
	expectFault(t, h.docdb("DescribeDBClusterSnapshots"), 500, "InternalFailure")
	expectFault(t, h.docdb("DeleteDBClusterSnapshot", "DBClusterSnapshotIdentifier", "s1"), 500, "InternalFailure")
	if h.rows("SELECT count(*) FROM aws_catalog_resources WHERE name='s1'") != 1 {
		t.Fatal("damaged snapshot removed")
	}
}

func TestDocDBConcurrentWritesNeverFailInternally(t *testing.T) {
	h := newDocDBHarness(t)
	h.docdbReady("docs", "docs-1")
	var wg sync.WaitGroup
	codes := make(chan string, 64)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var r queryReply
			switch i % 4 {
			case 0:
				r = h.docdb("StopDBCluster", "DBClusterIdentifier", "docs")
			case 1:
				r = h.docdb("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", fmt.Sprintf("c%d", i), "DBClusterIdentifier", "docs")
			case 2:
				r = h.docdb("ModifyDBCluster", "DBClusterIdentifier", "docs", "BackupRetentionPeriod", "2")
			default:
				r = h.docdb("CreateDBInstance", "DBInstanceIdentifier", fmt.Sprintf("n%d", i), "DBInstanceClass", "db.r6g.large", "Engine", "docdb", "DBClusterIdentifier", "docs")
			}
			codes <- fmt.Sprint(r.status)
		}(i)
	}
	wg.Wait()
	close(codes)
	for code := range codes {
		if code == "500" {
			t.Fatal("a concurrent write failed internally")
		}
	}
}

func TestDocDBUnboundOperationsStayUnimplemented(t *testing.T) {
	h := newDocDBHarness(t)
	for _, action := range []string{"FailoverDBCluster",
		"ModifyDBClusterSnapshotAttribute", "DescribeDBClusterSnapshotAttributes", "DescribeDBEngineVersions", "DescribeOrderableDBInstanceOptions",
		"CreateGlobalCluster", "CreateEventSubscription", "DescribePendingMaintenanceActions", "DescribeCertificates"} {
		expectFault(t, h.docdb(action, "DBClusterIdentifier", "x"), 501, "UnknownOperationException")
	}
}

func TestDocDBInstancesOfALegacyOrDeletedClusterKeepTheirOwnStatus(t *testing.T) {
	h := newDocDBHarness(t)
	// A docdb cluster as the previous release stored it: no lifecycle.
	inject(t, h.db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('rds','us-east-1','dbCluster','','legacy','legacy','arn:aws:rds:us-east-1:000000000000:cluster:legacy','{"ClusterCreateTime":"2026-11-01T00:00:00Z","DBClusterArn":"arn:aws:rds:us-east-1:000000000000:cluster:legacy","DBClusterIdentifier":"legacy","Engine":"docdb","Status":"creating"}','{}',900,1)`)
	h.docdb("CreateDBInstance", "DBInstanceIdentifier", "new-1", "DBInstanceClass", "db.r6g.large", "Engine", "docdb", "DBClusterIdentifier", "legacy").result(t, "CreateDBInstance")
	h.now = h.now.Add(docdbTransition())
	if h.instanceStatus("new-1") != "available" {
		t.Fatal("an instance of a legacy cluster did not follow its own lifecycle")
	}
	// The legacy cluster keeps the earlier delete rules, which do not track instances.
	h.docdb("DeleteDBCluster", "DBClusterIdentifier", "legacy", "SkipFinalSnapshot", "true").result(t, "DeleteDBCluster")
	if h.instanceStatus("new-1") != "available" {
		t.Fatal("an instance whose cluster is gone lost its status")
	}
	h.docdb("DeleteDBInstance", "DBInstanceIdentifier", "new-1").result(t, "DeleteDBInstance")
}

func TestDocDBSnapshotTagLimit(t *testing.T) {
	h := newDocDBHarness(t)
	h.docdbReady("docs")
	pairs := []string{"DBClusterSnapshotIdentifier", "tagged", "DBClusterIdentifier", "docs"}
	for i := 1; i <= maxTagsPerResource+1; i++ {
		pairs = append(pairs, fmt.Sprintf("Tags.Tag.%d.Key", i), fmt.Sprintf("k%d", i), fmt.Sprintf("Tags.Tag.%d.Value", i), "v")
	}
	expectRefusal(t, h.docdb("CreateDBClusterSnapshot", pairs...), 400, "InvalidParameterValue", "most 50 tags")
	h.docdb("CreateDBClusterSnapshot", pairs[:len(pairs)-4]...).result(t, "CreateDBClusterSnapshot")
}

func TestDocDBDeleteRefusesAClusterRecreatedAfterItWasRead(t *testing.T) {
	h := newDocDBHarness(t)
	h.docdbReady("docs")
	authorize := h.engine.cfg.Authorize
	swapped := false
	h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if action == "rds:CreateDBClusterSnapshot" && !swapped {
			swapped = true
			// Another request deletes the cluster and creates one under the same identifier.
			inject(t, h.db, `UPDATE aws_catalog_resources SET seq=seq+1000 WHERE name='docs' AND kind='dbCluster'`)
		}
		return authorize(ctx, principal, action, resource)
	}
	expectFault(t, h.docdb("DeleteDBCluster", "DBClusterIdentifier", "docs", "FinalDBSnapshotIdentifier", "final"), 404, "DBClusterNotFoundFault")
	if h.rows("SELECT count(*) FROM aws_catalog_resources WHERE name IN ('docs','final')") != 1 {
		t.Fatal("the recreated cluster was deleted or a snapshot was stored")
	}
}

func TestDocDBWritesAreAtomicUnderStorageFaults(t *testing.T) {
	start := time.Date(2026, 11, 6, 12, 0, 0, 345_000_000, time.UTC)
	for _, c := range []struct {
		name   string
		action string
		pairs  []string
	}{
		{"snapshot", "CreateDBClusterSnapshot", []string{"DBClusterSnapshotIdentifier", "s1", "DBClusterIdentifier", "docs", "Tags.Tag.1.Key", "k", "Tags.Tag.1.Value", "v"}},
		{"stop", "StopDBCluster", []string{"DBClusterIdentifier", "docs"}},
		{"instance", "CreateDBInstance", []string{"DBInstanceIdentifier", "docs-2", "DBInstanceClass", "db.r6g.large", "Engine", "docdb", "DBClusterIdentifier", "docs"}},
		{"modify", "ModifyDBCluster", []string{"DBClusterIdentifier", "docs", "BackupRetentionPeriod", "4"}},
		{"describe", "DescribeDBClusters", nil},
		{"other engine", "CreateDBInstance", []string{"DBInstanceIdentifier", "maria-1", "DBInstanceClass", "db.r6g.large", "Engine", "mariadb", "DBClusterIdentifier", "elsewhere"}},
		{"describe instance", "DescribeDBInstances", []string{"DBInstanceIdentifier", "docs-1"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: start}
				engine, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
					Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{rds})
				if err != nil {
					t.Fatal(err)
				}
				h.engine = engine
				h.docdbReady("docs", "docs-1")
				return func(ctx context.Context) error {
					form := url.Values{"Action": {c.action}, "Version": {"2014-10-31"}}
					for i := 0; i+1 < len(c.pairs); i += 2 {
						form.Add(c.pairs[i], c.pairs[i+1])
					}
					req := httptest.NewRequest("POST", "/", strings.NewReader(form.Encode())).WithContext(ctx)
					req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
					sign(req, "rds", "us-east-1")
					recorder := httptest.NewRecorder()
					engine.ServeHTTP(recorder, req)
					if recorder.Code != 200 {
						return fmt.Errorf("status %d: %s", recorder.Code, recorder.Body.String())
					}
					return nil
				}
			}
			sweepFaultsMode(t, faultAtomic, setup)
		})
	}
	t.Run("delete with final snapshot", func(t *testing.T) {
		sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
			h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: start}
			engine, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
				Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{rds})
			if err != nil {
				t.Fatal(err)
			}
			h.engine = engine
			h.docdbReady("docs")
			return func(ctx context.Context) error {
				req := httptest.NewRequest("POST", "/", strings.NewReader("Action=DeleteDBCluster&Version=2014-10-31&DBClusterIdentifier=docs&FinalDBSnapshotIdentifier=fin")).WithContext(ctx)
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
				sign(req, "rds", "us-east-1")
				recorder := httptest.NewRecorder()
				engine.ServeHTTP(recorder, req)
				if recorder.Code != 200 {
					return fmt.Errorf("status %d: %s", recorder.Code, recorder.Body.String())
				}
				return nil
			}
		})
	})
}
