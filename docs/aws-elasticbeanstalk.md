# AWS Elastic Beanstalk

Applications and application versions are stored records. Environments add a deployment lifecycle that **always fails**: the simulator runs no instance, load balancer or platform, so no application version is ever deployed. Each team runs its own process, SQLite database and token authority. All operations use the Elastic Beanstalk Query protocol (version 2010-12-01) and are separate per Region.

## Operations

| Operations | Behaviour |
| --- | --- |
| CreateApplication, DescribeApplications, UpdateApplication, UpdateApplicationResourceLifecycle, DeleteApplication | Stored records. Lifecycle rules are stored and returned but never applied. |
| CreateApplicationVersion, DescribeApplicationVersions, UpdateApplicationVersion, DeleteApplicationVersion | A version has no source bundle; requests that carry a source or ask for a build are refused. |
| CreateEnvironment | Stores the environment as `Launching` with Health `Grey`. |
| DescribeEnvironments | Lists environments (oldest first) with the status the engine clock implies. |
| UpdateEnvironment | Changes the description at once; a `VersionLabel` starts a deployment that fails. |
| TerminateEnvironment | `Terminating`, then `Terminated`. |
| DescribeEvents | Events of environments, newest first. |
| ListTagsForResource | Tags set at creation, for applications, versions and environments. |

Every other official operation, for example CreateConfigurationTemplate, DescribeConfigurationSettings, DescribeEnvironmentHealth, RebuildEnvironment, SwapEnvironmentCNAMEs, AbortEnvironmentUpdate and UpdateTagsForResource, returns HTTP 501 `UnknownOperationException`.

## Environment lifecycle

The simulator keeps no background task. The latest operation and its start time are stored, and the status is computed on every read from the engine clock. A deployment window is 10 seconds; this length is the simulator's own choice, not an AWS value.

| Request | Inside the window | After the window |
| --- | --- | --- |
| CreateEnvironment | Launching, Health Grey | Ready, Health Red, ERROR event "Failed to launch environment" |
| UpdateEnvironment with VersionLabel | Updating, Health Grey, previous VersionLabel | Ready, Health Red, previous VersionLabel kept, ERROR event naming the version that could not be deployed |
| UpdateEnvironment with Description only | Applied at once, no deployment | |
| TerminateEnvironment | Terminating, Health Grey | Terminated, Health Grey |

Red is the documented colour of an environment that is not responsive. The simulator never reports Green or Yellow, and never reports HealthStatus. A second update or a second period after the first behaves like the first. Terminated environments are hidden unless `IncludeDeleted` is true; `IncludedDeletedBackTo` compares with the time the termination completed. A terminated environment keeps its name reserved inside its application.

UpdateEnvironment and TerminateEnvironment need Status `Ready`; otherwise they fail with `InvalidParameterValue` and the message "Environment named X is in an invalid state for this operation. Must be Ready." That state rule, its text and its code follow the behaviour of the real service as remembered by the author; they are **not** stated in the pinned API model and were not checked against the real service. The `InvalidParameterValue` answers for a duplicate environment name (CreateEnvironment.EnvironmentName) and for an environment that does not exist in UpdateEnvironment (EnvironmentId and EnvironmentName) are the ones the member documentation of the pinned model states. The same answer for a missing environment in TerminateEnvironment is **not** stated by the model and was not verified. An empty EnvironmentId names nothing and counts as absent; an empty EnvironmentName breaks the 4 to 40 character length rule of the pinned model and fails with `InvalidParameterValue`. UpdateEnvironment or TerminateEnvironment without EnvironmentId and EnvironmentName fails with `MissingRequiredParameter`, as the member documentation says.

## Input rules

