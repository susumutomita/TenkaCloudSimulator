package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const cacheStep = elastiCacheTransitionMS * time.Millisecond

// cacheIn sends one ElastiCache Action signed for a Region.
func (h *harness) cacheIn(region, action string, pairs ...string) queryReply {
	h.t.Helper()
	form := url.Values{"Action": {action}, "Version": {"2015-02-02"}}
	for i := 0; i+1 < len(pairs); i += 2 {
		form.Add(pairs[i], pairs[i+1])
	}
	req := httptest.NewRequest("POST", "/", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	sign(req, "elasticache", region)
	return h.send(req)
}

// cacheLab starts ElastiCache on a clock with non-zero milliseconds.
func cacheLab(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, elastiCache)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	return h
}

func (h *harness) cacheCluster(id string, extra ...string) {
	h.t.Helper()
	h.cache("CreateCacheCluster", append([]string{"CacheClusterId", id, "Engine", "valkey", "CacheNodeType", "cache.t3.micro", "NumCacheNodes", "1"}, extra...)...).result(h.t, "CreateCacheCluster")
}

func (h *harness) cacheGroup(id string, extra ...string) {
	h.t.Helper()
	h.cache("CreateReplicationGroup", append([]string{"ReplicationGroupId", id, "ReplicationGroupDescription", "group " + id, "Engine", "redis"}, extra...)...).result(h.t, "CreateReplicationGroup")
}

func (h *harness) clusterStatus(id string) string {
	h.t.Helper()
	return nodeText(h.cache("DescribeCacheClusters", "CacheClusterId", id).result(h.t, "DescribeCacheClusters").get("CacheClusters", "CacheCluster"), "CacheClusterStatus")
}

func (h *harness) groupStatus(id string) string {
	h.t.Helper()
	return nodeText(h.cache("DescribeReplicationGroups", "ReplicationGroupId", id).result(h.t, "DescribeReplicationGroups").get("ReplicationGroups", "ReplicationGroup"), "Status")
}

func (h *harness) snapshotStatus(name string) string {
	h.t.Helper()
	return nodeText(h.cache("DescribeSnapshots", "SnapshotName", name).result(h.t, "DescribeSnapshots").get("Snapshots", "Snapshot"), "SnapshotStatus")
}

