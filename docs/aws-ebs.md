# Amazon EBS volumes and snapshots

Volumes and snapshots belong to the native EC2 Query API (`2016-11-15`, signing name `ec2`), and the EBS direct APIs (`ebs`, REST JSON, all six operations of the pinned model) read and write the blocks of the same snapshots. Both keep their state in the team's SQLite database, by Region, and it survives a restart. A block has real content: 512 KiB with a verified SHA-256 checksum.

**No instance can attach a volume.** `AttachVolume`, `DetachVolume` and every other EC2 volume or snapshot action not listed below answer `UnsupportedOperation`: the local VM instances have no EBS device, and an attachment that no guest sees would be a false success. A volume is therefore always `available`, and its content is what its snapshot or source volume had. [Elastic Disaster Recovery](aws-drs.md) and [MGN](aws-mgn.md) also create snapshots and volumes here.

## Operations

| Operation | Local behavior | IAM action and resource |
| --- | --- | --- |
| [CreateVolume](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateVolume.html) | Empty, or with the blocks of a completed snapshot. Zones `a`, `b` and `c` of the Region. The documented sizes, IOPS and throughput of `gp2` (default), `gp3`, `io1`, `io2`, `st1`, `sc1` and `standard`. `ClientToken` is idempotent. | `ec2:CreateVolume` on the volume and on the snapshot used |
| [DescribeVolumes](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeVolumes.html) | IDs, or filters `availability-zone`, `encrypted`, `size`, `snapshot-id`, `status`, `volume-id`, `volume-type`, `tag:<key>`, `tag-key`. | `ec2:DescribeVolumes` on `*` |
| [ModifyVolume](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ModifyVolume.html) | Larger size, other type, IOPS or throughput. The answer is `completed` at once, and there is no waiting time before the next change. | `ec2:ModifyVolume` on the volume |
| [DeleteVolume](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteVolume.html) | Its snapshots stay. | `ec2:DeleteVolume` on the volume |
| [CopyVolumes](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CopyVolumes.html) | A copy in the zone of the source with its content, `available` at once. `gp2` without `VolumeType`; not smaller than the source. Tags of the source are not copied. `ClientToken` is idempotent. | `ec2:CopyVolumes` on both volumes |
| [DescribeVolumesModifications](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeVolumesModifications.html) | The last `ModifyVolume` of each volume, always `completed`. A volume that never changed is not listed. | `ec2:DescribeVolumesModifications` on `*` |
| [DescribeVolumeStatus](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeVolumeStatus.html) | Always `ok`: nothing here can impair a stored block. No events and no actions. | `ec2:DescribeVolumeStatus` on `*` |
| [DescribeVolumeAttribute](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeVolumeAttribute.html), [ModifyVolumeAttribute](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ModifyVolumeAttribute.html) | `autoEnableIO` is stored and changes nothing. `productCodes` is empty. | The same action on the volume |
| [CreateSnapshot](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateSnapshot.html) | Holds the blocks of the volume and is `completed` at once. | `ec2:CreateSnapshot` on the volume and the snapshot |
| [CopySnapshot](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CopySnapshot.html) | A copy in the same or another Region, `completed` at once. Tags of the source are not copied. | `ec2:CopySnapshot` on both snapshots |
| [DescribeSnapshots](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeSnapshots.html) | IDs, owners, or filters `description`, `encrypted`, `owner-id`, `snapshot-id`, `status`, `storage-tier`, `volume-id`, `volume-size`, `tag:<key>`, `tag-key`. | `ec2:DescribeSnapshots` on `*` |
| [DeleteSnapshot](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteSnapshot.html) | Volumes and later snapshots keep the blocks they use. | `ec2:DeleteSnapshot` on the snapshot |
| [DescribeSnapshotAttribute](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeSnapshotAttribute.html), [ModifySnapshotAttribute](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ModifySnapshotAttribute.html), [ResetSnapshotAttribute](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ResetSnapshotAttribute.html) | The accounts and the group `all` that may create volumes. See [Sharing](#sharing). | The same action on the snapshot |
| [EnableSnapshotBlockPublicAccess](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_EnableSnapshotBlockPublicAccess.html), [DisableSnapshotBlockPublicAccess](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DisableSnapshotBlockPublicAccess.html), [GetSnapshotBlockPublicAccessState](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_GetSnapshotBlockPublicAccessState.html) | One state per Region. See [Sharing](#sharing). | The same action on `*` |
| [LockSnapshot](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_LockSnapshot.html), [UnlockSnapshot](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_UnlockSnapshot.html) | See [Locks](#locks). | The same action on the snapshot |
| [DescribeLockedSnapshots](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeLockedSnapshots.html) | Locked snapshots, also with an expired lock. IDs or the filter `lock-state`. | `ec2:DescribeLockedSnapshots` on `*` |
| [ModifySnapshotTier](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ModifySnapshotTier.html), [RestoreSnapshotTier](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_RestoreSnapshotTier.html) | See [Archive tier](#archive-tier). | The same action on the snapshot |
| [DescribeSnapshotTierStatus](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeSnapshotTierStatus.html) | Snapshots that were archived once. Filters `snapshot-id`, `volume-id`, `last-tiering-operation`. | `ec2:DescribeSnapshotTierStatus` on `*` |
| [ListSnapshotsInRecycleBin](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ListSnapshotsInRecycleBin.html), [ListVolumesInRecycleBin](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ListVolumesInRecycleBin.html) | See [Recycle Bin](#recycle-bin). | The same action on `*` |
| [RestoreSnapshotFromRecycleBin](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_RestoreSnapshotFromRecycleBin.html), [RestoreVolumeFromRecycleBin](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_RestoreVolumeFromRecycleBin.html) | See [Recycle Bin](#recycle-bin). | The same action on the snapshot or volume |
| [CreateTags](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateTags.html), [DeleteTags](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteTags.html) | The tags of volumes and snapshots, by the [rules of the other EC2 resources](ec2-read-discovery.md#native-vpc-tag-editing). A lifecycle policy can give a snapshot more than 50 tags; its tags can then be changed and deleted, but none added. | `ec2:CreateTags`, `ec2:DeleteTags` on the resource |
| [StartSnapshot](https://docs.aws.amazon.com/ebs/latest/APIReference/API_StartSnapshot.html) | A `pending` snapshot, empty or with the blocks of `ParentSnapshotId`, beside which `Encrypted` is refused with any value. It turns to `error` when no block arrives for `Timeout` minutes. | `ebs:StartSnapshot` on the snapshot |
| [PutSnapshotBlock](https://docs.aws.amazon.com/ebs/latest/APIReference/API_PutSnapshotBlock.html) | Stores one block, or replaces it, while the snapshot is `pending`. | `ebs:PutSnapshotBlock` |
| [CompleteSnapshot](https://docs.aws.amazon.com/ebs/latest/APIReference/API_CompleteSnapshot.html) | Checks the number of written blocks and the optional `LINEAR` checksum, then answers `completed`. | `ebs:CompleteSnapshot` |
| [GetSnapshotBlock](https://docs.aws.amazon.com/ebs/latest/APIReference/API_GetSnapshotBlock.html), [ListSnapshotBlocks](https://docs.aws.amazon.com/ebs/latest/APIReference/API_ListSnapshotBlocks.html) | Completed snapshots only. Lists hold the written blocks only. | `ebs:` action of the same name |
| [ListChangedBlocks](https://docs.aws.amazon.com/ebs/latest/APIReference/API_ListChangedBlocks.html) | Compares two snapshots of one lineage: a volume, its snapshots, volumes made from them, copies in the same Region and children by `ParentSnapshotId`. | `ebs:ListChangedBlocks` on both snapshots |

Tags in a create request also need `ec2:CreateTags` on the new resource. A volume ARN is `arn:aws:ec2:<region>:000000000000:volume/<id>`; a snapshot ARN has no account: `arn:aws:ec2:<region>::snapshot/<id>`. For the volume and snapshot operations of the EC2 API, `DryRun=true` changes nothing and answers `DryRunOperation`; `CreateTags` and `DeleteTags` refuse it. IAM condition keys of these operations, such as those of snapshot locks, are not evaluated.

## Protecting snapshots

The states below follow from the simulator clock when a request reads them. The EC2 reference names no error code for most of these refusals; the simulator answers `IncorrectState`, and `OperationNotPermitted` for public sharing that is blocked.

### Locks

A [locked snapshot](https://docs.aws.amazon.com/ebs/latest/userguide/ebs-snapshot-lock.html) cannot be deleted, neither by a request nor by Data Lifecycle Manager, Elastic Disaster Recovery or MGN.

| State | Meaning |
| --- | --- |
| `governance` | Can be changed and removed at any time. |
| `compliance-cooloff` | Compliance mode during the `CoolOffPeriod` of 1 to 72 hours: can be changed and removed. |
| `compliance` | Can only be extended, in the same mode and without `CoolOffPeriod`. |
| `expired` | The time has passed; the snapshot can be deleted or locked again. |

A request has either `LockDuration` (1 to 36,500 days) or an `ExpirationDate` in the future. The lock of a `pending` snapshot starts when the snapshot is completed, and is void when the snapshot fails. A changed `LockDuration` counts from the first lock, a simulator choice.

### Archive tier

`ModifySnapshotTier` [archives](https://docs.aws.amazon.com/ebs/latest/userguide/snapshot-archive.html) a completed snapshot and ends its sharing. Its blocks then cannot be read, copied or used for a volume. `RestoreSnapshotTier` brings it back for 1 to 180 days (1 without `TemporaryRestoreDays`), or for good with `PermanentRestore`. Another call during a temporary restore sets a new period from that moment. Archiving and restoring finish at once. There is no minimum archive period, because it is a matter of price, and the content stays in the same database.

### Sharing

Up to 100 account IDs of 12 digits and the group `all` are stored per snapshot. A team has one account, so nobody else can see or use a shared snapshot. While block public access is on, in either mode, adding `all` is refused; settings that exist stay as they are.

### Recycle Bin

The service `rbin` (REST JSON, all ten operations of the pinned model) keeps [retention rules](https://docs.aws.amazon.com/ebs/latest/userguide/recycle-bin.html) per Region. When something deletes a volume or snapshot, also a lifecycle policy, the matching rule with the longest retention moves it to the bin. Without a matching rule it is deleted at once.

| | Behavior |
| --- | --- |
| Tag-level rule | `ResourceTags`: matches a resource with at least one of these tags, key and value |
| Region-level rule | No `ResourceTags`: matches every resource without any of up to five `ExcludeResourceTags` |
| Retention | 1 to 365 days for `EBS_SNAPSHOT`, 1 to 7 days for `EBS_VOLUME`. `EC2_IMAGE` is refused, because the simulator has no AMI backed by EBS snapshots |
| In the bin | Only the four operations above and `CreateTags` and `DeleteTags` find the resource. It cannot be deleted by hand, and it counts towards the limits below |
| Restore | The resource returns with its tags, sharing settings, tier and content |
| End of the retention | No request finds the resource any more. Its content leaves the database when a volume or snapshot is next created or deleted, or a block is written |
| Changed or deleted rule | Applies to later deletions only |
| Lock | `LockRule` needs a Region-level rule without exclusion tags and an unlock delay of 7 to 30 days. A locked rule cannot be changed or deleted until `UnlockRule` was called and the delay has passed |

IAM checks `rbin:<Operation>` on `arn:aws:rbin:<region>:000000000000:rule/<id>`, and `rbin:ListRules` on `*`. A Region holds 250 rules. Not simulated: the activation delay of the first rule, the limit of five rules per tag pair, the tag `aws:recycle-bin:resource-in-bin`, EventBridge events and the `rbin:` condition keys.

## Storage and limits

Block content is stored once under its checksum, so snapshots, copies and volumes share it, and content that nothing uses is deleted with its last user. `fullSnapshotSizeInBytes` is the number of written blocks times 512 KiB. These are simulator limits of one team, not AWS quotas:

| Limit | Value |
| --- | --- |
| Volumes, with those in the Recycle Bin | 100 |
| Snapshots, with those in the Recycle Bin | 500 |
| Accounts that share one snapshot | 100 |
| Written blocks of one snapshot, including those of its parent | 128 |
| Blocks with different content | 64 (32 MiB) |
| Items of one page of a list, also without `MaxResults` | 100, then `nextToken` |

## Not available

- Attachments, `EnableVolumeIO`, encryption with KMS (`Encrypted=true` is refused; blocks are stored unencrypted), Multi-Attach, Outposts, fast snapshot restore, multi-volume snapshots and waiting times.
- Importing snapshots, and use of a shared snapshot by another account.
- `io2` durability, IOPS and throughput are stored and checked, never measured.

The EC2 console page lists volumes and snapshots of the Region; it does not change them. The AWS service catalog has a page for the rules of Recycle Bin.
