package catalog

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// listed returns one member of every element of a Describe result.
func (h *harness) listed(action, list, element, member string, pairs ...string) string {
	h.t.Helper()
	names := []string{}
	if found := h.query(action, pairs...).result(h.t, action).get(list); found != nil {
		for _, item := range found.all(element) {
			names = append(names, nodeText(item, member))
		}
	}
	return strings.Join(names, " ")
}

func filterPairs(filters ...string) []string {
	pairs := []string{}
	for i, filter := range filters {
		name, values, _ := strings.Cut(filter, "=")
		pairs = append(pairs, fmt.Sprintf("Filters.Filter.%d.Name", i+1), name)
		for j, value := range strings.Split(values, ",") {
			pairs = append(pairs, fmt.Sprintf("Filters.Filter.%d.Values.Value.%d", i+1, j+1), value)
		}
	}
	return pairs
}

// A DB parameter group returns the values its user changed and nothing else.
func TestRDSParameterValues(t *testing.T) {
	h := newHarness(t, rds)
	h.query("CreateDBParameterGroup", "DBParameterGroupName", "app", "DBParameterGroupFamily", "mysql8.0", "Description", "d").result(t, "CreateDBParameterGroup")
	set := func(pairs ...string) []string {
		args := []string{"DBParameterGroupName", "App"}
		for i := 0; i < len(pairs); i++ {
			member, value, _ := strings.Cut(pairs[i], "=")
			args = append(args, fmt.Sprintf("Parameters.Parameter.%d.%s", i/3+1, member), value)
		}
		return args
	}
	one := func(name, value string) []string {
		return []string{"ParameterName=" + name, "ParameterValue=" + value, "ApplyMethod=immediate"}
	}
	names := func(pairs ...string) string {
		t.Helper()
		return h.listed("DescribeDBParameters", "Parameters", "Parameter", "ParameterName", append([]string{"DBParameterGroupName", "app"}, pairs...)...)
	}
	if got := names(); got != "" {
		t.Fatalf("an unchanged group lists %q", got)
	}
	if got := nodeText(h.query("ModifyDBParameterGroup", set(slices.Concat(one("b", "1"), one("a", "2"))...)...).result(t, "ModifyDBParameterGroup"), "DBParameterGroupName"); got != "app" {
		t.Fatalf("the changed group is %q", got)
	}
	h.query("ModifyDBParameterGroup", set(one("b", "")...)...).result(t, "ModifyDBParameterGroup")
	parameter := h.query("DescribeDBParameters", append([]string{"DBParameterGroupName", "app", "Source", "user"}, filterPairs("parameter-name=b,c")...)...).result(t, "DescribeDBParameters").get("Parameters", "Parameter")
	for member, want := range map[string]string{"ParameterName": "b", "ParameterValue": "", "Source": "user", "ApplyMethod": "immediate", "Description": rdsParameterNote} {
		if got := nodeText(parameter, member); got != want {
			t.Fatalf("%s is %q, want %q", member, got, want)
		}
	}
	many := []string{}
	for i := range rdsParameterBatch + 1 {
		many = append(many, one(fmt.Sprint("p", 10+i), "x")...)
	}
	for _, refused := range [][]string{set(), set(many...), set(slices.Concat(one("a", "1"), one("a", "2"))...), set("ParameterName=a", "ParameterValue=1", "Description=d"),
		set("ParameterName=a", "ApplyMethod=immediate"), set("ParameterName=a", "ParameterValue=1"), set(one("a", strings.Repeat("x", rdsParameterValueLimit+1))...)} {
		expectFault(t, h.query("ModifyDBParameterGroup", refused...), 400, "InvalidParameterValue")
	}
	for _, source := range []string{"system", "engine-default"} {
		expectFault(t, h.query("DescribeDBParameters", "DBParameterGroupName", "app", "Source", source), 400, "InvalidParameterValue")
	}
	if got := names(); got != "a b" {
		t.Fatalf("after refused changes the group lists %q", got)
	}

	// A page belongs to the group as it was.
	h.query("ModifyDBParameterGroup", set(many[:3*rdsParameterBatch]...)...).result(t, "ModifyDBParameterGroup")
	marker := nodeText(h.query("DescribeDBParameters", "DBParameterGroupName", "app", "MaxRecords", "20").result(t, "DescribeDBParameters"), "Marker")
	if got := names("MaxRecords", "20", "Marker", marker); got != "p28 p29" {
		t.Fatalf("the second page lists %q", got)
	}
	reset := []string{"DBParameterGroupName", "app", "Parameters.Parameter.1.ParameterName", "a", "Parameters.Parameter.1.ApplyMethod", "pending-reboot"}
	h.query("ResetDBParameterGroup", reset...).result(t, "ResetDBParameterGroup")
	expectFault(t, h.query("DescribeDBParameters", "DBParameterGroupName", "app", "MaxRecords", "20", "Marker", marker), 400, "InvalidParameterValue")
	if got := names("Filters.Filter.1.Name", "parameter-name", "Filters.Filter.1.Values.Value.1", "a", "Filters.Filter.1.Values.Value.2", "b"); got != "b" {
		t.Fatalf("after the reset of a the group lists %q", got)
	}
	expectFault(t, h.query("ResetDBParameterGroup", append(reset, "ResetAllParameters", "true")...), 400, "InvalidParameterValue")
	expectFault(t, h.query("ResetDBParameterGroup", "DBParameterGroupName", "app", "ResetAllParameters", "false"), 400, "InvalidParameterValue")
	h.query("ResetDBParameterGroup", "DBParameterGroupName", "app").result(t, "ResetDBParameterGroup")
	if got := names(); got != "" {
		t.Fatalf("a group that was reset lists %q", got)
	}
	for _, action := range []string{"ModifyDBParameterGroup", "ResetDBParameterGroup", "DescribeDBParameters"} {
		pairs := []string{"DBParameterGroupName", "app"}
		if action == "ModifyDBParameterGroup" {
			pairs = set(one("a", "1")...)
		}
		denied := "rds:" + action + " arn:aws:rds:us-east-1:000000000000:pg:app"
		h.policy.deny[denied] = true
		expectFault(t, h.query(action, pairs...), 403, "AccessDenied")
		delete(h.policy.deny, denied)
		pairs[1] = "gone"
		expectFault(t, h.query(action, pairs...), 404, "DBParameterGroupNotFound")
	}
}

