package catalog

import (
	"encoding/json"
	"reflect"
	"regexp"
	"strings"
	"time"
)

// Reviewed bounded specifications for analytics services whose bound
// resources are stored configuration only (Amazon AppFlow also runs a bounded
// S3-to-S3 transfer on StartFlow, and AWS Lake Formation permissions guard
// Glue GetTable): Amazon AppFlow, AWS Clean Rooms,
// Amazon CloudSearch, Amazon DataZone, Amazon EMR, AWS Lake Formation and
// Amazon Quick. Nothing that runs a flow, a query, a job or a cluster, and
// nothing that holds a third-party credential, is bound.

// appFlow serves flows between Amazon S3 locations as stored definitions.
var appFlow = &Service{
	Model: "appflow", Title: "Amazon AppFlow", IAMPrefix: "appflow", Issues: []int{60},
	Resources: []*Resource{
		{Kind: "flow", Shape: "DescribeFlowResponse", Summary: "FlowDefinition", ID: "name",
			ARN:       "arn:{partition}:appflow:{region}:{account}:flow/{name}",
			ARNMember: "flowArn", NameMember: "flowName", Unique: true, Limit: 100,
			Generate: map[string]any{"flowStatus": "Active", "createdAt": "$now", "lastUpdatedAt": "$now"}},
		{Kind: "connectorProfile", Shape: "ConnectorProfile", ID: "name",
			ARN:       "arn:{partition}:appflow:{region}:{account}:connectorprofile/{name}",
			ARNMember: "connectorProfileArn", NameMember: "connectorProfileName", Unique: true, Limit: appFlowProfiles,
			Generate: map[string]any{"createdAt": "$now", "lastUpdatedAt": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateFlow", Kind: Create, Resource: "flow", Check: appFlowDefinition},
		{Name: "DescribeFlow", Kind: Read, Resource: "flow", Lookup: "flowName"},
		{Name: "ListFlows", Kind: List, Resource: "flow"},
		{Name: "StartFlow", Kind: Native, Handle: appFlowStart},
		{Name: "DescribeFlowExecutionRecords", Kind: Native, Handle: appFlowRecords},
		{Name: "UpdateFlow", Kind: Update, Resource: "flow", Lookup: "flowName", Touch: []string{"lastUpdatedAt"}, Accept: []string{"clientToken"}, Check: appFlowDefinition,
			Fields: []string{"description", "triggerConfig", "sourceFlowConfig", "destinationFlowConfigList", "tasks", "metadataCatalogConfig"}},
		{Name: "DeleteFlow", Kind: Delete, Resource: "flow", Lookup: "flowName", Accept: []string{"forceDelete"}},
		{Name: "CreateConnectorProfile", Kind: Create, Resource: "connectorProfile", From: "connectorProfileConfig", Accept: []string{"connectorProfileCredentials"},
			AuthorizeResource: func(*request, string) string { return "*" }, Check: appFlowProfileCreate},
		{Name: "DescribeConnectorProfiles", Kind: List, Resource: "connectorProfile", ListRequiresWildcard: true, DefaultPage: 20,
			Filters: map[string]string{"connectorType": "connectorType", "connectorLabel": "connectorLabel"}},
		{Name: "UpdateConnectorProfile", Kind: Update, Resource: "connectorProfile", Lookup: "connectorProfileName", From: "connectorProfileConfig",
			Accept: []string{"clientToken", "connectorProfileCredentials"}, Fields: []string{"connectionMode", "connectorProfileProperties"},
			Touch: []string{"lastUpdatedAt"}, Merged: appFlowProfileUpdate},
		{Name: "DeleteConnectorProfile", Kind: Delete, Resource: "connectorProfile", Lookup: "connectorProfileName", Accept: []string{"forceDelete"}},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: appFlowTaggable},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn", Check: appFlowTaggable},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn", Check: appFlowTaggable},
	},
	Bounds: []string{
		"StartFlow runs an OnDemand flow once, synchronously, as one transaction, and never in the background. A flow runs only when it moves objects between two Amazon S3 buckets of this simulator in the flow's Region with one Map_all task, a stated and equal CSV or JSON s3InputFileType and fileType, and none of kmsArn, metadataCatalogConfig, incrementalPullConfig, prefixConfig, aggregationConfig or preserveSourceDataTyping. Any other stored definition, a Scheduled flow included, is refused with ConflictException and nothing changes. The run copies every current object under the source bucketPrefix byte for byte, keeps content types and writes through the native S3 versioning and quota rules. The destination key is the destination bucketPrefix followed by the rest of the source key, with no separator added; a same-bucket flow whose prefixes overlap is refused. A run admits at most 100 objects and 16 MiB (a simulator limit; ServiceQuotaExceededException with nothing copied), and a missing bucket or a bucket of another Region answers ResourceNotFoundException, and a full native S3 store answers ServiceQuotaExceededException with the run rolled back. Real AppFlow parses records and names output files differently; neither is reproduced, so recordsProcessed and numParallelProcesses are never reported and bytesProcessed equals bytesWritten.",
		"The caller needs appflow:StartFlow on the flow and, as a simulator rule that AppFlow itself does not apply, its own s3:ListBucket on the source bucket, s3:GetObject on every source object and s3:PutObject on every destination key: a run cannot move data the caller could not move. A clientToken replays the stored run of that flow for 8 hours after it began, the window the AWS API reference states, and a later reuse starts a new run. DescribeFlowExecutionRecords lists the runs of one flow newest first (the order is a simulator choice), 20 per page by default and at most 100, with a nextToken bound to the Region and flow; only Successful runs exist, because a run finishes inside StartFlow. The 100 newest runs of a flow are kept and older ones are dropped; deleting a flow deletes its runs. DescribeFlow reports lastRunExecutionDetails of the latest run.",
		"StopFlow, CancelFlowExecutions, RegisterConnector, UnregisterConnector, UpdateConnectorRegistration, ResetConnectorMetadataCache, DescribeConnector, DescribeConnectors, DescribeConnectorEntity, ListConnectors and ListConnectorEntities return UnknownOperationException with HTTP 501: no scheduler or event source exists, so Scheduled flows are stored and never activated, and an Event trigger is refused.",
		"Connector profiles are stored configuration. A profile holds the connector type, the Public connection mode and the connectorProfileProperties of that connector; connectorProfileProperties and connectorProfileCredentials may each name only that connector. Credentials are checked against the official shape and then discarded: they are never stored, returned or used, no credentialsArn is reported because no secret exists, and nothing connects to the connector, so ConnectorAuthenticationException never occurs and a stored profile does not show that its credentials work. No flow can use a profile, because flows here only join Amazon S3 buckets. kmsArn, which encrypts the credentials, Private mode, which would need a connection over AWS PrivateLink, connectorLabel and CustomConnector, which need RegisterConnector, and types without profile properties (S3, EventBridge, LookoutMetrics, Upsolver, CustomerProfiles) are refused. A Redshift profile needs iam:PassRole on its roleArn and dataApiRoleArn; the condition key iam:PassedToService is not evaluated, and neither is appflow:DescribeConnector, which the reference also lists for CreateConnectorProfile. Names are unique per Region, and 100 profiles per Region is the published default quota. UpdateConnectorProfile replaces the properties, cannot change the connector type and applies a clientToken once for 8 hours. The digest that a clientToken stores leaves the credentials out, so a retry of either write that differs only in its credentials returns the stored profile. DescribeConnectorProfiles leaves out names that do not exist and lists 20 profiles per page by default. CreateConnectorProfile and DescribeConnectorProfiles are authorized on *, because the service authorization reference lists no resource type for them. Profiles take no tags.",
		"Flow definitions: the source and every destination must be an Amazon S3 location (connectorType S3) without connectorProfileName, exactly one destination is allowed, and tasks, bucket names, schedules and the KMS key are stored without being resolved or checked against Amazon S3 until a run needs them. UpdateFlow replaces the supplied members and keeps those it omits, including description, metadataCatalogConfig and lastRunExecutionDetails, and a clientToken applies the update once: a retry of the same request for 8 hours returns the stored flow without writing or touching lastUpdatedAt, and a different request under a used token is refused with ConflictException. A flow is deleted whether or not forceDelete is sent. ListFlows summaries carry no sourceConnectorType, destinationConnectorType or triggerType, because the stored model has no member to hold them. Tags are stored from CreateFlow and by TagResource on the flow ARN. The limit of 100 flows per Region is local.",
	},
}

// appFlowDefinition keeps flows between Amazon S3 locations, the only
// connector that needs no connector profile, and refuses what could not run.
func appFlowDefinition(input map[string]any) error {
	if source, ok := input["sourceFlowConfig"].(map[string]any); ok {
		if err := appFlowEndpoint(source, "source", "sourceConnectorProperties"); err != nil {
			return err
		}
	}
	if destinations, ok := input["destinationFlowConfigList"].([]any); ok {
		if len(destinations) != 1 {
			return Failure("ValidationException", "A flow transfers data to exactly one destination.")
		}
		destination, _ := destinations[0].(map[string]any)
		if err := appFlowEndpoint(destination, "destination", "destinationConnectorProperties"); err != nil {
			return err
		}
	}
	// The wire shape makes triggerProperties optional across all modes;
	// a schedule is meaningful only for Scheduled flow definitions.
	trigger, _ := input["triggerConfig"].(map[string]any)
	properties, _ := trigger["triggerProperties"].(map[string]any)
	schedule, hasSchedule := properties["Scheduled"].(map[string]any)
	switch trigger["triggerType"] {
	case "Event":
		return Failure("ValidationException", "Event triggers need a connector that emits events, and none is supported.")
	case "OnDemand":
		if hasSchedule {
			return Failure("ValidationException", "Scheduled trigger properties cannot be used with an OnDemand flow.")
		}
	case "Scheduled":
		expression, _ := schedule["scheduleExpression"].(string)
		if strings.TrimSpace(expression) == "" {
			return Failure("ValidationException", "A Scheduled flow must specify a scheduleExpression.")
		}
	}
	return nil
}

