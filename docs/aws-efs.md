# Amazon Elastic File System

The simulator serves Amazon EFS file systems, access points, mount targets and file system policies, and stores small files in the team's SQLite database. **It serves no NFS endpoint.** A mount target records a subnet, Availability Zone, VPC and IPv4 address of the native EC2 store, but nothing listens on that address. EFS clients mount over NFSv4.0 and NFSv4.1 on TCP port 2049 from inside a VPC; the simulator has neither a VPC data plane nor an NFS server, so no EC2 guest, Lambda function, container or host can mount a file system. NFS compatibility is none. Files are read, written, listed and deleted through [one local HTTP path](#files-over-the-local-path) that applies the access point, the POSIX permissions and the IAM decisions an NFS client would meet.

This page records what the pinned official model (botocore 1.41.6, API version 2015-02-01, REST-JSON, signing name `elasticfilesystem`) and the AWS documentation fix, what the simulator decides for itself, and what could not be checked. Pages read on 2026-12-11: the EFS API reference pages of CreateFileSystem, UpdateFileSystem, UpdateFileSystemProtection, DeleteFileSystem, CreateMountTarget, ModifyMountTargetSecurityGroups, DescribeMountTargets and DescribeAccessPoints; "Amazon EFS quotas"; "Deleting EFS file systems"; the AWS General Reference page "Amazon Elastic File System endpoints and quotas"; and the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/elasticfilesystem/elasticfilesystem.json). The EFS User Guide has no Common Errors page (`CommonErrors.html` redirects to the guide's start page), so the status of `AccessDeniedException` is not documented there; the simulator answers it with HTTP 403. Pages read on 2026-12-23 for the policy and the files: PutFileSystemPolicy, DescribeFileSystemPolicy, DeleteFileSystemPolicy, CreationInfo and the user guide pages linked below. EFS has no end-of-support or discontinuation notice for the served operations; `CreateTags`, `DeleteTags` and `DescribeTags` are deprecated in the model and are not served.

## Operations

| Operation | Status | Notes |
| --- | --- | --- |
| CreateFileSystem | Served, HTTP 201 | `CreationToken` is unique per Region: a repeat answers `FileSystemAlreadyExists` (409) with the existing `FileSystemId`. Defaults: `generalPurpose`, `bursting`, not encrypted. Creation is immediate (`available`). |
| DescribeFileSystems | Served | `FileSystemId` (ID or ARN) or `CreationToken` filters; an unknown ID answers `FileSystemNotFound` (404). `Marker`/`NextMarker`, at most 100 per page (the reference: "automatically set to 100"); `Marker` is echoed. |
| UpdateFileSystem | Served, HTTP 202 | `ThroughputMode` and `ProvisionedThroughputInMibps`. |
| UpdateFileSystemProtection | Served | `ENABLED` or `DISABLED`; `REPLICATING` is refused. |
| DeleteFileSystem | Served, HTTP 204 | `FileSystemInUse` (409) while mount targets or access points exist. |
| CreateAccessPoint, DescribeAccessPoints, DeleteAccessPoint | Served | Access points belong to one file system. |
| CreateMountTarget, DescribeMountTargets, DeleteMountTarget | Served | See placement below. |
| DescribeMountTargetSecurityGroups, ModifyMountTargetSecurityGroups | Served | Modify answers 204. |
| [PutFileSystemPolicy](https://docs.aws.amazon.com/efs/latest/APIReference/API_PutFileSystemPolicy.html), [DescribeFileSystemPolicy](https://docs.aws.amazon.com/efs/latest/APIReference/API_DescribeFileSystemPolicy.html), [DeleteFileSystemPolicy](https://docs.aws.amazon.com/efs/latest/APIReference/API_DeleteFileSystemPolicy.html) | Served | See [File system policy](#file-system-policy). |
| TagResource, UntagResource, ListTagsForResource | Served | File systems and access points, by ID or ARN. |
| PutAccountPreferences, DescribeAccountPreferences | Served | Only `LONG_ID`; identifiers are always long (17 hexadecimal digits). |
| CreateReplicationConfiguration, DeleteReplicationConfiguration, DescribeReplicationConfigurations, PutLifecycleConfiguration, DescribeLifecycleConfiguration, PutBackupPolicy, DescribeBackupPolicy, CreateTags, DeleteTags, DescribeTags | HTTP 501 `UnknownOperationException` | Not implemented. |

Lifecycle transitions are immediate: `creating`, `updating` and `deleting` are never reported, and a deleted resource is gone at once (no retention). `SizeInBytes` is the [metered size](#size) of the stored files. `Name` is the value of the `Name` tag. `AvailabilityZoneId` and `NetworkInterfaceId` are never reported: the native EC2 store has no zone IDs and no network interface is created.

## File systems

- `Backup: true` is refused because no automatic backup is taken. For a One Zone file system (`AvailabilityZoneName`) automatic backups default to true, so `Backup: false` is required.
- `AvailabilityZoneName` must be one of the zones the native EC2 store serves for the Region (`<region>a`, `<region>b`, `<region>c`); another value answers `UnsupportedAvailabilityZone` (400). This is the simulator's zone set, not AWS's.
- `maxIO` is refused with Elastic throughput and for One Zone file systems (CreateFileSystem reference: "MaxIO mode is not supported for One Zone file systems or file systems that use Elastic throughput"). The reference names no error code for this; the simulator answers `BadRequest`.
- `KmsKeyId` requires `Encrypted: true` and is stored without contacting KMS.
- `ProvisionedThroughputInMibps` is required with, and only with, the provisioned mode. The upper bound is 3,414 MiBps in us-east-1, us-east-2, us-west-2 and eu-west-1 and 1,024 MiBps in other Regions (General Reference quotas page); above it answers `ThroughputLimitExceeded` (400). Changing to bursting or elastic drops the provisioned value.
- `TooManyRequests` (429): a throughput mode change or a decrease of provisioned throughput within 24 hours (86,400 seconds, General Reference quotas page) of the previous one made through UpdateFileSystem, evaluated against the engine clock on each request. Mode changes and decreases share one clock, so a decrease also delays the next mode change and the reverse; an increase neither waits nor starts the wait. The shared clock is a simulator choice, because the sources differ and AWS was not observed: the General Reference quotas page lists two separate quotas, "Minimum wait time between Provisioned Throughput decreases" and "Minimum wait time between Throughput mode changes", while the user guide page "Managing throughput" says that after a change to Provisioned throughput or an increase "you must wait at least 24 hours before you can change the throughput mode again or decrease the provisioned amount". Creation does not start the wait; whether AWS starts it at creation is not documented.
- 1,000 file systems per Region (`FileSystemLimitExceeded`, 403; Amazon EFS quotas).
- DeleteFileSystem refuses a file system with access points as well as one with mount targets. The DeleteFileSystem reference documents only mount targets for `FileSystemInUse`; the "Deleting EFS file systems" page says all mount targets and access points must be deleted first. The simulator follows that page.

## Access points

- `ClientToken` is unique per Region: a repeat answers `AccessPointAlreadyExists` (409) with the existing `AccessPointId`.
- `PosixUser` and `RootDirectory` are stored as given and applied to every request of the [local file path](#files-over-the-local-path). `CreateAccessPoint` creates no directory: as in AWS, a missing root directory is made from `CreationInfo` when a client first uses the access point. Deleting an access point leaves its files.
- `RootDirectory.Path` follows the official pattern `^(\/|(\/(?!\.)+[^$#<>;`|&?{}^*/\n]+){1,4})$`, which Go's RE2 cannot compile; the simulator checks it by hand: `/` or one to four directories, none empty or starting with a period, without the excluded characters or control characters.
- 10,000 access points per file system (`AccessPointLimitExceeded`, 403).
- DescribeAccessPoints takes `AccessPointId` or `FileSystemId`, not both (`BadRequest`); with neither it lists every access point of the Region (the reference does not say). `MaxResults` defaults to 100 and at most 100 are returned per page, with `NextToken`.

## Mount targets

- CreateMountTarget resolves `SubnetId` and every security group in the native EC2 store in the write transaction. An unknown subnet answers `SubnetNotFound` (400); a security group that does not exist in the subnet's VPC answers `SecurityGroupNotFound` (400).
- `SecurityGroups` is required: AWS uses the VPC's default security group when it is omitted, and the native EC2 store has none. One to five distinct groups (Amazon EFS quotas: 5 per mount target); six or more answer `SecurityGroupLimitExceeded` (400). The same rules apply to ModifyMountTargetSecurityGroups.
- Only `IPV4_ONLY` is accepted; `DUAL_STACK`, `IPV6_ONLY` and `Ipv6Address` are refused because the simulator gives a mount target no IPv6 address.
- The address is the requested `IpAddress` or the lowest free address of the subnet's CIDR block, skipping the five addresses AWS reserves in every subnet (the first four and the last). An address outside the block or reserved answers `BadRequest`; one held by another EFS mount target or by a [network interface](ec2-vpc-interfaces.md) answers `IpAddressInUse` (409); a full subnet answers `NoFreeAddressesInSubnet` (409).
- A file system's mount targets share one VPC and use distinct Availability Zones (`MountTargetConflict`, 409). A One Zone file system accepts only a subnet in its zone (`AvailabilityZonesMismatch`, 400). The 1,400 mount targets per VPC quota is not enforced.
- The native EC2 store does not know about mount targets: deleting a subnet or security group used by one is not refused there.
- DescribeMountTargets takes exactly one of `FileSystemId`, `MountTargetId` and `AccessPointId`. The page size defaults to 10 (the reference: "automatically set to 10") and `MaxItems` up to 100 is honoured, although the reference says other values are ignored.

## File system policy

- Without a policy the [default policy](https://docs.aws.amazon.com/efs/latest/ug/iam-access-control-nfs-efs.html#default-filesystempolicy) is in effect: every client may mount, write and act as root. `DescribeFileSystemPolicy` then answers `PolicyNotFound` (404), and `DeleteFileSystemPolicy` succeeds and changes nothing.
- A policy has at most 20,000 characters and is returned exactly as it was put. AWS adds `Sid` and `Resource` to a statement without them; here such a statement covers its own file system and the text stays as it is.
- The policy decides file access only. **The simulator does not apply it to operations of the EFS API**, so a statement that would govern them is refused with `InvalidPolicyException` instead of being stored without effect: `Action` must be `elasticfilesystem:ClientMount`, `ClientWrite`, `ClientRootAccess` or `Client*`. That includes `"Action": "*"`, as in the sample policy of the DescribeFileSystemPolicy reference; use `elasticfilesystem:Client*` instead. Because no accepted policy can deny `PutFileSystemPolicy`, the lockout safety check always passes and `BypassPolicyLockoutSafetyCheck` changes nothing.
- `Principal` is `"*"`, the simulator account (its ID or root ARN), or the ARN of a role or user of that account without a path; both name the simulator identity of that name. Every `Resource` must match the file system the policy is put on. Anything else, such as another account, a role session, a misspelt ARN or another file system, is refused, because it could never decide a request. Whether the named role or user exists is not checked: the statement applies once a caller has that name.
- An `Allow` for the account grants nothing by itself. As in IAM, it leaves the decision to the account's identity policies, so a role still needs its own allow. An `Allow` for `"*"` is enough, and so is one for the role itself unless the [permissions boundary](iam.md#アクセス許可の境界) of the role does not allow the action; a `Deny` for the account denies every caller.
- `Condition` may use `Bool` with `aws:SecureTransport`, `elasticfilesystem:AccessedViaMountTarget` and `elasticfilesystem:AccessedViaRegionalEndpoint`, and `StringEquals` with `elasticfilesystem:AccessPointArn`. Every other operator or key (`aws:SourceIp` too), policy variables, `NotAction`, `NotPrincipal` and `NotResource` are refused instead of being ignored.

## Files over the local path

This path is a control of the simulator. AWS has no HTTP API for files in EFS.

```
curl -X PUT --data-binary @report.txt -H "X-Simulator-Token: $TOKEN" -H "X-Simulator-Service: elasticfilesystem" \
  "http://127.0.0.1:$PORT/_efs/$MOUNT_TARGET_ID/$ACCESS_POINT_ID/reports/report.txt"
```

`X-Simulator-Region` selects the Region (default `us-east-1`). A path that ends with `/` names a directory; `/_efs/$MOUNT_TARGET_ID/$ACCESS_POINT_ID/` is the root directory of the access point.

| Request | Effect | Answer |
| --- | --- | --- |
| `GET {file}` | Read the whole file | 200 with the bytes |
| `GET {directory}/` | List the directory by name | 200 with `entries`: name, type, size, uid, gid, mode, modified |
| `PUT {file}` | Create the file, or replace its whole content and keep its owner and mode | 201 or 204 |
| `PUT {directory}/` | Make one directory; its parent must exist | 201 |
| `DELETE {file}`, `DELETE {directory}/` | Delete a file or an empty directory | 204 |

Every request is one mount and one operation in one transaction:

1. **Permissions.** The calling simulator identity needs `elasticfilesystem:ClientMount`, and for PUT and DELETE also `elasticfilesystem:ClientWrite`, on the ARN of the file system. As the [EFS guide](https://docs.aws.amazon.com/efs/latest/ug/iam-access-control-nfs-efs.html) says, an allow in the identity policy or in the file system policy is enough (an [allow for the account](#file-system-policy) is none), and an explicit deny in either one wins. A deny in the identity policy whose condition the simulator does not evaluate here [counts as one](iam-policy-conditions.md). The decision is in `X-Simulator-IAM-Decision`. Every caller is an authenticated simulator identity; it stands for a client that mounts with the `iam` option.
2. **User.** The access point's `PosixUser` replaces the client's identity ([guide](https://docs.aws.amazon.com/efs/latest/ug/enforce-identity-access-points.html)). An access point without one takes the client's from the query `?uid=1000&gid=1000`; as with NFS, these numbers are trusted. A user or group ID of 0 is root and passes every permission check, but only with `elasticfilesystem:ClientRootAccess`; without it each 0 becomes 65534. The guide says only that the root user becomes "a user with limited permissions", so that number is the simulator's choice.
3. **Root directory.** The access point's directory becomes `/` ([guide](https://docs.aws.amazon.com/efs/latest/ug/enforce-root-directory-access-point.html)). If it is missing it is made with the owner and mode of `CreationInfo`, or the request fails without `CreationInfo`. Missing directories above it get the same owner and mode, a simulator choice. The user needs the execute bit on it.
4. **Mode bits.** Owner, group (with `SecondaryGids`) and other bits are checked as POSIX does: execute on every directory of the path, read to read or list, write to replace a file, write and execute on the directory to create or delete. The sticky bit is honoured. The root directory of a file system belongs to root with mode 0755 ([guide](https://docs.aws.amazon.com/efs/latest/ug/accessing-fs-nfs-permissions.html)).

A refusal is JSON with the name of the error a system call would report, and changes nothing: `EACCES`, `EPERM` (403), `ENOENT` (404), `EEXIST`, `EISDIR`, `ENOTDIR`, `ENOTEMPTY`, `EBUSY` (409), `EINVAL`, `ENAMETOOLONG` (400), `EFBIG` (413), `ENOSPC` (507); another method answers 405. An unknown mount target answers `ENOENT` before any permission check, because the file system whose policy would decide is unknown too.

Limits:

- One file holds at most 1 MiB, and all file systems of the simulator together at most 16 MiB of metered size (`ENOSPC`). Both are local; AWS allows 47.9 TiB per file. Names of 255 bytes and 1,000 directory levels follow the EFS quotas.
- New files have mode 0644 and new directories 0755. There is no chmod, chown, rename, link, append, partial read or write, lock or extended attribute; the set-group-ID bit has no effect.
- An access point is required; the file system's own root is reachable through an access point without `RootDirectory`.
- Security groups are not evaluated and the client's network position is not checked: the mount target only has to exist. `aws:SecureTransport` is true only for a request that reached the simulator over HTTPS.
- Lambda `FileSystemConfigs` stays refused. A Lambda guest has no VPC configuration and no writable file system here, and a mount would need a new capability in the pinned WASI runtime.
- Requests are not recorded in the CloudTrail event history.

## Size

`SizeInBytes` follows the [metering rule of the EFS guide](https://docs.aws.amazon.com/efs/latest/ug/metered-sizes.html) for the files stored at the moment of the request: 2 KiB of metadata and the content rounded up to 4 KiB, at least 4 KiB, for each file. A directory always counts 6 KiB; AWS counts the undisclosed storage of its entries, which grows with their number. A file system with only its root directory therefore reports 6,144 bytes, as the guide says. Everything is in `ValueInStandard`, because there are no lifecycle policies. AWS reports an hourly, eventually consistent value. Deleting a file system deletes its files.

## Tags

Tagging operations accept the ID or ARN of a file system or access point. An ARN of another Region or account answers `FileSystemNotFound` or `AccessPointNotFound` and changes nothing. Tag keys follow the official `TagKey` pattern (its character class `[\p{L}\p{Z}\p{N}_.:/=+\-@]` and the case-insensitive `aws:` prefix rule, checked by hand because RE2 cannot compile the lookahead); keys are unique per request; at most 50 tags per resource (Amazon EFS quotas), otherwise `BadRequest`. UntagResource removes any stored key, including keys an earlier release accepted. ListTagsForResource returns tags sorted by key, 100 per page by default.

## IAM

Each served operation checks exactly the action the service authorization reference lists for it, with no dependent action (the reference lists none for these operations): `elasticfilesystem:<Operation>`. For ListTagsForResource that is `elasticfilesystem:ListTagsForResource`, as the reference lists, although the model's documentation string names `elasticfilesystem:DescribeAccessPoints`. CreateFileSystem and CreateAccessPoint also check `elasticfilesystem:TagResource` on the new resource when tags are given. Resources:

| Operation | Resource |
| --- | --- |
| CreateFileSystem, DescribeFileSystems without `FileSystemId`, DescribeAccessPoints without an identifier | `*` |
| Operations on a file system, CreateAccessPoint, CreateMountTarget, DescribeAccessPoints and DescribeMountTargets by `FileSystemId` | `arn:aws:elasticfilesystem:<region>:<account>:file-system/<id>` |
| Operations on a mount target | the ARN of its file system; for an unknown mount target, `file-system/*` |
| Operations on an access point, DescribeMountTargets by `AccessPointId` | `arn:aws:elasticfilesystem:<region>:<account>:access-point/<id>` |

Authorization precedes disclosure: a denied caller gets `AccessDeniedException` (403) whether the resource exists or not, and nothing is stored. `ClientMount`, `ClientWrite` and `ClientRootAccess` are evaluated on the file system ARN for the [local file path](#files-over-the-local-path) only.

## Errors

Every modeled EFS error carries `ErrorCode` (the code) and `Message`; `FileSystemAlreadyExists` and `AccessPointAlreadyExists` also carry the existing identifier. Status codes are the ones the API reference lists.

## State, upgrades and isolation

State is per Region and survives a restart. Files are in their own table, made when the database is opened; a file system of an older release starts with an empty root directory. A file system stored by the previous (generic) release keeps its ID, settings and tags; its `CreationToken`, which that release kept only in the shared idempotency table, is reported while that record exists and is removed with the file system. Reads are not written back. Damaged rows answer HTTP 500 and are left as they are. A write re-reads its target in the transaction and answers not found if it was deleted or replaced after authorization.

## Verification

- `go test ./internal/aws/catalog -run TestEFS` and `go test ./internal/aws -run TestEFSNetwork`.
- `TestEFSFilesThroughAnAccessPoint` covers the files, the POSIX and IAM decisions, the policy and the size.
- `test/e2e/catalog_fixtures/efs.json` runs with the catalog fixtures (`test/e2e/aws_catalog_fixtures.py efs`).
- `test/e2e/efs_mount_targets.py` drives the workflow with boto3 against the built binary, across a restart, with native EC2 subnets and security groups. It is run by hand; CI does not run it.
- `formal/EFSMountTargets.tla` checks mount target placement, file system deletion and guarded writes in a finite model; it is not a proof of the Go code.
- The console panel (Elastic File System in the catalog) lists, creates and deletes file systems, access points and mount targets through the same API. The access points and mount targets of the selected file system load side by side, each with its own loading state and error, so a failure of one list leaves the other shown.