// cacheRows returns every ElastiCache row as one comparable text.
func (h *harness) cacheRows() string {
	h.t.Helper()
	rows, err := h.db.Query("SELECT arn||' '||document||' '||tags||' '||generation FROM aws_catalog_resources WHERE service='elasticache' ORDER BY arn")
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			h.t.Fatal(err)
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// unchanged runs a refused request and requires every row to stay as it was.
func (h *harness) unchanged(r func() queryReply, status int, code string) {
	h.t.Helper()
	before := h.cacheRows()
	expectFault(h.t, r(), status, code)
	if after := h.cacheRows(); after != before {
		h.t.Fatalf("a refused request changed state:\n%s\n--\n%s", before, after)
	}
}

func TestElastiCacheStatusFollowsTheEngineClock(t *testing.T) {
	h := cacheLab(t)
	h.cacheCluster("c1")
	h.cacheGroup("g1")
	if h.clusterStatus("c1") != "creating" || h.groupStatus("g1") != "creating" {
		t.Fatal("a new cluster and group must be creating")
	}
	h.now = h.now.Add(cacheStep - time.Millisecond)
	if h.clusterStatus("c1") != "creating" || h.groupStatus("g1") != "creating" {
		t.Fatal("creating must last the whole transition")
	}
	// Every write that needs an available resource is refused and changes nothing.
	h.unchanged(func() queryReply {
		return h.cache("ModifyCacheCluster", "CacheClusterId", "c1", "SnapshotRetentionLimit", "1")
	}, 400, "InvalidCacheClusterState")
	h.unchanged(func() queryReply { return h.cache("DeleteCacheCluster", "CacheClusterId", "c1") }, 400, "InvalidCacheClusterState")
	h.unchanged(func() queryReply { return h.cache("CreateSnapshot", "CacheClusterId", "c1", "SnapshotName", "early") }, 400, "InvalidCacheClusterState")
	h.unchanged(func() queryReply {
		return h.cache("ModifyReplicationGroup", "ReplicationGroupId", "g1", "ReplicationGroupDescription", "x")
	}, 400, "InvalidReplicationGroupState")
	h.unchanged(func() queryReply { return h.cache("DeleteReplicationGroup", "ReplicationGroupId", "g1") }, 400, "InvalidReplicationGroupState")
	h.unchanged(func() queryReply {
		return h.cache("CreateSnapshot", "ReplicationGroupId", "g1", "SnapshotName", "early")
	}, 400, "InvalidReplicationGroupState")
	h.now = h.now.Add(time.Millisecond)
	if h.clusterStatus("c1") != "available" || h.groupStatus("g1") != "available" {
		t.Fatal("the transition must end after the stated time")
	}

	modified := h.cache("ModifyCacheCluster", "CacheClusterId", "C1", "SnapshotRetentionLimit", "4").result(t, "ModifyCacheCluster").get("CacheCluster")
	if nodeText(modified, "CacheClusterStatus") != "modifying" || nodeText(modified, "SnapshotRetentionLimit") != "4" {
		t.Fatalf("modify %v", modified)
	}
	h.unchanged(func() queryReply {
		return h.cache("ModifyCacheCluster", "CacheClusterId", "c1", "SnapshotRetentionLimit", "5")
	}, 400, "InvalidCacheClusterState")
	h.now = h.now.Add(cacheStep - time.Millisecond)
	if h.clusterStatus("c1") != "modifying" {
		t.Fatal("modifying must last the whole transition")
	}
	h.now = h.now.Add(time.Millisecond)
	if h.clusterStatus("c1") != "available" {
		t.Fatal("modifying must end")
	}
	// A second period behaves like the first, and so does a far later time.
	h.cache("ModifyReplicationGroup", "ReplicationGroupId", "g1", "ReplicationGroupDescription", "second").result(t, "ModifyReplicationGroup")
	if h.groupStatus("g1") != "modifying" {
		t.Fatal("a modified group must be modifying")
	}
	h.now = h.now.Add(cacheStep)
	h.cache("ModifyReplicationGroup", "ReplicationGroupId", "g1", "ReplicationGroupDescription", "third").result(t, "ModifyReplicationGroup")
	if h.groupStatus("g1") != "modifying" {
		t.Fatal("a second modification must be modifying again")
	}
	h.now = h.now.Add(1000 * time.Hour)
	if h.clusterStatus("c1") != "available" || h.groupStatus("g1") != "available" {
		t.Fatal("nothing changes state without a request")
	}
}

func TestElastiCacheSnapshotLifecycleOverTheWire(t *testing.T) {
	h := cacheLab(t)
	h.cacheCluster("src", "EngineVersion", "8.0", "CacheParameterGroupName", "Params", "CacheSubnetGroupName", "Nets", "SnapshotRetentionLimit", "2",
		"SnapshotWindow", "05:00-06:00", "PreferredMaintenanceWindow", "sun:23:00-mon:01:30", "NotificationTopicArn", "arn:aws:sns:us-east-1:000000000000:alerts",
		"AutoMinorVersionUpgrade", "true", "PreferredAvailabilityZone", "us-east-1a")
	h.cacheGroup("grp", "CacheNodeType", "cache.r7g.large", "AutomaticFailoverEnabled", "true", "DataTieringEnabled", "false", "SnapshotRetentionLimit", "1")
	created := h.now
	h.now = h.now.Add(cacheStep)

	taken := h.cache("CreateSnapshot", "CacheClusterId", "SRC", "SnapshotName", "Nightly-1", "Tags.Tag.1.Key", "team", "Tags.Tag.1.Value", "a")
	noConnection(t, taken)
	snapshot := taken.result(t, "CreateSnapshot").get("Snapshot")
	for path, want := range map[string]string{
		"SnapshotName": "Nightly-1", "SnapshotStatus": "creating", "SnapshotSource": "manual", "CacheClusterId": "src", "Engine": "valkey", "EngineVersion": "8.0",
		"CacheNodeType": "cache.t3.micro", "NumCacheNodes": "1", "CacheParameterGroupName": "params", "CacheSubnetGroupName": "nets", "SnapshotRetentionLimit": "2",
		"SnapshotWindow": "05:00-06:00", "PreferredMaintenanceWindow": "sun:23:00-mon:01:30", "TopicArn": "arn:aws:sns:us-east-1:000000000000:alerts",
		"AutoMinorVersionUpgrade": "true", "PreferredAvailabilityZone": "us-east-1a", "ARN": "arn:aws:elasticache:us-east-1:000000000000:snapshot:Nightly-1",
		// A Query timestamp is ISO 8601 text with milliseconds.
		"CacheClusterCreateTime": created.Format("2006-01-02T15:04:05.000Z"),
	} {
		if got := nodeText(snapshot, path); got != want {
			t.Fatalf("%s = %q, want %q: %s", path, got, want, taken.raw)
		}
	}
	for _, absent := range []string{"NodeSnapshots", "KmsKeyId", "Port", "VpcId", "ReplicationGroupId", elastiCacheTransition, elastiCacheSince} {
		if snapshot.get(absent) != nil {
			t.Fatalf("%s must not be returned: %s", absent, taken.raw)
		}
	}
	if h.clusterStatus("src") != "snapshotting" {
		t.Fatal("the source must be snapshotting")
	}
	h.unchanged(func() queryReply { return h.cache("CreateSnapshot", "CacheClusterId", "src", "SnapshotName", "second") }, 400, "InvalidCacheClusterState")
	h.unchanged(func() queryReply { return h.cache("DeleteSnapshot", "SnapshotName", "Nightly-1") }, 400, "InvalidSnapshotState")
	h.now = h.now.Add(cacheStep)
	if h.clusterStatus("src") != "available" || h.snapshotStatus("Nightly-1") != "available" {
		t.Fatal("the snapshot and its source must become available")
	}
	h.unchanged(func() queryReply {
		return h.cache("CreateSnapshot", "CacheClusterId", "src", "SnapshotName", "Nightly-1")
	}, 400, "SnapshotAlreadyExistsFault")

	fromGroup := h.cache("CreateSnapshot", "ReplicationGroupId", "grp", "SnapshotName", "group-1").result(t, "CreateSnapshot").get("Snapshot")
	for path, want := range map[string]string{"ReplicationGroupId": "grp", "ReplicationGroupDescription": "group grp", "Engine": "redis", "CacheNodeType": "cache.r7g.large",
		"AutomaticFailover": "enabled", "DataTiering": "disabled", "SnapshotRetentionLimit": "1", "SnapshotStatus": "creating"} {
		if got := nodeText(fromGroup, path); got != want {
			t.Fatalf("group snapshot %s = %q, want %q", path, got, want)
		}
	}
	if fromGroup.get("CacheClusterId") != nil || h.groupStatus("grp") != "snapshotting" {
		t.Fatal("a group snapshot names the group only and the group is snapshotting")
	}

	// The snapshot keeps the configuration it was taken with.
	h.now = h.now.Add(cacheStep)
	h.cache("ModifyCacheCluster", "CacheClusterId", "src", "SnapshotRetentionLimit", "9").result(t, "ModifyCacheCluster")
	listed := h.cache("DescribeSnapshots", "CacheClusterId", "SRC").result(t, "DescribeSnapshots").get("Snapshots").all("Snapshot")
	if len(listed) != 1 || nodeText(listed[0], "SnapshotRetentionLimit") != "2" {
		t.Fatalf("snapshots of src: %v", listed)
	}
	if got := h.cache("DescribeSnapshots", "ReplicationGroupId", "grp").result(t, "DescribeSnapshots").get("Snapshots").all("Snapshot"); len(got) != 1 || nodeText(got[0], "SnapshotName") != "group-1" {
		t.Fatalf("snapshots of grp: %v", got)
	}
	if got := h.cache("DescribeSnapshots", "SnapshotSource", "user").result(t, "DescribeSnapshots").get("Snapshots").all("Snapshot"); len(got) != 2 {
		t.Fatalf("user snapshots: %v", got)
	}
	if got := h.cache("DescribeSnapshots", "SnapshotSource", "system", "ShowNodeGroupConfig", "false").result(t, "DescribeSnapshots").get("Snapshots").all("Snapshot"); len(got) != 0 {
		t.Fatalf("no automatic snapshot exists: %v", got)
	}
	if got := h.cache("DescribeSnapshots", "CacheClusterId", "other").result(t, "DescribeSnapshots").get("Snapshots").all("Snapshot"); len(got) != 0 {
		t.Fatalf("a cluster without snapshots lists none: %v", got)
	}
	expectFault(t, h.cache("DescribeSnapshots", "SnapshotName", "missing"), 404, "SnapshotNotFoundFault")
	expectFault(t, h.cache("DescribeSnapshots", "SnapshotName", "nightly-1"), 404, "SnapshotNotFoundFault")

	arn := "arn:aws:elasticache:us-east-1:000000000000:snapshot:Nightly-1"
	h.cache("AddTagsToResource", "ResourceName", arn, "Tags.Tag.1.Key", "stage", "Tags.Tag.1.Value", "dev").result(t, "AddTagsToResource")
	if tags := h.cache("ListTagsForResource", "ResourceName", arn).result(t, "ListTagsForResource").get("TagList").all("Tag"); len(tags) != 2 {
		t.Fatalf("snapshot tags %v", tags)
	}

	// A snapshot outlives its source.
	h.now = h.now.Add(cacheStep)
	h.cache("DeleteCacheCluster", "CacheClusterId", "src").result(t, "DeleteCacheCluster")
	if h.snapshotStatus("Nightly-1") != "available" {
		t.Fatal("deleting the source must keep the snapshot")
	}
	deleted := h.cache("DeleteSnapshot", "SnapshotName", "Nightly-1").result(t, "DeleteSnapshot").get("Snapshot")
	if nodeText(deleted, "SnapshotStatus") != "deleting" || nodeText(deleted, "CacheClusterId") != "src" {
		t.Fatalf("delete %v", deleted)
	}
	expectFault(t, h.cache("DescribeSnapshots", "SnapshotName", "Nightly-1"), 404, "SnapshotNotFoundFault")
	expectFault(t, h.cache("DeleteSnapshot", "SnapshotName", "Nightly-1"), 404, "SnapshotNotFoundFault")
	expectFault(t, h.cache("ListTagsForResource", "ResourceName", arn), 404, "CacheClusterNotFound")
}

func TestElastiCacheSnapshotRefusalsChangeNothing(t *testing.T) {
	h := cacheLab(t)
	h.cacheCluster("vk")
	h.cache("CreateCacheCluster", "CacheClusterId", "mc", "Engine", "memcached", "NumCacheNodes", "2").result(t, "CreateCacheCluster")
	h.cache("CreateCacheCluster", "CacheClusterId", "t1", "Engine", "redis", "CacheNodeType", "cache.t1.micro").result(t, "CreateCacheCluster")
	h.cache("CreateCacheCluster", "CacheClusterId", "bare").result(t, "CreateCacheCluster")
	h.cacheGroup("gt1", "CacheNodeType", "cache.t1.micro")
	h.now = h.now.Add(cacheStep)
	snap := func(pairs ...string) func() queryReply {
		return func() queryReply { return h.cache("CreateSnapshot", pairs...) }
	}
	h.unchanged(snap("SnapshotName", "s"), 400, "InvalidParameterCombination")
	h.unchanged(snap("SnapshotName", "s", "CacheClusterId", "vk", "ReplicationGroupId", "gt1"), 400, "InvalidParameterCombination")
	h.unchanged(snap("CacheClusterId", "vk"), 400, "InvalidParameterValue")
	h.unchanged(snap("SnapshotName", "s", "CacheClusterId", "vk", "KmsKeyId", "alias/x"), 400, "InvalidParameterValue")
	h.unchanged(snap("SnapshotName", "s", "CacheClusterId", "missing"), 404, "CacheClusterNotFound")
	h.unchanged(snap("SnapshotName", "s", "ReplicationGroupId", "missing"), 404, "ReplicationGroupNotFoundFault")
	// A group identifier never selects a cluster of the same name, or the reverse.
	h.unchanged(snap("SnapshotName", "s", "ReplicationGroupId", "vk"), 404, "ReplicationGroupNotFoundFault")
	h.unchanged(snap("SnapshotName", "s", "CacheClusterId", "gt1"), 404, "CacheClusterNotFound")
	h.unchanged(snap("SnapshotName", "s", "CacheClusterId", "mc"), 400, "SnapshotFeatureNotSupportedFault")
	h.unchanged(snap("SnapshotName", "s", "CacheClusterId", "t1"), 400, "SnapshotFeatureNotSupportedFault")
	h.unchanged(snap("SnapshotName", "s", "ReplicationGroupId", "gt1"), 400, "SnapshotFeatureNotSupportedFault")
	h.unchanged(snap("SnapshotName", "s", "CacheClusterId", "bare"), 400, "InvalidParameterValue")
	h.unchanged(snap("SnapshotName", "s", "CacheClusterId", "vk", "Tags.Tag.1.Key", "aws:x", "Tags.Tag.1.Value", "v"), 400, "InvalidParameterValue")
	// Each part of the name rule is enforced, for every member that names a snapshot.
	for _, name := range []string{"1s", "s-", "s--s", "s_s", "s s", "s:s", strings.Repeat("s", 256)} {
		h.unchanged(snap("SnapshotName", name, "CacheClusterId", "vk"), 400, "InvalidParameterValue")
		expectFault(t, h.cache("DescribeSnapshots", "SnapshotName", name), 400, "InvalidParameterValue")
		expectFault(t, h.cache("DeleteSnapshot", "SnapshotName", name), 400, "InvalidParameterValue")
		h.unchanged(func() queryReply {
			return h.cache("DeleteCacheCluster", "CacheClusterId", "vk", "FinalSnapshotIdentifier", name)
		}, 400, "InvalidParameterValue")
	}
	h.cache("CreateSnapshot", "SnapshotName", strings.Repeat("s", 255), "CacheClusterId", "vk").result(t, "CreateSnapshot")
	// A source is named by its identifier only, never by its ARN.
	arn := "arn:aws:elasticache:us-east-1:000000000000:cluster:vk"
	for _, r := range []queryReply{
		h.cache("CreateSnapshot", "SnapshotName", "s", "CacheClusterId", arn), h.cache("DescribeCacheClusters", "CacheClusterId", arn),
		h.cache("ModifyCacheCluster", "CacheClusterId", arn), h.cache("DeleteCacheCluster", "CacheClusterId", arn),
		h.cache("DescribeSnapshots", "CacheClusterId", arn), h.cache("DescribeSnapshots", "ReplicationGroupId", arn),
		h.cache("DescribeReplicationGroups", "ReplicationGroupId", arn), h.cache("ModifyReplicationGroup", "ReplicationGroupId", arn),
		h.cache("DeleteReplicationGroup", "ReplicationGroupId", arn), h.cache("CreateSnapshot", "SnapshotName", "s", "ReplicationGroupId", arn),
	} {
		expectFault(t, r, 400, "InvalidParameterValue")
	}
	h.unchanged(func() queryReply {
		return h.cache("ModifyReplicationGroup", "ReplicationGroupId", "gt1", "Engine", "memcached")
	}, 400, "InvalidParameterValue")
	expectFault(t, h.cache("DescribeSnapshots", "ShowNodeGroupConfig", "true"), 400, "InvalidParameterValue")
	expectFault(t, h.cache("DescribeSnapshots", "SnapshotSource", "manual"), 400, "InvalidParameterValue")
	expectFault(t, h.cache("DescribeSnapshots", "MaxRecords", "19"), 400, "InvalidParameterValue")
	expectFault(t, h.cache("DescribeSnapshots", "MaxRecords", "51"), 400, "InvalidParameterValue")
	for _, action := range []string{"CopySnapshot", "RebootCacheCluster", "DescribeServerlessCacheSnapshots", "ExportServerlessCacheSnapshot", "DescribeEvents", "TestFailover"} {
		expectFault(t, h.cache(action, "SourceSnapshotName", "a", "TargetSnapshotName", "b"), 501, "UnknownOperationException")
	}
	expectFault(t, h.cache("RestoreSnapshot", "SnapshotName", "s"), 400, "InvalidAction")
}

func TestElastiCacheFinalSnapshotIsTakenWithTheDelete(t *testing.T) {
	h := cacheLab(t)
	h.cacheCluster("c1")
	h.cache("CreateCacheCluster", "CacheClusterId", "mc", "Engine", "memcached").result(t, "CreateCacheCluster")
	h.cacheGroup("g1")
	h.now = h.now.Add(cacheStep)
	h.cache("CreateSnapshot", "CacheClusterId", "c1", "SnapshotName", "taken").result(t, "CreateSnapshot")
	h.now = h.now.Add(cacheStep)

	// A final snapshot that cannot be taken leaves the cluster in place.
	h.unchanged(func() queryReply {
		return h.cache("DeleteCacheCluster", "CacheClusterId", "c1", "FinalSnapshotIdentifier", "taken")
	}, 400, "SnapshotAlreadyExistsFault")
	h.unchanged(func() queryReply {
		return h.cache("DeleteCacheCluster", "CacheClusterId", "mc", "FinalSnapshotIdentifier", "final-mc")
	}, 400, "SnapshotFeatureNotSupportedFault")
	h.unchanged(func() queryReply {
		return h.cache("DeleteCacheCluster", "CacheClusterId", "missing", "FinalSnapshotIdentifier", "x")
	}, 404, "CacheClusterNotFound")
	h.unchanged(func() queryReply { return h.cache("DeleteReplicationGroup", "ReplicationGroupId", "missing") }, 404, "ReplicationGroupNotFoundFault")
	h.unchanged(func() queryReply { return h.cache("DeleteReplicationGroup", "ReplicationGroupId", "c1") }, 404, "ReplicationGroupNotFoundFault")

	deleted := h.cache("DeleteCacheCluster", "CacheClusterId", "C1", "FinalSnapshotIdentifier", "final-c1").result(t, "DeleteCacheCluster").get("CacheCluster")
	if nodeText(deleted, "CacheClusterStatus") != "deleting" || nodeText(deleted, "CacheClusterId") != "c1" {
		t.Fatalf("delete %v", deleted)
	}
	expectFault(t, h.cache("DescribeCacheClusters", "CacheClusterId", "c1"), 404, "CacheClusterNotFound")
	if h.snapshotStatus("final-c1") != "creating" {
		t.Fatal("the final snapshot must exist and be creating")
	}
	h.cache("DeleteReplicationGroup", "ReplicationGroupId", "g1", "FinalSnapshotIdentifier", "final-g1").result(t, "DeleteReplicationGroup")
	expectFault(t, h.cache("DescribeReplicationGroups", "ReplicationGroupId", "g1"), 404, "ReplicationGroupNotFoundFault")
	h.now = h.now.Add(cacheStep)
	final := h.cache("DescribeSnapshots", "SnapshotName", "final-g1").result(t, "DescribeSnapshots").get("Snapshots", "Snapshot")
	if nodeText(final, "SnapshotStatus") != "available" || nodeText(final, "ReplicationGroupId") != "g1" {
		t.Fatalf("final group snapshot %v", final)
	}
	// The identifier is free again as soon as the delete succeeded.
	h.cacheCluster("c1")
}

func TestElastiCacheDocumentedNodeQuotaAndLocalLimits(t *testing.T) {
	h := cacheLab(t)
	// Nodes per Region: 300. Seven Memcached clusters of 40 nodes hold 280.
	for i := 0; i < 7; i++ {
		h.cache("CreateCacheCluster", "CacheClusterId", fmt.Sprintf("m%d", i), "Engine", "memcached", "NumCacheNodes", "40").result(t, "CreateCacheCluster")
	}
	h.unchanged(func() queryReply {
		return h.cache("CreateCacheCluster", "CacheClusterId", "over", "Engine", "memcached", "NumCacheNodes", "21")
	}, 400, "NodeQuotaForCustomerExceeded")
	h.cache("CreateCacheCluster", "CacheClusterId", "fits", "Engine", "memcached", "NumCacheNodes", "19").result(t, "CreateCacheCluster")
	// A cluster that names no node count is one node: 299 + 1 fits, one more does not.
	h.cache("CreateCacheCluster", "CacheClusterId", "bare").result(t, "CreateCacheCluster")
	h.unchanged(func() queryReply {
		return h.cache("CreateCacheCluster", "CacheClusterId", "one-more", "Engine", "valkey")
	}, 400, "NodeQuotaForCustomerExceeded")
	// The other Region has its own quota.
	h.cacheIn("ap-northeast-1", "CreateCacheCluster", "CacheClusterId", "tokyo", "Engine", "memcached", "NumCacheNodes", "40").result(t, "CreateCacheCluster")
	h.now = h.now.Add(cacheStep)
	h.unchanged(func() queryReply {
		return h.cache("ModifyCacheCluster", "CacheClusterId", "fits", "NumCacheNodes", "20")
	}, 400, "NodeQuotaForCustomerExceeded")
	h.cache("ModifyCacheCluster", "CacheClusterId", "fits", "NumCacheNodes", "18").result(t, "ModifyCacheCluster")
	h.cache("CreateCacheCluster", "CacheClusterId", "one-more", "Engine", "valkey").result(t, "CreateCacheCluster")

	// Snapshots: a simulator limit, answered with the modeled quota fault.
	g := cacheLab(t)
	g.cacheCluster("c")
	g.cacheCluster("d")
	g.now = g.now.Add(cacheStep)
	for i := 0; i < elastiCacheSnapshotLimit; i++ {
		g.cache("CreateSnapshot", "CacheClusterId", "c", "SnapshotName", fmt.Sprintf("s%d", i)).result(t, "CreateSnapshot")
		g.now = g.now.Add(cacheStep)
	}
	g.unchanged(func() queryReply { return g.cache("CreateSnapshot", "CacheClusterId", "c", "SnapshotName", "over") }, 400, "SnapshotQuotaExceededFault")
	// At the limit, the quota is reported before a name that is already taken.
	g.unchanged(func() queryReply { return g.cache("CreateSnapshot", "CacheClusterId", "c", "SnapshotName", "s0") }, 400, "SnapshotQuotaExceededFault")
	g.unchanged(func() queryReply {
		return g.cache("DeleteCacheCluster", "CacheClusterId", "d", "FinalSnapshotIdentifier", "over")
	}, 400, "SnapshotQuotaExceededFault")
	g.cacheIn("ap-northeast-1", "CreateCacheCluster", "CacheClusterId", "c", "Engine", "valkey").result(t, "CreateCacheCluster")
	g.now = g.now.Add(cacheStep)
	g.cacheIn("ap-northeast-1", "CreateSnapshot", "CacheClusterId", "c", "SnapshotName", "over").result(t, "CreateSnapshot")

	// DescribeSnapshots pages by 50 by default and by MaxRecords, with a Marker bound to the request.
	first := g.cache("DescribeSnapshots").result(t, "DescribeSnapshots")
	if n := len(first.get("Snapshots").all("Snapshot")); n != 50 || nodeText(first, "Marker") == "" {
		t.Fatalf("default page holds %d", n)
	}
	seen := map[string]bool{}
	marker := ""
	for page := 0; page < 6; page++ {
		pairs := []string{"MaxRecords", "20"}
		if marker != "" {
			pairs = append(pairs, "Marker", marker)
		}
		result := g.cache("DescribeSnapshots", pairs...).result(t, "DescribeSnapshots")
		for _, item := range result.get("Snapshots").all("Snapshot") {
			if seen[nodeText(item, "SnapshotName")] {
				t.Fatalf("%s was listed twice", nodeText(item, "SnapshotName"))
			}
			seen[nodeText(item, "SnapshotName")] = true
		}
		if marker = nodeText(result, "Marker"); marker == "" {
			break
		}
	}
	if len(seen) != elastiCacheSnapshotLimit || marker != "" {
		t.Fatalf("paging listed %d snapshots, marker %q", len(seen), marker)
	}
	second := nodeText(g.cache("DescribeSnapshots", "MaxRecords", "20").result(t, "DescribeSnapshots"), "Marker")
	expectFault(t, g.cache("DescribeSnapshots", "MaxRecords", "20", "Marker", second, "CacheClusterId", "c"), 400, "InvalidParameterValue")
	expectFault(t, g.cacheIn("ap-northeast-1", "DescribeSnapshots", "MaxRecords", "20", "Marker", second), 400, "InvalidParameterValue")
	expectFault(t, g.cache("DescribeSnapshots", "Marker", "not-a-marker"), 400, "InvalidParameterValue")
}

func TestElastiCacheRegionsAreIsolatedAndStateSurvivesARestart(t *testing.T) {
	h := cacheLab(t)
	h.cacheCluster("shared")
	h.cacheGroup("shared")
	h.now = h.now.Add(cacheStep)
	h.cache("CreateSnapshot", "CacheClusterId", "shared", "SnapshotName", "snap", "Tags.Tag.1.Key", "k", "Tags.Tag.1.Value", "v").result(t, "CreateSnapshot")
	tokyo := func(action string, pairs ...string) queryReply { return h.cacheIn("ap-northeast-1", action, pairs...) }
	expectFault(t, tokyo("DescribeCacheClusters", "CacheClusterId", "shared"), 404, "CacheClusterNotFound")
	expectFault(t, tokyo("DescribeReplicationGroups", "ReplicationGroupId", "shared"), 404, "ReplicationGroupNotFoundFault")
	expectFault(t, tokyo("DescribeSnapshots", "SnapshotName", "snap"), 404, "SnapshotNotFoundFault")
	expectFault(t, tokyo("CreateSnapshot", "CacheClusterId", "shared", "SnapshotName", "snap"), 404, "CacheClusterNotFound")
	expectFault(t, tokyo("DeleteSnapshot", "SnapshotName", "snap"), 404, "SnapshotNotFoundFault")
	expectFault(t, tokyo("DeleteCacheCluster", "CacheClusterId", "shared"), 404, "CacheClusterNotFound")
	if n := len(tokyo("DescribeSnapshots").result(t, "DescribeSnapshots").get("Snapshots").all("Snapshot")); n != 0 {
		t.Fatalf("the other Region lists %d snapshots", n)
	}
	tokyo("CreateCacheCluster", "CacheClusterId", "shared", "Engine", "redis").result(t, "CreateCacheCluster")
	before := h.cacheRows()

	reopened, err := New(h.db, h.engine.cfg, []*Service{elastiCache})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	if after := h.cacheRows(); after != before {
		t.Fatal("start-up changed stored rows")
	}
	if h.clusterStatus("shared") != "snapshotting" || h.snapshotStatus("snap") != "creating" || h.groupStatus("shared") != "available" {
		t.Fatal("a transition in flight must be evaluated the same after a restart")
	}
	h.now = h.now.Add(cacheStep)
	if h.clusterStatus("shared") != "available" || h.snapshotStatus("snap") != "available" {
		t.Fatal("the transition must end after a restart")
	}
	if tags := h.cache("ListTagsForResource", "ResourceName", "arn:aws:elasticache:us-east-1:000000000000:snapshot:snap").result(t, "ListTagsForResource").get("TagList").all("Tag"); len(tags) != 1 {
		t.Fatalf("snapshot tags after restart %v", tags)
	}
	h.cache("DeleteSnapshot", "SnapshotName", "snap").result(t, "DeleteSnapshot")
}

// Rows written by the release before the lifecycle existed: a stored status
// of creating, a creation time and no transition members.
func TestElastiCacheRowsOfThePreviousReleaseStillLoad(t *testing.T) {
	h := cacheLab(t)
	inject(t, h.db,
		`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES
		('elasticache','us-east-1','cacheCluster','','old','old','arn:aws:elasticache:us-east-1:000000000000:cluster:old','{"ARN":"arn:aws:elasticache:us-east-1:000000000000:cluster:old","CacheClusterCreateTime":"2026-10-01T08:00:00.456Z","CacheClusterId":"old","CacheClusterStatus":"creating","Engine":"redis","NumCacheNodes":1}','{"team":"a"}',900,1)`,
		`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES
		('elasticache','us-east-1','replicationGroup','','oldgroup','oldgroup','arn:aws:elasticache:us-east-1:000000000000:replicationgroup:oldgroup','{"ARN":"arn:aws:elasticache:us-east-1:000000000000:replicationgroup:oldgroup","Description":"old","ReplicationGroupCreateTime":"2026-10-01T08:00:00.456Z","ReplicationGroupId":"oldgroup","Status":"creating"}','{}',901,1)`,
		`UPDATE aws_catalog_sequence SET next=1000`)
	reopened, err := New(h.db, h.engine.cfg, []*Service{elastiCache})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	// The stored status is not trusted: the creation time decides.
	if h.clusterStatus("old") != "available" || h.groupStatus("oldgroup") != "available" {
		t.Fatal("a record created long ago must be available")
	}
	h.cache("ModifyCacheCluster", "CacheClusterId", "old", "SnapshotRetentionLimit", "1").result(t, "ModifyCacheCluster")
	h.now = h.now.Add(cacheStep)
	h.cache("CreateSnapshot", "CacheClusterId", "old", "SnapshotName", "from-old").result(t, "CreateSnapshot")
	h.cache("CreateSnapshot", "ReplicationGroupId", "oldgroup", "SnapshotName", "from-old-group").result(t, "CreateSnapshot")
	h.now = h.now.Add(cacheStep)
	h.cache("DeleteCacheCluster", "CacheClusterId", "old").result(t, "DeleteCacheCluster")
	h.cache("DeleteReplicationGroup", "ReplicationGroupId", "oldgroup").result(t, "DeleteReplicationGroup")

	// A row whose lifecycle cannot be read is reported and left as it is.
	for _, damaged := range []string{
		`{"CacheClusterId":"bad","CacheClusterStatus":"creating","Engine":"redis"}`,
		`{"CacheClusterId":"bad","CacheClusterCreateTime":"yesterday","Engine":"redis"}`,
		`{"CacheClusterId":"bad","CacheClusterCreateTime":"2026-10-01T08:00:00Z","Engine":"redis","SimulatorTransition":"rebooting","SimulatorTransitionSince":"2026-10-01T08:00:00Z"}`,
		`{"CacheClusterId":"bad","CacheClusterCreateTime":"2026-10-01T08:00:00Z","Engine":"redis","SimulatorTransition":"modifying","SimulatorTransitionSince":7}`,
	} {
		inject(t, h.db, `DELETE FROM aws_catalog_resources WHERE id='bad'`, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES
		('elasticache','us-east-1','cacheCluster','','bad','bad','arn:aws:elasticache:us-east-1:000000000000:cluster:bad','`+damaged+`','{}',950,1)`)
		before := h.cacheRows()
		for _, r := range []queryReply{
			h.cache("DescribeCacheClusters"), h.cache("DescribeCacheClusters", "CacheClusterId", "bad"), h.cache("ModifyCacheCluster", "CacheClusterId", "bad", "SnapshotRetentionLimit", "1"),
			h.cache("CreateSnapshot", "CacheClusterId", "bad", "SnapshotName", "s"), h.cache("DeleteCacheCluster", "CacheClusterId", "bad"),
		} {
			expectFault(t, r, 500, "InternalFailure")
		}
		if h.cacheRows() != before {
			t.Fatalf("a damaged row was changed: %s", damaged)
		}
	}
	inject(t, h.db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES
		('elasticache','us-east-1','snapshot','','lost','lost','arn:aws:elasticache:us-east-1:000000000000:snapshot:lost','{"SnapshotName":"lost"}','{}',951,1)`)
	expectFault(t, h.cache("DescribeSnapshots", "SnapshotName", "lost"), 500, "InternalFailure")
	expectFault(t, h.cache("DeleteSnapshot", "SnapshotName", "lost"), 500, "InternalFailure")
	var n int
	if err := h.db.QueryRow(`SELECT count(*) FROM aws_catalog_resources WHERE id IN ('bad','lost')`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("damaged rows must be preserved: %d %v", n, err)
	}
}

// decisions replaces the authorizer with one answer per action and resource;
// everything else is allowed.
func (h *harness) decisions(answers map[string]string) *[]string {
	h.t.Helper()
	var mu sync.Mutex
	calls := []string{}
	cfg := h.engine.cfg
	cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, action+" "+resource)
		if answer, ok := answers[action+" "+resource]; ok {
			return answer, nil
		}
		return "allowed", nil
	}
	engine, err := New(h.db, cfg, []*Service{elastiCache})
	if err != nil {
		h.t.Fatal(err)
	}
	h.engine = engine
	return &calls
}

