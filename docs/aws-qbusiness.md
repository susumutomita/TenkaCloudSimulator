# Amazon Q Business

The simulator serves part of Amazon Q Business (`qbusiness`, API version 2023-11-27, REST JSON). It covers anonymous applications, native indexes and retrievers, text documents from requests and from S3 data sources, passage retrieval, and ChatSync answers from a local model that the operator enables. No conversation is stored. Each team runs its own process, SQLite database and token authority. The operations and shapes come from the botocore model pinned by `tools/awsmodels/extract.py` (botocore 1.41.6).

AWS states that "Amazon Q Business is no longer open to new customers" and that it "will continue to provide bug fixes and security updates for existing customers" ([Amazon Q Business availability change](https://docs.aws.amazon.com/amazonq/latest/qbusiness-ug/qbusiness-availability-change.html)). That page gives no date and announces no end of support. The simulator keeps serving the service for existing workloads.

## Operations

| Area | Operations | Behaviour |
| --- | --- | --- |
| Applications | CreateApplication, GetApplication, ListApplications, UpdateApplication, DeleteApplication | Stored records. `identityType` must be `ANONYMOUS`. ACTIVE when created. At most 50 per Region, the per-account quota on the [quotas page](https://docs.aws.amazon.com/amazonq/latest/qbusiness-ug/quotas-regions.html). Deleting an application deletes its indexes, data sources, retrievers and documents. |
| Indexes | CreateIndex, GetIndex, ListIndices, UpdateIndex, DeleteIndex | Stored records, ACTIVE when created, at most 5 per application (a simulator limit). GetIndex reports `indexStatistics.textDocumentStatistics`, which is the document count and the UTF-8 bytes of the stored text. Deleting an index deletes its documents, its data sources and their sync jobs. |
| Retrievers | CreateRetriever, GetRetriever, ListRetrievers, UpdateRetriever, DeleteRetriever | Stored records, ACTIVE, at most 5 per application (a simulator limit). The type must match the configuration. Only `NATIVE_INDEX` retrievers can be searched. |
| Data sources | [CreateDataSource](https://docs.aws.amazon.com/amazonq/latest/api-reference/API_CreateDataSource.html), GetDataSource, ListDataSources, UpdateDataSource, DeleteDataSource, [StartDataSourceSyncJob](https://docs.aws.amazon.com/amazonq/latest/api-reference/API_StartDataSourceSyncJob.html), ListDataSourceSyncJobs | Amazon S3 only. See [S3 data sources](#s3-data-sources). |
| Documents | [BatchPutDocument](https://docs.aws.amazon.com/amazonq/latest/api-reference/API_BatchPutDocument.html), [BatchDeleteDocument](https://docs.aws.amazon.com/amazonq/latest/api-reference/API_BatchDeleteDocument.html), [ListDocuments](https://docs.aws.amazon.com/amazonq/latest/api-reference/API_ListDocuments.html) | Native. See [Ingestion](#ingestion). |
| Retrieval | [SearchRelevantContent](https://docs.aws.amazon.com/amazonq/latest/api-reference/API_SearchRelevantContent.html) | Native. See [Retrieval](#retrieval). |
| Answers | [ChatSync](https://docs.aws.amazon.com/amazonq/latest/api-reference/API_ChatSync.html) | Off by default. See [Answers with ChatSync](#answers-with-chatsync). |
| Tags | TagResource, UntagResource, ListTagsForResource | Applications, indexes, data sources and retrievers, by ARN. |

Every other operation in the pinned model returns `UnknownOperationException` with HTTP 501. This includes Chat, ListConversations, ListMessages, DeleteConversation, DeleteAttachment, ListAttachments, GetMedia and PutFeedback. It also includes StopDataSourceSyncJob, GetDocumentContent, CheckDocumentAccess, plugins, web experiences, subscriptions, users and groups, data accessors, chat response configurations, chat controls and the access policy operations.

## Ingestion

BatchPutDocument takes 1 to 10 documents, which is the model's list bound. The catalog limits a request body to 256 KiB. Each document is indexed synchronously, while the request runs. Either the whole batch is stored, or the request fails with `ValidationException` and nothing is stored. `failedDocuments` is therefore always empty.

- Content is `content.blob`, or `content.s3` with a bucket and key of the local S3 store in the same Region. `roleArn` then names the role that reads the object: it must trust `qbusiness.amazonaws.com` and allow `s3:GetObject`, and the caller needs `iam:PassRole` on it. One request reads at most 8 MiB from S3, a simulator limit.
- The `contentType` must be `PLAIN_TEXT`, `MD`, `CSV` or `JSON`. The content must be UTF-8 text with no control characters other than tab, line feed and carriage return. A leading byte-order mark is dropped. The text is indexed as given, so Markdown, CSV and JSON syntax is not interpreted. Every other content type needs a document parser that the simulator does not have, so it is refused. [Supported document formats](https://docs.aws.amazon.com/amazonq/latest/qbusiness-ug/doc-types.html)
- The following are refused with `ValidationException`:
  - `content.s3` without `roleArn`, or with an object that the role cannot read, and an empty `roleArn`.
  - `dataSourceSyncId`.
  - `accessConfiguration`. The anonymous-application page says to ingest only data "without access control lists (ACLs)".
  - `documentEnrichmentConfiguration` and `mediaExtractionConfiguration`.
  - A missing `content` or `contentType`.
  - A document id repeated in one batch, or an attribute name repeated in one document.
  - Control characters in a title or in a string attribute value.
  - A `dateValue` outside the years 0001 to 9999 in UTC.
- Attributes follow the official `DocumentAttribute` shape. `dateValue` is kept to the millisecond. `_source_uri`, a reserved attribute described as "the URI where the document is available" ([document attributes](https://docs.aws.amazon.com/amazonq/latest/qbusiness-ug/doc-attributes.html)), must be a `stringValue` that matches the model's `Url` pattern `(https?|ftp|file)://...`. Retrieval returns it as `documentUri`. The other reserved attributes listed on that page must use the value type their description implies, or the batch is refused with `ValidationException`: `_created_at` and `_last_updated_at` ("date and time in ISO 8601 format") take `dateValue`, `_authors` ("a list of one or more authors") `stringListValue`, `_view_count` ("the number of times") `longValue`, and `_category`, `_data_source_id`, `_data_source_type`, `_document_body`, `_document_id`, `_document_title`, `_file_type`, `_language_code` (stated as String) and `_version` take `stringValue`. Apart from `_language_code` the page does not state the types; this mapping is the simulator's reading of the descriptions. The index's `documentAttributeConfigurations` are stored but never consulted.
- Putting an existing document id replaces that document. ListDocuments then reports it `UPDATED` with its original `createdAt`.
- An index holds at most 1,000 documents and 32 MiB of text. These are simulator limits, because the quotas page states neither. A batch that would exceed the limit is refused with `ServiceQuotaExceededException` (HTTP 402, with `resourceId` and `resourceType`) and writes nothing.

BatchDeleteDocument removes documents synchronously, although AWS describes it as asynchronous. It refuses `dataSourceSyncId`. As a simulator choice, it reports each document id that is not in the index in `failedDocuments` with `errorCode` `ResourceNotFound`. ListDocuments lists documents in the order they were first added, with status `INDEXED` or `UPDATED`. `dataSourceIds` selects the documents that those data sources ingested; documents added with BatchPutDocument belong to none.

### S3 data sources

A data source connects an index to one bucket of the local S3 store. Its `configuration` is the [Amazon S3 template](https://docs.aws.amazon.com/amazonq/latest/qbusiness-ug/s3-api.html). StartDataSourceSyncJob runs the whole job while the request runs, in one transaction, so every listed job has ended.

- The job reads the bucket with the data source's `roleArn`, not with the caller's permissions. As [the IAM page](https://docs.aws.amazon.com/amazonq/latest/qbusiness-ug/iam-roles-ds.html) says, the role must trust `qbusiness.amazonaws.com` and allow `s3:ListBucket`, `s3:GetObject`, `qbusiness:BatchPutDocument` and `qbusiness:BatchDeleteDocument`. The simulator needs `s3:GetObject` on every selected object and the two `qbusiness` actions on both the application and the index. A trust statement with a `Condition` does not count as trust.
- `FULL_CRAWL` writes only new, changed and vanished documents. `FORCED_FULL_CRAWL` rewrites every document.
- `inclusionPrefixes` and `exclusionPrefixes` are compared with the start of the S3 key. An object above `maxFileSizeInMegaBytes` (1 to 50, 50 when omitted) is not selected.
- A `.txt`, `.md`, `.csv` or `.json` object is indexed as that text type. Its [metadata file](https://docs.aws.amazon.com/amazonq/latest/qbusiness-ug/s3-metadata.html) `<key>.metadata.json`, below `metadataFilesPrefix` when that is set, can give `DocumentId`, `Title`, `ContentType` and `Attributes`. Without a `DocumentId` the document id is `s3://<bucket>/<key>`, a simulator choice. The document fails when its metadata file has an `AccessControlList`, an empty value or a member that the page does not list; names are case-sensitive.
- `fieldMappings` can map `s3_document_id`, [the connector's only field](https://docs.aws.amazon.com/amazonq/latest/qbusiness-ug/s3-field-mappings.html), to custom attributes. `version` can be `1.0.0` or `2.0.0`, because the template page states both.
- The job is `SUCCEEDED`, or `INCOMPLETE` when some documents could not be indexed. `metrics` counts them, and `error` holds the first five reasons, a simulator choice: AWS writes document errors to CloudWatch Logs. An object that fails keeps the document that it gave before, with one exception: when its metadata file gains an `AccessControlList`, even an empty one, or is not valid JSON and so may hold one, the earlier document leaves the index, also when deletion protection applies. `maxFileSizeInMegaBytes` does not skip a metadata file. The simulator cannot enforce the list, so no answer may use that document. An object that moved to another key with the same `DocumentId` replaces its document, which keeps its `createdAt` and counts as modified.
- A job that cannot read the bucket, reads more than 8 MiB or 2,000 objects, or would exceed the index limits is `FAILED` with the reason in `error` and changes no document. The request itself still succeeds. The newest 100 jobs of a data source are kept. These are simulator limits.
- With `enableDeletionProtection`, the delete phase is skipped when `100 * deleted / (scanned + deleted)` is above `deletionProtectionThreshold` (15 when omitted), the formula of [the connector concepts page](https://docs.aws.amazon.com/amazonq/latest/qbusiness-ug/connector-concepts.html).
- Deleting a data source deletes its documents and jobs. AWS does not say what happens to them. AWS allows 50 data sources per application; the simulator counts 50 per index.
- Refused with `ValidationException`: every other connector, a member that the template does not list (names are case-sensitive), `inclusionPatterns` and `exclusionPatterns` (the template page calls them regular expressions and the connector overview glob patterns), `aclConfigurationFilePath`, `syncSchedule`, `vpcConfiguration`, `documentEnrichmentConfiguration` and `mediaExtractionConfiguration`. StopDataSourceSyncJob answers 501, because no job outlives its request.

## Retrieval

SearchRelevantContent takes the `retrieverId` of a `NATIVE_INDEX` retriever of the application. It searches the index that the retriever's `nativeIndexConfiguration.indexId` names. A `KENDRA_INDEX` retriever is refused with `ValidationException`, because no Amazon Kendra index is reachable. A retriever whose index was deleted answers `ResourceNotFoundException` for that index.

The ranking is the simulator's own and does not reproduce Amazon Q Business relevance:

1. Each document is split into passages at blank lines. A longer paragraph is split at whitespace into passages of at most 1,000 characters.
2. Words are lowercased runs of letters and digits. Japanese and Chinese have no spaces between words, so a run of their characters counts as its overlapping character pairs. A word of one such character is therefore not found inside a longer run. There is no stemming and no stop word list.
3. The passages of the documents that match `attributeFilter` are ranked with BM25 (k1 1.2, b 0.75) over those passages. A passage that contains no query word is not returned. Ties keep document creation order, then passage order.
4. Each result carries the passage as `content`, plus `documentId`, `documentTitle`, `documentAttributes`, `documentUri` (from `_source_uri`) and `scoreAttributes.scoreConfidence` `NOT_AVAILABLE`.

In `attributeFilter`, each node must set exactly one operator. `andAllFilters`, `orAllFilters` and `notFilter` combine nodes. `equalsTo` compares any value type, and dates are compared as instants. `containsAll` and `containsAny` need `stringListValue`. `greaterThan`, `greaterThanOrEquals`, `lessThan` and `lessThanOrEquals` need `longValue` or `dateValue`. These are the value types the model documentation lists for each operator. A document attribute of another type, or a missing attribute, does not match.

## Answers with ChatSync

ChatSync answers one question from the stored documents with a model that runs on your own machine. It is off by default and then returns `UnknownOperationException` with HTTP 501. To enable it, start the simulator with the [local Bedrock Runtime backend](bedrock-runtime.md) and choose the model for Amazon Q Business:

```sh
tenkacloud-simulator --bedrock-runtime-backend ollama --bedrock-model local.amazon-q-business=llama3.2:1b
```

The ChatSync API names no model, so the simulator reads it from this one mapping. The same loopback check, time limit, size limits, concurrency limit and cancellation apply as for InvokeModel. There is no cloud or synthetic answer.

- `RETRIEVAL_MODE` also applies when `chatMode` is omitted. That is a simulator choice: AWS says that Amazon Q then answers only from attached files, which anonymous applications do not support. The question is ranked against the passages of the application's retriever as in [Retrieval](#retrieval), with `attributeFilter`. At most the best five passages go to the model with the question, and only as many as fit in 3,072 bytes of UTF-8 together with it. When the best one does not fit, the part around the words of the question is sent, without a number or a word that the cut goes through. A title is sent as one line of at most 256 bytes. `sourceAttributions` holds exactly the text and the title that were sent, with `citationNumber`, `snippet`, `documentId`, `indexId`, and the title, URL and `datasourceId` when the document has them.
- When no passage matches, the answer is `No Answer Found`, [as AWS documents](https://docs.aws.amazon.com/amazonq/latest/api-reference/API_ChatSync.html) for an application without the model's own knowledge, and no model runs. An application without a retriever answers the same.
- `CREATOR_MODE` sends only the question to the model and attributes nothing.
- An attribution says that the simulator sent the passage to the model. It does not say that the answer is right or uses it. The response therefore omits `textMessageSegments`, which would name the sentence that a source supports, and `updatedAt`.
- Ollama drops the start of a prompt that is longer than its context, and does not report it. The size limits here keep a prompt within 4,096 tokens, [the default that Ollama documents](https://docs.ollama.com/context-length), and an answer that would fill that context is refused. The simulator cannot see a shorter context: one that you set with `OLLAMA_CONTEXT_LENGTH` or `num_ctx`, one that the model itself has, or the 2,048 tokens of old Ollama releases. The model may then not have read every attributed passage.

**Nothing is kept.** The question, the prompt and the answer are not stored and not logged, and error messages do not quote them. AWS also says that "Chat history is not available for anonymous application environments" ([anonymous application environments](https://docs.aws.amazon.com/amazonq/latest/qbusiness-ug/create-anonymous-application.html)). The returned `conversationId`, `userMessageId` and `systemMessageId` are new each time and name nothing. `clientToken`, which SDKs always send, never replays an answer.

| Request | Result |
| --- | --- |
| `conversationId` or `parentMessageId` | `ValidationException`: no conversation can be continued |
| `userId`, `userGroups`, `attachments`, `PLUGIN_MODE`, `chatModeConfiguration`, `actionExecution`, `authChallengeResponse` | `ValidationException`: anonymous applications have none of these |
| `attributeFilter` with `CREATOR_MODE`; an empty `userMessage` or one above 2,048 bytes of UTF-8, about 680 Japanese characters (a simulator limit) | `ValidationException` |
| An application with several retrievers | `ConflictException`: ChatSync cannot name one |
| A model that is unreachable, too slow, or gives no complete answer within the official 2,048 characters and 4,096 tokens of context | `ExternalResourceException`, HTTP 424 |
| All model slots in use | `ThrottlingException`, HTTP 429 |

The streaming Chat operation, ListConversations, ListMessages, DeleteConversation, ListAttachments, DeleteAttachment, GetMedia and PutFeedback stay at 501. All but Chat act on a stored conversation, and none exists.

## Pages, errors and IAM

- When `maxResults` is omitted, ListDocuments returns 100 documents and SearchRelevantContent returns 10 passages. Both are simulator defaults, because the pinned model documents none. The model bounds `maxResults` to 1 to 100.
- A ListDocuments `nextToken` belongs to its index. A SearchRelevantContent token belongs to the same retriever, query and filter, and to an unchanged document set. Any other token, or a search token used after the index changed, is refused with `ValidationException`.
- The modeled error members are returned. `ResourceNotFoundException` from the document and search operations carries `resourceId` and `resourceType`, and every `ValidationException` carries `reason` `FIELD_VALIDATION_FAILED`. Error statuses follow the API reference: 400, 402, 403, 404, 409, 424 and 429.
- IAM uses the actions of the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/qbusiness/qbusiness.json). The reference lists both the application and the index resource types for BatchPutDocument, BatchDeleteDocument, ListDocuments and GetIndex, so each is authorized on the application ARN `arn:aws:qbusiness:<region>:<account>:application/<app>` and then on the index ARN `.../application/<app>/index/<index>`; a Deny on either refuses the request. UpdateIndex, DeleteIndex, GetRetriever, UpdateRetriever and DeleteRetriever are likewise authorized on the application ARN before their own. SearchRelevantContent and ChatSync are authorized on the application ARN. The data source operations are authorized on the application ARN, the index ARN and, where the request names one, the data source ARN `.../index/<index>/data-source/<source>`. `iam:PassRole` is needed on the `roleArn` of BatchPutDocument, CreateDataSource and UpdateDataSource. Authorization precedes every lookup, so a denied caller cannot tell whether an index exists.
- AWS logs ChatSync, the document operations and the sync job operations as CloudTrail data events, which are [off by default](https://docs.aws.amazon.com/amazonq/latest/qbusiness-ug/logging-using-cloudtrail.html). The simulator records them in its event history as management events. The question and the answer are not in the event.
- Known difference: the reference lists `qbusiness:TagResource` (and `iam:PassRole` for applications and retrievers) as dependent actions of CreateApplication, CreateIndex and CreateRetriever. The generic create operations do not evaluate them.
- The anonymous-application page names Chat, ChatSync and PutFeedback as "the only chat APIs that support anonymous access application environments". It does not mention BatchPutDocument, ListDocuments or SearchRelevantContent. The simulator serves these for anonymous applications without having verified that AWS does.

## Upgrades

The earlier catalog release stored applications and indexes in status `CREATING`. Such rows are reported `ACTIVE` and accept documents, because nothing was ever being provisioned for them. Other stored statuses are reported as stored. The document table gains two columns that name the data source and the S3 key; earlier documents belong to no data source. An index that already holds more than 32 MiB of text stays readable and accepts deletions, but no further documents.

## Console and tests

Open **AWS service catalog** and select **Amazon Q Business**. The **Amazon Q Business documents** panel does the following:

- Lists every application, index and retriever, following `nextToken`.
- Pages ListDocuments.
- Puts and deletes documents, with an optional source URI.
- Pages SearchRelevantContent results with their sources.

The Go tests are in `internal/aws/catalog/qbusiness_test.go`, `qbusiness_chat_test.go` and `qbusiness_sources_test.go`. The console unit test is `tools/console/test/qbusiness-documents.test.mjs`. The SDK fixture in `test/e2e/catalog_fixtures/qbusiness.json` runs with the catalog fixtures. `test/e2e/qbusiness_retrieval.py` drives two teams with boto3, including denial, restart and cleanup. `test/e2e/qbusiness_chat.py` does the same for ChatSync and S3 data sources. It stands a fake Ollama server in for the model, so it proves what the model receives and what is returned, not the quality of any answer. ChatSync has not been tried with a real model. The formal model `formal/QBusinessDocumentIndex.tla` checks whole-batch ingestion, the limit, the cascade, Region isolation and source-backed search in a small finite configuration. This is not a proof of the implementation.
