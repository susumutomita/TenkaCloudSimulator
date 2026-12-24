package catalog

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// Health and life-science data stores and workspaces served as stored
// configuration: AWS HealthImaging, AWS HealthLake, AWS HealthOmics, Amazon
// Keyspaces and Amazon Managed Grafana. HealthImaging imports run in
// medicalimaging*.go and the FHIR data plane of HealthLake in healthlake_*.go.

// healthImaging serves HealthImaging data stores, DICOM import jobs and the
// image sets they create (medicalimaging*.go).
var healthImaging = &Service{
	Model: "medical-imaging", Title: "AWS HealthImaging", IAMPrefix: "medical-imaging", Issues: []int{171},
	Resources: []*Resource{
		{Kind: "datastore", Shape: "DatastoreProperties", Summary: "DatastoreSummary", ID: "alnum:32",
			ARN:       "arn:{partition}:medical-imaging:{region}:{account}:datastore/{id}",
			ARNMember: "datastoreArn", IDMember: "datastoreId", NameMember: "datastoreName", Limit: 100, TagOnCreate: "TagResource", IdentityOnly: true,
			Generate: map[string]any{"datastoreName": "$name", "datastoreStatus": "CREATING", "createdAt": "$now", "updatedAt": "$now"}},
		// Image sets are written by import jobs and updates only; the row
		// carries the current version and the search keys, so tags work on
		// image set ARNs.
		{Kind: "imageSet", Shape: "GetImageSetResponse", ID: "alnum:32", Parent: "datastore", ParentMember: "datastoreId",
			ARN:       "arn:{partition}:medical-imaging:{region}:{account}:datastore/{parent}/imageset/{id}",
			ARNMember: "imageSetArn", IDMember: "imageSetId", Limit: miMaxImageSets},
	},
	Ops: []Op{
		{Name: "CreateDatastore", Kind: Create, Resource: "datastore", Check: miCheckTags,
			// The service authorization reference lists no resource type for CreateDatastore.
			AuthorizeResource: func(*request, string) string { return "*" }},
		{Name: "GetDatastore", Kind: Read, Resource: "datastore", Lookup: "datastoreId"},
		{Name: "ListDatastores", Kind: List, Resource: "datastore", Filters: map[string]string{"datastoreStatus": "datastoreStatus"}, ListRequiresWildcard: true},
		{Name: "DeleteDatastore", Kind: Delete, Resource: "datastore", Lookup: "datastoreId", Set: map[string]any{"datastoreStatus": "DELETING"}},
		{Name: "StartDICOMImportJob", Kind: Native, Handle: miStart, Check: miCheckStart},
		{Name: "GetDICOMImportJob", Kind: Native, Handle: miGetJob},
		{Name: "ListDICOMImportJobs", Kind: Native, Handle: miListJobs},
		{Name: "SearchImageSets", Kind: Native, Handle: miSearch, Check: miCheckSearch},
		{Name: "GetImageSet", Kind: Native, Handle: miGetImageSet},
		{Name: "GetImageSetMetadata", Kind: Native, Handle: miGetMetadata},
		{Name: "ListImageSetVersions", Kind: Native, Handle: miListVersions},
		{Name: "UpdateImageSetMetadata", Kind: Native, Handle: miUpdate, Check: miCheckUpdate},
		{Name: "DeleteImageSet", Kind: Native, Handle: miDeleteImageSet},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: miCheckTags},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Data stores: CreateDatastore answers CREATING and the status reads ACTIVE one second later on the engine clock (a simulator choice; rows stored by earlier versions as CREATING read ACTIVE the same way); ListDatastores filters on the evaluated status. At most 100 data stores per Region, the default quota of the endpoints and quotas page. kmsKeyArn, lambdaAuthorizerArn and losslessStorageFormat are stored without contacting KMS or Lambda: no pixel data is stored and the DICOMweb operations that would call the authorizer are not in the pinned model. A data store name defaults to its identifier. DeleteDatastore answers ConflictException while image sets remain, then returns DELETING and removes the record. CreateDatastore is authorized on \"*\" and, with tags, also medical-imaging:TagResource on the new data store, as the service authorization reference lists.",
		"StartDICOMImportJob is authorized on the data store and then iam:PassRole on dataAccessRoleArn, records clientToken for 24 hours (a retry answers the first job, other parameters ConflictException) and needs an ACTIVE data store. The job runs inside the request: the role must be a local role that trusts medical-imaging.amazonaws.com, both buckets must be local buckets of the data store's Region, and the role's identity policy must allow s3:ListBucket on the input bucket, s3:GetObject on each object and s3:PutObject on each result file; otherwise the job is FAILED with a message and nothing is written. inputOwnerAccountId other than the simulator account is refused. The answer is SUBMITTED; GetDICOMImportJob and ListDICOMImportJobs report COMPLETED or FAILED with endedAt equal to submittedAt. A job reads at most 200 objects (a simulator choice; more fails the job) and writes job-output-manifest.json, SUCCESS/success.ndjson and FAILURE/failure.ndjson under <outputS3Uri>/<datastoreId>-DicomImport-<jobId>/; no WARNING file is written.",
		"Each object must be a DICOM P10 file whose data set is implicit or explicit VR little endian (the encapsulated transfer syntaxes of the supported list are read up to the pixel data); deflated and big-endian data sets, text that is not UTF-8, control characters and values over the documented element length limits fail the file. Only these elements are kept: PatientName, PatientID, PatientBirthDate, PatientSex; StudyInstanceUID, StudyDate, StudyTime, StudyID, AccessionNumber, StudyDescription, ReferringPhysicianName; SeriesInstanceUID, SeriesNumber, Modality, SeriesDescription, BodyPartExamined; SOPClassUID, SOPInstanceUID, InstanceNumber and the image pixel description. Pixel data is never read or stored, so metadata has no ImageFrames or StoredTransferSyntaxUID and GetImageFrame and CopyImageSet return UnknownOperationException with HTTP 501.",
		"Instances of one study and series that agree on their kept patient, study and series elements share an image set; it joins the series' primary image set as a new version when they agree, becomes a non-primary image set when they conflict, and is a new primary image set otherwise. A data store holds at most 1000 image sets (a simulator choice; more answers ServiceQuotaExceededException). Image set operations are authorized on the data store and then on the image set ARN. GetImageSetMetadata returns the gzip-compressed JSON of a version. UpdateImageSetMetadata takes the current latestVersionId (otherwise ConflictException), applies updatableAttributes and removableAttributes to Patient, Study, existing Series and Instances (string, number or null values; sequences are refused), refuses StudyInstanceUID, SeriesInstanceUID, SOPInstanceUID and StudyID changes except with force on a non-primary image set, removes an instance only with force, or reverts to an earlier version, and stores the result as a new version at once; the answer reports LOCKED and UPDATING and later reads ACTIVE and UPDATED. includeStudyImageSets is not in the pinned model. DeleteImageSet removes the image set and its versions at once and answers LOCKED and DELETING. lastAccessedAt and storageTier are not reported.",
		"SearchImageSets filters with EQUAL on DICOMPatientId, DICOMAccessionNumber, DICOMStudyId, DICOMStudyInstanceUID, DICOMSeriesInstanceUID, createdAt, updatedAt, DICOMStudyDateAndTime and isPrimary, and BETWEEN on createdAt, updatedAt and DICOMStudyDateAndTime; it sorts by updatedAt descending unless sort says otherwise. Page tokens are bound to the request. Tags apply to data stores and image sets. The service answers in us-east-1, us-west-2 and eu-west-1 of the simulator's Regions (the endpoints page also lists ap-southeast-2 and eu-west-2); ap-northeast-1 is refused. Tag keys follow the model pattern (?!aws:)[a-zA-Z+-=._:/]+, which the simulator checks itself. SDK clients must disable host-prefix injection (botocore inject_host_prefix=False) because the official runtime- host prefix cannot address the loopback endpoint.",
	},
}

