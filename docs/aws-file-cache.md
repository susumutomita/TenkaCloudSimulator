# Amazon File Cache

A file cache and its data repository associations are records of the Amazon FSx API. No Lustre server, storage or network interface exists, no object or file moves between a cache and its repository, and nothing can mount a cache. Caches and associations therefore stay `CREATING` until the cache is deleted. Each team runs its own process, SQLite database and token authority, and every record belongs to one Region.

| Operation | Behavior | IAM |
| --- | --- | --- |
| [CreateFileCache](https://docs.aws.amazon.com/fsx/latest/APIReference/API_CreateFileCache.html) | Stores the cache and, in the same transaction, the associations of `DataRepositoryAssociations`. A `ClientRequestToken` replays the stored cache for 24 hours (a local limit); other parameters under a used token answer `IncompatibleParameterError`. | `fsx:CreateFileCache` on the cache; for each association `fsx:CreateDataRepositoryAssociation` on it, and `fsx:TagResource` when it is created with tags. AWS also asks for `fsx:TagResource` on a cache that is created with tags; the simulator does not check that yet. |
| [DescribeFileCaches](https://docs.aws.amazon.com/fsx/latest/APIReference/API_DescribeFileCaches.html) | Lists the caches of the Region, or the named ones. | `fsx:DescribeFileCaches` on `file-cache/*` of the Region; AWS asks for `*` |
| [DescribeDataRepositoryAssociations](https://docs.aws.amazon.com/fsx/latest/APIReference/API_DescribeDataRepositoryAssociations.html) | Lists the associations of the Region, 25 per page at most, or the named ones. The filters are `file-cache-id`, `file-system-id` and `data-repository-type` (`S3` or `NFS`). | `fsx:DescribeDataRepositoryAssociations` on `*` |
| [DeleteFileCache](https://docs.aws.amazon.com/fsx/latest/APIReference/API_DeleteFileCache.html) | Deletes the cache and its associations at once and answers `DELETING`. | `fsx:DeleteFileCache` on the cache; `fsx:DeleteDataRepositoryAssociation` on each association |
| [TagResource](https://docs.aws.amazon.com/fsx/latest/APIReference/API_TagResource.html), [UntagResource](https://docs.aws.amazon.com/fsx/latest/APIReference/API_UntagResource.html), [ListTagsForResource](https://docs.aws.amazon.com/fsx/latest/APIReference/API_ListTagsForResource.html) | Work on the ARN of a cache or an association. | The action of the same name on that ARN |

The actions are the ones the [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_amazonfsx.html) lists for each operation. The ARN of an association is `arn:aws:fsx:<region>:<account>:association/<cache ID>/<association ID>`.

CreateFileCache accepts only the values its reference documents: `FileCacheTypeVersion` 2.12, `StorageCapacity` 1200, 2400 or a multiple of 2400 GiB, `PerUnitStorageThroughput` 1000 (another value answers `InvalidPerUnitStorageThroughput`) and a metadata `StorageCapacity` of 2400 GiB. Other refusals answer `BadRequest`.

## Data repository associations

The rules come from [CreateFileCache](https://docs.aws.amazon.com/fsx/latest/APIReference/API_CreateFileCache.html) and [Creating a link to a data repository](https://docs.aws.amazon.com/fsx/latest/FileCacheGuide/create-linked-repo.html):

- A cache has at most 8 associations, all S3 or all NFS. They are given when the cache is created. AWS cannot add, change or delete an association of a cache later, and neither can the simulator: they go with the cache.
- An S3 path is `s3://bucket/prefix/`; a missing last `/` is added. An NFS path is `nfs://domain/export`, or `nfs://domain` with the exports in `DataRepositorySubdirectories`. At most 2 `DnsIps` are accepted.
- `FileCachePath` starts with `/`. It is `/` only for an NFS association with `DataRepositorySubdirectories`, which is then the only association.
- Cache paths must not overlap, and repository paths must not overlap. The simulator also applies this among the exports of one association, which AWS does not document.
- `CopyTagsToDataRepositoryAssociations` copies the tags of the request to the associations. The default is `false`.

An association never becomes `AVAILABLE`, because that would claim a usable link. The simulator does not check that the bucket or the NFS server exists, does not contact it or the DNS servers, and imports, loads and exports nothing. No import setting is reported.

## DNS name and mount name

A cache reports `DNSName` (`<cache ID>.fsx.<region>.amazonaws.com`) and `LustreConfiguration.MountName`, as AWS does [while a cache is `CREATING`](https://docs.aws.amazon.com/fsx/latest/FileCacheGuide/managing-caches.html). Both are metadata derived from the cache ID. The name is in no DNS zone of the simulator, **nothing listens at that address**, and a mount command that uses it fails. No `VpcId`, `NetworkInterfaceIds` or log destination is reported, because none exists.

## Not implemented

- [CreateDataRepositoryAssociation](https://docs.aws.amazon.com/fsx/latest/APIReference/API_CreateDataRepositoryAssociation.html), [UpdateDataRepositoryAssociation](https://docs.aws.amazon.com/fsx/latest/APIReference/API_UpdateDataRepositoryAssociation.html) and [DeleteDataRepositoryAssociation](https://docs.aws.amazon.com/fsx/latest/APIReference/API_DeleteDataRepositoryAssociation.html) serve only FSx for Lustre file systems in AWS. They answer HTTP 501 `UnknownOperationException`, as do [UpdateFileCache](https://docs.aws.amazon.com/fsx/latest/APIReference/API_UpdateFileCache.html) and the data repository tasks.
- `SecurityGroupIds` are refused, because no network interface is created. Exactly one subnet ID is accepted, and it is not looked up.
- At most 20 caches exist per Region (a local limit).