func TestElastiCacheAuthorizesExactlyTheReferencedActionsBeforeDisclosure(t *testing.T) {
	const (
		cluster  = "arn:aws:elasticache:us-east-1:000000000000:cluster:c1"
		group    = "arn:aws:elasticache:us-east-1:000000000000:replicationgroup:g1"
		snapshot = "arn:aws:elasticache:us-east-1:000000000000:snapshot:s1"
		final    = "arn:aws:elasticache:us-east-1:000000000000:snapshot:final"
	)
	type step struct {
		name  string
		send  func(h *harness) queryReply
		calls []string
	}
	steps := []step{
		{"CreateCacheCluster with tags", func(h *harness) queryReply {
			return h.cache("CreateCacheCluster", "CacheClusterId", "c2", "Engine", "valkey", "Tags.Tag.1.Key", "k", "Tags.Tag.1.Value", "v")
		}, []string{"elasticache:CreateCacheCluster arn:aws:elasticache:us-east-1:000000000000:cluster:c2", "elasticache:AddTagsToResource arn:aws:elasticache:us-east-1:000000000000:cluster:c2"}},
		{"CreateCacheCluster without tags", func(h *harness) queryReply {
			return h.cache("CreateCacheCluster", "CacheClusterId", "c2", "Engine", "valkey")
		},
			[]string{"elasticache:CreateCacheCluster arn:aws:elasticache:us-east-1:000000000000:cluster:c2"}},
		{"CreateReplicationGroup with tags", func(h *harness) queryReply {
			return h.cache("CreateReplicationGroup", "ReplicationGroupId", "g2", "ReplicationGroupDescription", "d", "Tags.Tag.1.Key", "k", "Tags.Tag.1.Value", "v")
		}, []string{"elasticache:CreateReplicationGroup arn:aws:elasticache:us-east-1:000000000000:replicationgroup:g2", "elasticache:AddTagsToResource arn:aws:elasticache:us-east-1:000000000000:replicationgroup:g2"}},
		{"DescribeCacheClusters", func(h *harness) queryReply { return h.cache("DescribeCacheClusters") }, []string{"elasticache:DescribeCacheClusters arn:aws:elasticache:us-east-1:000000000000:cluster:*"}},
		{"DescribeReplicationGroups", func(h *harness) queryReply { return h.cache("DescribeReplicationGroups") }, []string{"elasticache:DescribeReplicationGroups arn:aws:elasticache:us-east-1:000000000000:replicationgroup:*"}},
		{"DescribeSnapshots", func(h *harness) queryReply { return h.cache("DescribeSnapshots") }, []string{"elasticache:DescribeSnapshots arn:aws:elasticache:us-east-1:000000000000:snapshot:*"}},
		{"ModifyCacheCluster", func(h *harness) queryReply {
			return h.cache("ModifyCacheCluster", "CacheClusterId", "c1", "SnapshotRetentionLimit", "1")
		}, []string{"elasticache:ModifyCacheCluster " + cluster}},
		{"ModifyReplicationGroup", func(h *harness) queryReply {
			return h.cache("ModifyReplicationGroup", "ReplicationGroupId", "g1", "ReplicationGroupDescription", "x")
		}, []string{"elasticache:ModifyReplicationGroup " + group}},
		{"CreateSnapshot of a cluster with tags", func(h *harness) queryReply {
			return h.cache("CreateSnapshot", "CacheClusterId", "c1", "SnapshotName", "s2", "Tags.Tag.1.Key", "k", "Tags.Tag.1.Value", "v")
		}, []string{"elasticache:CreateSnapshot " + cluster, "elasticache:CreateSnapshot arn:aws:elasticache:us-east-1:000000000000:snapshot:s2", "elasticache:AddTagsToResource arn:aws:elasticache:us-east-1:000000000000:snapshot:s2"}},
		{"CreateSnapshot of a group without tags", func(h *harness) queryReply {
			return h.cache("CreateSnapshot", "ReplicationGroupId", "g1", "SnapshotName", "s2")
		},
			[]string{"elasticache:CreateSnapshot " + group, "elasticache:CreateSnapshot arn:aws:elasticache:us-east-1:000000000000:snapshot:s2"}},
		{"DeleteSnapshot", func(h *harness) queryReply { return h.cache("DeleteSnapshot", "SnapshotName", "s1") }, []string{"elasticache:DeleteSnapshot " + snapshot}},
		{"DeleteCacheCluster", func(h *harness) queryReply { return h.cache("DeleteCacheCluster", "CacheClusterId", "c1") }, []string{"elasticache:DeleteCacheCluster " + cluster}},
		{"DeleteCacheCluster with a final snapshot", func(h *harness) queryReply {
			return h.cache("DeleteCacheCluster", "CacheClusterId", "c1", "FinalSnapshotIdentifier", "final")
		}, []string{"elasticache:DeleteCacheCluster " + cluster, "elasticache:DeleteCacheCluster " + final, "elasticache:CreateSnapshot " + cluster, "elasticache:CreateSnapshot " + final}},
		{"DeleteReplicationGroup", func(h *harness) queryReply { return h.cache("DeleteReplicationGroup", "ReplicationGroupId", "g1") }, []string{"elasticache:DeleteReplicationGroup " + group}},
		{"DeleteReplicationGroup with a final snapshot", func(h *harness) queryReply {
			return h.cache("DeleteReplicationGroup", "ReplicationGroupId", "g1", "FinalSnapshotIdentifier", "final")
		}, []string{"elasticache:DeleteReplicationGroup " + group, "elasticache:DeleteReplicationGroup " + final, "elasticache:CreateSnapshot " + group, "elasticache:CreateSnapshot " + final}},
	}
	for _, s := range steps {
		t.Run(s.name, func(t *testing.T) {
			lab := func() *harness {
				h := cacheLab(t)
				h.cacheCluster("c1")
				h.cacheGroup("g1")
				h.now = h.now.Add(cacheStep)
				h.cache("CreateSnapshot", "CacheClusterId", "c1", "SnapshotName", "s1").result(t, "CreateSnapshot")
				h.now = h.now.Add(cacheStep)
				return h
			}
			// Allowed: exactly the referenced checks, in order.
			h := lab()
			calls := h.decisions(nil)
			if r := s.send(h); r.status != 200 {
				t.Fatalf("allowed request failed: %d %s", r.status, r.raw)
			}
			if got := strings.Join(*calls, "\n"); got != strings.Join(s.calls, "\n") {
				t.Fatalf("authorization calls:\n%s\nwant:\n%s", got, strings.Join(s.calls, "\n"))
			}
			// Each check alone refuses the request, implicitly or explicitly, and nothing changes.
			for _, call := range s.calls {
				for _, decision := range []string{"implicit-deny", "explicit-deny"} {
					h := lab()
					h.decisions(map[string]string{call: decision})
					before := h.cacheRows()
					r := s.send(h)
					expectFault(t, r, 403, "AccessDenied")
					if r.header.Get("X-Simulator-IAM-Decision") != decision || h.cacheRows() != before {
						t.Fatalf("%s on %s: decision %q, state changed %v", decision, call, r.header.Get("X-Simulator-IAM-Decision"), h.cacheRows() != before)
					}
				}
			}
		})
	}

	// A denied caller cannot tell an existing resource from a missing one.
	h := cacheLab(t)
	h.cacheCluster("c1")
	h.now = h.now.Add(cacheStep)
	for _, action := range []string{"CreateSnapshot", "DeleteSnapshot", "DeleteCacheCluster", "DeleteReplicationGroup", "ModifyCacheCluster", "ModifyReplicationGroup"} {
		h.policy.deny["elasticache:"+action] = true
	}
	for _, r := range []queryReply{
		h.cache("CreateSnapshot", "CacheClusterId", "c1", "SnapshotName", "s"), h.cache("CreateSnapshot", "CacheClusterId", "missing", "SnapshotName", "s"),
		h.cache("CreateSnapshot", "ReplicationGroupId", "missing", "SnapshotName", "s"), h.cache("DeleteSnapshot", "SnapshotName", "missing"),
		h.cache("DeleteCacheCluster", "CacheClusterId", "c1"), h.cache("DeleteCacheCluster", "CacheClusterId", "missing"),
		h.cache("DeleteReplicationGroup", "ReplicationGroupId", "missing"), h.cache("ModifyCacheCluster", "CacheClusterId", "missing"),
		h.cache("ModifyReplicationGroup", "ReplicationGroupId", "missing"),
	} {
		expectFault(t, r, 403, "AccessDenied")
	}
}

