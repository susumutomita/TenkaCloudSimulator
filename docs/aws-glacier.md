# Amazon S3 Glacier vaults

The local account `000000000000` stores vault archives and retrieval jobs in the team's SQLite database, beside the vault they belong to. Twelve of the 33 operations of the pinned REST JSON model are bound, and every other operation returns HTTP 501 `UnknownOperationException`. Vaults, archives and jobs belong to the Region that signed the request and survive a restart. No Glacier work runs in the background and nothing is sent to AWS: a job's status is computed from the simulator clock when a request reads it. [Amazon S3 Glacier API reference](https://docs.aws.amazon.com/amazonglacier/latest/dev/amazon-glacier-api.html)

| Data | Operations | Local state |
| --- | --- | --- |
| Vault | CreateVault, DescribeVault, ListVaults, DeleteVault | A Region holds up to 100 vaults. `NumberOfArchives`, `SizeInBytes` and `LastInventoryDate` describe the last inventory, not the live content. `DeleteVault` is refused while the vault holds an archive or was written since its last inventory. [DeleteVault](https://docs.aws.amazon.com/amazonglacier/latest/dev/api-vault-delete.html) |
| Archive | UploadArchive, DeleteArchive | The request body is stored byte for byte under a new 138-character archive ID. `DeleteArchive` returns 204 for any ID that is not in the vault. [UploadArchive](https://docs.aws.amazon.com/amazonglacier/latest/dev/api-archive-post.html) · [DeleteArchive](https://docs.aws.amazon.com/amazonglacier/latest/dev/api-archive-delete.html) |
| Job | InitiateJob, DescribeJob, ListJobs, GetJobOutput | An `archive-retrieval` or `inventory-retrieval` job is `InProgress`, then `Succeeded`, and leaves 24 hours after it completes. [InitiateJob](https://docs.aws.amazon.com/amazonglacier/latest/dev/api-initiate-job-post.html) · [DescribeJob](https://docs.aws.amazon.com/amazonglacier/latest/dev/api-describe-job-get.html) · [ListJobs](https://docs.aws.amazon.com/amazonglacier/latest/dev/api-jobs-get.html) · [GetJobOutput](https://docs.aws.amazon.com/amazonglacier/latest/dev/api-job-output-get.html) |
| Data retrieval policy | GetDataRetrievalPolicy, SetDataRetrievalPolicy | One rule per Region. `BytesPerHour` limits Standard archive retrievals. `FreeTier` and `None` are saved and limit nothing. [Data retrieval policies](https://docs.aws.amazon.com/amazonglacier/latest/dev/data-retrieval-policy.html) |

## Upload and delete an archive

`UploadArchive` requires `x-amz-sha256-tree-hash` and compares it with the SHA-256 tree hash of the body: the digests of 1 MiB chunks are hashed in adjacent pairs up to one root. `x-amz-content-sha256` is compared with the body when the request carries it. A request without it is accepted, because the simulator does not verify request signatures. A literal `UNSIGNED-PAYLOAD` value is refused with `InvalidParameterValueException`, because it is not the hash of the body. `x-amz-archive-description` holds at most 1,024 printable ASCII characters (0x20 to 0x7E). A successful upload returns 201 with `x-amz-archive-id`, `x-amz-sha256-tree-hash` and `Location: /000000000000/vaults/<vault>/archives/<archive ID>`. Two uploads of the same bytes are two archives. [Computing checksums](https://docs.aws.amazon.com/amazonglacier/latest/dev/checksum-calculations.html)

A wrong or missing tree hash, a wrong content hash, an empty body, a body over the archive limit, an invalid description and a missing vault each store nothing.

These are simulator limits, not AWS quotas. A request beyond one of them is refused with `InvalidParameterValueException` and changes nothing.

| Limit | Value |
| --- | --- |
| Archive size | 1 byte to 4 MiB |
| Archives per vault | 100 |
| Jobs per vault, counting jobs whose output is still held | 50 |
| Archives plus held job output per Region | 32 MiB |

An `UploadArchive` body of up to 4 MiB is read into memory before the request is authorized, and concurrent uploads are not capped, so memory use grows with the number of in-flight uploads.

`DeleteArchive` removes the bytes at once. The vault keeps reporting the archive in `NumberOfArchives` until the next inventory, as described below.

## Retrieval jobs

`InitiateJob` returns 202 with `x-amz-job-id` and `Location`. The job stays `InProgress` for a simulator delay, then becomes `Succeeded` with a `CompletionDate`. Its output can be downloaded for 24 hours after completion. After that the job is gone: `DescribeJob` and `GetJobOutput` return `ResourceNotFoundException` and `ListJobs` omits it. No local job fails, so the `Failed` status filter of `ListJobs` matches nothing.

| Job | Stays `InProgress` for |
| --- | --- |
| `archive-retrieval`, `Tier` `Expedited` | 2 seconds |
| `archive-retrieval`, `Tier` `Standard` (default) | 5 seconds |
| `archive-retrieval`, `Tier` `Bulk` | 10 seconds |
| `inventory-retrieval` | 5 seconds |

The delays are local values chosen for practice. AWS retrievals take minutes to hours.

An archive retrieval copies the requested bytes into the job when it is initiated. A request for an archive that is not in the vault is refused with `ResourceNotFoundException`, and deleting the archive later changes neither a running nor a completed job. `RetrievalByteRange` must lie inside the archive and be megabyte aligned. `DescribeJob` reports `SHA256TreeHash` for the whole archive once the job has succeeded and for another tree-hash aligned range at once, and omits it for any other range.

`InitiateJob` refuses what the simulator would not act on: `Type` `select`, `SNSTopic`, `OutputLocation`, `SelectParameters`, `InventoryRetrievalParameters`, a `Format` other than `JSON`, and members that belong to the other job type (`Format` on an archive retrieval; `ArchiveId`, `RetrievalByteRange` and `Tier` on an inventory retrieval). No notification is sent for a job.

`GetJobOutput` is refused with `InvalidParameterValueException` until the job has succeeded. Without `Range` it returns 200 and the whole output. `Range: bytes=<start>-<end>` inside the output returns 206 with `Content-Range`; any other form, and a range that reaches past the output, is refused. An archive is returned as `application/octet-stream`, with `x-amz-archive-description` when it has a description, and an inventory as `application/json`. `x-amz-sha256-tree-hash` is sent only when both the retrieved range and the downloaded range are tree-hash aligned, so a client can verify exactly those downloads. [Receiving checksums when downloading data](https://docs.aws.amazon.com/amazonglacier/latest/dev/checksum-calculations-range.html)

`ListJobs` returns the jobs of one vault in creation order. `limit` accepts 1 to 50, `statuscode` accepts `InProgress`, `Succeeded` or `Failed`, and `completed` accepts `true` or `false`. A `Marker` continues only the listing it came from: the same vault and filters.

## Vault inventory

AWS prepares a vault inventory about once a day. The simulator has one deterministic rule instead: the inventory is taken when an `inventory-retrieval` job is initiated. After an upload or a delete, or the first time, that request records the new inventory date, archive count and total size on the vault, and `DescribeVault` and `ListVaults` report them. Without a write since the last inventory, a new job returns the current list under the unchanged date. `SizeInBytes` is the sum of the archive sizes, without the per-archive overhead AWS adds. [Vault inventory](https://docs.aws.amazon.com/amazonglacier/latest/dev/vault-inventory.html)

The job output is the JSON document AWS describes: `VaultARN`, `InventoryDate` and an `ArchiveList` whose entries carry `ArchiveId`, `ArchiveDescription`, `CreationDate`, `Size` and `SHA256TreeHash`. It lists the archives that existed when the job was initiated, in upload order. CSV inventories and date or marker filters are refused.

`DeleteVault` follows the documented rule against this local inventory. It succeeds only when the vault holds no archive and has not been written since its last inventory. To empty a vault, delete its archives, initiate an inventory job, then delete the vault. The deletion removes the vault's jobs and their output in the same transaction. A live archive is never deleted with its vault.

## Data retrieval policy

`SetDataRetrievalPolicy` accepts exactly one rule. With `BytesPerHour`, `InitiateJob` refuses a Standard archive retrieval with `PolicyEnforcedException` when the bytes of the Standard retrievals initiated in the last hour of the simulator clock, counting jobs that still exist, plus the new job would exceed the value. Expedited and Bulk retrievals and inventory jobs are not counted or limited. `FreeTier` and `None` are saved and returned but limit nothing, because the simulator has no free tier allowance. Before the first `SetDataRetrievalPolicy`, `GetDataRetrievalPolicy` returns a policy without rules.

## Permissions

Every archive and job operation is authorized as `glacier:<Operation>` on the vault ARN `arn:aws:glacier:<region>:000000000000:vaults/<vault>` before the vault, an archive or a job is read. A denied caller receives HTTP 403 `AccessDeniedException` whether or not the vault, archive or job exists, and the request changes nothing. No Glacier condition key such as `glacier:ArchiveAgeInDays` is supplied to policy evaluation. `accountId` must be `-` or `000000000000`. [IAM actions and resource types](https://docs.aws.amazon.com/service-authorization/latest/reference/list_glacier.html)

## S3 Glacier storage classes are a different thing

The S3 storage classes `GLACIER`, `GLACIER_IR` and `DEEP_ARCHIVE` belong to Amazon S3 objects. They are set and restored through the S3 API and never reach a vault. The simulator keeps the two apart. Its S3 API saves only `STANDARD` and `INTELLIGENT_TIERING` and refuses the Glacier classes on `PutObject` and `CreateMultipartUpload` with HTTP 501 `NotImplemented`; such a request creates no vault archive. An archive uploaded to a vault never appears in a bucket, in an object listing or under an object key, even when a vault and a bucket share a name. [S3 storage classes](https://docs.aws.amazon.com/AmazonS3/latest/userguide/storage-class-intro.html) · [Local S3 storage classes](s3.md)

## Console

Open **AWS service catalog**, select **Amazon S3 Glacier** and open a vault. **Retrieval jobs** lists the vault's jobs with `ListJobs`. **Start inventory job** calls `InitiateJob` and reads the vault again, so the details show the new inventory date and totals. Use the refresh button to read the status again; the console does not poll. **Show inventory** on a succeeded inventory job downloads its output with `GetJobOutput` and lists each archive's ID, description, creation date, size and tree hash. The console does not upload archives, start archive retrievals or download archive bytes; use an SDK for those.

## Not included

Multipart upload, vault tags, vault access policies, notifications, Vault Lock, provisioned capacity and select jobs return 501 or are refused as described above. Archives are not encrypted by the simulator, retrieval is not billed, and no archive has a minimum storage duration.

The model and documentation do not fix every error message. These local choices have not been compared with a live AWS account: the text of the checksum, vault-not-empty, job-not-ready and retrieval-policy messages, `InvalidParameterValueException` for `GetJobOutput` on a job in progress and for a `Range` outside the output, the empty `ArchiveDescription` of an archive uploaded without one, and the immediate first inventory. AWS may accept `InitiateJob` for a deleted archive and fail the job later; the simulator refuses the request instead.
