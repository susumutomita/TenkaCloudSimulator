# Amazon Macie

Issue #262. This is the subset of Amazon Macie that the simulator does with local means: one-time classification jobs that apply custom data identifiers to the objects of local S3 buckets, the sensitive data findings those jobs store, the bucket inventory, and `TestCustomDataIdentifier`. Managed data identifiers, automated discovery, recurring jobs, policy findings and the Macie session are not implemented. Every official operation that is not listed below returns `UnknownOperationException` with HTTP 501. Allow lists, custom data identifiers, findings filters and tags were already stored records and stay so.

Sources: the botocore 1.41.6 model that the simulator pins (operations, members, enums, the error list and HTTP status of each error); the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/macie2/macie2.json) (IAM actions, dependent actions and resource types); and these Amazon Macie User Guide pages as read on 2026-12-10: "Quotas for Macie", "Configuration options for custom data identifiers", "Supported storage classes and formats", "Severity scoring for Macie findings" and the JSON schema page for locating sensitive data in findings; and the API reference page of ListClassificationJobs. Wherever those sources do not state a rule, this page says the rule is a simulator choice or was not verified.

## Operations

| Operation | IAM action and resource | Local behaviour |
| --- | --- | --- |
| CreateClassificationJob | `macie2:CreateClassificationJob` on the new job ARN `arn:aws:macie2:<region>:<account>:classification-job/<jobId>`; `macie2:TagResource` on it when `tags` are sent (the reference lists both as authorized actions) | Runs a `ONE_TIME` job over named buckets and returns `jobId` and `jobArn`. `clientToken` replays the same job for the same request for 24 hours and is `ConflictException` (409) for a different request. |
| DescribeClassificationJob | `macie2:DescribeClassificationJob`, job ARN | Looks the job up by `jobId` only. |
| ListClassificationJobs | `macie2:ListClassificationJobs`, `*` | Filters `jobType`, `jobStatus` and `name` with `EQ` and `NE`; sorts by `createdAt`, `jobStatus`, `jobType`, `name`. |
| DescribeBuckets | `macie2:DescribeBuckets`, `*` | Inventory of the Region's local S3 buckets, read at the time of the request. Filters `bucketName` with `eq`, `neq`, `prefix`. |
| ListFindings | `macie2:ListFindings`, `*` | Identifiers of retained findings. Filters `classificationDetails.jobId`, `resourcesAffected.s3Bucket.name`, `resourcesAffected.s3Object.key`, `severity.description`, `type`, `category` with `eq` and `neq`. |
| GetFindings | `macie2:GetFindings`, `*` | 1 to 50 `findingIds`; an identifier that names no retained finding of the Region is left out (the AWS answer for an unknown identifier was not verified). |
| TestCustomDataIdentifier | `macie2:TestCustomDataIdentifier`, `*` | Returns `matchCount` for `sampleText` of at most 1,000 characters, with the matcher the jobs use. |
| TagResource, UntagResource, ListTagsForResource | `macie2:` the operation, resource ARN | Also work on a job ARN. |

Not implemented (501): UpdateClassificationJob, CreateSampleFindings, GetFindingStatistics, GetSensitiveDataOccurrences, GetSensitiveDataOccurrencesAvailability, GetBucketStatistics, SearchResources, GetUsageStatistics, GetUsageTotals, EnableMacie, DisableMacie, GetMacieSession, UpdateMacieSession, BatchGetCustomDataIdentifiers, ListManagedDataIdentifiers, and the operations for publication, export and reveal configuration, automated discovery, classification scopes, sensitivity inspection templates, resource profiles, members, invitations and organization administration. Nothing needs a prior EnableMacie call.

The simulator reads the objects itself, in place of the Macie service-linked role; the caller's Amazon S3 permissions are not evaluated, as in AWS. Not modelled: a bucket policy or an AWS KMS key policy that denies the service-linked role in AWS. The simulator reads every object of a job's buckets, so `lastRunErrorStatus.code` is always `NONE`. The errors are the model's: `ValidationException` 400, `AccessDeniedException` 403, `ResourceNotFoundException` 404, `ConflictException` 409 and `ServiceQuotaExceededException` 402.

## What a job accepts

`jobType` `ONE_TIME`; `managedDataIdentifierSelector` `NONE`, stated explicitly, because an omitted selector selects the recommended managed data identifiers and the simulator has none; 1 to 30 `customDataIdentifierIds` (the quota "Custom data identifiers per sensitive data discovery job: 30"); `s3JobDefinition.bucketDefinitions` naming at most 1,000 buckets (the quota "S3 buckets per sensitive data discovery job: 1,000") of the simulator account that exist in the request's Region; a `name` of 1 to 500 and a `description` of at most 200 characters, neither with control characters; `samplingPercentage` 100 or omitted; `initialRun` false or omitted; `tags` that follow the AWS tagging rules (letters, numbers, spaces and `_ . : / = + - @`; no `aws:` prefix in keys or values, in any letter case; keys of 1 to 128 and values of at most 256 characters).