func TestElastiCacheConcurrentWritesNeverFailWithAServerError(t *testing.T) {
	h := cacheLab(t)
	h.cacheCluster("c1")
	h.cacheGroup("g1")
	h.now = h.now.Add(cacheStep)
	race := func(name string, send func(i int) queryReply, wantCodes map[string]bool) int {
		const writers = 16
		replies := make([]queryReply, writers)
		var ready, done sync.WaitGroup
		start := make(chan struct{})
		ready.Add(writers)
		done.Add(writers)
		for i := 0; i < writers; i++ {
			go func() {
				defer done.Done()
				ready.Done()
				<-start
				replies[i] = send(i)
			}()
		}
		ready.Wait()
		close(start)
		done.Wait()
		won := 0
		for _, r := range replies {
			switch {
			case r.status == 200:
				won++
			case r.status >= 500 || !wantCodes[r.code()]:
				t.Fatalf("%s: %d %s", name, r.status, r.raw)
			}
		}
		return won
	}
	// One snapshot request wins the available source; the others see it busy.
	if won := race("CreateSnapshot", func(i int) queryReply {
		return h.cache("CreateSnapshot", "CacheClusterId", "c1", "SnapshotName", fmt.Sprintf("s%d", i))
	}, map[string]bool{"InvalidCacheClusterState": true}); won != 1 {
		t.Fatalf("%d snapshot requests won", won)
	}
	if n := len(h.cache("DescribeSnapshots").result(t, "DescribeSnapshots").get("Snapshots").all("Snapshot")); n != 1 {
		t.Fatalf("%d snapshots exist", n)
	}
	if won := race("ModifyReplicationGroup", func(i int) queryReply {
		return h.cache("ModifyReplicationGroup", "ReplicationGroupId", "g1", "ReplicationGroupDescription", fmt.Sprintf("d%d", i))
	}, map[string]bool{"InvalidReplicationGroupState": true}); won != 1 {
		t.Fatalf("%d modifications won", won)
	}
	h.now = h.now.Add(cacheStep)
	if won := race("DeleteCacheCluster", func(i int) queryReply {
		return h.cache("DeleteCacheCluster", "CacheClusterId", "c1", "FinalSnapshotIdentifier", fmt.Sprintf("f%d", i))
	}, map[string]bool{"CacheClusterNotFound": true}); won != 1 {
		t.Fatalf("%d deletes won", won)
	}
	if n := len(h.cache("DescribeSnapshots").result(t, "DescribeSnapshots").get("Snapshots").all("Snapshot")); n != 2 {
		t.Fatalf("%d snapshots exist after one final snapshot", n)
	}
	// Creates of many clusters race for the last nodes of the quota.
	for i := 0; i < 7; i++ {
		h.cache("CreateCacheCluster", "CacheClusterId", fmt.Sprintf("m%d", i), "Engine", "memcached", "NumCacheNodes", "40").result(t, "CreateCacheCluster")
	}
	h.cache("CreateCacheCluster", "CacheClusterId", "m7", "Engine", "memcached", "NumCacheNodes", "15").result(t, "CreateCacheCluster")
	if won := race("CreateCacheCluster", func(i int) queryReply {
		return h.cache("CreateCacheCluster", "CacheClusterId", fmt.Sprintf("last%d", i), "Engine", "valkey")
	}, map[string]bool{"NodeQuotaForCustomerExceeded": true}); won != 5 {
		t.Fatalf("%d creates fitted into the last 5 nodes", won)
	}
}

