package catalog

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Query-protocol database services whose bound resources are stored
// configuration only: Amazon ElastiCache and Amazon Redshift. Nothing that
// provisions or runs a cache or a warehouse is bound.

var (
	// querySubnetGroupPattern is the documented "no more than 255
	// alphanumeric characters or hyphens" of cache and cluster subnet groups.
	querySubnetGroupPattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,255}$`)
	// queryGroupPattern is the documented "1 to 255 alphanumeric characters or
	// hyphens, first character a letter" of Redshift parameter group names.
	queryGroupPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]{0,254}$`)
	elastiCacheARN    = regexp.MustCompile(`^arn:[a-z-]+:elasticache:[a-z0-9-]*:[0-9]{12}:[a-z]+:[^:]+$`)

	// elastiCacheFamilies are the "valid values" the official documentation of
	// CreateCacheParameterGroup and DescribeCacheEngineVersions lists.
	elastiCacheFamilies = []string{"memcached1.4", "memcached1.5", "memcached1.6", "redis2.6", "redis2.8", "redis3.2", "redis4.0", "redis5.0",
		"redis6.x", "redis6.2", "redis7", "valkey7", "valkey8"}
	elastiCacheEngines = map[string]string{"redis": "6.0", "valkey": "7.2"}
)

// queryMaxRecords applies a documented MaxRecords range.
func queryMaxRecords(input map[string]any, low, high int64) error {
	if n, ok := input["MaxRecords"].(int64); ok && (n < low || n > high) {
		return invalid("MaxRecords must be from %d to %d.", low, high)
	}
	return nil
}

// queryTags refuses tags without a key and the reserved aws: prefix, and
// more tags than one resource may hold in a single request.
func queryTags(input map[string]any, invalidCode, quotaCode string) error {
	tags, _ := input["Tags"].([]any)
	if len(tags) > maxTagsPerResource {
		return Failure(quotaCode, "A resource holds at most 50 tags.")
	}
	for _, tag := range tags {
		key, ok := tag.(map[string]any)["Key"].(string)
		if !ok || key == "" || strings.HasPrefix(strings.ToLower(key), "aws:") {
			return Failure(invalidCode, "Tag keys are required and must not start with aws:.")
		}
	}
	return nil
}

// querySubnets stores the requested subnet IDs as the official Subnets
// list. Subnet IDs are not resolved, so their zones and VPC are unknown.
func querySubnets(input map[string]any, quotaCode string) error {
	ids, _ := input["SubnetIds"].([]any)
	seen := map[string]bool{}
	subnets := make([]any, 0, len(ids))
	for _, value := range ids {
		id, _ := value.(string)
		if !rdsSubnetPattern.MatchString(id) {
			return Failure("InvalidSubnet", "Subnet IDs look like subnet-0123456789abcdef0.")
		}
		if seen[id] {
			return invalid("Subnet %s is listed twice.", id)
		}
		seen[id] = true
		subnets = append(subnets, map[string]any{"SubnetIdentifier": id})
	}
	if len(subnets) == 0 {
		return invalid("Specify at least one subnet ID.")
	}
	if len(subnets) > 20 {
		return Failure(quotaCode, "A subnet group holds at most 20 subnets.")
	}
	delete(input, "SubnetIds")
	input["Subnets"] = subnets
	return nil
}

// queryHyphenName applies the shared rule that a name neither ends with a
// hyphen nor contains two consecutive hyphens.
func queryHyphenName(name string) error {
	if !queryGroupPattern.MatchString(name) || strings.HasSuffix(name, "-") || strings.Contains(name, "--") {
		return invalid("Names are 1 to 255 letters, digits or hyphens, start with a letter and contain no trailing or consecutive hyphens.")
	}
	return nil
}

// queryDescribe lowercases a stored-lowercase name filter and applies the
// documented MaxRecords range of the Describe operation.
func queryDescribe(member string, lower bool) func(map[string]any) error {
	return func(input map[string]any) error {
		if lower {
			lowerMember(input, member)
		}
		return queryMaxRecords(input, 20, 100)
	}
}

