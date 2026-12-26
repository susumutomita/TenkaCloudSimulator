# AWS Elastic Disaster Recovery

The simulator serves 26 of the 50 operations of the Elastic Disaster Recovery API (`drs`, REST JSON, botocore 1.41.6) from the team's SQLite database, by Region. The disk blocks of a source server are real: each point in time is a set of [EBS snapshots](aws-ebs.md), and a recovery or drill creates EBS volumes from them. Unsigned first-party requests need `X-Simulator-Service: drs`, because MGN has the same `POST /<Operation>` paths.

**No replication agent connects and no instance starts.** The team operator supplies the blocks in place of the AWS Replication Agent. A launch job ends after the volumes, so every server in it has the launch status `FAILED`, with the reason in the job log.

## Supply the disks of a source server

`POST /_simulator/v1/source-servers/disks` is an operator-only control of the simulator, not an AWS API. [MGN](aws-mgn.md#disk-contents-and-launch-jobs) uses the same control. Participants get HTTP 403. The body is at most 12 MiB:

```json
{
  "service": "drs",
  "region": "us-east-1",
  "sourceProperties": {"identificationHints": {"hostname": "web-1"}, "os": {"fullString": "Amazon Linux 2023"}},
  "disks": [{"deviceName": "/dev/sda1", "bytes": 1073741824, "blocks": [{"index": 0, "data": "aGVsbG8="}]}]
}
```

The answer has `sourceServerID`, `timestamp` and one entry of `ebsSnapshotIDs` per disk.

| Member | Rule |
| --- | --- |
| `sourceServerID` | Omit it to register a new source server. Send it for each later report. |
| `sourceProperties` | The official [SourceProperties](https://docs.aws.amazon.com/drs/latest/APIReference/API_SourceProperties.html), up to 8 KiB, with `identificationHints.hostname`. The first report needs it. The simulator sets `disks` and `lastUpdatedDateTime` itself and refuses them, and `recommendedInstanceType`, here. |
| `disks` | All 1 to 4 disks of the server. `bytes` is whole GiB, up to the largest `gp3` volume. Later reports name the same disks in the same order. |
| `blocks` | The blocks that changed since the previous report, at most 16 in one report. A block is 512 KiB; shorter `data` (base64) ends in zeros. A block never supplied reads as zeros. |
| `full` | `true` says that `blocks` is the whole content. It deletes the earlier points in time, and it is the way to change the disks or to continue after someone deleted the newest EBS snapshot. |

One transaction stores one report as one point in time. It creates a completed EBS snapshot per disk, on the basis of the disk's previous snapshot, and records a SHA-256 checksum of the disk's block map. The snapshots have the tag `AWSElasticDisasterRecoveryManaged` with the source server ID, and the server's `stagingAreaTags`. When the [EBS limits](aws-ebs.md#storage-and-limits) of the team are reached, the report answers HTTP 409 and stores nothing. A snapshot of an old point that is [locked](aws-ebs.md#locks) is not deleted with it, and the rules of [Recycle Bin](aws-ebs.md#recycle-bin) apply.

## Operations

| Operation | Local behavior | IAM action and resource |
| --- | --- | --- |
| [DescribeSourceServers](https://docs.aws.amazon.com/drs/latest/APIReference/API_DescribeSourceServers.html) | All filters. `hardwareId` matches the EC2 instance ID, VMware UUID or MAC address in the source properties. | `drs:DescribeSourceServers` on `*` |
| [GetReplicationConfiguration](https://docs.aws.amazon.com/drs/latest/APIReference/API_GetReplicationConfiguration.html), [UpdateReplicationConfiguration](https://docs.aws.amazon.com/drs/latest/APIReference/API_UpdateReplicationConfiguration.html) | The staging area settings of a server. A setting never made is absent, also when a template has one. Only `stagingAreaTags` has an effect, on later snapshots: at most 49 tags with keys of 1 to 128 bytes and values of at most 256 bytes (UTF-8), without the key `AWSElasticDisasterRecoveryManaged`, which the service sets. | The operation's action on the source server |
| [DescribeRecoverySnapshots](https://docs.aws.amazon.com/drs/latest/APIReference/API_DescribeRecoverySnapshots.html) | The points in time with their EBS snapshot IDs, newest first without `order` (the reference names no default). | `drs:DescribeRecoverySnapshots` on the source server |
| [StartRecovery](https://docs.aws.amazon.com/drs/latest/APIReference/API_StartRecovery.html) | A recovery or a drill, from the point in time named or the newest one. See below. | `drs:StartRecovery` on each source server, `drs:TagResource` on the job when it is tagged, and the EC2 actions below |
| [DescribeJobs](https://docs.aws.amazon.com/drs/latest/APIReference/API_DescribeJobs.html) | Newest first, with all filters. | `drs:DescribeJobs` on `*` |
| [DescribeJobLogItems](https://docs.aws.amazon.com/drs/latest/APIReference/API_DescribeJobLogItems.html), [DeleteJob](https://docs.aws.amazon.com/drs/latest/APIReference/API_DeleteJob.html) | The log of a job. Deleting a job keeps its volumes. | The operation's action on the job |
| [StopReplication](https://docs.aws.amazon.com/drs/latest/APIReference/API_StopReplication.html) | `STOPPED`. Deletes the points in time and their EBS snapshots. | `drs:StopReplication` on the source server |
| [StartReplication](https://docs.aws.amazon.com/drs/latest/APIReference/API_StartReplication.html) | Only for a stopped server. The operator can report again. | `drs:StartReplication` on the source server |
| [DisconnectSourceServer](https://docs.aws.amazon.com/drs/latest/APIReference/API_DisconnectSourceServer.html) | `DISCONNECTED`, with the documented changes. Deletes the points in time and their EBS snapshots at once; it takes no more reports. | `drs:DisconnectSourceServer` on the source server |
| [DeleteSourceServer](https://docs.aws.amazon.com/drs/latest/APIReference/API_DeleteSourceServer.html) | Only for a disconnected server. | `drs:DeleteSourceServer` on the source server |
| `Create`, `Describe`, `Update` and `Delete` of launch and replication configuration templates, `PutLaunchAction`, `ListLaunchActions`, `DeleteLaunchAction` | Stored configuration that nothing applies. Launch actions belong to a launch configuration template. | The operation's action on the template |
| `TagResource`, `UntagResource`, `ListTagsForResource` | Templates, source servers and jobs. | The operation's action on the resource |

Stopping, disconnecting and deleting snapshots is the service's own work, so it needs no `ec2:DeleteSnapshot`.

## What a launch does

`StartRecovery` finishes inside the request. For each server it creates one `gp3` volume per disk in zone `a` of the Region, tagged `AWSElasticDisasterRecoveryManaged`, and compares the block map of the volume with the checksum recorded at the report.

The caller needs `ec2:CreateVolume` on each new volume and on each snapshot, and `ec2:CreateTags` on each new volume. The service authorization reference names no EC2 action for `StartRecovery`, but the managed policy [AWSElasticDisasterRecoveryConsoleFullAccess_v2](https://docs.aws.amazon.com/aws-managed-policy/latest/reference/AWSElasticDisasterRecoveryConsoleFullAccess_v2.html) grants these to the caller for requests through the service. The permissions of steps that never run, such as `ec2:RunInstances` and `iam:PassRole`, are not checked. A denial stores nothing.

| Reported | Value and reason |
| --- | --- |
| Job `status` | `COMPLETED`: the job has ended. The other values, `PENDING` and `STARTED`, would say that work continues. |
| `launchStatus` of each server, `lastLaunchResult`, `lifeCycle.lastLaunch.status` | `FAILED`: no conversion ran and no instance exists. `recoveryInstanceID` is absent. |
| Job log | `JOB_START`, then for each server `USING_PREVIOUS_SNAPSHOT`, `LAUNCH_START` and `LAUNCH_FAILED`, then `JOB_END`. No snapshot is taken on demand, because no agent could send new data. |
| `eventData.rawError` of `LAUNCH_FAILED` | The volumes made, their devices, snapshots and checksums, and what did not happen. |

If one of the EBS snapshots is gone or the volume limit is reached, that server gets no volume and the log says why. The other servers of the job are not affected.

To verify a recovery without the operator, create a snapshot of the volume with `ec2:CreateSnapshot` and compare it with the EBS snapshot of the point in time through the [EBS direct APIs](aws-ebs.md): `ListChangedBlocks` finds no difference. The volumes stay until `ec2:DeleteVolume` deletes them.

## States of a source server

| `dataReplicationState` | Meaning here |
| --- | --- |
| `STALLED` | The only state of a server that is not stopped. `dataReplicationError` is `AGENT_NOT_SEEN`, because nothing replicates between two reports. `CONTINUOUS` would be false. |
| `STOPPED`, `DISCONNECTED` | After the operations above. No point in time exists. |

`lagDuration` is the age of the newest point in time. `agentVersion` is absent.

## Limits and refusals

| Limit of the simulator | Value |
| --- | --- |
| Source servers and jobs per Region | 20 and 100 |
| Points in time per server | The newest 10; the EBS snapshots of older ones are deleted |
| Source servers in one job | 20 |
| Templates of each kind per Region, launch actions per template | 20 and 50 |

- `UpdateReplicationConfiguration` refuses `ebsEncryption` other than `NONE` and `ebsEncryptionKeyArn`, because the snapshots are not encrypted, and `pitPolicy`, `autoReplicateNewDisks` and `replicatedDisks`, which nothing could apply.
- `StartRecovery` answers `ConflictException` for a server that does not exist or has no such point in time.
- Recovery instances, failback, reverse replication, source networks, extended source servers, the launch configuration of a source server, `RetryDataReplication` and `InitializeService` answer `UnknownOperationException` with HTTP 501. No service-linked role is needed, so `UninitializedAccountException` never occurs.
