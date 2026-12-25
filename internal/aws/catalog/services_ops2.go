package catalog

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Reviewed bounded specifications for AWS Deadline Cloud, AWS Database
// Migration Service, AWS Cost Explorer, AWS Billing and Cost Management data
// exports, Amazon Braket, AWS Artifact and Amazon CloudWatch investigations.
// Each binds only official operations whose effect is stored configuration:
// nothing renders, migrates, runs a quantum task, queries billing data or
// investigates anything.

var deadlineTaggable = regexp.MustCompile(`^arn:[a-z-]+:deadline:[a-z0-9-]+:[0-9]{12}:farm/farm-[0-9a-f]{32}(/(queue|fleet)/(queue|fleet)-[0-9a-f]{32})?$`)

var deadlineCloud = &Service{
	Model: "deadline", Title: "AWS Deadline Cloud", IAMPrefix: "deadline", Issues: []int{218},
	Resources: []*Resource{
		{Kind: "farm", Shape: "GetFarmResponse", Summary: "FarmSummary", ID: "hex:32:farm-",
			ARN:        "arn:{partition}:deadline:{region}:{account}:farm/{id}",
			NameMember: "displayName", IDMember: "farmId", Limit: 2, TagOnCreate: "TagResource",
			Generate: map[string]any{"createdAt": "$now", "createdBy": "$account"}},
		{Kind: "queue", Shape: "GetQueueResponse", Summary: "QueueSummary", ID: "hex:32:queue-", Parent: "farm", ParentMember: "farmId",
			ARN:        "arn:{partition}:deadline:{region}:{account}:farm/{parent}/queue/{id}",
			NameMember: "displayName", IDMember: "queueId", Limit: 20, TagOnCreate: "TagResource",
			Generate: map[string]any{"farmId": "$parentId", "status": "IDLE", "createdAt": "$now", "createdBy": "$account"}},
		{Kind: "fleet", Shape: "GetFleetResponse", Summary: "FleetSummary", ID: "hex:32:fleet-", Parent: "farm", ParentMember: "farmId",
			ARN:        "arn:{partition}:deadline:{region}:{account}:farm/{parent}/fleet/{id}",
			NameMember: "displayName", IDMember: "fleetId", Limit: 5, TagOnCreate: "TagResource",
			Generate: map[string]any{"farmId": "$parentId", "status": "ACTIVE", "workerCount": 0, "targetWorkerCount": 0, "createdAt": "$now", "createdBy": "$account"}},
		{Kind: "storageProfile", Shape: "GetStorageProfileResponse", Summary: "StorageProfileSummary", ID: "hex:32:sp-", Parent: "farm", ParentMember: "farmId",
			ARN:        "arn:{partition}:deadline:{region}:{account}:farm/{parent}/storage-profile/{id}",
			NameMember: "displayName", IDMember: "storageProfileId", Limit: 50,
			Generate: map[string]any{"createdAt": "$now", "createdBy": "$account"}},
		{Kind: "limit", Shape: "GetLimitResponse", Summary: "LimitSummary", ID: "hex:32:limit-", Parent: "farm", ParentMember: "farmId",
			ARN:        "arn:{partition}:deadline:{region}:{account}:farm/{parent}/limit/{id}",
			NameMember: "displayName", IDMember: "limitId", Limit: 50,
			Generate: map[string]any{"farmId": "$parentId", "currentCount": 0, "createdAt": "$now", "createdBy": "$account"}},
		{Kind: "budget", Shape: "GetBudgetResponse", Summary: "BudgetSummary", ID: "hex:32:budget-", Parent: "farm", ParentMember: "farmId",
			ARN:        "arn:{partition}:deadline:{region}:{account}:farm/{parent}/budget/{id}",
			NameMember: "displayName", IDMember: "budgetId", Limit: 50,
			Generate: map[string]any{"status": "ACTIVE", "usages": map[string]any{"approximateDollarUsage": 0}, "createdAt": "$now", "createdBy": "$account"}},
	},
	Ops: []Op{
		{Name: "CreateFarm", Kind: Create, Resource: "farm", Check: deadlineCreateTags},
		{Name: "GetFarm", Kind: Read, Resource: "farm", Lookup: "farmId"},
		{Name: "ListFarms", Kind: List, Resource: "farm"},
		{Name: "UpdateFarm", Kind: Update, Resource: "farm", Lookup: "farmId", Fields: []string{"displayName", "description"}, Touch: []string{"updatedAt"}},
		{Name: "DeleteFarm", Kind: Delete, Resource: "farm", Lookup: "farmId"},
		{Name: "CreateQueue", Kind: Create, Resource: "queue", Parent: "farmId", Check: deadlineQueueCreate},
		{Name: "GetQueue", Kind: Read, Resource: "queue", Parent: "farmId", Lookup: "queueId"},
		{Name: "ListQueues", Kind: List, Resource: "queue", Parent: "farmId", Filters: map[string]string{"status": "status"}},
		{Name: "UpdateQueue", Kind: Update, Resource: "queue", Parent: "farmId", Lookup: "queueId", Accept: []string{"clientToken"}, Touch: []string{"updatedAt"},
			Fields: []string{"displayName", "description", "defaultBudgetAction", "jobAttachmentSettings", "roleArn", "jobRunAsUser"}},
		{Name: "DeleteQueue", Kind: Delete, Resource: "queue", Parent: "farmId", Lookup: "queueId"},
		{Name: "CreateFleet", Kind: Create, Resource: "fleet", Parent: "farmId", Check: deadlineFleetCreate},
		{Name: "GetFleet", Kind: Read, Resource: "fleet", Parent: "farmId", Lookup: "fleetId"},
		{Name: "ListFleets", Kind: List, Resource: "fleet", Parent: "farmId", Filters: map[string]string{"displayName": "displayName", "status": "status"}},
		{Name: "UpdateFleet", Kind: Update, Resource: "fleet", Parent: "farmId", Lookup: "fleetId", Accept: []string{"clientToken"}, Touch: []string{"updatedAt"},
			Fields: []string{"displayName", "description", "roleArn", "minWorkerCount", "maxWorkerCount", "configuration", "hostConfiguration"},
			Check:  deadlineFleetUpdate, Merged: deadlineFleetWorkers},
		{Name: "DeleteFleet", Kind: Delete, Resource: "fleet", Parent: "farmId", Lookup: "fleetId", Accept: []string{"clientToken"}},
		{Name: "CreateStorageProfile", Kind: Create, Resource: "storageProfile", Parent: "farmId"},
		{Name: "GetStorageProfile", Kind: Read, Resource: "storageProfile", Parent: "farmId", Lookup: "storageProfileId"},
		{Name: "ListStorageProfiles", Kind: List, Resource: "storageProfile", Parent: "farmId"},
		{Name: "UpdateStorageProfile", Kind: Update, Resource: "storageProfile", Parent: "farmId", Lookup: "storageProfileId", Accept: []string{"clientToken"},
			Fields: []string{"displayName", "osFamily"}, Touch: []string{"updatedAt"}},
		{Name: "DeleteStorageProfile", Kind: Delete, Resource: "storageProfile", Parent: "farmId", Lookup: "storageProfileId"},
		{Name: "CreateLimit", Kind: Create, Resource: "limit", Parent: "farmId", Check: deadlineLimit},
		{Name: "GetLimit", Kind: Read, Resource: "limit", Parent: "farmId", Lookup: "limitId"},
		{Name: "ListLimits", Kind: List, Resource: "limit", Parent: "farmId"},
		{Name: "UpdateLimit", Kind: Update, Resource: "limit", Parent: "farmId", Lookup: "limitId", Fields: []string{"displayName", "description", "maxCount"},
			Check: deadlineLimit, Touch: []string{"updatedAt"}},
		{Name: "DeleteLimit", Kind: Delete, Resource: "limit", Parent: "farmId", Lookup: "limitId"},
		{Name: "CreateBudget", Kind: Create, Resource: "budget", Parent: "farmId"},
		{Name: "GetBudget", Kind: Read, Resource: "budget", Parent: "farmId", Lookup: "budgetId"},
		{Name: "ListBudgets", Kind: List, Resource: "budget", Parent: "farmId", Filters: map[string]string{"status": "status"}},
		{Name: "UpdateBudget", Kind: Update, Resource: "budget", Parent: "farmId", Lookup: "budgetId", Accept: []string{"clientToken"},
			Fields: []string{"displayName", "description", "status", "approximateDollarLimit", "schedule"}, Touch: []string{"updatedAt"}},
		{Name: "DeleteBudget", Kind: Delete, Resource: "budget", Parent: "farmId", Lookup: "budgetId"},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: deadlineTagResource},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn", Check: deadlineTagTarget},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn", Check: deadlineTagTarget},
		{Name: "CreateJob", Kind: Native, Handle: dlCreateJob},
		{Name: "GetJob", Kind: Native, Handle: dlGetJob},
		{Name: "ListJobs", Kind: Native, Handle: dlListJobs},
		{Name: "UpdateJob", Kind: Native, Handle: dlUpdateJob},
		{Name: "GetStep", Kind: Native, Handle: dlGetStep},
		{Name: "ListSteps", Kind: Native, Handle: dlListSteps},
		{Name: "UpdateStep", Kind: Native, Handle: dlUpdateStep},
		{Name: "GetTask", Kind: Native, Handle: dlGetTask},
		{Name: "ListTasks", Kind: Native, Handle: dlListTasks},
		{Name: "UpdateTask", Kind: Native, Handle: dlUpdateTask},
	},
	Bounds: []string{
		"Farms, queues, fleets, storage profiles, limits and budgets are stored records: no worker, session, license endpoint, metered product or monitor exists, no capacity is provisioned, no worker joins a fleet and no task is ever run or rendered. CreateWorker, CreateMonitor, CreateLicenseEndpoint, the Assume*Role operations, sessions, the Search operations, queue environments and every other official operation not listed here return UnknownOperationException with HTTP 501.",
		"Jobs (CreateJob, GetJob, ListJobs, UpdateJob), steps (GetStep, ListSteps, UpdateStep) and tasks (GetTask, ListTasks, UpdateTask) are stored in the tables aws_deadline_jobs, aws_deadline_steps and aws_deadline_tasks per Region and survive a restart; deleting a queue deletes its jobs, as DeleteQueue documents. CreateJob compiles an Open Job Description jobtemplate-2023-09 template (JSON or YAML) into steps and tasks: one task per combination of a step's INT, FLOAT, STRING or PATH task parameter values (INT ranges as lists or range expressions such as 1-10:2), job parameters of type STRING, PATH, INT and FLOAT with their default, minValue, maxValue, minLength, maxLength and allowedValues, and {{Param.<name>}} references in the job name and task parameter ranges. Combination expressions, CHUNK[INT], template extensions, job attachments and other expressions are refused with ValidationException. The documented quotas apply: 200 steps per job, 10000 tasks per step and per job, 128 dependencies and 32 consumers per step and 100000 jobs per farm (ServiceQuotaExceededException without quotaCode, which the simulator does not know); the simulator also stores at most 200000 tasks of live jobs per Region. A circular step dependency stores the job with lifecycleStatus CREATE_FAILED and no steps, as the Schedule jobs page documents. A repeated clientToken with the same request returns the same jobId; with a different request it is ValidationException. sourceJobId copies the template of a job of the same queue and also checks deadline:GetJobTemplate on that job. CreateJob has no tags member, so the deadline:TagResource the service authorization reference lists for it is never needed.",
		"No worker runs a task: a new task is READY, or PENDING in a step with dependencies, or SUSPENDED when the job is created with targetTaskRunStatus SUSPENDED, and it changes only through UpdateJob, UpdateStep and UpdateTask with the effects the Developer Guide page Modify a job in Deadline Cloud documents (READY requeues every task, PENDING in a step whose dependencies have not all succeeded; CANCELED cancels tasks that are not SUCCEEDED or FAILED; FAILED fails tasks that are not SUCCEEDED; SUCCEEDED marks every task succeeded; SUSPENDED suspends tasks that are not SUCCEEDED, CANCELED or FAILED; UpdateTask sets exactly the requested status). The simulator treats PENDING on UpdateJob and UpdateStep as the same requeue, as the page's step example does. When every dependency of a step has succeeded its PENDING tasks become READY, and when a dependency fails or is canceled its unfinished tasks become CANCELED, as the Schedule jobs page documents. ASSIGNED, STARTING, SCHEDULED, INTERRUPTING, RUNNING and NOT_COMPATIBLE never occur, startedAt, endedAt and latestSessionActionId are never reported, failure and retry counts stay 0, and maxFailedTasksCount, maxRetriesPerTask, maxWorkerCount and priority are stored and returned but never applied. A job's or step's taskRunStatus is the simulator's summary of its tasks: SUCCEEDED when every task succeeded, otherwise the first of READY, PENDING, SUSPENDED, FAILED and CANCELED that any task has. lifecycleStatus ARCHIVED is accepted only from FAILED, CANCELED, SUCCEEDED, SUSPENDED or NOT_COMPATIBLE, as the page documents, and an archived job, or a job whose creation failed, refuses further status changes with ConflictException (STATUS_CONFLICT, the simulator's choice of error). Jobs are removed 120 days after they were submitted, as the User Guide page Processing Deadline Cloud jobs states; the API reference says 120 days after archiving, and the simulator applies the earlier removal. Lists return jobs in creation order, steps in template order and tasks in parameter order, 100 per page when maxResults is omitted (the simulator's choice), with a nextToken bound to the operation and its parent; the principalId filter of ListJobs is refused. Every job, step and task operation is authorized on the job ARN (ListJobs on the queue's job/*), before any lookup, so a denied caller learns nothing; host requirements are stored and returned as requiredCapabilities but never matched against fleets.",
		"Queue-fleet associations, queue-limit associations, queue environments and farm, queue, fleet and job membership are not implemented, so a queue never schedules on a fleet and a limit never throttles. The add and remove list members of UpdateQueue, UpdateStorageProfile and UpdateBudget (for example allowedStorageProfileIdsToAdd) and the member filter principalId of the list operations are refused instead of being ignored. Referenced IDs (allowed storage profiles, the budget's queue), roles and the KMS key are not resolved.",
		"Tags are accepted at creation and by TagResource, UntagResource and ListTagsForResource for farms, queues and fleets only; the ARN of any other resource, a job included, fails with ValidationException. Tag keys starting with aws: in any letter case are refused with ValidationException on CreateFarm, CreateQueue, CreateFleet and TagResource; UntagResource still removes them. As the service authorization reference lists, CreateFarm, CreateQueue and CreateFleet also check deadline:TagResource on the new resource when tags are sent, and CreateQueue, CreateFleet, UpdateQueue and UpdateFleet check iam:PassRole on the roleArn they send. A farm reports no kmsKeyArn unless one was supplied, and KMS is never called. Display names are not unique. The quotas page limits apply: 2 farms per Region, 20 queues, 5 fleets, 50 storage profiles and 50 limits per farm; the 50 budgets per farm are the simulator's limit. Deleting a farm that still has queues, fleets, storage profiles, limits or budgets is refused with ValidationException, because DeleteFarm models no conflict error.",
	},
}

