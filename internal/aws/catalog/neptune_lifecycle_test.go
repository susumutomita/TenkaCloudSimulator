package catalog

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// The Neptune tests drive the RDS Query API the boto3 neptune client uses
// (Version 2014-10-31, signing name rds) with Engine neptune. The expected
// values are the words of the Neptune user guide and of its API reference.

const neptuneARN = "arn:aws:rds:us-east-1:000000000000:"

func (h *harness) neptuneCluster(name string, extra ...string) {
	h.t.Helper()
	h.docdb("CreateDBCluster", append([]string{"DBClusterIdentifier", name, "Engine", "neptune"}, extra...)...).result(h.t, "CreateDBCluster")
}

func (h *harness) neptuneInstance(name, cluster string, extra ...string) queryReply {
	h.t.Helper()
	return h.docdb("CreateDBInstance", append([]string{"DBInstanceIdentifier", name, "DBInstanceClass", "db.r6g.large", "Engine", "neptune", "DBClusterIdentifier", cluster}, extra...)...)
}

func (h *harness) after(d time.Duration) { h.now = h.now.Add(d) }

func (h *harness) snapshotTags(name string) string {
	h.t.Helper()
	var found []string
	list := h.docdb("ListTagsForResource", "ResourceName", neptuneARN+"cluster-snapshot:"+name).result(h.t, "ListTagsForResource").get("TagList")
	if list == nil {
		return ""
	}
	for _, tag := range list.all("Tag") {
		found = append(found, nodeText(tag, "Key")+"="+nodeText(tag, "Value"))
	}
	return strings.Join(found, " ")
}