// elastiCache serves cache parameter groups, cache subnet groups,
// IAM-authenticated users and, as configuration records, cache clusters,
// replication groups, their snapshots and serverless caches over the Query
// protocol. Clusters, groups and snapshots have a clock-evaluated lifecycle
// (elasticache_lifecycle.go). Nothing that acts on a running cache is bound.
var elastiCache = &Service{
	Model: "elasticache", Title: "Amazon ElastiCache", IAMPrefix: "elasticache", Issues: []int{125},
	Resources: []*Resource{
		{Kind: "cacheParameterGroup", Shape: "CacheParameterGroup", ID: "name", ARN: "arn:{partition}:elasticache:{region}:{account}:parametergroup:{name}",
			ARNMember: "ARN", NameMember: "CacheParameterGroupName", Unique: true, Limit: 300, TagOnCreate: "AddTagsToResource", Generate: map[string]any{"IsGlobal": false}},
		{Kind: "cacheSubnetGroup", Shape: "CacheSubnetGroup", ID: "name", ARN: "arn:{partition}:elasticache:{region}:{account}:subnetgroup:{name}",
			ARNMember: "ARN", NameMember: "CacheSubnetGroupName", Unique: true, Limit: 300, TagOnCreate: "AddTagsToResource"},
		{Kind: "user", Shape: "User", ID: "name", ARN: "arn:{partition}:elasticache:{region}:{account}:user:{name}",
			ARNMember: "ARN", NameMember: "UserId", Unique: true, Limit: 2000, TagOnCreate: "AddTagsToResource",
			Generate: map[string]any{"Status": "active", "UserGroupIds": []any{}}},
		{Kind: "cacheCluster", Shape: "CacheCluster", ID: "name", ARN: "arn:{partition}:elasticache:{region}:{account}:cluster:{name}",
			ARNMember: "ARN", NameMember: "CacheClusterId", Unique: true, Limit: elastiCacheNodeQuota, TagOnCreate: "AddTagsToResource", CheckCreate: elastiCacheNodeBudget,
			Generate: map[string]any{"CacheClusterStatus": "creating", "CacheClusterCreateTime": "$now"}},
		{Kind: "replicationGroup", Shape: "ReplicationGroup", ID: "name", ARN: "arn:{partition}:elasticache:{region}:{account}:replicationgroup:{name}",
			ARNMember: "ARN", NameMember: "ReplicationGroupId", Unique: true, Limit: elastiCacheGroupLimit, TagOnCreate: "AddTagsToResource", CheckCreate: elastiCacheGroupBudget,
			Aliases:  map[string]string{"ReplicationGroupDescription": "Description"},
			Generate: map[string]any{"Status": "creating", "ReplicationGroupCreateTime": "$now"}},
		{Kind: "serverlessCache", Shape: "ServerlessCache", ID: "name", ARN: "arn:{partition}:elasticache:{region}:{account}:serverlesscache:{name}",
			ARNMember: "ARN", NameMember: "ServerlessCacheName", Unique: true, Limit: 40, TagOnCreate: "AddTagsToResource",
			Generate: map[string]any{"Status": "creating", "CreateTime": "$now"}},
		{Kind: "snapshot", Shape: "Snapshot", ID: "name", ARN: "arn:{partition}:elasticache:{region}:{account}:snapshot:{name}",
			ARNMember: "ARN", NameMember: "SnapshotName", Unique: true, Limit: elastiCacheSnapshotLimit},
	},
	Ops: []Op{
		{Name: "CreateCacheParameterGroup", Kind: Create, Resource: "cacheParameterGroup", Check: elastiCacheCreateParameterGroup},
		{Name: "DescribeCacheParameterGroups", Kind: List, Resource: "cacheParameterGroup", Names: "CacheParameterGroupName", Check: queryDescribe("", false)},
		{Name: "DeleteCacheParameterGroup", Kind: Delete, Resource: "cacheParameterGroup", Lookup: "CacheParameterGroupName"},
		{Name: "CreateCacheSubnetGroup", Kind: Create, Resource: "cacheSubnetGroup", Check: elastiCacheCreateSubnetGroup},
		{Name: "DescribeCacheSubnetGroups", Kind: List, Resource: "cacheSubnetGroup", Names: "CacheSubnetGroupName", Check: queryDescribe("CacheSubnetGroupName", true)},
		{Name: "ModifyCacheSubnetGroup", Kind: Update, Resource: "cacheSubnetGroup", Lookup: "CacheSubnetGroupName",
			Fields: []string{"CacheSubnetGroupDescription", "Subnets"}, Check: elastiCacheModifySubnetGroup},
		{Name: "DeleteCacheSubnetGroup", Kind: Delete, Resource: "cacheSubnetGroup", Lookup: "CacheSubnetGroupName", Check: func(input map[string]any) error {
			lowerMember(input, "CacheSubnetGroupName")
			return nil
		}},
		{Name: "CreateUser", Kind: Create, Resource: "user", Check: elastiCacheCreateUser},
		{Name: "DescribeUsers", Kind: List, Resource: "user", Names: "UserId", Filters: map[string]string{"Engine": "Engine"}},
		{Name: "ModifyUser", Kind: Update, Resource: "user", Lookup: "UserId", Fields: []string{"AccessString", "Engine"},
			Check: elastiCacheModifyUser, Merged: elastiCacheUserVersion},
		{Name: "DeleteUser", Kind: Delete, Resource: "user", Lookup: "UserId", Set: map[string]any{"Status": "deleting"}},
		{Name: "CreateCacheCluster", Kind: Create, Resource: "cacheCluster", Check: elastiCacheCreateCluster},
		{Name: "DescribeCacheClusters", Kind: List, Resource: "cacheCluster", Names: "CacheClusterId", Check: elastiCacheDescribeClusters, Handle: elastiCacheGuarded, Described: true},
		{Name: "ModifyCacheCluster", Kind: Update, Resource: "cacheCluster", Lookup: "CacheClusterId", By: "name", Accept: []string{"ApplyImmediately"},
			Fields: elastiCacheClusterFields, Check: elastiCacheModifyCluster, Merged: elastiCacheClusterNodes,
			Touch: []string{elastiCacheSince}, Set: map[string]any{elastiCacheTransition: "modifying"}, CheckUpdate: elastiCacheModifiable("cacheCluster"), Handle: elastiCacheModify, Described: true},
		{Name: "DeleteCacheCluster", Kind: Delete, Resource: "cacheCluster", Lookup: "CacheClusterId",
			Check: elastiCacheDeleteInput("CacheClusterId", 50), Handle: elastiCacheDelete("cacheCluster", "CacheClusterId"), Described: true},
		{Name: "CreateReplicationGroup", Kind: Create, Resource: "replicationGroup", Check: elastiCacheCreateGroup},
		{Name: "DescribeReplicationGroups", Kind: List, Resource: "replicationGroup", Names: "ReplicationGroupId", Check: elastiCacheDescribeGroups, Handle: elastiCacheGuarded, Described: true},
		{Name: "ModifyReplicationGroup", Kind: Update, Resource: "replicationGroup", Lookup: "ReplicationGroupId", By: "name", Accept: []string{"ApplyImmediately"},
			Fields: elastiCacheGroupFields, Check: elastiCacheModifyGroup,
			Touch: []string{elastiCacheSince}, Set: map[string]any{elastiCacheTransition: "modifying"}, CheckUpdate: elastiCacheModifiable("replicationGroup"), Handle: elastiCacheModify, Described: true},
		{Name: "DeleteReplicationGroup", Kind: Delete, Resource: "replicationGroup", Lookup: "ReplicationGroupId", Accept: []string{"RetainPrimaryCluster"},
			Check: elastiCacheDeleteInput("ReplicationGroupId", 40), Handle: elastiCacheDelete("replicationGroup", "ReplicationGroupId"), Described: true},
		{Name: "CreateSnapshot", Kind: Create, Resource: "snapshot", Check: elastiCacheCreateSnapshotInput, Handle: elastiCacheCreateSnapshot, Described: true},
		{Name: "DescribeSnapshots", Kind: List, Resource: "snapshot", Names: "SnapshotName", DefaultPage: 50,
			Filters: map[string]string{"CacheClusterId": "CacheClusterId", "ReplicationGroupId": "ReplicationGroupId", "SnapshotSource": "SnapshotSource"},
			Check:   elastiCacheDescribeSnapshotsInput, Handle: elastiCacheGuarded, Described: true},
		{Name: "DeleteSnapshot", Kind: Delete, Resource: "snapshot", Lookup: "SnapshotName", By: "name",
			Check: elastiCacheDeleteSnapshotInput, CheckInUse: elastiCacheSnapshotDeletable},
		{Name: "CreateServerlessCache", Kind: Create, Resource: "serverlessCache", Check: elastiCacheCreateServerless},
		{Name: "DescribeServerlessCaches", Kind: List, Resource: "serverlessCache", Names: "ServerlessCacheName", Check: func(input map[string]any) error {
			lowerMember(input, "ServerlessCacheName")
			return nil
		}},
		{Name: "ModifyServerlessCache", Kind: Update, Resource: "serverlessCache", Lookup: "ServerlessCacheName",
			Fields: elastiCacheServerlessFields, Check: elastiCacheModifyServerless},
		{Name: "DeleteServerlessCache", Kind: Delete, Resource: "serverlessCache", Lookup: "ServerlessCacheName",
			Check: elastiCacheDeleteRecord("ServerlessCacheName", "FinalSnapshotName"), Set: map[string]any{"Status": "deleting"}},
		{Name: "AddTagsToResource", Kind: Tag, Lookup: "ResourceName", Check: elastiCacheTagResource},
		{Name: "RemoveTagsFromResource", Kind: Untag, Lookup: "ResourceName", Check: elastiCacheResourceName},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceName", Check: elastiCacheResourceName},
	},
	Bounds: []string{
		"No cache engine runs and no cache protocol is served: a cache cluster, replication group or serverless cache has no node, shard, replica, endpoint, address or port, none of these is ever returned, and no key is stored or read, so issue #125 is only partly served. Cache clusters and replication groups have a lifecycle that is evaluated on every read against the engine clock, with no timer: creating for 3 seconds after creation, modifying for 3 seconds after a Modify, snapshotting for 3 seconds after CreateSnapshot, otherwise available (the 3 seconds are a simulator choice, not an AWS duration). Serverless caches stay in the creating state. Operations that need a running cache (RebootCacheCluster, IncreaseReplicaCount, DecreaseReplicaCount, TestFailover, TestMigration, StartMigration, CompleteMigration, CopySnapshot and every restore, serverless cache snapshots, global datastores, security groups, reserved nodes, service updates, events) and every other official operation return UnknownOperationException with HTTP 501.",
		"A snapshot (CreateSnapshot, DescribeSnapshots, DeleteSnapshot, FinalSnapshotIdentifier) is the stored configuration of its source at the moment it was taken and holds no data file: NodeSnapshots, node group configuration, Port, VpcId and KmsKeyId are never returned, KmsKeyId is refused because nothing is encrypted and no key is checked, and a snapshot cannot be copied, exported or restored. CreateSnapshot needs exactly one of CacheClusterId and ReplicationGroupId (InvalidParameterCombination), an existing source (CacheClusterNotFound, ReplicationGroupNotFoundFault) that is available (InvalidCacheClusterState, InvalidReplicationGroupState) and runs Valkey or Redis OSS on a node type other than cache.t1.micro (SnapshotFeatureNotSupportedFault for Memcached and cache.t1.micro, as the fault documents; a cluster that names no engine is refused with InvalidParameterValue), and a new name (SnapshotAlreadyExistsFault). A snapshot is creating for 3 seconds and then available, SnapshotSource is always manual because no automatic snapshot is taken, and it outlives its source. DeleteSnapshot refuses a snapshot that is still creating with InvalidSnapshotState (the model declares the fault without listing states), removes the snapshot at once and returns it with status deleting. The pinned model states no constraint for a snapshot name: the simulator accepts 1 to 255 letters, digits or hyphens that start with a letter and neither end with a hyphen nor contain two consecutive hyphens, keeps the case, and refuses anything else with InvalidParameterValue. At most 100 snapshots exist per Region (a simulator limit; the endpoints and quotas page lists none), answered with SnapshotQuotaExceededFault. DescribeSnapshots filters by SnapshotName (SnapshotNotFoundFault when missing), CacheClusterId, ReplicationGroupId and SnapshotSource (user or system), accepts MaxRecords from 20 to 50 with the documented default of 50, and refuses ShowNodeGroupConfig true.",
		"The simulator stores no credentials: AuthToken and AuthTokenUpdateStrategy are refused with InvalidParameterValue instead of being accepted and discarded, so a record is created without an auth token (and, like a user, without a password); Port is refused because no listener exists. SnapshotArns, SnapshotName and ServerlessCacheSnapshotName (restores), CacheSecurityGroupNames (EC2-Classic), UserGroupId and UserGroupIds, LogDeliveryConfigurations (the request and description shapes differ), outposts, global replication groups, a cache cluster's ReplicationGroupId and every member the official description does not hold are refused as well. A replication group description holds no engine version, maintenance window, notification topic, parameter group, subnet group, security group, node count or node group, so EngineVersion, CacheParameterGroupName, CacheSubnetGroupName, SecurityGroupIds, PreferredMaintenanceWindow, NotificationTopicArn, NumCacheClusters, NumNodeGroups, ReplicasPerNodeGroup, PreferredCacheClusterAZs and NodeGroupConfiguration are refused for replication groups, which therefore have no MemberClusters.",
		"User groups are not implemented: a group references users by ID (a member the engine cannot check against existing users), requires the account's default user, which is not modeled, and must drop a deleted user and keep ReplicationGroups and ServerlessCaches in step, none of which the stored model expresses, so CreateUserGroup, ModifyUserGroup, DescribeUserGroups and DeleteUserGroup return UnknownOperationException with HTTP 501, users always report no UserGroupIds, and records cannot name user groups.",
		"A record keeps exactly the settings it was given: engine versions, node types, maintenance and snapshot windows and similar settings are stored without checking them against ElastiCache offerings and no default is filled in. ModifyCacheCluster and ModifyReplicationGroup need an available resource (InvalidCacheClusterState, InvalidReplicationGroupState) and apply every change at once whatever ApplyImmediately says, because no maintenance window ever occurs: no pending value exists (AWS defers some changes when ApplyImmediately is false). DeleteCacheCluster and DeleteReplicationGroup need an available resource too, remove it at once and return it with status deleting, so no deleting period can be observed and the identifier is free immediately; FinalSnapshotIdentifier takes the final snapshot in the same transaction (a delete whose final snapshot is refused deletes nothing), RetainPrimaryCluster true is refused because a replication group has no primary cluster to retain, and DeleteServerlessCache refuses FinalSnapshotName. Identifiers are letters, digits and hyphens that start with a letter and neither end with a hyphen nor contain two consecutive hyphens (1 to 50 characters for cache clusters, 40 for replication groups and serverless caches) and are stored in lowercase; a Describe, Modify, Delete or CreateSnapshot request whose identifier breaks that rule (an ARN, for example) is refused with InvalidParameterValue. Engine is memcached, redis or valkey (redis or valkey for replication groups); NumCacheNodes is 1 for redis and valkey and 1 to 40 for memcached and for a record that names no engine (the official model does not require Engine, so the widest documented range applies, on create and on modify); AutomaticFailoverEnabled, MultiAZEnabled and DataTieringEnabled are reported as enabled or disabled.",
		"Quotas: the Amazon ElastiCache endpoints and quotas page gives 300 nodes per Region, counted over the NumCacheNodes of all cache clusters of the Region inside the write transaction (a cluster that names no NumCacheNodes counts as one node) and answered with NodeQuotaForCustomerExceeded on CreateCacheCluster and on a ModifyCacheCluster that raises the node count; clusters stored by an earlier release count as they are, and a Region above the quota still accepts modifications that add no node, reductions and deletes. The same page gives 40 serverless caches, 300 parameter groups, 300 subnet groups and 2,000 users per Region. At most 50 replication groups exist per Region (a simulator limit, because a replication group has no nodes to count), answered with ClusterQuotaForCustomerExceeded.",
		"IAM: each operation is authorized as the action of its name before any state is read. Following the service authorization reference, a Create request that carries tags also needs elasticache:AddTagsToResource on the new resource; CreateSnapshot is authorized on the source cluster or replication group and on the new snapshot; DeleteCacheCluster and DeleteReplicationGroup with FinalSnapshotIdentifier are also authorized on the final snapshot and need elasticache:CreateSnapshot on the source and on the final snapshot. Condition keys are not evaluated.",
		"A cache cluster reports its parameter group (status in-sync), notification topic (not checked, status active) and security groups (status active) by ID or name only, and names its cache subnet group, which, like the parameter group, need not exist and can be deleted while in use. DescribeCacheClusters refuses ShowCacheNodeInfo true because no node exists, and treats ShowCacheClustersNotInReplicationGroups as having no effect because no cluster belongs to a replication group.",
		"Users must use iam authentication and the engine valkey or redis: passwords and NoPasswordRequired are refused so no password is stored, the user name must equal the user ID (the ElastiCache rule for IAM-enabled users), and the default user is refused and not pre-created. Access strings are stored without parsing, and AppendAccessString is not implemented. MinimumEngineVersion is 6.0 for redis and 7.2 for valkey as documented; DeleteUser returns the user with status deleting.",
		"Parameter values are not modeled: ModifyCacheParameterGroup, ResetCacheParameterGroup, DescribeCacheParameters, DescribeEngineDefaultParameters and DescribeCacheEngineVersions are not implemented, and default parameter groups and the default cache subnet group are not pre-created. A parameter group family must be one of the documented values and is not checked against engine versions; names are stored as given and IsGlobal is always false.",
		"A cache subnet group needs 1 to 20 distinct subnet-xxxxxxxx or subnet-xxxxxxxxxxxxxxxxx IDs that are not resolved, so it reports no VPC, Availability Zone, Outpost or supported network type, and more than 20 subnets (the documented Subnets per subnet group quota) fail with CacheSubnetQuotaExceededFault. Cache subnet group names are 1 to 255 letters, digits or hyphens and are stored in lowercase.",
		"Describe operations refuse Marker values that were not issued for the request, accept MaxRecords from 20 to 100 for parameter groups, subnet groups, cache clusters and replication groups (DescribeServerlessCaches takes the official MaxResults) and fail with the operation's not-found fault for an unknown name; DescribeUsers refuses Filters and a MaxRecords below 1.",
		"Tags apply to the seven resource kinds by ARN (arn:aws:elasticache:region:account:parametergroup:name, subnetgroup:name, user:id, cluster:id, replicationgroup:id, serverlesscache:name and snapshot:name), in any lifecycle state (AWS documents that ListTagsForResource fails while a cluster is not available). Tag keys are required, must not start with aws:, are at most 128 characters and must be unique in one request, and tag values are at most 256 characters, as the ElastiCache user guide page \"Tagging your ElastiCache resources\" states; anything else is refused with InvalidParameterValue. A tag operation that races a write to the same resource can lose and answer InvalidParameterValue asking to retry. AddTagsToResource and RemoveTagsFromResource return an empty TagList, removing a missing key succeeds instead of failing with TagNotFound, and a well-formed ARN of an unknown resource fails with CacheClusterNotFound, the first not-found fault the official tag operations model; a malformed ARN fails with InvalidARN. More than 50 tags in one request fail with TagQuotaPerResourceExceeded, but adding tags that bring the total beyond 50 fails with InvalidParameterValue.",
	},
}