// deadlineQueueDefaults applies the documented default budget action.
func deadlineQueueDefaults(input map[string]any) error {
	if _, ok := input["defaultBudgetAction"]; !ok {
		input["defaultBudgetAction"] = "NONE"
	}
	return nil
}

// deadlineFleetConfiguration requires exactly one fleet kind, as the union
// of customer managed and service managed Amazon EC2 fleets documents.
func deadlineFleetConfiguration(input map[string]any) error {
	if configuration, ok := input["configuration"].(map[string]any); ok && len(configuration) != 1 {
		return invalid("A fleet configuration holds exactly one of customerManaged or serviceManagedEc2.")
	}
	return nil
}

func deadlineFleet(input map[string]any) error {
	if err := deadlineFleetConfiguration(input); err != nil {
		return err
	}
	if _, ok := input["minWorkerCount"]; !ok {
		input["minWorkerCount"] = int64(0)
	}
	return deadlineWorkerRange(input["minWorkerCount"], input["maxWorkerCount"])
}

func deadlineFleetUpdate(input map[string]any) error {
	return deadlineFleetConfiguration(input)
}

// deadlineWorkerRange refuses a minimum above the maximum; a maximum of -1
// documents no restriction.
func deadlineWorkerRange(minimum, maximum any) error {
	low, lowOK := Number(minimum)
	high, highOK := Number(maximum)
	if lowOK && highOK && high >= 0 && low > high {
		return invalid("minWorkerCount must not exceed maxWorkerCount.")
	}
	return nil
}

// deadlineFleetWorkers applies the same range to the merged fleet.
func deadlineFleetWorkers(document, _ map[string]any) error {
	return deadlineWorkerRange(document["minWorkerCount"], document["maxWorkerCount"])
}

// deadlineLimit applies the documented rule that maxCount must not be 0.
func deadlineLimit(input map[string]any) error {
	if count, ok := Number(input["maxCount"]); ok && count == 0 {
		return invalid("maxCount must not be 0; use -1 for no restriction.")
	}
	return nil
}

// deadlineTagTarget limits tagging to farms, queues and fleets.
// deadlineCreateTags refuses tag keys with the reserved aws: prefix, in any
// letter case, on a create that takes tags.
func deadlineCreateTags(input map[string]any) error {
	tags, _ := input["tags"].(map[string]any)
	for key := range tags {
		if strings.HasPrefix(strings.ToLower(key), "aws:") {
			return invalid("Tag keys must not start with the reserved prefix aws:.")
		}
	}
	return nil
}

func deadlineQueueCreate(input map[string]any) error {
	if err := deadlineCreateTags(input); err != nil {
		return err
	}
	return deadlineQueueDefaults(input)
}

func deadlineFleetCreate(input map[string]any) error {
	if err := deadlineCreateTags(input); err != nil {
		return err
	}
	return deadlineFleet(input)
}

// deadlineTagResource checks the target and refuses reserved tag keys.
// UntagResource does not refuse them, so tags stored before still can be removed.
func deadlineTagResource(input map[string]any) error {
	if err := deadlineTagTarget(input); err != nil {
		return err
	}
	return deadlineCreateTags(input)
}

func deadlineTagTarget(input map[string]any) error {
	arn, _ := input["resourceArn"].(string)
	if !deadlineTaggable.MatchString(arn) || strings.Contains(arn, "/queue/fleet-") || strings.Contains(arn, "/fleet/queue-") {
		return invalid("resourceArn must be the ARN of a farm, queue or fleet.")
	}
	return nil
}