`ValidationException` refuses `SCHEDULED`, `scheduleFrequency`, `initialRun` true, `allowListIds`, `managedDataIdentifierIds`, any other selector, `bucketCriteria`, `scoping`, another `samplingPercentage`, another account and a bucket that does not exist in the Region. `ResourceNotFoundException` refuses a custom data identifier that does not exist in the Region. Which error AWS returns for a missing bucket or identifier was not verified. A refused request stores nothing.

## How a job runs

A job runs inside the CreateClassificationJob request and is `COMPLETE` when the call returns. The request first reads the job's identifiers and objects and matches them outside any write transaction, so other requests are not held up by a regular expression. One SQLite transaction then stores the job and its findings, after checking that every object of the job's buckets (key, ETag, size and modification time) and every identifier is still what was analyzed. If something changed in between, or the client token expired, the request answers `ConflictException` (409), stores nothing and can simply be sent again. The job reports `lastRunErrorStatus.code` `NONE`, `statistics.numberOfRuns` 1 and `initialRun` false. There is no background work. `RUNNING`, `PAUSED`, `USER_PAUSED`, `IDLE` and `CANCELLED` never occur, so there is nothing to pause or cancel and UpdateClassificationJob is not implemented. A request that is refused, fails or is cancelled midway stores no job and no finding. Macie has no operation that deletes a job; the simulator keeps at most 1,000 jobs per Region (a simulator limit) and then answers `ServiceQuotaExceededException`. Job IDs are 32 hexadecimal characters; the AWS format was not verified.

A job analyzes the current version of each object in the native S3 store that meets all of these:

- its key ends in `.htm`, `.html`, `.txt`, `.xml`, `.yaml` or `.yml` in lower case. These are the extensions the "Supported storage classes and formats" page lists for non-binary text, without `.csv`, `.json`, `.jsonl` and `.tsv`: for those four Macie applies column and record rules that the simulator does not have;
- its size is at most 1 MiB (a simulator limit; AWS analyzes non-binary text files up to 20 GB and does not analyze a larger file at all);
- its content is valid UTF-8.

Every other object is skipped without a finding: `.csv`, `.json`, `.jsonl` and `.tsv` files, archives, PDF, Office, Avro and Parquet files, all of which Macie itself analyzes, and anything else. No operation reports the skipped objects one by one. A leading UTF-8 byte order mark is not counted as a character of the first line. A key that ends in a slash, and a name that is only an extension such as `.txt`, have no extension (a simulator choice).

Three more simulator limits are answered with `ValidationException`:

- the buckets of one job hold at most 1,000 objects;
- the objects a job analyzes hold at most 4 MiB together;
- the bytes to analyze multiplied by the regex weight of the job are at most 536,870,912. The weight is, for each identifier, the number of instructions of its compiled RE2 program plus 50. Go's matcher needs at most about 10 nanoseconds for each byte and instruction, so this keeps the matching of one job to a few seconds, well inside the server's 30-second write timeout. For example, three identifiers of three instructions each (such as `a`) may analyze 3,376,546 bytes, thirty of them 337,654 bytes, and one identifier of 203 instructions (`[a-z]{0,100}X`) 2,122,019 bytes.

## Detection

Detection follows the rules the "Configuration options for custom data identifiers" page gives for unstructured data:

- The occurrences are the successive, non-overlapping matches of the regex in the object's text. An empty match is not an occurrence. `^` and `$` bind to the beginning and end of the file.
- A match that contains an ignore word is dropped. Ignore words are case sensitive.
- With keywords, a match counts only when a complete keyword ends at or before the start of the match and at most `maximumMatchDistance` characters (default 50) before the end of the match. Keywords are not case sensitive: the simulator compares after Unicode lower-casing of each character. Distances are counted in characters, not bytes.

The regex is compiled with Go's RE2 engine when an identifier is created or tested. `ValidationException` refuses an expression RE2 cannot compile, which includes backreferences and look-around, and an expression with a capturing group, which that page lists among the constructs Macie does not support. It also refuses an expression whose compiled RE2 program has more than 1,000 instructions: `[a-z]{0,500}` is refused, `a{997}` and `\d{100,}` are accepted. That page says Macie limits the size of bounded repeat groups and the number of repeated wildcards and tests a new regex against sample text; it does not publish the limits, so the simulator's instruction limit is its own and accepts or refuses some expressions differently from Macie (`a*b*a*`, which the page says Macie refuses, is accepted). An identifier that an earlier release of the simulator stored without compiling it is still readable; a job that names it is refused with `ValidationException` if its regex cannot be used.

