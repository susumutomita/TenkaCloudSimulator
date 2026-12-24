package catalog

import (
	"regexp"
	"strconv"
	"unicode/utf8"
)

// Reviewed bounded specifications for further security, identity and
// compliance services. Each binds only official operations whose effect is
// configuration metadata: nothing is scanned or detected, no finding,
// evidence or key material exists, no identity store or HSM is provisioned,
// no log is ingested and no external system is contacted.
//
// AWS CloudHSM (cloudhsm.go) is the control plane of clusters without any HSM,
// AWS Directory Service (directoryservice.go) of directories without a domain
// controller.

var guardDuty = &Service{
	Model: "guardduty", Title: "Amazon GuardDuty", IAMPrefix: "guardduty", Issues: []int{255},
	Resources: []*Resource{
		{Kind: "detector", Shape: "GetDetectorResponse", ID: "hex:32", IDMember: "DetectorId", Limit: 1, Cascade: true,
			ARN: "arn:{partition}:guardduty:{region}:{account}:detector/{id}",
			Generate: map[string]any{"CreatedAt": "$now", "UpdatedAt": "$now", "Status": "ENABLED", "FindingPublishingFrequency": "SIX_HOURS",
				"ServiceRole": "$fmt:arn:{partition}:iam::{account}:role/aws-service-role/guardduty.amazonaws.com/AWSServiceRoleForAmazonGuardDuty"}},
		{Kind: "filter", Shape: "GetFilterResponse", Parent: "detector", ID: "name", NameMember: "Name", Unique: true, Limit: 100,
			ARN:      "arn:{partition}:guardduty:{region}:{account}:detector/{parent}/filter/{name}",
			Generate: map[string]any{"Action": "NOOP"}},
	},
	Ops: []Op{
		{Name: "CreateDetector", Kind: Create, Resource: "detector", Accept: []string{"Enable"}, Check: enabledDetector},
		{Name: "GetDetector", Kind: Read, Resource: "detector", Lookup: "DetectorId"},
		{Name: "ListDetectors", Kind: List, Resource: "detector", ListValue: "DetectorId"},
		{Name: "UpdateDetector", Kind: Update, Resource: "detector", Lookup: "DetectorId", Accept: []string{"Enable"}, Check: enabledDetector,
			Fields: []string{"FindingPublishingFrequency"}, Touch: []string{"UpdatedAt"}},
		{Name: "DeleteDetector", Kind: Delete, Resource: "detector", Lookup: "DetectorId"},
		{Name: "CreateFilter", Kind: Create, Resource: "filter", Parent: "DetectorId", Check: guardDutyFilterCriteria},
		{Name: "GetFilter", Kind: Read, Resource: "filter", Parent: "DetectorId", Lookup: "FilterName"},
		{Name: "ListFilters", Kind: List, Resource: "filter", Parent: "DetectorId", ListValue: "Name"},
		{Name: "UpdateFilter", Kind: Update, Resource: "filter", Parent: "DetectorId", Lookup: "FilterName", Check: guardDutyFilterCriteria, Fields: []string{"Description", "Action", "Rank", "FindingCriteria"}},
		{Name: "DeleteFilter", Kind: Delete, Resource: "filter", Parent: "DetectorId", Lookup: "FilterName"},
		{Name: "CreateSampleFindings", Kind: Native, Handle: guardDutyFindingSample},
		{Name: "ListFindings", Kind: Native, Handle: guardDutyListFindings},
		{Name: "GetFindings", Kind: Native, Handle: guardDutyGetFindings},
		{Name: "ArchiveFindings", Kind: Native, Handle: guardDutyUpdateFindings},
		{Name: "UnarchiveFindings", Kind: Native, Handle: guardDutyUpdateFindings},
		{Name: "UpdateFindingsFeedback", Kind: Native, Handle: guardDutyUpdateFindings},
		{Name: "CreateMembers", Kind: Native, Handle: guardDutyCreateMembers},
		{Name: "GetMembers", Kind: Native, Handle: guardDutyGetMembers},
		{Name: "ListMembers", Kind: Native, Handle: guardDutyListMembers},
		{Name: "DeleteMembers", Kind: Native, Handle: guardDutyDeleteMembers},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Findings come from CreateSampleFindings, marked by Service.AdditionalInfo.Value {\"sample\":true}, and from four rules of the simulator over the CloudTrail management events that it records in the detector's Region: a successful StopLogging or DeleteTrail gives Stealth:IAMUser/CloudTrailLoggingDisabled; a successful DeletePublicAccessBlock on a bucket, or a PutPublicAccessBlock that sets all four settings to false, gives Policy:S3/BucketBlockPublicAccessDisabled. These are not the detection methods of GuardDuty, which AWS does not publish: Service.AdditionalInfo.Value names the rule (simulatorRule) and holds the source event (cloudTrailEvent). VPC Flow Logs, DNS, runtime and other data sources are not read, no other type is detected, and nothing is published to EventBridge, Security Hub or S3. No service-linked role is created.",
		"Every GuardDuty request that reads findings or changes something first evaluates the recorded events that have no finding yet; there is no background job. The creation time of the finding is the time of the event, and filters that were stored when it happened decide whether it is archived. One event gives one finding: repeated activity is not aggregated into Count as AWS does. Events before the detector was created, refused calls and UpdateTrail, whose record does not say what was changed, give no finding. An event that the event history drops before the next GuardDuty request (it keeps about 10,000 events per Region) is not evaluated, and events wait while the detector holds its maximum of 1000 findings.",
		"CreateSampleFindings needs FindingTypes and serves only Policy:IAMUser/RootCredentialUsage, Stealth:IAMUser/CloudTrailLoggingDisabled, UnauthorizedAccess:IAMUser/ConsoleLoginSuccess.B, Policy:S3/BucketBlockPublicAccessDisabled, Policy:S3/BucketAnonymousAccessGranted, Policy:S3/BucketPublicAccessGranted and Stealth:S3/ServerAccessLoggingDisabled, one finding per listed type, with resource type AccessKey and the documented default severity level as the simulator value 2 (Low), 5 (Medium) or 8 (High); other or omitted types are refused with BadRequestException. A detector keeps at most 1000 findings (a simulator budget).",
		"Filters with Action ARCHIVE archive matching new findings when they are created; existing findings are not changed. FindingCriteria of filters and ListFindings accept only accountId, region, id, type, resource.resourceType, service.archived (Eq/Neq true or false), severity (Eq/Neq whole numbers 1 to 10 compared with the integer part, or the greater-than and less-than operators) and updatedAt (epoch milliseconds, the greater-than and less-than operators); Gt, Gte, Lt and Lte take 32-bit integers as the model types them, GreaterThan, GreaterThanOrEqual, LessThan and LessThanOrEqual 64-bit ones; SortCriteria accepts the same attributes. A stored ARCHIVE filter that the simulator cannot evaluate makes CreateSampleFindings, and with a waiting event also ListFindings and GetFindings, fail with BadRequestException until it is updated.",
		"Findings are retained for the documented 90 days from creation, evaluated against the engine clock on every read; expired rows are deleted when the next finding of the detector is stored or with the detector. ArchiveFindings, UnarchiveFindings and UpdateFindingsFeedback change every listed finding or, when one ID is not a retained finding of the detector, none, with BadRequestException; feedback Comments are stored and returned by no operation.",
		"CreateMembers stores accounts with RelationshipStatus Created and sends no invitation; the administrator's own account and existing members are returned in UnprocessedAccounts, invalid account IDs or emails refuse the request, and the documented quota of 5000 members is applied to every stored member, although AWS counts associated members and no simulator member is ever associated. GetMembers and DeleteMembers refuse IDs that are not 12 digits, and OnlyAssociated accepts only the lowercase text true or false. ListMembers treats an omitted OnlyAssociated as true (a simulator choice), so it returns Created members only with OnlyAssociated false. Deleting a detector deletes its filters, findings and members.",
		"Each Region holds one enabled detector: a second CreateDetector is refused with BadRequestException, and disabling (Enable false), DataSources and Features are refused. Missing detectors and filters are reported as BadRequestException, the only client error the official model defines. Filter Rank is stored only when supplied and never renumbered, and Action defaults to NOOP. CreateDetector and CreateFilter check only their own action, not the guardduty:TagResource that the service authorization reference also lists for them; CreateDetector, ListDetectors and ListFilters, for which the reference lists no resource type, are checked against the detector ARN, detector/* and detector/<id>/filter/* respectively.",
		"GetFindingsStatistics, IP sets, threat intel, threat entity and trusted entity sets, malware protection plans and scans, publishing destinations, InviteMembers, DisassociateMembers, member detectors and monitoring, invitations, coverage, usage statistics and organization APIs return UnknownOperationException with HTTP 501.",
	},
}

// enabledDetector keeps every stored detector enabled: disabling it, or
// configuring data sources and features, would change monitoring that the
// simulator never performs.
func enabledDetector(input map[string]any) error {
	if enabled, ok := input["Enable"].(bool); ok && !enabled {
		return Failure("BadRequestException", "The simulator keeps detectors enabled; disabling a detector is not supported.")
	}
	for _, member := range []string{"DataSources", "Features"} {
		if _, ok := input[member]; ok {
			return Failure("BadRequestException", member+" are not supported by the simulator because no data source is monitored.")
		}
	}
	return nil
}

var auditManager = &Service{
	Model: "auditmanager", Title: "AWS Audit Manager", IAMPrefix: "auditmanager", Issues: []int{256},
	Resources: []*Resource{
		{Kind: "control", Shape: "Control", Summary: "ControlMetadata", ID: "uuid",
			ARN:       "arn:{partition}:auditmanager:{region}:{account}:control/{id}",
			ARNMember: "arn", IDMember: "id", NameMember: "name", Limit: 500, TagOnCreate: "TagResource",
			Generate: map[string]any{"type": "Custom", "state": "ACTIVE", "createdAt": "$now", "lastUpdatedAt": "$now"}},
		{Kind: "settings", Shape: "Settings", Singleton: true, ID: "name", NameMember: "kmsKey",
			ARN: "arn:{partition}:auditmanager:{region}:{account}:settings",
			Generate: map[string]any{"isAwsOrgEnabled": false, "evidenceFinderEnablement": map[string]any{"enablementStatus": "DISABLED"},
				"deregistrationPolicy": map[string]any{"deleteResources": "DEFAULT"}}},
	},
	Ops: []Op{
		{Name: "CreateControl", Kind: Create, Resource: "control", Check: amCheckTags, AuthorizeResource: amAnyResource},
		{Name: "GetControl", Kind: Read, Resource: "control", Lookup: "controlId"},
		{Name: "ListControls", Kind: List, Resource: "control", Filters: map[string]string{"controlType": "type"}, ListRequiresWildcard: true},
		{Name: "UpdateControl", Kind: Update, Resource: "control", Lookup: "controlId", Touch: []string{"lastUpdatedAt"},
			Fields: []string{"name", "description", "testingInformation", "actionPlanTitle", "actionPlanInstructions", "controlMappingSources"}},
		{Name: "DeleteControl", Kind: Native, Handle: amDeleteControl},
		{Name: "GetSettings", Kind: Read, Resource: "settings", Accept: []string{"attribute"}, Check: allSettings, AuthorizeResource: amAnyResource},
		{Name: "UpdateSettings", Kind: Update, Resource: "settings", AuthorizeResource: amAnyResource,
			Fields: []string{"snsTopic", "defaultAssessmentReportsDestination", "defaultProcessOwners", "kmsKey", "deregistrationPolicy", "defaultExportDestination"}},
		{Name: "CreateAssessmentFramework", Kind: Native, Handle: amCreateFramework, Check: amCheckTags},
		{Name: "GetAssessmentFramework", Kind: Native, Handle: amGetFramework},
		{Name: "ListAssessmentFrameworks", Kind: Native, Handle: amListFrameworks},
		{Name: "UpdateAssessmentFramework", Kind: Native, Handle: amUpdateFramework},
		{Name: "DeleteAssessmentFramework", Kind: Native, Handle: amDeleteFramework},
		{Name: "CreateAssessment", Kind: Native, Handle: amCreateAssessment, Check: amCheckCreateAssessment},
		{Name: "GetAssessment", Kind: Native, Handle: amGetAssessment},
		{Name: "ListAssessments", Kind: Native, Handle: amListAssessments},
		{Name: "UpdateAssessment", Kind: Native, Handle: amUpdateAssessment},
		{Name: "UpdateAssessmentStatus", Kind: Native, Handle: amUpdateAssessmentStatus},
		{Name: "DeleteAssessment", Kind: Native, Handle: amDeleteAssessment},
		{Name: "BatchImportEvidenceToAssessmentControl", Kind: Native, Handle: amImportEvidence},
		{Name: "GetEvidenceFoldersByAssessment", Kind: Native, Handle: amFoldersByAssessment},
		{Name: "GetEvidenceFoldersByAssessmentControl", Kind: Native, Handle: amFoldersByControl},
		{Name: "GetEvidenceFolder", Kind: Native, Handle: amGetFolder},
		{Name: "GetEvidenceByEvidenceFolder", Kind: Native, Handle: amEvidenceByFolder},
		{Name: "GetEvidence", Kind: Native, Handle: amGetEvidence},
		{Name: "AssociateAssessmentReportEvidenceFolder", Kind: Native, Handle: amSelect(1, false)},
		{Name: "DisassociateAssessmentReportEvidenceFolder", Kind: Native, Handle: amSelect(0, false)},
		{Name: "BatchAssociateAssessmentReportEvidence", Kind: Native, Handle: amSelect(1, true)},
		{Name: "BatchDisassociateAssessmentReportEvidence", Kind: Native, Handle: amSelect(0, true)},
		{Name: "CreateAssessmentReport", Kind: Native, Handle: amCreateReport},
		{Name: "ListAssessmentReports", Kind: Native, Handle: amListReports},
		{Name: "DeleteAssessmentReport", Kind: Native, Handle: amDeleteReport},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: amCheckTags},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"The simulated account behaves as an account that already uses Audit Manager: no operation needs RegisterAccount, and RegisterAccount, DeregisterAccount, GetAccountStatus and the organization administrator operations return UnknownOperationException with HTTP 501. AWS stopped letting customers set the service up in new accounts on 30 April 2026 (\"AWS Audit Manager availability change\" in the user guide); existing customers keep the workflow that is served here.",
		"Native workflow: custom controls, custom frameworks, assessments, manual evidence, user activity evidence from the simulator's own CloudTrail event history, the assessment report selection and assessment reports, stored in SQLite per Region. AWS Config, AWS Security Hub, AWS API call, common control and core control sources are stored and collect nothing.",
		"Quotas are the documented defaults per account and Region (\"Quotas\" page of the user guide): 500 custom controls, 100 custom frameworks and 100 active assessments answer ServiceQuotaExceededException (HTTP 402) when exceeded; 100 manual evidence uploads per control and UTC day of the engine clock answer ValidationException, because BatchImportEvidenceToAssessmentControl models no quota error (the error AWS returns is not documented). Simulator limits: an assessment or framework document of at most 64 KiB, 16 MiB of manual evidence text and S3 URIs per team, 16 MiB of collected events per team (further events are not collected until an assessment is deleted), 1,000 assessment report records per Region (ValidationException), and a default page of 100 for every list (the model gives none; maxResults is 1 to 1,000).",
		"ListControls lists only stored Custom controls (no Standard or Core control is served) and refuses controlCatalogId; control mapping sources get no sourceId, and controlSources, createdBy and lastUpdatedBy are not reported. DeleteControl removes the control from every custom framework and assessment of the Region, as documented; evidence already uploaded or collected for it stays in its folders, and a control set may be left without controls. CreateControl, ListControls, GetSettings and UpdateSettings are authorized on \"*\", the resource the service authorization reference gives them; CreateControl with tags also needs auditmanager:TagResource on the new control, an authorized action the service authorization reference lists for CreateControl, CreateAssessmentFramework and CreateAssessment; the simulator checks it only when the request carries tags. Tag keys follow the official pattern ^(?!aws:)[a-zA-Z+-=._:/]+$ on every create and on TagResource.",
		"Frameworks: only Custom frameworks exist, and ListAssessmentFrameworks with frameworkType Standard is always empty. Every control of a control set must be a custom control of the Region (ResourceNotFoundException). Control set names must be distinct within a framework and a control may appear once per control set (ValidationException; simulator rules, needed because an assessment identifies a control set by its name). UpdateAssessmentFramework keeps the control sets that name their id, creates the ones without an id, removes the others, and keeps description and complianceType when they are left out; an id that is not a control set of the framework is refused with ValidationException (the AWS behavior is not documented). A control inside a framework is returned with the members of GetControl except tags (AWS documents a partial response without listing its members). controlsCount counts the controls of all control sets. logo, controlSources, createdBy and lastUpdatedBy are not reported. Authorization follows the service authorization reference: create and update on the framework and on every control named. auditmanager:TagResource on the new framework when tags are given is a simulator choice, as for controls and assessments.",
		"Assessments are created from a custom framework, whose control sets and control names are copied at that moment; deleting the framework later does not change the assessment. CreateAssessment accepts only PROCESS_OWNER roles, as documented, is authorized on \"*\" and with tags also needs auditmanager:TagResource, as the service authorization reference lists. Role ARNs, the accounts in scope and the report destination are stored without being checked; awsServices is ignored and reported empty, as documented. A new control set is ACTIVE and a new control UNDER_REVIEW (the documentation does not state the initial values). UpdateAssessment keeps every member that is left out. UpdateAssessmentStatus to INACTIVE is irreversible and takes effect at once (AWS says after about one minute): every control set becomes REVIEWED, every UNDER_REVIEW control becomes REVIEWED, and the assessment collects no further evidence and no longer accepts UpdateAssessment or manual evidence (ValidationException; the error code is not documented) while its evidence stays readable, its report selection can still be changed and reports can still be generated. DeleteAssessment removes the assessment, its evidence folders, its evidence and its report records; published report objects stay in the bucket. userRole, delegations (always empty), comments (always empty), response, evidenceSources and the control set description and roles are not reported or always empty. UpdateAssessmentControl, UpdateAssessmentControlSetStatus, delegations and GetChangeLogs return UnknownOperationException with HTTP 501, so a control never becomes INACTIVE.",
		"User activity evidence: an active assessment with account 000000000000 in its scope collects the management events that LookupEvents of the same Region lists and that an AWS_Cloudtrail source of one of its controls names in sourceKeyword.keywordValue, in the documented case-sensitive form serviceprefix_ActionName (for example cloudtrail_StartLogging), where the action is the event's eventName. Without such an event there is no evidence. Read-only events are never evidence, as documented; refused calls are, with their errorCode. Collection starts when the assessment is created. The simulator collects before it serves each Audit Manager operation of the Region instead of in the background, under the controls, scopes and statuses that were stored when the events were recorded, so the result is that of a continual collection; events that the history dropped before the next Audit Manager request (90 days, or 10,000 newer events) are lost. Each event is one evidence item per control and control set, filed under the UTC day of the event with the time of the event, dataSource \"AWS CloudTrail\", evidenceByType \"User activity\", eventSource, eventName and the event's eventID, eventTime, awsRegion, sourceIPAddress, requestID, userName and errorCode as attributes. The whole event record is the value of the single resourcesIncluded entry, or is left out there when it is longer than the 2,048 characters the model allows; the assessment report always holds it. Where AWS returns these values is not documented. complianceCheck and iamId are not reported: CloudTrail evidence has no compliance check, and the event history knows no IAM ARN. A folder that collection created has no author. Assessments of an earlier version collect from the first start of this one.",
		"Manual evidence: BatchImportEvidenceToAssessmentControl stores each textResponse, or the URI of each s3ResourcePath after checking that the object exists in a bucket of the same Region of the simulator's Amazon S3 and that the caller is allowed s3:GetObject on it (AccessDeniedException otherwise); the object's content is not copied. evidenceFileName is refused with ValidationException because GetEvidenceFileUploadUrl needs a presigned URL and returns HTTP 501. A batch is all or nothing: an invalid item, an unknown control set or control (ResourceNotFoundException), a missing object (ValidationException) or the daily quota refuses the whole request, and errors is always an empty list (AWS does not document its per-item error codes). Evidence is filed in one folder per assessment, control set, control and UTC day, named with that date as in the AWS SDK code example \"Create an assessment report\". GetEvidence and GetEvidenceByEvidenceFolder return the text or the S3 URI as the value of the single resourcesIncluded entry (the ARN of the object for S3 evidence); where AWS returns it is not documented. Folders report totalEvidence, assessmentReportSelectionCount, evidenceByTypeManualCount, evidenceByTypeUserActivityCount and zero for the other automated evidence types, and omit dataSource, evidenceResourcesIncludedCount and evidenceAwsServiceSourceCount. A folder is found by its own ID within the assessment: controlSetId is authorized but need not be the folder's control set, which is then authorized as well (the same AWS code example passes a folder ID there). Evidence cannot be deleted except with its assessment.",
		"Report selection: AssociateAssessmentReportEvidenceFolder and DisassociateAssessmentReportEvidenceFolder select or deselect every evidence item of a folder of the assessment; the batch operations do so for the listed IDs, refuse the whole request with ResourceNotFoundException when an ID is not in the folder, and always return an empty errors list. assessmentReportSelection is \"Yes\" or \"No\".",
		"CreateAssessmentReport requires at least one selected evidence item (ValidationException; the documentation states the requirement, not the error), refuses queryStatement because there is no evidence finder, and writes one JSON document synchronously to the assessment's report destination in the simulator's Amazon S3, at <destination prefix>/auditmanager/<assessmentId>/<report name>-<report id>.json, with the caller's s3:PutObject permission on that object (AccessDeniedException without it). The document names its format and holds the report summary, the assessment summary and, per control set and control, the selected evidence by folder with its text, S3 URI or CloudTrail event; the control summary comes from the custom control as it is at that moment. It is not the ZIP archive with PDF files and a signed digest.txt that AWS produces, so GetAssessmentReportUrl (presigned URLs are not served) and ValidateAssessmentReportIntegrity return UnknownOperationException with HTTP 501; read the report with Amazon S3 GetObject. The report is COMPLETE in the response (AWS generates it asynchronously; the user guide says to wait a few minutes). When the destination has no bucket, the bucket does not exist in the same Region or the store refuses the object, the bucket is left unchanged and a FAILED report record is stored; cross-Region destinations are not written. ListAssessmentReports lists the Region's records newest first, as the AWS SDK code example reads them. DeleteAssessmentReport deletes the record only and leaves the object in the bucket, the path AWS documents for a report it cannot delete from Amazon S3.",
		"GetSettings accepts attribute ALL only. UpdateSettings refuses evidenceFinderEnabled, and the SNS topic, report and export destinations, process owners and KMS key are stored without being checked or used: an assessment does not inherit the default destination or owners.",
		"Framework sharing, insights, notifications, GetServicesInScope, ListKeywordsForDataSource and every other operation of the pinned model that is not named above return UnknownOperationException with HTTP 501.",
	},
}