// A row replaced between authorization and the write is never modified or
// deleted in place of the one that was authorized.
func TestElastiCacheWritesNeverActOnAReplacedRow(t *testing.T) {
	for _, action := range []string{"ModifyCacheCluster", "DeleteSnapshot"} {
		t.Run(action, func(t *testing.T) {
			h := cacheLab(t)
			h.cacheCluster("c1")
			h.now = h.now.Add(cacheStep)
			h.cache("CreateSnapshot", "CacheClusterId", "c1", "SnapshotName", "s1").result(t, "CreateSnapshot")
			h.now = h.now.Add(cacheStep)
			cfg := h.engine.cfg
			swapped, before := false, ""
			cfg.Authorize = func(_ context.Context, _, called, _ string) (string, error) {
				if called == "elasticache:"+action && !swapped {
					swapped = true
					if _, err := h.db.Exec(`UPDATE aws_catalog_resources SET seq=seq+1000, generation=1, document=json_set(document,'$.Engine','redis') WHERE service='elasticache' AND kind IN ('cacheCluster','snapshot')`); err != nil {
						t.Error(err)
					}
					before = h.cacheRows()
				}
				return "allowed", nil
			}
			engine, err := New(h.db, cfg, []*Service{elastiCache})
			if err != nil {
				t.Fatal(err)
			}
			h.engine = engine
			var r queryReply
			if action == "ModifyCacheCluster" {
				r = h.cache(action, "CacheClusterId", "c1", "SnapshotRetentionLimit", "7")
			} else {
				r = h.cache(action, "SnapshotName", "s1")
			}
			if r.status != 400 || !swapped || h.cacheRows() != before {
				t.Fatalf("%s on a replaced row: %d %s", action, r.status, r.raw)
			}
		})
	}
}

