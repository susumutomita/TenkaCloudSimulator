# Amazon FSx

File systems, volumes and backups are records of the Amazon FSx API. No file server, network interface or storage exists, and no file data is stored or copied. Each team runs its own process, SQLite database and token authority, and every record belongs to one Region. File caches have [their own page](aws-file-cache.md).

## File system types and protocols

| Type | Records | Protocol |
| --- | --- | --- |
| OpenZFS | File system, root volume, volumes and backups | NFS is not served |
| Lustre | File system without data repository links; backups of persistent deployments | The Lustre protocol is not served |
| ONTAP | Refused (`BadRequest`): its volumes belong to storage virtual machines, which are administered with passwords | NFS, SMB, iSCSI and NVMe over TCP are not served |
| Windows File Server | Refused (`BadRequest`): it joins a Microsoft Active Directory. A directory of AWS Directory Service has no domain controller here, and the simulator never stores credentials to join one | SMB is not served |

Nothing listens for any of these protocols, so nothing can be mounted and no protocol could be verified. No `DNSName` is reported for a file system.

## Operations

| Operation | Behavior | IAM |
| --- | --- | --- |
| [CreateFileSystem](https://docs.aws.amazon.com/fsx/latest/APIReference/API_CreateFileSystem.html) | Stores the file system, which stays `CREATING`. An OpenZFS file system gets its root volume in the same transaction. | `fsx:CreateFileSystem` on the file system. AWS also asks for `fsx:TagResource` on a file system that is created with tags; the simulator does not check that yet. |
| [DescribeFileSystems](https://docs.aws.amazon.com/fsx/latest/APIReference/API_DescribeFileSystems.html) | Lists the file systems of the Region, or the named ones. | `fsx:DescribeFileSystems` on `file-system/*` of the Region; AWS asks for `*` |
| [DeleteFileSystem](https://docs.aws.amazon.com/fsx/latest/APIReference/API_DeleteFileSystem.html) | Deletes the file system with its volumes and answers `DELETING`. | `fsx:DeleteFileSystem` on the file system |
| [CreateVolume](https://docs.aws.amazon.com/fsx/latest/APIReference/API_CreateVolume.html) | Stores an OpenZFS volume below `ParentVolumeId`. | `fsx:CreateVolume` on the volume; `fsx:TagResource` on it if the request has tags |
| [DescribeVolumes](https://docs.aws.amazon.com/fsx/latest/APIReference/API_DescribeVolumes.html) | Lists the volumes of the Region, or the named ones. The filters are `file-system-id` and `storage-virtual-machine-id`, which matches nothing. | `fsx:DescribeVolumes` on `*` |
| [UpdateVolume](https://docs.aws.amazon.com/fsx/latest/APIReference/API_UpdateVolume.html) | Changes the name or the given OpenZFS settings and keeps the others. | `fsx:UpdateVolume` on the volume |
| [DeleteVolume](https://docs.aws.amazon.com/fsx/latest/APIReference/API_DeleteVolume.html) | Deletes the volume and answers `DELETING`. | `fsx:DeleteVolume` on the volume |
| [CreateBackup](https://docs.aws.amazon.com/fsx/latest/APIReference/API_CreateBackup.html) | Records a backup of a file system that is `FAILED`. | `fsx:CreateBackup` on the backup and on the file system; `fsx:TagResource` on the backup if the request has tags |
| [DescribeBackups](https://docs.aws.amazon.com/fsx/latest/APIReference/API_DescribeBackups.html) | Lists the backups of the Region, or the named ones. The filters are `file-system-id`, `backup-type`, `file-system-type` and `volume-id`; `BackupIds` overrides them. | `fsx:DescribeBackups` on `*` |
| [DeleteBackup](https://docs.aws.amazon.com/fsx/latest/APIReference/API_DeleteBackup.html) | Deletes the record and answers `DELETED`. | `fsx:DeleteBackup` on the backup |
| [TagResource](https://docs.aws.amazon.com/fsx/latest/APIReference/API_TagResource.html), [UntagResource](https://docs.aws.amazon.com/fsx/latest/APIReference/API_UntagResource.html), [ListTagsForResource](https://docs.aws.amazon.com/fsx/latest/APIReference/API_ListTagsForResource.html) | Work on the ARN of a file system, volume or backup. | The action of the same name on that ARN |

The actions are the ones the [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_fsx.html) lists, except for the two differences in the table. A volume ARN is `arn:aws:fsx:<region>:<account>:volume/<file system ID>/<volume ID>`, a backup ARN `arn:aws:fsx:<region>:<account>:backup/<backup ID>`. Tags that a volume or backup copies from its file system need no further permission.

Volumes are deleted without a check of their own in two cases. A policy that denies `fsx:DeleteVolume` on such a volume does not keep it:

- DeleteFileSystem deletes the root volume and, with `DELETE_CHILD_VOLUMES_AND_SNAPSHOTS`, every other volume of the file system. Only `fsx:DeleteFileSystem` on the file system is checked. The reference lists no `fsx:DeleteVolume` for this operation. It lists `fsx:CreateBackup` and `fsx:TagResource`, which the simulator does not check because it takes no final backup.
- DeleteVolume with that option deletes every volume below the named one. Only `fsx:DeleteVolume` on the named volume is checked. The reference gives `volume` as the resource type and does not say whether AWS also checks each volume below, so this is a simulator choice.

Backups are never deleted with a file system or volume.

A `ClientRequestToken` on a create operation replays the stored resource for 24 hours (a local limit). On UpdateVolume and on deletions it is accepted without a replay.

## States

A file system stays `CREATING`. The AWS documentation does not say what CreateVolume and CreateBackup answer in that state. The simulator records both requests, with states that claim no result:

- A volume stays `PENDING`, which AWS defines as "Amazon FSx hasn't started creating the volume". `LifecycleTransitionReason` says why.
- A backup is `FAILED` from the start, which AWS defines as "Amazon FSx couldn't finish the backup". `FailureDetails` says why. It reports no size and no progress, and it can never be restored.

## OpenZFS

The rules come from the [CreateFileSystem](https://docs.aws.amazon.com/fsx/latest/APIReference/API_CreateFileSystemOpenZFSConfiguration.html) and [volume](https://docs.aws.amazon.com/fsx/latest/APIReference/API_CreateOpenZFSVolumeConfiguration.html) references:

- The deployment types are `SINGLE_AZ_1`, `SINGLE_AZ_2`, `SINGLE_AZ_HA_1` and `SINGLE_AZ_HA_2` with `SSD` storage from 64 to 524,288 GiB. Throughput must be a value documented for the generation. `MULTI_AZ_1` needs endpoint addresses and routes in a VPC and is refused, as is Intelligent-Tiering.
- The root volume is named `fsx` and has the path `/fsx`. Other volumes are `/fsx/<name>/<name>`, at most 32 levels below it and at most 100 per file system. Names are unique below one parent volume. Renaming a volume changes the paths below it.
- [SSD IOPS](https://docs.aws.amazon.com/fsx/latest/OpenZFSGuide/performance-ssd.html): `AUTOMATIC` reports 3 per GiB, up to the maximum of the file system: 160,000 for `SINGLE_AZ_1` and `SINGLE_AZ_HA_1`, 400,000 for `SINGLE_AZ_2` and `SINGLE_AZ_HA_2`. `USER_PROVISIONED` accepts 3 to 1,000 per GiB, up to the same maximum. AWS allows only 50 per GiB in some Regions; the simulator uses 1,000 in all of them.
- A quota cannot be larger than the quota of the parent volume. If the parent volume has none, the quota is not compared. A reservation cannot be larger than the quota of the same volume: AWS does not document this case, and OpenZFS refuses it.
- All reservations of a file system must fit in `StorageCapacity`, and all reservations below a volume in the quota of that volume, at any depth. A volume counts with its own reservation or, if that is more, with what the volumes below it count: a volume that reserves 30 GiB and has a child volume that reserves 20 GiB takes 30 GiB. AWS does not document how nested reservations add up; this is the rule of the [OpenZFS `reservation` property](https://openzfs.github.io/openzfs-docs/man/master/7/zfsprops.7.html), which includes the descendants.
- `-1` removes a quota or a reservation; for a quota so does `0`, a simulator choice. The simulator refuses both on the root volume, although the AWS guide mentions [a quota of the root volume](https://docs.aws.amazon.com/fsx/latest/OpenZFSGuide/managing-storage-capacity.html).
- NFS exports, compression, record size and user and group quotas are stored and have no effect.
- `CopyTagsToVolumes` and `CopyTagsToBackups` copy the tags of the file system when a request gives none.
- Deleting a volume that has volumes below it, or a file system that has more than its root volume, needs the option `DELETE_CHILD_VOLUMES_AND_SNAPSHOTS`. The root volume goes only with its file system.
- AWS takes a final backup when an OpenZFS file system is deleted, unless `SkipFinalBackup` is `true`. The simulator cannot take one, so it requires `true` and refuses the request otherwise, because AWS would take a backup there. The delete dialog of the console has a field for `OpenZFSConfiguration`; enter `{"SkipFinalBackup": true}`, and add `"Options": ["DELETE_CHILD_VOLUMES_AND_SNAPSHOTS"]` for a file system with more volumes. The dialog for a volume offers its `Options` the same way.

## Backups

CreateBackup accepts an OpenZFS file system and a Lustre file system with a persistent deployment type. A scratch file system and `VolumeId`, which AWS documents for ONTAP volumes, answer `UnsupportedOperation`. The backup keeps the description of its file system and outlives it. No automatic backup is ever taken, whatever `AutomaticBackupRetentionDays` says. At most 100 backups exist per Region (a local limit).

## Not implemented

- UpdateFileSystem, CreateFileSystemFromBackup, CreateVolumeFromBackup, CopyBackup, volume snapshots, storage virtual machines, file system aliases and data repository tasks answer HTTP 501 `UnknownOperationException`.
- `OriginSnapshot`, `SecurityGroupIds` and more than one subnet ID are refused. The subnet ID is not looked up.
- No administrative actions are reported.
