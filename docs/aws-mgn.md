# AWS Transform MGN (Application Migration Service)

The simulator serves the MGN control plane (API name `mgn`, botocore 1.41.6, REST JSON, signing name `mgn`) as stored migration state in the team's SQLite database: source servers, their launch and replication configurations, applications, waves, connectors, the launch and replication configuration templates, inventory imports, and test and cutover jobs. Unsigned first-party requests need `X-Simulator-Service: mgn`, because MGN shares its `POST /<Operation>` paths with Elastic Disaster Recovery.

**No replication agent connects and no instance starts.** No AWS Replication Agent, vCenter client or connector runs, and no replication server, conversion server, test instance or cutover instance exists. Source servers come only from an inventory import and stay `PENDING_INSTALLATION` until the team operator [supplies their disk blocks](#disk-contents-and-launch-jobs). A test or cutover job then creates real [EBS volumes](aws-ebs.md) and compares their checksums, but its launch status is always `FAILED`. `StartReplication`, `StopReplication`, `PauseReplication`, `ResumeReplication`, `RetryDataReplication`, `FinalizeCutover`, `TerminateTargetInstances`, exports, source server and template actions, vCenter clients, network migration operations, `InitializeService` and the other unbound operations return `UnknownOperationException` with HTTP 501.

## Bound operations

| Area | Operations |
| --- | --- |
| Inventory import | `StartImport`, `ListImports`, `ListImportErrors` |
| Source servers | `DescribeSourceServers`, `UpdateSourceServer`, `DisconnectFromService`, `MarkAsArchived`, `DeleteSourceServer`, `ChangeServerLifeCycleState` |
| Launch jobs | `StartTest`, `StartCutover`, `DescribeJobs`, `DescribeJobLogItems`, `DeleteJob` |
| Server configuration | `GetLaunchConfiguration`, `UpdateLaunchConfiguration`, `GetReplicationConfiguration`, `UpdateReplicationConfiguration` |
| Applications and waves | `CreateApplication`, `ListApplications`, `UpdateApplication`, `ArchiveApplication`, `UnarchiveApplication`, `DeleteApplication`, `AssociateSourceServers`, `DisassociateSourceServers`, `CreateWave`, `ListWaves`, `UpdateWave`, `ArchiveWave`, `UnarchiveWave`, `DeleteWave`, `AssociateApplications`, `DisassociateApplications` |
| Connectors and templates | `CreateConnector`, `ListConnectors`, `UpdateConnector`, `DeleteConnector`, `Create/Describe/Update/DeleteLaunchConfigurationTemplate(s)`, `Create/Describe/Update/DeleteReplicationConfigurationTemplate(s)` |
| Tags | `TagResource`, `UntagResource`, `ListTagsForResource` |

## Inventory import

`StartImport` takes `s3BucketSource` (`s3Bucket`, `s3Key` ending in `.csv`, optional `s3BucketOwner`, which must be the simulator account) and an optional `clientToken`.

1. `mgn:StartImport` is evaluated on `*`, then `s3:GetObject` on `arn:aws:s3:::<bucket>/<key>`, both before the object is read: the [import permissions](https://docs.aws.amazon.com/mgn/latest/ug/import-main.html) require the caller to read the object. A denied object answers `AccessDeniedException` (HTTP 403) whether or not it exists.
2. The object is read from the native S3 store of the request's Region. A missing object, an object in another Region and an object over 256 KiB all answer `ResourceNotFoundException` (HTTP 404).
3. The file must be CSV with a header row of `mgn:` columns, each named once, and at most 1000 data rows; otherwise the request is a `ValidationException` and nothing is stored. A leading byte order mark is accepted and rows whose cells are all empty are skipped.
4. Each row is applied in its own SQLite savepoint inside the request's transaction: its wave, then its application (joined to the wave), then its source server (joined to the application). A row that cannot be applied leaves nothing and is recorded as a `VALIDATION_ERROR` with its row number, the IDs it resolved and the reason. The first 200 errors are kept. Long messages can end in `...` to keep the import record within 64 KiB while preserving row numbers and resolved IDs.
5. The import completes inside the request, so the task is returned with `status` `SUCCEEDED` (or `FAILED` when every row failed), `progressPercentage` 100 and the created and modified counts. AWS starts the task asynchronously (`PENDING`, then `STARTED`); the simulator never reports those states.
6. A `clientToken` replays the first import for 24 hours without reading the object again; the same token with other parameters is a `ConflictException`. The simulator keeps at most 100 imports per Region (`ServiceQuotaExceededException`, HTTP 402).

Rows follow the [Inventory Import parameters](https://docs.aws.amazon.com/mgn/latest/ug/import-parameters.html) page:

| Columns | Treatment |
| --- | --- |
| `mgn:account-id`, `mgn:region` | Optional; must be the simulator account and the request's Region. |
| `mgn:server:id`, `mgn:server:user-provided-id` | `mgn:server:id` must name an existing server; otherwise the server is found by user-provided ID (Unicode case-insensitive, up to 256 characters) or created as `PENDING_INSTALLATION`, `AGENT_BASED`. Both together rename the user-provided ID; it stays unique per Region. |
| `mgn:server:fqdn-for-action-framework` | Stored as `fqdnForActionFramework` (up to 256 characters). |
| `mgn:app:id`, `mgn:app:name`, `mgn:app:description`, `mgn:wave:id`, `mgn:wave:name`, `mgn:wave:description` | An ID must exist. With a name alone, the first match is updated or a new resource is created. Names and descriptions follow the API limits of 256 and 600 characters respectively. Conflicts retain the resolved IDs of existing resources in the row error. |
| `mgn:server:tag:<key>`, `mgn:app:tag:<key>`, `mgn:wave:tag:<key>` | Tags of the resource; `mgn:TagResource` is evaluated on the resource for each tag change, as the service authorization reference lists it as a dependent action of `StartImport`. A denied tag fails the row. |
| `mgn:launch:boot-mode`, `copy-private-ip`, `operating-system-licensing` (BYOL or LI), `start-instance` (launchDisposition), `map-tagging`, `map-tag-value`, `transfer-server-tags` (copyTags) | Set in the server's launch configuration. |
| `mgn:replication:associate-default-security-group`, `bandwidth-throttling`, `create-public-ip`, `data-replication-routing`, `default-large-staging-disk-type`, `ebs-encryption`, `ebs-encryption-key-arn`, `replication-server-instance-type`, `security-group-id:<n>`, `staging-area-subnet-id`, `staging-area-tag:<key>`, `use-dedicated-replication-server`, `use-fips-endpoint` | Set in the server's replication configuration; security group columns are numbered from 0 without gaps. The same encryption rules apply to imports and API updates. Only an effective `CUSTOM` mode accepts a key, and switching to `DEFAULT` clears the stored key. |
| Every other column (`mgn:server:platform`, network interfaces, volumes and EC2 launch template members, post-launch actions, instance profile, instance type, placement, `map-tag-key`, storage type, FSx for ONTAP, internet protocol, Local Zone snapshots, `mgn:launch:default:ebs:*`) | The row fails: the simulator has no EC2 launch template, storage defaults or post-launch actions to apply them to. |

Further row rules: names and user-provided IDs are matched against the current values, so a resource renamed by an earlier import or by `UpdateApplication`/`UpdateWave` is found by its new name only; a row that sets a property must identify its resource; a row that names a server and a wave must name an application; two applied rows of one import may not set different values of the same member of the same resource (a refused row constrains nothing, and its error names only resources that already existed); archived servers, applications and waves cannot be changed by import; a server already in another application, or an application already in another wave, fails the row instead of moving; the per-application, per-wave and non-archived server quotas below apply.

`ListImports` lists imports in creation order with the `importIDs` filter. `ListImportErrors` is authorized on `arn:aws:mgn:<region>:<account>:import/<id>` before the import is read; an unknown import is a `ValidationException`, as the operation models no not-found error. Both page with `maxResults` (1-1000, default 1000) and an opaque `nextToken`.

## Source servers

| Operation | Behaviour |
| --- | --- |
| `DescribeSourceServers` | Creation order; filters `sourceServerIDs` (each once), `isArchived`, `lifeCycleStates`, `replicationTypes`, `applicationIDs`; `maxResults` 1-1000, default 1000. Servers report `sourceServerID`, `arn`, `userProvidedID`, `fqdnForActionFramework`, `applicationID`, `replicationType`, `isArchived`, `lifeCycle` (`state`, `addedToServiceDateTime`), `connectorAction` and `tags`, and after a disk report `sourceProperties` and `dataReplicationInfo`. No launched instance or vCenter client exists. |
| `UpdateSourceServer` | Sets `connectorAction`: `connectorArn` must name a connector of the Region; `credentialsSecretArn` is stored and never read. An empty `connectorAction` clears it; no `connectorAction` changes nothing. |
| `DisconnectFromService` | Records `DISCONNECTED`. A server that is already disconnected or archived is a `ConflictException`. The staged EBS snapshots are deleted at once; volumes of launch jobs stay. No agent is uninstalled. |
| `MarkAsArchived` | Only `DISCONNECTED` or `CUTOVER` servers, as the API reference says; otherwise, or when already archived, `ConflictException`. |
| `DeleteSourceServer` | Deletes any stored server with its configurations, application membership and staged EBS snapshots. HTTP 204. |
| `ChangeServerLifeCycleState` | The API reference allows it only for launchable servers (`dataReplicationInfo.lagDuration` set). A server with a disk report can move to `READY_FOR_TEST` or `READY_FOR_CUTOVER`. `CUTOVER` is a `ConflictException`, because no cutover instance exists. A server without staged data answers every valid request with `ConflictException`. |
| `Get/UpdateLaunchConfiguration` | Stored members: `bootMode`, `copyPrivateIp`, `copyTags`, `enableMapAutoTagging`, `launchDisposition`, `licensing`, `mapAutoTaggingMpeID`, `name`, `targetInstanceTypeRightSizingMethod`. Members never set are absent and `ec2LaunchTemplateID` is never reported. `postLaunchActions` is refused. |
| `Get/UpdateReplicationConfiguration` | Stored members: the fourteen members of the model except `replicatedDisks`, which is refused when non-empty because no staging disk exists. Only `stagingAreaTags` has an effect, on the EBS snapshots of later disk reports. An update accepts the tags that the model allows, except the key `AWSApplicationMigrationServiceManaged`, which the service sets. An import accepts this key too, and the service overwrites its value. EBS snapshots of the simulator take less than the model allows: with more than 49 staging tags, a key outside 1 to 128 bytes or a value over 256 bytes (UTF-8), a disk report answers HTTP 409 and names `stagingAreaTags` and the server. Correct the tags with `UpdateReplicationConfiguration`, then report again. `ebsEncryption` `CUSTOM` needs `ebsEncryptionKeyArn`; `DEFAULT` removes it and refuses a new one. `stagingAreaTags` keys starting with `aws:` are refused. |

Changing an archived server (`UpdateSourceServer` with a `connectorAction`, `Update*Configuration`, `DisconnectFromService`, an import row) is a `ConflictException`, or a failed row for an import. Every source server operation authorizes `arn:aws:mgn:<region>:<account>:source-server/<id>` before the server is read, so a denied caller learns nothing about its existence. A server of another Region is not found.

Lifecycle states the simulator produces: `PENDING_INSTALLATION` (import) → `READY_FOR_TEST` (first disk report) → `TESTING` (`StartTest`) → `READY_FOR_CUTOVER` (`ChangeServerLifeCycleState`) → `CUTTING_OVER` (`StartCutover`). `DisconnectFromService` leads from each of them to `DISCONNECTED`, after which a server can be archived. `CUTOVER` is never reached.

## Disk contents and launch jobs

The team operator supplies the blocks with `POST /_simulator/v1/source-servers/disks`, an operator-only control that MGN shares with [Elastic Disaster Recovery](aws-drs.md#supply-the-disks-of-a-source-server). Send `"service": "mgn"` and the `sourceServerID` of an imported server; for MGN a report never registers a server. The differences from Elastic Disaster Recovery are:

- Only the newest report is kept, as one EBS snapshot per disk. MGN has no points in time to choose from.
- The snapshots and volumes have the tag `AWSApplicationMigrationServiceManaged` with the source server ID.
- A disconnected or archived server takes no report (HTTP 409). A server with `ebsEncryption` `CUSTOM` takes no report and no launch job (`ConflictException`), because the EBS snapshots and volumes are never encrypted. `DEFAULT` does not encrypt them either.

`dataReplicationState` is `STALLED` with the error `AGENT_NOT_SEEN` after a report, because nothing replicates between two reports, and `DISCONNECTED` after `DisconnectFromService`. `lagDuration` is the age of the newest report.

| Operation | Local behavior | IAM action and resource |
| --- | --- | --- |
| [StartTest](https://docs.aws.amazon.com/mgn/latest/APIReference/API_StartTest.html) | For `READY_FOR_TEST` or `TESTING` servers, at most 20 in one job. The server becomes `TESTING`, as the reference says, although the launch fails. | `mgn:StartTest` on each source server, `mgn:TagResource` on the job when it is tagged, `ec2:CreateVolume` on each new volume and each snapshot, `ec2:CreateTags` on each new volume |
| [StartCutover](https://docs.aws.amazon.com/mgn/latest/APIReference/API_StartCutover.html) | For `READY_FOR_CUTOVER` or `CUTTING_OVER` servers. The server becomes `CUTTING_OVER`. | The same with `mgn:StartCutover` |
| [DescribeJobs](https://docs.aws.amazon.com/mgn/latest/APIReference/API_DescribeJobs.html) | Newest first, with all filters. | `mgn:DescribeJobs` on `*` |
| [DescribeJobLogItems](https://docs.aws.amazon.com/mgn/latest/APIReference/API_DescribeJobLogItems.html) | The log of a job. An unknown job is a `ValidationException`. | `mgn:DescribeJobLogItems` on the job |
| [DeleteJob](https://docs.aws.amazon.com/mgn/latest/APIReference/API_DeleteJob.html) | Its volumes stay. | `mgn:DeleteJob` on the job |

A job creates one `gp3` volume per disk, compares its block map with the checksum of the report and ends inside the request. Its states, its log and the way to verify a volume are those of [Elastic Disaster Recovery](aws-drs.md#what-a-launch-does): job `COMPLETED`, server `FAILED`, and a `LAUNCH_FAILED` item that names the volumes and what did not happen. The launch configuration has no effect on the volumes. The service authorization reference names no EC2 action for these operations; the managed policy [AWSApplicationMigrationEC2Access](https://docs.aws.amazon.com/aws-managed-policy/latest/reference/AWSApplicationMigrationEC2Access.html) grants them to the caller for requests through the service. Deleting staged snapshots is the service's own work, so `DisconnectFromService` and `DeleteSourceServer` need no more permissions than before.

## Applications and waves

`AssociateSourceServers`/`DisassociateSourceServers` (1-50 servers) and `AssociateApplications`/`DisassociateApplications` (1-50 applications) authorize the container ARN and then every member ARN, as the service authorization reference lists both resources. A member already in another container is a `ConflictException` (disassociate first); disassociating a member of another container is a `ConflictException`; repeating an association or disassociating an unassociated member changes nothing. `DeleteApplication` with servers and `DeleteWave` with applications are `ConflictException`s, and an archived application or wave takes no new members (`ConflictException`). `DeleteConnector` for a connector that a source server's `connectorAction` names is a `ValidationException`, the only client error that operation models. The behaviour of AWS in these cases is not documented in the API reference and was not checked against AWS.

## IAM

Actions come from the service authorization reference (`https://servicereference.us-east-1.amazonaws.com/v1/mgn/mgn.json`, read 2026-12-13).

| Operation | Actions | Resource |
| --- | --- | --- |
| `StartImport` | `mgn:StartImport`, dependent `mgn:TagResource` (per tagged resource), and `s3:GetObject` on the object (user guide) | `*`, the resource ARN, the object ARN |
| `ListImports`, `DescribeSourceServers` | The operation's action | `*` |
| `ListImportErrors` | `mgn:ListImportErrors` | The import ARN |
| Source server operations | The operation's action | The source server ARN |
| Launch jobs | [Disk contents and launch jobs](#disk-contents-and-launch-jobs) | |
| `Associate*`, `Disassociate*` | The operation's action | The application or wave ARN, then each member ARN |
| `CreateApplication`, `CreateWave`, `CreateConnector`, `Create*ConfigurationTemplate` | The operation's action and, when the request carries tags, `mgn:TagResource` | The new resource's ARN |

A denied request answers `AccessDeniedException` with HTTP 403, the status the [MGN common errors](https://docs.aws.amazon.com/mgn/latest/APIReference/CommonErrors.html) give.

## Limits

| Limit | Value | Source |
| --- | --- | --- |
| Max non-archived source servers | 4000 per Region | [MGN service quotas](https://docs.aws.amazon.com/mgn/latest/ug/MGN-service-limits.html) |
| Max source servers per application | 200 | Service quotas |
| Max applications per wave | 1000 | Service quotas |
| Applications, waves | 50 each per Region | Simulator (the quota page gives 200 active) |
| Connectors, templates | 20 each per Region | Simulator |
| Import object | 256 KiB, 1000 data rows | Simulator |
| Import errors kept | 200 per import | Simulator |
| Imports kept | 100 per Region | Simulator |
| Launch jobs | 100 per Region, 20 servers in one job | Simulator |
| Tags, `stagingAreaTags` | 50 per resource, keys and values up to 256 characters. For [disk reports](#disk-contents-and-launch-jobs), the staging tags must also fit an EBS snapshot. | Model |

## Console

The catalog console's MGN panel lists source servers with their lifecycle state and application, starts an import from an S3 object, and shows the import history with its errors.

## End-to-end check

`test/e2e/mgn_import.py` drives the real binary with boto3: it puts an inventory CSV into native S3, imports it, reads the servers and configurations, checks an IAM denial and a restart, and cleans up. No CI step runs it; it is run by hand.