- CreateEnvironment needs `ApplicationName`, `EnvironmentName` (4 to 40 letters, digits and hyphens, not starting or ending with a hyphen; unique among the Region's environments that are not terminated) and exactly one of `SolutionStackName` and `PlatformArn`. Both are stored as given: there is no platform catalog, so neither is validated against one. `VersionLabel` must name an existing version of the application.
- `Tier` accepts WebServer/Standard (default) and Worker/SQS/HTTP, and cannot change. `Tier.Version` is refused.
- Refused because the simulator has nothing to apply them to: `TemplateName`, `GroupName`, `CNAMEPrefix`, `OptionSettings`, `OptionsToRemove`, `OperationsRole` on create, and `TemplateName`, `SolutionStackName`, `PlatformArn`, `GroupName`, `OptionSettings`, `OptionsToRemove` on update. Environments therefore report no CNAME, EndpointURL, Resources, EnvironmentLinks, HealthStatus or OperationsRole, and `AbortableOperationInProgress` is always false.
- `TerminateResources` and `ForceTerminate` are accepted: no resources or environment groups exist.
- At most 200 environments that are not terminated exist per Region (the quota in the [Elastic Beanstalk endpoints and quotas page](https://docs.aws.amazon.com/general/latest/gr/elasticbeanstalk.html)); more fails with `TooManyEnvironmentsException`.
- DescribeEnvironments filters by ApplicationName, VersionLabel, EnvironmentIds and EnvironmentNames; unknown names select nothing, and an empty EnvironmentIds or EnvironmentNames list filters nothing, as if the member were absent. `IncludedDeletedBackTo` has an effect only with `IncludeDeleted` true and is otherwise ignored. Without `MaxRecords` every match is returned; otherwise `NextToken` continues, and a token replayed with other filters fails with `InvalidParameterValue`.
- DescribeEvents returns at most 1000 events per response with `NextToken`, covers the last six weeks and never shows an event before the time it happens. Filters: ApplicationName, VersionLabel, EnvironmentId, EnvironmentName, Severity (that level and above), StartTime, EndTime. `TemplateName`, `PlatformArn` and `RequestId` are refused and events carry no `RequestId`. Event messages are written by the simulator. Creating or changing applications and versions records no events.

## Deleting applications and versions

DeleteApplication fails with `OperationInProgressFailure` while any environment is not terminated, unless `TerminateEnvByForce` is true; then the environments and their events are removed at once, in that Region only, instead of being terminated in steps. DeleteApplicationVersion fails with `OperationInProgressFailure` while an environment that is not terminated is deployed with the version. The error code is the only fitting one the pinned model declares for these operations; the exact text of the real service was not verified.

## IAM

Each operation checks its own `elasticbeanstalk:` action and no other, as listed in the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/elasticbeanstalk/elasticbeanstalk.json): CreateEnvironment on `arn:aws:elasticbeanstalk:region:account:environment/application/environment`, UpdateEnvironment and TerminateEnvironment on the stored environment's ARN, and DescribeEnvironments on `environment/application/*` (`environment/*/*` without an application filter), and DescribeEvents on `environment/application/environment`, `environment/application/*`, `environment/*/environment` or `environment/*/*` according to which of ApplicationName and EnvironmentName the request names. Authorization precedes any answer that discloses whether an environment, application or version exists, and a refused request changes nothing. Condition keys such as `elasticbeanstalk:FromApplicationVersion` are not evaluated.

## Console and verification

Open **AWS service catalog**, select **AWS Elastic Beanstalk**: the environments panel lists environments (following `NextToken`), shows the events of the selected one, creates, updates and terminates environments and says that launches fail. `test/e2e/beanstalk_environments.py` drives the same workflow with boto3 against the built binary, including a restart; it waits for real time and is run by hand, no CI step runs it. `test/e2e/catalog_fixtures/elasticbeanstalk.json` runs in the catalog fixture check. The finite model `formal/BeanstalkEnvironmentDeployments.tla` checks the lifecycle rules above, including that each failure or completion event is recorded exactly one window after its request, that an accepted request records only its start event and that one outcome event, and that the status leaves Launching, Updating or Terminating exactly when that outcome event becomes due, with eighteen mutants, each of which edits an action and is caught by the invariant it targets; it is bounded model checking, not a proof of the implementation.

Not implemented: configuration templates and settings, platforms, managed actions, environment health and instance reports, DNS names, swapping, rebuilding, aborting an update, tag changes after creation, and any real deployment.