// allSettings serves the complete settings document only; selecting a
// single attribute would need a projection the bounded read does not make.
func allSettings(input map[string]any) error {
	if input["attribute"] != "ALL" {
		return Failure("ValidationException", "The simulator returns Audit Manager settings for attribute ALL only.")
	}
	return nil
}

var cloudDirectory = &Service{
	Model: "clouddirectory", Title: "Amazon Cloud Directory", IAMPrefix: "clouddirectory", Issues: []int{257},
	Resources: []*Resource{
		// Development schemas and their facets stay catalog rows, as the
		// earlier generic workflow stored them; published and applied
		// schemas, directories and objects live in clouddirectory.go tables.
		{Kind: "schema", Shape: "CreateSchemaRequest", ID: "name", ARN: "arn:{partition}:clouddirectory:{region}:{account}:schema/development/{name}",
			ARNMember: "SchemaArn", NameMember: "Name", Unique: true, Limit: 20, Cascade: true},
		{Kind: "facet", Shape: "Facet", Parent: "schema", ID: "name", ARN: "arn:{partition}:clouddirectory:{region}:{account}:schema/development/{parent}/facet/{name}",
			NameMember: "Name", Unique: true, Limit: cdFacetsPerSchema},
	},
	Ops: []Op{
		{Name: "CreateSchema", Kind: Create, Resource: "schema"},
		{Name: "ListDevelopmentSchemaArns", Kind: List, Resource: "schema", ListValue: "SchemaArn"},
		{Name: "DeleteSchema", Kind: Native, Handle: (*request).cdDeleteSchema},
		{Name: "PublishSchema", Kind: Native, Handle: (*request).cdPublishSchema},
		{Name: "ListPublishedSchemaArns", Kind: Native, Handle: (*request).cdListPublishedSchemaArns},
		// The facet handlers serve the official shapes, so the generic
		// console Facets tab keeps using them through the descriptors.
		{Name: "CreateFacet", Kind: Create, Resource: "facet", Parent: "SchemaArn", Handle: (*request).cdCreateFacet, Described: true},
		{Name: "GetFacet", Kind: Read, Resource: "facet", Parent: "SchemaArn", Lookup: "Name", Handle: (*request).cdGetFacet, Described: true},
		{Name: "ListFacetNames", Kind: List, Resource: "facet", Parent: "SchemaArn", ListValue: "Name", Handle: (*request).cdListFacetNames, Described: true},
		{Name: "ListFacetAttributes", Kind: Native, Handle: (*request).cdListFacetAttributes},
		{Name: "UpdateFacet", Kind: Update, Resource: "facet", Parent: "SchemaArn", Lookup: "Name", Fields: []string{"ObjectType", "AttributeUpdates"}, Handle: (*request).cdUpdateFacet, Described: true},
		{Name: "DeleteFacet", Kind: Delete, Resource: "facet", Parent: "SchemaArn", Lookup: "Name", Handle: (*request).cdDeleteFacet, Described: true},
		{Name: "CreateDirectory", Kind: Native, Handle: (*request).cdCreateDirectory},
		{Name: "GetDirectory", Kind: Native, Handle: (*request).cdGetDirectory},
		{Name: "ListDirectories", Kind: Native, Handle: (*request).cdListDirectories},
		{Name: "EnableDirectory", Kind: Native, Handle: (*request).cdEnableDirectory},
		{Name: "DisableDirectory", Kind: Native, Handle: (*request).cdDisableDirectory},
		{Name: "DeleteDirectory", Kind: Native, Handle: (*request).cdDeleteDirectory},
		{Name: "ListAppliedSchemaArns", Kind: Native, Handle: (*request).cdListAppliedSchemaArns},
		{Name: "CreateObject", Kind: Native, Handle: (*request).cdCreateObject},
		{Name: "AttachObject", Kind: Native, Handle: (*request).cdAttachObject},
		{Name: "DetachObject", Kind: Native, Handle: (*request).cdDetachObject},
		{Name: "DeleteObject", Kind: Native, Handle: (*request).cdDeleteObject},
		{Name: "GetObjectInformation", Kind: Native, Handle: (*request).cdGetObjectInformation},
		{Name: "GetObjectAttributes", Kind: Native, Handle: (*request).cdGetObjectAttributes},
		{Name: "ListObjectAttributes", Kind: Native, Handle: (*request).cdListObjectAttributes},
		{Name: "UpdateObjectAttributes", Kind: Native, Handle: (*request).cdUpdateObjectAttributes},
		{Name: "ListObjectChildren", Kind: Native, Handle: (*request).cdListObjectChildren},
		{Name: "ListObjectParents", Kind: Native, Handle: (*request).cdListObjectParents},
		{Name: "ListObjectParentPaths", Kind: Native, Handle: (*request).cdListObjectParentPaths},
		{Name: "TagResource", Kind: Native, Handle: (*request).cdTagResource},
		{Name: "UntagResource", Kind: Native, Handle: (*request).cdTagResource},
		{Name: "ListTagsForResource", Kind: Native, Handle: (*request).cdListTags},
	},
	Bounds: []string{
		"AWS closed Amazon Cloud Directory to new customers and ends support on July 24, 2027 (the notice on every page of the developer guide); the simulated account behaves as an existing customer's account. Schemas, directories, objects and links are stored per Region in the team's SQLite database and survive a restart; nothing runs in the background.",
		"Schemas: a development schema holds up to 30 facets (\"Amazon Cloud Directory Limits\"); CreateFacet, UpdateFacet and DeleteFacet change development schemas only and refuse published and applied schemas with ValidationException (AWS also lets CreateFacet and UpdateFacet add to applied schemas). Facet attributes are typed definitions of STRING, BINARY, BOOLEAN, NUMBER or DATETIME with an optional default value, IsImmutable and RequiredBehavior; VARIANT, attribute references and attribute rules are refused with ValidationException. Per facet at most 1,000 attributes, 30 required and 10 with default values (LimitExceededException, documented limits); a development facet is also one catalog row of at most 64 KiB (the simulator's metadata limit, LimitExceededException), which long attribute names or default values reach before 1,000 attributes. GetFacet, ListFacetNames and ListFacetAttributes read development, published and applied schemas; ListFacetAttributes pages by position and refuses a token issued before the facet changed (InvalidNextTokenException). A missing facet is FacetNotFoundException.",
		"PublishSchema copies the development schema's facets into an immutable published schema arn:aws:clouddirectory:<region>:<account>:schema/published/<name>/<version> (SchemaAlreadyPublishedException when it exists, at most 20 per Region, LimitExceededException). MinorVersion is refused with ValidationException: schemas are never upgraded in place, so UpgradePublishedSchema, UpgradeAppliedSchema, ApplySchema, GetAppliedSchemaVersion and UpdateSchema return UnknownOperationException with HTTP 501. DeleteSchema deletes a development schema with its facets or a published schema (directories keep their applied copy) and refuses an applied schema with ValidationException.",
		"Directories: CreateDirectory copies a published schema into the directory as its applied schema arn:aws:clouddirectory:<region>:<account>:directory/<id>/schema/<name>/<version> and creates the root node; directory names are unique among the Region's directories that are not deleted (DirectoryAlreadyExistsException) and at most 100 such directories exist (LimitExceededException, documented limit). The directory ID and object identifiers are the simulator's format. States follow the API reference: DisableDirectory and EnableDirectory switch between ENABLED and DISABLED (repeating the current state succeeds, a simulator choice), DeleteDirectory needs DISABLED (DirectoryNotDisabledException) and a deleted directory answers DirectoryDeletedException to those three. A deleted directory loses its objects, links, attributes, applied schema and tags at once and stays listed as DELETED; the 100 most recently deleted directories per Region are kept and older ones are removed (simulator bound). A disabled directory can be neither read nor written by object operations (DirectoryNotEnabledException). GetDirectory models no not-found error, so an unknown directory answers ValidationException (HTTP 400).",
		"Objects: CreateObject takes 1 to 5 facets (LimitExceededException beyond 5, documented) of the directory's applied schema, all STATIC and of one object type NODE or LEAF_NODE; DYNAMIC facets and POLICY and INDEX objects are refused with ValidationException. Attribute values are checked against the facet type (FacetValidationException), values of STRING and BINARY are at most 2,048 bytes (the documented non-indexed value length), NUMBER must be a decimal number, DATETIME must lie within the years 0001 to 9999, and STRING values cannot contain NUL. Default values fill omitted attributes and a required attribute without value or default is FacetValidationException. UpdateObjectAttributes refuses immutable attributes and deleting required ones (FacetValidationException). Simulator bounds: 10,000 objects per directory and 16 MiB of attribute values per Region (LimitExceededException).",
		"Links and traversal: an ObjectReference is $ followed by an object identifier (optionally in double quotes) or a path of link names from the root; # batch references are refused with ValidationException, and objects of another directory are never found. A NODE has at most one parent and a LEAF_NODE has no children but may have several parents; AttachObject refuses a second parent of a node, a leaf or the root as a parent or child where not allowed, and a link that would put a node below itself (InvalidAttachmentException; CreateObject answers ValidationException because it models no InvalidAttachmentException), a link name already used under the parent (LinkNameAlreadyInUseException) and a chain of more than 15 links (LimitExceededException, the documented path depth). Link names follow the official pattern, are at most 64 UTF-8 bytes and cannot contain control characters. DeleteObject needs an object without parents or children (ObjectNotDetachedException) and refuses the root with ValidationException. ListObjectChildren (NotNodeException for a leaf), ListObjectParents (CannotListParentOfRootException for the root; each parent once unless IncludeAllLinksToEachParent) and ListObjectParentPaths (one path per link into the object whose chain reaches the root) page by link order. ConsistencyLevel is accepted and every read is serializable.",
		"Pages hold at most 30 elements, the documented maximum page size, also when MaxResults is larger; 30 is the default. ListTagsForResource returns every tag of a directory in one page and refuses a NextToken. Tags apply to directories only (InvalidTaggingRequestException for other ARNs), at most 50 per directory (LimitExceededException, as the API reference states). Authorization follows the service authorization reference: object, directory and tag operations on the directory ARN, CreateObject also clouddirectory:AttachObject on the directory when it attaches the new object, CreateDirectory on the published schema ARN, facet and schema operations on the schema ARN given, and CreateSchema, ListDevelopmentSchemaArns, ListPublishedSchemaArns and ListDirectories on \"*\". An ARN of another Region or account is ResourceNotFoundException and a malformed one InvalidArnException.",
		"Indexes, policies, typed links and typed link facets, BatchRead, BatchWrite, AddFacetToObject, RemoveFacetFromObject, GetSchemaAsJson, PutSchemaFromJson, managed schemas (ListManagedSchemaArns), and every other operation of the pinned model that is not named above return UnknownOperationException with HTTP 501.",
	},
}

