# Amazon Comprehend Medical

The simulator serves the asynchronous analysis job lifecycle of the pinned Amazon Comprehend Medical model (botocore 1.41.6, JSON 1.1, target prefix `ComprehendMedical_20181030`, signing name `comprehendmedical`) against the team's SQLite database. It has no clinical language model and fakes no extraction. A started job is recorded, can be read back and listed, and always ends as `FAILED` with a message that says why. Every operation that would return extracted entities answers HTTP 501 `UnknownOperationException`.

This is a part of issue #167, not all of it: the issue asks for "explicit evidence for any supported extraction", and no extraction is supported. Medical entity detection, PHI detection and ontology linking need a trained model that the single binary does not carry, and a rule-based substitute would return entities AWS would not return.

## Sources

Read on 2026-12-10:

- The pinned botocore 1.41.6 `comprehendmedical` model: operations, members, patterns, enumerations, errors and their documentation strings.
- The API reference pages [StartEntitiesDetectionV2Job](https://docs.aws.amazon.com/comprehend-medical/latest/api/API_StartEntitiesDetectionV2Job.html), [StopEntitiesDetectionV2Job](https://docs.aws.amazon.com/comprehend-medical/latest/api/API_StopEntitiesDetectionV2Job.html), [ListEntitiesDetectionV2Jobs](https://docs.aws.amazon.com/comprehend-medical/latest/api/API_ListEntitiesDetectionV2Jobs.html), [DescribeEntitiesDetectionV2Job](https://docs.aws.amazon.com/comprehend-medical/latest/api/API_DescribeEntitiesDetectionV2Job.html), [ComprehendMedicalAsyncJobFilter](https://docs.aws.amazon.com/comprehend-medical/latest/api/API_ComprehendMedicalAsyncJobFilter.html), [ComprehendMedicalAsyncJobProperties](https://docs.aws.amazon.com/comprehend-medical/latest/api/API_ComprehendMedicalAsyncJobProperties.html) and [Common Error Types](https://docs.aws.amazon.com/comprehend-medical/latest/api/CommonErrors.html). The other four job types' pages were not read; their models carry the same members and errors.
- The developer guide pages [Guidelines and quotas](https://docs.aws.amazon.com/comprehend-medical/latest/dev/comprehendmedical-quotas.html), [Text analysis batch APIs](https://docs.aws.amazon.com/comprehend-medical/latest/dev/textanalysis-batchapi.html) and [AWS managed policies](https://docs.aws.amazon.com/comprehend-medical/latest/dev/security-iam-awsmanpol.html).
- The [endpoints and quotas page](https://docs.aws.amazon.com/general/latest/gr/comprehend-med_region.html) of the AWS General Reference.
- The service authorization reference `https://servicereference.us-east-1.amazonaws.com/v1/comprehendmedical/comprehendmedical.json`.
- For comparison only, the Amazon Comprehend page [StopEntitiesDetectionJob](https://docs.aws.amazon.com/comprehend/latest/APIReference/API_StopEntitiesDetectionJob.html), which is a different service.

No end-of-support or deprecation notice for the service was found on these pages. The pinned model marks `DetectEntities` as deprecated in favour of `DetectEntitiesV2`.

## Operations

| Operation | Behaviour |
| --- | --- |
| StartEntitiesDetectionV2Job, StartPHIDetectionJob, StartICD10CMInferenceJob, StartRxNormInferenceJob, StartSNOMEDCTInferenceJob | Validate, authorize, then record the job in the request Region and return its 32-character `JobId`. |
| DescribeEntitiesDetectionV2Job, DescribePHIDetectionJob, DescribeICD10CMInferenceJob, DescribeRxNormInferenceJob, DescribeSNOMEDCTInferenceJob | Return the job's `ComprehendMedicalAsyncJobProperties`. An unknown `JobId` is `ResourceNotFoundException`. |
| ListEntitiesDetectionV2Jobs, ListPHIDetectionJobs, ListICD10CMInferenceJobs, ListRxNormInferenceJobs, ListSNOMEDCTInferenceJobs | Page through the Region's jobs of that type with an optional filter. |
| StopEntitiesDetectionV2Job, StopPHIDetectionJob, StopICD10CMInferenceJob, StopRxNormInferenceJob, StopSNOMEDCTInferenceJob | Always refused: `InvalidRequestException` for an existing job, `ResourceNotFoundException` for an unknown one. |
| DetectEntities, DetectEntitiesV2, DetectPHI, InferICD10CM, InferRxNorm, InferSNOMEDCT | Not implemented: HTTP 501 `UnknownOperationException`. |

A `JobId` is found only under its own job type and Region. A PHI detection job ID given to `DescribeEntitiesDetectionV2Job` is not found.

## What a job records

A started job is stored with `JobStatus` `FAILED`, `SubmitTime` and `EndTime` both set to the engine clock at the start, and the `Message` "The simulator has no Amazon Comprehend Medical analysis engine: no input was read from Amazon S3, no document was analyzed and no output or manifest was written." It returns `JobName`, `InputDataConfig`, `OutputDataConfig`, `DataAccessRoleArn`, `KMSKey` and `LanguageCode` as given. It never reports `ManifestFilePath`, `ModelVersion` or `ExpirationTime`, because no manifest, model or documented retention exists. Timestamps leave as epoch seconds with milliseconds, as the JSON protocol requires.

Nothing outside the job table is touched. The simulator does not check that the input and output buckets exist, are in the Region or are reachable by the role, does not check the role itself (a `DataAccessRoleArn` that names a role that does not exist, or a role of another account, starts a job), does not assume `DataAccessRoleArn`, does not use `KMSKey`, and writes no output directory, success manifest or unprocessed manifest. The job never passes through `SUBMITTED` or `IN_PROGRESS`, so `STOP_REQUESTED`, `STOPPED`, `COMPLETED` and `PARTIAL_SUCCESS` never occur.

## Validation

- Required members, lengths, `LanguageCode` (`en` only) and the patterns of `JobName`, `ClientRequestToken`, `DataAccessRoleArn` (`arn:aws(-[^:]+)?:iam::[0-9]{12}:role/.+`) and `JobId` come from the pinned model and are checked by the shared request validation.
- `S3Bucket` has the model pattern `^[0-9a-z\.\-_]*(?!\.)$`. Go's regular expressions cannot compile the lookahead, so the simulator applies the character class itself: lowercase letters, digits, periods, hyphens and underscores, 3 to 63 characters. The lookahead stands only before the end of the text and therefore excludes nothing, so a trailing period is accepted as the pattern allows. A bucket such as `Upper`, `has space` or `k@xy` is refused with `InvalidRequestException`.
- The guidelines page says "Amazon Comprehend Medical does not allow sequential forward slash characters (//) in file paths for async jobs". An `S3Key` that contains `//` is refused with `InvalidRequestException`. Which error AWS returns for it is not stated and unverified.
- `ClientRequestToken` is an idempotency token. A start with a token already used for the same job type in the same Region returns the first job's `JobId` when the other parameters are the same, and `InvalidRequestException` when they differ. AWS does not document either the window or the error; the simulator keeps the token for as long as the job is stored. Without a token every start is a new job and stores no token, so no token a client sends later returns it (boto3 fills a random token in automatically).

## Lists

- `MaxResults` is 1 to 500 and defaults to 100, as documented.
- Without a filter, and under `JobName`, `JobStatus` or `SubmitTimeBefore`, jobs are listed in submission order, oldest first. Under `SubmitTimeAfter` they are listed newest first. The API reference states the order for the two time filters; the order without a filter is the simulator's choice.
- `SubmitTimeBefore` and `SubmitTimeAfter` are strict and compared at millisecond precision. `JobName` matches exactly and case-sensitively (unverified). `JobStatus` matches the stored status, so only `FAILED` ever returns jobs.
- "You can only set one filter at a time" (API reference): a `Filter` with more than one member is refused with `ValidationException`, the error the model describes as "The filter that you specified for the operation is invalid".
- `NextToken` is bound to the operation, Region and filter. Any other token is refused with `InvalidRequestException` (a simulator choice; the reference does not name the error). A denied caller is answered `AccessDeniedException` whatever token it sends.

## Limits

- The quotas page documents "Maximum number of active running batch jobs for each operation: 10 jobs". No job is ever active here, so the limit cannot be reached.
- Each Region keeps at most 1000 jobs per job type. This is a simulator limit, not an AWS quota, and a start beyond it is refused with `TooManyRequestsException`. Jobs are never deleted because the official retention behind `ExpirationTime` is not documented.
- The request rate quotas (5 or 10 transactions per second) are not enforced.

## Authorization

The service authorization reference lists no resource type for any Comprehend Medical action, so every operation is authorized as `comprehendmedical:<Operation>` on `*`. The Start operations are then authorized as `iam:PassRole` on `DataAccessRoleArn`, the dependent action the reference lists. The `iam:PassedToService` context (`comprehendmedical.amazonaws.com`) is not evaluated. Authorization comes before any read or write: a denied caller learns nothing about stored jobs, and a denied start stores nothing. `AccessDeniedException` is HTTP 403 as the Common Error Types page lists; `InvalidRequestException`, `ResourceNotFoundException`, `ValidationException` and `TooManyRequestsException` are HTTP 400 as the API reference lists.

## Regions

The endpoints page lists us-east-1, us-east-2, us-west-2, ap-southeast-2, ca-central-1, eu-west-1, eu-west-2 and AWS GovCloud (US-West). A request signed for another Region that the simulator serves (ap-northeast-1) is refused with HTTP 400 and the message "Amazon Comprehend Medical has no endpoint in ap-northeast-1." Jobs, tokens and limits are kept per Region.

## Storage and restart

Jobs are rows of `aws_comprehendmedical_jobs` in the team's database and survive a restart; another team's process has its own database and sees none of them. A start runs in one transaction: a refused or failed start leaves the table as it was. Start-up creates the table and stores no row. This is the first release of the service, so no rows of an earlier release exist.

## Console

Open **AWS service catalog** and select **Amazon Comprehend Medical**. The panel states that no analysis engine exists, lists the jobs of the chosen job type (following every `NextToken`), shows one job's properties and starts a job from bucket, key, role and name fields that follow the rules above. It offers no stop button, because every stop is refused.

## Tests

- `internal/aws/catalog/comprehendmedical_test.go`: the wire shapes of every job type, epoch timestamps, refusals without side effects, the bucket and key rules, IAM allow, deny and explicit deny of the operation and of `iam:PassRole`, a denied list with a malformed token, a role of another account, token replay and conflict, a start without a token that no client token returns, pagination and every filter, the default page of 100, the 1000-job limit, restart, Region isolation and the unoffered Region, concurrent starts, storage faults and the 501 answers.
- `tools/console/test/comprehendmedical-jobs.test.mjs`: the panel helpers, pagination, 204 handling, per-section errors, stale answers after a change of job type or job, and a start that answers after the panel is closed.
- `test/e2e/catalog_fixtures/comprehendmedical.json`, run by `test/e2e/aws_catalog_fixtures.py`: an SDK lifecycle against two real binaries with a restart.
- `test/e2e/comprehendmedical_jobs.py`: a boto3 run of all five job types with paging, filters, a restart, a second team and the unoffered Region. No CI step runs it; run it by hand with `python3 -B test/e2e/comprehendmedical_jobs.py` after building `dist/tenkacloud-simulator`.
- `formal/ComprehendMedicalJobs.tla`: a finite model of one job type in three Regions (see `formal/models.json` for its bounds and limits).