// Deletion protection holds an instance and a cluster of every kind until it is
// turned off, and is not taken over by a restore.
func TestRDSDeletionProtection(t *testing.T) {
	h := newHarness(t, rds)
	cluster := func(name, engine string) {
		h.query("CreateDBCluster", "DBClusterIdentifier", name, "Engine", engine, "MasterUsername", "dbadmin", "DeletionProtection", "true").result(t, "CreateDBCluster")
	}
	cluster("plain", "mysql")
	cluster("aurora", "aurora-mysql")
	cluster("doc", "docdb")
	h.query("CreateDBInstance", "DBInstanceIdentifier", "app", "DBInstanceClass", "db.t3.micro", "Engine", "mysql", "DeletionProtection", "true").result(t, "CreateDBInstance")
	member := []string{"DBInstanceIdentifier", "doc-1", "DBInstanceClass", "db.r6g.large", "Engine", "docdb", "DBClusterIdentifier", "doc"}
	expectFault(t, h.query("CreateDBInstance", append(member, "DeletionProtection", "true")...), 400, "InvalidParameterValue")
	h.query("CreateDBInstance", member...).result(t, "CreateDBInstance")
	h.now = h.now.Add(docdbTransition())
	expectFault(t, h.query("ModifyDBInstance", "DBInstanceIdentifier", "doc-1", "DeletionProtection", "true"), 400, "InvalidParameterValue")
	expectFault(t, h.query("DeleteDBCluster", "DBClusterIdentifier", "doc", "SkipFinalSnapshot", "true"), 400, "InvalidParameterCombination")
	// The instances of a protected cluster can be deleted.
	h.query("DeleteDBInstance", "DBInstanceIdentifier", "doc-1").result(t, "DeleteDBInstance")

	h.query("RestoreDBClusterToPointInTime", "DBClusterIdentifier", "doc-2", "SourceDBClusterIdentifier", "doc", "UseLatestRestorableTime", "true").result(t, "RestoreDBClusterToPointInTime")
	h.now = h.now.Add(docdbTransition())
	h.query("DeleteDBCluster", "DBClusterIdentifier", "doc-2", "SkipFinalSnapshot", "true").result(t, "DeleteDBCluster")

	for _, name := range []string{"plain", "aurora", "doc"} {
		expectFault(t, h.query("DeleteDBCluster", "DBClusterIdentifier", name, "SkipFinalSnapshot", "true"), 400, "InvalidParameterCombination")
		if got := h.listed("DescribeDBClusters", "DBClusters", "DBCluster", "DeletionProtection", "DBClusterIdentifier", name); got != "true" {
			t.Fatalf("the protection of %s is %q", name, got)
		}
		h.query("ModifyDBCluster", "DBClusterIdentifier", name, "DeletionProtection", "false").result(t, "ModifyDBCluster")
		h.query("DeleteDBCluster", "DBClusterIdentifier", name, "SkipFinalSnapshot", "true").result(t, "DeleteDBCluster")
	}
	expectFault(t, h.query("DeleteDBInstance", "DBInstanceIdentifier", "app", "FinalDBSnapshotIdentifier", "last"), 400, "InvalidParameterCombination")
	expectFault(t, h.query("DescribeDBSnapshots", "DBSnapshotIdentifier", "last"), 404, "DBSnapshotNotFound")
	h.query("ModifyDBInstance", "DBInstanceIdentifier", "app", "DeletionProtection", "false").result(t, "ModifyDBInstance")
	h.query("DeleteDBInstance", "DBInstanceIdentifier", "app").result(t, "DeleteDBInstance")
}

