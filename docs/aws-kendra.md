# Amazon Kendra

The simulator serves Amazon Kendra indexes, data sources, inline text documents and lexical search over those documents. Each team runs its own process, SQLite database and token authority. The wire protocol is the pinned botocore 1.41.6 `kendra` model (JSON 1.1, target prefix `AWSKendraFrontendService`, signing name `kendra`). Every other operation of that model answers HTTP 501 `UnknownOperationException`.

## Sources read

- The pinned botocore 1.41.6 `kendra` model: operations, members, lengths, patterns, enumerations, errors and documentation strings.
- The AWS service authorization reference for Kendra (`https://servicereference.us-east-1.amazonaws.com/v1/kendra/kendra.json`), read on 2026-12-11.
- These pages of the Kendra documentation, as they read on 2026-12-11:
  - "Quotas for Amazon Kendra".
  - The API reference pages of BatchPutDocument, Query, Retrieve, CreateIndex, DescribeIndex and BatchGetDocumentStatus.
  - "Amazon Kendra availability change".
- The API reference page "Common Errors" did not load when it was fetched, so it was not checked. The HTTP status of each error below comes from the Errors section of each operation's page.

## Availability

The "Amazon Kendra availability change" page says AWS put Kendra into maintenance mode on 2026-06-30 and closed it to new customers on 2026-07-30. Existing customers remain fully supported. The simulator serves the API as documented for existing customers and makes no claim about availability in any account or Region.

## Operations

| Area | Operations | What the simulator does |
| --- | --- | --- |
| Indexes | CreateIndex, DescribeIndex, ListIndices, UpdateIndex, DeleteIndex | Stores the configuration. See "Indexes" below. |
| Data sources | CreateDataSource, DescribeDataSource, ListDataSources, UpdateDataSource, DeleteDataSource | Stores ACTIVE connector configuration. Nothing is crawled and no schedule runs. |
| Documents | BatchPutDocument, BatchDeleteDocument, BatchGetDocumentStatus | Stores, replaces and removes inline PLAIN_TEXT documents of an index synchronously. |
| Search | Query, Retrieve | Ranks the index's documents by a lexical score. Query returns documents with excerpts; Retrieve returns passages. |
| Tags | TagResource, UntagResource, ListTagsForResource | Tags on indexes and data sources. |

FAQs, data source sync jobs, thesauri, query suggestions, featured results, access control configurations, principal mappings, experiences, feedback and every other operation of the model answer HTTP 501 `UnknownOperationException`.

## Indexes

AWS creates an index asynchronously: CREATING first, then ACTIVE. The simulator has no CREATING phase, so an index is ACTIVE as soon as CreateIndex returns.

No capacity is provisioned or billed. The role, KMS key, token configurations and IAM Identity Center settings are stored but never used.

`IndexStatistics.TextDocumentStatistics` in DescribeIndex counts the documents the index holds and the UTF-8 bytes of their text. The FAQ statistics stay 0.

Index metadata field configurations are not reported. `DocumentMetadataConfigurationUpdates` and `CapacityUnits` updates are refused.

Deleting an index also deletes its data sources and its documents. An index row stored by an earlier release of the simulator loads unchanged and starts with no documents.

## Documents