func elastiCacheCreateParameterGroup(input map[string]any) error {
	if family, _ := input["CacheParameterGroupFamily"].(string); !slices.Contains(elastiCacheFamilies, family) {
		return Failure("InvalidParameterValueException", "CacheParameterGroupFamily must be one of "+strings.Join(elastiCacheFamilies, ", ")+".")
	}
	return elastiCacheTags(input)
}

func elastiCacheCreateSubnetGroup(input map[string]any) error {
	name, _ := input["CacheSubnetGroupName"].(string)
	if !querySubnetGroupPattern.MatchString(name) {
		return Failure("InvalidParameterValueException", "Cache subnet group names are 1 to 255 letters, digits or hyphens.")
	}
	lowerMember(input, "CacheSubnetGroupName")
	if err := querySubnets(input, "CacheSubnetQuotaExceededFault"); err != nil {
		return err
	}
	return elastiCacheTags(input)
}

func elastiCacheModifySubnetGroup(input map[string]any) error {
	lowerMember(input, "CacheSubnetGroupName")
	if _, ok := input["SubnetIds"]; !ok {
		return nil
	}
	return querySubnets(input, "CacheSubnetQuotaExceededFault")
}

// elastiCacheNoPasswords refuses every way of storing or waiving a password.
func elastiCacheNoPasswords(input map[string]any) error {
	for _, member := range []string{"Passwords", "NoPasswordRequired"} {
		if _, ok := input[member]; ok {
			return Failure("InvalidParameterValueException", "Only iam authentication is supported: the simulator never stores passwords.")
		}
	}
	if mode, ok := input["AuthenticationMode"].(map[string]any); ok {
		if mode["Type"] != "iam" || mode["Passwords"] != nil {
			return Failure("InvalidParameterValueException", "Only iam authentication is supported: the simulator never stores passwords.")
		}
	}
	return nil
}

