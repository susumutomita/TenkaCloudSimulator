# AWS Storage Gateway

The simulator serves AWS Storage Gateway gateways on its own local appliance: a gateway is activated with a single-use key that the appliance endpoint issues, then reports its local disks, takes cache, and holds virtual tapes, cached iSCSI volumes and NFS file shares. An NFS file share serves the objects of its S3 bucket as files to NFS version 3 clients on `127.0.0.1`; this is the storage protocol that issue #279 asks for. Tapes and volumes are records only: no iSCSI target or virtual tape library accepts a connection. The appliance contacts nothing outside the process.

This page records what the pinned official model (botocore 1.41.6, API version 2013-06-30, AWS JSON 1.1, target prefix `StorageGateway_20130630`, signing name `storagegateway`) and the AWS pages below fix, what the simulator decides for itself, and what could not be checked.

Pages read on 2026-12-11: the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/storagegateway/storagegateway.json) (version v1.5), [ActivateGateway](https://docs.aws.amazon.com/storagegateway/latest/APIReference/API_ActivateGateway.html), [Common Errors](https://docs.aws.amazon.com/storagegateway/latest/APIReference/CommonErrors.html), [Storage Gateway endpoints and quotas](https://docs.aws.amazon.com/general/latest/gr/sg.html), the Tape Gateway and Volume Gateway quota pages, and "Getting an activation key" of the Volume Gateway and S3 File Gateway guides. The API reference's error index page, the S3 File Gateway quota page and the tape status page could not be read (they returned only a script stub); tape and volume status lists were therefore not checked.

## The local appliance

A gateway VM gives its activation key as the `activationKey` query parameter of the redirect it answers to an HTTP GET. The simulator's appliance does the same:

```
GET /_simulator/v1/storagegateway/activation?activationRegion=us-east-1
-> 302 Location: /_simulator/console/?activationKey=XXXXX-XXXXX-XXXXX-XXXXX-XXXXX&activationRegion=us-east-1#/storagegateway
```

It needs an authenticated local identity (the team token or a participant token) and is not an AWS API, so no IAM action is checked. Exactly one `activationRegion` that is a Region of the simulator is accepted; anything else is HTTP 400. A key is valid in its Region only, is consumed by ActivateGateway, and expires 30 minutes after it is issued if unused, as the user guide states ("Gateway activation keys expire in 30 minutes if unused"). At most 100 unused keys exist per Region (the simulator's bound); issuing a key removes expired ones.

Every activated gateway reports one network interface, `127.0.0.1`, `HostEnvironment` `OTHER`, `EndpointType` `STANDARD`, `GatewayOperationalState` `ACTIVE`, and two local disks of 150 GiB, `pci-0000:03:00.0-scsi-0:0:1:0` (`/dev/sdb`) and `pci-0000:03:00.0-scsi-0:0:2:0` (`/dev/sdc`), status `present`. This is the simulator appliance's own layout; 150 GiB is the documented minimum cache size. At most 20 gateways exist per Region (the simulator's bound).

## Operations

| Operation | Status | Notes |
| --- | --- | --- |
| ActivateGateway | Served | Consumes the key: unknown or used `ActivationKeyNotFound`, older than 30 minutes `ActivationKeyExpired`, another Region `ActivationKeyInvalid`. `GatewayRegion` must be the Region of the request (`RegionInvalid`). `GatewayType` is `STORED`, `CACHED` (default), `VTL` or `FILE_S3`; `FILE_FSX_SMB` is refused (`NotSupported`) because the reference says "Amazon FSx File Gateway is no longer available to new customers". `GatewayTimezone` is `GMT` or `GMT±h:mm` with 0 to 14 hours (the hour range is the simulator's check). `TapeDriveType` (`IBM-ULT3580-TD5`) and `MediumChangerType` (`STK-L700`, `AWS-Gateway-VTL`, `IBM-03584L32-0402`) are checked and stored but no output reports them. |
| DescribeGatewayInformation, ListGateways | Served | ListGateways is in ARN order, 100 per page by default, with `Marker` (documented). |
| ShutdownGateway, StartGateway | Served | The state changes at once. ShutdownGateway refuses an S3 File Gateway (`NotSupported`), as the reference states. StartGateway of a running gateway succeeds without change. |
| DeleteGateway | Served | Removes the gateway with its tapes, volumes and file shares at once; the reference does not say what happens to them. Used barcodes stay used. A deleted gateway cannot be reactivated. |
| ListLocalDisks, AddCache | Served | AddCache allocates disks of a `CACHED`, `VTL` or `FILE_S3` gateway as `CACHE_STORAGE`; `STORED` is `NotSupported`, an unknown disk `DiskDoesNotExist`, an allocated one `DiskAlreadyAllocated`. |
| CreateTapes, CreateTapeWithBarcode | Served | `VTL` gateways with cache only (`NotSupported`, `NoDisksAvailable`). Size gigabyte aligned (`DiskSizeNotGigAligned`), 100 GiB to 15 TiB; at most 1,500 tapes and 1 PiB per gateway (`MaximumTapeCartridgeCountExceeded`); these are documented quotas. CreateTapes makes `TapeBarcodePrefix` followed by 8 uppercase hexadecimal digits (the simulator's format). A barcode is never reused in a Region, also after deletion; at most 10,000 barcodes are remembered per Region. `PoolId` is `GLACIER`, `DEEP_ARCHIVE` or the ID of a custom tape pool of the Region. `KMSKey` must be set exactly when `KMSEncrypted` is true and is not resolved. |
| DescribeTapes, ListTapes | Served | ARN order, 100 per page by default (documented), with `Marker`. Requested ARNs that do not exist are omitted. |
| DeleteTape | Served | Needs the tape's own gateway (`TapeCartridgeNotFound`). `BypassGovernanceRetention` has no effect because no tape is archived. |
| CreateCachediSCSIVolume | Served | `CACHED` gateways with cache only. 1 byte to 32 TiB, at most 32 volumes per gateway (documented quotas; alignment not checked). `NetworkInterfaceId` must be `127.0.0.1`. `TargetName` is unique per gateway (`TargetAlreadyExists`); the target ARN is `<gateway ARN>/target/iqn.1997-05.com.amazon:<name>`. `SnapshotId` and `SourceVolumeARN` are refused (`NotSupported`). |
| DescribeCachediSCSIVolumes, ListVolumes | Served | All volumes of one describe must be of one gateway (`InvalidParameters`); missing ones are omitted. ListVolumes is in ARN order, 100 per page by default (documented). |
| DeleteVolume | Served | A missing volume is `VolumeNotFound`. |
| CreateNFSFileShare | Served | `FILE_S3` gateways only. `LocationARN` is an S3 bucket ARN, optionally with a prefix ending in `/`; access points and aliases are refused (`NotSupported`). The bucket is not looked up until a client uses the share. `FileShareName` is required with a prefix, takes `a-z A-Z 0-9 - . _` and defaults to the bucket name (the simulator's choice); `Path` is `/`, the name, `-` and 32 random hexadecimal digits, see [NFS clients](#nfs-clients). At most 50 file shares per gateway and one file share per bucket in each Region (documented quotas). |
| DescribeNFSFileShares, ListFileShares, DeleteFileShare | Served | ListFileShares echoes `Marker` and returns `NextMarker`; its page size of 100 is the simulator's choice. A share is removed at once, with or without `ForceDelete`; its objects stay in the bucket. |
| CreateTapePool, ListTapePools, DeleteTapePool | Served | Unchanged from the previous release, except that DeleteTapePool now refuses a pool that still holds a tape, as the reference states for custom pools. |
| AddTagsToResource, RemoveTagsFromResource, ListTagsForResource | Served | Reach gateways, tapes, volumes, file shares and tape pools by ARN. |
| Every other operation of the pinned model | HTTP 501 `UnknownOperationException` | SMB shares, stored volumes, snapshots, archives and retrievals, upload buffers, working storage, bandwidth, maintenance, CHAP, Active Directory, cache reports, file system associations, automatic tape creation and updates of gateways and shares. |

Documented defaults of an NFS file share are reported when the caller omits them: `FileMode` `0666`, `DirectoryMode` `0777`, owner and group `65534` (nfsnobody), `DefaultStorageClass` `S3_STANDARD`, `ObjectACL` `private`, `GuessMIMETypeEnabled` true, `ReadOnly` and `RequesterPays` false, and `EncryptionType` `SseS3`. `ClientList` entries must be IP addresses or CIDR blocks, `CacheStaleTimeoutInSeconds` 0 or 300 to 2,592,000, and `KMSEncrypted`, `EncryptionType` and `KMSKey` must agree.

A tape, volume or file share is complete at once: tapes are `AVAILABLE` with `TapeUsedInBytes` 0 (AWS reports `CREATING` first), volumes `AVAILABLE` and `ATTACHED` with `VolumeType` `CACHED iSCSI`, port 3260, LUN 0 and CHAP disabled, shares `AVAILABLE`.

While a gateway is shut down, every served operation that names it other than StartGateway, DescribeGatewayInformation and ListGateways answers `GatewayNotConnected`, DeleteGateway included, following the ShutdownGateway reference ("After the gateway is shutdown, you cannot call any other API except StartGateway, DescribeGatewayInformation, and ListGateways"). The generic tag operations are not refused.

`ClientToken` of CreateTapes, CreateCachediSCSIVolume and CreateNFSFileShare returns the first result again for the same parameters and is refused (`InvalidParameters`) with other parameters. A token is remembered for 24 hours, at most 10,000 per Region (the simulator's bounds).

## NFS clients

An `AVAILABLE` file share of a running gateway has a port on `127.0.0.1` that speaks NFS version 3 and its MOUNT protocol over TCP. [Local ports](local-ports.md) describes when ports open and how to list them. Take `Path` from DescribeNFSFileShares and the port number from `GET /_simulator/v1/local-ports`:

```bash
sudo mount -t nfs -o vers=3,proto=tcp,mountproto=tcp,port=PORT,mountport=PORT,nolock,hard 127.0.0.1:PATH /mnt/share
nfs-ls "nfs://127.0.0.1PATH?nfsport=PORT&mountport=PORT&version=3"   # libnfs-utils, needs no root
```

`nolock` is needed on AWS as well: a File Gateway does not support NFS file locking.

### Who can connect

NFS version 3 has no sign-in: a client names any user it likes. On AWS the network decides who reaches a gateway. Here the random part of `Path` decides, which AWS does not have. **Treat `Path` like a password.** A mount shows it to every user of the same computer: `mount` has it on its command line, where the process list shows it, and `/proc/mounts` lists it. Only an identity that may call `storagegateway:DescribeNFSFileShares` on the share can read it, and the simulator chooses it once, when it creates the share.

- MOUNT accepts the exact `Path` only. Everything else, a directory below the share included, answers `MNT3ERR_ACCES`. EXPORT and DUMP return empty lists.
- Each file handle carries a code that only this share can compute. A handle that the share did not give out is `NFS3ERR_BADHANDLE`. Handles stay valid over a restart.
- Whoever has the `Path` keeps access, also after their IAM permission ended. Delete the share and create it again to end that; the new share has another `Path`.
- `ClientList` applies: a list that does not include `127.0.0.1` refuses every client of this simulator.
- A share that an earlier release created has no random part and opens no port. Delete it and create it again.

### What a client may do

The share reads and writes S3 with its `Role`. The simulator checks for each NFS operation that the role still trusts `storagegateway.amazonaws.com` and allows `s3:ListBucket` on the bucket and `s3:GetObject`, `s3:PutObject` or `s3:DeleteObject` on the object; a denial is `NFS3ERR_ACCES`. `ReadOnly` answers `NFS3ERR_ROFS` to each change. Within that, the permission bits of files apply to the user that the client names, after `Squash`: `RootSquash` (default) turns root into user 65534, `AllSquash` does that with every user, and `NoSquash` changes no user. As these users are not verified, the bits protect against mistakes, not against people.

| Procedure | Behavior |
| --- | --- |
| GETATTR, LOOKUP, ACCESS, READ, READDIR, READDIRPLUS, FSSTAT, FSINFO, PATHCONF | Served. |
| WRITE, COMMIT | An `UNSTABLE` write is held in memory, where all clients see it, and COMMIT stores the whole file as one S3 object. `DATA_SYNC` and `FILE_SYNC` store it at once. What happens when S3 changes the object before the COMMIT is described [below](#uncommitted-data-and-changes-in-s3). |
| CREATE, MKDIR, REMOVE, RMDIR | Served, with all three CREATE modes. A directory is a folder object whose key ends with `/`. |
| SETATTR | Size, mode, owner, group and times. Only root changes the owner. The attributes of the root directory are the defaults of the share and do not change (`NFS3ERR_PERM`). |
| RENAME | Copies the object to its new key and deletes the old one, in one transaction, so the local S3 needs room for both (`NFS3ERR_NOSPC`). The content type stays: a file made as `page.tmp` and renamed to `page.html` is no `text/html`. A directory with more than 200 objects or 16 MiB, or one that takes longer than two seconds, answers `NFS3ERR_XDEV`, after which `mv` copies the files one by one. |
| SYMLINK, LINK, MKNOD | `NFS3ERR_NOTSUPP`. A gateway [supports no links](https://aws.amazon.com/storagegateway/faqs/) either, so READLINK finds none and answers `NFS3ERR_INVAL`. |
| NLM locks, NFS version 4.1, UDP, port mapper, Kerberos | Not served. |

Permissions, owner and times are stored in the object's user metadata as `file-permissions`, `file-owner`, `file-group`, `file-mtime` and `file-atime`. AWS says that a gateway keeps them in metadata but not under which names; these are the names of [DataSync](https://docs.aws.amazon.com/datasync/latest/userguide/metadata-copied.html), which calls its metadata interoperable with file gateways, as [FSx for Lustre](https://docs.aws.amazon.com/fsx/latest/LustreGuide/posix-metadata-support.html) lists them. An object without them has the defaults of the share. An object whose own metadata leaves no room for them in the 2 KB of S3 cannot be changed (`NFS3ERR_IO`).

### Uncommitted data and changes in S3

The simulator never stores uncommitted data over an object other than the one it was written for; an object with the same ETag counts as the same one, and so does the copy that a RENAME makes. When S3 replaced the object before the COMMIT, all clients read the new object, and:

- WRITE and SETATTR on the connection that wrote the data, and COMMIT on any, fail with `NFS3ERR_IO`. The new object stays as it is, and the failed COMMIT or SETATTR ends the data.
- When another connection changes the file first, that change applies to the new object and ends the old data at once. The client that wrote it then gets no error, but its next WRITE or COMMIT returns another write verifier, which in NFS means that the server lost the data. A client that follows the protocol, such as the one of Linux, writes its data again, over what is there by then.
- When S3 deleted the object, all of them fail with `NFS3ERR_STALE`.

### Calls that a client sends again

A client whose connection ended before the reply to a CREATE, MKDIR, REMOVE, RMDIR, RENAME or SETATTR sends the call again on a new connection. Within two minutes it gets the first reply, and the call does not run twice. The simulator remembers the last 1,000 successful calls, until it stops, and knows a call by its transaction ID, the machine name, the user and the arguments. An equal call is a new one, and runs, when

- the first connection is still open after one second,
- the first or the new connection made another of these calls for the same name (the old one of a RENAME, the file of a SETATTR) after the first call, or
- the first connection wrote to the file after the first call.

The last rule takes the WRITE as a sign that the client has the reply. A client can also send a SETATTR, or a CREATE of a file that exists, and then a WRITE without waiting. Programs that use the asynchronous functions of libnfs can do this; a client that waits for the reply before it writes does not. If its connection ends before the replies, the first call runs again: it truncates what the WRITE stored when its size is 0 and the client sends the WRITE again first, and a SETATTR with a guard answers `NFS3ERR_NOT_SYNC`.

In any other case the simulator cannot tell a new call with an old ID from one that is sent again, so a client must not use an ID twice. If it does, the call answers with success and does nothing. Two programs that make the same lock file with the same ID, one after the other, then both succeed; and when a third program removed the lock in between, the second one gets a success and no lock exists.

### Differences from a gateway on AWS

- There is no cache. A change made in S3 is visible to clients at once, while AWS needs RefreshCache or a cache refresh time. `CacheAttributes` is stored and has no effect.
- Data is in S3 when COMMIT returns; AWS uploads it later. What a connection did not commit is lost when it ends, so that a program that stops in the middle of a file leaves no half object. The write verifier then changes, which tells a client that is still there, such as a mount that connects again, to write the data once more.
- `DefaultStorageClass` `S3_INTELLIGENT_TIERING` applies. The local S3 has no `STANDARD_IA` and `ONEZONE_IA`, so objects of such a share are stored as `STANDARD`. Each change stores the object in the class of the share, also when it had another one.
- `ObjectACL`, `KMSKey` and `EncryptionType`, `RequesterPays`, `NotificationPolicy`, `VPCEndpointDNSName`, `BucketRegion` and `AuditDestinationARN` are stored and have no effect on objects.
- `GuessMIMETypeEnabled` knows about 20 common file extensions; other files are `application/octet-stream`.
- The set-user-ID and set-group-ID bits are stored and have no effect.
- Several clients that write one file at the same time overwrite each other, as on AWS.

Limits: a file holds 8 MiB (`NFS3ERR_FBIG`), the limit of a local S3 object, a path 1,024 and a name 255 bytes (documented). The simulator's own limits are 256 KiB per READ and WRITE, 64 KiB per directory reply and 50,000 names per share. A full local S3 answers `NFS3ERR_NOSPC`, and so does a write when the clients of all local ports together keep 128 MiB in memory; what was written before stays. An operation that takes longer than two seconds is undone and answers `NFS3ERR_JUKEBOX`, after which a client tries again, and so does a READ that finds the memory full. An object whose name cannot be a file name, such as one with an empty part or a control character, is not listed.

## Errors

| Situation | Response |
| --- | --- |
| Invalid, unsupported or refused request, missing resource, limit | `InvalidGatewayRequestException`, HTTP 400, with `error.errorCode` where named above |
| Missing IAM permission | `AccessDeniedException`, HTTP 403 (Common Errors) |
| Operation of the model that is not served | `UnknownOperationException`, HTTP 501 |

The `errorCode` values come from the model's `ErrorCode` list; which code AWS sends in each case is not documented, so the codes are the simulator's choice. Control characters are refused in every text member of the served gateway, tape, volume and file share operations and of AddTagsToResource; there, tag keys may not start with `aws:` (the model's documentation) or repeat, and at most 50 tags are accepted per request. RemoveTagsFromResource accepts any stored key, so tags written by earlier versions stay removable.

## Authorization

Actions follow the service authorization reference: ActivateGateway, ListGateways, ListTapes, ListVolumes and ListFileShares check `*` (they list no resource type), the gateway operations check `arn:aws:storagegateway:<region>:<account>:gateway/<id>`, CreateTapes and CreateTapeWithBarcode the gateway and a custom tape pool, DeleteTape the gateway and the tape, CreateCachediSCSIVolume the gateway and the new volume, DescribeCachediSCSIVolumes and DeleteVolume each volume, DescribeNFSFileShares and DeleteFileShare each share. The JSON's `Operations[].AuthorizedActions` lists `storagegateway:AddTagsToResource` for ActivateGateway, CreateTapes, CreateTapeWithBarcode, CreateCachediSCSIVolume and CreateNFSFileShare, and `iam:PassRole` for CreateNFSFileShare. AddTagsToResource is checked on each new resource ARN only when tags are sent, and `iam:PassRole` on `Role`; the resource each is checked against is the simulator's choice, as that field names no resource. Authorization of the named ARN comes before any read, so a denied caller cannot tell an existing resource from a missing one, and a denied call changes nothing. Tag condition keys are not evaluated.

## State

Gateways, tapes, volumes and file shares are rows of `aws_catalog_resources`; activation keys, used barcodes and client tokens live in `aws_storagegateway_activation_keys`, `aws_storagegateway_barcodes` and `aws_storagegateway_tokens`. `aws_storagegateway_files` numbers the files that NFS clients have seen and goes with the share; the files themselves are objects of the local S3. State survives a restart and is isolated by Region: an ARN of another Region is `GatewayNotFound` or omitted. Start-up stores no row. Tape pools written by the previous release keep working.

## Console

The catalog page of AWS Storage Gateway shows a panel above the tape pools: get an activation key from the appliance, activate a gateway, select it to see its state, disks, tapes, cached volumes or NFS file shares (all pages of each list), shut it down or start it, allocate a disk as cache, create and delete tapes, volumes and file shares, and delete the gateway. Text is English and Japanese.

## Verification

- `go test ./internal/aws/catalog -run TestStorageGateway` and `go test ./internal/server -run TestStorageGatewayAppliance`: wire shapes, refusals without side effects, limits, restart, Region isolation, IAM allow, deny and explicit deny, a participant through the server, markers, 501, storage faults, concurrency and tape pools of the previous release.
- `go test ./internal/server -run 'TestAFileShareServesNFSClients|TestFileShareSettingsDecideOnNFSClients'`: mounting, handles, reads, writes and the write verifier, rename, roles, `ReadOnly`, `ClientList`, restart, deletion and malformed calls.
- `test/e2e/storagegateway_nfs.py` uses the tools and the library of libnfs, an independent NFS client, against the built binary. It is run by hand as well.
- `test/e2e/catalog_fixtures/storagegateway.json` through `test/e2e/aws_catalog_fixtures.py`.
- `test/e2e/storagegateway_appliance.py` drives the SDK, a restart and the console against the built binary. It is not part of `test/e2e/check.py` or CI and is run by hand: `SIMULATOR_BINARY=dist/tenkacloud-simulator python -B test/e2e/storagegateway_appliance.py`.
- The finite model `formal/StorageGatewayAppliance.tla` checks single-use, unexpired, same-Region keys, the tape preconditions, barcode non-reuse, removal of tapes with their gateway, the shutdown and file-gateway rules and that a denied call changes nothing. It does not cover NFS. It is bounded model checking, not an implementation proof.
