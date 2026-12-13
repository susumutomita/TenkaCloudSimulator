package catalog

import (
	"encoding/base64"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Query-protocol compute services whose bound resources are stored
// configuration only: Amazon EC2 Auto Scaling launch configurations and AWS
// Elastic Beanstalk applications and application versions. Nothing that
// launches an instance, builds a bundle or provisions an environment is bound.

var (
	// autoScalingEphemeral is the documented "ephemeralX where X is a number
	// starting from zero" instance store name.
	autoScalingPrice     = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)
	autoScalingEphemeral = regexp.MustCompile(`^ephemeral[0-9]+$`)
	// beanstalkRole is the documented "ARN of an IAM service role".
	beanstalkRole = regexp.MustCompile(`^arn:aws:iam::[0-9]{12}:role/.+$`)

	autoScalingVolumeTypes = []string{"standard", "io1", "gp2", "st1", "sc1", "gp3"}
	// autoScalingVolumeSizes are the documented supported sizes in GiB.
	autoScalingVolumeSizes = map[string][2]int64{
		"gp2": {1, 16384}, "gp3": {1, 16384}, "io1": {4, 16384}, "st1": {125, 16384}, "sc1": {125, 16384}, "standard": {1, 1024},
	}
	// autoScalingIops are the documented supported IOPS per volume type.
	autoScalingIops = map[string][2]int64{"gp3": {3000, 16000}, "io1": {100, 64000}}
)

// autoScaling serves launch configurations over the Query protocol. No Auto
// Scaling group exists, so nothing is launched, scaled or replaced.
var autoScaling = &Service{
	Model: "autoscaling", Title: "Amazon EC2 Auto Scaling", IAMPrefix: "autoscaling", Issues: []int{190},
	Resources: []*Resource{
		{Kind: "launchConfiguration", Shape: "LaunchConfiguration", ID: "uuid",
			ARN:       "arn:{partition}:autoscaling:{region}:{account}:launchConfiguration:{id}:launchConfigurationName/{name}",
			ARNMember: "LaunchConfigurationARN", NameMember: "LaunchConfigurationName", Unique: true, Limit: 200,
			Generate: map[string]any{"CreatedTime": "$now", "InstanceMonitoring": map[string]any{"Enabled": true}, "EbsOptimized": false,
				"SecurityGroups": []any{}, "ClassicLinkVPCSecurityGroups": []any{}, "BlockDeviceMappings": []any{}}},
	},
	Ops: []Op{
		{Name: "CreateLaunchConfiguration", Kind: Create, Resource: "launchConfiguration", Check: autoScalingCreate},
		{Name: "DescribeLaunchConfigurations", Kind: List, Resource: "launchConfiguration", Names: "LaunchConfigurationNames", Check: autoScalingDescribe},
		{Name: "DeleteLaunchConfiguration", Kind: Delete, Resource: "launchConfiguration", Lookup: "LaunchConfigurationName"},
	},
	Bounds: []string{
		"Launch configurations are stored configuration served over the Query protocol: image IDs, instance types, key pairs, security groups, instance profiles, kernel and RAM disk IDs and block device mappings are stored as given and never resolved against EC2, EBS or IAM, and no instance is ever launched. No Auto Scaling group exists, so CreateAutoScalingGroup, scaling policies, scheduled actions, lifecycle hooks, notification configurations, warm pools, instance refreshes, traffic sources, tags (which apply to groups), metrics collection and every other official operation return UnknownOperationException with HTTP 501.",
		"A launch configuration must name ImageId and InstanceType: InstanceId, which derives them from a running instance, is refused. PlacementTenancy must be default or dedicated, SpotPrice at least 0.001, and UserData valid base64 of at most 16 KB, as documented. Block device mappings must set the device name and exactly one of Ebs, NoDevice or VirtualName (ephemeralN), an Ebs volume needs SnapshotId or VolumeSize, the volume type one of standard, io1, gp2, st1, sc1 or gp3 with the documented size and Iops ranges (Iops required for io1, accepted only for io1 and gp3), and Throughput only for gp3. Whether a snapshot, key pair, security group or instance profile exists is not checked, and an unset InstanceMonitoring reports detailed monitoring enabled as documented.",
		"Launch configuration names are 1 to 255 characters and unique per Region; at most 200 may exist, a local limit that fails with LimitExceeded. Describe returns 50 launch configurations per page by default and accepts MaxRecords from 1 to 100 and at most 50 names. The official operation silently skips a name that does not exist; the simulator instead fails the request, with InvalidParameterValue because the model has no not-found fault, and DeleteLaunchConfiguration of an unknown name fails the same way. ResourceInUse cannot occur because no group can use a launch configuration.",
		"Failures the official model does not define (invalid input, unknown name) use the common Query code InvalidParameterValue with HTTP 400; the real service reports ValidationError for these. The launch configuration ARN has the documented form arn:aws:autoscaling:region:account:launchConfiguration:uuid:launchConfigurationName/name, and ClassicLink members are stored without any EC2-Classic behavior.",
	},
}

