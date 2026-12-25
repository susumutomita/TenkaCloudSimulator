package catalog

import "strings"

// Reviewed bounded specifications for analytics services. Unless a service's
// Bounds say otherwise, each binds only official operations whose effect is
// configuration metadata: no query, crawl, job run, record, shard, search
// cluster or data movement is executed.

var athena = &Service{
	Model: "athena", Title: "Amazon Athena", IAMPrefix: "athena", Issues: []int{61},
	Resources: []*Resource{
		{Kind: "workGroup", Shape: "WorkGroup", Summary: "WorkGroupSummary", ID: "name",
			ARN:        "arn:{partition}:athena:{region}:{account}:workgroup/{name}",
			NameMember: "Name", Unique: true, Limit: 1000,
			Generate: map[string]any{"State": "ENABLED", "CreationTime": "$now"}},
		{Kind: "dataCatalog", Shape: "DataCatalog", Summary: "DataCatalogSummary", ID: "name",
			ARN:        "arn:{partition}:athena:{region}:{account}:datacatalog/{name}",
			NameMember: "Name", Unique: true, Limit: 50,
			Generate: map[string]any{"CatalogName": "$name"}},
	},
	Ops: []Op{
		{Name: "CreateWorkGroup", Kind: Create, Resource: "workGroup", Check: athenaWorkGroupCheck},
		{Name: "GetWorkGroup", Kind: Read, Resource: "workGroup", Lookup: "WorkGroup"},
		{Name: "ListWorkGroups", Kind: List, Resource: "workGroup"},
		{Name: "UpdateWorkGroup", Kind: Update, Resource: "workGroup", Lookup: "WorkGroup", Fields: []string{"Description", "State"}},
		{Name: "DeleteWorkGroup", Kind: Delete, Resource: "workGroup", Lookup: "WorkGroup", Accept: []string{"RecursiveDeleteOption"}, CheckInUse: athenaWorkGroupInUse},
		{Name: "StartQueryExecution", Kind: Native, Handle: athenaOperation((*request).athenaStart)},
		{Name: "GetQueryExecution", Kind: Native, Handle: athenaOperation((*request).athenaGet)},
		{Name: "StopQueryExecution", Kind: Native, Handle: athenaOperation((*request).athenaStop)},
		{Name: "GetQueryResults", Kind: Native, Handle: athenaOperation((*request).athenaResults)},
		{Name: "ListQueryExecutions", Kind: Native, Handle: athenaOperation((*request).athenaList)},
		{Name: "CreateDataCatalog", Kind: Create, Resource: "dataCatalog", Check: athenaCatalogType},
		{Name: "GetDataCatalog", Kind: Read, Resource: "dataCatalog", Lookup: "Name"},
		{Name: "ListDataCatalogs", Kind: List, Resource: "dataCatalog"},
		{Name: "UpdateDataCatalog", Kind: Update, Resource: "dataCatalog", Lookup: "Name", Fields: []string{"Type", "Description", "Parameters"}, Check: athenaCatalogType},
		{Name: "DeleteDataCatalog", Kind: Delete, Resource: "dataCatalog", Lookup: "Name", Accept: []string{"DeleteCatalogOnly"}},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceARN"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceARN"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceARN"},
	},
	Bounds: []string{
		"StartQueryExecution, GetQueryExecution, StopQueryExecution, GetQueryResults and ListQueryExecutions run SELECT statements against one built-in table, SimulatorLocal.demo.sales (order_id integer, product varchar, region varchar, quantity integer; 12 sample rows bundled with the simulator), evaluated by the embedded SQLite. No Athena engine, Glue, S3, Lambda or registered data catalog is used, and the built-in catalog is not a data catalog resource: ListDataCatalogs does not return it. Calculations, sessions, notebooks, named queries, prepared statements, capacity reservations, BatchGetQueryExecution, GetQueryRuntimeStatistics and every other official operation return UnknownOperationException with HTTP 501.",
		"Supported SQL: SELECT * or column names FROM the table (qualified, or resolved through QueryExecutionContext; the defaults AwsDataCatalog and default are not queryable), WHERE with =, <>, !=, <, <=, >, >= between a column and a literal of its type joined by AND, OR and parentheses nested up to 32 deep, ORDER BY columns with ASC or DESC, LIMIT, one trailing semicolon. Everything else, an unknown column, another catalog or database, a QueryExecutionContext.Catalog with a control character other than tab or with U+FFFE or U+FFFF (the model pattern), and a statement over 16,384 bytes, with more than 100 WHERE conditions or with more than 100 columns in the select list or ORDER BY (simulator limits) is refused with InvalidRequestException and stores nothing. A table other than sales in SimulatorLocal.demo is stored as an execution that ends FAILED with AthenaError category 2 and type 1110; no other failure exists.",
		"A query runs only in an existing ENABLED workgroup of the Region whose ManagedQueryResultsConfiguration is enabled without EncryptionConfiguration; an omitted WorkGroup means primary, which is not pre-created. A workgroup without an output location is refused with InvalidRequestException (No output location provided), and so are a workgroup with an S3 OutputLocation, a workgroup with any other setting that would change a query (BytesScannedCutoffPerQuery, EngineVersion, PublishCloudWatchMetricsEnabled or RequesterPaysEnabled set to true and the like), and the request members ResultConfiguration, ExecutionParameters, EngineConfiguration and an enabled ResultReuseByAgeConfiguration. A KMS key named for managed results is stored without contacting KMS.",
		"An execution is QUEUED for 1 second and RUNNING for 1 second, then SUCCEEDED or FAILED; these timings are simulator choices and the state is computed from the stored submission time on every read, with no background work. StopQueryExecution turns a QUEUED or RUNNING execution CANCELLED and discards its result; on a finished execution it changes nothing and succeeds (the answer of AWS in that case was not verified). Statistics, EngineVersion, SubstatementType and ResultConfiguration are not returned.",
		"GetQueryResults answers only for a SUCCEEDED execution, for 24 hours after its completion as documented for managed query results. The first row holds the column names (how Athena answers a SELECT; the pages read for this contract do not state it), ColumnInfo carries Name, Label, Type and Nullable UNKNOWN only, UpdateCount is 0, DATA_MANIFEST is refused and a request without MaxResults uses the maximum page size of 1,000 rows, as the code sample of the user guide page Start query execution says.",
		"Executions leave the history 45 days after submission, the documented query history; they are then unknown to every operation and deleted by the next StartQueryExecution of the Region. ListQueryExecutions returns the newest first, 50 per page without MaxResults and for MaxResults 0 (simulator choices). A Region keeps at most 1,000 executions (a simulator limit) and runs at most the documented Active DML queries quota at once (200 in us-east-1, 150 in us-west-2, ap-northeast-1 and eu-west-1, the Regions the simulator serves); beyond either, StartQueryExecution answers TooManyRequestsException.",
		"A ClientRequestToken returns the original QueryExecutionId for identical parameters as long as that execution is in the history (the window of AWS is not documented) and InvalidRequestException for different ones, without naming the original execution. Each of the five operations is authorized as athena:<Operation> on the workgroup ARN, the only resource the service authorization reference lists; an unknown QueryExecutionId is reported only to a caller allowed on workgroup/*.",
		"Up to 1,000 workgroups per Region, the documented quota. The default primary workgroup and AwsDataCatalog are not pre-created, and a workgroup named primary is an ordinary one that can be deleted. UpdateWorkGroup changes only Description and State; ConfigurationUpdates is refused, so managed query results are chosen at CreateWorkGroup, which refuses ResultConfiguration.OutputLocation beside them. DeleteWorkGroup refuses a workgroup that has executions in its history unless RecursiveDeleteOption is true, and then deletes them with it. Workgroups hold no named queries, prepared statements or notebooks.",
		"FEDERATED data catalogs are refused because they provision connectors; Lambda, Glue and Hive catalog parameters are stored without contacting the named functions or metastores.",
	},
}

