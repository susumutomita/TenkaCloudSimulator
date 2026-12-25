# Amazon EBS volumes and snapshots

Volumes and snapshots belong to the native EC2 Query API (`2016-11-15`, signing name `ec2`), and the EBS direct APIs (`ebs`, REST JSON, all six operations of the pinned model) read and write the blocks of the same snapshots. Both keep their state in the team's SQLite database, by Region, and it survives a restart. A block has real content: 512 KiB with a verified SHA-256 checksum.

**No instance can attach a volume.** `AttachVolume`, `DetachVolume` and every other EC2 volume or snapshot action not listed below answer `UnsupportedOperation`: the local VM instances have no EBS device, and an attachment that no guest sees would be a false success. A volume is therefore always `available`, and its content changes only by creating it from another snapshot. [Elastic Disaster Recovery](aws-drs.md) and [MGN](aws-mgn.md) also create snapshots and volumes here.

## Operations

| Operation | Local behavior | IAM action and resource |
| --- | --- | --- |
| [CreateVolume](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateVolume.html) | Empty, or with the blocks of a completed snapshot. Zones `a`, `b` and `c` of the Region. The documented sizes, IOPS and throughput of `gp2` (default), `gp3`, `io1`, `io2`, `st1`, `sc1` and `standard`. `ClientToken` is idempotent. | `ec2:CreateVolume` on the volume and on the snapshot used |
| [DescribeVolumes](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeVolumes.html) | IDs, or filters `availability-zone`, `encrypted`, `size`, `snapshot-id`, `status`, `volume-id`, `volume-type`, `tag:<key>`, `tag-key`. | `ec2:DescribeVolumes` on `*` |
| [ModifyVolume](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ModifyVolume.html) | Larger size, other type, IOPS or throughput. The answer is `completed` at once, and there is no waiting time before the next change. | `ec2:ModifyVolume` on the volume |
| [DeleteVolume](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteVolume.html) | Its snapshots stay. | `ec2:DeleteVolume` on the volume |
| [CreateSnapshot](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateSnapshot.html) | Holds the blocks of the volume and is `completed` at once. | `ec2:CreateSnapshot` on the volume and the snapshot |
| [CopySnapshot](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CopySnapshot.html) | A copy in the same or another Region, `completed` at once. Tags of the source are not copied. | `ec2:CopySnapshot` on both snapshots |
| [DescribeSnapshots](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeSnapshots.html) | IDs, owners, or filters `description`, `encrypted`, `owner-id`, `snapshot-id`, `status`, `storage-tier`, `volume-id`, `volume-size`, `tag:<key>`, `tag-key`. | `ec2:DescribeSnapshots` on `*` |
| [DeleteSnapshot](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteSnapshot.html) | Volumes and later snapshots keep the blocks they use. | `ec2:DeleteSnapshot` on the snapshot |
| [CreateTags](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateTags.html), [DeleteTags](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteTags.html) | The tags of volumes and snapshots, by the [rules of the other EC2 resources](ec2-read-discovery.md#native-vpc-tag-editing). A lifecycle policy can give a snapshot more than 50 tags; its tags can then be changed and deleted, but none added. | `ec2:CreateTags`, `ec2:DeleteTags` on the resource |
| [StartSnapshot](https://docs.aws.amazon.com/ebs/latest/APIReference/API_StartSnapshot.html) | A `pending` snapshot, empty or with the blocks of `ParentSnapshotId`, beside which `Encrypted` is refused with any value. It turns to `error` when no block arrives for `Timeout` minutes. | `ebs:StartSnapshot` on the snapshot |
| [PutSnapshotBlock](https://docs.aws.amazon.com/ebs/latest/APIReference/API_PutSnapshotBlock.html) | Stores one block, or replaces it, while the snapshot is `pending`. | `ebs:PutSnapshotBlock` |
| [CompleteSnapshot](https://docs.aws.amazon.com/ebs/latest/APIReference/API_CompleteSnapshot.html) | Checks the number of written blocks and the optional `LINEAR` checksum, then answers `completed`. | `ebs:CompleteSnapshot` |
| [GetSnapshotBlock](https://docs.aws.amazon.com/ebs/latest/APIReference/API_GetSnapshotBlock.html), [ListSnapshotBlocks](https://docs.aws.amazon.com/ebs/latest/APIReference/API_ListSnapshotBlocks.html) | Completed snapshots only. Lists hold the written blocks only. | `ebs:` action of the same name |
| [ListChangedBlocks](https://docs.aws.amazon.com/ebs/latest/APIReference/API_ListChangedBlocks.html) | Compares two snapshots of one lineage: a volume, its snapshots, volumes made from them, copies in the same Region and children by `ParentSnapshotId`. | `ebs:ListChangedBlocks` on both snapshots |

Tags in a create request also need `ec2:CreateTags` on the new resource. A volume ARN is `arn:aws:ec2:<region>:000000000000:volume/<id>`; a snapshot ARN has no account: `arn:aws:ec2:<region>::snapshot/<id>`. For the eight volume and snapshot operations of the EC2 API, `DryRun=true` checks the permissions and answers `DryRunOperation`; `CreateTags` and `DeleteTags` refuse it.

## Storage and limits

Block content is stored once under its checksum, so snapshots, copies and volumes share it, and content that nothing uses is deleted with its last user. `fullSnapshotSizeInBytes` is the number of written blocks times 512 KiB. These are simulator limits of one team, not AWS quotas:

| Limit | Value |
| --- | --- |
| Volumes | 100 |
| Snapshots | 500 |
| Written blocks of one snapshot, including those of its parent | 128 |
| Blocks with different content | 64 (32 MiB) |
| Items of one Describe page, also without `MaxResults` | 100, then `nextToken` |

## Not available

- Attachments, volume status and modification history, encryption with KMS (`Encrypted=true` is refused; blocks are stored unencrypted), Multi-Attach, Outposts, fast snapshot restore, multi-volume snapshots and waiting times.
- Sharing, archiving, locking and importing snapshots, and the [Recycle Bin](https://docs.aws.amazon.com/ebs/latest/userguide/recycle-bin.html): a deleted snapshot is gone.
- `io2` durability, IOPS and throughput are stored and checked, never measured.

The EC2 console page lists volumes and snapshots of the Region; it does not change them.