func autoScalingCreate(input map[string]any) error {
	if _, ok := input["InstanceId"]; ok {
		return invalid("InstanceId is not supported: specify ImageId and InstanceType instead.")
	}
	for _, member := range []string{"ImageId", "InstanceType"} {
		if _, ok := input[member]; !ok {
			return invalid("%s is required when InstanceId is not specified.", member)
		}
	}
	if tenancy, ok := input["PlacementTenancy"].(string); ok && tenancy != "default" && tenancy != "dedicated" {
		return invalid("PlacementTenancy must be default or dedicated.")
	}
	if price, ok := input["SpotPrice"].(string); ok {
		if value, err := strconv.ParseFloat(price, 64); err != nil || math.IsNaN(value) || math.IsInf(value, 0) || !autoScalingPrice.MatchString(price) || value < 0.001 {
			return invalid("SpotPrice must be a number of at least 0.001.")
		}
	}
	if data, ok := input["UserData"].(string); ok {
		decoded, err := base64.StdEncoding.DecodeString(data)
		if err != nil || len(decoded) > 16*1024 {
			return invalid("UserData must be base64-encoded text of at most 16 KB.")
		}
	}
	mappings, _ := input["BlockDeviceMappings"].([]any)
	for _, value := range mappings {
		if err := autoScalingMapping(value.(map[string]any)); err != nil {
			return err
		}
	}
	return nil
}

// autoScalingMapping applies the documented block device mapping rules.
func autoScalingMapping(mapping map[string]any) error {
	set := 0
	for _, member := range []string{"Ebs", "NoDevice", "VirtualName"} {
		if _, ok := mapping[member]; ok {
			set++
		}
	}
	if set != 1 {
		return invalid("A block device mapping sets the device name and exactly one of Ebs, NoDevice or VirtualName.")
	}
	if name, ok := mapping["VirtualName"].(string); ok && !autoScalingEphemeral.MatchString(name) {
		return invalid("VirtualName must be ephemeralX, where X is a number starting from zero.")
	}
	ebs, ok := mapping["Ebs"].(map[string]any)
	if !ok {
		return nil
	}
	_, size := ebs["VolumeSize"]
	if _, snapshot := ebs["SnapshotId"]; !size && !snapshot {
		return invalid("Specify either a VolumeSize or a SnapshotId.")
	}
	kind, _ := ebs["VolumeType"].(string)
	if _, typed := ebs["VolumeType"]; typed && !slices.Contains(autoScalingVolumeTypes, kind) {
		return invalid("VolumeType must be one of %s.", strings.Join(autoScalingVolumeTypes, ", "))
	}
	if n, ok := ebs["VolumeSize"].(int64); ok && kind != "" {
		if bounds := autoScalingVolumeSizes[kind]; n < bounds[0] || n > bounds[1] {
			return invalid("A %s volume is %d to %d GiB.", kind, bounds[0], bounds[1])
		}
	}
	iops, hasIops := ebs["Iops"].(int64)
	if hasIops && kind != "io1" && kind != "gp3" {
		return invalid("Iops is supported only for io1 and gp3 volumes.")
	}
	if kind == "io1" && !hasIops {
		return invalid("Iops is required for io1 volumes.")
	}
	if bounds, ranged := autoScalingIops[kind]; ranged && hasIops && (iops < bounds[0] || iops > bounds[1]) {
		return invalid("A %s volume provisions %d to %d IOPS.", kind, bounds[0], bounds[1])
	}
	if _, throughput := ebs["Throughput"]; throughput && kind != "" && kind != "gp3" {
		return invalid("Throughput is supported only for gp3 volumes.")
	}
	return nil
}

func autoScalingDescribe(input map[string]any) error {
	if names, _ := input["LaunchConfigurationNames"].([]any); len(names) > 50 {
		return invalid("At most 50 launch configuration names may be specified.")
	}
	if n, ok := input["MaxRecords"].(int64); ok {
		if n < 1 || n > 100 {
			return invalid("MaxRecords must be from 1 to 100.")
		}
		return nil
	}
	input["MaxRecords"] = int64(50)
	return nil
}

