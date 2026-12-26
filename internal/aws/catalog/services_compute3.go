package catalog

import (
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Reviewed bounded specifications for AWS Batch, AWS Outposts, AWS Parallel
// Computing Service and AWS Serverless Application Repository. Apart from the
// jobs of AWS Batch (batch_jobs.go), each binds only official operations whose
// effect is configuration metadata: no cluster, node or Outpost hardware
// exists, and no hardware is ordered.

// batchNamePattern is the documented "up to 128 letters ... uppercase and
// lowercase letters, numbers, hyphens (-), and underscores (_)" of Batch names.
var batchNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

var batch = &Service{
	Model: "batch", Title: "AWS Batch", IAMPrefix: "batch", Issues: []int{105},
	Resources: []*Resource{
		{Kind: "schedulingPolicy", Shape: "SchedulingPolicyDetail", Summary: "SchedulingPolicyListingDetail", ID: "name",
			ARN:       "arn:{partition}:batch:{region}:{account}:scheduling-policy/{name}",
			ARNMember: "arn", NameMember: "name", Unique: true, Limit: 50, InUse: "ClientException",
			InUseMessage: "The scheduling policy is still referenced by a job queue."},
		{Kind: "consumableResource", Shape: "DescribeConsumableResourceResponse", Summary: "ConsumableResourceSummary", ID: "name",
			ARN:       "arn:{partition}:batch:{region}:{account}:consumable-resource/{name}",
			ARNMember: "consumableResourceArn", NameMember: "consumableResourceName", Unique: true, Limit: 50,
			Generate: map[string]any{"resourceType": "REPLENISHABLE", "totalQuantity": 0, "inUseQuantity": 0}},
		{Kind: "computeEnvironment", Shape: "ComputeEnvironmentDetail", ID: "name",
			ARN:       "arn:{partition}:batch:{region}:{account}:compute-environment/{name}",
			ARNMember: "computeEnvironmentArn", NameMember: "computeEnvironmentName", Unique: true, Limit: 50, At: batchEnvironmentAt,
			Generate: map[string]any{"state": "ENABLED", "status": "CREATING", "uuid": "$uuid"}},
		{Kind: "jobQueue", Shape: "JobQueueDetail", ID: "name",
			ARN:       "arn:{partition}:batch:{region}:{account}:job-queue/{name}",
			ARNMember: "jobQueueArn", NameMember: "jobQueueName", Unique: true, Limit: 50, Cascade: true,
			Refs:     map[string]string{"schedulingPolicyArn": "schedulingPolicy"},
			Generate: map[string]any{"state": "ENABLED", "status": "VALID", "computeEnvironmentOrder": []any{}}},
		{Kind: "job", Shape: "JobDetail", Summary: "JobSummary", ID: "uuid", Parent: "jobQueue",
			ARN: "arn:{partition}:batch:{region}:{account}:job/{id}", ARNMember: "jobArn", NameMember: "jobName", IDMember: "jobId",
			Limit: batchJobsPerQueue, IdentityOnly: true},
		// The descriptor uses the ARN as the row identity so two revisions
		// of the same jobDefinitionName do not become the same Console row.
		{Kind: "jobDefinition", Shape: "JobDefinition", ID: "name",
			ARN: "arn:{partition}:batch:{region}:{account}:job-definition/{id}", ARNMember: "jobDefinitionArn",
			Unique: true, Limit: batchDefinitionLimit},
		{Kind: "serviceEnvironment", Shape: "ServiceEnvironmentDetail", ID: "name",
			ARN:       "arn:{partition}:batch:{region}:{account}:service-environment/{name}",
			ARNMember: "serviceEnvironmentArn", NameMember: "serviceEnvironmentName", Unique: true, Limit: 50,
			Generate: map[string]any{"state": "ENABLED", "status": "VALID"}},
	},
	Ops: []Op{
		{Name: "CreateSchedulingPolicy", Kind: Create, Resource: "schedulingPolicy", Check: batchSchedulingPolicy},
		{Name: "DescribeSchedulingPolicies", Kind: List, Resource: "schedulingPolicy", Names: "arns"},
		{Name: "ListSchedulingPolicies", Kind: List, Resource: "schedulingPolicy"},
		{Name: "UpdateSchedulingPolicy", Kind: Update, Resource: "schedulingPolicy", Lookup: "arn", Fields: []string{"fairsharePolicy"}, Check: batchSchedulingPolicy},
		{Name: "DeleteSchedulingPolicy", Kind: Delete, Resource: "schedulingPolicy", Lookup: "arn"},
		{Name: "CreateConsumableResource", Kind: Create, Resource: "consumableResource", Check: batchConsumableResource},
		{Name: "DescribeConsumableResource", Kind: Read, Resource: "consumableResource", Lookup: "consumableResource"},
		{Name: "ListConsumableResources", Kind: List, Resource: "consumableResource"},
		{Name: "DeleteConsumableResource", Kind: Delete, Resource: "consumableResource", Lookup: "consumableResource"},
		{Name: "CreateComputeEnvironment", Kind: Create, Resource: "computeEnvironment", Check: batchComputeEnvironment},
		{Name: "DescribeComputeEnvironments", Kind: List, Resource: "computeEnvironment", Names: "computeEnvironments"},
		{Name: "UpdateComputeEnvironment", Kind: Update, Resource: "computeEnvironment", Lookup: "computeEnvironment",
			Fields: []string{"state", "unmanagedvCpus", "serviceRole", "updatePolicy", "context"}, Merged: batchUpdateComputeEnvironment},
		{Name: "DeleteComputeEnvironment", Kind: Delete, Resource: "computeEnvironment", Lookup: "computeEnvironment", CheckDelete: batchCheckDeleteComputeEnvironment},
		{Name: "CreateJobQueue", Kind: Create, Resource: "jobQueue", Check: batchCreateJobQueue},
		{Name: "DescribeJobQueues", Kind: List, Resource: "jobQueue", Names: "jobQueues"},
		{Name: "UpdateJobQueue", Kind: Update, Resource: "jobQueue", Lookup: "jobQueue",
			Fields: []string{"state", "schedulingPolicyArn", "priority", "computeEnvironmentOrder", "serviceEnvironmentOrder", "jobStateTimeLimitActions"},
			Check:  batchJobQueue, Merged: batchUpdateJobQueue, CheckReplacement: batchPreserveJobQueuePolicyMode},
		{Name: "DeleteJobQueue", Kind: Delete, Resource: "jobQueue", Lookup: "jobQueue", CheckDelete: batchRequireDisabledJobQueue, Record: batchQueueDeleting},
		{Name: "SubmitJob", Kind: Create, Resource: "job", Parent: "jobQueue", Check: batchCheckSubmit, Handle: batchSubmitJob, Described: true},
		{Name: "DescribeJobs", Kind: List, Resource: "job", Through: "jobs", Names: "jobs", Handle: batchDescribeJobs, Described: true},
		{Name: "ListJobs", Kind: List, Resource: "job", Parent: "jobQueue", Handle: batchListJobs, Described: true,
			// Without a filter only RUNNING jobs are listed.
			Fixed: map[string]any{"filters": []any{map[string]any{"name": "AFTER_CREATED_AT", "values": []any{"0"}}}}},
		{Name: "CancelJob", Kind: Native, Handle: batchCancelJob},
		{Name: "TerminateJob", Kind: Native, Handle: batchCancelJob},
		{Name: "RegisterJobDefinition", Kind: Create, Resource: "jobDefinition", Check: batchRegisterDefinition, PassRoles: []string{"containerProperties.executionRoleArn"}},
		{Name: "DescribeJobDefinitions", Kind: List, Resource: "jobDefinition", Names: "jobDefinitions"},
		{Name: "DeregisterJobDefinition", Kind: Update, Resource: "jobDefinition", Edit: true, Lookup: "jobDefinition",
			Check: batchDeregisterDefinition, Set: map[string]any{"status": "INACTIVE"}, CheckReplacement: batchRequireActiveDefinition},
		{Name: "CreateServiceEnvironment", Kind: Create, Resource: "serviceEnvironment", Check: batchServiceEnvironment},
		{Name: "DescribeServiceEnvironments", Kind: List, Resource: "serviceEnvironment", Names: "serviceEnvironments"},
		{Name: "UpdateServiceEnvironment", Kind: Update, Resource: "serviceEnvironment", Lookup: "serviceEnvironment",
			Fields: []string{"state", "capacityLimits"}, Check: batchServiceEnvironment},
		{Name: "DeleteServiceEnvironment", Kind: Delete, Resource: "serviceEnvironment", Lookup: "serviceEnvironment"},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"SubmitJob, DescribeJobs, ListJobs, CancelJob and TerminateJob serve single-container jobs that run in the simulator's own Python 3.12.16, one at a time. A job runs only when its definition has the platform capability FARGATE, its image is the official python:3.12 image and its command is python3 -c with the source, and when its queue has an ENABLED and VALID compute environment with enough maxvCpus. A job with another image or command ends FAILED without an attempt, and a job without such an environment stays RUNNABLE; statusReason says why. One attempt has at most 30 seconds and 256 KiB of output. The output, at most 500 lines, goes to the CloudWatch Logs group /aws/batch/job with the execution role of the job; the newest 100 attempts keep their log stream. Array and multi-node jobs, share identifiers, secrets, job roles, volumes, network and log configuration are refused by name. Each queue keeps its newest 100 jobs, and deleting a queue deletes them.",
		"A MANAGED compute environment of type FARGATE or FARGATE_SPOT with subnets and security groups, which are not looked up, is VALID; a member that does not apply to Fargate resources makes it INVALID. EC2, SPOT, EKS and UNMANAGED environments stay CREATING, because no instance, cluster or node exists. statusReason says why. Scheduling policies, consumable resources and service environments are stored configuration. SubmitServiceJob, TerminateServiceJob, ListServiceJobs, DescribeServiceJob, ListJobsByConsumableResource, GetJobQueueSnapshot and every other official operation not bound here return UnknownOperationException with HTTP 501.",
		"RegisterJobDefinition accepts a single-container definition for EC2 or FARGATE with an image name (optional tag, no port or digest), command, environment, executionRoleArn, exactly one VCPU and one MEMORY resource requirement, parameters, retryStrategy and timeout; every other member, including roles of the job, volumes, secrets and registration tags, is refused. It assigns successive name:revision ARNs starting at 1. DescribeJobDefinitions returns stored active and inactive revisions, filters by name or status, and supports pages of 1 to 100 or an exclusive list of exact revision identifiers. DeregisterJobDefinition marks an existing active revision INACTIVE; inactive revisions remain readable and count toward the 50-revision local per-region limit, with no timed purge. Existing tag operations use the exact stored revision ARN, including inactive revisions.",
		"UpdateConsumableResource is not implemented: its SET, ADD and SUBTRACT quantity operations need the in-use accounting of jobs that consume them, which the simulator does not run, so total quantities are fixed at creation and availableQuantity always equals totalQuantity.",
		"Describe operations fail with ClientException (HTTP 400) when a named compute environment, job queue, service environment or scheduling policy does not exist, where AWS omits it from the result; Describe by name accepts a name or an ARN. ListConsumableResources filters are refused, and createdAt of a consumable resource is not reported because the stored clock is not epoch milliseconds.",
		"References are stored without being resolved: the compute environments and service environments of a job queue order, subnets, security groups, launch templates, instance roles, service roles, EKS clusters and Spot fleet roles are not checked, a queue is VALID at once even if its compute environments are not (its jobs then wait), and UpdateComputeEnvironment changes only state, unmanagedvCpus, serviceRole, updatePolicy and context (computeResources updates are refused). A schedulingPolicyArn must name a stored scheduling policy. A FIFO job queue cannot acquire a fair-share scheduling policy on update; a fair-share queue may replace its policy but not remove it. Deleting a scheduling policy still referenced by any job queue returns ClientException (HTTP 400) and leaves both records unchanged. Deleting a job queue requires DISABLED state; an ENABLED queue returns ClientException (HTTP 400) and is unchanged. Deleting a compute environment requires DISABLED state and removal from every local job queue in its Region. A refusal returns ClientException (HTTP 400) and preserves the configuration. A service environment can still be deleted while referenced.",
		"Job queue time-limit actions are configuration only: each timeout must be 600 to 86400 seconds. For a nonempty action list, the queue type or its environment order must identify one family: container queues accept CANCEL and SageMaker Training queues accept TERMINATE. No action is executed.",
		"Names are 1 to 128 letters, digits, hyphens or underscores. A compute environment's containerOrchestrationType is ECS, or EKS when eksConfiguration is given; MANAGED compute environments require computeResources, UNMANAGED creation requires a nonblank serviceRole reference, unmanagedvCpus applies only to UNMANAGED ones, and Fargate compute resources refuse ec2KeyPair and instanceRole. A job queue holds at most three compute environments and cannot use both order families. On update, an empty order can clear the old family while setting the other in the same request. Fair-share policies accept computeReservation 0 to 99 and shareDecaySeconds 0 to 604800. Each Region holds at most 50 resources of each kind (local limit). Tags apply to every kind by ARN.",
	},
}

func batchName(input map[string]any, member string) error {
	if name, ok := input[member].(string); ok && !batchNamePattern.MatchString(name) {
		return invalid("%s must be 1 to 128 letters, digits, hyphens or underscores.", member)
	}
	return nil
}

// batchRange applies an inclusive integer range to a member when present.
func batchRange(values map[string]any, member string, low, high int64) error {
	if n, ok := values[member].(int64); ok && (n < low || n > high) {
		return invalid("%s must be from %d to %d.", member, low, high)
	}
	return nil
}

func batchSchedulingPolicy(input map[string]any) error {
	if err := batchName(input, "name"); err != nil {
		return err
	}
	policy, _ := input["fairsharePolicy"].(map[string]any)
	if err := batchRange(policy, "shareDecaySeconds", 0, 604800); err != nil {
		return err
	}
	return batchRange(policy, "computeReservation", 0, 99)
}

func batchConsumableResource(input map[string]any) error {
	if err := batchName(input, "consumableResourceName"); err != nil {
		return err
	}
	if kind, ok := input["resourceType"].(string); ok && kind != "REPLENISHABLE" && kind != "NON_REPLENISHABLE" {
		return invalid("resourceType must be REPLENISHABLE or NON_REPLENISHABLE.")
	}
	total, _ := input["totalQuantity"].(int64)
	if total < 0 {
		return invalid("totalQuantity must be non-negative.")
	}
	input["availableQuantity"] = total
	return nil
}

func batchComputeEnvironment(input map[string]any) error {
	if err := batchName(input, "computeEnvironmentName"); err != nil {
		return err
	}
	resources, hasResources := input["computeResources"].(map[string]any)
	switch input["type"] {
	case "MANAGED":
		if !hasResources {
			return invalid("computeResources is required for a MANAGED compute environment.")
		}
		if _, ok := input["unmanagedvCpus"]; ok {
			return invalid("unmanagedvCpus is only supported for an UNMANAGED compute environment.")
		}
	default:
		if hasResources {
			return invalid("computeResources applies only to a MANAGED compute environment.")
		}
		role, _ := input["serviceRole"].(string)
		if strings.TrimSpace(role) == "" {
			return invalid("serviceRole is required for an UNMANAGED compute environment.")
		}
	}
	if kind, _ := resources["type"].(string); kind == "FARGATE" || kind == "FARGATE_SPOT" {
		for _, member := range []string{"ec2KeyPair", "instanceRole"} {
			if _, ok := resources[member]; ok {
				return invalid("%s does not apply to Fargate compute resources.", member)
			}
		}
		if subnets, _ := resources["subnets"].([]any); len(subnets) > 16 {
			return invalid("Fargate compute resources hold at most 16 subnets.")
		}
	}
	if _, ok := input["eksConfiguration"]; ok {
		input["containerOrchestrationType"] = "EKS"
	} else {
		input["containerOrchestrationType"] = "ECS"
	}
	return nil
}

func batchUpdateComputeEnvironment(document, supplied map[string]any) error {
	if _, ok := supplied["unmanagedvCpus"]; ok && document["type"] != "UNMANAGED" {
		return invalid("unmanagedvCpus is only supported for an UNMANAGED compute environment.")
	}
	return nil
}

func batchCreateJobQueue(input map[string]any) error {
	if _, compute := input["computeEnvironmentOrder"]; compute {
		if _, service := input["serviceEnvironmentOrder"]; service {
			return invalid("computeEnvironmentOrder and serviceEnvironmentOrder cannot both be supplied.")
		}
	}
	if err := batchJobQueue(input); err != nil {
		return err
	}
	return batchQueueTimeLimits(input)
}

func batchUpdateJobQueue(document, _ map[string]any) error {
	compute, _ := document["computeEnvironmentOrder"].([]any)
	service, _ := document["serviceEnvironmentOrder"].([]any)
	if len(compute) != 0 && len(service) != 0 {
		return invalid("computeEnvironmentOrder and serviceEnvironmentOrder cannot both be populated.")
	}
	return batchQueueTimeLimits(document)
}

// Compare with the current persisted queue in the update transaction, not
// just with the fields supplied to UpdateJobQueue.
func batchPreserveJobQueuePolicyMode(previous, next map[string]any) error {
	before, _ := previous["schedulingPolicyArn"].(string)
	after, _ := next["schedulingPolicyArn"].(string)
	if before == "" && after != "" {
		return invalid("A FIFO job queue cannot acquire a fair-share scheduling policy.")
	}
	return nil
}

// Queue creation accepts unresolved compute environment identifiers. Match
// the saved order by exact name or ARN without changing that write contract.
func batchCheckDeleteComputeEnvironment(db querier, environment row) error {
	if environment.Document["state"] != "DISABLED" {
		return Failure("ClientException", "The compute environment must be DISABLED before it can be deleted.")
	}
	queues, err := list(db, environment.Service, environment.Region, "jobQueue", "")
	if err != nil {
		return err
	}
	for _, queue := range queues {
		for _, reference := range refValues(queue.Document, "computeEnvironmentOrder[].computeEnvironment") {
			if reference == environment.ARN || reference == environment.Name {
				return Failure("ClientException", "The compute environment is still referenced by a job queue.")
			}
		}
	}
	return nil
}

// AWS Batch requires disabling submissions before deleting a job queue.
func batchRequireDisabledJobQueue(_ querier, queue row) error {
	if queue.Document["state"] != "DISABLED" {
		return Failure("ClientException", "The job queue must be DISABLED before it can be deleted.")
	}
	return nil
}

// Validate using the effective queue configuration: an update may supply just
// new actions, or replace an environment order while retaining its old actions.
func batchQueueTimeLimits(queue map[string]any) error {
	actions, _ := queue["jobStateTimeLimitActions"].([]any)
	if len(actions) == 0 {
		return nil
	}
	compute, _ := queue["computeEnvironmentOrder"].([]any)
	service, _ := queue["serviceEnvironmentOrder"].([]any)
	container, training := len(compute) != 0, len(service) != 0
	switch queue["jobQueueType"] {
	case "ECS", "EKS", "ECS_FARGATE":
		container = true
	case "SAGEMAKER_TRAINING":
		training = true
	}
	if container == training {
		return invalid("Job queue time-limit actions require one unambiguous container or service environment family.")
	}
	want := "CANCEL"
	if training {
		want = "TERMINATE"
	}
	for _, value := range actions {
		rule, _ := value.(map[string]any)
		seconds, ok := Number(rule["maxTimeSeconds"])
		if !ok || seconds < 600 || seconds > 86400 {
			return invalid("maxTimeSeconds must be from 600 to 86400.")
		}
		if rule["action"] != want {
			return invalid("This job queue accepts only %s time-limit actions.", want)
		}
	}
	return nil
}

func batchJobQueue(input map[string]any) error {
	if err := batchName(input, "jobQueueName"); err != nil {
		return err
	}
	environments, _ := input["computeEnvironmentOrder"].([]any)
	if len(environments) > 3 {
		return invalid("A job queue holds at most three compute environments.")
	}
	for _, item := range environments {
		order, _ := item.(map[string]any)
		if err := batchRange(order, "order", 0, 1<<31-1); err != nil {
			return err
		}
	}
	return nil
}

func batchServiceEnvironment(input map[string]any) error {
	return batchName(input, "serviceEnvironmentName")
}

var outposts = &Service{
	Model: "outposts", Title: "AWS Outposts", IAMPrefix: "outposts", Issues: []int{108},
	Resources: []*Resource{
		{Kind: "site", Shape: "Site", ID: "hex:17:os-",
			ARN:       "arn:{partition}:outposts:{region}:{account}:site/{id}",
			ARNMember: "SiteArn", NameMember: "Name", IDMember: "SiteId", Limit: 50, IdentityOnly: true,
			TagOnCreate: "TagResource", Beside: []string{"OperatingAddress", "ShippingAddress"},
			InitDocument: outpostsDeriveAddress,
			Generate:     map[string]any{"AccountId": "$account"}},
		{Kind: "outpost", Shape: "Outpost", ID: "hex:17:op-",
			ARN:       "arn:{partition}:outposts:{region}:{account}:outpost/{id}",
			ARNMember: "OutpostArn", NameMember: "Name", IDMember: "OutpostId", Limit: 50, IdentityOnly: true,
			TagOnCreate: "TagResource", CheckCreate: outpostsResolveSite,
			Generate: map[string]any{"OwnerId": "$account"}},
	},
	Ops: []Op{
		{Name: "CreateSite", Kind: Create, Resource: "site", AuthorizeResource: outpostsAnySite},
		{Name: "GetSite", Kind: Read, Resource: "site", Lookup: "SiteId"},
		{Name: "UpdateSite", Kind: Update, Resource: "site", Lookup: "SiteId", Fields: []string{"Name", "Description", "Notes"}},
		{Name: "DeleteSite", Kind: Delete, Resource: "site", Lookup: "SiteId", CheckDelete: outpostsCheckDeleteSite},
		{Name: "ListSites", Kind: List, Resource: "site", Handle: outpostsList, Described: true},
		{Name: "GetSiteAddress", Kind: Read, Resource: "site", Lookup: "SiteId", Handle: outpostsSiteAddress},
		{Name: "UpdateSiteAddress", Kind: Update, Resource: "site", Lookup: "SiteId", Handle: outpostsSiteAddress},
		{Name: "UpdateSiteRackPhysicalProperties", Kind: Update, Resource: "site", Lookup: "SiteId", Handle: outpostsRackProperties},
		{Name: "CreateOutpost", Kind: Create, Resource: "outpost", AuthorizeResource: outpostsSiteARN},
		{Name: "GetOutpost", Kind: Read, Resource: "outpost", Lookup: "OutpostId"},
		{Name: "UpdateOutpost", Kind: Update, Resource: "outpost", Lookup: "OutpostId", Fields: []string{"Name", "Description", "SupportedHardwareType"}},
		{Name: "DeleteOutpost", Kind: Delete, Resource: "outpost", Lookup: "OutpostId"},
		{Name: "ListOutposts", Kind: List, Resource: "outpost", Handle: outpostsList, Described: true},
		{Name: "ListAssets", Kind: Read, Resource: "outpost", Lookup: "OutpostIdentifier", Handle: outpostsInventory},
		{Name: "ListAssetInstances", Kind: Read, Resource: "outpost", Lookup: "OutpostIdentifier", Handle: outpostsInventory},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Sites and Outposts are stored records. No Outpost hardware, rack, server, asset, order, shipment, connection or capacity exists: nothing is ordered, shipped, installed or powered on, and an Outpost reports no LifeCycleStatus because the pinned model documents no value to start from. ListAssets and ListAssetInstances look the Outpost up in the Region by ID or ARN, authorize outposts:ListAssets or outposts:ListAssetInstances on its ARN, and return an empty list: no asset is ever installed and no other simulated service places an instance on an Outpost. They issue no NextToken, so any NextToken is refused with ValidationException. CreateOrder, CancelOrder, GetOrder, ListOrders, GetCatalogItem, ListCatalogItems, the capacity task, connection, billing information, instance type and decommission operations return UnknownOperationException with HTTP 501: the catalog is AWS data the simulator does not hold, an order names catalog items, and a capacity task needs installed capacity. Operations that the pinned model does not define, and the Generation and RackScalingType members that the live documentation adds, are not implemented.",
		"A site stores its OperatingAddress and ShippingAddress as given, with the model's required members and patterns, and reports the operating country code, state or region and city. GetSiteAddress returns the stored address of the requested type, or NotFoundException when that address was never stored (the documentation lists NotFoundException but not this case). UpdateSiteAddress replaces the whole address of one type. The simulator has no orders and no active Outposts, so the order and deactivation conflicts the documentation describes cannot occur. Addresses are not verified or geocoded.",
		"RackPhysicalProperties are stored as given from CreateSite and merged member by member by UpdateSiteRackPhysicalProperties. Only the enumerations of the pinned model are checked: whether PowerPhase suits PowerConnector, or UplinkGbps suits OpticalStandard, is not checked and nothing is orderable.",
		"CreateOutpost requires the site to exist in the Region, by ID or by its ARN, and reports SiteId and SiteArn. DeleteSite is refused with ConflictException while an Outpost names the site (the documentation says only that deleting can cause an inconsistent state). Outposts stored by earlier versions may name a site that does not exist and have no SiteArn: they stay readable as stored. AvailabilityZone and AvailabilityZoneId are stored unchecked and neither is required. Identifiers are matched by ID or ARN, never by name.",
		"ListSites and ListOutposts return resources in creation order with NextToken in the official form (digits, then ##, then a digest bound to the operation, Region and filters). Each filter keeps the resources that equal any of its values and the filters combine with AND; matching is exact and case-sensitive. A page holds at most MaxResults and, without it, 100 resources (the simulator's choice; each Region holds at most 50 sites and 50 Outposts, local limits). Names need not be unique. Tags apply to both kinds by ARN. Authorization follows the service authorization reference: CreateSite and the list operations on \"*\", CreateOutpost on the site, the others on the resource.",
	},
}

// pcsNamePattern is the documented name rule of PCS resources. The official
// pattern uses a negative lookahead the engine cannot compile, so it is
// applied here: a letter, then letters, digits or hyphens.
var pcsNamePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]+$`)

var pcs = &Service{
	Model: "pcs", Title: "AWS Parallel Computing Service", IAMPrefix: "pcs", Issues: []int{109},
	Resources: []*Resource{
		{Kind: "cluster", Shape: "Cluster", Summary: "ClusterSummary", ID: "alnum:10:pcs_", ARN: "arn:{partition}:pcs:{region}:{account}:cluster/{id}",
			ARNMember: "arn", NameMember: "name", IDMember: "id", Unique: true, Limit: 20, Aliases: map[string]string{"clusterName": "name"}, InitDocument: pcsInitCluster,
			Generate: map[string]any{"status": "CREATING", "createdAt": "$now", "modifiedAt": "$now"}},
		{Kind: "computeNodeGroup", Shape: "ComputeNodeGroup", Summary: "ComputeNodeGroupSummary", Parent: "cluster", ParentMember: "clusterId", ID: "alnum:10:pcs_",
			ARN:       "arn:{partition}:pcs:{region}:{account}:cluster/{parent}/computenodegroup/{id}",
			ARNMember: "arn", NameMember: "name", IDMember: "id", Unique: true, Limit: 50, Aliases: map[string]string{"computeNodeGroupName": "name"}, InitDocument: pcsInitLifecycle,
			Generate: map[string]any{"clusterId": "$parentId", "status": "CREATING", "createdAt": "$now", "modifiedAt": "$now", "purchaseOption": "ONDEMAND"}},
		{Kind: "queue", Shape: "Queue", Summary: "QueueSummary", Parent: "cluster", ParentMember: "clusterId", ID: "alnum:10:pcs_",
			ARN:       "arn:{partition}:pcs:{region}:{account}:cluster/{parent}/queue/{id}",
			ARNMember: "arn", NameMember: "name", IDMember: "id", Unique: true, Limit: 50, Aliases: map[string]string{"queueName": "name"}, InitDocument: pcsInitLifecycle,
			Generate: map[string]any{"clusterId": "$parentId", "status": "CREATING", "createdAt": "$now", "modifiedAt": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateCluster", Kind: Create, Resource: "cluster", Check: pcsCluster},
		{Name: "GetCluster", Kind: Read, Resource: "cluster", Lookup: "clusterIdentifier"},
		{Name: "ListClusters", Kind: List, Resource: "cluster"},
		{Name: "UpdateCluster", Kind: Update, Resource: "cluster", Lookup: "clusterIdentifier", Fields: []string{"slurmConfiguration"},
			Accept: []string{"clientToken"}, Replay: true, Touch: []string{"modifiedAt"}, Check: pcsUpdateCluster, Patch: pcsPatchCluster},
		{Name: "DeleteCluster", Kind: Delete, Resource: "cluster", Lookup: "clusterIdentifier", Accept: []string{"clientToken"}},
		{Name: "CreateComputeNodeGroup", Kind: Create, Resource: "computeNodeGroup", Parent: "clusterIdentifier", Check: pcsNodeGroup},
		{Name: "GetComputeNodeGroup", Kind: Read, Resource: "computeNodeGroup", Parent: "clusterIdentifier", Lookup: "computeNodeGroupIdentifier"},
		{Name: "ListComputeNodeGroups", Kind: List, Resource: "computeNodeGroup", Parent: "clusterIdentifier"},
		{Name: "UpdateComputeNodeGroup", Kind: Update, Resource: "computeNodeGroup", Parent: "clusterIdentifier", Lookup: "computeNodeGroupIdentifier",
			Fields: []string{"amiId", "subnetIds", "customLaunchTemplate", "purchaseOption", "spotOptions", "scalingConfiguration", "iamInstanceProfileArn", "slurmConfiguration"},
			Accept: []string{"clientToken"}, Replay: true, Touch: []string{"modifiedAt"}, Merged: pcsNodeGroupMerged},
		{Name: "DeleteComputeNodeGroup", Kind: Delete, Resource: "computeNodeGroup", Parent: "clusterIdentifier", Lookup: "computeNodeGroupIdentifier", Accept: []string{"clientToken"}, CheckDelete: pcsCheckDeleteComputeNodeGroup},
		{Name: "CreateQueue", Kind: Create, Resource: "queue", Parent: "clusterIdentifier", Check: pcsQueue},
		{Name: "GetQueue", Kind: Read, Resource: "queue", Parent: "clusterIdentifier", Lookup: "queueIdentifier"},
		{Name: "ListQueues", Kind: List, Resource: "queue", Parent: "clusterIdentifier"},
		{Name: "UpdateQueue", Kind: Update, Resource: "queue", Parent: "clusterIdentifier", Lookup: "queueIdentifier",
			Fields: []string{"computeNodeGroupConfigurations", "slurmConfiguration"}, Accept: []string{"clientToken"}, Replay: true, Touch: []string{"modifiedAt"}, Check: pcsQueueUpdate},
		{Name: "DeleteQueue", Kind: Delete, Resource: "queue", Parent: "clusterIdentifier", Lookup: "queueIdentifier", Accept: []string{"clientToken"}, Record: pcsQueueDeleting},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"This is not Slurm. No slurmctld, slurmd, slurmdbd, slurmrestd, compute instance, launch or network interface exists, no Slurm command can connect, and a cluster never reports authKey or jwtAuth. ACTIVE means that the configuration was accepted and its creation interval has elapsed on the engine clock. The creation interval is 2 seconds, a simulator choice because AWS documents that creation takes time and no duration. A cluster, compute node group or queue is CREATING until then and ACTIVE afterwards; the status is evaluated when it is read and is stored by the next write. Rows stored by an earlier release were never checked against these rules, carry no lifecycle mark and stay CREATING: they can be read, tagged and deleted, and a queue can be detached from its groups with an empty association list, but they admit no other update or child, do not count against the one-CREATING-cluster limit, and are never admitted even when marked ACTIVE by hand. CREATING, ACTIVE and the other documented statuses are the only ones the model lists: UPDATING, DELETING, the failure states and SUSPENDED are never reported, because updates and deletions finish within the request. RegisterComputeNodeGroupInstance returns UnknownOperationException with HTTP 501: it would hand a node the shared secret of the scheduler, and neither exists.",
		"A cluster with the slurmRest mode STANDARD serves a subset of the Slurm REST API from a small scheduler of the simulator: ping, job/submit, jobs, job/{id} (GET and DELETE), nodes, node/{name}, partitions and partition/{name}. The API versions are v0.0.43 and v0.0.44 with Slurm 25.11, and also v0.0.45 with 26.05; v0.0.42 is refused. Every cluster has the base URL /_pcs/{region}/{cluster ID}/slurm/{version} on the simulator's own port; the oldest such cluster also has /slurm/{version} and is the only one that reports endpoints (SLURMRESTD with the simulator's loopback address and port), because one address belongs to one cluster. Every other operation, query parameters and /slurmdb are refused. Access needs the simulator's access token or console session and pcs:RegisterComputeNodeGroupInstance on the cluster, checked before anything is read: AWS has no IAM action for this API. A JSON Web Token (Authorization: Bearer, X-SLURM-USER-TOKEN) is refused with 401, because the simulator makes no signing key. Whoever has access sees and cancels the jobs of every user of the cluster and reads their output.",
		"A job is a Python script (first line #!/usr/bin/env python3) that really runs, once, in the simulator's own Python 3.12.16: standard library only, no network, processes or writable files, at most 30 seconds and 256 KiB of output. A shell script is refused. One job runs at a time in the whole simulator, oldest first, so nodes never let jobs run at once. States are PENDING, RUNNING, COMPLETED, FAILED, TIMEOUT, CANCELLED and NODE_FAIL, with the real exit code; a job that ran when the simulator stopped is NODE_FAIL and is not run again, and waiting jobs run after the restart. The description takes name, partition, script (64 KiB), environment (50 variables, 5 KiB), argv (8 KiB, the first entry is dropped as with Slurm), comment, nodes, tasks, cpus_per_task and time_limit; another member is refused by name. nodes must fit in the maxInstanceCount of the queue's groups. tasks and cpus_per_task are shown and passed to the script but limit nothing, and time_limit, the only number that can be infinite, has no effect below 30 seconds. Nodes are the names {group}-1 to {group}-{maxInstanceCount} and no instance runs. A cluster tracks 256 jobs and all clusters 512; the oldest ended job makes room, one of any cluster when all have 512, and the newest job of each cluster stays. GET /_pcs/{region}/{cluster ID}/jobs/{id}/output, which is not part of the Slurm API, returns the first 64 KiB of output, and state_description says when that may not be all. DeleteQueue cancels the jobs of the queue and DeleteCluster deletes those of the cluster.",
		"Admission follows the documented rules. Only 1 cluster can be CREATING per Region (ServiceQuotaExceededException). A compute node group or queue is admitted only into an ACTIVE cluster (ConflictException naming the cluster). A compute node group or queue is updated only while ACTIVE. UpdateCluster, which the model documents for ACTIVE, UPDATE_FAILED or SUSPENDED clusters whose queues and compute node groups are all ACTIVE, merges its slurmConfiguration into the stored one: scaleDownIdleTimeInSeconds, accounting and slurmRest members it does not mention keep their values, nested members are merged, and slurmCustomSettings replaces the stored list. UpdateCluster changes no networking. For 24 hours, retrying an update with the same clientToken and parameters returns the current resource without writing. Reusing the token with different parameters for that operation in the same Region returns ConflictException. Deletes accept clientToken without replay. Deleting a cluster that still has compute node groups or queues, and a compute node group that a queue names, is refused with ConflictException.",
		"Scheduling limits. The Slurm configuration is stored and readable in the cluster: scaleDownIdleTimeInSeconds (1 to 10000000, default 600), slurmCustomSettings, accounting and slurmRest. Only slurmRest has an effect: there is no idle instance to stop, and the scheduler of the simulator reads no custom setting. Parameter names of slurmCustomSettings are not checked against the Slurm settings PCS supports, which AWS documents only in its user guide; at most 50 settings are stored, a simulator bound. Accounting, when present, needs mode NONE because slurmdbd does not run (the model's default of mode is STANDARD), and slurmRest needs a mode. The scheduler type is SLURM. A new cluster needs the version 25.11 or 26.05, which the user guide lists as supported; 25.05, 24.11, 24.05 and 23.11 reached their end of life (25.05 on 2026-11-30) and are refused, although the API reference still lists 24.11 and 25.05 as valid. CreateCluster of earlier releases took 23.11, 24.05 and 24.11; the clusters that they stored stay usable, without the Slurm REST API. The size is one of SMALL (32 compute nodes and 256 jobs), MEDIUM (512 and 8192) or LARGE (2048 and 16384) as documented; the job counts are not applied (see above). The sum of maxInstanceCount over the compute node groups of a cluster must not exceed its node count (ServiceQuotaExceededException): AWS documents the node count of each size, and that it bounds this sum is the simulator's reading. minInstanceCount must be 0, because the simulator launches no instance and cannot keep a minimum running.",
		"References. CreateCluster requires exactly 1 subnet, as documented, and checks in the native EC2 store that it exists in the Region and that every security group exists in the same VPC; networkType IPV6 is refused. CreateComputeNodeGroup and UpdateComputeNodeGroup check that every subnet exists in the Region and lies in the VPC of the cluster, and that the iamInstanceProfileArn is a native IAM instance profile of this account whose role name starts with AWSPCS, as documented (the documented path /aws-pcs/ cannot occur: native IAM roles have only the path /). Updates check the subnets and the profile only when the request names them. These checks run in the transaction that writes. Not checked: the launch template (no native EC2 launch template store exists, so customLaunchTemplate and its version are stored as given), the AMI, the instance types, the permissions of the profile's role (pcs:RegisterComputeNodeGroupInstance), free addresses in the subnet, and the Spot options. Queue configurations name compute node groups of the same cluster by ID, and each must exist.",
		"Names are 3 to 40 characters for clusters and 3 to 25 for compute node groups and queues, begin with a letter and hold letters, digits and hyphens; the official pattern's pcs_ exclusion is implied by that rule. New compute node group and queue ARNs contain their cluster ID, as the official PCS IAM resource definitions require; valid old flat child ARNs remain stored and readable, and authorization uses only the canonical hierarchical ARN. Resource counts per Region (20 clusters, 50 compute node groups and 50 queues per cluster) are local limits, not AWS defaults. An explicit empty UpdateQueue computeNodeGroupConfigurations list removes the associations. A compute node group's scaling minimum must not exceed its maximum, and a SPOT purchase option is the only one that accepts spotOptions. The cluster name or ID of a child operation may be either, as the official identifier pattern allows.",
	},
}

func pcsName(input map[string]any, member string, high int) error {
	if name, ok := input[member].(string); ok && (!pcsNamePattern.MatchString(name) || len(name) < 3 || len(name) > high) {
		return invalid("%s must be 3 to %d letters, digits or hyphens and begin with a letter.", member, high)
	}
	return nil
}

func pcsCluster(input map[string]any) error {
	if err := pcsName(input, "clusterName", 40); err != nil {
		return err
	}
	scheduler, _ := input["scheduler"].(map[string]any)
	if version, _ := scheduler["version"].(string); pcsSlurmAPIs[version] == nil {
		return invalid("scheduler version must be one of %s. AWS PCS makes no new cluster with a version that reached its end of life, such as 25.05 on 2026-11-30.", strings.Join(slices.Sorted(maps.Keys(pcsSlurmAPIs)), ", "))
	}
	networking, _ := input["networking"].(map[string]any)
	if subnets, _ := networking["subnetIds"].([]any); len(subnets) != 1 {
		return invalid("networking.subnetIds must hold exactly 1 subnet; PCS currently supports only 1.")
	}
	if networking["networkType"] == "IPV6" {
		return invalid("networkType IPV6 is not supported: the simulator creates no network interface.")
	}
	if slurm, ok := input["slurmConfiguration"].(map[string]any); ok {
		return pcsSlurmSettings(slurm)
	}
	return nil
}

func pcsNodeGroup(input map[string]any) error {
	if err := pcsName(input, "computeNodeGroupName", 25); err != nil {
		return err
	}
	return pcsNodeGroupMerged(input, input)
}

// pcsNodeGroupMerged applies the scaling and purchase rules to a whole
// compute node group document.
func pcsNodeGroupMerged(document, supplied map[string]any) error {
	if scaling, ok := document["scalingConfiguration"].(map[string]any); ok {
		low, _ := Number(scaling["minInstanceCount"])
		high, _ := Number(scaling["maxInstanceCount"])
		if low > high {
			return invalid("minInstanceCount must not exceed maxInstanceCount.")
		}
		if _, sent := supplied["scalingConfiguration"]; sent && low > 0 {
			return invalid("minInstanceCount must be 0: the simulator launches no instances, so it cannot keep a minimum running.")
		}
	}
	if _, ok := document["spotOptions"]; ok && document["purchaseOption"] != "SPOT" {
		return invalid("spotOptions applies only to the SPOT purchase option.")
	}
	if slurm, ok := document["slurmConfiguration"].(map[string]any); ok {
		return pcsCustomSettings(slurm["slurmCustomSettings"])
	}
	return nil
}

func pcsQueue(input map[string]any) error {
	if err := pcsName(input, "queueName", 25); err != nil {
		return err
	}
	groups, _ := input["computeNodeGroupConfigurations"].([]any)
	if len(groups) == 0 {
		return invalid("CreateQueue requires at least one compute node group configuration.")
	}
	if slurm, ok := input["slurmConfiguration"].(map[string]any); ok {
		return pcsCustomSettings(slurm["slurmCustomSettings"])
	}
	return nil
}

func pcsQueueUpdate(input map[string]any) error {
	if slurm, ok := input["slurmConfiguration"].(map[string]any); ok {
		return pcsCustomSettings(slurm["slurmCustomSettings"])
	}
	return nil
}

var (
	serverlessRepoName   = regexp.MustCompile(`^[a-zA-Z0-9-]{1,140}$`)
	serverlessRepoAuthor = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	serverlessRepoLabel  = regexp.MustCompile(`^[a-zA-Z0-9+\-_:/@]{1,127}$`)
	awsAccountID         = regexp.MustCompile(`^[0-9]{12}$`)
)

var serverlessRepo = &Service{
	Model: "serverlessrepo", Title: "AWS Serverless Application Repository", IAMPrefix: "serverlessrepo", Issues: []int{110},
	Resources: []*Resource{
		{Kind: "application", Shape: "GetApplicationResponse", Summary: "ApplicationSummary", ID: "name", Cascade: true,
			ARN:       "arn:{partition}:serverlessrepo:{region}:{account}:applications/{name}",
			ARNMember: "ApplicationId", NameMember: "Name", Unique: true, Limit: 50,
			Generate: map[string]any{"CreationTime": "$now", "IsVerifiedAuthor": false}},
		{Kind: "policy", Shape: "PutApplicationPolicyRequest", ID: "name", Parent: "application", Limit: 1,
			ARN:        "arn:{partition}:serverlessrepo:{region}:{account}:applications/{parentName}/policy",
			NameMember: "ApplicationId"},
		{Kind: "template", Shape: "GetCloudFormationTemplateResponse", ID: "uuid", Parent: "application", Limit: 100,
			ARN:      "arn:{partition}:serverlessrepo:{region}:{account}:applications/{parentName}/templates/{id}",
			IDMember: "TemplateId", At: sarTemplateAt,
			Generate: map[string]any{"ApplicationId": "$parentArn", "Status": "ACTIVE"}},
	},
	Ops: []Op{
		{Name: "CreateApplication", Kind: Create, Resource: "application", Check: serverlessRepoCreate,
			Accept: []string{"SemanticVersion", "TemplateBody", "SourceCodeUrl"}},
		{Name: "GetApplication", Kind: Read, Resource: "application", Lookup: "ApplicationId"},
		{Name: "CreateApplicationVersion", Kind: Update, Resource: "application", Lookup: "ApplicationId", Handle: sarCreateVersion, Check: sarCreateVersionCheck},
		{Name: "ListApplicationVersions", Kind: Read, Resource: "application", Lookup: "ApplicationId", Handle: sarListVersions},
		{Name: "ListApplications", Kind: List, Resource: "application"},
		{Name: "UpdateApplication", Kind: Update, Resource: "application", Lookup: "ApplicationId",
			Fields: []string{"Author", "Description", "HomePageUrl", "Labels"}, Check: serverlessRepoMembers},
		{Name: "DeleteApplication", Kind: Delete, Resource: "application", Lookup: "ApplicationId"},
		{Name: "PutApplicationPolicy", Kind: Put, Resource: "policy", Parent: "ApplicationId", AuthorizeParent: true, Lookup: "ApplicationId", Check: serverlessRepoPolicy},
		{Name: "GetApplicationPolicy", Kind: Read, Resource: "policy", Parent: "ApplicationId", AuthorizeParent: true, Lookup: "ApplicationId"},
		{Name: "ListApplicationDependencies", Kind: Read, Resource: "application", Lookup: "ApplicationId", Handle: sarListDependencies},
		{Name: "UnshareApplication", Kind: Update, Resource: "application", Lookup: "ApplicationId", Handle: sarUnshare, Check: sarUnshareCheck},
		{Name: "CreateCloudFormationTemplate", Kind: Create, Resource: "template", Parent: "ApplicationId", AuthorizeParent: true, Record: sarHandOff},
		{Name: "GetCloudFormationTemplate", Kind: Read, Resource: "template", Parent: "ApplicationId", AuthorizeParent: true, Lookup: "TemplateId"},
	},
	Bounds: []string{
		"Applications, their versions and their sharing policies are stored records; publishing deploys nothing, and no S3 object or SAM transform exists. CreateCloudFormationTemplate hands one version (the most recently created one unless SemanticVersion names another) to the simulator's CloudFormation: its TemplateUrl is accepted as TemplateURL by CreateStack and ValidateTemplate of this simulator, in any Region, until ExpirationTime, one hour after creation as documented. No HTTP server answers the link, and whoever holds it can deploy that template with their own CloudFormation permissions, without a permission on the application.",
		"CreateCloudFormationTemplate answers BadRequestException with CloudFormation's reason, and stores nothing, for a version whose declarations the simulator's CloudFormation refuses: a Transform section (there is no SAM transform, so no AWS::Serverless resource either), a resource type outside its supported list, or an unsupported section, attribute or parameter default. An accepted template is ACTIVE at once (PREPARING never occurs), and CreateStack can still refuse its properties, parameter values or missing permissions. A version stored by an earlier release has no template to hand over and is refused too, as is every version when the operator routed CloudFormation to another backend. An application holds at most 100 templates (local limit): the oldest one, once expired, gives way to a new one. CreateCloudFormationChangeSet returns UnknownOperationException with HTTP 501, because the simulator's CloudFormation has no change sets.",
		"A version is submitted as SemanticVersion plus TemplateBody, either with CreateApplication (the first version, stored in the same transaction as the application) or with CreateApplicationVersion. TemplateBody is JSON or YAML of 1 to 51,200 bytes (the CloudFormation limit, a simulator choice here) holding one document with a Resources mapping of 1 to 500 resources, no byte-order mark, anchors or aliases, and at most 64 nesting levels; an unreadable template is refused and stores nothing. ParameterDefinitions and RequiredCapabilities are derived from the body, which is kept with the version for CreateCloudFormationTemplate and returned by no operation. TemplateUrl, SourceCodeArchiveUrl, LicenseBody, LicenseUrl, ReadmeBody and ReadmeUrl are refused because the simulator reads no S3 object and serves no URL, so a version itself reports no TemplateUrl and no ResourcesSupported (the official shape requires both; the simulator cannot determine Regional resource support) and an application no LicenseUrl, ReadmeUrl or VerifiedAuthorUrl; IsVerifiedAuthor is always false. SourceCodeUrl is stored as given (1 to 1,024 characters, counted as characters rather than bytes, a simulator limit). CreateApplication refuses TemplateBody or SourceCodeUrl without SemanticVersion, and SemanticVersion without TemplateBody, although the official model marks SemanticVersion optional; the simulator does not invent a version for a template sent alone.",
		"SemanticVersion follows https://semver.org/ (major.minor.patch with an optional pre-release) up to 255 characters; build metadata is refused because its handling by the service is not documented. A version that exists answers ConflictException, and an unknown application, including one deleted while the version is added, answers BadRequestException for CreateApplicationVersion (the operation declares no NotFoundException) and NotFoundException for the reads. At most 100 versions exist per application (local limit). ListApplicationVersions returns the versions in creation order with MaxItems 1 to 100 (the model's range; without MaxItems the simulator returns up to 100, its own choice, since the model states no default) and a NextToken bound to the application, Region and position. GetApplication and UpdateApplication report the most recently created version, GetApplication with SemanticVersion that version or NotFoundException; whether the service orders versions by creation or by semantic precedence is not documented, and the simulator uses creation order.",
		"ParameterDefinitions come from the Parameters section: Type String, Number, List<Number> or CommaDelimitedList; Default, Description (up to 4,000 characters), AllowedValues, AllowedPattern, ConstraintDescription, NoEcho and MinLength, MaxLength, MinValue and MaxValue as whole numbers from -2,147,483,648 to 2,147,483,647 (the model's 32-bit integer); any other attribute or type, or a wider bound, is refused. ReferencedByResources lists, in logical-ID order, the resources that name the parameter with Ref or an Fn::Sub placeholder; other functions and Conditions are not followed. RequiredCapabilities follow the official member documentation: CAPABILITY_IAM, or CAPABILITY_NAMED_IAM when a resource carries a custom name member (GroupName, InstanceProfileName, RoleName), for AWS::IAM::Group, InstanceProfile, Policy and Role; CAPABILITY_RESOURCE_POLICY for the six listed resource policies; CAPABILITY_AUTO_EXPAND for AWS::Serverless::Application. The rules read the template as submitted, before the SAM transform: an AWS::Serverless::Function without a Role property adds no capability here, although the transform creates an AWS::IAM::Role for it. These derivations are not checked against the service.",
		"The application ID is its ARN (arn:aws:serverlessrepo:region:account:applications/name). Names are unique per Region, 1 to 140 letters, digits or hyphens; authors are 1 to 127 lowercase letters, digits or single hyphens, not starting or ending with a hyphen; descriptions are 1 to 256 characters; at most 10 labels of 1 to 127 characters. UpdateApplication changes Author, Description, HomePageUrl and Labels only. SpdxLicenseId is stored without checking it against the SPDX list.",
		"ListApplicationDependencies lists the nested applications of one version, the most recently created one unless SemanticVersion names another (NotFoundException for an unknown version; an application without versions lists none). They are read from the template when the version is created: every AWS::Serverless::Application resource whose Location is a mapping of exactly ApplicationId (an application ARN) and SemanticVersion (1 to 255 characters without control characters), each pair once, in logical-ID order (a simulator choice; the order AWS uses is not documented). Only the direct nesting of that template is listed. A Location given as text (a template URL or path) names no repository application and adds nothing; a nested application without a Location, or with a Location of any other form, including an intrinsic function, is refused with BadRequestException when the version is created. The named applications are not looked up, so one of another account or Region, or one that does not exist, is listed as written. A version stored by the earlier release of the simulator recorded no nested applications and answers BadRequestException instead of an empty list. MaxItems is 1 to 100 (without it the simulator returns up to 100, its own choice), with a NextToken bound to the application and that version; a newer version created between pages of a request without SemanticVersion makes the token invalid.",
		"UnshareApplication requires OrganizationId to match o-[a-z0-9]{10,32}. As documented, it can be called only from the management account of the organization: the simulator answers ForbiddenException (HTTP 403, listed for this operation by the pinned model; the API reference describes it only as \"The client is not authenticated.\" and names no error for this case) unless the team's own account is the active management account of that organization in the team's AWS Organizations ledger. It removes the organization from PrincipalOrgIDs of every statement of the stored application policy and removes a statement left without any organization (the documentation does not say how the policy changes; the simulator never leaves a statement that would share the application more widely), and answers NotFoundException when no statement names the organization. As documented, an application unshared from an organization cannot be shared with it again: a later PutApplicationPolicy naming that organization in PrincipalOrgIDs is refused with BadRequestException. The record is deleted with the application.",
		"The application policy is stored, never evaluated: it shares nothing and does not grant any account access. PutApplicationPolicy replaces the whole statement list, principals must be 12-digit account IDs or *, and the statement actions are stored without checking them against the documented Application Permissions. GetApplicationPolicy fails with NotFoundException for an application whose policy was never put, where AWS returns an empty statement list. Deleting an application deletes its versions, its templates and its policy. At most 50 applications exist per Region (local limit); the service has no tag API.",
	},
}

func serverlessRepoCreate(input map[string]any) error {
	for _, member := range []string{"LicenseBody", "LicenseUrl", "ReadmeBody", "ReadmeUrl"} {
		if _, ok := input[member]; ok {
			return invalid("%s is not supported: the simulator stores no license or readme text and serves no S3 URL for one.", member)
		}
	}
	if _, err := sarPackaged(input, false); err != nil {
		return err
	}
	if name, ok := input["Name"].(string); ok && !serverlessRepoName.MatchString(name) {
		return invalid("Name must be 1 to 140 letters, digits or hyphens.")
	}
	return serverlessRepoMembers(input)
}

// serverlessRepoMembers applies the documented author, description and label
// rules to whichever of those members a request supplies.
func serverlessRepoMembers(input map[string]any) error {
	if author, ok := input["Author"].(string); ok && (len(author) > 127 || !serverlessRepoAuthor.MatchString(author) || strings.Contains(author, "--")) {
		return invalid("Author must be 1 to 127 lowercase letters, digits or single hyphens, and must not start or end with a hyphen.")
	}
	if description, ok := input["Description"].(string); ok && (description == "" || len(description) > 256) {
		return invalid("Description must be 1 to 256 characters.")
	}
	labels, _ := input["Labels"].([]any)
	if len(labels) > 10 {
		return invalid("An application has at most 10 labels.")
	}
	for _, item := range labels {
		if label, _ := item.(string); !serverlessRepoLabel.MatchString(label) {
			return invalid("Labels are 1 to 127 letters, digits or + - _ : / @.")
		}
	}
	return nil
}

// serverlessRepoPolicy requires the application ARN that identifies the
// application and account IDs or * as the principals of every statement.
func serverlessRepoPolicy(input map[string]any) error {
	if id, _ := input["ApplicationId"].(string); !strings.HasPrefix(id, "arn:") {
		return invalid("ApplicationId must be the application ARN.")
	}
	statements, _ := input["Statements"].([]any)
	for _, item := range statements {
		statement, _ := item.(map[string]any)
		principals, _ := statement["Principals"].([]any)
		for _, principal := range principals {
			if text, _ := principal.(string); text != "*" && !awsAccountID.MatchString(text) {
				return invalid("Principals are 12-digit AWS account IDs or *.")
			}
		}
	}
	return nil
}
