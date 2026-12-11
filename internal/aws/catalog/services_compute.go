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
			ARNMember: "ServiceArn", NameMember: "ServiceName"},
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
		{Name: "UpdateService", Kind: Native, Handle: appRunnerService, Check: appRunnerCheckUpdate},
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
		"Services are control-plane records only. CreateService, DescribeService, ListServices, UpdateService, PauseService, ResumeService, DeleteService, StartDeployment and ListOperations are native: no source is fetched, no image is pulled, nothing is built or run, and ServiceUrl is a generated name that resolves nowhere. Only ImageRepository sources are accepted; CodeRepository is refused with InvalidRequestException because it would need a Git fetch and a build. Image identifiers are validated by the official pattern and are never resolved, and role, KMS key and secret ARNs are stored without being checked or used.",
		"Each service operation (CREATE_SERVICE, UPDATE_SERVICE, PAUSE_SERVICE, RESUME_SERVICE, DELETE_SERVICE, START_DEPLOYMENT) is IN_PROGRESS for a fixed 3 seconds of the engine clock (the simulator's choice; the official API documents no duration) and SUCCEEDED afterwards; FAILED and rollback statuses never occur. The service status is derived on read from the newest operation: OPERATION_IN_PROGRESS, then RUNNING, PAUSED or DELETED. CREATE_FAILED and DELETE_FAILED never occur. Pause and delete follow the documented rules (PAUSED refuses UpdateService and StartDeployment but accepts DeleteService and tags); a call from a status that does not allow it answers InvalidStateException (InvalidRequestException for StartDeployment, which models no state exception). Delete from OPERATION_IN_PROGRESS, Update with no member, and wholesale replacement of each supplied configuration member by UpdateService are the simulator's rules, not verified against AWS.",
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
			Generate: map[string]any{"lifecyclePolicyArn": "$arn", "dateCreated": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateDistributionConfiguration", Kind: Create, Resource: "distributionConfiguration", Check: imageBuilderName},
		{Name: "GetDistributionConfiguration", Kind: Read, Resource: "distributionConfiguration", Lookup: "distributionConfigurationArn"},
		{Name: "ListDistributionConfigurations", Kind: List, Resource: "distributionConfiguration", ListRequiresWildcard: true},
		{Name: "UpdateDistributionConfiguration", Kind: Update, Resource: "distributionConfiguration", Lookup: "distributionConfigurationArn",
			Fields: []string{"description", "distributions"}, Accept: []string{"clientToken"}, Touch: []string{"dateUpdated"}},
		{Name: "DeleteDistributionConfiguration", Kind: Delete, Resource: "distributionConfiguration", Lookup: "distributionConfigurationArn"},
		{Name: "CreateLifecyclePolicy", Kind: Create, Resource: "lifecyclePolicy", Check: imageBuilderName},
		{Name: "GetLifecyclePolicy", Kind: Read, Resource: "lifecyclePolicy", Lookup: "lifecyclePolicyArn"},
		{Name: "ListLifecyclePolicies", Kind: List, Resource: "lifecyclePolicy", ListRequiresWildcard: true},
		{Name: "UpdateLifecyclePolicy", Kind: Update, Resource: "lifecyclePolicy", Lookup: "lifecyclePolicyArn",
			Fields: []string{"description", "status", "executionRole", "resourceType", "policyDetails", "resourceSelection"},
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
		{Name: "DeleteInfrastructureConfiguration", Kind: Delete, Resource: "infrastructureConfiguration", Lookup: "infrastructureConfigurationArn"},
		{Name: "CreateImagePipeline", Kind: Create, Resource: "imagePipeline", Handle: ibCreatePipeline, Check: ibCheckPipeline},
		{Name: "GetImagePipeline", Kind: Read, Resource: "imagePipeline", Lookup: "imagePipelineArn"},
		{Name: "ListImagePipelines", Kind: List, Resource: "imagePipeline", Check: ibCheckList, ListRequiresWildcard: true},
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
		"Component documents are checked against the AWSTOE schema of the user guide (schemaVersion, phases with at least one of build, validate or test, unique step names, inputs, timeoutSeconds, onFailure, maxAttempts); action modules and {{ }} references are not checked, parameters and other top-level fields are refused, and TEST means a document with no build or validate phase (unverified). Only data is accepted: uri, kmsKeyId and dryRun are refused. Version nodes must be plain integers up to 2^30-1, wildcard (x) versions are refused, and the build number is always 1 because a name and version can be created once. A recipe lists up to 20 distinct components of one platform (none is also accepted, following the API reference); component parameters, parent images, block device mappings and instance configuration are stored but not resolved or applied. Pipelines take an image recipe and an infrastructure configuration; schedules, workflows, scanning, execution roles and logging configuration are refused, a DISABLED pipeline refuses StartImagePipelineExecution (unverified), and images keep copies of the recipe and configurations they were built from.",
		"Update client tokens are accepted but not recorded. List filters, owners other than Self, byName and container recipes are refused, latestVersionReferences are not returned, and lists show new resources at once. A missing resource answers InvalidRequestException where the official operation models no ResourceNotFoundException. UpdateImagePipeline, UpdateInfrastructureConfiguration, workflows, container recipes, imports, policies, scans, lifecycle executions and the other build APIs return UnknownOperationException with HTTP 501. IAM tag condition keys and imagebuilder:Ec2MetadataHttpTokens and imagebuilder:StatusTopicArn are not evaluated, the pipeline limit of 100 exceeds the AWS default quota of 75, and instance profiles, subnets, security groups, KMS keys and parent images are not checked against other services.",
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
		{Name: "DescribeClusters", Kind: List, Resource: "cluster", Names: "clusters", Accept: []string{"include"}, Check: ecsDescribeClusters,
			Failures: "failures", FailureItem: map[string]any{"arn": "$name", "reason": "MISSING"}},
		{Name: "ListClusters", Kind: List, Resource: "cluster", ListValue: "clusterArn"},
		{Name: "UpdateCluster", Kind: Update, Resource: "cluster", Lookup: "cluster", Fields: []string{"settings", "configuration"}, Check: ecsCapacityProviders},
		{Name: "UpdateClusterSettings", Kind: Update, Resource: "cluster", Lookup: "cluster", Fields: []string{"settings"}},
		{Name: "PutClusterCapacityProviders", Kind: Update, Resource: "cluster", Lookup: "cluster",
			Fields: []string{"capacityProviders", "defaultCapacityProviderStrategy"}, Check: ecsCapacityProviders},
		{Name: "DeleteCluster", Kind: Delete, Resource: "cluster", Lookup: "cluster", Set: map[string]any{"status": "INACTIVE"}},
		{Name: "RegisterTaskDefinition", Kind: Create, Resource: "taskDefinition", Check: ecsTaskDefinition},
		{Name: "DescribeTaskDefinition", Kind: Read, Resource: "taskDefinition", Lookup: "taskDefinition", Accept: []string{"include"}},
		{Name: "ListTaskDefinitions", Kind: List, Resource: "taskDefinition", ListValue: "taskDefinitionArn", Accept: []string{"sort"}, Filters: map[string]string{"status": "status", "familyPrefix": "family"}},
		{Name: "DeregisterTaskDefinition", Kind: Update, Resource: "taskDefinition", Lookup: "taskDefinition",
			Set: map[string]any{"status": "INACTIVE", "deregisteredAt": "$now"}},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Clusters and task definitions are configuration metadata: no container instance, task, service, task set or Fargate capacity is started, so cluster counts stay 0. RunTask, StartTask, CreateService and other workload APIs return UnknownOperationException with HTTP 501.",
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
	Model: "eks", Title: "Amazon Elastic Kubernetes Service", IAMPrefix: "eks", Issues: []int{113},
	Resources: []*Resource{
		{Kind: "cluster", Shape: "Cluster", ID: "name", ARN: "arn:{partition}:eks:{region}:{account}:cluster/{name}",
			ARNMember: "arn", NameMember: "name", Unique: true, Limit: 100,
			Generate: map[string]any{"createdAt": "$now", "status": "CREATING"}},
	},
	Ops: []Op{
		{Name: "CreateCluster", Kind: Create, Resource: "cluster", Check: eksCluster},
		{Name: "DescribeCluster", Kind: Read, Resource: "cluster", Lookup: "name"},
		{Name: "ListClusters", Kind: List, Resource: "cluster", ListValue: "name"},
		{Name: "DeleteCluster", Kind: Delete, Resource: "cluster", Lookup: "name", Set: map[string]any{"status": "DELETING"}},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Clusters are configuration metadata that stay CREATING: no Kubernetes control plane, endpoint, certificate, OIDC issuer or network interface is provisioned, and no Kubernetes API is served. Kubernetes versions are stored as given in major.minor form without checking the supported list.",
		"Outposts local clusters and deletion protection are refused. Cluster updates, node groups, Fargate profiles, add-ons, access entries, pod identity associations and connected clusters return UnknownOperationException with HTTP 501; ListClusters include is refused.",
	},
}

var kubernetesVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+$`)

// eksCluster refuses options whose effect the simulator cannot uphold.
func eksCluster(input map[string]any) error {
	if _, ok := input["outpostConfig"]; ok {
		return Failure("InvalidParameterException", "Amazon EKS local clusters on AWS Outposts are not simulated.")
	}
	if protected, _ := input["deletionProtection"].(bool); protected {
		return Failure("InvalidParameterException", "Deletion protection is not enforced by the simulator.")
	}
	if version, ok := input["version"].(string); ok && !kubernetesVersion.MatchString(version) {
		return Failure("InvalidParameterException", "The Kubernetes version must be in major.minor form.")
	}
	return nil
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
		{Name: "CreateProject", Kind: Create, Resource: "project"},
		{Name: "BatchGetProjects", Kind: List, Resource: "project", Names: "names"},
		{Name: "ListProjects", Kind: List, Resource: "project", ListValue: "name"},
		{Name: "UpdateProject", Kind: Update, Resource: "project", Lookup: "name", Touch: []string{"lastModified"},
			Fields: []string{"description", "source", "secondarySources", "sourceVersion", "secondarySourceVersions", "artifacts", "secondaryArtifacts",
				"cache", "environment", "serviceRole", "timeoutInMinutes", "queuedTimeoutInMinutes", "encryptionKey", "vpcConfig", "logsConfig",
				"fileSystemLocations", "buildBatchConfig", "concurrentBuildLimit", "autoRetryLimit"}},
		{Name: "DeleteProject", Kind: Delete, Resource: "project", Lookup: "name"},
		{Name: "CreateReportGroup", Kind: Create, Resource: "reportGroup"},
		{Name: "BatchGetReportGroups", Kind: List, Resource: "reportGroup", Names: "reportGroupArns"},
		{Name: "ListReportGroups", Kind: List, Resource: "reportGroup", ListValue: "arn"},
		{Name: "UpdateReportGroup", Kind: Update, Resource: "reportGroup", Lookup: "arn", Fields: []string{"exportConfig"}, Touch: []string{"lastModified"}},
		{Name: "DeleteReportGroup", Kind: Delete, Resource: "reportGroup", Lookup: "arn", Accept: []string{"deleteReports"}},
	},
	Bounds: []string{
		"Projects and report groups are configuration metadata: no build, batch, sandbox, report, webhook, fleet or source credential exists, and sources, roles and keys are stored without contacting them. StartBuild and other build APIs return UnknownOperationException with HTTP 501.",
		"BatchGetProjects and BatchGetReportGroups fail with ResourceNotFoundException when any identifier is missing instead of listing it as not found. Tags are set at creation only; tags and badgeEnabled in updates and sortBy/sortOrder are refused. Report groups hold no reports, so deleteReports has no further effect.",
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
		{Name: "CreateApplication", Kind: Create, Resource: "application"},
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
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn"},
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
		"The limits of 1,000 applications per Region, 1,000 deployment groups per application and 50 custom deployment configurations per Region are the documented default quotas. Predefined CodeDeployDefault configurations are not modeled as resources: they are neither listed nor readable, the prefix is refused by the configuration operations, and only the three Server names are accepted by reference. Custom Server configurations require minimumHealthyHosts and refuse traffic routing; applications cannot be renamed. Tags on deployment groups are limited to distinct keys of 1 to 128 characters and values of at most 256 characters (the documented sizes, counted in Unicode characters) at creation, 50 per resource (a simulator limit). Tag keys that begin with aws: are stored by CreateDeploymentGroup, CreateApplication and TagResource; whether CodeDeploy refuses them, and with which error, is unverified.",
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

var codePipeline = &Service{
	Model: "codepipeline", Title: "AWS CodePipeline", IAMPrefix: "codepipeline", Issues: []int{139},
	Resources: []*Resource{
		{Kind: "pipeline", Shape: "PipelineDeclaration", Summary: "PipelineSummary", ID: "name", ARN: "arn:{partition}:codepipeline:{region}:{account}:{name}",
			NameMember: "name", Unique: true, Limit: 100,
			Generate: map[string]any{"executionMode": "SUPERSEDED", "created": "$now", "updated": "$now"}},
	},
	Ops: []Op{
		{Name: "CreatePipeline", Kind: Create, Resource: "pipeline", From: "pipeline", Set: map[string]any{"version": 1}, Check: codePipelineDeclaration},
		{Name: "GetPipeline", Kind: Read, Resource: "pipeline", Lookup: "name", Accept: []string{"version"}, Check: codePipelineVersion},
		{Name: "ListPipelines", Kind: List, Resource: "pipeline"},
		{Name: "DeletePipeline", Kind: Delete, Resource: "pipeline", Lookup: "name"},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Pipelines are stored declarations at version 1 after the documented structural checks: at least two stages, source actions only and always in the first stage, unique stage and action names, and exactly one artifact store setting. Action providers, roles and artifact buckets are stored without contacting them; GetPipeline returns no metadata.",
		"Only AWS-owned actions are accepted. Pipeline executions, approvals, stage transitions, jobs, webhooks, custom action types and UpdatePipeline return UnknownOperationException with HTTP 501.",
	},
}

// codePipelineDeclaration applies the documented pipeline structure rules
// and refuses action owners that need external job workers or OAuth.
func codePipelineDeclaration(input map[string]any) error {
	pipeline, _ := input["pipeline"].(map[string]any)
	_, single := pipeline["artifactStore"]
	_, regional := pipeline["artifactStores"]
	if single == regional {
		return Failure("InvalidStructureException", "Specify exactly one of artifactStore or artifactStores.")
	}
	stages, _ := pipeline["stages"].([]any)
	if len(stages) < 2 {
		return Failure("InvalidStructureException", "A pipeline must contain at least two stages.")
	}
	stageNames := map[string]bool{}
	for i, item := range stages {
		stage, _ := item.(map[string]any)
		name, _ := stage["name"].(string)
		actions, _ := stage["actions"].([]any)
		if stageNames[name] || len(actions) == 0 {
			return Failure("InvalidStageDeclarationException", "Stage names must be unique and each stage needs at least one action.")
		}
		stageNames[name] = true
		actionNames := map[string]bool{}
		for _, entry := range actions {
			action, _ := entry.(map[string]any)
			actionName, _ := action["name"].(string)
			typeID, _ := action["actionTypeId"].(map[string]any)
			if typeID["owner"] != "AWS" {
				return Failure("InvalidActionDeclarationException", "Only AWS-owned actions are supported; third-party and custom actions need external OAuth or job workers.")
			}
			if (typeID["category"] == "Source") != (i == 0) {
				return Failure("InvalidStructureException", "Only the first stage contains source actions, and it contains only source actions.")
			}
			if actionNames[actionName] {
				return Failure("InvalidActionDeclarationException", "Action names must be unique within a stage.")
			}
			actionNames[actionName] = true
		}
	}
	return nil
}

// codePipelineVersion refuses versions other than the single stored one.
func codePipelineVersion(input map[string]any) error {
	if version, ok := input["version"].(int64); ok && version != 1 {
		return Failure("PipelineVersionNotFoundException", "The simulator stores only version 1 of each pipeline.")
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
