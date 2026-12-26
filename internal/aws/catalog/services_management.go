package catalog

import (
	"net"
	"regexp"
	"strings"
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
		{Name: "GetEnvironment", Kind: Read, Resource: "environment", Parent: "ApplicationId", Lookup: "EnvironmentId", Handle: (*request).acEnvironmentRead},
		{Name: "ListEnvironments", Kind: List, Resource: "environment", Parent: "ApplicationId", Handle: (*request).acEnvironmentRead},
		{Name: "UpdateEnvironment", Kind: Update, Resource: "environment", Parent: "ApplicationId", Lookup: "EnvironmentId", Fields: []string{"Name", "Description", "Monitors"}},
		{Name: "DeleteEnvironment", Kind: Delete, Resource: "environment", Parent: "ApplicationId", Lookup: "EnvironmentId", Accept: []string{"DeletionProtectionCheck"}},
		{Name: "CreateConfigurationProfile", Kind: Create, Resource: "configurationProfile", Parent: "ApplicationId", Check: appConfigProfile},
		{Name: "GetConfigurationProfile", Kind: Read, Resource: "configurationProfile", Parent: "ApplicationId", Lookup: "ConfigurationProfileId"},
		{Name: "ListConfigurationProfiles", Kind: List, Resource: "configurationProfile", Parent: "ApplicationId", Filters: map[string]string{"Type": "Type"}},
		{Name: "UpdateConfigurationProfile", Kind: Update, Resource: "configurationProfile", Parent: "ApplicationId", Lookup: "ConfigurationProfileId",
			Fields: []string{"Name", "Description", "RetrievalRoleArn", "Validators", "KmsKeyIdentifier"}, Check: appConfigValidators},
		{Name: "DeleteConfigurationProfile", Kind: Delete, Resource: "configurationProfile", Parent: "ApplicationId", Lookup: "ConfigurationProfileId", Accept: []string{"DeletionProtectionCheck"}},
		{Name: "CreateDeploymentStrategy", Kind: Create, Resource: "deploymentStrategy", Check: appConfigStrategy},
		{Name: "GetDeploymentStrategy", Kind: Read, Resource: "deploymentStrategy", Lookup: "DeploymentStrategyId"},
		{Name: "ListDeploymentStrategies", Kind: List, Resource: "deploymentStrategy"},
		{Name: "UpdateDeploymentStrategy", Kind: Update, Resource: "deploymentStrategy", Lookup: "DeploymentStrategyId",
			Fields: []string{"Description", "DeploymentDurationInMinutes", "FinalBakeTimeInMinutes", "GrowthFactor", "GrowthType"}},
		{Name: "DeleteDeploymentStrategy", Kind: Delete, Resource: "deploymentStrategy", Lookup: "DeploymentStrategyId"},
		{Name: "CreateHostedConfigurationVersion", Kind: Create, Resource: "configurationProfile", Parent: "ApplicationId", Lookup: "ConfigurationProfileId", Handle: acHandle((*request).acCreateVersion)},
		{Name: "GetHostedConfigurationVersion", Kind: Read, Resource: "configurationProfile", Parent: "ApplicationId", Lookup: "ConfigurationProfileId", Handle: acHandle((*request).acGetVersion)},
		{Name: "ListHostedConfigurationVersions", Kind: List, Resource: "configurationProfile", Parent: "ApplicationId", Lookup: "ConfigurationProfileId", Handle: acHandle((*request).acListVersions)},
		{Name: "DeleteHostedConfigurationVersion", Kind: Delete, Resource: "configurationProfile", Parent: "ApplicationId", Lookup: "ConfigurationProfileId", Handle: acHandle((*request).acDeleteVersion)},
		{Name: "ValidateConfiguration", Kind: Read, Resource: "configurationProfile", Parent: "ApplicationId", Lookup: "ConfigurationProfileId", Handle: acHandle((*request).acValidateConfiguration)},
		{Name: "StartDeployment", Kind: Create, Resource: "environment", Parent: "ApplicationId", Lookup: "EnvironmentId", Handle: acHandle((*request).acStartDeployment)},
		{Name: "GetDeployment", Kind: Read, Resource: "environment", Parent: "ApplicationId", Lookup: "EnvironmentId", Handle: acHandle((*request).acGetDeployment)},
		{Name: "ListDeployments", Kind: List, Resource: "environment", Parent: "ApplicationId", Lookup: "EnvironmentId", Handle: acHandle((*request).acListDeployments)},
		{Name: "StopDeployment", Kind: Update, Resource: "environment", Parent: "ApplicationId", Lookup: "EnvironmentId", Handle: acHandle((*request).acStopDeployment)},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Applications, environments, configuration profiles and deployment strategies are stored metadata: no configuration is read from a profile's external LocationUri, no extension, CloudWatch alarm monitor or AWS Lambda validator is ever run, and predefined AppConfig.* deployment strategies, ReplicateTo SSM_DOCUMENT, account settings, extensions and GetConfiguration return an error or UnknownOperationException with HTTP 501.",
		"Hosted configuration versions are stored for profiles whose LocationUri is hosted, up to 50 versions per profile, 8 MiB per team and 256 KiB per request (the official limit is 2,048 KB; larger bodies return PayloadTooLargeException). Version numbers only increase; versions are listed newest first, which the official documentation does not state. Profiles of type AWS.AppConfig.FeatureFlags and profiles with a KmsKeyIdentifier are refused for hosted versions. Content is not validated when a version is created.",
		"JSON_SCHEMA validators are checked when a profile is saved and run by ValidateConfiguration and StartDeployment. The simulator implements a draft-4 subset (type, properties, required, additionalProperties, items, enum, numeric and length bounds, pattern as RE2, uniqueItems, allOf, anyOf, oneOf, not and local definitions references, never recursive) and refuses any other keyword. Every step of one validation, including pattern matching by text length times compiled pattern size, is charged against a fixed cap, and exceeding it fails the validation. A pattern over 2,000 compiled RE2 instructions is refused. A failure returns BadRequestException with Reason InvalidConfiguration and Details.InvalidConfiguration.",
		"StartDeployment deploys a hosted version, given by number or unique label, with a LINEAR custom strategy. EXPONENTIAL strategies, Tags, KmsKeyIdentifier and DynamicExtensionParameters are refused, and one deployment runs per environment at a time. State, PercentageComplete, CompletedAt and EventLog are computed on every read from the engine clock, the strategy copied at start and the documented linear schedule, so nothing runs in the background and a restart changes nothing.",
		"StopDeployment rolls back a DEPLOYING deployment, or with AllowRevert a BAKING one, and reverts the latest COMPLETE deployment within 72 hours. The environment State follows the latest deployment. Deleting an environment, profile or strategy used by an in-progress deployment, or a hosted version it deploys, is refused. The simulator serves no data plane: GetLatestConfiguration, StartConfigurationSession, client targeting, bake-time alarms and automatic rollback do not exist.",
		"DeletionProtectionCheck is accepted because no configuration retrieval is ever recorded, so deletion protection never blocks a deletion.",
	},
}