var (
	dmsSubnetGroupName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,255}$`)
	dmsDataProviderARN = regexp.MustCompile(`^arn:[a-z-]+:dms:[a-z0-9-]+:[0-9]{12}:data-provider:[a-z0-9]{26}$`)
	dmsInstanceARN     = regexp.MustCompile(`^arn:[a-z-]+:dms:[a-z0-9-]+:[0-9]{12}:instance-profile:[a-z0-9]{26}$`)
	dmsEngines         = map[string]bool{"aurora": true, "aurora-postgresql": true, "mysql": true, "oracle": true, "postgres": true, "sqlserver": true,
		"redshift": true, "mariadb": true, "mongodb": true, "db2": true, "db2-zos": true, "docdb": true, "sybase": true}
)

var databaseMigration = &Service{
	Model: "dms", Title: "AWS Database Migration Service", IAMPrefix: "dms", Issues: []int{228},
	Resources: []*Resource{
		{Kind: "replicationSubnetGroup", Shape: "ReplicationSubnetGroup", ID: "name",
			ARN:        "arn:{partition}:dms:{region}:{account}:subgrp:{name}",
			NameMember: "ReplicationSubnetGroupIdentifier", Unique: true, Limit: 20,
			Generate: map[string]any{"SubnetGroupStatus": "Complete"}},
		{Kind: "eventSubscription", Shape: "EventSubscription", ID: "name",
			ARN:        "arn:{partition}:dms:{region}:{account}:es:{name}",
			NameMember: "CustSubscriptionId", Unique: true, Limit: 20,
			Aliases:  map[string]string{"SubscriptionName": "CustSubscriptionId", "EventCategories": "EventCategoriesList", "SourceIds": "SourceIdsList"},
			Generate: map[string]any{"CustomerAwsId": "$account", "Status": "active", "SubscriptionCreationTime": "$now", "Enabled": true}},
		{Kind: "dataProvider", Shape: "DataProvider", ID: "alnum:26",
			ARN:        "arn:{partition}:dms:{region}:{account}:data-provider:{id}",
			ARNMember:  "DataProviderArn",
			NameMember: "DataProviderName", Unique: true, Limit: 30,
			Generate: map[string]any{"DataProviderName": "$name", "DataProviderCreationTime": "$now"}},
		{Kind: "instanceProfile", Shape: "InstanceProfile", ID: "alnum:26",
			ARN:        "arn:{partition}:dms:{region}:{account}:instance-profile:{id}",
			ARNMember:  "InstanceProfileArn",
			NameMember: "InstanceProfileName", Unique: true, Limit: 30,
			Generate: map[string]any{"InstanceProfileName": "$name", "InstanceProfileCreationTime": "$now", "PubliclyAccessible": true}},
		{Kind: "migrationProject", Shape: "MigrationProject", ID: "alnum:26",
			ARN:        "arn:{partition}:dms:{region}:{account}:migration-project:{id}",
			ARNMember:  "MigrationProjectArn",
			NameMember: "MigrationProjectName", Unique: true, Limit: 30,
			Aliases:  map[string]string{"InstanceProfileIdentifier": "InstanceProfileArn"},
			Refs:     map[string]string{"InstanceProfileArn": "instanceProfile"},
			Generate: map[string]any{"MigrationProjectName": "$name", "MigrationProjectCreationTime": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateReplicationSubnetGroup", Kind: Create, Resource: "replicationSubnetGroup", Check: dmsSubnetGroup},
		{Name: "DescribeReplicationSubnetGroups", Kind: List, Resource: "replicationSubnetGroup"},
		{Name: "ModifyReplicationSubnetGroup", Kind: Update, Resource: "replicationSubnetGroup", Lookup: "ReplicationSubnetGroupIdentifier",
			Fields: []string{"ReplicationSubnetGroupDescription", "Subnets"}, Check: dmsSubnetGroup},
		{Name: "DeleteReplicationSubnetGroup", Kind: Delete, Resource: "replicationSubnetGroup", Lookup: "ReplicationSubnetGroupIdentifier"},
		{Name: "CreateEventSubscription", Kind: Create, Resource: "eventSubscription", Check: dmsEventSubscription},
		{Name: "DescribeEventSubscriptions", Kind: List, Resource: "eventSubscription", Filters: map[string]string{"SubscriptionName": "CustSubscriptionId"}},
		{Name: "ModifyEventSubscription", Kind: Update, Resource: "eventSubscription", Lookup: "SubscriptionName",
			Fields: []string{"SnsTopicArn", "SourceType", "EventCategories", "Enabled"}, Check: dmsEventSubscription},
		{Name: "DeleteEventSubscription", Kind: Delete, Resource: "eventSubscription", Lookup: "SubscriptionName"},
		{Name: "CreateDataProvider", Kind: Create, Resource: "dataProvider", Check: dmsDataProvider},
		{Name: "DescribeDataProviders", Kind: List, Resource: "dataProvider"},
		{Name: "ModifyDataProvider", Kind: Update, Resource: "dataProvider", Lookup: "DataProviderIdentifier", Accept: []string{"ExactSettings"},
			Fields: []string{"DataProviderName", "Description", "Engine", "Virtual", "Settings"}, Check: dmsDataProviderUpdate},
		{Name: "DeleteDataProvider", Kind: Delete, Resource: "dataProvider", Lookup: "DataProviderIdentifier"},
		{Name: "CreateInstanceProfile", Kind: Create, Resource: "instanceProfile"},
		{Name: "DescribeInstanceProfiles", Kind: List, Resource: "instanceProfile"},
		{Name: "ModifyInstanceProfile", Kind: Update, Resource: "instanceProfile", Lookup: "InstanceProfileIdentifier",
			Fields: []string{"AvailabilityZone", "KmsKeyArn", "PubliclyAccessible", "NetworkType", "InstanceProfileName", "Description", "SubnetGroupIdentifier", "VpcSecurityGroups"}},
		{Name: "DeleteInstanceProfile", Kind: Delete, Resource: "instanceProfile", Lookup: "InstanceProfileIdentifier"},
		{Name: "CreateMigrationProject", Kind: Create, Resource: "migrationProject", Check: dmsMigrationProject},
		{Name: "DescribeMigrationProjects", Kind: List, Resource: "migrationProject"},
		{Name: "ModifyMigrationProject", Kind: Update, Resource: "migrationProject", Lookup: "MigrationProjectIdentifier",
			Fields: []string{"MigrationProjectName", "SourceDataProviderDescriptors", "TargetDataProviderDescriptors", "InstanceProfileArn", "TransformationRules", "Description", "SchemaConversionApplicationAttributes"},
			Check:  dmsMigrationProject},
		{Name: "DeleteMigrationProject", Kind: Delete, Resource: "migrationProject", Lookup: "MigrationProjectIdentifier"},
		{Name: "CreateReplicationInstance", Kind: Native, Handle: dmsCreateInstance},
		{Name: "DescribeReplicationInstances", Kind: Native, Handle: dmsDescribeInstances},
		{Name: "DeleteReplicationInstance", Kind: Native, Handle: dmsDeleteInstance},
		{Name: "CreateEndpoint", Kind: Native, Handle: dmsCreateEndpoint},
		{Name: "DescribeEndpoints", Kind: Native, Handle: dmsDescribeEndpoints},
		{Name: "ModifyEndpoint", Kind: Native, Handle: dmsModifyEndpoint},
		{Name: "DeleteEndpoint", Kind: Native, Handle: dmsDeleteEndpoint},
		{Name: "CreateReplicationTask", Kind: Native, Handle: dmsCreateTask},
		{Name: "DescribeReplicationTasks", Kind: Native, Handle: dmsDescribeTasks},
		{Name: "ModifyReplicationTask", Kind: Native, Handle: dmsModifyTask},
		{Name: "DeleteReplicationTask", Kind: Native, Handle: dmsDeleteTask},
		{Name: "StartReplicationTask", Kind: Native, Handle: dmsStartTask},
		{Name: "StopReplicationTask", Kind: Native, Handle: dmsStopTask},
		{Name: "DescribeTableStatistics", Kind: Native, Handle: dmsDescribeTableStatistics},
		{Name: "CreateReplicationConfig", Kind: Native, Handle: dmsCreateConfig},
		{Name: "DescribeReplicationConfigs", Kind: Native, Handle: dmsDescribeConfigs},
		{Name: "ModifyReplicationConfig", Kind: Native, Handle: dmsModifyConfig},
		{Name: "DeleteReplicationConfig", Kind: Native, Handle: dmsDeleteConfig},
		{Name: "StartReplication", Kind: Native, Handle: dmsStartReplication},
		{Name: "StopReplication", Kind: Native, Handle: dmsStopReplication},
		{Name: "DescribeReplications", Kind: Native, Handle: dmsDescribeReplications},
		{Name: "DescribeReplicationTableStatistics", Kind: Native, Handle: dmsDescribeReplicationTableStatistics},
	},
	Bounds: []string{
		"Replication subnet groups, event subscriptions, data providers, instance profiles and migration projects are stored configuration records that nothing connects to. Replication instances, Amazon S3 endpoints, replication tasks and DMS Serverless replication configurations are served natively and run one bounded full load between two local S3 buckets (see the next items). Certificates, tagging (AddTagsToResource, RemoveTagsFromResource and ListTagsForResource), ModifyReplicationInstance, RebootReplicationInstance, MoveReplicationTask, ReloadTables, ReloadReplicationTables, TestConnection, DescribeConnections, assessments, Fleet Advisor, metadata models, recommendations, data migrations and every other operation of the model return UnknownOperationException with HTTP 501.",
		"Endpoints: only EngineName s3 is accepted; every other engine, the database connection members (Username, Password, ServerName, Port, DatabaseName, ExtraConnectionAttributes), KmsKeyId, CertificateArn, SslMode other than none, Tags and every other engine settings structure are refused with ValidationException. S3Settings must hold ServiceAccessRoleArn (an IAM role ARN of the local account) and BucketName; the accepted settings are BucketFolder, CsvDelimiter (one character, default a comma), CsvRowDelimiter (only the default line feed), CompressionType (only none), DataFormat (only csv), Rfc4180 (only true), CsvNullValue, and for a source ExternalTableDefinition (required) and IgnoreHeaderRows (0 or 1), for a target AddColumnName and IncludeOpForFullLoad (not both true). Any other S3 setting is refused. Defaults are returned as the S3Settings reference documents them. The top-level ServiceAccessRoleArn and ExternalTableDefinition replace the S3Settings members; supplied together with them they must be equal, or the request is refused before authorization. ModifyEndpoint merges S3Settings into the stored ones, or replaces them when ExactSettings is true, and refuses a change of EndpointType or EngineName. CreateEndpoint and ModifyEndpoint check iam:PassRole on the service access role (the service authorization reference lists it as a dependent action); the role is resolved only when a task runs. Endpoints are active at once and never contacted when created. DeleteEndpoint refuses with InvalidResourceStateFault while a task or replication configuration uses the endpoint.",
		"ExternalTableDefinition is one JSON object with TableCount and Tables (1 to 10 tables, the simulator's limit); each table has TableName, TableOwner (the schema), TablePath, TableColumnsTotal and TableColumns (1 to 100 columns, the simulator's limit) with ColumnName, ColumnType, ColumnLength, ColumnNullable, ColumnIsPk, ColumnPrecision and ColumnScale; counts may be numbers or numeric strings. Column types INT1, INT2, INT4, INT8, UINT1 to UINT8, REAL4, REAL8, NUMERIC (precision 1 to 38, scale 0 to 31), STRING (ColumnLength required, compared in bytes), BOOLEAN (true, false, 1 or 0 in any case, the simulator's choice), DATE (YYYY-MM-DD) and DATETIME (YYYY-MM-DD HH:MM:SS with up to nine fraction digits) are validated per value; BYTE, TIME, BLOB, CLOB and ColumnDateFormat are refused. ColumnNullable and ColumnIsPk are stored and not enforced, because an S3 target holds no constraints.",
		"Replication instances: CreateReplicationInstance accepts ReplicationInstanceIdentifier (stored lowercase), ReplicationInstanceClass (dms.<family>.<size>, not checked against the class list), AllocatedStorage (1 to 30000), EngineVersion (3.5.4, the default, or 3.6.1; 3.5.3 and 3.6.0 are past the no-new-instance dates of the DMS release notes and are refused), AutoMinorVersionUpgrade (default true), PubliclyAccessible (default true) and ResourceIdentifier. MultiAZ true, Availability Zone, subnet group, security groups, maintenance window, KMS key, DNS servers, network type, Kerberos settings and Tags are refused. An instance is available at once, has no address and runs nothing itself: a task's full load runs in the simulator process. DeleteReplicationInstance refuses with InvalidResourceStateFault while tasks use the instance and then removes the record, returning it with status deleting.",
		"Replication tasks: MigrationType must be full-load (cdc and full-load-and-cdc are refused: no change data is captured); TableMappings holds selection rules only (rule-type selection with numeric unique rule-id, unique rule-name, object-locator schema-name and table-name, table-type table, rule-action include, exclude or explicit, optional load-order), with % as the only wildcard, and needs one including rule; ReplicationTaskSettings must be absent or an empty JSON object; CdcStartTime, CdcStartPosition, CdcStopPosition, TaskData and Tags are refused. CreateReplicationTask checks dms:CreateReplicationTask on the replication instance and both endpoints, the resources the service authorization reference lists; it names no role, so no iam:PassRole is checked. A task is ready at once. StartReplicationTask runs the whole full load inside the request and answers the final state: stopped with Stop Reason FULL_LOAD_ONLY_FINISHED when at least one table loaded, failed with Stop Reason FATAL_ERROR and LastFailureMessage when none did; a task is never in the starting or running state, so StopReplicationTask always answers InvalidResourceStateFault and ModifyReplicationTask and DeleteReplicationTask are always allowed. start-replication is refused with InvalidResourceStateFault after the first run, and resume-processing and reload-target before it, as the StartReplicationTaskType reference allows only start-replication for a first run; resume-processing loads only the tables the checkpoint does not record as Table completed, as the StartReplicationTaskType reference describes for full-load tasks; reload-target loads every selected table again. ElapsedTimeMillis is 0 because the engine clock does not advance during a request.",
		"The full load reads, for each selected table, the objects directly under <BucketFolder>/<TablePath> of the source bucket in key order (nested folders are skipped; at most 16 objects per table and 8 MiB per run, the simulator's limits) and writes <BucketFolder>/<schema>/<table>/LOAD00000001.csv to the target bucket as one object, with an AddColumnName header row or an IncludeOpForFullLoad I column when set; a table with no rows writes no object, and a reload overwrites the object without deleting others. Source text must be UTF-8 CSV without byte order mark, NUL or carriage return, quoted as RFC 4180, with one field per defined column in every record but a skipped header; an empty value (or CsvNullValue when set) is null and is written as an empty value (or the target CsvNullValue); other values are written as read, with RFC 4180 quoting where the target delimiter, a quote or a line break requires it. S3 is reached only with each endpoint's ServiceAccessRoleArn, which must be a local IAM role that trusts dms.amazonaws.com and whose policy allows s3:ListBucket on the source bucket, s3:GetObject on each source object and s3:PutObject on the target object; buckets must be in the request Region; bucket policies, KMS, versioning rules and ExpectedBucketOwner are not evaluated. Every table runs in a savepoint: a refusal or a data error rolls back that table's writes and records it as Table error with the message, the others still load. DescribeTableStatistics and DescribeReplicationTableStatistics serve FullLoadRows, the table state (Table completed or Table error), start, end and last update times, and zero for the change counters; validation and resync fields are not served.",
		"DMS Serverless: CreateReplicationConfig accepts ReplicationType full-load only, the same TableMappings, ReplicationSettings absent or empty, and ComputeConfig MaxCapacityUnits (required) and MinCapacityUnits (default 1) from the documented DCU values with MultiAZ stored; other ComputeConfig members, SupplementalSettings and Tags are refused. The identifier follows the task identifier rule (the simulator's choice). Each configuration has one replication, listed by DescribeReplications with status created until its first start (the status strings are lowercase, the simulator's choice: the guide shows both cases). StartReplication runs the full load inside the request like a task: the first run must use start-replication and later runs reload-target; resume-processing is refused as not applicable to a full-load replication, as the StartReplication reference states; PremigrationAssessmentSettings and CDC positions are refused. StopReplication always answers InvalidResourceStateFault. ModifyReplicationConfig is allowed only while the replication is created or failed, as its reference states, merges the supplied ComputeConfig members over the stored ones before validating them, and checks the type of a new source or target endpoint; ProvisionData, deprovisioning and the 48-hour resume window are not modeled.",
		"Describe operations accept the documented filter names (DescribeReplicationConfigs takes replication-config-arn and replication-config-id, the names DescribeReplications documents), page in creation order with MaxRecords 20 to 100 (default 100; DescribeTableStatistics 20 to 500) and an opaque Marker bound to the Region and filters (a statistics Marker also to the run it pages, so a later run refuses it); DescribeReplicationConfigs, DescribeReplications and DescribeReplicationTableStatistics accept 1 to 100 or 1 to 500 because their references state no range. A Describe call that matches nothing answers ResourceNotFoundFault, as the EndpointDeleted, ReplicationInstanceDeleted and ReplicationTaskDeleted waiters of the official model expect of a filtered call; for an unfiltered call on an empty Region the same answer is the simulator's choice, not verified. Documented quotas per Region are enforced inside the write transaction with ResourceQuotaExceededFault: 60 replication instances, 1000 endpoints, 600 tasks, 200 tasks per instance and 100 serverless replications; the quota of 100 endpoints per instance is not enforced. Validation refusals answer ValidationException (HTTP 400), as the other DMS operations of this catalog do. Identifiers are unique per Region as written, except replication instance identifiers, which are stored lowercase; endpoint, task and replication configuration identifiers are limited to 255 characters (the simulator's limit: the references state none). Records live in the service's own tables, survive a restart and are isolated per Region; an ARN of another Region or account is ResourceNotFoundFault.",
		"The Filters member of the Describe operations is refused except DescribeEventSubscriptions SubscriptionName; Describe operations return every stored record, and an unknown SubscriptionName returns an empty list instead of a not-found fault. Event subscription categories, source identifiers and SNS topics, subnet IDs, security groups, KMS keys, roles and Availability Zones are stored without being checked, and no notification is sent.",
		"A replication subnet group needs two or more subnet IDs and reports no VpcId; the Availability Zone coverage of the subnets is not checked. Data provider settings hold the server name, port, database name and SSL mode as supplied and are never contacted; ModifyDataProvider accepts Settings only with ExactSettings set to true, which replaces the stored settings, because the merge form is not implemented. Instance profiles report no network address.",
		"A migration project must name its instance profile by ARN, and the profile must exist; its source and target data provider descriptors must name data providers by ARN and are not resolved, so the descriptors report DataProviderArn without DataProviderName, and the project reports InstanceProfileArn without InstanceProfileName. SecretsManagerSecretId values are stored as references and never read. Deleting an instance profile or data provider does not check the projects that use it. Tags are not stored: the official DMS tag structure carries a third ResourceArn member that the catalog tag model cannot represent, so the Tags member of the create operations is refused. Record counts are local limits, not Service Quotas.",
	},
}

// dmsSubnetGroup applies the documented identifier rule (stored lowercase,
// never default) and turns SubnetIds into the official Subnets list.
func dmsSubnetGroup(input map[string]any) error {
	if name, ok := input["ReplicationSubnetGroupIdentifier"].(string); ok {
		if !dmsSubnetGroupName.MatchString(name) || strings.EqualFold(name, "default") {
			return invalid("ReplicationSubnetGroupIdentifier must be 1 to 255 letters, digits, periods, underscores or hyphens and must not be default.")
		}
		input["ReplicationSubnetGroupIdentifier"] = strings.ToLower(name)
	}
	ids, ok := input["SubnetIds"].([]any)
	if !ok {
		return nil
	}
	if len(ids) < 2 {
		return invalid("A replication subnet group needs two or more subnet IDs.")
	}
	subnets := make([]any, 0, len(ids))
	for _, id := range ids {
		subnets = append(subnets, map[string]any{"SubnetIdentifier": id, "SubnetStatus": "Active"})
	}
	delete(input, "SubnetIds")
	input["Subnets"] = subnets
	return nil
}

// dmsEventSubscription applies the documented source types and the rule that
// source identifiers need a source type.
func dmsEventSubscription(input map[string]any) error {
	if name, ok := input["SubscriptionName"].(string); ok && len(name) >= 255 {
		return invalid("SubscriptionName must be less than 255 characters.")
	}
	sourceType, hasType := input["SourceType"].(string)
	if hasType && sourceType != "replication-instance" && sourceType != "replication-task" {
		return invalid("SourceType must be replication-instance or replication-task.")
	}
	if ids, ok := input["SourceIds"].([]any); ok && len(ids) > 0 && !hasType {
		return invalid("SourceIds need a SourceType.")
	}
	return nil
}

// dmsDataProviderSettings requires one engine member, as the settings union
// documents, and a documented engine.
func dmsDataProvider(input map[string]any) error {
	if engine, ok := input["Engine"].(string); ok && !dmsEngines[engine] {
		return invalid("Engine is not one of the documented data provider engines.")
	}
	if settings, ok := input["Settings"].(map[string]any); ok && len(settings) != 1 {
		return invalid("Settings hold exactly one engine settings member.")
	}
	return nil
}

func dmsDataProviderUpdate(input map[string]any) error {
	if err := dmsDataProvider(input); err != nil {
		return err
	}
	if _, ok := input["Settings"]; ok && input["ExactSettings"] != true {
		return invalid("Settings can be changed only with ExactSettings set to true.")
	}
	return nil
}

// dmsMigrationProject requires ARNs where the model offers a name or ARN, so
// the stored record never reports a name as an ARN.
func dmsMigrationProject(input map[string]any) error {
	if id, ok := input["InstanceProfileIdentifier"].(string); ok {
		if !dmsInstanceARN.MatchString(id) {
			return invalid("InstanceProfileIdentifier must be the ARN of an instance profile.")
		}
		input["InstanceProfileArn"] = id
		delete(input, "InstanceProfileIdentifier")
	}
	for _, key := range []string{"SourceDataProviderDescriptors", "TargetDataProviderDescriptors"} {
		descriptors, ok := input[key].([]any)
		if !ok {
			continue
		}
		if len(descriptors) == 0 {
			return invalid("%s needs one data provider.", key)
		}
		converted := make([]any, 0, len(descriptors))
		for _, item := range descriptors {
			d, _ := item.(map[string]any)
			id, _ := d["DataProviderIdentifier"].(string)
			if !dmsDataProviderARN.MatchString(id) {
				return invalid("DataProviderIdentifier must be the ARN of a data provider.")
			}
			out := map[string]any{"DataProviderArn": id}
			for _, member := range []string{"SecretsManagerSecretId", "SecretsManagerAccessRoleArn"} {
				if v, ok := d[member]; ok {
					out[member] = v
				}
			}
			converted = append(converted, out)
		}
		input[key] = converted
	}
	return nil
}

var (
	ceStart      = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-01T00:00:00(\.000)?Z$`)
	ceMonitorARN = regexp.MustCompile(`^arn:[a-z-]+:ce::[0-9]{12}:anomalymonitor/[0-9a-f-]{36}$`)
)