// athenaCatalogType refuses federated catalogs, whose creation provisions a
// Glue connection and a Lambda connector stack the simulator does not run.
func athenaCatalogType(input map[string]any) error {
	if input["Type"] == "FEDERATED" {
		return Failure("InvalidRequestException", "FEDERATED data catalogs provision connectors, which the simulator does not run.")
	}
	return nil
}

var glue = &Service{
	Model: "glue", Title: "AWS Glue", IAMPrefix: "glue", Issues: []int{70},
	AccountMembers: []string{"CatalogId"},
	Resources: []*Resource{
		{Kind: "database", Shape: "Database", ID: "name", ARN: "arn:{partition}:glue:{region}:{account}:database/{name}",
			NameMember: "Name", Unique: true, Limit: 100, Cascade: true,
			Generate: map[string]any{"CreateTime": "$now", "CatalogId": "$account"}},
		{Kind: "table", Shape: "Table", Parent: "database", ParentMember: "DatabaseName", ID: "name",
			ARN:        "arn:{partition}:glue:{region}:{account}:table/{parent}/{name}",
			NameMember: "Name", Unique: true, Limit: 200,
			Generate: map[string]any{"DatabaseName": "$parentName", "CatalogId": "$account", "CreateTime": "$now", "UpdateTime": "$now", "IsRegisteredWithLakeFormation": false}},
		{Kind: "job", Shape: "Job", ID: "name", ARN: "arn:{partition}:glue:{region}:{account}:job/{name}",
			NameMember: "Name", Unique: true, Limit: 100,
			Generate: map[string]any{"CreatedOn": "$now", "LastModifiedOn": "$now", "JobName": "$name"}},
		{Kind: "crawler", Shape: "Crawler", ID: "name", ARN: "arn:{partition}:glue:{region}:{account}:crawler/{name}",
			NameMember: "Name", Unique: true, Limit: 100,
			Generate: map[string]any{"State": "READY", "CreationTime": "$now", "LastUpdated": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateDatabase", Kind: Create, Resource: "database", From: "DatabaseInput", Check: glueDatabase, Record: lakeFormationCreating},
		{Name: "GetDatabase", Kind: Read, Resource: "database", Lookup: "Name"},
		{Name: "GetDatabases", Kind: List, Resource: "database"},
		{Name: "UpdateDatabase", Kind: Update, Resource: "database", Lookup: "Name", From: "DatabaseInput",
			Fields: []string{"Description", "LocationUri", "Parameters"}, Check: glueDatabase},
		{Name: "DeleteDatabase", Kind: Delete, Resource: "database", Lookup: "Name"},
		{Name: "CreateTable", Kind: Create, Resource: "table", Parent: "DatabaseName", From: "TableInput", Check: glueTable, Record: lakeFormationCreating},
		{Name: "GetTable", Kind: Read, Resource: "table", Parent: "DatabaseName", Lookup: "Name", Guard: lakeFormationDescribe},
		{Name: "GetTables", Kind: List, Resource: "table", Parent: "DatabaseName"},
		{Name: "UpdateTable", Kind: Update, Resource: "table", Parent: "DatabaseName", Lookup: "Name", From: "TableInput",
			Fields: []string{"Description", "Owner", "LastAccessTime", "LastAnalyzedTime", "Retention", "StorageDescriptor", "PartitionKeys", "ViewOriginalText", "ViewExpandedText", "TableType", "Parameters"},
			Touch:  []string{"UpdateTime"}, Accept: []string{"SkipArchive"}, Check: glueTable},
		{Name: "DeleteTable", Kind: Delete, Resource: "table", Parent: "DatabaseName", Lookup: "Name"},
		{Name: "CreateJob", Kind: Create, Resource: "job", Check: glueJob},
		{Name: "GetJob", Kind: Read, Resource: "job", Lookup: "JobName"},
		{Name: "ListJobs", Kind: List, Resource: "job", ListValue: "Name"},
		{Name: "GetJobs", Kind: List, Resource: "job"},
		{Name: "UpdateJob", Kind: Update, Resource: "job", Lookup: "JobName", From: "JobUpdate", Touch: []string{"LastModifiedOn"},
			Fields: []string{"JobMode", "JobRunQueuingEnabled", "Description", "LogUri", "Role", "ExecutionProperty", "Command", "DefaultArguments", "NonOverridableArguments", "Connections", "MaxRetries", "AllocatedCapacity", "Timeout", "MaxCapacity", "WorkerType", "NumberOfWorkers", "SecurityConfiguration", "NotificationProperty", "GlueVersion", "CodeGenConfigurationNodes", "ExecutionClass", "MaintenanceWindow"},
			Check:  glueJob},
		{Name: "DeleteJob", Kind: Delete, Resource: "job", Lookup: "JobName"},
		{Name: "StartJobRun", Kind: Native, Handle: glueStartJobRun, Check: glueRunInput},
		{Name: "GetJobRun", Kind: Native, Handle: glueGetJobRun},
		{Name: "GetJobRuns", Kind: Native, Handle: glueGetJobRuns},
		{Name: "CreateCrawler", Kind: Create, Resource: "crawler", Check: glueCrawler},
		{Name: "GetCrawler", Kind: Read, Resource: "crawler", Lookup: "Name"},
		{Name: "ListCrawlers", Kind: List, Resource: "crawler", ListValue: "Name"},
		{Name: "GetCrawlers", Kind: List, Resource: "crawler"},
		{Name: "UpdateCrawler", Kind: Update, Resource: "crawler", Lookup: "Name", Touch: []string{"LastUpdated"}, Check: glueCrawler,
			Fields: []string{"Role", "DatabaseName", "Description", "Targets", "Classifiers", "TablePrefix", "SchemaChangePolicy", "RecrawlPolicy", "LineageConfiguration", "LakeFormationConfiguration", "Configuration", "CrawlerSecurityConfiguration"}},
		{Name: "DeleteCrawler", Kind: Delete, Resource: "crawler", Lookup: "Name"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "GetTags", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Data Catalog databases and tables, job definitions and crawler definitions are stored metadata: no crawl, schedule, trigger, partition, statistics or data access is performed, and StartCrawler, BatchStopJobRun and every other operation that is not listed return UnknownOperationException with HTTP 501. The one execution is StartJobRun (with GetJobRun and GetJobRuns) for a job with JobMode VISUAL and command glueetl whose CodeGenConfigurationNodes are exactly one S3CsvSource, one ApplyMapping and one S3DirectTarget, linked by node ID as in AWS: Inputs of the ApplyMapping holds the key of the S3CsvSource node in CodeGenConfigurationNodes and Inputs of the S3DirectTarget holds the key of the ApplyMapping node. A node's Name is a label that must not be empty and may repeat.",
		"The run reads one S3 object of the job's Region (s3://bucket/key, no wildcard, at most 1 MiB, at most 10000 data rows, WithHeader true, QuoteChar quote, Separator comma, ctrla, pipe, semicolon or tab), keeps the mapped columns in mapping order and writes one CSV object s3://bucket/prefix/run-<JobRunId>-part-r-00000 with a header row (the object name is a simulator choice). Mapping accepts top-level columns only and the conversions string to string, int to int, long or string, long to long or string; an int is 32 bits, a long 64 bits, an empty cell stays empty, and a column that is not mapped or is Dropped is not written (a ToKey on a Dropped entry is ignored). Every other node, option, compression, format, partitioning, nested path, double or boolean conversion, job connection, security configuration, notification property and non-overridable argument is refused at StartJobRun with InvalidInputException before anything is read.",
		"The run finishes inside the StartJobRun request: GetJobRun reports SUCCEEDED or FAILED at once with ExecutionTime 0, and the STARTING, RUNNING, STOPPING, STOPPED, TIMEOUT, ERROR, WAITING and EXPIRED states never occur. Data problems (missing object, role without trust for glue.amazonaws.com or without s3:GetObject or s3:PutObject, missing column, a value that is not an int or long, ragged rows, a line break inside a field, invalid UTF-8, a bare quote inside an unquoted field, a UTF-8 byte order mark that stays in the first header name, a value with a leading or trailing space that is not an int or long) fail the run with ErrorMessage and write no object. So do an output key that is not printable UTF-8 of at most 1024 bytes, which the S3 API could not read or delete, and a write the object store refuses, such as one over the storage limit; a fault of the storage itself fails StartJobRun with InternalServiceException (HTTP 500) and records no run. Access is checked for the caller with glue:StartJobRun, glue:GetJobRun and glue:GetJobRuns on the job ARN, and CreateJob and UpdateJob (when it sets a Role) need iam:PassRole on the job's role, checked before anything is stored. The run itself reaches S3 only with the job's Role, which must trust glue.amazonaws.com and whose policies must allow s3:GetObject and s3:PutObject; the caller's own S3 permissions are not checked, as in AWS. Bucket policies, KMS and VPC endpoints are not evaluated, and the bucket must be in the job's Region",
		"StartJobRun accepts JobName, Timeout (at most 10080 minutes), WorkerType, NumberOfWorkers, ExecutionClass and JobRunQueuingEnabled false. A run reports the job's Timeout (2880 minutes when neither is set), ExecutionClass (STANDARD by default), WorkerType, NumberOfWorkers, GlueVersion, JobRunQueuingEnabled and, when no worker setting is given, MaxCapacity and AllocatedCapacity unless the request overrides them. They are only recorded: no capacity is allocated, the run cannot time out, nothing is queued and MaxRetries is stored but never used, so a failed run is not retried and Attempt is 0. Arguments, JobRunId, SecurityConfiguration, MaxCapacity, AllocatedCapacity, NotificationProperty, ExecutionRoleSessionPolicy and JobRunQueuingEnabled true are refused on the request. A job keeps at most 1000 runs (ResourceNumberLimitExceededException, a simulator choice), runs older than 365 days (documented retention) are no longer returned and are purged by the next StartJobRun of that job, and deleting a job deletes its runs. GetJobRuns lists newest first, 200 per page by default (a simulator choice) with a NextToken bound to the job and Region, and the run IDs are jr_ followed by 64 hexadecimal digits. ConcurrentRunsExceededException cannot occur because runs do not overlap. The transformation was not compared with a real Glue job: quoting and number formatting of the output follow Go encoding/csv and decimal integers.",
		"GetTable also needs an AWS Lake Formation permission on the table, which IAM_ALLOWED_PRINCIPALS holds unless the Lake Formation settings or a RevokePermissions request took it away; without one it fails with AccessDeniedException. No other Glue operation evaluates Lake Formation permissions, so GetTables still returns the table's metadata.",
		"Names are not folded to lowercase, so database and table names with uppercase letters are refused. Resource links (TargetDatabase, TargetTable), federation, CreateTableDefaultPermissions in DatabaseInput, multi-dialect views, transactions, Iceberg inputs, crawler schedules and job source control are refused.",
		"Updates change only the supplied members instead of replacing the whole definition, renames are refused, and table versions are not kept. Deleting a database deletes its tables. DeleteJob of a missing job fails instead of succeeding.",
		"Referenced roles, S3 locations, scripts, connections, classifiers, security configurations and crawler target databases are stored without checking that they exist; tags are accepted for every stored Glue resource.",
	},
}

// glueNames applies rules the official shapes cannot express for one
// catalog definition: the simulator keeps names exactly as given, so it
// refuses names that Glue would fold, and refuses members that link to
// other accounts, federated sources or Lake Formation authority.
func glueNames(definition map[string]any, refused ...string) error {
	if name, ok := definition["Name"].(string); ok && name != strings.ToLower(name) {
		return Failure("InvalidInputException", "Use lowercase names: the simulator does not fold Data Catalog names to lowercase.")
	}
	for _, member := range refused {
		if _, ok := definition[member]; ok {
			return Failure("InvalidInputException", member+" is not supported by the simulator.")
		}
	}
	return nil
}

func glueDatabase(input map[string]any) error {
	definition, _ := input["DatabaseInput"].(map[string]any)
	if name, ok := input["Name"].(string); ok && definition["Name"] != name {
		return Failure("InvalidInputException", "Renaming a database is not supported by the simulator.")
	}
	return glueNames(definition, "TargetDatabase", "FederatedDatabase", "CreateTableDefaultPermissions")
}

// glueTable identifies the table by Name or, as the official contract
// allows, by TableInput.Name; both must agree when both are supplied.
func glueTable(input map[string]any) error {
	definition, ok := input["TableInput"].(map[string]any)
	if !ok {
		return Failure("InvalidInputException", "TableInput is required: open table format inputs are not supported by the simulator.")
	}
	if name, ok := input["Name"].(string); ok && definition["Name"] != name {
		return Failure("InvalidInputException", "Name must equal TableInput.Name; renaming a table is not supported by the simulator.")
	}
	if _, ok := input["Name"]; !ok {
		input["Name"] = definition["Name"]
	}
	return glueNames(definition, "TargetTable", "ViewDefinition")
}

func glueJob(input map[string]any) error {
	update, _ := input["JobUpdate"].(map[string]any)
	for _, definition := range []map[string]any{input, update} {
		if _, ok := definition["SourceControlDetails"]; ok {
			return Failure("InvalidInputException", "Job source control integration is not supported by the simulator.")
		}
	}
	return nil
}

func glueCrawler(input map[string]any) error {
	if _, ok := input["Schedule"]; ok {
		return Failure("InvalidInputException", "Crawler schedules are not supported: the simulator never runs crawlers.")
	}
	return nil
}

var kinesis = &Service{
	Model: "kinesis", Title: "Amazon Kinesis Data Streams", IAMPrefix: "kinesis", Issues: []int{71},
	Resources: []*Resource{
		{Kind: "stream", Shape: "StreamDescriptionSummary", Summary: "StreamSummary", ID: "name",
			ARN:       "arn:{partition}:kinesis:{region}:{account}:stream/{name}",
			ARNMember: "StreamARN", NameMember: "StreamName", Unique: true, Limit: 50,
			Aliases: map[string]string{"ShardCount": "OpenShardCount"},
			Generate: map[string]any{"StreamARN": "$arn", "StreamStatus": "ACTIVE", "RetentionPeriodHours": 24,
				"StreamCreationTimestamp": "$now", "EnhancedMonitoring": []any{map[string]any{"ShardLevelMetrics": []any{}}},
				"EncryptionType": "NONE", "OpenShardCount": 4, "ConsumerCount": 0, "MaxRecordSizeInKiB": 1024,
				"StreamModeDetails": map[string]any{"StreamMode": "PROVISIONED"}}},
	},
	Ops: []Op{
		{Name: "DescribeStream", Kind: Native, Handle: (*request).kinesisData},
		{Name: "ListShards", Kind: Native, Handle: (*request).kinesisData},
		{Name: "PutRecord", Kind: Native, Handle: (*request).kinesisData},
		{Name: "PutRecords", Kind: Native, Handle: (*request).kinesisData},
		{Name: "GetShardIterator", Kind: Native, Handle: (*request).kinesisData},
		{Name: "GetRecords", Kind: Native, Handle: (*request).kinesisData},
		{Name: "CreateStream", Kind: Create, Resource: "stream", Check: kinesisCapacity},
		{Name: "DescribeStreamSummary", Kind: Read, Resource: "stream", Lookup: "StreamName", Check: kinesisStream},
		{Name: "ListStreams", Kind: List, Resource: "stream", ListValue: "StreamName", HasMore: "HasMoreStreams"},
		{Name: "DeleteStream", Kind: Delete, Resource: "stream", Lookup: "StreamName", Accept: []string{"EnforceConsumerDeletion"}, Check: kinesisStream},
		{Name: "IncreaseStreamRetentionPeriod", Kind: Update, Resource: "stream", Lookup: "StreamName", Fields: []string{"RetentionPeriodHours"}, Check: kinesisRetention},
		{Name: "DecreaseStreamRetentionPeriod", Kind: Update, Resource: "stream", Lookup: "StreamName", Fields: []string{"RetentionPeriodHours"}, Check: kinesisRetention},
		{Name: "UpdateStreamMode", Kind: Update, Resource: "stream", Edit: true, Hide: []string{"WarmThroughputMiBps"}, Lookup: "StreamARN", Fields: []string{"StreamModeDetails"}},
		{Name: "StartStreamEncryption", Kind: Update, Resource: "stream", Lookup: "StreamName", Fields: []string{"EncryptionType", "KeyId"}, Check: kinesisEncryption},
		{Name: "StopStreamEncryption", Kind: Update, Resource: "stream", Lookup: "StreamName", Fields: []string{"EncryptionType", "KeyId"}, Check: kinesisEncryption,
			Set: map[string]any{"EncryptionType": "NONE", "KeyId": nil}},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceARN"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceARN"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceARN"},
	},
	Bounds: []string{
		"ACTIVE streams have fixed open shards. DescribeStream and ListShards return their hash ranges. PutRecord and PutRecords persist binary data; GetShardIterator and GetRecords read it in shard sequence order. Consumers, enhanced fan-out and resharding are unsupported.",
		"CreateStream needs ShardCount for a provisioned stream or StreamModeDetails ON_DEMAND (stored with 4 open shards); WarmThroughputMiBps is refused. Retention changes must move in the requested direction within 24 to 8760 hours. Expiry and stream deletion remove retained records. Encryption stores a local configuration only; record writes require an unencrypted stream.",
		"The local data plane accepts up to 64 KiB of data plus partition key per record within the 256 KiB API envelope, 1024 records/4 MiB per stream and 8192 records/16 MiB per team. A GetRecords page holds at most 100 records/256 KiB. Iterators and shard listing tokens are scoped to their stream incarnation and expire in five minutes. No AWS throughput or KMS processing is simulated.",
		"Name-based tag APIs (AddTagsToStream, RemoveTagsFromStream, ListTagsForStream) are not implemented; use TagResource, UntagResource and ListTagsForResource with the stream ARN.",
	},
}

// kinesisStream lets a request name its stream by StreamName or StreamARN,
// as the official operations allow; both must agree when both are given.
func kinesisStream(input map[string]any) error {
	arn, ok := input["StreamARN"].(string)
	if !ok {
		return nil
	}
	if name, named := input["StreamName"].(string); named && !strings.HasSuffix(arn, ":stream/"+name) {
		return Failure("InvalidArgumentException", "StreamName and StreamARN must identify the same stream.")
	}
	input["StreamName"] = arn
	delete(input, "StreamARN")
	return nil
}

// kinesisCapacity requires an explicit capacity mode: a shard count for a
// provisioned stream, or on-demand mode without one.
func kinesisCapacity(input map[string]any) error {
	mode := ""
	if details, ok := input["StreamModeDetails"].(map[string]any); ok {
		mode, _ = details["StreamMode"].(string)
	}
	_, sharded := input["ShardCount"]
	switch {
	case mode == "ON_DEMAND" && sharded:
		return Failure("InvalidArgumentException", "ShardCount is not accepted for an ON_DEMAND stream.")
	case mode != "ON_DEMAND" && !sharded:
		return Failure("InvalidArgumentException", "Specify ShardCount for a provisioned stream or StreamModeDetails ON_DEMAND.")
	}
	return nil
}

func kinesisRetention(input map[string]any) error {
	if hours, ok := input["RetentionPeriodHours"].(int64); ok && (hours < 24 || hours > 8760) {
		return Failure("InvalidArgumentException", "RetentionPeriodHours must be between 24 and 8760.")
	}
	return kinesisStream(input)
}

func kinesisEncryption(input map[string]any) error {
	if input["EncryptionType"] != "KMS" {
		return Failure("InvalidArgumentException", "EncryptionType must be KMS.")
	}
	return kinesisStream(input)
}

var openSearch = &Service{
	Model: "opensearch", Title: "Amazon OpenSearch Service", IAMPrefix: "es", Issues: []int{75},
	Resources: []*Resource{
		{Kind: "domain", Shape: "DomainStatus", Summary: "DomainInfo", ID: "name",
			ARN:       "arn:{partition}:es:{region}:{account}:domain/{name}",
			ARNMember: "ARN", NameMember: "DomainName", Unique: true, Limit: 20,
			Generate: map[string]any{"DomainId": "$fmt:{account}/{name}", "Created": true, "Deleted": false, "Processing": false,
				"UpgradeProcessing": false, "DomainProcessingStatus": "Active", "EngineType": "OpenSearch", openSearchCreatedKey: "$now"}},
	},
	Ops: []Op{
		{Name: "CreateDomain", Kind: Create, Resource: "domain", Check: openSearchDomain, Handle: openSearchDomains, Described: true},
		{Name: "DescribeDomain", Kind: Read, Resource: "domain", Lookup: "DomainName", By: "name", Handle: openSearchDomains, Described: true},
		{Name: "DescribeDomainConfig", Kind: Read, Resource: "domain", Lookup: "DomainName", By: "name", Handle: openSearchConfiguration},
		{Name: "UpdateDomainConfig", Kind: Update, Resource: "domain", Lookup: "DomainName", By: "name", Fields: openSearchOptions, Check: openSearchUpdate, Handle: openSearchConfiguration, Described: true},
		{Name: "ListDomainNames", Kind: List, Resource: "domain", Filters: map[string]string{"EngineType": "EngineType"}},
		{Name: "DeleteDomain", Kind: Delete, Resource: "domain", Lookup: "DomainName", By: "name", Set: map[string]any{"Deleted": true, "DomainProcessingStatus": "Deleting"}, Handle: openSearchDeleteDomain, Described: true},
		{Name: "CreateIndex", Kind: Native, Handle: openSearchIndexes},
		{Name: "GetIndex", Kind: Native, Handle: openSearchIndexes},
		{Name: "UpdateIndex", Kind: Native, Handle: openSearchIndexes},
		{Name: "DeleteIndex", Kind: Native, Handle: openSearchIndexes},
	},
	Bounds: []string{
		"Domains are configuration records with a bounded local document store: no cluster, node, shard, replica, storage volume, snapshot, dashboard or plugin exists. Implemented are CreateDomain, DescribeDomain, UpdateDomainConfig, DescribeDomainConfig, ListDomainNames, DeleteDomain, CreateIndex, GetIndex, UpdateIndex and DeleteIndex, plus a subset of the OpenSearch REST API at the endpoint DescribeDomain returns. Every other official operation, including DescribeDomainChangeProgress, DescribeDryRunProgress, DescribeDomains, AddTags, ListTags, RemoveTags, upgrades, packages, connections, data sources, applications and VPC endpoints, returns UnknownOperationException with HTTP 501. OpenSearch Serverless is a separate service and is not part of this one.",
		"A domain is Active at once and never Processing. EngineVersion must be one of the OpenSearch versions the developer guide lists (1.0 to 1.3, 2.3 to 2.19 odd minors, 3.1 to 3.9 odd minors); legacy Elasticsearch versions and other values are refused with ValidationException, and an omitted EngineVersion is stored and returned as absent because the API reference states no default. The engine version changes no behavior. VPC options, fine-grained access control and master-user credentials, Cognito and IAM Identity Center authentication, Auto-Tune and AI/ML options are refused with ValidationException; the access policy decides requests to the endpoint, and advanced, cluster, EBS, encryption, endpoint, snapshot, log, maintenance and address options are stored and returned but not enforced. The limit of 20 domains per Region is the simulator's own (the AWS default quota is 500). CreateDomain stores TagList. Unknown domains fail with ResourceNotFoundException, which this service answers with HTTP 409. A domain stored by an earlier release with another engine version is still described and deleted, but gets no Endpoint, and its index operations fail with ValidationException.",
		"UpdateDomainConfig changes the options CreateDomain stores, at once and without a deployment, so every option is Active, no change ID exists and DescribeDomainChangeProgress is not implemented. Members of an option that the request leaves out keep their value. UpdateVersion counts the values of an option (what AWS counts is not documented), and an option that was never set is absent. A dry run stores nothing; DeploymentType is None without a change, DynamicUpdate for the access policy, the endpoint options or the snapshot hour alone, as the developer guide lists them, and absent with a Message otherwise; DryRunMode Verbose is refused. Encryption at rest cannot be modified once enabled, node-to-node encryption and the off-peak window cannot be disabled, and the address type dualstack cannot be changed. Only the three advanced options of the API reference are accepted.",
		"The access policy of a domain and the identity policy of the caller decide each endpoint request together: an explicit deny in either wins and an allow in either is enough. A policy the simulator could not evaluate, or a statement that could never apply, is refused with ValidationException: an Allow for everyone without a narrower aws:SourceIp, a principal outside the account, a resource that is not below the domain ARN, an action other than es:ESHttp*, NotPrincipal, NotAction, NotResource, policy variables and conditions other than IpAddress aws:SourceIp (the address of the local connection) and Bool aws:SecureTransport. Allowing the account only delegates to its IAM policies. A refused policy that an earlier release stored without evaluating it decides nothing until it is replaced.",
		"Endpoint is http://127.0.0.1:PORT/_opensearch/REGION/DOMAIN/CREATION, from the numeric loopback socket that accepted the request and never from a client Host header; it is omitted when the request did not arrive on such a socket. Unlike AWS, it carries a scheme and a path because a local port has no host name, and it is reported as soon as the domain is created. The path names the Region and the creation of the domain, so an endpoint of a deleted or recreated domain or of another Region answers HTTP 404. Deleting a domain or an index removes the index rows at once; their documents and terms are then deleted in the background in steps of at most 1024 term rows or 32 documents, each its own transaction, resumed at the next start if the process stops first. A full index takes about 146 MB of database, so 16 indexes in each of 20 domains can take about 47 GB per Region. The deleted domain is returned once with Deleted true and then no longer exists.",
		"CreateIndex, GetIndex, UpdateIndex and DeleteIndex are authorized as es:CreateIndex, es:GetIndex, es:UpdateIndex and es:DeleteIndex on the domain ARN before anything is read. IndexSchema accepts only mappings, with properties whose fields have exactly a type of text or keyword, and dynamic only as \"strict\". Field names are 1 to 64 letters, digits, _ and - beginning with a letter or digit; an index maps at most 16 fields and a domain holds at most 16 indexes (all three are simulator limits). settings, semantic_enrichment (it needs a machine learning model), other field types and parameters, nested fields and every other member are refused with ValidationException. IndexName is 1 to 255 bytes of UTF-8, the OpenSearch limit (the model states 255 characters, so a name of multibyte characters can be refused below that count), and follows the official pattern (lowercase, not . or .., not beginning with _ or -, none of space , : \" + / * \\ | ? # > <) and control characters are refused too. UpdateIndex adds the fields it names and leaves the others, as the developer guide documents; changing the type of a mapped field is refused with ValidationException (which error AWS returns is unverified). GetIndex returns the mappings only; which further members AWS returns is unverified. A duplicate index fails with ResourceAlreadyExistsException and a missing domain or index with ResourceNotFoundException (both HTTP 409). Whether AWS serves these operations for every engine version is unverified; the simulator serves them for all.",
		"The endpoint serves PUT and POST /{index}/_doc/{id}, GET and DELETE /{index}/_doc/{id}, and GET and POST /{index}/_search. Requests are authorized as es:ESHttpPut, es:ESHttpPost, es:ESHttpGet or es:ESHttpDelete (es:ESHttpHead and es:ESHttpPatch for those methods) on the domain ARN followed by / and the OpenSearch path, joined with the access policy of the domain; a caller that neither allows gets the same 403 for a missing domain. Every other path or method on the endpoint, including _bulk, automatic ids, index creation by PUT /{index}, _update, _cat and cluster APIs, is authorized and then refused with HTTP 501 and a Message, or 405 for a method OpenSearch Service has no action for. Refusals of the simulator or of IAM are {\"Message\": ...} with 400 (a path that is not valid UTF-8, holds control characters or has more than 1024 bytes after the creation), 403 (a denial or credentials other than the dummy TCSIM ones), 404 (unknown endpoint), 405, 413 (a body over 65536 bytes, a simulator limit), 500 or 501; engine refusals use the OpenSearch error object with error.type and status.",
		"An index must exist before a document is written: unlike OpenSearch, a missing index is not created and answers 404 index_not_found_exception, and dynamic mapping is not implemented, so every index behaves as dynamic strict and a document member that is not a mapped field answers 400 strict_dynamic_mapping_exception. A document is one JSON object without repeated members whose values are strings or arrays of strings; numbers, booleans, null and objects are refused with 400 mapper_parsing_exception although OpenSearch would coerce some of them. An id is at most 512 bytes (the OpenSearch limit) without control characters, an index holds at most 1024 documents (a simulator limit, 400 illegal_argument_exception), and only the refresh query parameter is accepted, because a write is searchable at once. Responses carry _index, _id, _version and result (201 created, 200 updated or deleted); _shards, _seq_no and _primary_term are not returned because no shard exists. _version counts the writes of a document and starts again at 1 when a deleted document is indexed again, as OpenSearch does once its delete tombstone has expired. GET returns the stored _source as it was sent; a missing document answers 404 with found false, and deleting one 404 with result not_found.",
		"Search takes a JSON body with query, from (default 0) and size (default 10), from plus size at most 10000 as in OpenSearch. Relevance scores are not computed, so only queries that OpenSearch itself gives a constant score are served: match_all and constant_score with a filter (_score 1.0) and bool with only filter clauses (_score 0.0); a term or match query outside a filter and every other query type, sort, aggregation, _source filter, highlight and query string parameter is refused with HTTP 400 (parsing_exception or illegal_argument_exception). A filter is match_all, term or match on one field. A keyword field matches its whole value exactly. A text field is split into lowercased runs of Unicode letters and digits, which is not the full standard analyzer of OpenSearch (no UAX#29 word rules, so an apostrophe or underscore splits a word); match finds any word of the query and term one indexed word as given. Hits are ordered by _id, which is the simulator's choice, hits.total is exact with relation eq, max_score is null when no hit is returned, and took and _shards are not returned because nothing is measured and no shard exists. Each write stores the terms of its fields with the document (the whole value of a keyword field, the distinct words of a text field), and a document holds at most 1024 distinct terms (a simulator limit). A bool filter holds at most 1024 clauses (the default of the OpenSearch setting indices.query.bool.max_clause_count) and one search looks up at most 16 terms (a simulator limit, counting each distinct word of a match on a text field and each other term or match clause); more answer 400 illegal_argument_exception, a type the simulator chose. A search finds its hits from the stored terms and reads only the sources of the page it returns; a page carries at most 1048576 bytes of stored _source (a simulator limit checked from the stored lengths before any source is read), and a larger page answers 400 illegal_argument_exception.",
	},
}

// openSearchDomain refuses members that would attach networks or
// authentication the simulator does not provide.
func openSearchDomain(input map[string]any) error {
	if err := openSearchEngineVersion(input); err != nil {
		return err
	}
	for _, member := range []string{"VPCOptions", "AdvancedSecurityOptions", "CognitoOptions", "IdentityCenterOptions", "AutoTuneOptions", "AIMLOptions"} {
		if _, ok := input[member]; ok {
			return Failure("ValidationException", member+" is not supported by the simulator.")
		}
	}
	return nil
}

var dataExchange = &Service{
	Model: "dataexchange", Title: "AWS Data Exchange", IAMPrefix: "dataexchange", Issues: []int{64},
	Resources: []*Resource{
		{Kind: "dataSet", Shape: "GetDataSetResponse", Summary: "DataSetEntry", ID: "hex:32",
			ARN:       "arn:{partition}:dataexchange:{region}:{account}:data-sets/{id}",
			ARNMember: "Arn", NameMember: "Name", IDMember: "Id", Limit: 100,
			Generate: map[string]any{"CreatedAt": "$now", "UpdatedAt": "$now", "Origin": "OWNED"}},
		{Kind: "revision", Shape: "GetRevisionResponse", Summary: "RevisionEntry", Parent: "dataSet", ParentMember: "DataSetId", ID: "hex:32",
			ARN:       "arn:{partition}:dataexchange:{region}:{account}:data-sets/{parent}/revisions/{id}",
			ARNMember: "Arn", IDMember: "Id", Limit: 100,
			Generate: map[string]any{"DataSetId": "$parentId", "CreatedAt": "$now", "UpdatedAt": "$now", "Finalized": false, "Revoked": false}},
	},
	Ops: []Op{
		{Name: "CreateDataSet", Kind: Create, Resource: "dataSet"},
		{Name: "GetDataSet", Kind: Read, Resource: "dataSet", Lookup: "DataSetId"},
		{Name: "ListDataSets", Kind: List, Resource: "dataSet", Filters: map[string]string{"Origin": "Origin"}},
		{Name: "UpdateDataSet", Kind: Update, Resource: "dataSet", Lookup: "DataSetId", Fields: []string{"Description", "Name"}, Touch: []string{"UpdatedAt"}},
		{Name: "DeleteDataSet", Kind: Delete, Resource: "dataSet", Lookup: "DataSetId"},
		{Name: "CreateRevision", Kind: Create, Resource: "revision", Parent: "DataSetId"},
		{Name: "GetRevision", Kind: Read, Resource: "revision", Parent: "DataSetId", Lookup: "RevisionId"},
		{Name: "ListDataSetRevisions", Kind: List, Resource: "revision", Parent: "DataSetId"},
		{Name: "UpdateRevision", Kind: Update, Resource: "revision", Parent: "DataSetId", Lookup: "RevisionId", Fields: []string{"Comment", "Finalized"}, Touch: []string{"UpdatedAt"}},
		{Name: "DeleteRevision", Kind: Delete, Resource: "revision", Parent: "DataSetId", Lookup: "RevisionId"},
		{Name: "CreateJob", Kind: Native, Handle: dxCreateJob, Check: dxCheckJob},
		{Name: "GetJob", Kind: Native, Handle: dxGetJob},
		{Name: "ListJobs", Kind: Native, Handle: dxListJobs},
		{Name: "StartJob", Kind: Native, Handle: dxStartJob},
		{Name: "CancelJob", Kind: Native, Handle: dxCancelJob},
		{Name: "GetAsset", Kind: Native, Handle: dxGetAsset},
		{Name: "ListRevisionAssets", Kind: Native, Handle: dxListAssets},
		{Name: "UpdateAsset", Kind: Native, Handle: dxUpdateAsset},
		{Name: "DeleteAsset", Kind: Native, Handle: dxDeleteAsset},
	},
	Bounds: []string{
		"Owned S3_SNAPSHOT data sets hold assets. IMPORT_ASSETS_FROM_S3 and EXPORT_ASSETS_TO_S3 jobs copy bytes between assets and objects of the local S3 store in the caller's Region: CreateJob stores a WAITING job, StartJob runs the whole transfer in one transaction and the job is COMPLETED or ERROR when StartJob returns (IN_PROGRESS is never observed), and CancelJob cancels only a WAITING job (ConflictException otherwise). Every other job type, Encryption options, signed URLs, revisions export, products, subscriptions, data grants, event actions, API assets, revocation, notifications and tag operations return UnknownOperationException with HTTP 501 or ValidationException.",
		"Simulator limits, not AWS quotas (AWS allows 100 assets per job, 10,000 per revision and 100 GB per asset): 1-4 assets per job, 1 MiB per asset, 32 assets and 64 unexpired jobs per revision, and 32 MiB of asset bytes plus job records per Region (each job is charged its details and a 16 KiB reserve for its errors (afterwards the bytes of its stored errors); anything beyond is refused or ends the job in ERROR with nothing stored). A job older than the documented 90 days is invisible to every read and is removed when the next job is created. ListJobs and ListRevisionAssets return at most MaxResults items (default 100, the simulator's choice) with NextToken; ListRevisionAssets sorts by name descending.",
		"The caller's identity policy is evaluated for dataexchange:CreateAsset (import) or dataexchange:GetAsset (export) when the job starts, answered as AccessDeniedException with the job left WAITING, and for s3:GetObject or s3:PutObject on each object, recorded as an ACCESS_DENIED_EXCEPTION job error. Missing buckets, objects in another Region and oversize objects end the job in ERROR without storing or writing any byte. S3 bucket policies are not evaluated.",
		"A finalized revision is read-only: it accepts no import, UpdateAsset or DeleteAsset (ConflictException) until UpdateRevision sets Finalized to false again (de-finalize, as the AWS user guide describes). Deleting a revision removes its assets and jobs; a data set with revisions cannot be deleted until its revisions are deleted (ConflictException). The data set must have been created with AssetType S3_SNAPSHOT. Tags are stored from CreateDataSet and CreateRevision and returned by the resource reads; TagResource, UntagResource and ListTagsForResource are not implemented.",
	},
}

var entityResolution = &Service{
	Model: "entityresolution", Title: "AWS Entity Resolution", IAMPrefix: "entityresolution", Issues: []int{69},
	Resources: []*Resource{
		{Kind: "schemaMapping", Shape: "GetSchemaMappingOutput", Summary: "SchemaMappingSummary", ID: "name",
			ARN:       "arn:{partition}:entityresolution:{region}:{account}:schemamapping/{name}",
			ARNMember: "schemaArn", NameMember: "schemaName", Unique: true, Limit: 50,
			Generate: map[string]any{"createdAt": "$now", "updatedAt": "$now"}},
		{Kind: "matchingWorkflow", Shape: "GetMatchingWorkflowOutput", Summary: "MatchingWorkflowSummary", ID: "name",
			ARN:       "arn:{partition}:entityresolution:{region}:{account}:matchingworkflow/{name}",
			ARNMember: "workflowArn", NameMember: "workflowName", Unique: true, Limit: 10,
			Generate:        map[string]any{"createdAt": "$now", "updatedAt": "$now"},
			ProjectResponse: erWorkflowProjection, CheckCreate: erCheckWorkflowCreate},
	},
	Ops: []Op{
		{Name: "CreateSchemaMapping", Kind: Create, Resource: "schemaMapping", Check: erSchemaCheck},
		{Name: "GetSchemaMapping", Kind: Read, Resource: "schemaMapping", Lookup: "schemaName"},
		{Name: "ListSchemaMappings", Kind: List, Resource: "schemaMapping"},
		{Name: "UpdateSchemaMapping", Kind: Update, Resource: "schemaMapping", Lookup: "schemaName", Fields: []string{"description", "mappedInputFields"}, Touch: []string{"updatedAt"}, Check: erSchemaCheck},
		{Name: "DeleteSchemaMapping", Kind: Delete, Resource: "schemaMapping", Lookup: "schemaName", IdempotentDelete: true, CheckDelete: erCheckSchemaDelete, Set: map[string]any{"message": erDeleted}},
		{Name: "CreateMatchingWorkflow", Kind: Create, Resource: "matchingWorkflow", Check: erWorkflowCheck},
		{Name: "GetMatchingWorkflow", Kind: Read, Resource: "matchingWorkflow", Lookup: "workflowName"},
		{Name: "ListMatchingWorkflows", Kind: List, Resource: "matchingWorkflow"},
		{Name: "UpdateMatchingWorkflow", Kind: Update, Resource: "matchingWorkflow", Lookup: "workflowName",
			Fields: []string{"description", "inputSourceConfig", "outputSourceConfig", "resolutionTechniques", "incrementalRunConfig", "roleArn"},
			Touch:  []string{"updatedAt"}, Check: erWorkflowCheck, Replaces: true},
		{Name: "DeleteMatchingWorkflow", Kind: Delete, Resource: "matchingWorkflow", Lookup: "workflowName", IdempotentDelete: true, Set: map[string]any{"message": erDeleted}},
		{Name: "GenerateMatchId", Kind: Native, Handle: erGenerateMatchID, Check: erGenerateCheck},
		{Name: "StartMatchingJob", Kind: Native, Handle: erStartMatchingJob},
		{Name: "GetMatchingJob", Kind: Native, Handle: erGetMatchingJob},
		{Name: "ListMatchingJobs", Kind: Native, Handle: erListMatchingJobs},
		{Name: "GetMatchId", Kind: Native, Handle: erGetMatchID},
		{Name: "BatchDeleteUniqueId", Kind: Native, Handle: erBatchDeleteUniqueID, Check: erBatchDeleteCheck},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Schema mappings and rule-based (RULE_MATCHING) matching workflows are stored; ML_MATCHING and PROVIDER workflows, ruleConditionProperties and the MANY_TO_MANY attribute matching model are refused with ValidationException. Input sources must be AWS Glue table ARNs. ID mapping workflows and jobs, ID namespaces, provider services and resource policies are not implemented and return UnknownOperationException with HTTP 501.",
		"StartMatchingJob runs the whole job before it returns, so a job is SUCCEEDED or FAILED and QUEUED or RUNNING is never reported, and the documented quota of one concurrent matching job per Region is never reached (ExceedsLimitException and ConflictException are not returned). The job reads each input source's AWS Glue table of the Region: an unpartitioned table with the LazySimpleSerDe or OpenCSVSerde library, a one-character field.delim or separatorChar (comma by default) and skip.header.line.count 0 or 1, whose objects under its s3:// Location (at most 100, 1 MiB each, simulator limits) are CSV rows with one value per table column. Every schema mapping field must be a table column (compared without case) and the schema mapping must have exactly one UNIQUE_ID field. Access goes through the local S3 store with the workflow role: the role must exist, trust entityresolution.amazonaws.com and allow s3:ListBucket on the input bucket, s3:GetObject on each object and s3:PutObject on the output object; glue:GetTable and KMS permissions of the role are not evaluated, and the caller needs only entityresolution:StartMatchingJob on the workflow. A row whose unique ID is empty, longer than 38 characters, not letters, digits, underscores or hyphens, or repeated within its table is counted in recordsNotProcessed, as the user guide rejects such records.",
		"A job upserts the rows it read into the workflow's record store (a unique ID read again keeps its place and takes the table's values), regroups every record of the workflow, including those GenerateMatchId submitted, and writes one CSV object, <outputS3Path>/<jobId>/success/part-00000.csv, holding a header and one row per record the job read: the output attributes, then InputSourceARN, RecordId, MatchID and MatchRule. The user guide places results in a folder named after the job ID with a success folder; the file name, the CSV format and the column names are simulator choices. applyNormalization of the output writes the simulator's normalized values; hashed output attributes fail the job because the service's hashing is not reproduced. Any failure (a missing or unreadable table, a denied access, an existing output object, more than 1000 records) rolls the records and the S3 store back, and the job is FAILED with errorDetails.errorMessage and zero metrics. deleteRecordsProcessed is always 0: a DELETE column is not read. INDEXING workflows are refused with ValidationException. A workflow keeps its 100 newest jobs (a simulator limit; older jobs are removed when a job starts) and deleting the workflow removes its jobs. ListMatchingJobs lists jobs newest first, 25 per page by default (the model's maximum; the default is the simulator's choice), with a nextToken bound to the workflow and Region.",
		"Grouping is deterministic: two records match under a rule when every matching key of the rule has an equal non-empty value, columns are compared as given (the simulator's approximation of normalization applies only when applyNormalization is true: trimmed, lower-cased and space-collapsed NAME, ADDRESS and EMAIL_ADDRESS, digits-only PHONE and PHONE_NUMBER), and matching keys must name one ungrouped column per schema mapping. Groups are the connected components of that relation over the records in submission order; a group keeps the match ID of its earliest record, and a record's matchRule is the first rule under which it matches an earlier record (empty for the earliest). GenerateMatchId groups the one submitted record against the stored records in the same way (only the CONSISTENT processing type is accepted, and a record submitted again returns its stored group and ignores the new attributes); updating a workflow does not regroup stored records until the next job or deletion. GetMatchId looks a record up without storing it: each matching key takes the value of the field an input schema mapping names for it (two fields of different values for one key are refused with ValidationException), and the answer is the match ID of the group holding the earliest of the matched records and the first rule that matched, or no member when nothing matches (the API reference does not describe that case). The match ID format and the rule order are simulator choices, not verified service behavior.",
		"BatchDeleteUniqueId removes the records with the given unique IDs (only of inputSource when the header is given, which must be an input source of the workflow) and regroups the rest at once, so status is always COMPLETED: a unique ID that no record has is reported in errors with errorType VALIDATION_ERROR, and disconnectedUniqueIds lists the remaining records whose match ID changed because their group split. The remaining part of a group that holds its earliest record keeps the group's match ID.",
		"Submitted and job records are stored in the local database (at most 1000 per workflow, a simulator limit, not the quota of 100,000,000) and removed with their workflow; an update that removes or re-schemas an input source that holds records is refused. At most 10 workflows and 50 schema mappings exist per Region (the documented default quotas); more fail with ExceedsLimitException. The request rate quotas are not enforced.",
		"A schema mapping cannot be updated or deleted while a workflow names it (ConflictException), hasWorkflows is derived from the stored workflows, field names must be unique, deleting a missing schema mapping or workflow succeeds, and UpdateMatchingWorkflow replaces the stored configuration: an omitted description or incrementalRunConfig is removed. incrementalRunConfig is stored and has no effect. Authorization precedes every lookup: each operation checks entityresolution:<Operation> on the workflow or schema mapping ARN (the two create operations on *), so a denied caller gets AccessDeniedException whether or not the workflow exists.",
	},
}