// elasticBeanstalk serves applications, application versions and environments
// over the Query protocol. No deployment can succeed: the simulator runs no
// instance, so every environment launch and update ends in a recorded failure.
var elasticBeanstalk = &Service{
	Model: "elasticbeanstalk", Title: "AWS Elastic Beanstalk", IAMPrefix: "elasticbeanstalk", Issues: []int{107},
	Resources: []*Resource{
		{Kind: "application", Shape: "ApplicationDescription", ID: "name", ARN: "arn:{partition}:elasticbeanstalk:{region}:{account}:application/{name}",
			ARNMember: "ApplicationArn", NameMember: "ApplicationName", Unique: true, Limit: 75, Cascade: true,
			Generate: map[string]any{"DateCreated": "$now", "DateUpdated": "$now"}},
		{Kind: "applicationVersion", Shape: "ApplicationVersionDescription", Parent: "application", ParentMember: "ApplicationName", ID: "name",
			ARN:       "arn:{partition}:elasticbeanstalk:{region}:{account}:applicationversion/{parentName}/{name}",
			ARNMember: "ApplicationVersionArn", NameMember: "VersionLabel", Unique: true, Limit: 100,
			Generate: map[string]any{"ApplicationName": "$parentName", "DateCreated": "$now", "DateUpdated": "$now"}},
		{Kind: beanstalkEnvironments, Shape: "EnvironmentDescription", Parent: "application", ParentMember: "ApplicationName", ID: "name",
			ARN: "arn:{partition}:elasticbeanstalk:{region}:{account}:environment/{parentName}/{name}", ARNMember: "EnvironmentArn", NameMember: "EnvironmentName"},
		{Kind: beanstalkTemplates, Shape: "ConfigurationSettingsDescription", Parent: "application", ParentMember: "ApplicationName", ID: "name",
			ARN: "arn:{partition}:elasticbeanstalk:{region}:{account}:configurationtemplate/{parentName}/{name}", NameMember: "TemplateName"},
	},
	Ops: []Op{
		{Name: "CreateEnvironment", Kind: Native, Check: beanstalkCreateEnvironment, Handle: func(q *request) (map[string]any, error) { return q.beanstalkCreate() }},
		{Name: "DescribeEnvironments", Kind: Native, Handle: func(q *request) (map[string]any, error) { return q.beanstalkDescribeEnvironments() }},
		{Name: "UpdateEnvironment", Kind: Native, Check: beanstalkUpdateEnvironment, Handle: func(q *request) (map[string]any, error) { return q.beanstalkUpdate() }},
		{Name: "TerminateEnvironment", Kind: Native, Check: beanstalkTerminateEnvironment, Handle: func(q *request) (map[string]any, error) { return q.beanstalkTerminate() }},
		{Name: "DescribeEvents", Kind: Native, Check: beanstalkDescribeEvents, Handle: func(q *request) (map[string]any, error) { return q.beanstalkDescribeEvents() }},
		{Name: "CreateConfigurationTemplate", Kind: Native, Check: beanstalkCreateTemplateCheck, Handle: func(q *request) (map[string]any, error) { return q.beanstalkCreateTemplate() }},
		{Name: "UpdateConfigurationTemplate", Kind: Native, Check: beanstalkCheckOptions, Handle: func(q *request) (map[string]any, error) { return q.beanstalkUpdateTemplate() }},
		{Name: "DeleteConfigurationTemplate", Kind: Native, Handle: func(q *request) (map[string]any, error) { return q.beanstalkDeleteTemplate() }},
		{Name: "DescribeConfigurationSettings", Kind: Native, Check: beanstalkConfigTarget, Handle: func(q *request) (map[string]any, error) { return q.beanstalkDescribeSettings() }},
		{Name: "DescribeConfigurationOptions", Kind: Native, Check: beanstalkOptionsCheck, Handle: func(q *request) (map[string]any, error) { return q.beanstalkDescribeOptions() }},
		{Name: "CreateApplication", Kind: Create, Resource: "application", Check: beanstalkCreateApplication},
		{Name: "DescribeApplications", Kind: List, Resource: "application", Names: "ApplicationNames"},
		{Name: "UpdateApplication", Kind: Update, Resource: "application", Lookup: "ApplicationName", Fields: []string{"Description"}, Touch: []string{"DateUpdated"}},
		{Name: "UpdateApplicationResourceLifecycle", Kind: Update, Resource: "application", Lookup: "ApplicationName",
			Fields: []string{"ResourceLifecycleConfig"}, Touch: []string{"DateUpdated"}, Check: beanstalkConfig},
		{Name: "DeleteApplication", Kind: Delete, Resource: "application", Lookup: "ApplicationName", Accept: []string{"TerminateEnvByForce"}},
		{Name: "CreateApplicationVersion", Kind: Create, Resource: "applicationVersion", Parent: "ApplicationName", Check: beanstalkCreateVersion},
		{Name: "DescribeApplicationVersions", Kind: List, Resource: "applicationVersion", Parent: "ApplicationName", Names: "VersionLabels", Check: beanstalkDescribeVersions},
		{Name: "UpdateApplicationVersion", Kind: Update, Resource: "applicationVersion", Parent: "ApplicationName", Lookup: "VersionLabel",
			Fields: []string{"Description"}, Touch: []string{"DateUpdated"}},
		{Name: "DeleteApplicationVersion", Kind: Delete, Resource: "applicationVersion", Parent: "ApplicationName", Lookup: "VersionLabel", Accept: []string{"DeleteSourceBundle"}},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Applications, application versions, configuration templates and environments are stored records served over the Query protocol. Nothing is deployed: no instance, load balancer, platform version, managed action or health report exists, and CreatePlatformVersion, ListAvailableSolutionStacks, ValidateConfigurationSettings, DeleteEnvironmentConfiguration, DescribeEnvironmentHealth, DescribeEnvironmentResources, RebuildEnvironment, RestartAppServer, SwapEnvironmentCNAMEs, AbortEnvironmentUpdate, UpdateTagsForResource and every other operation not listed here return UnknownOperationException with HTTP 501.",
		"Environments (CreateEnvironment, DescribeEnvironments, UpdateEnvironment, TerminateEnvironment, DescribeEvents) record deployments that always fail, because the simulator runs no instance. CreateEnvironment stores the environment as Launching with Health Grey; after 10 seconds of the engine clock (the simulator's own choice, evaluated on read with no background task) it is Ready with Health Red, the documented colour of an environment that is not responsive, and an ERROR event says the launch failed. UpdateEnvironment with VersionLabel, TemplateName, OptionSettings or OptionsToRemove is Updating with Health Grey for the same window and then Ready with Health Red; the environment keeps its previous VersionLabel and configuration and an ERROR event names the version or the configuration change that could not be deployed. Description updates apply at once. TerminateEnvironment is Terminating for the window and then Terminated with Health Grey; terminated environments are listed only with IncludeDeleted (IncludedDeletedBackTo compares with the time the termination completed) and their names stay reserved inside the application. Without EnvironmentId and EnvironmentName they fail with MissingRequiredParameter. UpdateEnvironment and TerminateEnvironment require Status Ready and otherwise fail with InvalidParameterValue, which the official operations do not document for this case: the message follows the reference service but the simulator did not verify it against the real service.",
		"An environment needs ApplicationName, EnvironmentName (4 to 40 letters, digits and hyphens, not starting or ending with a hyphen, unique among the Region's environments that are not terminated) and exactly one of SolutionStackName, PlatformArn and TemplateName (a template of the same application, whose platform and settings the environment copies; PlatformArn together with TemplateName is refused because the simulator does not apply a template to another platform); SolutionStackName and PlatformArn are stored as given and never checked against a platform catalog, which does not exist. VersionLabel must name an existing version. Tier accepts WebServer/Standard (the default) and Worker/SQS/HTTP and cannot change; Tier Version is refused. GroupName, CNAMEPrefix and OperationsRole are refused on create, and SolutionStackName, PlatformArn and GroupName on update, because the simulator has no environment group, DNS name, role or platform to apply them to; environments report no CNAME, EndpointURL, Resources, EnvironmentLinks, HealthStatus or OperationsRole, and AbortableOperationInProgress is always false because AbortEnvironmentUpdate does not exist. TerminateResources and ForceTerminate are accepted because no resources or environment groups exist. At most 200 environments that are not terminated exist per Region (the documented quota); more fails with TooManyEnvironmentsException. A missing application, version or environment fails with InvalidParameterValue (the model states this for UpdateEnvironment only; for TerminateEnvironment it is unverified). An empty EnvironmentId counts as absent; an empty EnvironmentName breaks the model's 4 to 40 character length rule and fails with InvalidParameterValue. Environment tags set at creation are read with ListTagsForResource by the environment ARN arn:aws:elasticbeanstalk:region:account:environment/application/name.",
		"Configuration: there is no platform catalog, so every environment and template serves the same option set: aws:autoscaling:asg MinSize (default 1) and MaxSize (default 4), each 0 to 10000; aws:elasticbeanstalk:command DeploymentPolicy (AllAtOnce, the default, Rolling, RollingWithAdditionalBatch, Immutable or TrafficSplitting), Timeout (1 to 3600, default 600) and IgnoreHealthCheck (true or false, default false); aws:elasticbeanstalk:environment EnvironmentType (LoadBalanced, the default, or SingleInstance); and environment properties in aws:elasticbeanstalk:application:environment. Names, defaults and ranges are those of the Developer Guide's General options for all environments page. Any other namespace or option, a value outside its range or list (numbers are 1 to 5 decimal digits without a sign), ResourceName, a setting without Value and an OptionsToRemove element with Value fail with InvalidParameterValue and change nothing; the real service's error code for an unknown option was not verified. Cross-option rules the page does not state (MinSize not above MaxSize, TrafficSplitting needing a load balancer) are not evaluated. Environment property keys may hold ASCII letters, digits and _ . : / + \\ - @, values ASCII letters, digits, spaces and _ . : / = + \\ - @ ' \" (the documented characters, read as ASCII; tabs, newlines and NUL are refused), keys that differ only by case are one property, and the key=value strings of all properties of one configuration may total at most 4096 bytes. OptionsToRemove removes properties and returns general options to their defaults, before OptionSettings apply; a later setting of the same option in one request wins. Settings are never applied to anything: CreateEnvironment stores them as the environment's configuration and UpdateEnvironment deploys them in a deployment that fails, so the stored configuration never changes after creation.",
		"Configuration templates (CreateConfigurationTemplate, UpdateConfigurationTemplate, DeleteConfigurationTemplate) are named 1 to 100 characters without a forward slash, unique per application, at most 2000 per Region (the documented Configuration templates quota; more fails with TooManyConfigurationTemplatesException). A template needs exactly one of SolutionStackName, PlatformArn, SourceConfiguration (a template of this or another application in the Region) and EnvironmentId (an environment of the Region that is not terminated); none fails with MissingRequiredParameter and more than one with InvalidParameterCombination, choices of the simulator where the reference names no error, and the source's platform and settings are copied before OptionSettings apply. A missing application, template or environment fails with InvalidParameterValue. An environment keeps its copy when its template changes or is deleted, and DeleteApplication deletes the application's templates. DescribeConfigurationSettings needs ApplicationName and exactly one of TemplateName and EnvironmentName (MissingRequiredParameter or InvalidParameterCombination otherwise, as the model documents) and returns one configuration set listing every served option with its value and the environment properties; DeploymentStatus is never reported, because no configuration is deployed to a running environment, and no draft configuration exists. DescribeConfigurationOptions needs exactly one of TemplateName (with ApplicationName), EnvironmentName, SolutionStackName and PlatformArn and returns the served options with DefaultValue, ValueType Scalar, ValueOptions or MinValue and MaxValue (inclusive bounds) and no ChangeSeverity, plus the properties of the named template or environment as UserDefined options; Options filters by Namespace and OptionName. Each operation checks only its own action: templates on arn:aws:elasticbeanstalk:region:account:configurationtemplate/application/template, environments on their environment ARN (environment/*/name when DescribeConfigurationOptions names no application), a solution stack on arn:aws:elasticbeanstalk:region::solutionstack/name and a platform on the PlatformArn given; condition keys such as elasticbeanstalk:FromConfigurationTemplate are not evaluated.",
		"DescribeEnvironments filters by ApplicationName, VersionLabel, EnvironmentIds and EnvironmentNames (unknown names select nothing, and an empty list filters nothing; IncludedDeletedBackTo has an effect only with IncludeDeleted true), returns oldest first, returns every match when MaxRecords is absent and otherwise pages with a NextToken bound to the request that produced it; a token replayed with other filters fails with InvalidParameterValue. DescribeEvents returns events of environments only, newest first, up to 1000 per response with a NextToken for more, for the last six weeks and never before the time they happen; creating or changing applications and versions records none. It filters by ApplicationName, VersionLabel, EnvironmentId, EnvironmentName, Severity (that level and above), StartTime and EndTime; TemplateName, PlatformArn and RequestId are refused, and events carry no RequestId. Event messages are written by the simulator and are not the real service's text.",
		"An application version is created without a source: SourceBundle, SourceBuildInformation, BuildConfiguration, Process=true and AutoCreateApplication=true are refused, because the simulator never reads, builds or validates an S3, CodeCommit or CodeBuild source, and the version is the sample application the official operation documents for a request without a source. Versions report no Status, SourceBundle or BuildArn. DeleteApplicationVersion accepts DeleteSourceBundle because no bundle exists to delete, and fails with OperationInProgressFailure while an environment that is not terminated is deployed with the version (the error code is the official operation's only fitting one, not verified against the real message).",
		"DescribeApplications reports ConfigurationTemplates (the application's template names in creation order) but no Versions; read versions with DescribeApplicationVersions, which requires ApplicationName (the official operation also lists every application's versions). An unknown name in ApplicationNames, VersionLabels or a lookup fails with InvalidParameterValue, as UpdateApplication documents, instead of being skipped. Application names and version labels are 1 to 100 characters and must not contain a forward slash, which the ARNs arn:aws:elasticbeanstalk:region:account:application/name and applicationversion/application/label would make ambiguous. DeleteApplication removes its versions, configuration templates, environments and environment events and does not delete anything from S3; while any environment is not terminated it fails with OperationInProgressFailure unless TerminateEnvByForce is true, in which case the environments are removed at once rather than terminated in steps.",
		"ResourceLifecycleConfig is stored and returned but never applied: no version is deleted by a MaxCountRule or MaxAgeRule, the service role is checked only for the form arn:aws:iam::account:role/name and is never assumed, and rule members are validated only against the official shape. ServiceRole must accompany every VersionLifecycleConfig, in CreateApplication and in each UpdateApplicationResourceLifecycle call, where the official service persists it after the first one.",
		"Tags are accepted at CreateApplication, CreateApplicationVersion, CreateConfigurationTemplate and CreateEnvironment and read with ListTagsForResource by the ARN of an application, an application version, a configuration template (arn:aws:elasticbeanstalk:region:account:configurationtemplate/application/template) or an environment; the response omits ResourceArn. UpdateTagsForResource is not implemented because one request both adds and removes tags, which the catalog's tag operations cannot express, so tags cannot change after creation. An unknown ARN fails with ResourceNotFoundException. Applications are limited to 75 and versions to 100 per application locally; exceeding them, like more than 50 tags in one request or a name that already exists, fails with InvalidParameterValue because TooManyApplicationsException, TooManyApplicationVersionsException and TooManyTagsException are not selectable for those faults.",
	},
}

