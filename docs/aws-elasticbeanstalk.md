# AWS Elastic Beanstalk

Applications, application versions and configuration templates are stored records. Environments add a deployment lifecycle that **always fails**: the simulator runs no instance, load balancer or platform, so no application version is ever deployed. Each team runs its own process, SQLite database and token authority. All operations use the Elastic Beanstalk Query protocol (version 2010-12-01) and are separate per Region.

## Operations

| Operations | Behaviour |
| --- | --- |
| CreateApplication, DescribeApplications, UpdateApplication, UpdateApplicationResourceLifecycle, DeleteApplication | Stored records. Lifecycle rules are stored and returned but never applied. |
| CreateApplicationVersion, DescribeApplicationVersions, UpdateApplicationVersion, DeleteApplicationVersion | A version has no source bundle; requests that carry a source or ask for a build are refused. |
| CreateEnvironment | Stores the environment as `Launching` with Health `Grey`, with its configuration (option settings, optionally copied from a configuration template). |
| DescribeEnvironments | Lists environments (oldest first) with the status the engine clock implies. |
| UpdateEnvironment | Changes the description at once; a `VersionLabel`, `TemplateName`, `OptionSettings` or `OptionsToRemove` starts a deployment that fails. |
| TerminateEnvironment | `Terminating`, then `Terminated`. |
| DescribeEvents | Events of environments, newest first. |
| CreateConfigurationTemplate, UpdateConfigurationTemplate, DeleteConfigurationTemplate | Stored templates of option settings; see [Configuration](#configuration). |
| DescribeConfigurationSettings | The configuration set of one template or environment. |
| DescribeConfigurationOptions | The options the simulator serves, with defaults and valid values. |
| ListTagsForResource | Tags set at creation, for applications, versions, configuration templates and environments that are not terminated. |

Every other official operation, for example ValidateConfigurationSettings, DeleteEnvironmentConfiguration, DescribeEnvironmentHealth, RebuildEnvironment, SwapEnvironmentCNAMEs, AbortEnvironmentUpdate and UpdateTagsForResource, returns HTTP 501 `UnknownOperationException`.

## Environment lifecycle

The simulator keeps no background task. The latest operation and its start time are stored, and the status is computed on every read from the engine clock. A deployment window is 10 seconds; this length is the simulator's own choice, not an AWS value.

| Request | Inside the window | After the window |
| --- | --- | --- |
| CreateEnvironment | Launching, Health Grey | Ready, Health Red, ERROR event "Failed to launch environment" |
| UpdateEnvironment with VersionLabel, TemplateName, OptionSettings or OptionsToRemove | Updating, Health Grey, previous VersionLabel | Ready, Health Red, previous VersionLabel and configuration kept, ERROR event naming the version or the configuration change that could not be deployed |
| UpdateEnvironment with Description only | Applied at once, no deployment | |
| TerminateEnvironment | Terminating, Health Grey | Terminated, Health Grey |

Red is the documented colour of an environment that is not responsive. The simulator never reports Green or Yellow, and never reports HealthStatus. A second update or a second period after the first behaves like the first. Terminated environments are hidden unless `IncludeDeleted` is true; `IncludedDeletedBackTo` compares with the time the termination completed. A terminated environment keeps its name reserved inside its application.

UpdateEnvironment and TerminateEnvironment need Status `Ready`; otherwise they fail with `InvalidParameterValue` and the message "Environment named X is in an invalid state for this operation. Must be Ready." That state rule, its text and its code follow the behaviour of the real service as remembered by the author; they are **not** stated in the pinned API model and were not checked against the real service. The `InvalidParameterValue` answers for a duplicate environment name (CreateEnvironment.EnvironmentName) and for an environment that does not exist in UpdateEnvironment (EnvironmentId and EnvironmentName) are the ones the member documentation of the pinned model states. The same answer for a missing environment in TerminateEnvironment is **not** stated by the model and was not verified. An empty EnvironmentId names nothing and counts as absent; an empty EnvironmentName breaks the 4 to 40 character length rule of the pinned model and fails with `InvalidParameterValue`. UpdateEnvironment or TerminateEnvironment without EnvironmentId and EnvironmentName fails with `MissingRequiredParameter`, as the member documentation says.

## Input rules

- CreateEnvironment needs `ApplicationName`, `EnvironmentName` (4 to 40 letters, digits and hyphens, not starting or ending with a hyphen; unique among the Region's environments that are not terminated) and exactly one of `SolutionStackName`, `PlatformArn` and `TemplateName`. `SolutionStackName` and `PlatformArn` are stored as given: there is no platform catalog, so neither is validated against one. `TemplateName` names a template of the same application; the environment copies its platform and settings and reports the template in `TemplateName`. The API reference forbids `SolutionStackName` with `PlatformArn` or `TemplateName`; `PlatformArn` with `TemplateName` is not forbidden there but is refused here, because the simulator does not apply a template to another platform. `VersionLabel` must name an existing version of the application.
- `Tier` accepts WebServer/Standard (default) and Worker/SQS/HTTP, and cannot change. `Tier.Version` is refused.
- Refused because the simulator has nothing to apply them to: `GroupName`, `CNAMEPrefix`, `OperationsRole` on create, and `SolutionStackName`, `PlatformArn`, `GroupName` on update. Environments therefore report no CNAME, EndpointURL, Resources, EnvironmentLinks, HealthStatus or OperationsRole, and `AbortableOperationInProgress` is always false.
- `TerminateResources` and `ForceTerminate` are accepted: no resources or environment groups exist.
- At most 200 environments that are not terminated exist per Region (the quota in the [Elastic Beanstalk endpoints and quotas page](https://docs.aws.amazon.com/general/latest/gr/elasticbeanstalk.html)); more fails with `TooManyEnvironmentsException`.
- DescribeEnvironments filters by ApplicationName, VersionLabel, EnvironmentIds and EnvironmentNames; unknown names select nothing, and an empty EnvironmentIds or EnvironmentNames list filters nothing, as if the member were absent. `IncludedDeletedBackTo` has an effect only with `IncludeDeleted` true and is otherwise ignored. Without `MaxRecords` every match is returned; otherwise `NextToken` continues, and a token replayed with other filters fails with `InvalidParameterValue`.
- DescribeEvents returns at most 1000 events per response with `NextToken`, covers the last six weeks and never shows an event before the time it happens. Filters: ApplicationName, VersionLabel, EnvironmentId, EnvironmentName, Severity (that level and above), StartTime, EndTime. `TemplateName`, `PlatformArn` and `RequestId` are refused and events carry no `RequestId`. Event messages are written by the simulator. Creating or changing applications and versions records no events.

## Configuration

The simulator has no platform catalog. Every environment and template serves the same option set, whose names, defaults and valid values come from the Developer Guide page [General options for all environments](https://docs.aws.amazon.com/elasticbeanstalk/latest/dg/command-options-general.html):

| Namespace | Option | Default | Valid values |
| --- | --- | --- | --- |
| `aws:autoscaling:asg` | `MinSize` | 1 | 0 to 10000 |
| `aws:autoscaling:asg` | `MaxSize` | 4 | 0 to 10000 |
| `aws:elasticbeanstalk:command` | `DeploymentPolicy` | AllAtOnce | AllAtOnce, Rolling, RollingWithAdditionalBatch, Immutable, TrafficSplitting |
| `aws:elasticbeanstalk:command` | `Timeout` | 600 | 1 to 3600 |
| `aws:elasticbeanstalk:command` | `IgnoreHealthCheck` | false | true, false |
| `aws:elasticbeanstalk:environment` | `EnvironmentType` | LoadBalanced | SingleInstance, LoadBalanced |
| `aws:elasticbeanstalk:application:environment` | any property name | none | a property value |

- Any other namespace or option fails with `InvalidParameterValue` and the message "Invalid option specification (Namespace: '...', OptionName: '...'): Unknown configuration setting.", whose wording follows what users of the real service report. The real service's error code for this case was not verified; `InvalidParameterValue` is the common error the [Common Errors](https://docs.aws.amazon.com/elasticbeanstalk/latest/api/CommonErrors.html) page lists for an invalid value. A value outside its range or list, a number that is not 1 to 5 decimal digits without a sign, `ResourceName` (the simulator serves no time-based scaling option), a setting without `Value` and an `OptionsToRemove` element with `Value` fail the same way, and the request changes nothing.
- Environment properties follow the [environment property limits](https://docs.aws.amazon.com/elasticbeanstalk/latest/dg/environments-cfg-softwaresettings.html): keys contain alphanumeric characters and `_ . : / + \ - @`, values alphanumeric characters, white space and `_ . : / = + \ - @ ' "`. The simulator reads "alphanumeric" as ASCII letters and digits and "white space" as the space character, so tabs, newlines and NUL are refused. Keys that differ only by case are one property: setting `foo` replaces `FOO`. The `key=value` strings of all properties of one configuration total at most 4096 bytes.
- Rules the page does not state are not evaluated, for example MinSize not above MaxSize or TrafficSplitting needing a load balancer.
- `OptionsToRemove` removes properties and returns general options to their defaults; removals apply before `OptionSettings`, and a later setting of the same option in one request wins. The model says only user-defined options can be removed; the simulator also accepts general options and resets them, and does not refuse the removal of a property that is not set.
- Settings are never applied to anything. CreateEnvironment stores them as the environment's configuration. UpdateEnvironment validates the change (the template must belong to the environment's application) and then deploys it in a deployment that fails, so the stored configuration of an environment never changes after creation.

Configuration templates:

- `TemplateName` is 1 to 100 characters without a forward slash (the ARN `arn:aws:elasticbeanstalk:region:account:configurationtemplate/application/template` would be ambiguous), unique per application. At most 2000 templates exist per Region, the Configuration templates quota of the [endpoints and quotas page](https://docs.aws.amazon.com/general/latest/gr/elasticbeanstalk.html); more fails with `TooManyConfigurationTemplatesException`.
- CreateConfigurationTemplate needs exactly one of `SolutionStackName`, `PlatformArn`, `SourceConfiguration` (a template of this or another application of the Region) and `EnvironmentId` (an environment of the Region that is not terminated). The reference says one of them is required and that `PlatformArn` excludes `SolutionStackName`, but names no error: the simulator answers `MissingRequiredParameter` when none is given and `InvalidParameterCombination` when more than one is given, and does not combine a source with a platform. The source's platform and settings are copied, then `OptionSettings` apply.
- UpdateConfigurationTemplate changes `Description` and the settings. DeleteConfigurationTemplate deletes the template; environments launched from it keep their copy, as the API reference states. DeleteApplication deletes the application's templates.
- A missing application, template or environment fails with `InvalidParameterValue`, as the reference states for UpdateConfigurationTemplate.
- DescribeApplications lists each application's template names in `ConfigurationTemplates`, in creation order.

DescribeConfigurationSettings needs `ApplicationName` and exactly one of `TemplateName` and `EnvironmentName`; otherwise it fails with `MissingRequiredParameter` or `InvalidParameterCombination`, as the model documents. It returns one configuration set that lists every served option with its value, default or set, and then the environment properties. `DeploymentStatus` is never reported: no configuration is deployed to a running environment and no draft configuration exists.

DescribeConfigurationOptions needs exactly one of `TemplateName` (with `ApplicationName`), `EnvironmentName`, `SolutionStackName` and `PlatformArn` (the simulator's rule; the reference states none). It returns the served options with `DefaultValue`, `ValueType` Scalar, `ValueOptions` or `MinValue` and `MaxValue` (the inclusive bounds of the page above), and the properties of the named template or environment as `UserDefined` options. `ChangeSeverity` is not reported, because the page above does not state it per option. `Options` filters by namespace and option name.

## Deleting applications and versions

DeleteApplication fails with `OperationInProgressFailure` while any environment is not terminated, unless `TerminateEnvByForce` is true; then the environments, their events and the application's configuration templates are removed at once, in that Region only, instead of being terminated in steps. DeleteApplicationVersion fails with `OperationInProgressFailure` while an environment that is not terminated is deployed with the version. The error code is the only fitting one the pinned model declares for these operations; the exact text of the real service was not verified.

## IAM

Each operation checks its own `elasticbeanstalk:` action and no other, as listed in the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/elasticbeanstalk/elasticbeanstalk.json): CreateEnvironment on `arn:aws:elasticbeanstalk:region:account:environment/application/environment`, UpdateEnvironment and TerminateEnvironment on the stored environment's ARN, and DescribeEnvironments on `environment/application/*` (`environment/*/*` without an application filter), and DescribeEvents on `environment/application/environment`, `environment/application/*`, `environment/*/environment` or `environment/*/*` according to which of ApplicationName and EnvironmentName the request names. CreateConfigurationTemplate, UpdateConfigurationTemplate and DeleteConfigurationTemplate check `configurationtemplate/application/template`; DescribeConfigurationSettings checks that template ARN or the environment ARN; DescribeConfigurationOptions checks the template ARN, the environment ARN (`environment/*/environment` without ApplicationName), `arn:aws:elasticbeanstalk:region::solutionstack/name` or the platform ARN given. The reference lists no dependent actions for these operations, and reading a source template or environment needs no further action. Authorization precedes any answer that discloses whether an environment, application or version exists, and a refused request changes nothing. Condition keys such as `elasticbeanstalk:FromApplicationVersion` and `elasticbeanstalk:FromConfigurationTemplate` are not evaluated. A denied request answers HTTP 403 `AccessDenied`, the Query protocol's common denial; `InsufficientPrivilegesException`, which several operations model, is about the account's privileges for other services, not the caller's policy.

## Console and verification

Open **AWS service catalog**, select **AWS Elastic Beanstalk**: the environments panel lists environments (following `NextToken`), shows the events and the configuration of the selected one, creates, updates and terminates environments and says that launches fail. The configuration templates panel lists the templates of every application (through DescribeApplications), shows the settings of the selected one, sets, resets and removes options, creates templates from a solution stack or another template and deletes them. `test/e2e/beanstalk_environments.py` drives the same workflow, including configuration templates, option settings and a failed configuration deployment, with boto3 against the built binary, including a restart; it waits for real time and is run by hand, no CI step runs it. `test/e2e/catalog_fixtures/elasticbeanstalk.json` runs in the catalog fixture check. The finite model `formal/BeanstalkEnvironmentDeployments.tla` checks the lifecycle rules above, including that each failure or completion event is recorded exactly one window after its request, that an accepted request records only its start event and that one outcome event, and that the status leaves Launching, Updating or Terminating exactly when that outcome event becomes due, with eighteen mutants, each of which edits an action and is caught by the invariant it targets; it is bounded model checking, not a proof of the implementation. The finite model `formal/BeanstalkConfigurationTemplates.tla` checks the configuration rules: the Region's template limit, that stored templates hold only valid option sets, that refused or denied requests change nothing, that an environment keeps the settings it was created with while its configuration updates fail and its template changes or is deleted, and that one Region's requests never change another's templates, with ten mutants, each of which edits an action and is caught by the invariant it targets; it is also bounded model checking, not a proof.

Not implemented: ValidateConfigurationSettings, draft configurations (DeleteEnvironmentConfiguration), platform-specific options, platforms, managed actions, environment health and instance reports, DNS names, swapping, rebuilding, aborting an update, tag changes after creation, and any real deployment.
