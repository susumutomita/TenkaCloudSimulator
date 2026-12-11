# AWS Storage Gateway

The simulator serves AWS Storage Gateway gateways on its own local appliance: a gateway is activated with a single-use key that the appliance endpoint issues, then reports its local disks, takes cache, and holds virtual tapes, cached iSCSI volumes and NFS file shares as records in the team's SQLite database. No storage protocol is served: no NFS export, iSCSI target or virtual tape library accepts a connection, no byte is cached, uploaded or archived, nothing is written to Amazon S3, and the appliance contacts nothing outside the process. Issue #279 asks for one demonstrated storage protocol; that part is not delivered, so the issue is only partly met.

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
| CreateNFSFileShare | Served | `FILE_S3` gateways only. `LocationARN` is an S3 bucket ARN, optionally with a prefix ending in `/`; access points and aliases are refused (`NotSupported`). The bucket is not looked up or written. `FileShareName` is required with a prefix, takes `a-z A-Z 0-9 - . _` and defaults to the bucket name (the simulator's choice); `Path` is `/` and the name. At most 50 file shares per gateway and one file share per bucket in each Region (documented quotas). |
| DescribeNFSFileShares, ListFileShares, DeleteFileShare | Served | ListFileShares echoes `Marker` and returns `NextMarker`; its page size of 100 is the simulator's choice. A share is removed at once, with or without `ForceDelete`. |
| CreateTapePool, ListTapePools, DeleteTapePool | Served | Unchanged from the previous release, except that DeleteTapePool now refuses a pool that still holds a tape, as the reference states for custom pools. |
| AddTagsToResource, RemoveTagsFromResource, ListTagsForResource | Served | Reach gateways, tapes, volumes, file shares and tape pools by ARN. |
| Every other operation of the pinned model | HTTP 501 `UnknownOperationException` | SMB shares, stored volumes, snapshots, archives and retrievals, upload buffers, working storage, bandwidth, maintenance, CHAP, Active Directory, cache reports, file system associations, automatic tape creation and updates of gateways and shares. |

Documented defaults of an NFS file share are reported when the caller omits them: `FileMode` `0666`, `DirectoryMode` `0777`, owner and group `65534` (nfsnobody), `DefaultStorageClass` `S3_STANDARD`, `ObjectACL` `private`, `GuessMIMETypeEnabled` true, `ReadOnly` and `RequesterPays` false, and `EncryptionType` `SseS3`. `ClientList` entries must be IP addresses or CIDR blocks, `CacheStaleTimeoutInSeconds` 0 or 300 to 2,592,000, and `KMSEncrypted`, `EncryptionType` and `KMSKey` must agree.

A tape, volume or file share is complete at once: tapes are `AVAILABLE` with `TapeUsedInBytes` 0 (AWS reports `CREATING` first), volumes `AVAILABLE` and `ATTACHED` with `VolumeType` `CACHED iSCSI`, port 3260, LUN 0 and CHAP disabled, shares `AVAILABLE`.

While a gateway is shut down, every served operation that names it other than StartGateway, DescribeGatewayInformation and ListGateways answers `GatewayNotConnected`, DeleteGateway included, following the ShutdownGateway reference ("After the gateway is shutdown, you cannot call any other API except StartGateway, DescribeGatewayInformation, and ListGateways"). The generic tag operations are not refused.

`ClientToken` of CreateTapes, CreateCachediSCSIVolume and CreateNFSFileShare returns the first result again for the same parameters and is refused (`InvalidParameters`) with other parameters. A token is remembered for 24 hours, at most 10,000 per Region (the simulator's bounds).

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

Gateways, tapes, volumes and file shares are rows of `aws_catalog_resources`; activation keys, used barcodes and client tokens live in `aws_storagegateway_activation_keys`, `aws_storagegateway_barcodes` and `aws_storagegateway_tokens`. State survives a restart and is isolated by Region: an ARN of another Region is `GatewayNotFound` or omitted. Start-up stores no row. Tape pools written by the previous release keep working.

## Console

The catalog page of AWS Storage Gateway shows a panel above the tape pools: get an activation key from the appliance, activate a gateway, select it to see its state, disks, tapes, cached volumes or NFS file shares (all pages of each list), shut it down or start it, allocate a disk as cache, create and delete tapes, volumes and file shares, and delete the gateway. Text is English and Japanese.

## Verification

- `go test ./internal/aws/catalog -run TestStorageGateway` and `go test ./internal/server -run TestStorageGatewayAppliance`: wire shapes, refusals without side effects, limits, restart, Region isolation, IAM allow, deny and explicit deny, a participant through the server, markers, 501, storage faults, concurrency and tape pools of the previous release.
- `test/e2e/catalog_fixtures/storagegateway.json` through `test/e2e/aws_catalog_fixtures.py`.
- `test/e2e/storagegateway_appliance.py` drives the SDK, a restart and the console against the built binary. It is not part of `test/e2e/check.py` or CI and is run by hand: `SIMULATOR_BINARY=dist/tenkacloud-simulator python -B test/e2e/storagegateway_appliance.py`.
- The finite model `formal/StorageGatewayAppliance.tla` checks single-use, unexpired, same-Region keys, the tape preconditions, barcode non-reuse, removal of tapes with their gateway, the shutdown and file-gateway rules and that a denied call changes nothing. It is bounded model checking, not an implementation proof.
