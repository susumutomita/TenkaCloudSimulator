package catalog

import (
	"net/netip"
	"regexp"
	"slices"
	"strings"
)

// Business applications: AWS B2B Data Interchange, Amazon Q Business, Amazon
// Connect, Amazon Chime SDK, Amazon WorkMail and AWS re:Post Private. Every
// bound resource is a stored configuration record; nothing that exchanges,
// answers, calls, sends or hosts is bound.

// b2bi serves B2B Data Interchange profiles, capabilities, transformers and
// partnerships as stored records. No EDI document is parsed or transformed.
var b2bi = &Service{
	Model: "b2bi", Title: "AWS B2B Data Interchange", IAMPrefix: "b2bi", Issues: []int{78},
	Resources: []*Resource{
		{Kind: "profile", Shape: "GetProfileResponse", Summary: "ProfileSummary", ID: "alnum:25:p-",
			ARN: "arn:{partition}:b2bi:{region}:{account}:profiles/{id}", ARNMember: "profileArn", IDMember: "profileId", Limit: 5,
			Generate: map[string]any{"createdAt": "$now"}},
		{Kind: "capability", Shape: "GetCapabilityResponse", Summary: "CapabilitySummary", ID: "alnum:25:ca-",
			ARN: "arn:{partition}:b2bi:{region}:{account}:capabilities/{id}", ARNMember: "capabilityArn", IDMember: "capabilityId", Limit: 100,
			Generate: map[string]any{"createdAt": "$now"}},
		{Kind: "transformer", Shape: "GetTransformerResponse", Summary: "TransformerSummary", ID: "alnum:25:tr-",
			ARN: "arn:{partition}:b2bi:{region}:{account}:transformers/{id}", ARNMember: "transformerArn", IDMember: "transformerId", Limit: 100,
			Generate: map[string]any{"createdAt": "$now", "status": "inactive"}},
		{Kind: "partnership", Shape: "GetPartnershipResponse", Summary: "PartnershipSummary", ID: "alnum:25:ps-",
			ARN: "arn:{partition}:b2bi:{region}:{account}:partnerships/{id}", ARNMember: "partnershipArn", IDMember: "partnershipId", Limit: 100,
			Generate: map[string]any{"createdAt": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateProfile", Kind: Create, Resource: "profile"},
		{Name: "GetProfile", Kind: Read, Resource: "profile", Lookup: "profileId"},
		{Name: "ListProfiles", Kind: List, Resource: "profile"},
		{Name: "UpdateProfile", Kind: Update, Resource: "profile", Lookup: "profileId", Touch: []string{"modifiedAt"},
			Fields: []string{"name", "email", "phone", "businessName"}},
		{Name: "DeleteProfile", Kind: Delete, Resource: "profile", Lookup: "profileId"},
		{Name: "CreateCapability", Kind: Create, Resource: "capability"},
		{Name: "GetCapability", Kind: Read, Resource: "capability", Lookup: "capabilityId"},
		{Name: "ListCapabilities", Kind: List, Resource: "capability"},
		{Name: "UpdateCapability", Kind: Update, Resource: "capability", Lookup: "capabilityId", Touch: []string{"modifiedAt"},
			Fields: []string{"name", "configuration", "instructionsDocuments"}},
		{Name: "DeleteCapability", Kind: Delete, Resource: "capability", Lookup: "capabilityId"},
		{Name: "CreateTransformer", Kind: Create, Resource: "transformer"},
		{Name: "GetTransformer", Kind: Read, Resource: "transformer", Lookup: "transformerId"},
		{Name: "ListTransformers", Kind: List, Resource: "transformer"},
		{Name: "UpdateTransformer", Kind: Update, Resource: "transformer", Lookup: "transformerId", Touch: []string{"modifiedAt"},
			Fields: []string{"name", "status", "fileFormat", "mappingTemplate", "ediType", "sampleDocument", "inputConversion", "mapping",
				"outputConversion", "sampleDocuments"}},
		{Name: "DeleteTransformer", Kind: Delete, Resource: "transformer", Lookup: "transformerId"},
		{Name: "CreatePartnership", Kind: Create, Resource: "partnership", Check: b2biPartnershipCapabilities},
		{Name: "GetPartnership", Kind: Read, Resource: "partnership", Lookup: "partnershipId"},
		{Name: "ListPartnerships", Kind: List, Resource: "partnership", Filters: map[string]string{"profileId": "profileId"}},
		{Name: "UpdatePartnership", Kind: Update, Resource: "partnership", Lookup: "partnershipId", Check: b2biPartnershipCapabilities, Touch: []string{"modifiedAt"},
			Fields: []string{"name", "capabilities", "capabilityOptions"}},
		{Name: "DeletePartnership", Kind: Delete, Resource: "partnership", Lookup: "partnershipId"},
		{Name: "StartTransformerJob", Kind: Native, Handle: b2biJobs},
		{Name: "GetTransformerJob", Kind: Native, Handle: b2biJobs},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceARN"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceARN"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceARN"},
	},
	Bounds: []string{
		"Profiles, capabilities, transformers and partnerships are stored records. StartTransformerJob and GetTransformerJob transform exactly one documented file: an ASC X12 850 purchase order of version 004010 (one interchange, one functional group, one transaction set, at most one N1*ST ship-to loop (a second one makes the job fail), a newline or any other single-character segment terminator declared by ISA, at most 200 PO1 lines and 64 KiB) from a same-Region S3 object into JSON in a same-Region bucket, using the simulator's built-in mapping of BEG, the N1 ST name loop, PO1 and PID to the purchaseOrder document of the AWS inbound tutorial. The stored mapping template (JSONata or XSLT) is not evaluated and no other transaction set, version, format, EDI direction or X12 acknowledgement is produced. TestMapping, TestParsing, TestConversion, GenerateMapping and CreateStarterMappingTemplate return UnknownOperationException with HTTP 501, and no EDI file is received, delivered or routed through partnerships or capabilities.",
		"A transformer job runs to completion inside StartTransformerJob, so GetTransformerJob reports succeeded or failed and never running. A malformed or inconsistent X12 file creates a failed job with a message and writes no output. A job is refused with ValidationException, creating nothing, when the transformer is not X12 850 4010 with fileFormat JSON, the input object does not exist in the Region, the output bucket is missing or in another Region (checked for every file, valid or not), the output key is not empty or a prefix ending in /, or, for a valid file, the S3 store is full when the output is written. The output file is named <input file name>.<UTC time with milliseconds>.json under the output prefix. clientToken is reserved by AWS, accepted and ignored, so a repeated call starts another job. Jobs are listed by no operation, are readable only by the transformerId that started them, and are not found after 30 days (evaluated against the engine clock on read; expired rows are deleted by the next StartTransformerJob in the Region). At most 500 jobs are retained per Region, a simulator limit.",
		"IAM: StartTransformerJob and GetTransformerJob are authorized as b2bi actions on the transformer ARN as this simulator stores it (transformers/<id>; the official reference spells it transformer/<id>). AWS itself reads the input and writes the output as b2bi.amazonaws.com, so the buckets must carry bucket policies that allow that service principal (user guide b2bi-prereq.html). This simulator differs in two ways: it never requires or evaluates such a bucket policy, and it instead requires the caller's own s3:GetObject on the input object and s3:PutObject on the output object, which the official reference does not list for these operations. The output is a new version of the output key in the native S3 store, written in the same transaction as the job.",
		"Profiles are limited to five per Region as documented; the other limits of 100 per Region are simulator limits. A profile never creates a log group, so logGroupName is not returned and logging only records ENABLED or DISABLED. Updating a profile cannot change logging, as the official UpdateProfile has no such member.",
		"Transformers are created with status inactive and UpdateTransformer may set active or inactive; neither changes whether a transformer job runs: StartTransformerJob does not look at status. Mapping templates, sample documents and the S3 locations and instruction documents of capabilities are stored as given: no bucket or key is read or checked.",
		"A partnership stores the profileId and capability IDs it was given without checking that the profile or capabilities exist, and deleting a profile, capability or transformer does not check for partnerships or capabilities that mention it. The official name patterns, lengths and enumerations are validated. clientToken is accepted and replays the original resource for identical input.",
		"Tags apply to the four resource kinds by ARN (arn:aws:b2bi:region:account:profiles/id, capabilities/id, transformers/id, partnerships/id).",
	},
}

// AWS requires a partnership to have at least one trading capability. The
// model requires the member on create but does not limit the size of the list.
// On update an omitted member preserves the existing associations.
func b2biPartnershipCapabilities(input map[string]any) error {
	if supplied, ok := input["capabilities"]; ok {
		if capabilities, ok := supplied.([]any); !ok || len(capabilities) == 0 {
			return Failure("ValidationException", "Specify at least one trading capability for the partnership.")
		}
	}
	return nil
}

// qBusiness serves Amazon Q Business applications, indexes and retrievers,
// text documents indexed from requests and S3 data sources, passage retrieval
// through native retrievers, and ChatSync answers from the operator's local
// model. No conversation is stored and no web experience exists.
var qBusiness = &Service{
	Model: "qbusiness", Title: "Amazon Q Business", IAMPrefix: "qbusiness", Issues: []int{84},
	Resources: []*Resource{
		{Kind: "application", Shape: "GetApplicationResponse", Summary: "Application", ID: "uuid", Limit: 50,
			ARN: "arn:{partition}:qbusiness:{region}:{account}:application/{id}", ARNMember: "applicationArn", IDMember: "applicationId", Cascade: true, ProjectResponse: qbStatus,
			Generate: map[string]any{"createdAt": "$now", "updatedAt": "$now", "status": "ACTIVE"}},
		{Kind: "index", Shape: "GetIndexResponse", Summary: "Index", ID: "uuid", Limit: 5, Parent: "application", ParentMember: "applicationId",
			ARN: "arn:{partition}:qbusiness:{region}:{account}:application/{parent}/index/{id}", ARNMember: "indexArn", IDMember: "indexId", Cascade: true, ProjectResponse: qbStatus,
			Generate: map[string]any{"createdAt": "$now", "updatedAt": "$now", "status": "ACTIVE", "type": "ENTERPRISE"}},
		{Kind: "dataSource", Shape: "GetDataSourceResponse", Summary: "DataSource", ID: "uuid", Limit: 50, Parent: "index", ParentMember: "indexId",
			ARN: "arn:{partition}:qbusiness:{region}:{account}:application/{grandparent}/index/{parent}/data-source/{id}", ARNMember: "dataSourceArn", IDMember: "dataSourceId",
			Generate: map[string]any{"createdAt": "$now", "updatedAt": "$now", "status": "ACTIVE", "type": "S3", "indexId": "$parentId"}},
		{Kind: "retriever", Shape: "GetRetrieverResponse", Summary: "Retriever", ID: "uuid", Limit: 5, Parent: "application", ParentMember: "applicationId",
			ARN: "arn:{partition}:qbusiness:{region}:{account}:application/{parent}/retriever/{id}", ARNMember: "retrieverArn", IDMember: "retrieverId",
			Generate: map[string]any{"createdAt": "$now", "updatedAt": "$now", "status": "ACTIVE"}},
	},
	Ops: []Op{
		{Name: "CreateApplication", Kind: Create, Resource: "application", Check: qBusinessApplication},
		{Name: "GetApplication", Kind: Read, Resource: "application", Lookup: "applicationId", Handle: qbGetApplication, Described: true},
		{Name: "ListApplications", Kind: List, Resource: "application"},
		{Name: "UpdateApplication", Kind: Update, Resource: "application", Lookup: "applicationId", Touch: []string{"updatedAt"},
			Fields: []string{"displayName", "description", "roleArn", "attachmentsConfiguration", "qAppsConfiguration", "personalizationConfiguration", "autoSubscriptionConfiguration"}},
		{Name: "DeleteApplication", Kind: Delete, Resource: "application", Lookup: "applicationId", Record: qbDeleteBelow},
		{Name: "CreateIndex", Kind: Create, Resource: "index", Parent: "applicationId"},
		{Name: "GetIndex", Kind: Read, Resource: "index", Parent: "applicationId", AuthorizeChain: true, Lookup: "indexId", Handle: qbGetIndex, Described: true},
		{Name: "ListIndices", Kind: List, Resource: "index", Parent: "applicationId"},
		{Name: "UpdateIndex", Kind: Update, Resource: "index", Parent: "applicationId", AuthorizeChain: true, Lookup: "indexId", Touch: []string{"updatedAt"},
			Fields: []string{"displayName", "description", "capacityConfiguration", "documentAttributeConfigurations"}},
		{Name: "DeleteIndex", Kind: Delete, Resource: "index", Parent: "applicationId", AuthorizeChain: true, Lookup: "indexId"},
		{Name: "CreateRetriever", Kind: Create, Resource: "retriever", Parent: "applicationId", Check: qBusinessRetriever},
		{Name: "GetRetriever", Kind: Read, Resource: "retriever", Parent: "applicationId", AuthorizeChain: true, Lookup: "retrieverId"},
		{Name: "ListRetrievers", Kind: List, Resource: "retriever", Parent: "applicationId"},
		{Name: "UpdateRetriever", Kind: Update, Resource: "retriever", Parent: "applicationId", AuthorizeChain: true, Lookup: "retrieverId", Merged: qBusinessUpdateRetriever, Touch: []string{"updatedAt"},
			Fields: []string{"configuration", "displayName", "roleArn"}},
		{Name: "DeleteRetriever", Kind: Delete, Resource: "retriever", Parent: "applicationId", AuthorizeChain: true, Lookup: "retrieverId"},
		{Name: "CreateDataSource", Kind: Create, Resource: "dataSource", Parent: "indexId", Ancestor: "applicationId", AuthorizeChain: true, AuthorizeParent: true, PassRoles: []string{"roleArn"}, Check: qbCreateDataSource, Record: qbKeepApplication},
		{Name: "GetDataSource", Kind: Read, Resource: "dataSource", Parent: "indexId", Ancestor: "applicationId", AuthorizeChain: true, Lookup: "dataSourceId"},
		{Name: "ListDataSources", Kind: List, Resource: "dataSource", Parent: "indexId", Ancestor: "applicationId", AuthorizeChain: true, AuthorizeParent: true},
		{Name: "UpdateDataSource", Kind: Update, Resource: "dataSource", Parent: "indexId", Ancestor: "applicationId", AuthorizeChain: true, Lookup: "dataSourceId", PassRoles: []string{"roleArn"}, Check: qbDataSource, Touch: []string{"updatedAt"},
			Fields: []string{"displayName", "configuration", "description", "syncSchedule", "roleArn"}},
		{Name: "DeleteDataSource", Kind: Delete, Resource: "dataSource", Parent: "indexId", Ancestor: "applicationId", AuthorizeChain: true, Lookup: "dataSourceId"},
		{Name: "StartDataSourceSyncJob", Kind: Native, Handle: qbStartSync},
		{Name: "ListDataSourceSyncJobs", Kind: Native, Handle: qbListSyncs},
		{Name: "BatchPutDocument", Kind: Native, Handle: qbBatchPutDocument},
		{Name: "BatchDeleteDocument", Kind: Native, Handle: qbBatchDeleteDocument},
		{Name: "ListDocuments", Kind: Native, Handle: qbListDocuments},
		{Name: "SearchRelevantContent", Kind: Native, Handle: qbSearchRelevantContent},
		{Name: "ChatSync", Kind: Native, Handle: qbChatSync},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceARN"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceARN"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceARN"},
	},
	Bounds: []string{
		"Applications, indexes and retrievers are stored records with nothing provisioned behind them, and both applications and indexes are ACTIVE when created; rows stored by the earlier catalog release in status CREATING are reported ACTIVE. Documents are ingested and retrieved natively. Chat (an event stream), ListConversations, ListMessages, DeleteConversation, DeleteAttachment, ListAttachments, GetMedia and PutFeedback return UnknownOperationException with HTTP 501: no prompt or answer is stored, so there is no conversation to list, continue or rate, and AWS documents that chat history is not available for anonymous application environments. GetDocumentContent, CheckDocumentAccess, StopDataSourceSyncJob (no job outlives its request), plugins, web experiences, subscriptions, users and groups, data accessors, chat response configurations, chat controls and the access policy operations return UnknownOperationException with HTTP 501 as well.",
		"ChatSync answers only when the operator started the simulator with a local Bedrock Runtime backend and mapped local.amazon-q-business to a local model (docs/bedrock-runtime.md); otherwise it returns UnknownOperationException with HTTP 501. There is no cloud or synthetic answer. RETRIEVAL_MODE, also used when chatMode is omitted (a simulator choice), ranks the passages of the application's only NATIVE_INDEX retriever as SearchRelevantContent does, sends at most the best five with the question to the model, as many as fit in 3072 UTF-8 bytes together with it (of a best passage that does not fit, the part around the words of the question; of a title, one line of at most 256 bytes), and returns exactly what was sent as sourceAttributions; without a matching passage it returns No Answer Found and no model runs. CREATOR_MODE sends the question alone and attributes nothing. Whether an answer is right, or keeps to its passages, depends on the local model and is not checked. An application with several retrievers is refused with ConflictException, because ChatSync cannot name one. conversationId, parentMessageId, userId, userGroups, attachments, PLUGIN_MODE, chatModeConfiguration, actionExecution, authChallengeResponse, and attributeFilter with CREATOR_MODE are refused with ValidationException. userMessage holds at most 2048 UTF-8 bytes, a simulator limit. These limits keep a prompt within 4096 tokens, the default context length that Ollama documents; Ollama silently drops the start of a prompt that exceeds a shorter context, set by the operator or of the model itself, and the simulator cannot see that. An answer that the model cut, that exceeds the official 2048 characters or that fills 4096 tokens of context fails with ExternalResourceException (HTTP 424), as does an unreachable or slow model, and a busy one with ThrottlingException. The returned conversation and message identifiers are new each time and name nothing; clientToken is accepted and never replays an answer, because none is stored. updatedAt and textMessageSegments are not returned.",
		"An S3 data source stores the documented S3 template (type S3, syncMode, BucketName, fieldMappings, inclusionPrefixes, exclusionPrefixes, metadataFilesPrefix, maxFileSizeInMegaBytes from 1 to 50, enableDeletionProtection, deletionProtectionThreshold, version 1.0.0 or 2.0.0); names are case-sensitive. StartDataSourceSyncJob runs the whole job in the request: it reads the same-Region local bucket with the data source's roleArn, which must trust qbusiness.amazonaws.com and allow s3:ListBucket, s3:GetObject on every selected object, and qbusiness:BatchPutDocument and qbusiness:BatchDeleteDocument on the application and the index. FULL_CRAWL writes only new, changed and vanished documents and FORCED_FULL_CRAWL rewrites all. A document is a .txt, .md, .csv or .json object, or one whose <key>.metadata.json names a text ContentType; its id is the metadata DocumentId or s3://bucket/key, and the metadata Title and Attributes are kept; an object that moved to another key with the same DocumentId replaces its document. A document that cannot be indexed is counted in documentsFailed, keeps its earlier version unless its metadata file has an AccessControlList, which removes that version from the index because the list cannot be enforced, and the job is INCOMPLETE with the first five reasons in error, a simulator choice, because AWS writes them to CloudWatch Logs. A job that cannot read the bucket or would exceed a limit is FAILED and changes no document. One job reads at most 8 MiB and 2000 objects, and the newest 100 jobs of a data source are kept; these are simulator limits. The deletion safeguard follows the documented formula and is off unless enableDeletionProtection is true. Refused with ValidationException: every other connector type, inclusionPatterns and exclusionPatterns (AWS documents them both as regular expressions and as globs), aclConfigurationFilePath, a field mapping other than s3_document_id to custom fields, syncSchedule, vpcConfiguration, documentEnrichmentConfiguration, mediaExtractionConfiguration and a missing or empty roleArn. Deleting a data source deletes its documents and jobs, which AWS does not document. At most 50 data sources are kept per index; AWS states 50 per application.",
		"BatchPutDocument indexes each document synchronously and completely, or refuses the whole batch with ValidationException and stores nothing; failedDocuments is therefore always empty. A document must carry content.blob, or content.s3 naming an object of a same-Region local bucket that the request's roleArn may read (a role that trusts qbusiness.amazonaws.com and allows s3:GetObject, at most 8 MiB per request), with contentType PLAIN_TEXT, MD, CSV or JSON, holding UTF-8 text without control characters other than tab, line feed and carriage return (a leading byte-order mark is dropped); the text is indexed as given, so Markdown, CSV and JSON syntax are not interpreted. Refused with ValidationException: content.s3 without roleArn or with an object that cannot be read, dataSourceSyncId, accessConfiguration (anonymous applications ingest documents without access control lists), documentEnrichmentConfiguration, mediaExtractionConfiguration, any other contentType, a missing content or contentType, a document id repeated in one batch, an attribute name repeated in one document, control characters in a title or string attribute value, a dateValue outside the years 0001 to 9999 in UTC, and a _source_uri attribute that is not a stringValue matching the official Url pattern ((https?|ftp|file)://...). dateValue is kept to the millisecond. Putting an existing document id replaces the document and reports it UPDATED with its original createdAt. An index holds at most 1000 documents and 32 MiB of text, simulator limits (the Amazon Q Business quotas page states neither); a batch that would exceed it is refused with ServiceQuotaExceededException (HTTP 402) and writes nothing. Requests are bounded by the catalog's 256 KiB request body. The index's documentAttributeConfigurations are stored and never consulted.",
		"BatchDeleteDocument removes documents synchronously, although AWS describes it as asynchronous, and reports each document id that is not in the index in failedDocuments with errorCode ResourceNotFound (a simulator choice); dataSourceSyncId is refused. ListDocuments lists documents in the order they were first added, with status INDEXED or UPDATED; dataSourceIds selects the documents that sync jobs of those data sources ingested; documents added with BatchPutDocument belong to none. GetIndex reports indexStatistics.textDocumentStatistics: the number of documents and the UTF-8 bytes of their stored text. Deleting an index, or an application with its indexes, deletes their documents, data sources and sync jobs.",
		"SearchRelevantContent searches the index named by a NATIVE_INDEX retriever of the application; a KENDRA_INDEX retriever is refused with ValidationException because no Amazon Kendra index is reachable, and a retriever whose index no longer exists answers ResourceNotFoundException. Each document is split into passages at blank lines, and longer paragraphs at whitespace into passages of at most 1000 characters. Words are lowercased runs of letters and digits, and runs of Japanese or Chinese characters count as their overlapping character pairs, without stemming or stop words; a word of one such character is not found inside a longer run. Passages of the documents that match attributeFilter are ranked with BM25 (k1 1.2, b 0.75) over those passages, ties keep document creation order and passage order, and a passage that contains no query word is not returned. Each result carries the passage as content, documentId, documentTitle and documentAttributes as stored, documentUri from the _source_uri attribute, and scoreConfidence NOT_AVAILABLE. This retrieval is the simulator's own; it does not reproduce Amazon Q Business relevance. attributeFilter nodes must set exactly one operator; equalsTo compares any value type, containsAll and containsAny need stringListValue, and greaterThan, greaterThanOrEquals, lessThan and lessThanOrEquals need longValue or dateValue, as the official documentation lists; a document attribute of another type, or a missing attribute, does not match.",
		"Pages: ListDocuments returns 100 documents and SearchRelevantContent 10 passages when maxResults is omitted, simulator defaults (the pinned model documents none). A nextToken belongs to the index (ListDocuments) or to the same retriever, query, filter and unchanged document set (SearchRelevantContent); any other token, or a search token after the index changed, is refused with ValidationException. IAM: BatchPutDocument, BatchDeleteDocument, ListDocuments and GetIndex are authorized on the application ARN and then on the index ARN, as the service authorization reference lists both resource types, and SearchRelevantContent and ChatSync on the application ARN; the data source operations and ListDataSourceSyncJobs are authorized on the application, the index and, where one is named, the data source ARN; UpdateIndex, DeleteIndex, GetRetriever, UpdateRetriever and DeleteRetriever are also authorized on the application ARN before their own. Authorization precedes every lookup, so a denied caller cannot tell whether an index exists. CloudTrail: AWS logs ChatSync, the document and the sync job operations as data events, off by default; the simulator records them as management events, without the question or the answer. iam:PassRole is required on the roleArn of BatchPutDocument, CreateDataSource and UpdateDataSource. CreateApplication, CreateIndex and CreateRetriever do not evaluate the qbusiness:TagResource and iam:PassRole dependent actions the reference lists, a known difference of the generic create. The Amazon Q Business page for anonymous application environments names Chat, ChatSync and PutFeedback as the only chat APIs that support them and does not mention BatchPutDocument, ListDocuments or SearchRelevantContent; the simulator serves these for anonymous applications without having verified that AWS does. AWS states that Amazon Q Business is no longer open to new customers; the simulator still serves it.",
		"Applications must use identityType ANONYMOUS, because the other identity types need an IAM Identity Center instance, an OIDC or SAML provider or Amazon QuickSight, none of which exists; identityType is required here although the official shape makes it optional, and identityCenterInstanceArn, iamIdentityProviderArn, clientIdsForOIDC and quickSightConfiguration are refused. A retriever is stored as ACTIVE because there is nothing to provision for it. No service-linked role is created when roleArn is omitted.",
		"Indexes default to type ENTERPRISE and store their capacity configuration without limiting anything. A retriever's type must match its configuration (NATIVE_INDEX needs nativeIndexConfiguration, KENDRA_INDEX needs kendraIndexConfiguration), and the index IDs, role ARNs, KMS key and S3 locations they name are stored without being resolved when the retriever is written. Deleting an application deletes its indexes, data sources, retrievers and documents, a cascade the official operation does not document. At most 50 applications are kept per Region, the quota of 50 applications per account that the Amazon Q Business quotas page states (the simulator counts it per Region); 5 indexes and 5 retrievers per application are simulator limits.",
		"Tags apply to applications, indexes, data sources and retrievers by ARN (arn:aws:qbusiness:region:account:application/id, application/id/index/id, application/id/index/id/data-source/id and application/id/retriever/id). clientToken replays the original resource for identical input. ResourceNotFoundException from the document and search operations carries resourceId and resourceType, and every ValidationException carries reason FIELD_VALIDATION_FAILED.",
	},
}

// qBusinessApplication keeps the application to the identity type that needs
// no identity provider.
func qBusinessApplication(input map[string]any) error {
	for _, member := range []string{"identityCenterInstanceArn", "iamIdentityProviderArn", "clientIdsForOIDC", "quickSightConfiguration"} {
		if _, ok := input[member]; ok {
			return Failure("ValidationException", member+" is not supported: only ANONYMOUS applications are served.")
		}
	}
	if input["identityType"] != "ANONYMOUS" {
		return Failure("ValidationException", "identityType must be ANONYMOUS: no identity provider exists in the simulator.")
	}
	return nil
}

// qBusinessRetriever pairs the retriever type with its configuration member,
// since the official configuration is a union.
func qBusinessRetriever(input map[string]any) error {
	configuration, _ := input["configuration"].(map[string]any)
	want := map[string]string{"NATIVE_INDEX": "nativeIndexConfiguration", "KENDRA_INDEX": "kendraIndexConfiguration"}[bizText(input["type"])]
	if _, ok := configuration[want]; want == "" || !ok {
		return Failure("ValidationException", "The retriever configuration must hold "+want+" for type "+bizText(input["type"])+".")
	}
	return nil
}

// The update shape supplies no type, so validation uses the stored retriever.
// Unrelated edits need not revalidate configuration already in the database.
func qBusinessUpdateRetriever(document, supplied map[string]any) error {
	if _, ok := supplied["configuration"]; !ok {
		return nil
	}
	return qBusinessRetriever(document)
}

// bizText reads a string member, empty when absent or not a string.
func bizText(value any) string {
	text, _ := value.(string)
	return text
}

// connectChild declares one resource owned by an Amazon Connect instance. The
// official list summaries name their identity members Id and Arn, so both are
// stored beside the identity members of the full description.
func connectChild(kind, shape, summary, path string, limit int, idMember, arnMember, nameMember string, generate map[string]any) *Resource {
	values := map[string]any{"Id": "$id", "Arn": "$arn", "LastModifiedTime": "$now", "LastModifiedRegion": "$region"}
	for key, value := range generate {
		values[key] = value
	}
	return &Resource{Kind: kind, Shape: shape, Summary: summary, ID: "uuid", Unique: true, Limit: limit, Parent: "instance", ParentMember: "InstanceId", TagOnCreate: "TagResource",
		ARN: "arn:{partition}:connect:{region}:{account}:instance/{parent}/" + path + "/{id}", ARNMember: arnMember, IDMember: idMember, NameMember: nameMember, Generate: values}
}

// connectUpdate binds one partial update operation of a child resource.
func connectUpdate(name, kind, lookup string, fields ...string) Op {
	return Op{Name: name, Kind: Update, Resource: kind, Parent: "InstanceId", Lookup: lookup, Touch: []string{"LastModifiedTime"}, Fields: fields}
}

// connectEdit marks the update that the console's edit form sends.
func connectEdit(op Op) Op {
	op.Edit = true
	return op
}

// connectConfigUpdate binds UpdateQuickConnectConfig with the same destination
// rule as CreateQuickConnect.
func connectConfigUpdate() Op {
	op := connectUpdate("UpdateQuickConnectConfig", "quickConnect", "QuickConnectId", "QuickConnectConfig")
	op.Check = connectQuickConnect
	return op
}

// connect serves Amazon Connect instances and the routing configuration they
// own (hours of operation, queues, quick connects and agent statuses) as
// stored records. No contact center runs: nothing is answered, routed,
// dialed or recorded.
var connect = &Service{
	Model: "connect", Title: "Amazon Connect", IAMPrefix: "connect", Issues: []int{86},
	Resources: []*Resource{
		{Kind: "instance", Shape: "Instance", Summary: "InstanceSummary", ID: "uuid", Unique: true, Limit: 5, Cascade: true,
			ARN: "arn:{partition}:connect:{region}:{account}:instance/{id}", ARNMember: "Arn", IDMember: "Id", NameMember: "InstanceAlias", TagOnCreate: "TagResource",
			Generate: map[string]any{"CreatedTime": "$now", "InstanceStatus": "ACTIVE"}},
		connectChild("hoursOfOperation", "HoursOfOperation", "HoursOfOperationSummary", "operating-hours", 100, "HoursOfOperationId", "HoursOfOperationArn", "Name", nil),
		connectChild("queue", "Queue", "QueueSummary", "queue", 100, "QueueId", "QueueArn", "Name", map[string]any{"Status": "ENABLED", "QueueType": "STANDARD"}),
		connectChild("quickConnect", "QuickConnect", "QuickConnectSummary", "transfer-destination", 100, "QuickConnectId", "QuickConnectARN", "Name",
			map[string]any{"QuickConnectType": "QUEUE"}),
		connectChild("agentStatus", "AgentStatus", "AgentStatusSummary", "agent-state", 50, "AgentStatusId", "AgentStatusARN", "Name",
			map[string]any{"Type": "CUSTOM", "State": "ENABLED"}),
		connectFlowResource(),
	},
	Ops: []Op{
		{Name: "CreateInstance", Kind: Create, Resource: "instance", Check: connectInstance},
		{Name: "DescribeInstance", Kind: Read, Resource: "instance", Lookup: "InstanceId"},
		{Name: "ListInstances", Kind: List, Resource: "instance"},
		{Name: "DeleteInstance", Kind: Delete, Resource: "instance", Lookup: "InstanceId", Accept: []string{"ClientToken"}},
		{Name: "CreateHoursOfOperation", Kind: Create, Resource: "hoursOfOperation", Parent: "InstanceId", Check: connectTagKeys},
		{Name: "DescribeHoursOfOperation", Kind: Read, Resource: "hoursOfOperation", Parent: "InstanceId", Lookup: "HoursOfOperationId"},
		{Name: "ListHoursOfOperations", Kind: List, Resource: "hoursOfOperation", Parent: "InstanceId"},
		connectUpdate("UpdateHoursOfOperation", "hoursOfOperation", "HoursOfOperationId", "Name", "Description", "TimeZone", "Config"),
		{Name: "DeleteHoursOfOperation", Kind: Delete, Resource: "hoursOfOperation", Parent: "InstanceId", Lookup: "HoursOfOperationId"},
		{Name: "CreateQueue", Kind: Create, Resource: "queue", Parent: "InstanceId", Check: connectQueue},
		{Name: "DescribeQueue", Kind: Read, Resource: "queue", Parent: "InstanceId", Lookup: "QueueId"},
		{Name: "ListQueues", Kind: List, Resource: "queue", Parent: "InstanceId"},
		connectUpdate("UpdateQueueName", "queue", "QueueId", "Name", "Description"),
		connectUpdate("UpdateQueueMaxContacts", "queue", "QueueId", "MaxContacts"),
		connectUpdate("UpdateQueueHoursOfOperation", "queue", "QueueId", "HoursOfOperationId"),
		connectEdit(connectUpdate("UpdateQueueStatus", "queue", "QueueId", "Status")),
		{Name: "DeleteQueue", Kind: Delete, Resource: "queue", Parent: "InstanceId", Lookup: "QueueId"},
		{Name: "CreateQuickConnect", Kind: Create, Resource: "quickConnect", Parent: "InstanceId", Check: connectQuickConnect},
		{Name: "DescribeQuickConnect", Kind: Read, Resource: "quickConnect", Parent: "InstanceId", Lookup: "QuickConnectId"},
		{Name: "ListQuickConnects", Kind: List, Resource: "quickConnect", Parent: "InstanceId"},
		connectUpdate("UpdateQuickConnectName", "quickConnect", "QuickConnectId", "Name", "Description"),
		connectEdit(connectConfigUpdate()),
		{Name: "DeleteQuickConnect", Kind: Delete, Resource: "quickConnect", Parent: "InstanceId", Lookup: "QuickConnectId"},
		{Name: "CreateAgentStatus", Kind: Create, Resource: "agentStatus", Parent: "InstanceId", Check: connectTagKeys},
		{Name: "DescribeAgentStatus", Kind: Read, Resource: "agentStatus", Parent: "InstanceId", Lookup: "AgentStatusId"},
		{Name: "ListAgentStatuses", Kind: List, Resource: "agentStatus", Parent: "InstanceId"},
		connectUpdate("UpdateAgentStatus", "agentStatus", "AgentStatusId", "Name", "Description", "State", "DisplayOrder"),
		{Name: "CreateContactFlow", Kind: Create, Resource: "contactFlow", Parent: "InstanceId", Check: connectFlowCheck},
		{Name: "DescribeContactFlow", Kind: Read, Resource: "contactFlow", Parent: "InstanceId", Lookup: "ContactFlowId", Check: connectFlowCheck},
		{Name: "ListContactFlows", Kind: List, Resource: "contactFlow", Parent: "InstanceId"},
		connectFlowUpdate("UpdateContactFlowName", "Name", "Description"),
		connectEdit(connectFlowContent()),
		{Name: "DeleteContactFlow", Kind: Delete, Resource: "contactFlow", Parent: "InstanceId", Lookup: "ContactFlowId", Check: connectFlowCheck},
		{Name: "StartTaskContact", Kind: Native, Handle: connectContactHandle},
		{Name: "DescribeContact", Kind: Native, Handle: connectContactHandle},
		{Name: "StopContact", Kind: Native, Handle: connectContactHandle},
		{Name: "GetContactAttributes", Kind: Native, Handle: connectContactHandle},
		{Name: "UpdateContactAttributes", Kind: Native, Handle: connectContactHandle},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: connectTagKeys},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Instances, hours of operation, queues, quick connects, agent statuses and flows are stored records, and task contacts run their flow inside the simulator. No telephony, chat, email, agent, routing profile, recording or transcription exists: nothing is answered, dialed, routed to an agent or recorded, and no access URL, service role, storage, Lambda or Lex association exists. Users, routing profiles, security profiles, prompts, rules, phone numbers, task templates, voice, chat and outbound contacts, contact search, tagging of contacts, flow versions, flow modules, UpdateContactFlowMetadata, metrics and every other official operation return UnknownOperationException with HTTP 501.",
		"Instances must use identityManagementType CONNECT_MANAGED, because SAML and existing directories need an external identity system, and DirectoryId is refused. A new instance is ACTIVE at once (the simulator has no provisioning delay) and reports no InstanceAccessUrl or ServiceRole. Instances stored by earlier simulator versions keep their stored CREATION_IN_PROGRESS status and cannot start task contacts. The instance alias follows the model pattern ^(?!d-)([\\da-zA-Z]+)([-]*[\\da-zA-Z])*$, checked in code because Go cannot compile the lookahead, and must be unique within the Region (a simulator rule), and at most 5 instances exist per Region as a simulator limit. Deleting an instance deletes everything it owns, its flows and contacts included, a cascade the official operation does not document.",
		"Hours of operation, queue, quick connect, agent status and flow names are unique within an instance as the DuplicateResourceException documents (case-sensitive); 100 hours of operation, queues, quick connects and flows per instance are the documented default quotas and 50 agent statuses per instance a simulator limit. The time zone, the hours of operation of a queue and the queue and flow IDs of a quick connect are stored without being resolved, so a queue may name hours of operation that do not exist.",
		"Queues refuse an outbound caller ID number (OutboundCallerIdNumberId), an outbound email configuration and QuickConnectIds, because no phone number or email address can be claimed and no queue-to-quick-connect association is stored; the other queue members are stored. Quick connects must be of type QUEUE with a QueueConfig, since USER, PHONE_NUMBER and FLOW destinations need users, a dialed number or a flow. Agent statuses are always of type CUSTOM and no preset status is created. ListQueues, ListQuickConnects and ListAgentStatuses refuse their QueueTypes, QuickConnectTypes and AgentStatusTypes filters.",
		"Flows (CreateContactFlow, DescribeContactFlow, ListContactFlows with its ContactFlowTypes filter, UpdateContactFlowName, UpdateContactFlowContent, DeleteContactFlow) are looked up by ID or by the flow's own ARN (another Region, account or instance names nothing), never by name, and report FlowContentSha256, State ACTIVE and LastModifiedTime. Content is 1 to 256000 characters as documented and at most 48 KiB, a simulator storage limit. A flow created SAVED is stored without validation; a flow created PUBLISHED, or without Status (no default is documented; the simulator publishes), and every UpdateContactFlowContent is validated as Flow language version 2019-10-30 and then published, and a refusal is InvalidContactFlowException with up to ten problems. The $SAVED alias and flow versions are refused with InvalidRequestException.",
		"Published content may hold at most 250 actions with unique identifiers of at most 50 characters, and only the action types UpdateContactAttributes (TargetContact Current, static values), Compare (a $.Attributes.<key> value with the eight documented operators and one string operand each), UpdateContactTargetQueue (a static QueueId of the instance), TransferContactToQueue and DisconnectParticipant, with the errors each action page documents. Transitions must name actions of the flow and, as a simulator rule, never lead back to an earlier action, so a run takes at most 250 steps. Other action types, JSONPath values, related contacts, agent queues and members not listed are reported as problems.",
		"StartTaskContact needs ContactFlowId (ID or ARN) of a PUBLISHED CONTACT_FLOW flow in an ACTIVE instance (InvalidRequestException otherwise) and refuses PreviousContactId, RelatedContactId, References, ScheduledTime, TaskTemplateId, QuickConnectId and SegmentAttributes with InvalidRequestException. It runs the flow once inside the request: attributes are set all or none (over 32,768 bytes takes the error branch), Compare takes the first true condition (a missing attribute matches none), a missing queue takes NoMatchingError, and TransferContactToQueue queues the task unless the queue already holds MaxContacts active tasks (QueueAtCapacity); the queue's status is not consulted. A queued task stays active; a flow that ends otherwise ends the contact with DisconnectReason CONTACT_FLOW_DISCONNECT. An error without a matching branch ends the flow.",
		"Task contacts report Channel TASK, InitiationMethod API, InitialContactId equal to the contact ID, QueueInfo, the initiation, enqueue, disconnect and last update timestamps, DisconnectReason and Attributes. StopContact ends an active task with DisconnectReason API and refuses DisconnectReason (campaigns only); an ended or unknown contact answers ContactNotFoundException (HTTP 410). An active task ends with DisconnectReason EXPIRED 7 days after initiation, the documented default maximum task duration, evaluated when the contact is read. Contacts are deleted 24 months after initiation as documented; the rows are removed by the next StartTaskContact of the instance. GetContactAttributes and UpdateContactAttributes read and merge attributes of ongoing and completed contacts, keys of letters, digits, dash and underscore, at most 32,768 bytes in all (InvalidParameterException).",
		"Each instance holds at most 2,500 active tasks (the documented default quota) and, as a simulator limit, 10,000 stored contacts; both answer ServiceQuotaExceededException (HTTP 402). A ClientToken replays its contact while that contact is retained; reused with other parameters it answers InvalidRequestException, a simulator choice since the reference documents no idempotency error. StartTaskContact is authorized on the flow ARN and on the new contact ARN; the contact operations on the contact ARN (instance/<id>/contact/<id>) before anything is read.",
		"Tags apply to the instance, the four child kinds and flows by ARN (arn:aws:connect:region:account:instance/id and instance/id/queue/id, operating-hours/id, transfer-destination/id, agent-state/id and contact-flow/id). Tag keys follow the model pattern ^(?!aws:)[\\p{L}\\p{Z}\\p{N}_.:/=+\\-@]*$ of 1 to 128 characters, checked in code because Go cannot compile the lookahead. Every create with tags also requires connect:TagResource on the new resource, as the service authorization reference lists.",
	},
}

// connectFlowResource declares Amazon Connect flows. The list summary names
// the type, state and status ContactFlowType, ContactFlowState and
// ContactFlowStatus; the create output names the identity ContactFlowId and
// ContactFlowArn.
func connectFlowResource() *Resource {
	res := connectChild("contactFlow", "ContactFlow", "ContactFlowSummary", "contact-flow", 100, "ContactFlowId", "ContactFlowArn", "Name",
		map[string]any{"State": "ACTIVE"})
	res.IdentityOnly = true
	res.InitDocument, res.ProjectResponse = connectFlowInit, connectFlowSummary
	return res
}

// connectFlowUpdate binds one partial update of a flow, looked up by its ID.
func connectFlowUpdate(name string, fields ...string) Op {
	op := connectUpdate(name, "contactFlow", "ContactFlowId", fields...)
	op.Check = connectFlowCheck
	return op
}

// connectFlowContent binds UpdateContactFlowContent, which validates and
// publishes the new content.
func connectFlowContent() Op {
	op := connectFlowUpdate("UpdateContactFlowContent", "Content")
	op.Check, op.Merged = connectFlowContentCheck, connectFlowContentMerged
	return op
}

func connectInstance(input map[string]any) error {
	if _, ok := input["DirectoryId"]; ok {
		return Failure("InvalidRequestException", "DirectoryId is not supported: Amazon Connect does not use the directories of AWS Directory Service, which are records without a domain controller.")
	}
	if err := connectTagKeys(input); err != nil {
		return err
	}
	if alias, ok := input["InstanceAlias"].(string); ok && !connectAlias(alias) {
		return Failure("InvalidRequestException", "InstanceAlias must match ^(?!d-)([\\da-zA-Z]+)([-]*[\\da-zA-Z])*$.")
	}
	if input["IdentityManagementType"] != "CONNECT_MANAGED" {
		return Failure("InvalidRequestException", "IdentityManagementType must be CONNECT_MANAGED: no identity provider exists, and Amazon Connect does not use the directories of AWS Directory Service.")
	}
	return nil
}

// connectQueue refuses the members that name a claimed phone number or an
// email address, neither of which the simulator holds.
func connectQueue(input map[string]any) error {
	if err := connectTagKeys(input); err != nil {
		return err
	}
	if _, ok := input["OutboundEmailConfig"]; ok {
		return Failure("InvalidRequestException", "OutboundEmailConfig is not supported: no email address exists in the simulator.")
	}
	if caller, ok := input["OutboundCallerConfig"].(map[string]any); ok {
		if _, ok := caller["OutboundCallerIdNumberId"]; ok {
			return Failure("InvalidRequestException", "OutboundCallerIdNumberId is not supported: no phone number can be claimed in the simulator.")
		}
	}
	return nil
}

// connectQuickConnect keeps quick connects to queue destinations.
func connectQuickConnect(input map[string]any) error {
	if err := connectTagKeys(input); err != nil {
		return err
	}
	config, _ := input["QuickConnectConfig"].(map[string]any)
	if config == nil {
		return nil
	}
	if config["QuickConnectType"] != "QUEUE" || config["QueueConfig"] == nil {
		return Failure("InvalidRequestException", "QuickConnectType must be QUEUE with a QueueConfig: no user, phone number or flow destination exists in the simulator.")
	}
	return nil
}

// The Amazon Chime SDK models all sign with the name chime and share the
// routes POST /tags?operation=tag-resource, POST /tags?operation=untag-resource
// and GET /tags, so the engine routes those three requests to whichever chime
// model is registered first. Only chimeVoice binds the tag operations, so it
// must be registered before chimeIdentity and chimeMediaPipelines, and the
// other models refuse Tags instead of storing tags nothing could read.

// chimeNoTags refuses creation tags in the chime models that do not own the
// shared tag routes.
func chimeNoTags(input map[string]any) error {
	if _, ok := input["Tags"]; ok {
		return Failure("BadRequestException", "Tags are not supported here: the shared Amazon Chime SDK tag operations are served by the voice model only.")
	}
	return nil
}

// chimeVoice serves Amazon Chime SDK Voice Connectors, Voice Connector groups
// and SIP media applications as stored records. No call is placed or routed.
var chimeVoice = &Service{
	Model: "chime-sdk-voice", Title: "Amazon Chime SDK Voice", IAMPrefix: "chime", Issues: []int{90},
	Resources: []*Resource{
		{Kind: "voiceConnector", Shape: "VoiceConnector", ID: "alnum:22", Limit: 50,
			ARN: "arn:{partition}:chime:{region}:{account}:vc/{id}", ARNMember: "VoiceConnectorArn", IDMember: "VoiceConnectorId",
			Generate: map[string]any{"CreatedTimestamp": "$now", "UpdatedTimestamp": "$now", "AwsRegion": "us-east-1", "NetworkType": "IPV4_ONLY"}},
		{Kind: "voiceConnectorGroup", Shape: "VoiceConnectorGroup", ID: "uuid", Limit: 50,
			ARN: "arn:{partition}:chime:{region}:{account}:vcg/{id}", ARNMember: "VoiceConnectorGroupArn", IDMember: "VoiceConnectorGroupId",
			Generate: map[string]any{"CreatedTimestamp": "$now", "UpdatedTimestamp": "$now", "VoiceConnectorItems": []any{}}},
		{Kind: "sipMediaApplication", Shape: "SipMediaApplication", ID: "uuid", Limit: 25,
			ARN: "arn:{partition}:chime:{region}:{account}:sma/{id}", ARNMember: "SipMediaApplicationArn", IDMember: "SipMediaApplicationId",
			Generate: map[string]any{"CreatedTimestamp": "$now", "UpdatedTimestamp": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateVoiceConnector", Kind: Create, Resource: "voiceConnector"},
		{Name: "GetVoiceConnector", Kind: Read, Resource: "voiceConnector", Lookup: "VoiceConnectorId"},
		{Name: "ListVoiceConnectors", Kind: List, Resource: "voiceConnector"},
		{Name: "UpdateVoiceConnector", Kind: Update, Resource: "voiceConnector", Lookup: "VoiceConnectorId", Touch: []string{"UpdatedTimestamp"},
			Fields: []string{"Name", "RequireEncryption"}},
		{Name: "DeleteVoiceConnector", Kind: Delete, Resource: "voiceConnector", Lookup: "VoiceConnectorId"},
		{Name: "CreateVoiceConnectorGroup", Kind: Create, Resource: "voiceConnectorGroup"},
		{Name: "GetVoiceConnectorGroup", Kind: Read, Resource: "voiceConnectorGroup", Lookup: "VoiceConnectorGroupId"},
		{Name: "ListVoiceConnectorGroups", Kind: List, Resource: "voiceConnectorGroup"},
		{Name: "UpdateVoiceConnectorGroup", Kind: Update, Resource: "voiceConnectorGroup", Lookup: "VoiceConnectorGroupId", Touch: []string{"UpdatedTimestamp"},
			Fields: []string{"Name", "VoiceConnectorItems"}},
		{Name: "DeleteVoiceConnectorGroup", Kind: Delete, Resource: "voiceConnectorGroup", Lookup: "VoiceConnectorGroupId"},
		{Name: "CreateSipMediaApplication", Kind: Create, Resource: "sipMediaApplication"},
		{Name: "GetSipMediaApplication", Kind: Read, Resource: "sipMediaApplication", Lookup: "SipMediaApplicationId"},
		{Name: "ListSipMediaApplications", Kind: List, Resource: "sipMediaApplication"},
		{Name: "UpdateSipMediaApplication", Kind: Update, Resource: "sipMediaApplication", Lookup: "SipMediaApplicationId", Touch: []string{"UpdatedTimestamp"},
			Fields: []string{"Name", "Endpoints"}},
		{Name: "DeleteSipMediaApplication", Kind: Delete, Resource: "sipMediaApplication", Lookup: "SipMediaApplicationId"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceARN"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceARN"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceARN"},
	},
	Bounds: []string{
		"Voice Connectors, Voice Connector groups and SIP media applications are stored records: no call is placed, received or routed, no SIP signaling or media exists, and no Lambda function is invoked. A Voice Connector reports no OutboundHostName. Phone numbers and orders, SIP rules (which name a claimed number or a host name), proxy sessions, the termination, origination, streaming, logging and emergency calling settings of a Voice Connector, voice profiles and domains, speaker search and voice tone tasks, and the global settings return UnknownOperationException with HTTP 501.",
		"A Voice Connector defaults to AwsRegion us-east-1 and NetworkType IPV4_ONLY; the Voice Connector IDs named by a group (priority 1 to 99 as modeled) and the Lambda ARN of a SIP media application endpoint (exactly one, as modeled) are stored without being resolved. Counts per Region (50 Voice Connectors, 50 groups and 25 SIP media applications) are simulator limits, and the ID and ARN forms (vc/, vcg/ and sma/) are inferred.",
		"All Amazon Chime SDK models sign as chime and share the POST /tags?operation=tag-resource, POST /tags?operation=untag-resource and GET /tags routes, which the engine cannot tell apart by model. Only this model binds the tag operations, so it applies to Voice Connectors and SIP media applications by ARN and must be registered before the other chime models; the identity, media pipelines, meetings and messaging models refuse Tags on creation, so a meeting, channel or app instance user carries no tag.",
	},
}

// chimeIdentity serves Amazon Chime SDK Identity app instances as stored
// records. No messaging identity can sign in, and no channel or message exists.
var chimeIdentity = &Service{
	Model: "chime-sdk-identity", Title: "Amazon Chime SDK Identity", IAMPrefix: "chime", Issues: []int{90},
	Resources: []*Resource{
		{Kind: "appInstance", Shape: "AppInstance", Summary: "AppInstanceSummary", ID: "uuid", Limit: 25,
			ARN: "arn:{partition}:chime:{region}:{account}:app-instance/{id}", ARNMember: "AppInstanceArn",
			Generate: map[string]any{"CreatedTimestamp": "$now", "LastUpdatedTimestamp": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateAppInstance", Kind: Create, Resource: "appInstance", Check: chimeCreateAppInstance},
		{Name: "DescribeAppInstance", Kind: Read, Resource: "appInstance", Lookup: "AppInstanceArn"},
		{Name: "ListAppInstances", Kind: List, Resource: "appInstance"},
		{Name: "UpdateAppInstance", Kind: Update, Resource: "appInstance", Lookup: "AppInstanceArn", Touch: []string{"LastUpdatedTimestamp"},
			Fields: []string{"Name", "Metadata"}},
		{Name: "DeleteAppInstance", Kind: Delete, Resource: "appInstance", Lookup: "AppInstanceArn"},
		{Name: "CreateAppInstanceUser", Kind: Native, Handle: chimeIdentityUsers, Check: chimeUserCheck},
		{Name: "DescribeAppInstanceUser", Kind: Native, Handle: chimeIdentityUsers},
		{Name: "ListAppInstanceUsers", Kind: Native, Handle: chimeIdentityUsers},
		{Name: "DeleteAppInstanceUser", Kind: Native, Handle: chimeIdentityUsers},
	},
	Bounds: []string{
		"App instances are stored records and AppInstanceUsers are records of their own table that belong to one app instance: no identity can sign in, and no push endpoint exists. An AppInstanceUser serves as the x-amz-chime-bearer of the chime-sdk-messaging channel operations. DeleteAppInstance removes its users, and through them their channel memberships, together with its channels. UpdateAppInstanceUser, admins, bots, user endpoints, retention settings and expiration settings return UnknownOperationException with HTTP 501.",
		"CreateAppInstanceUser refuses Tags and ExpirationSettings (nothing deletes a user on a schedule) and Metadata over 1024 UTF-8 bytes with BadRequestException; a user ID already taken in the app instance answers ConflictException unless the request repeats the one that created it, which returns the same ARN. A missing or other-Region app instance or user answers BadRequestException, the modeled validation error of these operations. At most 100,000 users per app instance exist (the documented quota, ResourceLimitExceededException). ListAppInstanceUsers pages by creation order with a default page of 50 (a simulator choice inside the documented 1 to 50 range). CreateAppInstanceUser is authorized on *, the other user operations on the user ARN and ListAppInstanceUsers on app-instance/id/user/*.",
		"The tag operations are not bound here: all Amazon Chime SDK models share the same tag routes and the engine serves them from the voice model only (see the chime-sdk-voice bounds), so CreateAppInstance refuses Tags. At most 25 app instances per Region exist as a simulator limit, and the ARN form app-instance/id is inferred.",
	},
}

// CreateAppInstance's metadata limit is 1 KiB of UTF-8, not 1,024
// Unicode code points. Preserve Identity's explicit tag refusal.
func chimeCreateAppInstance(input map[string]any) error {
	if err := chimeNoTags(input); err != nil {
		return err
	}
	if metadata, ok := input["Metadata"].(string); ok && len(metadata) > 1024 {
		return Failure("BadRequestException", "AppInstance metadata must be at most 1024 UTF-8 bytes.")
	}
	return nil
}

// chimeMediaPipelines serves Amazon Chime SDK media insights pipeline
// configurations as stored records. No media is captured or analyzed.
var chimeMediaPipelines = &Service{
	Model: "chime-sdk-media-pipelines", Title: "Amazon Chime SDK Media Pipelines", IAMPrefix: "chime", Issues: []int{90},
	Resources: []*Resource{
		{Kind: "insightsConfiguration", Shape: "MediaInsightsPipelineConfiguration", Summary: "MediaInsightsPipelineConfigurationSummary", ID: "uuid", Unique: true, Limit: 25,
			ARN: "arn:{partition}:chime:{region}:{account}:media-insights-pipeline-configuration/{name}", ARNMember: "MediaInsightsPipelineConfigurationArn",
			IDMember: "MediaInsightsPipelineConfigurationId", NameMember: "MediaInsightsPipelineConfigurationName",
			Generate: map[string]any{"CreatedTimestamp": "$now", "UpdatedTimestamp": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateMediaInsightsPipelineConfiguration", Kind: Create, Resource: "insightsConfiguration", Check: chimeNoTags},
		{Name: "GetMediaInsightsPipelineConfiguration", Kind: Read, Resource: "insightsConfiguration", Lookup: "Identifier"},
		{Name: "ListMediaInsightsPipelineConfigurations", Kind: List, Resource: "insightsConfiguration"},
		{Name: "UpdateMediaInsightsPipelineConfiguration", Kind: Update, Resource: "insightsConfiguration", Lookup: "Identifier", Touch: []string{"UpdatedTimestamp"},
			Fields: []string{"ResourceAccessRoleArn", "RealTimeAlertConfiguration", "Elements"}},
		{Name: "DeleteMediaInsightsPipelineConfiguration", Kind: Delete, Resource: "insightsConfiguration", Lookup: "Identifier"},
	},
	Bounds: []string{
		"Media insights pipeline configurations are stored records: no media is captured, concatenated, transcribed or analyzed, no pipeline runs, and no Kinesis Video Stream pool exists. Media pipelines of every kind, Kinesis Video Stream pools, speaker search and voice tone analysis tasks return UnknownOperationException with HTTP 501.",
		"The elements (processors and sinks), the alert configuration and the access role ARN are stored without being evaluated or resolved. A configuration is identified by its unique name, its generated ID or its ARN (media-insights-pipeline-configuration/name, as inferred). The tag operations are not bound here: all Amazon Chime SDK models share the same tag routes and the engine serves them from the voice model only, so CreateMediaInsightsPipelineConfiguration refuses Tags. At most 25 configurations per Region exist as a simulator limit.",
	},
}

// chimeMeetingsService serves Amazon Chime SDK meetings and attendees as
// control-plane records. No media flows: see chime_meetings.go.
var chimeMeetingsService = &Service{
	Model: chimeMeetingsModel, Title: "Amazon Chime SDK Meetings", IAMPrefix: "chime", Issues: []int{90},
	Ops: []Op{
		{Name: "CreateMeeting", Kind: Native, Handle: chimeMeetings, Check: chimeMeetingCheck},
		{Name: "CreateMeetingWithAttendees", Kind: Native, Handle: chimeMeetings, Check: chimeMeetingCheck},
		{Name: "GetMeeting", Kind: Native, Handle: chimeMeetings},
		{Name: "DeleteMeeting", Kind: Native, Handle: chimeMeetings},
		{Name: "CreateAttendee", Kind: Native, Handle: chimeMeetings, Check: chimeAttendeeCheck},
		{Name: "BatchCreateAttendee", Kind: Native, Handle: chimeMeetings, Check: chimeAttendeeCheck},
		{Name: "GetAttendee", Kind: Native, Handle: chimeMeetings},
		{Name: "ListAttendees", Kind: Native, Handle: chimeMeetings},
		{Name: "DeleteAttendee", Kind: Native, Handle: chimeMeetings},
		{Name: "UpdateAttendeeCapabilities", Kind: Native, Handle: chimeMeetings},
		{Name: "BatchUpdateAttendeeCapabilitiesExcept", Kind: Native, Handle: chimeMeetings},
	},
	Bounds: []string{
		"Meetings and attendees are control-plane records only: no media server, WebRTC session, audio, video, content share or transcription exists. A meeting carries no MediaPlacement, and the JoinToken each attendee receives (48 random bytes, base64url) is accepted by nothing. StartMeetingTranscription and StopMeetingTranscription return UnknownOperationException with HTTP 501. A meeting ends only through DeleteMeeting, which removes its attendees and their join tokens; the automatic end of an idle meeting was not found on an official page that could be read, and no attendee can ever connect, so the simulator ends none.",
		"CreateMeeting and CreateMeetingWithAttendees refuse Tags (the shared Amazon Chime SDK tag routes are served by the voice model), NotificationsConfiguration (no event is delivered), PrimaryMeetingId (no replica media) and MediaPlacementNetworkType DualStack with BadRequestException. MediaRegion must be one of the 18 commercial values the CreateMeeting reference lists, and the control Region must have a meetings-chime endpoint on the endpoints page (eu-west-1 has none, so requests signed for it are refused). ExternalMeetingId, ExternalUserId and the reserved MeetingHostId (which shares their shape) follow the documented pattern and refuse the reserved aws: prefix; TenantIds follow the documented character class and may not repeat one character four times in a row.",
		"At most 250 meetings exist per Region (the documented concurrent meeting limit) and a meeting holds at most MeetingFeatures Attendee MaxCount attendees, 250 by default; with FHD video or UHD content the documented maximum is 25, so MaxCount above 25 is refused and the default is 25; further creates answer LimitExceededException and a batch that would exceed the limit writes nothing, so Errors is always empty. ExternalUserId is the documented idempotency token, compared case-insensitively: a repeated ExternalUserId returns the existing attendee unchanged. A repeated ClientRequestToken within 24 hours returns the meeting it created when the parameters match and BadRequestException otherwise (a simulator choice).",
		"Capabilities follow the documented corner cases: Video or Content must be None when the meeting's MaxResolution for it is None, and Content SendReceive or Receive needs Video SendReceive or Receive; a violation answers BadRequestException and changes nothing. An attendee created without Capabilities is returned without them: the documented defaults depend on cases the reference does not fully state, so none are invented. ListAttendees pages by creation order with a default page of 100 (a simulator choice inside the documented 1 to 100 range). An IAM denial answers the modeled ForbiddenException with HTTP 403; every action is evaluated on the meeting ARN arn:aws:chime:region:account:meeting/id, built from the requested ID before any read, except the creates, which the service authorization reference scopes to *.",
	},
}

// chimeMessagingService serves Amazon Chime SDK messaging channels and
// memberships: see chime_messaging.go. No message is stored or delivered.
var chimeMessagingService = &Service{
	Model: chimeMessagingModel, Title: "Amazon Chime SDK Messaging", IAMPrefix: "chime", Issues: []int{90},
	Ops: []Op{
		{Name: "CreateChannel", Kind: Native, Handle: chimeMessaging, Check: chimeChannelCheck},
		{Name: "DescribeChannel", Kind: Native, Handle: chimeMessaging},
		{Name: "ListChannels", Kind: Native, Handle: chimeMessaging},
		{Name: "DeleteChannel", Kind: Native, Handle: chimeMessaging},
		{Name: "CreateChannelMembership", Kind: Native, Handle: chimeMessaging, Check: chimeChannelCheck},
		{Name: "DescribeChannelMembership", Kind: Native, Handle: chimeMessaging, Check: chimeChannelCheck},
		{Name: "ListChannelMemberships", Kind: Native, Handle: chimeMessaging, Check: chimeChannelCheck},
		{Name: "DeleteChannelMembership", Kind: Native, Handle: chimeMessaging, Check: chimeChannelCheck},
	},
	Bounds: []string{
		"Channels and their memberships are records: no message is sent, stored or delivered, no websocket messaging session or push notification exists, and no channel flow runs. Messages, moderators, bans, channel flows, sub-channels, read markers, preferences, streaming configurations, UpdateChannel, expiration settings, SearchChannels and the per-user listings return UnknownOperationException with HTTP 501. The API answers only in us-east-1 and eu-central-1, the Regions with a messaging-chime endpoint on the endpoints page; requests signed for other Regions are refused.",
		"Every operation needs an x-amz-chime-bearer that is an AppInstanceUser (stored by chime-sdk-identity) of the channel's app instance; bots are not served, and any other bearer answers ForbiddenException with HTTP 403 (which modeled error AWS uses for this was not found on a readable page). IAM is evaluated on the bearer ARN and, when the request names one, on the channel ARN, as the service authorization reference lists, before anything is read; an IAM denial answers ForbiddenException with HTTP 403.",
		"CreateChannel refuses Tags, ElasticChannelConfiguration, ExpirationSettings and ModeratorArns, and every membership operation refuses SubChannelId, with BadRequestException. Mode defaults to UNRESTRICTED and Privacy to PUBLIC; MemberArns join as DEFAULT members invited by the bearer, a repeated ClientRequestToken within 24 hours returns the same channel when the parameters match and BadRequestException otherwise (a simulator choice), and a ChannelId already used in the app instance answers ConflictException. The AppInstanceUser that creates a channel is its only moderator (a simulator choice: the rule was not found on a readable page, and moderator operations are not served); deleting that user leaves the channel without a moderator, and a user created again with the same ID does not regain the role. As the Mode documentation states, only moderators add members to a RESTRICTED channel and moderators or members to an UNRESTRICTED one; only moderators create HIDDEN memberships. Deleting a channel is left to its moderator, and removing a membership to the member itself or the moderator (simulator choices). Adding an existing member answers ConflictException (a simulator choice).",
		"A PRIVATE channel, its memberships and its details are visible to its moderator and members only; anyone else gets the same answer as for a missing channel, so its existence is not disclosed. ListChannels returns PUBLIC channels, and Privacy PRIVATE answers ForbiddenException because only an AppInstanceAdmin may list private channels and no admin is served. ListChannelMemberships returns DEFAULT members unless Type is HIDDEN. A channel holds at most 10,000 memberships (the documented quota, ResourceLimitExceededException); the documented 10,000,000 channels per app instance are not counted. Lists page by creation order with a default page of 50 (a simulator choice inside the documented 1 to 50 range). A missing channel answers BadRequestException where the operation models no NotFoundException, and NotFoundException where it does. DeleteChannel removes the channel and its memberships at once; DeleteAppInstanceUser removes the user's memberships, and a channel whose creator was deleted keeps CreatedBy without a name.",
	},
}

// workMail serves Amazon WorkMail organizations, their users and the mailbox
// metadata of those users, and the access and impersonation configuration
// organizations own, as stored records. No mail service runs: nothing is
// received, stored, sent or delivered, and no group or resource exists.
var workMail = &Service{
	Model: "workmail", Title: "Amazon WorkMail", IAMPrefix: "workmail", Issues: []int{100},
	Resources: []*Resource{
		{Kind: "organization", Shape: "DescribeOrganizationResponse", Summary: "OrganizationSummary", ID: "hex:32:m-", Unique: true, Limit: 5, Cascade: true,
			ARN: "arn:{partition}:workmail:{region}:{account}:organization/{id}", ARNMember: "ARN", IDMember: "OrganizationId", NameMember: "Alias",
			Aliases:      map[string]string{"EnableInteroperability": "InteroperabilityEnabled"},
			InitDocument: workMailOrganizationDomain,
			Generate:     map[string]any{"State": "Active", "InteroperabilityEnabled": false, "CompletedDate": "$now"}},
		{Kind: "impersonationRole", Shape: "GetImpersonationRoleResponse", Summary: "ImpersonationRole", ID: "alnum:20", Limit: 30, Parent: "organization", ParentMember: "OrganizationId",
			ARN: "arn:{partition}:workmail:{region}:{account}:organization/{parent}/impersonation-role/{id}", IDMember: "ImpersonationRoleId",
			Generate: map[string]any{"DateCreated": "$now", "DateModified": "$now"}},
		{Kind: "mobileDeviceAccessRule", Shape: "MobileDeviceAccessRule", ID: "alnum:20", Limit: 10, Parent: "organization", ParentMember: "OrganizationId", Unique: true,
			ARN: "arn:{partition}:workmail:{region}:{account}:organization/{parent}/mobile-device-access-rule/{id}", IDMember: "MobileDeviceAccessRuleId", NameMember: "Name",
			Generate: map[string]any{"DateCreated": "$now", "DateModified": "$now"}},
		{Kind: "accessControlRule", Shape: "AccessControlRule", ID: "name", Unique: true, Limit: 10, Parent: "organization", ParentMember: "OrganizationId",
			ARN: "arn:{partition}:workmail:{region}:{account}:organization/{parent}/access-control-rule/{name}", NameMember: "Name",
			Generate: map[string]any{"DateCreated": "$now", "DateModified": "$now"}},
		{Kind: "availabilityConfiguration", Shape: "AvailabilityConfiguration", ID: "name", Unique: true, Limit: 10, Parent: "organization", ParentMember: "OrganizationId",
			ARN: "arn:{partition}:workmail:{region}:{account}:organization/{parent}/availability-configuration/{name}", NameMember: "DomainName",
			Generate: map[string]any{"DateCreated": "$now", "DateModified": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateOrganization", Kind: Create, Resource: "organization", Check: workMailOrganization},
		{Name: "DescribeOrganization", Kind: Read, Resource: "organization", Lookup: "OrganizationId"},
		{Name: "ListOrganizations", Kind: List, Resource: "organization"},
		{Name: "DeleteOrganization", Kind: Delete, Resource: "organization", Lookup: "OrganizationId", Set: map[string]any{"State": "Deleted"}, CheckDelete: workMailDeleteUsers,
			Accept: []string{"ClientToken", "DeleteDirectory", "ForceDelete", "DeleteIdentityCenterApplication"}},
		{Name: "CreateImpersonationRole", Kind: Create, Resource: "impersonationRole", Parent: "OrganizationId"},
		{Name: "GetImpersonationRole", Kind: Read, Resource: "impersonationRole", Parent: "OrganizationId", Lookup: "ImpersonationRoleId"},
		{Name: "ListImpersonationRoles", Kind: List, Resource: "impersonationRole", Parent: "OrganizationId"},
		{Name: "UpdateImpersonationRole", Kind: Update, Resource: "impersonationRole", Parent: "OrganizationId", Lookup: "ImpersonationRoleId", Touch: []string{"DateModified"},
			Fields: []string{"Name", "Type", "Description", "Rules"}},
		{Name: "DeleteImpersonationRole", Kind: Delete, Resource: "impersonationRole", Parent: "OrganizationId", Lookup: "ImpersonationRoleId"},
		{Name: "CreateMobileDeviceAccessRule", Kind: Create, Resource: "mobileDeviceAccessRule", Parent: "OrganizationId"},
		{Name: "ListMobileDeviceAccessRules", Kind: List, Resource: "mobileDeviceAccessRule", Parent: "OrganizationId"},
		{Name: "UpdateMobileDeviceAccessRule", Kind: Update, Resource: "mobileDeviceAccessRule", Parent: "OrganizationId", Lookup: "MobileDeviceAccessRuleId", Touch: []string{"DateModified"},
			Fields: []string{"Name", "Description", "Effect", "DeviceTypes", "NotDeviceTypes", "DeviceModels", "NotDeviceModels", "DeviceOperatingSystems", "NotDeviceOperatingSystems",
				"DeviceUserAgents", "NotDeviceUserAgents"}},
		{Name: "DeleteMobileDeviceAccessRule", Kind: Delete, Resource: "mobileDeviceAccessRule", Parent: "OrganizationId", Lookup: "MobileDeviceAccessRuleId"},
		{Name: "PutAccessControlRule", Kind: Put, Resource: "accessControlRule", Parent: "OrganizationId", Lookup: "Name", Touch: []string{"DateModified"}, Check: workMailAccessRule},
		{Name: "ListAccessControlRules", Kind: List, Resource: "accessControlRule", Parent: "OrganizationId"},
		{Name: "DeleteAccessControlRule", Kind: Delete, Resource: "accessControlRule", Parent: "OrganizationId", Lookup: "Name"},
		{Name: "CreateAvailabilityConfiguration", Kind: Create, Resource: "availabilityConfiguration", Parent: "OrganizationId", Check: workMailAvailability},
		{Name: "ListAvailabilityConfigurations", Kind: List, Resource: "availabilityConfiguration", Parent: "OrganizationId"},
		{Name: "UpdateAvailabilityConfiguration", Kind: Update, Resource: "availabilityConfiguration", Parent: "OrganizationId", Lookup: "DomainName", Touch: []string{"DateModified"},
			Fields: []string{"LambdaProvider", "ProviderType"}, Check: workMailAvailability},
		{Name: "DeleteAvailabilityConfiguration", Kind: Delete, Resource: "availabilityConfiguration", Parent: "OrganizationId", Lookup: "DomainName"},
		{Name: "CreateUser", Kind: Native, Handle: workMailUser, Check: workMailUserCheck},
		{Name: "DescribeUser", Kind: Native, Handle: workMailUser, Check: workMailUserCheck},
		{Name: "ListUsers", Kind: Native, Handle: workMailUser},
		{Name: "UpdateUser", Kind: Native, Handle: workMailUser, Check: workMailUserCheck},
		{Name: "DeleteUser", Kind: Native, Handle: workMailUser, Check: workMailUserCheck},
		{Name: "RegisterToWorkMail", Kind: Native, Handle: workMailUser, Check: workMailUserCheck},
		{Name: "DeregisterFromWorkMail", Kind: Native, Handle: workMailUser, Check: workMailUserCheck},
		{Name: "GetMailboxDetails", Kind: Native, Handle: workMailUser, Check: workMailUserCheck},
		{Name: "UpdateMailboxQuota", Kind: Native, Handle: workMailUser, Check: workMailUserCheck},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceARN", Check: workMailOrganizationARN},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceARN", Check: workMailOrganizationARN},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceARN", Check: workMailOrganizationARN},
	},
	Bounds: []string{
		"Organizations, users, mailbox metadata, impersonation roles, mobile device access rules, access control rules and availability configurations are stored records: no mail is received, stored, sent or delivered, no SMTP, IMAP, EWS or ActiveSync endpoint exists, and rules are stored without being evaluated. Groups, resources, aliases, mailbox permissions and exports, delegates, mail domains, retention policies, passwords and personal access tokens, identity provider and Identity Center configuration, the effect and test operations and every other official operation return UnknownOperationException with HTTP 501.",
		"A new organization is Active at once, with CompletedDate set to its creation time, and reports DefaultMailDomain <alias in lower case>.awsapps.com, the documented form of the free test domain; the time AWS takes to reach Active is not documented, and no other mail domain can be added. It reports no DirectoryId, DirectoryType or MigrationAdmin: an organization uses the simulator's user table, not the directories of AWS Directory Service. An organization stored by an earlier release stays in state Creating, as stored, and its users cannot be managed (OrganizationStateException). CreateOrganization refuses DirectoryId, Domains and KmsKeyArn, which name a directory, mail domains or a key that would have to exist; Alias is the unique organization name and must be runs of letters and digits joined by single hyphens, not starting with d- (the model's OrganizationName pattern, checked by hand because its lookahead does not compile in Go; the pattern has no end anchor, and the simulator requires the whole alias to match, which was not verified against AWS); EnableInteroperability is stored as InteroperabilityEnabled. DeleteOrganization returns state Deleted, accepts but ignores DeleteDirectory, ForceDelete and DeleteIdentityCenterApplication, and deletes everything the organization owns, a cascade the official operation does not document. At most 5 organizations per Region exist as a simulator limit.",
		"Impersonation roles, mobile device access rules, access control rules and availability configurations are scoped to an organization; 30 roles, 10 mobile device access rules, 10 access control rules and 10 availability configurations per organization are simulator limits. Mobile device access rule names are unique per organization; PutAccessControlRule replaces a rule of the same name as documented. The user IDs, impersonation role IDs, Lambda ARN and domain name that rules and configurations mention are stored without being resolved.",
		"Availability configurations accept only a LambdaProvider: the EwsProvider carries an Exchange user name and password and is refused, so no password is stored. They report ProviderType LAMBDA. The organization, role, rule and configuration ID forms (m-, 20 character IDs) are inferred, and the child ARNs used for IAM evaluation are not defined by AWS.",
		"Tags apply to organizations only, by ARN (arn:aws:workmail:region:account:organization/id); the ARNs of the stored child records are refused.",
		"Users: CreateUser, DescribeUser, ListUsers, UpdateUser, DeleteUser, RegisterToWorkMail, DeregisterFromWorkMail, GetMailboxDetails and UpdateMailboxQuota authorize their own workmail action on the organization ARN, the only resource the service authorization reference lists for them, before anything is read; then the organization must exist in the Region (OrganizationNotFoundException) and be Active (OrganizationStateException). A new user has a UUID UserId, state DISABLED and role USER unless Role is given. Names are unique per organization, compared exactly (NameAvailabilityException). Password, a non-empty IdentityProviderUserId, the SYSTEM_USER and RESOURCE roles and control characters in stored text are refused with InvalidParameterException: no password is stored and no IAM Identity Center exists. Users are looked up by UserId, by user name (exactly) or by email address (case-insensitively). At most 1,000 users exist per organization, the documented default quota (InvalidParameterException beyond it).",
		"RegisterToWorkMail enables a DISABLED user with an address on the organization's mail domain (MailDomainNotFoundException otherwise) that no other user holds (EmailAddressInUseException); domains and addresses are compared case-insensitively, a simulator choice since the reference states no rule; an ENABLED user is refused with EntityAlreadyRegisteredException and nothing changes. It sets EnabledDate and MailboxProvisionedDate and clears the disable dates. DeregisterFromWorkMail disables an ENABLED user (EntityStateException otherwise), sets DisabledDate and MailboxDeprovisionedDate and releases the address. DeleteUser requires DISABLED (EntityStateException) and removes the user; deleting a user that does not exist changes nothing, because the operation declares no not-found error. Deleting the organization deletes its users. The 30-day mailbox retention after a disable or delete has nothing to retain: no mail is stored.",
		"GetMailboxDetails reports MailboxSize 0 MB, since no mail is stored, and MailboxQuota, 51,200 MB (the documented 50 GB maximum mailbox size) until UpdateMailboxQuota changes it to 1 to 51,200 MB; both require an ENABLED user (EntityNotFoundException and EntityStateException, as the operations declare). ListUsers returns users in creation order, at most MaxResults and 100 without it (the simulator's choice), with a NextToken bound to the organization, Region and filters; the prefix filters compare case-sensitively and IdentityProviderUserIdPrefix matches no user. AWS ends support for WorkMail on March 31, 2027 and stopped accepting new customers on April 30, 2026 (Amazon WorkMail end of support); the simulator does not enforce either date.",
	},
}

// workMailOrganization refuses the members of an organization that name a
// directory, mail domains or a key: an organization here uses none of them.
func workMailOrganization(input map[string]any) error {
	for _, member := range []string{"DirectoryId", "Domains", "KmsKeyArn"} {
		if _, ok := input[member]; ok {
			return Failure("InvalidParameterException", member+" is not supported: an organization uses no directory of AWS Directory Service, no mail domain and no key.")
		}
	}
	// The model's OrganizationName pattern has a lookahead that RE2 cannot
	// compile, so the alias is checked here: runs of letters and digits joined
	// by single hyphens, not starting with "d-".
	if alias, ok := input["Alias"].(string); ok && (!workMailAliasPattern.MatchString(alias) || strings.HasPrefix(alias, "d-")) {
		return Failure("InvalidParameterException", "Alias must be letters and digits joined by single hyphens and must not start with d-.")
	}
	return nil
}

// workMailAvailability keeps availability configurations to the Lambda
// provider and records its provider type.
func workMailAvailability(input map[string]any) error {
	if _, ok := input["EwsProvider"]; ok {
		return Failure("InvalidParameterException", "EwsProvider is not supported: the simulator never stores an Exchange password.")
	}
	if _, ok := input["LambdaProvider"]; !ok {
		return Failure("InvalidParameterException", "The request must contain exactly one provider definition, here a LambdaProvider.")
	}
	input["ProviderType"] = "LAMBDA"
	return nil
}

var (
	workMailAliasPattern        = regexp.MustCompile(`^[0-9A-Za-z]+(-[0-9A-Za-z]+)*$`)
	workMailOrganizationPattern = regexp.MustCompile(`^arn:[a-z-]+:workmail:[a-z0-9-]*:[0-9]{12}:organization/[^/]+$`)
	workMailActions             = []string{"ActiveSync", "AutoDiscover", "EWS", "IMAP", "SMTP", "WindowsOutlook", "WebMail"}
)

// workMailAccessRule applies the documented value rules of an access control
// rule: IPv4 CIDR ranges and the known access protocol actions.
func workMailAccessRule(input map[string]any) error {
	for _, member := range []string{"IpRanges", "NotIpRanges"} {
		ranges, _ := input[member].([]any)
		for _, value := range ranges {
			prefix, err := netip.ParsePrefix(bizText(value))
			if err != nil || !prefix.Addr().Is4() {
				return Failure("InvalidParameterException", member+" must hold IPv4 CIDR ranges such as 192.0.2.0/24.")
			}
		}
	}
	for _, member := range []string{"Actions", "NotActions"} {
		actions, _ := input[member].([]any)
		for _, value := range actions {
			if !slices.Contains(workMailActions, bizText(value)) {
				return Failure("InvalidParameterException", member+" values are "+strings.Join(workMailActions, ", ")+".")
			}
		}
	}
	return nil
}

// workMailOrganizationARN limits tagging to the organization ARN.
func workMailOrganizationARN(input map[string]any) error {
	if !workMailOrganizationPattern.MatchString(bizText(input["ResourceARN"])) {
		return invalid("Only the ARN of an organization can be tagged.")
	}
	return nil
}

// rePostPrivate serves AWS re:Post Private spaces and their channels as stored
// records. No site, domain, identity configuration or question exists.
var rePostPrivate = &Service{
	Model: "repostspace", Title: "AWS re:Post Private", IAMPrefix: "repostspace", Issues: []int{121},
	Resources: []*Resource{
		{Kind: "space", Shape: "GetSpaceOutput", Summary: "SpaceData", ID: "uuid", Unique: true, Limit: 3, Cascade: true, TagOnCreate: "TagResource",
			ARN: "arn:{partition}:repostspace:{region}:{account}:space/{id}", ARNMember: "arn", IDMember: "spaceId", NameMember: "name",
			Aliases:  map[string]string{"roleArn": "customerRoleArn"},
			Generate: map[string]any{"createDateTime": "$now", "status": "CREATING", "configurationStatus": "UNCONFIGURED", "userCount": 0, "contentSize": 0}},
		{Kind: "channel", Shape: "GetChannelOutput", Summary: "ChannelData", ID: "alnum:24", Unique: true, Limit: 20, Parent: "space", ParentMember: "spaceId",
			ARN: "arn:{partition}:repostspace:{region}:{account}:space/{parent}/channel/{id}", IDMember: "channelId", NameMember: "channelName",
			Generate: map[string]any{"spaceId": "$parentId", "createDateTime": "$now", "channelStatus": "CREATED", "userCount": 0, "groupCount": 0}},
	},
	Ops: []Op{
		{Name: "CreateSpace", Kind: Create, Resource: "space", Accept: []string{"subdomain"}, PassRoles: []string{"roleArn"}},
		{Name: "GetSpace", Kind: Read, Resource: "space", Lookup: "spaceId"},
		{Name: "ListSpaces", Kind: List, Resource: "space"},
		{Name: "UpdateSpace", Kind: Update, Resource: "space", Lookup: "spaceId", Fields: []string{"description", "tier", "roleArn", "supportedEmailDomains"}, PassRoles: []string{"roleArn"}},
		{Name: "DeleteSpace", Kind: Delete, Resource: "space", Lookup: "spaceId"},
		{Name: "CreateChannel", Kind: Create, Resource: "channel", Parent: "spaceId", AuthorizeParent: true},
		{Name: "GetChannel", Kind: Read, Resource: "channel", Parent: "spaceId", Lookup: "channelId", AuthorizeParent: true},
		{Name: "ListChannels", Kind: List, Resource: "channel", Parent: "spaceId", AuthorizeParent: true},
		{Name: "UpdateChannel", Kind: Update, Resource: "channel", Parent: "spaceId", Lookup: "channelId", Fields: []string{"channelName", "channelDescription"}, AuthorizeParent: true},
		{Name: "RegisterAdmin", Kind: Update, Resource: "space", Lookup: "spaceId", Check: rePostCheckAdmin, Handle: rePostAdministrator},
		{Name: "DeregisterAdmin", Kind: Update, Resource: "space", Lookup: "spaceId", Check: rePostCheckAdmin, Handle: rePostAdministrator},
		{Name: "BatchAddRole", Kind: Update, Resource: "space", Lookup: "spaceId", Check: rePostCheckAccessors, Handle: rePostBatchRole},
		{Name: "BatchRemoveRole", Kind: Update, Resource: "space", Lookup: "spaceId", Check: rePostCheckAccessors, Handle: rePostBatchRole},
		{Name: "BatchAddChannelRoleToAccessors", Kind: Update, Resource: "channel", Parent: "spaceId", Lookup: "channelId", AuthorizeParent: true, Check: rePostCheckAccessors, Handle: rePostBatchRole},
		{Name: "BatchRemoveChannelRoleFromAccessors", Kind: Update, Resource: "channel", Parent: "spaceId", Lookup: "channelId", AuthorizeParent: true, Check: rePostCheckAccessors, Handle: rePostBatchRole},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: rePostSpaceARN},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn", Check: rePostSpaceARN},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn", Check: rePostSpaceARN},
	},
	Bounds: []string{
		"Spaces and channels are stored records: no private re:Post site, vanity or random domain, sign-in, IAM Identity Center application, question or answer exists, and a space never leaves status CREATING with configurationStatus UNCONFIGURED, as the other provisioned records of this catalog do. A space reports no vanityDomain, randomDomain, vanityDomainStatus, clientId, identityStoreId, applicationArn or storageLimit. SendInvites returns UnknownOperationException with HTTP 501: it sends email, and the simulator sends none, stores no invitation and reports no delivery.",
		"RegisterAdmin, DeregisterAdmin, BatchAddRole, BatchRemoveRole, BatchAddChannelRoleToAccessors and BatchRemoveChannelRoleFromAccessors store records and nothing else. Administrators are listed in the space's userAdmins (a list, at most 100), space roles in roles and channel roles in channelRoles (maps keyed by accessor identifier, at most 1000 accessors per space or channel). One space or channel record holds at most 64 KiB, so with identifiers of 47 characters, the longest that the model of the Identity Store allows, about 900 accessors with one role each fit; a call that would exceed either limit is refused as a whole. An administrator or accessor identifier is 1 to 128 characters without white space or control characters and not . or .., which are simulator limits because the model gives no length. The simulator has no identity store, so it cannot tell a user from a group: every administrator is reported in userAdmins, groupAdmins is never reported, userCount stays 0 on spaces, and userCount and groupCount stay 0 on channels, which report them only through ListChannels (ChannelData); they are not derived from roles or channelRoles. Registering an administrator does not grant the ADMINISTRATOR role and no stored role changes what a caller may do: the accessor identifiers are IAM Identity Center IDs that no local identity maps to, so no membership boundary is demonstrated by these records. The administrator guide adds only members of the private re:Post to its channels and takes a user who is removed from it out of every channel; the simulator does neither, because no operation tells it who is a member. The boundary that is enforced is IAM evaluation of the calling principal against the space ARN, the only resource type of the service authorization reference, for the channel operations too, after which a channel must belong to the space in the path.",
		"The model defines BatchError (accessorId, error, message) but lists no error code values, and the simulator cannot resolve accessor IDs, so the batch operations report no per-accessor error: every requested identifier, including one that no identity resolves, is returned as updated, the errors list is empty, and granting a role already held or removing one not held succeeds. Exceeding the accessor limit refuses the whole call and changes nothing. Registering an administrator twice and deregistering one that is not registered succeed. These cases are unverified against the service. The operations are accepted while a space is still CREATING, which the official documentation neither allows nor forbids. A concurrent change to the same space or channel record refuses the call and changes nothing, with ValidationException, because the model declares no ConflictException for these operations. Roles and administrators belong to the space or channel record: they survive a restart, stay inside their Region and are deleted with the space.",
		"CreateSpace validates the subdomain against the official shape but does not store it, because no domain exists to hold it; userKMSKey, the IAM role (reported as customerRoleArn) and supportedEmailDomains are stored without being resolved or used. A caller who sends roleArn to CreateSpace or UpdateSpace needs iam:PassRole on it, and one who sends tags to CreateSpace needs repostspace:TagResource. Space names are unique per Region as the official documentation states, channel names are unique per space, at most 3 spaces exist per Region, the official quota, and at most 20 channels per space, a simulator limit. Channels report status CREATED, and there is no DeleteChannel operation, so deleting a space deletes its channels, a cascade the official operation does not document.",
		"Tags apply to spaces only, by ARN (arn:aws:repostspace:region:account:space/id); a channel ARN is refused, because AWS defines no ARN for channels.",
	},
}

var rePostSpacePattern = regexp.MustCompile(`^arn:[a-z-]+:repostspace:[a-z0-9-]*:[0-9]{12}:space/[^/]+$`)

// rePostSpaceARN limits tagging to the space ARN, the only taggable resource.
func rePostSpaceARN(input map[string]any) error {
	if !rePostSpacePattern.MatchString(bizText(input["resourceArn"])) {
		return invalid("Only the ARN of a space can be tagged.")
	}
	return nil
}
