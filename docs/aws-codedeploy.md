# AWS CodeDeploy

The simulator serves CodeDeploy applications, custom deployment configurations, deployment groups and deployments of the EC2/On-Premises (`Server`) compute platform through the official JSON 1.1 protocol (`CodeDeploy_20141006`), from the pinned botocore 1.41.6 model. Each team runs its own process, SQLite database and token authority; state is kept per Region and survives a restart.

**Nothing is deployed.** The simulator matches no Amazon EC2 or on-premises instance to a deployment group, runs no CodeDeploy agent or lifecycle hook, reads no revision from Amazon S3 and assumes no service role. A deployment therefore never succeeds: it ends `Failed` with the error code `NO_INSTANCES` unless it is stopped first. Use the service to exercise the control-plane workflow (create, read, list, stop, failure handling, IAM policies), not to deliver software.

## Operations

20 of the 47 operations of the pinned model are bound. Every other operation of the model answers HTTP 501 `UnknownOperationException`; a name the model does not have answers HTTP 400 `UnknownOperationException`.

| Resource | Operations | Local behaviour |
| --- | --- | --- |
| Application | [CreateApplication](https://docs.aws.amazon.com/codedeploy/latest/APIReference/API_CreateApplication.html), GetApplication, ListApplications, DeleteApplication | Stored record. `Lambda` and `ECS` applications can be created but cannot have deployment groups. DeleteApplication removes the application's deployment groups and deployments, as the user guide page "Delete an application in CodeDeploy" describes. |
| Deployment configuration | CreateDeploymentConfig, GetDeploymentConfig, ListDeploymentConfigs, DeleteDeploymentConfig | Custom configurations only. DeleteDeploymentConfig fails with `DeploymentConfigInUseException` while a deployment group of the Region names the configuration. |
| Deployment group | [CreateDeploymentGroup](https://docs.aws.amazon.com/codedeploy/latest/APIReference/API_CreateDeploymentGroup.html), [GetDeploymentGroup](https://docs.aws.amazon.com/codedeploy/latest/APIReference/API_GetDeploymentGroup.html), [ListDeploymentGroups](https://docs.aws.amazon.com/codedeploy/latest/APIReference/API_ListDeploymentGroups.html), [DeleteDeploymentGroup](https://docs.aws.amazon.com/codedeploy/latest/APIReference/API_DeleteDeploymentGroup.html) | Stored record of a `Server` application. Deleting a group removes its deployments (user guide page "Delete a deployment group with CodeDeploy": "all details associated with that deployment group will also be deleted"). |
| Deployment | [CreateDeployment](https://docs.aws.amazon.com/codedeploy/latest/APIReference/API_CreateDeployment.html), [GetDeployment](https://docs.aws.amazon.com/codedeploy/latest/APIReference/API_GetDeployment.html), [BatchGetDeployments](https://docs.aws.amazon.com/codedeploy/latest/APIReference/API_BatchGetDeployments.html), [ListDeployments](https://docs.aws.amazon.com/codedeploy/latest/APIReference/API_ListDeployments.html), [StopDeployment](https://docs.aws.amazon.com/codedeploy/latest/APIReference/API_StopDeployment.html) | Lifecycle on the engine clock, described below. |
| Tags | TagResource, UntagResource, ListTagsForResource | Applications, deployment configurations and deployment groups, by ARN. |

Not implemented (HTTP 501): UpdateApplication, UpdateDeploymentGroup, BatchGetApplications, BatchGetDeploymentGroups, ContinueDeployment, the application revision operations (RegisterApplicationRevision, GetApplicationRevision, ListApplicationRevisions, BatchGetApplicationRevisions), the deployment target and instance operations, the on-premises instance operations, PutLifecycleEventHookExecutionStatus, the GitHub token operations and DeleteResourcesByExternalId.

## Deployment lifecycle

| Time since CreateDeployment (engine clock) | `status` | Reported |
| --- | --- | --- |
| under 2 seconds | `Created` | `createTime` |
| 2 seconds to under 10 seconds | `InProgress` | `startTime` (creation + 2 s) |
| 10 seconds or more | `Failed` | `completeTime` (creation + 10 s), `errorInformation.code` `NO_INSTANCES` |
| after StopDeployment, at any later time | `Stopped` | `completeTime` (the stop time), `startTime` only if the stop came 2 seconds or more after creation, no `errorInformation` |

- The two durations are the simulator's choice; AWS documents no timing. The status is computed when it is read; there is no background task, and a restart does not change it.
- `NO_INSTANCES` is the documented [error code](https://docs.aws.amazon.com/codedeploy/latest/userguide/error-codes.html) (API reference, ErrorInformation: "No instances were specified, or no instances can be found"). The message text is written by the simulator.
- `Queued`, `Baking`, `Ready` and `Succeeded` never occur. `deploymentOverview` is all zeros, `creator` is `user`, `computePlatform` is `Server`.
- StopDeployment takes effect at once and answers `status` `Succeeded` (the documented value for a stop that was successful) without a `statusMessage`. A deployment that is already `Failed` or `Stopped` answers `DeploymentAlreadyCompletedException`.
- A deployment group runs one deployment at a time and a Region 1,300 (the quotas "Concurrent deployments per deployment group" and "Concurrent deployments per account" of the user guide page "CodeDeploy quotas"). A further CreateDeployment answers `DeploymentLimitExceededException`; that this is the error AWS returns for the per-group quota was not verified, and the message is the simulator's.

### Rollback state

The user guide page "Redeploy and roll back a deployment with CodeDeploy" says that an automatic rollback deploys "the last known good version of an application revision" as a new deployment. In the simulator no deployment ever succeeds, so there is never a last known good revision, and a rollback never creates a deployment. What is recorded is deterministic:

| Deployment ends | Rollback is requested when | `rollbackInfo` |
| --- | --- | --- |
| `Failed` | the automatic rollback configuration is enabled and lists `DEPLOYMENT_FAILURE` | `rollbackMessage` only |
| `Stopped` | StopDeployment sent `autoRollbackEnabled` true, or sent no `autoRollbackEnabled` while the configuration is enabled and lists `DEPLOYMENT_STOP_ON_REQUEST` | `rollbackMessage` only |
| otherwise | | absent |

The configuration is the `autoRollbackConfiguration` of the CreateDeployment request or, without one, the deployment group's at the time the deployment was created. `autoRollbackEnabled` false overrides the configuration; this precedence is the simulator's reading of the member and was not verified against AWS. The `rollbackMessage` says that the deployment cannot be rolled back (the API reference describes the member as stating, for example, "whether the deployment can't be rolled back"); its text is the simulator's. `rollbackDeploymentId` and `rollbackTriggeringDeploymentId` are never set. `DEPLOYMENT_STOP_ON_ALARM` is stored and never fires, because no alarm is polled.

## Input rules

CreateDeploymentGroup:

- `serviceRoleArn` must have the form `arn:aws:iam::<12 digits>:role/<name>` (`InvalidRoleException`). The role is not looked up in the native IAM service and is never assumed.
- `deploymentConfigName` defaults to `CodeDeployDefault.OneAtATime` (documented default). It must be one of the three predefined EC2/on-premises configurations of the user guide page "Working with deployment configurations in CodeDeploy" (`CodeDeployDefault.AllAtOnce`, `CodeDeployDefault.HalfAtATime`, `CodeDeployDefault.OneAtATime`) or a stored `Server` configuration of the Region; otherwise `DeploymentConfigDoesNotExistException`, or `InvalidDeploymentConfigNameException` for a stored `Lambda` or `ECS` configuration and for any other `CodeDeployDefault.` name. The simulator does not know the predefined Lambda and ECS configurations (for example `CodeDeployDefault.LambdaAllAtOnce`), so it cannot tell them from a name that does not exist. Predefined configurations are accepted by name only: GetDeploymentConfig and ListDeploymentConfigs do not serve them.
- Stored and returned, never applied: `ec2TagFilters`, `onPremisesInstanceTagFilters`, `ec2TagSet`, `onPremisesTagSet`, `autoRollbackConfiguration`, `outdatedInstancesStrategy`, `terminationHookEnabled` false, and a `deploymentStyle` of `IN_PLACE` and `WITHOUT_TRAFFIC_CONTROL`. A member that was not sent is not reported (GetDeploymentGroup invents no default other than the configuration name and `computePlatform`).
- Refused, because their effect needs something the simulator does not have: `autoScalingGroups` (`InvalidAutoScalingGroupException`), `triggerConfigurations` (`InvalidTriggerConfigException`), `alarmConfiguration` (`InvalidAlarmConfigException`), `blueGreenDeploymentConfiguration` (`InvalidBlueGreenDeploymentConfigurationException`), `loadBalancerInfo` (`InvalidLoadBalancerInfoException`), `ecsServices` (`InvalidECSServiceException`), `terminationHookEnabled` true (`InvalidInputException`), a `BLUE_GREEN` or `WITH_TRAFFIC_CONTROL` `deploymentStyle` (`InvalidDeploymentStyleException`), and an application that is not of the `Server` platform (`InvalidInputException`).
- Modeled rules: tag filters and a tag set in the same call (`InvalidEC2TagCombinationException`, `InvalidOnPremisesTagCombinationException`), more than 3 tag groups (`TagSetListLimitExceededException`), an enabled `autoRollbackConfiguration` without events (`InvalidAutoRollbackConfigException`).
- Each filter list holds at most 10 filters. The quota page lists "Tags in a deployment group: 10"; applying it to each list, and the error codes `InvalidEC2TagException`, `InvalidTagException` and `InvalidInputException`, are the simulator's choice. The `Key`, `Value` and `Type` of a filter are not checked against each other.
- `tags`: distinct keys of 1 to 128 characters, values of at most 256 characters (the quota page's "Size of tag key" and "Size of tag value", counted in Unicode characters, not bytes), at most 50 per resource (a simulator limit); otherwise `InvalidTagsToAddException`. CreateApplication and TagResource, on every taggable ARN, apply the same rules to the tags they are sent. A key that begins with `aws:` is stored, here and by CreateApplication and TagResource; whether CodeDeploy refuses such keys, and with which error, was not verified.
- A deployment group name, and the name of an application that gets deployment groups, cannot contain a forward slash, an asterisk or a question mark (`InvalidDeploymentGroupNameException`, `InvalidApplicationNameException`). This is a simulator rule: it keeps the ARN `deploymentgroup:<application>/<group>` unambiguous and keeps a name from acting as a wildcard when a policy resource is matched. Every deployment group and deployment operation that takes these names applies it before authorization; the application operations do not. The API reference states no character set for either name (only "specified in an invalid format"), so other characters, including `:`, `#` and non-ASCII letters, are accepted and AWS's own rule is unverified.

CreateDeployment:

- `deploymentGroupName` (`DeploymentGroupNameRequiredException`) and `revision` (`RevisionRequiredException`) are required.
- `revision` must be `revisionType` `S3` with an `s3Location` and no other location: `bucket` of 1 to 63 characters, `key` of 1 to 1,024 characters, `version` and `eTag` of at most 1,024 characters (simulator bounds, counted in Unicode characters). The bucket name is not checked against the Amazon S3 naming rules, so a name S3 would refuse, such as one with uppercase letters or spaces, is stored. The object is not read and not checked against the native S3 service. `GitHub` revisions need a GitHub connection, which does not exist; `String` and `AppSpecContent` revisions belong to Lambda and ECS deployments. All of these answer `InvalidRevisionException`.
- `deploymentConfigName` overrides the group's configuration under the same rules as above.
- `description` holds at most 4,096 bytes (`DescriptionTooLongException`; a simulator bound, AWS's limit was not found in the API reference).
- `ignoreApplicationStopFailures`, `updateOutdatedInstancesOnly` and `fileExistsBehavior` are stored and returned (false, false and the documented default `DISALLOW` when omitted) and have no effect.
- `targetInstances` (`InvalidTargetInstancesException`) and `overrideAlarmConfiguration` (`InvalidAlarmConfigException`) are refused.

Reads and lists:

- A deployment ID is `d-` and nine uppercase base-36 digits of a counter (for example `d-00000000C`); it is not random. Another form answers `InvalidDeploymentIdException`.
- ListDeployments needs `applicationName` and `deploymentGroupName` together or neither (model documentation), returns newest first (a simulator choice), filters by `includeOnlyStatuses` at the engine clock and by `createTimeRange` with inclusive bounds in milliseconds (`InvalidTimeRangeException` when `start` is after `end`), and returns nothing for any `externalId`.
- ListDeploymentGroups and ListDeployments return up to 100 items per page (a simulator choice; the operations have no limit member) with a `nextToken` bound to the operation, the Region and the filters; another token answers `InvalidNextTokenException`.
- BatchGetDeployments takes 1 to 25 IDs (documented maximum; `DeploymentIdRequiredException`, `BatchLimitExceededException`) and omits IDs that do not exist, because the operation models no not-found error.
- DeleteDeploymentGroup succeeds for a missing group or application for the same reason, and answers an empty `hooksNotCleanedUp`. Neither inference was verified against AWS.
- A missing required member that the official input shape declares (for example `deploymentId`), and a value outside a modeled enum (for example an unknown status in `includeOnlyStatuses`, for which AWS models `InvalidDeploymentStatusException`), are refused before the handler with `ValidationException` or the operation's `InvalidInputException`, not with the more specific exception the operation models.

## Quotas

From the user guide page "CodeDeploy quotas": 1,000 applications per Region ("Applications associated per account per region"), 1,000 deployment groups per application ("Deployment groups associated with a single application"), 50 custom deployment configurations per Region ("Custom deployment configurations per account"), 1 concurrent deployment per deployment group, 1,300 concurrent deployments per Region ("Concurrent deployments per account"), 10 tags in a deployment group, a deployment group name of 100 characters, tag keys of 128 and tag values of 256 characters. The limit of 3 tag groups is not on that page: it comes from `TagSetListLimitExceededException` in the Errors section of the API reference page CreateDeploymentGroup. The limit of 25 IDs for BatchGetDeployments comes from that operation's API reference page. Quota increases are not modeled. Deployments are kept until their deployment group or application is deleted; there is no other retention bound, so creating deployments grows the database.

## Authorization

The actions per operation follow the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/codedeploy/codedeploy.json). A denied call discloses nothing and changes nothing. `AccessDeniedException` is HTTP 403 (API reference page "Common Error Types").

| Operation | Checks |
| --- | --- |
| CreateApplication | `codedeploy:CreateApplication` on the application ARN; `codedeploy:TagResource` on it when tags are sent |
| CreateDeploymentGroup | `codedeploy:CreateDeploymentGroup` on `arn:aws:codedeploy:<region>:<account>:deploymentgroup:<application>/<group>`; `iam:PassRole` on `serviceRoleArn`; `codedeploy:TagResource` on the group ARN when tags are sent |
| GetDeploymentGroup, DeleteDeploymentGroup | the action on the deployment group ARN |
| ListDeploymentGroups | `codedeploy:ListDeploymentGroups` on the application ARN |
| CreateDeployment | `codedeploy:CreateDeployment` on the deployment group ARN; `codedeploy:GetDeploymentConfig` on the deployment configuration ARN; `codedeploy:GetApplicationRevision` and `codedeploy:RegisterApplicationRevision` on the application ARN |
| GetDeployment, BatchGetDeployments | the action on the deployment group ARN of each deployment; for an ID that does not exist, on `arn:aws:codedeploy:<region>:<account>:deploymentgroup:*` |
| ListDeployments | `codedeploy:ListDeployments` on the deployment group ARN, or on `*` without a group |
| StopDeployment | `codedeploy:StopDeployment` on `*` (the reference lists no resource type) |

Differences from AWS:

- The user guide's permissions reference says CreateDeployment needs "GetApplicationRevision or RegisterApplicationRevision permissions for the application revision". The simulator keeps no revision registry and asks for both.
- The reference lists `codedeploy:UpdateDeploymentGroup` for CreateDeployment; the user guide ties it to `overrideAlarmConfiguration`, which the simulator refuses, so it is never checked. The reference lists `codedeploy:CreateCloudFormationDeployment` for StopDeployment; the simulator has no CloudFormation deployments and does not check it.
- The `iam:PassedToService` condition of `iam:PassRole` and the tag condition keys are not evaluated.
- StopDeployment is authorized on `*`, following the service authorization reference, which lists no resource type for it. The user guide's permissions reference lists the deployment group ARN for StopDeployment; the simulator does not follow it, so a policy that allows `codedeploy:StopDeployment` only on a deployment group ARN does not allow the call here.
- A caller limited to some deployment groups gets `AccessDeniedException`, not `DeploymentDoesNotExistException`, for an unknown deployment ID, and BatchGetDeployments fails as a whole when one ID is refused.

## Console and API reference

Open **AWS service catalog** and select **AWS CodeDeploy**. The **Deployment groups** panel lists the groups of an application (ListDeploymentGroups, following every `nextToken`), creates and deletes a group, lists the deployments of the selected group page by page (ListDeployments and BatchGetDeployments), creates a deployment from an S3 location and stops a deployment with or without a rollback request. Each section keeps its own error, and a load started for an earlier selection is aborted. The status is read when the list is loaded; use the refresh button to see a deployment move from `Created` to `Failed`. Applications and deployment configurations are managed in the generic tabs below the panel. The API reference serves the same 20 operations against the same state.

## Evidence and limits of the evidence

- Go tests: `internal/aws/catalog/codedeploy_test.go` (wire shapes, refusals without side effects, the clock, rollback state, quotas, pagination tokens, Region isolation, restart, rows of the previous release, damaged rows, storage faults, concurrent calls, IAM allow, implicit and explicit deny for every check).
- SDK: `test/e2e/catalog_fixtures/codedeploy.json` runs with `test/e2e/aws_catalog_fixtures.py`. `test/e2e/codedeploy_deployments.py` drives the deployment workflow with boto3 across a restart and reads the deployments in the console and through the API reference; the `service-scripts` job of a manual CI run starts it.
- Finite model: `formal/CodeDeployDeployments.tla` checks, for two groups, two deployments and a four-step clock, that a refused call changes nothing, that a group has at most one deployment that is not completed, that deleting a group removes its deployments, that a completed deployment keeps its status and that a stop records the rollback flag. It is bounded model checking of an abstraction, not a proof of the Go code.
- Not verified against a real AWS account: every statement above that is marked as the simulator's choice, reading or inference.

## Official pages of the operations

Official pages of the bound operations that the sections above do not link:

[CreateDeploymentConfig](https://docs.aws.amazon.com/codedeploy/latest/APIReference/API_CreateDeploymentConfig.html), [DeleteApplication](https://docs.aws.amazon.com/codedeploy/latest/APIReference/API_DeleteApplication.html), [DeleteDeploymentConfig](https://docs.aws.amazon.com/codedeploy/latest/APIReference/API_DeleteDeploymentConfig.html), [GetApplication](https://docs.aws.amazon.com/codedeploy/latest/APIReference/API_GetApplication.html), [GetDeploymentConfig](https://docs.aws.amazon.com/codedeploy/latest/APIReference/API_GetDeploymentConfig.html), [ListApplications](https://docs.aws.amazon.com/codedeploy/latest/APIReference/API_ListApplications.html), [ListDeploymentConfigs](https://docs.aws.amazon.com/codedeploy/latest/APIReference/API_ListDeploymentConfigs.html), [ListTagsForResource](https://docs.aws.amazon.com/codedeploy/latest/APIReference/API_ListTagsForResource.html), [TagResource](https://docs.aws.amazon.com/codedeploy/latest/APIReference/API_TagResource.html), [UntagResource](https://docs.aws.amazon.com/codedeploy/latest/APIReference/API_UntagResource.html).
