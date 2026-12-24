# Amazon FSx

File systems, volumes and backups are records of the Amazon FSx API. No file server, network interface or storage exists, and no file data is stored or copied. Each team runs its own process, SQLite database and token authority, and every record belongs to one Region. File caches have [their own page](aws-file-cache.md).

## File system types and protocols

| Type | Records | Protocol |
| --- | --- | --- |
| OpenZFS | File system, root volume, volumes and backups | NFS is not served |
| Lustre | File system without data repository links; backups of persistent deployments | The Lustre protocol is not served |
| ONTAP | Refused (`BadRequest`): its volumes belong to storage virtual machines, which the simulator does not have | NFS, SMB, iSCSI and NVMe over TCP are not served |
| Windows File Server | Refused (`BadRequest`): it joins a Microsoft Active Directory. A directory of AWS Directory Service has no domain controller here, and the simulator never stores credentials to join one | SMB is not served |

Nothing listens for any of these protocols, so nothing can be mounted and no protocol could be verified. No `DNSName` is reported for a file system. Serving one needs a new listening port, which is a decision of the project owner. Until then a record of an ONTAP or Windows file system could show nothing that OpenZFS and Lustre do not show already, so both types stay refused.

## Operations

| Operation | Behavior | IAM |
| --- | --- | --- |
| [CreateFileSystem](https://docs.aws.amazon.com/fsx/latest/APIReference/API_CreateFileSystem.html) | Stores the file system, which stays `CREATING`. An OpenZFS file system gets its root volume in the same transaction. | `fsx:CreateFileSystem` on the file system. AWS also asks for `fsx:TagResource` on a file system that is created with tags; the simulator does not check that yet. |
| [DescribeFileSystems](https://docs.aws.amazon.com/fsx/latest/APIReference/API_DescribeFileSystems.html) | Lists the file systems of the Region, or the named ones. | `fsx:DescribeFileSystems` on `file-system/*` of the Region; AWS asks for `*` |
| [UpdateFileSystem](https://docs.aws.amazon.com/fsx/latest/APIReference/API_UpdateFileSystem.html) | Changes the settings of an OpenZFS file system; new hardware values are recorded and wait ([Updates](#updates)). | `fsx:UpdateFileSystem` on the file system |
| [DeleteFileSystem](https://docs.aws.amazon.com/fsx/latest/APIReference/API_DeleteFileSystem.html) | Takes the final backup, if any, deletes the file system with its volumes and answers `DELETING`. | `fsx:DeleteFileSystem` on the file system; for a final backup also `fsx:CreateBackup` on the backup and on the file system, and `fsx:TagResource` on the backup for `FinalBackupTags` |
| [CreateVolume](https://docs.aws.amazon.com/fsx/latest/APIReference/API_CreateVolume.html) | Stores an OpenZFS volume below `ParentVolumeId`. | `fsx:CreateVolume` on the volume; `fsx:TagResource` on it if the request has tags |
| [DescribeVolumes](https://docs.aws.amazon.com/fsx/latest/APIReference/API_DescribeVolumes.html) | Lists the volumes of the Region, or the named ones. The filters are `file-system-id` and `storage-virtual-machine-id`, which matches nothing. | `fsx:DescribeVolumes` on `*` |
| [UpdateVolume](https://docs.aws.amazon.com/fsx/latest/APIReference/API_UpdateVolume.html) | Changes the name or the given OpenZFS settings and keeps the others. | `fsx:UpdateVolume` on the volume |
| [DeleteVolume](https://docs.aws.amazon.com/fsx/latest/APIReference/API_DeleteVolume.html) | Deletes the volume and answers `DELETING`. | `fsx:DeleteVolume` on the volume |
| [CreateBackup](https://docs.aws.amazon.com/fsx/latest/APIReference/API_CreateBackup.html) | Stores the settings of a file system and its volumes as an `AVAILABLE` backup ([Backups](#backups)). | `fsx:CreateBackup` on the backup and on the file system; `fsx:TagResource` on the backup if the request has tags |
| [CreateFileSystemFromBackup](https://docs.aws.amazon.com/fsx/latest/APIReference/API_CreateFileSystemFromBackup.html) | Creates a file system, with its volumes, from an `AVAILABLE` backup. | `fsx:CreateFileSystemFromBackup` on the backup and on the file system; `fsx:TagResource` on the file system if the request has tags |
| [DescribeBackups](https://docs.aws.amazon.com/fsx/latest/APIReference/API_DescribeBackups.html) | Lists the backups of the Region, or the named ones. The filters are `file-system-id`, `backup-type`, `file-system-type` and `volume-id`; `BackupIds` overrides them. | `fsx:DescribeBackups` on `*` |
| [DeleteBackup](https://docs.aws.amazon.com/fsx/latest/APIReference/API_DeleteBackup.html) | Deletes the record and answers `DELETED`. | `fsx:DeleteBackup` on the backup |
| [TagResource](https://docs.aws.amazon.com/fsx/latest/APIReference/API_TagResource.html), [UntagResource](https://docs.aws.amazon.com/fsx/latest/APIReference/API_UntagResource.html), [ListTagsForResource](https://docs.aws.amazon.com/fsx/latest/APIReference/API_ListTagsForResource.html) | Work on the ARN of a file system, volume or backup. | The action of the same name on that ARN |

The actions are the ones the [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_fsx.html) lists, except for the two differences in the table. A volume ARN is `arn:aws:fsx:<region>:<account>:volume/<file system ID>/<volume ID>`, a backup ARN `arn:aws:fsx:<region>:<account>:backup/<backup ID>`. Tags that a volume or backup copies from its file system need no further permission.

Volumes are deleted without a check of their own in two cases. A policy that denies `fsx:DeleteVolume` on such a volume does not keep it:

- DeleteFileSystem deletes the root volume and, with `DELETE_CHILD_VOLUMES_AND_SNAPSHOTS`, every other volume of the file system. No permission on a volume is checked. The reference lists no `fsx:DeleteVolume` for this operation.
- DeleteVolume with that option deletes every volume below the named one. Only `fsx:DeleteVolume` on the named volume is checked. The reference gives `volume` as the resource type and does not say whether AWS also checks each volume below, so this is a simulator choice.

CreateFileSystemFromBackup creates the volumes of the backup without a check of `fsx:CreateVolume`, which the reference does not list for it.

Backups are never deleted with a file system or volume.

A `ClientRequestToken` on a create operation replays the stored resource for 24 hours (a local limit). On UpdateFileSystem it answers the file system as it is now, without a second change. On UpdateVolume and on deletions it is accepted without a replay.

## States

A file system stays `CREATING`. The AWS documentation does not say what CreateVolume, UpdateFileSystem and CreateBackup answer in that state. The simulator accepts them, with states that claim nothing that did not happen:

- A volume stays `PENDING`, which AWS defines as "Amazon FSx hasn't started creating the volume". `LifecycleTransitionReason` says why.
- An update of the hardware stays `PENDING`, which AWS defines as "Amazon FSx is waiting to process the administrative action".
- A backup is `AVAILABLE` at once. It holds everything that a restore can bring back, because the file system has no file data. `SizeInBytes`, which AWS defines as the amount of data the file system would contain after a restore, is 0.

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
- A deletion takes a final backup unless `SkipFinalBackup` is `true`, as in AWS. The delete dialog of the console has a field for `OpenZFSConfiguration`: enter `{"SkipFinalBackup": true}` to decline the backup, and `"Options": ["DELETE_CHILD_VOLUMES_AND_SNAPSHOTS"]` for a file system with more volumes. The dialog for a volume offers its `Options` the same way.

## Updates

UpdateFileSystem serves OpenZFS file systems. A Lustre file system and the configurations of the other types answer `UnsupportedOperation`.

`AutomaticBackupRetentionDays`, `CopyTagsToBackups`, `CopyTagsToVolumes`, `DailyAutomaticBackupStartTime` and `WeeklyMaintenanceStartTime` change at once. The simulator does not compare the two times with each other.

`StorageCapacity`, `DiskIopsConfiguration`, `ThroughputCapacity` and `NetworkType` are work for a file server, and none exists. After the checks below, the request becomes one [administrative action](https://docs.aws.amazon.com/fsx/latest/APIReference/API_AdministrativeAction.html) `FILE_SYSTEM_UPDATE` with the wanted values in `TargetFileSystemValues`. It stays `PENDING` for good, its `Message` says why, and the file system keeps reporting its present values. For other values in effect, create a new file system or restore a backup with them.

- [Storage](https://docs.aws.amazon.com/fsx/latest/OpenZFSGuide/managing-storage-capacity.html) grows by at least 10 percent, up to 524,288 GiB, and never shrinks. A file system with `USER_PROVISIONED` SSD IOPS must name them again in the same request.
- SSD IOPS need a `Mode` and follow the rules above, for the new storage capacity if the request has one.
- [Throughput](https://docs.aws.amazon.com/fsx/latest/OpenZFSGuide/managing-throughput-capacity.html) must be a value of the deployment type. The API reference allows 64 MB/s for `SINGLE_AZ_HA_1` and the guide starts at 128; the simulator follows the reference.
- While a storage or IOPS update waits, storage, IOPS and throughput cannot be updated, as in AWS while such an update is in progress. The six hours that AWS asks for between two storage updates are therefore never reached. A second update of a waiting throughput or network type is refused too, a simulator choice.
- A storage, throughput, IOPS or network value equal to the present one is ignored, also while an update waits, so a client can send back what it read (a simulator choice). Only `USER_PROVISIONED` SSD IOPS sent with new storage are still checked against that storage.
- `AddRouteTableIds`, `RemoveRouteTableIds`, `EndpointIpv6AddressRange` and `ReadCacheConfiguration` belong to Multi-AZ or Intelligent-Tiering file systems and are refused.

## Backups

CreateBackup accepts an OpenZFS file system and a Lustre file system with a persistent deployment type. A scratch file system and `VolumeId`, which AWS documents for ONTAP volumes, answer `UnsupportedOperation`. A backup holds the description of the file system and the settings of all its volumes, and no file data. It outlives the file system. At most 100 backups exist per Region, each with at most 64 KiB of settings (local limits). No automatic backup is ever taken, whatever `AutomaticBackupRetentionDays` says.

A deletion of an OpenZFS file system takes a final backup by default, and one of a persistent Lustre file system only with `SkipFinalBackup` `false`. It is stored in the transaction of the deletion and named in `OpenZFSResponse` or `LustreResponse`. Its `Type` is `USER_INITIATED`.

CreateFileSystemFromBackup creates a file system that stays `CREATING`, like every other. Members that the request leaves out come from the backup, except the subnet, the network type (`IPV4` by default), the KMS key and the tags. The volumes are created again with the same names, paths and settings and with new IDs; their own tags are not restored, but `CopyTagsToVolumes` works. The documented rules are checked:

- [OpenZFS](https://docs.aws.amazon.com/fsx/latest/OpenZFSGuide/restoring-backups.html): `StorageCapacity` cannot be smaller than in the backup. Above 128 TiB the `KmsKeyId` must be that of the file system that was backed up. `AUTOMATIC` SSD IOPS follow the new storage capacity.
- [Lustre](https://docs.aws.amazon.com/fsx/latest/LustreGuide/restoring-backups.html): deployment type, storage class, storage capacity, throughput per unit and compression must be those of the backup. `FileSystemTypeVersion` is 2.10, 2.12 or 2.15 and not older than in the backup.

Versions of the simulator before this one recorded backups as `FAILED`. Those stay `FAILED` and cannot be restored (`BadRequest`).

## Not implemented

- CreateVolumeFromBackup (for ONTAP volumes only), CopyBackup, volume snapshots, storage virtual machines, file system aliases and data repository tasks answer HTTP 501 `UnknownOperationException`.
- `OriginSnapshot`, `SecurityGroupIds` and more than one subnet ID are refused. The subnet ID is not looked up.
- Updates of Lustre file systems.
- Administrative actions of volumes: UpdateVolume changes the record at once and reports none.