var costExplorer = &Service{
	Model: "ce", Title: "AWS Cost Explorer", IAMPrefix: "ce", Issues: []int{101, 282}, Global: true,
	Resources: []*Resource{
		{Kind: "costCategory", Shape: "CostCategory", Summary: "CostCategoryReference", ID: "uuid",
			ARN: "arn:{partition}:ce::{account}:costcategory/{id}", ARNMember: "CostCategoryArn",
			NameMember: "Name", Unique: true, Limit: 20},
		{Kind: "anomalyMonitor", Shape: "AnomalyMonitor", ID: "uuid",
			ARN: "arn:{partition}:ce::{account}:anomalymonitor/{id}", ARNMember: "MonitorArn",
			NameMember: "MonitorName", Limit: 100,
			Generate: map[string]any{"CreationDate": "$now", "DimensionalValueCount": 0}},
		{Kind: "anomalySubscription", Shape: "AnomalySubscription", ID: "uuid",
			ARN: "arn:{partition}:ce::{account}:anomalysubscription/{id}", ARNMember: "SubscriptionArn",
			NameMember: "SubscriptionName", Limit: 100,
			Generate: map[string]any{"AccountId": "$account"}},
	},
	Ops: []Op{
		{Name: "GetCostAndUsage", Kind: Query, Handle: (*request).costExplorerReport},
		{Name: "GetDimensionValues", Kind: Query, Handle: (*request).costExplorerReport},
		{Name: "GetTags", Kind: Query, Handle: (*request).costExplorerReport},
		{Name: "GetCostForecast", Kind: Query, Handle: (*request).costExplorerReport},
		{Name: "GetSavingsPlansUtilization", Kind: Query, Handle: (*request).savingsPlansUtilization},
		{Name: "GetSavingsPlansUtilizationDetails", Kind: Query, Handle: (*request).savingsPlansUtilization},
		{Name: "CreateCostCategoryDefinition", Kind: Create, Resource: "costCategory", Check: ceCostCategory},
		{Name: "DescribeCostCategoryDefinition", Kind: Read, Resource: "costCategory", Lookup: "CostCategoryArn", Accept: []string{"EffectiveOn"}},
		{Name: "ListCostCategoryDefinitions", Kind: List, Resource: "costCategory", Accept: []string{"EffectiveOn"}},
		{Name: "UpdateCostCategoryDefinition", Kind: Update, Resource: "costCategory", Lookup: "CostCategoryArn",
			Fields: []string{"EffectiveStart", "RuleVersion", "Rules", "DefaultValue", "SplitChargeRules"}, Check: ceCostCategory, Merged: ceCostCategoryReplace},
		{Name: "DeleteCostCategoryDefinition", Kind: Delete, Resource: "costCategory", Lookup: "CostCategoryArn"},
		{Name: "CreateAnomalyMonitor", Kind: Create, Resource: "anomalyMonitor", From: "AnomalyMonitor", Check: ceAnomalyMonitor},
		{Name: "GetAnomalyMonitors", Kind: List, Resource: "anomalyMonitor", Names: "MonitorArnList"},
		{Name: "UpdateAnomalyMonitor", Kind: Update, Resource: "anomalyMonitor", Lookup: "MonitorArn", Fields: []string{"MonitorName"}, Touch: []string{"LastUpdatedDate"}},
		{Name: "DeleteAnomalyMonitor", Kind: Delete, Resource: "anomalyMonitor", Lookup: "MonitorArn"},
		{Name: "CreateAnomalySubscription", Kind: Create, Resource: "anomalySubscription", From: "AnomalySubscription", Check: ceAnomalySubscription},
		{Name: "GetAnomalySubscriptions", Kind: List, Resource: "anomalySubscription", Names: "SubscriptionArnList"},
		{Name: "UpdateAnomalySubscription", Kind: Update, Resource: "anomalySubscription", Lookup: "SubscriptionArn",
			Fields: []string{"Threshold", "Frequency", "MonitorArnList", "Subscribers", "SubscriptionName", "ThresholdExpression"}, Check: ceAnomalySubscription},
		{Name: "DeleteAnomalySubscription", Kind: Delete, Resource: "anomalySubscription", Lookup: "SubscriptionArn"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Cost Explorer reads measured S3 storage and bucket tags after a successful CUR delivery with operator-configured synthetic pricing. Daily UnblendedCost and UsageQuantity, bounded dimension and tag queries, and a flat mean of two observed costs are supported. Anomaly, recommendation and reservation analysis, Savings Plans coverage and the SAVINGS_PLANS context of GetDimensionValues remain unavailable.",
		"GetSavingsPlansUtilization and GetSavingsPlansUtilizationDetails are synthetic: the simulator applies the plans stored by AWS Savings Plans to the hourly usage in the operator's --savingsplans-offerings-file and names that in the X-Simulator-Provenance response header (and in the simulatorProvenance attribute of each detail that has Attributes). Without usage in the file, for a period the file does not cover (the details, which name the period they used, end it at the first day without complete data instead), or when no matching plan had a commitment in the period, the answer is DataUnavailableException, never zeros. Only complete past UTC days count, so a plan bought now is reported from the day after tomorrow by GetSavingsPlansUtilization, whose End must be before today, and from tomorrow by the details. A plan counts from the UTC hour it starts in for as many hours as its term has; a returned plan, which AWS refunds in full, and a deleted queued purchase count nothing, even for the hours before the return.",
		"Usage is applied as the Savings Plans user guide describes, for one account without Reserved Instances: in each hour, EC2 Instance plans before the others, then the highest savings percentage, then the lowest rate, until no usage or no commitment of that hour is left; equal cases take the older plan and the file's order (the simulator's choice). NetSavings is OnDemandCostEquivalent minus the whole commitment, so unused commitment lowers it and it can be negative. Amounts have at most five decimals. SAVINGS_PLANS_TYPE, REGION and the other filter dimensions compare the plan's own values, and a plan without a Region or instance family equals none. The reference documents neither the answer without Granularity (here the Total alone), nor the default SortOrder (here ASCENDING), nor the keys of Attributes (here the dimension names), and days without a commitment are left out of the list. SortBy is refused with DataType ATTRIBUTES alone. Plans in two currencies are never added up: the answer is DataUnavailableException.",
		"Cost category rules are stored without being evaluated, so nothing is categorized: the effective start defaults to the first day of the current month, no ProcessingStatus, NumberOfRules or Values are reported, the EffectiveOn filter is accepted but only the current definition exists, and updating a definition replaces its rules and drops a default value or split charge rules the request omits. Updates and deletes keep no history, so deleting a category reports no EffectiveEnd.",
		"Anomaly monitors never evaluate: DimensionalValueCount stays 0 and LastEvaluatedDate is not reported. DIMENSIONAL monitors need a MonitorDimension, CUSTOM monitors a MonitorSpecification and no dimension. Anomaly subscriptions must name monitor ARNs in the right form, but the monitors are not looked up and a deleted monitor stays listed; subscribers are stored and never notified or confirmed, so no Status is reported. The MonitorArn filter of GetAnomalySubscriptions and the ThresholdExpression and Threshold rules of AWS are not evaluated.",
		"The service is global with ARNs that name no Region. A missing monitor or subscription is reported with ResourceNotFoundException instead of the official UnknownMonitorException and UnknownSubscriptionException, which the catalog cannot select. Tags are stored for all three kinds; resource counts are local limits, not Service Quotas.",
	},
}

// ceCostCategory applies the documented effective start rule (a billing
// month start), defaults it to the current month and checks the rules list.
func ceCostCategory(input map[string]any) error {
	if start, ok := input["EffectiveStart"].(string); ok {
		_, err := time.Parse(time.RFC3339, start)
		if !ceStart.MatchString(start) || err != nil {
			return invalid("EffectiveStart must be the first day of a month at 00:00:00 UTC.")
		}
	} else {
		input["EffectiveStart"] = time.Now().UTC().Format("2006-01") + "-01T00:00:00Z"
	}
	if name, ok := input["Name"].(string); ok && (len(name) == 0 || len(name) > 50) {
		return invalid("Name must be 1 to 50 characters.")
	}
	rules, _ := input["Rules"].([]any)
	if len(rules) == 0 {
		return invalid("A cost category needs at least one rule.")
	}
	for _, item := range rules {
		rule, _ := item.(map[string]any)
		if rule["Type"] == "INHERITED_VALUE" {
			if rule["InheritedValue"] == nil || rule["Value"] != nil {
				return invalid("An INHERITED_VALUE rule needs InheritedValue and no Value.")
			}
		} else if rule["Value"] == nil || rule["InheritedValue"] != nil {
			return invalid("A REGULAR rule needs Value and no InheritedValue.")
		}
	}
	return nil
}

// ceCostCategoryReplace makes an update replace the optional members the
// request leaves out, as the official update replaces the definition.
func ceCostCategoryReplace(document, supplied map[string]any) error {
	for _, key := range []string{"DefaultValue", "SplitChargeRules"} {
		if _, ok := supplied[key]; !ok {
			delete(document, key)
		}
	}
	return nil
}

// ceAnomalyMonitor pairs the monitor type with the members it documents.
func ceAnomalyMonitor(input map[string]any) error {
	monitor, _ := input["AnomalyMonitor"].(map[string]any)
	switch monitor["MonitorType"] {
	case "DIMENSIONAL":
		if monitor["MonitorDimension"] == nil {
			return invalid("A DIMENSIONAL monitor needs MonitorDimension.")
		}
	case "CUSTOM":
		if monitor["MonitorDimension"] != nil || monitor["MonitorSpecification"] == nil {
			return invalid("A CUSTOM monitor needs MonitorSpecification and no MonitorDimension.")
		}
	}
	return nil
}

// ceAnomalySubscription checks the monitor ARNs, the subscribers and that
// one threshold form at most is used.
func ceAnomalySubscription(input map[string]any) error {
	if nested, ok := input["AnomalySubscription"].(map[string]any); ok {
		return ceSubscriptionMembers(nested)
	}
	return ceSubscriptionMembers(input)
}

func ceSubscriptionMembers(members map[string]any) error {
	if monitors, ok := members["MonitorArnList"].([]any); ok {
		if len(monitors) == 0 {
			return invalid("A subscription needs at least one monitor.")
		}
		for _, monitor := range monitors {
			if arn, _ := monitor.(string); !ceMonitorARN.MatchString(arn) {
				return invalid("MonitorArnList must hold anomaly monitor ARNs.")
			}
		}
	}
	if subscribers, ok := members["Subscribers"].([]any); ok {
		if len(subscribers) == 0 {
			return invalid("A subscription needs at least one subscriber.")
		}
		for _, item := range subscribers {
			subscriber, _ := item.(map[string]any)
			address, _ := subscriber["Address"].(string)
			switch subscriber["Type"] {
			case "EMAIL":
				if !strings.Contains(address, "@") {
					return invalid("An EMAIL subscriber needs an email address.")
				}
			case "SNS":
				if !strings.HasPrefix(address, "arn:") {
					return invalid("An SNS subscriber needs a topic ARN.")
				}
			}
		}
	}
	if members["Threshold"] != nil && members["ThresholdExpression"] != nil {
		return invalid("Specify only one of Threshold and ThresholdExpression.")
	}
	return nil
}

var bcmDataExports = &Service{
	Model: "bcm-data-exports", Title: "AWS Billing and Cost Management Data Exports", IAMPrefix: "bcm-data-exports", Issues: []int{101},
	Resources: []*Resource{
		{Kind: "export", Shape: "Export", Summary: "ExportReference", ID: "uuid",
			ARN: "arn:{partition}:bcm-data-exports:{region}:{account}:export/{name}-{id}", ARNMember: "ExportArn",
			NameMember: "Name", Limit: 50,
			Generate: map[string]any{"ExportName": "$name"}},
	},
	Ops: []Op{
		{Name: "CreateExport", Kind: Create, Resource: "export", From: "Export", Check: bcmExport},
		{Name: "GetExport", Kind: Read, Resource: "export", Lookup: "ExportArn"},
		{Name: "ListExports", Kind: List, Resource: "export"},
		{Name: "UpdateExport", Kind: Update, Resource: "export", Lookup: "ExportArn", From: "Export",
			Fields: []string{"Name", "Description", "DataQuery", "DestinationConfigurations", "RefreshCadence"}, Check: bcmExportUpdate, Merged: bcmExportReplace},
		{Name: "DeleteExport", Kind: Delete, Resource: "export", Lookup: "ExportArn"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Exports are stored definitions: the query is kept as text and never run, no table is read, nothing is written to Amazon S3 and no file, refresh or delivery happens. The export reports no ExportStatus and no LastRefreshedAt because nothing ever runs. GetTable and ListTables return UnknownOperationException with HTTP 501 because the table schemas are AWS-owned data.",
		"QueryStatement must be a SELECT statement but is not parsed, so unknown tables and columns are accepted; the S3 bucket, prefix and Region are stored without being checked or contacted. Export names are not unique. UpdateExport replaces the definition, so it needs the full Export and drops a Description the request omits, and an ExportArn inside Export must equal the ExportArn being updated.",
		"Exports per Region are a local limit, not a Service Quota. The data exports service is available in us-east-1 only in AWS; the simulator serves it in every Region it serves.",
	},
}

// bcmExport requires a SELECT query, the documented form of an export query.
func bcmExport(input map[string]any) error {
	export, _ := input["Export"].(map[string]any)
	query, _ := export["DataQuery"].(map[string]any)
	statement, _ := query["QueryStatement"].(string)
	fields := strings.Fields(statement)
	if len(fields) < 2 || strings.ToLower(fields[0]) != "select" {
		return invalid("QueryStatement must be a SELECT statement.")
	}
	return nil
}

// bcmExportUpdate applies the same query rule and refuses an Export that
// names another export's ARN.
func bcmExportUpdate(input map[string]any) error {
	if err := bcmExport(input); err != nil {
		return err
	}
	export, _ := input["Export"].(map[string]any)
	if arn, ok := export["ExportArn"]; ok {
		if arn != input["ExportArn"] {
			return invalid("The ExportArn of Export must equal ExportArn.")
		}
		delete(export, "ExportArn")
	}
	return nil
}

// bcmExportReplace keeps the list name current and makes an update replace
// the optional description.
func bcmExportReplace(document, supplied map[string]any) error {
	document["ExportName"] = document["Name"]
	if _, ok := supplied["Description"]; !ok {
		delete(document, "Description")
	}
	return nil
}

var braketQPUDevice = regexp.MustCompile(`^arn:aws(?:-[a-z0-9]+)*:braket:(?:[a-z0-9]+-)+[0-9]+::device/qpu/[a-z0-9]+(?:-[a-z0-9]+)*/[A-Za-z0-9][A-Za-z0-9._-]*$`)

var braket = &Service{
	Model: "braket", Title: "Amazon Braket", IAMPrefix: "braket", Issues: []int{250},
	Resources: []*Resource{
		{Kind: "spendingLimit", Shape: "SpendingLimitSummary", ID: "uuid",
			ARN: "arn:{partition}:braket:{region}:{account}:spending-limit/{id}", ARNMember: "spendingLimitArn", Limit: 50,
			Generate: map[string]any{"queuedSpend": "0", "totalSpend": "0", "createdAt": "$now", "updatedAt": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateSpendingLimit", Kind: Create, Resource: "spendingLimit", Check: braketLimit},
		{Name: "SearchSpendingLimits", Kind: List, Resource: "spendingLimit"},
		{Name: "UpdateSpendingLimit", Kind: Update, Resource: "spendingLimit", Lookup: "spendingLimitArn", Accept: []string{"clientToken"},
			Fields: []string{"spendingLimit", "timePeriod"}, Check: braketLimit, Merged: braketPeriod, Touch: []string{"updatedAt"}},
		{Name: "DeleteSpendingLimit", Kind: Delete, Resource: "spendingLimit", Lookup: "spendingLimitArn"},
		{Name: "GetDevice", Kind: Native, Handle: braketGetDevice},
		{Name: "SearchDevices", Kind: Native, Handle: braketSearchDevices},
		{Name: "CreateQuantumTask", Kind: Native, Handle: braketCreateQuantumTask},
		{Name: "GetQuantumTask", Kind: Native, Handle: braketGetQuantumTask},
		{Name: "SearchQuantumTasks", Kind: Native, Handle: braketSearchQuantumTasks},
		{Name: "CancelQuantumTask", Kind: Native, Handle: braketCancelQuantumTask},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Spending limits are stored records and are never enforced: nothing is billed, so queuedSpend and totalSpend stay 0, and quantum tasks on SV1 do not count against them.",
		"deviceArn must have the documented ARN shape of a regional Braket QPU, including provider and device ID; simulator ARNs are refused. No device catalog lookup is performed, so a matching ARN is not proof of availability. spendingLimit must be a non-negative decimal number of US dollars and endAt must follow startAt. GetSpendingLimit does not exist in the official API: spending limits are read only through SearchSpendingLimits, which returns every stored limit; its filters member is refused. Create client tokens are stored with the idempotent create, update client tokens are accepted and not recorded.",
		"The device catalog holds one device: the simulator's own state-vector backend, served under the ARN of the on-demand simulator SV1 (arn:aws:braket:::device/quantum-simulator/amazon/sv1, deviceName SV1, providerName Amazon Braket, SIMULATOR, ONLINE) in us-east-1 and us-west-2, the simulator Regions the Braket developer guide lists for SV1. It is not AWS's SV1: its deviceCapabilities describe what it runs (OpenQASM 3 programs of up to 12 qubits and 10000 gates, simulator limits; 1 to 50000 shots, the documented SV1 shot maximum; no result types, pragmas, modifiers or inputs; gates cnot, cy, cz, h, i, phaseshift, rx, ry, rz, s, si, swap, t, ti, v, vi, x, y, z with the matrices of the Amazon Braket default simulator). GetDevice answers ResourceNotFoundException for every other ARN and in the other Regions, where SearchDevices lists nothing; SearchDevices takes only the deviceArn filter.",
		"CreateQuantumTask runs the task inside the request: the program (OPENQASM 3 header, qubit and bit declarations, the listed gates with constant angle expressions of numbers and pi, measure statements after all gates; without a measure every qubit is measured) is checked first, anything else is ValidationException and stores nothing. The state vector is simulated outside the write transaction and the shots are sampled with a generator seeded from the task ARN, so a task's measurements are reproducible but they are not the output of AWS hardware or of AWS's SV1. The write transaction stores <outputS3KeyPrefix without a trailing slash>/<task id>/results.json (a braket.task_result.gate_model_task_result v1 document with measurements, measuredQubits, taskMetadata and additionalMetadata.action) in the local S3 bucket outputS3Bucket of the request's Region and the task; a missing bucket, a bucket of another Region or an invalid key is ValidationException with nothing stored. The task is COMPLETED with numSuccessfulShots equal to shots when the call returns; CREATED, QUEUED, RUNNING, FAILED, CANCELLING and CANCELLED never occur, so GetQuantumTask with additionalAttributeNames QueueInfo returns queue QUANTUM_TASKS_QUEUE, queuePriority Normal, position None and the message the Braket SDK documents for a COMPLETED task, and CancelQuantumTask answers ConflictException (the documented error for a conflict; the reference does not state the answer for a finished task). The directory layout and the results.json name follow the Braket SDK, which reads <outputS3Directory>/results.json.",
		"Refused with ValidationException: shots 0 (result types) or above 50000, an action other than braket.ir.openqasm.program version 1 or with inputs, deviceParameters that are not one JSON object or name another schema, jobToken, associations, experimentalCapabilities ALL, outputS3KeyPrefix with ../, ./ or {}[]<>\\|^~`%#\" (documented), control characters, and a result key over 1024 bytes. deviceParameters are stored and echoed (\"{}\" when omitted, a simulator choice); the backend takes the qubit count from the program.",
		"IAM: CreateQuantumTask checks braket:CreateQuantumTask on the device ARN and on the new quantum-task ARN and braket:TagResource when tags are sent; GetDevice uses the device ARN, GetQuantumTask and CancelQuantumTask the task ARN, SearchDevices and SearchQuantumTasks *. Braket writes the result file itself, so no S3 permission of the caller is evaluated. A clientToken replayed within 24 hours with the same request returns the first task; with another request it is ValidationException.",
		"SearchQuantumTasks takes the filters quantumTaskArn, deviceArn, jobArn and status with EQUAL (any of the values) and createdAt with LT, LTE, EQUAL, GT, GTE or BETWEEN (RFC 3339 values); several filters must all match. It lists in creation order, 100 per page unless maxResults says otherwise (the default is a simulator choice), with a nextToken bound to the Region and filters. Tasks are kept for 90 days after createdAt and at most 1000 per Region (ServiceQuotaExceededException beyond), simulator limits; expired tasks are not returned and are removed by the next CreateQuantumTask of the Region. The result files stay in S3.",
		"Hybrid jobs (CreateJob, GetJob, SearchJobs, CancelJob) return UnknownOperationException with HTTP 501. No QPU, DM1, TN1, analog Hamiltonian program, program set, reservation or cost is simulated.",
	},
}

// braketLimit checks the documented members of a spending limit.
func braketLimit(input map[string]any) error {
	if arn, ok := input["deviceArn"].(string); ok && !braketQPUDevice.MatchString(arn) {
		return invalid("deviceArn must identify a physical Braket QPU, not a simulator.")
	}
	if amount, ok := input["spendingLimit"].(string); ok {
		if value, err := strconv.ParseFloat(amount, 64); err != nil || value < 0 || math.IsInf(value, 0) || math.IsNaN(value) {
			return invalid("spendingLimit must be a non-negative decimal number of US dollars.")
		}
	}
	return braketPeriodOf(input["timePeriod"])
}

func braketPeriodOf(period any) error {
	p, _ := period.(map[string]any)
	start, startOK := braketSeconds(p["startAt"])
	end, endOK := braketSeconds(p["endAt"])
	if startOK && endOK && end <= start {
		return invalid("endAt of timePeriod must be after startAt.")
	}
	return nil
}

// braketSeconds reads an epoch time as a request decodes it or as it is stored.
func braketSeconds(value any) (float64, bool) {
	switch v := value.(type) {
	case time.Time:
		return float64(v.UnixNano()) / 1e9, true
	case string:
		t, err := time.Parse(time.RFC3339Nano, v)
		return float64(t.UnixNano()) / 1e9, err == nil
	}
	return Number(value)
}

// braketPeriod checks the merged period, because an update can supply only
// one of its ends.
func braketPeriod(document, _ map[string]any) error {
	return braketPeriodOf(document["timePeriod"])
}

var artifact = &Service{
	Model: "artifact", Title: "AWS Artifact", IAMPrefix: "artifact", Issues: []int{252}, Global: true,
	Resources: []*Resource{
		{Kind: "accountSettings", Shape: "AccountSettings", Singleton: true, ID: "name",
			ARN: "arn:{partition}:artifact::{account}:account-settings", NameMember: "notificationSubscriptionStatus",
			Generate: map[string]any{"notificationSubscriptionStatus": "NOT_SUBSCRIBED"}},
	},
	Ops: []Op{
		{Name: "GetAccountSettings", Kind: Read, Resource: "accountSettings"},
		{Name: "PutAccountSettings", Kind: Put, Resource: "accountSettings"},
		{Name: "ListReports", Kind: Native, Handle: artifactHandle},
		{Name: "GetReportMetadata", Kind: Native, Handle: artifactHandle},
		{Name: "GetTermForReport", Kind: Native, Handle: artifactHandle},
		{Name: "GetReport", Kind: Native, Handle: artifactHandle},
		{Name: "ListCustomerAgreements", Kind: Native, Handle: artifactHandle},
	},
	Bounds: []string{
		"AWS Artifact reports are compliance documents AWS publishes, and a customer agreement exists only after an account accepted an agreement; the pinned model has no operation that authors either. The simulator therefore has none of its own: reports and customer agreements come only from a JSON file the operator names with --artifact-documents-file, and every record in it is operator-supplied synthetic data, not an AWS compliance report and not an agreement with AWS. The file is validated whole at start-up against the official ReportDetail and CustomerAgreementSummary shapes (a bad file stops the start; the account in a customer agreement ARN is checked when the engine starts, after the state database is opened), is read once, and cannot be changed while the process runs. Without the file ListReports and ListCustomerAgreements return empty lists and the three operations on one report answer ResourceNotFoundException with HTTP 404.",
		"File limits are the simulator's choice: 1 MiB, 300 reports and 300 customer agreements. A report needs id and version and may carry every other ReportDetail member except arn and deletedAt; the simulator sets arn to arn:aws:artifact:us-east-1::report/<id>:<version>, the format of the service authorization reference with the Region the user guide's IAM examples use. state can only be PUBLISHED because how AWS lists an unpublished report is not documented. The simulator holds one version of a report: GetReportMetadata without reportVersion returns it, and any other reportVersion answers ResourceNotFoundException. A customer agreement needs id and an arn that begins with arn:aws:artifact::<account>:customer-agreement/; awsAccountId is the simulator account and state is always ACTIVE, because ListCustomerAgreements lists active customer agreements. effectiveEnd, organizationArn and any state other than ACTIVE are refused in the file. Timestamps in the file are ISO 8601 text no finer than a millisecond, within the years 0001 to 9999 in UTC.",
		"ListReports and ListCustomerAgreements return records in file order. maxResults is 1 to 300 as modeled; when it is omitted the page holds up to 300 records, which is the simulator's choice because the model documents no default; with the file limit of 300 that is every record. A nextToken is bound to its operation and to the content of the file, so a token is refused with ValidationException after a restart with a different file. Errors carry the modeled code and a message only: the resourceId, resourceType, reason and fieldList members are not returned.",
		"Authorization uses the actions of the service authorization reference: artifact:ListReports and artifact:ListCustomerAgreements on *, and artifact:GetReportMetadata, artifact:GetTermForReport and artifact:GetReport on the report ARN, evaluated before any answer. With reportVersion the ARN of that version is evaluated whether or not the report is held. Without reportVersion the report is used only when the policy allows the ARN of the held version; a caller without that grant, and every caller of a report that is not held, is answered from the ARN that has * as its version: ResourceNotFoundException when the policy allows that ARN, AccessDeniedException otherwise. A caller who may not read a report therefore gets the same answer whether or not it is held, and a held report that the caller may not read can answer ResourceNotFoundException. AWS documents no rule for which ARN a request without reportVersion is evaluated on; this rule is the simulator's. The artifact:ReportCategory and artifact:ReportSeries condition keys are not supplied to the policy evaluation. AccessDeniedException is HTTP 403.",
		"GetTermForReport and GetReport serve the content the operator supplied with a report as termDocument and reportDocument, each {\"text\": ...} (served as text/plain) or {\"pdf\": ...} (a PDF in base64, served as application/pdf); a report has both or neither, and without them both operations answer ResourceNotFoundException. GetTermForReport returns a term token and a URL of the terms; GetReport takes the token and returns a URL of the report. AWS returns presigned Amazon S3 URLs: here documentPresignedUrl is a URL of the simulator's own numeric loopback listener that works without an access token for whoever holds it, for 5 minutes; a browser that follows it from a page of another site gets HTTP 403. A term token is bound to the caller and the report, can be used again and lasts 15 minutes; any other token answers ValidationException. AWS documents none of these lifetimes, the reuse or the error: they are the simulator's choice. Tokens and URLs are signed with a key of the running process and not stored, so a restart ends them. Passing the token is the only acceptance: no acceptance is recorded, acceptanceType changes nothing, and no watermark is added.",
		"Accepting and terminating an agreement, agreement listing, report versions and compliance inquiries are operations of the current API reference that the pinned botocore 1.41.6 model does not contain, so the simulator cannot serve them.",
		"Only the account notification setting is stored in SQLite: no notification is ever sent to anyone. The setting starts as NOT_SUBSCRIBED before the first Put. The service is one global scope in the simulator, so the setting and the operator file are shared by every Region the simulator serves and a report ARN does not follow the signing Region.",
	},
}

var aiopsGroup = &Service{
	Model: "aiops", Title: "Amazon CloudWatch investigations", IAMPrefix: "aiops", Issues: []int{294},
	Resources: []*Resource{
		{Kind: "investigationGroup", Shape: "GetInvestigationGroupResponse", Summary: "ListInvestigationGroupsModel", ID: "alnum:16",
			ARN: "arn:{partition}:aiops:{region}:{account}:investigation-group/{id}", ARNMember: "arn",
			NameMember: "name", Unique: true, Limit: 1, Cascade: true, TagOnCreate: "TagResource",
			Generate: map[string]any{"retentionInDays": 90, "isCloudTrailEventHistoryEnabled": true,
				"encryptionConfiguration": map[string]any{"type": "AWS_OWNED_KEY"}, "createdBy": "$account", "lastModifiedBy": "$account"}},
		{Kind: "policy", Shape: "GetInvestigationGroupPolicyResponse", Singleton: true, ID: "name", Parent: "investigationGroup", ParentMember: "investigationGroupArn",
			ARN: "arn:{partition}:aiops:{region}:{account}:investigation-group/{parent}/policy", NameMember: "policy",
			Generate: map[string]any{"investigationGroupArn": "$parentArn"}},
	},
	Ops: []Op{
		// The service authorization reference gives the create and the list no resource type.
		{Name: "CreateInvestigationGroup", Kind: Create, Resource: "investigationGroup", Check: aiopsGroupCheck, PassRoles: []string{"roleArn"},
			AuthorizeResource: func(*request, string) string { return "*" }},
		{Name: "GetInvestigationGroup", Kind: Read, Resource: "investigationGroup", Lookup: "identifier"},
		{Name: "ListInvestigationGroups", Kind: List, Resource: "investigationGroup", ListRequiresWildcard: true},
		{Name: "UpdateInvestigationGroup", Kind: Update, Resource: "investigationGroup", Lookup: "identifier",
			Fields: []string{"roleArn", "encryptionConfiguration", "tagKeyBoundaries", "chatbotNotificationChannel", "isCloudTrailEventHistoryEnabled", "crossAccountConfigurations"},
			Check:  aiopsGroupCheck, PassRoles: []string{"roleArn"}},
		{Name: "DeleteInvestigationGroup", Kind: Delete, Resource: "investigationGroup", Lookup: "identifier"},
		{Name: "PutInvestigationGroupPolicy", Kind: Put, Resource: "policy", Parent: "identifier", AuthorizeParent: true, Check: aiopsPolicy},
		{Name: "GetInvestigationGroupPolicy", Kind: Read, Resource: "policy", Parent: "identifier", AuthorizeParent: true},
		{Name: "DeleteInvestigationGroupPolicy", Kind: Delete, Resource: "policy", Parent: "identifier", AuthorizeParent: true},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"The investigation group and its resource policy are stored configuration: no investigation, investigation event or finding exists, nothing is scanned or analyzed, no role is assumed, no chat message is sent and no CloudWatch alarm can start an investigation. The policy is stored as text and is not evaluated, so it neither grants nor denies access.",
		"One investigation group is allowed per Region, as in AWS. createdAt and lastModifiedAt are not reported, createdBy and lastModifiedBy report the account ID, and the retention default of 90 days, the AWS-owned key and CloudTrail event history enabled are stored as the documented defaults. An encryptionConfiguration must have type, and kmsKeyId with the type CUSTOMER_MANAGED_KMS_KEY only. The role, the KMS key, the SNS topic, chat application configurations and cross-account roles are stored without being resolved.",
		"UpdateInvestigationGroup cannot change the name or retention, as the official operation offers neither. A group that has no policy reports only its ARN from GetInvestigationGroupPolicy instead of failing. Deleting a group deletes its policy.",
		"IAM follows the service authorization reference: CreateInvestigationGroup and UpdateInvestigationGroup also need iam:PassRole on the roleArn they send, CreateInvestigationGroup with tags also needs aiops:TagResource on the new group, and CreateInvestigationGroup and ListInvestigationGroups have no resource type, so a policy allows them only on *. The three operations on the resource policy are authorized on the group. A refused request stores nothing. IAM of the simulator does not accept a policy with the condition key iam:PassedToService, aws:RequestTag or aws:TagKeys. Not checked: crossAccountConfigurations sourceRoleArn, for which the reference does not say whether iam:PassRole applies, and the kms permissions the user guide asks of the caller for a customer managed key.",
	},
}

// The catalog and native SNS construct commercial-partition ARNs. This only
// checks their syntax; it does not look up topics or send notifications.
var aiopsSNSTopicARN = regexp.MustCompile(`^arn:aws:sns:(?:[a-z0-9]+-)+[0-9]+:[0-9]{12}:(?:[A-Za-z0-9_-]{1,256}|[A-Za-z0-9_-]{1,251}\.fifo)$`)

// aiopsGroupCheck applies the documented notification channel and key rules.
func aiopsGroupCheck(input map[string]any) error {
	if channel, ok := input["chatbotNotificationChannel"].(map[string]any); ok {
		for topic := range channel {
			if !aiopsSNSTopicARN.MatchString(topic) {
				return invalid("The keys of chatbotNotificationChannel must be Amazon SNS topic ARNs.")
			}
		}
	}
	if encryption, ok := input["encryptionConfiguration"].(map[string]any); ok &&
		(encryption["type"] == nil || (encryption["type"] == "CUSTOMER_MANAGED_KMS_KEY") != (encryption["kmsKeyId"] != nil)) {
		return invalid("encryptionConfiguration needs type, and kmsKeyId with the type CUSTOMER_MANAGED_KMS_KEY only.")
	}
	return nil
}

// aiopsPolicy requires the policy to be a JSON object.
func aiopsPolicy(input map[string]any) error {
	text, _ := input["policy"].(string)
	var document map[string]any
	if err := json.Unmarshal([]byte(text), &document); err != nil || document == nil {
		return invalid("policy must be a JSON object.")
	}
	return nil
}