// healthLake serves HealthLake FHIR data stores and their import and export
// jobs. The resources of a data store are served at its FHIR endpoint
// (healthlake_fhir.go). A job is authorized on its data store; its own ARN is
// internal and cannot be tagged.
var healthLake = &Service{
	Model: healthLakeModel, Title: "Amazon HealthLake", IAMPrefix: "healthlake", Issues: []int{172},
	Resources: []*Resource{
		{Kind: "datastore", Shape: "DatastoreProperties", ID: "alnum:32",
			ARN:       "arn:{partition}:healthlake:{region}:{account}:datastore/fhir/{id}",
			ARNMember: "DatastoreArn", IDMember: "DatastoreId", NameMember: "DatastoreName", Limit: 10, At: healthLakeAt, Cascade: true,
			Generate: map[string]any{"DatastoreStatus": "CREATING", "CreatedAt": "$now",
				"SseConfiguration": map[string]any{"KmsEncryptionConfig": map[string]any{"CmkType": "AWS_OWNED_KMS_KEY"}}}},
		{Kind: "importJob", Shape: "ImportJobProperties", ID: "hex:32", Parent: "datastore", ParentMember: "DatastoreId",
			ARN: "arn:{partition}:healthlake:{region}:{account}:importjob/{parent}/{id}", IDMember: "JobId", NameMember: "JobName", Limit: healthLakeJobs,
			Generate: map[string]any{"DatastoreId": "$parentId", "SubmitTime": "$now"}},
		{Kind: "exportJob", Shape: "ExportJobProperties", ID: "hex:32", Parent: "datastore", ParentMember: "DatastoreId",
			ARN: "arn:{partition}:healthlake:{region}:{account}:exportjob/{parent}/{id}", IDMember: "JobId", NameMember: "JobName", Limit: healthLakeJobs,
			Generate: map[string]any{"DatastoreId": "$parentId", "SubmitTime": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateFHIRDatastore", Kind: Create, Resource: "datastore", Check: healthLakeCreate, Handle: healthLakeDatastores, Described: true},
		{Name: "DescribeFHIRDatastore", Kind: Read, Resource: "datastore", Lookup: "DatastoreId", Handle: healthLakeDatastores, Described: true},
		{Name: "ListFHIRDatastores", Kind: List, Resource: "datastore", Check: healthLakeList,
			Filters: map[string]string{"DatastoreName": "DatastoreName", "DatastoreStatus": "DatastoreStatus"}, Handle: healthLakeDatastores, Described: true},
		{Name: "DeleteFHIRDatastore", Kind: Delete, Resource: "datastore", Lookup: "DatastoreId", Set: map[string]any{"DatastoreStatus": "DELETING"},
			Handle: healthLakeDatastores, Described: true},
		{Name: "StartFHIRImportJob", Kind: Create, Resource: "importJob", Parent: "DatastoreId", AuthorizeParent: true, PassRoles: []string{"DataAccessRoleArn"},
			Check: healthLakeJobInput, Record: healthLakeJob("JobOutputDataConfig", "-FHIR_IMPORT-", healthLakeImport)},
		{Name: "DescribeFHIRImportJob", Kind: Read, Resource: "importJob", Parent: "DatastoreId", AuthorizeParent: true, Lookup: "JobId", By: "id"},
		{Name: "ListFHIRImportJobs", Kind: List, Resource: "importJob", Parent: "DatastoreId", AuthorizeParent: true, Filters: map[string]string{"JobName": "JobName", "JobStatus": "JobStatus"},
			Accept: []string{"SubmittedBefore", "SubmittedAfter"}, Keep: healthLakeSubmitted},
		{Name: "StartFHIRExportJob", Kind: Create, Resource: "exportJob", Parent: "DatastoreId", AuthorizeParent: true, PassRoles: []string{"DataAccessRoleArn"},
			Check: healthLakeJobInput, Record: healthLakeJob("OutputDataConfig", "-FHIR_EXPORT-", healthLakeExport)},
		{Name: "DescribeFHIRExportJob", Kind: Read, Resource: "exportJob", Parent: "DatastoreId", AuthorizeParent: true, Lookup: "JobId", By: "id"},
		{Name: "ListFHIRExportJobs", Kind: List, Resource: "exportJob", Parent: "DatastoreId", AuthorizeParent: true, Filters: map[string]string{"JobName": "JobName", "JobStatus": "JobStatus"},
			Accept: []string{"SubmittedBefore", "SubmittedAfter"}, Keep: healthLakeSubmitted},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceARN"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceARN"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceARN"},
	},
	Bounds: []string{
		"For synthetic records only. A data store answers CREATING and reads ACTIVE one second later on the engine clock (a simulator choice; rows stored as CREATING by earlier versions read ACTIVE the same way). DatastoreEndpoint is http://127.0.0.1:PORT/datastore/ID/r4/ from the loopback socket that accepted the request. An ACTIVE data store with the AWS_AUTH strategy serves FHIR R4 create, read, update, delete and search (GET and POST _search) of Condition, Encounter, Observation and Patient there, signed for healthlake and authorized as healthlake:CreateResource, ReadResource, UpdateResource, DeleteResource, SearchWithGet and SearchWithPost on the data store. This is not full FHIR validation: element names, JSON types, required elements and the code lists of plain code elements are checked, while profiles, invariants, terminology and the content of backbone elements, extensions and narratives are not. Every other resource type and interaction (history, version reads, patch, Bundle, conditional interactions, metadata, $operations) is refused with HTTP 501, and so is every FHIR request to a SMART_ON_FHIR data store, because no token is validated.",
		"StartFHIRImportJob and StartFHIRExportJob check iam:PassRole on DataAccessRoleArn and run the job inside the request, so the answer carries the final status: COMPLETED, COMPLETED_WITH_ERRORS (an import line was refused) or FAILED with a Message and no effect. The role must be a local role that trusts healthlake.amazonaws.com without conditions and allows s3:ListBucket and s3:GetObject on the input, s3:PutObject on the output, and kms:DescribeKey and kms:GenerateDataKey on KmsKeyId, an enabled KMS key of the Region; the key is checked, but the objects are not encrypted with it. An import stores each NDJSON line under its own id and writes manifest.json, SUCCESS/ and FAILURE/ under <output>/<datastoreId>-FHIR_IMPORT-<jobId>/; an export writes <output>/<datastoreId>-FHIR_EXPORT-<jobId>/<Type>/<Type>-N.ndjson. ValidationLevel is refused. Simulator limits: 1000 resource ids per data store (deleted ones included), 32 KiB per resource, 100 objects and 1000 resources per import, and 100 import and 100 export jobs per data store.",
		"PreloadDataConfig is refused because the Synthea sample data it loads is AWS-owned data the simulator does not hold. Without SseConfiguration the record reports the AWS_OWNED_KMS_KEY type; a customer managed key needs its KmsKeyId, which is stored without contacting KMS and is refused with the AWS owned type. IdentityProviderConfiguration is stored; only its AuthorizationStrategy has an effect: AWS_AUTH takes no metadata, Lambda function or fine-grained flag, SMART_ON_FHIR strategies accept Metadata only as a JSON object whose grant_types_supported lists authorization_code or client_credentials and whose code_challenge_methods_supported includes S256, and IdpLambdaArn is not invoked.",
		"ListFHIRDatastores accepts the Filter members DatastoreName and DatastoreStatus as equality filters and refuses CreatedBefore and CreatedAfter. Data store names need not be unique and are optional. DeleteFHIRDatastore returns the identifier, ARN and status DELETING and removes the record with its resources and jobs, even though AWS refuses to delete a data store that is not ACTIVE; job output in S3 stays. Quota failures use the operation's ValidationException because the official operations model no quota exception; resource counts per Region (10 data stores) are local limits.",
	},
}

// healthLakeCreate applies the documented rules of data store creation.
func healthLakeCreate(input map[string]any) error {
	if _, ok := input["PreloadDataConfig"]; ok {
		return Failure("ValidationException", "PreloadDataConfig is not supported: the Synthea sample data is AWS-owned data.")
	}
	if sse, ok := input["SseConfiguration"].(map[string]any); ok {
		config, _ := sse["KmsEncryptionConfig"].(map[string]any)
		_, keyed := config["KmsKeyId"]
		switch config["CmkType"] {
		case "CUSTOMER_MANAGED_KMS_KEY":
			if !keyed {
				return Failure("ValidationException", "A customer managed key needs its KmsKeyId.")
			}
		default:
			if keyed {
				return Failure("ValidationException", "KmsKeyId applies only to the CUSTOMER_MANAGED_KMS_KEY type.")
			}
		}
	}
	provider, ok := input["IdentityProviderConfiguration"].(map[string]any)
	if !ok {
		return nil
	}
	if provider["AuthorizationStrategy"] == "AWS_AUTH" {
		_, metadata := provider["Metadata"]
		_, lambda := provider["IdpLambdaArn"]
		if metadata || lambda || provider["FineGrainedAuthorizationEnabled"] == true {
			return Failure("ValidationException", "The AWS_AUTH strategy takes no metadata, Lambda function or fine-grained authorization.")
		}
		return nil
	}
	text, ok := provider["Metadata"].(string)
	if !ok {
		return nil
	}
	var metadata map[string]any
	if json.Unmarshal([]byte(text), &metadata) != nil {
		return Failure("ValidationException", "Metadata must be a JSON object.")
	}
	if grants, present := metadata["grant_types_supported"]; present {
		list, _ := grants.([]any)
		if len(list) == 0 {
			return Failure("ValidationException", "grant_types_supported needs at least one grant type.")
		}
		for _, grant := range list {
			if grant != "authorization_code" && grant != "client_credentials" {
				return Failure("ValidationException", "grant_types_supported accepts authorization_code and client_credentials.")
			}
		}
	}
	if methods, present := metadata["code_challenge_methods_supported"]; present {
		if list, _ := methods.([]any); !slices.Contains(list, any("S256")) {
			return Failure("ValidationException", "code_challenge_methods_supported must include S256.")
		}
	}
	return nil
}

// healthLakeList flattens the equality members of Filter onto the stored
// members they compare and refuses the creation time bounds.
func healthLakeList(input map[string]any) error {
	filter, ok := input["Filter"].(map[string]any)
	if !ok {
		return nil
	}
	for _, member := range []string{"CreatedBefore", "CreatedAfter"} {
		if _, present := filter[member]; present {
			return Failure("ValidationException", "Filter "+member+" is not supported by the simulator.")
		}
	}
	delete(input, "Filter")
	for _, member := range []string{"DatastoreName", "DatastoreStatus"} {
		if value, present := filter[member]; present {
			input[member] = value
		}
	}
	return nil
}

// omics serves HealthOmics run groups and run caches as configuration records,
// reference and sequence stores with the files their import jobs read, and
// workflows whose runs fail for want of an engine. Identifiers are numeric, as
// the official patterns require.
var omics = &Service{
	Model: "omics", Title: "AWS HealthOmics", IAMPrefix: "omics", Issues: []int{173},
	Resources: []*Resource{
		{Kind: "runGroup", Shape: "GetRunGroupResponse", Summary: "RunGroupListItem", ID: "name", NameMember: "id", IDMember: "id", Limit: 25, TagOnCreate: "TagResource",
			ARN: "arn:{partition}:omics:{region}:{account}:runGroup/{id}", ARNMember: "arn", Generate: map[string]any{"creationTime": "$now"}},
		{Kind: "runCache", Shape: "GetRunCacheResponse", Summary: "RunCacheListItem", ID: "name", NameMember: "id", IDMember: "id", Limit: 25, TagOnCreate: "TagResource",
			ARN: "arn:{partition}:omics:{region}:{account}:runCache/{id}", ARNMember: "arn", Aliases: map[string]string{"cacheS3Location": "cacheS3Uri"},
			Generate: map[string]any{"status": "ACTIVE", "cacheBehavior": "CACHE_ON_FAILURE", "creationTime": "$now"}},
		{Kind: "sequenceStore", Shape: "GetSequenceStoreResponse", Summary: "SequenceStoreDetail", ID: "name", NameMember: "id", IDMember: "id", Limit: omicsSequenceStores, TagOnCreate: "TagResource",
			ARN: "arn:{partition}:omics:{region}:{account}:sequenceStore/{id}", ARNMember: "arn",
			Cascade: true, At: omicsSequenceState,
			Generate: map[string]any{"status": "ACTIVE", "eTagAlgorithmFamily": "MD5up", "creationTime": "$now", "updateTime": "$now"}},
		{Kind: omicsReadSetKind, Shape: "GetReadSetMetadataResponse", Summary: "ReadSetListItem", Parent: omicsSequenceKind, ParentMember: "sequenceStoreId", ID: "digits:10", IDMember: "id", IdentityOnly: true, Limit: omicsReadSets,
			ARN: "arn:{partition}:omics:{region}:{account}:sequenceStore/{parent}/readSet/{id}", ARNMember: "arn"},
		{Kind: omicsImportKind, Shape: "GetReadSetImportJobResponse", Summary: "ImportReadSetJobItem", Parent: omicsSequenceKind, ParentMember: "sequenceStoreId", ID: "digits:10", IDMember: "id", Limit: omicsReadSetJobs,
			ARN: "arn:{partition}:omics:{region}:{account}:sequenceStore/{parent}/importJob/{id}"},
		{Kind: omicsExportKind, Shape: "GetReadSetExportJobResponse", Summary: "ExportReadSetJobDetail", Parent: omicsSequenceKind, ParentMember: "sequenceStoreId", ID: "digits:10", IDMember: "id", Limit: omicsReadSetJobs,
			ARN: "arn:{partition}:omics:{region}:{account}:sequenceStore/{parent}/exportJob/{id}"},
		{Kind: "referenceStore", Shape: "GetReferenceStoreResponse", Summary: "ReferenceStoreDetail", ID: "name", NameMember: "id", IDMember: "id", Limit: omicsReferenceStores, TagOnCreate: "TagResource",
			ARN: "arn:{partition}:omics:{region}:{account}:referenceStore/{id}", ARNMember: "arn", Generate: map[string]any{"creationTime": "$now"}},
		{Kind: omicsWorkflowKind, Shape: "GetWorkflowResponse", Summary: "WorkflowListItem", ID: "name", NameMember: "id", IDMember: "id", Limit: 100, TagOnCreate: "TagResource",
			ARN: "arn:{partition}:omics:{region}:{account}:workflow/{id}", ARNMember: "arn",
			Generate: map[string]any{"type": "PRIVATE", "storageType": "STATIC", "uuid": "$uuid", "creationTime": "$now"}},
		{Kind: omicsRunKind, Shape: "GetRunResponse", Summary: "RunListItem", ID: "name", NameMember: "id", IDMember: "id", Limit: 1000, TagOnCreate: "TagResource",
			ARN: "arn:{partition}:omics:{region}:{account}:run/{id}", ARNMember: "arn",
			RefIDs: map[string]string{"workflowId": omicsWorkflowKind, "runGroupId": "runGroup", "cacheId": "runCache"}, CheckRef: omicsRunReference,
			Generate: map[string]any{"status": "FAILED", "failureReason": omicsNoEngine, "statusMessage": omicsNoEngineText, "workflowType": "PRIVATE", "retentionMode": "RETAIN",
				"startedBy": "$principal", "uuid": "$uuid", "creationTime": "$now", "stopTime": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateRunGroup", Kind: Create, Resource: "runGroup", Check: omicsIdentity("CreateRunGroup", "requestId")},
		{Name: "GetRunGroup", Kind: Read, Resource: "runGroup", Lookup: "id"},
		{Name: "ListRunGroups", Kind: List, Resource: "runGroup", Filters: map[string]string{"name": "name"}},
		{Name: "UpdateRunGroup", Kind: Update, Resource: "runGroup", Lookup: "id", Fields: []string{"name", "maxCpus", "maxRuns", "maxDuration", "maxGpus"}},
		{Name: "DeleteRunGroup", Kind: Delete, Resource: "runGroup", Lookup: "id"},
		{Name: "CreateRunCache", Kind: Create, Resource: "runCache", Check: omicsCreate("CreateRunCache", "requestId", "cacheS3Location")},
		{Name: "GetRunCache", Kind: Read, Resource: "runCache", Lookup: "id"},
		{Name: "ListRunCaches", Kind: List, Resource: "runCache"},
		{Name: "UpdateRunCache", Kind: Update, Resource: "runCache", Lookup: "id", Fields: []string{"cacheBehavior", "description", "name"}},
		{Name: "DeleteRunCache", Kind: Delete, Resource: "runCache", Lookup: "id"},
		{Name: "CreateSequenceStore", Kind: Create, Resource: "sequenceStore", Check: omicsCreate("CreateSequenceStore", "clientToken", "fallbackLocation")},
		{Name: "GetSequenceStore", Kind: Read, Resource: "sequenceStore", Lookup: "id"},
		{Name: "ListSequenceStores", Kind: List, Resource: "sequenceStore", Check: omicsStoreFilter(true),
			Filters: map[string]string{"name": "name", "status": "status"}},
		{Name: "UpdateSequenceStore", Kind: Update, Resource: "sequenceStore", Lookup: "id", Accept: []string{"clientToken"}, Touch: []string{"updateTime"}, Check: omicsLocation("fallbackLocation"),
			Fields: []string{"name", "description", "fallbackLocation", "propagatedSetLevelTags"}},
		{Name: "DeleteSequenceStore", Kind: Delete, Resource: "sequenceStore", Lookup: "id", CheckDelete: omicsSequenceEmpty},
		{Name: "StartReadSetImportJob", Kind: Native, Handle: omicsImportReadSets, PassRoles: []string{"roleArn"}},
		{Name: "GetReadSetImportJob", Kind: Read, Resource: omicsImportKind, Parent: "sequenceStoreId", Lookup: "id", AuthorizeParent: true},
		{Name: "ListReadSetImportJobs", Kind: List, Resource: omicsImportKind, Parent: "sequenceStoreId", Accept: []string{"filter"}, Keep: omicsSelected, AuthorizeParent: true},
		{Name: "GetReadSet", Kind: Native, Handle: omicsGetReadSet},
		{Name: "GetReadSetMetadata", Kind: Read, Resource: omicsReadSetKind, Parent: "sequenceStoreId", Lookup: "id"},
		{Name: "ListReadSets", Kind: List, Resource: omicsReadSetKind, Parent: "sequenceStoreId", Accept: []string{"filter"}, Keep: omicsSelected, AuthorizeParent: true},
		{Name: "BatchDeleteReadSet", Kind: Native, Handle: omicsDeleteReadSets},
		{Name: "StartReadSetExportJob", Kind: Native, Handle: omicsExportReadSets, PassRoles: []string{"roleArn"}},
		{Name: "GetReadSetExportJob", Kind: Read, Resource: omicsExportKind, Parent: "sequenceStoreId", Lookup: "id", AuthorizeParent: true},
		{Name: "ListReadSetExportJobs", Kind: List, Resource: omicsExportKind, Parent: "sequenceStoreId", Accept: []string{"filter"}, Keep: omicsSelected, AuthorizeParent: true},
		{Name: "CreateReferenceStore", Kind: Create, Resource: "referenceStore", Accept: []string{"clientToken"}, Check: omicsIdentity("CreateReferenceStore", "")},
		{Name: "GetReferenceStore", Kind: Read, Resource: "referenceStore", Lookup: "id"},
		{Name: "ListReferenceStores", Kind: List, Resource: "referenceStore", Check: omicsStoreFilter(false), Filters: map[string]string{"name": "name"}},
		{Name: "DeleteReferenceStore", Kind: Native, Handle: omicsDeleteStore},
		{Name: "StartReferenceImportJob", Kind: Native, Handle: omicsStartImport},
		{Name: "GetReferenceImportJob", Kind: Native, Handle: omicsGetImportJob},
		{Name: "ListReferenceImportJobs", Kind: Native, Handle: omicsListImportJobs},
		{Name: "GetReferenceMetadata", Kind: Native, Handle: omicsGetReferenceMetadata},
		{Name: "GetReference", Kind: Native, Handle: omicsGetReference},
		{Name: "ListReferences", Kind: Native, Handle: omicsListReferences},
		{Name: "DeleteReference", Kind: Native, Handle: omicsDeleteReference},
		{Name: "CreateWorkflow", Kind: Create, Resource: omicsWorkflowKind, Check: omicsWorkflow, AuthorizeResource: func(*request, string) string { return "*" }},
		{Name: "GetWorkflow", Kind: Read, Resource: omicsWorkflowKind, Lookup: "id", Match: []string{"type"}, Check: omicsPrivate("type")},
		{Name: "ListWorkflows", Kind: List, Resource: omicsWorkflowKind, Filters: map[string]string{"name": "name", "type": "type"}, Check: omicsPrivate("type"), ListRequiresWildcard: true},
		{Name: "UpdateWorkflow", Kind: Update, Resource: omicsWorkflowKind, Lookup: "id", Fields: []string{"name", "description", "storageType", "storageCapacity"}, Merged: omicsStorage},
		{Name: "DeleteWorkflow", Kind: Delete, Resource: omicsWorkflowKind, Lookup: "id"},
		{Name: "StartRun", Kind: Create, Resource: omicsRunKind, Check: omicsRun, PassRoles: []string{"roleArn"}, AuthorizeEach: omicsRunTargets, Record: omicsRunRole},
		{Name: "GetRun", Kind: Read, Resource: omicsRunKind, Lookup: "id"},
		{Name: "ListRuns", Kind: List, Resource: omicsRunKind, Filters: map[string]string{"name": "name", "runGroupId": "runGroupId", "status": "status"}, ListRequiresWildcard: true},
		{Name: "DeleteRun", Kind: Delete, Resource: omicsRunKind, Lookup: "id"},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: omicsTagCheck},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn", Check: omicsTagCheck},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn", Check: omicsTagCheck},
	},
	Bounds: []string{
		"Reference genomes are imported for real from the simulator's own S3 store: StartReferenceImportJob reads each source file with the import role, which must be a local IAM role of this account that trusts omics.amazonaws.com and whose policies allow s3:GetObject on the object in a bucket of the request's Region. Each plain FASTA file (an extension the user guide lists, LF line endings, unique sequence names, sequence letters only, equal line lengths within a sequence, at most 8 MiB and 10,000 sequences: simulator bounds) becomes an ACTIVE reference with the MD5 of the file and a computed FASTA index (.fai); compressed (bgzip or gzip) files and files that fail these checks fail their source with a status message. The job finishes inside the request that starts it, so Start already answers COMPLETED, COMPLETED_WITH_FAILURES or FAILED and SUBMITTED, IN_PROGRESS and CANCELLING are never observed.",
		"GetReference returns the stored bytes of the SOURCE file or the computed INDEX file in parts of 104,857,600 bytes (the part size the user guide shows), so every file has one part; a part number beyond the file or an unsatisfiable range (a-b, a- or -n, the forms the model's Range pattern admits) answers RangeNotSatisfiableException. GetReferenceMetadata, ListReferences (filters name and md5), GetReferenceImportJob and ListReferenceImportJobs (filter status) read the stored records; the createdAfter and createdBefore filters of the two reference lists are refused. DeleteReference removes the reference and its bytes, and DeleteReferenceStore is refused with ConflictException while the store holds references, as the user guide states; deleting a store also deletes its import job records.",
		"StartReferenceImportJob checks omics:StartReferenceImportJob on the reference store, iam:PassRole on the role and, when a source carries tags, omics:TagResource on the reference store, the dependent actions the service authorization reference lists; the tagged create operations of run groups, run caches and stores check omics:TagResource as well. Its clientToken returns the same job for the same request for 24 hours and is refused with ValidationException when reused with other parameters. Documented quotas are enforced per Region: one reference store (the user guide), 20 sequence stores and 50 references per reference store (Service quotas and endpoints for AWS HealthOmics); a full store refuses a new job with ServiceQuotaExceededException and a job that would pass the quota fails its remaining sources. Stores created by an earlier release beyond these quotas stay readable and deletable.",
		"Read sets are imported for real as well: StartReadSetImportJob reads one or two gzip FASTQ files of each source from the local S3 store with the job's role (s3:GetObject), reads every record, and stores the files as they were uploaded in an ACTIVE read set with the number of reads and bases and the ETag the user guide describes, a hash of the uncompressed file by the eTagAlgorithmFamily of the store. A source fails with a status message when a file is not gzip (the user guide lists FASTQ as gzip-only), is not made of four-line records with LF line endings, letters or periods as sequence and one quality character for each base, or when its referenceArn names no reference of this Region. sourceFileType BAM, UBAM and CRAM is refused with ValidationException because nothing here parses them. Simulator bounds: 8 MiB for each file, 32 MiB of files for each job and 128 MiB of expanded text for each import job (files that fail count, and once either is used up the remaining sources fail), lines of 1 MiB, 1,000 read sets and 1,000 import and export jobs for each store, and 128 MiB of stored read set files in all.",
		"GetReadSet returns a stored file (SOURCE1 or SOURCE2; an unaligned read set has no INDEX) in parts of 104,857,600 bytes, so every file has one part. ListReadSets and the job lists apply every member of their filter, creation times included. StartReadSetExportJob writes the files to <destination><read set ID>/import_source1.fastq.gz and import_source2.fastq.gz with the job's role (s3:PutObject); the key names are the simulator's. Both jobs finish inside the request that starts them, so Start already answers the final status, and their clientToken returns the same job for 24 hours. At most 5 of them run at once, import and export jobs of every Region together (AWS allows 5 of each in a Region); another Start is refused with ServiceQuotaExceededException. BatchDeleteReadSet reports each read set it does not find in errors. A sequence store that holds read sets and a reference that a read set uses can't be deleted (ConflictException). The import job checks omics:StartReadSetImportJob on the sequence store, iam:PassRole on the role and omics:TagResource on the store when a source carries tags; the export job checks its own action and iam:PassRole.",
		"CreateWorkflow takes the definition only as definitionZip in the request (at most 256 KiB with everything else, a simulator bound; definitionUri, repositories, README and container registry members are refused). It reads the list of files, finds the engine and the main definition file by the rules of the user guide, and stores them with the SHA-256 digest of the archive and the parameterTemplate; the archive itself is not kept, nothing in it is parsed or linted, and no template is derived from it. An archive whose main file can't be told makes a FAILED workflow with a status message: the ones for multiple definition types and for multiple top-level files are documented, while \"Zip file contains no usable workflow definition file\" and \"Zip file does not contain the main definition file\" are the simulator's own. An ACTIVE workflow says in statusMessage that its runs can't succeed: the simulator has no WDL, Nextflow or CWL engine. StartRun checks the ACTIVE workflow, the run group, the run cache and the parameters against the template, and stores a run that is FAILED at once without a startTime. roleArn must be a role of this account; when that role does not exist or does not trust omics.amazonaws.com the failureReason is the documented ASSUME_ROLE_FAILED, otherwise it is SIMULATOR_HAS_NO_WORKFLOW_ENGINE. The policies of the role are not evaluated, no task exists and nothing is written to outputUri. Run group limits and run caches therefore never take effect. Ready2Run workflows, workflow versions, run tasks, run batches, CancelRun and duplicating a run (runId) are not implemented.",
		"Activation and multipart upload of read sets, sequence store S3 access and S3 access policies, shares and configurations are not implemented. Variant stores and annotation stores have not been open to new customers since November 7, 2025 (Document history for the HealthOmics User Guide), so they are not offered. Every operation that is not bound returns UnknownOperationException with HTTP 501.",
		"Identifiers are numeric as the official patterns require (10 digits). Run group, run cache, sequence store, workflow and run creates derive the identifier from their idempotency token (requestId, clientToken), so replaying the same request returns the same record and reusing a token with different parameters fails with ConflictException; a token reused after its 24-hour replay window can recreate an identifier. CreateReferenceStore models no idempotency token: its clientToken is accepted but not recorded. Names need not be unique. s3AccessConfig of a sequence store is refused because it would create an S3 access point; sseConfig, fallbackLocation, propagatedSetLevelTags and eTagAlgorithmFamily (MD5up when omitted) are stored without contacting KMS or S3, and S3 locations must be s3://bucket with an optional prefix. ListSequenceStores filters by name and status and ListReferenceStores by name, with the time bounds refused. Tags can't contain control characters, and import and export jobs, which have no ARN in AWS, are not tagging targets. The lists return at most 100 items per page by default, a simulator choice within the model's 1 to 100. The sources read and every simulator decision are listed in docs/aws-omics.md.",
	},
}

// omicsNumericID returns the 10 digit identifier the official patterns
// require, derived from the idempotency token when there is one so that a
// replayed request keeps its identity and fingerprint.
func omicsNumericID(operation, token string) string {
	seed := make([]byte, 8)
	if token != "" {
		sum := sha256.Sum256([]byte(operation + "\x00" + token))
		copy(seed, sum[:8])
	} else {
		_, _ = rand.Read(seed) // never fails since Go 1.24
	}
	return strconv.FormatUint(binary.BigEndian.Uint64(seed)%9_000_000_000+1_000_000_000, 10)
}

// omicsIdentity assigns the numeric identifier a create operation stores.
func omicsIdentity(operation, tokenMember string) func(map[string]any) error {
	return func(input map[string]any) error {
		token, _ := input[tokenMember].(string)
		input["id"] = omicsNumericID(operation, token)
		return nil
	}
}

// omicsS3Location is the documented S3 location of run caches and fallback
// locations: a bucket name, optionally followed by a prefix. The official
// pattern repeats a count RE2 cannot compile, so the shape does not enforce it.
var omicsS3Location = regexp.MustCompile(`^s3://[a-z0-9][a-z0-9.-]{1,61}[a-z0-9](/.*)?$`)

// omicsLocation requires the named members, when supplied, to be S3 locations.
func omicsLocation(members ...string) func(map[string]any) error {
	return func(input map[string]any) error {
		for _, member := range members {
			if text, ok := input[member].(string); ok && text != "" && !omicsS3Location.MatchString(text) {
				return Failure("ValidationException", member+" must be an S3 location such as s3://bucket/prefix.")
			}
		}
		return nil
	}
}

// omicsCreate assigns the numeric identifier and checks the S3 locations.
func omicsCreate(operation, tokenMember string, locations ...string) func(map[string]any) error {
	identity, check := omicsIdentity(operation, tokenMember), omicsLocation(locations...)
	return func(input map[string]any) error {
		if err := check(input); err != nil {
			return err
		}
		return identity(input)
	}
}

// omicsStoreFilter flattens the equality members of a store list Filter onto
// the stored members they compare and refuses the time bounds.
func omicsStoreFilter(withStatus bool) func(map[string]any) error {
	return func(input map[string]any) error {
		filter, ok := input["filter"].(map[string]any)
		if !ok {
			return nil
		}
		delete(input, "filter")
		for member, value := range filter {
			if member != "name" && !(withStatus && member == "status") {
				return Failure("ValidationException", "Filter "+member+" is not supported by the simulator.")
			}
			input[member] = value
		}
		return nil
	}
}

// keyspaces serves Amazon Keyspaces keyspaces, tables and user-defined types
// as configuration records, and the rows of the tables to CQL clients on a
// local port of each Region.
var keyspaces = &Service{
	Model: "keyspaces", Title: "Amazon Keyspaces (for Apache Cassandra)", IAMPrefix: "cassandra", Issues: []int{126}, Ports: keyspacesPorts,
	Resources: []*Resource{
		{Kind: "keyspace", Shape: "GetKeyspaceResponse", Summary: "KeyspaceSummary", ID: "name", Unique: true, Limit: keyspacesRegionLimit, Cascade: true,
			ARN:       "arn:{partition}:cassandra:{region}:{account}:/keyspace/{name}/",
			ARNMember: "resourceArn", NameMember: "keyspaceName", TagOnCreate: "TagResource", Generate: map[string]any{"replicationStrategy": "SINGLE_REGION"}},
		{Kind: "table", Shape: "GetTableResponse", Summary: "TableSummary", Parent: "keyspace", ParentMember: "keyspaceName", ID: "name", Unique: true, Limit: keyspacesRegionLimit,
			ARN:       "arn:{partition}:cassandra:{region}:{account}:/keyspace/{parentName}/table/{name}",
			ARNMember: "resourceArn", NameMember: "tableName", TagOnCreate: "TagResource", CheckCreate: keyspacesNewTable,
			Generate: map[string]any{"keyspaceName": "$parentName", "status": "ACTIVE", "creationTimestamp": "$now",
				"capacitySpecification":   map[string]any{"throughputMode": "PAY_PER_REQUEST"},
				"encryptionSpecification": map[string]any{"type": "AWS_OWNED_KMS_KEY"},
				"pointInTimeRecovery":     map[string]any{"status": "DISABLED"}}},
		// A type has no ARN in AWS: this one is only the key of the stored row.
		{Kind: "type", Shape: "GetTypeResponse", Parent: "keyspace", ParentMember: "keyspaceName", ID: "name", Unique: true, Limit: keyspacesRegionLimit,
			ARN:        "arn:{partition}:cassandra:{region}:{account}:/keyspace/{parentName}/type/{name}",
			NameMember: "typeName", CheckCreate: keyspacesNewType,
			Generate: map[string]any{"keyspaceName": "$parentName", "keyspaceArn": "$parentArn", "status": "ACTIVE", "lastModifiedTimestamp": "$now",
				"directReferringTables": []any{}, "directParentTypes": []any{}}},
	},
	Ops: []Op{
		{Name: "CreateKeyspace", Kind: Create, Resource: "keyspace", Action: "Create", From: "replicationSpecification", Check: keyspacesCreateKeyspace},
		{Name: "GetKeyspace", Kind: Read, Resource: "keyspace", Action: "Select", Lookup: "keyspaceName", By: "name", AuthorizeResource: keyspacesSystemTable("keyspaces")},
		{Name: "ListKeyspaces", Kind: List, Resource: "keyspace", Action: "Select", AuthorizeResource: keyspacesSystemTable("keyspaces")},
		{Name: "DeleteKeyspace", Kind: Delete, Resource: "keyspace", Action: "Drop", Lookup: "keyspaceName", By: "name"},
		{Name: "CreateTable", Kind: Create, Resource: "table", Action: "Create", Parent: "keyspaceName", Check: keyspacesCreateTable},
		{Name: "GetTable", Kind: Read, Resource: "table", Action: "Select", Parent: "keyspaceName", Lookup: "tableName", Handle: keyspacesGetTable},
		{Name: "ListTables", Kind: List, Resource: "table", Action: "Select", Parent: "keyspaceName", AuthorizeResource: keyspacesSystemTable("tables")},
		{Name: "UpdateTable", Kind: Update, Resource: "table", Action: "Alter", Parent: "keyspaceName", Lookup: "tableName", Check: keyspacesUpdateTable, Handle: keyspacesAlterTable},
		{Name: "DeleteTable", Kind: Delete, Resource: "table", Action: "Drop", Parent: "keyspaceName", Lookup: "tableName", By: "name"},
		{Name: "CreateType", Kind: Create, Resource: "type", Action: "Create", Parent: "keyspaceName", AuthorizeResource: keyspacesOwningKeyspace, Check: keyspacesCreateType},
		{Name: "GetType", Kind: Read, Resource: "type", Action: "Select", Parent: "keyspaceName", Lookup: "typeName", Check: keyspacesTypeName, Handle: keyspacesGetType},
		{Name: "ListTypes", Kind: List, Resource: "type", Action: "Select", Parent: "keyspaceName", ListValue: "typeName", AuthorizeResource: keyspacesSystemTable("types")},
		{Name: "DeleteType", Kind: Delete, Resource: "type", Action: "Drop", Parent: "keyspaceName", Lookup: "typeName", By: "name", AuthorizeResource: keyspacesOwningKeyspace, Check: keyspacesTypeName, CheckInUse: keyspacesTypeInUse},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: keyspacesTagInput, Handle: keyspacesTag},
		{Name: "UntagResource", Kind: Native, Check: keyspacesTagTarget, Handle: keyspacesUntag},
		{Name: "ListTagsForResource", Kind: Native, Action: "Select", Check: keyspacesTagTarget, Handle: keyspacesListTags},
	},
	Bounds: []string{
		"Keyspaces, tables and user-defined types (UDTs) are stored configuration records served by the control-plane operations of the pinned model. The four AWS-owned system keyspaces are not listed by the API, and creating a keyspace with one of their names (system, system_schema, system_schema_mcs, system_multiregion_info) fails with ConflictException. Creation, update and deletion complete at once: a table is ACTIVE when CreateTable returns and no CREATING, UPDATING or DELETING status is ever reported. RestoreTable (no backups exist), GetTableAutoScalingSettings and UpdateKeyspace return UnknownOperationException with HTTP 501.",
		"Rows are read and written with CQL on a local port of the Region, over TLS on 127.0.0.1, that is open while the Region has a keyspace; GET /_simulator/v1/local-ports lists it, and no Cassandra runs behind it. Versions 3 and 4 of the native protocol are served without compression, tracing or events. Clients sign in with a user name and password, which are a credential of the simulator and not service-specific credentials, or with the SigV4 plugin of Amazon Keyspaces, whose session token is not compared. Each statement needs cassandra:Select or cassandra:Modify on its table, and drivers need Select on the system keyspaces to connect. SELECT names the whole partition key with =, clustering columns in their order with = and a range on the last one, or no key at all, with ORDER BY, LIMIT, COUNT(*), TTL and paging; INSERT, UPDATE and DELETE take USING TTL and IF conditions and need LOCAL_QUORUM; batches are applied at once or not at all; CREATE and DROP KEYSPACE, TABLE and TYPE and ALTER TABLE run the operation of the control plane. ALLOW FILTERING, IN, token(), JSON, DISTINCT, aggregates, WRITETIME, USING TIMESTAMP, writes to tables with client-side timestamps, counters, static columns, single elements of a collection and an unlogged batch with conditions on several partitions are refused. Documented quotas are enforced (rows of 1 MB, partition keys of 2,048 and clustering columns of 850 bytes, 225 regular columns per write and 166 with a TTL, 100 statements of a logged and 30 of an unlogged batch, 1,000 rows of a range delete); limits of the simulator are 10,000 rows and 16 MB per table, 40,000 rows and 64 MB for all tables, messages of 2 MB that arrive within 10 seconds, answers of 4 MB, prepared statements of 64 KB, 32 MB of rows and 2 seconds for one statement or batch, and 128 MB of messages, schemas in use and unread answers for all clients.",
		"Only single-Region keyspaces exist: replicationSpecification must be SINGLE_REGION (the default) without a regionList, so UpdateKeyspace, which only adds a Region, is not implemented and no replication status is reported. CreateTable and UpdateTable refuse replicaSpecifications, cdcSpecification and autoScalingSpecification with ValidationException. UpdateTable changes exactly one of capacitySpecification, encryptionSpecification, pointInTimeRecovery, ttl, defaultTimeToLive and clientSideTimestamps, or adds columns; a request with two of them fails with ValidationException, as the model documents one setting per operation, and a request with none is accepted and changes nothing. addColumns appends columns in request order; a name that the table already has (compared without case) fails with ValidationException. Columns cannot be removed, renamed or made static afterwards, as in the official API. Capacity defaults to PAY_PER_REQUEST and PROVISIONED needs readCapacityUnits and writeCapacityUnits; lastUpdateToPayPerRequestTimestamp is set when a PROVISIONED table changes to PAY_PER_REQUEST. A customer managed key needs kmsKeyIdentifier, stored without contacting KMS. The documented limits on how often capacity may decrease and encryption may change per day, the 40,000 unit throughput quotas, and the 350 KB table and 25 KB UDT schema size quotas are not enforced; no earliestRestorableTimestamp, stream ARN or table size is reported.",
		"Table schemas must name at least one partition key, define every column once (names compare without case), list partition, clustering and static columns among the columns without reusing a column as both a key and a static column, and use the data types of the Keyspaces data type list: the scalar types, or list, set, map, tuple and frozen collections of them. A UDT is named by its unquoted name directly inside frozen<>, or as the whole type of a table column (the form of the developer guide's ALTER TABLE example); a UDT directly inside an unfrozen collection, and an unfrozen UDT in a UDT field, are refused with ValidationException although Cassandra's rules for them are not restated in the Keyspaces documentation. Every named UDT must already exist in the same keyspace (ValidationException otherwise; the exception AWS uses is not documented). Words are separated by <, >, commas and white space, tabs and line breaks included; a word is a collection keyword only where < follows it, after any white space, so a UDT called list, set, map, tuple or frozen is resolved like any other. Column names must be non-empty, and column and UDT field names may not contain control characters (ValidationException); field names keep the model's length of 1 to 128 characters, and no other identifier rule or length is applied to either. More than 8 nested frozen keywords in one type fail with ServiceQuotaExceededException (the documented quota of 8 nested frozen collections; how AWS counts levels is not documented). Whether a data type is allowed in a key is not checked by the API; CQL refuses a table with a counter or an unfrozen collection in its key.",
		"UDT names are 1 to 48 letters, digits and underscores starting with a letter and are stored in lowercase as documented; double-quoted names are refused. Fields need distinct names. GetTable reports a member the table was created without as the get-table example of the developer guide does: comment with an empty message, defaultTimeToLive 0, no staticColumns and, for a table that was always PAY_PER_REQUEST, its creation time as lastUpdateToPayPerRequestTimestamp; these defaults are not stored. Earlier versions did not record a change from PROVISIONED to PAY_PER_REQUEST, so a table they changed that way also reports its creation time there. GetType computes directReferringTables and directParentTypes from the tables and UDTs of the keyspace on every read; maxNestingDepth is not reported because the documentation does not define how it is counted. DeleteType is refused with ConflictException while a table or another UDT uses the type (the API reference says only that such a type cannot be deleted; the exception is the simulator's choice). A UDT cannot be altered, as in the official API. Documented quotas are enforced with ServiceQuotaExceededException, counted in the write transaction: 256 keyspaces, 256 tables and 256 UDTs per Region across all keyspaces, 50 UDTs per table, 100 tables per UDT, 10 direct child and 10 direct parent UDTs per UDT, and 8 levels of nested UDTs (counted as the number of UDTs on the longest chain, the simulator's reading). Keyspace and table names are stored as given and are unique per Region and keyspace by exact spelling; a keyspace deletes its tables and UDTs with it. Rows stored by earlier versions stay readable: a table or UDT that names a UDT which was never created is served as stored, and the missing UDT is reported with ValidationException when columns are next added to that table. Earlier versions could store a UDT that names itself or UDTs that name each other: a UDT that names only itself can be deleted, UDTs that name each other refuse DeleteType with ConflictException until DeleteKeyspace removes them, and a new UDT that names one of them fails with ServiceQuotaExceededException because a cycle counts as deeper than 8 levels. A stored UDT may also name a UDT that did not exist yet: creating that UDT counts the stored one as a direct parent and fails with ServiceQuotaExceededException when it would close a cycle, make a chain deeper than 8 levels or give the new UDT more than 10 direct parents.",
		"Authorization follows the service authorization reference and the API reference: Create on the keyspace ARN for CreateKeyspace and CreateType, Create on the table ARN for CreateTable, plus TagResource on the new resource when the request carries tags; Drop on the keyspace for DeleteKeyspace and DeleteType and on the table for DeleteTable; Alter on the table for UpdateTable; Alter and TagResource for TagResource, and Alter and UntagResource for UntagResource, on the tagged resource. A UDT has no ARN and is authorized on its keyspace. Reads need Select on the system keyspace, which AWS documents as the policy resource /keyspace/system*: the simulator evaluates Select on arn:aws:cassandra:region:account:/keyspace/system_schema_mcs/table/keyspaces for GetKeyspace and ListKeyspaces, .../table/tables for GetTable and ListTables, .../table/types for GetType and ListTypes and .../table/tags for ListTagsForResource (the exact resource AWS evaluates is not documented); GetTable and ListTagsForResource also need Select on the table or keyspace they name. The multi-Region actions are never evaluated. AccessDeniedException and every other modeled client error is HTTP 400, as the API reference documents. Only keyspace and table ARNs can be tagged; any other ARN fails with ValidationException. Tag keys and values take letters, white space, numbers and + - = . _ : /, a key cannot start with aws:, and a resource holds at most 50 tags (ValidationException beyond that; AWS does not document the exception). UntagResource removes the given key and value pairs and fails with ValidationException, removing nothing, when a pair is not a tag of the resource (AWS does not document this case). ListTagsForResource returns tags in key order, all of them without maxResults, with a nextToken bound to the resource and Region.",
	},
}

// keyspacesSystem are the AWS-owned keyspaces every account has.
var keyspacesSystem = []string{"system", "system_schema", "system_schema_mcs", "system_multiregion_info"}

// keyspacesTypeNamePattern is the documented user-defined type name rule.
var keyspacesTypeNamePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,47}$`)

// keyspacesIdentifier is an unquoted CQL identifier naming a user-defined type.
var keyspacesIdentifier = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

var (
	// keyspacesScalars are the scalar types of the Keyspaces data type list.
	keyspacesScalars = []string{"ascii", "bigint", "blob", "boolean", "counter", "date", "decimal", "double", "float", "inet", "int", "smallint",
		"text", "time", "timestamp", "timeuuid", "tinyint", "uuid", "varchar", "varint"}
	keyspacesCollections = []string{"list", "set", "map", "tuple", "frozen"}
)

// keyspacesFrozenDepth is the deepest nesting of frozen keywords in a CQL type.
func keyspacesFrozenDepth(text string) int {
	text = strings.ToLower(text)
	deepest, depth := 0, 0
	var open []bool
	word := 0
	for i, c := range text {
		switch c {
		case '<':
			frozen := strings.TrimSpace(text[word:i]) == "frozen"
			open = append(open, frozen)
			if frozen {
				depth++
				deepest = max(deepest, depth)
			}
			word = i + 1
		case '>':
			if len(open) > 0 {
				if open[len(open)-1] {
					depth--
				}
				open = open[:len(open)-1]
			}
			word = i + 1
		case ',':
			word = i + 1
		}
	}
	return deepest
}

// keyspacesCQLType checks a CQL type: a scalar type, or a collection of
// them. A user-defined type name is accepted where frozen is set: directly
// inside frozen, and as the whole type of a table column.
func keyspacesCQLType(text string, frozen bool) bool {
	text = strings.ToLower(strings.TrimSpace(text))
	head, rest, generic := strings.Cut(text, "<")
	head = strings.TrimSpace(head)
	if !generic {
		return slices.Contains(keyspacesScalars, text) || frozen && keyspacesIdentifier.MatchString(text)
	}
	if !slices.Contains(keyspacesCollections, head) || !strings.HasSuffix(rest, ">") {
		return false
	}
	rest = strings.TrimSuffix(rest, ">")
	depth, start := 0, 0
	arguments := []string{}
	for i, c := range rest {
		switch c {
		case '<':
			depth++
		case '>':
			depth--
		case ',':
			if depth == 0 {
				arguments = append(arguments, rest[start:i])
				start = i + 1
			}
		}
	}
	arguments = append(arguments, rest[start:])
	if depth != 0 || head == "frozen" && len(arguments) != 1 || head == "map" && len(arguments) != 2 || (head == "list" || head == "set") && len(arguments) != 1 {
		return false
	}
	for _, argument := range arguments {
		if !keyspacesCQLType(argument, head == "frozen") {
			return false
		}
	}
	return true
}

func keyspacesCreateKeyspace(input map[string]any) error {
	if name, _ := input["keyspaceName"].(string); slices.Contains(keyspacesSystem, strings.ToLower(name)) {
		return Failure("ConflictException", "The keyspace "+name+" is an AWS-owned system keyspace.")
	}
	if spec, ok := input["replicationSpecification"].(map[string]any); ok {
		if spec["replicationStrategy"] != "SINGLE_REGION" || spec["regionList"] != nil {
			return Failure("ValidationException", "Only single-Region keyspaces are supported: use SINGLE_REGION without regionList.")
		}
	}
	return keyspacesTags(input["tags"])
}

// keyspacesColumnType checks the name and the CQL type of a table column.
func keyspacesColumnType(name, text string) error {
	if name == "" || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return Failure("ValidationException", "A column name must be non-empty and free of control characters.")
	}
	if !keyspacesCQLType(text, true) {
		return Failure("ValidationException", "The type of column "+name+" is not a supported CQL data type.")
	}
	if keyspacesFrozenDepth(text) > keyspacesFrozenNesting {
		return Failure("ServiceQuotaExceededException", "The type of column "+name+" nests more than 8 frozen collections.")
	}
	return nil
}

// keyspacesSchema applies the documented rules of a table schema.
func keyspacesSchema(schema map[string]any) error {
	columns := map[string]bool{}
	all, _ := schema["allColumns"].([]any)
	for _, item := range all {
		column := item.(map[string]any)
		name := strings.ToLower(column["name"].(string))
		if columns[name] {
			return Failure("ValidationException", "The column "+name+" is defined twice.")
		}
		columns[name] = true
		if err := keyspacesColumnType(name, column["type"].(string)); err != nil {
			return err
		}
	}
	keys := map[string]bool{}
	for _, member := range []string{"partitionKeys", "clusteringKeys", "staticColumns"} {
		entries, _ := schema[member].([]any)
		if member == "partitionKeys" && len(entries) == 0 {
			return Failure("ValidationException", "A table needs at least one partition key.")
		}
		for _, item := range entries {
			name := strings.ToLower(item.(map[string]any)["name"].(string))
			if !columns[name] {
				return Failure("ValidationException", "The "+member+" entry "+name+" is not one of allColumns.")
			}
			if member != "staticColumns" && keys[name] {
				return Failure("ValidationException", "The key column "+name+" is listed twice.")
			}
			if member == "staticColumns" && keys[name] {
				return Failure("ValidationException", "The key column "+name+" cannot be static.")
			}
			if member != "staticColumns" {
				keys[name] = true
			}
		}
	}
	return nil
}

// keyspacesTableOptions checks the capacity and encryption settings both
// table operations accept, and refuses the settings that need a second Region
// or a change stream.
func keyspacesTableOptions(input map[string]any) error {
	for _, member := range []string{"replicaSpecifications", "cdcSpecification", "autoScalingSpecification"} {
		if _, ok := input[member]; ok {
			return Failure("ValidationException", member+" is not supported: the simulator has one Region, no change streams and no auto scaling.")
		}
	}
	if spec, ok := input["capacitySpecification"].(map[string]any); ok {
		_, read := spec["readCapacityUnits"]
		_, write := spec["writeCapacityUnits"]
		switch {
		case spec["throughputMode"] == "PROVISIONED" && !(read && write):
			return Failure("ValidationException", "Provisioned capacity mode requires readCapacityUnits and writeCapacityUnits.")
		case spec["throughputMode"] == "PAY_PER_REQUEST" && (read || write):
			return Failure("ValidationException", "On-demand capacity mode takes no capacity units.")
		}
	}
	if spec, ok := input["encryptionSpecification"].(map[string]any); ok {
		_, key := spec["kmsKeyIdentifier"]
		switch {
		case spec["type"] == "CUSTOMER_MANAGED_KMS_KEY" && !key:
			return Failure("ValidationException", "A customer managed key requires kmsKeyIdentifier.")
		case spec["type"] == "AWS_OWNED_KMS_KEY" && key:
			return Failure("ValidationException", "kmsKeyIdentifier applies only to a customer managed key.")
		}
	}
	return nil
}

func keyspacesCreateTable(input map[string]any) error {
	if err := keyspacesTableOptions(input); err != nil {
		return err
	}
	if err := keyspacesTags(input["tags"]); err != nil {
		return err
	}
	schema, _ := input["schemaDefinition"].(map[string]any)
	return keyspacesSchema(schema)
}

func keyspacesUpdateTable(input map[string]any) error {
	if err := keyspacesTableOptions(input); err != nil {
		return err
	}
	settings := 0
	for _, member := range []string{"addColumns", "capacitySpecification", "encryptionSpecification", "pointInTimeRecovery", "ttl", "defaultTimeToLive", "clientSideTimestamps"} {
		if _, ok := input[member]; ok {
			settings++
		}
	}
	if settings > 1 {
		return Failure("ValidationException", "Only one table setting can be updated per UpdateTable operation.")
	}
	seen := map[string]bool{}
	added, _ := input["addColumns"].([]any)
	for _, item := range added {
		column := item.(map[string]any)
		name := strings.ToLower(column["name"].(string))
		if seen[name] {
			return Failure("ValidationException", "The column "+name+" is added twice.")
		}
		seen[name] = true
		if err := keyspacesColumnType(name, column["type"].(string)); err != nil {
			return err
		}
	}
	return nil
}

// keyspacesTypeName lowercases a type name, as Keyspaces does for unquoted names.
func keyspacesTypeName(input map[string]any) error {
	lowerMember(input, "typeName")
	return nil
}

func keyspacesCreateType(input map[string]any) error {
	if name, _ := input["typeName"].(string); !keyspacesTypeNamePattern.MatchString(name) {
		return Failure("ValidationException", "Type names are 1 to 48 letters, digits and underscores starting with a letter; double-quoted names are not supported.")
	}
	lowerMember(input, "typeName")
	seen := map[string]bool{}
	fields, _ := input["fieldDefinitions"].([]any)
	if len(fields) == 0 {
		return Failure("ValidationException", "A type needs at least one field.")
	}
	for _, item := range fields {
		field := item.(map[string]any)
		name := strings.ToLower(field["name"].(string))
		if seen[name] {
			return Failure("ValidationException", "The field "+name+" is defined twice.")
		}
		seen[name] = true
		if strings.IndexFunc(name, unicode.IsControl) >= 0 {
			return Failure("ValidationException", "A field name must be free of control characters.")
		}
		if !keyspacesCQLType(field["type"].(string), false) {
			return Failure("ValidationException", "The type of field "+name+" is not a supported CQL data type; a nested user-defined type must be frozen.")
		}
		if keyspacesFrozenDepth(field["type"].(string)) > keyspacesFrozenNesting {
			return Failure("ServiceQuotaExceededException", "The type of field "+name+" nests more than 8 frozen collections.")
		}
	}
	return nil
}

// grafana serves Amazon Managed Grafana workspaces as configuration records.
var grafana = &Service{
	Model: "grafana", Title: "Amazon Managed Grafana", IAMPrefix: "grafana", Issues: []int{201},
	Resources: []*Resource{
		{Kind: "workspace", Shape: "WorkspaceDescription", Summary: "WorkspaceSummary", ID: "hex:10:g-", IDMember: "id", Limit: 5,
			TagOnCreate: "TagResource", Beside: []string{"configuration"},
			ARN: "arn:{partition}:grafana:{region}:{account}:/workspaces/{id}", ARNMember: "",
			Aliases: map[string]string{"workspaceName": "name", "workspaceDescription": "description", "workspaceDataSources": "dataSources",
				"workspaceNotificationDestinations": "notificationDestinations", "workspaceOrganizationalUnits": "organizationalUnits",
				"removeVpcConfiguration": "vpcConfiguration", "removeNetworkAccessConfiguration": "networkAccessControl"},
			Generate: map[string]any{"status": "ACTIVE", "created": "$now", "modified": "$now", "grafanaVersion": grafanaDefaultVersion, "dataSources": []any{}}},
	},
	Ops: []Op{
		{Name: "CreateWorkspace", Kind: Create, Resource: "workspace", Check: grafanaCreate, AuthorizeResource: grafanaAnyWorkspace},
		{Name: "DescribeWorkspace", Kind: Read, Resource: "workspace", Lookup: "workspaceId"},
		{Name: "ListWorkspaces", Kind: List, Resource: "workspace"},
		{Name: "UpdateWorkspace", Kind: Update, Resource: "workspace", Lookup: "workspaceId", Touch: []string{"modified"}, Check: grafanaUpdate, Merged: grafanaMerged,
			Fields: []string{"accountAccessType", "networkAccessControl", "organizationRoleName", "permissionType", "removeNetworkAccessConfiguration",
				"removeVpcConfiguration", "stackSetName", "vpcConfiguration", "workspaceDataSources", "workspaceDescription", "workspaceName",
				"workspaceNotificationDestinations", "workspaceOrganizationalUnits", "workspaceRoleArn"}},
		{Name: "DeleteWorkspace", Kind: Delete, Resource: "workspace", Lookup: "workspaceId", Set: map[string]any{"status": "DELETING"}},
		{Name: "DescribeWorkspaceConfiguration", Kind: Native, Handle: grafanaDescribeConfiguration},
		{Name: "UpdateWorkspaceConfiguration", Kind: Native, Handle: grafanaUpdateConfiguration},
		{Name: "ListVersions", Kind: Native, Handle: grafanaListVersions},
		{Name: "ListPermissions", Kind: Native, Handle: grafanaListPermissions},
		{Name: "UpdatePermissions", Kind: Native, Handle: grafanaUpdatePermissions},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Workspaces are stored configuration records that are ACTIVE at once: no Grafana server, workspace URL, dashboard, data source object, notification channel or license exists, and endpoint is never returned. The Grafana HTTP API of a workspace is not an operation of the Amazon Managed Grafana model and is not served. No VPC endpoint, network interface or IAM role is created, and none is checked when the workspace is stored.",
		"One local path draws a panel from stored samples; it belongs to this simulator, not to AWS or Grafana: GET /_grafana/panel with workspaceId, userId, prometheusWorkspaceId, query, start, end and step, sent with X-Simulator-Service: grafana or dummy SigV4 credentials for grafana. It evaluates the PromQL subset of the local Amazon Managed Service for Prometheus at each step, for at most 300 points and 8 series and a bounded amount of evaluation work after one search for the series under the limits of an instant query; the due rules of the Prometheus workspace are evaluated first, as for every query, and the panel is not stored. The named SSO_USER needs a role of its own in the workspace (any role may query, as the user guide says; a role held through a group is not known), workspaceDataSources must list PROMETHEUS, and the workspace role must exist, trust grafana.amazonaws.com without a condition and allow aps:QueryMetrics on the Prometheus workspace. The user is named and not authenticated, so the caller itself also needs grafana:DescribeWorkspace, grafana:ListPermissions and aps:QueryMetrics. No other data source can be queried.",
		"Not implemented, HTTP 501 UnknownOperationException: DescribeWorkspaceAuthentication, UpdateWorkspaceAuthentication, AssociateLicense, DisassociateLicense, CreateWorkspaceApiKey, DeleteWorkspaceApiKey, CreateWorkspaceServiceAccount, DeleteWorkspaceServiceAccount, ListWorkspaceServiceAccounts, CreateWorkspaceServiceAccountToken, DeleteWorkspaceServiceAccountToken and ListWorkspaceServiceAccountTokens. API keys and service account tokens are secrets that only a Grafana server accepts, so none is generated, stored or returned.",
		"CreateWorkspace stores authenticationProviders as the authentication summary, with samlConfigurationStatus NOT_CONFIGURED when SAML is listed because SAML cannot be configured. Only CUSTOMER_MANAGED permissions are accepted, as the documentation prescribes for the API, and they need a workspaceRoleArn (an IAM role ARN that is stored without checking that the role exists; the panel path checks the role at each request); ORGANIZATION account access needs workspaceOrganizationalUnits. A workspace is found by its ID only. 5 workspaces per Region is the documented default quota (ServiceQuotaExceededException, HTTP 402); workspaces stored by an earlier release beyond it stay usable.",
		"IAM follows the service authorization reference: CreateWorkspace is evaluated on *, with iam:PassRole on workspaceRoleArn and, when the request carries tags, grafana:TagResource on the new workspace; UpdateWorkspace evaluates iam:PassRole on a workspaceRoleArn it supplies; ListVersions with a workspace evaluates grafana:DescribeWorkspace and grafana:ListVersions on that workspace, and grafana:ListVersions on * without one; every other operation evaluates its own action on the workspace ARN before the workspace is looked up. The iam:PassedToService condition and tag condition keys are not evaluated.",
		"Grafana versions: ListVersions serves 9.4, 10.4 and 12.4, the version strings the official pages state. Version 8.4 is refused because AWS no longer supports Grafana version 8 (documentation removed 2026-10-01), and version 13, which AWS supports, is refused because no page that was read states its version string. CreateWorkspace accepts a listed version and defaults to 12.4, the latest listed. UpdateWorkspaceConfiguration upgrades to any later listed version at once, never downgrades (ValidationException), and accepts the stored version unchanged; ListVersions with workspace-id lists the later versions. The status never passes through UPGRADING or VERSION_UPDATING. A version stored by an earlier release is returned as stored and compared numerically.",
		"DescribeWorkspaceConfiguration returns the configuration string exactly as it was last sent, or {} (a simulator choice) when none was. The string must be one JSON object without duplicate keys that holds only the documented options plugins.pluginAdminEnabled and unifiedAlerting.enabled with boolean values; anything else is refused with ValidationException, a simulator choice because AWS's handling of other keys was not verified. The options are stored and have no effect, since no Grafana server exists; the documented removal of the alerting toggle in version 12 is not enforced.",
		"UpdatePermissions keeps one role per IAM Identity Center user or group ID in a workspace; IDs must match the documented pattern and are not resolved against IAM Identity Center, and the workspace's authentication providers are not consulted. Instructions run in order in one transaction and each applies to all of its users or to none. AWS does not document the error codes of the errors list, so these are simulator choices: 409 for ADD when the user or group has another role (revoke it first; adding the role already held is a no-op), 404 for REVOKE of a role that is not held (a user named twice in one instruction is revoked once), and 400 when the workspace would exceed 10000 entries, the number of the documented quota of provisioned users per workspace. ListPermissions filters by userId, groupId and userType, refuses userId together with groupId, and returns 100 entries per page (the model's maximum, a simulator choice) with a nextToken when maxResults is omitted. Deleting a workspace deletes its permissions.",
		"networkAccessControl prefix list IDs must look like pl-1a2b3c4d and at most 5 prefix lists and 5 VPC endpoints are accepted (documented quotas); VPC configurations need 2 to 6 distinct subnet IDs and 1 to 5 distinct security group IDs, none of which are resolved. A description holds letters, numbers, punctuation and spaces, as the model documents for CreateWorkspace; UpdateWorkspace applies the same rule, a simulator choice because the model documents no pattern for its description. UpdateWorkspace keeps omitted settings, removeVpcConfiguration and removeNetworkAccessConfiguration clear a stored setting and are refused together with a replacement, and the merged workspace must still satisfy the rules above. Workspace names need not be unique and ARNs are arn:aws:grafana:region:account:/workspaces/id. Deleting a workspace removes the record and returns it with status DELETING.",
	},
}

// grafanaDefaultVersion is the latest version the simulator serves, used
// when CreateWorkspace names none.
const grafanaDefaultVersion = "12.4"

// grafanaAnyWorkspace authorizes CreateWorkspace on "*": the service
// authorization reference lists no resource type for it.
func grafanaAnyWorkspace(*request, string) string { return "*" }

var (
	grafanaVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+(\.[0-9]+)?$`)
	grafanaPrefix  = regexp.MustCompile(`^pl-[0-9a-f]{8}([0-9a-f]{9})?$`)
)