func appFlowEndpoint(config map[string]any, role, propertiesMember string) error {
	if config["connectorType"] != "S3" {
		return Failure("ValidationException", "The "+role+" must be an Amazon S3 location (connectorType S3): other connectors need a connector profile with credentials.")
	}
	if _, ok := config["connectorProfileName"]; ok {
		return Failure("ValidationException", "Flows only move objects between Amazon S3 locations, which use no connector profile; leave connectorProfileName out of the "+role+".")
	}
	properties, _ := config[propertiesMember].(map[string]any)
	if _, ok := properties["S3"].(map[string]any); len(properties) != 1 || !ok {
		return Failure("ValidationException", "The "+role+" connector properties must contain only the S3 configuration.")
	}
	return nil
}

// cleanRooms serves collaborations, memberships, configured tables with an
// aggregation analysis rule, their associations and bounded protected queries
// over local Glue and S3 data (cleanrooms*.go).
var cleanRooms = &Service{
	Model: "cleanrooms", Title: "AWS Clean Rooms", IAMPrefix: "cleanrooms", Issues: []int{62},
	Resources: []*Resource{
		{Kind: "configuredTable", Shape: "ConfiguredTable", Summary: "ConfiguredTableSummary", ID: "uuid",
			ARN:       "arn:{partition}:cleanrooms:{region}:{account}:configuredtable/{id}",
			ARNMember: "arn", NameMember: "name", IDMember: "id", Limit: crConfiguredTables, TagOnCreate: "TagResource", CheckCreate: crGlueTableExists,
			Generate: map[string]any{"createTime": "$now", "updateTime": "$now", "analysisRuleTypes": []any{}}},
		{Kind: "collaboration", Shape: "Collaboration", Summary: "CollaborationSummary", ID: "uuid",
			ARN:       "arn:{partition}:cleanrooms:{region}:{account}:collaboration/{id}",
			ARNMember: "arn", NameMember: "name", IDMember: "id", Limit: crCollaborations},
		{Kind: "membership", Shape: "Membership", Summary: "MembershipSummary", ID: "uuid",
			ARN:       "arn:{partition}:cleanrooms:{region}:{account}:membership/{id}",
			ARNMember: "arn", IDMember: "id", Limit: crMemberships},
		{Kind: "configuredTableAssociation", Shape: "ConfiguredTableAssociation", Summary: "ConfiguredTableAssociationSummary", ID: "uuid",
			Parent: "membership", ParentMember: "membershipId",
			ARN:       "arn:{partition}:cleanrooms:{region}:{account}:membership/{parent}/configuredtableassociation/{id}",
			ARNMember: "arn", NameMember: "name", IDMember: "id", Unique: true, Limit: crAssociations},
	},
	Ops: []Op{
		{Name: "CreateConfiguredTable", Kind: Create, Resource: "configuredTable", Check: cleanRoomsTable},
		{Name: "GetConfiguredTable", Kind: Read, Resource: "configuredTable", Lookup: "configuredTableIdentifier", By: "id"},
		{Name: "ListConfiguredTables", Kind: List, Resource: "configuredTable"},
		{Name: "UpdateConfiguredTable", Kind: Update, Resource: "configuredTable", Lookup: "configuredTableIdentifier", By: "id", Touch: []string{"updateTime"}, Check: cleanRoomsTable,
			Fields: []string{"name", "description", "tableReference", "allowedColumns", "analysisMethod", "selectedAnalysisMethods"}, CheckUpdate: crTableColumnsInUse, Handle: crUpdateConfiguredTable},
		{Name: "DeleteConfiguredTable", Kind: Delete, Resource: "configuredTable", Lookup: "configuredTableIdentifier", By: "id", CheckInUse: crTableInUse},
		{Name: "CreateConfiguredTableAnalysisRule", Kind: Native, Handle: crCreateRule},
		{Name: "GetConfiguredTableAnalysisRule", Kind: Native, Handle: crGetRule},
		{Name: "DeleteConfiguredTableAnalysisRule", Kind: Native, Handle: crDeleteRule},
		{Name: "CreateCollaboration", Kind: Native, Handle: crCreateCollaboration},
		{Name: "GetCollaboration", Kind: Read, Resource: "collaboration", Lookup: "collaborationIdentifier", By: "id"},
		{Name: "ListCollaborations", Kind: List, Resource: "collaboration", Filters: map[string]string{"memberStatus": "memberStatus"}},
		{Name: "UpdateCollaboration", Kind: Update, Resource: "collaboration", Lookup: "collaborationIdentifier", By: "id", Touch: []string{"updateTime"},
			Fields: []string{"name", "description", "analyticsEngine"}, Check: crCollaborationCheck},
		{Name: "DeleteCollaboration", Kind: Native, Handle: crDeleteCollaboration},
		{Name: "ListMembers", Kind: Native, Handle: crListMembers},
		{Name: "CreateMembership", Kind: Native, Handle: crCreateMembership},
		{Name: "GetMembership", Kind: Read, Resource: "membership", Lookup: "membershipIdentifier", Handle: crGetMembership, Described: true},
		{Name: "ListMemberships", Kind: List, Resource: "membership", Handle: crListMemberships, Described: true},
		{Name: "UpdateMembership", Kind: Native, Handle: crUpdateMembership},
		{Name: "DeleteMembership", Kind: Native, Handle: crDeleteMembership},
		{Name: "CreateConfiguredTableAssociation", Kind: Native, Handle: crCreateAssociation},
		{Name: "GetConfiguredTableAssociation", Kind: Read, Resource: "configuredTableAssociation", Parent: "membershipIdentifier", Lookup: "configuredTableAssociationIdentifier", Handle: crGetAssociation, Described: true},
		{Name: "ListConfiguredTableAssociations", Kind: List, Resource: "configuredTableAssociation", Parent: "membershipIdentifier", Handle: crListAssociations, Described: true},
		{Name: "DeleteConfiguredTableAssociation", Kind: Native, Handle: crDeleteAssociation},
		{Name: "StartProtectedQuery", Kind: Native, Handle: crStartQuery},
		{Name: "GetProtectedQuery", Kind: Native, Handle: crGetQuery},
		{Name: "ListProtectedQueries", Kind: Native, Handle: crListQueries},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: crTagKeys},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Implemented: collaborations (CreateCollaboration, GetCollaboration, ListCollaborations, UpdateCollaboration, DeleteCollaboration, ListMembers), memberships (CreateMembership, GetMembership, ListMemberships, UpdateMembership, DeleteMembership), configured tables (Create, Get, List, Update, Delete), their analysis rule (CreateConfiguredTableAnalysisRule, GetConfiguredTableAnalysisRule, DeleteConfiguredTableAnalysisRule), configured table associations (Create, Get, List, Delete), protected SQL queries (StartProtectedQuery, GetProtectedQuery, ListProtectedQueries) and TagResource, UntagResource and ListTagsForResource on collaborations, configured tables, memberships and associations. Every other official operation returns UnknownOperationException with HTTP 501, among them UpdateConfiguredTableAnalysisRule, UpdateConfiguredTableAssociation, UpdateProtectedQuery, DeleteMember, schemas, analysis templates, privacy budgets, change requests, ID mapping, protected jobs, association analysis rules and Clean Rooms ML.",
		"The simulator has one account, so the creator is the only member who can join: members other than the creator are stored with status INVITED and never join, and DeleteMember is not implemented. A new collaboration reports the creator as INVITED until the creator's CreateMembership makes it ACTIVE; the API reference read does not state the creator's initial status, so this is unverified. The creator cannot delete its membership while the collaboration exists (ConflictException, a simulator choice); DeleteCollaboration sets the creator's membership to COLLABORATION_DELETED and DeleteMembership then removes it with its protected queries, after its associations are deleted (ConflictException otherwise, a simulator choice). Up to 10 invited members per collaboration, 500 collaborations, 500 memberships and 250 configured tables per Region, 100 associations per membership, 100 allowed columns per table and 100 KB per analysis rule are the documented quotas (ServiceQuotaExceededException). One member may pay for query compute; without a named payer the members with CAN_QUERY pay, as documented. ML abilities and ML payment, dataEncryptionMetadata, PARQUET, member and distribute outputs, defaultJobResultConfiguration and the CLEAN_ROOMS_SQL engine (unavailable after July 16, 2025) are refused with ValidationException; autoApprovedChangeRequestTypes, jobLogStatus and queryLogStatus are stored but no change request is processed and no log is written. A collaboration stored by the previous release keeps its stored memberStatus, lists its creator with no abilities and cannot be joined (ValidationException).",
		"Only an AGGREGATION analysis rule is accepted (LIST, CUSTOM and additionalAnalyses REQUIRED are refused); its columns must be allowed columns of the table and a dimension column cannot also be a join or aggregate column. While a rule exists, UpdateConfiguredTable cannot remove a column it names, and a configured table with an association cannot be deleted (ConflictException). UpdateConfiguredTable also checks cleanrooms:UpdateConfiguredTableAllowedColumns and cleanrooms:UpdateConfiguredTableReference when those members are sent, create operations with tags check cleanrooms:TagResource on the new resource, and CreateMembership, UpdateMembership and CreateConfiguredTableAssociation check iam:PassRole on the role they name, as the service authorization reference lists. Association names are stored in lowercase. A Glue table reference must name a table of the local Glue Data Catalog in its Region (ResourceNotFoundException otherwise, at create and on an update that changes the reference); Athena references are stored unresolved and cannot be queried. Up to 200 tags per resource (the TagMap maximum of the model) and no key starting with aws: in any letter case (ValidationException).",
		"StartProtectedQuery runs inside the request and returns SUCCESS or FAILED at once (SUBMITTED, STARTED, CANCELLING, CANCELLED and TIMED_OUT never occur; totalDurationInMillis is 0 and computeConfiguration is only recorded). The membership must be ACTIVE with CAN_QUERY and CAN_RECEIVE_RESULTS, results go to S3 in CSV in the query's Region (allowedResultRegions must include it) at <keyPrefix>/<query id>/result.csv, a simulator choice, written with the membership's result role or, without one, with the caller's own s3:PutObject. The SQL is SELECT of dimension columns and COUNT, SUM or AVG (with DISTINCT as the rule allows) of one column, FROM one association name, an optional WHERE of = or <> comparisons joined by AND and an optional GROUP BY; joins, scalar functions, expressions, ORDER BY, LIMIT and everything else fail with MALFORMED_QUERY, as does a query the rule does not allow. Every output row whose group has fewer distinct values of an output constraint column than its minimum is removed. Rows are ordered by the group values and aggregate columns are named like sum(amount) unless aliased (simulator choices).",
		"The data is read with the association's role, which must trust cleanrooms.amazonaws.com and allow glue:GetTable on the Glue table, s3:ListBucket on the bucket and s3:GetObject on the objects (RESOURCE_ACCESS_DENIED otherwise). The Glue table must be in the query's Region, unpartitioned, TextInputFormat with LazySimpleSerDe (field.delim one character, default Ctrl-A), skip.header.line.count 0 or 1 and columns of type string, int, bigint or double (INVALID_RESOURCE otherwise). Objects directly under the table location whose names do not start with _ or . are read, at most 100 objects, 1 MiB and 10000 rows (INSUFFICIENT_COMPUTE, simulator limits); \\N and numbers that do not parse are NULL. A failed query writes nothing. A membership keeps at most 1000 protected queries (ServiceQuotaExceededException, a simulator choice) until it is deleted; lists return 50 items by default (a simulator choice).",
	},
}