var inspector = &Service{
	Model: "inspector2", Title: "Amazon Inspector", IAMPrefix: "inspector2", Issues: []int{261},
	Resources: []*Resource{
		{Kind: "filter", Shape: "Filter", ID: "hex:16", ARN: "arn:{partition}:inspector2:{region}:{account}:owner/{account}/filter/{id}",
			ARNMember: "arn", Limit: 100, Aliases: map[string]string{"filterCriteria": "criteria"},
			Generate: map[string]any{"ownerId": "$account", "createdAt": "$now", "updatedAt": "$now"}},
		{Kind: "coverage", Shape: "CoveredResource", ID: "name", ARN: "arn:{partition}:lambda:{region}:{account}:function:{id}:$LATEST", ARNMember: "resourceId", Limit: 100},
		{Kind: "finding", Shape: "Finding", ID: "hex:32", ARN: "arn:{partition}:inspector2:{region}:{account}:finding/{id}", ARNMember: "findingArn", Limit: 1000},
	},
	Ops: []Op{
		{Name: "Enable", Kind: Native, Check: inspectorScanners, Handle: inspectorAccounts(inspectorEnable, inspectorStatus)},
		{Name: "Disable", Kind: Native, Handle: inspectorAccounts(inspectorDisable, inspectorStatus)},
		{Name: "BatchGetAccountStatus", Kind: Native, Handle: inspectorAccounts(nil, inspectorState)},
		{Name: "ListCoverage", Kind: List, Resource: "coverage", ListRequiresWildcard: true, Described: true, Handle: inspectorObserved,
			Accept: []string{"filterCriteria"}, Keep: inspectorSelected(inspectorCoveragePaths)},
		{Name: "ListFindings", Kind: List, Resource: "finding", ListRequiresWildcard: true, Described: true, Handle: inspectorObserved,
			Accept: []string{"filterCriteria"}, Keep: inspectorSelected(inspectorFindingPaths)},
		{Name: "CreateFilter", Kind: Create, Resource: "filter"},
		{Name: "ListFilters", Kind: List, Resource: "filter", Names: "arns", Filters: map[string]string{"action": "action"}},
		{Name: "UpdateFilter", Kind: Update, Resource: "filter", Lookup: "filterArn", Touch: []string{"updatedAt"},
			Fields: []string{"action", "description", "filterCriteria", "name", "reason"}},
		{Name: "DeleteFilter", Kind: Delete, Resource: "filter", Lookup: "arn"},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: inspectorTaggable},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn", Check: inspectorTaggable},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn", Check: inspectorTaggable},
	},
	Bounds: []string{
		"Lambda standard scanning (LAMBDA) is the only scan type. While it is enabled in a Region, ListCoverage and ListFindings first scan every function of the simulator's own Lambda whose code, configuration, role or tags changed, or every function when the operator's vulnerability file changed; nothing runs in the background. A scan reads the Name and Version of each *.dist-info/METADATA and the name==version lines of each requirements.txt in the function's ZIP and compares them by PEP 440 with the affected version ranges of the file the operator names with --inspector-vulnerability-file. Other requirement lines name no exact version and are not compared, and environment markers are not evaluated. No AWS vulnerability database is included or claimed: each finding names the operator's file, its version and its SHA-256.",
		"Enable refuses EC2, ECR, LAMBDA_CODE and CODE_REPOSITORY by name with ValidationException and then enables nothing. Enabling twice, with or without the same clientToken, leaves scanning enabled. Accounts other than the simulator's are returned in failedAccounts with ACCESS_DENIED. Disabling LAMBDA, the only scan type, deactivates Amazon Inspector in the Region and deletes its coverage, findings and filters at once (AWS removes findings after 24 hours). The official ErrorCode has no value for a state without an error, so BatchGetAccountStatus returns ALREADY_ENABLED or RESOURCE_NOT_FOUND and says in errorMessage what the state is.",
		"Coverage reasons: SUCCESSFUL; PENDING_INITIAL_SCAN while the operator supplied no vulnerability file, and then nothing is found; EXCLUDED_BY_TAG for the documented tag InspectorExclusion=LambdaStandardScanning; UNSUPPORTED_CODE_ARTIFACTS when package metadata is unreadable, holds a version outside PEP 440 or lists more than 1,000 packages; INTERNAL_ERROR when the simulator cannot store the result, for example beyond 1,000 findings per Region. The 90-day eligibility rule, layers, published versions and the service-linked role are not simulated. PYTHON_3_12 and UNSUPPORTED_CODE_ARTIFACTS are values of the current API reference that the pinned model does not list yet.",
		"Findings: one per function and vulnerability, without Inspector score, EPSS or exploit data. A finding closes when a later scan does not find it, or its function is deleted, excluded or unsupported; it is deleted 30 days later, or 3 days later in the second case, and one found again within 7 days is reopened (documented periods). A SUPPRESS filter makes the findings it matches SUPPRESSED, and changing or deleting it makes them ACTIVE again.",
		"Criteria: a resource matches when every attribute matches, an attribute matches when one of its EQUALS, PREFIX, range or tag conditions holds and none of its NOT_EQUALS values is present (the simulator's rule; AWS does not document it). Attributes that a function or its findings do not have, such as ec2InstanceVpcId or inspectorScore, match nothing. sortCriteria is refused with ValidationException; lists are in creation order.",
		"Filters need no prior Enable call. ListFilters returns them in creation order; a filter ARN named in arns that does not exist fails the request with ValidationException. Only filters can be tagged.",
		"Amazon EC2, Amazon ECR, Lambda code and code repository scanning, GetConfiguration and UpdateConfiguration (they hold only Amazon EC2 and Amazon ECR settings), coverage statistics, finding aggregations and details, CIS scan configurations and sessions, code security integrations and scans, SBOM exports, findings reports, encryption keys, members, delegated administrators and organization configuration return UnknownOperationException with HTTP 501.",
	},
}