func elastiCacheEngine(input map[string]any) error {
	if engine, ok := input["Engine"].(string); ok {
		if _, known := elastiCacheEngines[engine]; !known {
			return Failure("InvalidParameterValueException", "Engine must be valkey or redis.")
		}
	}
	return nil
}

func elastiCacheCreateUser(input map[string]any) error {
	if err := elastiCacheNoPasswords(input); err != nil {
		return err
	}
	if _, ok := input["AuthenticationMode"]; !ok {
		return Failure("InvalidParameterCombinationException", "Specify AuthenticationMode with Type iam.")
	}
	id, _ := input["UserId"].(string)
	if name, _ := input["UserName"].(string); name != id {
		return Failure("InvalidParameterValueException", "The user name of an IAM-authenticated user must equal its user ID.")
	}
	if strings.EqualFold(id, "default") {
		return Failure("InvalidParameterValueException", "The default user is reserved and not modeled by the simulator.")
	}
	if err := elastiCacheEngine(input); err != nil {
		return err
	}
	input["MinimumEngineVersion"] = elastiCacheEngines[input["Engine"].(string)]
	delete(input, "AuthenticationMode")
	input["Authentication"] = map[string]any{"Type": "iam"}
	return elastiCacheTags(input)
}

func elastiCacheModifyUser(input map[string]any) error {
	if err := elastiCacheNoPasswords(input); err != nil {
		return err
	}
	delete(input, "AuthenticationMode")
	return elastiCacheEngine(input)
}

// elastiCacheUserVersion keeps MinimumEngineVersion in step with a changed
// engine.
func elastiCacheUserVersion(document, supplied map[string]any) error {
	if engine, ok := supplied["Engine"].(string); ok {
		document["MinimumEngineVersion"] = elastiCacheEngines[engine]
	}
	return nil
}

func elastiCacheResourceName(input map[string]any) error {
	if name, _ := input["ResourceName"].(string); !elastiCacheARN.MatchString(name) {
		return Failure("InvalidARNFault", "ResourceName must be the ARN of an ElastiCache resource.")
	}
	return nil
}

func elastiCacheTagResource(input map[string]any) error {
	if err := elastiCacheResourceName(input); err != nil {
		return err
	}
	return elastiCacheTags(input)
}

