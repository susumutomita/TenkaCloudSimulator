# AWS Config

The simulator serves 30 of the 97 operations of the AWS Config JSON 1.1 API (target prefix `StarlingDoveService`, signing name `config`): a configuration recorder with its delivery channel, configuration items for the changes of stored local resources, the managed rule `REQUIRED_TAGS` with its evaluation results, stored queries, the retention configuration and tags. State is kept per Region in the team's SQLite database and survives a restart. The other 67 operations answer HTTP 501 `UnknownOperationException`.

## Sources

Read for this contract (issue #194, stage P0):

* The official service model of the pinned botocore 1.41.6: operations, members, enumerations, errors and the documentation strings it carries.
* The AWS service authorization reference for `config`, `https://servicereference.us-east-1.amazonaws.com/v1/config/config.json`: the authorized actions of each operation and the resource ARN formats.
* AWS Config API Reference pages, "Errors" sections: [PutConfigurationRecorder](https://docs.aws.amazon.com/config/latest/APIReference/API_PutConfigurationRecorder.html), [StartConfigurationRecorder](https://docs.aws.amazon.com/config/latest/APIReference/API_StartConfigurationRecorder.html), [DeleteConfigurationRecorder](https://docs.aws.amazon.com/config/latest/APIReference/API_DeleteConfigurationRecorder.html), [PutDeliveryChannel](https://docs.aws.amazon.com/config/latest/APIReference/API_PutDeliveryChannel.html), [DeleteDeliveryChannel](https://docs.aws.amazon.com/config/latest/APIReference/API_DeleteDeliveryChannel.html), [GetResourceConfigHistory](https://docs.aws.amazon.com/config/latest/APIReference/API_GetResourceConfigHistory.html), [ListDiscoveredResources](https://docs.aws.amazon.com/config/latest/APIReference/API_ListDiscoveredResources.html), [PutConfigRule](https://docs.aws.amazon.com/config/latest/APIReference/API_PutConfigRule.html), [DeleteConfigRule](https://docs.aws.amazon.com/config/latest/APIReference/API_DeleteConfigRule.html), [StartConfigRulesEvaluation](https://docs.aws.amazon.com/config/latest/APIReference/API_StartConfigRulesEvaluation.html), [GetComplianceDetailsByConfigRule](https://docs.aws.amazon.com/config/latest/APIReference/API_GetComplianceDetailsByConfigRule.html) and [Common Error Types](https://docs.aws.amazon.com/config/latest/APIReference/CommonErrors.html). Every modeled error on these pages is HTTP 400; "Common Error Types" gives `AccessDeniedException` HTTP 403.
* AWS Config Developer Guide: ["required-tags"](https://docs.aws.amazon.com/config/latest/developerguide/required-tags.html) (identifier, resource types, trigger type, parameters) and ["Service Limits for AWS Config"](https://docs.aws.amazon.com/config/latest/developerguide/configlimits.html) (1000 rules per Region per account, 50 tags per resource, 300 stored queries).
* The README of [awslabs/aws-config-resource-schema](https://github.com/awslabs/aws-config-resource-schema) and its `AWS::ACM::Certificate` property file, to see what the `configuration` of a real configuration item holds.

Not read or not verifiable from these sources, and therefore marked below as the simulator's choice: the `resourceId` AWS Config uses for each resource type, the format of recorder and rule identifiers, the page size of the rule lists without a limit member, the cap of the non-compliant resource count per rule, whether `REQUIRED_TAGS` compares case-sensitively or trims list values, the exact messages of errors, and what AWS returns when a rule scope names a resource type the managed rule does not support. No end-of-support or deprecation page for AWS Config was read; the "required-tags" page, as read, lists the rule without a deprecation notice.

## Operations

| Area | Operations | IAM action and resource |
| --- | --- | --- |
| Recorder | PutConfigurationRecorder | `config:PutConfigurationRecorder` on the recorder ARN, `iam:PassRole` on `roleARN`, and `config:TagResource` on the recorder ARN when a new recorder carries tags |
| Recorder | DescribeConfigurationRecorders, DescribeConfigurationRecorderStatus, StartConfigurationRecorder, StopConfigurationRecorder, DeleteConfigurationRecorder | the operation's action on the recorder ARN `arn:aws:config:<region>:<account>:configuration-recorder/<name>/<id>`; for a name that does not exist, on `configuration-recorder/<name>/*`; for an `Arn` argument, on that ARN |
| Delivery channel | PutDeliveryChannel, DescribeDeliveryChannels, DeleteDeliveryChannel | the operation's action on `*` |
| Recorded state | GetResourceConfigHistory, ListDiscoveredResources, BatchGetResourceConfig | the operation's action on `*` |
| Rules | PutConfigRule | `config:PutConfigRule` on the rule ARN `arn:aws:config:<region>:<account>:config-rule/<id>`, and `config:TagResource` on it when a new rule carries tags |
| Rules | DeleteConfigRule, StartConfigRulesEvaluation, GetComplianceDetailsByConfigRule | the operation's action on the rule ARN, or on `config-rule/*` for a name that does not exist (and for StartConfigRulesEvaluation without names) |
| Rules | DescribeConfigRules, DescribeConfigRuleEvaluationStatus, DescribeComplianceByConfigRule, GetComplianceDetailsByResource | the operation's action on `*` |
| Stored queries, retention | PutStoredQuery, GetStoredQuery, ListStoredQueries, DeleteStoredQuery, PutRetentionConfiguration, DescribeRetentionConfigurations, DeleteRetentionConfiguration | unchanged by this work: the generic catalog authorization of the stored query or retention configuration |
| Tags | TagResource, UntagResource, ListTagsForResource | the operation's action on the tagged ARN: a recorder, a rule or a stored query |

These are the authorized actions the service authorization reference lists for each operation. Authorization comes before any disclosure: a denied caller gets `AccessDeniedException` with HTTP 403 whether or not the recorder, rule or resource exists, and a denied or invalid request stores nothing.

Unbound operations of the pinned model answer HTTP 501 `UnknownOperationException`, among them SelectResourceConfig, GetDiscoveredResourceCounts, ListConfigurationRecorders, DescribeDeliveryChannelStatus, DeliverConfigSnapshot, DescribeComplianceByResource, GetComplianceSummaryByConfigRule, GetComplianceSummaryByResourceType, PutEvaluations, PutExternalEvaluation, DeleteEvaluationResults, PutResourceConfig, StartResourceEvaluation, PutServiceLinkedConfigurationRecorder, and every conformance pack, remediation, aggregator and organization operation. A name the model does not have answers HTTP 400 `UnknownOperationException`.

## Recorder and delivery channel

One customer managed recorder exists per Region. `PutConfigurationRecorder` creates it (name `default` when omitted) or, with the same name, replaces its `roleARN`, `recordingGroup` and `recordingMode`; tags are stored at creation only, as the model documents. A second name is refused with `MaxNumberOfConfigurationRecordersExceededException`.

| Input | Answer |
| --- | --- |
| `roleARN` missing or empty | `InvalidRoleException` |
| name starting with `AWSConfigurationRecorderFor` | `InvalidConfigurationRecorderNameException` |
| `servicePrincipal` | `UnmodifiableEntityException` |
| `allSupported` with `resourceTypes`, with the exclusion strategy or with excluded types; every group member null, false or empty; `includeGlobalResourceTypes` without `allSupported`; `exclusionByResourceTypes` without the `EXCLUSION_BY_RESOURCE_TYPES` strategy; a strategy without the members it needs; a type both included and excluded or listed twice | `InvalidRecordingGroupException` |
| a resource type outside the official enumeration | `ValidationException` (shape validation) |
| `recordingFrequency` `DAILY`, also in an override | `ValidationException`: the simulator records continuously only |
| `arn` or `recordingScope` other than what DescribeConfigurationRecorders returns | `ValidationException` |

An omitted `recordingGroup` is the documented default, all supported resource types. DescribeConfigurationRecorders returns `arn`, `name`, `roleARN`, the normalized `recordingGroup` (with `recordingStrategy.useOnly` filled in), `recordingMode` and `recordingScope` `PAID`; that output is accepted again by PutConfigurationRecorder. `roleARN` is authorized as `iam:PassRole` and stored; the role is not looked up and never assumed. `includeGlobalResourceTypes` is stored and echoed and has no effect, because the simulator records no IAM resource type.

A delivery channel is required before `StartConfigurationRecorder` (`NoAvailableDeliveryChannelException` otherwise) and needs a recorder (`NoAvailableConfigurationRecorderException`). It stores `name` (default `default`), `s3BucketName` (missing or empty: `NoSuchBucketException`) and `s3KeyPrefix`. Nothing is delivered to Amazon S3 or Amazon SNS and the bucket is not looked up, so `snsTopicARN`, `s3KmsKeyArn` and `configSnapshotDeliveryProperties` are refused with `ValidationException` instead of being stored and ignored. A second name is `MaxNumberOfDeliveryChannelsExceededException`; deleting the channel while the recorder runs is `LastDeliveryChannelDeleteFailedException`; an unknown name is `NoSuchDeliveryChannelException`.

`StartConfigurationRecorder` and `StopConfigurationRecorder` are idempotent. DescribeConfigurationRecorderStatus returns `recording`, `lastStartTime`, `lastStopTime` and, after the first recording pass, `lastStatus` `Success` with `lastStatusChangeTime`. `Pending`, `Failure`, `lastErrorCode` and `lastErrorMessage` are never returned. `DeleteConfigurationRecorder` keeps the recorded history readable, as the model documents. A recorder that a concurrent request replaced after authorization is answered as not found (`NoSuchConfigurationRecorderException`, or `ValidationException` from PutConfigurationRecorder, which does not model the former).

## Recording

There is no background process. A recording pass runs inside the write transaction of each AWS Config request that reads or changes recorded state, while the recorder is running: PutConfigurationRecorder on an existing recorder (before and after the group changes), StartConfigurationRecorder, StopConfigurationRecorder and DeleteConfigurationRecorder (before the recorder stops), DescribeConfigurationRecorderStatus, GetResourceConfigHistory, ListDiscoveredResources, BatchGetResourceConfig, PutConfigRule, DescribeConfigRuleEvaluationStatus, DescribeComplianceByConfigRule, GetComplianceDetailsByConfigRule and GetComplianceDetailsByResource. The pass compares the stored resources of the recorded types with what it last saw and writes one configuration item per difference, with the engine clock of that request as `configurationItemCaptureTime`:

| Difference | `configurationItemStatus` |
| --- | --- |
| a resource not seen before, or seen deleted | `ResourceDiscovered` |
| a changed stored document or tag set | `OK` |
| a resource that is gone | `ResourceDeleted` |
| a resource deleted and created again with the same identifier | `ResourceDeleted`, then `ResourceDiscovered` |

Consequences: changes between two passes are coalesced into the state at the later pass; a resource created and deleted between two passes leaves no item; a change made while the recorder is stopped is recorded as the state found when it starts again; and the capture time is the time of the pass, not of the change.

Eight resource types are recorded, each from the stored rows of the simulator service that owns it:

| Resource type | Simulator service | `resourceId` |
| --- | --- | --- |
| `AWS::ACM::Certificate` | AWS Certificate Manager | certificate ARN (no `resourceName`) |
| `AWS::Athena::WorkGroup` | Amazon Athena | work group name |
| `AWS::CloudTrail::Trail` | AWS CloudTrail | trail name |
| `AWS::CodeBuild::Project` | AWS CodeBuild | project name |
| `AWS::Events::EventBus` | Amazon EventBridge | event bus name |
| `AWS::RDS::DBSubnetGroup` | Amazon RDS | DB subnet group name |
| `AWS::Redshift::ClusterParameterGroup` | Amazon Redshift | parameter group name |
| `AWS::Redshift::ClusterSubnetGroup` | Amazon Redshift | cluster subnet group name |

These identifiers are the simulator's choice and were not verified against AWS. Every other official resource type is accepted in a recording group, in GetResourceConfigHistory (`ResourceNotDiscoveredException`), ListDiscoveredResources (empty) and BatchGetResourceConfig (nothing), and never has an item. Services outside the catalog (Amazon S3, IAM, Amazon EC2, AWS Lambda and others) keep their own stores and are not recorded. A built-in default that a service serves without storing it is not recorded. Resources of types outside the recording group are not discovered; AWS would list them as `ResourceNotRecorded`. A type that leaves the recording group keeps its recorded items, frozen, and is compared again when it returns.

A configuration item returns `version` `1.3`, `accountId`, `configurationItemCaptureTime`, `configurationItemStatus`, `configurationStateId` (a counter that orders items and is never reused), `configurationItemMD5Hash`, `arn`, `resourceType`, `resourceId`, `resourceName`, `awsRegion`, `tags` and `configuration`. `configuration` is the JSON document the owning simulator service stores for the resource, in that service's own API member names and with stored rather than time-derived values. It is not the AWS Config resource schema of the type: for example AWS reports a certificate as `certificateArn`, `domainName` and so on, the simulator as the stored `CertificateArn`, `DomainName`. A `ResourceDeleted` item has no `configuration` and no tags. `relationships`, `relatedEvents`, `supplementaryConfiguration`, `availabilityZone`, `resourceCreationTime`, `recordingFrequency` and `configurationItemDeliveryTime` are never returned.

Reads:

* `GetResourceConfigHistory`: newest first unless `chronologicalOrder` is `Forward`; `limit` 1 to 100, default 10 when absent or 0; `earlierTime` and `laterTime` are inclusive bounds on the capture time, and `earlierTime` at or after `laterTime` (or after the current time when `laterTime` is absent) is `InvalidTimeRangeException`; an unknown resource is `ResourceNotDiscoveredException`; a foreign or malformed `nextToken` is `InvalidNextTokenException`. A `limit` above 100 is refused by shape validation with `ValidationException`, where AWS documents `InvalidLimitException`. Each page is filled up to its limit; the seven-day span per call that the model mentions is not applied. `NoAvailableConfigurationRecorderException` is never returned by the three reads, because DeleteConfigurationRecorder documents that recorded history stays readable.
* `ListDiscoveredResources`: live resources in discovery order, deleted ones with `resourceDeletionTime` when `includeDeletedResources` is true; `resourceIds` (1 to 20) or `resourceName`, not both (`ValidationException`); `limit` default 100.
* `BatchGetResourceConfig`: the current base item of each live resource named, once per distinct key; deleted and unknown resources are left out and `unprocessedResourceKeys` is always empty.

History bound: per Region the simulator keeps the current item of every live resource and at most 1,000 other items (superseded items and items of deleted resources). Beyond that the oldest are removed, and a deleted resource with no item left is forgotten. This is a simulator bound, not an AWS quota. `RetentionPeriodInDays` is stored and returned but removes nothing.

## Rules and evaluations

`PutConfigRule` needs a recorder in the Region (`NoAvailableConfigurationRecorderException`) and creates or replaces one rule. A new rule is named by `ConfigRuleName`; an existing one by `ConfigRuleName`, `ConfigRuleArn` or `ConfigRuleId`, which must all name the same rule. At most 1000 rules exist per Region (`MaxNumberOfConfigRulesExceededException`, the limit of the "Service Limits" page). Tags are stored at creation only.

The only rule the simulator evaluates is the AWS managed rule `REQUIRED_TAGS`. Refused with `InvalidParameterValueException`: any other `SourceIdentifier`, `Owner` `CUSTOM_LAMBDA` (no function is invoked) or `CUSTOM_POLICY` (there is no Guard engine), `SourceDetails`, `CustomPolicyDetails`, `MaximumExecutionFrequency`, `CreatedBy`, a `ConfigRuleState` other than `ACTIVE`, and an evaluation mode other than `DETECTIVE`.

* `InputParameters` is one JSON object of strings named `tag1Key` to `tag6Key` and `tag1Value` to `tag6Value`. `tag1Key` is required (the simulator does not apply the console default `CostCenter`), a value needs its key, and unknown names are refused.
* A resource is `NON_COMPLIANT` when a required key is missing or its value is not in the comma-separated list of the matching `tagNValue`, otherwise `COMPLIANT`. Keys and values are compared exactly and list values are not trimmed.
* `Scope` is one of the three documented forms: resource types, one resource type with `ComplianceResourceId`, or `TagKey` with an optional `TagValue`. Resource types must be among the 30 the "required-tags" page lists. Without a scope the rule applies to all of them.
* Of those 30 types only the five the simulator records can have results: `AWS::ACM::Certificate`, `AWS::CodeBuild::Project`, `AWS::RDS::DBSubnetGroup`, `AWS::Redshift::ClusterParameterGroup` and `AWS::Redshift::ClusterSubnetGroup`.

A rule is evaluated inside the request that creates or changes it and in every later pass, against the last recorded item of each live resource in its scope. A result changes only when that item or the rule's scope or parameters change. A deleted resource, or one that left the scope, loses its result instead of becoming `NOT_APPLICABLE`. Results carry `ComplianceType`, `ResultRecordedTime`, `ConfigRuleInvokedTime` and the identifier with `OrderingTimestamp` (the capture time of the evaluated item) and `EvaluationMode` `DETECTIVE`; no `Annotation`, `ResultToken` or `ResourceEvaluationId`.

* `StartConfigRulesEvaluation` evaluates the last recorded state of the named rules again, without a recording pass, and is limited to one call per minute per Region (`LimitExceededException`). Without `ConfigRuleNames`, which the model makes optional without saying what AWS evaluates then, the request is authorized on `config-rule/*` and refused with `InvalidParameterValueException`, a simulator choice; it takes no once-per-minute slot.
* `DescribeComplianceByConfigRule`: `COMPLIANT`, `NON_COMPLIANT` with `ComplianceContributorCount` (capped at 25, a simulator choice) or `INSUFFICIENT_DATA` when the rule has no result.
* `GetComplianceDetailsByConfigRule`: `Limit` default 10; `INSUFFICIENT_DATA` cannot be used as a filter (`InvalidParameterValueException`).
* `GetComplianceDetailsByResource`: needs `ResourceType` and `ResourceId`; `ResourceEvaluationId` is refused; every result is returned in one page, so any `NextToken` is `InvalidParameterValueException`.
* `DescribeConfigRuleEvaluationStatus`: `FirstActivatedTime`, `FirstEvaluationStarted`, and `LastSuccessfulInvocationTime` and `LastSuccessfulEvaluationTime` as the last time a pass evaluated at least one resource for the rule. The failure members are never returned.
* `DescribeConfigRules` and `DescribeComplianceByConfigRule` page by 25 rules, `DescribeConfigRuleEvaluationStatus` by 50 when `Limit` is absent or 0; these page sizes are simulator choices. An unknown rule name is `NoSuchConfigRuleException`.
* `DeleteConfigRule` removes the rule, its results and its status at once; the rule never passes through `DELETING`.

A stored rule whose parameters this version cannot evaluate is not repaired or dropped: the operations that run a pass answer HTTP 500 until the rule is deleted, and start-up does not fail.

## Upgrade

The previous release stored only stored queries and the retention configuration for AWS Config. Those rows are read and served unchanged. The new tables are created empty at start-up, and start-up stores no catalog row.

## Console and SDK

Open **AWS service catalog** and select **AWS Config**. The panel shows the recorder with its status and a setup form (role ARN and delivery channel bucket), the discovered resources of one resource type with the configuration history of the selected resource, and the `REQUIRED_TAGS` rules with the evaluation results of the selected rule. It calls the same native operations as an SDK and follows every continuation token. Each section reports its own error. Stored queries and the retention configuration keep their generic tabs.

`test/e2e/catalog_fixtures/config.json` runs in the catalog fixture suite (`test/e2e/aws_catalog_fixtures.py`) against the built binary with the pinned boto3: every bound operation, a second team, a participant without permissions, a restart and cleanup. `test/e2e/config_recording.py` is a longer boto3 workflow (record, evaluate, two participants, a second team and Region, restart) that no CI step runs; run it by hand with `python3 -B test/e2e/config_recording.py`.

## Formal model

`formal/ConfigRecording.tla` is a bounded TLA+ model of one resource, one recorder and one rule. It checks that only a running recorder writes items, that a denied or failed request changes nothing, that a pass records the current state and a replaced resource as a deletion followed by a discovery, that the stored evaluation equals the verdict on the last recorded state, the order of item statuses and the history bound. It does not model Regions, the recording group, scopes, pagination or the wire, and it is not a proof of the Go code.
