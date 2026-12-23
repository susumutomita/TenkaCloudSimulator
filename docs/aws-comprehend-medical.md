# Amazon Comprehend Medical

The simulator serves `DetectPHI` and the asynchronous analysis job lifecycle of the pinned Amazon Comprehend Medical model (botocore 1.41.6, JSON 1.1, target prefix `ComprehendMedical_20181030`, signing name `comprehendmedical`) against the team's SQLite database.

**Use synthetic text only.** This is a simulator, not a medical service: do not send it real patient data, and do not use it to de-identify text. It misses most names and every address.

It has no clinical language model and imitates none. One kind of extraction needs no model: protected health information (PHI) that has a written form, such as an e-mail address, a date or a number after `MRN:`. `DetectPHI` and `StartPHIDetectionJob` find that with the simulator's own rules, which are all listed [below](#phi-rules). Medical entities, ICD-10-CM, RxNorm and SNOMED CT need a trained model: their synchronous operations answer HTTP 501 `UnknownOperationException`, and their jobs are recorded as `FAILED` with a message that says why.

## Sources

Read on 2026-12-10, the PHI pages on 2026-12-23:

- The pinned botocore 1.41.6 `comprehendmedical` model: operations, members, patterns, enumerations, errors and their documentation strings.
- The API reference pages [StartEntitiesDetectionV2Job](https://docs.aws.amazon.com/comprehend-medical/latest/api/API_StartEntitiesDetectionV2Job.html), [StopEntitiesDetectionV2Job](https://docs.aws.amazon.com/comprehend-medical/latest/api/API_StopEntitiesDetectionV2Job.html), [ListEntitiesDetectionV2Jobs](https://docs.aws.amazon.com/comprehend-medical/latest/api/API_ListEntitiesDetectionV2Jobs.html), [DescribeEntitiesDetectionV2Job](https://docs.aws.amazon.com/comprehend-medical/latest/api/API_DescribeEntitiesDetectionV2Job.html), [ComprehendMedicalAsyncJobFilter](https://docs.aws.amazon.com/comprehend-medical/latest/api/API_ComprehendMedicalAsyncJobFilter.html), [ComprehendMedicalAsyncJobProperties](https://docs.aws.amazon.com/comprehend-medical/latest/api/API_ComprehendMedicalAsyncJobProperties.html) and [Common Error Types](https://docs.aws.amazon.com/comprehend-medical/latest/api/CommonErrors.html). - The API reference pages [DetectPHI](https://docs.aws.amazon.com/comprehend-medical/latest/api/API_DetectPHI.html), [Entity](https://docs.aws.amazon.com/comprehend-medical/latest/api/API_Entity.html) and [StartPHIDetectionJob](https://docs.aws.amazon.com/comprehend-medical/latest/api/API_StartPHIDetectionJob.html). The pages of the three ontology job types were not read; their models carry the same members and errors.
- The developer guide page [Detect PHI](https://docs.aws.amazon.com/comprehend-medical/latest/dev/textanalysis-phi.html): the PHI types and the example response.
- The AWS CLI example of [describe-phi-detection-job](https://docs.aws.amazon.com/cli/latest/reference/comprehendmedical/describe-phi-detection-job.html): the output directory in `OutputDataConfig.S3Key`.
- The developer guide pages [Guidelines and quotas](https://docs.aws.amazon.com/comprehend-medical/latest/dev/comprehendmedical-quotas.html), [Text analysis batch APIs](https://docs.aws.amazon.com/comprehend-medical/latest/dev/textanalysis-batchapi.html) and [AWS managed policies](https://docs.aws.amazon.com/comprehend-medical/latest/dev/security-iam-awsmanpol.html).
- The [endpoints and quotas page](https://docs.aws.amazon.com/general/latest/gr/comprehend-med_region.html) of the AWS General Reference.
- The service authorization reference `https://servicereference.us-east-1.amazonaws.com/v1/comprehendmedical/comprehendmedical.json`.
- For comparison only, the Amazon Comprehend page [StopEntitiesDetectionJob](https://docs.aws.amazon.com/comprehend/latest/APIReference/API_StopEntitiesDetectionJob.html), which is a different service.

No end-of-support or deprecation notice for the service was found on these pages. The pinned model marks `DetectEntities` as deprecated in favour of `DetectEntitiesV2`.

## Operations

| Operation | Behaviour |
| --- | --- |
| [DetectPHI](https://docs.aws.amazon.com/comprehend-medical/latest/api/API_DetectPHI.html) | Returns the PHI with a [written form](#phi-rules) in `Text`. The text and the entities are not stored or logged. |
| StartEntitiesDetectionV2Job, StartPHIDetectionJob, StartICD10CMInferenceJob, StartRxNormInferenceJob, StartSNOMEDCTInferenceJob | Validate, authorize, then record the job in the request Region and return its 32-character `JobId`. StartPHIDetectionJob also [runs the job](#phi-detection-jobs) first. |
| DescribeEntitiesDetectionV2Job, DescribePHIDetectionJob, DescribeICD10CMInferenceJob, DescribeRxNormInferenceJob, DescribeSNOMEDCTInferenceJob | Return the job's `ComprehendMedicalAsyncJobProperties`. An unknown `JobId` is `ResourceNotFoundException`. |
| ListEntitiesDetectionV2Jobs, ListPHIDetectionJobs, ListICD10CMInferenceJobs, ListRxNormInferenceJobs, ListSNOMEDCTInferenceJobs | Page through the Region's jobs of that type with an optional filter. |
| StopEntitiesDetectionV2Job, StopPHIDetectionJob, StopICD10CMInferenceJob, StopRxNormInferenceJob, StopSNOMEDCTInferenceJob | Always refused: `InvalidRequestException` for an existing job, `ResourceNotFoundException` for an unknown one. |
| DetectEntities, DetectEntitiesV2, InferICD10CM, InferRxNorm, InferSNOMEDCT | Not implemented: HTTP 501 `UnknownOperationException`. |

A `JobId` is found only under its own job type and Region. A PHI detection job ID given to `DescribeEntitiesDetectionV2Job` is not found.

## PHI rules

Each rule is the simulator's own. It matches characters and does not understand the text. The types are those of the guide page "Detect PHI". Text that one rule has taken is not given to a later one, so a date inside a URL belongs to the URL; the order is the order of this table. No entity starts or ends inside a word or a number. A combining mark, such as the one of a decomposed `ü`, belongs to its letter.

| Type | What is found | What is missed | What is taken wrongly |
| --- | --- | --- | --- |
| `URL` | `http://`, `https://` or `www.` up to white space, a quotation mark or an angle bracket, without closing punctuation | `example.org` alone, other schemes | a public web page that identifies nobody |
| `EMAIL` | letters, digits and `._%+'-`, then `@` and a domain name | `jane at example dot org`, `jane@localhost`, letters outside ASCII | |
| `ID` | a value with at least one digit after `MRN`, `SSN`, `NPI`, `VIN`, or after account, certificate, chart, clinical trial, device, encounter, facility, health plan, license, medical record, member, patient, policy, serial, social security, subscriber or vehicle with `number`, `no.`, `ID`, `identifier` or `#`; also `123-45-6789` and `NCT01234567` alone | `A-1234567` without a label, `Record: 12345`; of `account no. 1234 5678` only `1234` | `patient #2` in "patient #2 of 5" |
| `PHONE_OR_FAX` | `(206) 555-0100`, `206-555-0100`, `206.555.0100`, `+44 20 7946 0958`, `+33 1 42 68 53 00` (8 to 15 digits after `+`, in two to seven groups of one to four digits after the country code, the last of two or more), and 7, 10 or 11 digits after phone, telephone, tel, fax, pager or mobile; an extension such as `x12` is part of it | `555-0100` or `206 555 0100` without a label, a five-digit pager number, a number after `+` with a date directly behind it; `911` and `1-800-QUIT-NOW` are left out as the guide says | an article number written `123-456-7890`; a number that follows directly, such as `12` in "+44 20 7946 0958 12 mg" |
| `DATE` | `2026-12-23` (also before `T10:00`), `12/23/2026`, `23/12/2026`, `12/23/26`, `12-23-2026`, `December 23, 2026`, `23 Dec 2026`, `23-Dec-2026`, `Dec 23`, `December 2026`. Years are 1800 to 2199 or two digits after slashes. The calendar is not checked | `12/23`, `23.12.2026`, `2026` alone, `december 23` in lower case, `yesterday`, `Christmas` | `5/10/15` in "doses 5/10/15 mg", `02/30/2026` |
| `AGE` | `48` in `48-year-old`, `48 years old`, `48 yo`, `48 y/o`, `age: 48`, `aged 48`; `2.5` in `2.5-year-old`; `45-60` in `45-60 years old`. The entity is the number alone, as in the guide's example. In `18-month-old` it is `18-month`, because the guide says "Default is in years unless otherwise noted" | `48F`, `forty-eight-year-old`, `in her forties`, `2,5 years old` with a comma, and a number that belongs to a longer one, as in `120/80` | `3-day` in "3-day-old rash" |
| `NAME` | one to three capitalized words or initials after `Mr`, `Mrs`, `Ms`, `Dr.` or `Prof.`; one to four after a field `Name:`, `Patient name:`, `Full name:`, `First name:`, `Middle name:` or `Last name:` that starts a line or follows punctuation, when the field ends there or another known field follows. A name ends before the label of a next field, so "Mr. Smith Age 48" gives `Smith` | every name without a title or such a field, as in "Patient is John Smith"; `Patient: Jane Doe`; names in capitals or lower case; `Smith` in "Dr. Smith December 5", because the date takes a part of it; `Date` in "Dr. Jane Date", because it is also a label | `Springfield` in "12 Lake Dr. Springfield", `Smith Monday` in "Dr. Smith Monday", `Unknown` in "Name: Unknown" |
| `ADDRESS`, `PROFESSION` | never | `100 Main Street`, `teacher` | |

No rule for `ADDRESS` or `PROFESSION` is precise enough to be honest, so there is none.

How to read a result:

- `ModelVersion` is `tenkacloud-simulator-phi-rules-1`. AWS returns the version of its model as `X.X.X`; this names the simulator's rules and changes when a rule changes.
- `Score` is always `1`. It says that a rule matched. It is no measure of confidence, so a threshold that you tune here means nothing for AWS.
- `BeginOffset` and `EndOffset` count Unicode code points from 0, and `EndOffset` is the position after the last one, as in the guide's example ("John Smith" is 11 to 21). In the AWS CLI example of `detect-phi` the end is one lower; the simulator follows the guide.
- `Category` is `PROTECTED_HEALTH_INFORMATION`, `Traits` is empty, `Attributes` is absent and `PaginationToken` is never returned.

`Text` holds at most 20,000 bytes. The API reference says both "fewer than 20,000 bytes" and a maximum length of 20000. A longer text is `TextSizeLimitExceededException`. A text with the character U+FFFD, which is what bytes that are not UTF-8 become, is `InvalidEncodingException`.

## PHI detection jobs

StartPHIDetectionJob runs the job before it answers, as the jobs of [Amazon Comprehend](aws-comprehend.md) do here. AWS runs it later and shows `SUBMITTED` and `IN_PROGRESS` first.

- **Role.** `DataAccessRoleArn` must be a role of the simulator account that trusts `comprehendmedical.amazonaws.com`. Its identity policy must allow `s3:ListBucket` on the input bucket, `s3:GetObject` on every object read and `s3:PutObject` on every object written, as the guide page "Text analysis batch APIs" lists. The guide also lists `s3:ListBucket` on the output bucket; it is not needed here. The caller's own S3 permissions are not used. The local IAM refuses a trust policy for a service that has a condition (`MalformedPolicyDocument`), so create the role without the `aws:SourceAccount` and `aws:SourceArn` conditions that the guide recommends. Bucket policies and KMS are not evaluated.
- **Input.** Every object of the bucket whose key starts with `InputDataConfig.S3Key`. The buckets must be in the Region of the request.
- **Output.** One directory, `<OutputDataConfig.S3Key>/<account>-PHIDetection-<JobId>/`. It holds one JSON file for every analyzed input file, named after the part of its key below the last `/` of `InputDataConfig.S3Key`, with `.out` added. The content is that of the guide's example (`Entities`, `UnmappedAttributes`) and `ModelVersion`.
- **Manifests.** `manifest.json` in that directory summarizes the job. `Manifest_<account>-PHIDetection-<JobId>/success/manifest.json` lists the analyzed files and `.../failed/manifest.json` the others with an error code and message. The members are those of the guide. The guide does not name the three files and does not say whether they are in the job's directory, so both are the simulator's choice.
- **Refused files.** An empty file is `InvalidRequestException`, a file over 70,000 bytes `TextSizeLimitExceededException` and a file that is not UTF-8 `InvalidEncodingException`. The guide does not list the codes.

| Result | `JobStatus` |
| --- | --- |
| Every file was analyzed | `COMPLETED` |
| Some files were refused | `PARTIAL_SUCCESS` |
| Every file was refused. The manifests are written | `FAILED` |
| The role, a bucket or a key refused, nothing matched `S3Key`, a limit was passed, or `KMSKey` was given. Nothing is written | `FAILED` |

`Message` always gives the reason, and for an analyzed job says that the simulator's own rules were used. When output was written, `OutputDataConfig.S3Key` is the directory and `ManifestFilePath` the `s3://` address of the summary. `ModelVersion` is present when at least one file was analyzed. `KMSKey` fails the job because the simulator would write the output unencrypted. The start itself is accepted as before.

The input is read in one transaction, analyzed outside of it, and the output and the job are stored in another one: a job never has a part of its output. The text and the entities are in the output objects only, never in the job, an event or a log.

## The other four job types

A started job is stored with `JobStatus` `FAILED`, `SubmitTime` and `EndTime` both set to the engine clock at the start, and the `Message` "The simulator has no Amazon Comprehend Medical analysis engine: no input was read from Amazon S3, no document was analyzed and no output or manifest was written." It never reports `ManifestFilePath` or `ModelVersion`.

Nothing outside the job table is touched. The simulator does not check that the input and output buckets exist, are in the Region or are reachable by the role, does not check the role itself (a `DataAccessRoleArn` that names a role that does not exist, or a role of another account, starts a job), does not assume `DataAccessRoleArn`, does not use `KMSKey`, and writes no output directory or manifest.

## What every job records

A job returns `JobName`, `InputDataConfig`, `OutputDataConfig`, `DataAccessRoleArn`, `KMSKey` and `LanguageCode` as given, except for the directory above. It never reports `ExpirationTime`, because the reference gives no retention period. Timestamps leave as epoch seconds with milliseconds, as the JSON protocol requires. A read never shows a job in `SUBMITTED` or `IN_PROGRESS`, so `STOP_REQUESTED` and `STOPPED` never occur.

## Validation

- Required members, lengths, `LanguageCode` (`en` only) and the patterns of `JobName`, `ClientRequestToken`, `DataAccessRoleArn` (`arn:aws(-[^:]+)?:iam::[0-9]{12}:role/.+`) and `JobId` come from the pinned model and are checked by the shared request validation.
- `S3Bucket` has the model pattern `^[0-9a-z\.\-_]*(?!\.)$`. Go's regular expressions cannot compile the lookahead, so the simulator applies the character class itself: lowercase letters, digits, periods, hyphens and underscores, 3 to 63 characters. The lookahead stands only before the end of the text and therefore excludes nothing, so a trailing period is accepted as the pattern allows. A bucket such as `Upper`, `has space` or `k@xy` is refused with `InvalidRequestException`.
- The guidelines page says "Amazon Comprehend Medical does not allow sequential forward slash characters (//) in file paths for async jobs". An `S3Key` that contains `//` is refused with `InvalidRequestException`. Which error AWS returns for it is not stated and unverified.
- `ClientRequestToken` is an idempotency token. A start with a token already used for the same job type in the same Region returns the first job's `JobId` when the other parameters are the same, and `InvalidRequestException` when they differ. AWS does not document either the window or the error; the simulator keeps the token for as long as the job is stored. Without a token every start is a new job and stores no token, so no token a client sends later returns it (boto3 fills a random token in automatically).

## Lists

- `MaxResults` is 1 to 500 and defaults to 100, as documented.
- Without a filter, and under `JobName`, `JobStatus` or `SubmitTimeBefore`, jobs are listed in submission order, oldest first. Under `SubmitTimeAfter` they are listed newest first. The API reference states the order for the two time filters; the order without a filter is the simulator's choice.
- `SubmitTimeBefore` and `SubmitTimeAfter` are strict and compared at millisecond precision. `JobName` matches exactly and case-sensitively (unverified). `JobStatus` matches the stored status.
- "You can only set one filter at a time" (API reference): a `Filter` with more than one member is refused with `ValidationException`, the error the model describes as "The filter that you specified for the operation is invalid".
- `NextToken` is bound to the operation, Region and filter. Any other token is refused with `InvalidRequestException` (a simulator choice; the reference does not name the error). A denied caller is answered `AccessDeniedException` whatever token it sends.

## Limits

- The quotas page documents "Maximum number of active running batch jobs for each operation: 10 jobs". No job is ever active after its start has answered, so the limit is not enforced.
- One PHI detection job reads at most 50 files and 512 KiB and writes at most 8 MiB. These are simulator limits; the quotas page allows 5,000,000 files and 1 GB. The limit of 70 KB for one file is AWS's own.
- Each Region keeps at most 1000 jobs per job type. This is a simulator limit, not an AWS quota, and a start beyond it is refused with `TooManyRequestsException`. Jobs are never deleted because the official retention behind `ExpirationTime` is not documented.
- The request rate quotas (40 transactions and 40,000 characters per second for DetectPHI, 5 or 10 transactions per second for the job operations) are not enforced.

## Authorization

The service authorization reference lists no resource type for any Comprehend Medical action, so every operation is authorized as `comprehendmedical:<Operation>` on `*`. The Start operations are then authorized as `iam:PassRole` on `DataAccessRoleArn`, the dependent action the reference lists. The `iam:PassedToService` context (`comprehendmedical.amazonaws.com`) is not evaluated. Authorization comes before any read or write: a denied caller learns nothing about stored jobs, and a denied start stores nothing. `AccessDeniedException` is HTTP 403 as the Common Error Types page lists; `InvalidRequestException`, `ResourceNotFoundException`, `ValidationException`, `TextSizeLimitExceededException`, `InvalidEncodingException` and `TooManyRequestsException` are HTTP 400 as the API reference lists.

## Regions

The endpoints page lists us-east-1, us-east-2, us-west-2, ap-southeast-2, ca-central-1, eu-west-1, eu-west-2 and AWS GovCloud (US-West). A request signed for another Region that the simulator serves (ap-northeast-1) is refused with HTTP 400 and the message "Amazon Comprehend Medical has no endpoint in ap-northeast-1." Jobs, tokens and limits are kept per Region.

## Storage and restart

Jobs are rows of `aws_comprehendmedical_jobs` in the team's database and survive a restart; another team's process has its own database and sees none of them. A start stores its job in one transaction: a refused or failed start leaves the table as it was. A PHI detection job uses two: the first only reads the input, and the second stores the output together with the job. Start-up creates the table and stores no row. It adds the columns `output_directory` and `model_version` to a table of an earlier release. A PHI detection job that such a release recorded as `FAILED` stays `FAILED`, also when its token is replayed.

## Console

Open **AWS service catalog** and select **Amazon Comprehend Medical**. The panel states what is analyzed and what is not, lists the jobs of the chosen job type (following every `NextToken`), shows one job's properties and starts a job from bucket, key, role and name fields that follow the rules above. It offers no stop button, because every stop is refused.

## Tests

- `internal/aws/catalog/comprehendmedical_test.go` and `comprehendmedical_phi_test.go`: the wire shapes of every job type, epoch timestamps, refusals without side effects, the bucket and key rules, the written forms of PHI, a PHI detection job with refused files, IAM allow, deny and explicit deny of the operation and of `iam:PassRole`, a denied list with a malformed token, a role of another account, token replay and conflict, a start without a token that no client token returns, pagination and every filter, the default page of 100, the 1000-job limit, restart, Region isolation and the unoffered Region, concurrent starts, storage faults and the 501 answers.
- `tools/console/test/comprehendmedical-jobs.test.mjs`: the panel helpers, pagination, 204 handling, per-section errors, stale answers after a change of job type or job, and a start that answers after the panel is closed.
- `test/e2e/catalog_fixtures/comprehendmedical.json`, run by `test/e2e/aws_catalog_fixtures.py`: an SDK lifecycle against two real binaries with a restart.
- `test/e2e/comprehendmedical_jobs.py`: a boto3 run of all five job types with paging, filters, a restart, a second team and the unoffered Region. No CI step runs it; run it by hand with `python3 -B test/e2e/comprehendmedical_jobs.py` after building `dist/tenkacloud-simulator`.
- `formal/ComprehendMedicalJobs.tla`: a finite model of one job type without analysis in three Regions (see `formal/models.json` for its bounds and limits).
