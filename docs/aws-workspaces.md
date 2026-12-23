# Amazon WorkSpaces

Directories, images, bundles and WorkSpaces (WorkSpaces Personal) are native records in each team's SQLite database, kept per Region. The simulator serves the JSON 1.1 API of the pinned botocore 1.41.6 model (`WorkspacesService`, API version 2015-04-08) to boto3, the console and the Scalar reference alike. No desktop, volume, network interface, IP address, computer name, domain controller, identity source or client session exists, and nothing outside the process is contacted. The WorkSpaces Instances API (WorkSpaces Core) is a separate service and is not part of this page.

Each asynchronous step (registration, import, creation, start, stop, termination, deregistration) completes 2 seconds after it was requested on the simulator clock. AWS documents no duration, so the interval is the simulator's choice. The state is computed when it is read; nothing runs in the background. `TERMINATED` and `DEREGISTERED` are described for one further interval, as the API reference describes them as brief, and then the record is no longer described. The next successful write in that Region removes it from the database.

## Operations

| Resource | Operations | Behaviour | Official reference |
| --- | --- | --- | --- |
| Directory | RegisterWorkspaceDirectory, DescribeWorkspaceDirectories, DeregisterWorkspaceDirectory | `REGISTERING` → `REGISTERED`; deregistration `DEREGISTERING` → `DEREGISTERED` → removed. | [Register](https://docs.aws.amazon.com/workspaces/latest/api/API_RegisterWorkspaceDirectory.html) · [Describe](https://docs.aws.amazon.com/workspaces/latest/api/API_DescribeWorkspaceDirectories.html) · [Deregister](https://docs.aws.amazon.com/workspaces/latest/api/API_DeregisterWorkspaceDirectory.html) |
| Image | ImportWorkspaceImage, DescribeWorkspaceImages, DeleteWorkspaceImage | `PENDING` → `AVAILABLE`. | [Import](https://docs.aws.amazon.com/workspaces/latest/api/API_ImportWorkspaceImage.html) · [Describe](https://docs.aws.amazon.com/workspaces/latest/api/API_DescribeWorkspaceImages.html) · [Delete](https://docs.aws.amazon.com/workspaces/latest/api/API_DeleteWorkspaceImage.html) |
| Bundle | CreateWorkspaceBundle, DescribeWorkspaceBundles, DeleteWorkspaceBundle | `AVAILABLE` and `REGULAR` at once. | [Create](https://docs.aws.amazon.com/workspaces/latest/api/API_CreateWorkspaceBundle.html) · [Describe](https://docs.aws.amazon.com/workspaces/latest/api/API_DescribeWorkspaceBundles.html) · [Delete](https://docs.aws.amazon.com/workspaces/latest/api/API_DeleteWorkspaceBundle.html) |
| WorkSpace | CreateWorkspaces, DescribeWorkspaces, StartWorkspaces, StopWorkspaces, TerminateWorkspaces | `PENDING` → `AVAILABLE`; stop `STOPPING` → `STOPPED`; start `STARTING` → `AVAILABLE`; terminate `TERMINATING` → `TERMINATED` → removed. | [Create](https://docs.aws.amazon.com/workspaces/latest/api/API_CreateWorkspaces.html) · [Describe](https://docs.aws.amazon.com/workspaces/latest/api/API_DescribeWorkspaces.html) · [Start](https://docs.aws.amazon.com/workspaces/latest/api/API_StartWorkspaces.html) · [Stop](https://docs.aws.amazon.com/workspaces/latest/api/API_StopWorkspaces.html) · [Terminate](https://docs.aws.amazon.com/workspaces/latest/api/API_TerminateWorkspaces.html) |
| IP access control group, connection alias | CreateIpGroup, DescribeIpGroups, UpdateRulesOfIpGroup, DeleteIpGroup, CreateConnectionAlias, DescribeConnectionAliases, DeleteConnectionAlias | Stored configuration from the earlier catalog entry, unchanged. | [API reference](https://docs.aws.amazon.com/workspaces/latest/api/welcome.html) |

Every other operation of the pinned model, among them RebootWorkspaces, RebuildWorkspaces, RestoreWorkspace, ModifyWorkspaceProperties, ModifyWorkspaceState, UpdateWorkspaceBundle, CreateWorkspaceImage, CopyWorkspaceImage, the WorkSpaces Pools operations, DescribeAccount and ModifyAccount (BYOL), and the tag operations CreateTags, DescribeTags and DeleteTags, answers `UnknownOperationException` with HTTP 501.

## Directories

A registration names no `DirectoryId`. It needs `WorkspaceDirectoryName` and `UserIdentityType` `CUSTOMER_MANAGED` or `AWS_IAM_IDENTITY_CENTER`; `AWS_IAM_IDENTITY_CENTER` also needs `IdcInstanceArn`. The service assigns a `wsd-` identifier. A request with a `DirectoryId` answers `ResourceNotFoundException` (with `ResourceId`) because WorkSpaces does not use the directories of [AWS Directory Service](aws-directory-service.md), which are records without a domain controller, or `ResourceAlreadyExistsException` for a `wsd-` directory that is already registered. These identity rules are the simulator's: the API reference marks every member optional and states no combination rules.

- The API reference requires the `workspaces_DefaultRole` role before a directory is registered. The simulator reads the native IAM role of that name in the writing transaction and answers `WorkspacesDefaultRoleNotFoundException` when it does not exist. The role ARN is reported as `IamRoleId`. Its trust and permission policies are not read.
- Each `SubnetIds` entry must exist in the native EC2 store of the Region (`InvalidParameterValuesException`). The subnets must lie in one VPC (`UnsupportedNetworkConfigurationException`) and in separate Availability Zones (`OperationNotSupportedException`, as the API reference documents). A subnet named twice is refused.
- `IdcInstanceArn`, `MicrosoftEntraConfig` and `ActiveDirectoryConfig` are stored and echoed without being resolved: no IAM Identity Center instance, Entra tenant, domain or Secrets Manager secret is read. `EnableSelfService` true is refused because self-service permissions are not modelled.
- `WorkspaceType` defaults to `PERSONAL` and `Tenancy` to `SHARED`. The API reference states no defaults; these are the simulator's choices. The API reference requires a BYOL-enabled account for `DEDICATED`; the account's BYOL settings (DescribeAccount, ModifyAccount) are not served, so `DEDICATED` is accepted without that check.
- No `RegistrationCode`, `DirectoryName`, DNS address, security group, self-service, SAML, certificate-based authentication or streaming property is reported, and `ipGroupIds` is empty because AssociateIpGroups is not served.
- The subnets are checked only when the directory is registered. Deleting such a subnet in native EC2 later succeeds, and the directory and its WorkSpaces keep naming the deleted subnet; the simulator does not track that reference.
- `DescribeWorkspaceDirectories` filters by `DirectoryIds`, `WorkspaceDirectoryNames` and the `USER_IDENTITY_TYPE` and `WORKSPACE_TYPE` filters, all of which must match.
- `DeregisterWorkspaceDirectory` needs a `REGISTERED` directory (`InvalidResourceStateException`) and refuses while any WorkSpace of it is not yet `TERMINATED` (`OperationNotSupportedException`, as the API reference documents).
- The live page of the RegisterWorkspaceDirectory reference also lists `WorkspaceOsUserMode`, which the pinned model does not have; it is refused as an unknown member.

## Images and bundles

`ImportWorkspaceImage` records a Windows image (`OperatingSystem.Type` `WINDOWS`, `RequiredTenancy` `DEDICATED`, the operation imports Windows 10 or 11 BYOL images) that is `PENDING` and then `AVAILABLE`. The EC2 AMI named by `Ec2ImageId` is not looked up: the simulator has no native EC2 image store. `IngestionProcess` `BYOL_REGULAR`, `BYOL_REGULAR_WSP`, `BYOL_GRAPHICS_G4DN` and `BYOL_GRAPHICS_G4DN_WSP` are served. `BYOL_GRAPHICS` and `BYOL_GRAPHICSPRO` are refused because the Graphics bundle is not supported as of November 30, 2023 and the GraphicsPro bundle reached end of life on October 31, 2025 ([WorkSpaces quotas](https://docs.aws.amazon.com/workspaces/latest/adminguide/workspaces-limits.html)). The `_BYOP` values are refused because the API reference reserves them for WorkSpaces Core after allow-listing. `Applications` (Microsoft Office subscriptions) and tags are refused. Image names are unique per Region (`ResourceAlreadyExistsException`, the simulator's reading of that modeled error). `DeleteWorkspaceImage` needs an `AVAILABLE` image (`InvalidResourceStateException`) without bundles (`ResourceAssociatedException`). `ImageType` `SHARED` describes nothing because image sharing is not served.

`CreateWorkspaceBundle` needs an existing (`ResourceNotFoundException`) and `AVAILABLE` (`ResourceUnavailableException`) image and a `ComputeType` `Name`. The compute type must match the image: G4DN imports serve `GRAPHICS_G4DN` and `GRAPHICSPRO_G4DN`, the other imports the other offered types, as the IngestionProcess description distinguishes them. `GRAPHICS` and `GRAPHICSPRO` are refused (retired). Capacities must be whole GiB written as digits; the official member is free text, and the simulator needs a number to report the WorkSpace's volume sizes. Bundle names are unique per Region.

`DescribeWorkspaceBundles` describes this account's bundles. `Owner` `AMAZON` is refused because the public bundles that AWS provides are not served, and any other `Owner` value is refused. `DeleteWorkspaceBundle` needs `BundleId` and refuses a bundle used by a WorkSpace that is not `TERMINATED` (`ResourceAssociatedException`).

## WorkSpaces

`CreateWorkspaces` takes up to 25 requests. Each needs a `REGISTERED` directory of type `PERSONAL` and an existing bundle. A request that cannot be met is reported in `FailedRequests` with `ErrorCode` `ResourceNotFoundException`, `InvalidResourceStateException`, `InvalidParameterValuesException` or `ResourceLimitExceededException`; AWS does not document these codes, so they are the simulator's choice. Nothing is stored for a failed request.

- `RunningMode` defaults to `ALWAYS_ON` (the simulator's choice; the reference states no default). `RunningModeAutoStopTimeoutInMinutes` defaults to 60 for `AUTO_STOP` ("By default, AutoStop Time (hours) is set to 1 hour", [Manage the running mode](https://docs.aws.amazon.com/workspaces/latest/adminguide/running-mode.html)) and must be a positive multiple of 60 ("Configured in 60-minute intervals").
- `RunningModeAutoStopTimeoutInMinutes` given with `ALWAYS_ON` is accepted and echoed. Neither the pinned model nor the API reference says whether AWS accepts or ignores it there; this is an unverified difference.
- `ComputeTypeName`, `RootVolumeSizeGib` and `UserVolumeSizeGib` come from the bundle and `Protocols` from the image (`WSP` for `_WSP` imports, `PCOIP` otherwise); a request that names a different value fails.
- The whole request is refused with `InvalidParameterValuesException` for `MANUAL` and user-decoupled WorkSpaces (`WorkspaceName`, `UserName` `[UNDEFINED]`), which the reference reserves for WorkSpaces Core; for `Ipv6Address`, volume encryption and `VolumeEncryptionKey`, because no network interface or volume exists; for `OperatingSystemName` and `GlobalAccelerator`; for tags; and for control characters in `UserName`.
- The user name is not checked against any directory. `DescribeWorkspaces` matches `UserName` without regard to case, as the reference says user names are not case-sensitive. `SubnetId` is the directory's first subnet; no IP address or computer name is reported.
- AutoStop WorkSpaces never stop by themselves: AWS stops them only after a client disconnects ([Manage the running mode](https://docs.aws.amazon.com/workspaces/latest/adminguide/running-mode.html)), and no client connects.

`StartWorkspaces` needs an `AUTO_STOP` WorkSpace in `STOPPED`; `StopWorkspaces` an `AUTO_STOP` WorkSpace in `AVAILABLE`, `IMPAIRED`, `UNHEALTHY` or `ERROR` (only `AVAILABLE` occurs); `TerminateWorkspaces` any state except `SUSPENDED` (which does not occur), and terminating a WorkSpace that is already terminating changes nothing. These rules are the API reference's. Other cases are reported in `FailedRequests` as `OperationNotSupportedException`, `InvalidResourceStateException` or `ResourceNotFoundException`. A repeated identifier is handled once.

`DescribeWorkspaces` accepts one of `WorkspaceIds`, `DirectoryId` (optionally with `UserName`), `BundleId` and `WorkspaceName`, as the reference requires; `WorkspaceName` matches nothing because no user-decoupled WorkSpace exists.

## Quotas

The documented default quotas per account and Region apply ([Amazon WorkSpaces quotas](https://docs.aws.amazon.com/workspaces/latest/adminguide/workspaces-limits.html), [endpoints and quotas](https://docs.aws.amazon.com/general/latest/gr/wsp.html)): 1 WorkSpace (counted until `TERMINATED`), 0 Graphics.g4dn and GraphicsPro.g4dn WorkSpaces, 40 images, 50 custom bundles and 50 registered directories. Quota increases are not modelled. Limits are counted inside the writing transaction, so concurrent creates cannot exceed them.

## Authorization and errors

The [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/workspaces/workspaces.json) lists `workspaces:CreateTags` as an additional action of RegisterWorkspaceDirectory, ImportWorkspaceImage, CreateWorkspaceBundle and CreateWorkspaces; it applies to tags given at creation, which the simulator refuses before authorization, so `workspaces:CreateTags` is never evaluated. It lists no other dependent action for these operations ([list_workspaces](https://docs.aws.amazon.com/service-authorization/latest/reference/list_workspaces.html)). Each request is authorized before any record is read:

| Operation | Action and resource |
| --- | --- |
| RegisterWorkspaceDirectory | `workspaces:RegisterWorkspaceDirectory` on the new (or named) `directory/<id>` |
| DeregisterWorkspaceDirectory | `workspaces:DeregisterWorkspaceDirectory` on `directory/<id>` |
| ImportWorkspaceImage, Describe operations | the operation's action on `*` (no resource type is listed) |
| DeleteWorkspaceImage | `workspaces:DeleteWorkspaceImage` on `workspaceimage/<id>` |
| CreateWorkspaceBundle | `workspaces:CreateWorkspaceBundle` on the new `workspacebundle/<id>` and on `workspaceimage/<id>` |
| DeleteWorkspaceBundle | `workspaces:DeleteWorkspaceBundle` on `workspacebundle/<id>` |
| CreateWorkspaces | `workspaces:CreateWorkspaces` on `directory/<id>`, `workspacebundle/<id>` and the new `workspace/<id>` of every request |
| StartWorkspaces, StopWorkspaces, TerminateWorkspaces | the operation's action on every named `workspace/<id>` |

ARNs have the form `arn:aws:workspaces:<region>:000000000000:<type>/<id>`. One denied resource refuses the whole request and nothing changes. `AccessDeniedException` is HTTP 400, as the API reference documents for the operations that model it (for example RegisterWorkspaceDirectory and DeleteWorkspaceBundle); the operations that do not model it answer the same, and the served reference says so.

Every modeled error is HTTP 400. `ResourceNotFoundException` and `ResourceUnavailableException` carry `ResourceId`. Malformed input answers `InvalidParameterValuesException` where the operation models it; DescribeWorkspaceImages, StartWorkspaces, StopWorkspaces and TerminateWorkspaces model no validation exception, so the catalog engine answers its `ValidationException`.

Lists page by identifier. A page holds `Limit` or `MaxResults` records (at most 25, as the model states) or 25 when none is given, which is the simulator's choice; DescribeWorkspaceBundles has no page-size member and uses 25. `NextToken` continues after the last identifier of the previous page, also across a restart.

## Console

Open **AWS service catalog**, select **Amazon WorkSpaces**. The panel lists WorkSpaces, directories, bundles and images through the Describe operations, following every `NextToken`, and offers **Start**, **Stop** and **Terminate** for the selected WorkSpace where the documented rules allow them. Each list keeps its own error. The generic catalog tabs for IP access control groups and connection aliases remain below.

## Verification

- `go test -race -run 'TestWorkSpaces' ./internal/aws/catalog/ ./internal/aws/` covers the wire shapes, settling on the clock (also well past one interval and across several stop and start cycles), refusals that change nothing, quotas, pagination, restart, Region isolation, allow, implicit deny and explicit deny, concurrent creates, storage failures and the native EC2 and IAM reads.
- `test/e2e/catalog_fixtures/workspaces.json` runs through `test/e2e/aws_catalog_fixtures.py` with two teams, a participant without permissions, a restart and cleanup.
- `test/e2e/workspaces_lifecycle.py` drives the workflow with boto3 against the built binary, including a participant's explicit deny, a restart, a second team and another Region. No CI step runs it; it is run by hand: `python3 -B test/e2e/workspaces_lifecycle.py`.
- `formal/WorkSpacesLifecycle.tla` is a bounded model of the quota, deregistration, AutoStop, denial, termination and Region rules with seven mutants; it is not a proof of the implementation.