// Each storage operation of every write fails once: the failure is reported,
// every table stays unchanged and a fault-free retry succeeds.
func TestElastiCacheWritesAreAtomicUnderStorageFaults(t *testing.T) {
	steps := map[string][]string{
		"CreateCacheCluster":        {"CacheClusterId", "new", "Engine", "valkey", "Tags.Tag.1.Key", "k", "Tags.Tag.1.Value", "v"},
		"ModifyCacheCluster":        {"CacheClusterId", "c1", "NumCacheNodes", "1"},
		"ModifyReplicationGroup":    {"ReplicationGroupId", "g1", "ReplicationGroupDescription", "x"},
		"CreateReplicationGroup":    {"ReplicationGroupId", "new", "ReplicationGroupDescription", "d"},
		"CreateSnapshot":            {"CacheClusterId", "c1", "SnapshotName", "new"},
		"DeleteSnapshot":            {"SnapshotName", "s1"},
		"DeleteCacheCluster":        {"CacheClusterId", "c1", "FinalSnapshotIdentifier", "final"},
		"DeleteReplicationGroup":    {"ReplicationGroupId", "g1", "FinalSnapshotIdentifier", "final"},
		"DescribeSnapshots":         {},
		"DescribeCacheClusters":     {"CacheClusterId", "c1"},
		"DescribeReplicationGroups": {},
	}
	for action, pairs := range steps {
		t.Run(action, func(t *testing.T) {
			setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
				now := time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
				cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
					Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
				e, err := New(db, cfg, []*Service{elastiCache})
				if err != nil {
					t.Fatal(err)
				}
				send := func(ctx context.Context, action string, pairs ...string) error {
					form := url.Values{"Action": {action}, "Version": {"2015-02-02"}}
					for i := 0; i+1 < len(pairs); i += 2 {
						form.Add(pairs[i], pairs[i+1])
					}
					req := httptest.NewRequest("POST", "/", strings.NewReader(form.Encode())).WithContext(ctx)
					req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
					sign(req, "elasticache", "us-east-1")
					w := httptest.NewRecorder()
					e.ServeHTTP(w, req)
					if w.Code >= 400 {
						return errors.New(w.Body.String())
					}
					return nil
				}
				must := func(err error) {
					if err != nil {
						t.Fatal(err)
					}
				}
				bg := context.Background()
				must(send(bg, "CreateCacheCluster", "CacheClusterId", "c1", "Engine", "valkey"))
				must(send(bg, "CreateReplicationGroup", "ReplicationGroupId", "g1", "ReplicationGroupDescription", "d"))
				now = now.Add(cacheStep)
				must(send(bg, "CreateSnapshot", "CacheClusterId", "c1", "SnapshotName", "s1"))
				now = now.Add(cacheStep)
				return func(ctx context.Context) error { return send(ctx, action, pairs...) }
			}
			if strings.HasPrefix(action, "Describe") {
				sweepFaultsMode(t, faultReported, setup)
				return
			}
			sweepFaultsMode(t, faultAtomic, setup)
			sweepFaultsMode(t, faultRecover, setup)
		})
	}
}

