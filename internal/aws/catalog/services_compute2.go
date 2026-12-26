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
// configuration only: Amazon EC2 Auto Scaling launch configurations, groups
// and scaling policies (autoscaling_groups.go, autoscaling_policies.go) and
// AWS Elastic Beanstalk applications, versions and environments. Nothing
// that launches an instance or builds a bundle is bound.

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

// autoScaling serves launch configurations, groups and scaling policies over
// the Query protocol. Nothing is launched: a group only keeps its sizes.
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
		{Name: "DeleteLaunchConfiguration", Kind: Delete, Resource: "launchConfiguration", Lookup: "LaunchConfigurationName", CheckInUse: asgLaunchInUse},
		{Name: "CreateAutoScalingGroup", Kind: Native, Check: asgCreateGroup, Handle: func(q *request) (map[string]any, error) { return q.asgCreate() }},
		{Name: "DescribeAutoScalingGroups", Kind: Native, Check: asgDescribeGroups, Handle: func(q *request) (map[string]any, error) { return q.asgDescribe() }},
		{Name: "UpdateAutoScalingGroup", Kind: Native, Check: asgUpdateGroup, Handle: func(q *request) (map[string]any, error) { return q.asgUpdate() }},
		{Name: "DeleteAutoScalingGroup", Kind: Native, Handle: func(q *request) (map[string]any, error) { return q.asgDelete() }},
		{Name: "SetDesiredCapacity", Kind: Native, Check: asgSetDesired, Handle: func(q *request) (map[string]any, error) { return q.asgSetDesiredCapacity() }},
		{Name: "PutScalingPolicy", Kind: Native, Check: asgPutPolicy, Handle: func(q *request) (map[string]any, error) { return q.asgPutScalingPolicy() }},
		{Name: "DescribePolicies", Kind: Native, Check: asgDescribePolicies, Handle: func(q *request) (map[string]any, error) { return q.asgDescribePolicies() }},
		{Name: "DeletePolicy", Kind: Native, Handle: func(q *request) (map[string]any, error) { return q.asgDeletePolicy() }},
		{Name: "ExecutePolicy", Kind: Native, Handle: func(q *request) (map[string]any, error) { return q.asgExecutePolicy() }},
	},
	Bounds: []string{
		"Launch configurations, Auto Scaling groups and simple and step scaling policies are stored records served over the Query protocol. No instance is ever launched, terminated or replaced: a group reports DesiredCapacity but always an empty Instances list, and no scaling activity, load balancer, target group, traffic source, lifecycle hook, warm pool, scheduled action, notification, metric collection, instance refresh or service-linked role exists. Image IDs, instance types, key pairs, security groups, instance profiles, Availability Zones, subnets and placement groups are stored as given and never resolved against EC2, EBS or IAM. Bound operations: CreateLaunchConfiguration, DescribeLaunchConfigurations, DeleteLaunchConfiguration, CreateAutoScalingGroup, DescribeAutoScalingGroups, UpdateAutoScalingGroup, DeleteAutoScalingGroup, SetDesiredCapacity, PutScalingPolicy, DescribePolicies, DeletePolicy and ExecutePolicy. The other 54 operations of the pinned model, among them CreateOrUpdateTags, DeleteTags, DescribeTags, DescribeScalingActivities, DescribeAccountLimits, DescribeAdjustmentTypes, PutScheduledUpdateGroupAction, PutLifecycleHook, PutWarmPool, AttachInstances, SuspendProcesses and StartInstanceRefresh, return UnknownOperationException with HTTP 501.",
		"The one capacity transition is a change of DesiredCapacity inside MinSize and MaxSize, made by SetDesiredCapacity, by UpdateAutoScalingGroup or by ExecutePolicy. SetDesiredCapacity and an UpdateAutoScalingGroup that names DesiredCapacity fail with ValidationError outside the limits; an update that changes MinSize or MaxSize without DesiredCapacity moves DesiredCapacity to the new bound as the API reference states; a policy is held at MinSize and MaxSize as the user guide states. Because no instance launches or terminates, the simulator starts the cooldown when DesiredCapacity changes (the real service starts it when the last instance finishes launching or terminating): it lasts the Cooldown of the simple scaling policy that made the change, or else the group's DefaultCooldown (default 300 seconds) at that time, and is evaluated on read against the engine clock with no background task. During it SetDesiredCapacity and ExecutePolicy of a simple policy fail with ScalingActivityInProgress (HTTP 400) only when HonorCooldown is true; a request that leaves DesiredCapacity as it is changes nothing and starts no cooldown.",
		"A group must name LaunchConfigurationName, which must exist in the Region; LaunchTemplate, MixedInstancesPolicy and InstanceId are refused, and DeleteLaunchConfiguration fails with ResourceInUse while a group of the Region references the launch configuration. LoadBalancerNames, TargetGroupARNs, TrafficSources, LifecycleHookSpecificationList, ServiceLinkedRoleARN, InstanceMaintenancePolicy, AvailabilityZoneDistribution, AvailabilityZoneImpairmentPolicy, SkipZonalShiftValidation, CapacityReservationSpecification and InstanceLifecyclePolicy are refused because nothing would apply them, and groups report no ServiceLinkedRoleARN because the simulator creates no role. Group names follow the documented rule (ASCII 33 to 126, no colon) and are unique per Region; at most 500 groups exist per Region (the documented quota, LimitExceeded). MinSize, MaxSize, DesiredCapacity, DefaultCooldown and HealthCheckGracePeriod are 0 to 2147483647 with MinSize <= DesiredCapacity <= MaxSize (DesiredCapacity defaults to MinSize, HealthCheckGracePeriod to 0); MaxInstanceLifetime is 0 or at least 86400 and 0 clears it; DefaultInstanceWarmup -1 and an empty PlacementGroup clear those values; HealthCheckType is a comma-separated list of EC2, EBS, ELB and VPC_LATTICE (default EC2); DesiredCapacityType is units, vcpu or memory-mib; TerminationPolicies are the documented names or a Lambda function alias ARN (reported as Default when not set). The real service's rule about Availability Zones and subnets was not verified and is not enforced: AvailabilityZones is reported as given, empty when it was not given. DeleteAutoScalingGroup always succeeds for an existing group, with or without ForceDelete, because a group never has instances or activities, and deletes the group's policies.",
		"Tags are accepted at CreateAutoScalingGroup only and reported by DescribeAutoScalingGroups with ResourceId and ResourceType auto-scaling-group; PropagateAtLaunch is stored and reported only when it was given and never applied. A group has at most 50 tags (LimitExceeded), keys and values must not start with aws: in any combination of upper and lower case (the tagging page reserves the prefix for names and values; refusing every case follows the wording of other AWS tag references and was not verified for this service), keys must be unique in the request, and a ResourceId or ResourceType that does not name the group is refused. Tags cannot change afterwards because CreateOrUpdateTags and DeleteTags are not implemented. DescribeAutoScalingGroups skips names that do not exist, accepts as many names as MaxRecords (50 by default, at most 100), filters by tag-key, tag-value and tag:<key> (the values of one filter are alternatives, several filters must all match) and honours IncludeInstances by omitting the empty Instances list.",
		"PutScalingPolicy stores SimpleScaling (the default) and StepScaling policies; TargetTrackingScaling and PredictiveScaling are refused because the simulator has no CloudWatch metric, alarm or forecast, and nothing but ExecutePolicy ever runs a policy (Alarms is always empty). AdjustmentType is required (ChangeInCapacity, ExactCapacity or PercentChangeInCapacity); a simple policy needs ScalingAdjustment and a step policy 1 to 20 StepAdjustments (the documented quota, LimitExceeded) that satisfy the documented rules: no overlap or gap, at most one null lower and one null upper bound, a null lower bound when any lower bound is negative, a null upper bound when any upper bound is positive, never both null, upper above lower. Members the reference calls valid only for the other type (StepAdjustments, MetricAggregationType and EstimatedInstanceWarmup on a simple policy; ScalingAdjustment and Cooldown on a step policy), the deprecated MinAdjustmentStep, a negative ExactCapacity adjustment, a negative Cooldown, EstimatedInstanceWarmup or MinAdjustmentMagnitude and a PolicyName starting with arn: are refused; whether the real service refuses or ignores the first group was not verified. Putting an existing name replaces the whole configuration and keeps the policy ARN; a group has at most 50 policies (the documented quota, LimitExceeded). DescribePolicies filters by AutoScalingGroupName (an unknown group lists nothing), PolicyNames (names only, at most 50, unknown names ignored as documented) and PolicyTypes.",
		"ExecutePolicy and DeletePolicy take the policy name or ARN; a name without AutoScalingGroupName that several groups use fails with ValidationError. ExecutePolicy of a simple policy applies ScalingAdjustment to the current DesiredCapacity, the only capacity the simulator has, and refuses MetricValue and BreachThreshold; of a step policy it requires both, refuses HonorCooldown and selects the step that holds MetricValue minus BreachThreshold, with the lower bound inclusive and the upper bound exclusive above the threshold and the reverse below it (at the threshold itself the first reading is tried first, a simulator choice), and fails when no step matches. PercentChangeInCapacity rounds as documented (above 1 down, between 0 and 1 to 1, between 0 and -1 to -1, below -1 up) and MinAdjustmentMagnitude raises a smaller change to its value. A disabled policy (Enabled false) is refused with ValidationError; the error code is the simulator's choice.",
		"Launch configurations are unchanged from the previous release: a launch configuration must name ImageId and InstanceType (InstanceId is refused), PlacementTenancy must be default or dedicated, SpotPrice at least 0.001, and UserData valid base64 of at most 16 KB; block device mappings set the device name and exactly one of Ebs, NoDevice or VirtualName (ephemeralN), an Ebs volume needs SnapshotId or VolumeSize, the volume type one of standard, io1, gp2, st1, sc1 or gp3 with the documented size and Iops ranges (Iops required for io1, accepted only for io1 and gp3), and Throughput only for gp3. Names are 1 to 255 characters and unique per Region; at most 200 exist per Region (the documented quota, LimitExceeded). DescribeLaunchConfigurations returns 50 per page by default, accepts MaxRecords from 1 to 100 and at most 50 names, and fails on a name that does not exist where the official operation skips it. AWS no longer supports new instance types in launch configurations (since January 1, 2023) and does not let accounts created on or after October 1, 2024 create them; the simulator still creates them because a group here can reference nothing else.",
		"Errors: the group and policy operations answer semantic failures (unknown group, launch configuration or policy, sizes outside the limits, refused members and values) with the documented common error ValidationError and HTTP 400, and an invalid NextToken with InvalidNextToken. Failures the engine finds against the official shapes (missing required member, unknown member, length, type) and every failure of the launch configuration operations other than AlreadyExists, LimitExceeded, ResourceInUse and InvalidNextToken use the common Query code InvalidParameterValue with HTTP 400. A denied caller receives AccessDenied with HTTP 403 before anything about the named resource is disclosed; every group and policy write is authorized on the group ARN arn:aws:autoscaling:region:account:autoScalingGroup:uuid:autoScalingGroupName/name (with * for the uuid of a group that does not exist) and the Describe operations on *. CreateAutoScalingGroup with tags also evaluates autoscaling:CreateOrUpdateTags on that ARN, as the service authorization reference lists. iam:PassRole, which the reference lists for CreateAutoScalingGroup, UpdateAutoScalingGroup and CreateLaunchConfiguration, is never evaluated: the group members that pass a role (LaunchTemplate, MixedInstancesPolicy, ServiceLinkedRoleARN) are refused, and IamInstanceProfile of a launch configuration is stored without resolving its role. Pagination tokens are bound to the operation, the Region and the request's filters. ClassicLink members of launch configurations are stored without any EC2-Classic behavior.",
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
			ARN: "arn:{partition}:elasticbeanstalk:{region}:{account}:environment/{parentName}/{name}", ARNMember: "EnvironmentArn", NameMember: "EnvironmentName", Gone: beanstalkGone},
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
		{Name: "UpdateApplicationResourceLifecycle", Kind: Update, Resource: "application", Edit: true, Lookup: "ApplicationName",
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
		"Tags are accepted at CreateApplication, CreateApplicationVersion, CreateConfigurationTemplate and CreateEnvironment and read with ListTagsForResource by the ARN of an application, an application version, a configuration template (arn:aws:elasticbeanstalk:region:account:configurationtemplate/application/template) or an environment; the response omits ResourceArn. UpdateTagsForResource is not implemented because one request both adds and removes tags, which the catalog's tag operations cannot express, so tags cannot change after creation. An unknown ARN, or the ARN of an environment that is terminated, fails with ResourceNotFoundException. Applications are limited to 75 and versions to 100 per application locally; exceeding them, like more than 50 tags in one request or a name that already exists, fails with InvalidParameterValue because TooManyApplicationsException, TooManyApplicationVersionsException and TooManyTagsException are not selectable for those faults.",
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