**What a document needs.** BatchPutDocument takes 1 to 10 documents (the model's bound). Each document needs:
- `ContentType` `PLAIN_TEXT`. The simulator extracts no text from PDF, HTML, Word or the other formats, so they are refused with `ValidationException`.
- A `Blob` of UTF-8 text with at least one letter or digit.

The Blob may contain no control character other than tab, line feed and carriage return. `Title` and `Id` follow the same rule.

**Replacement and atomicity.** A document whose `Id` is already stored replaces the stored one. An `Id` repeated within one batch is refused. A refused batch stores nothing, so `FailedDocuments` is always empty.

**Refused members.** The simulator reads no Amazon S3 objects and keeps no attributes or access control lists, so these members are refused with `ValidationException`:
- `S3Path`
- `Attributes`
- `AccessControlList`
- `HierarchicalAccessControlList`
- `AccessControlConfigurationId`
- the request's `RoleArn`, which AWS uses to read S3 objects
- `CustomDocumentEnrichmentConfiguration`

**Size limits.** The quotas page states 5 MB per document added with BatchPutDocument. The BatchPutDocument page states 50 MB per file and 5 MB of extracted text. The simulator's 256 KiB catalog request limit applies before either.

An index holds at most 10000 documents and 16 MiB of text. This is the simulator's own limit, not an AWS quota: AWS states only the text extracted per index (3 GB for Developer, 30 GB for Enterprise). A batch over the limit is refused with `ServiceQuotaExceededException` and stores nothing. The limit is counted inside the write transaction, so concurrent batches cannot exceed it together.

**Deletion and status.** BatchDeleteDocument removes the listed documents at once. An ID that is not stored is not reported, and `DataSourceSyncJobMetricTarget` is refused.

BatchGetDocumentStatus reports `INDEXED` for a stored document and `NOT_FOUND` otherwise; the reference says `NOT_FOUND` is the status of a deleted document. The simulator never reports `PROCESSING`, `UPDATED`, `FAILED` or `UPDATE_FAILED`, and refuses `Attributes`.

## Query and Retrieve

Both operations need `QueryText`. The simulator searches by text only, so a missing or blank text is refused with `ValidationException`. The text may hold at most 1000 characters, the "Maximum number of characters per query text" quota.

The API reference says "Amazon Kendra truncates queries at 30 token words". The simulator uses the first 30 words of the query. A word is a lower-cased run of letters and digits, and no stop words are removed.

**Ranking.** Kendra's semantic ranking is not reproduced. The simulator ranks documents by a lexical BM25 score (k1 1.2, b 0.75):
- Only a document that contains a query word matches.
- Ties keep ingestion order.
- `ScoreConfidence` is `NOT_AVAILABLE`.
- No `FeedbackToken` or `DocumentURI` is returned.

**Query results.** Query returns `DOCUMENT` items of `Format` `TEXT`. Each item carries:
- the document title (omitted when the document has none);
- an excerpt of up to 100 words, starting ten words before the first match.

The title and the excerpt are each at most 2048 characters (the model's `String` bound). Each matched word is a `STANDARD` highlight. Highlight offsets count Unicode code points; whether AWS counts the same unit was not verified.

Query returns no `ANSWER` items, because the simulator extracts no suggested answers. `QueryResultTypeFilter` `ANSWER` is refused. `QUESTION_ANSWER` returns no results, because no FAQ can be created.

**Retrieve results.** Retrieve splits each document into passages of up to 200 consecutive words and ranks the passages. The reference describes passages of "up to 200 token words".

**Paging.** As the API reference states:
- `PageNumber` defaults to 1.
- `PageSize` defaults to 10. A larger value than 100 returns 100.
- Pages run over the 100 best results.

`TotalNumberOfResults` (Query only) counts those results. A `PageNumber` or `PageSize` below 1 is refused.

**Refused members.** These members are refused with `ValidationException`, because stored documents carry no attributes or access control and the simulator keeps no relevance tuning, spell checking or analytics:
- Query and Retrieve: `AttributeFilter`, `RequestedDocumentAttributes`, `DocumentRelevanceOverrideConfigurations`, `UserContext`.
- Query only: `Facets`, `SortingConfiguration`, `SortingConfigurations`, `VisitorId`, `SpellCorrectionConfiguration`, `CollapseConfiguration`.

## Authorization and errors

The IAM actions are the ones the service authorization reference lists for each operation:
- Every operation checks its own action. The document, query and index operations check it on the index ARN `arn:aws:kendra:<region>:<account>:index/<id>`, before the index is read.
- CreateIndex, UpdateIndex, CreateDataSource and UpdateDataSource also check `iam:PassRole` on the `RoleArn` they carry. The `iam:PassedToService` condition key is not evaluated.
- CreateIndex and CreateDataSource with tags also check `kendra:TagResource` on the new resource.

A denied caller gets `AccessDeniedException`, whether or not the index exists, and nothing changes.

Every error of the bound operations is HTTP 400, as their API reference pages list, including `AccessDeniedException`, `ResourceNotFoundException`, `ConflictException`, `ServiceQuotaExceededException` and `ValidationException`. The one exception is `InternalServerException`, which is HTTP 500. A missing index answers `ResourceNotFoundException`. A stored index that is not ACTIVE answers `ConflictException`.

## Verification

- Native Go tests are in `internal/aws/catalog/kendra_test.go` and `kendra_boundaries_test.go`.
- The boto3 catalog fixture is `test/e2e/catalog_fixtures/kendra.json`, run by `test/e2e/aws_catalog_fixtures.py`.
- The console helper test is `tools/console/test/kendra-documents.test.mjs`.
- The finite model is `formal/KendraIndexDocuments.tla`.
- `test/e2e/kendra_documents.py` is run by hand; no CI step runs it. It exercises the SDK workflow, a restart, Region isolation and the console panel.