// grafanaDistinct requires the identifiers of a list member to differ.
func grafanaDistinct(config map[string]any, member string) error {
	seen := map[string]bool{}
	ids, _ := config[member].([]any)
	for _, id := range ids {
		text, _ := id.(string)
		if seen[text] {
			return Failure("ValidationException", member+" must not contain duplicates.")
		}
		seen[text] = true
	}
	return nil
}

// grafanaSettings applies the documented rules of the network, VPC, role and permission members.
func grafanaSettings(input map[string]any) error {
	if access, ok := input["networkAccessControl"].(map[string]any); ok {
		ids, _ := access["prefixListIds"].([]any)
		if endpoints, _ := access["vpceIds"].([]any); len(ids) > 5 || len(endpoints) > 5 {
			return Failure("ValidationException", "Network access control holds at most 5 prefix lists and 5 VPC endpoints per workspace.")
		}
		for _, id := range ids {
			if text, _ := id.(string); !grafanaPrefix.MatchString(text) {
				return Failure("ValidationException", "Prefix list IDs look like pl-1a2b3c4d.")
			}
		}
	}
	if vpc, ok := input["vpcConfiguration"].(map[string]any); ok {
		for _, member := range []string{"subnetIds", "securityGroupIds"} {
			if err := grafanaDistinct(vpc, member); err != nil {
				return err
			}
		}
	}
	if text, ok := input["workspaceDescription"].(string); ok && !grafanaDescription.MatchString(text) {
		return Failure("ValidationException", "workspaceDescription holds letters, numbers, punctuation and spaces only.")
	}
	if arn, ok := input["workspaceRoleArn"].(string); ok && !iamRoleARN.MatchString(arn) {
		return Failure("ValidationException", "workspaceRoleArn must be an IAM role ARN.")
	}
	if kind, ok := input["permissionType"].(string); ok && kind != "CUSTOMER_MANAGED" {
		return Failure("ValidationException", "Only the CUSTOMER_MANAGED permission type is supported: the simulator creates no IAM roles.")
	}
	return nil
}