## Findings

A job stores one finding of type `SensitiveData:S3Object/CustomIdentifier` for each analyzed object in which at least one identifier reaches its lowest `occurrencesThreshold`. Without `severityLevels`, one occurrence produces a Medium finding. The finding's severity is the highest one that any identifier of the object reaches (`Low` 1, `Medium` 2, `High` 3), as "Severity scoring for Macie findings" describes for this type. The finding lists the identifiers that reached a threshold, with `arn`, `name` and `count` as they were when the job ran, and locates occurrences as `lineRanges` (`start` and `end` line, `startColumn` as the 1-based character position on the first line). A finding holds at most 15 locations (the quota "Detection locations per sensitive data finding: 15"), taken in the order the job lists its identifiers; `additionalOccurrences` is true when some occurrences have no location. Whether AWS spreads the 15 locations over several identifiers this way was not verified.

A finding carries `accountId`, `archived` false, `category` `CLASSIFICATION`, `classificationDetails` (`jobArn`, `jobId`, `originType` `SENSITIVE_DATA_DISCOVERY_JOB`, `result` with `status.code` `COMPLETE`, `sizeClassified`, `customDataIdentifiers`, `additionalOccurrences`), `count` 1, `createdAt`, `updatedAt`, `id`, `partition`, `region`, `sample` false, `severity`, `type` and `resourcesAffected` (the bucket's `arn`, `name` and `createdAt`; the object's `bucketArn`, `key`, `path`, `eTag`, `extension`, `lastModified` and `size`). It omits `title`, `description`, `schemaVersion`, `mimeType`, `detailedResultsLocation`, `sensitiveData` and the bucket and object members for owner, encryption, public access, tags, storage class and version, because the simulator has no verified value for them.

Findings filters are stored and never applied: an `ARCHIVE` filter archives nothing. No finding is published to EventBridge or Security Hub, and no sensitive data discovery result is written to S3.

Findings are kept for 90 days, the retention the user guide states, measured against the engine clock on every read; the next job of the Region deletes the expired ones. A Region holds at most 10,000 retained findings (a simulator limit): a job that would exceed it is refused with `ServiceQuotaExceededException` and stores nothing.

## Lists

Without `sortCriteria`, findings and jobs are listed in creation order and buckets by name (simulator choices). ListFindings and GetFindings sort by `createdAt`, `updatedAt`, `severity.score` and `type`; DescribeBuckets by `accountId`, `bucketName`, `objectCount`, `sizeInBytes`, `classifiableObjectCount` and `classifiableSizeInBytes`. Every other filter property, operator and sort attribute is refused with `ValidationException`; the API reference does not state which comparator each job filter key accepts. `maxResults` is 1 to 1,000 (a simulator bound) and defaults to 50, which DescribeBuckets documents and which is a simulator choice for the other two lists. A `nextToken` is bound to its operation, Region, filter and order.

DescribeBuckets returns `accountId`, `bucketArn`, `bucketName`, `bucketCreatedAt`, `region`, `lastUpdated` (the request time), `objectCount`, `sizeInBytes`, `classifiableObjectCount` and `classifiableSizeInBytes` (objects with one of the six extensions, whatever their size or content), `unclassifiableObjectCount` and `unclassifiableObjectSizeInBytes` (all under `fileType`; the native S3 store has only the STANDARD and INTELLIGENT_TIERING storage classes, which Macie supports) and `jobDetails` (`isDefinedInJob`, `isMonitoredByJob` always `FALSE`, and `lastJobId` and `lastJobRunTime` of the last job that named the bucket). It returns no encryption, public access, replication, sharing, tag, versioning, sensitivity or error member.

## Console

Open **AWS service catalog** and select **Amazon Macie**. The panel lists classification jobs and the Region's buckets (following every page token), shows the findings of the selected job, and creates a job from chosen buckets and custom data identifiers. Each list loads and fails on its own. Custom data identifiers are created in the tab of that name below the panel.

## Evidence

- Go tests: `internal/aws/catalog/macie_*_test.go` (wire shapes, matcher, refusals without side effects, limits, restart, Region isolation, IAM allow, explicit and implicit deny, paging, filters, 501, rows of the previous release, concurrency, storage faults), `internal/aws/macie_s3_test.go` (the bridge to the native S3 store) and `internal/server/macie_classification_test.go` (S3 API, a participant's identity policy, two teams, restart).
- `test/e2e/catalog_fixtures/macie2.json` is run by `test/e2e/aws_catalog_fixtures.py`. `test/e2e/macie_classification.py` drives the same workflow with boto3 against the built binary, with a second team and a restart; it is run by hand and is not a CI step.
- `formal/MacieClassificationJob.tla` is a finite model of the job transaction, client-token replay and retention. It is not a proof of the Go code.