func TestElastiCacheTagsOnCreateNeedTheTagAction(t *testing.T) {
	h := cacheLab(t)
	h.policy.deny["elasticache:AddTagsToResource"] = true
	tag := []string{"Tags.Tag.1.Key", "k", "Tags.Tag.1.Value", "v"}
	for action, pairs := range map[string][]string{
		"CreateCacheParameterGroup": {"CacheParameterGroupName", "p", "CacheParameterGroupFamily", "valkey8", "Description", "d"},
		"CreateCacheSubnetGroup":    {"CacheSubnetGroupName", "n", "CacheSubnetGroupDescription", "d", "SubnetIds.SubnetIdentifier.1", "subnet-0a1b2c3d"},
		"CreateUser":                {"UserId", "u", "UserName", "u", "Engine", "valkey", "AccessString", "on", "AuthenticationMode.Type", "iam"},
		"CreateServerlessCache":     {"ServerlessCacheName", "sc", "Engine", "valkey"},
	} {
		h.unchanged(func() queryReply { return h.cache(action, append(append([]string{}, pairs...), tag...)...) }, 403, "AccessDenied")
		if r := h.cache(action, pairs...); r.status != 200 {
			t.Fatalf("%s without tags must not need the tag action: %d %s", action, r.status, r.raw)
		}
	}
}