func grafanaCreate(input map[string]any) error {
	if err := grafanaSettings(input); err != nil {
		return err
	}
	if version, ok := input["grafanaVersion"].(string); ok && !containsString(grafanaVersions, version) {
		return Failure("ValidationException", "grafanaVersion must be one of "+strings.Join(grafanaVersions, ", ")+".")
	}
	if text, ok := input["configuration"].(string); ok {
		if err := grafanaConfiguration(text); err != nil {
			return err
		}
	}
	if _, ok := input["workspaceRoleArn"]; !ok {
		return Failure("ValidationException", "CUSTOMER_MANAGED permissions require workspaceRoleArn.")
	}
	if units, _ := input["workspaceOrganizationalUnits"].([]any); input["accountAccessType"] == "ORGANIZATION" && len(units) == 0 {
		return Failure("ValidationException", "ORGANIZATION account access requires workspaceOrganizationalUnits.")
	}
	providers, _ := input["authenticationProviders"].([]any)
	summary := map[string]any{"providers": providers}
	if slices.Contains(providers, any("SAML")) {
		summary["samlConfigurationStatus"] = "NOT_CONFIGURED"
	}
	delete(input, "authenticationProviders")
	input["authentication"] = summary
	return nil
}

// grafanaUpdate drops the removal flags set to false and refuses a flag
// combined with the replacement it removes.
func grafanaUpdate(input map[string]any) error {
	for flag, member := range map[string]string{"removeVpcConfiguration": "vpcConfiguration", "removeNetworkAccessConfiguration": "networkAccessControl"} {
		switch value, present := input[flag]; {
		case !present:
		case value != true:
			delete(input, flag)
		case input[member] != nil:
			return Failure("ValidationException", flag+" cannot be combined with "+member+".")
		}
	}
	return grafanaSettings(input)
}

// grafanaMerged clears the settings the removal flags name and requires the
// merged workspace to keep a role for customer managed permissions and
// organizational units for organization access.
func grafanaMerged(document, supplied map[string]any) error {
	for flag, member := range map[string]string{"removeVpcConfiguration": "vpcConfiguration", "removeNetworkAccessConfiguration": "networkAccessControl"} {
		if supplied[flag] == true {
			delete(document, member)
		}
	}
	if units, _ := document["organizationalUnits"].([]any); document["accountAccessType"] == "ORGANIZATION" && len(units) == 0 {
		return Failure("ValidationException", "ORGANIZATION account access requires workspaceOrganizationalUnits.")
	}
	return nil
}