// appConfigLocations are the documented LocationUri forms other than hosted.
var appConfigLocations = regexp.MustCompile(`^(ssm-parameter|ssm-document|codepipeline|secretsmanager|s3)://.+$|^arn:aws[a-z-]*:ssm:[a-z0-9-]+:[0-9]{12}:(parameter|document)/.+$`)

// appConfigProfile applies the documented profile rules: the two profile
// types, feature flags only in the hosted store, and a retrieval role for
// every source except the hosted store and CodePipeline.
func appConfigProfile(input map[string]any) error {
	if err := appConfigValidators(input); err != nil {
		return err
	}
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
		{Name: "StartLogging", Kind: Native, Handle: cloudTrailLogging},
		{Name: "StopLogging", Kind: Native, Handle: cloudTrailLogging},
		{Name: "GetTrailStatus", Kind: Native, Handle: cloudTrailStatus},
		{Name: "LookupEvents", Kind: Native, Handle: cloudTrailLookupEvents, Check: cloudTrailLookupCheck},
	},
	Bounds: []string{
		"Trails are stored configuration: no log file, digest or notification is delivered to Amazon S3, Amazon SNS or CloudWatch Logs, and the named bucket, topic, log group, role and KMS key are not checked. StartLogging and StopLogging store the logging state and its time, and GetTrailStatus returns only IsLogging, StartLoggingTime and StopLoggingTime; a trail created through the API is not logging until StartLogging, and the event history does not depend on any trail.",
		"Event history: while AWS CloudTrail is served, every request the catalog engine executes for one of its services is stored as one management event before its response is sent, whether it succeeded or was refused with a 4xx error (errorCode is the code returned; errorMessage is the message returned when the engine's common error writer produced the response, and is absent for the service-specific error envelopes). Of the services outside the catalog engine, five calls are recorded by their own handlers: UpdateFunctionCode of AWS Lambda, also when the console deploys inline code (as UpdateFunctionCode20150331v2), UpdateAccessKey of IAM, PutPublicAccessBlock and DeletePublicAccessBlock of an Amazon S3 bucket (as PutBucketPublicAccessBlock and DeleteBucketPublicAccessBlock), and PutParameter of AWS Systems Manager. Not recorded: every other request to a service outside the catalog engine (for example Amazon S3 object requests, AWS KMS and Amazon SQS), the same changes made by AWS CloudFormation, requests refused before an operation is resolved and decoded (unknown or unimplemented operations, a wrong Region or credential scope, an unreadable body), responses with a 5xx status, requests whose handler panics, and requests to the Kinesis Video Streams media and CloudSearch domain endpoints. An event that cannot be stored is dropped without changing the response of the operation. Storing an event adds one SQLite write to every executed catalog request, whatever the size of the history. The team operator can add synthetic events that an exercise starts with through POST /_simulator/v1/cloudtrail/events, which is not an AWS API; each says that it is synthetic, and Amazon GuardDuty, Amazon Detective, AWS Audit Manager and Amazon Security Lake do not read them. What follows describes the recorded events.",
		"An event record has eventVersion 1.11, eventType AwsApiCall, eventCategory Management, eventTime in whole seconds of the engine clock, awsRegion (us-east-1 for services the simulator serves as global), sourceIPAddress, userAgent, eventID, requestID and recipientAccountId. requestParameters and Resources hold a fixed list of values for the five native calls (function name; IAM user name, access key ID and status; bucket name and the four public access settings; parameter name, type and overwrite, never the value; a name only when it names an existing resource) and are null and empty for every catalog request, and responseElements is always null: request and response bodies are never copied into the event history. The one exception is errorMessage of a catalog request, which is the error message that was returned and can repeat a value of the refused request, such as a resource name. userIdentity has type Unknown with the local identity name as principalId and userName, and the access key ID of a signed request. eventSource is the endpoint prefix of the service model followed by .amazonaws.com, and readOnly is derived from the operation kind or the verb its name starts with; AWS uses another event source for some services, logs some global services in a Region other than us-east-1, logs some operations only as data events or not at all, and assigns readOnly per operation; none of that was checked per service.",
		"LookupEvents returns the events of the requested Region from the 90 days before the engine clock, newest first, 50 per page by default and at most 50, with a NextToken bound to the Region and every lookup parameter (InvalidNextTokenException otherwise). It accepts one lookup attribute (EventId, EventName, EventSource, ReadOnly, Username or AccessKeyId, matched exactly) and refuses ResourceType, ResourceName, a second attribute and a value longer than the documented weighted 2000 characters with InvalidLookupAttributesException, and a StartTime after EndTime with InvalidTimeRangeException. EventCategory insight returns no events because no trail can enable Insights. A MaxResults outside 1 to 50 returns InvalidMaxResultsException, an EventCategory other than insight InvalidEventCategoryException, and an unknown attribute key or an empty or over-long value InvalidLookupAttributesException. The first event a process stores in a Region, and every 256th event after it, removes that Region's events older than 90 days and all but its newest 10,000 events (a simulator bound), so up to 10,255 events can be stored between prunings, also across restarts; the documented rate limit of two lookups per second is not enforced.",
		"Trails are kept in their home Region only: multi-Region trails create no shadow trails (so includeShadowTrails has no effect) and ListTrails lists the requested Region; organization trails are refused because the simulator account is not in an organization. StartLogging, StopLogging and GetTrailStatus take a trail name or a trail ARN of the requested Region and answer TrailNotFoundException for any other trail.",
		"DescribeTrails returns every trail of the Region and refuses trailNameList; event selectors, insights, CloudTrail Lake, channels, dashboards, resource policies and every other operation not listed here return UnknownOperationException with HTTP 501.",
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
		{Name: "PutConfigurationRecorder", Kind: Native, Handle: (*request).configPutRecorder},
		{Name: "DescribeConfigurationRecorders", Kind: Native, Handle: (*request).configDescribeRecorders},
		{Name: "DescribeConfigurationRecorderStatus", Kind: Native, Handle: (*request).configDescribeRecorderStatus},
		{Name: "StartConfigurationRecorder", Kind: Native, Handle: (*request).configStartRecorder},
		{Name: "StopConfigurationRecorder", Kind: Native, Handle: (*request).configStopRecorder},
		{Name: "DeleteConfigurationRecorder", Kind: Native, Handle: (*request).configDeleteRecorder},
		{Name: "PutDeliveryChannel", Kind: Native, Handle: (*request).configPutChannel},
		{Name: "DescribeDeliveryChannels", Kind: Native, Handle: (*request).configDescribeChannels},
		{Name: "DeleteDeliveryChannel", Kind: Native, Handle: (*request).configDeleteChannel},
		{Name: "GetResourceConfigHistory", Kind: Native, Handle: (*request).configHistory},
		{Name: "ListDiscoveredResources", Kind: Native, Handle: (*request).configDiscovered},
		{Name: "BatchGetResourceConfig", Kind: Native, Handle: (*request).configBatchGet},
		{Name: "PutConfigRule", Kind: Native, Handle: (*request).configPutRule},
		{Name: "DescribeConfigRules", Kind: Native, Handle: (*request).configDescribeRules},
		{Name: "DeleteConfigRule", Kind: Native, Handle: (*request).configDeleteRule},
		{Name: "StartConfigRulesEvaluation", Kind: Native, Handle: (*request).configStartEvaluation},
		{Name: "DescribeConfigRuleEvaluationStatus", Kind: Native, Handle: (*request).configEvaluationStatus},
		{Name: "DescribeComplianceByConfigRule", Kind: Native, Handle: (*request).configComplianceByRule},
		{Name: "GetComplianceDetailsByConfigRule", Kind: Native, Handle: (*request).configDetailsByRule},
		{Name: "GetComplianceDetailsByResource", Kind: Native, Handle: (*request).configDetailsByResource},
	},
	Bounds: []string{
		"Recording has no background process. A recording pass runs inside each AWS Config request that reads or changes recorded state (PutConfigurationRecorder on an existing recorder, StartConfigurationRecorder, StopConfigurationRecorder, DeleteConfigurationRecorder, DescribeConfigurationRecorderStatus, GetResourceConfigHistory, ListDiscoveredResources, BatchGetResourceConfig, PutConfigRule, DescribeConfigRuleEvaluationStatus, DescribeComplianceByConfigRule, GetComplianceDetailsByConfigRule and GetComplianceDetailsByResource) while the recorder is running: it compares the stored resources with what it last saw and writes one configuration item per new, changed or deleted resource, with the engine clock of that request as configurationItemCaptureTime. Changes between two passes are coalesced into the state at the later pass, and a resource created and deleted between two passes leaves no item.",
		"Eight resource types are recorded, each from the stored rows of the simulator service that owns it: AWS::ACM::Certificate, AWS::Athena::WorkGroup, AWS::CloudTrail::Trail, AWS::CodeBuild::Project, AWS::Events::EventBus, AWS::RDS::DBSubnetGroup, AWS::Redshift::ClusterParameterGroup and AWS::Redshift::ClusterSubnetGroup. Every other official resource type is accepted in a recording group and never produces an item; S3, IAM, EC2, Lambda and the other services outside the catalog are not recorded, a built-in default that a service serves without storing it is not recorded, and resources of types outside the recording group are not listed as ResourceNotRecorded.",
		"A configuration item carries version 1.3, accountId, capture time, status (ResourceDiscovered, OK or ResourceDeleted), configurationStateId, configurationItemMD5Hash, arn, resourceType, resourceId, resourceName, awsRegion, tags and configuration. configuration is the JSON document the owning simulator service stores for the resource, in that service's own API member names and with stored rather than time-derived values; it is not the AWS Config resource schema of the type. resourceId is the certificate ARN for AWS::ACM::Certificate and the resource name for the other seven types; these identifiers are the simulator's choice and were not verified against AWS. configurationStateId is a counter that orders items. A ResourceDeleted item has no configuration and no tags. relationships, relatedEvents, supplementaryConfiguration, availabilityZone and resourceCreationTime are never returned.",
		"The simulator keeps, per Region, the current item of every live resource and at most 1,000 other items (superseded items and items of deleted resources); beyond that the oldest are removed and a deleted resource with no item left is forgotten. This bound is the simulator's, not an AWS quota. RetentionPeriodInDays is stored and returned but removes nothing, and GetResourceConfigHistory fills each page up to its limit instead of spanning at most seven days per call.",
		"One customer managed recorder per Region, CONTINUOUS recording only: DAILY in recordingMode or in an override is refused with ValidationException. roleARN is authorized as iam:PassRole and stored, but the role is neither looked up nor assumed. Service-linked recorders do not exist: servicePrincipal is refused. arn and recordingScope are accepted in PutConfigurationRecorder only with the values DescribeConfigurationRecorders returns. lastStatus is absent until the first pass and Success afterwards; Pending, Failure, lastErrorCode and lastErrorMessage are never returned.",
		"The delivery channel is the stored prerequisite of StartConfigurationRecorder: nothing is delivered to Amazon S3 or Amazon SNS, the bucket is not checked beyond being named, and snsTopicARN, s3KmsKeyArn and configSnapshotDeliveryProperties are refused with ValidationException because they would be ignored. DescribeDeliveryChannelStatus and DeliverConfigSnapshot return UnknownOperationException with HTTP 501.",
		"The only rule that can be created is the AWS managed rule REQUIRED_TAGS in DETECTIVE mode; any other managed rule identifier, CUSTOM_LAMBDA (no function is invoked), CUSTOM_POLICY (no Guard engine), PROACTIVE mode, SourceDetails and MaximumExecutionFrequency are refused with InvalidParameterValueException. InputParameters must be a JSON object of strings named tag1Key to tag6Key and tag1Value to tag6Value with tag1Key present; keys and values are compared exactly and a value list is split at commas without trimming. Scope must be resource types from the rule's documented list, one such type with one resource ID, or a tag key with an optional value. Of the rule's 30 documented resource types, only the five the simulator records can have results: AWS::ACM::Certificate, AWS::CodeBuild::Project, AWS::RDS::DBSubnetGroup, AWS::Redshift::ClusterParameterGroup and AWS::Redshift::ClusterSubnetGroup.",
		"A rule is evaluated inside the request that creates or changes it and in every later pass, against the last recorded item of each live resource in scope; results carry no Annotation, ResultToken or ResourceEvaluationId, a deleted or out-of-scope resource loses its result instead of becoming NOT_APPLICABLE, and a rule is deleted at once without passing through DELETING. PutConfigRule replaces the rule definition. StartConfigRulesEvaluation evaluates the last recorded state of the named rules again and is limited to one call per minute per Region (LimitExceededException); without ConfigRuleNames it is authorized on config-rule/* and refused with InvalidParameterValueException, a simulator choice because the model does not say what AWS evaluates then. DescribeComplianceByConfigRule caps the non-compliant resource count at 25, a simulator choice; DescribeConfigRules and DescribeComplianceByConfigRule page by 25 rules and DescribeConfigRuleEvaluationStatus by 50 when Limit is absent or 0, simulator choices; GetComplianceDetailsByResource returns every result in one page.",
		"Stored queries are stored metadata: query expressions are neither parsed nor run. PutStoredQuery only creates a query; a second PutStoredQuery with an existing QueryName is refused with ValidationException instead of updating it, so delete the query before replacing it.",
		"Not implemented, each answering UnknownOperationException with HTTP 501: SelectResourceConfig, GetDiscoveredResourceCounts, ListConfigurationRecorders, DescribeComplianceByResource, the compliance summaries, PutEvaluations, PutExternalEvaluation, DeleteEvaluationResults, PutResourceConfig, proactive resource evaluations, service-linked recorders, conformance packs, remediation, aggregators and organization rules.",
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
		{Name: "CreateLifecyclePolicy", Kind: Create, Resource: "lifecyclePolicy", Check: customLifecyclePolicy, NotePassRoles: []string{"ExecutionRoleArn"}, Record: dlmRecord},
		{Name: "GetLifecyclePolicy", Kind: Read, Resource: "lifecyclePolicy", Lookup: "PolicyId"},
		{Name: "GetLifecyclePolicies", Kind: List, Resource: "lifecyclePolicy", Names: "PolicyIds", Filters: map[string]string{"State": "State"}},
		{Name: "UpdateLifecyclePolicy", Kind: Update, Resource: "lifecyclePolicy", Lookup: "PolicyId", Touch: []string{"DateModified"},
			Fields: []string{"ExecutionRoleArn", "State", "Description", "PolicyDetails"}, Check: updatedLifecyclePolicy, CheckReplacement: replacedLifecyclePolicy,
			NotePassRoles: []string{"ExecutionRoleArn"}, Record: dlmRecord},
		{Name: "DeleteLifecyclePolicy", Kind: Delete, Resource: "lifecyclePolicy", Lookup: "PolicyId"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"An ENABLED policy with PolicyType EBS_SNAPSHOT_MANAGEMENT, ResourceTypes VOLUME, TargetTags and a RetainRule in every schedule runs on the simulator clock. At each slot the simulator acts as ExecutionRoleArn: it snapshots every EBS volume of the Region that has at least one target tag, tags the snapshots and deletes those whose retention has ended. A run starts within seconds of its slot, inside the documented hour; slots whose hour passed while the simulator was stopped are not replayed, and only the first of them is recorded, as SKIPPED. IMAGE_MANAGEMENT policies and policies for INSTANCE are stored and never run: the simulator creates no AMI, and no instance has an attached volume.",
		"The role must trust dlm.amazonaws.com and be allowed ec2:DescribeVolumes and ec2:DescribeSnapshots on *, ec2:CreateSnapshot on the volume and the snapshot, ec2:CreateTags on the snapshot and ec2:DeleteSnapshot. A Condition in the role's policy makes all of them denied. CreateLifecyclePolicy and UpdateLifecyclePolicy do not need iam:PassRole, but a policy runs only when the caller that set ExecutionRoleArn was allowed it, and sending the same ARN again needs nothing; a policy stored before the simulator ran policies starts after ExecutionRoleArn is updated. A role that is missing, not trusted or lacks a permission moves the policy to ERROR with a StatusMessage: it then creates and deletes nothing until UpdateLifecyclePolicy sets State ENABLED. A volume that EC2 refuses to snapshot, for example at the snapshot limit, fails alone. An ENABLED policy that never runs says why in StatusMessage: no iam:PassRole, no TargetTags, a schedule without RetainRule, two schedules with the same Name or without one, Count and age rules in one policy, or a policy for AMIs or instances.",
		"Schedules that start in the same slot make one snapshot of a volume with the tags of all of them and the longest retention. Snapshots get dlm:managed, aws:dlm:lifecycle-policy-id and aws:dlm:lifecycle-schedule-name, TagsToAdd, the tags of the volume with CopyTags, and aws:dlm:expirationTime with an age rule. Retention is applied at each run of the policy: Count keeps the newest snapshots of each volume and schedule, and an age rule deletes expired ones but keeps the last. A volume that lost its target tags is not managed any more; of a deleted volume only age rules still delete, up to the last snapshot. Snapshots stay when the policy is deleted.",
		"PolicyDetails accepts PolicyType EBS_SNAPSHOT_MANAGEMENT or IMAGE_MANAGEMENT, PolicyLanguage STANDARD, ResourceTypes, ResourceLocations CLOUD, TargetTags and one to four Schedules. A schedule takes Name, a RetainRule (Count of 1 to 1000, or Interval with IntervalUnit of up to 100 years), for snapshots of volumes TagsToAdd and CopyTags, and a CreateRule with Location CLOUD and either Interval (1, 2, 3, 4, 6, 8, 12 or 24) with IntervalUnit HOURS and one Times value, or a six-field cron expression that matches one minute. Times is required with Interval, because the simulator cannot choose the start time the service would select. Every other PolicyDetails, Schedule and CreateRule member (Parameters, VariableTags, CrossRegionCopyRules, DeprecateRule, FastRestoreRule, ShareRules, ArchiveRule, Scripts, Actions, EventSource, Exclusions and the default-policy members) is refused, as are PolicyLanguage SIMPLIFIED, DefaultPolicy, event-based policies and a policy without a schedule. UpdateLifecyclePolicy cannot change the policy type or the resource type, as the model documents.",
		"GET /_simulator/v1/dlm/schedules?region=<Region>&policy=<PolicyId>&count=<1-24> is a simulator read, not an AWS API member. It lists the next start times of each schedule of an ENABLED policy strictly after the engine clock, states in executes whether they run and in notExecuted why not, and lists the last 20 of up to 100 stored runs with the snapshots created and deleted. The calendar search covers 1830 whole UTC days from midnight of the engine clock's day and ends at that later midnight (searchedUntil), and a schedule with fewer than count times reports horizonReached. A row stored before these checks that no longer validates reports why. The call needs dlm:GetLifecyclePolicy on the policy. Cron fields accept *, ?, lists, ranges, steps, month and weekday names; L, W, # and reversed ranges are refused, and the service's one-year upper bound on the interval is not enforced.",
		"DeleteLifecyclePolicy removes the policy, its tags, its next slot and its run history in one transaction. GetLifecyclePolicies filters by PolicyIds and State only; the policy type is not repeated in list summaries.",
	},
}