// redshift serves cluster parameter groups and cluster subnet groups and, as
// configuration records, clusters over the Query protocol. SQL runs through
// the redshift-data model (redshift_data.go); no other warehouse action is bound.
var redshift = &Service{
	Model: "redshift", Title: "Amazon Redshift", IAMPrefix: "redshift", Issues: []int{77},
	Resources: []*Resource{
		{Kind: "clusterParameterGroup", Shape: "ClusterParameterGroup", ID: "name", ARN: "arn:{partition}:redshift:{region}:{account}:parametergroup:{name}",
			NameMember: "ParameterGroupName", Unique: true, Limit: 50},
		{Kind: "clusterSubnetGroup", Shape: "ClusterSubnetGroup", ID: "name", ARN: "arn:{partition}:redshift:{region}:{account}:subnetgroup:{name}",
			NameMember: "ClusterSubnetGroupName", Unique: true, Limit: 50},
		{Kind: "cluster", Shape: "Cluster", ID: "name", ARN: "arn:{partition}:redshift:{region}:{account}:cluster:{name}",
			NameMember: "ClusterIdentifier", Unique: true, Limit: 20,
			Generate: map[string]any{"ClusterStatus": "creating", "ClusterCreateTime": "$now", "DBName": "dev"}},
	},
	Ops: []Op{
		{Name: "CreateClusterParameterGroup", Kind: Create, Resource: "clusterParameterGroup", Check: redshiftCreateParameterGroup},
		{Name: "DescribeClusterParameterGroups", Kind: List, Resource: "clusterParameterGroup", Names: "ParameterGroupName", Check: queryDescribe("ParameterGroupName", true)},
		{Name: "DeleteClusterParameterGroup", Kind: Delete, Resource: "clusterParameterGroup", Lookup: "ParameterGroupName", Check: func(input map[string]any) error {
			lowerMember(input, "ParameterGroupName")
			return nil
		}},
		{Name: "CreateClusterSubnetGroup", Kind: Create, Resource: "clusterSubnetGroup", Check: redshiftCreateSubnetGroup},
		{Name: "DescribeClusterSubnetGroups", Kind: List, Resource: "clusterSubnetGroup", Names: "ClusterSubnetGroupName", Check: queryDescribe("ClusterSubnetGroupName", true)},
		{Name: "ModifyClusterSubnetGroup", Kind: Update, Resource: "clusterSubnetGroup", Lookup: "ClusterSubnetGroupName",
			Fields: []string{"Description", "Subnets"}, Check: redshiftModifySubnetGroup},
		{Name: "DeleteClusterSubnetGroup", Kind: Delete, Resource: "clusterSubnetGroup", Lookup: "ClusterSubnetGroupName", Check: func(input map[string]any) error {
			lowerMember(input, "ClusterSubnetGroupName")
			return nil
		}},
		{Name: "CreateCluster", Kind: Create, Resource: "cluster", Check: redshiftCreateCluster},
		{Name: "DescribeClusters", Kind: List, Resource: "cluster", Names: "ClusterIdentifier", Check: queryDescribe("ClusterIdentifier", true)},
		{Name: "ModifyCluster", Kind: Update, Resource: "cluster", Lookup: "ClusterIdentifier", Fields: redshiftClusterFields, Check: redshiftModifyCluster},
		{Name: "DeleteCluster", Kind: Delete, Resource: "cluster", Lookup: "ClusterIdentifier", Accept: []string{"SkipFinalClusterSnapshot"},
			Check: redshiftDeleteCluster, Set: map[string]any{"ClusterStatus": "deleting"}},
		{Name: "CreateTags", Kind: Tag, Lookup: "ResourceName", Check: redshiftTags},
		{Name: "DeleteTags", Kind: Untag, Lookup: "ResourceName"},
		{Name: "DescribeTags", Kind: ListTags, Lookup: "ResourceName", Check: redshiftDescribeTagsInput},
	},
	Bounds: []string{
		"Clusters are stored configuration records: no node, endpoint, address, port, listener, public key or network interface exists, no endpoint, address, port or node list is ever returned, and no data share, integration or warehouse exists. The only SQL a cluster runs is the bounded statement form of the Redshift Data API (redshift-data), which the simulator evaluates itself. Cluster parameter groups and cluster subnet groups are stored configuration too. Operations that act on a running warehouse (RebootCluster, PauseCluster, ResumeCluster, ResizeCluster, FailoverPrimaryCompute, snapshots, copies and restores, data sharing, integrations, queries) and every other official operation return UnknownOperationException with HTTP 501.",
		"The simulator stores no credentials: MasterUserPassword, ManageMasterPassword and MasterPasswordSecretKmsKeyId are refused with InvalidParameterValue instead of being accepted and discarded, so a cluster is created with MasterUsername and no password (AWS would require a password or a managed secret). Port and ElasticIp are refused because no address or listener exists; cluster security groups, HSM certificates and configurations, snapshot schedules, AdditionalInfo, LoadSampleData, IAM Identity Center applications, catalogs, Availability Zone relocation, Aqua, renaming (NewClusterIdentifier) and every member the official cluster description does not hold are refused as well.",
		"A cluster keeps exactly the settings it was given: node types, versions, maintenance windows, encryption keys and similar settings are stored without checking them against Redshift offerings, and the only defaults are DBName dev and one node. CreateCluster returns ClusterStatus creating, and every later read reports available once one second has passed since ClusterCreateTime (a simulator choice, evaluated on read; a cluster stored by an earlier release in the creating state is read the same way and its stored row is not rewritten); ModifyCluster is accepted in any state and applies immediately (no pending values exist), and DeleteCluster returns the cluster with status deleting. DeleteCluster needs SkipFinalClusterSnapshot true because no snapshot can be taken, so FinalClusterSnapshotIdentifier and FinalClusterSnapshotRetentionPeriod are refused. ClusterIdentifier is 1 to 63 lowercase letters, digits or hyphens that start with a letter and neither end with a hyphen nor contain two consecutive hyphens (uppercase letters are refused, as documented), MasterUsername is required and 1 to 128 lowercase letters, digits or _+.@- characters that start with a letter and are not public, DBName is 1 to 64 lowercase letters or digits, ClusterType is stored as its node count (a single-node cluster has one node, a multi-node cluster states NumberOfNodes from 1 to 100, and ModifyCluster needs NodeType with either), AutomatedSnapshotRetentionPeriod is 0 to 35, ManualSnapshotRetentionPeriod is -1 or 1 to 3653, IpAddressType is ipv4 or dualstack, and MultiAZ is reported as Enabled or Disabled. At most 20 clusters exist per Region (a local limit that answers ClusterQuotaExceeded).",
		"A cluster reports its parameter group (status in-sync), VPC security groups (status active) and IAM roles (status in-sync) by name or ID only and names its cluster subnet group, none of which needs to exist or is protected from deletion while in use; it reports no VPC, subnets or Availability Zones of its own, and DescribeClusters refuses TagKeys and TagValues.",
		"Snapshot schedules, scheduled actions, usage limits, event subscriptions, HSM certificates and configurations, snapshot copy grants, authentication profiles and cluster security groups are not implemented: they need a cluster, a topic, a key, an IAM role or a schedule grammar the stored model cannot evaluate, so their APIs return UnknownOperationException with HTTP 501.",
		"Parameter values are not modeled: ModifyClusterParameterGroup, ResetClusterParameterGroup, DescribeClusterParameters and DescribeDefaultClusterParameters are not implemented, and default parameter groups and the default subnet group are not pre-created. A parameter group family is stored without checking that it exists. Parameter group names are 1 to 255 letters, digits or hyphens, start with a letter, contain no trailing or consecutive hyphens and are stored in lowercase.",
		"A subnet group needs 1 to 20 distinct subnet-xxxxxxxx or subnet-xxxxxxxxxxxxxxxxx IDs that are not resolved, so it reports no VPC, Availability Zone, subnet status, group status or supported IP address type; the 20-subnet limit is returned as ClusterSubnetQuotaExceededFault. Subnet group names are 1 to 255 letters, digits or hyphens, are stored in lowercase and must not be Default.",
		"DescribeClusters, DescribeClusterParameterGroups and DescribeClusterSubnetGroups refuse TagKeys, TagValues and Marker values that were not issued for the request, accept MaxRecords from 20 to 100 and fail with the operation's not-found fault for an unknown name. Resource counts per Region (50 parameter groups, 50 subnet groups and 20 clusters) are local limits.",
		"CreateTags, DeleteTags and DescribeTags apply to the three stored resource kinds by ARN (arn:aws:redshift:region:account:parametergroup:name, subnetgroup:name and cluster:id) and fail with ResourceNotFoundFault for a missing or out-of-region resource. DescribeTags requires one ResourceName ARN and filters its tags by TagKeys and TagValues; ResourceType, MaxRecords, Marker and account-wide tag enumeration are not supported. Tags also appear on group and cluster descriptions. Tag keys for writes are required and must not start with aws:. Removing a missing key succeeds.",
	},
}

func redshiftCreateParameterGroup(input map[string]any) error {
	name, _ := input["ParameterGroupName"].(string)
	if err := queryHyphenName(name); err != nil {
		return err
	}
	lowerMember(input, "ParameterGroupName")
	return queryTags(input, "InvalidTagFault", "TagLimitExceededFault")
}

