package catalog

import (
	"regexp"
	"strconv"
	"strings"
)

// Reviewed bounded specifications for compute and developer-tool services.
// Each binds only official operations whose effect is configuration metadata;
// operations that run builds, deployments, tasks, containers, pipeline
// executions, Git data, control planes or networks stay unbound (HTTP 501).

var appRunner = &Service{
	Model: "apprunner", Title: "AWS App Runner", IAMPrefix: "apprunner", Issues: []int{103},
	Resources: []*Resource{
		{Kind: "autoScalingConfiguration", Shape: "AutoScalingConfiguration", Summary: "AutoScalingConfigurationSummary", ID: "hex:32",
			ARN:       "arn:{partition}:apprunner:{region}:{account}:autoscalingconfiguration/{name}/1/{id}",
			ARNMember: "AutoScalingConfigurationArn", NameMember: "AutoScalingConfigurationName", Unique: true, Limit: 100,
			Generate: map[string]any{"AutoScalingConfigurationRevision": 1, "Latest": true, "Status": "ACTIVE", "CreatedAt": "$now",
				"MaxConcurrency": 100, "MinSize": 1, "MaxSize": 25, "HasAssociatedService": false, "IsDefault": false}},
		{Kind: "observabilityConfiguration", Shape: "ObservabilityConfiguration", Summary: "ObservabilityConfigurationSummary", ID: "hex:32",
			ARN:       "arn:{partition}:apprunner:{region}:{account}:observabilityconfiguration/{name}/1/{id}",
			ARNMember: "ObservabilityConfigurationArn", NameMember: "ObservabilityConfigurationName", Unique: true, Limit: 100,
			Generate: map[string]any{"ObservabilityConfigurationRevision": 1, "Latest": true, "Status": "ACTIVE", "CreatedAt": "$now"}},
		{Kind: "connection", Shape: "Connection", Summary: "ConnectionSummary", ID: "hex:32",
			ARN:       "arn:{partition}:apprunner:{region}:{account}:connection/{name}/{id}",
			ARNMember: "ConnectionArn", NameMember: "ConnectionName", Unique: true, Limit: 100,
			Generate: map[string]any{"Status": "PENDING_HANDSHAKE", "CreatedAt": "$now"}},
		{Kind: "service", Shape: "Service", Summary: "ServiceSummary", ID: "hex:32", Limit: appRunnerServiceQuota,
			ARN:       "arn:{partition}:apprunner:{region}:{account}:service/{name}/{id}",
			ARNMember: "ServiceArn", NameMember: "ServiceName", Gone: appRunnerGone},
		{Kind: "vpcConnector", Shape: "VpcConnector", ID: "hex:32",
			ARN:       "arn:{partition}:apprunner:{region}:{account}:vpcconnector/{name}/1/{id}",
			ARNMember: "VpcConnectorArn", NameMember: "VpcConnectorName", Unique: true, Limit: 100,
			Generate: map[string]any{"VpcConnectorRevision": 1, "Status": "ACTIVE", "CreatedAt": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateAutoScalingConfiguration", Kind: Create, Resource: "autoScalingConfiguration", Check: appRunnerCheckScaling},
		{Name: "DescribeAutoScalingConfiguration", Kind: Read, Resource: "autoScalingConfiguration", Lookup: "AutoScalingConfigurationArn"},
		{Name: "ListAutoScalingConfigurations", Kind: List, Resource: "autoScalingConfiguration",
			Filters: map[string]string{"AutoScalingConfigurationName": "AutoScalingConfigurationName"}, Accept: []string{"LatestOnly"}},
		{Name: "DeleteAutoScalingConfiguration", Kind: Delete, Resource: "autoScalingConfiguration", Lookup: "AutoScalingConfigurationArn",
			Accept: []string{"DeleteAllRevisions"}, Set: map[string]any{"Status": "INACTIVE", "Latest": false, "DeletedAt": "$now"}, CheckInUse: appRunnerInUse},
		{Name: "CreateObservabilityConfiguration", Kind: Create, Resource: "observabilityConfiguration", Check: appRunnerCheckTags},
		{Name: "DescribeObservabilityConfiguration", Kind: Read, Resource: "observabilityConfiguration", Lookup: "ObservabilityConfigurationArn"},
		{Name: "ListObservabilityConfigurations", Kind: List, Resource: "observabilityConfiguration",
			Filters: map[string]string{"ObservabilityConfigurationName": "ObservabilityConfigurationName"}, Accept: []string{"LatestOnly"}},
		{Name: "DeleteObservabilityConfiguration", Kind: Delete, Resource: "observabilityConfiguration", Lookup: "ObservabilityConfigurationArn",
			Set: map[string]any{"Status": "INACTIVE", "Latest": false, "DeletedAt": "$now"}, CheckInUse: appRunnerInUse},
		{Name: "CreateConnection", Kind: Create, Resource: "connection", Check: appRunnerCheckTags},
		{Name: "ListConnections", Kind: List, Resource: "connection", Filters: map[string]string{"ConnectionName": "ConnectionName"}},
		{Name: "DeleteConnection", Kind: Delete, Resource: "connection", Lookup: "ConnectionArn", Set: map[string]any{"Status": "DELETED"}},
		{Name: "CreateVpcConnector", Kind: Create, Resource: "vpcConnector", Check: appRunnerCheckTags},
		{Name: "DescribeVpcConnector", Kind: Read, Resource: "vpcConnector", Lookup: "VpcConnectorArn"},
		{Name: "ListVpcConnectors", Kind: List, Resource: "vpcConnector"},
		{Name: "DeleteVpcConnector", Kind: Delete, Resource: "vpcConnector", Lookup: "VpcConnectorArn",
			Set: map[string]any{"Status": "INACTIVE", "DeletedAt": "$now"}, CheckInUse: appRunnerInUse},
		{Name: "CreateService", Kind: Native, Handle: appRunnerService, Check: appRunnerCheckCreate},
		{Name: "DescribeService", Kind: Native, Handle: appRunnerService},
		{Name: "ListServices", Kind: Native, Handle: appRunnerService},
		{Name: "UpdateService", Kind: Native, Handle: appRunnerService, Check: appRunnerCheckConfiguration},
		{Name: "PauseService", Kind: Native, Handle: appRunnerService},
		{Name: "ResumeService", Kind: Native, Handle: appRunnerService},
		{Name: "DeleteService", Kind: Native, Handle: appRunnerService},
		{Name: "StartDeployment", Kind: Native, Handle: appRunnerService},
		{Name: "ListOperations", Kind: Native, Handle: appRunnerService},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn", Check: appRunnerCheckTags},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Auto scaling configurations, observability configurations, connections and VPC connectors are configuration metadata. Each name holds exactly one revision (1); creating another revision of a live name is refused, so LatestOnly and DeleteAllRevisions have no further effect. Tag keys on these creates, on CreateService and on TagResource must be present, unique and not start with aws:. The AWS-provided DefaultConfiguration is not listed.",
		"Connections stay PENDING_HANDSHAKE: no GitHub or Bitbucket handshake is performed, and no service can use one because code repositories are refused. VPC connectors store subnet and security group identifiers without checking them or creating network interfaces.",
		"A service whose container is one Python server runs in the simulator's own Python 3.12.16: ImageIdentifier is the official python:3.12 image (public.ecr.aws/docker/library/python:3.12) and StartCommand is python3 -c with the source, split into words with POSIX quotes and without a shell. The program starts http.server or wsgiref.simple_server on ImageConfiguration.Port (8080 without one, also given as PORT). No process stays: each request and each health check runs the program from its start, with at most 30 seconds, no network and no credentials, so nothing in memory outlives a request. Every other image, a service without StartCommand, RuntimeEnvironmentSecrets and InstanceRoleArn fail the deployment with the reason in its log. No image is pulled. Only ImageRepository sources are accepted; CodeRepository is refused with InvalidRequestException because it would need a Git fetch and a build. Role, KMS key and secret ARNs are stored without being checked or used.",
		"The local way to a service is /_apprunner/{ServiceUrl}/{path} with the simulator token; ServiceUrl resolves nowhere. A public service has no caller authentication, so no IAM action applies; a private one is refused, because VPC ingress connections do not exist here. Limits of the simulator: 128 KiB for the body of a request and for an answer, 16 KiB for the request line and headers, 8 requests at a time of which two run (shared with Lambda), and 30 seconds. A paused or failed service answers 503, a deleted one 404. An answer is a download and keeps only its ETag, Content-Language and X-App- headers. Output goes to the documented log groups /aws/apprunner/{name}/{id}/application and /service, at most the newest 1,000 events and 1 MiB of a group, 5 streams of a group and 40 groups; the events stream does not exist.",
		"CREATE_SERVICE, UPDATE_SERVICE, RESUME_SERVICE and START_DEPLOYMENT are deployments: a worker makes them one at a time, the oldest first, and runs the documented health check, over TCP that the program accepts connections on the port and over HTTP that GET Path answers 200 (Interval is not waited for). A failed one is FAILED; the last healthy version keeps answering and its configuration comes back. A service that never was healthy is CREATE_FAILED and can be rebuilt with UpdateService, also without a change, or deleted. The statuses for a failed update (RUNNING), a failed resume (PAUSED) and the absence of ROLLBACK statuses are the simulator's reading. A deployment that a stop of the simulator interrupted is made again. A service that an earlier version of the simulator stored as RUNNING never ran and reads CREATE_FAILED. PAUSE_SERVICE and DELETE_SERVICE are IN_PROGRESS for 3 seconds of the engine clock (the simulator's choice). PAUSED refuses UpdateService and StartDeployment but accepts DeleteService and tags; a call from a status that does not allow it answers InvalidStateException (InvalidRequestException for StartDeployment, which models no state exception). Delete from OPERATION_IN_PROGRESS, Update with no member of a RUNNING service, and wholesale replacement of each supplied configuration member by UpdateService are the simulator's rules, not verified against AWS.",
		"A Region holds at most 30 services whose deletion has not finished (the documented default quota; ServiceQuotaExceededException) and service names are unique among them. Deleted services stay describable with Status DELETED and their operations, are not listed, and their names can be reused; their rows and operation records are never removed, so repeated create and delete grows the database until the metadata budget refuses new writes. ListServices and ListOperations return everything when MaxResults is absent, as the API documents; ListOperations keeps the newest 100 operations per service (simulator retention), newest first. Auto scaling, observability and VPC connector references must name an active configuration of the same Region and account (by name, name and revision, or full ARN) and cannot be deleted while a live service uses them; HasAssociatedService reports that use. Without AutoScalingConfigurationArn the built-in DefaultConfiguration summary is served from code. The pinned model no longer reserves that name: a stored configuration named DefaultConfiguration is bound by a name or name-and-revision reference, and only the built-in default's full ARN still names the built-in default. Condition keys such as apprunner:VpcConnectorArn are not evaluated; CreateService and UpdateService are authorized on the service and on each configuration ARN the request names.",
		"Custom domains, VPC ingress connections, ListServicesForAutoScalingConfiguration and UpdateDefaultAutoScalingConfiguration are not implemented and return UnknownOperationException with HTTP 501.",
	},
}

// appRunnerCheckScaling applies the tag key rule of the other App Runner
// creates and the scaling rule of appRunnerScaling.
func appRunnerCheckScaling(input map[string]any) error {
	if err := appRunnerCheckTags(input); err != nil {
		return err
	}
	return appRunnerScaling(input)
}

// appRunnerScaling applies the documented rule that the minimum instance
// count cannot exceed the maximum, using the official defaults of 1 and 25.
func appRunnerScaling(input map[string]any) error {
	minimum, maximum := int64(1), int64(25)
	if value, ok := input["MinSize"].(int64); ok {
		minimum = value
	}
	if value, ok := input["MaxSize"].(int64); ok {
		maximum = value
	}
	if minimum > maximum {
		return Failure("InvalidRequestException", "MinSize must not exceed MaxSize.")
	}
	return nil
}

var imageBuilder = &Service{
	Model: "imagebuilder", Title: "EC2 Image Builder", IAMPrefix: "imagebuilder", Issues: []int{106},
	Resources: []*Resource{
		{Kind: "distributionConfiguration", Shape: "DistributionConfiguration", Summary: "DistributionConfigurationSummary", ID: "name",
			ARN:       "arn:{partition}:imagebuilder:{region}:{account}:distribution-configuration/{name}",
			ARNMember: "arn", NameMember: "name", Unique: true, Limit: 100, InUse: "ResourceDependencyException",
			Generate: map[string]any{"distributionConfigurationArn": "$arn", "dateCreated": "$now", "timeoutMinutes": 720}},
		{Kind: "component", Shape: "Component", Summary: "ComponentSummary", ID: "name", ARN: "arn:{partition}:imagebuilder:{region}:{account}:component/{id}", ARNMember: "arn", NameMember: "name", Limit: 100},
		{Kind: "imageRecipe", Shape: "ImageRecipe", Summary: "ImageRecipeSummary", ID: "name", ARN: "arn:{partition}:imagebuilder:{region}:{account}:image-recipe/{id}",
			ARNMember: "arn", NameMember: "name", Limit: 100, InUse: "ResourceDependencyException"},
		{Kind: "infrastructureConfiguration", Shape: "InfrastructureConfiguration", Summary: "InfrastructureConfigurationSummary", ID: "name",
			ARN:       "arn:{partition}:imagebuilder:{region}:{account}:infrastructure-configuration/{name}",
			ARNMember: "arn", NameMember: "name", Unique: true, Limit: 100, InUse: "ResourceDependencyException",
			Generate: map[string]any{"infrastructureConfigurationArn": "$arn", "dateCreated": "$now"}},
		{Kind: "imagePipeline", Shape: "ImagePipeline", ID: "name", ARN: "arn:{partition}:imagebuilder:{region}:{account}:image-pipeline/{id}", ARNMember: "arn", NameMember: "name", Limit: 100,
			Refs: map[string]string{"imageRecipeArn": "imageRecipe", "infrastructureConfigurationArn": "infrastructureConfiguration",
				"distributionConfigurationArn": "distributionConfiguration"}},
		{Kind: "image", Shape: "Image", Summary: "ImageSummary", ID: "name", ARN: "arn:{partition}:imagebuilder:{region}:{account}:image/{id}", ARNMember: "arn", NameMember: "name", Limit: 200},
		{Kind: "lifecyclePolicy", Shape: "LifecyclePolicy", Summary: "LifecyclePolicySummary", ID: "name",
			ARN:       "arn:{partition}:imagebuilder:{region}:{account}:lifecycle-policy/{name}",
			ARNMember: "arn", NameMember: "name", Unique: true, Limit: 100,
			Generate: map[string]any{"lifecyclePolicyArn": "$arn", "dateCreated": "$now", "status": "ENABLED"}},
	},
	Ops: []Op{
		{Name: "CreateDistributionConfiguration", Kind: Create, Resource: "distributionConfiguration", Check: imageBuilderName},
		{Name: "GetDistributionConfiguration", Kind: Read, Resource: "distributionConfiguration", Lookup: "distributionConfigurationArn"},
		{Name: "ListDistributionConfigurations", Kind: List, Resource: "distributionConfiguration", ListRequiresWildcard: true},
		{Name: "UpdateDistributionConfiguration", Kind: Update, Resource: "distributionConfiguration", Lookup: "distributionConfigurationArn",
			Fields: []string{"description", "distributions"}, Replaces: true, Accept: []string{"clientToken"}, Touch: []string{"dateUpdated"}},
		{Name: "DeleteDistributionConfiguration", Kind: Delete, Resource: "distributionConfiguration", Lookup: "distributionConfigurationArn"},
		{Name: "CreateLifecyclePolicy", Kind: Create, Resource: "lifecyclePolicy", Check: imageBuilderName},
		{Name: "GetLifecyclePolicy", Kind: Read, Resource: "lifecyclePolicy", Lookup: "lifecyclePolicyArn"},
		{Name: "ListLifecyclePolicies", Kind: List, Resource: "lifecyclePolicy", ListRequiresWildcard: true},
		{Name: "UpdateLifecyclePolicy", Kind: Update, Resource: "lifecyclePolicy", Lookup: "lifecyclePolicyArn",
			Fields: []string{"description", "status", "executionRole", "resourceType", "policyDetails", "resourceSelection"}, Replaces: true,
			Accept: []string{"clientToken"}, Touch: []string{"dateUpdated"}},
		{Name: "DeleteLifecyclePolicy", Kind: Delete, Resource: "lifecyclePolicy", Lookup: "lifecyclePolicyArn"},
		{Name: "CreateComponent", Kind: Create, Resource: "component", Handle: ibCreateComponent, Check: ibCheckComponent},
		{Name: "GetComponent", Kind: Read, Resource: "component", Lookup: "componentBuildVersionArn", Handle: ibGetComponent, Check: ibCheckVersionARN("componentBuildVersionArn")},
		{Name: "ListComponents", Kind: List, Resource: "component", Handle: ibListComponents, Check: ibCheckList},
		{Name: "ListComponentBuildVersions", Kind: List, Resource: "component", Handle: ibListComponentBuilds},
		{Name: "DeleteComponent", Kind: Delete, Resource: "component", Lookup: "componentBuildVersionArn", CheckDelete: ibComponentDependents},
		{Name: "CreateImageRecipe", Kind: Create, Resource: "imageRecipe", Handle: ibCreateRecipe, Check: ibCheckRecipe},
		{Name: "GetImageRecipe", Kind: Read, Resource: "imageRecipe", Lookup: "imageRecipeArn"},
		{Name: "ListImageRecipes", Kind: List, Resource: "imageRecipe", Check: ibCheckList, ListRequiresWildcard: true},
		{Name: "DeleteImageRecipe", Kind: Delete, Resource: "imageRecipe", Lookup: "imageRecipeArn"},
		{Name: "CreateInfrastructureConfiguration", Kind: Create, Resource: "infrastructureConfiguration", Check: imageBuilderName},
		{Name: "GetInfrastructureConfiguration", Kind: Read, Resource: "infrastructureConfiguration", Lookup: "infrastructureConfigurationArn"},
		{Name: "ListInfrastructureConfigurations", Kind: List, Resource: "infrastructureConfiguration", Check: ibCheckList, ListRequiresWildcard: true},
		{Name: "UpdateInfrastructureConfiguration", Kind: Update, Resource: "infrastructureConfiguration", Lookup: "infrastructureConfigurationArn", Handle: ibUpdateInfrastructure},
		{Name: "DeleteInfrastructureConfiguration", Kind: Delete, Resource: "infrastructureConfiguration", Lookup: "infrastructureConfigurationArn"},
		{Name: "CreateImagePipeline", Kind: Create, Resource: "imagePipeline", Handle: ibCreatePipeline, Check: ibCheckPipeline},
		{Name: "GetImagePipeline", Kind: Read, Resource: "imagePipeline", Lookup: "imagePipelineArn"},
		{Name: "ListImagePipelines", Kind: List, Resource: "imagePipeline", Check: ibCheckList, ListRequiresWildcard: true},
		{Name: "UpdateImagePipeline", Kind: Update, Resource: "imagePipeline", Lookup: "imagePipelineArn", Handle: ibUpdatePipeline, Check: ibCheckPipelineUpdate},
		{Name: "DeleteImagePipeline", Kind: Delete, Resource: "imagePipeline", Lookup: "imagePipelineArn"},
		{Name: "StartImagePipelineExecution", Kind: Put, Resource: "imagePipeline", Lookup: "imagePipelineArn", Handle: ibStartPipeline},
		{Name: "ListImagePipelineImages", Kind: List, Resource: "imagePipeline", Handle: ibListPipelineImages, Check: ibCheckList},
		{Name: "CreateImage", Kind: Create, Resource: "image", Handle: ibCreateImage, Check: ibCheckImage},
		{Name: "GetImage", Kind: Read, Resource: "image", Lookup: "imageBuildVersionArn", Handle: ibGetImage, Check: ibCheckVersionARN("imageBuildVersionArn")},
		{Name: "ListImages", Kind: List, Resource: "image", Handle: ibListImages, Check: ibCheckList},
		{Name: "ListImageBuildVersions", Kind: List, Resource: "image", Handle: ibListImageBuilds, Check: ibCheckList},
		{Name: "CancelImageCreation", Kind: Put, Resource: "image", Lookup: "imageBuildVersionArn", Handle: ibCancelImage},
		{Name: "DeleteImage", Kind: Delete, Resource: "image", Lookup: "imageBuildVersionArn", Handle: ibDeleteImage},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Distribution configurations and lifecycle policies are configuration metadata: no AMI or container image is copied, distributed, deprecated or deleted, and lifecycle policies never run. Names must be lowercase letters, digits, hyphens and underscores so the ARN keeps the name unchanged.",
		"Components, image recipes, infrastructure configurations, image pipelines and images are stored configuration plus a local lifecycle. Nothing launches an instance, runs a component document, copies a distribution or produces an AMI: an image steps through PENDING, CREATING, BUILDING, TESTING, DISTRIBUTING and INTEGRATING and then reads AVAILABLE with no outputResources and a reason saying that no image was built. Each stage lasts two seconds of the engine clock (a simulator choice, not an AWS timing), the status is computed when read, testing is skipped when imageTestsEnabled is false, and CancelImageCreation takes effect immediately. DeleteImage is refused while the build is not finished.",
		"Component documents are checked against the AWSTOE schema of the user guide (schemaVersion, phases with at least one of build, validate or test, unique step names, inputs, timeoutSeconds, onFailure, maxAttempts); action modules and {{ }} references are not checked, parameters and other top-level fields are refused, and TEST means a document with no build or validate phase (unverified). Only data is accepted: uri, kmsKeyId and dryRun are refused. Version nodes must be plain integers up to 2^30-1, wildcard (x) versions are refused, and the build number is always 1 because a name and version can be created once. A recipe lists up to 20 distinct components of one platform (none is also accepted, following the API reference); component parameters, parent images, block device mappings and instance configuration are stored but not resolved or applied. Pipelines take an image recipe and an infrastructure configuration; schedules, workflows, scanning, execution roles and logging configuration are refused, StartImagePipelineExecution can manually start a pipeline even when it is DISABLED, and images keep copies of the recipe and configurations they were built from.",
		"UpdateDistributionConfiguration and UpdateLifecyclePolicy accept client tokens without recording them; UpdateImagePipeline and UpdateInfrastructureConfiguration record them like the Create operations. All four replace every updatable member, so one left out of the request is removed, and the status of a pipeline or lifecycle policy returns to ENABLED. List filters, owners other than Self, byName and container recipes are refused, latestVersionReferences are not returned, and lists show new resources at once. A missing resource answers InvalidRequestException where the official operation models no ResourceNotFoundException. Workflows, container recipes, imports, policies, scans, lifecycle executions and the other build APIs return UnknownOperationException with HTTP 501. IAM tag condition keys and imagebuilder:Ec2MetadataHttpTokens and imagebuilder:StatusTopicArn are not evaluated, the pipeline limit of 100 exceeds the AWS default quota of 75, and instance profiles, subnets, security groups, KMS keys and parent images are not checked against other services.",
	},
}

var lowercaseImageBuilderName = regexp.MustCompile(`^[a-z0-9_-]+$`)

// imageBuilderName refuses names whose official ARN would be a lowercased,
// hyphenated form that the simulator does not derive.
func imageBuilderName(input map[string]any) error {
	if name, ok := input["name"].(string); ok && !lowercaseImageBuilderName.MatchString(name) {
		return Failure("InvalidRequestException", "The simulator requires lowercase Image Builder names without spaces so the ARN keeps the name unchanged.")
	}
	return nil
}

var ecs = &Service{
	Model: "ecs", Title: "Amazon Elastic Container Service", IAMPrefix: "ecs", Issues: []int{112, 273},
	Resources: []*Resource{
		{Kind: "cluster", Shape: "Cluster", ID: "name", ARN: "arn:{partition}:ecs:{region}:{account}:cluster/{name}",
			ARNMember: "clusterArn", NameMember: "clusterName", Unique: true, Limit: 100,
			Generate: map[string]any{"status": "ACTIVE", "registeredContainerInstancesCount": 0, "runningTasksCount": 0,
				"pendingTasksCount": 0, "activeServicesCount": 0, "statistics": []any{}, "capacityProviders": []any{},
				"defaultCapacityProviderStrategy": []any{}, "attachments": []any{},
				"settings": []any{map[string]any{"name": "containerInsights", "value": "disabled"}}}},
		{Kind: "taskDefinition", Shape: "TaskDefinition", ID: "name", ARN: "arn:{partition}:ecs:{region}:{account}:task-definition/{id}",
			ARNMember: "taskDefinitionArn", NameMember: "family", Limit: 200,
			Generate: map[string]any{"status": "ACTIVE", "registeredAt": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateCluster", Kind: Create, Resource: "cluster", Check: ecsCreateCluster},
		{Name: "DescribeClusters", Kind: List, Resource: "cluster", Names: "clusters", Accept: []string{"include"}, Check: ecsDescribeClusters, Handle: ecsClustersCounted, Described: true,
			Failures: "failures", FailureItem: map[string]any{"arn": "$name", "reason": "MISSING"}},
		{Name: "ListClusters", Kind: List, Resource: "cluster", ListValue: "clusterArn"},
		{Name: "UpdateCluster", Kind: Update, Resource: "cluster", Lookup: "cluster", Fields: []string{"settings", "configuration"}, Check: ecsCapacityProviders, Handle: ecsClustersCounted, Described: true},
		{Name: "UpdateClusterSettings", Kind: Update, Resource: "cluster", Lookup: "cluster", Fields: []string{"settings"}, Handle: ecsClustersCounted, Described: true},
		{Name: "PutClusterCapacityProviders", Kind: Update, Resource: "cluster", Edit: true, Lookup: "cluster",
			Fields: []string{"capacityProviders", "defaultCapacityProviderStrategy"}, Check: ecsCapacityProviders, Handle: ecsClustersCounted, Described: true},
		{Name: "DeleteCluster", Kind: Delete, Resource: "cluster", Lookup: "cluster", Set: map[string]any{"status": "INACTIVE"}, CheckInUse: ecsClusterInUse},
		{Name: "RegisterTaskDefinition", Kind: Create, Resource: "taskDefinition", Check: ecsTaskDefinition},
		{Name: "DescribeTaskDefinition", Kind: Read, Resource: "taskDefinition", Lookup: "taskDefinition", Accept: []string{"include"}},
		{Name: "ListTaskDefinitions", Kind: List, Resource: "taskDefinition", ListValue: "taskDefinitionArn", Accept: []string{"sort"}, Filters: map[string]string{"status": "status", "familyPrefix": "family"}},
		{Name: "DeregisterTaskDefinition", Kind: Update, Resource: "taskDefinition", Lookup: "taskDefinition",
			Set: map[string]any{"status": "INACTIVE", "deregisteredAt": "$now"}},
		{Name: "RunTask", Kind: Native, Handle: ecsRunTask},
		{Name: "StopTask", Kind: Native, Handle: ecsStopTask},
		{Name: "DescribeTasks", Kind: Native, Handle: ecsDescribeTasks},
		{Name: "ListTasks", Kind: Native, Handle: ecsListTasks},
		{Name: "CreateService", Kind: Native, Handle: ecsCreateService},
		{Name: "DescribeServices", Kind: Native, Handle: ecsDescribeServices},
		{Name: "ListServices", Kind: Native, Handle: ecsListServices},
		{Name: "UpdateService", Kind: Native, Handle: ecsUpdateService},
		{Name: "DeleteService", Kind: Native, Handle: ecsDeleteService},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"A Fargate task of one Python container runs in the simulator's own Python 3.12.16. No other container runtime exists: no image is pulled and no container instance or network interface is started. EKS pods do not run. RunTask, StopTask, DescribeTasks, ListTasks, CreateService, DescribeServices, ListServices, UpdateService and DeleteService are native; StartTask, task sets, container instances, attributes, account settings, capacity provider CRUD, service deployments and revisions, ECS Exec, Express gateway services, task protection, agent state submission and every other unbound operation return UnknownOperationException with HTTP 501.",
		"RunTask records 1 to 10 tasks (the documented per-call quota) of an ACTIVE task definition revision that lists FARGATE in requiresCompatibilities (otherwise ClientException), in an existing cluster of the Region (otherwise ClusterNotFoundException). A task runs, the oldest first and one at a time, when it has exactly one essential container with the official python:3.12 image, its entryPoint and command are python3 -c with the source, and the task has only members that the simulator reads: environment, cpu, memory, executionRoleArn, a LINUX runtimePlatform, the awslogs log driver and overrides of these. It goes from PROVISIONING to PENDING, RUNNING and STOPPED with stopCode EssentialContainerExited and the exit code of the program. A run has at most 30 seconds and 256 KiB of output. The output, at most 500 lines, goes to the log group of the awslogs options with the execution role; without that role or its permissions the task stops with TaskFailedToStart and ResourceInitializationError. Any other task is PROVISIONING for 2 seconds of the engine clock (a simulator choice; AWS documents no duration) and then STOPPED with stopCode TaskFailedToStart and a stoppedReason that names the image, the command or the member. StopTask stops a waiting task at once and a running one when its program has ended, with stopCode UserInitiated and the given reason, and deletes its tags, as StopTask documents; StopTask on a stopped task changes nothing.",
		"Only Fargate capacity exists: launchType FARGATE, or a strategy of the FARGATE and FARGATE_SPOT capacity providers associated with the cluster (at most 20 items, one base, a positive weight when there are several; tasks are assigned base first, then by weight), or the cluster's default strategy. Without either, the EC2 launch type applies; EC2 and EXTERNAL answer InvalidParameterException \"No Container Instances were found in your cluster.\" and MANAGED_INSTANCES is refused. networkConfiguration.awsvpcConfiguration with 1 to 16 subnets and at most 5 security groups is required; subnet and security group IDs are not resolved and no attachment is reported. platformVersion accepts LATEST (the default) and 1.4.0 and answers PlatformUnknownException otherwise.",
		"RunTask refuses with InvalidParameterException, before writing anything: placement constraints and strategies, volume configurations, referenceId, enableExecuteCommand or enableECSManagedTags set to true, propagateTags SERVICE, startedBy outside 128 letters, numbers, hyphens, forward slashes and underscores, overrides longer than 8192 characters (measured as compact JSON), container overrides that name no container of the task definition or carry environmentFiles, inference accelerator overrides, tag keys or values starting with aws: in any case, duplicate tag keys, and control characters in any string. Task overrides are stored and echoed; their taskRoleArn and executionRoleArn need iam:PassRole (a bare role name is completed in the simulator account). propagateTags TASK_DEFINITION copies the revision's tags. RunTask is authorized as ecs:RunTask on the resolved revision ARN (family:* when the family has no ACTIVE revision), plus ecs:TagResource on each new task ARN when the request has tags.",
		"A RunTask clientToken (1 to 64 characters in the ASCII range 33 to 126) replays the tasks it created while any of them is retained; the same token with other parameters answers ConflictException with their ARNs in resourceIds. A stopped task stays visible to DescribeTasks, ListTasks and tag operations for exactly one hour after it stopped (DescribeTasks documents at least one hour) and is deleted by the next RunTask in its cluster after that. A cluster retains at most 1000 tasks (a simulator limit; InvalidParameterException beyond). DescribeTasks takes 1 to 100 task IDs or ARNs, answers MISSING failures for unknown, expired or other-cluster tasks and returns tags only with include TAGS. ListTasks defaults to desiredStatus RUNNING (also of tasks that wait), PENDING matches nothing, startedBy must be the only filter, a serviceName must name a retained service and matches no task, a containerInstance matches no task, and maxResults is 1 to 100 with a default of 100 and a nextToken bound to the operation, Region and filters.",
		"Services keep desiredCount 0: a run has at most 30 seconds, so no service task could keep running, and desiredCount above 0 is refused with InvalidParameterException and a missing desiredCount too (it is required for REPLICA). runningCount and pendingCount are 0 and each service has one PRIMARY deployment (id ecs-svc/ and 19 digits) with rolloutState COMPLETED; taskDefinition, networkConfiguration, platformVersion and forceNewDeployment replace it with a new deployment, as UpdateService documents, and other members do not. The service scheduler writes no events. Services require a Fargate placement and awsvpc network configuration as tasks do, the ECS deployment controller, the REPLICA strategy (DAEMON is refused for Fargate) and ROLLING deployments; deploymentConfiguration defaults to maximumPercent 200 and minimumHealthyPercent 100 (the documented REPLICA defaults) and alarms, bake time, lifecycle hooks, linear and canary settings are refused. Load balancers, service registries, Service Connect, placement, EBS volumes, VPC Lattice, role, healthCheckGracePeriodSeconds, ECS Exec and ECS managed tags are refused (an empty list is accepted). UpdateService changes a capacity provider strategy only to another non-empty Fargate strategy.",
		"Service names are unique among the ACTIVE services of a cluster (InvalidParameterException); a CreateService clientToken (1 to 36 characters) with the same parameters returns the existing service. A cluster holds at most 5000 ACTIVE services (the documented quota). DeleteService makes a service INACTIVE at once because it never has tasks to drain, so DRAINING never occurs and force has no further effect; an INACTIVE service is not listed, stays describable for one hour (a simulator choice) and its name can be reused, which replaces the record. UpdateService on an INACTIVE service answers ServiceNotActiveException and DeleteService ServiceNotFoundException. DescribeServices takes 1 to 10 names or ARNs and answers MISSING failures. ListServices lists ACTIVE services, maxResults 1 to 100 with a default of 10; every service is customer managed, so resourceManagementType ECS matches none. CreateService is authorized on the service ARN, plus ecs:TagResource with tags; iam:PassRole never arises because role, load balancer, EBS and VPC Lattice members are refused.",
		"Operations that model AccessDeniedException (RunTask, CreateService, UpdateService) answer a denial with HTTP 400 as their API reference pages list; the others answer HTTP 403, the common error. Every task and service operation is authorized on the ARN the request names before the cluster, task or service is looked up, and ListTasks and ListServices on *. DeleteCluster answers ClusterContainsServicesException while an ACTIVE service exists and ClusterContainsTasksException while a task has not stopped, and otherwise deletes the cluster's INACTIVE services and stopped tasks with it. DescribeClusters and the updates of a cluster report activeServicesCount, runningTasksCount and pendingTasksCount from stored services and tasks.",
		"Clusters accept only the AWS-managed FARGATE and FARGATE_SPOT capacity providers; Service Connect namespaces do not exist. A missing clusterName creates the default cluster and DescribeClusters without clusters describes it. Creating a live cluster name again is refused. DescribeClusters and DescribeTaskDefinition always return settings, configuration and tags, and failures name the identifier as supplied.",
		"RegisterTaskDefinition stores each family revision under its own ARN. DescribeTaskDefinition accepts a family (latest ACTIVE revision), family:revision or ARN. Deregistration requires a revision and retains it for numbering. Describe omits inactive revisions without a referencing workload. ListTaskDefinitions defaults to ACTIVE and filters by the full family name. Explicit INACTIVE listing is unsupported because the simulator does not track live task or service references. A region retains up to 200 task definition revisions including inactive ones. CloudFormation CreateStack registers task definitions in the same store. Ref and GetAtt TaskDefinitionArn return the revision ARN. DeleteStack retires the owned revision unless DeletionPolicy is Retain. Fargate task definitions must use awsvpc networking and a documented Linux task CPU and memory combination.",
	},
}

var ecsName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,255}$`)

// ecsCreateCluster applies the official default cluster name and the
// documented cluster name characters before the capacity-provider rules.
func ecsCreateCluster(input map[string]any) error {
	if _, ok := input["clusterName"]; !ok {
		input["clusterName"] = "default"
	}
	if name, _ := input["clusterName"].(string); !ecsName.MatchString(name) {
		return Failure("InvalidParameterException", "Cluster names contain up to 255 letters, numbers, hyphens and underscores.")
	}
	return ecsCapacityProviders(input)
}

// ecsDescribeClusters describes the default cluster when none is named,
// as the official API does.
func ecsDescribeClusters(input map[string]any) error {
	if names, _ := input["clusters"].([]any); len(names) == 0 {
		input["clusters"] = []any{"default"}
	}
	return nil
}

// ecsCapacityProviders allows only the AWS-managed Fargate capacity
// providers, requires the default strategy to name associated providers
// and refuses Service Connect, whose Cloud Map namespaces do not exist.
func ecsCapacityProviders(input map[string]any) error {
	if _, ok := input["serviceConnectDefaults"]; ok {
		return Failure("NamespaceNotFoundException", "The simulator has no AWS Cloud Map namespace for Service Connect.")
	}
	associated := map[string]bool{}
	providers, _ := input["capacityProviders"].([]any)
	for _, item := range providers {
		name, _ := item.(string)
		if name != "FARGATE" && name != "FARGATE_SPOT" {
			return Failure("InvalidParameterException", "Only the FARGATE and FARGATE_SPOT capacity providers exist in the simulator.")
		}
		associated[name] = true
	}
	strategy, _ := input["defaultCapacityProviderStrategy"].([]any)
	for _, item := range strategy {
		entry, _ := item.(map[string]any)
		if name, _ := entry["capacityProvider"].(string); !associated[name] {
			return Failure("InvalidParameterException", "The default capacity provider strategy may name only capacity providers associated with the cluster.")
		}
	}
	return nil
}

// ecsTaskDefinition checks the family name and the documented Fargate
// requirements: awsvpc networking and a supported task CPU/memory size.
func ecsTaskDefinition(input map[string]any) error {
	if family, _ := input["family"].(string); !ecsName.MatchString(family) {
		return Failure("ClientException", "Task definition families contain up to 255 letters, numbers, hyphens and underscores.")
	}
	compatibilities, _ := input["requiresCompatibilities"].([]any)
	fargate := false
	for _, item := range compatibilities {
		fargate = fargate || item == "FARGATE"
	}
	if !fargate {
		return nil
	}
	if input["networkMode"] != "awsvpc" {
		return Failure("ClientException", "Fargate task definitions require the awsvpc network mode.")
	}
	cpuText, _ := input["cpu"].(string)
	memoryText, _ := input["memory"].(string)
	cpu, cpuOK := fargateUnits(cpuText, "vcpu")
	memory, memoryOK := fargateUnits(memoryText, "gb")
	if !cpuOK || !memoryOK || !fargateSize(cpu, memory) {
		return Failure("ClientException", "Fargate task definitions require a supported task-level cpu and memory combination.")
	}
	return nil
}

// fargateUnits converts "512", "0.5 vCPU" or "1 GB" into CPU units or MiB.
func fargateUnits(text, unit string) (int64, bool) {
	text = strings.ToLower(strings.TrimSpace(text))
	if number := strings.TrimSpace(strings.TrimSuffix(text, unit)); number != text {
		value, err := strconv.ParseFloat(number, 64)
		return int64(value * 1024), err == nil && value > 0
	}
	value, err := strconv.ParseInt(text, 10, 64)
	return value, err == nil && value > 0
}

// fargateSize reports whether a task size is a documented Linux Fargate
// CPU (units) and memory (MiB) combination.
func fargateSize(cpu, memory int64) bool {
	within := func(low, high, step int64) bool { return memory >= low && memory <= high && (memory-low)%step == 0 }
	switch cpu {
	case 256:
		return memory == 512 || memory == 1024 || memory == 2048
	case 512:
		return within(1024, 4096, 1024)
	case 1024:
		return within(2048, 8192, 1024)
	case 2048:
		return within(4096, 16384, 1024)
	case 4096:
		return within(8192, 30720, 1024)
	case 8192:
		return within(16384, 61440, 4096)
	case 16384:
		return within(32768, 122880, 8192)
	}
	return false
}

var eks = &Service{
	Model: "eks", Title: "Amazon Elastic Kubernetes Service", IAMPrefix: "eks", Issues: []int{113, 273},
	Resources: []*Resource{
		{Kind: "cluster", Shape: "Cluster", ID: "name", ARN: "arn:{partition}:eks:{region}:{account}:cluster/{name}",
			ARNMember: "arn", NameMember: "name", Unique: true, Limit: eksClusterQuota, Gone: eksGone},
		{Kind: "nodegroup", Shape: "Nodegroup", Parent: "cluster", ParentMember: "clusterName", ID: "uuid",
			ARN: "arn:{partition}:eks:{region}:{account}:nodegroup/{parent}/{name}/{id}", ARNMember: "nodegroupArn", NameMember: "nodegroupName",
			Unique: true, Limit: eksNodegroupQuota, Gone: eksGone},
		{Kind: "fargateProfile", Shape: "FargateProfile", Parent: "cluster", ParentMember: "clusterName", ID: "uuid",
			ARN: "arn:{partition}:eks:{region}:{account}:fargateprofile/{parent}/{name}/{id}", ARNMember: "fargateProfileArn", NameMember: "fargateProfileName",
			Unique: true, Limit: eksFargateProfileQuota, Gone: eksGone},
		{Kind: "accessEntry", Shape: "AccessEntry", Parent: "cluster", ParentMember: "clusterName", ID: "uuid",
			ARN: "arn:{partition}:eks:{region}:{account}:access-entry/{parent}/{id}", ARNMember: "accessEntryArn", NameMember: "principalArn",
			Unique: true, Limit: eksAccessEntryQuota},
	},
	Ops: []Op{
		{Name: "CreateCluster", Kind: Native, Handle: eksCreateCluster},
		{Name: "DescribeCluster", Kind: Native, Handle: eksDescribeCluster},
		{Name: "ListClusters", Kind: Native, Handle: eksListClusters},
		{Name: "DeleteCluster", Kind: Native, Handle: eksDeleteCluster},
		{Name: "CreateNodegroup", Kind: Native, Handle: eksCreateNodegroup},
		{Name: "DescribeNodegroup", Kind: Native, Handle: eksDescribeNodegroup},
		{Name: "ListNodegroups", Kind: Native, Handle: eksListNodegroups},
		{Name: "DeleteNodegroup", Kind: Native, Handle: eksDeleteNodegroup},
		{Name: "CreateFargateProfile", Kind: Native, Handle: eksCreateFargateProfile},
		{Name: "DescribeFargateProfile", Kind: Native, Handle: eksDescribeFargateProfile},
		{Name: "ListFargateProfiles", Kind: Native, Handle: eksListFargateProfiles},
		{Name: "DeleteFargateProfile", Kind: Native, Handle: eksDeleteFargateProfile},
		{Name: "CreateAccessEntry", Kind: Native, Handle: eksCreateAccessEntry},
		{Name: "DescribeAccessEntry", Kind: Native, Handle: eksDescribeAccessEntry},
		{Name: "ListAccessEntries", Kind: Native, Handle: eksListAccessEntries},
		{Name: "UpdateAccessEntry", Kind: Native, Handle: eksUpdateAccessEntry},
		{Name: "DeleteAccessEntry", Kind: Native, Handle: eksDeleteAccessEntry},
		{Name: "AssociateAccessPolicy", Kind: Native, Handle: eksAssociateAccessPolicy},
		{Name: "DisassociateAccessPolicy", Kind: Native, Handle: eksDisassociateAccessPolicy},
		{Name: "ListAssociatedAccessPolicies", Kind: Native, Handle: eksListAssociatedAccessPolicies},
		{Name: "ListAccessPolicies", Kind: Native, Handle: eksListAccessPolicies},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Handle: eksTagged},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn", Handle: eksTagged},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn", Handle: eksTagged},
	},
	Bounds: []string{
		"Clusters and managed node groups are control-plane metadata: no certificate authority, OIDC issuer, platform version, network interface, EC2 instance, Auto Scaling group or add-on exists, so DescribeCluster omits certificateAuthority, identity and platformVersion and DescribeNodegroup omits releaseVersion and resources. Subnet, security group and IAM role IDs are stored as given without resolving them in EC2 or IAM.",
		"Creation and deletion each take five seconds on the engine clock (a simulator choice; AWS documents no duration): CREATING then ACTIVE, DELETING then gone. Status is evaluated on read; the next EKS write in the Region removes finished deletions. Clusters stored by the earlier catalog-only release keep their stored status (they were never checked by these rules) and can be described, listed, tagged and deleted.",
		"CreateCluster requires version (AWS publishes no default) and accepts the Kubernetes versions of the Amazon EKS release calendar from their release until the end of extended support (1.32 to 1.37 as read on 2026-12-13), at least two subnets, up to five security groups and at most 40 public access CIDR blocks. It refuses log export, KMS envelope encryption, Outposts, Hybrid Nodes networks, Auto Mode, zonal shift, provisioned control plane tiers, deletion protection and, in the API modes, bootstrapClusterCreatorAdminPermissions true (the simulator does not know the caller's IAM ARN) with InvalidParameterException. DeleteCluster refuses a cluster with node groups or Fargate profiles with ResourceInUseException and deletes its access entries, namespaces and Pods.",
		"CreateNodegroup requires an ACTIVE cluster (InvalidRequestException), the cluster's version, and a complete scalingConfig (AWS publishes no defaults) with maxSize up to the 450-node quota; it refuses launch templates, remote access, release versions, node repair, CUSTOM AMIs and capacity blocks. Quotas: 100 clusters per Region, 30 node groups per cluster, 3000 access entries per cluster (ResourceLimitExceededException).",
		"Access entries need an ACTIVE cluster in the API or API_AND_CONFIG_MAP mode (InvalidRequestException otherwise; the error is a simulator choice) and accept the types STANDARD, EC2_LINUX and EC2_WINDOWS. Access policies come from the documented list, are associated only with STANDARD entries at cluster or namespace scope, and the seven policies designated for service-linked roles are refused. Cluster updates, node group updates, add-ons, capabilities, identity provider configs, pod identity associations, insights, connected clusters and EKS Anywhere subscriptions answer UnknownOperationException with HTTP 501.",
		"DescribeCluster of an ACTIVE cluster has an endpoint below /_eks/ of the simulator, which serves a small part of the Kubernetes API over the same HTTP listener: discovery, and create, get, list and delete of namespaces and Pods with the status and log of a Pod. The only credential is the token of aws eks get-token (a presigned sts:GetCallerIdentity with the cluster name) signed by a role session of the simulator, valid for 15 minutes. The access entry of the role and its access policies decide; Kubernetes groups and RBAC grant nothing, and endpointPublicAccess, endpointPrivateAccess and publicAccessCidrs do not restrict this endpoint. certificateAuthority is not returned. The endpoint is plain HTTP, to which kubectl sends no token, unless the simulator is started with --aws-sdk-dir, which gives its listener TLS. Watch, patch, update, other resources and requests over 32 KiB are refused.",
		"A Pod runs only when an ACTIVE Fargate profile of its cluster matches its namespace and labels at its creation (quotas: 10 profiles per cluster, 5 selectors per profile, 5 label pairs per selector); any other Pod stays Pending with the reason Unschedulable. A Pod is one container of the image python:3.12 with python3 -c and a source, restartPolicy Never and literal variables; volumes, init containers, probes, ports, service accounts and every other member are refused with HTTP 422. It runs in the simulator's contained Python for at most 30 seconds, 128 MiB of memory and 64 KiB of log, one Pod at a time, without network or AWS credentials. Simulator limits: 50 namespaces and 100 Pods for a cluster, 300 namespaces and 300 Pods for all clusters, 50 labels for an object, and 100 namespaces in an access scope.",
	},
}

var codeArtifact = &Service{
	Model: "codeartifact", Title: "AWS CodeArtifact", IAMPrefix: "codeartifact", Issues: []int{135},
	AccountMembers: []string{"domainOwner", "administratorAccount"},
	Resources: []*Resource{
		{Kind: "domain", Shape: "DomainDescription", Summary: "DomainSummary", ID: "name", ARN: "arn:{partition}:codeartifact:{region}:{account}:domain/{name}",
			ARNMember: "arn", NameMember: "name", Unique: true, Limit: 100, Aliases: map[string]string{"domain": "name"},
			Generate: map[string]any{"owner": "$account", "status": "Active", "createdTime": "$now", "assetSizeBytes": 0}},
		{Kind: "repository", Shape: "RepositoryDescription", Summary: "RepositorySummary", Parent: "domain", ParentMember: "domainName", ID: "name",
			ARN:       "arn:{partition}:codeartifact:{region}:{account}:repository/{parent}/{name}",
			ARNMember: "arn", NameMember: "name", Unique: true, Limit: 100, Aliases: map[string]string{"repository": "name"},
			Generate: map[string]any{"domainName": "$parentId", "domainOwner": "$account", "administratorAccount": "$account",
				"createdTime": "$now", "upstreams": []any{}, "externalConnections": []any{}}},
	},
	Ops: []Op{
		{Name: "CreateDomain", Kind: Create, Resource: "domain"},
		{Name: "DescribeDomain", Kind: Read, Handle: caDescribeDomain, Resource: "domain", Lookup: "domain"},
		{Name: "ListDomains", Kind: List, Resource: "domain"},
		{Name: "DeleteDomain", Kind: Delete, Resource: "domain", Lookup: "domain", Set: map[string]any{"status": "Deleted"}},
		{Name: "CreateRepository", Kind: Create, Resource: "repository", Parent: "domain", Check: codeArtifactUpstreams},
		{Name: "DescribeRepository", Kind: Read, Resource: "repository", Parent: "domain", Lookup: "repository"},
		{Name: "ListRepositoriesInDomain", Kind: List, Resource: "repository", Parent: "domain"},
		{Name: "UpdateRepository", Kind: Update, Resource: "repository", Parent: "domain", Lookup: "repository",
			Fields: []string{"description", "upstreams"}, Check: codeArtifactUpstreams},
		{Name: "DeleteRepository", Kind: Delete, Resource: "repository", Parent: "domain", Lookup: "repository"},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
		{Name: "PublishPackageVersion", Kind: Native, Handle: caPublishVersion, Check: caPublishCheck, BodyLimit: caAssetBytes},
		{Name: "GetPackageVersionAsset", Kind: Native, Handle: caGetAsset, Check: caNamespace},
		{Name: "ListPackages", Kind: Native, Handle: caListPackages, Check: caNoOriginFilter},
		{Name: "DescribePackage", Kind: Native, Handle: caDescribePackage, Check: caNamespace},
		{Name: "ListPackageVersions", Kind: Native, Handle: caListVersions, Check: caListVersionsCheck},
		{Name: "DescribePackageVersion", Kind: Native, Handle: caDescribeVersion, Check: caNamespace},
		{Name: "ListPackageVersionAssets", Kind: Native, Handle: caListAssets, Check: caNamespace},
		{Name: "UpdatePackageVersionsStatus", Kind: Native, Handle: caUpdateStatus, Check: caStatusSet("update")},
		{Name: "DeletePackageVersions", Kind: Native, Handle: caDeleteVersions, Check: caStatusSet("delete")},
		{Name: "DisposePackageVersions", Kind: Native, Handle: caDisposeVersions, Check: caStatusSet("delete")},
		{Name: "DeletePackage", Kind: Native, Handle: caDeletePackage, Check: caNamespace},
	},
	Bounds: []string{
		"Domains and repositories are configuration metadata; encryption keys are stored without resolving them. Domains with repositories cannot be deleted. Deleting a repository deletes its packages, versions and assets. DescribeDomain reports repositoryCount and assetSizeBytes from the stored repositories and assets.",
		"Only generic packages exist. PublishPackageVersion stores the uploaded bytes after checking assetSHA256 against their SHA-256, requires a namespace and refuses every other format. GetPackageVersionAsset returns exactly the stored bytes of a Published or Unlisted version; Archived and Unfinished versions answer ConflictException and Disposed versions have no assets. Assets are never fetched from or served to a package manager.",
		"Simulator limits, not AWS quotas (AWS allows 5 GB per asset and 350 assets per version): an asset is at most 4 MiB, a version has at most 20 assets, a package at most 50 versions, a repository at most 50 packages, and a Region holds at most 32 MiB of assets. Deleting or disposing versions releases their bytes.",
		"Versions move between Published, Unlisted and Archived with UpdatePackageVersionsStatus, and from Unfinished only to Published. DisposePackageVersions deletes the assets and keeps the version as Disposed; DeletePackageVersions and DeletePackage remove the rows, and a package with no version left no longer exists. The three batch operations are all or nothing, as the user guide documents for status updates: when any version cannot change, none changes, the failing versions report NOT_FOUND, MISMATCHED_REVISION, MISMATCHED_STATUS or NOT_ALLOWED and every other version reports SKIPPED; the guide says the contract does not guarantee this, and applying it to dispose and delete is an assumption. versionRevisions must name only listed versions. A revision is an opaque string that names the set of assets: publishing a new asset changes it and a status change does not. DisposePackageVersions also changes it, a simulator choice that is unverified: the user guide's dispose example returns the earlier revision unchanged.",
		"Lists page in a stable order (packages and assets by creation, versions newest published first, which is the only sortBy value PUBLISHED_TIME) with a default page of 100, which is a simulator choice. ListPackages refuses the publish and upstream filters, because no package has an origin configuration; originConfiguration, displayName, summary, homePage, licenses and defaultDisplayVersion are never reported; every version has the INTERNAL origin.",
		"Upstream repositories and external connections are refused, so no package is ever fetched from a public registry. GetRepositoryEndpoint and GetAuthorizationToken answer UnknownOperationException with HTTP 501 because no package manager protocol is served. Domain and repository permissions policies are not stored or evaluated, and ListRepositories across domains, CopyPackageVersions, package dependencies, readme, package origin configuration and package groups return UnknownOperationException with HTTP 501.",
	},
}

// codeArtifactUpstreams refuses upstream chains the simulator cannot resolve.
func codeArtifactUpstreams(input map[string]any) error {
	if upstreams, _ := input["upstreams"].([]any); len(upstreams) > 0 {
		return Failure("ValidationException", "Upstream repositories are not resolved by the simulator.")
	}
	return nil
}

var codeBuild = &Service{
	Model: "codebuild", Title: "AWS CodeBuild", IAMPrefix: "codebuild", Issues: []int{136},
	Resources: []*Resource{
		{Kind: "project", Shape: "Project", ID: "name", ARN: "arn:{partition}:codebuild:{region}:{account}:project/{name}",
			ARNMember: "arn", NameMember: "name", Unique: true, Limit: 100,
			Generate: map[string]any{"created": "$now", "lastModified": "$now", "timeoutInMinutes": 60, "queuedTimeoutInMinutes": 480,
				"projectVisibility": "PRIVATE", "badge": map[string]any{"badgeEnabled": false}}},
		{Kind: "reportGroup", Shape: "ReportGroup", ID: "name", ARN: "arn:{partition}:codebuild:{region}:{account}:report-group/{name}",
			ARNMember: "arn", NameMember: "name", Unique: true, Limit: 100,
			Generate: map[string]any{"created": "$now", "lastModified": "$now", "status": "ACTIVE"}},
	},
	Ops: []Op{
		{Name: "CreateProject", Kind: Create, Resource: "project", Check: cbProjectCheck(false)},
		{Name: "BatchGetProjects", Kind: List, Resource: "project", Names: "names", Failures: "projectsNotFound"},
		{Name: "ListProjects", Kind: List, Resource: "project", ListValue: "name"},
		{Name: "UpdateProject", Kind: Update, Resource: "project", Lookup: "name", Touch: []string{"lastModified"}, Check: cbProjectCheck(true), Merged: cbProjectMerged,
			Fields: []string{"description", "source", "secondarySources", "sourceVersion", "secondarySourceVersions", "artifacts", "secondaryArtifacts",
				"cache", "environment", "serviceRole", "timeoutInMinutes", "queuedTimeoutInMinutes", "encryptionKey", "vpcConfig", "logsConfig",
				"fileSystemLocations", "buildBatchConfig", "concurrentBuildLimit", "autoRetryLimit"}},
		{Name: "DeleteProject", Kind: Delete, Resource: "project", Lookup: "name"},
		{Name: "StartBuild", Kind: Native, Handle: cbStartBuild, Check: cbStartCheck},
		{Name: "BatchGetBuilds", Kind: Native, Handle: cbBatchGetBuilds, Check: cbIDsCheck},
		{Name: "StopBuild", Kind: Native, Handle: cbStopBuild, Check: cbIDsCheck},
		{Name: "BatchDeleteBuilds", Kind: Native, Handle: cbBatchDeleteBuilds, Check: cbIDsCheck},
		{Name: "ListBuilds", Kind: Native, Handle: cbListBuilds},
		{Name: "ListBuildsForProject", Kind: Native, Handle: cbListBuildsForProject},
		{Name: "CreateReportGroup", Kind: Create, Resource: "reportGroup"},
		{Name: "BatchGetReportGroups", Kind: List, Resource: "reportGroup", Names: "reportGroupArns"},
		{Name: "ListReportGroups", Kind: List, Resource: "reportGroup", ListValue: "arn"},
		{Name: "UpdateReportGroup", Kind: Update, Resource: "reportGroup", Lookup: "arn", Fields: []string{"exportConfig"}, Touch: []string{"lastModified"}},
		{Name: "DeleteReportGroup", Kind: Delete, Resource: "reportGroup", Lookup: "arn", Accept: []string{"deleteReports"}},
	},
	Bounds: []string{
		"Projects and report groups are configuration metadata: sources, roles, images and keys are stored without contacting them, and no batch build, sandbox, report, webhook, fleet or source credential exists. CreateProject and UpdateProject check iam:PassRole on the serviceRole they name (a role name is the account's role ARN) before anything is stored, because the service authorization reference lists it as their dependent action; its condition iam:PassedToService is not evaluated, and the role is never assumed. StartBuild checks no iam:PassRole: the reference lists it for the role StartBuild passes, and serviceRoleOverride, the only member that passes one, is refused. The reference also lists secretsmanager:DescribeSecret for CreateProject and UpdateProject; the simulator does not check it, and a project that names a Secrets Manager secret (a SECRETS_MANAGER environment variable, a registryCredential or a source.auth of type SECRETS_MANAGER) is stored but cannot run a build. concurrentBuildLimit must be at least 1, and UpdateProject also takes the documented -1 that removes it; the model states no range, so refusing 0 and other negative values with InvalidInputException is a simulator choice.",
		"With --build-engine, the operator runs every build in a local container instead: its commands run in a shell as the service role, with S3 sources and artifacts, exported variables and CloudWatch Logs. The page AWS CodeBuild of the documentation lists what such a build supports. All other statements here describe builds without that option.",
		"By default, StartBuild starts no container, shell, image pull or log delivery. The simulator itself interprets the inline buildspec of a NO_SOURCE project (or an inline buildspecOverride) that holds only version 0.2 and phases install, pre_build, build and post_build, each with only commands, and each command exactly true, false or sleep followed by whole seconds of at most six digits, with only ASCII spaces around it (YAML drops white space around an unquoted command; any other white space in a quoted one is refused). Simulator limits, not AWS quotas: the buildspec is at most 16384 bytes and a phase has at most 100 commands. StartBuild answers InvalidInputException, names the member and stores nothing when the buildspec holds anything else (env, artifacts, reports, cache, finally, on-failure, run-as, runtime-versions, any other command, YAML anchors or repeated keys, a file path or an S3 ARN), or when the project is outside the fixture: a source other than NO_SOURCE or a source.auth of type SECRETS_MANAGER, artifacts other than NO_ARTIFACTS, a cache other than NO_CACHE, an environment type other than LINUX_CONTAINER or ARM_CONTAINER, environment members other than type, image, computeType, environmentVariables, privilegedMode and imagePullCredentialsType, a PARAMETER_STORE or SECRETS_MANAGER variable, CloudWatch Logs not set to DISABLED (they are enabled by default) or S3 logs enabled, secondary sources or artifacts, sourceVersion, vpcConfig, fileSystemLocations or an autoRetryLimit above 0. In default mode, only the following StartBuild members are accepted: projectName, buildspecOverride, timeoutInMinutesOverride, logsConfigOverride and idempotencyToken; every other override is refused, and so is a C0 or C1 control character or DEL in any of their text or in the project's inline buildspec (a buildspec may hold line breaks and tabs), a simulator choice. A project with no stored timeoutInMinutes runs with the documented default of 60; a stored value outside 5 to 2160, which no write accepts, is refused with InvalidInputException naming timeoutInMinutes.",
		"With service routing enabled for CodeBuild, S3 projects can read a ZIP of up to 16 MiB from the selected local S3 backend after role trust and object permission checks. A separately configured offline Node.js 24 worker can execute a supported buildspec in a disposable container and accepts bounded plaintext environmentVariablesOverride. Neither mode uploads artifacts or logs.",
		"An interpreted build is evaluated when it is read, against the engine clock, with no background work: sleep takes its seconds, false fails its phase with the context COMMAND_EXECUTION_ERROR (that code and its message are the ones AWS builds show; no reference page that could be read states them), and the commands after a failed one are skipped. Phases follow the user guide's Build phase transitions diagram: a failed INSTALL or PRE_BUILD ends the buildspec phases, a failed BUILD still runs POST_BUILD, and any failed phase makes the build FAILED. A build still running at its timeout (timeoutInMinutes, 5 to 2160) reads TIMED_OUT from that instant, and StopBuild makes a running build STOPPED at once and leaves a finished build as it is. Only SUBMITTED, INSTALL, PRE_BUILD, BUILD, POST_BUILD and COMPLETED are reported: QUEUED, PROVISIONING, DOWNLOAD_SOURCE, UPLOAD_ARTIFACTS and FINALIZING never appear because nothing is queued, provisioned, downloaded or uploaded, and builds are never in FAULT. A build whose commands take no time (only true and false) has already ended when StartBuild answers, so the StartBuild response reports it complete with its final status, unlike AWS, where a started build is always still in progress. A recorded stop is final: if the engine clock steps back behind it, the build still reads STOPPED and a second StopBuild changes nothing. A build is never read earlier than its start, so a build that takes no time stays ended whatever the clock reads. The engine clock is otherwise assumed to move forward; after it steps back, a build that took time and ended on its own reads as of the earlier instant, may be stopped and counts against concurrentBuildLimit again. A build reports id, arn, buildNumber, times, status, phases, the timeout and the source, environment, logs configuration, serviceRole, encryptionKey, cache and queuedTimeoutInMinutes it started with; artifacts, initiator, resolvedSourceVersion, exportedEnvironmentVariables, log group, stream and links, networkInterface and reportArns are never reported, and queuedTimeoutInMinutes has no effect.",
		"concurrentBuildLimit counts the project's builds that are running at the engine clock; a StartBuild beyond it returns an error, as the user guide page Builds in AWS CodeBuild says; the code AccountLimitExceededException is StartBuild's only modeled limit exception and is unverified. There is no account-level concurrency quota and no build queue, so a project limit is never compared with an account limit. An idempotencyToken replays the build it started for the documented 5 minutes in its Region and answers InvalidInputException when the other parameters differ. Build history is retained for the documented 1 year, counted as 365 days from the end of the build; after that the build is unknown to every operation and its row is removed by the next StartBuild in the Region. Simulator limit, not an AWS quota: a Region stores at most 1000 builds, and StartBuild answers AccountLimitExceededException beyond that. DeleteProject keeps the builds, as documented: they stay readable, stoppable and deletable by ID. A new project with the same name numbers its builds from 1 again and ListBuildsForProject lists only its own builds, which is a simulator choice that could not be checked against AWS.",
		"BatchGetBuilds returns each requested build once and lists unknown IDs in buildsNotFound; a value that is not <project-name>:<build-uuid> (an ARN included) answers InvalidInputException in BatchGetBuilds, BatchDeleteBuilds and StopBuild, which is a simulator choice. BatchDeleteBuilds reports deleted builds by ARN and a running build in buildsNotDeleted with statusCode BUILD_IN_PROGRESS, as the user guide shows; when an ID names no build the whole call answers InvalidInputException and deletes nothing, a simulator choice because AWS documents no status code for that case. ListBuilds and ListBuildsForProject page by the documented 100. ListBuilds orders by build ID as documented, descending unless sortOrder says otherwise (the default order is not documented). ListBuildsForProject orders by build number, descending by default, and refuses sortOrder for a project with more than 100 builds, as documented. RetryBuild, batch builds, sandboxes, reports and every other build API return UnknownOperationException with HTTP 501.",
		"BatchGetProjects lists unknown names in projectsNotFound; BatchGetReportGroups fails with ResourceNotFoundException when any identifier is missing instead of listing it as not found. Tags are set at creation only; tags and badgeEnabled in updates and sortBy/sortOrder of ListProjects and ListReportGroups are refused. Report groups hold no reports, so deleteReports has no further effect.",
	},
}

var codeDeploy = &Service{
	Model: "codedeploy", Title: "AWS CodeDeploy", IAMPrefix: "codedeploy", Issues: []int{138},
	Resources: []*Resource{
		{Kind: "application", Shape: "ApplicationInfo", ID: "uuid", ARN: "arn:{partition}:codedeploy:{region}:{account}:application:{name}",
			NameMember: "applicationName", IDMember: "applicationId", Unique: true, Limit: codeDeployApplicationQuota, TagOnCreate: "TagResource",
			Generate: map[string]any{"createTime": "$now", "linkedToGitHub": false, "computePlatform": "Server"}},
		{Kind: "deploymentConfig", Shape: "DeploymentConfigInfo", ID: "uuid", ARN: "arn:{partition}:codedeploy:{region}:{account}:deploymentconfig:{name}",
			NameMember: "deploymentConfigName", IDMember: "deploymentConfigId", Unique: true, Limit: codeDeployConfigQuota,
			Generate: map[string]any{"createTime": "$now", "computePlatform": "Server"}},
	},
	Ops: []Op{
		{Name: "CreateApplication", Kind: Create, Resource: "application", Check: func(input map[string]any) error { return codeDeployTags(input["tags"]) }},
		{Name: "GetApplication", Kind: Read, Resource: "application", Lookup: "applicationName"},
		{Name: "ListApplications", Kind: List, Resource: "application", ListValue: "applicationName"},
		{Name: "DeleteApplication", Kind: Delete, Resource: "application", Lookup: "applicationName"},
		{Name: "CreateDeploymentConfig", Kind: Create, Resource: "deploymentConfig", Check: codeDeployCreateConfig},
		{Name: "GetDeploymentConfig", Kind: Read, Resource: "deploymentConfig", Lookup: "deploymentConfigName", Check: codeDeployPredefined("InvalidDeploymentConfigNameException")},
		{Name: "ListDeploymentConfigs", Kind: List, Resource: "deploymentConfig", ListValue: "deploymentConfigName"},
		{Name: "DeleteDeploymentConfig", Kind: Delete, Resource: "deploymentConfig", Lookup: "deploymentConfigName", Check: codeDeployPredefined("InvalidOperationException"), CheckInUse: codeDeployConfigInUse},
		{Name: "CreateDeploymentGroup", Kind: Native, Check: codeDeployCreateGroup, Handle: (*request).codeDeployCreateGroup},
		{Name: "GetDeploymentGroup", Kind: Native, Check: codeDeployGroupNames, Handle: (*request).codeDeployGetGroup},
		{Name: "ListDeploymentGroups", Kind: Native, Check: codeDeployGroupNames, Handle: (*request).codeDeployListGroups},
		{Name: "DeleteDeploymentGroup", Kind: Native, Check: codeDeployGroupNames, Handle: (*request).codeDeployDeleteGroup},
		{Name: "CreateDeployment", Kind: Native, Check: codeDeployCreateDeployment, Handle: (*request).codeDeployCreateDeployment},
		{Name: "GetDeployment", Kind: Native, Handle: (*request).codeDeployGetDeployment},
		{Name: "BatchGetDeployments", Kind: Native, Handle: (*request).codeDeployBatchGet},
		{Name: "ListDeployments", Kind: Native, Check: codeDeployGroupNames, Handle: (*request).codeDeployListDeployments},
		{Name: "StopDeployment", Kind: Native, Handle: (*request).codeDeployStop},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn", Check: func(input map[string]any) error { return codeDeployTags(input["Tags"]) }},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Applications, custom deployment configurations, deployment groups and deployments of the EC2/On-Premises (Server) compute platform are stored records. Nothing is deployed: the simulator matches no Amazon EC2 or on-premises instance to a deployment group, runs no CodeDeploy agent or lifecycle hook, reads no revision from Amazon S3 and assumes no service role. Lambda and ECS applications can be created, but CreateDeploymentGroup refuses them with InvalidInputException, so they have no deployment groups or deployments.",
		"CreateDeployment, GetDeployment, BatchGetDeployments, ListDeployments and StopDeployment are native. A deployment is Created for 2 seconds of the engine clock and InProgress until 10 seconds after its creation (the simulator's timing; AWS documents none), then Failed with errorInformation code NO_INSTANCES, the documented code for a deployment that finds no instances; the message is the simulator's. The status is evaluated when it is read, with no background task. Succeeded, Queued, Baking and Ready never occur, deploymentOverview is all zeros, creator is always user, and no deployment target or instance operation exists. StopDeployment takes effect at once and answers status Succeeded with no statusMessage; the deployment is Stopped with no errorInformation, and a deployment that is already Failed or Stopped answers DeploymentAlreadyCompletedException.",
		"Rollback state is deterministic and never creates a deployment. A deployment asks for a rollback when it fails and its automatic rollback configuration (the request's autoRollbackConfiguration, otherwise the deployment group's at creation) is enabled with DEPLOYMENT_FAILURE, or when it is stopped with autoRollbackEnabled true, or stopped without autoRollbackEnabled while the configuration is enabled with DEPLOYMENT_STOP_ON_REQUEST; autoRollbackEnabled false overrides the configuration (the simulator's reading of the member). Because no deployment ever succeeds, there is no last known good revision: rollbackInfo then holds only a rollbackMessage written by the simulator saying that the deployment cannot be rolled back, with no rollbackDeploymentId. DEPLOYMENT_STOP_ON_ALARM is stored and never fires.",
		"CreateDeployment needs deploymentGroupName (DeploymentGroupNameRequiredException) and a revision (RevisionRequiredException) of revisionType S3 with an s3Location and no other location; GitHub, String and AppSpecContent revisions fail with InvalidRevisionException. The bucket (1 to 63 characters) and key (1 to 1,024 characters) are required and version and eTag hold at most 1,024 characters (simulator bounds, counted in Unicode characters; the bucket is not checked against the Amazon S3 naming rules), and the object is never read or checked against the native S3 service. description is limited to 4,096 bytes (DescriptionTooLongException; a simulator bound). targetInstances (InvalidTargetInstancesException) and overrideAlarmConfiguration (InvalidAlarmConfigException) are refused, so the codedeploy:UpdateDeploymentGroup check that AWS makes for overrideAlarmConfiguration never applies. ignoreApplicationStopFailures, updateOutdatedInstancesOnly and fileExistsBehavior are stored and returned (false, false and the documented default DISALLOW when omitted) and have no effect. A deployment group runs one deployment at a time and a Region 1,300 (the documented quotas; DeploymentLimitExceededException, whose message is the simulator's). Deployment IDs are d- and nine uppercase base-36 digits of a counter, not random; another form fails with InvalidDeploymentIdException. Deployments are kept until their deployment group or application is deleted; there is no other retention bound, so creating deployments grows the database.",
		"CreateDeploymentGroup, GetDeploymentGroup, ListDeploymentGroups and DeleteDeploymentGroup are native; UpdateDeploymentGroup is not implemented, so a group cannot be changed or renamed. serviceRoleArn must have the form arn:aws:iam::<account>:role/<name> (InvalidRoleException) and is not looked up in the native IAM service. deploymentConfigName defaults to CodeDeployDefault.OneAtATime, as documented, and must be CodeDeployDefault.AllAtOnce, CodeDeployDefault.HalfAtATime, CodeDeployDefault.OneAtATime or a stored Server configuration of the Region (DeploymentConfigDoesNotExistException; InvalidDeploymentConfigNameException for a stored Lambda or ECS configuration and for any other CodeDeployDefault name, including the predefined Lambda and ECS ones, which the simulator does not know). ec2TagFilters, onPremisesInstanceTagFilters, ec2TagSet, onPremisesTagSet, autoRollbackConfiguration, outdatedInstancesStrategy, terminationHookEnabled false and a deploymentStyle of IN_PLACE and WITHOUT_TRAFFIC_CONTROL are stored and returned and never applied; a member that was not sent is not reported. Refused: autoScalingGroups (InvalidAutoScalingGroupException), triggerConfigurations (InvalidTriggerConfigException), alarmConfiguration (InvalidAlarmConfigException), blueGreenDeploymentConfiguration (InvalidBlueGreenDeploymentConfigurationException), loadBalancerInfo (InvalidLoadBalancerInfoException), ecsServices (InvalidECSServiceException), terminationHookEnabled true (InvalidInputException) and a BLUE_GREEN or WITH_TRAFFIC_CONTROL deploymentStyle (InvalidDeploymentStyleException). Tag filters and tag sets in one call, more than 3 tag groups (the limit stated by TagSetListLimitExceededException in the API reference) and an enabled autoRollbackConfiguration without events fail with the modeled exceptions; each filter list holds at most 10 filters (the quota page's \"Tags in a deployment group\"; applying it per list and its error codes InvalidEC2TagException, InvalidTagException and InvalidInputException are the simulator's choice), and the Key, Value and Type of a filter are not checked against each other. A deployment group name, and the name of an application that gets deployment groups, cannot contain a forward slash, an asterisk or a question mark (InvalidDeploymentGroupNameException, InvalidApplicationNameException; a simulator rule that keeps the ARN application/group unambiguous and keeps a name from acting as a wildcard in a policy match; the API reference states no character set for these names, and other characters are accepted as AWS's rule is unverified). Every deployment group and deployment operation that takes these names applies the rule before authorization; the application operations do not.",
		"GetDeploymentGroup reports lastAttemptedDeployment and never lastSuccessfulDeployment or targetRevision. DeleteDeploymentGroup removes the group's deployments, answers an empty hooksNotCleanedUp and succeeds for a missing group or application, because the operation models no not-found error (not verified against AWS). DeleteApplication removes the application's deployment groups and deployments, as the user guide documents. DeleteDeploymentConfig fails with DeploymentConfigInUseException while a deployment group of the Region names the configuration. ListDeploymentGroups and ListDeployments return up to 100 items per page (a simulator choice; the API has no limit member) with a nextToken bound to the operation, Region and filters (InvalidNextTokenException otherwise). ListDeployments returns newest first (a simulator choice), needs applicationName and deploymentGroupName together or neither, filters by includeOnlyStatuses at the engine clock and by createTimeRange with inclusive bounds in milliseconds (InvalidTimeRangeException when start is after end), and returns nothing for any externalId because no deployment is linked to an external resource. BatchGetDeployments takes 1 to 25 IDs (DeploymentIdRequiredException, BatchLimitExceededException) and omits IDs that do not exist.",
		"Authorization follows the service authorization reference: CreateDeploymentGroup on the deployment group ARN, iam:PassRole on serviceRoleArn (the iam:PassedToService condition is not evaluated) and codedeploy:TagResource when tags are sent; CreateApplication with tags also needs codedeploy:TagResource; CreateDeployment on the deployment group ARN, codedeploy:GetDeploymentConfig on the deployment configuration ARN and both codedeploy:GetApplicationRevision and codedeploy:RegisterApplicationRevision on the application ARN (AWS needs one or the other; the simulator keeps no revision registry and asks for both); GetDeployment and BatchGetDeployments on the deployment group ARN of each deployment, and on arn:aws:codedeploy:<region>:<account>:deploymentgroup:* for an ID that does not exist, so a caller limited to some groups gets AccessDeniedException for an unknown ID and BatchGetDeployments fails as a whole when one ID is refused; ListDeploymentGroups on the application ARN; ListDeployments on the deployment group ARN, or on * without a group; StopDeployment on * (the service authorization reference lists no resource type for it, while the user guide's permissions reference lists the deployment group ARN; the simulator follows the former). The reference also lists CreateCloudFormationDeployment for StopDeployment; the simulator has no CloudFormation deployments and does not check it. AccessDeniedException is HTTP 403, as the API reference's \"Common Error Types\" page states. A missing required member that the official input shape declares, and a value outside a modeled enum (for example an unknown status in includeOnlyStatuses, where AWS models InvalidDeploymentStatusException), fail with ValidationException or the operation's InvalidInputException before the handler runs, not with the more specific exception the operation models.",
		"The limits of 1,000 applications per Region, 1,000 deployment groups per application and 50 custom deployment configurations per Region are the documented default quotas. Predefined CodeDeployDefault configurations are not modeled as resources: they are neither listed nor readable, the prefix is refused by the configuration operations, and only the three Server names are accepted by reference. Custom Server configurations require minimumHealthyHosts and refuse traffic routing; applications cannot be renamed. Tags sent to CreateApplication, CreateDeploymentGroup and TagResource are limited to distinct keys of 1 to 128 characters and values of at most 256 characters (the documented sizes, counted in Unicode characters; InvalidTagsToAddException), 50 per resource (a simulator limit). Tag keys that begin with aws: are stored by CreateDeploymentGroup, CreateApplication and TagResource; whether CodeDeploy refuses them, and with which error, is unverified.",
		"UpdateApplication, UpdateDeploymentGroup, BatchGetApplications, BatchGetDeploymentGroups, ContinueDeployment, application revision, deployment target and instance, on-premises instance, lifecycle hook status, GitHub token and DeleteResourcesByExternalId operations return UnknownOperationException with HTTP 501.",
	},
}

// codeDeployPredefined refuses the reserved CodeDeployDefault prefix with
// the operation's modeled exception.
func codeDeployPredefined(code string) func(map[string]any) error {
	return func(input map[string]any) error {
		if name, _ := input["deploymentConfigName"].(string); strings.HasPrefix(name, "CodeDeployDefault.") {
			return Failure(code, "CodeDeployDefault configurations are predefined by AWS and are not modeled by the simulator.")
		}
		return nil
	}
}

// codeDeployCreateConfig applies the documented compute-platform rules of
// deployment configurations.
func codeDeployCreateConfig(input map[string]any) error {
	if err := codeDeployPredefined("InvalidDeploymentConfigNameException")(input); err != nil {
		return err
	}
	if platform, _ := input["computePlatform"].(string); platform == "" || platform == "Server" {
		if _, ok := input["minimumHealthyHosts"]; !ok {
			return Failure("InvalidMinimumHealthyHostValueException", "Server deployment configurations require minimumHealthyHosts.")
		}
		if _, ok := input["trafficRoutingConfig"]; ok {
			return Failure("InvalidTrafficRoutingConfigurationException", "Traffic routing applies only to Lambda and ECS deployment configurations.")
		}
	}
	return nil
}

var codeCommit = &Service{
	Model: "codecommit", Title: "AWS CodeCommit", IAMPrefix: "codecommit", Issues: []int{286},
	Resources: []*Resource{
		{Kind: "repository", Shape: "RepositoryMetadata", Summary: "RepositoryNameIdPair", ID: "uuid", ARN: "arn:{partition}:codecommit:{region}:{account}:{name}",
			ARNMember: "Arn", NameMember: "repositoryName", IDMember: "repositoryId", Unique: true, Limit: 100,
			Generate: map[string]any{"accountId": "$account", "creationDate": "$now", "lastModifiedDate": "$now",
				"cloneUrlHttp": "$fmt:https://git-codecommit.{region}.amazonaws.com/v1/repos/{name}",
				"cloneUrlSsh":  "$fmt:ssh://git-codecommit.{region}.amazonaws.com/v1/repos/{name}"}},
	},
	Ops: []Op{
		{Name: "PutFile", Kind: Put, Resource: "repository", Lookup: "repositoryName", Handle: (*request).codeCommitContent},
		{Name: "GetFile", Kind: Read, Resource: "repository", Lookup: "repositoryName", Handle: (*request).codeCommitContent},
		{Name: "GetCommit", Kind: Read, Resource: "repository", Lookup: "repositoryName", Handle: (*request).codeCommitContent},
		{Name: "GetBranch", Kind: Read, Resource: "repository", Lookup: "repositoryName", Handle: (*request).codeCommitContent},
		{Name: "ListBranches", Kind: List, Resource: "repository", Lookup: "repositoryName", Handle: (*request).codeCommitContent},
		{Name: "CreateBranch", Kind: Create, Resource: "repository", Lookup: "repositoryName", Handle: (*request).codeCommitContent},
		{Name: "CreateRepository", Kind: Create, Resource: "repository", Check: codeCommitName},
		{Name: "GetRepository", Kind: Read, Resource: "repository", Lookup: "repositoryName"},
		{Name: "ListRepositories", Kind: List, Resource: "repository"},
		{Name: "UpdateRepositoryDescription", Kind: Update, Resource: "repository", Lookup: "repositoryName",
			Fields: []string{"repositoryDescription"}, Touch: []string{"lastModifiedDate"}},
		{Name: "DeleteRepository", Kind: Delete, Resource: "repository", Lookup: "repositoryName"},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"PutFile stores binary files as Git blobs, trees and single-parent commits. The first commit creates the default branch. CreateBranch can fork another branch from a stored commit. GetFile accepts the default branch, a branch name, refs/heads/name or a full commit ID. GetCommit reads an immutable revision. The local subset accepts regular and executable files up to 64 KiB, paths up to 256 bytes and eight components, 32 branches and 512 objects per repository, and 32 MiB of objects per team. ListBranches returns up to ten branch names per page. Clone and push transports, tags as Git references, pull requests, comments, merges, triggers and notification delivery are outside this subset. Content operations refuse repositories configured with a customer KMS key.",
		"Repositories cannot be renamed. Deleting a missing repository fails instead of returning an empty result, and sortBy/order are refused.",
	},
}

// codeCommitName applies the documented rule that names cannot end in .git.
func codeCommitName(input map[string]any) error {
	if name, _ := input["repositoryName"].(string); strings.HasSuffix(name, ".git") {
		return Failure("InvalidRepositoryNameException", "Repository names cannot end in .git.")
	}
	return nil
}