func TestNeptuneClusterLifecycleOverTheWire(t *testing.T) {
	h := newDocDBHarness(t)
	h.neptuneCluster("Graph-1", "EngineVersion", "1.3.2.1", "EnableIAMDatabaseAuthentication", "true")
	h.neptuneInstance("graph-1-a", "GRAPH-1", "EngineVersion", "1.3.2.1").result(t, "CreateDBInstance")
	h.neptuneInstance("graph-1-b", "graph-1", "PromotionTier", "3").result(t, "CreateDBInstance")
	expectFault(t, h.docdb("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "early", "DBClusterIdentifier", "graph-1"), 400, "InvalidDBClusterStateFault")
	expectFault(t, h.docdb("StopDBCluster", "DBClusterIdentifier", "graph-1"), 400, "InvalidDBClusterStateFault")
	h.after(3*time.Second - time.Millisecond)
	if h.docdbClusterStatus("graph-1") != "creating" || h.instanceStatus("graph-1-a") != "creating" {
		t.Fatal("left creating early")
	}
	h.after(time.Millisecond)
	answer := h.docdb("DescribeDBClusters", "DBClusterIdentifier", "graph-1")
	described := answer.result(t, "DescribeDBClusters").get("DBClusters", "DBCluster")
	members := described.get("DBClusterMembers").all("DBClusterMember")
	if nodeText(described, "Status") != "available" || len(members) != 2 || nodeText(members[0], "DBInstanceIdentifier") != "graph-1-a" ||
		nodeText(members[0], "IsClusterWriter") != "true" || nodeText(members[1], "IsClusterWriter") != "false" || nodeText(members[1], "PromotionTier") != "3" {
		t.Fatalf("members %s", answer.raw)
	}
	for _, absent := range []string{"Simulator", "Endpoint", "<Port>"} {
		if strings.Contains(answer.raw, absent) {
			t.Fatalf("%s in %s", absent, answer.raw)
		}
	}

	// "You can restore it from a snapshot": a snapshot holds the configuration.
	taken := h.docdb("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "Before-Stop", "DBClusterIdentifier", "graph-1").result(t, "CreateDBClusterSnapshot").get("DBClusterSnapshot")
	for path, want := range map[string]string{"DBClusterSnapshotIdentifier": "before-stop", "DBClusterIdentifier": "graph-1", "Engine": "neptune", "EngineVersion": "1.3.2.1",
		"IAMDatabaseAuthenticationEnabled": "true", "SnapshotType": "manual", "Status": "creating", "DBClusterSnapshotArn": neptuneARN + "cluster-snapshot:before-stop"} {
		if got := nodeText(taken, path); got != want {
			t.Fatalf("snapshot %s = %q, want %q", path, got, want)
		}
	}
	expectFault(t, h.docdb("DeleteDBClusterSnapshot", "DBClusterSnapshotIdentifier", "before-stop"), 400, "InvalidDBClusterSnapshotStateFault")

	// "Stopping and starting an Amazon Neptune DB cluster".
	if got := nodeText(h.docdb("StopDBCluster", "DBClusterIdentifier", "GRAPH-1").result(t, "StopDBCluster"), "DBCluster", "Status"); got != "stopping" {
		t.Fatalf("stop answered %s", got)
	}
	h.after(3 * time.Second)
	if h.docdbClusterStatus("graph-1") != "stopped" || h.instanceStatus("graph-1-a") != "stopped" || h.instanceStatus("graph-1-b") != "stopped" {
		t.Fatal("the cluster and all its instances are not stopped")
	}
	for name, refused := range map[string]queryReply{
		"modify the cluster":   h.docdb("ModifyDBCluster", "DBClusterIdentifier", "graph-1", "BackupRetentionPeriod", "3"),
		"modify an instance":   h.docdb("ModifyDBInstance", "DBInstanceIdentifier", "graph-1-a", "PromotionTier", "2"),
		"add an instance":      h.neptuneInstance("graph-1-c", "graph-1"),
		"remove an instance":   h.docdb("DeleteDBInstance", "DBInstanceIdentifier", "graph-1-a"),
		"delete the cluster":   h.docdb("DeleteDBCluster", "DBClusterIdentifier", "graph-1", "SkipFinalSnapshot", "true"),
		"snapshot the cluster": h.docdb("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "while-stopped", "DBClusterIdentifier", "graph-1"),
		"stop it again":        h.docdb("StopDBCluster", "DBClusterIdentifier", "graph-1"),
	} {
		t.Run(name, func(t *testing.T) { expectFault(t, refused, 400, "InvalidDBClusterStateFault") })
	}
	if got := nodeText(h.docdb("StartDBCluster", "DBClusterIdentifier", "graph-1").result(t, "StartDBCluster"), "DBCluster", "Status"); got != "starting" {
		t.Fatalf("start answered %s", got)
	}
	expectFault(t, h.docdb("StartDBCluster", "DBClusterIdentifier", "graph-1"), 400, "InvalidDBClusterStateFault")
	h.after(3 * time.Second)
	if h.docdbClusterStatus("graph-1") != "available" || h.instanceStatus("graph-1-b") != "available" {
		t.Fatal("not started")
	}

	// "After seven days, Neptune automatically starts your DB cluster again".
	h.docdb("StopDBCluster", "DBClusterIdentifier", "graph-1").result(t, "StopDBCluster")
	h.after(3*time.Second + 7*24*time.Hour - time.Millisecond)
	if h.docdbClusterStatus("graph-1") != "stopped" {
		t.Fatal("started before seven days")
	}
	h.after(time.Millisecond)
	if h.docdbClusterStatus("graph-1") != "starting" {
		t.Fatal("not started again after seven days")
	}
	h.after(3 * time.Second)

	// No engine version is upgraded, of the cluster or of an instance.
	expectRefusal(t, h.docdb("ModifyDBCluster", "DBClusterIdentifier", "graph-1", "EngineVersion", "1.4.0.0"), 400, "InvalidParameterValue", "neptune")
	expectRefusal(t, h.docdb("ModifyDBInstance", "DBInstanceIdentifier", "graph-1-a", "EngineVersion", "1.4.0.0"), 400, "InvalidParameterValue", "neptune")
	h.docdb("ModifyDBCluster", "DBClusterIdentifier", "graph-1", "BackupRetentionPeriod", "3", "EngineVersion", "1.3.2.1").result(t, "ModifyDBCluster")

	// The instances first, then the cluster with a final snapshot.
	expectFault(t, h.docdb("DeleteDBCluster", "DBClusterIdentifier", "graph-1", "SkipFinalSnapshot", "true"), 400, "InvalidDBClusterStateFault")
	for _, name := range []string{"graph-1-a", "graph-1-b"} {
		h.docdb("DeleteDBInstance", "DBInstanceIdentifier", name).result(t, "DeleteDBInstance")
	}
	h.docdb("DeleteDBCluster", "DBClusterIdentifier", "graph-1", "FinalDBSnapshotIdentifier", "graph-1-final").result(t, "DeleteDBCluster")
	expectFault(t, h.docdb("DescribeDBClusters", "DBClusterIdentifier", "graph-1"), 404, "DBClusterNotFoundFault")
	h.after(3 * time.Second)
	for _, name := range []string{"before-stop", "graph-1-final"} {
		if h.docdbSnapshotStatus(name) != "available" {
			t.Fatalf("snapshot %s did not outlive its cluster", name)
		}
		h.docdb("DeleteDBClusterSnapshot", "DBClusterSnapshotIdentifier", name).result(t, "DeleteDBClusterSnapshot")
	}
	if n := h.rows("SELECT count(*) FROM aws_catalog_resources"); n != 0 {
		t.Fatalf("%d records left", n)
	}
}

func TestNeptuneInstancesJoinOnlyANeptuneCluster(t *testing.T) {
	h := newDocDBHarness(t)
	h.neptuneCluster("graph")
	h.docdb("CreateDBCluster", "DBClusterIdentifier", "docs", "Engine", "docdb").result(t, "CreateDBCluster")
	h.docdb("CreateDBCluster", "DBClusterIdentifier", "sql", "Engine", "aurora-mysql", "MasterUsername", "admin").result(t, "CreateDBCluster")
	h.docdb("CreateDBCluster", "DBClusterIdentifier", "plain", "Engine", "postgres").result(t, "CreateDBCluster")
	create := func(engine, cluster string) queryReply {
		pairs := []string{"DBInstanceIdentifier", "i1", "DBInstanceClass", "db.r6g.large", "Engine", engine}
		if cluster != "" {
			pairs = append(pairs, "DBClusterIdentifier", cluster)
		}
		return h.docdb("CreateDBInstance", pairs...)
	}
	expectRefusal(t, create("neptune", ""), 400, "InvalidParameterValue", "DBClusterIdentifier")
	expectFault(t, create("neptune", "nowhere"), 404, "DBClusterNotFoundFault")
	expectRefusal(t, create("neptune", "docs"), 400, "InvalidParameterValue", "only a docdb instance")
	expectFault(t, create("neptune", "sql"), 400, "InvalidParameterValue")
	expectRefusal(t, create("neptune", "plain"), 400, "InvalidParameterValue", "does not run the neptune engine")
	expectRefusal(t, create("docdb", "graph"), 400, "InvalidParameterValue", "only a neptune instance")
	expectRefusal(t, create("mariadb", "graph"), 400, "InvalidParameterValue", "only a neptune instance")
	expectFault(t, create("aurora-mysql", "graph"), 400, "InvalidParameterValue")
	if n := h.rows("SELECT count(*) FROM aws_catalog_resources WHERE kind='dbInstance'"); n != 0 {
		t.Fatalf("a refused create stored %d instances", n)
	}
	// "one primary DB instance and up to 15 Neptune reader instances".
	for i := 0; i < 16; i++ {
		h.neptuneInstance(fmt.Sprintf("g%d", i), "graph").result(t, "CreateDBInstance")
	}
	expectFault(t, h.neptuneInstance("g16", "graph"), 400, "InstanceQuotaExceeded")
}

func TestNeptuneInstancesJoinOnlyARunningCluster(t *testing.T) {
	h := newDocDBHarness(t)
	h.neptuneCluster("graph")
	h.neptuneInstance("g0", "graph").result(t, "CreateDBInstance")
	h.after(3 * time.Second)
	for _, step := range []struct{ op, phase string }{{"StopDBCluster", "stopping"}, {"", "stopped"}, {"StartDBCluster", "starting"}} {
		if step.op == "" {
			h.after(3 * time.Second)
		} else {
			h.docdb(step.op, "DBClusterIdentifier", "graph").result(t, step.op)
		}
		if got := h.docdbClusterStatus("graph"); got != step.phase {
			t.Fatalf("the cluster is %s, want %s", got, step.phase)
		}
		expectRefusal(t, h.neptuneInstance("g1", "graph"), 400, "InvalidDBClusterStateFault", "is "+step.phase)
	}
	h.after(3 * time.Second)
	h.neptuneInstance("g1", "graph").result(t, "CreateDBInstance")
}

func TestNeptuneClusterMembersAreThoseOfItsRegion(t *testing.T) {
	h := newDocDBHarness(t)
	const tokyo = "ap-northeast-1"
	for _, region := range []string{"us-east-1", tokyo} {
		h.docdbIn(region, "CreateDBCluster", "DBClusterIdentifier", "graph", "Engine", "neptune").result(t, "CreateDBCluster")
	}
	h.docdbIn(tokyo, "CreateDBInstance", "DBInstanceIdentifier", "g1", "DBInstanceClass", "db.r6g.large", "Engine", "neptune", "DBClusterIdentifier", "graph").result(t, "CreateDBInstance")
	h.after(3 * time.Second)
	expectFault(t, h.docdb("StopDBCluster", "DBClusterIdentifier", "graph"), 400, "InvalidDBInstanceState")
	expectFault(t, h.docdbIn(tokyo, "DeleteDBCluster", "DBClusterIdentifier", "graph", "SkipFinalSnapshot", "true"), 400, "InvalidDBClusterStateFault")
	h.docdb("DeleteDBCluster", "DBClusterIdentifier", "graph", "SkipFinalSnapshot", "true").result(t, "DeleteDBCluster")
	h.docdbIn(tokyo, "StopDBCluster", "DBClusterIdentifier", "graph").result(t, "StopDBCluster")
}

func TestNeptuneCreateInstanceNeedsTheClusterPermission(t *testing.T) {
	h := newDocDBHarness(t)
	h.neptuneCluster("graph")
	for _, cluster := range []string{"graph", "missing"} {
		h.policy.deny = map[string]bool{"rds:CreateDBInstance " + neptuneARN + "cluster:" + cluster: true}
		expectFault(t, h.neptuneInstance("g1", cluster), 403, "AccessDenied")
	}
	h.policy.deny = map[string]bool{"rds:StopDBCluster " + neptuneARN + "cluster:graph": true}
	h.neptuneInstance("g1", "graph").result(t, "CreateDBInstance")
	h.after(3 * time.Second)
	expectFault(t, h.docdb("StopDBCluster", "DBClusterIdentifier", "graph"), 403, "AccessDenied")
	if h.docdbClusterStatus("graph") != "available" {
		t.Fatal("a denied stop changed the cluster")
	}
}

func TestClusterTagsReachASnapshotOnlyWhenTheClusterCopiesThem(t *testing.T) {
	h := newDocDBHarness(t)
	h.neptuneCluster("copies", "CopyTagsToSnapshot", "true", "Tags.Tag.1.Key", "stage", "Tags.Tag.1.Value", "dev", "Tags.Tag.2.Key", "team", "Tags.Tag.2.Value", "a")
	h.neptuneCluster("keeps", "Tags.Tag.1.Key", "team", "Tags.Tag.1.Value", "a")
	h.after(3 * time.Second)
	// "If you … supply at least one tag to the CreateDBClusterSnapshot API
	// action, Neptune doesn't copy tags from the source".
	for _, c := range []struct {
		snapshot, cluster, want string
		tags                    []string
	}{
		{"s1", "copies", "stage=dev team=a", nil}, {"s2", "copies", "purpose=x", []string{"Tags.Tag.1.Key", "purpose", "Tags.Tag.1.Value", "x"}},
		{"s3", "keeps", "", nil}, {"s4", "keeps", "purpose=x", []string{"Tags.Tag.1.Key", "purpose", "Tags.Tag.1.Value", "x"}},
	} {
		h.docdb("CreateDBClusterSnapshot", append([]string{"DBClusterSnapshotIdentifier", c.snapshot, "DBClusterIdentifier", c.cluster}, c.tags...)...).result(t, "CreateDBClusterSnapshot")
		if got := h.snapshotTags(c.snapshot); got != c.want {
			t.Fatalf("%s has %q, want %q", c.snapshot, got, c.want)
		}
	}
	// The 50 tags of a request fit, because none is copied beside them.
	pairs := []string{"DBClusterSnapshotIdentifier", "full", "DBClusterIdentifier", "copies"}
	for i := 1; i <= 50; i++ {
		pairs = append(pairs, fmt.Sprintf("Tags.Tag.%d.Key", i), fmt.Sprintf("k%d", i), fmt.Sprintf("Tags.Tag.%d.Value", i), "v")
	}
	h.docdb("CreateDBClusterSnapshot", pairs...).result(t, "CreateDBClusterSnapshot")
	pairs[1] = "over"
	expectFault(t, h.docdb("CreateDBClusterSnapshot", append(pairs, "Tags.Tag.51.Key", "k51", "Tags.Tag.51.Value", "v")...), 400, "InvalidParameterValue")
	h.docdb("DeleteDBCluster", "DBClusterIdentifier", "copies", "FinalDBSnapshotIdentifier", "last").result(t, "DeleteDBCluster")
	if got := h.snapshotTags("last"); got != "stage=dev team=a" {
		t.Fatalf("the final snapshot has %q", got)
	}
}

// Records of an earlier release carry no lifecycle. An instance of that release
// may name a cluster identifier that a new cluster takes later.
func TestNeptuneRecordsOfAnEarlierReleaseStayAsStored(t *testing.T) {
	for engine, other := range map[string]string{"neptune": "docdb", "docdb": "neptune"} {
		t.Run(engine, func(t *testing.T) {
			h := newDocDBHarness(t)
			insert := func(kind, arn, name, document string) {
				inject(t, h.db, fmt.Sprintf(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('rds','us-east-1','%s','','%s','%s','%s','%s','{}',(SELECT coalesce(max(seq),0)+1 FROM aws_catalog_resources),1)`,
					kind, name, name, neptuneARN+arn+":"+name, document))
			}
			insert("dbCluster", "cluster", "old", `{"DBClusterIdentifier":"old","DBClusterArn":"`+neptuneARN+`cluster:old","Engine":"`+engine+`","Status":"creating"}`)
			insert("dbInstance", "db", "old-1", `{"DBInstanceIdentifier":"old-1","DBInstanceArn":"`+neptuneARN+`db:old-1","DBClusterIdentifier":"reused","Engine":"`+engine+`","DBInstanceStatus":"creating"}`)
			insert("dbInstance", "db", "stranger", `{"DBInstanceIdentifier":"stranger","DBInstanceArn":"`+neptuneARN+`db:stranger","DBClusterIdentifier":"reused","Engine":"`+other+`","DBInstanceStatus":"creating"}`)
			h.after(time.Hour)
			if h.docdbClusterStatus("old") != "creating" || h.instanceStatus("old-1") != "creating" {
				t.Fatal("an old record was promoted")
			}
			expectFault(t, h.docdb("StopDBCluster", "DBClusterIdentifier", "old"), 400, "InvalidDBClusterStateFault")
			expectFault(t, h.docdb("CreateDBClusterSnapshot", "DBClusterSnapshotIdentifier", "s", "DBClusterIdentifier", "old"), 400, "InvalidDBClusterStateFault")
			h.docdb("ModifyDBCluster", "DBClusterIdentifier", "old", "EngineVersion", "9").result(t, "ModifyDBCluster")

			h.docdb("CreateDBCluster", "DBClusterIdentifier", "reused", "Engine", engine).result(t, "CreateDBCluster")
			h.after(3 * time.Second)
			expectFault(t, h.docdb("StopDBCluster", "DBClusterIdentifier", "reused"), 400, "InvalidDBInstanceState")
			h.docdb("CreateDBInstance", "DBInstanceIdentifier", "new-1", "DBInstanceClass", "db.r6g.large", "Engine", engine, "DBClusterIdentifier", "reused").result(t, "CreateDBInstance")
			h.after(3 * time.Second)
			h.docdb("StopDBCluster", "DBClusterIdentifier", "reused").result(t, "StopDBCluster")
			if h.instanceStatus("old-1") != "creating" || h.instanceStatus("new-1") != "stopping" {
				t.Fatal("only the instance with a lifecycle follows the cluster")
			}
			// An instance of the other engine is no member, whatever it names.
			if raw := string(h.docdb("DescribeDBClusters", "DBClusterIdentifier", "reused").raw); !strings.Contains(raw, "old-1") || !strings.Contains(raw, "new-1") || strings.Contains(raw, "stranger") {
				t.Fatalf("members %s", raw)
			}
			h.docdb("DeleteDBInstance", "DBInstanceIdentifier", "old-1").result(t, "DeleteDBInstance")
			h.docdb("DeleteDBCluster", "DBClusterIdentifier", "old", "SkipFinalSnapshot", "true").result(t, "DeleteDBCluster")
		})
	}
}
