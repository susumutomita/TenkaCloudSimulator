# Amazon EC2 Auto Scaling

Launch configurations, Auto Scaling groups and simple and step scaling policies are stored records. **No instance is ever launched, terminated or replaced.** A group keeps its sizes, and the one capacity transition the simulator applies is a change of `DesiredCapacity` inside `MinSize` and `MaxSize`, followed by a cooldown that is evaluated against the engine clock. A group therefore always reports an empty `Instances` list, whatever its desired capacity. Each team runs its own process, SQLite database and token authority. All operations use the Auto Scaling Query protocol (version 2011-01-01) and are separate per Region.

Sources: the pinned botocore 1.41.6 model `autoscaling/2011-01-01`, the service authorization reference (its [JSON form](https://servicereference.us-east-1.amazonaws.com/v1/autoscaling/autoscaling.json) for resources and condition keys, its actions table for the actions each operation needs) and the AWS pages linked below, read on 2026-12-10 and 2026-12-11. Where a rule of the real service could not be checked on those pages, this page says so.

## Operations

| Operation | Behaviour | IAM action and resource |
| --- | --- | --- |
| [CreateLaunchConfiguration](https://docs.aws.amazon.com/autoscaling/ec2/APIReference/API_CreateLaunchConfiguration.html), [DescribeLaunchConfigurations](https://docs.aws.amazon.com/autoscaling/ec2/APIReference/API_DescribeLaunchConfigurations.html), [DeleteLaunchConfiguration](https://docs.aws.amazon.com/autoscaling/ec2/APIReference/API_DeleteLaunchConfiguration.html) | Stored configuration, unchanged from the previous release. Deletion now fails with `ResourceInUse` while a group of the Region references the launch configuration. | The operation's own `autoscaling:` action, as in the previous release |
| [CreateAutoScalingGroup](https://docs.aws.amazon.com/autoscaling/ec2/APIReference/API_CreateAutoScalingGroup.html) | Stores a group that references an existing launch configuration. | `autoscaling:CreateAutoScalingGroup`, and `autoscaling:CreateOrUpdateTags` when tags are sent, on `arn:aws:autoscaling:region:account:autoScalingGroup:*:autoScalingGroupName/name` |
| [DescribeAutoScalingGroups](https://docs.aws.amazon.com/autoscaling/ec2/APIReference/API_DescribeAutoScalingGroups.html) | Lists groups, oldest first, by name and tag filters, 50 per page by default. | `autoscaling:DescribeAutoScalingGroups` on `*` |
| [UpdateAutoScalingGroup](https://docs.aws.amazon.com/autoscaling/ec2/APIReference/API_UpdateAutoScalingGroup.html) | Changes the members it names; new limits may move `DesiredCapacity`. | `autoscaling:UpdateAutoScalingGroup` on the group ARN |
| [DeleteAutoScalingGroup](https://docs.aws.amazon.com/autoscaling/ec2/APIReference/API_DeleteAutoScalingGroup.html) | Deletes the group and its scaling policies. | `autoscaling:DeleteAutoScalingGroup` on the group ARN |
| [SetDesiredCapacity](https://docs.aws.amazon.com/autoscaling/ec2/APIReference/API_SetDesiredCapacity.html) | Sets `DesiredCapacity` inside the limits. | `autoscaling:SetDesiredCapacity` on the group ARN |
| [PutScalingPolicy](https://docs.aws.amazon.com/autoscaling/ec2/APIReference/API_PutScalingPolicy.html) | Creates or replaces a `SimpleScaling` or `StepScaling` policy. | `autoscaling:PutScalingPolicy` on the group ARN |
| [DescribePolicies](https://docs.aws.amazon.com/autoscaling/ec2/APIReference/API_DescribePolicies.html) | Lists policies, oldest first, by group, name and type. | `autoscaling:DescribePolicies` on `*` |
| [DeletePolicy](https://docs.aws.amazon.com/autoscaling/ec2/APIReference/API_DeletePolicy.html) | Deletes one policy by name or ARN. | `autoscaling:DeletePolicy` on the group ARN |
| [ExecutePolicy](https://docs.aws.amazon.com/autoscaling/ec2/APIReference/API_ExecutePolicy.html) | Applies the policy's adjustment to `DesiredCapacity`, held at the limits. | `autoscaling:ExecutePolicy` on the group ARN |

These are 12 of the 66 operations of the pinned model. The other 54, among them CreateOrUpdateTags, DeleteTags, DescribeTags, DescribeScalingActivities, DescribeAccountLimits, DescribeAdjustmentTypes, PutScheduledUpdateGroupAction, PutLifecycleHook, PutWarmPool, AttachInstances, SuspendProcesses, StartInstanceRefresh and SetInstanceHealth, return HTTP 501 `UnknownOperationException`.

The [actions table of the service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_autoscaling.html) lists one `autoscaling:` action per operation, with these additions:

| Operation | Further actions the reference lists | Simulator |
| --- | --- | --- |
| CreateAutoScalingGroup | `autoscaling:CreateOrUpdateTags` | Evaluated on the same group ARN when the request carries at least one tag, after `autoscaling:CreateAutoScalingGroup`. A denial stores nothing and discloses nothing. |
| CreateAutoScalingGroup, UpdateAutoScalingGroup | `iam:PassRole` (passed to `autoscaling.amazonaws.com` or `ec2.amazonaws.com`) | **Not evaluated.** The members that pass a role, `LaunchTemplate`, `MixedInstancesPolicy` and `ServiceLinkedRoleARN`, are refused, so no role is passed. |
| CreateLaunchConfiguration | `iam:PassRole` (passed to `ec2.amazonaws.com`) | **Not evaluated.** `IamInstanceProfile` is stored as given; the simulator does not resolve an instance profile to its role. |

The other nine operations have no further action. The group and policy writes use the `autoScalingGroup` resource type (policies have no resource type of their own) and the Describe operations have no resource, so they are evaluated on `*`. For a group that does not exist the ARN is evaluated with `*` in place of the group's identifier, and for a policy name without a group with `*` for both, before the answer says that nothing was found. A refused request changes nothing. Condition keys such as `autoscaling:LaunchConfigurationName`, `autoscaling:MaxSize`, `aws:RequestTag` and `aws:TagKeys` are not evaluated.

## The capacity transition and its cooldown

| Request | Outside `MinSize`..`MaxSize` | Effect |
| --- | --- | --- |
| SetDesiredCapacity | `ValidationError` | `DesiredCapacity` becomes the value |
| UpdateAutoScalingGroup with `DesiredCapacity` | `ValidationError` | `DesiredCapacity` becomes the value |
| UpdateAutoScalingGroup with a new `MinSize` or `MaxSize` only | | `DesiredCapacity` moves to the new bound if it is now outside (stated on the UpdateAutoScalingGroup page) |
| ExecutePolicy | | The result is held at `MinSize` and `MaxSize` ("Set scaling limits for your Auto Scaling group": policies cannot go below the minimum or above the maximum) |

A request that leaves `DesiredCapacity` as it is changes nothing and starts no cooldown.

The [Scaling cooldowns page](https://docs.aws.amazon.com/autoscaling/ec2/userguide/ec2-auto-scaling-scaling-cooldowns.html) says the cooldown takes effect when the last instance finishes launching or terminating. The simulator launches nothing, so it starts the cooldown at the moment `DesiredCapacity` changes; **this start time is the simulator's choice**. The cooldown lasts the `Cooldown` of the simple scaling policy that made the change, or else the group's `DefaultCooldown` at that time (300 seconds by default, as documented). The end time is stored and compared with the engine clock on each request; no background task exists. While it runs:

- SetDesiredCapacity with `HonorCooldown=true` and ExecutePolicy of a simple policy with `HonorCooldown=true` fail with `ScalingActivityInProgress` (HTTP 400).
- Without `HonorCooldown` both are applied, as documented ("By default, Amazon EC2 Auto Scaling does not honor the cooldown period during manual scaling activities").
- A step scaling policy is executed regardless; `HonorCooldown` is refused for it because the reference calls it "Valid only if the policy type is SimpleScaling".

## Groups

- `LaunchConfigurationName` is required and must exist in the Region. `LaunchTemplate`, `MixedInstancesPolicy` and `InstanceId` are refused: the simulator has no launch template and no instance.
- Refused because nothing would apply them: `LoadBalancerNames`, `TargetGroupARNs`, `TrafficSources`, `LifecycleHookSpecificationList`, `ServiceLinkedRoleARN`, `InstanceMaintenancePolicy`, `AvailabilityZoneDistribution`, `AvailabilityZoneImpairmentPolicy`, `SkipZonalShiftValidation`, `CapacityReservationSpecification` and `InstanceLifecyclePolicy`. Groups report no `ServiceLinkedRoleARN`: the real service reports the role `AWSServiceRoleForAutoScaling` and creates it, the simulator creates no role.
- The name follows the documented rule: ASCII characters 33 to 126 and no colon, 1 to 255 characters, unique per Region. A second group of the same name fails with `AlreadyExists`.
- At most 500 groups exist per Region, the default quota of [Quotas for Auto Scaling resources and groups](https://docs.aws.amazon.com/autoscaling/ec2/userguide/ec2-auto-scaling-quotas.html); more fails with `LimitExceeded`. The simulator has no way to raise it.
- `MinSize`, `MaxSize`, `DesiredCapacity`, `DefaultCooldown` and `HealthCheckGracePeriod` are 0 to 2147483647 (the model gives them no range; the bound is the model's 32-bit integer) with `MinSize <= DesiredCapacity <= MaxSize`. `DesiredCapacity` defaults to `MinSize`, `DefaultCooldown` to 300, `HealthCheckGracePeriod` to 0, `HealthCheckType` to `EC2`, `NewInstancesProtectedFromScaleIn` to false.
- `MaxInstanceLifetime` is 0 or at least 86400; 0 clears it. `DefaultInstanceWarmup` is at least 0, and -1 removes a value that was set. An empty `PlacementGroup` in UpdateAutoScalingGroup removes the placement group. These are the documented ways to clear the three members.
- `HealthCheckType` is a comma-separated list of `EC2`, `EBS`, `ELB` and `VPC_LATTICE`; `DesiredCapacityType` is `units`, `vcpu` or `memory-mib`; `TerminationPolicies` holds the documented names or the ARN of a Lambda function alias and is reported as `Default` when it was never set, as in the sample response of the DescribeAutoScalingGroups page. All of them, like `AvailabilityZones`, `VPCZoneIdentifier`, `PlacementGroup`, `CapacityRebalance`, `Context` and `NewInstancesProtectedFromScaleIn`, are stored and reported and have no effect.
- **Not verified:** which combinations of `AvailabilityZones` and `VPCZoneIdentifier` the real service requires. The simulator requires neither, resolves no subnet and reports `AvailabilityZones` as given (an empty list when it was not given).
- DeleteAutoScalingGroup always succeeds for an existing group, with or without `ForceDelete`: the reference requires the force option only for a group that has instances or scaling activities in progress, and a group here has neither. The group's policies are deleted with it, as documented.
- Tags are accepted at creation only. A group has at most 50 tags (`LimitExceeded`), keys and values must not start with `aws:` ([Tag Auto Scaling groups and instances](https://docs.aws.amazon.com/autoscaling/ec2/userguide/ec2-auto-scaling-tagging.html): "Do not use the aws: prefix in your tag names or values"), a key may appear once in a request, and a `ResourceId` or `ResourceType` that does not name the group is refused. The prefix is refused in every combination of upper and lower case (`AWS:`, `Aws:`); that page does not say how the real service treats case, and the simulator follows the wording of other AWS tag references such as the [Amazon ECS Tag type](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/API_Tag.html) ("aws:, AWS:, or any upper or lowercase combination"), **not verified** for Auto Scaling. `PropagateAtLaunch` is stored and reported only when it was given, and is never applied. Tags cannot change later because CreateOrUpdateTags and DeleteTags are not implemented.
- DescribeAutoScalingGroups skips names that do not exist (the model has no not-found fault for it), accepts as many names as `MaxRecords` (50 by default, at most 100, as documented), and filters by `tag-key`, `tag-value` and `tag:<key>`: the values of one filter are alternatives and several filters must all match. `IncludeInstances=false` omits the `Instances` list, which is otherwise present and empty.

## Scaling policies

- `PolicyType` is `SimpleScaling` (the default) or `StepScaling`. `TargetTrackingScaling` and `PredictiveScaling` are refused with `ValidationError`: the simulator has no CloudWatch metric, alarm or forecast to scale on. Nothing but ExecutePolicy runs a policy, and `Alarms` is always empty.
- `AdjustmentType` is required: `ChangeInCapacity`, `ExactCapacity` or `PercentChangeInCapacity`. A simple policy needs `ScalingAdjustment`; a step policy needs 1 to 20 `StepAdjustments` (the documented quota; more fails with `LimitExceeded`). An `ExactCapacity` adjustment must not be negative, as documented.
- Step adjustments follow the rules of the StepAdjustment reference: the ranges can't overlap or have a gap; at most one null lower bound and at most one null upper bound; a null lower bound must exist when any lower bound is negative, and a null upper bound when any upper bound is positive; both bounds can't be null in one step; the upper bound is greater than the lower bound.
- Members the reference calls "Valid only if" or "Not used with any other" policy type are refused for the other type: `StepAdjustments`, `MetricAggregationType` and `EstimatedInstanceWarmup` on a simple policy, `ScalingAdjustment` and `Cooldown` on a step policy. **Not verified:** whether the real service refuses or ignores them. The deprecated `MinAdjustmentStep` is refused. `MetricAggregationType` is `Minimum`, `Maximum` or `Average` and is reported as `Average` when not given ("If the aggregation type is null, the value is treated as Average"). `MinAdjustmentMagnitude` is accepted with every adjustment type and used only with `PercentChangeInCapacity`.
- Simulator choices: `Cooldown`, `EstimatedInstanceWarmup` and `MinAdjustmentMagnitude` must not be negative, adjustments must fit a 32-bit integer, and a `PolicyName` must not start with `arn:`, because ExecutePolicy and DeletePolicy tell a name from an ARN by that prefix.
- Putting an existing name replaces the whole configuration (the user guide asks to "specify all options in the command as you would specify them when creating the policy") and keeps the policy ARN `arn:aws:autoscaling:region:account:scalingPolicy:uuid:autoScalingGroupName/group:policyName/name`. A group has at most 50 policies (the documented quota, `LimitExceeded`); disabled policies count.
- DescribePolicies filters by `AutoScalingGroupName` (an unknown group lists nothing), `PolicyNames` (names only, at most 50, unknown names ignored, as documented) and `PolicyTypes`.
- ExecutePolicy and DeletePolicy take the policy name or ARN, with or without `AutoScalingGroupName`. A bare name that policies of several groups share fails with `ValidationError` (simulator choice).

### ExecutePolicy

A simple policy applies `ScalingAdjustment`; `MetricValue` and `BreachThreshold` are refused ("not supported otherwise"). A step policy requires both and uses the step that holds `MetricValue - BreachThreshold`: above the threshold the lower bound is inclusive and the upper bound exclusive, below it the lower bound is exclusive and the upper bound inclusive, as the StepAdjustment reference states. For a metric equal to the threshold the reference's two examples both include the threshold, so the simulator tries the first reading and then the second (simulator choice). A value that no step holds fails, as documented; the code `ValidationError` is the simulator's choice.

The adjustment is applied to the current `DesiredCapacity`, the only capacity the simulator has (the real service distinguishes current from desired capacity while instances warm up). `PercentChangeInCapacity` rounds as [Step and simple scaling policies](https://docs.aws.amazon.com/autoscaling/ec2/userguide/as-scaling-simple-step.html) states: above 1 down, between 0 and 1 to 1, between 0 and -1 to -1, below -1 up; `MinAdjustmentMagnitude` raises a smaller change to its value. A disabled policy (`Enabled=false`) is refused with `ValidationError`: the [disable page](https://docs.aws.amazon.com/autoscaling/ec2/userguide/as-enable-disable-scaling-policy.html) says a disabled policy does not initiate changes; what the real ExecutePolicy answers was **not verified**.

## Errors

| Code | HTTP | When |
| --- | --- | --- |
| `ValidationError` | 400 | Semantic failures of the group and policy operations: unknown group, launch configuration or policy, sizes outside the limits, refused members and values. Listed on the [Common Error Types page](https://docs.aws.amazon.com/autoscaling/ec2/APIReference/CommonErrors.html). |
| `InvalidParameterValue` | 400 | Failures against the official shapes (missing or unknown member, length, type), and the semantic failures of the launch configuration operations, as in the previous release. |
| `AlreadyExists`, `LimitExceeded`, `ResourceInUse`, `ScalingActivityInProgress`, `InvalidNextToken` | 400 | The modeled faults, with the status their API pages give. |
| `AccessDenied` | 403 | A denied caller. The Common Error Types page names `AccessDeniedException` with HTTP 403; the simulator answers the Query code `AccessDenied`, as it does for every Query service. Which code the real service sends was not verified. |
| `UnknownOperationException` | 501 | An operation of the pinned model that is not implemented. |
| `InvalidAction` | 400 | A name the pinned model does not have. |

`ResourceContention` and `ServiceLinkedRoleFailure` never occur.

## Launch configurations and their end of support

The [Auto Scaling launch configurations page](https://docs.aws.amazon.com/autoscaling/ec2/userguide/launch-configurations.html) states that new EC2 instance types are not supported in launch configurations as of January 1, 2023, that accounts created on or after June 1, 2023 cannot create them in the console, and that accounts created on or after October 1, 2024 cannot create them by any method. The simulator still creates them: a group here can reference nothing else, because launch templates belong to EC2 and are not connected. At most 200 exist per Region, the default quota.

## Upgrades

Launch configuration rows of the previous release load unchanged and can be referenced by a new group. Groups and policies are new rows in the shared catalog table; start-up writes nothing. A stored group or policy whose sizes or adjustments are damaged is never served or executed: the operations that read it fail with HTTP 500 and leave the row as it is, and the group or policy can still be deleted (a damaged policy can also be replaced with PutScalingPolicy).

## Console and verification

Open **AWS service catalog** and select **Amazon EC2 Auto Scaling**. The groups panel lists every group (following `NextToken`), shows the scaling policies of the selected group, sets the desired capacity, executes a policy and creates a group. The group list, the policy list and the writes each show their own error; what a write reported is cleared when another group is selected, and the outcome of a write that completes while another group is selected than the one it was started for is not shown; it is shown when that group has been selected again by then. Launch configurations are managed in the generic table below it. Policies are created through the API.

- `go test ./internal/aws/catalog/ -run TestAutoScaling` covers the wire shapes, refusals, limits, cooldowns over several periods, restart, rows of the previous release, Region isolation, authorization, pagination tokens, concurrency and storage faults.
- `test/e2e/catalog_fixtures/autoscaling.json` runs in the catalog fixture check with boto3 against the built binary, with two teams and a restart.
- `test/e2e/autoscaling_groups.py` drives groups, policies, a real two-second cooldown across a restart, a participant's identity policy and the second Region with boto3. It is run by hand; no CI step runs it.
- The finite model `formal/AutoScalingCapacity.tla` checks that the desired capacity stays inside the limits, that a group always references an existing launch configuration, that a refused request changes nothing, that an honored cooldown is never broken, that a change starts the right cooldown and that an unchanged capacity changes nothing, with twelve mutants. It is bounded model checking, not a proof of the implementation.

Not implemented: instances and anything that needs them (activities, health, protection, standby, attach and detach, termination), launch templates and mixed instances policies, target tracking and predictive scaling, scheduled actions, lifecycle hooks, warm pools, load balancers and traffic sources, notifications, metrics collection, instance refreshes, tag changes after creation and account limits.