// A renamed instance keeps its tags, its place in its cluster and, through its
// resource identifier, its snapshots, while its old name becomes free.
func TestRDSRenameAndFilters(t *testing.T) {
	h := newHarness(t, rds)
	arn := func(name string) string { return "arn:aws:rds:us-east-1:000000000000:db:" + name }
	create := func(name string, pairs ...string) string {
		reply := h.query("CreateDBInstance", append([]string{"DBInstanceIdentifier", name, "DBInstanceClass", "db.t3.micro"}, pairs...)...)
		return nodeText(reply.result(t, "CreateDBInstance"), "DBInstance", "DbiResourceId")
	}
	rename := func(from, to string, extra ...string) queryReply {
		return h.query("ModifyDBInstance", append([]string{"DBInstanceIdentifier", from, "NewDBInstanceIdentifier", to}, extra...)...)
	}
	now := []string{"ApplyImmediately", "true"}
	resource := create("app", "Engine", "mysql", "Tags.Tag.1.Key", "team", "Tags.Tag.1.Value", "a")
	create("other", "Engine", "postgres")
	h.query("CreateDBSnapshot", "DBInstanceIdentifier", "app", "DBSnapshotIdentifier", "s").result(t, "CreateDBSnapshot")

	expectFault(t, rename("app", "new"), 400, "InvalidParameterValue")
	expectFault(t, rename("app", "new-", now...), 400, "InvalidParameterValue")
	expectFault(t, rename("app", "other", now...), 400, "DBInstanceAlreadyExists")
	expectFault(t, rename("app", "APP", now...), 400, "DBInstanceAlreadyExists")
	h.policy.deny["rds:ModifyDBInstance "+arn("new")] = true
	expectFault(t, rename("app", "new", now...), 403, "AccessDenied")
	delete(h.policy.deny, "rds:ModifyDBInstance "+arn("new"))
	renamed := rename("app", "New", now...).result(t, "ModifyDBInstance").get("DBInstance")
	if nodeText(renamed, "DBInstanceIdentifier") != "new" || nodeText(renamed, "DBInstanceArn") != arn("new") || nodeText(renamed, "DbiResourceId") != resource || nodeText(renamed, "DBInstanceStatus") != "creating" {
		t.Fatalf("renamed instance: %+v", renamed)
	}
	expectFault(t, h.query("DescribeDBInstances", "DBInstanceIdentifier", "app"), 404, "DBInstanceNotFound")
	if got := h.listed("ListTagsForResource", "TagList", "Tag", "Value", "ResourceName", arn("new")); got != "a" {
		t.Fatalf("the renamed instance has the tags %q", got)
	}
	// Another instance takes the free name; the snapshot still leads to its own.
	if create("app", "Engine", "mysql") == resource {
		t.Fatal("two instances share a resource identifier")
	}
	for _, pairs := range [][]string{{"DbiResourceId", resource}, filterPairs("dbi-resource-id=" + resource), filterPairs("db-instance-id="+arn("app"), "engine=mysql"), {"DBInstanceIdentifier", "app"}} {
		if got := h.listed("DescribeDBSnapshots", "DBSnapshots", "DBSnapshot", "DBSnapshotIdentifier", pairs...); got != "s" {
			t.Fatalf("%v lists the snapshots %q", pairs, got)
		}
	}

	// The first instance of a cluster stays its writer and is rebooted.
	h.query("CreateDBCluster", "DBClusterIdentifier", "c", "Engine", "aurora-mysql", "MasterUsername", "dbadmin").result(t, "CreateDBCluster")
	create("c-1", "Engine", "aurora-mysql", "DBClusterIdentifier", "c")
	create("c-2", "Engine", "aurora-mysql", "DBClusterIdentifier", "c")
	expectFault(t, rename("c-1", "z", now...), 400, "InvalidDBInstanceState")
	h.now = h.now.Add(auroraTransition)
	if got := nodeText(rename("c-1", "z", now...).result(t, "ModifyDBInstance"), "DBInstance", "DBInstanceStatus"); got != "rebooting" {
		t.Fatalf("a renamed Aurora instance is %q", got)
	}
	writer := h.query("DescribeDBClusters", "DBClusterIdentifier", "c").result(t, "DescribeDBClusters").get("DBClusters", "DBCluster", "DBClusterMembers", "DBClusterMember")
	if nodeText(writer, "DBInstanceIdentifier") != "z" || nodeText(writer, "IsClusterWriter") != "true" {
		t.Fatalf("the first member is %+v", writer)
	}

	for want, filters := range map[string][]string{
		"other":               {"engine=postgres"},
		"new app":             {"db-instance-id=new," + arn("app") + ",OTHER"},
		"z c-2":               {"db-cluster-id=arn:aws:rds:us-east-1:000000000000:cluster:c"},
		"c-2":                 {"db-cluster-id=c", "db-instance-id=c-2,new"},
		"":                    {"db-instance-id=arn:aws:rds:eu-west-1:000000000000:db:new"},
		"new other app z c-2": {"engine=mysql,postgres,aurora-mysql"},
	} {
		if got := h.listed("DescribeDBInstances", "DBInstances", "DBInstance", "DBInstanceIdentifier", filterPairs(filters...)...); got != want {
			t.Fatalf("%v lists %q, want %q", filters, got, want)
		}
	}
	// A named instance that a filter leaves out is not reported as missing.
	if got := h.listed("DescribeDBInstances", "DBInstances", "DBInstance", "DBInstanceIdentifier", append(filterPairs("engine=postgres"), "DBInstanceIdentifier", "new")...); got != "" {
		t.Fatalf("a filter kept %q", got)
	}
	if got := h.listed("DescribeDBClusters", "DBClusters", "DBCluster", "DBClusterIdentifier", filterPairs("db-cluster-id=c", "engine=aurora-mysql")...); got != "c" {
		t.Fatalf("the cluster filters list %q", got)
	}
	expectFault(t, h.query("DescribeDBInstances", filterPairs("domain=d-1")...), 400, "InvalidParameterValue")
	expectFault(t, h.query("DescribeDBInstances", "Filters.Filter.1.Name", "engine"), 400, "InvalidParameterValue")
}