var macie = &Service{
	Model: "macie2", Title: "Amazon Macie", IAMPrefix: "macie2", Issues: []int{262},
	Resources: []*Resource{
		{Kind: "allowList", Shape: "GetAllowListResponse", Summary: "AllowListSummary", ID: "alnum:22",
			ARN:       "arn:{partition}:macie2:{region}:{account}:allow-list/{id}",
			ARNMember: "arn", IDMember: "id", NameMember: "name", Limit: 10,
			Generate: map[string]any{"createdAt": "$now", "updatedAt": "$now", "status": map[string]any{"code": "OK"}}},
		{Kind: "customDataIdentifier", Shape: "GetCustomDataIdentifierResponse", Summary: "CustomDataIdentifierSummary", ID: "uuid",
			ARN:       "arn:{partition}:macie2:{region}:{account}:custom-data-identifier/{id}",
			ARNMember: "arn", IDMember: "id", NameMember: "name", Limit: 100,
			Generate: map[string]any{"customDataIdentifierId": "$id", "createdAt": "$now", "deleted": false, "maximumMatchDistance": 50,
				"severityLevels": []any{map[string]any{"occurrencesThreshold": 1, "severity": "MEDIUM"}}}},
		{Kind: "findingsFilter", Shape: "GetFindingsFilterResponse", Summary: "FindingsFilterListItem", ID: "uuid",
			ARN:       "arn:{partition}:macie2:{region}:{account}:findings-filter/{id}",
			ARNMember: "arn", IDMember: "id", NameMember: "name", Limit: 100},
		{Kind: "classificationJob", Shape: "DescribeClassificationJobResponse", Summary: "JobSummary", ID: "hex:32",
			ARN:       "arn:{partition}:macie2:{region}:{account}:classification-job/{id}",
			ARNMember: "jobArn", IDMember: "jobId", NameMember: "name", Limit: macieJobLimit, TagOnCreate: "TagResource"},
	},
	Ops: []Op{
		{Name: "CreateClassificationJob", Kind: Create, Resource: "classificationJob", Check: macieJob},
		{Name: "DescribeClassificationJob", Kind: Read, Resource: "classificationJob", Lookup: "jobId", By: "id"},
		{Name: "ListClassificationJobs", Kind: List, Resource: "classificationJob", Handle: macieListJobs, Described: true},
		{Name: "DescribeBuckets", Kind: Native, Handle: macieDescribeBuckets},
		{Name: "ListFindings", Kind: Native, Handle: macieListFindings},
		{Name: "GetFindings", Kind: Native, Handle: macieGetFindings},
		{Name: "TestCustomDataIdentifier", Kind: Native, Handle: macieTest, Check: macieSample},
		{Name: "CreateAllowList", Kind: Create, Resource: "allowList", Check: regexAllowList},
		{Name: "GetAllowList", Kind: Read, Resource: "allowList", Lookup: "id"},
		{Name: "ListAllowLists", Kind: List, Resource: "allowList"},
		{Name: "UpdateAllowList", Kind: Update, Resource: "allowList", Lookup: "id", Check: regexAllowList,
			Fields: []string{"criteria", "description", "name"}, Touch: []string{"updatedAt"}},
		{Name: "DeleteAllowList", Kind: Delete, Resource: "allowList", Lookup: "id", Accept: []string{"ignoreJobChecks"}},
		{Name: "CreateCustomDataIdentifier", Kind: Create, Resource: "customDataIdentifier", Check: customDataIdentifier},
		{Name: "GetCustomDataIdentifier", Kind: Read, Resource: "customDataIdentifier", Lookup: "id"},
		{Name: "ListCustomDataIdentifiers", Kind: List, Resource: "customDataIdentifier"},
		{Name: "DeleteCustomDataIdentifier", Kind: Delete, Resource: "customDataIdentifier", Lookup: "id"},
		{Name: "CreateFindingsFilter", Kind: Create, Resource: "findingsFilter", Check: macieFindingsFilter},
		{Name: "GetFindingsFilter", Kind: Read, Resource: "findingsFilter", Lookup: "id"},
		{Name: "ListFindingsFilters", Kind: List, Resource: "findingsFilter"},
		{Name: "UpdateFindingsFilter", Kind: Update, Resource: "findingsFilter", Lookup: "id", Check: macieFindingsFilter, Accept: []string{"clientToken"},
			Fields: []string{"action", "description", "findingCriteria", "name", "position"}},
		{Name: "DeleteFindingsFilter", Kind: Delete, Resource: "findingsFilter", Lookup: "id"},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Nothing needs a prior EnableMacie call: the Macie session operations are unbound, and allow lists, custom data identifiers, findings filters and classification jobs work without one.",
		"Allow lists use regex criteria only and report status OK; s3WordsList is refused because it reads an Amazon S3 object. No job uses an allow list: CreateClassificationJob refuses allowListIds, and DeleteAllowList accepts ignoreJobChecks for that reason. Findings filters are stored and never applied: every finding has archived false, whatever an ARCHIVE filter says. UpdateFindingsFilter accepts clientToken without replaying an earlier result.",
		"A custom data identifier's regex is compiled with Go's RE2 engine when the identifier is created or tested. ValidationException refuses an expression RE2 cannot compile (backreferences and look-around among them), one with a capturing group, which the Macie user guide page Configuration options for custom data identifiers lists as unsupported, and one whose compiled RE2 program has more than 1,000 instructions (a simulator limit: [a-z]{0,500} is refused, a{997} and \\d{100,} are accepted). That page says Macie limits bounded repeats and repeated wildcards and tests a new regex against sample text; those exact limits are not published and are not reproduced. An identifier an earlier release stored without compiling it is checked when a job names it. DeleteCustomDataIdentifier removes the identifier immediately instead of soft-deleting it; findings keep the name and ARN it had.",
		"Detection follows that page's rules for unstructured data only: the regex's successive non-overlapping matches (an empty match is none), minus matches that contain an ignore word (case sensitive), and, when keywords are set, only matches that start at or after the end of a keyword whose end is at most maximumMatchDistance characters (default 50) before the end of the match. Keywords are compared after Unicode lower-casing of each character. TestCustomDataIdentifier applies the same matcher to sampleText of at most 1,000 characters.",
		"CreateClassificationJob runs only a ONE_TIME job with managedDataIdentifierSelector NONE, 1 to 30 customDataIdentifierIds (the documented quota) and s3JobDefinition.bucketDefinitions naming at most 1,000 buckets (the documented quota) of the simulator account that exist in the request's Region. The name and description cannot contain control characters; tag keys and values follow the AWS tagging rules (letters, numbers, spaces and _ . : / = + - @, no aws: prefix in any letter case, keys of 1 to 128 and values of at most 256 characters). ValidationException refuses SCHEDULED, scheduleFrequency, initialRun true, allowListIds, managedDataIdentifierIds, any other selector (an omitted one selects the recommended managed data identifiers, which the simulator does not have), bucketCriteria, scoping, a samplingPercentage other than 100, another account and a missing bucket; ResourceNotFoundException refuses a missing custom data identifier. Which error AWS returns for a missing bucket or identifier was not verified.",
		"A job runs inside the CreateClassificationJob request and is COMPLETE when the call returns: the objects and identifiers are read and matched before, and outside, the write transaction, and one transaction then stores the job with its findings after checking that every listed object (key, ETag, size, modification time) and every identifier is still what was analyzed; if not, ConflictException asks for a retry and nothing is stored. The job is COMPLETE, with lastRunErrorStatus NONE, numberOfRuns 1 and initialRun false. The statuses RUNNING, PAUSED, USER_PAUSED, IDLE and CANCELLED never occur and UpdateClassificationJob is unbound. A refused, failed or cancelled request stores no job and no finding. Macie has no operation that deletes a job; the simulator keeps at most 1,000 jobs per Region (a simulator limit) and then answers ServiceQuotaExceededException. Job IDs are 32 hexadecimal characters; the AWS format was not verified.",
		"The simulator reads the objects itself, in place of the Macie service-linked role. Following the service authorization reference, only macie2:CreateClassificationJob on the new job's ARN, and macie2:TagResource on it when tags are sent, is evaluated; the caller's Amazon S3 permissions are not. Bucket policies, S3 Block Public Access and AWS KMS key policies that would deny the service-linked role in AWS are not modelled: a job reads every object of its buckets, and lastRunErrorStatus is always NONE.",
		"A job analyzes the current version of each object in the native S3 store whose key ends in .htm, .html, .txt, .xml, .yaml or .yml (lower case), whose size is at most 1 MiB and whose content is valid UTF-8. Every other object, including .csv, .json, .jsonl and .tsv files, compressed files and documents that Macie itself can analyze, is skipped without a finding, and no operation reports the skipped objects one by one. A leading UTF-8 byte order mark is not counted as a character. A key that ends in a slash, and a name that is only an extension such as .txt, have no extension. Simulator limits, answered with ValidationException: the buckets of one job hold at most 1,000 objects; the objects a job analyzes hold at most 4 MiB together; and the bytes to analyze multiplied by the regex weight of the job (for each identifier, its compiled instructions plus 50) are at most 536,870,912, which keeps the matching of a job to a few seconds. For example, three identifiers of three instructions each may analyze 3,376,546 bytes, and thirty of them 337,654 bytes.",
		"A job stores one SensitiveData:S3Object/CustomIdentifier finding per object in which at least one identifier reaches its lowest occurrencesThreshold. The severity is the highest one any of the object's identifiers reaches (Low 1, Medium 2, High 3; Medium from one occurrence without severityLevels). The finding lists only the identifiers that reached a threshold, with their counts and, as lineRanges, at most 15 locations in the whole finding (the documented quota), taken in the order the job lists its identifiers; additionalOccurrences is true when occurrences have no location. Whether AWS spreads the 15 locations this way was not verified.",
		"A finding carries accountId, archived, category, classificationDetails (jobArn, jobId, originType, result with status COMPLETE and sizeClassified), count 1, createdAt, updatedAt, id, partition, region, sample false, severity, type and resourcesAffected (bucket arn, name and createdAt; object bucketArn, key, path, eTag, extension, lastModified and size). It omits title, description, schemaVersion, mimeType, detailedResultsLocation, sensitiveData and the bucket and object members for owner, encryption, public access, tags, storage class and version.",
		"Findings are kept for 90 days, as the user guide states, measured against the engine clock on every read; the next job of the Region deletes expired ones. A Region holds at most 10,000 retained findings (a simulator limit): a job that would exceed it is refused with ServiceQuotaExceededException and stores nothing. GetFindings takes 1 to 50 findingIds and leaves out an identifier that names no retained finding of the Region; the AWS answer for an unknown identifier was not verified.",
		"ListFindings filters only classificationDetails.jobId, resourcesAffected.s3Bucket.name, resourcesAffected.s3Object.key, severity.description, type and category with eq and neq, and sorts (as GetFindings does) only by createdAt, updatedAt, severity.score and type. ListClassificationJobs filters only jobType, jobStatus and name with EQ and NE and sorts by createdAt, jobStatus, jobType and name. DescribeBuckets filters only bucketName with eq, neq and prefix and sorts by accountId, bucketName, objectCount, sizeInBytes, classifiableObjectCount and classifiableSizeInBytes. Every other property, operator and sort attribute is refused with ValidationException.",
		"Without sortCriteria, findings and jobs are listed in creation order and buckets by name (simulator choices). maxResults is 1 to 1,000 (a simulator bound) and defaults to 50, which DescribeBuckets documents and which is a simulator choice for ListFindings and ListClassificationJobs. A nextToken is bound to its operation, Region, filter and order.",
		"DescribeBuckets reads the native S3 store of the request's Region at the time of the request, so lastUpdated is the request time. It returns accountId, bucketArn, bucketName, bucketCreatedAt, region, objectCount, sizeInBytes, classifiableObjectCount and classifiableSizeInBytes (objects with one of the six extensions above, whatever their size or content), unclassifiableObjectCount and unclassifiableObjectSizeInBytes (all by file type: the native store has only storage classes Macie supports) and jobDetails (isDefinedInJob, isMonitoredByJob FALSE, and the last job that named the bucket). It returns no encryption, public access, replication, sharing, tag, versioning, sensitivity or error member.",
		"UpdateClassificationJob, sample findings, finding statistics, sensitive data occurrences, bucket and usage statistics, SearchResources, the Macie session, publication, export and reveal configuration, automated discovery, classification scopes, sensitivity inspection templates, resource profiles, members, invitations, organization administration, BatchGetCustomDataIdentifiers and ListManagedDataIdentifiers return UnknownOperationException with HTTP 501.",
	},
}

