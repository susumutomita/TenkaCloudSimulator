# Amazon FSx

Volumes of FSx for OpenZFS hold files, which [NFS clients](#nfs-clients) on the same computer read and write. FSx for Lustre file systems are records of the Amazon FSx API without a file server. Each team runs its own process, SQLite database and token authority, and every resource belongs to one Region. File caches have [their own page](aws-file-cache.md).

## File system types and protocols

| Type | Records | Protocol |
| --- | --- | --- |
| OpenZFS | File system, root volume, volumes, snapshots and backups | [NFS version 3](#nfs-clients) is served on a port of `127.0.0.1` |
| Lustre | File system without data repository links; backups of persistent deployments | The Lustre protocol is not served |
| ONTAP | Refused (`BadRequest`): its volumes belong to storage virtual machines, which the simulator does not have | NFS, SMB, iSCSI and NVMe over TCP are not served |
| Windows File Server | Refused (`BadRequest`): it joins a Microsoft Active Directory. A directory of AWS Directory Service has no domain controller here, and the simulator never stores credentials to join one | SMB is not served |

Lustre, SMB, iSCSI and NVMe over TCP are protocols of their own, and each would need a new listening port, which is a decision of the project owner. Until then a record of an ONTAP or Windows file system could show nothing that OpenZFS and Lustre do not show already, so both types stay refused.

## NFS clients

Each OpenZFS file system has one port on `127.0.0.1`, which serves NFS version 3 over TCP with MOUNT on the same port. It opens within a second after the file system is created, if the simulator is standalone and uses authentication; see [Local ports](local-ports.md), also for the limits of all ports together. Then DescribeFileSystems answers `AVAILABLE`, and with it the `EndpointIpAddress`. The number of the port is on the list of local ports, because the FSx API has no member for it, and `VolumePath` of DescribeVolumes is the path to mount:

```bash
PORT=$(curl -s -H "X-Simulator-Token: $TOKEN" http://127.0.0.1:4566/_simulator/v1/local-ports |
  jq -r --arg fs "$FILE_SYSTEM_ARN" '.ports[] | select(.resource == $fs).port')
VOLUME=$(aws fsx describe-volumes --volume-ids "$VOLUME_ID" --query 'Volumes[0].OpenZFSConfiguration.VolumePath' --output text)
sudo mount -t nfs -o vers=3,tcp,nolock,port="$PORT",mountport="$PORT" 127.0.0.1:"$VOLUME" /mnt/volume
```

Libraries such as libnfs take the same values without root rights: `nfs://127.0.0.1/<VolumePath>/<file>?version=3&nfsport=$PORT&mountport=$PORT`.

### Who can connect

NFS version 3 has no sign-in: a client names any user it likes. On AWS the security groups and the exports decide who reaches a file system. Here a random part of the path decides, as for the [file shares of Storage Gateway](aws-storagegateway.md#who-can-connect). **Treat `VolumePath` like a password.** A mount shows it to every user of the same computer, in the process list and in `/proc/mounts`.

- The root volume has the path `/fsx-<32 hexadecimal digits>` instead of `/fsx`, which AWS documents, and the volumes below it begin with that. A script that takes `VolumePath` from the API, or that adds the names of volumes to the one of the root volume, works with both; one that has `/fsx` written in it does not. Only the answers of DescribeVolumes, CreateVolume and UpdateVolume have the path. The list of local ports, backups and events do not.
- MOUNT accepts the path of a volume, and of a directory in one. A wrong path and one that the exports close answer `MNT3ERR_ACCES`; below a volume a missing name answers `MNT3ERR_NOENT`, a file `MNT3ERR_NOTDIR`, `..` `MNT3ERR_INVAL` and a name that is too long `MNT3ERR_NAMETOOLONG`. EXPORT and DUMP return empty lists. Each file handle carries a code that only somebody who knows the path of the file system can compute; every call checks the exports again.
- Whoever has the path of one volume can derive that of the root volume. The exports decide what that opens.
- `fsx:DescribeVolumes` is enough to read the path, so somebody who has only this permission can also write files where the exports and the permission bits allow it.
- Whoever has the path keeps access, also after their IAM permission ended. To end that, back up the file system, restore the backup, whose path is new, and delete the old file system.
- A file system that an earlier release created has the path `/fsx`, opens no port and stays `CREATING`. A backup of it can be restored to one that is served.

### Exports

`NfsExports` of the volume decide what a client may do. A volume without them has the default of AWS, `rw` and `crossmnt` for `*`.

| Setting | Behavior |
| --- | --- |
| `Clients` | `*`, an IP address or a CIDR range. Every client of this simulator has the address `127.0.0.1`: entries for other addresses do not admit it. Of several entries that match, an address comes before a range and a range before `*`. |
| No matching entry | The root volume admits nobody. A volume below an admitting one admits its clients with the options of that one: "If an IP address is permitted to mount a parent volume, it is also automatically permitted to mount any of the child volumes." The options are a simulator choice. |
| `rw`, `ro` | `ro` is the default of an entry, as in [exports(5)](https://linux.die.net/man/5/exports). A change answers `NFS3ERR_ROFS`, and so it does on a volume with `ReadOnly`. |
| `root_squash`, `no_root_squash`, `all_squash`, `no_all_squash`, `anonuid=`, `anongid=` | `root_squash` is the default and turns root into the anonymous user, 65534 unless the entry names another one. |
| `crossmnt`, `nocrossmnt` | With `crossmnt` a client that mounts a volume enters the volumes below it and the snapshots. Without it, the default of an entry, a volume below is an empty directory until the client mounts it itself. |
| `sync`, `async`, `no_subtree_check`, `insecure` | Accepted. They ask for what is always so: data is stored when a WRITE answers, and a client can use any port. |
| Every other option, such as `sec=`, `secure`, `fsid=` or `subtree_check` | Refused with `BadRequest`. An earlier release stored it; such a volume is `MISCONFIGURED`, admits nobody, and `LifecycleTransitionReason` names the option. |

Within the exports, the permission bits of files apply to the user that the client names. As these users are not verified, the bits protect against mistakes, not against people. The root directory of a new volume belongs to root with the mode 0755, so a client needs `no_root_squash` to create the first file or to give the directory to another user.

### Files

- READ, WRITE, CREATE, MKDIR, SYMLINK, READLINK, REMOVE, RMDIR, RENAME, SETATTR, READDIR, READDIRPLUS and the read-only calls are served. LINK and MKNOD answer `NFS3ERR_NOTSUPP`, a limit of the simulator. NLM locks, NFS version 4 with its locks and ACLs, UDP, the port mapper and Kerberos are not served, so a mount needs `nolock`.
- A WRITE is stored when it answers (`FILE_SYNC`), and COMMIT has nothing left to do. A file with holes takes room for its data only.
- Access times change only when a client sets them.
- A client that sends a call again after its connection ended gets the first reply, for SYMLINK too, with [the rules of file shares](aws-storagegateway.md#calls-that-a-client-sends-again).
- Files in SQLite survive a restart and are deleted with their volume, snapshot or backup.

The simulator keeps at most 64 MiB of file data and 50,000 files and data blocks for the OpenZFS file systems of all Regions together, with their snapshots and backups. Data is in blocks of up to 128 KiB. A block that a volume shares with its snapshots, clones and backups counts once, and each block counts as 4 KiB at least. After that a client gets `NFS3ERR_NOSPC` and an API operation `ServiceLimitExceeded`, or `BadRequest` for RestoreVolumeFromSnapshot, because the [official operation](https://docs.aws.amazon.com/fsx/latest/APIReference/API_RestoreVolumeFromSnapshot.html) has no such error. What needs no more room, such as REMOVE, still works; FSSTAT reports what is left. Names have at most 255 bytes, a path to mount and the target of a symbolic link 1,024 (the port answers a longer one with the RPC error `GARBAGE_ARGS`), and a READ or WRITE 256 KiB. An operation that takes longer than two seconds is undone and answers `NFS3ERR_JUKEBOX`, after which a client tries again.

## Operations

| Operation | Behavior | IAM |
| --- | --- | --- |
| [CreateFileSystem](https://docs.aws.amazon.com/fsx/latest/APIReference/API_CreateFileSystem.html) | Stores the file system ([States](#states)). An OpenZFS file system gets its root volume in the same transaction. | `fsx:CreateFileSystem` on the file system. AWS also asks for `fsx:TagResource` on a file system that is created with tags; the simulator does not check that yet. |
| [DescribeFileSystems](https://docs.aws.amazon.com/fsx/latest/APIReference/API_DescribeFileSystems.html) | Lists the file systems of the Region, or the named ones. | `fsx:DescribeFileSystems` on `file-system/*` of the Region; AWS asks for `*` |
| [UpdateFileSystem](https://docs.aws.amazon.com/fsx/latest/APIReference/API_UpdateFileSystem.html) | Changes settings on Lustre and OpenZFS file systems; new hardware values are recorded and wait ([Updates](#updates)). | `fsx:UpdateFileSystem` on the file system |
| [DeleteFileSystem](https://docs.aws.amazon.com/fsx/latest/APIReference/API_DeleteFileSystem.html) | Takes the final backup, if any, deletes the file system with its volumes, snapshots and files and answers `DELETING`. | `fsx:DeleteFileSystem` on the file system; for a final backup also `fsx:CreateBackup` on the backup and on the file system, and `fsx:TagResource` on the backup for `FinalBackupTags` |
| [CreateVolume](https://docs.aws.amazon.com/fsx/latest/APIReference/API_CreateVolume.html) | Creates an OpenZFS volume below `ParentVolumeId`, empty or with the files of `OriginSnapshot`. | `fsx:CreateVolume` on the volume and on the snapshot in `OriginSnapshot`; `fsx:TagResource` on the volume if the request has tags |
| [DescribeVolumes](https://docs.aws.amazon.com/fsx/latest/APIReference/API_DescribeVolumes.html) | Lists the volumes of the Region, or the named ones. The filters are `file-system-id` and `storage-virtual-machine-id`, which matches nothing. | `fsx:DescribeVolumes` on `*` |
| [UpdateVolume](https://docs.aws.amazon.com/fsx/latest/APIReference/API_UpdateVolume.html) | Changes the name or the given OpenZFS settings and keeps the others. | `fsx:UpdateVolume` on the volume |
| [DeleteVolume](https://docs.aws.amazon.com/fsx/latest/APIReference/API_DeleteVolume.html) | Deletes the volume with its files and answers `DELETING`. | `fsx:DeleteVolume` on the volume |
| [CreateSnapshot](https://docs.aws.amazon.com/fsx/latest/APIReference/API_CreateSnapshot.html) | Keeps the files of an OpenZFS volume as they are now ([Snapshots](#snapshots)). | `fsx:CreateSnapshot` on the snapshot and on the volume; `fsx:TagResource` on the snapshot if the request has tags |
| [DescribeSnapshots](https://docs.aws.amazon.com/fsx/latest/APIReference/API_DescribeSnapshots.html) | Lists the snapshots of the Region, or the named ones. The filters are `file-system-id` and `volume-id`. `IncludeShared` adds nothing: no other account shares a snapshot. | `fsx:DescribeSnapshots` on `*` |
| [UpdateSnapshot](https://docs.aws.amazon.com/fsx/latest/APIReference/API_UpdateSnapshot.html) | Changes the name. | `fsx:UpdateSnapshot` on the snapshot |
| [DeleteSnapshot](https://docs.aws.amazon.com/fsx/latest/APIReference/API_DeleteSnapshot.html) | Deletes the snapshot with its files and answers `DELETING`. | `fsx:DeleteSnapshot` on the snapshot |
| [RestoreVolumeFromSnapshot](https://docs.aws.amazon.com/fsx/latest/APIReference/API_RestoreVolumeFromSnapshot.html) | Returns the files of a volume to those of a snapshot. | `fsx:RestoreVolumeFromSnapshot` on the snapshot and on the volume |
| [CreateBackup](https://docs.aws.amazon.com/fsx/latest/APIReference/API_CreateBackup.html) | Stores the settings of a file system and its volumes, with the files, as an `AVAILABLE` backup ([Backups](#backups)). | `fsx:CreateBackup` on the backup and on the file system; `fsx:TagResource` on the backup if the request has tags |
| [CreateFileSystemFromBackup](https://docs.aws.amazon.com/fsx/latest/APIReference/API_CreateFileSystemFromBackup.html) | Creates a file system, with its volumes and files, from an `AVAILABLE` backup. | `fsx:CreateFileSystemFromBackup` on the backup and on the file system; `fsx:TagResource` on the file system if the request has tags |
| [DescribeBackups](https://docs.aws.amazon.com/fsx/latest/APIReference/API_DescribeBackups.html) | Lists the backups of the Region, or the named ones. The filters are `file-system-id`, `backup-type`, `file-system-type` and `volume-id`; `BackupIds` overrides them. | `fsx:DescribeBackups` on `*` |
| [DeleteBackup](https://docs.aws.amazon.com/fsx/latest/APIReference/API_DeleteBackup.html) | Deletes the backup with its files and answers `DELETED`. | `fsx:DeleteBackup` on the backup |
| [TagResource](https://docs.aws.amazon.com/fsx/latest/APIReference/API_TagResource.html), [UntagResource](https://docs.aws.amazon.com/fsx/latest/APIReference/API_UntagResource.html), [ListTagsForResource](https://docs.aws.amazon.com/fsx/latest/APIReference/API_ListTagsForResource.html) | Work on the ARN of a file system, volume, snapshot or backup. | The action of the same name on that ARN |

The actions are the ones the [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_fsx.html) lists, except for the two differences in the table. A volume ARN is `arn:aws:fsx:<region>:<account>:volume/<file system ID>/<volume ID>`, a snapshot ARN `arn:aws:fsx:<region>:<account>:snapshot/<volume ID>/<snapshot ID>`, a backup ARN `arn:aws:fsx:<region>:<account>:backup/<backup ID>`. Tags that a volume, snapshot or backup copies need no further permission. IAM does not apply to files: an NFS client is not a principal of AWS.

Volumes and snapshots are deleted without a check of their own in three cases. A policy that denies `fsx:DeleteVolume` or `fsx:DeleteSnapshot` on one of them does not keep it:

- DeleteFileSystem deletes the root volume and its snapshots and, with `DELETE_CHILD_VOLUMES_AND_SNAPSHOTS`, every other volume of the file system. No permission on a volume is checked. The reference lists no `fsx:DeleteVolume` for this operation.
- RestoreVolumeFromSnapshot with `DELETE_INTERMEDIATE_SNAPSHOTS` and `DELETE_CLONED_VOLUMES` deletes the newer snapshots and their clones. The reference lists only the operation's own action.
- DeleteVolume with that option deletes every volume below the named one, their snapshots and the clones of these. Only `fsx:DeleteVolume` on the named volume is checked. The reference gives `volume` as the resource type and does not say whether AWS also checks each volume below, so this is a simulator choice.

CreateFileSystemFromBackup creates the volumes of the backup without a check of `fsx:CreateVolume`, which the reference does not list for it.

Backups are never deleted with a file system or volume.

A `ClientRequestToken` on a create operation replays the stored resource for 24 hours (a local limit). On UpdateFileSystem it answers the file system as it is now, without a second change. On UpdateVolume and on deletions it is accepted without a replay.

## States

A state says what is so when the request is answered:

- An OpenZFS file system is `AVAILABLE` while its port is open, that is, while clients can mount it, and its volumes are `AVAILABLE` with it. The answers to CreateFileSystem and CreateVolume come before that, with `CREATING` and `PENDING`. The states stay so when no port opens: in a Battle, with `--allow-remote` or `--unsafe-no-auth`, beyond the 64th port and for a file system of an earlier release. `LifecycleTransitionReason` of the volume then says why.
- A Lustre file system stays `CREATING`, because nobody can use it.
- An update of the hardware stays `PENDING`, which AWS defines as "Amazon FSx is waiting to process the administrative action".
- Snapshots and backups are `AVAILABLE` at once: they are complete when the request is answered.

The AWS documentation does not say what CreateVolume, UpdateFileSystem, CreateSnapshot and CreateBackup answer while a file system is `CREATING`. The simulator accepts them.

## OpenZFS

The rules come from the [CreateFileSystem](https://docs.aws.amazon.com/fsx/latest/APIReference/API_CreateFileSystemOpenZFSConfiguration.html) and [volume](https://docs.aws.amazon.com/fsx/latest/APIReference/API_CreateOpenZFSVolumeConfiguration.html) references:

- The deployment types are `SINGLE_AZ_1`, `SINGLE_AZ_2`, `SINGLE_AZ_HA_1` and `SINGLE_AZ_HA_2` with `SSD` storage from 64 to 524,288 GiB. Throughput must be a value documented for the generation. `MULTI_AZ_1` needs endpoint addresses and routes in a VPC and is refused, as is Intelligent-Tiering.
- The root volume is named `fsx`; its path has [a random part](#who-can-connect). Other volumes have the path of their parent volume with `/<name>`, at most 32 levels below the root volume and at most 100 per file system. A path has at most 1,024 bytes, because a client of this port cannot mount a longer one; AWS allows [2,048 characters](https://docs.aws.amazon.com/fsx/latest/APIReference/API_OpenZFSVolumeConfiguration.html). A client enters a volume of an earlier release with a longer path from the volume above it. Names are unique below one parent volume, and a file or directory in the root directory of the parent volume cannot have the name of a new volume. Renaming a volume changes the paths below it; clients that use it keep it.
- [SSD IOPS](https://docs.aws.amazon.com/fsx/latest/OpenZFSGuide/performance-ssd.html): `AUTOMATIC` reports 3 per GiB, up to the maximum of the file system: 160,000 for `SINGLE_AZ_1` and `SINGLE_AZ_HA_1`, 400,000 for `SINGLE_AZ_2` and `SINGLE_AZ_HA_2`. `USER_PROVISIONED` accepts 3 to 1,000 per GiB, up to the same maximum. AWS allows only 50 per GiB in some Regions; the simulator uses 1,000 in all of them.
- A quota cannot be larger than the quota of the parent volume. If the parent volume has none, the quota is not compared. A reservation cannot be larger than the quota of the same volume: AWS does not document this case, and OpenZFS refuses it.
- All reservations of a file system must fit in `StorageCapacity`, and all reservations below a volume in the quota of that volume, at any depth. A volume counts with its own reservation or, if that is more, with what the volumes below it count: a volume that reserves 30 GiB and has a child volume that reserves 20 GiB takes 30 GiB. AWS does not document how nested reservations add up; this is the rule of the [OpenZFS `reservation` property](https://openzfs.github.io/openzfs-docs/man/master/7/zfsprops.7.html), which includes the descendants.
- `-1` removes a quota or a reservation; for a quota so does `0`, a simulator choice. The simulator refuses both on the root volume, although the AWS guide mentions [a quota of the root volume](https://docs.aws.amazon.com/fsx/latest/OpenZFSGuide/managing-storage-capacity.html).
- Quotas, reservations and the quotas of users and groups are in whole GiB, and the simulator keeps [64 MiB](#files), so none is ever reached. Compression and record size change nothing that a client sees. All of them are stored.
- `CopyTagsToVolumes` and `CopyTagsToBackups` copy the tags of the file system when a request gives none, and `CopyTagsToSnapshots` those of the volume.
- Deleting a volume that has volumes below it, snapshots or clones, or a file system that has more than its root volume, needs the option `DELETE_CHILD_VOLUMES_AND_SNAPSHOTS`. The root volume goes only with its file system.
- A deletion takes a final backup unless `SkipFinalBackup` is `true`, as in AWS. The delete dialog of the console has a field for `OpenZFSConfiguration`: enter `{"SkipFinalBackup": true}` to decline the backup, and `"Options": ["DELETE_CHILD_VOLUMES_AND_SNAPSHOTS"]` for a file system with more volumes. The dialog for a volume offers its `Options` the same way.

## Snapshots

A [snapshot](https://docs.aws.amazon.com/fsx/latest/OpenZFSGuide/snapshots-openzfs.html) keeps the files of one volume, without the volumes below it. At most 100 exist per Region (a local limit).

- Clients read them in `.zfs/snapshot/<name>` of the volume, a directory that no listing shows. As in AWS, the export needs `crossmnt`. A path in a snapshot can be mounted too. Every change there answers `NFS3ERR_ROFS`.
- RestoreVolumeFromSnapshot refuses a snapshot that is not the newest one without `DELETE_INTERMEDIATE_SNAPSHOTS`, and one with clones of those newer snapshots without `DELETE_CLONED_VOLUMES`. It is complete when it answers, so `AdministrativeActions` is absent. Files that were created since are `NFS3ERR_STALE` for clients that have them open. A file that comes back under the name of a volume which was created since stays hidden below that volume.
- `OriginSnapshot` of CreateVolume with `CLONE` or `FULL_COPY` begins the new volume with the files of the snapshot. A clone is on the file system of its snapshot, and the snapshot cannot be deleted before it. A full copy can be on another file system of the Region and has no such tie.
- `INCREMENTAL_COPY` belongs to CopySnapshotAndUpdateVolume, which is not implemented, and is refused.

## Updates

### Lustre

In the console, open a Lustre file system and edit **Lustre settings**. Use **Save Lustre settings** to send only the fields you changed. The panel checks the current settings before sending the change and reads the same file system again to confirm the result. If the values changed or the request could not be confirmed, use **Reload Lustre settings** to discard the draft and check the saved values. A concurrent writer can still change the settings between requests.

[UpdateFileSystemLustreConfiguration](https://docs.aws.amazon.com/fsx/latest/APIReference/API_UpdateFileSystemLustreConfiguration.html) accepts `WeeklyMaintenanceStartTime` (UTC, day 1–7 and HH:MM) and [`DataCompressionType`](https://docs.aws.amazon.com/fsx/latest/LustreGuide/data-compression.html) (`NONE` or `LZ4`). Persistent deployments also accept `DailyAutomaticBackupStartTime` (UTC, HH:MM) and `AutomaticBackupRetentionDays` (0–90). Scratch deployments refuse either backup setting. The simulator stores these settings without scheduling maintenance or backups or compressing files. It does not compare the two windows. An unsupported change rejects the whole request.

### OpenZFS

`AutomaticBackupRetentionDays`, `CopyTagsToBackups`, `CopyTagsToVolumes`, `DailyAutomaticBackupStartTime` and `WeeklyMaintenanceStartTime` change at once. The simulator does not compare the two times with each other.

`StorageCapacity`, `DiskIopsConfiguration`, `ThroughputCapacity` and `NetworkType` change disks and network interfaces, which the simulator does not have. After the checks below, the request becomes one [administrative action](https://docs.aws.amazon.com/fsx/latest/APIReference/API_AdministrativeAction.html) `FILE_SYSTEM_UPDATE` with the wanted values in `TargetFileSystemValues`. It stays `PENDING` for good, its `Message` says why, and the file system keeps reporting its present values. For other values in effect, create a new file system or restore a backup with them.

- [Storage](https://docs.aws.amazon.com/fsx/latest/OpenZFSGuide/managing-storage-capacity.html) grows by at least 10 percent, up to 524,288 GiB, and never shrinks. A file system with `USER_PROVISIONED` SSD IOPS must name them again in the same request.
- SSD IOPS need a `Mode` and follow the rules above, for the new storage capacity if the request has one.
- [Throughput](https://docs.aws.amazon.com/fsx/latest/OpenZFSGuide/managing-throughput-capacity.html) must be a value of the deployment type. The API reference allows 64 MB/s for `SINGLE_AZ_HA_1` and the guide starts at 128; the simulator follows the reference.
- While a storage or IOPS update waits, storage, IOPS and throughput cannot be updated, as in AWS while such an update is in progress. The six hours that AWS asks for between two storage updates are therefore never reached. A second update of a waiting throughput or network type is refused too, a simulator choice.
- A storage, throughput, IOPS or network value equal to the present one is ignored, also while an update waits, so a client can send back what it read (a simulator choice). Only `USER_PROVISIONED` SSD IOPS sent with new storage are still checked against that storage.
- `AddRouteTableIds`, `RemoveRouteTableIds`, `EndpointIpv6AddressRange` and `ReadCacheConfiguration` belong to Multi-AZ or Intelligent-Tiering file systems and are refused.

## Backups

CreateBackup accepts an OpenZFS file system and a Lustre file system with a persistent deployment type. A scratch file system and `VolumeId`, which AWS documents for ONTAP volumes, answer `UnsupportedOperation`. A backup holds the description of the file system, the settings of all its volumes and, for OpenZFS, their files. `SizeInBytes` is the size of the data blocks of these files. It holds no snapshots, although AWS backs them up with the volumes. It outlives the file system. At most 100 backups exist per Region, each with at most 64 KiB of settings (local limits). No automatic backup is ever taken, whatever `AutomaticBackupRetentionDays` says.

A deletion of an OpenZFS file system takes a final backup by default, and one of a persistent Lustre file system only with `SkipFinalBackup` `false`. It is stored in the transaction of the deletion and named in `OpenZFSResponse` or `LustreResponse`. Its `Type` is `USER_INITIATED`.

CreateFileSystemFromBackup takes the members that the request leaves out from the backup, except the subnet, the network type (`IPV4` by default), the KMS key and the tags. The volumes are created again with the same names, settings and files and with new IDs, below a root volume with [a new path](#who-can-connect); their own tags and the tie of a clone to its snapshot are not restored, but `CopyTagsToVolumes` works. The documented rules are checked:

- [OpenZFS](https://docs.aws.amazon.com/fsx/latest/OpenZFSGuide/restoring-backups.html): `StorageCapacity` cannot be smaller than in the backup. Above 128 TiB the `KmsKeyId` must be that of the file system that was backed up. `AUTOMATIC` SSD IOPS follow the new storage capacity.
- [Lustre](https://docs.aws.amazon.com/fsx/latest/LustreGuide/restoring-backups.html): deployment type, storage class, storage capacity, throughput per unit and compression must be those of the backup. `FileSystemTypeVersion` is 2.10, 2.12 or 2.15 and not older than in the backup.

Versions of the simulator before this one recorded backups as `FAILED`. Those stay `FAILED` and cannot be restored (`BadRequest`).

## Not implemented

- [CreateVolumeFromBackup](https://docs.aws.amazon.com/fsx/latest/APIReference/API_CreateVolumeFromBackup.html), which AWS has for ONTAP volumes only, CopyBackup, CopySnapshotAndUpdateVolume, storage virtual machines, file system aliases and data repository tasks answer HTTP 501 `UnknownOperationException`.
- `SecurityGroupIds` and more than one subnet ID are refused. The subnet ID is not looked up.
- Lustre updates to storage, networking, throughput, metadata, read caches, logging, root squash and import policies.
- Administrative actions of volumes: UpdateVolume changes the record at once and reports none.

## Verification

- `go test ./internal/aws/catalog -run FSx` and `go test ./internal/server -run OpenZFS`: the API, and files, exports, snapshots, backups and limits with an NFS client of the test.
- `test/e2e/fsx_nfs.py` uses the SDK and libnfs, an independent NFS client, against the built binary. It is not part of CI and is run by hand. No kernel mount was tried.
- `test/e2e/catalog_fixtures/fsx.json` through `test/e2e/aws_catalog_fixtures.py`.
