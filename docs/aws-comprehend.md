# Amazon Comprehend custom classification

The simulator serves the Amazon Comprehend JSON 1.1 API (target prefix `Comprehend_20171127`, pinned botocore 1.41.6) for flywheel metadata, custom document classifiers and asynchronous document classification jobs. Each team runs its own process, SQLite database and token authority; classifiers, their models and jobs are kept per Region and survive a restart. The console, Scalar and the SDK use the same HTTP API.

**What the classifier is.** `CreateDocumentClassifier` trains a model from your training data inside the request. The model is the simulator's own multinomial naive Bayes over lower-cased letter and digit tokens with add-one smoothing. It stores one count per label and token that occurs, so its size follows the training bytes (the worst accepted input, 1,000 labels of 50 distinct one-token documents, gives a model of about 0.9 MB), not vocabulary times labels. It is computed from the documents you supply, so a job's labels and scores come from that data and not from a canned answer, but it is not the Amazon Comprehend model: scores are posterior probabilities of this naive Bayes and are not comparable to Comprehend's. No pretrained model exists, so detection and every other analysis job are refused.

## Operations

| Operation | Behaviour |
| --- | --- |
| [CreateDocumentClassifier](https://docs.aws.amazon.com/comprehend/latest/APIReference/API_CreateDocumentClassifier.html) | Reads every object of the local S3 store whose key starts with `InputDataConfig.S3Uri` (the URI "can point to a single input file or ... the prefix for a collection of input files", as the pinned model documents), parses COMPREHEND_CSV and trains a `MULTI_CLASS` classifier. When the call returns the classifier is `TRAINED` with `ClassifierMetadata.NumberOfLabels` and `NumberOfTrainedDocuments`, or `IN_ERROR` with `Message` (data problem, missing bucket or object, denied role). The ARN is `arn:aws:comprehend:<region>:<account>:document-classifier/<name>` plus `/version/<VersionName>` when a version is given. |
| [DescribeDocumentClassifier](https://docs.aws.amazon.com/comprehend/latest/APIReference/API_DescribeDocumentClassifier.html) | By the exact classifier ARN of the Region. |
| [ListDocumentClassifiers](https://docs.aws.amazon.com/comprehend/latest/APIReference/API_ListDocumentClassifiers.html) | `Filter` with one member: `Status`, `DocumentClassifierName` (all versions of the name), `SubmitTimeBefore` (oldest first) or `SubmitTimeAfter` (newest first, as the model documents). Without a filter, oldest first (a simulator choice). |
| ListDocumentClassifierSummaries | One entry per classifier name: `NumberOfVersions` and the latest version's name, status and submit time, in the order the first version of each name was created. |
| [DeleteDocumentClassifier](https://docs.aws.amazon.com/comprehend/latest/APIReference/API_DeleteDocumentClassifier.html) | Removes the classifier and its model at once. AWS puts the classifier into `DELETING` and removes it in the background; the simulator never shows `DELETING`. Jobs that used it keep naming its ARN. |
| [StartDocumentClassificationJob](https://docs.aws.amazon.com/comprehend/latest/APIReference/API_StartDocumentClassificationJob.html) | Runs the job inside the request with a `TRAINED` classifier of the Region and returns `COMPLETED` or `FAILED`. Input: every object under `InputDataConfig.S3Uri`; `ONE_DOC_PER_FILE` (also when `InputFormat` is omitted, a simulator choice) or `ONE_DOC_PER_LINE`. Output: one object, see below. |
| DescribeDocumentClassificationJob, ListDocumentClassificationJobs | By `JobId` (32 lowercase hexadecimal characters); the list filters on one of `JobName`, `JobStatus`, `SubmitTimeBefore`, `SubmitTimeAfter`, ordered as for classifiers. |
| CreateFlywheel, DescribeFlywheel, UpdateFlywheel, DeleteFlywheel | Stored configuration only, unchanged by this work; flywheels manage no model, so `ActiveModelArn` is refused. |
| TagResource, UntagResource, ListTagsForResource | Flywheels, classifiers and jobs by ARN; at most 50 tags. Keys that start with `aws:` (any letter case) are refused with `InvalidRequestException` on TagResource and every create, as the guide [Tagging your resources](https://docs.aws.amazon.com/comprehend/latest/dg/tagging.html) reserves the prefix; UntagResource still removes such a key so that tags stored by an earlier release stay removable (AWS does not let callers delete them). |

Every other operation of the pinned model answers HTTP 501 `UnknownOperationException`, including `StopTrainingDocumentClassifier` (training never runs in the background, so there is nothing to stop), `ClassifyDocument` and the endpoint operations, all `Detect*`, `BatchDetect*` and `ContainsPiiEntities` calls, every other `Start*`/`Describe*`/`List*`/`Stop*` analysis job, entity recognizers, datasets, flywheel iterations, `ImportModel` and resource policies.

### Training data and job output

- COMPREHEND_CSV as the Developer Guide page "Multi-class mode" describes it: UTF-8, two columns (label, then document), no header row; rows end in `\n` or `\r\n`; quoted fields follow Go `encoding/csv`. A byte order mark, invalid UTF-8, a row with another number of fields, a bare quote in an unquoted field or an empty label leaves the classifier `IN_ERROR`.
- Documented rules applied ("Guidelines and quotas"): 2 to 1,000 labels, at least 50 training documents per label for the CSV format, labels of at most 5,000 characters. Custom classification languages are `de`, `en`, `es`, `fr`, `it` and `pt` ("Languages supported in Amazon Comprehend"); every other `LanguageCode` of the model is `UnsupportedLanguageException`.
- All training documents train the model. AWS holds 10 % back for testing when no test set is given ("Test the training data"); the simulator does not evaluate, so `NumberOfTestDocuments` and `EvaluationMetrics` are absent and `TestS3Uri` is refused.
- Labels are compared exactly (case-sensitive), a simulator choice; the guide does not state case rules.
- Output: `<OutputDataConfig.S3Uri>/<account>-CLN-<JobId>/output/output.tar.gz`, a gzip tar archive holding one member, `predictions.jsonl`. The guide page "Outputs for asynchronous analysis jobs" documents the single `output.tar.gz` and the JSON line format; it does not state the path layout or the member name, so both are the simulator's choice. One line per document: `{"File": "<object base name>", "Line": "<zero-based line>", "Classes": [{"Name": ..., "Score": ...}, ...]}` (`Line` only for `ONE_DOC_PER_LINE`). `Classes` holds the three highest labels (or both labels of a two-label classifier), highest first, ties ordered by label; the guide's examples list three classes but do not state the count. A completed job's `OutputDataConfig.S3Uri` names the written object; a failed job keeps the requested prefix and writes nothing. A key that S3 does not accept, such as one over 1,024 bytes, fails the job.

### Refused input

Refused with `InvalidRequestException` (HTTP 400) before anything is read or stored, because nothing would honour it: `Mode` `MULTI_LABEL`, `DataFormat` `AUGMENTED_MANIFEST` and `AugmentedManifests`, `DocumentType` `SEMI_STRUCTURED_DOCUMENT` and `Documents`, `TestS3Uri`, `OutputDataConfig` (no confusion matrix is written), `VolumeKmsKeyId`, `ModelKmsKeyId`, `VpcConfig` and `ModelPolicy` on CreateDocumentClassifier; `FlywheelArn`, `VolumeKmsKeyId`, `VpcConfig`, `OutputDataConfig.KmsKeyId` and a missing `DocumentClassifierArn` on StartDocumentClassificationJob. S3 URIs must be `s3://bucket/key` with a valid bucket name; S3 keys, role ARNs and tags must not contain control characters. `LabelDelimiter` and `DocumentReaderConfig` are stored and echoed; they do not apply to multi-class plain text ("DocumentReaderConfig does not apply to plain text files").

## Transactions

Training and classification never hold the store. CreateDocumentClassifier checks the client token, the name and the Region limit and reads the training data in a read-only snapshot, computes the model outside any transaction, and stores it in a write transaction that checks the token, name and limit again. StartDocumentClassificationJob does the same with the model, the classifier and the input; its write transaction also requires the classifier to be the same row the model was read from (a classifier deleted or re-created meanwhile is `ResourceNotFoundException`), writes the output under a savepoint and stores the job. A create that loses a race for the same name has read the training data but stores nothing.

## Errors

| Case | Error (HTTP status) |
| --- | --- |
| Validation, refused member, reserved `aws:` tag key, bad token, reused client token | `InvalidRequestException` (400) |
| Unsupported language | `UnsupportedLanguageException` (400) |
| Classifier name and version already exist in the Region | `ResourceInUseException` (400) |
| More than 100 classifiers in a Region | `ResourceLimitExceededException` (400) |
| More than 50 tags | `TooManyTagsException` (400) |
| Missing classifier (also an ARN of another Region) | `ResourceNotFoundException` (400) |
| Classifier is `IN_ERROR` when a job starts | `ResourceUnavailableException` (400) |
| Missing or expired job | `JobNotFoundException` (400) |
| More than one filter member | `InvalidFilterException` (400) |
| IAM refusal | `AccessDeniedException` (403, as the "Common Error Types" page lists) |

The HTTP statuses are those of the API reference pages listed above. The error for a client token reused with other parameters is not documented; `InvalidRequestException` is the simulator's choice.

## Authorization and S3 access

Actions follow the service authorization reference (`https://servicereference.us-east-1.amazonaws.com/v1/comprehend/comprehend.json`), checked before any lookup or S3 access:

- CreateDocumentClassifier: `comprehend:CreateDocumentClassifier` on the classifier ARN, `iam:PassRole` on `DataAccessRoleArn`, and `comprehend:TagResource` on the classifier ARN only when `Tags` are sent.
- StartDocumentClassificationJob: `iam:PassRole` on `DataAccessRoleArn`, `comprehend:StartDocumentClassificationJob` on the new job ARN and on the classifier ARN, and `comprehend:TagResource` on the job ARN only when `Tags` are sent.
- Describe and Delete use the classifier ARN, DescribeDocumentClassificationJob the job ARN, the list operations `*`. A denied caller gets `AccessDeniedException` whether or not the resource exists.

Comprehend reaches S3 only with `DataAccessRoleArn`: it must be a role of the simulator account that trusts `comprehend.amazonaws.com`, and its identity policy must allow `s3:ListBucket` on the bucket, `s3:GetObject` on every object read and `s3:PutObject` on the output object; the bucket must be in the request's Region. This matches the Comprehend guide [Role-based permissions required for asynchronous operations](https://docs.aws.amazon.com/comprehend/latest/dg/security_iam_id-based-policy-examples.html#auth-role-permissions): a trust policy for `comprehend.amazonaws.com`, and `GetObject` and `ListBucket` on the input bucket and `PutObject` on the output bucket. The trust policy's `aws:SourceAccount` and `aws:SourceArn` conditions are not evaluated. Bucket policies, KMS and VPC endpoints are not evaluated. A refused or missing role, bucket or object makes the classifier `IN_ERROR` or the job `FAILED`; the caller's own S3 permissions are not used.

## Limits

| Limit | Value | Source |
| --- | --- | --- |
| Labels per multi-class classifier | 2 to 1,000 | Guidelines and quotas |
| Training documents per label | at least 50 | Guidelines and quotas |
| Label length | 5,000 characters | Guidelines and quotas |
| List page size | default 100, at most 500 | ListDocumentClassifiers / ListDocumentClassificationJobs API reference, pinned model |
| Training data | at most 100 objects and 1 MiB | simulator limit (AWS allows 5 GB) |
| Job input | at most 100 objects, 1 MiB and 10,000 documents | simulator limit (AWS allows 5 GB, 1,000,000 files or lines) |
| Classifiers per Region | 100 | simulator limit |
| Jobs per Region | 1,000, kept 90 days after `SubmitTime` and then removed by the next job start of the Region | simulator limit and retention |
| Client tokens | replayed for 24 hours | simulator choice |

The "10 active jobs" quotas of the endpoints and quotas page (CreateDocumentClassifier and StartDocumentClassificationJob) cannot be reached because nothing stays active, and the request-rate quotas are not enforced. The statuses `SUBMITTED`, `TRAINING`, `STOP_REQUESTED`, `STOPPED`, `DELETING`, `TRAINED_WITH_WARNING`, `IN_PROGRESS` never occur.

## Availability

The Developer Guide page "Amazon Comprehend feature availability change" states that topic modeling, event detection and prompt safety classification "are no longer available to new customers" and that this "does not impact the availability of other Amazon Comprehend features"; the page gives no dates. Custom classification is not affected. The affected features are not implemented here (HTTP 501).

## Not verified

- The output path layout under the output prefix and the archive member name.
- Whether the real service lists exactly three classes per document.
- The `File` value for inputs under nested prefixes (the simulator writes the object's base name).
- The error for a reused client token, case rules for labels and names, and the default `InputFormat`.
- How the real service treats an empty line in `ONE_DOC_PER_LINE` input (the simulator classifies it as an empty document).

## Console

Open **AWS service catalog** and select **Amazon Comprehend**. The panel **Document classifiers and classification jobs** lists every classifier (name and version, status, language, labels, trained documents, message) and every job (status, classifier, output object or failure message), following each list's `NextToken`; each list has its own refresh and error. Classifiers and jobs are created through the API. English and Japanese are supported.

## Checks

`go test -race ./internal/aws/catalog -run 'TestComprehend'` covers wire shapes and timestamps, training and job output, refusals without side effects, IAM allow, deny and explicit deny, limits, retention over two periods, pagination tokens, Region isolation, restart, client-token replay, 501 for unbound operations, rows written by the previous release, failures, concurrent writers, the savepoint rollback of a refused output write, the worst accepted training input, and storage faults at every driver operation of create, start and delete (nothing partial is left and a retry succeeds). `go test ./internal/aws -run TestLocalComprehendS3` covers the role, policy, Region and prefix rules of the S3 bridge. `test/e2e/catalog_fixtures/comprehend.json` runs in `test/e2e/aws_catalog_fixtures.py`. `test/e2e/comprehend_classification.py` drives training, a job, refusals and a restart through boto3 against the built binary; no CI step runs it, so it is run by hand. `formal/ComprehendClassification.tla` checks a finite model of authorization, model storage, Region scoping and job output; a bounded model is not a proof of the implementation.