// regexAllowList keeps allow lists whose criteria the request itself
// carries: an S3 words list would make Macie read an object in Amazon S3.
func regexAllowList(input map[string]any) error {
	criteria, _ := input["criteria"].(map[string]any)
	if _, ok := criteria["s3WordsList"]; ok {
		return Failure("ValidationException", "Allow lists that read an Amazon S3 words list are not supported by the simulator; use regex criteria.")
	}
	if _, ok := criteria["regex"]; !ok {
		return Failure("ValidationException", "Allow list criteria need a regex.")
	}
	return nil
}

// customDataIdentifier applies the documented size rules of custom data
// identifiers that the official shapes do not constrain.
func customDataIdentifier(input map[string]any) error {
	if regex, _ := input["regex"].(string); utf8.RuneCountInString(regex) > 512 {
		return Failure("ValidationException", "A custom data identifier regex can contain at most 512 characters.")
	}
	if name, _ := input["name"].(string); utf8.RuneCountInString(name) > 128 {
		return Failure("ValidationException", "A custom data identifier name can contain at most 128 characters.")
	}
	if description, _ := input["description"].(string); utf8.RuneCountInString(description) > 512 {
		return Failure("ValidationException", "A custom data identifier description can contain at most 512 characters.")
	}
	if !wordList(input["keywords"], 50, 3) {
		return Failure("ValidationException", "keywords holds at most 50 entries of 3-90 characters each.")
	}
	if !wordList(input["ignoreWords"], 10, 4) {
		return Failure("ValidationException", "ignoreWords holds at most 10 entries of 4-90 characters each.")
	}
	if distance, ok := input["maximumMatchDistance"].(int64); ok && (distance < 1 || distance > 300) {
		return Failure("ValidationException", "maximumMatchDistance must be 1-300 characters.")
	}
	if regex, ok := input["regex"].(string); ok {
		if _, _, err := macieRegex(regex); err != nil {
			return Failure("ValidationException", err.Error())
		}
	}
	return nil
}

// wordList reports whether an optional list has at most max words of
// minimum-90 characters each.
func wordList(value any, max, minimum int) bool {
	words, _ := value.([]any)
	if len(words) > max {
		return false
	}
	for _, word := range words {
		if n := utf8.RuneCountInString(word.(string)); n < minimum || n > 90 {
			return false
		}
	}
	return true
}

// macieFindingsFilter applies the documented name and description lengths
// of findings filters.
func macieFindingsFilter(input map[string]any) error {
	if name, ok := input["name"].(string); ok && (utf8.RuneCountInString(name) < 3 || utf8.RuneCountInString(name) > 64) {
		return Failure("ValidationException", "A findings filter name must contain 3-64 characters.")
	}
	if description, _ := input["description"].(string); utf8.RuneCountInString(description) > 512 {
		return Failure("ValidationException", "A findings filter description can contain at most 512 characters.")
	}
	return nil
}

