package catalog

import (
	"encoding/json"
	"net"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Reviewed bounded specifications for management and governance services.
// Each binds only official operations whose effect is configuration metadata
// owned by the caller; deployments, log or event delivery, rule evaluation,
// snapshot creation and scaling are never performed.

var appConfig = &Service{
	Model: "appconfig", Title: "AWS AppConfig", IAMPrefix: "appconfig", Issues: []int{187},
	Resources: []*Resource{
		{Kind: "application", Shape: "Application", ID: "alnum:7", ARN: "arn:{partition}:appconfig:{region}:{account}:application/{id}",
			NameMember: "Name", IDMember: "Id", Limit: 100},
		{Kind: "environment", Shape: "Environment", Parent: "application", ParentMember: "ApplicationId", ID: "alnum:7",
			ARN:        "arn:{partition}:appconfig:{region}:{account}:application/{parent}/environment/{id}",
			NameMember: "Name", IDMember: "Id", Limit: 20,
			Generate: map[string]any{"ApplicationId": "$parentId", "State": "READY_FOR_DEPLOYMENT"}},
		{Kind: "configurationProfile", Shape: "ConfigurationProfile", Summary: "ConfigurationProfileSummary", Parent: "application", ParentMember: "ApplicationId", ID: "alnum:7",
			ARN:        "arn:{partition}:appconfig:{region}:{account}:application/{parent}/configurationprofile/{id}",
			NameMember: "Name", IDMember: "Id", Limit: 100,
			Generate: map[string]any{"ApplicationId": "$parentId"}},
		{Kind: "deploymentStrategy", Shape: "DeploymentStrategy", ID: "alnum:7", ARN: "arn:{partition}:appconfig:{region}:{account}:deploymentstrategy/{id}",
			NameMember: "Name", IDMember: "Id", Limit: 20},
	},
	Ops: []Op{
		{Name: "CreateApplication", Kind: Create, Resource: "application"},
		{Name: "GetApplication", Kind: Read, Resource: "application", Lookup: "ApplicationId"},
		{Name: "ListApplications", Kind: List, Resource: "application"},
		{Name: "UpdateApplication", Kind: Update, Resource: "application", Lookup: "ApplicationId", Fields: []string{"Name", "Description"}},
		{Name: "DeleteApplication", Kind: Delete, Resource: "application", Lookup: "ApplicationId"},
		{Name: "CreateEnvironment", Kind: Create, Resource: "environment", Parent: "ApplicationId"},
		{Name: "GetEnvironment", Kind: Read, Resource: "environment", Parent: "ApplicationId", Lookup: "EnvironmentId"},
		{Name: "ListEnvironments", Kind: List, Resource: "environment", Parent: "ApplicationId"},
		{Name: "UpdateEnvironment", Kind: Update, Resource: "environment", Parent: "ApplicationId", Lookup: "EnvironmentId", Fields: []string{"Name", "Description", "Monitors"}},
		{Name: "DeleteEnvironment", Kind: Delete, Resource: "environment", Parent: "ApplicationId", Lookup: "EnvironmentId", Accept: []string{"DeletionProtectionCheck"}},
		{Name: "CreateConfigurationProfile", Kind: Create, Resource: "configurationProfile", Parent: "ApplicationId", Check: appConfigProfile},
		{Name: "GetConfigurationProfile", Kind: Read, Resource: "configurationProfile", Parent: "ApplicationId", Lookup: "ConfigurationProfileId"},
		{Name: "ListConfigurationProfiles", Kind: List, Resource: "configurationProfile", Parent: "ApplicationId", Filters: map[string]string{"Type": "Type"}},
		{Name: "UpdateConfigurationProfile", Kind: Update, Resource: "configurationProfile", Parent: "ApplicationId", Lookup: "ConfigurationProfileId",
			Fields: []string{"Name", "Description", "RetrievalRoleArn", "Validators", "KmsKeyIdentifier"}},
		{Name: "DeleteConfigurationProfile", Kind: Delete, Resource: "configurationProfile", Parent: "ApplicationId", Lookup: "ConfigurationProfileId", Accept: []string{"DeletionProtectionCheck"}},
		{Name: "CreateDeploymentStrategy", Kind: Create, Resource: "deploymentStrategy", Check: appConfigStrategy},
		{Name: "GetDeploymentStrategy", Kind: Read, Resource: "deploymentStrategy", Lookup: "DeploymentStrategyId"},
		{Name: "ListDeploymentStrategies", Kind: List, Resource: "deploymentStrategy"},
		{Name: "UpdateDeploymentStrategy", Kind: Update, Resource: "deploymentStrategy", Lookup: "DeploymentStrategyId",
			Fields: []string{"Description", "DeploymentDurationInMinutes", "FinalBakeTimeInMinutes", "GrowthFactor", "GrowthType"}},
		{Name: "DeleteDeploymentStrategy", Kind: Delete, Resource: "deploymentStrategy", Lookup: "DeploymentStrategyId"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Applications, environments, configuration profiles and deployment strategies are stored metadata: no configuration is read from its LocationUri, validated, deployed, polled or rolled back, and CloudWatch alarm monitors are never evaluated.",
		"Environments stay READY_FOR_DEPLOYMENT; StartDeployment, hosted configuration versions, extensions and account settings return UnknownOperationException with HTTP 501.",
		"Predefined AppConfig.* deployment strategies are not listed, ReplicateTo SSM_DOCUMENT is refused, and deleting an application that still has environments or configuration profiles is refused.",
		"DeletionProtectionCheck is accepted because no configuration retrieval is ever recorded, so deletion protection never blocks a deletion.",
	},
}

// appConfigLocations are the documented LocationUri forms other than hosted.
var appConfigLocations = regexp.MustCompile(`^(ssm-parameter|ssm-document|codepipeline|secretsmanager|s3)://.+$|^arn:aws[a-z-]*:ssm:[a-z0-9-]+:[0-9]{12}:(parameter|document)/.+$`)

// appConfigProfile applies the documented profile rules: the two profile
// types, feature flags only in the hosted store, and a retrieval role for
// every source except the hosted store and CodePipeline.
func appConfigProfile(input map[string]any) error {
	location, _ := input["LocationUri"].(string)
	if location != "hosted" && !appConfigLocations.MatchString(location) {
		return Failure("BadRequestException", "LocationUri must be hosted or a documented ssm-parameter, ssm-document, codepipeline, secretsmanager or s3 location.")
	}
	if kind, ok := input["Type"].(string); ok {
		if kind != "AWS.Freeform" && kind != "AWS.AppConfig.FeatureFlags" {
			return Failure("BadRequestException", "Type must be AWS.Freeform or AWS.AppConfig.FeatureFlags.")
		}
		if kind == "AWS.AppConfig.FeatureFlags" && location != "hosted" {
			return Failure("BadRequestException", "Feature flag profiles must use the hosted configuration store.")
		}
	}
	if _, role := input["RetrievalRoleArn"]; !role && location != "hosted" && !strings.HasPrefix(location, "codepipeline://") {
		return Failure("BadRequestException", "RetrievalRoleArn is required for configurations outside the hosted store and CodePipeline.")
	}
	return nil
}

// appConfigStrategy refuses replication into an SSM document, which would
// create a resource in another service.
func appConfigStrategy(input map[string]any) error {
	if input["ReplicateTo"] == "SSM_DOCUMENT" {
		return Failure("BadRequestException", "Saving a deployment strategy to an SSM document is not supported by the simulator.")
	}
	return nil
}

var cloudTrail = &Service{
	Model: "cloudtrail", Title: "AWS CloudTrail", IAMPrefix: "cloudtrail", Issues: []int{188},
	Resources: []*Resource{
		{Kind: "trail", Shape: "Trail", Summary: "TrailInfo", ID: "name", ARN: "arn:{partition}:cloudtrail:{region}:{account}:trail/{name}",
			ARNMember: "TrailARN", NameMember: "Name", Unique: true, Limit: 5,
			Aliases: map[string]string{"EnableLogFileValidation": "LogFileValidationEnabled"},
			Generate: map[string]any{"HomeRegion": "$region", "IsMultiRegionTrail": false, "LogFileValidationEnabled": false,
				"IsOrganizationTrail": false, "HasCustomEventSelectors": false, "HasInsightSelectors": false}},
	},
	Ops: []Op{
		{Name: "CreateTrail", Kind: Create, Resource: "trail", Check: trailCreate},
		{Name: "GetTrail", Kind: Read, Resource: "trail", Lookup: "Name"},
		{Name: "DescribeTrails", Kind: List, Resource: "trail", Accept: []string{"includeShadowTrails"}},
		{Name: "ListTrails", Kind: List, Resource: "trail"},
		{Name: "UpdateTrail", Kind: Update, Resource: "trail", Lookup: "Name", Check: noOrganizationTrail,
			Fields: []string{"S3BucketName", "S3KeyPrefix", "SnsTopicName", "IncludeGlobalServiceEvents", "IsMultiRegionTrail", "EnableLogFileValidation",
				"CloudWatchLogsLogGroupArn", "CloudWatchLogsRoleArn", "KmsKeyId", "IsOrganizationTrail"}},
		{Name: "DeleteTrail", Kind: Delete, Resource: "trail", Lookup: "Name"},
	},
	Bounds: []string{
		"Trails are stored configuration: logging never starts, no event is recorded or delivered to Amazon S3, Amazon SNS or CloudWatch Logs, and the named bucket, topic, log group, role and KMS key are not checked.",
		"Trails are kept in their home Region only: multi-Region trails create no shadow trails (so includeShadowTrails has no effect) and ListTrails lists the requested Region; organization trails are refused because the simulator account is not in an organization.",
		"DescribeTrails returns every trail of the Region and refuses trailNameList; StartLogging, event selectors, insights, CloudTrail Lake, channels, dashboards and LookupEvents return UnknownOperationException with HTTP 501.",
		"Tags supplied at creation are stored, but AddTags, RemoveTags and ListTags are not implemented.",
	},
}

var (
	trailNameCharacters  = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9])?$`)
	trailAdjacentSymbols = regexp.MustCompile(`[._-]{2}`)
)

// trailCreate applies the documented trail-name rules and refuses
// organization trails.
func trailCreate(input map[string]any) error {
	name, _ := input["Name"].(string)
	if len(name) < 3 || len(name) > 128 || !trailNameCharacters.MatchString(name) || trailAdjacentSymbols.MatchString(name) || net.ParseIP(name) != nil {
		return Failure("InvalidTrailNameException", "Trail names have 3-128 ASCII letters, digits, periods, underscores or dashes, start and end with a letter or digit, have no adjacent symbols and are not IP addresses.")
	}
	return noOrganizationTrail(input)
}

// noOrganizationTrail refuses organization trails: the simulator account is
// never a member of an AWS Organizations organization.
func noOrganizationTrail(input map[string]any) error {
	if enabled, _ := input["IsOrganizationTrail"].(bool); enabled {
		return Failure("OrganizationsNotInUseException", "The simulator account is not a member of an organization, so organization trails are not available.")
	}
	return nil
}

var awsConfig = &Service{
	Model: "config", Title: "AWS Config", IAMPrefix: "config", Issues: []int{194},
	Resources: []*Resource{
		{Kind: "storedQuery", Shape: "StoredQuery", Summary: "StoredQueryMetadata", ID: "alnum:16:query-",
			ARN:       "arn:{partition}:config:{region}:{account}:stored-query/{name}/{id}",
			ARNMember: "QueryArn", NameMember: "QueryName", IDMember: "QueryId", Unique: true, Limit: 300},
		{Kind: "retentionConfiguration", Shape: "RetentionConfiguration", Singleton: true, ID: "name",
			ARN: "arn:{partition}:config:{region}:{account}:retention-configuration/default", NameMember: "Name",
			Generate: map[string]any{"Name": "default"}},
	},
	Ops: []Op{
		{Name: "PutStoredQuery", Kind: Create, Resource: "storedQuery", From: "StoredQuery", Check: storedQueryExpression},
		{Name: "GetStoredQuery", Kind: Read, Resource: "storedQuery", Lookup: "QueryName"},
		{Name: "ListStoredQueries", Kind: List, Resource: "storedQuery"},
		{Name: "DeleteStoredQuery", Kind: Delete, Resource: "storedQuery", Lookup: "QueryName"},
		{Name: "PutRetentionConfiguration", Kind: Put, Resource: "retentionConfiguration"},
		{Name: "DescribeRetentionConfigurations", Kind: List, Resource: "retentionConfiguration", Names: "RetentionConfigurationNames"},
		{Name: "DeleteRetentionConfiguration", Kind: Delete, Resource: "retentionConfiguration", Lookup: "RetentionConfigurationName", Check: retentionName},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Stored queries and the default retention configuration are stored metadata: no configuration item is recorded, retained, aggregated or queried, and query expressions are neither parsed nor run.",
		"PutStoredQuery only creates a query; a second PutStoredQuery with an existing QueryName is refused with ValidationException instead of updating it, so delete the query before replacing it.",
		"Configuration recorders, delivery channels, config rules, conformance packs, remediation, aggregators and evaluations return UnknownOperationException with HTTP 501.",
	},
}

// storedQueryExpression requires the expression that every new stored
// query must have; PutStoredQuery here never updates an existing query.
func storedQueryExpression(input map[string]any) error {
	query, _ := input["StoredQuery"].(map[string]any)
	if _, ok := query["Expression"]; !ok {
		return Failure("ValidationException", "A new stored query needs QueryName and Expression.")
	}
	return nil
}

// retentionName reports any name other than default as missing: AWS Config
// names its only retention configuration default.
func retentionName(input map[string]any) error {
	if input["RetentionConfigurationName"] != "default" {
		return Failure("NoSuchRetentionConfigurationException", "The only retention configuration is named default.")
	}
	return nil
}

var dataLifecycleManager = &Service{
	Model: "dlm", Title: "Amazon Data Lifecycle Manager", IAMPrefix: "dlm", Issues: []int{196},
	Resources: []*Resource{
		{Kind: "lifecyclePolicy", Shape: "LifecyclePolicy", Summary: "LifecyclePolicySummary", ID: "hex:17:policy-",
			ARN: "arn:{partition}:dlm:{region}:{account}:policy/{id}", ARNMember: "PolicyArn", IDMember: "PolicyId", Limit: 100,
			Generate: map[string]any{"DateCreated": "$now", "DateModified": "$now", "DefaultPolicy": false}},
	},
	Ops: []Op{
		{Name: "CreateLifecyclePolicy", Kind: Create, Resource: "lifecyclePolicy", Check: customLifecyclePolicy},
		{Name: "GetLifecyclePolicy", Kind: Read, Resource: "lifecyclePolicy", Lookup: "PolicyId"},
		{Name: "GetLifecyclePolicies", Kind: List, Resource: "lifecyclePolicy", Names: "PolicyIds", Filters: map[string]string{"State": "State"}},
		{Name: "UpdateLifecyclePolicy", Kind: Update, Resource: "lifecyclePolicy", Lookup: "PolicyId", Touch: []string{"DateModified"},
			Fields: []string{"ExecutionRoleArn", "State", "Description", "PolicyDetails"}, Check: updatedLifecyclePolicy, CheckReplacement: replacedLifecyclePolicy},
		{Name: "DeleteLifecyclePolicy", Kind: Delete, Resource: "lifecyclePolicy", Lookup: "PolicyId"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Custom lifecycle policies are stored metadata and their schedules never run: the simulator has no EBS volume, so no EBS snapshot, EBS-backed AMI or cross-Region or cross-account copy is created, retained or deleted, no policy state moves to ERROR, and the execution role is not assumed or checked. The native EC2 implementation has no snapshot support, so a policy references no snapshot and none is reported as created.",
		"PolicyDetails accepts PolicyType EBS_SNAPSHOT_MANAGEMENT or IMAGE_MANAGEMENT, PolicyLanguage STANDARD, ResourceTypes, ResourceLocations CLOUD, TargetTags and one to four Schedules. A schedule takes Name, a RetainRule (Count of at least 1, or Interval of at least 1 with IntervalUnit) and a CreateRule with Location CLOUD and either Interval (1, 2, 3, 4, 6, 8, 12 or 24) with IntervalUnit HOURS and one Times value, or a six-field cron expression that matches one minute. Times is required with Interval: the service accepts an Interval without Times and selects a start time, which the simulator cannot choose, so that earlier-accepted form is now refused. Whether IMAGE_MANAGEMENT may target VOLUME is unverified and not refused. TargetTags select no resource. Every other PolicyDetails, Schedule and CreateRule member (Parameters, TagsToAdd, VariableTags, CopyTags, CrossRegionCopyRules, DeprecateRule, FastRestoreRule, ShareRules, ArchiveRule, Scripts, Actions, EventSource, Exclusions and the default-policy members) is refused, as are PolicyLanguage SIMPLIFIED, DefaultPolicy, event-based policies and a policy without a schedule. UpdateLifecyclePolicy cannot change the policy type or the resource type, as the model documents.",
		"GET /_simulator/v1/dlm/schedules?region=<Region>&policy=<PolicyId>&count=<1-24> is a simulator read, not an AWS API member: for an ENABLED policy it lists the next start times of each schedule strictly after the engine clock, computed on read from the stored policy with no background task, and states executes=false. The listed times are schedule slots, not run times: for an interval schedule the service starts the run within one hour after the slot (windowMinutes), and the model states no window for cron. The calendar search covers 1830 whole UTC days from midnight of the engine clock's day and ends at that later midnight (searchedUntil), and a schedule with fewer than count times reports horizonReached. A DISABLED policy lists none, and a row stored before these checks that no longer validates reports why instead. The call needs dlm:GetLifecyclePolicy on the policy. Cron fields accept *, ?, lists, ranges, steps, month and weekday names; L, W, # and reversed ranges are refused, and the service's one-year upper bound on the interval is not enforced.",
		"DeleteLifecyclePolicy removes the policy and its tags in one transaction. The policy owns no snapshot or schedule state of its own, so nothing else is left to clean up, and a later evaluation answers ResourceNotFoundException. GetLifecyclePolicies filters by PolicyIds and State only; the policy type is not repeated in list summaries.",
	},
}

var managedPrometheus = &Service{
	Model: "amp", Title: "Amazon Managed Service for Prometheus", IAMPrefix: "aps", Issues: []int{202},
	Resources: []*Resource{
		{Kind: "workspace", Shape: "WorkspaceDescription", Summary: "WorkspaceSummary", ID: "hex:32:ws-",
			ARN: "arn:{partition}:aps:{region}:{account}:workspace/{id}", ARNMember: "arn", IDMember: "workspaceId", Limit: 25, Cascade: true,
			Generate: map[string]any{"status": map[string]any{"statusCode": "ACTIVE"}, "createdAt": "$now"}},
		{Kind: "ruleGroupsNamespace", Shape: "RuleGroupsNamespaceDescription", Summary: "RuleGroupsNamespaceSummary", Parent: "workspace", ParentMember: "workspaceId", ID: "name",
			ARN:       "arn:{partition}:aps:{region}:{account}:rulegroupsnamespace/{parent}/{name}",
			ARNMember: "arn", NameMember: "name", Unique: true, Limit: 50,
			Generate: map[string]any{"status": map[string]any{"statusCode": "ACTIVE"}, "createdAt": "$now", "modifiedAt": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateWorkspace", Kind: Create, Resource: "workspace"},
		{Name: "DescribeWorkspace", Kind: Read, Resource: "workspace", Lookup: "workspaceId"},
		{Name: "ListWorkspaces", Kind: List, Resource: "workspace"},
		{Name: "UpdateWorkspaceAlias", Kind: Update, Resource: "workspace", Lookup: "workspaceId", Fields: []string{"alias"}, Accept: []string{"clientToken"}},
		{Name: "DeleteWorkspace", Kind: Delete, Resource: "workspace", Lookup: "workspaceId", Accept: []string{"clientToken"}},
		{Name: "CreateRuleGroupsNamespace", Kind: Create, Resource: "ruleGroupsNamespace", Parent: "workspaceId", Check: prometheusRules},
		{Name: "DescribeRuleGroupsNamespace", Kind: Read, Resource: "ruleGroupsNamespace", Parent: "workspaceId", Lookup: "name"},
		{Name: "ListRuleGroupsNamespaces", Kind: List, Resource: "ruleGroupsNamespace", Parent: "workspaceId"},
		{Name: "PutRuleGroupsNamespace", Kind: Update, Resource: "ruleGroupsNamespace", Parent: "workspaceId", Lookup: "name",
			Fields: []string{"data"}, Touch: []string{"modifiedAt"}, Accept: []string{"clientToken"}, Check: prometheusRules},
		{Name: "DeleteRuleGroupsNamespace", Kind: Delete, Resource: "ruleGroupsNamespace", Parent: "workspaceId", Lookup: "name", Accept: []string{"clientToken"}},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Workspaces and rule groups namespaces are ACTIVE metadata without a prometheusEndpoint: no remote write, ingestion, PromQL query, recording or alerting rule evaluation is performed, and kmsKeyArn is stored without encryption or key checks.",
		"Rules files are stored as supplied after a check for a top-level groups key; deleting a workspace deletes its rule groups namespaces. Aliases are stored exactly as supplied, and the alias and name prefix filters of the list operations are refused.",
		"Alert manager definitions, scrapers, anomaly detectors, logging, resource policies and workspace configuration return UnknownOperationException with HTTP 501.",
	},
}

// prometheusRules requires a rules file with the top-level groups key that
// every Prometheus rules file has, as YAML or as JSON.
func prometheusRules(input map[string]any) error {
	data, ok := input["data"].([]byte)
	if !ok {
		return nil
	}
	text := string(data)
	var object map[string]json.RawMessage
	if utf8.ValidString(text) {
		if json.Unmarshal(data, &object) == nil && object["groups"] != nil {
			return nil
		}
		for _, line := range strings.Split(text, "\n") {
			if strings.HasPrefix(line, "groups:") {
				return nil
			}
		}
	}
	return Failure("ValidationException", "The rules file must be a UTF-8 YAML document with a top-level groups list.")
}

var resourceGroups = &Service{
	Model: "resource-groups", Title: "AWS Resource Groups", IAMPrefix: "resource-groups", Issues: []int{207},
	Resources: []*Resource{
		{Kind: "group", Shape: "Group", Summary: "GroupIdentifier", ID: "name", ARN: "arn:{partition}:resource-groups:{region}:{account}:group/{name}",
			ARNMember: "GroupArn", NameMember: "Name", Unique: true, Limit: 100,
			Generate: map[string]any{"GroupName": "$name"}, Beside: []string{"ResourceQuery"}},
	},
	Ops: []Op{
		{Name: "CreateGroup", Kind: Create, Resource: "group", Check: groupName},
		// Keep the ordinary GetGroup/UpdateGroup descriptors as the generic console's primary actions.
		{Name: "GetGroupQuery", Kind: Read, Resource: "group", Lookup: "Group", Check: groupIdentifier},
		{Name: "ListGroupResources", Kind: Read, Resource: "group", Lookup: "Group", Check: groupIdentifier},
		{Name: "GetGroup", Kind: Read, Resource: "group", Lookup: "Group", Check: groupIdentifier},
		{Name: "ListGroups", Kind: List, Resource: "group"},
		{Name: "UpdateGroupQuery", Kind: Update, Resource: "group", Lookup: "Group", Check: validateGroupQuery, Fields: []string{"ResourceQuery"}, CheckReplacement: requireStoredGroupQuery},
		{Name: "UpdateGroup", Kind: Update, Resource: "group", Lookup: "Group", Check: groupIdentifier, Fields: []string{"Description", "Criticality", "Owner", "DisplayName"}},
		{Name: "DeleteGroup", Kind: Delete, Resource: "group", Lookup: "Group", Check: groupIdentifier},
		{Name: "Tag", Kind: Tag, Lookup: "Arn"},
		{Name: "Untag", Kind: Untag, Lookup: "Arn"},
		{Name: "GetTags", Kind: ListTags, Lookup: "Arn"},
	},
	Bounds: []string{
		"TAG_FILTERS_1_0 groups can match AWS::ECR::Repository in the current Region by one exact tag key and value. GetGroupQuery and UpdateGroupQuery operate on these named queries; ListGroupResources pages through current stored repository tags. Plain groups retain their metadata-only operations. Other query types, explicit membership changes, search, service configuration and tag-sync tasks are unsupported.",
		"Groups are identified by the Group member; the deprecated GroupName member and ListGroups filters are refused. Tag, Untag and GetTags responses omit the echoed Arn and Keys members.",
	},
}

// groupName applies the documented reservation of names starting with AWS.
func groupName(input map[string]any) error {
	if name, _ := input["Name"].(string); strings.HasPrefix(strings.ToLower(name), "aws") {
		return Failure("BadRequestException", "Resource group names cannot start with AWS; that prefix is reserved.")
	}
	if query, present := input["ResourceQuery"]; present {
		_, err := parsedRepositoryTagFilter(query)
		return err
	}
	return nil
}

// groupIdentifier requires the current Group member that names the group.
func groupIdentifier(input map[string]any) error {
	if _, ok := input["Group"]; !ok {
		return Failure("BadRequestException", "Specify the group name or ARN with Group.")
	}
	return nil
}

var serviceCatalog = &Service{
	Model: "servicecatalog", Title: "AWS Service Catalog", IAMPrefix: "servicecatalog", Issues: []int{208},
	Resources: []*Resource{
		{Kind: "portfolio", Shape: "PortfolioDetail", ID: "alnum:13:port-", ARN: "arn:{partition}:catalog:{region}:{account}:portfolio/{id}",
			ARNMember: "ARN", NameMember: "DisplayName", IDMember: "Id", Limit: 100,
			Generate: map[string]any{"CreatedTime": "$now"}},
	},
	Ops: []Op{
		{Name: "CreatePortfolio", Kind: Create, Resource: "portfolio", Accept: []string{"AcceptLanguage"}, Check: englishOnly},
		{Name: "DescribePortfolio", Kind: Read, Resource: "portfolio", Lookup: "Id", Accept: []string{"AcceptLanguage"}, Check: englishOnly},
		{Name: "ListPortfolios", Kind: List, Resource: "portfolio", Accept: []string{"AcceptLanguage"}, Check: englishOnly},
		{Name: "UpdatePortfolio", Kind: Update, Resource: "portfolio", Lookup: "Id", Accept: []string{"AcceptLanguage"}, Check: englishOnly,
			Fields: []string{"DisplayName", "Description", "ProviderName"}},
		{Name: "DeletePortfolio", Kind: Native, Handle: scHandle},
		{Name: "CreateProduct", Kind: Native, Handle: scHandle},
		{Name: "DescribeProductAsAdmin", Kind: Native, Handle: scHandle},
		{Name: "DescribeProduct", Kind: Native, Handle: scHandle},
		{Name: "UpdateProduct", Kind: Native, Handle: scHandle},
		{Name: "DeleteProduct", Kind: Native, Handle: scHandle},
		{Name: "SearchProductsAsAdmin", Kind: Native, Handle: scHandle},
		{Name: "CreateProvisioningArtifact", Kind: Native, Handle: scHandle},
		{Name: "DescribeProvisioningArtifact", Kind: Native, Handle: scHandle},
		{Name: "ListProvisioningArtifacts", Kind: Native, Handle: scHandle},
		{Name: "UpdateProvisioningArtifact", Kind: Native, Handle: scHandle},
		{Name: "DeleteProvisioningArtifact", Kind: Native, Handle: scHandle},
		{Name: "AssociatePrincipalWithPortfolio", Kind: Native, Handle: scHandle},
		{Name: "DisassociatePrincipalFromPortfolio", Kind: Native, Handle: scHandle},
		{Name: "ListPrincipalsForPortfolio", Kind: Native, Handle: scHandle},
		{Name: "AssociateProductWithPortfolio", Kind: Native, Handle: scHandle},
		{Name: "DisassociateProductFromPortfolio", Kind: Native, Handle: scHandle},
		{Name: "ListPortfoliosForProduct", Kind: Native, Handle: scHandle},
		{Name: "ListLaunchPaths", Kind: Native, Handle: scHandle},
		{Name: "ProvisionProduct", Kind: Native, Handle: scHandle},
		{Name: "DescribeProvisionedProduct", Kind: Native, Handle: scHandle},
		{Name: "ScanProvisionedProducts", Kind: Native, Handle: scHandle},
		{Name: "TerminateProvisionedProduct", Kind: Native, Handle: scHandle},
		{Name: "DescribeRecord", Kind: Native, Handle: scHandle},
	},
	Bounds: []string{
		"Portfolios, products (ProductType CLOUD_FORMATION_TEMPLATE only), provisioning artifacts (versions, Type CLOUD_FORMATION_TEMPLATE), principal and product associations, launch paths, provisioned products and their records are native. Constraints, portfolio sharing and organizations access, TagOptions, budgets, service actions, provisioned product plans, UpdateProvisionedProduct, UpdateProvisionedProductProperties, ImportAsProvisionedProduct, GetProvisionedProductOutputs, ListRecordHistory, SearchProducts, SearchProvisionedProducts, DescribeProvisioningParameters, CopyProduct, ListPortfolioAccess and the engine workflow callbacks answer UnknownOperationException with HTTP 501.",
		"A version's template comes only from Info LoadTemplateFromURL naming an https Amazon S3 URL (virtual-hosted or path-style; a Region in the host must be the request's Region) of an existing object of at most 51,200 bytes (simulator limit) in a local bucket of the same Region. The template is read and copied when the version is created and validated by the local CloudFormation engine unless DisableTemplateValidation is true; later changes to the object do not change the version. ImportFromPhysicalId, GitHub and other URLs, SourceConnection, MARKETPLACE, TERRAFORM and EXTERNAL types are refused with InvalidParametersException. No s3:GetObject is checked for the template read, as the service authorization reference lists no dependent action for these operations.",
		"ProvisionProduct creates a stack named SC-<account>-<provisioned product ID> (simulator naming) in the local CloudFormation engine with the caller's own identity policy, as for an end user without a launch constraint: cloudformation:CreateStack on the stack and every resource permission the stack needs, and DeleteStack plus resource permissions on termination. Templates declaring AWS::EC2::Instance are refused when the version is created (InvalidParametersException) and, for a version stored with DisableTemplateValidation, at provisioning, because a local instance completes after the request. The request is synchronous: the answer carries the finished record (SUCCEEDED, or FAILED with the engine's error code and message, the provisioned product then ERROR). A provisioned product left UNDER_CHANGE by a stopped process is reported as ERROR on read and can be terminated; TerminateProvisionedProduct deletes the stack (by ID, or by the reserved name if the creation never recorded one), RetainPhysicalResources keeps it and IgnoreErrors removes the provisioned product even when the deletion fails. Records have no outputs: RecordOutputs is empty and stack outputs are not disclosed.",
		"Launch access: a portfolio grants a simulator identity when it holds PrincipalType IAM arn:aws:iam::<account>:user/<name> or role/<name>, or an IAM_PATTERN arn:aws:iam:::user/... or role/... whose resource part matches the documented wildcards: * matches any run of characters and ? matches zero or one character; every other character, brackets included, matches itself. Group ARNs are accepted and grant nobody, because simulator identities have no group membership. The simulator administrator is not an IAM principal and reaches every product through every portfolio. DescribeProduct, ListLaunchPaths and ProvisionProduct answer ResourceNotFoundException without a launch path; PathId or PathName is required when there are several. Inactive or DEPRECATED versions cannot be launched and inactive ones are hidden from DescribeProduct.",
		"IAM actions follow the service authorization reference: servicecatalog:<Operation> on the product ARN (arn:aws:catalog:<region>:<account>:product/<id>) for product and version operations, ListLaunchPaths, ListPortfoliosForProduct, DescribeProduct and ProvisionProduct; on the portfolio ARN for DeletePortfolio and the principal operations; on * for the product association operations, SearchProductsAsAdmin, DescribeProvisionedProduct, ScanProvisionedProducts, DescribeRecord and TerminateProvisionedProduct. A product named by a Name that does not exist is authorized against product/*. A denial answers AccessDeniedException with HTTP 403; the API reference documents every modeled Service Catalog error as HTTP 400, and the status of the unmodeled AccessDeniedException is not verified.",
		"Quotas from the AWS Service Catalog endpoints and quotas page: 100 portfolios, 350 products and 100 versions per product per Region, 150 products and 100 principals per portfolio, 10 IAM_PATTERN principals per portfolio, 20 tags per product and 50 per provisioned product; exceeding one answers LimitExceededException where the operation models it. Simulator limits: 100 live provisioned products per Region (a further ProvisionProduct answers InvalidParametersException) and 1,000 records per Region: when the bound is reached, the oldest records that no live provisioned product names as its last, last provisioning or last successful record are removed, including earlier failed attempts on a live product, so records never block a request. Provisioned product names are unique in the account across Regions (DuplicateResourceException).",
		"Paged operations take PageSize up to 20 (100 for ListPortfoliosForProduct), default 20 (simulator choice), and return a NextPageToken bound to the operation, Region and scope; a foreign token answers InvalidParametersException. ListProvisioningArtifacts returns every version. SearchProductsAsAdmin refuses Filters, SortBy and SortOrder and lists in creation order. ScanProvisionedProducts takes AccessLevelFilter Key User (default, the caller's own) or Account with Value self; Role is refused. DescribeProvisionedProduct and TerminateProvisionedProduct act on any provisioned product of the account, whoever provisioned it: a caller allowed servicecatalog:TerminateProvisionedProduct can drive another user's product to ERROR or, with RetainPhysicalResources, remove it. TerminateProvisionedProduct models only ResourceNotFoundException, so its refusals (both or neither identifier, a running request, no local CloudFormation engine) answer ValidationException, the engine default. DescribeRecord refuses a PageToken with ValidationException, the engine's default, because the operation models only ResourceNotFoundException.",
		"CreateProduct and CreateProvisioningArtifact replay the result for a repeated IdempotencyToken with the same input while the product (and version) exists and refuse a different input with InvalidParametersException; ProvisionProduct does the same for ProvisionToken while the provisioned product exists. DeletePortfolio refuses a portfolio with associated products or principals, DeleteProduct a product associated with a portfolio (ResourceInUseException), and DeleteProvisioningArtifact the last version (InvalidParametersException). Several products or versions with one name make a name lookup fail with InvalidParametersException. Control characters other than tab, line feed and carriage return are refused in product and version names, owners, descriptions and support members. Portfolio tags are set only at creation; UpdatePortfolio refuses AddTags and RemoveTags. AcceptLanguage is accepted only as en.",
	},
}

// englishOnly accepts AcceptLanguage only for English, the language of every
// simulator message.
func englishOnly(input map[string]any) error {
	if language, ok := input["AcceptLanguage"]; ok && language != "en" {
		return Failure("InvalidParametersException", "The simulator returns messages in English only (AcceptLanguage en).")
	}
	return nil
}