// beanstalkName refuses a name or label the ARN form cannot carry.
func beanstalkName(member string, input map[string]any) error {
	if name, ok := input[member].(string); ok && strings.Contains(name, "/") {
		return invalid("%s must not contain a forward slash.", member)
	}
	return nil
}

// beanstalkConfig checks a resource lifecycle configuration: a version
// lifecycle needs the service role that would apply it.
func beanstalkConfig(input map[string]any) error {
	config, ok := input["ResourceLifecycleConfig"].(map[string]any)
	if !ok {
		return nil
	}
	role, hasRole := config["ServiceRole"].(string)
	if hasRole && !beanstalkRole.MatchString(role) {
		return invalid("ServiceRole must be the ARN of an IAM role.")
	}
	if _, versions := config["VersionLifecycleConfig"]; versions && !hasRole {
		return invalid("ServiceRole is required with VersionLifecycleConfig.")
	}
	return nil
}

func beanstalkCreateApplication(input map[string]any) error {
	if err := beanstalkName("ApplicationName", input); err != nil {
		return err
	}
	return beanstalkConfig(input)
}

func beanstalkCreateVersion(input map[string]any) error {
	if err := beanstalkName("VersionLabel", input); err != nil {
		return err
	}
	for _, member := range []string{"SourceBundle", "SourceBuildInformation", "BuildConfiguration"} {
		if _, ok := input[member]; ok {
			return invalid("%s is not supported: the simulator never reads or builds a source.", member)
		}
	}
	for _, member := range []string{"Process", "AutoCreateApplication"} {
		if value, ok := input[member].(bool); ok {
			if value {
				return invalid("%s=true is not supported by the simulator.", member)
			}
			delete(input, member)
		}
	}
	return nil
}

func beanstalkDescribeVersions(input map[string]any) error {
	if _, ok := input["ApplicationName"]; !ok {
		return invalid("ApplicationName is required by the simulator.")
	}
	return nil
}