var securityIncidentResponse = &Service{
	Model: "security-ir", Title: "AWS Security Incident Response", IAMPrefix: "security-ir", Issues: []int{269},
	Resources: []*Resource{
		{Kind: "membership", Shape: "GetMembershipResponse", Summary: "ListMembershipItem", ID: "alnum:16:m-",
			ARN:       "arn:{partition}:security-ir:{region}:{account}:membership/{id}",
			ARNMember: "membershipArn", IDMember: "membershipId", NameMember: "membershipName", Limit: 1,
			Generate: map[string]any{"accountId": "$account", "region": "$region", "membershipStatus": "Active", "membershipActivationTimestamp": "$now",
				"customerType": "Standalone", "numberOfAccountsCovered": 1},
			TagOnCreate: "TagResource"},
		{Kind: "case", Shape: "GetCaseResponse", Summary: "ListCasesItem", ID: "digits:10",
			ARN:       "arn:{partition}:security-ir:{region}:{account}:case/{id}",
			ARNMember: "caseArn", IDMember: "caseId", Limit: securityIRStoredCaseLimit,
			Generate:    map[string]any{"caseStatus": "Submitted", "createdDate": "$now", "lastUpdatedDate": "$now"},
			CheckCreate: checkSecurityIRCaseCreate, TagOnCreate: "TagResource"},
	},
	Ops: []Op{
		{Name: "CreateMembership", Kind: Create, Resource: "membership", Accept: []string{"coverEntireOrganization"}, Check: standaloneMembership},
		{Name: "GetMembership", Kind: Read, Resource: "membership", Lookup: "membershipId"},
		{Name: "ListMemberships", Kind: List, Resource: "membership"},
		{Name: "UpdateMembership", Kind: Update, Resource: "membership", Lookup: "membershipId", Check: standaloneMembership,
			Fields: []string{"membershipName", "incidentResponseTeam", "optInFeatures"}},
		{Name: "CancelMembership", Kind: Update, Resource: "membership", Lookup: "membershipId",
			Set: map[string]any{"membershipStatus": "Cancelled", "membershipDeactivationTimestamp": "$now"}},
		{Name: "CreateCase", Kind: Create, Resource: "case", Check: checkSecurityIRCreate},
		{Name: "GetCase", Kind: Read, Resource: "case", Lookup: "caseId"},
		{Name: "ListCases", Kind: List, Resource: "case", ListRequiresWildcard: true, Total: "total"},
		{Name: "UpdateCase", Kind: Update, Resource: "case", Lookup: "caseId", Check: checkSecurityIRUpdate, Handle: (*request).securityIRCaseWrite},
		{Name: "UpdateCaseStatus", Kind: Update, Resource: "case", Lookup: "caseId", Handle: (*request).securityIRCaseWrite},
		{Name: "CloseCase", Kind: Update, Resource: "case", Lookup: "caseId", Handle: (*request).securityIRCaseWrite},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Memberships are configuration metadata: no subscription or billing starts, no AWS Customer Incident Response Team or responder is engaged, and no email or other notification is sent to the incident response team.",
		"Each Region holds one standalone membership that covers the simulator account only; coverEntireOrganization true, organizational units and enabling the Triage opt-in feature (which monitors findings) are refused.",
		"CancelMembership keeps the membership readable with status Cancelled and it cannot be undone; memberships are never deleted, so a cancelled membership still counts toward the one-membership limit.",
		"Only self-managed cases (resolverType Self) can be created, read, updated, moved between statuses and closed. No AWS incident responder exists locally, so resolverType AWS is refused with ValidationException and no responder, acknowledgement, pending action, closure code, comment or finding is ever produced.",
		"CreateCase needs an Active membership in the Region (SecurityIncidentResponseNotActiveException otherwise) and fewer than 100 active self-managed cases per Region (ServiceQuotaExceededException with HTTP 402, serviceCode security-ir; quotaCode is not reported). A Region keeps at most 1000 cases, closed ones included, because closed cases stay readable and are never deleted; that limit and the one-membership limit return ServiceQuotaExceededException without the serviceCode, resourceType and resourceId members.",
		"UpdateCaseStatus follows the documented self-managed transitions as listed in its pinned reference (Submitted only to Detection and Analysis, then the other three statuses among each other; any other move is a ConflictException); the input enum has no Closed, so only CloseCase closes a case, and CloseCase is final and a closed case is read-only (ConflictException). The case ID is a random 10-digit number.",
		"Watchers, threat actor addresses, impacted accounts, services and Regions are recorded as stated and returned by GetCase; no email or other notification is sent and no account or service is verified. UpdateCase adds and deletes list elements by identity (watcher email compared without case, address with user agent) and refuses duplicates, unknown deletions, and caseMetadata, whose merge rule the reference does not state.",
		"Comments, attachments (presigned URLs), case edit history, investigations, feedback, UpdateResolverType and BatchGetMemberAccountDetails return UnknownOperationException with HTTP 501. Cases have no tags member in GetCase; their tags are served by TagResource, UntagResource and ListTagsForResource, and creating a tagged case or membership also needs security-ir:TagResource.",
	},
}

// standaloneMembership refuses organization-wide coverage and the Triage
// feature, which would monitor findings across accounts.
func standaloneMembership(input map[string]any) error {
	if cover, _ := input["coverEntireOrganization"].(bool); cover {
		return Failure("ValidationException", "The simulator account is not in an organization, so a membership cannot cover an entire organization.")
	}
	features, _ := input["optInFeatures"].([]any)
	for _, feature := range features {
		if enabled, _ := feature.(map[string]any)["isEnabled"].(bool); enabled {
			return Failure("ValidationException", "The Triage feature monitors findings, which the simulator does not do; set isEnabled to false.")
		}
	}
	return nil
}

var securityLake = &Service{
	Model: "securitylake", Title: "Amazon Security Lake", IAMPrefix: "securitylake", Issues: []int{270},
	Resources: []*Resource{
		{Kind: "exceptionSubscription", Shape: "GetDataLakeExceptionSubscriptionResponse", Singleton: true, ID: "name", Unique: true,
			ARN: "arn:{partition}:securitylake:{region}:{account}:data-lake/default", NameMember: "notificationEndpoint"},
	},
	Ops: []Op{
		{Name: "CreateDataLakeExceptionSubscription", Kind: Create, Resource: "exceptionSubscription"},
		{Name: "GetDataLakeExceptionSubscription", Kind: Read, Resource: "exceptionSubscription"},
		{Name: "UpdateDataLakeExceptionSubscription", Kind: Update, Resource: "exceptionSubscription",
			Fields: []string{"exceptionTimeToLive", "notificationEndpoint", "subscriptionProtocol"}},
		{Name: "DeleteDataLakeExceptionSubscription", Kind: Delete, Resource: "exceptionSubscription"},
		{Name: "CreateDataLake", Kind: Native, Handle: (*request).slWriteLakes, Check: slCheckInput},
		{Name: "UpdateDataLake", Kind: Native, Handle: (*request).slWriteLakes, Check: slCheckInput},
		{Name: "DeleteDataLake", Kind: Native, Handle: (*request).slDeleteLakes},
		{Name: "ListDataLakes", Kind: Native, Handle: (*request).slListLakes},
		{Name: "CreateAwsLogSource", Kind: Native, Handle: (*request).slAwsSourceWrite},
		{Name: "DeleteAwsLogSource", Kind: Native, Handle: (*request).slAwsSourceWrite},
		{Name: "CreateCustomLogSource", Kind: Native, Handle: (*request).slCreateCustomSource, Check: slCheckInput},
		{Name: "DeleteCustomLogSource", Kind: Native, Handle: (*request).slDeleteCustomSource},
		{Name: "GetDataLakeSources", Kind: Native, Handle: (*request).slGetSources},
		{Name: "ListLogSources", Kind: Native, Handle: (*request).slListSources},
		{Name: "CreateSubscriber", Kind: Native, Handle: (*request).slCreateSubscriber, Check: slCheckInput},
		{Name: "GetSubscriber", Kind: Native, Handle: (*request).slGetSubscriber},
		{Name: "UpdateSubscriber", Kind: Native, Handle: (*request).slUpdateSubscriber, Check: slCheckInput},
		{Name: "DeleteSubscriber", Kind: Native, Handle: (*request).slDeleteSubscriber},
		{Name: "ListSubscribers", Kind: Native, Handle: (*request).slListSubscribers},
		{Name: "CreateSubscriberNotification", Kind: Native, Handle: (*request).slNotification, Check: slCheckInput},
		{Name: "DeleteSubscriberNotification", Kind: Native, Handle: (*request).slNotification},
		{Name: "TagResource", Kind: Native, Handle: (*request).slTagWrite, Check: slCheckInput},
		{Name: "UntagResource", Kind: Native, Handle: (*request).slTagWrite},
		{Name: "ListTagsForResource", Kind: Native, Handle: (*request).slListTags},
	},
	Bounds: []string{
		"CLOUD_TRAIL_MGMT with sourceVersion 2.0, latest or none is the one source that is collected: the management events that the simulator's own CloudTrail records in the Region from the moment the source is enabled (AWS also asks for a multi-Region organization trail, which the simulator cannot create). At most once in 30 seconds the pending events, up to 1000 or 1 MiB of one UTC day, become one object aws/CLOUD_TRAIL_MGMT/2.0/region=<Region>/accountId=<account>/eventDay=<YYYYMMDD>/<id>.json in the data lake's bucket. The User Guide documents the partitions and the ext/ prefix; the aws/ prefix, the interval and the sizes are simulator choices. The object holds JSON lines, not Apache Parquet: one OCSF 1.1.0 API Activity event (class_uid 6003) per line, with the members that docs/aws-security-lake.md lists. AWS maps sign-in and account changes to other classes, and the simulator does not. A Region stores at most 2000 objects or 8 MiB while the source stays enabled.",
		"No AWS Glue database, crawler or table, Lake Formation permission, AWS RAM resource share, Lambda function or replication is created, so resourceShareArn, resourceShareName and a custom source's provider and attributes are never returned. The simulator's Amazon Athena and Lake Formation cannot read the bucket: records are read with Amazon S3 only.",
		"CreateDataLake and UpdateDataLake both upsert one data lake per configured Region (only Regions the simulator serves; a Region named twice is BadRequestException); a member a configuration omits keeps its stored value, and a new data lake reports createStatus COMPLETED and encryptionConfiguration kmsKeyId S3_MANAGED_KEY (SSE-S3), and gets a local S3 bucket named aws-security-data-lake-<Region>-<id> as s3BucketArn; a data lake stored by an earlier version gets its bucket with the next UpdateDataLake. UpdateDataLake records updateStatus COMPLETED with a new requestId. Encryption, lifecycle and replication settings and metaStoreManagerRoleArn are stored without contacting AWS KMS, Amazon S3 or the role. DeleteDataLake removes the named Regions' data lakes (ResourceNotFoundException for a Region without one, and nothing is removed) and keeps their log sources, subscribers and bucket, as the reference says existing settings and resources are retained; a data lake created again gets a new bucket, and the Region's subscribers are moved to it. ListDataLakes without regions lists the request's Region, a simulator choice.",
		"CreateAwsLogSource and DeleteAwsLogSource act on the simulator account only: other accounts are returned in failed, which the reference describes for accounts that are not part of an organization. A source needs a data lake in each named Region (ResourceNotFoundException). sourceVersion must be one the OCSF page of the User Guide lists for the source (1.0 or 2.0, only 2.0 for EKS_AUDIT and WAF) or latest; it is stored as given, and an omitted version is stored as none. Enabling an enabled source with the same version changes nothing, with another version is ConflictException; deleting a source that is not enabled with that version is ResourceNotFoundException (simulator choices), and a refused request changes nothing.",
		"CreateCustomLogSource needs a data lake in the request's Region, a source name of at most 20 characters (as the reference documents), a name unique in the Region (ConflictException) and fewer than 50 custom sources in the account (the User Guide quota; BadRequestException). It checks iam:PassRole on the crawler role; the provider identity and crawler role are stored but no role or crawler is created. The simulator supplies no records for a custom source: whoever has s3:PutObject on the prefix ext/<sourceName>/ of the bucket may put them there, and their content is not checked.",
		"GetDataLakeSources lists the request Region's sources of the simulator account, with status COLLECTING for the collected source, MISCONFIGURED while its events wait because the last write to the bucket was refused or a limit was reached, and NOT_COLLECTING for every other source. ListLogSources lists one entry per Region (the request's Region when regions is omitted, a simulator choice) filtered by accounts and sources. Pages hold maxResults items or 100 when it is omitted (a simulator choice), and nextToken is bound to the operation, Region and filters.",
		"CreateSubscriber needs a data lake in the request's Region, at most 10 sources (the User Guide quota), each naming exactly one enabled AWS source of the simulator account or custom source of the Region (ResourceNotFoundException otherwise; a given version must match); provider and attributes are refused. A Region holds at most 100 subscribers, a simulator limit (BadRequestException). UpdateSubscriber replaces each member given, sources as a whole. Deleting a log source or data lake leaves subscribers that name it unchanged.",
		"A subscriber with access type S3 gets the IAM role AmazonSecurityLake-<subscriberId> in the simulator account (roleArn, s3BucketArn, subscriberStatus ACTIVE). It trusts the root of the subscriber's account with sts:ExternalId, and allows s3:GetObject and s3:GetObjectVersion on the prefixes of exactly the subscriber's sources; the local STS, IAM and S3 enforce it. It has no s3:ListBucket, because that would show the keys of other sources. UpdateSubscriber rewrites the role, or creates it if it is missing, and DeleteSubscriber deletes it; no other operation creates a missing role. The principal must be a 12-digit account ID (BadRequestException for a service). LAKEFORMATION, and a request without accessTypes, is stored and grants nothing.",
		"CreateSubscriberNotification accepts sqsNotificationConfiguration for a subscriber with a role: it creates the queue AmazonSecurityLake-<subscriberId>-Main-Queue, returns its ARN as subscriberEndpoint and lets the role poll it (BadRequestException if the role was deleted in IAM). Each object of a collected source then sends one message in the documented shape, without request-id; a full or deleted queue loses it. httpsNotificationConfiguration is BadRequestException, because the simulator sends nothing outside, a second notification is ConflictException, and DeleteSubscriberNotification without one is ResourceNotFoundException. The local SQS accepts an access token that is bound to the role name, not the temporary credentials of AssumeRole.",
		"Tags are served for the Region's data lake and subscribers (at most 50, BadRequestException beyond); as the User Guide's tagging fundamentals state, keys and values must not start with the reserved aws: prefix and hold only letters, numbers, spaces and _ . : / = + - @ (BadRequestException otherwise). An ARN of another Region or account is ResourceNotFoundException. IAM checks follow the service authorization reference: the securitylake action on the data-lake ARN of each Region involved or the subscriber ARN, \"*\" for CreateSubscriber, ListDataLakes, ListLogSources and ListSubscribers, and securitylake:TagResource when CreateDataLake or CreateSubscriber carries tags. As a simulator choice, iam:PassRole is checked on every role the call stores: metaStoreManagerRoleArn and replication roles (CreateDataLake, UpdateDataLake) and the crawler role (CreateCustomLogSource). For a subscriber with S3 access the caller also needs the permissions that the User Guide lists: iam:CreateRole and iam:PutRolePolicy (CreateSubscriber), iam:PutRolePolicy (UpdateSubscriber, with iam:CreateRole if the role does not exist, and both notification operations) or iam:DeleteRolePolicy (DeleteSubscriber) on the role, and sqs:CreateQueue or sqs:DeleteQueue on the queue. Control characters in any text member are BadRequestException.",
		"GetDataLakeExceptionSubscription returns no members before a subscription exists, UpdateDataLakeExceptionSubscription stores a subscription even when none exists, and a second CreateDataLakeExceptionSubscription is refused with ConflictException; the simulator reports no exception and sends no notification for one; GetDataLakeSources shows a refused write.",
		"UpdateSubscriberNotification, organization configuration, delegated administrators and ListDataLakeExceptions return UnknownOperationException with HTTP 501.",
	},
}