// DescribeEvents tells what happened to the resources, no earlier than it did.
func TestRDSEvents(t *testing.T) {
	h := newHarness(t, rds)
	h.now = h.now.Truncate(time.Second)
	begin := h.now
	events := func(pairs ...string) string {
		t.Helper()
		seen := []string{}
		if found := h.query("DescribeEvents", pairs...).result(t, "DescribeEvents").get("Events"); found != nil {
			for _, event := range found.all("Event") {
				seen = append(seen, nodeText(event, "SourceIdentifier")+": "+nodeText(event, "Message"))
			}
		}
		return strings.Join(seen, "\n")
	}
	check := func(want string, pairs ...string) {
		t.Helper()
		if got := events(pairs...); got != want {
			t.Fatalf("%v lists\n%s\nwant\n%s", pairs, got, want)
		}
	}
	h.query("CreateDBParameterGroup", "DBParameterGroupName", "p", "DBParameterGroupFamily", "mysql8.0", "Description", "d").result(t, "CreateDBParameterGroup")
	h.query("ModifyDBParameterGroup", "DBParameterGroupName", "p", "Parameters.Parameter.1.ParameterName", "max_connections", "Parameters.Parameter.1.ParameterValue", "100%d", "Parameters.Parameter.1.ApplyMethod", "immediate").result(t, "ModifyDBParameterGroup")
	h.query("CreateDBInstance", "DBInstanceIdentifier", "app", "DBInstanceClass", "db.t3.micro", "Engine", "mysql").result(t, "CreateDBInstance")
	h.query("CreateDBCluster", "DBClusterIdentifier", "c", "Engine", "aurora-mysql", "MasterUsername", "dbadmin").result(t, "CreateDBCluster")
	h.query("CreateDBInstance", "DBInstanceIdentifier", "c-1", "DBInstanceClass", "db.r6g.large", "Engine", "aurora-mysql", "DBClusterIdentifier", "c").result(t, "CreateDBInstance")
	first := "p: Updated parameter max_connections to 100%d with apply method immediate."
	check(first)
	h.now = h.now.Add(auroraTransition)
	check(first + "\nc: DB cluster created.\nc-1: DB instance created.")
	event := h.query("DescribeEvents", "SourceType", "db-instance", "SourceIdentifier", "C-1").result(t, "DescribeEvents").get("Events", "Event")
	if nodeText(event, "SourceArn") != "arn:aws:rds:us-east-1:000000000000:db:c-1" || nodeText(event, "SourceType") != "db-instance" ||
		nodeText(event, "EventCategories", "EventCategory") != "creation" || nodeText(event, "Date") != h.now.UTC().Format("2006-01-02T15:04:05.000Z") {
		t.Fatalf("event: %+v", event)
	}
	h.query("ModifyDBInstance", "DBInstanceIdentifier", "c-1", "NewDBInstanceIdentifier", "c-2", "ApplyImmediately", "true").result(t, "ModifyDBInstance")
	h.query("StopDBInstance", "DBInstanceIdentifier", "app", "DBSnapshotIdentifier", "s").result(t, "StopDBInstance")
	h.now = h.now.Add(rdsSnapshotTransition)
	check("s: Creating manual snapshot.\ns: Manual snapshot created.", "SourceType", "db-snapshot", "EventCategories.EventCategory.1", "creation")
	check("c-2: DB instance shutdown.\nc-2: DB instance restarted.", "EventCategories.EventCategory.1", "availability")
	h.now = h.now.Add(time.Second)
	h.query("RestoreDBInstanceFromDBSnapshot", "DBInstanceIdentifier", "back", "DBSnapshotIdentifier", "s").result(t, "RestoreDBInstanceFromDBSnapshot")
	h.query("DeleteDBSnapshot", "DBSnapshotIdentifier", "s").result(t, "DeleteDBSnapshot")
	check("s: Restored from snapshot s.\ns: Deleted user snapshot.", "StartTime", h.now.UTC().Format(time.RFC3339))

	// A start or a delete takes back the start that the stop had announced.
	stopped, due := "app: DB instance stopped.", "app: DB instance is being started due to it exceeding the maximum allowed time being stopped."
	app := []string{"SourceType", "db-instance", "SourceIdentifier", "app", "Duration", "20160"}
	h.query("StartDBInstance", "DBInstanceIdentifier", "app").result(t, "StartDBInstance")
	h.now = h.now.Add(rdsStopLimit)
	check(stopped, app...)
	h.query("StopDBInstance", "DBInstanceIdentifier", "app").result(t, "StopDBInstance")
	h.now = h.now.Add(rdsStopLimit)
	check(stopped+"\n"+due, app...)
	check("", "Duration", "20160", "EndTime", begin.Format(time.RFC3339), "SourceType", "db-cluster")

	// The oldest events go at the limit and after 14 days.
	h.query("DeleteDBInstance", "DBInstanceIdentifier", "app").result(t, "DeleteDBInstance")
	if _, err := h.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
		INSERT INTO aws_rds_events(region,at_ms,arn,source_type,source,category,message) SELECT 'us-east-1',?,'a','db-parameter-group','p','configuration change',i FROM n`,
		rdsEventLimit, h.now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	h.query("ModifyDBParameterGroup", "DBParameterGroupName", "p", "Parameters.Parameter.1.ParameterName", "n", "Parameters.Parameter.1.ParameterValue", "v", "Parameters.Parameter.1.ApplyMethod", "immediate").result(t, "ModifyDBParameterGroup")
	var kept int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_rds_events").Scan(&kept); err != nil || kept != rdsEventLimit {
		t.Fatalf("%d events are kept, %v", kept, err)
	}
	marker := nodeText(h.query("DescribeEvents", "MaxRecords", "20").result(t, "DescribeEvents"), "Marker")
	if second := events("Marker", marker); !strings.HasPrefix(second, "p: 22\n") || strings.Count(second, "\n") != 99 {
		t.Fatalf("the second page lists\n%s", second)
	}
	h.now = h.now.Add(rdsEventWindow + time.Second)
	check("", "StartTime", begin.Format(time.RFC3339))

	for _, refused := range [][]string{{"SourceIdentifier", "app"}, {"Duration", "0"}, {"Duration", "20161"}, {"Duration", "5", "StartTime", begin.Format(time.RFC3339)}, {"SourceType", "db"}, filterPairs("engine=docdb"),
		{"StartTime", h.now.Format(time.RFC3339), "EndTime", begin.Format(time.RFC3339)}, {"Marker", strings.Repeat("0", 32)}} {
		expectFault(t, h.query("DescribeEvents", refused...), 400, "InvalidParameterValue")
	}
	h.policy.deny["rds:DescribeEvents *"] = true
	expectFault(t, h.query("DescribeEvents"), 403, "AccessDenied")
}