// A Region that an earlier release left above the node quota keeps working:
// only a request that adds a node is refused.
func TestElastiCacheOverQuotaRegionAcceptsChangesThatAddNoNode(t *testing.T) {
	h := cacheLab(t)
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("big%d", i)
		inject(t, h.db, fmt.Sprintf(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES
		('elasticache','us-east-1','cacheCluster','','%[1]s','%[1]s','arn:aws:elasticache:us-east-1:000000000000:cluster:%[1]s','{"ARN":"arn:aws:elasticache:us-east-1:000000000000:cluster:%[1]s","CacheClusterCreateTime":"2026-10-01T08:00:00.456Z","CacheClusterId":"%[1]s","CacheClusterStatus":"creating","Engine":"memcached","NumCacheNodes":40}','{}',%[2]d,1)`, id, 900+i))
	}
	inject(t, h.db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES
		('elasticache','us-east-1','cacheCluster','','small','small','arn:aws:elasticache:us-east-1:000000000000:cluster:small','{"ARN":"arn:aws:elasticache:us-east-1:000000000000:cluster:small","CacheClusterCreateTime":"2026-10-01T08:00:00.456Z","CacheClusterId":"small","CacheClusterStatus":"creating","Engine":"valkey","NumCacheNodes":1}','{}',950,1)`,
		`UPDATE aws_catalog_sequence SET next=1000`)
	// 321 nodes are stored. Changes that add no node are accepted.
	h.cache("ModifyCacheCluster", "CacheClusterId", "small", "SnapshotRetentionLimit", "2").result(t, "ModifyCacheCluster")
	h.cache("ModifyCacheCluster", "CacheClusterId", "big0", "SnapshotRetentionLimit", "2").result(t, "ModifyCacheCluster")
	h.cache("ModifyCacheCluster", "CacheClusterId", "big1", "NumCacheNodes", "30").result(t, "ModifyCacheCluster")
	h.cache("ModifyCacheCluster", "CacheClusterId", "big2", "NumCacheNodes", "40").result(t, "ModifyCacheCluster")
	h.now = h.now.Add(cacheStep)
	// 311 nodes remain: a node more is refused, on modify and on create.
	h.unchanged(func() queryReply {
		return h.cache("ModifyCacheCluster", "CacheClusterId", "big1", "NumCacheNodes", "31")
	}, 400, "NodeQuotaForCustomerExceeded")
	h.unchanged(func() queryReply { return h.cache("CreateCacheCluster", "CacheClusterId", "more", "Engine", "valkey") }, 400, "NodeQuotaForCustomerExceeded")
	// Below the quota, growth is accepted again up to it.
	h.cache("ModifyCacheCluster", "CacheClusterId", "big3", "NumCacheNodes", "20").result(t, "ModifyCacheCluster")
	h.cache("ModifyCacheCluster", "CacheClusterId", "big1", "NumCacheNodes", "39").result(t, "ModifyCacheCluster")
	h.unchanged(func() queryReply { return h.cache("CreateCacheCluster", "CacheClusterId", "more", "Engine", "valkey") }, 400, "NodeQuotaForCustomerExceeded")
}

func TestElastiCacheTagRestrictionsOfTheUserGuide(t *testing.T) {
	h := cacheLab(t)
	h.cacheCluster("c1")
	h.now = h.now.Add(cacheStep)
	arn := "arn:aws:elasticache:us-east-1:000000000000:cluster:c1"
	long, wide := strings.Repeat("k", 129), strings.Repeat("あ", 257)
	for _, pairs := range [][]string{
		{"Tags.Tag.1.Key", long, "Tags.Tag.1.Value", "v"},
		{"Tags.Tag.1.Key", "k", "Tags.Tag.1.Value", wide},
		{"Tags.Tag.1.Key", "k", "Tags.Tag.1.Value", "a", "Tags.Tag.2.Key", "k", "Tags.Tag.2.Value", "b"},
	} {
		h.unchanged(func() queryReply {
			return h.cache("AddTagsToResource", append([]string{"ResourceName", arn}, pairs...)...)
		}, 400, "InvalidParameterValue")
		h.unchanged(func() queryReply {
			return h.cache("CreateSnapshot", append([]string{"CacheClusterId", "c1", "SnapshotName", "s"}, pairs...)...)
		}, 400, "InvalidParameterValue")
		h.unchanged(func() queryReply {
			return h.cache("CreateCacheCluster", append([]string{"CacheClusterId", "c2", "Engine", "valkey"}, pairs...)...)
		}, 400, "InvalidParameterValue")
		// Every other create that takes tags applies the same restrictions.
		for op, input := range map[string][]string{
			"CreateReplicationGroup":    {"ReplicationGroupId", "g2", "ReplicationGroupDescription", "d", "Engine", "redis"},
			"CreateCacheParameterGroup": {"CacheParameterGroupName", "p2", "CacheParameterGroupFamily", "valkey8", "Description", "d"},
			"CreateCacheSubnetGroup":    append([]string{"CacheSubnetGroupName", "n2", "CacheSubnetGroupDescription", "d"}, subnetPairs("SubnetIds", "subnet-0a1b2c3d")...),
			"CreateUser":                {"UserId", "u2", "UserName", "u2", "Engine", "redis", "AccessString", "on", "AuthenticationMode.Type", "iam"},
			"CreateServerlessCache":     {"ServerlessCacheName", "s2", "Engine", "valkey"},
		} {
			h.unchanged(func() queryReply { return h.cache(op, append(append([]string{}, input...), pairs...)...) }, 400, "InvalidParameterValue")
		}
	}
	// Without the refused tags, each of those creates is accepted.
	for op, input := range map[string][]string{
		"CreateReplicationGroup":    {"ReplicationGroupId", "g2", "ReplicationGroupDescription", "d", "Engine", "redis"},
		"CreateCacheParameterGroup": {"CacheParameterGroupName", "p2", "CacheParameterGroupFamily", "valkey8", "Description", "d"},
		"CreateCacheSubnetGroup":    append([]string{"CacheSubnetGroupName", "n2", "CacheSubnetGroupDescription", "d"}, subnetPairs("SubnetIds", "subnet-0a1b2c3d")...),
		"CreateUser":                {"UserId", "u2", "UserName", "u2", "Engine", "redis", "AccessString", "on", "AuthenticationMode.Type", "iam"},
		"CreateServerlessCache":     {"ServerlessCacheName", "s2", "Engine", "valkey"},
	} {
		h.cache(op, append(input, "Tags.Tag.1.Key", strings.Repeat("\u3042", 128), "Tags.Tag.1.Value", "v")...).result(t, op)
	}
	// The limits count characters, not bytes, and the longest values are accepted.
	h.cache("AddTagsToResource", "ResourceName", arn, "Tags.Tag.1.Key", strings.Repeat("あ", 128), "Tags.Tag.1.Value", strings.Repeat("あ", 256)).result(t, "AddTagsToResource")
}
