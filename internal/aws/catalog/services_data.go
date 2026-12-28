package catalog

import (
	"maps"
	"net"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// Reviewed bounded specifications for database, file storage, backup,
// archive, streaming and messaging services. Each binds only official
// operations whose effect is configuration metadata: no database, cache,
// file system, vault, gateway, broker, stream or cluster runs, no data is
// stored, moved, backed up, restored or delivered, and no external system is
// contacted. Passwords and other secrets are refused, never stored.

var auroraDSQL = &Service{
	Model: "dsql", Title: "Amazon Aurora DSQL", IAMPrefix: "dsql", Issues: []int{123},
	Resources: []*Resource{
		{Kind: "cluster", Shape: "GetClusterOutput", Summary: "ClusterSummary", ID: "alnum:26",
			ARN:       "arn:{partition}:dsql:{region}:{account}:cluster/{id}",
			ARNMember: "arn", IDMember: "identifier", Limit: 20, Gone: dsqlGone},
	},
	// dsqlWorkflow serves every operation. The cluster operations keep no Handle
	// so that the generated console still lists, reads, edits and deletes them.
	Ops: []Op{
		{Name: "CreateCluster", Kind: Create, Resource: "cluster"},
		{Name: "GetCluster", Kind: Read, Resource: "cluster", Lookup: "identifier"},
		{Name: "ListClusters", Kind: List, Resource: "cluster"},
		{Name: "UpdateCluster", Kind: Update, Resource: "cluster", Lookup: "identifier",
			Fields: []string{"deletionProtectionEnabled", "kmsEncryptionKey", "multiRegionProperties"}, Accept: []string{"clientToken"}},
		{Name: "DeleteCluster", Kind: Delete, Resource: "cluster", Lookup: "identifier", Accept: []string{"clientToken"}},
		{Name: "PutClusterPolicy", Kind: Put, Resource: "cluster", Lookup: "identifier", Handle: (*request).dsqlWorkflow},
		{Name: "GetClusterPolicy", Kind: Read, Resource: "cluster", Lookup: "identifier", Handle: (*request).dsqlWorkflow},
		{Name: "DeleteClusterPolicy", Kind: Delete, Resource: "cluster", Lookup: "identifier", Handle: (*request).dsqlWorkflow},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Clusters are configuration records: no PostgreSQL-compatible database, SQL endpoint, connection, authentication token or VPC endpoint exists. The endpoint member is never returned, because no host would answer, and GetVpcEndpointServiceName stays unimplemented and answers HTTP 501 UnknownOperationException.",
		"The lifecycle follows the simulator clock and is evaluated when a request arrives: each asynchronous step (CREATING or UPDATING to ACTIVE, encryptionStatus UPDATING to ENABLED, DELETING to removal) takes a fixed 2 seconds, a simulator choice because AWS documents no duration. IDLE, INACTIVE, FAILED and DELETED are never produced. UpdateCluster and DeleteCluster are refused with ConflictException while the cluster is CREATING or UPDATING, an UpdateCluster that names no change is refused, at most 20 clusters exist per Region and a further CreateCluster is refused with ServiceQuotaExceededException, which carries only a message and none of the modeled quota members, and a cluster holds at most 50 tags although the official model allows 200.",
		"deletionProtectionEnabled defaults to true, and DeleteCluster on a protected cluster is refused with ValidationException reason deletionProtectionEnabled. Client tokens on CreateCluster, UpdateCluster, DeleteCluster, PutClusterPolicy and DeleteClusterPolicy replay the stored result for the same input for 24 hours and are refused with ConflictException for a different input. A client token is scoped to the Region and the operation, not to the calling principal: a principal that is allowed to call the operation and repeats another principal's token with the same input receives the stored result, including the cluster's identifier and ARN.",
		"kmsEncryptionKey accepts AWS_OWNED_KMS_KEY, or the key ID or key ARN of an enabled key of the same account and Region in the simulator's native KMS. A missing, disabled or pending-deletion key and an alias are refused. The key is checked only when it is assigned: disabling it later does not change encryptionStatus, and nothing is encrypted. Records created before this check keep the key ARN they stored. kms:* permissions on the key are not evaluated: a caller that is allowed dsql:CreateCluster or dsql:UpdateCluster can assign any enabled key of the same account and Region, and the refusal message distinguishes a missing key from a disabled or pending-deletion key.",
		"A multi-Region cluster is two peered clusters and a witness Region in three different simulator Regions of one account. A cluster created with a witness Region is PENDING_SETUP; when two such clusters with the same witness name each other through CreateCluster and UpdateCluster, both become CREATING and then ACTIVE. multiRegionProperties can change only in PENDING_SETUP. Deleting one ACTIVE peer leaves it PENDING_DELETE until the other is deleted, and then both are removed. No data is replicated and the witness Region holds nothing. dsql:PutMultiRegionProperties and dsql:PutWitnessRegion are evaluated on the cluster ARN, dsql:AddPeerCluster on the cluster ARN and each newly named peer ARN, and dsql:RemovePeerCluster on each removed peer ARN. The second dsql:PutWitnessRegion evaluation in the witness Region, the dsql:WitnessRegion condition key and dsql:GetCluster on UpdateCluster are not evaluated.",
		"A cluster has one resource-based policy, which is stored and returned but never evaluated for an access decision: only identity policies decide. It must be a 2012-10-17 policy whose statements have Effect, Principal, Action and Resource; service principals, NotPrincipal, NotResource, NotAction, policy variables and an Allow statement with a wildcard principal are refused. policyVersion starts at 1, a simulator choice, and increases by one with every PutClusterPolicy, also after DeleteClusterPolicy. A stale expectedPolicyVersion is refused with ConflictException. The lockout safety check refuses a policy whose Deny statements cover the caller for both dsql:PutClusterPolicy and dsql:DeleteClusterPolicy unless bypassPolicyLockoutSafetyCheck is true; a condition on such a statement is counted as met.",
	},
}

var timestreamWrite = &Service{
	Model: "timestream-write", Title: "Amazon Timestream for LiveAnalytics", IAMPrefix: "timestream", Issues: []int{131},
	Resources: []*Resource{
		{Kind: "database", Shape: "Database", ID: "name", ARN: "arn:{partition}:timestream:{region}:{account}:database/{name}",
			ARNMember: "Arn", NameMember: "DatabaseName", Unique: true, Limit: 50,
			Generate: map[string]any{"CreationTime": "$now", "LastUpdatedTime": "$now"}},
		{Kind: "table", Shape: "Table", Parent: "database", ParentMember: "DatabaseName", ID: "name",
			ARN:       "arn:{partition}:timestream:{region}:{account}:database/{parentName}/table/{name}",
			ARNMember: "Arn", NameMember: "TableName", Unique: true, Limit: 100,
			Generate: map[string]any{"DatabaseName": "$parentName", "TableStatus": "ACTIVE", "CreationTime": "$now", "LastUpdatedTime": "$now",
				"RetentionProperties": map[string]any{"MemoryStoreRetentionPeriodInHours": 6, "MagneticStoreRetentionPeriodInDays": 73000}}},
	},
	Ops: []Op{
		{Name: "WriteRecords", Kind: Native, Handle: (*request).writeTimeRecords},
		{Name: "DescribeEndpoints", Kind: Native, Handle: (*request).timeEndpoints},
		{Name: "CreateDatabase", Kind: Create, Resource: "database"},
		{Name: "DescribeDatabase", Kind: Read, Resource: "database", Lookup: "DatabaseName"},
		{Name: "ListDatabases", Kind: List, Resource: "database"},
		{Name: "UpdateDatabase", Kind: Update, Resource: "database", Lookup: "DatabaseName", Fields: []string{"KmsKeyId"}, Touch: []string{"LastUpdatedTime"}},
		{Name: "DeleteDatabase", Kind: Delete, Resource: "database", Lookup: "DatabaseName"},
		{Name: "CreateTable", Kind: Create, Resource: "table", Parent: "DatabaseName"},
		{Name: "DescribeTable", Kind: Read, Resource: "table", Parent: "DatabaseName", Lookup: "TableName"},
		{Name: "ListTables", Kind: List, Resource: "table", Parent: "DatabaseName", Check: timestreamListTables},
		{Name: "UpdateTable", Kind: Update, Resource: "table", Parent: "DatabaseName", Lookup: "TableName",
			Fields: []string{"RetentionProperties", "MagneticStoreWriteProperties", "Schema"}, Touch: []string{"LastUpdatedTime"}},
		{Name: "DeleteTable", Kind: Delete, Resource: "table", Parent: "DatabaseName", Lookup: "TableName"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceARN"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceARN"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceARN"},
	},
	Bounds: []string{
		"WriteRecords saves bounded single-measure records in the table memory window, returns indexed rejections and accepts higher versions. The separate native Query API reads the same records. DescribeEndpoints returns the current numeric loopback listener. No magnetic-store delivery, external KMS or InfluxDB engine is provided.",
		"Tables keep the documented default retention of 6 hours in the memory store and 73000 days in the magnetic store unless RetentionProperties is given; magnetic store rejected-data locations in S3 are stored but never written. KMS keys are stored without contacting KMS, and the Timestream managed key is not reported when KmsKeyId is omitted.",
		"Database TableCount is not reported. A database with tables cannot be deleted, and ListTables requires DatabaseName instead of listing every table of the Region.",
	},
}

func timestreamListTables(input map[string]any) error {
	if _, ok := input["DatabaseName"]; !ok {
		return Failure("ValidationException", "Specify DatabaseName: the simulator lists tables of one database at a time.")
	}
	return nil
}

var memoryDB = &Service{
	Model: "memorydb", Title: "Amazon MemoryDB", IAMPrefix: "memorydb", Issues: []int{127}, Ports: memDBPorts,
	Resources: []*Resource{
		{Kind: "parameterGroup", Shape: "ParameterGroup", ID: "name", ARN: "arn:{partition}:memorydb:{region}:{account}:parametergroup/{name}",
			ARNMember: "ARN", NameMember: "Name", Unique: true, Limit: 150, TagOnCreate: "TagResource", Aliases: map[string]string{"ParameterGroupName": "Name"}},
		{Kind: "subnetGroup", Shape: "SubnetGroup", ID: "name", ARN: "arn:{partition}:memorydb:{region}:{account}:subnetgroup/{name}",
			ARNMember: "ARN", NameMember: "Name", Unique: true, Limit: 150, TagOnCreate: "TagResource", Aliases: map[string]string{"SubnetGroupName": "Name"}},
		{Kind: "user", Shape: "User", ID: "name", ARN: "arn:{partition}:memorydb:{region}:{account}:user/{name}",
			ARNMember: "ARN", NameMember: "Name", Unique: true, Limit: 100, TagOnCreate: "TagResource", Aliases: map[string]string{"UserName": "Name"},
			Generate: map[string]any{"Status": "active", "ACLNames": []any{}}},
	},
	Ops: []Op{
		{Name: "CreateParameterGroup", Kind: Create, Resource: "parameterGroup", Check: memDBTagRule},
		{Name: "DescribeParameterGroups", Kind: List, Resource: "parameterGroup", Filters: map[string]string{"ParameterGroupName": "Name"}},
		{Name: "DeleteParameterGroup", Kind: Delete, Resource: "parameterGroup", Lookup: "ParameterGroupName",
			CheckInUse: memDBGroupInUse("ParameterGroupName", "InvalidParameterGroupStateFault")},
		{Name: "CreateSubnetGroup", Kind: Create, Resource: "subnetGroup", Check: memoryDBSubnets},
		{Name: "DescribeSubnetGroups", Kind: List, Resource: "subnetGroup", Filters: map[string]string{"SubnetGroupName": "Name"}},
		{Name: "UpdateSubnetGroup", Kind: Update, Resource: "subnetGroup", Lookup: "SubnetGroupName", Fields: []string{"Description", "Subnets"}, Check: memoryDBSubnets},
		{Name: "DeleteSubnetGroup", Kind: Delete, Resource: "subnetGroup", Lookup: "SubnetGroupName",
			CheckInUse: memDBGroupInUse("SubnetGroupName", "SubnetGroupInUseFault")},
		{Name: "CreateUser", Kind: Create, Resource: "user", Check: memoryDBCreateUser},
		{Name: "DescribeUsers", Kind: List, Resource: "user", Handle: memDBDescribeUsers, Described: true},
		{Name: "UpdateUser", Kind: Update, Resource: "user", Lookup: "UserName", Fields: []string{"AccessString", "Authentication"}, Check: memDBUpdateUser},
		{Name: "DeleteUser", Kind: Delete, Resource: "user", Lookup: "UserName", Handle: memDBDeleteUser, Described: true},
		{Name: "CreateACL", Kind: Native, Action: "CreateAcl", Handle: memDBCreateACL},
		{Name: "DescribeACLs", Kind: Native, Action: "DescribeAcls", Handle: memDBDescribeACLs},
		{Name: "UpdateACL", Kind: Native, Action: "UpdateAcl", Handle: memDBUpdateACL},
		{Name: "DeleteACL", Kind: Native, Action: "DeleteAcl", Handle: memDBDeleteACL},
		{Name: "CreateCluster", Kind: Native, Handle: memDBCreateCluster},
		{Name: "DescribeClusters", Kind: Native, Handle: memDBDescribeClusters},
		{Name: "UpdateCluster", Kind: Native, Handle: memDBUpdateCluster},
		{Name: "DeleteCluster", Kind: Native, Handle: memDBDeleteCluster},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn", Check: memDBBuiltinTags},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn", Check: memDBBuiltinTags},
		{Name: "ListTags", Kind: ListTags, Lookup: "ResourceArn", Handle: memDBListTags},
	},
	Bounds: []string{
		"A cluster serves a bounded set of Redis commands in cluster mode on a TCP port of 127.0.0.1 (docs/aws-memorydb.md), in a standalone simulator with authentication only, and reports ClusterEndpoint while the port is open. No Redis OSS or Valkey engine runs and one node holds every slot. Clients of an open-access cluster sign in with a simulator credential, and the users of any other ACL with an IAM authentication token; both need memorydb:Connect on the cluster and the user, and the access string of the user decides commands and keys. Shards, EnginePatchVersion and AvailabilityMode are never reported and ShowShardDetails true, Port, SnapshotName, SnapshotArns, SnapshotWindow, a SnapshotRetentionLimit other than 0, SnsTopicArn, SnsTopicStatus, KmsKeyId, MultiRegionClusterName and FinalSnapshotName are refused with InvalidParameterValueException. Snapshots, multi-Region clusters, reserved nodes, service updates, events, engine version and node type listings, parameter values (DescribeParameters, UpdateParameterGroup, ResetParameterGroup) and FailoverShard return UnknownOperationException with HTTP 501.",
		"A cluster is creating for 2 seconds after CreateCluster and updating for 2 seconds after an UpdateCluster that changes it (a simulator choice), then available, evaluated against the engine clock; UpdateCluster outside available answers InvalidClusterStateFault, an UpdateCluster that changes nothing answers available and never NoOperationFault, DeleteCluster is accepted in any state and never answers InvalidClusterStateFault (both simulator choices, though the model lists those errors), removes the cluster at once and answers with its last description and status deleting. ClusterName is stored in lowercase. Names of clusters, ACLs and users are 1 to 40 letters, digits or hyphens that begin with a letter and neither contain two consecutive hyphens nor end with a hyphen. NodeType is one of the documented node types; DataTiering must be true for r6gd node types and is refused for others, and UpdateCluster cannot move a cluster between r6gd and other types. Engine is redis (EngineVersion 6.2, 7.0 or 7.1) or valkey (7.2); 7.3 is refused because it is documented for Multi-Region clusters. An omitted EngineVersion takes the getting-started default (6.2 for redis, 7.2 for valkey), an omitted Engine is inferred from EngineVersion, and with neither the simulator chooses valkey 7.2 (the API reference states no default). Upgrades go to a newer version or from redis to valkey; downgrades and valkey to redis are refused.",
		"NumShards and NumReplicasPerShard default to 1; replicas are 0 to 5 and a cluster has at most 90 nodes (NodeQuotaForClusterExceededFault) and a Region at most 300 nodes across its clusters (NodeQuotaForCustomerExceededFault), counted in the write transaction; shard and replica changes apply immediately without resharding, and a ReplicaConfiguration or ShardConfiguration without its optional count changes nothing. TLSEnabled is assumed true when omitted (the API reference states no default); a cluster without TLS must use the open-access ACL (InvalidParameterCombinationException). NetworkType defaults to ipv4 and IpDiscovery must match it (either for dual_stack). MaintenanceWindow uses ddd:hh24:mi-ddd:hh24:mi and spans at least 60 minutes. SecurityGroupIds are stored unchecked and reported without a membership status. A named ACL must exist and be active (ACLNotFoundFault, InvalidACLStateFault), a named subnet group and parameter group must exist (SubnetGroupNotFoundFault, ParameterGroupNotFoundFault), and a parameter group of redis 6.2 or valkey 7.2 clusters must have the documented family memorydb_redis6 or memorydb_valkey7 (other versions are not checked); without ParameterGroupName or SubnetGroupName none is reported, because the default groups and the default VPC are not modeled.",
		"The account's default user (access string on ~* &* +@all, authentication no-password) and the immutable open-access ACL that holds it are served from code in every Region and never stored: they cannot be created, modified, deleted or tagged (InvalidParameterValueException) and ListTags returns no tags for them. Other ACLs are creating for 2 seconds after CreateACL and modifying for 2 seconds after an UpdateACL that changes members, then active; UpdateACL outside active answers InvalidACLStateFault. ACLs may be empty; the default user cannot join another ACL; unknown users answer UserNotFoundFault, a repeated or existing member DuplicateUserNameFault, a user both added and removed InvalidParameterCombinationException and removing a non-member InvalidParameterValueException. DeleteACL refuses an ACL that a cluster uses (InvalidACLStateFault), removes it from its users at once and answers status deleting; DeleteUser removes the user from every ACL and answers status deleting. At most 100 ACLs exist per Region (a simulator choice; ACLQuotaExceededFault).",
		"Users must use iam authentication; password authentication is refused so no password is stored. Users report active and no MinimumEngineVersion. Access strings and subnet IDs are stored without validation (a user whose access string has a rule that the simulator does not evaluate cannot sign in); subnet groups hold at most 20 subnets (SubnetQuotaExceededFault) and report no VPC or Availability Zone, and at most 150 subnet groups and 150 parameter groups exist per Region (the documented quotas). DeleteSubnetGroup and DeleteParameterGroup refuse a group that a cluster names (SubnetGroupInUseFault, InvalidParameterGroupStateFault). Parameter group families are stored without validation. DescribeSubnetGroups and DescribeParameterGroups return an empty list for an unknown name; DescribeClusters, DescribeACLs and DescribeUsers answer ClusterNotFoundFault, ACLNotFoundFault or UserNotFoundFault. Describe pages hold at most 100 items (the catalog's page size; the API states none) with a NextToken bound to the operation and Region, and the Filters member of DescribeUsers is refused.",
		"IAM: CreateCluster is authorized on the ACL and on the named subnet group and parameter group, UpdateCluster on the cluster and a named ACL or parameter group, CreateACL (memorydb:CreateAcl) on each named user or on * without users, UpdateACL (memorydb:UpdateAcl) on the ACL and each named user, and the Describe operations on the named resource or a wildcard ARN of its type; a create with tags also needs memorydb:TagResource on the new resource. At most 50 tags exist per resource (TagQuotaPerResourceExceeded). Writes that store tags refuse a key with the reserved aws: prefix and, as a simulator choice, a control character in a key or a value (InvalidParameterValueException, or ValidationException for CreateSubnetGroup, which models no such exception). TagResource and UntagResource return no TagList, and removing a missing tag key succeeds.",
	},
}

// memoryDBSubnets stores the requested subnet IDs as the official Subnets list.
func memoryDBSubnets(input map[string]any) error {
	if err := memDBTagRule(input); err != nil {
		return err
	}
	ids, ok := input["SubnetIds"].([]any)
	if !ok {
		return nil
	}
	if len(ids) > memDBMaxSubnets {
		return Failure("SubnetQuotaExceededFault", "A subnet group holds at most 20 subnets.")
	}
	subnets := make([]any, 0, len(ids))
	for _, id := range ids {
		subnets = append(subnets, map[string]any{"Identifier": id})
	}
	delete(input, "SubnetIds")
	input["Subnets"] = subnets
	return nil
}

func memoryDBCreateUser(input map[string]any) error {
	if input["UserName"] == memDBDefaultUser {
		return Failure("InvalidParameterValueException", "The default user is built in and cannot be created.")
	}
	if name, _ := input["UserName"].(string); len(name) > memDBNameMax || !memDBName.MatchString(name) {
		return Failure("InvalidParameterValueException", "UserName must be 1 to 40 letters, digits or hyphens, begin with a letter, and neither contain two consecutive hyphens nor end with a hyphen.")
	}
	if err := memDBTagRule(input); err != nil {
		return err
	}
	return memoryDBAuthentication(input)
}

// memoryDBAuthentication accepts only IAM authentication, so that no
// password is ever stored, and records it as the official Authentication.
func memoryDBAuthentication(input map[string]any) error {
	mode, ok := input["AuthenticationMode"].(map[string]any)
	if !ok {
		return nil
	}
	if mode["Type"] != "iam" || mode["Passwords"] != nil {
		return Failure("InvalidParameterValueException", "Only iam authentication is supported: the simulator never stores passwords.")
	}
	delete(input, "AuthenticationMode")
	input["Authentication"] = map[string]any{"Type": "iam"}
	return nil
}

var fsx = &Service{
	Model: "fsx", Title: "Amazon FSx", IAMPrefix: "fsx", Issues: []int{278, 293}, Preflight: fsxPreflight, Ports: fsxPorts,
	Resources: []*Resource{
		{Kind: "fileSystem", Shape: "FileSystem", ID: "hex:17:fs-", ARN: "arn:{partition}:fsx:{region}:{account}:file-system/{id}",
			ARNMember: "ResourceARN", IDMember: "FileSystemId", Limit: 20, Cascade: true,
			Generate: map[string]any{"OwnerId": "$account", "CreationTime": "$now", "Lifecycle": "CREATING", "StorageType": "SSD"}},
		{Kind: "volume", Shape: "Volume", ID: "hex:17:fsvol-", ARN: "arn:{partition}:fsx:{region}:{account}:volume/{parent}/{id}",
			ARNMember: "ResourceARN", NameMember: "Name", IDMember: "VolumeId", IdentityOnly: true, Parent: "fileSystem", ParentMember: "FileSystemId", Limit: 100, TagOnCreate: "TagResource",
			Generate: map[string]any{"FileSystemId": "$parentId", "CreationTime": "$now", "Lifecycle": "PENDING"}},
		{Kind: "snapshot", Shape: "Snapshot", ID: "hex:17:fsvolsnap-", ARN: "arn:{partition}:fsx:{region}:{account}:snapshot/{member:VolumeId}/{id}",
			ARNMember: "ResourceARN", NameMember: "Name", IDMember: "SnapshotId", IdentityOnly: true, Limit: 100, TagOnCreate: "TagResource",
			Generate: map[string]any{"CreationTime": "$now", "Lifecycle": "AVAILABLE"}},
		{Kind: "backup", Shape: "Backup", ID: "hex:17:backup-", ARN: "arn:{partition}:fsx:{region}:{account}:backup/{id}",
			ARNMember: "ResourceARN", IDMember: "BackupId", Limit: 100, TagOnCreate: "TagResource",
			Generate: map[string]any{"OwnerId": "$account", "CreationTime": "$now", "Type": "USER_INITIATED", "ResourceType": "FILE_SYSTEM", "Lifecycle": "AVAILABLE", "SizeInBytes": int64(0)}},
		{Kind: "fileCache", Shape: "FileCache", Summary: "FileCacheCreating", ID: "hex:17:fc-", ARN: "arn:{partition}:fsx:{region}:{account}:file-cache/{id}",
			ARNMember: "ResourceARN", IDMember: "FileCacheId", Limit: 20, Cascade: true,
			Beside:          []string{"CopyTagsToDataRepositoryAssociations"},
			Generate:        map[string]any{"OwnerId": "$account", "CreationTime": "$now", "Lifecycle": "CREATING", "CopyTagsToDataRepositoryAssociations": false},
			ProjectResponse: fsxMountAddress},
		{Kind: "association", Shape: "DataRepositoryAssociation", ID: "hex:17:dra-", ARN: "arn:{partition}:fsx:{region}:{account}:association/{parent}/{id}",
			ARNMember: "ResourceARN", IDMember: "AssociationId", Parent: "fileCache", ParentMember: "FileCacheId", Limit: 8,
			CreateAction: "CreateDataRepositoryAssociation", DeleteAction: "DeleteDataRepositoryAssociation", TagOnCreate: "TagResource",
			Generate: map[string]any{"FileCacheId": "$parentId", "CreationTime": "$now", "Lifecycle": "CREATING"}},
	},
	Ops: []Op{
		// The console offers the last create operation of a kind, the plain one.
		{Name: "CreateFileSystemFromBackup", Kind: Create, Resource: "fileSystem", Accept: []string{"BackupId"}, Check: fsxNetwork, Record: fsxRestore, AuthorizeEach: fsxRestoreTargets},
		{Name: "CreateFileSystem", Kind: Create, Resource: "fileSystem", Check: fsxFileSystem, Record: fsxNewFileSystem},
		{Name: "DescribeFileSystems", Kind: List, Resource: "fileSystem", Names: "FileSystemIds"},
		{Name: "DeleteFileSystem", Kind: Delete, Resource: "fileSystem", Lookup: "FileSystemId", Accept: []string{"ClientRequestToken", "LustreConfiguration", "OpenZFSConfiguration"}, Offer: []string{"OpenZFSConfiguration"},
			Check: fsxDeleteFileSystem, Guard: fsxFinalBackupAllowed, CheckInUse: fsxDeletingFileSystem, Record: fsxDeletedFileSystem, Set: map[string]any{"Lifecycle": "DELETING"}},
		{Name: "UpdateFileSystem", Kind: Update, Resource: "fileSystem", Lookup: "FileSystemId", Accept: []string{"ClientRequestToken"},
			Fields: []string{"StorageCapacity", "NetworkType", "OpenZFSConfiguration", "LustreConfiguration"}, Check: fsxUpdateFileSystem, Record: fsxChangeFileSystem},
		{Name: "CreateVolume", Kind: Create, Resource: "volume", Through: "OpenZFSConfiguration.ParentVolumeId", Check: fsxCreateVolume, Record: fsxNewVolume},
		{Name: "DescribeVolumes", Kind: List, Resource: "volume", EveryParent: true, Names: "VolumeIds",
			Accept: []string{"Filters"}, Check: fsxVolumeFilters.check, Keep: fsxVolumeFilters.keep, ListRequiresWildcard: true},
		{Name: "UpdateVolume", Kind: Update, Resource: "volume", Lookup: "VolumeId", Through: "VolumeId", Accept: []string{"ClientRequestToken"},
			Fields: []string{"Name", "OpenZFSConfiguration"}, Check: fsxUpdateVolume, Patch: fsxMergeVolume, Record: fsxPlaceVolume},
		{Name: "DeleteVolume", Kind: Delete, Resource: "volume", Lookup: "VolumeId", Through: "VolumeId", Accept: []string{"ClientRequestToken", "OpenZFSConfiguration"}, Offer: []string{"OpenZFSConfiguration"},
			Record: fsxDeleteVolume, Set: map[string]any{"Lifecycle": "DELETING"}},
		{Name: "CreateSnapshot", Kind: Create, Resource: "snapshot", Record: fsxCreateSnapshot},
		{Name: "DescribeSnapshots", Kind: List, Resource: "snapshot", Names: "SnapshotIds",
			Accept: []string{"Filters", "IncludeShared"}, Check: fsxSnapshotFilters.check, Keep: fsxSnapshotFilters.keep, ListRequiresWildcard: true},
		{Name: "UpdateSnapshot", Kind: Update, Resource: "snapshot", Lookup: "SnapshotId", Accept: []string{"ClientRequestToken"}, Fields: []string{"Name"}, Record: fsxNameSnapshot},
		{Name: "DeleteSnapshot", Kind: Delete, Resource: "snapshot", Lookup: "SnapshotId", Accept: []string{"ClientRequestToken"}, Record: fsxDeleteSnapshot, Set: map[string]any{"Lifecycle": "DELETING"}},
		{Name: "RestoreVolumeFromSnapshot", Kind: Update, Resource: "volume", Lookup: "VolumeId", Through: "VolumeId", Accept: []string{"ClientRequestToken", "SnapshotId", "Options"},
			Record: fsxRollBack, Answer: fsxRolledBack},
		{Name: "CreateBackup", Kind: Create, Resource: "backup", Accept: []string{"FileSystemId"}, Check: fsxCreateBackup, Record: fsxBackUp, AuthorizeEach: fsxBackupTargets},
		{Name: "DescribeBackups", Kind: List, Resource: "backup", Names: "BackupIds",
			Accept: []string{"Filters"}, Check: fsxBackupFilters.check, Keep: fsxBackupKept, ListRequiresWildcard: true},
		{Name: "DeleteBackup", Kind: Delete, Resource: "backup", Lookup: "BackupId", Accept: []string{"ClientRequestToken"}, Set: map[string]any{"Lifecycle": "DELETED"}},
		{Name: "CreateFileCache", Kind: Create, Resource: "fileCache", Check: fsxFileCache, Children: &Children{
			Member: "DataRepositoryAssociations", Kind: "association", IDs: "DataRepositoryAssociationIds", CopyTags: "CopyTagsToDataRepositoryAssociations"}},
		{Name: "DescribeFileCaches", Kind: List, Resource: "fileCache", Names: "FileCacheIds"},
		{Name: "DeleteFileCache", Kind: Delete, Resource: "fileCache", Lookup: "FileCacheId", Accept: []string{"ClientRequestToken"}, Set: map[string]any{"Lifecycle": "DELETING"}},
		{Name: "DescribeDataRepositoryAssociations", Kind: List, Resource: "association", EveryParent: true, Names: "AssociationIds",
			Accept: []string{"Filters"}, Check: fsxAssociationFilters.check, Keep: fsxAssociationFilters.keep, ListRequiresWildcard: true},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceARN"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceARN"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceARN"},
	},
	Bounds: []string{
		"FSx for OpenZFS volumes hold files, which NFS version 3 clients on the same computer read and write. FSx for Lustre file systems and Amazon File Cache resources are configuration records that stay CREATING: no file server exists for them, and no data is read or written. The protocols Lustre, SMB, iSCSI and NVMe over TCP are not served. CreateFileSystem refuses WINDOWS, which joins a Microsoft Active Directory, and ONTAP, which holds its volumes in storage virtual machines: a local directory has no domain controller, the simulator never stores credentials to join one, and there are no storage virtual machines.",
		"Each OpenZFS file system has one port on 127.0.0.1, which /_simulator/v1/local-ports lists; NFS version 3 and MOUNT share it, and NFS version 4 is not served. NFS has no sign-in: the path of the root volume has a random part (/fsx-<32 hexadecimal digits>, where AWS uses /fsx), and everybody on the computer who knows it can connect until the file system is deleted. DescribeVolumes shows it. A file system is AVAILABLE, and its volumes with it, while the port is open. Without one - the server is not standalone, has no sign-in or has too many ports open, or an earlier release created the file system - the file system stays CREATING and its volumes PENDING. No DNSName is reported, because no name leads to the port.",
		"The simulator keeps at most 64 MiB of file data and 50,000 files and data blocks for all OpenZFS file systems together, with their snapshots and backups; a block that several of them share counts once, and each block as 4 KiB at least. A client gets NFS3ERR_NOSPC after that, and an API operation ServiceLimitExceeded, or BadRequest for RestoreVolumeFromSnapshot, whose model has no such error. A READ or WRITE carries at most 256 KiB, a name has 255 bytes, the path of a volume 1,024 (AWS allows 2,048 characters) and the target of a symbolic link 1,024, and an operation that takes longer than two seconds is undone and answers NFS3ERR_JUKEBOX. Storage quotas, reservations, and quotas of users and groups are stored; the smallest one, 1 GiB, is more than the simulator keeps, so none is ever reached. Compression and record size are stored and change nothing that a client sees. Hard links and special files answer NFS3ERR_NOTSUPP, file locks are not served, and access times change only when a client sets them.",
		"NfsExports work with Clients of *, an IP address or a CIDR range, compared with 127.0.0.1, the address of every client. The options are rw, ro, crossmnt, nocrossmnt, root_squash, no_root_squash, all_squash, no_all_squash, anonuid and anongid, and sync, async, no_subtree_check and insecure, which ask for what is always so. Every other option is refused.",
		"OpenZFS file systems are Single-AZ (SINGLE_AZ_1, SINGLE_AZ_2, SINGLE_AZ_HA_1, SINGLE_AZ_HA_2) with SSD storage; MULTI_AZ_1 and Intelligent-Tiering are refused. The root volume (fsx) is created with the file system, and CreateVolume adds volumes below it, at most 100 per file system and 32 levels deep. A quota is compared with the quota of the parent volume and with the reservation of its own. All reservations below a volume must fit in its quota, and all of a file system in StorageCapacity; a volume counts with its own reservation or, if that is more, with those below it, as in OpenZFS. Volumes of ONTAP file systems and administrative actions of volumes are not implemented.",
		"Snapshots of OpenZFS volumes are AVAILABLE at once, at most 100 per Region, and clients read their files in .zfs/snapshot of a volume that is exported with crossmnt. RestoreVolumeFromSnapshot and CreateVolume with an OriginSnapshot (CLONE or FULL_COPY) are complete when they answer and report no administrative action. A snapshot stays as long as a clone of it. CopySnapshotAndUpdateVolume and the CopyStrategy INCREMENTAL_COPY are not implemented, and snapshots are never shared with another account.",
		"UpdateFileSystem changes the weekly maintenance time and data compression setting on Lustre, and the backup time and retention on persistent Lustre. These settings schedule no work and compress no files. On OpenZFS, backup retention and times, the maintenance time and the two tag settings change at once. A new StorageCapacity, DiskIopsConfiguration, ThroughputCapacity or NetworkType is checked with the documented rules (storage grows by at least 10 percent and never shrinks, a file system with USER_PROVISIONED SSD IOPS names them again, throughput is a value of the deployment type) and recorded as an administrative action FILE_SYSTEM_UPDATE that stays PENDING: the simulator has no disks or network interfaces that could change, so the action is never processed and the file system keeps reporting its present values. While a storage or IOPS action waits, storage, IOPS and throughput cannot be updated again; a waiting throughput or network type cannot be asked for again (a simulator choice). A value equal to the present one is ignored, also while an update waits. The six hours between two storage changes are therefore never reached, and backup and maintenance times are not compared. A client token is replayed for 24 hours.",
		"CreateBackup, and DeleteFileSystem with a final backup, back up an OpenZFS or a persistent Lustre file system. The backup holds the settings of the file system and of its volumes and, for OpenZFS, the files of the volumes, and is AVAILABLE at once. SizeInBytes is the size of the data blocks of these files, 0 for Lustre. Snapshots are not in a backup, although AWS includes them. It outlives the file system. CreateFileSystemFromBackup creates a file system with the settings, the volumes and the files of the backup and a new path; the request can state other values, within the documented rules: storage of OpenZFS not smaller, and for Lustre the same deployment type, storage class, capacity, throughput and compression. Subnet, network type, KMS key and tags are not taken from the backup. A backup that an earlier version recorded as FAILED cannot be restored. A backup holds at most 64 KiB of settings. No automatic backup runs, whatever AutomaticBackupRetentionDays says, and CopyBackup and CreateVolumeFromBackup are not implemented.",
		"Deleting an OpenZFS file system takes a final backup unless OpenZFSConfiguration.SkipFinalBackup is true, a member that the delete dialog of the console offers; deleting a Lustre file system takes one only if LustreConfiguration.SkipFinalBackup is false, and a scratch file system has none. The backup is stored in the transaction of the deletion and named in the answer.",
		"A file cache reports a DNSName and a MountName, as AWS does while a cache is CREATING. They are metadata derived from the cache ID: the name is not in any DNS zone, nothing listens there, and a mount fails.",
		"CreateFileCache stores up to 8 data repository associations with the cache, all S3 or all NFS, and refuses overlapping paths, also among the exports of one association. An association is a record that stays CREATING: the bucket or NFS server is not looked up or contacted, no object or file is imported, loaded or exported, and no DNS server is asked. DescribeDataRepositoryAssociations filters by file-cache-id, file-system-id and data-repository-type. As in AWS, associations of a cache cannot be added, changed or deleted; they go with the cache. CreateDataRepositoryAssociation, UpdateDataRepositoryAssociation and DeleteDataRepositoryAssociation serve only FSx for Lustre file systems in AWS and are not implemented.",
		"Creating a cache with associations also needs fsx:CreateDataRepositoryAssociation on the ARN of each association, deleting it needs fsx:DeleteDataRepositoryAssociation there, and associations created with tags need fsx:TagResource. Tags of the cache itself do not need fsx:TagResource here, as they do in AWS.",
		"CreateVolume, CreateSnapshot, CreateBackup and CreateFileSystemFromBackup need fsx:TagResource for tags in the request; tags copied from the file system or a volume need no further permission. Tags in CreateFileSystem do not need fsx:TagResource here, as they do in AWS, and DescribeFileSystems is authorized on the file systems of the Region instead of *. DeleteFileSystem checks fsx:DeleteFileSystem on the file system, and for a final backup fsx:CreateBackup on the backup and the file system and fsx:TagResource for FinalBackupTags. DeleteVolume checks fsx:DeleteVolume on the named volume only. The root volume, the volumes below, snapshots and clones that go with it are deleted without a check of their own, even where a policy denies it. The files are not subject to IAM: an NFS client is not a principal of AWS.",
		"Data repository links of file systems (ImportPath, ExportPath, AutoImportPolicy, data repository associations) and data repository tasks, storage virtual machines and aliases are not implemented; their APIs return UnknownOperationException with HTTP 501. SecurityGroupIds are refused because no network interface is created.",
		"Exactly one subnet ID is accepted, StorageCapacity is required for file systems and Lustre deployments default to SCRATCH_1. UpdateFileCache is not implemented because it merges nested configuration. Client tokens on UpdateVolume and on deletions are accepted without replaying earlier responses.",
	},
}

// fsxNetwork accepts the single subnet a Lustre or Single-AZ OpenZFS file
// system or a cache uses and refuses security groups, which would apply to
// network interfaces the simulator does not create.
func fsxNetwork(input map[string]any) error {
	if subnets, _ := input["SubnetIds"].([]any); len(subnets) != 1 {
		return Failure("BadRequest", "Specify exactly one subnet ID.")
	}
	if _, ok := input["SecurityGroupIds"]; ok {
		return Failure("BadRequest", "SecurityGroupIds are not supported: the simulator creates no network interface.")
	}
	return nil
}

// fsxFileSystem accepts OpenZFS file systems, and Lustre file systems without
// S3 data repository links: the types whose creation needs no directory or
// storage virtual machine.
func fsxFileSystem(input map[string]any) error {
	other := "OpenZFSConfiguration"
	switch input["FileSystemType"] {
	case "WINDOWS":
		return Failure("BadRequest", "WINDOWS file systems are not supported: they join a Microsoft Active Directory, a local directory has no domain controller, and the simulator never stores the credentials to join one.")
	case "ONTAP":
		return Failure("BadRequest", "ONTAP file systems are not supported: they hold their volumes in storage virtual machines, which the simulator does not provide.")
	case "OPENZFS":
		other = "LustreConfiguration"
	}
	if err := refuseMembers(input, "IncompatibleParameterError", "applies to another file system type.", "WindowsConfiguration", "OntapConfiguration", other); err != nil {
		return err
	}
	if input["FileSystemType"] == "OPENZFS" {
		return fsxOpenZFS(input)
	}
	if _, ok := input["StorageCapacity"]; !ok {
		return Failure("BadRequest", "StorageCapacity is required for a Lustre file system.")
	}
	lustre, ok := input["LustreConfiguration"].(map[string]any)
	if !ok {
		lustre = map[string]any{}
		input["LustreConfiguration"] = lustre
	}
	for _, member := range []string{"ImportPath", "ExportPath", "ImportedFileChunkSize", "AutoImportPolicy"} {
		if _, ok := lustre[member]; ok {
			return Failure("BadRequest", "LustreConfiguration."+member+" links an S3 data repository, which the simulator does not implement.")
		}
	}
	if _, ok := lustre["DeploymentType"]; !ok {
		lustre["DeploymentType"] = "SCRATCH_1"
	}
	return fsxNetwork(input)
}

var efs = &Service{
	Model: "efs", Title: "Amazon Elastic File System", IAMPrefix: "elasticfilesystem", Issues: []int{277},
	Resources: []*Resource{
		{Kind: "fileSystem", Shape: "FileSystemDescription", ID: "hex:17:fs-", ARN: "arn:{partition}:elasticfilesystem:{region}:{account}:file-system/{id}",
			ARNMember: "FileSystemArn", IDMember: "FileSystemId", Limit: efsMaxFileSystems, TagOnCreate: "TagResource"},
		{Kind: "accessPoint", Shape: "AccessPointDescription", ID: "hex:17:fsap-", ARN: "arn:{partition}:elasticfilesystem:{region}:{account}:access-point/{id}",
			ARNMember: "AccessPointArn", IDMember: "AccessPointId", Limit: efsMaxAccessPoints, TagOnCreate: "TagResource"},
		{Kind: "accountPreferences", Shape: "ResourceIdPreference", Singleton: true, ID: "name",
			ARN: "arn:{partition}:elasticfilesystem:{region}:{account}:account-preferences", NameMember: "ResourceIdType",
			Generate: map[string]any{"ResourceIdType": "LONG_ID", "Resources": []any{"FILE_SYSTEM", "MOUNT_TARGET"}}},
	},
	Ops: []Op{
		{Name: "CreateFileSystem", Kind: Native, Handle: efsCreateFileSystem},
		{Name: "DescribeFileSystems", Kind: Native, Handle: efsDescribeFileSystems},
		{Name: "UpdateFileSystem", Kind: Native, Handle: efsUpdateFileSystem},
		{Name: "UpdateFileSystemProtection", Kind: Native, Handle: efsUpdateFileSystemProtection},
		{Name: "PutFileSystemPolicy", Kind: Native, Handle: efsFileSystemPolicy},
		{Name: "DescribeFileSystemPolicy", Kind: Native, Handle: efsFileSystemPolicy},
		{Name: "DeleteFileSystemPolicy", Kind: Native, Handle: efsFileSystemPolicy},
		{Name: "DeleteFileSystem", Kind: Native, Handle: efsDeleteFileSystem},
		{Name: "CreateAccessPoint", Kind: Native, Handle: efsCreateAccessPoint},
		{Name: "DescribeAccessPoints", Kind: Native, Handle: efsDescribeAccessPoints},
		{Name: "DeleteAccessPoint", Kind: Native, Handle: efsDeleteAccessPoint},
		{Name: "CreateMountTarget", Kind: Native, Handle: efsCreateMountTarget},
		{Name: "DescribeMountTargets", Kind: Native, Handle: efsDescribeMountTargets},
		{Name: "DeleteMountTarget", Kind: Native, Handle: efsDeleteMountTarget},
		{Name: "DescribeMountTargetSecurityGroups", Kind: Native, Handle: efsDescribeMountTargetSecurityGroups},
		{Name: "ModifyMountTargetSecurityGroups", Kind: Native, Handle: efsModifyMountTargetSecurityGroups},
		{Name: "PutAccountPreferences", Kind: Put, Resource: "accountPreferences", Check: efsPreferences},
		{Name: "DescribeAccountPreferences", Kind: Read, Resource: "accountPreferences"},
		{Name: "TagResource", Kind: Native, Handle: efsTagResource},
		{Name: "UntagResource", Kind: Native, Handle: efsUntagResource},
		{Name: "ListTagsForResource", Kind: Native, Handle: efsListTagsForResource},
	},
	Bounds: []string{
		"File systems, access points and mount targets are stored locally and survive a restart; every lifecycle transition is immediate, so creating, updating and deleting states are never reported and a deleted resource is gone at once. No NFS server exists: nothing listens on a mount target address and no client, Lambda function or container can mount a file system. Files are reached only through the local path /_efs/{mount-target-id}/{access-point-id}/{path}. Replication, lifecycle configuration, backup policies and the deprecated CreateTags, DeleteTags and DescribeTags answer UnknownOperationException with HTTP 501.",
		"/_efs/{mount-target-id}/{access-point-id}/{path}, sent with X-Simulator-Service: elasticfilesystem, is a simulator control, not an AWS API: GET reads a file or lists a directory, PUT writes a whole file or makes a directory and DELETE deletes one; a path that ends with / names a directory. Every request is one mount through the access point: its root directory is made from CreationInfo when it is missing, its POSIX user replaces the uid and gid of the query, and mode bits are enforced. ClientMount, ClientWrite for a change and ClientRootAccess for a user or group ID of 0 (which otherwise becomes 65534) are decided by the caller's identity policy and the file system policy together. New files have mode 0644 and new directories 0755; there is no chmod, chown, rename, link, lock, append or partial read or write, the set-group-ID bit has no effect and security groups are not evaluated. One file holds at most 1 MiB and all file systems of the simulator together at most 16 MiB of metered size, local limits.",
		"SizeInBytes is the metered size of the stored files by the rule of the EFS user guide at the moment of the request: 2 KiB of metadata and the content rounded up to 4 KiB, at least 4 KiB, for every file. A directory counts 6 KiB whatever the number of its entries, a simplification; an empty file system therefore reports 6,144. PutFileSystemPolicy accepts statements whose principals are *, the account or one of its roles or users, whose resources match the file system, whose actions are ClientMount, ClientWrite, ClientRootAccess or Client* and whose conditions are Bool aws:SecureTransport, Bool elasticfilesystem:AccessedViaMountTarget or AccessedViaRegionalEndpoint and StringEquals elasticfilesystem:AccessPointArn; it refuses every other policy with InvalidPolicyException, because the simulator does not apply the policy to EFS API operations. BypassPolicyLockoutSafetyCheck therefore changes nothing: no accepted policy can lock out its author. An Allow for the account leaves the decision to the identity policies, as in IAM. aws:SecureTransport is true only for a request that reached the simulator over HTTPS.",
		"CreateFileSystem repeated with a CreationToken already used in the Region answers FileSystemAlreadyExists (HTTP 409) with the existing FileSystemId. Backup true and a One Zone file system without Backup false are refused, because no automatic backup is taken. One Zone AvailabilityZoneName must be one of the Region's simulator zones a, b and c (UnsupportedAvailabilityZone otherwise) and AvailabilityZoneId is never reported. maxIO is refused with elastic throughput and for One Zone. KMS keys are stored without contacting KMS. Provisioned throughput is limited to 3,414 MiBps in us-east-1, us-east-2, us-west-2 and eu-west-1 and to 1,024 MiBps elsewhere (ThroughputLimitExceeded). UpdateFileSystem answers TooManyRequests (HTTP 429) when a throughput mode change or a provisioned throughput decrease follows the previous one of an update within 24 hours on the engine clock; mode changes and decreases share that one clock (a simulator choice: the General Reference lists two separate quotas and the user guide describes a third rule), and creation does not start that wait. UpdateFileSystemProtection accepts ENABLED and DISABLED and refuses REPLICATING.",
		"DeleteFileSystem answers FileSystemInUse (HTTP 409) while the file system has mount targets or access points. A file system stored by the previous release keeps its ID, tags and settings; its CreationToken is reported only while the shared idempotency record of its creation still exists. Quotas from the Amazon EFS quotas page: 1,000 file systems per Region (FileSystemLimitExceeded), 10,000 access points per file system (AccessPointLimitExceeded), 50 tags per resource (BadRequest), 5 security groups per mount target (SecurityGroupLimitExceeded) and one mount target per Availability Zone; the 1,400 mount targets per VPC quota is not enforced.",
		"CreateAccessPoint stores PosixUser and RootDirectory as given and creates no directory until the first use of the local file path; a repeated ClientToken in the Region answers AccessPointAlreadyExists with the existing AccessPointId. DescribeAccessPoints takes AccessPointId or FileSystemId, not both, and lists every access point of the Region when given neither. Tagging operations accept the ID or the ARN of a file system or access point; an ARN of another Region or account answers FileSystemNotFound or AccessPointNotFound. Tag keys follow the official pattern, including its character class and the aws: prefix rule; UntagResource removes any stored key.",
		"CreateMountTarget places the mount target in a subnet of the native EC2 store, in the same transaction: an unknown subnet answers SubnetNotFound and a security group that does not exist in the subnet's VPC answers SecurityGroupNotFound (both HTTP 400). SecurityGroups is required because the native EC2 store has no default security group. Only IPv4 is supported. The address is the requested one or the lowest free one of the subnet's CIDR block, skipping the five addresses AWS reserves; only addresses of other EFS mount targets count as used (IpAddressInUse, NoFreeAddressesInSubnet). No network interface is created, so NetworkInterfaceId and AvailabilityZoneId are not reported, and the native EC2 store does not see the mount target when a subnet or security group is deleted. Mount targets of a file system must share one VPC and use distinct Availability Zones (MountTargetConflict).",
		"DescribeFileSystems answers FileSystemNotFound for an unknown FileSystemId and pages by Marker with at most 100 file systems. DescribeMountTargets takes exactly one of FileSystemId, MountTargetId and AccessPointId and pages 10 mount targets by default, up to 100 when MaxItems asks for more. DescribeAccessPoints and ListTagsForResource page 100 by default. List operations without an identifier authorize the wildcard resource; operations on a mount target authorize its file system's ARN. PutAccountPreferences accepts only LONG_ID because identifiers are always long.",
	},
}

func efsPreferences(input map[string]any) error {
	if input["ResourceIdType"] != "LONG_ID" {
		return Failure("BadRequest", "Only LONG_ID is supported: the simulator always issues long identifiers.")
	}
	return nil
}

var awsBackup = &Service{
	Model: "backup", Title: "AWS Backup", IAMPrefix: "backup", Issues: []int{274},
	AccountMembers: []string{"BackupVaultAccountId"},
	Resources: []*Resource{
		{Kind: "backupVault", Shape: "DescribeBackupVaultOutput", Summary: "BackupVaultListMember", ID: "name",
			ARN:       "arn:{partition}:backup:{region}:{account}:backup-vault:{name}",
			ARNMember: "BackupVaultArn", NameMember: "BackupVaultName", Unique: true, Limit: 300, TagOnCreate: "TagResource",
			Generate: map[string]any{"CreationDate": "$now", "VaultType": "BACKUP_VAULT", "VaultState": "AVAILABLE", "NumberOfRecoveryPoints": 0, "Locked": false}},
		{Kind: "framework", Shape: "DescribeFrameworkOutput", Summary: "Framework", ID: "uuid",
			ARN:       "arn:{partition}:backup:{region}:{account}:framework:{name}-{id}",
			ARNMember: "FrameworkArn", NameMember: "FrameworkName", Unique: true, Limit: 50, TagOnCreate: "TagResource",
			Generate: map[string]any{"CreationTime": "$now", "FrameworkStatus": "INACTIVE"}},
		{Kind: "reportPlan", Shape: "ReportPlan", ID: "uuid",
			ARN:       "arn:{partition}:backup:{region}:{account}:report-plan:{name}-{id}",
			ARNMember: "ReportPlanArn", NameMember: "ReportPlanName", Unique: true, Limit: 50, TagOnCreate: "TagResource",
			Generate: map[string]any{"CreationTime": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateBackupVault", Kind: Create, Resource: "backupVault"},
		{Name: "DescribeBackupVault", Kind: Read, Resource: "backupVault", Lookup: "BackupVaultName", Handle: (*request).describeBackupVault, Described: true},
		{Name: "ListBackupVaults", Kind: List, Resource: "backupVault", Handle: (*request).listBackupVaults, Described: true},
		{Name: "DeleteBackupVault", Kind: Delete, Resource: "backupVault", Lookup: "BackupVaultName", Handle: (*request).deleteBackupVault, Described: true},
		{Name: "CreateBackupPlan", Kind: Native, Handle: (*request).createBackupPlan},
		{Name: "GetBackupPlan", Kind: Native, Handle: (*request).getBackupPlan},
		{Name: "ListBackupPlans", Kind: Native, Handle: (*request).listBackupPlans},
		{Name: "ListBackupPlanVersions", Kind: Native, Handle: (*request).listBackupPlanVersions},
		{Name: "UpdateBackupPlan", Kind: Native, Handle: (*request).updateBackupPlan},
		{Name: "DeleteBackupPlan", Kind: Native, Handle: (*request).deleteBackupPlan},
		{Name: "CreateBackupSelection", Kind: Native, Handle: (*request).createBackupSelection},
		{Name: "GetBackupSelection", Kind: Native, Handle: (*request).getBackupSelection},
		{Name: "ListBackupSelections", Kind: Native, Handle: (*request).listBackupSelections},
		{Name: "DeleteBackupSelection", Kind: Native, Handle: (*request).deleteBackupSelection},
		{Name: "StartBackupJob", Kind: Native, Handle: (*request).startBackupJob},
		{Name: "DescribeBackupJob", Kind: Native, Handle: (*request).describeBackupJob},
		{Name: "ListBackupJobs", Kind: Native, Handle: (*request).listBackupJobs},
		{Name: "StartRestoreJob", Kind: Native, Handle: (*request).startRestoreJob},
		{Name: "DescribeRestoreJob", Kind: Native, Handle: (*request).describeRestoreJob},
		{Name: "ListRestoreJobs", Kind: Native, Handle: (*request).listRestoreJobs},
		{Name: "DescribeRecoveryPoint", Kind: Native, Handle: (*request).describeRecoveryPoint},
		{Name: "GetRecoveryPointRestoreMetadata", Kind: Native, Handle: (*request).getRecoveryPointRestoreMetadata},
		{Name: "ListRecoveryPointsByBackupVault", Kind: Native, Handle: (*request).listRecoveryPointsByBackupVault},
		{Name: "ListRecoveryPointsByResource", Kind: Native, Handle: (*request).listRecoveryPointsByResource},
		{Name: "UpdateRecoveryPointLifecycle", Kind: Native, Handle: (*request).updateRecoveryPointLifecycle},
		{Name: "DeleteRecoveryPoint", Kind: Native, Handle: (*request).deleteRecoveryPoint},
		{Name: "CreateFramework", Kind: Create, Resource: "framework"},
		{Name: "DescribeFramework", Kind: Read, Resource: "framework", Lookup: "FrameworkName"},
		{Name: "ListFrameworks", Kind: List, Resource: "framework"},
		{Name: "UpdateFramework", Kind: Update, Resource: "framework", Lookup: "FrameworkName", Fields: []string{"FrameworkDescription", "FrameworkControls"}, Accept: []string{"IdempotencyToken"}},
		{Name: "DeleteFramework", Kind: Delete, Resource: "framework", Lookup: "FrameworkName"},
		{Name: "CreateReportPlan", Kind: Create, Resource: "reportPlan", Check: backupReportPlan},
		{Name: "DescribeReportPlan", Kind: Read, Resource: "reportPlan", Lookup: "ReportPlanName"},
		{Name: "ListReportPlans", Kind: List, Resource: "reportPlan"},
		{Name: "UpdateReportPlan", Kind: Update, Resource: "reportPlan", Lookup: "ReportPlanName", Fields: []string{"ReportPlanDescription", "ReportDeliveryChannel", "ReportSetting"},
			Accept: []string{"IdempotencyToken"}, Check: backupReportPlan},
		{Name: "DeleteReportPlan", Kind: Delete, Resource: "reportPlan", Lookup: "ReportPlanName"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTags", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: backupBounds,
}

var backupReportTemplates = map[string]bool{"RESOURCE_COMPLIANCE_REPORT": true, "CONTROL_COMPLIANCE_REPORT": true, "BACKUP_JOB_REPORT": true,
	"COPY_JOB_REPORT": true, "RESTORE_JOB_REPORT": true, "SCAN_JOB_REPORT": true}

// backupReportPlan applies the documented report template and format values.
func backupReportPlan(input map[string]any) error {
	if setting, ok := input["ReportSetting"].(map[string]any); ok && !backupReportTemplates[dataText(setting["ReportTemplate"])] {
		return Failure("InvalidParameterValueException", "ReportSetting.ReportTemplate is not a documented report template.")
	}
	channel, ok := input["ReportDeliveryChannel"].(map[string]any)
	if !ok {
		return nil
	}
	formats, ok := channel["Formats"].([]any)
	if !ok {
		channel["Formats"] = []any{"CSV"}
		return nil
	}
	for _, format := range formats {
		if format != "CSV" && format != "JSON" {
			return Failure("InvalidParameterValueException", "ReportDeliveryChannel.Formats accepts CSV and JSON.")
		}
	}
	return nil
}

var storageGateway = &Service{
	Model: "storagegateway", Title: "AWS Storage Gateway", IAMPrefix: "storagegateway", Issues: []int{279},
	// Gateways, tapes, cached volumes and NFS file shares are rows of
	// aws_catalog_resources written only by the native handlers of
	// storagegateway.go; the generic tag operations reach them by ARN and the
	// console's Storage Gateway panel lists them.
	Ports: storageGatewayPorts,
	Resources: []*Resource{
		{Kind: "tapePool", Shape: "PoolInfo", ID: "hex:8:pool-", ARN: "arn:{partition}:storagegateway:{region}:{account}:tapepool/{id}",
			ARNMember: "PoolARN", NameMember: "PoolName", Limit: 50,
			Generate: map[string]any{"PoolStatus": "ACTIVE", "RetentionLockType": "NONE", "RetentionLockTimeInDays": 0}},
	},
	Ops: []Op{
		{Name: "CreateTapePool", Kind: Create, Resource: "tapePool", Check: storageGatewayRetention},
		{Name: "ListTapePools", Kind: List, Resource: "tapePool", Names: "PoolARNs"},
		{Name: "DeleteTapePool", Kind: Delete, Resource: "tapePool", Lookup: "PoolARN", CheckDelete: sgwPoolUnused},
		{Name: "AddTagsToResource", Kind: Tag, Lookup: "ResourceARN", Check: sgwCheck},
		{Name: "RemoveTagsFromResource", Kind: Untag, Lookup: "ResourceARN"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceARN"},
		{Name: "ActivateGateway", Kind: Native, Handle: sgwActivate, Check: sgwCheck},
		{Name: "DescribeGatewayInformation", Kind: Native, Handle: sgwDescribeGateway, Check: sgwCheck},
		{Name: "ListGateways", Kind: Native, Handle: sgwListGateways, Check: sgwCheck},
		{Name: "ShutdownGateway", Kind: Native, Handle: sgwSetState, Check: sgwCheck},
		{Name: "StartGateway", Kind: Native, Handle: sgwSetState, Check: sgwCheck},
		{Name: "DeleteGateway", Kind: Native, Handle: sgwDeleteGateway, Check: sgwCheck},
		{Name: "ListLocalDisks", Kind: Native, Handle: sgwListLocalDisks, Check: sgwCheck},
		{Name: "AddCache", Kind: Native, Handle: sgwAddCache, Check: sgwCheck},
		{Name: "CreateTapes", Kind: Native, Handle: sgwCreateTapes, Check: sgwCheck},
		{Name: "CreateTapeWithBarcode", Kind: Native, Handle: sgwCreateTapes, Check: sgwCheck},
		{Name: "DescribeTapes", Kind: Native, Handle: sgwDescribeTapes, Check: sgwCheck},
		{Name: "ListTapes", Kind: Native, Handle: sgwListTapes, Check: sgwCheck},
		{Name: "DeleteTape", Kind: Native, Handle: sgwDeleteTape, Check: sgwCheck},
		{Name: "CreateCachediSCSIVolume", Kind: Native, Handle: sgwCreateVolume, Check: sgwCheck},
		{Name: "DescribeCachediSCSIVolumes", Kind: Native, Handle: sgwDescribeVolumes, Check: sgwCheck},
		{Name: "ListVolumes", Kind: Native, Handle: sgwListVolumes, Check: sgwCheck},
		{Name: "DeleteVolume", Kind: Native, Handle: sgwDeleteVolume, Check: sgwCheck},
		{Name: "CreateNFSFileShare", Kind: Native, Handle: sgwCreateShare, Check: sgwCheck},
		{Name: "DescribeNFSFileShares", Kind: Native, Handle: sgwDescribeShares, Check: sgwCheck},
		{Name: "ListFileShares", Kind: Native, Handle: sgwListShares, Check: sgwCheck},
		{Name: "DeleteFileShare", Kind: Native, Handle: sgwDeleteShare, Check: sgwCheck},
	},
	Bounds: []string{
		"Gateways run on the simulator's local appliance, not a gateway VM. GET /_simulator/v1/storagegateway/activation?activationRegion=<Region> (an authenticated local identity, not an AWS API) answers like a gateway VM: a redirect whose activationKey query parameter is a single-use key for that Region. A key expires 30 minutes after it is issued if unused (the user guide's \"Getting an activation key\"); at most 100 unused keys exist per Region (the simulator's bound). ActivateGateway consumes the key and answers ActivationKeyNotFound for an unknown or used key, ActivationKeyExpired after 30 minutes and ActivationKeyInvalid for a key of another Region. GatewayRegion must be the Region of the request (RegionInvalid). GatewayType is STORED, CACHED (the default), VTL or FILE_S3; FILE_FSX_SMB is refused (NotSupported) because the API reference says FSx File Gateway is no longer available to new customers. GatewayTimezone is GMT or GMT followed by +/- hours 0 to 14 and minutes (the hour range is the simulator's check). TapeDriveType and MediumChangerType take the documented values and are stored but not reported. At most 20 gateways exist per Region (the simulator's bound).",
		"NFS file shares are the one storage protocol that is served: no iSCSI target or virtual tape library accepts a connection, nothing is cached or archived, and the appliance does not contact AWS. A gateway reports one network interface, 127.0.0.1, HostEnvironment OTHER, EndpointType STANDARD and GatewayOperationalState ACTIVE, and has two local disks of 150 GiB (the documented cache minimum), pci-0000:03:00.0-scsi-0:0:1:0 and pci-0000:03:00.0-scsi-0:0:2:0, status present; these are the simulator appliance's own layout. Software version, update and deprecation dates, CloudWatch log group, VPC endpoint and gateway capacity are not reported.",
		"ShutdownGateway and StartGateway set GatewayState to SHUTDOWN or RUNNING at once; ShutdownGateway refuses an S3 File Gateway (NotSupported), as the API reference states. While a gateway is shut down, every implemented operation that names it, other than StartGateway, DescribeGatewayInformation and ListGateways, answers GatewayNotConnected, DeleteGateway included, following the ShutdownGateway reference; the generic tag operations are not refused. StartGateway on a running gateway succeeds without change. DeleteGateway removes the gateway with its tapes, volumes and file shares at once (the reference does not say what happens to them); used barcodes stay used.",
		"AddCache allocates disks of a CACHED, VTL or FILE_S3 gateway as CACHE_STORAGE (STORED answers NotSupported); an unknown disk is DiskDoesNotExist and an allocated one DiskAlreadyAllocated. Cache is required, as the references state, before CreateTapes, CreateTapeWithBarcode and CreateCachediSCSIVolume (NoDisksAvailable); NFS file shares do not require it. Upload buffers, working storage and removing cache are not implemented.",
		"Tapes need a VTL gateway. TapeSizeInBytes must be gigabyte aligned (DiskSizeNotGigAligned) and 100 GiB to 15 TiB; a gateway holds at most 1,500 tapes and 1 PiB of tapes (MaximumTapeCartridgeCountExceeded); these are the documented quotas. A barcode is never reused in a Region, also after its tape or gateway is deleted; the simulator remembers at most 10,000 barcodes per Region. CreateTapes makes TapeBarcodePrefix followed by 8 uppercase hexadecimal digits (the simulator's format). PoolId is GLACIER, DEEP_ARCHIVE or the ID of a custom tape pool of the Region; DeleteTapePool refuses a pool that still holds a tape. KMSKey must be set exactly when KMSEncrypted is true and is not resolved. A tape is AVAILABLE at once with TapeUsedInBytes 0 (AWS reports CREATING first); it is never archived, retrieved, ejected or written, so no VTL device, progress or retention start date is reported and BypassGovernanceRetention has no effect. DeleteTape needs the tape's own gateway (TapeCartridgeNotFound).",
		"Cached volumes need a CACHED gateway; VolumeSizeInBytes is 1 byte to 32 TiB and a gateway holds at most 32 volumes (documented quotas; alignment is not checked). NetworkInterfaceId must be 127.0.0.1. TargetName is unique per gateway (TargetAlreadyExists) and the target ARN is the gateway ARN, /target/iqn.1997-05.com.amazon: and the name, as the reference shows; the target reports port 3260, LUN 0 and CHAP disabled but accepts no connection. SnapshotId and SourceVolumeARN are refused (NotSupported): no snapshot or recovery point exists. A volume is AVAILABLE and ATTACHED with VolumeType CACHED iSCSI and VolumeUsedInBytes 0. DescribeCachediSCSIVolumes requires volumes of one gateway (InvalidParameters) and omits ARNs that do not exist; DeleteVolume of a missing volume is VolumeNotFound.",
		"NFS file shares need a FILE_S3 gateway; iam:PassRole is checked on Role. LocationARN must be an S3 bucket ARN, optionally with a prefix ending in /; access points and aliases are refused (NotSupported), and the bucket is not looked up before a client uses the share. FileShareName is required with a prefix, takes a-z, A-Z, 0-9, -, . and _, and defaults to the bucket name (the simulator's choice); Path is /, the name, - and 32 random hexadecimal digits, which AWS does not have. Documented defaults are reported: FileMode 0666, DirectoryMode 0777, owner and group 65534 (nfsnobody), S3_STANDARD, private, GuessMIMETypeEnabled true, ReadOnly and RequesterPays false, and SseS3. ClientList entries must be IP addresses or CIDR blocks, CacheStaleTimeoutInSeconds 0 or 300 to 2,592,000, and KMSEncrypted, EncryptionType and KMSKey must agree. A gateway holds at most 50 file shares and a bucket backs at most one file share in a Region (documented quotas, per Region). A share is AVAILABLE at once and DeleteFileShare removes it at once, with or without ForceDelete, and keeps the objects. Update, refresh, cache reports, SMB shares and notifications are not implemented.",
		"An AVAILABLE NFS file share of a running gateway serves the objects of its bucket to NFS version 3 clients over TCP, with MOUNT on the same port of 127.0.0.1; NFS version 4.1, UDP, NLM locks and the port mapper are not served. NFS has no sign-in, so the exact Path is what admits a client: treat it like a password, and create the share again to withdraw it. Each operation needs the Role to trust storagegateway.amazonaws.com and to allow s3:ListBucket and s3:GetObject, s3:PutObject or s3:DeleteObject; ReadOnly, Squash and a ClientList without 127.0.0.1 apply. Links and device files are refused (NFS3ERR_NOTSUPP). Modes, owners and times are stored as object metadata under the names that DataSync documents. A file holds at most 8 MiB, and a directory of more than 200 objects or 16 MiB is not renamed as a whole (NFS3ERR_XDEV); a rename keeps the content type. Data is an S3 object after COMMIT, or at once for a stable write; what a connection did not commit is lost when it ends, and is never stored over an object that S3 replaced meanwhile (NFS3ERR_IO). There is no cache, so changes made in S3 are visible at once and CacheAttributes has no effect; ObjectACL, encryption settings, RequesterPays, NotificationPolicy, VPCEndpointDNSName, BucketRegion and AuditDestinationARN have none on objects either. Each change stores an object in the storage class of the share, and the infrequent access classes as STANDARD. A share of an earlier release has no random Path and opens no port.",
		"ClientToken of CreateTapes, CreateCachediSCSIVolume and CreateNFSFileShare returns the first result again for the same parameters and is refused (InvalidParameters) with other parameters; a token is remembered for 24 hours, and at most 10,000 tokens per Region (the simulator's bounds). ListGateways, ListVolumes, DescribeTapes, ListTapes and ListFileShares list in ARN order, 100 per page by default (documented for the first four; the simulator's choice for ListFileShares), with a Marker bound to the operation, Region and scope; a foreign marker is InvalidParameters. ListFileShares echoes Marker and returns NextMarker. DescribeTapes, ListTapes, DescribeCachediSCSIVolumes and DescribeNFSFileShares omit requested ARNs that do not exist (the simulator's choice).",
		"Every refusal is InvalidGatewayRequestException with HTTP 400 and, where named here, an error.errorCode from the model's ErrorCode list; which code AWS sends in each case is not documented, so the codes are the simulator's choice. Control characters are refused in every text member of the gateway, tape, volume and file share operations and of AddTagsToResource; there, tag keys may not start with aws: or repeat and at most 50 tags are accepted per request. RemoveTagsFromResource accepts any stored key, so tags written by earlier versions stay removable. Authorization follows the service authorization reference: ActivateGateway and the list operations check \"*\", gateway operations the gateway ARN, CreateTapes and CreateTapeWithBarcode the gateway and a custom tape pool, DeleteTape the gateway and the tape, CreateCachediSCSIVolume the gateway and the new volume, the describe and delete operations of volumes and shares each named ARN; AddTagsToResource is checked on each new resource when tags are sent, and iam:PassRole on Role for CreateNFSFileShare, as the reference's Operations AuthorizedActions list them (the resource each is checked against is the simulator's choice). A denial is AccessDeniedException with HTTP 403 and changes nothing; it is decided before anything is read. State is in aws_catalog_resources and four aws_storagegateway_* tables, survives restart and is isolated by Region; start-up stores no row.",
		"Tape pool IDs use lowercase hexadecimal, pool names are not required to be unique and ListTapePools fails when any requested pool ARN is missing. Unknown members, missing pools and simulator limits are reported as the modeled InvalidGatewayRequestException, and the tagging APIs do not echo ResourceARN. Every other operation of the pinned model, including SMB shares, stored volumes, snapshots, archives, upload buffers, bandwidth, maintenance, CHAP and Active Directory operations, returns UnknownOperationException with HTTP 501.",
	},
}

// sgwPoolUnused refuses to delete a custom tape pool that still holds a tape.
func sgwPoolUnused(db querier, pool row) error {
	tapes, err := listKind(db, sgwModel, "tape")
	if err != nil {
		return err
	}
	for _, tape := range tapes {
		if tape.Region == pool.Region && tape.Document["PoolId"] == pool.ID {
			return Failure("InvalidGatewayRequestException", "A custom tape pool can only be deleted when no tape is in the pool.")
		}
	}
	return nil
}

// storageGatewayRetention requires a lock period exactly when a lock is set.
func storageGatewayRetention(input map[string]any) error {
	days, _ := input["RetentionLockTimeInDays"].(int64)
	locked := input["RetentionLockType"] == "COMPLIANCE" || input["RetentionLockType"] == "GOVERNANCE"
	if locked != (days > 0) {
		return Failure("InvalidGatewayRequestException", "RetentionLockTimeInDays must be positive with, and only with, a COMPLIANCE or GOVERNANCE retention lock.")
	}
	return nil
}

var glacier = &Service{
	Model: "glacier", Title: "Amazon S3 Glacier", IAMPrefix: "glacier", Issues: []int{302},
	Resources: []*Resource{
		{Kind: "vault", Shape: "DescribeVaultOutput", ID: "name", ARN: "arn:{partition}:glacier:{region}:{account}:vaults/{name}",
			ARNMember: "VaultARN", NameMember: "VaultName", Unique: true, Limit: 100, Aliases: map[string]string{"vaultName": "VaultName"},
			Generate: map[string]any{"CreationDate": "$now", "NumberOfArchives": 0, "SizeInBytes": 0, "location": "$fmt:/{account}/vaults/{name}"}},
		{Kind: "dataRetrievalPolicy", Shape: "DataRetrievalPolicy", Singleton: true, ID: "name",
			ARN: "arn:{partition}:glacier:{region}:{account}:policies/data-retrieval", NameMember: "Rules"},
	},
	Ops: []Op{
		{Name: "CreateVault", Kind: Put, Resource: "vault", Lookup: "vaultName", Accept: []string{"accountId"}, Fixed: glacierCaller, Check: glacierVaultName},
		{Name: "DescribeVault", Kind: Read, Resource: "vault", Lookup: "vaultName", Accept: []string{"accountId"}, Fixed: glacierCaller, Check: glacierAccount},
		{Name: "ListVaults", Kind: List, Resource: "vault", Accept: []string{"accountId"}, Fixed: glacierCaller, Check: glacierListVaults},
		{Name: "DeleteVault", Kind: Delete, Resource: "vault", Lookup: "vaultName", Accept: []string{"accountId"}, Fixed: glacierCaller, Check: glacierAccount, CheckDelete: glacierVaultDeletable},
		{Name: "UploadArchive", Kind: Native, Handle: glacierUploadArchive, Check: glacierVaultName, BodyLimit: glacierArchiveBytes},
		{Name: "DeleteArchive", Kind: Native, Handle: glacierDeleteArchive, Check: glacierVaultName},
		{Name: "InitiateJob", Kind: Native, Handle: glacierInitiateJob, Check: glacierVaultName},
		{Name: "DescribeJob", Kind: Native, Handle: glacierDescribeJob, Check: glacierVaultName},
		{Name: "ListJobs", Kind: Native, Handle: glacierListJobs, Check: glacierVaultName},
		{Name: "GetJobOutput", Kind: Native, Handle: glacierGetJobOutput, Check: glacierVaultName},
		{Name: "GetDataRetrievalPolicy", Kind: Read, Resource: "dataRetrievalPolicy", Accept: []string{"accountId"}, Fixed: glacierCaller, Check: glacierAccount},
		{Name: "SetDataRetrievalPolicy", Kind: Put, Resource: "dataRetrievalPolicy", From: "Policy", Accept: []string{"accountId"}, Fixed: glacierCaller, Check: glacierRetrievalPolicy},
	},
	Bounds: []string{
		"UploadArchive stores the request body in the vault and returns a new 138-character archive ID each time. x-amz-sha256-tree-hash is required and must equal the SHA-256 tree hash of the body; x-amz-content-sha256 is compared with the body when it is sent, and a request without it is accepted because the simulator does not verify request signatures. An archive description has at most 1,024 printable ASCII characters. Simulator limits, not AWS quotas: an archive holds 1 byte to 4 MiB, a vault 100 archives and 50 jobs, and a Region 32 MiB of archives and held job output together. A request beyond a limit is refused with InvalidParameterValueException. DeleteArchive succeeds for any archive ID that is not in the vault. A literal UNSIGNED-PAYLOAD value of x-amz-content-sha256 is refused with InvalidParameterValueException. An UploadArchive body of up to 4 MiB is read into memory before the request is authorized, and concurrent uploads are not capped, so memory use grows with the number of in-flight uploads.",
		"InitiateJob starts an archive-retrieval or an inventory-retrieval job. No job runs in the background: a job is InProgress until the simulator clock passes a simulator delay (Expedited 2 seconds, Standard 5, Bulk 10, inventory 5; not AWS timings), then Succeeded, and 24 hours later the job and its output are gone. No local job fails. An archive retrieval copies the requested bytes when it is initiated, so deleting the archive afterwards changes neither a job in progress nor a completed one, and a job for an archive that is not in the vault is refused with ResourceNotFoundException. RetrievalByteRange must be megabyte aligned. Select jobs, CSV inventories, InventoryRetrievalParameters, SNSTopic, OutputLocation and members that belong to the other job type are refused. GetJobOutput is refused with InvalidParameterValueException until the job has succeeded; Range accepts only bytes=start-end inside the output, and x-amz-sha256-tree-hash is returned only for tree-hash aligned ranges. ListJobs returns jobs in creation order with limit 1 to 50, and a marker continues only the same vault and filters.",
		"The vault inventory is taken when an inventory-retrieval job is initiated, not daily: after an upload or delete, or the first time, DescribeVault and ListVaults then report its date, NumberOfArchives and SizeInBytes, where SizeInBytes is the sum of archive sizes without per-archive overhead. Without a write since the last inventory its date is kept. DeleteVault is refused with InvalidParameterValueException while the vault holds an archive or was written since its last inventory; deleting a vault removes its jobs.",
		"A BytesPerHour data retrieval policy is enforced for Standard archive retrievals: InitiateJob is refused with PolicyEnforcedException when the bytes of Standard retrievals initiated in the last hour of the simulator clock by jobs that still exist, plus the new job, exceed it. FreeTier and None limit nothing because the simulator has no free tier allowance. Before SetDataRetrievalPolicy, GetDataRetrievalPolicy returns a policy without rules instead of the account default.",
		"accountId must be - or the simulator account. CreateVault is idempotent for an existing vault. ListVaults returns vaults in creation order rather than ASCII order, up to 100 per page, and its limit member is refused. Multipart upload, vault tags, access policies, notifications, Vault Lock and provisioned capacity return UnknownOperationException with HTTP 501. Vault archives are separate from Amazon S3 objects: an S3 storage class never creates a vault archive, and a vault archive never appears in a bucket.",
	},
}

// glacierCaller is the documented accountId "-", which names the caller's
// own account; first-party clients send it with every Glacier request.
var glacierCaller = map[string]any{"accountId": "-"}

var glacierVaultPattern = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,255}$`)

// glacierAccount accepts the account the request names: "-" for the
// caller's own account, or the simulator account ID.
func glacierAccount(input map[string]any) error {
	if account := input["accountId"]; account != "-" && account != "000000000000" {
		return Failure("InvalidParameterValueException", "accountId must be - or the simulator account 000000000000.")
	}
	return nil
}

func glacierVaultName(input map[string]any) error {
	if !glacierVaultPattern.MatchString(dataText(input["vaultName"])) {
		return Failure("InvalidParameterValueException", "Vault names use 1 to 255 letters, digits, underscores, hyphens and periods.")
	}
	return glacierAccount(input)
}

func glacierListVaults(input map[string]any) error {
	if _, ok := input["limit"]; ok {
		return Failure("InvalidParameterValueException", "The limit member is not supported by the simulator.")
	}
	return glacierAccount(input)
}

// glacierRetrievalPolicy applies the documented single-rule policy shapes.
func glacierRetrievalPolicy(input map[string]any) error {
	policy, ok := input["Policy"].(map[string]any)
	if !ok {
		return Failure("MissingParameterValueException", "Policy is required.")
	}
	rules, _ := policy["Rules"].([]any)
	if len(rules) != 1 {
		return Failure("InvalidParameterValueException", "A data retrieval policy has exactly one rule.")
	}
	rule, _ := rules[0].(map[string]any)
	_, bytes := rule["BytesPerHour"]
	switch rule["Strategy"] {
	case "BytesPerHour":
		if limit, _ := rule["BytesPerHour"].(int64); limit < 1 {
			return Failure("InvalidParameterValueException", "The BytesPerHour strategy requires a BytesPerHour of at least 1.")
		}
	case "FreeTier", "None":
		if bytes {
			return Failure("InvalidParameterValueException", "BytesPerHour applies only to the BytesPerHour strategy.")
		}
	default:
		return Failure("InvalidParameterValueException", "Strategy must be BytesPerHour, FreeTier or None.")
	}
	return glacierAccount(input)
}

var amazonMQ = &Service{
	Model: "mq", Title: "Amazon MQ", IAMPrefix: "mq", Issues: []int{80},
	Resources: []*Resource{
		{Kind: "configuration", Shape: "DescribeConfigurationResponse", Summary: "Configuration", ID: "hex:32:c-",
			ARN:       "arn:{partition}:mq:{region}:{account}:configuration:{id}",
			ARNMember: "Arn", NameMember: "Name", IDMember: "Id", Limit: 100,
			Generate: map[string]any{"Created": "$now", "AuthenticationStrategy": "SIMPLE", "ConfigurationId": "$id",
				"LatestRevision": map[string]any{"Created": "$now", "Revision": 1}}},
		{Kind: "broker", Shape: "DescribeBrokerResponse", Summary: "BrokerSummary", ID: "uuid",
			ARN:       "arn:{partition}:mq:{region}:{account}:broker:{name}:{id}",
			ARNMember: "BrokerArn", NameMember: "BrokerName", IDMember: "BrokerId", Limit: 50, Gone: mqGone},
	},
	Ops: []Op{
		{Name: "CreateConfiguration", Kind: Create, Resource: "configuration", Handle: mqCreateConfiguration, Described: true},
		{Name: "DescribeConfiguration", Kind: Read, Resource: "configuration", Lookup: "ConfigurationId", Handle: mqDescribeConfiguration, Described: true},
		{Name: "ListConfigurations", Kind: List, Resource: "configuration", Handle: mqListConfigurations, Described: true},
		{Name: "UpdateConfiguration", Kind: Native, Handle: mqUpdateConfiguration},
		{Name: "DescribeConfigurationRevision", Kind: Native, Handle: mqDescribeConfigurationRevision},
		{Name: "ListConfigurationRevisions", Kind: Native, Handle: mqListConfigurationRevisions},
		{Name: "DeleteConfiguration", Kind: Native, Handle: mqDeleteConfiguration},
		{Name: "CreateBroker", Kind: Native, Handle: mqCreateBroker},
		{Name: "DescribeBroker", Kind: Native, Handle: mqDescribeBroker},
		{Name: "ListBrokers", Kind: Native, Handle: mqListBrokers},
		{Name: "UpdateBroker", Kind: Native, Handle: mqUpdateBroker},
		{Name: "RebootBroker", Kind: Native, Handle: mqRebootBroker},
		{Name: "DeleteBroker", Kind: Native, Handle: mqDeleteBroker},
		{Name: "CreateUser", Kind: Native, Handle: mqCreateUser},
		{Name: "DescribeUser", Kind: Native, Handle: mqDescribeUser},
		{Name: "ListUsers", Kind: Native, Handle: mqListUsers},
		{Name: "UpdateUser", Kind: Native, Handle: mqUpdateUser},
		{Name: "DeleteUser", Kind: Native, Handle: mqDeleteUser},
		{Name: "CreateTags", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "DeleteTags", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTags", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Configurations, brokers and ActiveMQ users are stored locally. The simulator serves no broker endpoint, web console URL or message transport: brokers carry no BrokerInstances, users cannot authenticate, and no message is accepted, stored or delivered. Message delivery needs its own protocol and is not implemented.",
		"A broker is CREATION_IN_PROGRESS, REBOOT_IN_PROGRESS or DELETION_IN_PROGRESS for 3 seconds (a simulator choice) and then RUNNING or gone, evaluated on each read against the engine clock. Updates, reboots, deletion and user changes require RUNNING: UpdateBroker, CreateUser and UpdateUser answer ConflictException, while RebootBroker, DeleteBroker and DeleteUser, which model none, answer BadRequestException. CREATION_FAILED, CRITICAL_ACTION_REQUIRED and REPLICA are never reported.",
		"UpdateBroker records EngineVersion, HostInstanceType, SecurityGroups and Configuration as pending values that RebootBroker applies when it is accepted; AutoMinorVersionUpgrade and MaintenanceWindowStartTime apply at once. Broker engine versions use numeric major.minor or major.minor.patch. Downgrades are refused. Both the running and pending versions must allow disabling automatic minor upgrades. Engine versions, instance types, subnets, security groups and KMS keys are not checked against a catalog or another service.",
		"Revision 1 of a configuration holds no document: DescribeConfigurationRevision refuses it and UpdateConfiguration writes revision 2 onward. Data is checked for syntax only (well-formed ActiveMQ XML under the activemq core namespace, or Cuttlefish key = value lines) and is neither sanitized nor applied to a broker.",
		"Passwords are validated against the documented rules and then discarded; they are never stored or returned. User changes apply at once rather than at the next reboot, and UserPendingChanges is never reported.",
		"LDAP and CONFIG_MANAGED authentication, LdapServerMetadata, CloudWatch logging, customer managed keys, data replication (DataReplicationMode CRDR, DataReplicationPrimaryBrokerArn, ReplicationUser true and Promote), DescribeBrokerEngineTypes and DescribeBrokerInstanceOptions are refused or answer HTTP 501. DataReplicationMode NONE is accepted and stores nothing. A CreateBroker replay with the same CreatorRequestId compares every member except passwords and ReplicationUser, and counts as omitted a value stored and reported exactly as an omitted member: AuthenticationStrategy SIMPLE, AutoMinorVersionUpgrade true, a UTC or empty MaintenanceWindowStartTime TimeZone, a Logs that turns no logging on, empty Tags and SubnetIds, DataReplicationMode NONE, and a user's ConsoleAccess false and empty Groups. Page size is 5 to 100 (default 20) as documented. Local caps: 50 brokers and 100 configurations per Region, 100 revisions per configuration, 100 users per broker, 32 KiB of configuration data.",
	},
}

var firehose = &Service{
	Model: "firehose", Title: "Amazon Data Firehose", IAMPrefix: "firehose", Issues: []int{65},
	Resources: []*Resource{
		{Kind: "deliveryStream", Shape: "DeliveryStreamDescription", ID: "name",
			ARN:       "arn:{partition}:firehose:{region}:{account}:deliverystream/{name}",
			ARNMember: "DeliveryStreamARN", NameMember: "DeliveryStreamName", Unique: true, Limit: 50,
			Generate: map[string]any{"DeliveryStreamStatus": "CREATING", "DeliveryStreamType": "DirectPut", "VersionId": "1", "CreateTimestamp": "$now",
				"HasMoreDestinations": false, "DeliveryStreamEncryptionConfiguration": map[string]any{"Status": "DISABLED"}}},
	},
	Ops: []Op{
		{Name: "CreateDeliveryStream", Kind: Create, Resource: "deliveryStream", Check: firehoseCreate},
		{Name: "PutRecord", Kind: Put, Resource: "deliveryStream", Lookup: "DeliveryStreamName", Handle: (*request).firehoseRecords},
		{Name: "PutRecordBatch", Kind: Put, Resource: "deliveryStream", Lookup: "DeliveryStreamName", Handle: (*request).firehoseRecords},
		{Name: "DescribeDeliveryStream", Kind: Read, Resource: "deliveryStream", Lookup: "DeliveryStreamName"},
		{Name: "ListDeliveryStreams", Kind: List, Resource: "deliveryStream", ListValue: "DeliveryStreamName", HasMore: "HasMoreDeliveryStreams",
			Filters: map[string]string{"DeliveryStreamType": "DeliveryStreamType"}, ListRequiresWildcard: true},
		{Name: "DeleteDeliveryStream", Kind: Delete, Resource: "deliveryStream", Lookup: "DeliveryStreamName", Accept: []string{"AllowForceDelete"}},
		{Name: "StartDeliveryStreamEncryption", Kind: Update, Resource: "deliveryStream", Hide: []string{"DeliveryStreamEncryptionConfigurationInput"}, Lookup: "DeliveryStreamName",
			Fields: []string{"DeliveryStreamEncryptionConfiguration"}, Check: firehoseEncryption},
		{Name: "StopDeliveryStreamEncryption", Kind: Update, Resource: "deliveryStream", Lookup: "DeliveryStreamName",
			Set: map[string]any{"DeliveryStreamEncryptionConfiguration": map[string]any{"Status": "DISABLED"}}},
	},
	Bounds: []string{
		"Enable --firehose-s3-delivery to create verified DirectPut streams and send real records to native S3. Configuration-only streams remain CREATING and cannot accept records. UpdateDestination is unavailable.",
		"Only DirectPut streams with one Amazon S3 destination (ExtendedS3DestinationConfiguration) are supported; buffering defaults to 5 MiB and 300 seconds, compression to UNCOMPRESSED and encryption to NoEncryption. Lambda processing, S3 backup, format conversion, dynamic partitioning, Kinesis, MSK and database sources and every other destination are refused, so no Redshift password, Splunk token, HTTP endpoint key or Snowflake private key is stored. Verified delivery binds the bucket region and creation identity and the service role generation, flushes on size or time, and writes one uncompressed S3 object per buffer.",
		"Configuration-only encryption remains metadata. Verified streams only accept unencrypted bytes. Tags are refused because TagDeliveryStream, UntagDeliveryStream and ListTagsForDeliveryStream address streams by name, which the catalog tagging model does not support. ListDeliveryStreams pages regionally by the last name, with a default of ten streams.",
	},
}

// firehoseCreate accepts a DirectPut stream with one S3 destination and
// stores it as the official destination description with documented defaults.
func firehoseCreate(input map[string]any) error {
	if kind, ok := input["DeliveryStreamType"]; ok && kind != "DirectPut" {
		return Failure("InvalidArgumentException", "Only DirectPut streams are supported: the simulator reads no Kinesis, MSK or database source.")
	}
	if _, ok := input["Tags"]; ok {
		return Failure("InvalidArgumentException", "Stream tags are not supported because the name-based tagging APIs are not implemented.")
	}
	destination, ok := input["ExtendedS3DestinationConfiguration"].(map[string]any)
	if !ok {
		return Failure("InvalidArgumentException", "Specify ExtendedS3DestinationConfiguration: the simulator supports only Amazon S3 destinations.")
	}
	for _, member := range []string{"ProcessingConfiguration", "S3BackupConfiguration", "DataFormatConversionConfiguration", "DynamicPartitioningConfiguration"} {
		if _, ok := destination[member]; ok {
			return Failure("InvalidArgumentException", "ExtendedS3DestinationConfiguration."+member+" is not supported by the simulator.")
		}
	}
	if destination["S3BackupMode"] == "Enabled" {
		return Failure("InvalidArgumentException", "S3 backup is not supported by the simulator.")
	}
	hints, ok := destination["BufferingHints"].(map[string]any)
	if !ok {
		hints = map[string]any{"SizeInMBs": int64(5), "IntervalInSeconds": int64(300)}
		destination["BufferingHints"] = hints
	}
	if _, size := hints["SizeInMBs"]; size != (hints["IntervalInSeconds"] != nil) {
		return Failure("InvalidArgumentException", "BufferingHints needs both SizeInMBs and IntervalInSeconds.")
	}
	if _, ok := destination["CompressionFormat"]; !ok {
		destination["CompressionFormat"] = "UNCOMPRESSED"
	}
	if _, ok := destination["EncryptionConfiguration"]; !ok {
		destination["EncryptionConfiguration"] = map[string]any{"NoEncryptionConfig": "NoEncryption"}
	}
	delete(input, "ExtendedS3DestinationConfiguration")
	input["Destinations"] = []any{map[string]any{"DestinationId": "destinationId-000000000001", "ExtendedS3DestinationDescription": destination}}
	if _, ok := input["DeliveryStreamEncryptionConfigurationInput"]; ok {
		return firehoseEncryption(input)
	}
	return nil
}

// firehoseEncryption stores the requested server-side encryption as enabled.
func firehoseEncryption(input map[string]any) error {
	requested, ok := input["DeliveryStreamEncryptionConfigurationInput"].(map[string]any)
	if !ok {
		requested = map[string]any{"KeyType": "AWS_OWNED_CMK"}
	}
	_, keyed := requested["KeyARN"]
	if (requested["KeyType"] == "CUSTOMER_MANAGED_CMK") != keyed {
		return Failure("InvalidArgumentException", "KeyARN is required with, and only with, CUSTOMER_MANAGED_CMK.")
	}
	delete(input, "DeliveryStreamEncryptionConfigurationInput")
	configuration := map[string]any{"KeyType": requested["KeyType"], "Status": "ENABLED"}
	if keyed {
		configuration["KeyARN"] = requested["KeyARN"]
	}
	input["DeliveryStreamEncryptionConfiguration"] = configuration
	return nil
}

// mskClusterVersion is the constant CurrentVersion of every cluster: no
// update operation is implemented, so a cluster's version never changes.
const mskClusterVersion = "K1"

var msk = &Service{
	Model: "kafka", Title: "Amazon Managed Streaming for Apache Kafka", IAMPrefix: "kafka", Issues: []int{74},
	Resources: []*Resource{
		{Kind: "cluster", Shape: "ClusterInfo", ID: "uuid", ARN: "arn:{partition}:kafka:{region}:{account}:cluster/{name}/{id}",
			ARNMember: "ClusterArn", NameMember: "ClusterName", Unique: true, Limit: 20,
			Refs: map[string]string{"CurrentBrokerSoftwareInfo.ConfigurationArn": "configuration"}, CheckRef: mskClusterConfiguration,
			Generate: map[string]any{"State": "CREATING", "CreationTime": "$now", "CurrentVersion": mskClusterVersion, "EnhancedMonitoring": "DEFAULT", "StorageMode": "LOCAL"}},
		{Kind: "configuration", Shape: "Configuration", ID: "uuid", ARN: "arn:{partition}:kafka:{region}:{account}:configuration/{name}/{id}",
			ARNMember: "Arn", NameMember: "Name", Unique: true, Limit: 100,
			Beside: []string{"ServerProperties", "Revision"}, Generate: map[string]any{"State": "ACTIVE", "CreationTime": "$now", "Revision": 1},
			InitDocument: mskFirstConfigurationRevision, InUse: "BadRequestException", InUseMessage: "This configuration is attached to a cluster."},
	},
	Ops: []Op{
		{Name: "CreateCluster", Kind: Create, Resource: "cluster", Check: mskCreateCluster},
		{Name: "DescribeCluster", Kind: Read, Resource: "cluster", Lookup: "ClusterArn", Check: mskClusterARN},
		{Name: "ListClusters", Kind: List, Resource: "cluster", ListRequiresWildcard: true},
		{Name: "DeleteCluster", Kind: Delete, Resource: "cluster", Lookup: "ClusterArn", Accept: []string{"CurrentVersion"}, Check: mskDeleteCluster,
			Set: map[string]any{"State": "DELETING"}},
		{Name: "CreateConfiguration", Kind: Create, Resource: "configuration", Check: mskConfigurationName},
		{Name: "DescribeConfigurationRevision", Kind: Read, Resource: "configuration", Lookup: "Arn", Match: []string{"Revision"}, Check: mskConfigurationARN},
		{Name: "DescribeConfiguration", Kind: Read, Resource: "configuration", Lookup: "Arn", Check: mskConfigurationARN},
		{Name: "ListConfigurations", Kind: List, Resource: "configuration", ListRequiresWildcard: true},
		{Name: "DeleteConfiguration", Kind: Delete, Resource: "configuration", Lookup: "Arn", Check: mskConfigurationARN, Set: map[string]any{"State": "DELETING"}},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn", Check: mskTagTarget},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn", Check: mskTagTarget},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn", Check: mskTagTarget},
	},
	Bounds: []string{
		"Provisioned clusters are configuration records that stay CREATING: no broker, ZooKeeper or KRaft controller, topic, bootstrap endpoint or network interface exists, no record is produced or consumed, and GetBootstrapBrokers, topic, replicator, VPC connection and SCRAM secret APIs return UnknownOperationException with HTTP 501.",
		"Custom configurations store one immutable revision. DescribeConfigurationRevision returns the original server.properties bytes. The 64 KiB catalog record limit includes the base64 content and metadata. CreateCluster can attach revision 1 of a compatible configuration in the same account and Region. DescribeCluster and ListClusters return its ARN and revision. DeleteConfiguration requires all attached clusters to be deleted first. UpdateConfiguration and ListConfigurationRevisions are unavailable.",
		"The V2 and serverless APIs, cluster policies and every cluster update operation are not implemented. CurrentVersion is the constant K1 because no update is possible, and DeleteCluster refuses any other version.",
		"Provisioned clusters require two or three distinct subnet identifiers in supported Regions and the same number of brokers per subnet. Subnet availability zones, security groups, certificate authorities, KMS keys and log destinations are not resolved. New encryption-in-transit metadata defaults to TLS and inCluster=true. ListClusters supports a name prefix.",
	},
}

var mskClusterARNPattern = regexp.MustCompile(`^arn:aws:kafka:[a-z0-9-]+:[0-9]{12}:cluster/(?s:.+)/[0-9A-Za-z-]+$`)
var mskConfigurationNamePattern = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z-]*$`)
var mskConfigurationARNPattern = regexp.MustCompile(`^arn:aws:kafka:[a-z0-9-]+:[0-9]{12}:configuration/[0-9A-Za-z][0-9A-Za-z-]*/[0-9A-Za-z-]+$`)

func mskConfigurationName(input map[string]any) error {
	if !mskConfigurationNamePattern.MatchString(dataText(input["Name"])) {
		return Failure("BadRequestException", "Use a configuration name beginning with a letter or digit and containing only letters, digits or hyphens.")
	}
	return nil
}

func mskFirstConfigurationRevision(document map[string]any) {
	latest := map[string]any{"Revision": document["Revision"], "CreationTime": document["CreationTime"]}
	if description, supplied := document["Description"]; supplied {
		latest["Description"] = description
	}
	document["LatestRevision"] = latest
}

func mskConfigurationARN(input map[string]any) error {
	if !mskConfigurationARNPattern.MatchString(dataText(input["Arn"])) {
		return Failure("BadRequestException", "Supply an MSK configuration ARN.")
	}
	return nil
}

// MSK configuration ARNs are outside the supported resources for these tag actions.
func mskTagTarget(input map[string]any) error {
	if mskConfigurationARNPattern.MatchString(dataText(input["ResourceArn"])) {
		return Failure("BadRequestException", "MSK configurations do not support this tag operation.")
	}
	return nil
}

// mskCreateCluster projects the selected Kafka version and optional custom
// configuration into the broker software metadata returned by Describe/List.
func mskCreateCluster(input map[string]any) error {
	group, _ := input["BrokerNodeGroupInfo"].(map[string]any)
	subnets, _ := group["ClientSubnets"].([]any)
	brokers, _ := input["NumberOfBrokerNodes"].(int64)
	if len(subnets) < 2 || len(subnets) > 3 {
		return Failure("BadRequestException", "Specify two or three client subnets.")
	}
	seen := make(map[string]bool, len(subnets))
	for _, value := range subnets {
		subnet := dataText(value)
		if strings.TrimSpace(subnet) == "" || seen[subnet] {
			return Failure("BadRequestException", "Client subnet identifiers must be nonempty and distinct.")
		}
		seen[subnet] = true
	}
	if name := dataText(input["ClusterName"]); strings.Contains(name, "/") {
		return Failure("BadRequestException", "A local cluster name must fit in one cluster ARN path segment.")
	}
	if brokers%int64(len(subnets)) != 0 {
		return Failure("BadRequestException", "NumberOfBrokerNodes must be a multiple of the number of client subnets.")
	}
	// Apply current REST defaults only to newly stored records, retaining explicit choices.
	encryption, _ := input["EncryptionInfo"].(map[string]any)
	if encryption == nil {
		encryption = map[string]any{}
		input["EncryptionInfo"] = encryption
	}
	transit, _ := encryption["EncryptionInTransit"].(map[string]any)
	if transit == nil {
		transit = map[string]any{}
		encryption["EncryptionInTransit"] = transit
	}
	if _, supplied := transit["ClientBroker"]; !supplied {
		transit["ClientBroker"] = "TLS"
	}
	if _, supplied := transit["InCluster"]; !supplied {
		transit["InCluster"] = true
	}
	software := map[string]any{"KafkaVersion": input["KafkaVersion"]}
	if info, supplied := input["ConfigurationInfo"].(map[string]any); supplied {
		if err := mskConfigurationARN(info); err != nil {
			return err
		}
		if info["Revision"] != int64(1) {
			return Failure("BadRequestException", "Only configuration revision 1 is available.")
		}
		software["ConfigurationArn"] = info["Arn"]
		software["ConfigurationRevision"] = info["Revision"]
		delete(input, "ConfigurationInfo")
	}
	input["CurrentBrokerSoftwareInfo"] = software
	delete(input, "KafkaVersion")
	return nil
}

func mskClusterConfiguration(region, account string, document map[string]any, configuration row) error {
	if configuration.Region != region || !strings.HasPrefix(configuration.ARN, "arn:aws:kafka:"+region+":"+account+":configuration/") {
		return Failure("BadRequestException", "Supply a configuration from this account and Region.")
	}
	revision, err := integerValue(configuration.Document["Revision"], "Revision")
	if err != nil || revision != 1 {
		return Failure("BadRequestException", "The selected configuration revision is unavailable.")
	}
	if versions, supplied := configuration.Document["KafkaVersions"]; supplied {
		allowed, ok := versions.([]any)
		software := document["CurrentBrokerSoftwareInfo"].(map[string]any)
		if !ok || !slices.Contains(allowed, software["KafkaVersion"]) {
			return Failure("BadRequestException", "The configuration does not support the requested Kafka version.")
		}
	}
	return nil
}

func mskClusterARN(input map[string]any) error {
	if !mskClusterARNPattern.MatchString(dataText(input["ClusterArn"])) {
		return Failure("BadRequestException", "Supply an MSK cluster ARN.")
	}
	return nil
}

func mskDeleteCluster(input map[string]any) error {
	if err := mskClusterARN(input); err != nil {
		return err
	}
	return mskCurrentVersion(input)
}

func mskCurrentVersion(input map[string]any) error {
	if version, ok := input["CurrentVersion"]; ok && version != mskClusterVersion {
		return Failure("BadRequestException", "CurrentVersion does not match the cluster's current version.")
	}
	return nil
}

var oracleDatabaseAtAWS = &Service{
	Model: "odb", Title: "Oracle Database@AWS", IAMPrefix: "odb", Issues: []int{129},
	Resources: []*Resource{
		{Kind: "odbNetwork", Shape: "OdbNetwork", Summary: "OdbNetworkSummary", ID: "alnum:10:odbnet_",
			ARN:       "arn:{partition}:odb:{region}:{account}:odb-network/{id}",
			ARNMember: "odbNetworkArn", NameMember: "displayName", IDMember: "odbNetworkId", Limit: 10, IdentityOnly: true, TagOnCreate: "TagResource",
			Generate: map[string]any{"status": "FAILED", "statusReason": odbNotProvisioned, "createdAt": "$now"}, ProjectResponse: odbStatus},
		{Kind: "cloudExadataInfrastructure", Shape: "CloudExadataInfrastructure", Summary: "CloudExadataInfrastructureSummary", ID: "alnum:10:exa_",
			ARN:       "arn:{partition}:odb:{region}:{account}:cloud-exadata-infrastructure/{id}",
			ARNMember: "cloudExadataInfrastructureArn", NameMember: "displayName", IDMember: "cloudExadataInfrastructureId", Limit: 10, IdentityOnly: true, TagOnCreate: "TagResource",
			Generate: map[string]any{"status": "FAILED", "statusReason": odbNotProvisioned, "createdAt": "$now"}, ProjectResponse: odbStatus},
		{Kind: "cloudVmCluster", Shape: "CloudVmCluster", Summary: "CloudVmClusterSummary", ID: "alnum:10:vmc_",
			ARN:       "arn:{partition}:odb:{region}:{account}:cloud-vm-cluster/{id}",
			ARNMember: "cloudVmClusterArn", NameMember: "displayName", IDMember: "cloudVmClusterId", Limit: odbClustersPerRegion, IdentityOnly: true},
		{Kind: "cloudAutonomousVmCluster", Shape: "CloudAutonomousVmCluster", Summary: "CloudAutonomousVmClusterSummary", ID: "alnum:10:avmc_",
			ARN:       "arn:{partition}:odb:{region}:{account}:cloud-autonomous-vm-cluster/{id}",
			ARNMember: "cloudAutonomousVmClusterArn", NameMember: "displayName", IDMember: "cloudAutonomousVmClusterId", Limit: odbClustersPerRegion, IdentityOnly: true},
	},
	Ops: []Op{
		{Name: "CreateOdbNetwork", Kind: Create, Resource: "odbNetwork", Check: odbNetwork},
		{Name: "GetOdbNetwork", Kind: Read, Resource: "odbNetwork", Lookup: "odbNetworkId"},
		{Name: "ListOdbNetworks", Kind: List, Resource: "odbNetwork", DefaultPage: odbDefaultPage},
		{Name: "UpdateOdbNetwork", Kind: Update, Resource: "odbNetwork", Lookup: "odbNetworkId", Fields: []string{"displayName"}, Check: odbDisplayName},
		{Name: "DeleteOdbNetwork", Kind: Delete, Resource: "odbNetwork", Lookup: "odbNetworkId", Accept: []string{"deleteAssociatedResources"}, CheckInUse: odbInUse("odbNetworkId")},
		{Name: "CreateCloudExadataInfrastructure", Kind: Create, Resource: "cloudExadataInfrastructure", Check: odbInfrastructure},
		{Name: "GetCloudExadataInfrastructure", Kind: Read, Resource: "cloudExadataInfrastructure", Lookup: "cloudExadataInfrastructureId"},
		{Name: "ListCloudExadataInfrastructures", Kind: List, Resource: "cloudExadataInfrastructure", DefaultPage: odbDefaultPage},
		{Name: "UpdateCloudExadataInfrastructure", Kind: Update, Resource: "cloudExadataInfrastructure", Lookup: "cloudExadataInfrastructureId", Fields: []string{"maintenanceWindow"}},
		{Name: "DeleteCloudExadataInfrastructure", Kind: Delete, Resource: "cloudExadataInfrastructure", Lookup: "cloudExadataInfrastructureId", CheckInUse: odbInUse("cloudExadataInfrastructureId")},
		{Name: "CreateCloudVmCluster", Kind: Native, Handle: (*request).odbClusterOperation},
		{Name: "GetCloudVmCluster", Kind: Read, Resource: "cloudVmCluster", Lookup: "cloudVmClusterId", Handle: (*request).odbClusterOperation, Described: true},
		{Name: "ListCloudVmClusters", Kind: List, Resource: "cloudVmCluster", Handle: (*request).odbClusterOperation, Described: true},
		{Name: "DeleteCloudVmCluster", Kind: Native, Handle: (*request).odbClusterOperation},
		{Name: "CreateCloudAutonomousVmCluster", Kind: Native, Handle: (*request).odbClusterOperation},
		{Name: "GetCloudAutonomousVmCluster", Kind: Read, Resource: "cloudAutonomousVmCluster", Lookup: "cloudAutonomousVmClusterId", Handle: (*request).odbClusterOperation, Described: true},
		{Name: "ListCloudAutonomousVmClusters", Kind: List, Resource: "cloudAutonomousVmCluster", Handle: (*request).odbClusterOperation, Described: true},
		{Name: "DeleteCloudAutonomousVmCluster", Kind: Native, Handle: (*request).odbClusterOperation},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Nothing is provisioned in Oracle Cloud Infrastructure, which the simulator does not have: every ODB network, Exadata infrastructure, Exadata VM cluster and Autonomous VM cluster is recorded with status FAILED and a statusReason saying that no OCI resource was created, and no OCI identifier, URL, DNS name, capacity, node, database server or maintenance run is reported. Networks and infrastructures that an earlier release stored as PROVISIONING are reported FAILED the same way. Deletion removes a resource at once. Customer contacts are stored without being sent to OCI. Marketplace registration and OCI onboarding are not modeled and not required.",
		"CreateCloudVmCluster and CreateCloudAutonomousVmCluster need an Exadata infrastructure and an ODB network of the Region, named by ID or ARN, in the same Availability Zone (compared by AZ ID or AZ name when both carry the same kind; ValidationException). AWS creates a VM cluster only on an available infrastructure; because the simulator never makes one available, it records the cluster FAILED instead of refusing it (a simulator choice). Exadata VM cluster host names are unique per ODB network without regard to case (ConflictException), can't be localhost or hostname or contain -version, and scanListenerPortTcp refuses 2484, 6100, 6200, 7060, 7070, 7085 and 7879 (default 1521, returned as listenerPort); licenseModel defaults to LICENSE_INCLUDED and timeZone to UTC. dbServers is refused because no database server exists. giVersion, systemVersion, SSH keys and the sizes are stored as given and not checked against ListGiVersions, ListSystemVersions or the infrastructure's capacity, which the simulator cannot report. A clientToken returns the first result for 24 hours and is refused with ConflictException when the other parameters differ.",
		"DeleteOdbNetwork refuses a network that a VM cluster or Autonomous VM cluster uses (ValidationException, the only modeled refusal) and DeleteCloudExadataInfrastructure an infrastructure that one uses (ConflictException); deleteAssociatedResources is accepted because no OCI resource exists. Client subnet CIDRs must be IPv4 /16 to /27 and backup subnet CIDRs /16 to /28, avoid the OCI reserved ranges and not overlap each other. Display names must begin with a letter or underscore, hold only letters, digits, underscores and hyphens and never two hyphens in a row. AWS sets no quotas for Oracle Database@AWS; the simulator keeps at most 10 networks, 10 infrastructures, 10 VM clusters and 10 Autonomous VM clusters per Region and answers ServiceQuotaExceededException with quotaCode simulator-limit. List operations return 10 items by default, as documented. Refusals carry the members their modeled exceptions require: reason (fieldValidationFailed for input, other for a resource in use), and resourceId and resourceType (the internal kind name, a simulator choice).",
		"Managed service access (S3, Zero-ETL, STS, KMS and their policy documents), cross-Region restore sources and peered CIDR changes are refused. VM cluster and Autonomous VM cluster updates, database servers and nodes, Autonomous virtual machines, peering connections, IAM role association, InitializeService, AcceptMarketplaceRegistration, GetCloudExadataInfrastructureUnallocatedResources and the shape, version and onboarding status APIs (ListDbSystemShapes, ListGiVersions, ListSystemVersions, GetOciOnboardingStatus) return UnknownOperationException with HTTP 501.",
	},
}

// odbInfrastructure validates CreateCloudExadataInfrastructure.
func odbInfrastructure(input map[string]any) error {
	if err := odbDisplayName(input); err != nil {
		return err
	}
	return odbZone(input)
}

func odbZone(input map[string]any) error {
	_, zone := input["availabilityZone"]
	_, zoneID := input["availabilityZoneId"]
	if !zone && !zoneID {
		return Failure("ValidationException", "Specify availabilityZone or availabilityZoneId.")
	}
	return nil
}

// odbReservedRanges are the CIDR ranges reserved by OCI for ODB networks.
var odbReservedRanges = []string{"100.106.0.0/16", "100.107.0.0/16", "169.254.0.0/16", "224.0.0.0/4", "240.0.0.0/4"}

// dataText returns a string input value, or "" when it is absent.
func dataText(value any) string {
	text, _ := value.(string)
	return text
}

func cidrsOverlap(a, b *net.IPNet) bool { return a.Contains(b.IP) || b.Contains(a.IP) }

// odbNetwork applies the documented subnet constraints of an ODB network.
func odbNetwork(input map[string]any) error {
	if err := odbDisplayName(input); err != nil {
		return err
	}
	if err := odbZone(input); err != nil {
		return err
	}
	_, client, err := net.ParseCIDR(dataText(input["clientSubnetCidr"]))
	if err != nil {
		return Failure("ValidationException", "clientSubnetCidr must be a CIDR block.")
	}
	if err := odbSubnetSize("clientSubnetCidr", client, 27); err != nil {
		return err
	}
	blocks := []*net.IPNet{client}
	if text, ok := input["backupSubnetCidr"].(string); ok {
		_, backup, err := net.ParseCIDR(text)
		if err != nil {
			return Failure("ValidationException", "backupSubnetCidr must be a CIDR block.")
		}
		if err := odbSubnetSize("backupSubnetCidr", backup, 28); err != nil {
			return err
		}
		if cidrsOverlap(client, backup) {
			return Failure("ValidationException", "The client and backup subnet CIDR ranges must not overlap.")
		}
		blocks = append(blocks, backup)
	}
	for _, reserved := range odbReservedRanges {
		_, block, _ := net.ParseCIDR(reserved)
		for _, subnet := range blocks {
			if cidrsOverlap(block, subnet) {
				return Failure("ValidationException", "Subnet CIDR ranges must not use the ranges reserved by OCI.")
			}
		}
	}
	return nil
}

// rds serves RDS configuration groups and, as configuration records, DB
// instances, DB snapshots and DB clusters over the Query protocol. Nothing that
// needs a running database is bound.
var rds = &Service{
	Model: "rds", Title: "Amazon Relational Database Service", IAMPrefix: "rds", Issues: []int{122, 124, 128, 130}, Ports: docdbPorts,
	Resources: []*Resource{
		{Kind: "dbSubnetGroup", Shape: "DBSubnetGroup", ID: "name", ARN: "arn:{partition}:rds:{region}:{account}:subgrp:{name}",
			ARNMember: "DBSubnetGroupArn", NameMember: "DBSubnetGroupName", Unique: true, Limit: 50},
		{Kind: "dbParameterGroup", Shape: "DBParameterGroup", ID: "name", ARN: "arn:{partition}:rds:{region}:{account}:pg:{name}",
			ARNMember: "DBParameterGroupArn", NameMember: "DBParameterGroupName", Unique: true, Limit: 50},
		{Kind: "dbClusterParameterGroup", Shape: "DBClusterParameterGroup", ID: "name", ARN: "arn:{partition}:rds:{region}:{account}:cluster-pg:{name}",
			ARNMember: "DBClusterParameterGroupArn", NameMember: "DBClusterParameterGroupName", Unique: true, Limit: 50},
		{Kind: "optionGroup", Shape: "OptionGroup", ID: "name", ARN: "arn:{partition}:rds:{region}:{account}:og:{name}",
			ARNMember: "OptionGroupArn", NameMember: "OptionGroupName", Unique: true, Limit: 20, Generate: map[string]any{"Options": []any{}}},
		{Kind: "dbInstance", Shape: "DBInstance", ID: "name", ARN: "arn:{partition}:rds:{region}:{account}:db:{name}",
			ARNMember: "DBInstanceArn", NameMember: "DBInstanceIdentifier", Unique: true, Limit: 40, Aliases: rdsInstanceAliases,
			Generate: map[string]any{"DBInstanceStatus": "creating", "InstanceCreateTime": "$now"}, At: rdsInstanceAt, ProjectResponse: rdsOmitUnappliedInstanceGroupStatuses},
		{Kind: "dbSnapshot", Shape: "DBSnapshot", ID: "name", ARN: "arn:{partition}:rds:{region}:{account}:snapshot:{name}",
			ARNMember: "DBSnapshotArn", NameMember: "DBSnapshotIdentifier", Unique: true, Limit: rdsSnapshotLimit, TagOnCreate: "AddTagsToResource",
			Aliases:  map[string]string{"TargetDBSnapshotIdentifier": "DBSnapshotIdentifier"},
			Generate: map[string]any{"SnapshotType": "manual", "Status": "creating", "PercentProgress": 0, "SnapshotCreateTime": "$now", "OriginalSnapshotCreateTime": "$now"}, At: rdsSnapshotAt},
		{Kind: "dbCluster", Shape: "DBCluster", ID: "name", ARN: "arn:{partition}:rds:{region}:{account}:cluster:{name}",
			ARNMember: "DBClusterArn", NameMember: "DBClusterIdentifier", Unique: true, Limit: 40, Aliases: rdsClusterAliases,
			Generate: map[string]any{"Status": "creating", "ClusterCreateTime": "$now"}},
		{Kind: "dbClusterSnapshot", Shape: "DBClusterSnapshot", ID: "name", ARN: "arn:{partition}:rds:{region}:{account}:cluster-snapshot:{name}",
			ARNMember: "DBClusterSnapshotArn", NameMember: "DBClusterSnapshotIdentifier", Unique: true, Limit: docdbSnapshotLimit, TagOnCreate: "AddTagsToResource",
			Aliases:  map[string]string{"TargetDBClusterSnapshotIdentifier": "DBClusterSnapshotIdentifier"},
			Generate: map[string]any{"SnapshotType": "manual", "Status": "creating", "SnapshotCreateTime": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateDBSubnetGroup", Kind: Create, Resource: "dbSubnetGroup", Check: rdsCreateSubnetGroup},
		{Name: "DescribeDBSubnetGroups", Kind: List, Resource: "dbSubnetGroup", Names: "DBSubnetGroupName", Check: rdsDescribe("DBSubnetGroupName")},
		{Name: "ModifyDBSubnetGroup", Kind: Update, Resource: "dbSubnetGroup", Lookup: "DBSubnetGroupName", Fields: []string{"DBSubnetGroupDescription", "Subnets"}, Check: rdsModifySubnetGroup},
		{Name: "DeleteDBSubnetGroup", Kind: Delete, Resource: "dbSubnetGroup", Lookup: "DBSubnetGroupName", Check: rdsLower("DBSubnetGroupName")},
		{Name: "CreateDBParameterGroup", Kind: Create, Resource: "dbParameterGroup", Check: rdsCreateGroup("DBParameterGroupName", true)},
		{Name: "DescribeDBParameterGroups", Kind: List, Resource: "dbParameterGroup", Names: "DBParameterGroupName", Check: rdsDescribe("DBParameterGroupName")},
		{Name: "DeleteDBParameterGroup", Kind: Delete, Resource: "dbParameterGroup", Lookup: "DBParameterGroupName", Check: rdsLower("DBParameterGroupName")},
		{Name: "ModifyDBParameterGroup", Kind: Native, Handle: rdsChangeParameters(false), Check: rdsModifyParametersInput},
		{Name: "ResetDBParameterGroup", Kind: Native, Handle: rdsChangeParameters(true), Check: rdsResetParametersInput},
		{Name: "DescribeDBParameters", Kind: Native, Handle: rdsDescribeParameters, Check: rdsFilters(rdsDescribeParametersInput, "parameter-name")},
		{Name: "CreateDBClusterParameterGroup", Kind: Create, Resource: "dbClusterParameterGroup", Check: rdsCreateGroup("DBClusterParameterGroupName", false)},
		{Name: "DescribeDBClusterParameterGroups", Kind: List, Resource: "dbClusterParameterGroup", Names: "DBClusterParameterGroupName", Check: rdsDescribe("DBClusterParameterGroupName")},
		{Name: "DeleteDBClusterParameterGroup", Kind: Delete, Resource: "dbClusterParameterGroup", Lookup: "DBClusterParameterGroupName", Check: rdsLower("DBClusterParameterGroupName")},
		{Name: "CreateOptionGroup", Kind: Create, Resource: "optionGroup", Check: rdsCreateOptionGroup},
		{Name: "DescribeOptionGroups", Kind: List, Resource: "optionGroup", Names: "OptionGroupName",
			Filters: map[string]string{"EngineName": "EngineName", "MajorEngineVersion": "MajorEngineVersion"}, Check: rdsDescribeOptionGroups},
		{Name: "DeleteOptionGroup", Kind: Delete, Resource: "optionGroup", Lookup: "OptionGroupName"},
		// The console offers the last operation of a kind: the plain create and
		// modify follow the operations that restore, copy, stop, start or reboot.
		{Name: "RestoreDBInstanceFromDBSnapshot", Kind: Create, Resource: "dbInstance", Accept: []string{"DBSnapshotIdentifier"}, Check: rdsRestoreInput, Record: rdsRestoreInstance,
			AuthorizeEach: rdsNamed([2]string{"dbInstance", "DBInstanceIdentifier"}, [2]string{"dbSnapshot", "DBSnapshotIdentifier"}, [2]string{"dbSubnetGroup", "DBSubnetGroup.DBSubnetGroupName"},
				[2]string{"dbParameterGroup", "DBParameterGroups[].DBParameterGroupName"}, [2]string{"optionGroup", "OptionGroupMemberships[].OptionGroupName"})},
		{Name: "CreateDBInstance", Kind: Create, Resource: "dbInstance", Check: rdsCreateInstance},
		{Name: "DescribeDBInstances", Kind: List, Resource: "dbInstance", Names: "DBInstanceIdentifier", Accept: []string{"Filters"},
			Check: rdsFilters(rdsDescribe("DBInstanceIdentifier"), "db-cluster-id", "db-instance-id", "dbi-resource-id", "engine")},
		{Name: "StopDBInstance", Kind: Update, Resource: "dbInstance", Lookup: "DBInstanceIdentifier", Accept: []string{"DBSnapshotIdentifier"}, Check: rdsStopInput, Guard: rdsStopGuard, Record: rdsStop,
			AuthorizeEach: rdsNamed([2]string{"dbInstance", "DBInstanceIdentifier"}, [2]string{"dbSnapshot", "DBSnapshotIdentifier"})},
		{Name: "StartDBInstance", Kind: Update, Resource: "dbInstance", Lookup: "DBInstanceIdentifier", Check: rdsLower("DBInstanceIdentifier"), Guard: rdsStartGuard, Record: rdsStart},
		{Name: "RebootDBInstance", Kind: Update, Resource: "dbInstance", Lookup: "DBInstanceIdentifier", Accept: []string{"ForceFailover"}, Check: rdsRebootInput, Guard: rdsRebootGuard, Record: rdsReboot},
		{Name: "ModifyDBInstance", Kind: Update, Resource: "dbInstance", Lookup: "DBInstanceIdentifier", Accept: []string{"ApplyImmediately", "AllowMajorVersionUpgrade"}, Hide: []string{"NewDBInstanceIdentifier"},
			Fields: rdsInstanceFields, Check: rdsModifyInstance, Guard: rdsModifyGuard, Merged: rdsMergeInstanceGroupConfiguration, Record: rdsModified},
		{Name: "DeleteDBInstance", Kind: Delete, Resource: "dbInstance", Lookup: "DBInstanceIdentifier", Accept: []string{"SkipFinalSnapshot", "DeleteAutomatedBackups", "FinalDBSnapshotIdentifier"},
			Check: rdsDeleteInstanceInput, Guard: rdsDeleteGuard, Record: rdsDeleteInstance, Set: map[string]any{"DBInstanceStatus": "deleting"}, CheckInUse: docdbInstanceDeletable},
		{Name: "CopyDBSnapshot", Kind: Create, Resource: "dbSnapshot", Accept: []string{"SourceDBSnapshotIdentifier", "CopyTags"}, Check: rdsCopySnapshotInput, Record: rdsCopySnapshot,
			AuthorizeEach: rdsNamed([2]string{"dbSnapshot", "SourceDBSnapshotIdentifier"}, [2]string{"dbSnapshot", "TargetDBSnapshotIdentifier"})},
		{Name: "CreateDBSnapshot", Kind: Create, Resource: "dbSnapshot", Check: rdsCreateSnapshotInput, Record: rdsCreateSnapshot,
			AuthorizeEach: rdsNamed([2]string{"dbInstance", "DBInstanceIdentifier"}, [2]string{"dbSnapshot", "DBSnapshotIdentifier"})},
		{Name: "DescribeDBSnapshots", Kind: List, Resource: "dbSnapshot", Names: "DBSnapshotIdentifier", Accept: []string{"IncludeShared", "IncludePublic", "Filters"},
			Filters: map[string]string{"DBInstanceIdentifier": "DBInstanceIdentifier", "DbiResourceId": "DbiResourceId", "SnapshotType": "SnapshotType"},
			Check:   rdsFilters(rdsDescribeSnapshotsInput, "db-instance-id", "db-snapshot-id", "dbi-resource-id", "snapshot-type", "engine")},
		{Name: "DeleteDBSnapshot", Kind: Delete, Resource: "dbSnapshot", Lookup: "DBSnapshotIdentifier", By: "name", Check: rdsLower("DBSnapshotIdentifier"), Guard: rdsSnapshotAvailable,
			Set: map[string]any{"Status": "deleted"}},
		{Name: "RestoreDBClusterFromSnapshot", Kind: Create, Resource: "dbCluster", Accept: []string{"SnapshotIdentifier"}, Check: rdsRestoreClusterInput, Record: rdsRestoreCluster,
			PassRoles: []string{"MonitoringRoleArn"},
			AuthorizeEach: rdsNamed([2]string{"dbCluster", "DBClusterIdentifier"}, [2]string{"dbClusterSnapshot", "SnapshotIdentifier"}, [2]string{"dbSubnetGroup", "DBSubnetGroupName"},
				[2]string{"dbClusterParameterGroup", "DBClusterParameterGroupName"}, [2]string{"optionGroup", "DBClusterOptionGroupMemberships[].DBClusterOptionGroupName"})},
		{Name: "RestoreDBClusterToPointInTime", Kind: Create, Resource: "dbCluster", Accept: []string{"SourceDBClusterIdentifier", "RestoreType", "RestoreToTime", "UseLatestRestorableTime"},
			Check: docdbPointInTimeInput, Record: docdbRestoreToPointInTime, PassRoles: []string{"MonitoringRoleArn"},
			AuthorizeEach: rdsNamed([2]string{"dbCluster", "DBClusterIdentifier"}, [2]string{"dbCluster", "SourceDBClusterIdentifier"}, [2]string{"dbSubnetGroup", "DBSubnetGroupName"},
				[2]string{"dbClusterParameterGroup", "DBClusterParameterGroupName"}, [2]string{"optionGroup", "DBClusterOptionGroupMemberships[].DBClusterOptionGroupName"})},
		{Name: "CreateDBCluster", Kind: Create, Resource: "dbCluster", Check: rdsCreateCluster},
		{Name: "DescribeDBClusters", Kind: List, Resource: "dbCluster", Names: "DBClusterIdentifier", Accept: []string{"Filters"},
			Check: rdsFilters(rdsDescribe("DBClusterIdentifier"), "db-cluster-id", "engine")},
		{Name: "ModifyDBCluster", Kind: Update, Resource: "dbCluster", Lookup: "DBClusterIdentifier", Accept: []string{"ApplyImmediately", "AllowMajorVersionUpgrade"},
			Fields: rdsClusterFields, Check: rdsModifyCluster},
		{Name: "DeleteDBCluster", Kind: Delete, Resource: "dbCluster", Lookup: "DBClusterIdentifier", Accept: []string{"SkipFinalSnapshot", "DeleteAutomatedBackups", "FinalDBSnapshotIdentifier"},
			Check: docdbDeleteClusterInput, Set: map[string]any{"Status": "deleting"}, Handle: docdbDeleteCluster, Described: true, CheckInUse: auroraClusterDeletable},
		{Name: "StartDBCluster", Kind: Native, Handle: docdbStartStop(true), Check: rdsLower("DBClusterIdentifier")},
		{Name: "StopDBCluster", Kind: Native, Handle: docdbStartStop(false), Check: rdsLower("DBClusterIdentifier")},
		{Name: "CopyDBClusterSnapshot", Kind: Create, Resource: "dbClusterSnapshot", Accept: []string{"SourceDBClusterSnapshotIdentifier", "CopyTags"}, Check: rdsCopyClusterSnapshotInput, Record: rdsCopyClusterSnapshot,
			AuthorizeEach: rdsNamed([2]string{"dbClusterSnapshot", "SourceDBClusterSnapshotIdentifier"}, [2]string{"dbClusterSnapshot", "TargetDBClusterSnapshotIdentifier"})},
		{Name: "CreateDBClusterSnapshot", Kind: Create, Resource: "dbClusterSnapshot", Check: docdbCreateSnapshotInput, Record: rdsCreateClusterSnapshot,
			AuthorizeEach: rdsNamed([2]string{"dbCluster", "DBClusterIdentifier"}, [2]string{"dbClusterSnapshot", "DBClusterSnapshotIdentifier"})},
		{Name: "DescribeDBClusterSnapshots", Kind: List, Resource: "dbClusterSnapshot", Names: "DBClusterSnapshotIdentifier", Accept: []string{"IncludeShared", "IncludePublic", "Filters"},
			Filters: map[string]string{"DBClusterIdentifier": "DBClusterIdentifier", "SnapshotType": "SnapshotType"},
			Check:   rdsFilters(docdbDescribeSnapshotsInput, "db-cluster-id", "db-cluster-snapshot-id", "snapshot-type", "engine")},
		{Name: "DeleteDBClusterSnapshot", Kind: Delete, Resource: "dbClusterSnapshot", Lookup: "DBClusterSnapshotIdentifier", By: "name",
			Check: rdsLower("DBClusterSnapshotIdentifier"), CheckInUse: rdsClusterSnapshotDeletable, Record: rdsDeleteClusterSnapshot,
			Set: map[string]any{"Status": "available"}},
		{Name: "DescribeEvents", Kind: Native, Handle: rdsDescribeEvents, Check: rdsDescribeEventsInput},
		{Name: "AddTagsToResource", Kind: Tag, Lookup: "ResourceName", Check: rdsTags},
		{Name: "RemoveTagsFromResource", Kind: Untag, Lookup: "ResourceName"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceName", Check: rdsNoFilters},
	},
	Bounds: []string{
		"By default, DB instances and DB clusters are stored configuration records that never become available (Aurora, DocumentDB and Neptune records follow the lifecycles below): no database engine, storage, endpoint, address, port, listener, network interface, backup or monitoring exists, no endpoint, address or port is returned, and no SQL, Gremlin, SPARQL or openCypher data plane exists. Only DocumentDB clusters have an endpoint, for MongoDB clients (below). DB subnet groups, DB parameter groups, DB cluster parameter groups and option groups are stored configuration too. Operations that need a running database or its data (FailoverDBCluster, point-in-time restores of DB instances, read replicas, promotion, switchover, backtrack, cluster activity streams, proxies, global clusters, blue/green deployments, event subscriptions) and every other official operation return UnknownOperationException with HTTP 501.",
		"The RDS API accepts no caller-supplied database credentials: MasterUserPassword, TdeCredentialPassword, TdeCredentialArn, ManageMasterUserPassword, RotateMasterUserPassword, MasterUserSecretKmsKeyId, DomainAuthSecretArn and PreSignedUrl are refused with InvalidParameterValue instead of being accepted and discarded, so a record is created with MasterUsername and no password (AWS would require a password or a managed secret). Port and DBPortNumber are refused because no port number can be chosen; Active Directory (Domain*), EC2-Classic DBSecurityGroups, renaming a DB cluster (NewDBClusterIdentifier), replication sources, global clusters and CloudwatchLogsExportConfiguration (use EnableCloudwatchLogsExports at creation) are refused, and so is every member the official DB instance or DB cluster description does not hold.",
		"A record keeps exactly the settings it was given: the engine, version, instance class, storage, backup and maintenance windows, Availability Zone, encryption, monitoring and similar settings are stored without checking them against AWS offerings (no engine version, instance class or Region availability is validated) and no default is filled in. Except for the Aurora, DocumentDB and Neptune lifecycles and for a DB instance that is stopped or started (both below), DBInstanceStatus and Status are creating from creation until deletion; ModifyDBInstance and ModifyDBCluster save metadata changes immediately. ApplyImmediately is accepted for SDK compatibility: it does not apply requested database settings or create pending values, and only renaming a DB instance needs it (below). Delete returns the record with status deleting. DB instance and DB cluster identifiers are 1 to 63 letters, digits or hyphens that start with a letter and neither end with a hyphen nor contain two consecutive hyphens, and are stored in lowercase; Engine must be a documented value (DB instances: aurora-mysql, aurora-postgresql, db2-ae, db2-se, docdb, mariadb, mysql, neptune, the oracle and sqlserver editions, postgres; DB clusters: aurora-mysql, aurora-postgresql, docdb, mysql, neptune, postgres); BackupRetentionPeriod is 0 to 35, PromotionTier 0 to 15 and MonitoringInterval one of 0, 1, 5, 10, 15, 30 or 60. At most 40 DB instances and 40 DB clusters exist per Region (local limits).",
		"Deleting a DB instance takes the final DB snapshot that FinalDBSnapshotIdentifier names, in the same transaction; the name is refused together with SkipFinalSnapshot true and required with SkipFinalSnapshot false, and leaving both out skips the snapshot (the DocumentDB model has neither member). An instance of a DB cluster takes no final snapshot (InvalidParameterValue). A DB cluster delete must state SkipFinalSnapshot true or name a FinalDBSnapshotIdentifier, not both, as the API reference documents; only an Aurora, DocumentDB or Neptune cluster under a lifecycle below takes the final snapshot, and any other DB cluster refuses FinalDBSnapshotIdentifier with InvalidParameterValue. Apart from Aurora, DocumentDB and Neptune, the instances of a DB cluster are not tracked: those records are independent, a DB instance may name a DBClusterIdentifier that does not exist, and a cluster is deletable while instances name it.",
		"Stopping, starting and rebooting a DB instance: no database engine runs behind a Db2, MariaDB, MySQL, Oracle, PostgreSQL or SQL Server instance, so its status is creating, stopped or starting and never available. The PostgreSQL instance of an AWS CloudFormation stack with a virtual machine is the exception: PostgreSQL 15 runs in that machine, the instance becomes available with an endpoint only the machine reaches, and requests to stop, start, reboot, modify, snapshot or delete it answer InvalidDBInstanceState. StopDBInstance makes it stopped at once from any other state (AWS stops only an available instance; here nothing has to shut down), optionally after storing the DB snapshot that DBSnapshotIdentifier names, and reports AutomaticRestartTime seven days later; from that time, or after StartDBInstance, the instance is starting and stays so, because no engine comes up. A stopped instance cannot be stopped, only a stopped one can be started, and until then ModifyDBInstance changes only its instance class, option group and DB parameter group (InvalidDBInstanceState). A Multi-AZ SQL Server instance cannot be stopped (InvalidDBInstanceState). RebootDBInstance needs an available instance: it always answers InvalidDBInstanceState for these engines, and an available Aurora, DocumentDB or Neptune instance is rebooting for 3 seconds (a simulator choice), then available again; ForceFailover true is refused, because no instance has a standby. An instance of a DB cluster refuses StopDBInstance and StartDBInstance with InvalidParameterValue, because a DB cluster is stopped and started as a whole.",
		"DB snapshots: CreateDBSnapshot, a stop and a delete store the configuration of a DB instance outside a DB cluster, in any state, as a manual snapshot that is creating for 3 seconds (PercentProgress 0; a simulator choice), then available (PercentProgress 100). No database runs, so a snapshot holds no data. With CopyTagsToSnapshot true the tags of the instance are copied unless the request has a tag. CopyDBSnapshot copies an available snapshot (InvalidDBSnapshotState otherwise) within the Region and account, with its tags when CopyTags is true; KmsKeyId, PreSignedUrl, OptionGroupName, CopyOptionGroup, SnapshotTarget, SnapshotAvailabilityZone, TargetCustomAvailabilityZone and a source in another Region or account are refused. RestoreDBInstanceFromDBSnapshot creates a DB instance record, which stays creating, from an available snapshot: storage, engine, version, license, class, encryption, backup retention, master user name and database name come from the snapshot unless the request states them; parameter, option, subnet and security groups, Multi-AZ and Availability Zone do not. The tags the source instance had when the snapshot was taken are added unless the request has tags. Another engine, a smaller AllocatedStorage, AllocatedStorage for SQL Server, DBName for an engine other than Oracle and SQL Server, AvailabilityZone with MultiAZ true and DBClusterSnapshotIdentifier are refused with InvalidParameterValue. Snapshot identifiers are 1 to 255 letters, digits or hyphens, start with a letter, neither end with a hyphen nor contain two consecutive hyphens, and are stored in lowercase; a Region holds at most 100 (Quotas and constraints for Amazon RDS; SnapshotQuotaExceeded). DescribeDBSnapshots filters by DBInstanceIdentifier (whether or not that instance still exists), DBSnapshotIdentifier and SnapshotType (only manual snapshots exist, so automated, shared, public and awsbackup list nothing), accepts IncludeShared and IncludePublic and filters by DbiResourceId. DeleteDBSnapshot needs an available snapshot. ModifyDBSnapshot, the snapshot attributes, exports and automated backups return UnknownOperationException with HTTP 501. IAM: DescribeDBSnapshots checks its action on the snapshots of the Region, every other operation its own action on each instance, snapshot and group it names, rds:AddTagsToResource when the request has tags, and rds:CreateDBSnapshot on the instance and the snapshot when a stop or a delete takes one.",
		"DocumentDB and Neptune lifecycle: a DB cluster and a DB instance created with Engine docdb or neptune have a status evaluated on every read against the engine clock, with no background work: creating for 3 seconds after creation (a simulator choice, not an AWS duration), then available. Such an instance must name an existing DB cluster of its own engine in DBClusterIdentifier (InvalidParameterValue without it, DBClusterNotFoundFault for a missing one, InvalidParameterValue for a cluster of another engine), no instance of another engine may name the cluster, and a cluster holds at most 16 instances (one primary and the 15 replicas both guides document; InstanceQuotaExceeded). A Neptune instance needs rds:CreateDBInstance on the cluster as well as on the instance. DescribeDBClusters lists the instances that name the cluster as DBClusterMembers, oldest first, the oldest as the writer; the responses of writes list no members and report the record's own status. StopDBCluster needs an available cluster (InvalidDBClusterStateFault) with at least one available instance (InvalidDBInstanceState); the cluster and its instances are stopping for 3 seconds, then stopped, and seven days after stopping is complete they start again on their own (starting for 3 seconds, then available), as both stop and start guides document. StartDBCluster needs a stopped cluster and makes it starting for 3 seconds, then available. While a cluster is stopping, stopped or starting, its instances cannot be added, modified or deleted and the cluster cannot be modified, snapshotted or deleted (InvalidDBClusterStateFault). ModifyDBCluster needs an available cluster and ModifyDBInstance an available instance (InvalidDBInstanceState); the EngineVersion of either cannot be changed (InvalidParameterValue): upgrades are not simulated. Modifications are saved at once with no modifying period. DeleteDBCluster needs an available cluster without instances (InvalidDBClusterStateFault). The engine version, instance class and other settings are stored without being checked against AWS offerings.",
		"DocumentDB clusters and MongoDB clients: while a docdb cluster under the lifecycle has an instance and is not stopping or stopped, it has a TLS port on 127.0.0.1 only (local ports, standalone simulator with authentication). DescribeDBClusters returns it as Endpoint and Port, and DescribeDBInstances as the Endpoint of the writer, while the cluster and one of its instances are available. No ReaderEndpoint and no endpoint of a replica is returned, because the port also takes writes; a Neptune cluster has no port. Clients sign in with SCRAM-SHA-256 (not SCRAM-SHA-1), with an access key ID of the simulator as the user name and its secret access key as the password, and need rds:ModifyDBCluster on the cluster ARN (a simulator choice: AWS has no IAM action for connections with a password, and this action can set the password of the primary user there). The credential and the policy are checked again for each command, and nothing about the password is stored. EngineVersion 3.6, 4.0, 5.0 and 8.0 (and none, as 8.0.2) announce the wire versions 6, 7, 13 and 25, which MongoDB gave to its releases; another version has no port, and what DocumentDB itself answers was not checked.",
		"DocumentDB commands: OP_MSG without compression, and OP_QUERY for hello and isMaster, with hello, isMaster, ping, buildInfo, saslStart, saslContinue, endSessions, find, getMore, killCursors, count, distinct, aggregate ($match, $sort, $skip, $limit, $project, $group, $count), insert, update, delete, findAndModify, create, drop, dropDatabase, listCollections, listDatabases, createIndexes, listIndexes and dropIndexes. Unique indexes are enforced; other indexes are listed and change no result. Every other command, stage, operator or option is refused with an error code of the developer guide, among them transactions, change streams, text search, collation, $where, $expr, $lookup, positional updates, TTL, partial, text, hashed and geospatial indexes, and commands for users. Retryable writes work from 8.0.2 on and answer error 301 before. Documents outlive a restart and a stop and are deleted with their cluster. Simulator limits: 1 MiB per document, 4 MiB per message, 1000 writes per batch, 10000 documents and 16 MiB per cluster (40000 and 64 MiB in all clusters) with the keys of unique indexes and 64 bytes for each key, 200 collections, 1000 indexes (each with a definition of at most 4096 bytes) and 30 cursors per cluster, 32 MiB for all cursors, and 64 MiB of work and 2 seconds per command (error 39; the command then changes nothing).",
		"DocumentDB and Neptune cluster snapshots: CreateDBClusterSnapshot stores the configuration of an available docdb or neptune cluster under the lifecycle (InvalidDBClusterStateFault otherwise, which every DB cluster outside the Aurora, DocumentDB and Neptune lifecycles always gets because it stays creating) as a manual snapshot that is creating for 3 seconds, then available; DeleteDBCluster with FinalDBSnapshotIdentifier stores one in the same transaction as the delete, and a failed snapshot leaves the cluster in place. A cluster with CopyTagsToSnapshot true gives its tags to a snapshot whose request has no tags; a request with at least one tag copies none, as the Neptune user guide states. The snapshot of a neptune cluster holds its configuration and no data: RestoreDBClusterFromSnapshot and CopyDBClusterSnapshot answer InvalidDBClusterSnapshotStateFault for it. The snapshot of a docdb cluster also holds its collections, documents and indexes, copied in the transaction that stores the snapshot and deleted with it; all snapshots together hold at most 40,000 documents and 64 MiB of them (simulator limits; SnapshotQuotaExceeded). The snapshot attribute operations return UnknownOperationException with HTTP 501. Snapshot identifiers are 1 to 63 letters, digits or hyphens (FinalDBSnapshotIdentifier 1 to 255, as the DeleteDBCluster reference states), start with a letter, neither end with a hyphen nor contain two consecutive hyphens, and are stored in lowercase; a Region holds at most 100 manual cluster snapshots (the Amazon DocumentDB quotas page and the Amazon RDS limits that Neptune shares; SnapshotQuotaExceeded), and a duplicate identifier is DBClusterSnapshotAlreadyExistsFault. Snapshots outlive their cluster. RestoreDBClusterToPointInTime creates a new docdb cluster, without an instance, with the documents that another available docdb cluster has when the request is served, and its settings except tags and those of the request; the cluster parameter group, security groups, StorageType, CopyTagsToSnapshot, IAM database authentication and monitoring get their defaults unless the request states them. The simulator keeps no earlier state: UseLatestRestorableTime must be true and RestoreToTime is refused (InvalidParameterValue), as are KmsKeyId and a source of another engine. RestoreType full-copy and copy-on-write give the same result, but copy-on-write needs a source with an instance (InvalidDBClusterStateFault). It checks rds:RestoreDBClusterToPointInTime on the new cluster, the source and each named subnet, cluster parameter and option group, rds:AddTagsToResource with tags and iam:PassRole on MonitoringRoleArn. DescribeDBClusterSnapshots filters by DBClusterIdentifier (whether or not that cluster still exists) or names one DBClusterSnapshotIdentifier, not both (InvalidParameterValue), filters SnapshotType automated, manual, shared or public (only manual snapshots exist, so the others list nothing), accepts IncludeShared and IncludePublic (no snapshot is shared or public), refuses DbClusterResourceId and pages with MaxRecords 20 to 100 and Marker. DeleteDBClusterSnapshot needs an available snapshot (InvalidDBClusterSnapshotStateFault). IAM: CreateDBClusterSnapshot checks rds:CreateDBClusterSnapshot on the cluster and the snapshot ARN, and rds:AddTagsToResource on the snapshot when it carries tags; DeleteDBCluster with a final snapshot checks rds:DeleteDBCluster on the cluster and the snapshot and rds:CreateDBClusterSnapshot on both; StartDBCluster, StopDBCluster and DeleteDBClusterSnapshot check their own action on the cluster or snapshot ARN; every check comes before anything is read.",
		"DocumentDB and Neptune records stored by an earlier release carry no lifecycle: they keep their stored status (creating), are never promoted to available, list no DBClusterMembers, cannot be stopped or snapshotted (InvalidDBClusterStateFault), and stay removable under the earlier rules (SkipFinalSnapshot true). An instance of this kind that names a cluster created later is listed as its member and is never available. A record whose stored lifecycle cannot be read answers InternalFailure with HTTP 500 and is left unchanged.",
		"Aurora lifecycle: a DB cluster created with Engine aurora-mysql or aurora-postgresql needs MasterUsername (1 to 16 letters or numbers, first a letter), accepts EngineMode provisioned only (stored as provisioned when omitted; serverless, global, multimaster and parallelquery are refused) and reports HttpEndpointEnabled false unless EnableHttpEndpoint is true. Its status, and that of an Aurora DB instance, is evaluated on every read against the engine clock with no background work: creating for 3 seconds after creation (a simulator choice, not an AWS duration), then available. An Aurora DB instance must name an existing Aurora DB cluster of the same engine in DBClusterIdentifier (InvalidParameterValue without it or for another engine, DBClusterNotFoundFault for a missing one), and CreateDBInstance then also checks rds:CreateDBInstance on that cluster ARN, as the service authorization reference lists the cluster resource for it; no instance of another engine may name an Aurora DB cluster, and a cluster holds at most 16 instances (one writer and the 15 Aurora Replicas of Replication with Amazon Aurora; InstanceQuotaExceeded). DescribeDBClusters lists the Aurora instances that name the cluster as DBClusterMembers, oldest first and the oldest as the writer; responses of writes list no members. ModifyDBCluster needs an available cluster (InvalidDBClusterStateFault) and ModifyDBInstance an available instance (InvalidDBInstanceState); EngineVersion of either cannot be changed (InvalidParameterValue), because upgrades and their documented paths are not simulated. EnableHttpEndpoint true at create or modify needs an EngineVersion the RDS Data API supports (Aurora PostgreSQL 13.11, 14.8, 15.3, 16.1, 17.4, 18.3 or later minors of those majors, Aurora MySQL 8.0.mysql_aurora.3.07 or later, or an omitted version); other engine versions are stored without being checked against AWS offerings. DeleteDBCluster refuses a cluster that still has DB instances with InvalidDBClusterStateFault (\"Cluster cannot be deleted, it still contains DB instances in non-deleting state.\") and deletes the cluster's local SQL data of the RDS Data API in the same transaction. With FinalDBSnapshotIdentifier the cluster must be available, and the final snapshot is stored with the SQL data in that transaction too: when it cannot be stored (DBClusterSnapshotAlreadyExistsFault, SnapshotQuotaExceeded) or the KmsKeyId of the cluster is not a usable key (KMSKeyNotAccessibleFault) the cluster and its data stay; SkipFinalSnapshot true deletes it in any case. At most 40 DB clusters and 40 DB instances per Region match the Quotas for Amazon Aurora page.",
		"Aurora DB cluster snapshots: CreateDBClusterSnapshot stores an available Aurora DB cluster under the lifecycle as a manual snapshot that is creating for 3 seconds (PercentProgress 0), then available (PercentProgress 100): its configuration (engine, engine mode and version, master user name, cluster creation time, encryption and storage settings) and every table and row that the RDS Data API keeps for it, as they are when the request is served. A cluster with CopyTagsToSnapshot true gives its tags to a snapshot whose request has no tags. A DocumentDB or Neptune cluster follows the rules above, and any other DB cluster answers InvalidDBClusterStateFault. The SQL data of a snapshot is stored with its size and SHA-256 and is deleted with the snapshot. One snapshot holds at most 8 MiB of row data and all DB cluster snapshots of the simulator together at most 64 MiB (simulator limits; SnapshotQuotaExceeded).",
		"RestoreDBClusterFromSnapshot creates a new Aurora or DocumentDB cluster, which follows the lifecycle, from an available snapshot that holds SQL data or documents. The tables or documents, the master user name, the database name, the engine version, the backup retention period and the encryption settings come from the snapshot; the parameter, option, subnet and security groups, tags, Availability Zones, storage type, IAM database authentication and CopyTagsToSnapshot are those of the request. The cluster has no DB instance: create one with CreateDBInstance before MongoDB clients read the documents. The Data API of an Aurora cluster is disabled, because the request has no member for it: also set EnableHttpEndpoint with ModifyDBCluster before ExecuteStatement reads the data. Another Engine, EngineVersion or DatabaseName than that of the snapshot, KmsKeyId, Port and the members CreateDBCluster refuses are refused with InvalidParameterValue. CopyDBClusterSnapshot copies an available snapshot with its data within the Region and account, with its tags when CopyTags is true; KmsKeyId and PreSignedUrl are refused with InvalidParameterValue. Both take the name or the ARN of a DB cluster snapshot of this Region and account (InvalidParameterValue for another ARN, such as that of a DB snapshot; DBClusterSnapshotNotFoundFault for a missing one). Both answer InvalidDBClusterSnapshotStateFault for a snapshot that is not available, for one without data (stored by an earlier release, or of a Neptune cluster) and for one whose stored SQL data no longer matches its SHA-256. A restore that brings the documents of all docdb clusters over 40,000 or 64 MiB answers StorageQuotaExceeded. StorageEncrypted and KmsKeyId are settings only: the simulator encrypts no SQL data and no documents. A snapshot that names a KmsKeyId is copied and restored, and a final snapshot of a cluster that names one is taken, only while that key ID, key ARN, alias or alias ARN leads to an enabled KMS key of the Region (KMSKeyNotAccessibleFault otherwise); alias/aws/rds, the AWS managed key, is always usable. CreateDBCluster and CreateDBClusterSnapshot do not check the key. The snapshot attribute operations, exports and copies between Regions are not implemented. IAM: the restore checks rds:RestoreDBClusterFromSnapshot on the new cluster, the snapshot and each named subnet, cluster parameter and option group, rds:AddTagsToResource with tags and iam:PassRole on MonitoringRoleArn; the copy checks rds:CopyDBClusterSnapshot on both snapshots and rds:AddTagsToResource with tags.",
		"Aurora DB cluster snapshot names and lists: Snapshot identifiers are 1 to 63 letters, digits or hyphens, start with a letter, neither end with a hyphen nor contain two consecutive hyphens, and are stored in lowercase; a duplicate is DBClusterSnapshotAlreadyExistsFault and a Region holds at most 100 manual DB cluster snapshots (Quotas for Amazon Aurora; SnapshotQuotaExceeded). Snapshots outlive their cluster until DeleteDBClusterSnapshot, which needs an available snapshot (InvalidDBClusterSnapshotStateFault). DescribeDBClusterSnapshots filters by DBClusterIdentifier or names one DBClusterSnapshotIdentifier, not both (InvalidParameterValue), filters SnapshotType (only manual snapshots exist, so automated, shared and public list nothing), accepts IncludeShared and IncludePublic (nothing is shared or public), refuses DbClusterResourceId and pages with MaxRecords 20 to 100 and Marker. IAM: CreateDBClusterSnapshot checks rds:CreateDBClusterSnapshot on the cluster and the snapshot ARN, and rds:AddTagsToResource on the snapshot when it carries tags, before anything is read.",
		"Aurora records stored by an earlier release carry no lifecycle: they keep their stored status (creating), list no DBClusterMembers, take no new instances or snapshots (InvalidDBClusterStateFault), are refused by the RDS Data API (InvalidResourceStateException) and stay modifiable and removable under the earlier rules. A record whose stored lifecycle cannot be read answers InternalFailure with HTTP 500 and is left unchanged.",
		"In the default metadata-only mode, references to configuration groups are stored by name and not checked, because the engine cannot resolve a name held inside a nested member: the DB parameter group, option group, DB subnet group and VPC security group of a DB instance and the DB cluster parameter group, DB subnet group, option group and VPC security groups of a DB cluster need not exist, a group in use can be deleted, and a DB instance reports the configuration names with no VPC, subnets or Availability Zones. Group attachment here does not mean runtime settings were applied: DB instances with native RDS engines omit ParameterApplyStatus and option group Status, including for older stored records. Security group status remains active. The shared Aurora, Neptune and DocumentDB descriptions are unchanged. DB parameter group, option group and DB subnet group names given to an instance or cluster may also contain periods, so default.mysql8.0 is accepted.",
		"DB parameter values: ModifyDBParameterGroup stores the value and the ApplyMethod of 1 to 20 parameters in one request, ResetDBParameterGroup forgets those it names or, without a list or with ResetAllParameters true, all of them, and DescribeDBParameters returns only the values that ModifyDBParameterGroup set, by name, each with Source user and a Description that says so. The simulator has no list of the parameters, default values, data types or apply types of an engine: an unchanged group therefore lists nothing, Source system and engine-default are refused with InvalidParameterValue, names and values are stored without checking that the engine has them, and pending-reboot is not required for a static parameter. No value is applied to any database, Aurora, DocumentDB and Neptune included, and ParameterApplyStatus never changes. Resetting an unknown or unchanged parameter changes nothing. Simulator limits: 200 changed parameters in a group, names of 1 to 255 and values of at most 2048 characters. Each operation checks its own action on the group. DB cluster parameter values, CopyDBParameterGroup, option values (ModifyOptionGroup) and DescribeOptionGroupOptions are not implemented. Default parameter, option and subnet groups are not pre-created, and parameter group families, major engine versions and subnet IDs are stored without checking that they exist.",
		"In the default metadata-only mode, a subnet group needs 2 to 20 distinct subnet-xxxxxxxx or subnet-xxxxxxxxxxxxxxxxx IDs and is not checked for Availability Zone coverage; it reports no VPC, Availability Zone, Outpost, status or network type. DB subnet group and DB (cluster) parameter group names are stored in lowercase as documented, \"default\" subnet groups are refused, and option groups accept only the documented EngineName values.",
		"Deletion protection: a DB instance or a DB cluster of any engine with DeletionProtection true cannot be deleted (InvalidParameterCombination, HTTP 400: the API reference names no error for it, so this is the common error that callers of AWS report) until ModifyDBInstance or ModifyDBCluster sets it to false. The check is part of the delete itself, before a final snapshot is kept and before the local PostgreSQL process of an instance is stopped. DeletionProtection true is refused for an instance of a DB cluster (InvalidParameterValue), because the cluster holds the setting; the instances of a protected cluster can be deleted, as the user guides state. A restored instance or cluster is not protected unless the request says so. AWS CloudFormation provisions no RDS resource here, so no stack holds or deletes one.",
		"Renaming a DB instance: ModifyDBInstance with NewDBInstanceIdentifier needs ApplyImmediately true, because the simulator has no maintenance window in which AWS would rename it otherwise. The identifier and the ARN change together, the old name is free at once, and a used name is DBInstanceAlreadyExists. Tags, settings, DbiResourceId and the role in the DB cluster stay. DB snapshots stay too and keep the DBInstanceIdentifier they were taken from; DbiResourceId, which an instance gets at creation and gives to its snapshots, leads to them (records of an earlier release have none). An Aurora, DocumentDB or Neptune instance must be available and is rebooting for 3 seconds; another instance keeps its status. A stopped instance and the instance that runs the local PostgreSQL process are not renamed (InvalidDBInstanceState). It checks rds:ModifyDBInstance on the old and on the new ARN (the second is a simulator choice).",
		"Filters: DescribeDBInstances takes db-cluster-id, db-instance-id, dbi-resource-id and engine; DescribeDBClusters db-cluster-id and engine; DescribeDBSnapshots db-instance-id, db-snapshot-id, dbi-resource-id, snapshot-type and engine; DescribeDBClusterSnapshots db-cluster-id, db-cluster-snapshot-id, snapshot-type and engine; DescribeDBParameters parameter-name. A record must match every filter with one of its values; values are case-sensitive and have no wildcards, and db-instance-id and db-cluster-id also take the ARN. Other filters (domain, clone-group-id and db-cluster-resource-id are documented, but no record has them) are refused with InvalidParameterValue.",
		"DescribeEvents lists what the operations of this simulator did to DB instances, DB clusters, their manual snapshots and DB parameter groups, oldest first. Messages and categories are those of Amazon RDS event categories and event messages: RDS-EVENT-0003 to 0006, 0037, 0040 to 0043, 0074, 0075, 0087, 0150, 0151, 0153, 0154, 0170 and 0171. An operation without a text of its own there stores no event: a settings change (a rename gives the events of its reboot), a parameter reset, a snapshot copy, the deletion of a DB cluster snapshot and that of a DB cluster outside the Aurora, DocumentDB and Neptune lifecycles. An instance or a cluster outside these lifecycles is never created or started completely, so no event says that it was. An event that ends a transition appears when the simulator clock reaches it. The interval is the last 60 minutes unless StartTime, EndTime or Duration (1 to 20160 minutes, not with StartTime) states another one, and never goes back more than 14 days. A Region keeps at most 1000 events (a simulator limit; the oldest go first) and none older than 14 days. SourceIdentifier needs SourceType, EventCategories selects categories, and a non-empty Filters is refused. Events keep the name and the ARN that the resource had. Records of an earlier release have no earlier events. It checks rds:DescribeEvents on *. DescribeEventCategories and event subscriptions are not implemented.",
		"The Describe operations of subnet, parameter and option groups and ListTagsForResource refuse a non-empty Filters list (an empty one means no filter), Describe operations accept MaxRecords from 20 to 100 and fail with the operation's not-found fault for an unknown name, and DescribeOptionGroups refuses OptionGroupName together with EngineName or MajorEngineVersion. Tag keys are 1 to 128 and values at most 256 characters of letters, digits, spaces and _.:/=+-@, and neither may start with aws: or rds:. Tag operations on an unknown ARN fail with DBInstanceNotFound, the first not-found fault the official tag operations model.",
		"The optional --rds-private-postgres-topology setting validates qualifying standalone private PostgreSQL references against native EC2 topology. A separate --rds-owned-postgres-config option can admit one pinned PostgreSQL 15.20 workload on non-root Linux/amd64 with private persistent state and work directories. Only a qualifying authorized new DB instance generation can start that private process; authorized mutations retire it. Its fixed internal SCRAM-authenticated SQL probe does not add an RDS SQL API, published endpoint or port, caller credentials, guest connectivity, console controls, or a readiness claim: the RDS response remains creating. Default startup and topology validation alone start no database. The earlier host-only SQL and programmatic ownership checks are recorded in #531 and #543. A one-time managed Linux/amd64 trial of the #563 CLI at commit c2c07669 observed the private PostgreSQL child and its SQLite ownership record after native creation, their removal after authorized deletion, and clean CLI shutdown. Successful startup requires the fixed probe. The trial did not capture SQL traffic or exercise a guest connection. See the validation record in https://github.com/susumutomita/TenkaCloudSimulator/pull/648. The instance that runs this process refuses every DB snapshot (InvalidDBInstanceState), because its data cannot be saved; StopDBInstance stops the process, StartDBInstance does not start it again, and a restored instance never starts one. See docs/design/rds-owned-workload.md and docs/design/rds-owned-generation.md for prerequisites and limits.",
		"Amazon Aurora, Amazon Neptune and Amazon DocumentDB are managed through this same RDS API (Version 2014-10-31, signing name rds, rds: IAM actions, rds ARNs), and the boto3 neptune and docdb clients and the rds client with Aurora engines were run against these operations. Only configuration and records are served, not the products: no Aurora or Neptune database or endpoint and no global cluster exists (MongoDB clients can use DocumentDB clusters within the bounds above, and the RDS Data API serves the local SQL subset of the rds-data model on Aurora DB clusters, whose tables a DB cluster snapshot holds), no engine runs for a DB cluster or DB instance (except the PostgreSQL instance of an AWS CloudFormation stack with a virtual machine), and no SQL, Gremlin, SPARQL or openCypher data plane exists. The neptune client can use 34 of the 44 operations and the docdb client 28: neither model has option groups, DB snapshots, StopDBInstance or StartDBInstance, and DocumentDB has no DB parameter groups. Parameter group families such as aurora-mysql8.0, neptune1.3 and docdb5.0 are stored without being checked. Responses omit SubnetOutpost, which the neptune and docdb models lack, and SupportedNetworkTypes, which the neptune model lacks. The RDS rules apply to every client: subnet group names must start with a letter although the neptune and docdb models do not say so, and tag keys and values may contain : and @, which the neptune and docdb models do not list.",
	},
}

var (
	rdsSubnetGroupPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._ -]{0,254}$`)
	rdsGroupPattern       = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]{0,254}$`)
	rdsSubnetPattern      = regexp.MustCompile(`^subnet-(?:[0-9a-f]{8}|[0-9a-f]{17})$`)
	rdsEngines            = []string{"db2-ae", "db2-se", "mariadb", "mysql", "oracle-ee", "oracle-ee-cdb", "oracle-se2", "oracle-se2-cdb", "postgres", "sqlserver-ee", "sqlserver-se", "sqlserver-ex", "sqlserver-web"}
)

// lowerMember stores a name in lowercase, as RDS documents for these names.
func lowerMember(input map[string]any, member string) {
	if name, ok := input[member].(string); ok {
		input[member] = strings.ToLower(name)
	}
}

func rdsLower(member string) func(map[string]any) error {
	return func(input map[string]any) error {
		lowerMember(input, member)
		return nil
	}
}

// rdsNoFilters drops an empty Filters list, which botocore sends as
// "Filters=" for Filters=[] and which selects nothing; a non-empty list is
// refused later as an unsupported member.
func rdsNoFilters(input map[string]any) error {
	if filters, ok := input["Filters"].([]any); ok && len(filters) == 0 {
		delete(input, "Filters")
	}
	return nil
}

func rdsDescribe(member string) func(map[string]any) error {
	return func(input map[string]any) error {
		_ = rdsNoFilters(input)
		lowerMember(input, member)
		return rdsMaxRecords(input)
	}
}

func rdsMaxRecords(input map[string]any) error {
	if n, ok := input["MaxRecords"].(int64); ok && (n < 20 || n > 100) {
		return invalid("MaxRecords must be from 20 to 100.")
	}
	return nil
}

func rdsDescribeOptionGroups(input map[string]any) error {
	_ = rdsNoFilters(input)
	if _, named := input["OptionGroupName"]; named {
		_, engine := input["EngineName"]
		_, major := input["MajorEngineVersion"]
		if engine || major {
			return invalid("OptionGroupName cannot be used together with EngineName or MajorEngineVersion.")
		}
	}
	if _, major := input["MajorEngineVersion"]; major {
		if _, engine := input["EngineName"]; !engine {
			return invalid("MajorEngineVersion can be used only together with EngineName.")
		}
	}
	return rdsMaxRecords(input)
}

// rdsGroupName applies the documented parameter and option group name rules.
func rdsGroupName(name string) error {
	if !rdsGroupPattern.MatchString(name) || strings.HasSuffix(name, "-") || strings.Contains(name, "--") {
		return invalid("Group names are 1 to 255 letters, digits or hyphens, start with a letter and contain no trailing or consecutive hyphens.")
	}
	return nil
}

// rdsCreateGroup stores a parameter group name in lowercase; named rules
// apply where RDS documents them (DB parameter groups, not cluster ones).
func rdsCreateGroup(member string, rules bool) func(map[string]any) error {
	return func(input map[string]any) error {
		if name, _ := input[member].(string); rules {
			if err := rdsGroupName(name); err != nil {
				return err
			}
		}
		lowerMember(input, member)
		return rdsTags(input)
	}
}

func rdsCreateOptionGroup(input map[string]any) error {
	name, _ := input["OptionGroupName"].(string)
	if err := rdsGroupName(name); err != nil {
		return err
	}
	engine, _ := input["EngineName"].(string)
	if !slices.Contains(rdsEngines, engine) {
		return invalid("EngineName must be one of %s.", strings.Join(rdsEngines, ", "))
	}
	return rdsTags(input)
}

func rdsSubnetGroupName(input map[string]any) error {
	name, _ := input["DBSubnetGroupName"].(string)
	if strings.EqualFold(name, "default") {
		return invalid("The default DB subnet group cannot be created or modified.")
	}
	if !rdsSubnetGroupPattern.MatchString(name) {
		return invalid("DB subnet group names are at most 255 letters, digits, periods, underscores, spaces or hyphens and start with a letter.")
	}
	lowerMember(input, "DBSubnetGroupName")
	return nil
}

func rdsCreateSubnetGroup(input map[string]any) error {
	if err := rdsSubnetGroupName(input); err != nil {
		return err
	}
	if err := rdsSubnets(input); err != nil {
		return err
	}
	return rdsTags(input)
}

func rdsModifySubnetGroup(input map[string]any) error {
	if name, _ := input["DBSubnetGroupName"].(string); strings.EqualFold(name, "default") {
		return invalid("The default DB subnet group cannot be created or modified.")
	}
	lowerMember(input, "DBSubnetGroupName")
	return rdsSubnets(input)
}

// rdsSubnets stores the requested subnet IDs as the official Subnets list.
func rdsSubnets(input map[string]any) error {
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
	if len(subnets) < 2 {
		return Failure("DBSubnetGroupDoesNotCoverEnoughAZs", "A DB subnet group needs subnets in at least two Availability Zones; the simulator requires two distinct subnet IDs and does not resolve their zones.")
	}
	if len(subnets) > 20 {
		return Failure("DBSubnetQuotaExceededFault", "A DB subnet group holds at most 20 subnets.")
	}
	delete(input, "SubnetIds")
	input["Subnets"] = subnets
	return nil
}

// rdsTags applies the documented tag rules: keys of 1 to 128 and values of
// at most 256 characters from the documented set, neither prefixed with
// aws: or rds:. The documented pattern also admits an empty value.
func rdsTags(input map[string]any) error {
	tags, _ := input["Tags"].([]any)
	for _, tag := range tags {
		pair := tag.(map[string]any)
		key, ok := pair["Key"].(string)
		value, _ := pair["Value"].(string)
		if !ok || !rdsTagText(key, 1, 128) || !rdsTagText(value, 0, 256) {
			return invalid("Tag keys are 1 to 128 and values at most 256 letters, digits, spaces or _.:/=+-@, and neither may start with aws: or rds:.")
		}
	}
	return nil
}

var rdsTagPattern = regexp.MustCompile(`^[\p{L}\p{Z}\p{N}_.:/=+\-@]*$`)

func rdsTagText(text string, least, most int) bool {
	lower := strings.ToLower(text)
	n := utf8.RuneCountInString(text)
	return n >= least && n <= most && rdsTagPattern.MatchString(text) && !strings.HasPrefix(lower, "aws:") && !strings.HasPrefix(lower, "rds:")
}

// DB instance and DB cluster records. They hold the settings a request names
// and nothing that a running database would report.

var (
	// rdsIdentifierPattern is the documented DB instance and DB cluster
	// identifier rule: 1 to 63 letters, digits or hyphens, first a letter.
	rdsIdentifierPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]{0,62}$`)
	// rdsReferencePattern admits periods so that default.mysql8.0 and default:mysql-8-0 style names
	// of groups that are not pre-created can still be referenced.
	rdsReferencePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9.:-]{0,254}$`)
	rdsSecurityPattern  = regexp.MustCompile(`^sg-(?:[0-9a-f]{8}|[0-9a-f]{17})$`)

	rdsInstanceEngines = []string{"aurora-mysql", "aurora-postgresql", "db2-ae", "db2-se", "docdb", "mariadb", "mysql", "neptune", "oracle-ee", "oracle-ee-cdb",
		"oracle-se2", "oracle-se2-cdb", "postgres", "sqlserver-ee", "sqlserver-ex", "sqlserver-se", "sqlserver-web"}
	rdsClusterEngines = []string{"aurora-mysql", "aurora-postgresql", "docdb", "mysql", "neptune", "postgres"}
	rdsEngineModes    = []string{"global", "multimaster", "parallelquery", "provisioned", "serverless"}

	// rdsInstanceAliases and rdsClusterAliases map request members onto the
	// differently named members of the official descriptions.
	rdsInstanceAliases = map[string]string{
		"NewDBInstanceIdentifier":         "DBInstanceIdentifier",
		"EnableIAMDatabaseAuthentication": "IAMDatabaseAuthenticationEnabled",
		"EnablePerformanceInsights":       "PerformanceInsightsEnabled",
		"EnableCloudwatchLogsExports":     "EnabledCloudwatchLogsExports",
		"EnableCustomerOwnedIp":           "CustomerOwnedIpEnabled",
	}
	rdsClusterAliases = map[string]string{
		"DBClusterParameterGroupName":     "DBClusterParameterGroup",
		"DBSubnetGroupName":               "DBSubnetGroup",
		"EnableIAMDatabaseAuthentication": "IAMDatabaseAuthenticationEnabled",
		"EnableCloudwatchLogsExports":     "EnabledCloudwatchLogsExports",
		"EnableHttpEndpoint":              "HttpEndpointEnabled",
		"EnablePerformanceInsights":       "PerformanceInsightsEnabled",
		"ScalingConfiguration":            "ScalingConfigurationInfo",
	}

	// rdsInstanceFields and rdsClusterFields are the members a modification
	// may change, named as the modify request names them after Check has
	// turned group names into the official membership members.
	rdsInstanceFields = []string{"AllocatedStorage", "DBInstanceClass", "DBSubnetGroup", "VpcSecurityGroups", "DBParameterGroups", "BackupRetentionPeriod",
		"PreferredBackupWindow", "PreferredMaintenanceWindow", "MultiAZ", "EngineVersion", "AutoMinorVersionUpgrade", "LicenseModel", "Iops", "StorageThroughput",
		"OptionGroupMemberships", "StorageType", "CACertificateIdentifier", "CopyTagsToSnapshot", "MonitoringInterval", "PubliclyAccessible", "MonitoringRoleArn",
		"PromotionTier", "EnableIAMDatabaseAuthentication", "DatabaseInsightsMode", "EnablePerformanceInsights", "PerformanceInsightsKMSKeyId",
		"PerformanceInsightsRetentionPeriod", "ProcessorFeatures", "DeletionProtection", "MaxAllocatedStorage", "EnableCustomerOwnedIp", "NetworkType",
		"MultiTenant", "DedicatedLogVolume", "NewDBInstanceIdentifier"}
	rdsClusterFields = []string{"BackupRetentionPeriod", "DBClusterParameterGroupName", "VpcSecurityGroups", "DBClusterOptionGroupMemberships", "PreferredBackupWindow",
		"PreferredMaintenanceWindow", "EnableIAMDatabaseAuthentication", "BacktrackWindow", "EngineVersion", "DeletionProtection", "EnableHttpEndpoint",
		"CopyTagsToSnapshot", "DBClusterInstanceClass", "AllocatedStorage", "StorageType", "Iops", "AutoMinorVersionUpgrade", "NetworkType",
		"ServerlessV2ScalingConfiguration", "ScalingConfiguration", "MonitoringInterval", "MonitoringRoleArn", "DatabaseInsightsMode", "EnablePerformanceInsights",
		"PerformanceInsightsKMSKeyId", "PerformanceInsightsRetentionPeriod"}

	rdsCredentialMembers = []string{"MasterUserPassword", "TdeCredentialPassword", "TdeCredentialArn", "ManageMasterUserPassword", "RotateMasterUserPassword",
		"MasterUserSecretKmsKeyId", "DomainAuthSecretArn", "PreSignedUrl"}
	rdsListenerMembers   = []string{"Port", "DBPortNumber"}
	rdsUnsimulatedMember = []string{"Domain", "DomainFqdn", "DomainOu", "DomainDnsIps", "DomainIAMRoleName", "DisableDomain", "DBSecurityGroups",
		"NewDBClusterIdentifier", "ReplicationSourceIdentifier", "GlobalClusterIdentifier", "CloudwatchLogsExportConfiguration",
		"RdsCustomClusterConfiguration", "EnableGlobalWriteForwarding", "EnableLocalWriteForwarding", "EnableLimitlessDatabase", "ReplicaMode", "AutomationMode"}
)

// rdsRefuseMembers rejects members the bounded records cannot honour. A
// credential is refused rather than accepted and dropped, so nothing the
// caller believes is stored is lost silently.
func rdsRefuseMembers(input map[string]any) error {
	for _, member := range rdsCredentialMembers {
		if _, ok := input[member]; ok {
			return invalid("The RDS API never stores caller-supplied passwords, tokens or secrets: omit %s and create the record without one.", member)
		}
	}
	for _, member := range rdsListenerMembers {
		if _, ok := input[member]; ok {
			return invalid("%s configures a network listener. The RDS API exposes no configurable listener, so no port is stored.", member)
		}
	}
	for _, member := range rdsUnsimulatedMember {
		if _, ok := input[member]; ok {
			return invalid("%s is not supported by the simulator: it needs a resource or behavior the stored record does not provide.", member)
		}
	}
	return nil
}

func rdsIdentifier(input map[string]any, member string) error {
	name, _ := input[member].(string)
	if !rdsIdentifierPattern.MatchString(name) || strings.HasSuffix(name, "-") || strings.Contains(name, "--") {
		return invalid("%s must be 1 to 63 letters, digits or hyphens, start with a letter and neither end with a hyphen nor contain two consecutive hyphens.", member)
	}
	lowerMember(input, member)
	return nil
}

func rdsEngine(input map[string]any, allowed []string) error {
	if engine, ok := input["Engine"].(string); ok && !slices.Contains(allowed, engine) {
		return invalid("Engine must be one of %s.", strings.Join(allowed, ", "))
	}
	return nil
}

// rdsSettings applies the documented ranges of settings both records hold.
func rdsSettings(input map[string]any) error {
	for member, bounds := range map[string][2]int64{"BackupRetentionPeriod": {0, 35}, "PromotionTier": {0, 15}} {
		if n, ok := input[member].(int64); ok && (n < bounds[0] || n > bounds[1]) {
			return invalid("%s must be from %d to %d.", member, bounds[0], bounds[1])
		}
	}
	if n, ok := input["MonitoringInterval"].(int64); ok && !slices.Contains([]int64{0, 1, 5, 10, 15, 30, 60}, n) {
		return invalid("MonitoringInterval must be 0, 1, 5, 10, 15, 30 or 60.")
	}
	if mode, ok := input["EngineMode"].(string); ok && !slices.Contains(rdsEngineModes, mode) {
		return invalid("EngineMode must be one of %s.", strings.Join(rdsEngineModes, ", "))
	}
	return nil
}

// rdsReference turns a group name into the lowercase stored form.
func rdsReference(input map[string]any, member string, pattern *regexp.Regexp) (string, bool, error) {
	name, ok := input[member].(string)
	if !ok {
		return "", false, nil
	}
	if !pattern.MatchString(name) {
		return "", true, invalid("%s is not a valid group name.", member)
	}
	return strings.ToLower(name), true, nil
}

// rdsSecurityGroups stores VpcSecurityGroupIds as the official memberships.
func rdsSecurityGroups(input map[string]any) error {
	ids, ok := input["VpcSecurityGroupIds"].([]any)
	if !ok {
		return nil
	}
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
	return nil
}

// rdsInstanceReferences stores the group names of a DB instance as the
// official membership members of the DB instance description.
func rdsInstanceReferences(input map[string]any) error {
	if name, ok, err := rdsReference(input, "DBParameterGroupName", rdsReferencePattern); err != nil {
		return err
	} else if ok {
		delete(input, "DBParameterGroupName")
		input["DBParameterGroups"] = []any{map[string]any{"DBParameterGroupName": name, "ParameterApplyStatus": "in-sync"}}
	}
	if name, ok, err := rdsReference(input, "OptionGroupName", rdsReferencePattern); err != nil {
		return err
	} else if ok {
		delete(input, "OptionGroupName")
		input["OptionGroupMemberships"] = []any{map[string]any{"OptionGroupName": name, "Status": "in-sync"}}
	}
	if name, ok, err := rdsReference(input, "DBSubnetGroupName", rdsReferencePattern); err != nil {
		return err
	} else if ok {
		delete(input, "DBSubnetGroupName")
		input["DBSubnetGroup"] = map[string]any{"DBSubnetGroupName": name}
	}
	return rdsSecurityGroups(input)
}

// rdsOmitUnappliedInstanceGroupStatuses keeps the names of configured groups
// without claiming changes were applied to a working database. Existing
// Aurora, Neptune and DocumentDB compatibility records are outside this scope.
func rdsOmitUnappliedInstanceGroupStatuses(doc map[string]any) {
	switch engine, _ := doc["Engine"].(string); engine {
	case "", "aurora-mysql", "aurora-postgresql", "neptune", "docdb":
		return
	}
	for _, field := range [...]struct{ groups, status string }{
		{"DBParameterGroups", "ParameterApplyStatus"},
		{"OptionGroupMemberships", "Status"},
	} {
		groups, _ := doc[field.groups].([]any)
		var projected []any
		for i, value := range groups {
			group, _ := value.(map[string]any)
			if _, hasStatus := group[field.status]; !hasStatus {
				continue
			}
			if projected == nil {
				projected = slices.Clone(groups)
			}
			entry := maps.Clone(group)
			delete(entry, field.status)
			projected[i] = entry
		}
		if projected != nil {
			doc[field.groups] = projected
		}
	}
}

func rdsMergeInstanceGroupConfiguration(doc, _ map[string]any) error {
	rdsOmitUnappliedInstanceGroupStatuses(doc)
	return nil
}

// rdsClusterReferences stores the option group and security groups of a DB
// cluster as memberships; the two group names it also holds are aliased.
func rdsClusterReferences(input map[string]any) error {
	for _, member := range []string{"DBClusterParameterGroupName", "DBSubnetGroupName"} {
		if name, ok, err := rdsReference(input, member, rdsReferencePattern); err != nil {
			return err
		} else if ok {
			input[member] = name
		}
	}
	if name, ok, err := rdsReference(input, "OptionGroupName", rdsReferencePattern); err != nil {
		return err
	} else if ok {
		delete(input, "OptionGroupName")
		input["DBClusterOptionGroupMemberships"] = []any{map[string]any{"DBClusterOptionGroupName": name, "Status": "in-sync"}}
	}
	return rdsSecurityGroups(input)
}

func rdsCreateInstance(input map[string]any) error {
	if err := rdsRefuseMembers(input); err != nil {
		return err
	}
	if err := rdsIdentifier(input, "DBInstanceIdentifier"); err != nil {
		return err
	}
	lowerMember(input, "DBClusterIdentifier")
	if err := rdsEngine(input, rdsInstanceEngines); err != nil {
		return err
	}
	if err := rdsSettings(input); err != nil {
		return err
	}
	if protected, _ := input["DeletionProtection"].(bool); protected && rdsClusterInstance(input) {
		return rdsClusterProtection()
	}
	if err := rdsInstanceReferences(input); err != nil {
		return err
	}
	rdsOmitUnappliedInstanceGroupStatuses(input)
	return rdsTags(input)
}

func rdsModifyInstance(input map[string]any) error {
	if err := rdsRefuseMembers(input); err != nil {
		return err
	}
	lowerMember(input, "DBInstanceIdentifier")
	if _, renamed := input["NewDBInstanceIdentifier"]; renamed {
		if err := rdsIdentifier(input, "NewDBInstanceIdentifier"); err != nil {
			return err
		}
		if now, _ := input["ApplyImmediately"].(bool); !now {
			return invalid("NewDBInstanceIdentifier needs ApplyImmediately true: AWS otherwise renames the instance in its next maintenance window, and the simulator has none.")
		}
	}
	if err := rdsSettings(input); err != nil {
		return err
	}
	return rdsInstanceReferences(input)
}

func rdsCreateCluster(input map[string]any) error {
	if err := rdsRefuseMembers(input); err != nil {
		return err
	}
	if err := rdsIdentifier(input, "DBClusterIdentifier"); err != nil {
		return err
	}
	if err := rdsEngine(input, rdsClusterEngines); err != nil {
		return err
	}
	if err := rdsSettings(input); err != nil {
		return err
	}
	if err := rdsClusterReferences(input); err != nil {
		return err
	}
	return rdsTags(input)
}

func rdsModifyCluster(input map[string]any) error {
	if err := rdsRefuseMembers(input); err != nil {
		return err
	}
	lowerMember(input, "DBClusterIdentifier")
	if err := rdsSettings(input); err != nil {
		return err
	}
	return rdsClusterReferences(input)
}
