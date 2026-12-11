# Amazon Lightsail

Amazon Lightsail in the simulator is a local record of block storage disks and static IPs. No virtual machine, block volume or network address exists: nothing is started, attached, mounted or served, and no workload runs. Issue #104 asks for instances, disks and networking with create, start, stop and delete and an independently demonstrated workload; only the disk and static IP records are implemented, so that issue is only partly closed ("Part of #104").

The service uses the Lightsail JSON 1.1 protocol (pinned botocore 1.41.6, API version 2016-11-28, target prefix `Lightsail_20161128`) with the IAM prefix `lightsail`. Each team keeps its own process, SQLite database and token authority, and Regions are isolated.

## Operations

| Area | Operations | Local behaviour |
| --- | --- | --- |
| Disks | CreateDisk, GetDisk, GetDisks, DeleteDisk | A disk is a name, a size, an Availability Zone and tags. It is always `available`, never attached and never a system disk. |
| Static IPs | AllocateStaticIp, GetStaticIp, GetStaticIps, ReleaseStaticIp | An address is the lowest unused host of 203.0.113.0/24, the RFC 5737 documentation block. It is never routable and never attached. |
| Tags | TagResource, UntagResource | Disks only. |

Every other operation of the pinned model (161 in all) answers HTTP 501 `UnknownOperationException`: instances and their lifecycle, key pairs, attach and detach of disks and static IPs, firewall ports, snapshots, add-ons, load balancers, databases, containers, buckets, distributions, certificates, domains, alarms, contact methods, blueprints, bundles, Regions, GetOperation and GetOperations.

## Decisions taken from the official model and documentation

- Members, required members, name pattern (`\w[\w\-]*\w`) and the exceptions an operation may return come from the pinned botocore model. The IAM actions and resources come from the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/lightsail/lightsail.json): CreateDisk, AllocateStaticIp and the four Get operations have no resource and check `*`; DeleteDisk, ReleaseStaticIp, TagResource and UntagResource check `arn:aws:lightsail:<region>:<account>:Disk/<id>` or `StaticIp/<id>`. CreateDisk does not also check TagResource. A name that does not exist is checked against `Disk/*` (`StaticIp/*` for ReleaseStaticIp), so a denied caller learns nothing about names. A delete or release removes only the resource that was authorized: if another resource has taken the name before the change commits, the request answers NotFoundException. The authorizer has no request-tag condition keys, so those are not evaluated.
- The [endpoints and quotas page](https://docs.aws.amazon.com/general/latest/gr/lightsail.html) gives the block storage disk size (8 to 16000 GB), 5 static IPs per Region (adjustable at AWS, fixed here) and 50 tags per resource. The tag key and value limits (128 and 256 characters) and character set (letters, numbers, spaces and `+ - = . _ : / @`) are from the TagResource members. The `availabilityZone` of a disk follows the documented form `us-east-2a`: the Region followed by one lower-case letter. Local Zones are refused. The Region's real Availability Zones are not checked: `us-east-1z` is accepted.
- Names are unique across disks and static IPs of a Region, as GetActiveNames lists one namespace of active names. This was inferred from that operation's documentation and not checked against AWS.
- Faults: a duplicate name, a quota, an add-on, a bad tag, an unknown member, a size or zone outside the rules and an altered page token answer `InvalidInputException`; a missing disk or static IP answers `NotFoundException`; a denial answers `AccessDeniedException` with HTTP 400, the status the [Lightsail API reference](https://docs.aws.amazon.com/lightsail/2016-11-28/api-reference/) gives it in the Errors section of every operation. The model offers no more specific exception, and AWS's own code for a quota was not checked. A refused call changes nothing.

## Not checked, omitted or chosen by the simulator

- Operations: the AWS CLI reference examples show `Succeeded` for delete-disk and allocate-static-ip, and `Started` with `isTerminal` false for create-disk. This simulator returns `Succeeded` for all four because each change is complete when the call returns; that is a difference from AWS for CreateDisk. The operation location carries the Region and, for a disk, its Availability Zone; for a static IP the zone is `all`, as the CLI examples show. Each mutation returns one operation record (generated id, `isTerminal` true) that is not stored. TagResource and UntagResource return none, because the model has no operation type for them.
- Disk members that describe a volume or AWS support data are omitted: `iops`, `path`, `supportCode`, `attachedTo`, `attachmentState`, `gbInUse`, `autoMountStatus`. `addOns` is an empty list; CreateDisk refuses a non-empty `addOns`. `forceDeleteAddOns` is accepted because no add-on can exist. DeleteDisk removes the record at once, so the `deleting` state is never seen.
- A static IP reports its Region and the Availability Zone `all` (CLI examples). The service authorization reference lists StaticIp as a resource type of TagResource and UntagResource, but the StaticIp shape has no tags member, so a tag could never be read; TagResource and UntagResource answer NotFoundException for a static IP. This is a simulator choice that departs from the reference.
- Simulator choices: at most 100 disks per Region, names of at most 255 characters, 25 results per page. Lists are in creation order. A `pageToken` is bound to the operation, Region and caller; an altered or foreign token is refused. Tokens do not expire.
- Regions: any Region the simulator is configured for is accepted; the list of Regions where Lightsail exists was not applied.

## State and upgrade

Rows live in `aws_lightsail_resources` (created when the service is bound), survive a restart and are isolated by Region. Start-up stores no row and writes nothing to `aws_catalog_resources`. The previous release had no Lightsail service, so no earlier rows exist; binding it to an older database creates the table and touches nothing else.

## Console and checks

Open **AWS service catalog**, select **Amazon Lightsail**: the panel lists the Region's disks and static IPs (following every page token), creates a disk, allocates a static IP, and deletes or releases the selected one through the same HTTP API as the SDK and Scalar. `test/e2e/catalog_fixtures/lightsail.json` runs through `test/e2e/aws_catalog_fixtures.py`, whose CI job runs only on release tags and manual dispatch, so both it and `test/e2e/lightsail_records.py` (paging across a restart, the quota, team isolation) are run by hand. The bounded model `formal/LightsailRecords.tla` checks refusal without change, one record per name, the disk and static IP limits, address uniqueness and Region and kind isolation; it does not prove the implementation.