var managedPrometheus = &Service{
	Model: "amp", Title: "Amazon Managed Service for Prometheus", IAMPrefix: "aps", Issues: []int{202},
	Resources: []*Resource{
		{Kind: "workspace", Shape: "WorkspaceDescription", Summary: "WorkspaceSummary", ID: "hex:32:ws-",
			ARN: "arn:{partition}:aps:{region}:{account}:workspace/{id}", ARNMember: "arn", IDMember: "workspaceId", Limit: 25, Cascade: true, TagOnCreate: "TagResource",
			Generate: map[string]any{"status": map[string]any{"statusCode": "ACTIVE"}, "createdAt": "$now"}},
		{Kind: "ruleGroupsNamespace", Shape: "RuleGroupsNamespaceDescription", Summary: "RuleGroupsNamespaceSummary", Parent: "workspace", ParentMember: "workspaceId", ID: "name",
			ARN:       "arn:{partition}:aps:{region}:{account}:rulegroupsnamespace/{parent}/{name}",
			ARNMember: "arn", NameMember: "name", Unique: true, Limit: 50, TagOnCreate: "TagResource",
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
			Fields: []string{"data"}, Accept: []string{"clientToken"}, Check: prometheusRules, Guard: ampRulesDue, Record: ampRulesWritten},
		{Name: "CreateAlertManagerDefinition", Kind: Native, Check: ampAlertManagerData, Handle: ampAlertManager},
		{Name: "DescribeAlertManagerDefinition", Kind: Native, Handle: ampAlertManager},
		{Name: "PutAlertManagerDefinition", Kind: Native, Check: ampAlertManagerData, Handle: ampAlertManager},
		{Name: "DeleteAlertManagerDefinition", Kind: Native, Handle: ampAlertManager},
		{Name: "DeleteRuleGroupsNamespace", Kind: Delete, Resource: "ruleGroupsNamespace", Parent: "workspaceId", Lookup: "name", Accept: []string{"clientToken"}, Guard: ampRulesDue},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Workspaces, rule groups namespaces and alert manager definitions are ACTIVE as soon as they are written and carry no prometheusEndpoint; kmsKeyArn is stored without encryption or key checks. CreateWorkspace and CreateRuleGroupsNamespace with tags also need aps:TagResource. Aliases are stored exactly as supplied, and the alias and name prefix filters of the list operations are refused.",
		"A rules file is one UTF-8 YAML document in the Prometheus rules format: groups with unique names, an optional interval of at least 30s (default 1m), and rules with exactly one of record or alert, an expr, and for, labels and annotations on alerting rules. Unknown keys, limit, query_offset, group labels, keep_firing_for and templates ({{) in labels or annotations are refused with ValidationException, because the evaluator would ignore them; expressions are stored unchecked. The documented 1,000,000-byte file quota is never reached: request bodies are limited to 256 KiB and the catalog keeps a namespace in its 64 KiB stored description (ServiceQuotaExceededException). A file that takes a workspace over the quota of 2,000 rules is accepted; the groups over it are not evaluated and report health err. Deleting a workspace deletes its rule groups namespaces, alert manager definition, series, samples and rule state.",
		"An alert manager definition is one YAML document with an alertmanager_config string and optional template_files; the configuration needs a root route naming a defined receiver, receivers with unique names and only sns_configs, which is the only receiver the service supports, at most 100 templates, 100 inhibition rules and 100 routing tree nodes (documented quotas), and refuses unknown top-level keys; the other Alertmanager quotas are not enforced. CreateAlertManagerDefinition answers ConflictException when a definition exists, unless the clientToken and data equal the stored ones; Put, Describe and Delete answer ResourceNotFoundException when there is none; Delete answers 202 with an empty body. The 256 KiB request body bound is below the documented 1,000,000-byte file quota. No notification is ever sent, templates are not rendered and SNS topics are not checked.",
		"The workspace data plane is served at the official paths with SigV4 service aps, authorized as aps:RemoteWrite, aps:QueryMetrics, aps:ListRules and aps:ListAlerts on the workspace ARN before the workspace is read. POST /workspaces/{id}/api/v1/remote_write takes a snappy-compressed remote write 1.0 WriteRequest of at most 1 MiB (8 MiB decoded) with float samples only; metadata, exemplars and native histograms are refused. Every series needs a metric name and valid, non-empty, non-repeated labels, at most 150 labels and 7,168 label bytes; samples older than one hour, more than 10 minutes ahead of the clock (the Cortex create grace period; unverified for this service), older than the series' newest sample by more than the 60-second out-of-order window, or repeating a stored timestamp with another value are refused. A refused request stores nothing. A team holds at most 10,000 series, 250,000 samples and 4 MiB of series labels across all workspaces and Regions (simulator limits; HTTP 429), and samples older than the 150-day default retention are skipped on read and deleted on the next write. Foreign credentials answer 403; a session token or an unsupported Region answers 400, as on the control plane.",
		"GET or POST /workspaces/{id}/api/v1/query evaluates one instant query at time (default the engine clock) with a 5-minute lookback and no other parameters. The PromQL subset is number literals, instant vector selectors with =, !=, =~ and !~, sum, min, max, avg and count with by or without, unary minus, and + - * / and comparisons (with optional bool) where one side is a scalar; functions, range vectors, offset and @, set operators, vector matching, other aggregations, ^ and % are refused with HTTP 400 bad_data. So is a query over 4,096 bytes or whose regular expressions compile to more than 10,000 instructions; a search for the selected series that takes over 5 seconds ends with HTTP 503 timeout (simulator limits, also for rules). GET or POST /workspaces/{id}/api/v1/query_range evaluates the same expressions from start to end at every step (a duration or seconds), all required, and takes no other parameter: at most 11,000 steps, 95 days (documented quota), 4 MiB of labels and points and about three seconds of evaluation work (HTTP 422 execution). series, labels, label values, metadata and the Alertmanager API answer HTTP 501.",
		"Rule groups are evaluated on read, with no background task: every request that reads a workspace (query, query_range, rules, alerts and the Grafana panel) and PutRuleGroupsNamespace and DeleteRuleGroupsNamespace first make up for the evaluations due since the last one, once at each multiple of the group interval from the first one after the namespace was last written up to the engine clock, and store the results. At most the newest 1,440 evaluations of a group are made, and the missed ones of a request take at most about three seconds of work; what is left out is a gap, after which alerts start again. A clock that goes back pauses a group until it passes the group's last evaluation. The newest evaluations have the same bound again, and a rule over it reports health err. Rules run in file order and read what the rules before them recorded. A rule reports health unknown before its first evaluation, then ok, or err with lastError for an expression outside the PromQL subset, equal label sets or a limit. A stored namespace that no longer parses is skipped with a warning.",
		"A recording rule stores each result as a sample of the series named in record, with a staleness marker when it stops returning one. A team keeps the newest 50,000 recorded samples in at most 2,000 series with 1 MiB of labels, apart from written samples (simulator limits); a rule that needs more series fails and records nothing. GET /workspaces/{id}/api/v1/rules and /api/v1/alerts take no parameters. A series that stays in the result of an alerting rule for its for duration, up to the last evaluation that did not fail, is firing, otherwise pending; resolved alerts are not listed, the ALERTS series are not recorded and nothing is sent to an alert manager. The stored rule state of a team is at most 8 MiB.",
		"Logging, query logging, scrapers, anomaly detectors, resource policies and workspace configuration return UnknownOperationException with HTTP 501.",
	},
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
		{Name: "UpdateGroup", Kind: Update, Resource: "group", Edit: true, Lookup: "Group", Check: groupIdentifier, Fields: []string{"Description", "Criticality", "Owner", "DisplayName"}},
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
		{Name: "CreatePortfolio", Kind: Create, Resource: "portfolio", Accept: []string{"AcceptLanguage"}, Check: scPortfolioInput},
		{Name: "DescribePortfolio", Kind: Read, Resource: "portfolio", Lookup: "Id", Accept: []string{"AcceptLanguage"}, Check: englishOnly},
		{Name: "ListPortfolios", Kind: List, Resource: "portfolio", Accept: []string{"AcceptLanguage"}, Check: englishOnly},
		{Name: "UpdatePortfolio", Kind: Update, Resource: "portfolio", Lookup: "Id", Accept: []string{"AcceptLanguage"}, Check: scPortfolioInput,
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
		"CreateProduct and CreateProvisioningArtifact replay the result for a repeated IdempotencyToken with the same input while the product (and version) exists and refuse a different input with InvalidParametersException; ProvisionProduct does the same for ProvisionToken while the provisioned product exists. DeletePortfolio refuses a portfolio with associated products or principals, DeleteProduct a product associated with a portfolio (ResourceInUseException), and DeleteProvisioningArtifact the last version (InvalidParametersException). Several products or versions with one name make a name lookup fail with InvalidParametersException. Control characters other than tab, line feed and carriage return are refused in portfolio display names, provider names and descriptions and in product and version names, owners, descriptions and support members. Portfolio tags are set only at creation; UpdatePortfolio refuses AddTags and RemoveTags. AcceptLanguage is accepted only as en.",
	},
}

// scPortfolioInput applies englishOnly and refuses control characters in the
// text a portfolio stores, as for products.
func scPortfolioInput(input map[string]any) error {
	if err := englishOnly(input); err != nil {
		return err
	}
	return scPlainText(input, "DisplayName", "ProviderName", "Description")
}

// englishOnly accepts AcceptLanguage only for English, the language of every
// simulator message.
func englishOnly(input map[string]any) error {
	if language, ok := input["AcceptLanguage"]; ok && language != "en" {
		return Failure("InvalidParametersException", "The simulator returns messages in English only (AcceptLanguage en).")
	}
	return nil
}