// cleanRoomsML serves training datasets and configured model algorithms as
// stored records.
var cleanRoomsML = &Service{
	Model: "cleanroomsml", Title: "AWS Clean Rooms ML", IAMPrefix: "cleanrooms-ml", Issues: []int{62},
	Resources: []*Resource{
		{Kind: "trainingDataset", Shape: "GetTrainingDatasetResponse", Summary: "TrainingDatasetSummary", ID: "uuid",
			ARN:       "arn:{partition}:cleanrooms-ml:{region}:{account}:training-dataset/{id}",
			ARNMember: "trainingDatasetArn", NameMember: "name", Limit: 50,
			Generate: map[string]any{"createTime": "$now", "updateTime": "$now", "status": "ACTIVE"}},
		{Kind: "configuredModelAlgorithm", Shape: "GetConfiguredModelAlgorithmResponse", Summary: "ConfiguredModelAlgorithmSummary", ID: "uuid",
			ARN:       "arn:{partition}:cleanrooms-ml:{region}:{account}:configured-model-algorithm/{id}",
			ARNMember: "configuredModelAlgorithmArn", NameMember: "name", Limit: 50,
			Generate: map[string]any{"createTime": "$now", "updateTime": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateTrainingDataset", Kind: Create, Resource: "trainingDataset"},
		{Name: "GetTrainingDataset", Kind: Read, Resource: "trainingDataset", Lookup: "trainingDatasetArn"},
		{Name: "ListTrainingDatasets", Kind: List, Resource: "trainingDataset"},
		{Name: "DeleteTrainingDataset", Kind: Delete, Resource: "trainingDataset", Lookup: "trainingDatasetArn"},
		{Name: "CreateConfiguredModelAlgorithm", Kind: Create, Resource: "configuredModelAlgorithm"},
		{Name: "GetConfiguredModelAlgorithm", Kind: Read, Resource: "configuredModelAlgorithm", Lookup: "configuredModelAlgorithmArn"},
		{Name: "ListConfiguredModelAlgorithms", Kind: List, Resource: "configuredModelAlgorithm"},
		{Name: "DeleteConfiguredModelAlgorithm", Kind: Delete, Resource: "configuredModelAlgorithm", Lookup: "configuredModelAlgorithmArn"},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Training datasets and configured model algorithms are stored records: no data is read, no container image is pulled or run, no model is trained, no audience is generated and no inference runs. CreateTrainedModel, CreateAudienceModel, StartTrainedModelInferenceJob, StartAudienceGenerationJob, ML configurations, input channels and every other official operation return UnknownOperationException with HTTP 501.",
		"The IAM role, the AWS Glue references, the container image URI and the KMS key are stored without being resolved, assumed or checked, a training dataset is ACTIVE at once and the service offers no update operation for either resource. The limit of 50 of each kind per Region is local, and tags are stored from the create operations and by TagResource on the ARN.",
	},
}

// cloudSearch serves search domains over the Query protocol as stored
// records. The data plane (cloudsearchdomain) is not claimed.
var cloudSearch = &Service{
	Model: "cloudsearch", Title: "Amazon CloudSearch", IAMPrefix: "cloudsearch", Issues: []int{63},
	Resources: []*Resource{
		{Kind: "domain", Shape: "DomainStatus", ID: "name",
			ARN:       "arn:{partition}:cloudsearch:{region}:{account}:domain/{name}",
			ARNMember: "ARN", NameMember: "DomainName", Unique: true, Limit: 100,
			Generate: map[string]any{"DomainId": "$fmt:{account}/{name}", "Created": true, "Deleted": false, "Processing": false, "RequiresIndexDocuments": false}},
	},
	Ops: []Op{
		{Name: "CreateDomain", Kind: Create, Resource: "domain", Handle: cloudSearchDomains},
		{Name: "DescribeDomains", Kind: List, Resource: "domain", Names: "DomainNames", Handle: cloudSearchDomains},
		{Name: "DeleteDomain", Kind: Delete, Resource: "domain", Lookup: "DomainName", Set: map[string]any{"Deleted": true}, Handle: cloudSearchDomains},
		{Name: "DefineIndexField", Kind: Native, Handle: cloudSearchIndexFields},
		{Name: "DescribeIndexFields", Kind: Native, Handle: cloudSearchIndexFields},
		{Name: "DeleteIndexField", Kind: Native, Handle: cloudSearchIndexFields},
		{Name: "IndexDocuments", Kind: Native, Handle: cloudSearchIndexFields},
	},
	Bounds: []string{
		"Search domains, text index fields and uploaded documents are stored records served by a bounded local index. Implemented are CreateDomain, DescribeDomains, DeleteDomain, DefineIndexField, DescribeIndexFields, DeleteIndexField and IndexDocuments, plus the CloudSearch Domain data plane (UploadDocuments and a simple Search) at the endpoints DescribeDomains returns. Every other official operation returns UnknownOperationException with HTTP 501, including expressions, suggesters, analysis schemes, access policies, scaling, availability, endpoint options, BuildSuggesters, tags and ListDomainNames. No search instance exists and the instance type, partition count and replication limits are never reported.",
		"Only text index fields are served; IndexFieldName is 3 to 64 characters of a-z, 0-9 and underscore beginning with a letter and not the reserved name score (the 3 character minimum is from the developer guide, the model only states 1). Other field types, dynamic field names and every text option except ReturnEnabled (default true) are refused with ValidationException, so Describe output can always be sent back to DefineIndexField. A domain holds at most 8 index fields, then LimitExceededException; that limit is the simulator's own. DefineIndexField replaces a field of the same name and is pending: State is RequiresIndexDocuments until IndexDocuments deploys it. DeleteIndexField of a deployed field is pending (PendingDeletion true) until IndexDocuments; a field that was never deployed is removed at once and reported with State Active and PendingDeletion false, because nothing is left to deploy. IndexDocuments completes inside the call, so Processing is never reported and FailedToValidate never occurs. It returns the names of the fields whose change it deployed, so a second call returns an empty list; whether AWS lists fields that did not change is unverified. Unknown domains and fields fail with ResourceNotFoundException (HTTP 409).",
		"DocService and SearchService are reported only after IndexDocuments, as /_cloudsearch/REGION/DOMAIN/CREATION/doc and /search, using the scheme and numeric loopback socket that accepted the request and never from a client Host header. Unlike AWS, the endpoint carries a scheme and a path because a local port has no host name; a SDK client uses it as its endpoint_url. The path names the Region, the domain and its creation, so an endpoint of a deleted or recreated domain, of another Region, or used for the other purpose is refused. DescribeDomains reports RequiresIndexDocuments true while any field differs from its deployed copy. A deleted domain is returned with Deleted true and no longer listed, whereas AWS keeps it listed for several minutes, and its fields and documents are removed with it. A domain created before this release has no fields and no endpoints.",
		"UploadDocuments accepts only application/json: one array of 1 to 64 add and delete operations (a simulator limit), at most 262144 bytes, each field value a string of at most 4096 UTF-8 bytes, each add carrying 1 to 8 deployed text fields, and a domain holds at most 1024 documents; all five limits are the simulator's own, AWS allows 5 MB batches. Ids are 1 to 128 characters of letters, digits and _ / # : = ; ? @ & -. The version and lang members, arrays, numbers, XML, repeated members and fields that are not deployed are refused with DocumentServiceException (HTTP 400, 413 for an oversize body); a refused batch stores nothing. Data plane requests that are not UploadDocuments or Search, such as Suggest, get HTTP 404 with the SearchException or DocumentServiceException type, a wrong method gets 405, a request with credentials other than the dummy TCSIM ones 403, and one for another Region 400, and a denial 403. Operations apply in order, an add replaces every field of the document, and the response reports the submitted add and delete counts. Documents keep their values when a field leaves the index, but only deployed fields are searched or returned.",
		"Search takes its parameters in a GET query string or, as botocore sends it, in a form-encoded POST body of at most 16 KiB, and serves the simple parser for one alphanumeric word (1 to 128 characters) matched case-insensitively against whole words of every deployed text field, a word being a run of Unicode letters and digits. Unlike AWS, whose text fields use the _en_default_ analysis scheme, there is no stemming, stop word removal or synonym handling: heist does not match heists and the matches. Hits are ordered by id, found counts all matches, start is 0 to 1024 and size is 0 to 100 with a default of 10 (the caps are the simulator's own; the default is documented by AWS). return takes _all_fields (default), _no_fields or distinct returnable deployed field names, and fields are returned as lists of strings. Phrases, prefixes, operators, other query parsers, cursor, sort, filters, facets, highlights, expressions, statistics and partial results are refused with SearchException (HTTP 400), and the response carries no status member because no timing is measured. Data plane calls are authorized as cloudsearch:document and cloudsearch:search on the domain ARN before any domain is looked up; every refused call changes nothing.",
	},
}

// dataZone serves domains and projects as stored records, and custom asset
// types, assets, listings, subscription requests and subscriptions natively.
// See datazone.go.
var dataZone = &Service{
	Model: "datazone", Title: "Amazon DataZone", IAMPrefix: "datazone", Issues: []int{67},
	Resources: []*Resource{
		{Kind: "domain", Shape: "GetDomainOutput", Summary: "DomainSummary", ID: "alnum:14:dzd_",
			ARN:       "arn:{partition}:datazone:{region}:{account}:domain/{id}",
			ARNMember: "arn", NameMember: "name", IDMember: "id", Unique: true, Limit: 10,
			Generate: map[string]any{"status": "AVAILABLE", "createdAt": "$now", "lastUpdatedAt": "$now", "managedAccountId": "$account", "domainVersion": "V1"}},
		{Kind: "project", Shape: "GetProjectOutput", Summary: "ProjectSummary", ID: "alnum:14", Parent: "domain", ParentMember: "domainId",
			ARN:        "arn:{partition}:datazone:{region}:{account}:domain/{parent}/project/{id}",
			NameMember: "name", IDMember: "id", Unique: true, Limit: 100,
			Generate: map[string]any{"domainId": "$parentId", "createdBy": "$principal", "projectStatus": "ACTIVE", "createdAt": "$now", "lastUpdatedAt": "$now", "updatedAt": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateDomain", Kind: Create, Resource: "domain", Check: dataZoneDomain},
		{Name: "GetDomain", Kind: Read, Resource: "domain", Lookup: "identifier"},
		{Name: "ListDomains", Kind: List, Resource: "domain", Filters: map[string]string{"status": "status"}},
		{Name: "UpdateDomain", Kind: Update, Resource: "domain", Lookup: "identifier", Touch: []string{"lastUpdatedAt"}, Accept: []string{"clientToken"}, Check: dataZoneDomain,
			Fields: []string{"description", "domainExecutionRole", "name", "serviceRole", "singleSignOn"}},
		{Name: "DeleteDomain", Kind: Delete, Resource: "domain", Lookup: "identifier", Accept: []string{"clientToken", "skipDeletionCheck"}, Set: map[string]any{"status": "DELETING"}},
		{Name: "CreateProject", Kind: Create, Resource: "project", Parent: "domainIdentifier", Check: dataZoneProject},
		{Name: "GetProject", Kind: Read, Resource: "project", Parent: "domainIdentifier", Lookup: "identifier"},
		{Name: "ListProjects", Kind: List, Resource: "project", Parent: "domainIdentifier", Filters: map[string]string{"name": "name"}},
		{Name: "UpdateProject", Kind: Update, Resource: "project", Parent: "domainIdentifier", Lookup: "identifier", Touch: []string{"lastUpdatedAt", "updatedAt"}, Check: dataZoneProject,
			Fields: []string{"description", "name"}},
		{Name: "DeleteProject", Kind: Delete, Resource: "project", Parent: "domainIdentifier", Lookup: "identifier", Accept: []string{"skipDeletionCheck"}, CheckInUse: dzProjectInUse},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
		{Name: "CreateAssetType", Kind: Native, Handle: dzCreateAssetType},
		{Name: "GetAssetType", Kind: Native, Handle: dzGetAssetType},
		{Name: "DeleteAssetType", Kind: Native, Handle: dzDeleteAssetType},
		{Name: "CreateAsset", Kind: Native, Handle: dzCreateAsset},
		{Name: "CreateAssetRevision", Kind: Native, Handle: dzCreateAssetRevision},
		{Name: "GetAsset", Kind: Native, Handle: dzGetAsset},
		{Name: "ListAssetRevisions", Kind: Native, Handle: dzListAssetRevisions},
		{Name: "DeleteAsset", Kind: Native, Handle: dzDeleteAsset},
		{Name: "CreateListingChangeSet", Kind: Native, Handle: dzCreateListingChangeSet},
		{Name: "GetListing", Kind: Native, Handle: dzGetListing},
		{Name: "SearchListings", Kind: Native, Handle: dzSearchListings},
		{Name: "CreateSubscriptionRequest", Kind: Native, Handle: dzCreateSubscriptionRequest},
		{Name: "GetSubscriptionRequestDetails", Kind: Native, Handle: dzGetSubscriptionRequest},
		{Name: "ListSubscriptionRequests", Kind: Native, Handle: dzListSubscriptionRequests},
		{Name: "AcceptSubscriptionRequest", Kind: Native, Handle: dzDecide},
		{Name: "RejectSubscriptionRequest", Kind: Native, Handle: dzDecide},
		{Name: "DeleteSubscriptionRequest", Kind: Native, Handle: dzDeleteSubscriptionRequest},
		{Name: "ListSubscriptions", Kind: Native, Handle: dzListSubscriptions},
		{Name: "GetSubscription", Kind: Native, Handle: dzGetSubscription},
		{Name: "RevokeSubscription", Kind: Native, Handle: dzRevokeSubscription},
	},
	Bounds: []string{
		"Domains, projects, custom asset types, assets with their revisions, asset listings, subscription requests and subscriptions are stored records. Implemented besides the domain, project and tag operations are CreateAssetType, GetAssetType, DeleteAssetType, CreateAsset, CreateAssetRevision, GetAsset, ListAssetRevisions, DeleteAsset, CreateListingChangeSet, GetListing, SearchListings, CreateSubscriptionRequest, GetSubscriptionRequestDetails, ListSubscriptionRequests, AcceptSubscriptionRequest, RejectSubscriptionRequest, DeleteSubscriptionRequest, ListSubscriptions, GetSubscription and RevokeSubscription. Every other official operation returns UnknownOperationException with HTTP 501, including form types, glossaries, data sources, environments, data products, subscription grants and targets, CancelSubscription and UpdateSubscriptionRequest. No data portal, data source, environment or connection exists, no portalUrl or rootDomainUnitId is returned, and an approved subscription grants nothing: no S3, Lake Formation, Redshift, Glue or IAM permission is created or changed. A domain is AVAILABLE at once, DeleteDomain returns the domain with status DELETING and removes it, and a project is ACTIVE at once.",
		"A project has one member, its owner: the principal that called CreateProject, which createdBy reports. A project stored by the previous release says createdBy simulator and is owned by the team administrator, not by any participant. IAM comes first: each of the twenty operations above asks for datazone:<operation> on * (the service authorization reference lists no resource type and no dependent action for them) before the domain is read, so a denied caller learns nothing. Membership then decides: asset types, assets, revisions, publishing, accepting, rejecting and revoking belong to the owner of the owning (publishing) project; CreateSubscriptionRequest and DeleteSubscriptionRequest to the owner of the subscribing project; GetSubscriptionRequestDetails and GetSubscription to either; SearchListings and GetListing to the owner of any project of the domain. Anyone else gets AccessDeniedException (HTTP 403) once the record was found, so a caller IAM allows can tell an existing record (403) from a missing one (404). ListSubscriptionRequests and ListSubscriptions return only records of the caller's projects. Project members, roles, users, groups, IAM Identity Center and authorization policies are not implemented.",
		"Asset types take an empty formsInput (anything else is ValidationException), have names of letters, digits and underscores so that the name is a valid typeIdentifier, have revision 1 and are unique within the domain, as the API reference requires (ConflictException); AWS lists AssetCommonDetailsForm in formsOutput, the simulator returns an empty formsOutput. Managed types (amazon.datazone.*), form types, metadata forms, glossary terms, externalIdentifier and predictionConfiguration are refused with ValidationException, and an asset uses a type of its own project. CreateAssetRevision adds the next revision with the given name and description (an omitted description is empty, not copied), GetAsset reads the latest or a given revision and ListAssetRevisions lists revisions in ascending order. An asset type that an asset uses cannot be deleted (ConflictException). A project that owns asset types or assets, or is a party to a subscription request, cannot be deleted: DeleteProject declares no ConflictException and answers ValidationException, whether or not skipDeletionCheck is sent.",
		"CreateListingChangeSet publishes or unpublishes an asset (entityType ASSET; DATA_PRODUCT is refused) and completes inside the call, so a listing is ACTIVE or INACTIVE and never CREATING. An asset has one listing ID; publishing another asset revision, or publishing after an unpublish, adds a listing revision, and publishing the listed revision again changes nothing. entityRevision is refused on UNPUBLISH, unpublishing an asset that was never published is ResourceNotFoundException and unpublishing an inactive listing ConflictException. A listing name is at most 64 characters (ListingName in the model), so publishing an asset revision with a longer name is ValidationException. A new asset revision changes neither the listing nor the requests made for it until it is published. SearchListings returns the ACTIVE listings of the domain in publish order, matching searchText case-insensitively as a substring of the listed name or description, with no semantic search, ranking or quoting rules; filters, aggregations, searchIn, sort and additionalAttributes are refused with ValidationException, and totalMatchCount counts every match. GetListing reads the current or a given listing revision, ACTIVE or INACTIVE.",
		"CreateSubscriptionRequest takes one listing and one project; users, groups, assetScopes, assetPermissions and metadataForms are refused with ValidationException. The listing must be ACTIVE (ConflictException otherwise), the subscribing project must differ from the publishing project (ValidationException), and a project holds at most one pending request and one approved subscription per listing (ConflictException). A requester who owns both projects is approved at once, as the user guide describes for a member of both projects: the request is ACCEPTED and an APPROVED subscription is stored in the same transaction. Otherwise the request stays PENDING until the publishing project accepts or rejects it, once; accepting refuses (ConflictException) when the listing was unpublished or published again since the request, and assetScopes and assetPermissions are refused. Accepting stores one APPROVED subscription with its own ID. DeleteSubscriptionRequest removes a PENDING or REJECTED request of the caller's subscribing project and refuses an ACCEPTED one (ConflictException). RevokeSubscription moves an APPROVED subscription to REVOKED, refuses retainPermissions true because nothing was granted, and a revoked subscription is never approved again; CANCELLED never occurs because CancelSubscription is not implemented. ListSubscriptionRequests lists PENDING and ListSubscriptions APPROVED records unless status is given (both documented defaults), filtered by owningProjectId (the subscribing project), approverProjectId (the publishing project), subscribedListingId and subscriptionRequestIdentifier, ordered by sortBy (CREATED_AT unless given) and sortOrder (ASCENDING unless given; both defaults are the simulator's choice) with ties in creation order; owningUserId and owningGroupId are refused.",
		"DeleteAsset refuses (ConflictException) while the listing of the asset has an approved subscription or a pending request, because the user guide requires revoking subscriptions first; it then removes the asset, its revisions, its listing and the finished requests and subscriptions of that listing in one transaction. clientToken is honoured on CreateAsset, CreateAssetRevision, CreateListingChangeSet and CreateSubscriptionRequest per caller and domain for 24 hours (the simulator's choice): the same input returns the recorded result, and other input or a record deleted since is ConflictException. Simulator limits: 64 asset types and 256 assets per domain (ServiceQuotaExceededException; the documented quotas are 1,000 and 1,000,000), 32 revisions per asset (ConflictException, because CreateAssetRevision declares no quota error), 32 revisions per listing and 512 subscription requests of any status per domain (ServiceQuotaExceededException). A page holds up to maxResults (1 to 50, 50 when omitted, the simulator's choice); a nextToken is bound to the operation, Region, caller, domain and filters, and a sorted list continues at an offset, so records that change between pages can move. Times come from the engine clock in milliseconds and nothing runs in the background.",
		"Domains use no IAM Identity Center: singleSignOn with type IAM_IDC is refused. The execution role, service role and KMS key are stored without being resolved and nothing is encrypted. A domain with projects cannot be deleted even when skipDeletionCheck is sent, which is otherwise accepted without effect.",
		"Projects accept only a name and a description. domainUnitId, projectProfileId, glossaryTerms, resourceTags, userParameters and environmentDeploymentDetails refer to units, profiles, terms or environments that do not exist and are refused; project names are unique within a domain, and the project ARN used for authorization of the project operations (domain/<domain id>/project/<project id>) is a simulator form because projects have no ARN. ListProjects accepts only the name filter, and the limits of 10 domains per Region and 100 projects per domain are local. Tags apply to domains by ARN. The domain and project operations keep the authorization of the previous release: IAM only, without a membership check, so any caller IAM allows can rename or delete a project another principal owns once it holds no DataZone records.",
	},
}

// dataZoneDomain refuses identity-provider integration the simulator lacks.
func dataZoneDomain(input map[string]any) error {
	if sso, ok := input["singleSignOn"].(map[string]any); ok && sso["type"] == "IAM_IDC" {
		return Failure("ValidationException", "IAM Identity Center sign-in is not supported; use type DISABLED or leave singleSignOn out.")
	}
	return nil
}

// dataZoneProject keeps projects free of references to resources that do
// not exist in the stored model.
func dataZoneProject(input map[string]any) error {
	for _, member := range []string{"domainUnitId", "projectProfileId", "projectProfileVersion", "glossaryTerms", "resourceTags", "userParameters", "environmentDeploymentDetails"} {
		if _, ok := input[member]; ok {
			return Failure("ValidationException", member+" is not supported by the simulator.")
		}
	}
	return nil
}

// emr serves security configurations and the account's block public access
// setting, and clusters with S3DistCp steps. See emr_cluster.go.
var emr = &Service{
	Model: "emr", Title: "Amazon EMR", IAMPrefix: "elasticmapreduce", Issues: []int{68},
	Resources: []*Resource{
		{Kind: "securityConfiguration", Shape: "DescribeSecurityConfigurationOutput", Summary: "SecurityConfigurationSummary", ID: "name",
			ARN:        "arn:{partition}:elasticmapreduce:{region}:{account}:securityconfiguration/{name}",
			NameMember: "Name", Unique: true, Limit: 100,
			Generate: map[string]any{"CreationDateTime": "$now"}},
		{Kind: "blockPublicAccess", Shape: "GetBlockPublicAccessConfigurationOutput", Singleton: true, ID: "name",
			ARN: "arn:{partition}:elasticmapreduce:{region}:{account}:blockpublicaccessconfiguration", NameMember: "BlockPublicAccessConfiguration",
			Generate: map[string]any{
				"BlockPublicAccessConfiguration": map[string]any{"BlockPublicSecurityGroupRules": true,
					"PermittedPublicSecurityGroupRuleRanges": []any{map[string]any{"MinRange": 22, "MaxRange": 22}}},
				"BlockPublicAccessConfigurationMetadata": map[string]any{"CreationDateTime": "1970-01-01T00:00:00Z", "CreatedByArn": "arn:aws:iam::000000000000:root"}}},
	},
	Ops: []Op{
		{Name: "CreateSecurityConfiguration", Kind: Create, Resource: "securityConfiguration", Check: emrSecurityConfiguration},
		{Name: "DescribeSecurityConfiguration", Kind: Read, Resource: "securityConfiguration", Lookup: "Name"},
		{Name: "ListSecurityConfigurations", Kind: List, Resource: "securityConfiguration"},
		{Name: "DeleteSecurityConfiguration", Kind: Delete, Resource: "securityConfiguration", Lookup: "Name"},
		{Name: "PutBlockPublicAccessConfiguration", Kind: Put, Resource: "blockPublicAccess", Check: emrBlockPublicAccess},
		{Name: "GetBlockPublicAccessConfiguration", Kind: Read, Resource: "blockPublicAccess"},
		{Name: "RunJobFlow", Kind: Native, Handle: emrOperation, Check: emrCheckRun},
		{Name: "ListClusters", Kind: Native, Handle: emrOperation},
		{Name: "DescribeCluster", Kind: Native, Handle: emrOperation},
		{Name: "AddJobFlowSteps", Kind: Native, Handle: emrOperation, Check: emrCheckAddSteps},
		{Name: "ListSteps", Kind: Native, Handle: emrOperation},
		{Name: "DescribeStep", Kind: Native, Handle: emrOperation},
		{Name: "CancelSteps", Kind: Native, Handle: emrOperation, Check: emrCheckCancel},
		{Name: "TerminateJobFlows", Kind: Native, Handle: emrOperation, Check: emrCheckTerminate},
	},
	Bounds: []string{
		"Security configurations and the Regional block public access setting are stored records. RunJobFlow, ListClusters, DescribeCluster, AddJobFlowSteps, ListSteps, DescribeStep, CancelSteps and TerminateJobFlows serve clusters and steps backed by SQLite; every other official operation (including AddTags, instance group and fleet operations, notebooks and Studio) returns UnknownOperationException with HTTP 501. No instance, Hadoop, Spark or JVM exists and no log is written.",
		"Only emr-6.15.0 with one MASTER m5.xlarge ON_DEMAND instance is accepted; StepConcurrencyLevel must be 1 and TerminationProtected false. Applications, Configurations, LogUri, BootstrapActions, SecurityConfiguration, key, subnet, Spot, fleets and every other member are refused with ValidationException, not ignored. ServiceRole must be an existing native IAM role that trusts elasticmapreduce.amazonaws.com. JobFlowRole must be an existing native instance profile whose single role has the profile's name and trusts ec2.amazonaws.com. The caller needs iam:PassRole for both roles; RunJobFlow itself asks for no tagging action, and the tagging action AddTags is not bound.",
		"The only step is S3DistCp: Jar command-runner.jar, ActionOnFailure CONTINUE, Args exactly [s3-dist-cp, --src=s3://BUCKET/PREFIX/, --dest=s3://BUCKET/PREFIX/] with literal prefixes ending in a slash, no empty, dot or dot-dot segments, no wildcards, and no overlap inside one bucket. A step copies the current objects of the source prefix to the destination in the cluster's Region, keeping relative keys, bytes and Content-Type, as a new S3 version for each file, with the permissions of the instance profile role: s3:ListBucket on the source bucket, s3:GetObject on each source key, s3:PutObject on each destination key (an explicit deny applies). Zero-byte keys ending in a slash are not copied. A step copies at most 16 files and 8 MiB in total, a simulator limit, and fails with FailureDetails otherwise (AccessDenied, NoSuchBucket, NoInput, LimitExceeded, InvalidInstanceProfile, KeyTooLong). A step is all or nothing: AWS may leave a partial copy after a failure, the simulator writes nothing. Buckets are resolved when the step runs, not when it is accepted.",
		"Nothing runs in the background. Times are simulator choices: a cluster is STARTING for 2 seconds, a step starts at least 3 seconds after submission, a cancel request is CANCEL_PENDING for 1 second and TERMINATING lasts 1 second. A due step runs inside the first request that reads its cluster, so its Start and End times are that request's time, and its work is serialized so it runs once. RunJobFlow runs no step of another cluster: it counts the live clusters of the Region from stored state at the engine clock, so a cluster whose due step no request has read yet counts as live. RUNNING means a step is waiting, WAITING a kept-alive cluster without one; a cluster that is not kept alive terminates (ALL_STEPS_COMPLETED) when its queue is empty. CancelSteps cancels only a step that has not started; both StepCancellationOption values behave alike. Pending steps of a terminated cluster become CANCELLED.",
		"Simulator limits: 64 live clusters per Region (ValidationException beyond), 256 steps per cluster, 16 steps per request, 8 tags, 256 step IDs for CancelSteps and 10 cluster IDs for TerminateJobFlows (both documented), 10 step IDs in a ListSteps filter, 50 results per page with a Marker bound to the operation, caller, Region, cluster and filters. The newest 256 terminated clusters per Region are kept and older ones are deleted when the next RunJobFlow arrives. Unknown or other-Region clusters answer InvalidRequestException (reads, CancelSteps) or ValidationException (RunJobFlow, AddJobFlowSteps, TerminateJobFlows); denial comes before existence. RunJobFlow is not idempotent. The elasticmapreduce:ExecutionRoleArn member of AddJobFlowSteps is refused.",
		"A security configuration is a JSON document that must parse as an object; its contents are stored without being checked against EMR's encryption, authentication and authorization schema, and no certificate, key or role it names is resolved. It cannot be updated and has no tags, and its ARN is a simulator form used only for authorization, because AWS gives security configurations none.",
		"The block public access setting defaults to blocking public security group rules with port 22 permitted, as AWS does. After PutBlockPublicAccessConfiguration, the metadata reports the time of the change and the account root ARN as the creator because the simulator does not authenticate callers, and the default reports a creation time of 0. Port ranges must have MinRange not above MaxRange and must not repeat. The limit of 100 security configurations per Region is local.",
	},
}

// emrSecurityConfiguration requires the document to be a JSON object.
func emrSecurityConfiguration(input map[string]any) error {
	document, _ := input["SecurityConfiguration"].(string)
	var parsed map[string]any
	if err := json.Unmarshal([]byte(document), &parsed); err != nil || parsed == nil {
		return Failure("InvalidRequestException", "SecurityConfiguration must be a JSON object.")
	}
	return nil
}

// emrBlockPublicAccess validates the permitted port ranges and records the
// change in the metadata AWS reports.
func emrBlockPublicAccess(input map[string]any) error {
	config, _ := input["BlockPublicAccessConfiguration"].(map[string]any)
	ranges, _ := config["PermittedPublicSecurityGroupRuleRanges"].([]any)
	seen := map[[2]int64]bool{}
	for _, value := range ranges {
		entry, _ := value.(map[string]any)
		low, _ := entry["MinRange"].(int64)
		high := low
		if upper, ok := entry["MaxRange"].(int64); ok {
			high = upper
		}
		if low > high || seen[[2]int64{low, high}] {
			return Failure("InvalidRequestException", "Port ranges need MinRange not above MaxRange and must not repeat.")
		}
		seen[[2]int64{low, high}] = true
	}
	input["BlockPublicAccessConfigurationMetadata"] = map[string]any{
		"CreationDateTime": time.Now().UTC().Format(time.RFC3339Nano), "CreatedByArn": "arn:aws:iam::000000000000:root"}
	return nil
}

// emrServerless serves applications as stored configuration.
var emrServerless = &Service{
	Model: "emr-serverless", Title: "Amazon EMR Serverless", IAMPrefix: "emr-serverless", Issues: []int{68},
	Resources: []*Resource{
		{Kind: "application", Shape: "Application", Summary: "ApplicationSummary", ID: "alnum:16",
			ARN:       "arn:{partition}:emr-serverless:{region}:{account}:/applications/{id}",
			ARNMember: "arn", NameMember: "name", IDMember: "applicationId", Limit: 50,
			Generate: map[string]any{"id": "$id", "state": "CREATED", "createdAt": "$now", "updatedAt": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateApplication", Kind: Create, Resource: "application", Check: emrServerlessImageScope},
		{Name: "GetApplication", Kind: Read, Resource: "application", Lookup: "applicationId"},
		{Name: "ListApplications", Kind: List, Resource: "application"},
		{Name: "UpdateApplication", Kind: Update, Resource: "application", Lookup: "applicationId", Touch: []string{"updatedAt"}, Accept: []string{"clientToken"}, Check: emrServerlessImageScope,
			Fields: []string{"initialCapacity", "maximumCapacity", "autoStartConfiguration", "autoStopConfiguration", "networkConfiguration", "architecture",
				"imageConfiguration", "workerTypeSpecifications", "interactiveConfiguration", "releaseLabel", "runtimeConfiguration", "monitoringConfiguration",
				"schedulerConfiguration", "identityCenterConfiguration"}},
		{Name: "DeleteApplication", Kind: Delete, Resource: "application", Lookup: "applicationId"},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Applications are stored records: no capacity is provisioned, no Spark or Hive driver exists and no job runs. An application stays CREATED, never starts or stops, and has no stateDetails. StartApplication, StopApplication, StartJobRun, CancelJobRun, job run listings, GetDashboardForJobRun and every other official operation return UnknownOperationException with HTTP 501.",
		"The release label, network configuration, image, runtime configuration, monitoring settings, KMS key and IAM Identity Center application are stored without being resolved or checked, and the application type is stored as given. UpdateApplication replaces the supplied members and keeps the rest, and an application is deleted in any state. The limit of 50 applications per Region is local, and tags are stored from CreateApplication and by TagResource on the ARN.",
	},
}

// emrServerlessImageScope rejects conflicting image scopes in the same request.
func emrServerlessImageScope(input map[string]any) error {
	if _, hasGlobal := input["imageConfiguration"]; !hasGlobal {
		return nil
	}
	workers, _ := input["workerTypeSpecifications"].(map[string]any)
	for _, worker := range workers {
		spec, _ := worker.(map[string]any)
		if _, hasImage := spec["imageConfiguration"]; hasImage {
			return invalid("Specify imageConfiguration for all workers or per worker type, not both in the same request.")
		}
	}
	return nil
}

// emrContainers serves virtual clusters, job templates and security
// configurations as stored records.
var emrContainers = &Service{
	Model: "emr-containers", Title: "Amazon EMR on EKS", IAMPrefix: "emr-containers", Issues: []int{68},
	Resources: []*Resource{
		{Kind: "virtualCluster", Shape: "VirtualCluster", ID: "alnum:25",
			ARN:       "arn:{partition}:emr-containers:{region}:{account}:/virtualclusters/{id}",
			ARNMember: "arn", NameMember: "name", IDMember: "id", Limit: 50,
			Generate: map[string]any{"state": "RUNNING", "createdAt": "$now"}},
		{Kind: "jobTemplate", Shape: "JobTemplate", ID: "alnum:25",
			ARN:       "arn:{partition}:emr-containers:{region}:{account}:/jobtemplates/{id}",
			ARNMember: "arn", NameMember: "name", IDMember: "id", Limit: 100,
			Generate: map[string]any{"createdAt": "$now"}},
		{Kind: "securityConfiguration", Shape: "SecurityConfiguration", ID: "alnum:25",
			ARN:       "arn:{partition}:emr-containers:{region}:{account}:/securityconfigurations/{id}",
			ARNMember: "arn", NameMember: "name", IDMember: "id", Limit: 50,
			Generate: map[string]any{"createdAt": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateVirtualCluster", Kind: Create, Resource: "virtualCluster"},
		{Name: "DescribeVirtualCluster", Kind: Read, Resource: "virtualCluster", Lookup: "id"},
		{Name: "ListVirtualClusters", Kind: List, Resource: "virtualCluster"},
		{Name: "DeleteVirtualCluster", Kind: Delete, Resource: "virtualCluster", Lookup: "id"},
		{Name: "CreateJobTemplate", Kind: Create, Resource: "jobTemplate"},
		{Name: "DescribeJobTemplate", Kind: Read, Resource: "jobTemplate", Lookup: "id"},
		{Name: "ListJobTemplates", Kind: List, Resource: "jobTemplate"},
		{Name: "DeleteJobTemplate", Kind: Delete, Resource: "jobTemplate", Lookup: "id"},
		{Name: "CreateSecurityConfiguration", Kind: Create, Resource: "securityConfiguration"},
		{Name: "DescribeSecurityConfiguration", Kind: Read, Resource: "securityConfiguration", Lookup: "id"},
		{Name: "ListSecurityConfigurations", Kind: List, Resource: "securityConfiguration"},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Virtual clusters, job templates and security configurations are stored records: the EKS cluster and namespace a virtual cluster names are not contacted or checked, no job runs, and no managed endpoint exists. StartJobRun, CancelJobRun, DescribeJobRun, ListJobRuns, managed endpoint operations, GetManagedEndpointSessionCredentials and every other official operation return UnknownOperationException with HTTP 501.",
		"A virtual cluster is RUNNING at once and DeleteVirtualCluster removes it, whereas AWS keeps it listed as TERMINATED; ListVirtualClusters offers no filters: containerProviderId, containerProviderType and the other official filters are refused with ValidationException rather than answered with an empty list, because the stored record keeps the container provider nested and the filters could not match it. securityConfigurationId on a virtual cluster, the execution role, KMS key and everything inside jobTemplateData and securityConfigurationData are stored without being resolved, so a virtual cluster may name a missing security configuration, and createdBy and decryptionError are never reported.",
		"The service offers no operation to delete a security configuration, so one lasts until the Region's records are reset, and a job template is deleted whether or not a job uses it. The limits of 50 virtual clusters, 100 job templates and 50 security configurations per Region are local, and tags are stored from the create operations and by TagResource on the ARN.",
	},
}

// lakeFormation serves LF-tags, LF-tag expressions, data lake settings and
// registered locations as stored configuration, and permissions on Data
// Catalog databases and tables (lakeformation_permissions.go).
var lakeFormation = &Service{
	Model: "lakeformation", Title: "AWS Lake Formation", IAMPrefix: "lakeformation", Issues: []int{72},
	AccountMembers: []string{"CatalogId"},
	Resources: []*Resource{
		{Kind: "lfTag", Shape: "LFTagPair", ID: "name",
			ARN:        "arn:{partition}:lakeformation:{region}:{account}:lftag/{name}",
			NameMember: "TagKey", Unique: true, Limit: 1000,
			Generate: map[string]any{"CatalogId": "$account"}},
		{Kind: "lfTagExpression", Shape: "LFTagExpression", ID: "name",
			ARN:        "arn:{partition}:lakeformation:{region}:{account}:lftagexpression/{name}",
			NameMember: "Name", Unique: true, Limit: 1000,
			Generate: map[string]any{"CatalogId": "$account"}},
		{Kind: "dataLakeSettings", Shape: "GetDataLakeSettingsResponse", Singleton: true, ID: "name",
			ARN: "arn:{partition}:lakeformation:{region}:{account}:datalakesettings", NameMember: "DataLakeSettings",
			Generate: map[string]any{"DataLakeSettings": lakeFormationInitialSettings}},
		{Kind: "registeredResource", Shape: "ResourceInfo", ID: "name",
			ARN:        "arn:{partition}:lakeformation:{region}:{account}:registeredresource/{name}",
			NameMember: "ResourceArn", Unique: true, Limit: 100,
			Generate: map[string]any{"LastModified": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateLFTag", Kind: Create, Resource: "lfTag", Check: lakeFormationTag},
		{Name: "GetLFTag", Kind: Read, Resource: "lfTag", Lookup: "TagKey"},
		{Name: "ListLFTags", Kind: List, Resource: "lfTag"},
		{Name: "DeleteLFTag", Kind: Delete, Resource: "lfTag", Lookup: "TagKey"},
		{Name: "CreateLFTagExpression", Kind: Create, Resource: "lfTagExpression"},
		{Name: "GetLFTagExpression", Kind: Read, Resource: "lfTagExpression", Lookup: "Name"},
		{Name: "ListLFTagExpressions", Kind: List, Resource: "lfTagExpression"},
		{Name: "UpdateLFTagExpression", Kind: Update, Resource: "lfTagExpression", Lookup: "Name", Fields: []string{"Description", "Expression"}},
		{Name: "DeleteLFTagExpression", Kind: Delete, Resource: "lfTagExpression", Lookup: "Name"},
		{Name: "GetDataLakeSettings", Kind: Read, Resource: "dataLakeSettings"},
		{Name: "PutDataLakeSettings", Kind: Put, Resource: "dataLakeSettings", Check: lakeFormationSettings},
		{Name: "RegisterResource", Kind: Create, Resource: "registeredResource", Check: lakeFormationRegister},
		{Name: "DescribeResource", Kind: Read, Resource: "registeredResource", Lookup: "ResourceArn"},
		{Name: "ListResources", Kind: List, Resource: "registeredResource"},
		{Name: "UpdateResource", Kind: Update, Resource: "registeredResource", Lookup: "ResourceArn", Touch: []string{"LastModified"},
			Fields: []string{"RoleArn", "WithFederation", "HybridAccessEnabled"}},
		{Name: "DeregisterResource", Kind: Delete, Resource: "registeredResource", Lookup: "ResourceArn"},
		{Name: "GrantPermissions", Kind: Native, Handle: lakeFormationChange},
		{Name: "RevokePermissions", Kind: Native, Handle: lakeFormationChange},
		{Name: "ListPermissions", Kind: Native, Handle: lakeFormationList},
	},
	Bounds: []string{
		"LF-tags, LF-tag expressions, the Regional data lake settings and registered Amazon S3 locations are stored records. LF-tag assignment to resources, batch grants, data cells filters, opt-ins, transactions, query planning, temporary credentials and every other official operation return UnknownOperationException with HTTP 501, so LF-tags and registered locations change what no principal may do.",
		"GrantPermissions, RevokePermissions and ListPermissions keep permissions on AWS Glue Data Catalog databases, tables and all tables of a database, and Glue GetTable is the one read that enforces them: it needs any permission on the table, held by the caller or by IAM_ALLOWED_PRINCIPALS, or a data lake administrator. GetTables, GetDatabase, GetDatabases, Glue writes and the services that read the catalog do not evaluate them, so a database permission is stored and listed but refuses nobody.",
		"A grant names IAM_ALLOWED_PRINCIPALS (ALL only, without the grant option) or an IAM user or role of the simulator account, whose existence is not checked; a caller is matched by the name of its identity. SAML, Organizations, cross-account and IAMPrincipals grants, Condition, columns, LF-tag, data location, data cells filter and catalog resources and IncludeRelated are refused with InvalidInputException. One database or table keeps at most 50 grants, a local limit, and its grants are deleted with it.",
		"Granting and revoking need a data lake administrator, or the same permissions with the grant option; the simulator's local administrator always counts as a data lake administrator. ListPermissions shows every grant to administrators and read-only administrators, and to any other caller only the permissions it holds itself. A new database or table gives ALL with the grant option to its creator, recorded as an IAM user ARN, besides the default permissions; objects stored by earlier simulator versions have the AWS default, ALL for IAM_ALLOWED_PRINCIPALS.",
		"An LF-tag holds 1 to 50 values that cannot change after creation: UpdateLFTag is not implemented because the stored model cannot apply TagValuesToAdd and TagValuesToDelete to the values already held, so a tag is deleted and created again to change them. An LF-tag expression is stored without checking that the LF-tags it names exist, and ListLFTags does not support the ResourceShareType filter because no tag is shared. LF-tags and expressions have no ARN in AWS: the ARN used for authorization is a simulator form. A duplicate LF-tag or expression fails with InvalidInputException (HTTP 400) because the official operations model no already-exists exception, and the missing-resource and already-registered failures use the modeled EntityNotFoundException and AlreadyExistsException.",
		"Data lake settings start as AWS documents them for an account that never changed them: no administrators and IAM_ALLOWED_PRINCIPALS holding ALL on new databases and tables. PutDataLakeSettings replaces the whole document, accepts at most 30 administrators and 30 read-only administrators, accepts for the default permissions only what AWS permits, an empty list or ALL for IAM_ALLOWED_PRINCIPALS, and stores everything else without resolving principals. Changed defaults apply to databases created afterwards and to the tables of those databases.",
		"RegisterResource stores an Amazon S3 location and its IAM role without reading the location or assuming the role: ResourceArn must be an Amazon S3 ARN, and either RoleArn or UseServiceLinkedRole true must be given, the latter being stored as the Lake Formation service-linked role ARN. WithFederation, HybridAccessEnabled and WithPrivilegedAccess are stored as flags with no effect, and registering a location nested inside or around a registered one is allowed although AWS refuses it. CatalogId, when sent, must be the simulator account. The limits of 1000 LF-tags, 1000 expressions and 100 registered locations per Region are local.",
	},
}

var lakeFormationS3 = regexp.MustCompile(`^arn:[a-z-]+:s3:::[a-z0-9][a-z0-9.-]{1,61}[a-z0-9](/.*)?$`)

const lakeFormationServiceRole = "arn:aws:iam::000000000000:role/aws-service-role/lakeformation.amazonaws.com/AWSServiceRoleForLakeFormationDataAccess"

// lakeFormationTag bounds the values of a new LF-tag.
func lakeFormationTag(input map[string]any) error {
	if values, _ := input["TagValues"].([]any); len(values) > 50 {
		return Failure("InvalidInputException", "An LF-tag holds at most 50 values.")
	}
	return nil
}

// lakeFormationSettings bounds the administrator lists and the default
// permissions as documented.
func lakeFormationSettings(input map[string]any) error {
	settings, _ := input["DataLakeSettings"].(map[string]any)
	for _, member := range []string{"DataLakeAdmins", "ReadOnlyAdmins"} {
		if list, _ := settings[member].([]any); len(list) > 30 {
			return Failure("InvalidInputException", member+" holds at most 30 principals.")
		}
	}
	for _, member := range []string{"CreateDatabaseDefaultPermissions", "CreateTableDefaultPermissions"} {
		if list := anyList(settings[member]); len(list) > 0 && !reflect.DeepEqual(list, lakeFormationIAMOnly) {
			return Failure("InvalidInputException", member+" must be empty or ALL for "+lakeFormationEveryone+".")
		}
	}
	return nil
}

// lakeFormationRegister keeps registered locations to Amazon S3 and to a
// role the simulator can store.
func lakeFormationRegister(input map[string]any) error {
	if arn, _ := input["ResourceArn"].(string); !lakeFormationS3.MatchString(arn) {
		return Failure("InvalidInputException", "ResourceArn must be an Amazon S3 bucket or prefix ARN.")
	}
	linked, _ := input["UseServiceLinkedRole"].(bool)
	_, role := input["RoleArn"]
	if linked == role {
		return Failure("InvalidInputException", "Specify either RoleArn or UseServiceLinkedRole true.")
	}
	if linked {
		input["RoleArn"] = lakeFormationServiceRole
	}
	delete(input, "UseServiceLinkedRole")
	return nil
}

// quickSight serves folders and namespaces as stored records, and data
// sources, datasets, SPICE ingestions, groups, analyses, dashboards and
// dashboard sharing natively (quicksight_data.go and quicksight_assets.go).
var quickSight = &Service{
	Model: "quicksight", Title: "Amazon Quick Sight", IAMPrefix: "quicksight", Issues: []int{76},
	AccountMembers: []string{"AwsAccountId"},
	Resources: []*Resource{
		{Kind: "folder", Shape: "Folder", Summary: "FolderSummary", ID: "name",
			ARN:       "arn:{partition}:quicksight:{region}:{account}:folder/{name}",
			ARNMember: "Arn", NameMember: "FolderId", Unique: true, Limit: 100,
			Generate: map[string]any{"FolderType": "SHARED", "SharingModel": "ACCOUNT", "CreatedTime": "$now", "LastUpdatedTime": "$now"}},
		{Kind: "namespace", Shape: "NamespaceInfoV2", ID: "name",
			ARN:       "arn:{partition}:quicksight:{region}:{account}:namespace/{name}",
			ARNMember: "Arn", NameMember: "Name", Unique: true, Limit: 100,
			Aliases:  map[string]string{"Namespace": "Name"},
			Generate: map[string]any{"CapacityRegion": "$region", "CreationStatus": "CREATED"}},
	},
	Ops: []Op{
		{Name: "CreateFolder", Kind: Create, Resource: "folder", Check: quickSightFolder},
		{Name: "DescribeFolder", Kind: Read, Resource: "folder", Lookup: "FolderId"},
		{Name: "ListFolders", Kind: List, Resource: "folder"},
		{Name: "UpdateFolder", Kind: Update, Resource: "folder", Lookup: "FolderId", Touch: []string{"LastUpdatedTime"}, Fields: []string{"Name"}},
		{Name: "DeleteFolder", Kind: Delete, Resource: "folder", Lookup: "FolderId"},
		{Name: "CreateNamespace", Kind: Create, Resource: "namespace"},
		{Name: "DescribeNamespace", Kind: Read, Resource: "namespace", Lookup: "Namespace"},
		{Name: "ListNamespaces", Kind: List, Resource: "namespace"},
		{Name: "DeleteNamespace", Kind: Delete, Resource: "namespace", Lookup: "Namespace"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
		{Name: "CreateDataSource", Kind: Native, Handle: quickSightNative},
		{Name: "DescribeDataSource", Kind: Native, Handle: quickSightNative},
		{Name: "ListDataSources", Kind: Native, Handle: quickSightNative},
		{Name: "UpdateDataSource", Kind: Native, Handle: quickSightNative},
		{Name: "DeleteDataSource", Kind: Native, Handle: quickSightNative},
		{Name: "CreateDataSet", Kind: Native, Handle: quickSightNative},
		{Name: "DescribeDataSet", Kind: Native, Handle: quickSightNative},
		{Name: "ListDataSets", Kind: Native, Handle: quickSightNative},
		{Name: "UpdateDataSet", Kind: Native, Handle: quickSightNative},
		{Name: "DeleteDataSet", Kind: Native, Handle: quickSightNative},
		{Name: "CreateIngestion", Kind: Native, Handle: quickSightNative},
		{Name: "DescribeIngestion", Kind: Native, Handle: quickSightNative},
		{Name: "ListIngestions", Kind: Native, Handle: quickSightNative},
		{Name: "CreateGroup", Kind: Native, Handle: quickSightNative},
		{Name: "DescribeGroup", Kind: Native, Handle: quickSightNative},
		{Name: "ListGroups", Kind: Native, Handle: quickSightNative},
		{Name: "DeleteGroup", Kind: Native, Handle: quickSightNative},
		{Name: "CreateAnalysis", Kind: Native, Handle: quickSightNative},
		{Name: "DescribeAnalysis", Kind: Native, Handle: quickSightNative},
		{Name: "DescribeAnalysisDefinition", Kind: Native, Handle: quickSightNative, Action: "DescribeAnalysis"},
		{Name: "ListAnalyses", Kind: Native, Handle: quickSightNative},
		{Name: "UpdateAnalysis", Kind: Native, Handle: quickSightNative},
		{Name: "DeleteAnalysis", Kind: Native, Handle: quickSightNative},
		{Name: "RestoreAnalysis", Kind: Native, Handle: quickSightNative},
		{Name: "CreateDashboard", Kind: Native, Handle: quickSightNative},
		{Name: "DescribeDashboard", Kind: Native, Handle: quickSightNative},
		{Name: "DescribeDashboardDefinition", Kind: Native, Handle: quickSightNative, Action: "DescribeDashboard"},
		{Name: "ListDashboards", Kind: Native, Handle: quickSightNative},
		{Name: "ListDashboardVersions", Kind: Native, Handle: quickSightNative},
		{Name: "UpdateDashboard", Kind: Native, Handle: quickSightNative},
		{Name: "UpdateDashboardPublishedVersion", Kind: Native, Handle: quickSightNative},
		{Name: "DeleteDashboard", Kind: Native, Handle: quickSightNative},
		{Name: "DescribeDashboardPermissions", Kind: Native, Handle: quickSightNative},
		{Name: "UpdateDashboardPermissions", Kind: Native, Handle: quickSightNative},
		{Name: "SearchDashboards", Kind: Native, Handle: quickSightNative},
	},
	Bounds: quickSightBounds,
}

// quickSightFolder refuses folder nesting and permissions the stored model
// cannot hold.
func quickSightFolder(input map[string]any) error {
	if parent, present := input["ParentFolderArn"]; present {
		if parent != "" {
			return Failure("InvalidParameterValueException", "ParentFolderArn is not supported by the simulator for nested folders.")
		}
		delete(input, "ParentFolderArn")
	}
	if _, present := input["Permissions"]; present {
		return Failure("InvalidParameterValueException", "Permissions is not supported by the simulator.")
	}
	return nil
}

// managedFlink serves the application control plane of Amazon Managed Service
// for Apache Flink. No Flink engine is embedded, so no job ever runs and every
// start fails.
var managedFlink = &Service{
	Model: flinkModel, Title: "Amazon Managed Service for Apache Flink", IAMPrefix: "kinesisanalytics", Issues: []int{73},
	Ops: []Op{
		{Name: "CreateApplication", Kind: Native, Handle: (*request).flink, Check: flinkCheckCreate},
		{Name: "DescribeApplication", Kind: Native, Handle: (*request).flink},
		{Name: "ListApplications", Kind: Native, Handle: (*request).flink},
		{Name: "UpdateApplication", Kind: Native, Handle: (*request).flink, Check: flinkCheckUpdate},
		{Name: "DeleteApplication", Kind: Native, Handle: (*request).flink},
		{Name: "DescribeApplicationVersion", Kind: Native, Handle: (*request).flink},
		{Name: "ListApplicationVersions", Kind: Native, Handle: (*request).flink},
		{Name: "TagResource", Kind: Native, Handle: (*request).flink},
		{Name: "UntagResource", Kind: Native, Handle: (*request).flink},
		{Name: "ListTagsForResource", Kind: Native, Handle: (*request).flink},
		{Name: "StartApplication", Kind: Native, Handle: (*request).flink, Check: flinkCheckStart},
		{Name: "StopApplication", Kind: Native, Handle: (*request).flink},
		{Name: "RollbackApplication", Kind: Native, Handle: (*request).flink},
		{Name: "ListApplicationOperations", Kind: Native, Handle: (*request).flink},
		{Name: "DescribeApplicationOperation", Kind: Native, Handle: (*request).flink},
		{Name: "CreateApplicationSnapshot", Kind: Native, Handle: (*request).flink},
		{Name: "DescribeApplicationSnapshot", Kind: Native, Handle: (*request).flink},
		{Name: "ListApplicationSnapshots", Kind: Native, Handle: (*request).flink},
		{Name: "DeleteApplicationSnapshot", Kind: Native, Handle: (*request).flink},
	},
	Bounds: []string{
		"Applications are stored control-plane records with versions and tags. The simulator embeds no Apache Flink or SQL engine, so no job, application state or snapshot exists and every application stays READY. StartApplication checks the runtime, the run configuration, the snapshot to restore from and that a Flink application has application code; what it refuses is not recorded. Every accepted start ends at once as an application operation with OperationStatus FAILED, whose OperationFailureDetails say what the execution role or the code lacks and that no Flink engine exists; the application never becomes STARTING or RUNNING. ListApplicationOperations and DescribeApplicationOperation report the newest 100 starts of an application (the simulator's limit), newest first; creations and updates are not operations here, because AWS returns no OperationId for them on a READY application. StopApplication, also with Force, and RollbackApplication answer ResourceInUseException, CreateApplicationSnapshot InvalidApplicationConfigurationException, DescribeApplicationSnapshot, DeleteApplicationSnapshot and a start from a named snapshot ResourceNotFoundException, and ListApplicationSnapshots an empty list. UpdateApplicationMaintenanceConfiguration, the Add and Delete configuration operations, DiscoverInputSchema and CreateApplicationPresignedUrl return UnknownOperationException with HTTP 501.",
		"CreateApplication stores the name, description, runtime, mode, execution role and tags, and for a FLINK runtime where its application code is: ApplicationCodeConfiguration with a ZIP or JAR object in an Amazon S3 bucket of the Region. That object is read once with the execution role, when it is configured, and must be readable then (else InvalidArgumentException); the simulator keeps its size, MD5 and SHA-256 and whether it is an archive, not its bytes, and reports CodeSize and CodeMD5. TextContent, ZipFileContent, every other member of ApplicationConfiguration and CloudWatchLoggingOptions are refused with UnsupportedOperationException because nothing would read them. IncludeAdditionalDetails is accepted and changes nothing. The runtimes SQL-1_0 (no new SQL application since 2025-10-15), FLINK-1_6, FLINK-1_8 and FLINK-1_11 (no new application since 2024-11-05) are refused with UnsupportedOperationException, the exception AWS uses for \"a specified parameter is not supported\" (which exception AWS returns for them is unverified), and the version, operation and snapshot operations refuse a SQL application with UnsupportedOperationException. An execution role is resolved only to read application code and at a start. UpdateApplication changes ServiceExecutionRoleUpdate, RuntimeEnvironmentUpdate and ApplicationCodeConfigurationUpdate, which reads the object again only for another bucket, key or object version; it needs CurrentApplicationVersionId (a different value is ConcurrentModificationException) and refuses every other update member with InvalidArgumentException. RuntimeEnvironmentUpdate is the documented in-place version upgrade of a READY application (\"You can update the runtime of your applications in READY state to any Flink version\"): an application on a FLINK runtime moves to any other FLINK runtime of the model, older ones included, except FLINK-1_6, FLINK-1_8 and FLINK-1_11; a Studio (ZEPPELIN-FLINK) or SQL application, a Studio or SQL target and a closed Flink target are refused with InvalidArgumentException (UpdateApplication models no UnsupportedOperationException; AWS's exception is not documented). No compatibility check runs, as AWS runs none until a READY application starts, and no start gets that far here. Each successful update creates the next application version, which keeps the runtime and code it was created with; versions stored by the previous release take the application's runtime.",
		"DeleteApplication needs the CreateTimestamp of DescribeApplication, compared in whole seconds as SDKs send it, else ConcurrentModificationException (the exception for this mismatch is not documented). Deleting removes the application, its versions, operations and tags at once. Limits: 50 user-defined tags per application and 100 applications per Region in an account, both documented, and the simulator choices of 1000 versions per application and 50 results per page when Limit is omitted. ListApplications returns applications in creation order and ListApplicationVersions in ascending version order; the order is not documented. Pagination tokens are bound to the operation, Region, application and filters.",
	},
}