var firewallManager = &Service{
	Model: "fms", Title: "AWS Firewall Manager", IAMPrefix: "fms", Issues: []int{259},
	Resources: []*Resource{
		{Kind: "appsList", Shape: "AppsListData", Summary: "AppsListDataSummary", ID: "uuid",
			ARN:       "arn:{partition}:fms:{region}:{account}:applications-list/{id}",
			ARNMember: "AppsListArn", IDMember: "ListId", NameMember: "ListName", Limit: 10, TagOnCreate: "TagResource",
			Generate: map[string]any{"ListArn": "$arn", "CreateTime": "$now", "LastUpdateTime": "$now", "DefaultList": false}},
		{Kind: "protocolsList", Shape: "ProtocolsListData", Summary: "ProtocolsListDataSummary", ID: "uuid",
			ARN:       "arn:{partition}:fms:{region}:{account}:protocols-list/{id}",
			ARNMember: "ProtocolsListArn", IDMember: "ListId", NameMember: "ListName", Limit: 10, TagOnCreate: "TagResource",
			Generate: map[string]any{"ListArn": "$arn", "CreateTime": "$now", "LastUpdateTime": "$now", "DefaultList": false}},
		{Kind: "resourceSet", Shape: "ResourceSet", Summary: "ResourceSetSummary", ID: "alnum:22",
			ARN:       "arn:{partition}:fms:{region}:{account}:resource-set/{id}",
			ARNMember: "ResourceSetArn", IDMember: "Id", NameMember: "Name", Limit: 20, TagOnCreate: "TagResource",
			Generate: map[string]any{"LastUpdateTime": "$now", "ResourceSetStatus": "ACTIVE"}},
		// The documented quota is 50 policies per organization per Region.
		{Kind: "policy", Shape: "Policy", Summary: "PolicySummary", ID: "uuid",
			ARN:      "arn:{partition}:fms:{region}:{account}:policy/{id}",
			IDMember: "PolicyId", NameMember: "PolicyName", Limit: 50, TagOnCreate: "TagResource"},
	},
	Ops: []Op{
		{Name: "AssociateAdminAccount", Kind: Native, Handle: fmsAssociateAdminAccount},
		{Name: "GetAdminAccount", Kind: Native, Handle: fmsGetAdminAccount},
		{Name: "DisassociateAdminAccount", Kind: Native, Handle: fmsDisassociateAdminAccount},
		{Name: "PutPolicy", Kind: Create, Resource: "policy", Handle: fmsPutPolicy, Check: fmsCheckPolicy},
		{Name: "GetPolicy", Kind: Read, Resource: "policy", Lookup: "PolicyId", Handle: fmsGetPolicy},
		{Name: "ListPolicies", Kind: List, Resource: "policy", Handle: fmsListPolicies, Described: true},
		{Name: "DeletePolicy", Kind: Delete, Resource: "policy", Lookup: "PolicyId", Handle: fmsDeletePolicy},
		{Name: "ListComplianceStatus", Kind: Native, Handle: fmsListComplianceStatus},
		{Name: "GetComplianceDetail", Kind: Native, Handle: fmsGetComplianceDetail},
		{Name: "PutAppsList", Kind: Create, Resource: "appsList", From: "AppsList", Check: newFirewallResource("AppsList", 50, "ListId", "ListUpdateToken", "PreviousAppsList")},
		{Name: "GetAppsList", Kind: Read, Resource: "appsList", Lookup: "ListId", Accept: []string{"DefaultList"}, Check: noDefaultList},
		{Name: "ListAppsLists", Kind: List, Resource: "appsList", Filters: map[string]string{"DefaultLists": "DefaultList"}},
		{Name: "DeleteAppsList", Kind: Delete, Resource: "appsList", Lookup: "ListId"},
		{Name: "PutProtocolsList", Kind: Create, Resource: "protocolsList", From: "ProtocolsList", Check: newFirewallResource("ProtocolsList", 5, "ListId", "ListUpdateToken", "PreviousProtocolsList")},
		{Name: "GetProtocolsList", Kind: Read, Resource: "protocolsList", Lookup: "ListId", Accept: []string{"DefaultList"}, Check: noDefaultList},
		{Name: "ListProtocolsLists", Kind: List, Resource: "protocolsList", Filters: map[string]string{"DefaultLists": "DefaultList"}},
		{Name: "DeleteProtocolsList", Kind: Delete, Resource: "protocolsList", Lookup: "ListId"},
		{Name: "PutResourceSet", Kind: Create, Resource: "resourceSet", From: "ResourceSet", Check: newFirewallResource("ResourceSet", 0, "Id", "UpdateToken", "ResourceSetStatus")},
		{Name: "GetResourceSet", Kind: Read, Resource: "resourceSet", Lookup: "Identifier"},
		{Name: "ListResourceSets", Kind: List, Resource: "resourceSet"},
		{Name: "DeleteResourceSet", Kind: Delete, Resource: "resourceSet", Lookup: "Identifier"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn", Handle: fmsTagging},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn", Handle: fmsTagging},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn", Handle: fmsTagging},
	},
	Bounds: []string{
		"AssociateAdminAccount, GetAdminAccount and DisassociateAdminAccount keep one default administrator for the team account in every Region. AssociateAdminAccount needs a local AWS Organizations organization and accepts only its management account 000000000000, the one account local callers act as: an active member account is refused with InvalidOperationException because no local caller is in it, any other account ID with InvalidInputException, and a repeated association with InvalidOperationException. The API reference says the administrator must be a member account of the organization; whether AWS refuses the management account was not checked. RoleStatus is READY at once. PutAdminAccount, administrative scopes and the lists of administrators and member accounts are not served.",
		"An association belongs to the organization it was made in: after that organization is deleted GetAdminAccount and DisassociateAdminAccount report ResourceNotFoundException, and the next AssociateAdminAccount removes the policies left from it. DisassociateAdminAccount deletes every policy of the account in all Regions and leaves Shield Advanced protections in place.",
		"PutPolicy, GetPolicy, ListPolicies and DeletePolicy serve SHIELD_ADVANCED policies whose ResourceType is AWS::ElasticLoadBalancingV2::LoadBalancer (the Application Load Balancers of the Region) or AWS::CloudFront::Distribution (us-east-1 only). Refused with InvalidInputException before anything is stored: every other policy type and resource type, ResourceTypeList, ResourceTags, ResourceSetIds, PolicyOption, ORG_UNIT scope keys, DeleteUnusedFMManagedResources true, PolicyStatus OUT_OF_ADMIN_SCOPE and any ManagedServiceData other than a SHIELD_ADVANCED object with automaticResponseStatus IGNORED and both web ACL options false. An IncludeMap or ExcludeMap naming more than 200 accounts and a 51st policy in a Region report LimitExceededException.",
		"Policy operations need the default administrator, otherwise InvalidOperationException (ListComplianceStatus, which does not model it, reports ResourceNotFoundException). PutPolicy also needs an active local Shield Advanced subscription, otherwise InvalidOperationException. An update sends PolicyId with the current PolicyUpdateToken; another token is refused with InvalidInputException, and TagList adds to the stored tags. The error codes AWS uses for these three refusals were not checked. Policy names need not be unique. ListPolicies pages by MaxResults with a simulator default of 100, and reports an unknown NextToken, like an out-of-range MaxResults, as ValidationException.",
		"With RemediationEnabled true, PutPolicy creates a Shield Advanced protection named FMManagedShieldProtection-<PolicyId> (a simulator name) for each in-scope local resource that has none, in the transaction that stores the policy, up to the Shield Advanced quota of 1,000 protected resources per type. Nothing runs later: a resource created afterwards stays noncompliant until the next PutPolicy. No web ACL is created or associated, no member account is subscribed to Shield Advanced, and DeletePolicy removes only the policy, whatever DeleteAllPolicyResources says.",
		"ListComplianceStatus and GetComplianceDetail evaluate on every read, against the engine clock and without AWS Config: a local resource is a violator with RESOURCE_MISSING_SHIELD_PROTECTION when no Shield Advanced protection names it, and every in-scope resource is one, with an AWSSHIELD_ADVANCED entry in IssueInfoMap, while the subscription is not in force. Only the account 000000000000 holds resources, so it is the only account reported, and only while it is in the policy scope: outside the scope ListComplianceStatus is empty, and GetComplianceDetail reports ResourceNotFoundException then and for any other account. ListComplianceStatus never returns a NextToken, and refuses one that is sent with ValidationException. ResourceId is the resource ARN (unverified against AWS), Violators holds at most 100 entries, and ExpiredAt is never returned.",
		"Applications lists, protocols lists and resource sets are configuration metadata that no policy uses, held to the documented quotas of 10 lists of each kind and 20 resource sets per Region, 50 applications per list and 5 protocols per list (LimitExceededException beyond them). PutAppsList, PutProtocolsList and PutResourceSet only create new resources: ListId, Id, update tokens, previous list versions and ResourceSetStatus are refused, so delete and recreate a list or resource set to change it. Managed default lists are not served: ListAppsLists and ListProtocolsLists with DefaultLists true return no lists, and GetAppsList or GetProtocolsList with DefaultList true reports ResourceNotFoundException.",
		"Every local caller acts as account 000000000000, including an identity that AWS Organizations binds to a member account. PutAdminAccount, GetAdminScope, ListAdminAccountsForOrganization, ListAdminsManagingAccount, ListMemberAccounts, GetViolationDetails, GetProtectionStatus, notification channels, resource set associations, discovered resources and third-party firewalls return UnknownOperationException with HTTP 501.",
	},
}

