# Amazon WorkSpaces Core Managed Instances (WorkSpaces Instances API)

Amazon WorkSpaces Core has two deployment models. The [WorkSpaces Core documentation home](https://docs.aws.amazon.com/workspaces-core/) says that WorkSpaces Core "uses API operations from the Amazon WorkSpaces service". It also says that WorkSpaces Core Instances "uses API operations from the Amazon WorkSpaces Instances service". The partner guide page [Architecture](https://docs.aws.amazon.com/workspaces-core/latest/pg/instance-architecture.html) says that for Managed Instances "Concepts such as directories, bundles, and images from Amazon WorkSpaces Core bundles do not apply here."

The simulator serves the second model: the Amazon WorkSpaces Instances API (`workspaces-instances`, API version 2022-07-26). It keeps the control-plane records of WorkSpace Instances and their volumes in the team's SQLite database. AWS launches an EC2 instance into the customer's account for each WorkSpace Instance. The simulator launches nothing, runs no desktop and creates no EBS volume.

This page records three things:

- what the pinned official model (botocore 1.41.6) and the AWS pages that were read fix;
- what the simulator decides for itself;
- what could not be checked.

Issue #144 asks for "workspace capacity and directory integration metadata; explicit bounded VDI control-plane workflow". Directory integration is part of the bundle model. Those operations (RegisterWorkspaceDirectory and the rest) belong to the Amazon WorkSpaces API, which issue #142 implements. WorkSpaces Instances has no directory operation. This change therefore covers the Managed Instances workflow and capacity only, and the pull request says "Part of #144".

## Operations

The JSON 1.0 service signs as `workspaces-instances` with target prefix `EUCMIFrontendAPIService`.

- An instance ARN is `arn:aws:workspaces-instances:<region>:<account>:workspaceinstance/<id>`.
- An instance ID is `wsinst-` followed by 17 lowercase letters and digits. The model's pattern is `wsinst-[0-9a-zA-Z]{8,63}`.
- A volume ID is `vol-` followed by 17 lowercase letters and digits.

| Operation | Status | Behaviour |
| --- | --- | --- |
| CreateWorkspaceInstance | Served | Takes `ClientToken`, `Tags` and an empty `ManagedInstance`, and creates an `ALLOCATING` instance. |
| GetWorkspaceInstance, ListWorkspaceInstances | Served | Return `WorkspaceInstanceId` and `ProvisionState`. The list filters by `ProvisionStates` and pages with `NextToken`. |
| DeleteWorkspaceInstance | Served | The instance becomes `DEALLOCATING`, then `DEALLOCATED`, and its volumes are disassociated. |
| CreateVolume, DeleteVolume | Served | A volume is a record with an Availability Zone. |
| AssociateVolume, DisassociateVolume | Served | Link a volume to an `ALLOCATED` instance under a device name, and unlink it. |
| TagResource, UntagResource, ListTagsForResource | Served | Tags of an instance, addressed by `WorkspaceInstanceId`. |
| ListRegions | Served | The 20 Regions of the endpoints page (see below). |
| ListInstanceTypes | HTTP 501 `UnknownOperationException` | No AWS page that was read lists the instance types WorkSpaces Instances supports, so the simulator would have to invent the list. |

Some operations appear in the current [API reference](https://docs.aws.amazon.com/workspaces-instances/latest/api/Welcome.html) and the service authorization reference but not in the pinned model, for example ModifyVolume. They answer HTTP 400 `UnknownOperationException`, like every operation the model does not have. The same goes for members that only the current API reference lists, such as `BillingConfiguration` and `CpuOptions.NestedVirtualization`: the pinned model does not have them, and the shared decoder refuses them.

## Lifecycle

`ProvisionState` takes the values the model lists. The simulator moves an instance along this path, evaluated on read against the engine clock with no background work:

1. `ALLOCATING` for 3 seconds after CreateWorkspaceInstance;
2. `ALLOCATED`;
3. `DEALLOCATING` for 3 seconds after DeleteWorkspaceInstance;
4. `DEALLOCATED`.

The 3-second durations are a simulator choice: AWS documents none. An instance that is still `ALLOCATING` can be deleted. Deleting one that is `DEALLOCATING` or `DEALLOCATED` answers `ConflictException`, a simulator choice. `ERROR_ALLOCATING` and `ERROR_DEALLOCATING` never occur, because nothing can fail to launch.

A `DEALLOCATED` instance can still be read and listed for 1 hour. After that it is `ResourceNotFoundException`, and the next create removes its row. At most 1,000 `DEALLOCATED` instances are kept per Region, the oldest forgotten first. Both bounds are simulator choices.

## Rules fixed from the official model and documentation

| Rule | Source |
| --- | --- |
| Members, required members, enums, lengths and patterns (for example `wsinst-[0-9a-zA-Z]{8,63}`, `vol-[0-9a-zA-Z]{1,63}`, Device at most 32 characters, MaxResults 1 to 25, TagList at most 30, TagKey `([\p{L}\p{Z}\p{N}_.:/=+\-@]+)` of 1 to 128 characters) | Pinned model |
| Error statuses: ValidationException 400, AccessDeniedException 403, ResourceNotFoundException 404, ConflictException 409, ServiceQuotaExceededException 402, ThrottlingException 429, InternalServerException 500. The model carries no status. | Errors sections of the API reference pages (for example [CreateWorkspaceInstance](https://docs.aws.amazon.com/workspaces-instances/latest/api/API_CreateWorkspaceInstance.html)) |
| Members the model requires on errors: `Reason` on ValidationException; `ResourceId` and `ResourceType` on ResourceNotFoundException and ConflictException; also `ServiceCode` and `QuotaCode` on ServiceQuotaExceededException | Pinned model |
| 1,000 WorkSpaces Core Managed Instances per account and Region, and 700 concurrent instances in the allocating state | [Amazon WorkSpaces Instances endpoints and quotas](https://docs.aws.amazon.com/general/latest/gr/wsp-instances.html) |
| The 20 Regions returned by ListRegions, in the page's order: us-east-1, us-east-2, us-west-2, af-south-1, ap-east-1, ap-southeast-5, ap-south-1, ap-northeast-2, ap-southeast-1, ap-southeast-2, ap-northeast-1, ca-central-1, eu-central-1, eu-west-1, eu-west-2, eu-west-3, eu-south-2, me-central-1, il-central-1, sa-east-1 | Same page |

The quotas count instances that are `ALLOCATING`, `ALLOCATED` or `DEALLOCATING`; the allocating quota counts `ALLOCATING` ones. They are checked inside the write transaction at the engine clock and are not raised. The page gives no quota codes, so `QuotaCode` carries the quota's name, and `ServiceCode` is `workspaces-instances`. The Regions of the simulator's own configuration are not limited to that list, and ListRegions does not depend on them.

## IAM

IAM actions follow the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/workspaces-instances/workspaces-instances.json):

- CreateWorkspaceInstance, CreateVolume, ListWorkspaceInstances and ListRegions are checked on `*`.
- DeleteVolume is checked on the EC2 volume ARN `arn:aws:ec2:<region>:<account>:volume/<id>`, the resource the reference names.
- Every other operation is checked on the instance ARN.
- The reference lists `workspaces-instances:TagResource` as a second authorized action of CreateWorkspaceInstance. A create with `Tags` also needs it on the new instance ARN; a create without tags does not.
- No other operation lists a dependent action. No operation takes a role, so `iam:PassRole` is never checked.

Authorization comes before any lookup, so a denied caller does not learn whether an instance or volume exists. A denial is `AccessDeniedException` with HTTP 403.

## Not checked, omitted or chosen by the simulator

- **Launch settings.** Every `ManagedInstance` member is refused with `ValidationException`, because none of them would take effect. That covers image, instance type, network interfaces, subnet, security groups, block devices, placement, IAM instance profile, user data and the rest. `ManagedInstance` itself is required and must be empty. `EC2ManagedInstance`, `WorkspaceInstanceErrors` and `EC2InstanceErrors` are never returned.
- **Volume settings.** CreateVolume takes `AvailabilityZone` and `ClientToken` only. `SizeInGB`, `VolumeType`, `Iops`, `Throughput`, `Encrypted`, `KmsKeyId`, `SnapshotId` and `TagSpecifications` are refused with `ValidationException`, because no EBS volume exists. `AvailabilityZone` must be the request's Region followed by one letter, a simulator rule. Since the instance has no Availability Zone, the zones are not compared. At most 1,000 volumes per Region, a simulator choice (no quota is documented), refused with `ServiceQuotaExceededException`. No WorkSpaces Instances operation reads a volume, and EC2 DescribeVolumes does not show these records.
- **Association.** AssociateVolume needs an `ALLOCATED` instance, a volume of the same Region that is not associated, and a device name the instance does not already use. The device name must be non-empty and free of control characters. DisassociateVolume needs the volume to be associated with that instance, and with `Device` when given. Otherwise the answer is `ConflictException`. `DisassociateMode` `NO_FORCE` is accepted. `FORCE` is refused with `ValidationException`: there is no running instance to detach from by force. DeleteVolume refuses an associated volume with `ConflictException`. DeleteWorkspaceInstance disassociates the instance's volumes in the same transaction; the volumes stay.
- **ClientToken.** The token of CreateWorkspaceInstance and CreateVolume is remembered for 24 hours of the engine clock, a simulator choice. The same lifetime governs the replay and the removal of the token.
  - The same token with the same request answers the first ID again and changes nothing, even after that instance was deleted.
  - The same token with a different request answers `ConflictException` with `ResourceType` `ClientToken`.
  - Tokens are kept per Region and operation.
- **Errors.** `ResourceType` values (`WorkspaceInstance`, `Volume`, `ClientToken`) are the simulator's choice; AWS does not document them. `ValidationException` carries `Reason` `FIELD_VALIDATION_FAILED` for input and no `FieldList`. The Common Errors page of this API reference could not be read (the link answered "page not found").
- **Tags.** At most 30 per instance: the model's TagList, which also bounds ListTagsForResource. Every tag needs a `Key`, given once per request. Keys that begin with `aws:`, which the AWS tagging guide reserves for AWS, are refused with `ValidationException` in any letter case. A tag without `Value` is stored and returned without one.
- **Lists.** ListWorkspaceInstances lists in creation order. ListRegions lists in the endpoints page's order. Both return 25 entries when `MaxResults` is omitted, a simulator choice (the model's maximum). A `NextToken` is bound to the operation, Region, caller and state filter and does not expire. An altered token is `ValidationException`.
- **Text.** Control characters in `ClientToken` and `Device` are refused with `ValidationException` before anything is stored.
- **Region availability.** Service end-of-support: none was found in the WorkSpaces Core document history or the API reference that was read. Every configured Region of the simulator is served.

## State and upgrade

Instances live in `aws_wsi_instances`, volumes in `aws_wsi_volumes` and client tokens in `aws_wsi_tokens`. The tables are created when the service is bound, and start-up writes no row. State survives a restart, and Regions are isolated.

The service is new in this release: no earlier release stored WorkSpaces Instances rows, so there is nothing to upgrade. An instance row whose tags cannot be read answers HTTP 500 `InternalServerException` and is left unchanged.

## Console and checks

The catalog console shows a "WorkSpace Instances" panel. It lists every page of ListWorkspaceInstances, shows the state and tags of the selected instance, creates and deletes instances, and creates, deletes, associates and disassociates volumes. The API has no list of volumes, so the panel works with the volume ID it created or one typed in.

Checks:

- Go tests: `internal/aws/catalog/workspaces_instances_test.go`.
- Console unit test: `tools/console/test/workspaces-instances.test.mjs`.
- boto3 fixture: `test/e2e/catalog_fixtures/workspaces-instances.json`, run by `test/e2e/aws_catalog_fixtures.py`.
- TLA+ model `formal/WorkspacesInstancesLifecycle.tla`.

The workflow script `test/e2e/workspaces_instances_workflow.py` (launch, page, associate, restart, delete) is run by hand; no CI step runs it.