func redshiftCreateSubnetGroup(input map[string]any) error {
	name, _ := input["ClusterSubnetGroupName"].(string)
	if !querySubnetGroupPattern.MatchString(name) {
		return invalid("Subnet group names are 1 to 255 letters, digits or hyphens.")
	}
	if strings.EqualFold(name, "default") {
		return invalid("The subnet group name must not be Default.")
	}
	lowerMember(input, "ClusterSubnetGroupName")
	if err := querySubnets(input, "ClusterSubnetQuotaExceededFault"); err != nil {
		return err
	}
	return queryTags(input, "InvalidTagFault", "TagLimitExceededFault")
}

func redshiftModifySubnetGroup(input map[string]any) error {
	lowerMember(input, "ClusterSubnetGroupName")
	return querySubnets(input, "ClusterSubnetQuotaExceededFault")
}

func redshiftTags(input map[string]any) error {
	return queryTags(input, "InvalidTagFault", "TagLimitExceededFault")
}

// Cache cluster, replication group and serverless cache records. They hold
// the settings a request names and nothing a running cache would report.

var (
	elastiCacheNamePattern    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]*$`)
	elastiCacheSnapshotTime   = regexp.MustCompile(`^(?:[01][0-9]|2[0-3]):[0-5][0-9]$`)
	elastiCacheTopicPattern   = regexp.MustCompile(`^arn:aws:sns:[a-z0-9-]+:[0-9]{12}:[A-Za-z0-9_-]{1,256}$`)
	elastiCacheClusterEngines = []string{"memcached", "redis", "valkey"}
	elastiCacheGroupEngines   = []string{"redis", "valkey"}

	elastiCacheClusterFields = []string{"NumCacheNodes", "SecurityGroups", "PreferredMaintenanceWindow", "CacheParameterGroup", "NotificationConfiguration", "Engine",
		"EngineVersion", "AutoMinorVersionUpgrade", "SnapshotRetentionLimit", "SnapshotWindow", "CacheNodeType", "IpDiscovery"}
	elastiCacheGroupFields = []string{"ReplicationGroupDescription", "AutomaticFailover", "MultiAZ", "AutoMinorVersionUpgrade", "SnapshotRetentionLimit",
		"SnapshotWindow", "CacheNodeType", "Engine", "TransitEncryptionEnabled", "TransitEncryptionMode", "ClusterMode", "IpDiscovery"}
	elastiCacheServerlessFields = []string{"Description", "CacheUsageLimits", "SecurityGroupIds", "SnapshotRetentionLimit", "DailySnapshotTime", "Engine", "MajorEngineVersion"}
)

// elastiCacheRefuse rejects members the bounded records cannot honour. An
// auth token is refused rather than accepted and dropped.
func elastiCacheRefuse(input map[string]any, unsimulated ...string) error {
	for _, member := range []string{"AuthToken", "AuthTokenUpdateStrategy"} {
		if _, ok := input[member]; ok {
			return Failure("InvalidParameterValueException", "The simulator never stores passwords, tokens or secrets: omit "+member+" and create the record without one.")
		}
	}
	if _, ok := input["Port"]; ok {
		return Failure("InvalidParameterValueException", "Port configures a network listener. No listener exists in the simulator, so no port is stored.")
	}
	for _, member := range unsimulated {
		if _, ok := input[member]; ok {
			return Failure("InvalidParameterValueException", member+" is not supported by the simulator: it needs a resource or behavior the stored record does not provide.")
		}
	}
	return nil
}

// elastiCacheIdentifier applies the documented identifier rule with the
// longest length each record kind allows and stores the name in lowercase.
func elastiCacheIdentifier(input map[string]any, member string, most int) error {
	name, _ := input[member].(string)
	if len(name) > most || !elastiCacheNamePattern.MatchString(name) || strings.HasSuffix(name, "-") || strings.Contains(name, "--") {
		return Failure("InvalidParameterValueException", fmt.Sprintf("%s must be 1 to %d letters, digits or hyphens, start with a letter and neither end with a hyphen nor contain two consecutive hyphens.", member, most))
	}
	lowerMember(input, member)
	return nil
}

func elastiCacheEngineIn(input map[string]any, allowed []string) error {
	if engine, ok := input["Engine"].(string); ok && !slices.Contains(allowed, engine) {
		return Failure("InvalidParameterValueException", "Engine must be one of "+strings.Join(allowed, ", ")+".")
	}
	return nil
}

// elastiCacheNodeCount applies the documented node counts: one for Redis OSS
// and Valkey clusters, 1 to 40 for Memcached and for a record without an
// engine (the widest documented range, since the engine is optional).
func elastiCacheNodeCount(n float64, engine string) error {
	if engine == "redis" || engine == "valkey" {
		if n != 1 {
			return Failure("InvalidParameterValueException", "NumCacheNodes must be 1 for redis and valkey and from 1 to 40 for memcached.")
		}
		return nil
	}
	if n < 1 || n > 40 || n != float64(int64(n)) {
		return Failure("InvalidParameterValueException", "NumCacheNodes must be 1 for redis and valkey and from 1 to 40 for memcached.")
	}
	return nil
}

func elastiCacheNodes(input map[string]any, engine string) error {
	if n, ok := Number(input["NumCacheNodes"]); ok {
		return elastiCacheNodeCount(n, engine)
	}
	return nil
}

// elastiCacheClusterNodes rechecks the node count against the stored engine
// when either changes.
func elastiCacheClusterNodes(document, supplied map[string]any) error {
	_, nodes := supplied["NumCacheNodes"]
	_, engine := supplied["Engine"]
	if n, ok := Number(document["NumCacheNodes"]); ok && (nodes || engine) {
		name, _ := document["Engine"].(string)
		return elastiCacheNodeCount(n, name)
	}
	return nil
}

func elastiCacheSecurityGroups(input map[string]any, source, target, idMember string) error {
	ids, ok := input[source].([]any)
	if !ok {
		return nil
	}
	items := make([]any, 0, len(ids))
	for _, value := range ids {
		id, _ := value.(string)
		if !rdsSecurityPattern.MatchString(id) {
			return Failure("InvalidParameterValueException", "Security group IDs look like sg-0123456789abcdef0.")
		}
		items = append(items, map[string]any{idMember: id, "Status": "active"})
	}
	delete(input, source)
	input[target] = items
	return nil
}

// elastiCacheClusterReferences stores group names as the official status
// members of a cache cluster description.
func elastiCacheClusterReferences(input map[string]any) error {
	if name, ok := input["CacheParameterGroupName"].(string); ok {
		if !rdsReferencePattern.MatchString(name) {
			return Failure("InvalidParameterValueException", "CacheParameterGroupName is not a valid group name.")
		}
		delete(input, "CacheParameterGroupName")
		input["CacheParameterGroup"] = map[string]any{"CacheParameterGroupName": strings.ToLower(name), "ParameterApplyStatus": "in-sync", "CacheNodeIdsToReboot": []any{}}
	}
	lowerMember(input, "CacheSubnetGroupName")
	if topic, ok := input["NotificationTopicArn"].(string); ok {
		if !elastiCacheTopicPattern.MatchString(topic) {
			return Failure("InvalidParameterValueException", "NotificationTopicArn must be the ARN of an SNS topic.")
		}
		delete(input, "NotificationTopicArn")
		input["NotificationConfiguration"] = map[string]any{"TopicArn": topic, "TopicStatus": "active"}
	}
	return elastiCacheSecurityGroups(input, "SecurityGroupIds", "SecurityGroups", "SecurityGroupId")
}

func elastiCacheCreateCluster(input map[string]any) error {
	if err := elastiCacheRefuse(input, "CacheSecurityGroupNames", "ReplicationGroupId", "LogDeliveryConfigurations", "PreferredOutpostArn", "NotificationTopicStatus"); err != nil {
		return err
	}
	if err := elastiCacheIdentifier(input, "CacheClusterId", 50); err != nil {
		return err
	}
	if err := elastiCacheEngineIn(input, elastiCacheClusterEngines); err != nil {
		return err
	}
	engine, _ := input["Engine"].(string)
	if err := elastiCacheNodes(input, engine); err != nil {
		return err
	}
	if err := elastiCacheClusterReferences(input); err != nil {
		return err
	}
	return elastiCacheTags(input)
}

func elastiCacheModifyCluster(input map[string]any) error {
	if err := elastiCacheRefuse(input, "CacheSecurityGroupNames", "LogDeliveryConfigurations", "NotificationTopicStatus"); err != nil {
		return err
	}
	if err := elastiCacheKnownID(input, "CacheClusterId", 50); err != nil {
		return err
	}
	if err := elastiCacheEngineIn(input, elastiCacheClusterEngines); err != nil {
		return err
	}
	engine, _ := input["Engine"].(string)
	if err := elastiCacheNodes(input, engine); err != nil {
		return err
	}
	return elastiCacheClusterReferences(input)
}

// elastiCacheDescribeClusters answers DescribeCacheClusters: no node exists
// to show, and a cluster is never a member of a replication group.
func elastiCacheDescribeClusters(input map[string]any) error {
	if show, ok := input["ShowCacheNodeInfo"].(bool); ok {
		if show {
			return Failure("InvalidParameterValueException", "ShowCacheNodeInfo is not supported: no cache node exists in the simulator.")
		}
		delete(input, "ShowCacheNodeInfo")
	}
	delete(input, "ShowCacheClustersNotInReplicationGroups")
	if err := elastiCacheKnownID(input, "CacheClusterId", 50); err != nil {
		return err
	}
	return queryMaxRecords(input, 20, 100)
}

func elastiCacheDescribeGroups(input map[string]any) error {
	if err := elastiCacheKnownID(input, "ReplicationGroupId", 40); err != nil {
		return err
	}
	return queryMaxRecords(input, 20, 100)
}

// elastiCacheEnabled stores a boolean request member as the "enabled" or
// "disabled" text of the replication group description.
func elastiCacheEnabled(input map[string]any, request, stored string) {
	if value, ok := input[request].(bool); ok {
		delete(input, request)
		text := "disabled"
		if value {
			text = "enabled"
		}
		input[stored] = text
	}
}

func elastiCacheGroupMembers(input map[string]any) {
	elastiCacheEnabled(input, "AutomaticFailoverEnabled", "AutomaticFailover")
	elastiCacheEnabled(input, "MultiAZEnabled", "MultiAZ")
	elastiCacheEnabled(input, "DataTieringEnabled", "DataTiering")
}

func elastiCacheCreateGroup(input map[string]any) error {
	if err := elastiCacheRefuse(input, "UserGroupIds", "LogDeliveryConfigurations", "GlobalReplicationGroupId", "PrimaryClusterId", "CacheSecurityGroupNames"); err != nil {
		return err
	}
	if err := elastiCacheIdentifier(input, "ReplicationGroupId", 40); err != nil {
		return err
	}
	if err := elastiCacheEngineIn(input, elastiCacheGroupEngines); err != nil {
		return err
	}
	elastiCacheGroupMembers(input)
	return elastiCacheTags(input)
}

func elastiCacheModifyGroup(input map[string]any) error {
	if err := elastiCacheRefuse(input, "UserGroupIdsToAdd", "UserGroupIdsToRemove", "RemoveUserGroups", "LogDeliveryConfigurations", "CacheSecurityGroupNames", "NotificationTopicStatus"); err != nil {
		return err
	}
	if err := elastiCacheKnownID(input, "ReplicationGroupId", 40); err != nil {
		return err
	}
	if err := elastiCacheEngineIn(input, elastiCacheGroupEngines); err != nil {
		return err
	}
	elastiCacheGroupMembers(input)
	return nil
}

func elastiCacheServerless(input map[string]any) error {
	for _, member := range []string{"SubnetIds", "SecurityGroupIds"} {
		ids, _ := input[member].([]any)
		for _, value := range ids {
			id, _ := value.(string)
			if member == "SubnetIds" && !rdsSubnetPattern.MatchString(id) {
				return Failure("InvalidParameterValueException", "Subnet IDs look like subnet-0123456789abcdef0.")
			}
			if member == "SecurityGroupIds" && !rdsSecurityPattern.MatchString(id) {
				return Failure("InvalidParameterValueException", "Security group IDs look like sg-0123456789abcdef0.")
			}
		}
	}
	if at, ok := input["DailySnapshotTime"].(string); ok && !elastiCacheSnapshotTime.MatchString(at) {
		return Failure("InvalidParameterValueException", "DailySnapshotTime must be a time of day such as 05:00.")
	}
	return elastiCacheEngineIn(input, elastiCacheClusterEngines)
}

func elastiCacheCreateServerless(input map[string]any) error {
	if err := elastiCacheRefuse(input, "UserGroupId", "SnapshotArnsToRestore"); err != nil {
		return err
	}
	if err := elastiCacheIdentifier(input, "ServerlessCacheName", 40); err != nil {
		return err
	}
	if err := elastiCacheServerless(input); err != nil {
		return err
	}
	return elastiCacheTags(input)
}

func elastiCacheModifyServerless(input map[string]any) error {
	if err := elastiCacheRefuse(input, "UserGroupId", "RemoveUserGroup"); err != nil {
		return err
	}
	lowerMember(input, "ServerlessCacheName")
	return elastiCacheServerless(input)
}

// elastiCacheDeleteRecord refuses the final snapshot a delete would take: no
// snapshot can exist.
func elastiCacheDeleteRecord(member, snapshot string) func(map[string]any) error {
	return func(input map[string]any) error {
		lowerMember(input, member)
		if _, ok := input[snapshot]; ok {
			return Failure("InvalidParameterValueException", "No final snapshot can be taken because serverless cache snapshots are not implemented: omit "+snapshot+".")
		}
		return nil
	}
}

// Cluster records. They hold the settings a request names and nothing a
// running warehouse would report.

var (
	redshiftClusterPattern  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	redshiftUserPattern     = regexp.MustCompile(`^[a-z][a-z0-9_+.@-]{0,127}$`)
	redshiftDatabasePattern = regexp.MustCompile(`^[a-z0-9]{1,64}$`)
	redshiftRolePattern     = regexp.MustCompile(`^arn:aws:iam::[0-9]{12}:role/[A-Za-z0-9+=,.@_/-]{1,512}$`)

	redshiftClusterFields = []string{"NodeType", "NumberOfNodes", "VpcSecurityGroups", "ClusterParameterGroups", "AutomatedSnapshotRetentionPeriod",
		"ManualSnapshotRetentionPeriod", "PreferredMaintenanceWindow", "ClusterVersion", "AllowVersionUpgrade", "PubliclyAccessible", "EnhancedVpcRouting",
		"MaintenanceTrackName", "Encrypted", "KmsKeyId", "AvailabilityZone", "IpAddressType", "MultiAZ"}
)

// redshiftRefuse rejects members the bounded cluster record cannot honour. A
// password or secret is refused rather than accepted and dropped.
func redshiftRefuse(input map[string]any) error {
	for _, member := range []string{"MasterUserPassword", "ManageMasterPassword", "MasterPasswordSecretKmsKeyId"} {
		if _, ok := input[member]; ok {
			return invalid("The simulator never stores passwords, tokens or secrets: omit %s and create the cluster without one.", member)
		}
	}
	for _, member := range []string{"Port", "ElasticIp"} {
		if _, ok := input[member]; ok {
			return invalid("%s configures a network address or listener. None exists in the simulator, so it is not stored.", member)
		}
	}
	for _, member := range []string{"ClusterSecurityGroups", "HsmClientCertificateIdentifier", "HsmConfigurationIdentifier", "SnapshotScheduleIdentifier", "AdditionalInfo",
		"LoadSampleData", "RedshiftIdcApplicationArn", "CatalogName", "AvailabilityZoneRelocation", "AquaConfigurationStatus", "NewClusterIdentifier"} {
		if _, ok := input[member]; ok {
			return invalid("%s is not supported by the simulator: it needs a resource or behavior the stored cluster does not provide.", member)
		}
	}
	return nil
}

// redshiftNodes stores ClusterType as the node count it implies: a
// single-node cluster has one node, a multi-node cluster states its count.
func redshiftNodes(input map[string]any, create bool) error {
	kind, hasKind := input["ClusterType"].(string)
	nodes, hasNodes := input["NumberOfNodes"].(int64)
	delete(input, "ClusterType")
	if hasNodes && (nodes < 1 || nodes > 100) {
		return invalid("NumberOfNodes must be from 1 to 100.")
	}
	switch {
	case hasKind && kind == "single-node":
		if hasNodes && nodes != 1 {
			return invalid("A single-node cluster has one node.")
		}
		input["NumberOfNodes"] = int64(1)
	case hasKind && kind == "multi-node":
		if !hasNodes {
			return invalid("NumberOfNodes is required for a multi-node cluster.")
		}
	case hasKind:
		return invalid("ClusterType must be multi-node or single-node.")
	case create && !hasNodes:
		input["NumberOfNodes"] = int64(1)
	}
	return nil
}

// redshiftReferences stores group, role and security group names as the
// official membership members of the cluster description.
func redshiftReferences(input map[string]any) error {
	lowerMember(input, "ClusterSubnetGroupName")
	if name, ok := input["ClusterParameterGroupName"].(string); ok {
		if !rdsReferencePattern.MatchString(name) {
			return invalid("ClusterParameterGroupName is not a valid group name.")
		}
		delete(input, "ClusterParameterGroupName")
		input["ClusterParameterGroups"] = []any{map[string]any{"ParameterGroupName": strings.ToLower(name), "ParameterApplyStatus": "in-sync"}}
	}
	if ids, ok := input["VpcSecurityGroupIds"].([]any); ok {
		memberships := make([]any, 0, len(ids))
		for _, value := range ids {
			id, _ := value.(string)
			if !rdsSecurityPattern.MatchString(id) {
				return invalid("Security group IDs look like sg-0123456789abcdef0.")
			}
			memberships = append(memberships, map[string]any{"VpcSecurityGroupId": id, "Status": "active"})
		}
		delete(input, "VpcSecurityGroupIds")
		input["VpcSecurityGroups"] = memberships
	}
	if roles, ok := input["IamRoles"].([]any); ok {
		if len(roles) > 10 {
			return invalid("A cluster has at most 10 IAM roles.")
		}
		items := make([]any, 0, len(roles))
		for _, value := range roles {
			arn, _ := value.(string)
			if !redshiftRolePattern.MatchString(arn) {
				return invalid("IamRoles must be IAM role ARNs.")
			}
			items = append(items, map[string]any{"IamRoleArn": arn, "ApplyStatus": "in-sync"})
		}
		input["IamRoles"] = items
	}
	if multi, ok := input["MultiAZ"].(bool); ok {
		input["MultiAZ"] = "Disabled"
		if multi {
			input["MultiAZ"] = "Enabled"
		}
	}
	return nil
}

// redshiftSettings applies the documented ranges of settings a cluster holds.
func redshiftSettings(input map[string]any) error {
	if n, ok := input["AutomatedSnapshotRetentionPeriod"].(int64); ok && (n < 0 || n > 35) {
		return invalid("AutomatedSnapshotRetentionPeriod must be from 0 to 35.")
	}
	if n, ok := input["ManualSnapshotRetentionPeriod"].(int64); ok && n != -1 && (n < 1 || n > 3653) {
		return invalid("ManualSnapshotRetentionPeriod must be -1 or from 1 to 3653.")
	}
	if kind, ok := input["IpAddressType"].(string); ok && kind != "ipv4" && kind != "dualstack" {
		return invalid("IpAddressType must be ipv4 or dualstack.")
	}
	return nil
}

func redshiftCreateCluster(input map[string]any) error {
	if err := redshiftRefuse(input); err != nil {
		return err
	}
	name, _ := input["ClusterIdentifier"].(string)
	if !redshiftClusterPattern.MatchString(name) || strings.HasSuffix(name, "-") || strings.Contains(name, "--") {
		return invalid("ClusterIdentifier must be 1 to 63 lowercase letters, digits or hyphens, start with a letter and neither end with a hyphen nor contain two consecutive hyphens.")
	}
	user, _ := input["MasterUsername"].(string)
	if !redshiftUserPattern.MatchString(user) || user == "public" {
		return invalid("MasterUsername must be 1 to 128 lowercase letters, digits or _+.@- characters, start with a letter and not be public.")
	}
	if database, ok := input["DBName"].(string); ok && !redshiftDatabasePattern.MatchString(database) {
		return invalid("DBName must be 1 to 64 lowercase letters or digits.")
	}
	if err := redshiftNodes(input, true); err != nil {
		return err
	}
	if err := redshiftSettings(input); err != nil {
		return err
	}
	if err := redshiftReferences(input); err != nil {
		return err
	}
	return queryTags(input, "InvalidTagFault", "TagLimitExceededFault")
}

func redshiftModifyCluster(input map[string]any) error {
	if err := redshiftRefuse(input); err != nil {
		return err
	}
	lowerMember(input, "ClusterIdentifier")
	_, kind := input["ClusterType"]
	_, nodes := input["NumberOfNodes"]
	if _, node := input["NodeType"]; (kind || nodes) && !node {
		return invalid("NodeType is required together with a new ClusterType or NumberOfNodes.")
	}
	if err := redshiftNodes(input, false); err != nil {
		return err
	}
	if err := redshiftSettings(input); err != nil {
		return err
	}
	return redshiftReferences(input)
}

// redshiftDeleteCluster refuses the final snapshot a delete would otherwise
// take: no snapshot can exist, so the caller must skip it explicitly.
func redshiftDeleteCluster(input map[string]any) error {
	lowerMember(input, "ClusterIdentifier")
	for _, member := range []string{"FinalClusterSnapshotIdentifier", "FinalClusterSnapshotRetentionPeriod"} {
		if _, ok := input[member]; ok {
			return invalid("No snapshot can be taken because the simulator has no snapshots: omit %s and set SkipFinalClusterSnapshot to true.", member)
		}
	}
	if skip, _ := input["SkipFinalClusterSnapshot"].(bool); !skip {
		return invalid("SkipFinalClusterSnapshot must be true: the simulator cannot take a final snapshot.")
	}
	return nil
}