// newFirewallResource refuses the members that update an existing list or
// resource set: the bounded Put operations only create. entries is the
// documented quota of applications per application list or of protocols per
// protocol list, held in the member of the same name; 0 checks none.
func newFirewallResource(member string, entries int, refused ...string) func(map[string]any) error {
	return func(input map[string]any) error {
		data, _ := input[member].(map[string]any)
		if list, _ := data[member].([]any); entries > 0 && len(list) > entries {
			return &fault{kind: "limit", code: "LimitExceededException", message: sprintf("%s holds more than %d entries.", member, entries)}
		}
		for _, key := range refused {
			if _, ok := data[key]; ok {
				return Failure("InvalidInputException", key+" is not supported: the simulator only creates new Firewall Manager lists and resource sets.")
			}
		}
		return nil
	}
}

// noDefaultList reports managed default lists as missing; the simulator
// serves only lists created in the simulator account.
func noDefaultList(input map[string]any) error {
	if defaultList, _ := input["DefaultList"].(bool); defaultList {
		return Failure("ResourceNotFoundException", "Firewall Manager managed default lists are not served by the simulator.")
	}
	return nil
}

var identityCenter = &Service{
	Model: "sso-admin", Title: "AWS IAM Identity Center", IAMPrefix: "sso", Issues: []int{260},
	// TargetId and AccountId name the account an assignment is made in.
	AccountMembers: []string{"TargetId", "AccountId"},
	Resources: []*Resource{
		{Kind: "instance", Shape: "DescribeInstanceResponse", Summary: "InstanceMetadata", ID: "hex:16:ssoins-",
			ARN: "arn:{partition}:sso:::instance/{id}", ARNMember: "InstanceArn", NameMember: "Name", IdentityOnly: true, Limit: 1, Cascade: true,
			TagOnCreate: "TagResource", CheckCreate: ssoInstanceUnique,
			Generate: map[string]any{"OwnerAccountId": "$account", "CreatedDate": "$now", "Status": "ACTIVE"}},
		{Kind: "permissionSet", Shape: "PermissionSet", Parent: "instance", ID: "hex:16:ps-",
			ARN:       "arn:{partition}:sso:::permissionSet/{parent}/{id}",
			ARNMember: "PermissionSetArn", NameMember: "Name", Unique: true, Limit: 100, TagOnCreate: "TagResource",
			Generate: map[string]any{"CreatedDate": "$now", "SessionDuration": "PT1H"}},
	},
	Ops: []Op{
		{Name: "CreateInstance", Kind: Create, Resource: "instance"},
		{Name: "DescribeInstance", Kind: Read, Resource: "instance", Lookup: "InstanceArn"},
		{Name: "ListInstances", Kind: List, Resource: "instance", ListRequiresWildcard: true},
		{Name: "UpdateInstance", Kind: Update, Resource: "instance", Lookup: "InstanceArn", Fields: []string{"Name"}},
		{Name: "DeleteInstance", Kind: Delete, Resource: "instance", Lookup: "InstanceArn"},
		{Name: "CreatePermissionSet", Kind: Create, Resource: "permissionSet", Parent: "InstanceArn", AuthorizeChain: true, Check: sessionDuration},
		{Name: "DescribePermissionSet", Kind: Read, Resource: "permissionSet", Parent: "InstanceArn", AuthorizeChain: true, Lookup: "PermissionSetArn"},
		{Name: "ListPermissionSets", Kind: List, Resource: "permissionSet", Parent: "InstanceArn", AuthorizeParent: true, ListValue: "PermissionSetArn"},
		{Name: "UpdatePermissionSet", Kind: Update, Resource: "permissionSet", Parent: "InstanceArn", AuthorizeChain: true, Lookup: "PermissionSetArn", Check: sessionDuration,
			Fields: []string{"Description", "SessionDuration", "RelayState"}},
		{Name: "DeletePermissionSet", Kind: Delete, Resource: "permissionSet", Parent: "InstanceArn", AuthorizeChain: true, Lookup: "PermissionSetArn"},
		{Name: "CreateAccountAssignment", Kind: Native, Handle: ssoAssign},
		{Name: "DeleteAccountAssignment", Kind: Native, Handle: ssoAssign},
		{Name: "DescribeAccountAssignmentCreationStatus", Kind: Native, Handle: ssoDescribeRequest},
		{Name: "DescribeAccountAssignmentDeletionStatus", Kind: Native, Handle: ssoDescribeRequest},
		{Name: "ListAccountAssignmentCreationStatus", Kind: Native, Handle: ssoListRequests},
		{Name: "ListAccountAssignmentDeletionStatus", Kind: Native, Handle: ssoListRequests},
		{Name: "ListAccountAssignments", Kind: Native, Handle: ssoListAssignments},
		{Name: "ListAccountAssignmentsForPrincipal", Kind: Native, Handle: ssoListAssignments},
		{Name: "ListAccountsForProvisionedPermissionSet", Kind: Native, Handle: ssoListAssignments, Check: ssoNoProvisioningFilter},
		{Name: "ListPermissionSetsProvisionedToAccount", Kind: Native, Handle: ssoListAssignments, Check: ssoNoProvisioningFilter},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"The instance, its permission sets and its account assignments are recorded state only: no identity store, user, group, AWS access portal, sign-in, SAML provider, IAM role, session or SSO token exists, so an assignment gives nobody access and IdentityStoreId is never returned. The sso-oidc and portal sso APIs are not served. Stated deviation: on AWS CreateInstance creates an account instance, which supports neither permission sets nor account assignments (user guide, Account instances of IAM Identity Center); the simulator's one instance carries both, and serves ListAccountAssignmentsForPrincipal, so that the administration workflow can run locally.",
		"One ACTIVE instance per account across all Regions, as CreateInstance documents; a second CreateInstance in any Region answers ServiceQuotaExceededException (the code is the simulator's choice). The instance exists only in the Region it was created in. Instances of an earlier release, one per Region, keep working. Organization instances and customer managed KMS encryption are not available. DeleteInstance deletes the permission sets, account assignments and request records of the instance.",
		"Permission sets carry a name, description, session duration (PT1H-PT12H, default PT1H) and relay state only, at most 100 per instance (the catalog's limit; the documented AWS quota is 3,500). Inline, AWS managed and customer managed policies, permissions boundaries, ProvisionPermissionSet and its status operations return UnknownOperationException with HTTP 501. DeletePermissionSet answers ConflictException (the simulator's choice of code) while the permission set has an account assignment, including one being created or deleted.",
		"CreateAccountAssignment and DeleteAccountAssignment accept only the simulator account as TargetId (ValidationException otherwise; accounts of the simulated AWS Organizations are not targets) and any PrincipalId of the official pattern, which is compared as sent and checked against no user or group. The request is IN_PROGRESS for a fixed 2 seconds of the engine clock (the simulator's choice; AWS documents no duration) and SUCCEEDED afterwards, evaluated on read with no background task; FAILED and FailureReason never occur. A new assignment is listed only after its creation succeeded and a deleted one until its deletion succeeded.",
		"Assignment refusals answer HTTP 400 and change nothing: ConflictException for an assignment that exists or whose creation or deletion is in progress, ResourceNotFoundException for deleting one that does not exist and for an unknown instance, permission set or request (these codes are the simulator's choice; the API reference does not state the cases), ThrottlingException for a 16th CreateAccountAssignment while 15 are IN_PROGRESS in the instance (the limit of 15 outstanding calls is documented in the user guide's quotas page; the code is the simulator's choice) and ServiceQuotaExceededException above 1,000 assignments per instance (a simulator limit).",
		"ListAccountAssignments, ListAccountAssignmentsForPrincipal, ListAccountsForProvisionedPermissionSet and ListPermissionSetsProvisionedToAccount list in creation order with NextToken, 100 per page without MaxResults (the simulator's choice). Provisioned means only that a listed assignment exists; the ProvisioningStatus filter is refused with ValidationException because no provisioned version is recorded. A request status can be read and listed for 24 hours of the engine clock and while it is among the newest 1,000 requests of its instance (both the simulator's choice); older records answer ResourceNotFoundException and are removed by the next assignment write.",
		"Authorization checks the action named like the operation on every resource type the service authorization reference lists for it (arn:aws:sso:::account/<id>, the instance and the permission set, as named by the request) before any row is read, and sso:TagResource for CreateInstance and CreatePermissionSet with Tags. The further authorized actions the reference names for some operations, such as sso:AssociateProfile for CreateAccountAssignment and sso:StartSSO for DeleteInstance, are not evaluated (unverified against AWS). AccessDeniedException answers HTTP 400, as the API reference lists for every operation.",
		"Tagging operations refuse InstanceArn and NextToken; applications, application assignments, trusted token issuers and access control attributes return UnknownOperationException with HTTP 501.",
	},
}

// isoHours matches the ISO-8601 hour, minute and second durations that
// permission set sessions use.
var isoHours = regexp.MustCompile(`^PT(?:(\d{1,5})H)?(?:(\d{1,5})M)?(?:(\d{1,5})S)?$`)

// sessionDuration applies the documented one-to-twelve-hour bound on
// permission set sessions, which the official pattern cannot express.
func sessionDuration(input map[string]any) error {
	duration, ok := input["SessionDuration"].(string)
	if !ok {
		return nil
	}
	parts := isoHours.FindStringSubmatch(duration)
	seconds := 0
	for i, unit := range []int{3600, 60, 1} {
		if parts != nil && parts[i+1] != "" {
			n, _ := strconv.Atoi(parts[i+1])
			seconds += n * unit
		}
	}
	if seconds < 3600 || seconds > 12*3600 {
		return Failure("ValidationException", "SessionDuration must be an ISO-8601 duration from PT1H to PT12H.")
	}
	return nil
}
