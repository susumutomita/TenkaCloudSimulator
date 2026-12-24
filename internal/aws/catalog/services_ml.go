package catalog

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/csv"
	"encoding/hex"
	"regexp"
	"strings"
)

// Reviewed bounded specifications for machine learning and AI services.
// Each binds only official operations whose effect is configuration
// metadata. Inference, training, model import, analysis, synthesis,
// transcription, translation, detection, document indexing, human review
// loops and every job stay unbound (HTTP 501), and no resource ever claims
// to hold a trained model.

// replaceOmitted clears the optional members an update omits, for official
// updates that replace the whole stored draft instead of merging it.
func replaceOmitted(input map[string]any, members ...string) {
	for _, member := range members {
		if _, ok := input[member]; !ok {
			input[member] = nil
		}
	}
}

// refuseMembers refuses the first supplied member of a list whose official
// effect the simulator does not perform.
func refuseMembers(input map[string]any, code, message string, members ...string) error {
	for _, member := range members {
		if _, ok := input[member]; ok {
			return Failure(code, member+": "+message)
		}
	}
	return nil
}

var bedrock = &Service{
	Model: "bedrock", Title: "Amazon Bedrock", IAMPrefix: "bedrock", Issues: []int{162},
	Resources: []*Resource{
		{Kind: "guardrail", Shape: "GetGuardrailResponse", Summary: "GuardrailSummary", ID: "alnum:12",
			ARN:       "arn:{partition}:bedrock:{region}:{account}:guardrail/{id}",
			ARNMember: "guardrailArn", NameMember: "name", IDMember: "guardrailId", Unique: true, Limit: 100,
			Generate: map[string]any{"id": "$id", "arn": "$arn", "version": "DRAFT", "status": "READY", "createdAt": "$now", "updatedAt": "$now"}},
		{Kind: "inferenceProfile", Shape: "GetInferenceProfileResponse", Summary: "InferenceProfileSummary", ID: "alnum:12",
			ARN:       "arn:{partition}:bedrock:{region}:{account}:application-inference-profile/{id}",
			ARNMember: "inferenceProfileArn", NameMember: "inferenceProfileName", IDMember: "inferenceProfileId", Unique: true, Limit: 100,
			Generate: map[string]any{"type": "APPLICATION", "status": "ACTIVE", "createdAt": "$now", "updatedAt": "$now"}},
		{Kind: "invocationLogging", Shape: "GetModelInvocationLoggingConfigurationResponse", Singleton: true, ID: "name",
			ARN: "arn:{partition}:bedrock:{region}:{account}:model-invocation-logging", NameMember: "loggingConfig"},
		{Kind: "foundationModel", Shape: "FoundationModelDetails", Summary: "FoundationModelSummary", ID: "name",
			ARN: "arn:{partition}:bedrock:{region}::foundation-model/{id}", ARNMember: "modelArn", IDMember: "modelId", Limit: 32,
			Unsearched: "read from the operator's runtime model mapping"},
	},
	Ops: []Op{
		{Name: "ListFoundationModels", Kind: List, Resource: "foundationModel"},
		{Name: "GetFoundationModel", Kind: Read, Resource: "foundationModel", Lookup: "modelIdentifier"},
		{Name: "CreateGuardrail", Kind: Create, Resource: "guardrail", Check: guardrailCreate},
		{Name: "GetGuardrail", Kind: Read, Resource: "guardrail", Lookup: "guardrailIdentifier", Accept: []string{"guardrailVersion"}, Check: guardrailDraft},
		{Name: "ListGuardrails", Kind: List, Resource: "guardrail", Filters: map[string]string{"guardrailIdentifier": "guardrailId"}, Check: guardrailFilter},
		{Name: "UpdateGuardrail", Kind: Update, Resource: "guardrail", Lookup: "guardrailIdentifier", Check: guardrailUpdate, Touch: []string{"updatedAt"},
			Fields: []string{"name", "description", "topicPolicy", "contentPolicy", "wordPolicy", "sensitiveInformationPolicy", "contextualGroundingPolicy",
				"blockedInputMessaging", "blockedOutputsMessaging", "kmsKeyArn"}},
		{Name: "DeleteGuardrail", Kind: Delete, Resource: "guardrail", Lookup: "guardrailIdentifier", Accept: []string{"guardrailVersion"}, Check: guardrailDraft},
		{Name: "CreateInferenceProfile", Kind: Create, Resource: "inferenceProfile", Check: inferenceProfileSource},
		{Name: "GetInferenceProfile", Kind: Read, Resource: "inferenceProfile", Lookup: "inferenceProfileIdentifier"},
		{Name: "ListInferenceProfiles", Kind: List, Resource: "inferenceProfile", Filters: map[string]string{"typeEquals": "type"}, Check: applicationProfiles, Fixed: map[string]any{"typeEquals": "APPLICATION"}},
		{Name: "DeleteInferenceProfile", Kind: Delete, Resource: "inferenceProfile", Lookup: "inferenceProfileIdentifier"},
		{Name: "GetModelInvocationLoggingConfiguration", Kind: Read, Resource: "invocationLogging"},
		{Name: "PutModelInvocationLoggingConfiguration", Kind: Put, Resource: "invocationLogging"},
		{Name: "DeleteModelInvocationLoggingConfiguration", Kind: Delete, Resource: "invocationLogging"},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceARN"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceARN"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceARN"},
	},
	Bounds: []string{
		"Foundation model list and detail show only explicitly mapped local.<name> aliases, as regional IDs and accountless ARNs. This read-only inventory exposes no vendor, availability, model lifecycle or backend model name. Provider, customization, modality and inference filters are unsupported. It never contacts a model or probes its availability.",
		"Guardrails are stored DRAFT configuration that is READY at once: no prompt or model response is ever evaluated, filtered, masked or blocked, and ApplyGuardrail, guardrail versions, automated reasoning policies and cross-Region guardrail profiles are not implemented; automatedReasoningPolicyConfig and crossRegionConfig are refused.",
		"Policy configurations are stored in their official read form (for example topicPolicyConfig.topicsConfig is returned as topicPolicy.topics). kmsKeyId must be a KMS key ARN and is returned as kmsKeyArn without contacting AWS KMS. UpdateGuardrail replaces the whole draft, clearing omitted policies, description and key.",
		"guardrailVersion is accepted only as DRAFT on GetGuardrail; numbered versions do not exist, so any number returns ResourceNotFoundException. ListGuardrails lists only DRAFT versions and returns an empty list for an unknown guardrailIdentifier.",
		"Application inference profiles copy exactly one foundation model ARN, which is not checked against a model catalog; copying a system-defined cross-Region profile is refused, no system-defined profile exists, and ListInferenceProfiles requires typeEquals APPLICATION. Nothing is ever invoked through a profile.",
		"The model invocation logging configuration is stored without writing any log to Amazon S3 or CloudWatch Logs. DeleteModelInvocationLoggingConfiguration returns ResourceNotFoundException with HTTP 404 when no configuration is stored, which the official operation does not model.",
		"Managed model invocation jobs, custom models (CreateCustomModel imports model weights), customization, import, copy, invocation and evaluation jobs, provisioned throughput, marketplace endpoints, foundation model agreements, prompt routers (whose official ARN pattern admits only default routers) and enforced guardrail configurations return UnknownOperationException with HTTP 501.",
	},
}

// guardrailPolicyNames maps each create/update policy configuration member
// onto the member of the official GetGuardrail response that returns it.
var guardrailPolicyNames = map[string]string{
	"topicPolicyConfig": "topicPolicy", "contentPolicyConfig": "contentPolicy", "wordPolicyConfig": "wordPolicy",
	"sensitiveInformationPolicyConfig": "sensitiveInformationPolicy", "contextualGroundingPolicyConfig": "contextualGroundingPolicy",
}

// guardrailListNames maps the policy configuration lists onto the members
// of the official policy shapes; their elements share every member name.
var guardrailListNames = map[string]string{
	"topicsConfig": "topics", "tierConfig": "tier", "filtersConfig": "filters", "wordsConfig": "words",
	"managedWordListsConfig": "managedWordLists", "piiEntitiesConfig": "piiEntities", "regexesConfig": "regexes",
}

var kmsKeyARN = regexp.MustCompile(`^arn:aws(-[^:]+)?:kms:[a-z0-9-]+:[0-9]{12}:key/[a-zA-Z0-9-]{36}$`)

// guardrailCreate stores the policy configurations in their official read
// form and refuses policies that need other resources.
func guardrailCreate(input map[string]any) error {
	if err := refuseMembers(input, "ValidationException", "automated reasoning policies and cross-Region guardrail profiles are not supported by the simulator.",
		"automatedReasoningPolicyConfig", "crossRegionConfig"); err != nil {
		return err
	}
	if key, ok := input["kmsKeyId"].(string); ok {
		if !kmsKeyARN.MatchString(key) {
			return Failure("ValidationException", "kmsKeyId must be a KMS key ARN in the simulator; key IDs and aliases are not resolved.")
		}
		delete(input, "kmsKeyId")
		input["kmsKeyArn"] = key
	}
	for config, policy := range guardrailPolicyNames {
		value, ok := input[config].(map[string]any)
		if !ok {
			continue
		}
		renamed := map[string]any{}
		for member, item := range value {
			renamed[guardrailListNames[member]] = item
		}
		delete(input, config)
		input[policy] = renamed
	}
	return nil
}

// guardrailUpdate applies the create rules; the official update replaces
// the whole draft, so omitted optional members are cleared.
func guardrailUpdate(input map[string]any) error {
	if err := guardrailCreate(input); err != nil {
		return err
	}
	replaceOmitted(input, "description", "topicPolicy", "contentPolicy", "wordPolicy", "sensitiveInformationPolicy", "contextualGroundingPolicy", "kmsKeyArn")
	return nil
}

// guardrailDraft reports numbered guardrail versions as missing: only the
// working DRAFT exists because CreateGuardrailVersion is not implemented.
func guardrailDraft(input map[string]any) error {
	if version, ok := input["guardrailVersion"].(string); ok && version != "DRAFT" {
		return Failure("ResourceNotFoundException", "Guardrail version "+version+" does not exist; only the DRAFT version is stored.")
	}
	return nil
}

// guardrailFilter lets ListGuardrails name its guardrail by ID or ARN.
func guardrailFilter(input map[string]any) error {
	if identifier, ok := input["guardrailIdentifier"].(string); ok {
		input["guardrailIdentifier"] = identifier[strings.LastIndex(identifier, "/")+1:]
	}
	return nil
}

var foundationModelARN = regexp.MustCompile(`^arn:aws(-[^:]+)?:bedrock:[a-z0-9-]{1,20}::foundation-model/[a-z0-9-]{1,63}[.]([a-z0-9-]{1,63}[.]){0,2}[a-z0-9-]{1,63}([:][a-z0-9-]{1,63}){0,2}$`)

// inferenceProfileSource records the copied foundation model as the
// profile's only model, as an application inference profile reports it.
func inferenceProfileSource(input map[string]any) error {
	source, _ := input["modelSource"].(map[string]any)
	model, _ := source["copyFrom"].(string)
	if !foundationModelARN.MatchString(model) {
		return Failure("ValidationException", "modelSource.copyFrom must be a foundation model ARN; copying a system-defined inference profile is not supported by the simulator.")
	}
	delete(input, "modelSource")
	input["models"] = []any{map[string]any{"modelArn": model}}
	return nil
}

// applicationProfiles requires the APPLICATION type: system-defined
// cross-Region profiles are owned by AWS and do not exist in the simulator.
func applicationProfiles(input map[string]any) error {
	if input["typeEquals"] != "APPLICATION" {
		return Failure("ValidationException", "The simulator lists only application inference profiles; set typeEquals to APPLICATION.")
	}
	return nil
}

var bedrockAgentCore = &Service{
	Model: "bedrock-agentcore-control", Title: "Amazon Bedrock AgentCore Control", IAMPrefix: "bedrock-agentcore", Issues: []int{163},
	Resources: []*Resource{
		{Kind: "workloadIdentity", Shape: "GetWorkloadIdentityResponse", Summary: "WorkloadIdentityType", ID: "name",
			ARN:       "arn:{partition}:bedrock-agentcore:{region}:{account}:workload-identity-directory/default/workload-identity/{name}",
			ARNMember: "workloadIdentityArn", NameMember: "name", Unique: true, Limit: 100,
			Generate: map[string]any{"createdTime": "$now", "lastUpdatedTime": "$now"}},
		{Kind: "tokenVault", Shape: "GetTokenVaultResponse", Singleton: true, ID: "name",
			ARN: "arn:{partition}:bedrock-agentcore:{region}:{account}:token-vault/default", NameMember: "tokenVaultId",
			Generate: map[string]any{"tokenVaultId": "default", "kmsConfiguration": map[string]any{"keyType": "ServiceManagedKey"}, "lastModifiedDate": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateWorkloadIdentity", Kind: Create, Resource: "workloadIdentity"},
		{Name: "GetWorkloadIdentity", Kind: Read, Resource: "workloadIdentity", Lookup: "name"},
		{Name: "ListWorkloadIdentities", Kind: List, Resource: "workloadIdentity"},
		{Name: "UpdateWorkloadIdentity", Kind: Update, Resource: "workloadIdentity", Lookup: "name",
			Fields: []string{"allowedResourceOauth2ReturnUrls"}, Touch: []string{"lastUpdatedTime"}},
		{Name: "DeleteWorkloadIdentity", Kind: Delete, Resource: "workloadIdentity", Lookup: "name"},
		{Name: "GetTokenVault", Kind: Read, Resource: "tokenVault", Accept: []string{"tokenVaultId"}, Check: defaultTokenVault},
		{Name: "SetTokenVaultCMK", Kind: Put, Resource: "tokenVault", Accept: []string{"tokenVaultId"}, Check: tokenVaultKey, Touch: []string{"lastModifiedDate"}},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Handle: agcOperation},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn", Handle: agcOperation},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn", Handle: agcOperation},
		{Name: "CreateAgentRuntime", Kind: Native, Handle: agcOperation},
		{Name: "GetAgentRuntime", Kind: Native, Handle: agcOperation},
		{Name: "UpdateAgentRuntime", Kind: Native, Handle: agcOperation},
		{Name: "DeleteAgentRuntime", Kind: Native, Handle: agcOperation},
		{Name: "ListAgentRuntimes", Kind: Native, Handle: agcOperation},
		{Name: "ListAgentRuntimeVersions", Kind: Native, Handle: agcOperation},
		{Name: "CreateAgentRuntimeEndpoint", Kind: Native, Handle: agcOperation},
		{Name: "GetAgentRuntimeEndpoint", Kind: Native, Handle: agcOperation},
		{Name: "UpdateAgentRuntimeEndpoint", Kind: Native, Handle: agcOperation},
		{Name: "DeleteAgentRuntimeEndpoint", Kind: Native, Handle: agcOperation},
		{Name: "ListAgentRuntimeEndpoints", Kind: Native, Handle: agcOperation},
	},
	Bounds: []string{
		"Workload identities are stored in the default workload identity directory: no workload access token, OAuth2 flow or credential exchange is ever performed, and the allowed OAuth2 return URLs are never contacted.",
		"Only the default token vault exists; SetTokenVaultCMK stores its KMS configuration without contacting AWS KMS or encrypting any credential, and another tokenVaultId returns ResourceNotFoundException.",
		"A version with codeConfiguration can run (InvokeAgentRuntime of bedrock-agentcore, documented there): CreateAgentRuntime and UpdateAgentRuntime read its ZIP package from the native Amazon S3 store with the execution role and keep it with the version, up to 64 MiB of packages in all. When the package cannot be read, breaks a limit, lacks the file of entryPoint or does not fit, the request is still accepted and the version and the DEFAULT endpoint end as CREATE_FAILED or UPDATE_FAILED; the code of a failed version is never read again. A version made before agents ran reads its package at its first invocation. AWS also needs s3:GetObject for the caller of both operations, which the simulator does not check. A version with containerConfiguration is stored only: no image is pulled from Amazon ECR and no VPC or JWT authorizer is used. CreateAgentRuntime stores version 1, a DEFAULT endpoint on it and a workload identity named after the runtime ID in the default directory; each UpdateAgentRuntime stores the next immutable version and moves DEFAULT to it, while other endpoints stay on their version until UpdateAgentRuntimeEndpoint moves them. Runtime IDs are the name, a hyphen and 10 random lower-case letters and digits; ARNs are runtime/<id> and runtime/<id>/runtime-endpoint/<name>. lifecycleConfiguration defaults to idleRuntimeSessionTimeout 900 and maxLifetime 28800, the documented 15 minutes and 8 hours. networkModeConfig is required for VPC and refused for PUBLIC; subnets and security groups are not checked against Amazon EC2. Text members may not contain U+0000.",
		"CREATING and UPDATING states of runtimes and endpoints end 2 seconds after the change, evaluated on read against the engine clock (the simulator's time): as READY, or as CREATE_FAILED or UPDATE_FAILED when the code could not be deployed. GetAgentRuntimeEndpoint returns the failureReason of a failed endpoint, and one on a READY endpoint when the simulator can never run its version; the pinned model has no such member for runtimes. An endpoint's targetVersion is the version its last change moves to and liveVersion the last one that was READY on it, which keeps serving after a failed update. UpdateAgentRuntime, DeleteAgentRuntime and endpoint changes are refused while a change is running, and an endpoint can point only at a READY version (ConflictException), an omitted agentRuntimeVersion means the latest version, DEFAULT cannot be created, deleted or pinned to an older version (ValidationException), and a deleted runtime or endpoint is removed at once while the answer reports DELETING. DeleteAgentRuntime removes every version, endpoint and the runtime's workload identity. Runtime names are unique per Region and endpoint names per runtime (ConflictException).",
		"Quotas from the AgentCore quotas page: 1000 agent runtimes per account (counted across Regions), 1000 versions per runtime and 10 endpoints per runtime, DEFAULT included, answer ServiceQuotaExceededException with HTTP 402. Lists default to 10 items (the simulator's choice; maxResults takes 1 to 100); ListAgentRuntimes returns the latest version of each runtime in creation order and ListAgentRuntimeVersions the newest version first. A clientToken repeated within 1 hour (the simulator's lifetime) with the same request returns the first answer and changes nothing; with other parameters it is ConflictException. Expired tokens are purged by the next accepted write with the same lifetime.",
		"IAM actions follow the service authorization reference: CreateAgentRuntime checks CreateAgentRuntime on the new runtime, CreateAgentRuntimeEndpoint on its DEFAULT endpoint, iam:PassRole on roleArn and TagResource when tags are given (PassCapacityProvider and iam:PassWorkloadIdentityTemplate apply to members the pinned model does not have); UpdateAgentRuntime checks iam:PassRole then UpdateAgentRuntime; DeleteAgentRuntime checks DeleteAgentRuntime, then DeleteAgentRuntimeEndpoint on each endpoint and DeleteWorkloadIdentity on the runtime's identity, read before the write and compared inside it (ConflictException if they changed); the endpoint Get, Update and Delete operations check their action on the runtime and on the endpoint ARN; CreateAgentRuntimeEndpoint checks the runtime and TagResource on the new endpoint when tagged; the three lists check \"*\". iam:PassedToService and other condition keys are not evaluated. A denial is AccessDeniedException with HTTP 403 whether or not the resource exists.",
		"Gateways and targets, memories, browsers, code interpreters, evaluations, policy engines, API key and OAuth2 credential providers return UnknownOperationException with HTTP 501.",
	},
}

var bedrockAgentCoreData = &Service{
	Model: agcDataModel, Title: "Amazon Bedrock AgentCore", IAMPrefix: "bedrock-agentcore", Issues: []int{163},
	// A request may name the runtime by its ID with the account beside it.
	AccountMembers: []string{"accountId"},
	Ops: []Op{
		{Name: "InvokeAgentRuntime", Kind: Native, Handle: agcInvoke},
		{Name: "StopRuntimeSession", Kind: Native, Handle: agcStopSession},
	},
	Bounds: []string{
		"InvokeAgentRuntime runs the Python file of entryPoint as __main__ in the contained CPython 3.12 interpreter that native Lambda functions use, whichever PYTHON_3_x the version names. The sandbox has no sockets, so the simulator supplies the module bedrock_agentcore (also .runtime, .runtime.app, .runtime.context and .runtime.models) in place of the package: BedrockAgentCoreApp with entrypoint, ping, run, get_current_ping_status and logger, RequestContext with session_id, BedrockAgentCoreContext and PingStatus. app.run() calls the @app.entrypoint function, sync or async, with the JSON payload and, when its second parameter is named context, the context; the returned value is the application/json answer. An agent with its own web server or with asyncio.run fails, because both need a socket, and so does an entrypoint that returns a generator or a value JSON cannot carry. Websocket handlers, middleware, async task tracking and workload access tokens do not exist.",
		"RuntimeClientError (HTTP 424) answers a version that cannot run: containerConfiguration, networkMode VPC, protocol MCP or A2A, authorizerConfiguration, requestHeaderConfiguration, an entryPoint of more than one item (opentelemetry-instrument) or environment variables over 4 KiB. It also answers an endpoint that never had a READY version, a payload that is not JSON and an agent that fails; the agent's own error text is in that answer only. runtimeUserId, the MCP members, the tracing members, another content type, an Accept header without JSON and a version number as qualifier are ValidationException.",
		"Limits of the simulator: a payload of 256 KiB, 256 KiB of standard output that hold what the agent prints and its answer as an ASCII JSON string (six bytes for a character outside ASCII, so about 127 KiB of Japanese text in UTF-8), 30 seconds per request with the start of the interpreter, 128 MiB of memory, two requests at once together with Lambda, and a ZIP package of 256 KiB with 63 entries and 1 MiB unzipped that holds only Python sources, requirements.txt and *.dist-info metadata, so dependencies with compiled code cannot run.",
		"A session belongs to an endpoint and starts with the first request that names its ID (a new ID when none is given). It keeps the version it started with, ends idleRuntimeSessionTimeout after its last request or maxLifetime after its start, and is removed by StopRuntimeSession or with its endpoint. When the ping function answers HealthyBusy after the request, the session stays until maxLifetime. Every request starts a new interpreter: nothing the agent keeps in memory or in files reaches the next request of the session, unlike the microVM of AWS. StopRuntimeSession also stops the session's running requests; a session that does not exist is ResourceNotFoundException. At most 5,000 sessions are active in us-east-1 and us-west-2 and 2,500 in other Regions, the documented quotas.",
		"The execution role must exist and trust bedrock-agentcore.amazonaws.com in a statement without conditions. It needs s3:GetObject on the package (s3:GetObjectVersion with versionId). The agent acts as this role and reaches AWS only through the boto3 subset of native Lambda functions: Amazon S3 GetObject, PutObject and DeleteObject and Systems Manager GetParameter and GetParameters. The caller needs bedrock-agentcore:InvokeAgentRuntime or bedrock-agentcore:StopRuntimeSession on the runtime and on the endpoint ARN.",
		"Payloads, answers and the output of an agent are not stored or logged; no Amazon CloudWatch log exists. Memories, browser and code interpreter sessions, workload access tokens and the other operations of this API return UnknownOperationException with HTTP 501.",
	},
}

// defaultTokenVault reports any vault other than default as missing.
func defaultTokenVault(input map[string]any) error {
	if id, ok := input["tokenVaultId"].(string); ok && id != "default" {
		return Failure("ResourceNotFoundException", "Only the default token vault exists in the simulator.")
	}
	return nil
}

// tokenVaultKey requires a key ARN exactly for customer managed keys.
func tokenVaultKey(input map[string]any) error {
	if err := defaultTokenVault(input); err != nil {
		return err
	}
	config, _ := input["kmsConfiguration"].(map[string]any)
	if _, key := config["kmsKeyArn"]; key != (config["keyType"] == "CustomerManagedKey") {
		return Failure("ValidationException", "kmsKeyArn is required for CustomerManagedKey and not allowed for ServiceManagedKey.")
	}
	return nil
}

var comprehend = &Service{
	Model: "comprehend", Title: "Amazon Comprehend", IAMPrefix: "comprehend", Issues: []int{166},
	Resources: []*Resource{
		// The create request is the only official shape that carries the
		// flywheel name; DescribeFlywheel returns FlywheelProperties.
		{Kind: "flywheel", Shape: "CreateFlywheelRequest", Summary: "FlywheelProperties", ID: "name",
			ARN:       "arn:{partition}:comprehend:{region}:{account}:flywheel/{name}",
			ARNMember: "FlywheelArn", NameMember: "FlywheelName", Unique: true, Limit: 50,
			Generate: map[string]any{"Status": "ACTIVE", "CreationTime": "$now", "LastModifiedTime": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateFlywheel", Kind: Create, Resource: "flywheel", Check: flywheelCreate},
		{Name: "DescribeFlywheel", Kind: Read, Resource: "flywheel", Lookup: "FlywheelArn"},
		{Name: "UpdateFlywheel", Kind: Update, Resource: "flywheel", Lookup: "FlywheelArn", Check: noActiveModel,
			Fields: []string{"DataAccessRoleArn"}, Touch: []string{"LastModifiedTime"}},
		{Name: "DeleteFlywheel", Kind: Delete, Resource: "flywheel", Lookup: "FlywheelArn"},
		{Name: "CreateDocumentClassifier", Kind: Native, Handle: comprehendCreateClassifier},
		{Name: "DescribeDocumentClassifier", Kind: Native, Handle: comprehendDescribeClassifier},
		{Name: "ListDocumentClassifiers", Kind: Native, Handle: comprehendListClassifiers},
		{Name: "ListDocumentClassifierSummaries", Kind: Native, Handle: comprehendListSummaries},
		{Name: "DeleteDocumentClassifier", Kind: Native, Handle: comprehendDeleteClassifier},
		{Name: "StartDocumentClassificationJob", Kind: Native, Handle: comprehendStartJob},
		{Name: "DescribeDocumentClassificationJob", Kind: Native, Handle: comprehendDescribeJob},
		{Name: "ListDocumentClassificationJobs", Kind: Native, Handle: comprehendListJobs},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn", Check: comprehendReservedTags},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Flywheels are stored ACTIVE configuration for a new model: no data lake is created in the DataLakeS3Uri bucket, no dataset is ingested and no iteration trains, evaluates or promotes a model, so LatestFlywheelIteration and ActiveModelArn stay absent.",
		"ActiveModelArn is refused on CreateFlywheel and UpdateFlywheel because flywheels in the simulator manage no model; TaskConfig must carry the configuration of its ModelType, and UpdateFlywheel changes only DataAccessRoleArn (DataSecurityConfig is refused).",
		"ListFlywheels is not implemented because its FlywheelSummary list differs from the FlywheelProperties description; use DescribeFlywheel with the flywheel ARN.",
		"CreateDocumentClassifier trains a MULTI_CLASS plain-text classifier inside the request from COMPREHEND_CSV data (two columns, label then document, no header, UTF-8) read from every object of the local S3 store whose key starts with InputDataConfig.S3Uri. The model is the simulator's multinomial naive Bayes over lower-cased letter and digit tokens with add-one smoothing, stored as one count per label and token that occurs (so it grows with the training bytes, not with vocabulary times labels); it is computed from the training documents but it is not the Amazon Comprehend model, and its scores are not comparable to Comprehend's. The classifier is TRAINED (with NumberOfLabels and NumberOfTrainedDocuments; all documents train it, none is held out, so NumberOfTestDocuments and EvaluationMetrics are absent) or IN_ERROR with Message when the call returns; SUBMITTED, TRAINING, STOP_REQUESTED, STOPPED, DELETING and TRAINED_WITH_WARNING never occur, so StopTrainingDocumentClassifier returns UnknownOperationException with HTTP 501. Documented rules applied: 2 to 1000 labels, at least 50 training documents per label, labels of at most 5000 characters, LanguageCode de, en, es, fr, it or pt (others are UnsupportedLanguageException). Simulator limits: at most 100 objects and 1 MiB of training data, at most 100 classifiers per Region (ResourceLimitExceededException). The name, client token and Region limit are checked and the data read in a read-only snapshot, the model is computed outside any transaction, and the write transaction checks them again before storing, so training does not hold the store; a concurrent create of the same name that loses reads the data but stores nothing.",
		"Refused with InvalidRequestException because nothing would honour them: Mode MULTI_LABEL, AUGMENTED_MANIFEST, SEMI_STRUCTURED_DOCUMENT, Documents, TestS3Uri, OutputDataConfig (no confusion matrix is written), VolumeKmsKeyId, ModelKmsKeyId, VpcConfig and ModelPolicy on CreateDocumentClassifier, and FlywheelArn, VolumeKmsKeyId, VpcConfig and OutputDataConfig.KmsKeyId on StartDocumentClassificationJob. LabelDelimiter and DocumentReaderConfig are stored and echoed; they do not apply to multi-class plain text.",
		"StartDocumentClassificationJob runs the job inside the request with a TRAINED classifier of the Region (ResourceNotFoundException when it does not exist, ResourceUnavailableException when it is IN_ERROR): every object whose key starts with InputDataConfig.S3Uri is one document (ONE_DOC_PER_FILE, also when InputFormat is omitted) or one document per line (ONE_DOC_PER_LINE, zero-based Line numbers), at most 100 objects, 1 MiB and 10000 documents (simulator limits). The output is one object <OutputDataConfig.S3Uri>/<account>-CLN-<JobId>/output/output.tar.gz holding predictions.jsonl with one JSON line per document (File is the object's base name, Classes the top three labels with their naive Bayes posterior as Score); the path layout and the archive member name are the simulator's choice, not verified. The job is COMPLETED, with OutputDataConfig.S3Uri naming that object, or FAILED with Message and no object written; SUBMITTED, IN_PROGRESS, STOP_REQUESTED and STOPPED never occur. The model and the input are read in a read-only snapshot and the documents classified outside any transaction; the write transaction checks the token, Region limit and classifier again (a classifier deleted or re-created meanwhile is ResourceNotFoundException) and then writes the output and the job.",
		"S3 access uses only DataAccessRoleArn, which must be a role of this account that trusts comprehend.amazonaws.com and whose identity policy allows s3:ListBucket on the bucket, s3:GetObject on each input object and s3:PutObject on the output, as the Comprehend guide's role-based permissions for asynchronous operations describe; the bucket must be in the request's Region. A denied or missing role, bucket or object leaves the classifier IN_ERROR or the job FAILED. Bucket policies and KMS are not evaluated.",
		"IAM: CreateDocumentClassifier checks comprehend:CreateDocumentClassifier on the classifier ARN, iam:PassRole on DataAccessRoleArn and, when Tags are given, comprehend:TagResource; StartDocumentClassificationJob checks iam:PassRole, comprehend:StartDocumentClassificationJob on the new job ARN and on the classifier ARN, and comprehend:TagResource when Tags are given; Describe and Delete use the classifier or job ARN and the list operations *. Authorization precedes every lookup. A ClientRequestToken replayed within 24 hours with the same parameters returns the first result; with other parameters it is InvalidRequestException (the real error is not documented).",
		"Tag keys that start with aws: (in any letter case) are refused with InvalidRequestException on CreateFlywheel, CreateDocumentClassifier, StartDocumentClassificationJob and TagResource, because the Comprehend tagging guide reserves the prefix; UntagResource still removes such keys so that tags stored by earlier releases stay removable. At most 50 tags per resource.",
		"DeleteDocumentClassifier removes the classifier and its model at once instead of passing through DELETING; jobs keep naming it. Jobs are kept for 90 days after SubmitTime (simulator retention), at most 1000 per Region (InvalidRequestException beyond). The list operations take one Filter member at a time (InvalidFilterException otherwise), list oldest first or newest first for SubmitTimeAfter, 100 per page by default (documented) and at most 500, with a NextToken bound to the operation, Region and filter. ListDocumentClassifierSummaries groups versions by classifier name.",
		"Detection, real-time classification, every other analysis job, entity recognizers (which train), endpoints, datasets, flywheel iterations, model import and resource policies return UnknownOperationException with HTTP 501.",
	},
}

// flywheelCreate starts flywheels only from a task configuration, because
// no trained model exists to become the active model.
func flywheelCreate(input map[string]any) error {
	if err := noActiveModel(input); err != nil {
		return err
	}
	if err := comprehendReservedTags(input); err != nil {
		return err
	}
	task, _ := input["TaskConfig"].(map[string]any)
	modelType, _ := input["ModelType"].(string)
	_, classification := task["DocumentClassificationConfig"]
	_, recognition := task["EntityRecognitionConfig"]
	if task == nil || classification != (modelType == "DOCUMENT_CLASSIFIER") || recognition != (modelType == "ENTITY_RECOGNIZER") {
		return Failure("InvalidRequestException", "A new flywheel needs ModelType and a TaskConfig holding exactly that model type's configuration.")
	}
	return nil
}

// noActiveModel refuses active model ARNs: simulator flywheels manage no model.
func noActiveModel(input map[string]any) error {
	if _, ok := input["ActiveModelArn"]; ok {
		return Failure("InvalidRequestException", "Flywheels in the simulator manage no model, so ActiveModelArn cannot be set.")
	}
	return nil
}

var kendra = &Service{
	Model: "kendra", Title: "Amazon Kendra", IAMPrefix: "kendra", Issues: []int{174},
	Resources: []*Resource{
		{Kind: "index", Shape: "DescribeIndexResponse", Summary: "IndexConfigurationSummary", ID: "uuid",
			ARN:        "arn:{partition}:kendra:{region}:{account}:index/{id}",
			NameMember: "Name", IDMember: "Id", Limit: 5, Cascade: true, TagOnCreate: "TagResource",
			Generate: map[string]any{"Edition": "ENTERPRISE_EDITION", "UserContextPolicy": "ATTRIBUTE_FILTER", "Status": "ACTIVE",
				"CreatedAt": "$now", "UpdatedAt": "$now", "CapacityUnits": map[string]any{"StorageCapacityUnits": 0, "QueryCapacityUnits": 0},
				"IndexStatistics": map[string]any{"FaqStatistics": map[string]any{"IndexedQuestionAnswersCount": 0},
					"TextDocumentStatistics": map[string]any{"IndexedTextDocumentsCount": 0, "IndexedTextBytes": 0}}}},
		{Kind: "dataSource", Shape: "DescribeDataSourceResponse", Summary: "DataSourceSummary", Parent: "index", ParentMember: "IndexId", ID: "uuid",
			ARN:        "arn:{partition}:kendra:{region}:{account}:index/{parent}/data-source/{id}",
			NameMember: "Name", IDMember: "Id", Limit: 50, TagOnCreate: "TagResource",
			Generate: map[string]any{"IndexId": "$parentId", "Status": "ACTIVE", "CreatedAt": "$now", "UpdatedAt": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateIndex", Kind: Create, Resource: "index"},
		{Name: "DescribeIndex", Kind: Read, Resource: "index", Lookup: "Id", Handle: kendraOperation},
		{Name: "ListIndices", Kind: List, Resource: "index"},
		{Name: "UpdateIndex", Kind: Update, Resource: "index", Lookup: "Id", Touch: []string{"UpdatedAt"},
			Fields: []string{"Name", "RoleArn", "Description", "UserTokenConfigurations", "UserContextPolicy", "UserGroupResolutionConfiguration"}},
		{Name: "DeleteIndex", Kind: Delete, Resource: "index", Lookup: "Id"},
		{Name: "CreateDataSource", Kind: Create, Resource: "dataSource", Parent: "IndexId", Check: kendraDataSource},
		{Name: "DescribeDataSource", Kind: Read, Resource: "dataSource", Parent: "IndexId", Lookup: "Id"},
		{Name: "ListDataSources", Kind: List, Resource: "dataSource", Parent: "IndexId"},
		{Name: "UpdateDataSource", Kind: Update, Resource: "dataSource", Parent: "IndexId", Lookup: "Id", Touch: []string{"UpdatedAt"},
			Fields: []string{"Name", "Configuration", "VpcConfiguration", "Description", "Schedule", "RoleArn", "LanguageCode", "CustomDocumentEnrichmentConfiguration"}},
		{Name: "DeleteDataSource", Kind: Delete, Resource: "dataSource", Parent: "IndexId", Lookup: "Id"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceARN"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceARN"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceARN"},
		{Name: "BatchPutDocument", Kind: Native, Handle: kendraOperation},
		{Name: "BatchDeleteDocument", Kind: Native, Handle: kendraOperation},
		{Name: "BatchGetDocumentStatus", Kind: Native, Handle: kendraOperation},
		{Name: "Query", Kind: Native, Handle: kendraOperation},
		{Name: "Retrieve", Kind: Native, Handle: kendraOperation},
	},
	Bounds: []string{
		"Indexes are stored configuration that is ACTIVE as soon as CreateIndex returns (AWS creates an index asynchronously; the simulator has no CREATING phase): no capacity is provisioned or billed, and the role, KMS key, token configurations and IAM Identity Center settings are stored without being used. DescribeIndex reports IndexStatistics.TextDocumentStatistics from the documents the index holds (count and UTF-8 bytes of their text); FAQ statistics stay 0. Index metadata field configurations are not reported and DocumentMetadataConfigurationUpdates and CapacityUnits updates are refused.",
		"Data sources are stored ACTIVE connector configuration: no repository, website, database or SaaS application is crawled, the schedule never runs and no enrichment Lambda function is invoked. CUSTOM data sources take no Configuration, RoleArn or Schedule; every other type needs Configuration and RoleArn. Deleting an index also deletes its data sources and its documents.",
		"BatchPutDocument stores inline documents in the index synchronously: each needs ContentType PLAIN_TEXT and a Blob of UTF-8 text with at least one letter or digit and no control characters other than tab, line feed and carriage return; Title and Id may not contain control characters either. A document with an existing Id replaces it. S3Path, Attributes, AccessControlList, HierarchicalAccessControlList, AccessControlConfigurationId, the request RoleArn and CustomDocumentEnrichmentConfiguration are refused with ValidationException, as are a repeated Id and any other content type; a refused batch stores nothing and FailedDocuments is always empty. The 256 KiB catalog request limit applies before the documented 5 MB per document. Simulator limits: an index holds at most 10000 documents and 16 MiB of text (ServiceQuotaExceededException), counted inside the write. BatchDeleteDocument removes the listed documents at once (an ID that is not stored is not reported) and refuses DataSourceSyncJobMetricTarget. BatchGetDocumentStatus reports INDEXED for a stored document and NOT_FOUND otherwise; it never reports PROCESSING, UPDATED, FAILED or UPDATE_FAILED, and refuses Attributes.",
		"Query and Retrieve need QueryText (at most 1000 characters, the documented quota) and use its first 30 words, lower-cased runs of letters and digits; no stop words are removed. Documents are ranked by the simulator's lexical BM25 score (k1 1.2, b 0.75), not by Kendra's semantic ranking, and ties keep ingestion order; only documents containing a query word match. Query returns DOCUMENT results of Format TEXT with the title and an excerpt of up to 100 words starting ten words before the first match, each at most 2048 characters, with STANDARD highlights whose offsets count Unicode code points; Retrieve returns passages of up to 200 consecutive words of one document and ranks the passages. ScoreConfidence is NOT_AVAILABLE, no FeedbackToken or DocumentURI is returned, and Query returns no ANSWER items; QueryResultTypeFilter QUESTION_ANSWER returns no results because no FAQ can be created and ANSWER is refused. PageNumber (default 1) and PageSize (default 10, at most 100 used) page the 100 best results, and TotalNumberOfResults counts them. AttributeFilter, Facets, RequestedDocumentAttributes, DocumentRelevanceOverrideConfigurations, SortingConfiguration(s), UserContext, VisitorId, SpellCorrectionConfiguration and CollapseConfiguration are refused with ValidationException. An index that is not ACTIVE answers ConflictException.",
		"IAM actions follow the service authorization reference: each document, query and index operation checks its own action on the index ARN before anything is read, CreateIndex, UpdateIndex, CreateDataSource and UpdateDataSource also check iam:PassRole on the RoleArn they carry (iam:PassedToService is not evaluated), and CreateIndex and CreateDataSource with tags also check TagResource on the new resource. AccessDeniedException is HTTP 400, as the Kendra API reference documents, and every other modeled client error is HTTP 400 too. AWS put Kendra into maintenance mode on 2026-06-30 and closed it to new customers on 2026-07-30; the simulator serves the API as documented for existing customers.",
		"FAQs, data source sync jobs, thesauri, query suggestions, featured results, access control configurations, principal mappings, experiences, feedback and the other unbound operations return UnknownOperationException with HTTP 501.",
	},
}

// kendraDataSource applies the documented split between custom data
// sources, which documents reach through the API, and connector types.
func kendraDataSource(input map[string]any) error {
	if input["Type"] == "CUSTOM" {
		return refuseMembers(input, "ValidationException", "custom data sources take no connector configuration.", "Configuration", "RoleArn", "Schedule")
	}
	_, configuration := input["Configuration"]
	_, role := input["RoleArn"]
	if !configuration || !role {
		return Failure("ValidationException", "Connector data sources need Configuration and RoleArn.")
	}
	return nil
}

var lexModels = &Service{
	Model: "lexv2-models", Title: "Amazon Lex Model Building V2", IAMPrefix: "lex", Issues: []int{175},
	Resources: []*Resource{
		{Kind: "bot", Shape: "DescribeBotResponse", Summary: "BotSummary", ID: "alnum:10",
			ARN:        "arn:{partition}:lex:{region}:{account}:bot/{id}",
			NameMember: "botName", IDMember: "botId", Unique: true, Limit: 100, Cascade: true, TagOnCreate: "TagResource",
			Generate: map[string]any{"botStatus": "Available", "botType": "Bot", "creationDateTime": "$now", "lastUpdatedDateTime": "$now"}},
		{Kind: "botLocale", Shape: "DescribeBotLocaleResponse", Summary: "BotLocaleSummary", Parent: "bot", ParentMember: "botId", ID: "name",
			ARN:        "arn:{partition}:lex:{region}:{account}:bot/{parent}/DRAFT/{name}",
			NameMember: "localeId", Unique: true, Limit: 30,
			Generate: map[string]any{"botId": "$parentId", "botVersion": "DRAFT", "botLocaleStatus": "NotBuilt", "creationDateTime": "$now", "lastUpdatedDateTime": "$now"}},
		{Kind: "botAlias", Shape: "DescribeBotAliasResponse", Summary: "BotAliasSummary", Parent: "bot", ParentMember: "botId", ID: "alnum:10",
			ARN:        "arn:{partition}:lex:{region}:{account}:bot-alias/{parent}/{id}",
			NameMember: "botAliasName", IDMember: "botAliasId", Unique: true, Limit: 100, TagOnCreate: "TagResource", CheckCreate: lexAliasTarget,
			Generate: map[string]any{"botId": "$parentId", "botAliasStatus": "Available", "creationDateTime": "$now", "lastUpdatedDateTime": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateBot", Kind: Create, Resource: "bot", Check: lexBot, Handle: lexCreateBot, Described: true},
		{Name: "DescribeBot", Kind: Read, Resource: "bot", Lookup: "botId"},
		{Name: "ListBots", Kind: List, Resource: "bot"},
		{Name: "UpdateBot", Kind: Update, Resource: "bot", Lookup: "botId", Check: lexBotUpdate, Touch: []string{"lastUpdatedDateTime"}, Handle: lexCreateBot, Described: true,
			Fields: []string{"botName", "description", "roleArn", "dataPrivacy", "idleSessionTTLInSeconds", "botType", "errorLogSettings"}},
		{Name: "DeleteBot", Kind: Delete, Resource: "bot", Lookup: "botId", Accept: []string{"skipResourceInUseCheck"}, Set: map[string]any{"botStatus": "Deleting"}, CheckInUse: lexBotInUse},
		{Name: "CreateBotLocale", Kind: Create, Resource: "botLocale", Parent: "botId", Accept: []string{"botVersion"}, Check: lexLocale, AuthorizeResource: lexOnBot},
		{Name: "DescribeBotLocale", Kind: Read, Resource: "botLocale", Parent: "botId", Lookup: "localeId", Accept: []string{"botVersion"}, Check: lexDraft, AuthorizeResource: lexOnBot},
		{Name: "ListBotLocales", Kind: List, Resource: "botLocale", Parent: "botId", Accept: []string{"botVersion"}, Check: lexDraft, AuthorizeResource: lexOnBot},
		{Name: "UpdateBotLocale", Kind: Update, Resource: "botLocale", Parent: "botId", Lookup: "localeId", Accept: []string{"botVersion"}, AuthorizeResource: lexOnBot,
			Touch: []string{"lastUpdatedDateTime"}, Fields: []string{"description", "nluIntentConfidenceThreshold", "voiceSettings", "unifiedSpeechSettings",
				"speechRecognitionSettings", "generativeAISettings", "speechDetectionSensitivity"}},
		{Name: "DeleteBotLocale", Kind: Delete, Resource: "botLocale", Parent: "botId", Lookup: "localeId", Accept: []string{"botVersion"}, Set: map[string]any{"botLocaleStatus": "Deleting"}, AuthorizeResource: lexOnBot},
		{Name: "BuildBotLocale", Kind: Native, Handle: lexBuildLocale},
		{Name: "CreateIntent", Kind: Native, Handle: lexElementOp, Check: lexIntentInput},
		{Name: "DescribeIntent", Kind: Native, Handle: lexElementOp},
		{Name: "ListIntents", Kind: Native, Handle: lexElementOp},
		{Name: "UpdateIntent", Kind: Native, Handle: lexElementOp, Check: lexIntentInput},
		{Name: "DeleteIntent", Kind: Native, Handle: lexElementOp},
		{Name: "CreateSlotType", Kind: Native, Handle: lexElementOp, Check: lexSlotTypeInput},
		{Name: "DescribeSlotType", Kind: Native, Handle: lexElementOp},
		{Name: "ListSlotTypes", Kind: Native, Handle: lexElementOp},
		{Name: "UpdateSlotType", Kind: Native, Handle: lexElementOp, Check: lexSlotTypeInput},
		{Name: "DeleteSlotType", Kind: Native, Handle: lexElementOp},
		{Name: "CreateSlot", Kind: Native, Handle: lexElementOp, Check: lexSlotInput},
		{Name: "DescribeSlot", Kind: Native, Handle: lexElementOp},
		{Name: "ListSlots", Kind: Native, Handle: lexElementOp},
		{Name: "UpdateSlot", Kind: Native, Handle: lexElementOp, Check: lexSlotInput},
		{Name: "DeleteSlot", Kind: Native, Handle: lexElementOp},
		{Name: "CreateBotVersion", Kind: Native, Handle: lexVersionOp},
		{Name: "DescribeBotVersion", Kind: Native, Handle: lexVersionOp},
		{Name: "ListBotVersions", Kind: Native, Handle: lexVersionOp},
		{Name: "DeleteBotVersion", Kind: Native, Handle: lexVersionOp},
		{Name: "CreateBotAlias", Kind: Create, Resource: "botAlias", Parent: "botId", Check: lexAliasInput},
		{Name: "DescribeBotAlias", Kind: Read, Resource: "botAlias", Parent: "botId", Lookup: "botAliasId", By: "id"},
		{Name: "ListBotAliases", Kind: List, Resource: "botAlias", Parent: "botId", AuthorizeParent: true},
		{Name: "UpdateBotAlias", Kind: Update, Resource: "botAlias", Parent: "botId", Lookup: "botAliasId", By: "id", Check: lexAliasUpdate, CheckUpdate: lexAliasUpdating,
			Touch: []string{"lastUpdatedDateTime"}, Fields: []string{"botAliasName", "description", "botVersion", "botAliasLocaleSettings", "sentimentAnalysisSettings"}},
		{Name: "DeleteBotAlias", Kind: Delete, Resource: "botAlias", Parent: "botId", Lookup: "botAliasId", By: "id", Accept: []string{"skipResourceInUseCheck"}, Set: map[string]any{"botAliasStatus": "Deleting"}},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceARN"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceARN"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceARN"},
	},
	Bounds: []string{
		"Bots are stored Available configuration with botTags: the role and error log settings are not used, and no TestBotAlias is created, so testBotAliasTags is refused (the CreateBot response repeats botTags in testBotAliasTags). Bot networks (botType BotNetwork and botMembers) are refused. CreateBot and UpdateBot check iam:PassRole on roleArn, and CreateBot checks lex:TagResource on the new bot when it carries botTags. Tag keys of botTags, alias tags and TagResource are checked only for the length of 1 to 128 the model gives; no aws: prefix or character rule is applied. After the operation's own action and before anything is read or changed, the further actions the service authorization reference lists are checked: lex:DescribeBotVersion on the bot for CreateBot, DescribeBot and UpdateBot; lex:DescribeBotAlias on every alias of the bot for DescribeBot, UpdateBot and DescribeBotVersion (a bot being created has none); lex:DeleteBotLocale, DeleteBotVersion, DeleteIntent, DeleteSlot, DeleteSlotType, DeleteBotChannel, DeleteCustomVocabulary and DeleteResourcePolicy on the bot and lex:DeleteBotAlias on every alias for DeleteBot; lex:DeleteIntent, DeleteSlot, DeleteSlotType and DeleteCustomVocabulary on the bot for DeleteBotLocale; lex:DeleteResourcePolicy on the alias for DeleteBotAlias. The channel, custom vocabulary and resource policy actions are checked although the simulator has none of those resources.",
		"UpdateBot replaces the bot settings, clearing an omitted description and error log settings. DeleteBot refuses a bot that has aliases with PreconditionFailedException (HTTP 412; the model text names ResourceInUseException, which the operation does not model, so the code is a simulator choice) unless skipResourceInUseCheck is true; an alias created after lex:DeleteBotAlias was checked makes it answer ConflictException. Deleting a bot also deletes its locales, aliases, intents, slot types, slots, builds, versions and sessions; ListBots refuses sortBy and filters.",
		"Bot locales are read and changed in the DRAFT version only; DescribeBotLocale and ListBotLocales report another version as missing. localeId must have the language_REGION form and is not checked against the locales Amazon Lex supports; localeName, intent and slot type counts are not reported. Locale, intent, slot type, slot, build and version operations are authorized on the bot ARN arn:aws:lex:region:account:bot/botId.",
		"Intents, custom slot types and slots exist in the DRAFT version of a locale and are created, read, listed (sortBy, filters with EQ or CO, maxResults 1 to 1000 with a default page of 100, which is a simulator choice, and nextToken), replaced by Update and deleted; their numbered-version copies are read only by the runtime (Describe and List of another version answer ResourceNotFoundException). Every locale also lists AMAZON.FallbackIntent with the simulator's identifier FALLBCKINT; it cannot be changed or deleted. The simulator keeps only what its dialog uses and refuses the rest with ValidationException: code hooks enabled, confirmation settings, contexts, Kendra, initial responses, QnA and Q in Connect settings, built-in parent intents and slot types other than AMAZON.Number, composite, external and Concatenation slot types, obfuscation, sub-slots, multiple values, and any prompt or response other than one message group with one plain-text message and no variations. A required slot needs a prompt. Missing bots, locales, intents, slots and slot types answer PreconditionFailedException (HTTP 412), and so does a slot type still used by a slot unless DeleteSlotType sets skipResourceInUseCheck to true, which deletes the type and keeps its slots, whose locale then fails to build; a duplicate name in the locale (or, for slots, the intent) ConflictException; names are compared case-sensitively. Deleting an intent deletes its slots; deleting a slot removes it from slotPriorities. Quotas from the Amazon Lex V2 Quotas page: 1,000 intents, 4,000 slots and 250 custom slot types per locale for en_US, en_GB and en_AU and 250, 2,000 and 100 for other locales (the fallback intent counts as one), 100 slots and 1,500 sample utterances of at most 500 characters per intent, 10,000 values and synonyms per slot type and 50,000 per locale, 500 characters per value (ServiceQuotaExceededException, HTTP 402).",
		"BuildBotLocale snapshots the DRAFT definition of a locale: the locale is Building for 3 seconds (a simulator choice), then Built, or Failed when a sample utterance names a slot its intent does not have or a slot uses a deleted slot type; a build while Building is ConflictException. Changes made after a build do not change the locale's status. CreateBotVersion copies, for each locale of botVersionLocaleSpecification, the last successful build of the DRAFT locale or the locale of an existing numbered version (PreconditionFailedException otherwise) together with the bot's settings; versions are numbered from 1 by one, never reuse a number, are Creating for 3 seconds and then Available, and at most 100 exist per bot (the Quotas page). ListBotVersions lists numbered versions only. DeleteBotVersion refuses a version an alias names unless skipResourceInUseCheck is true (PreconditionFailedException, a simulator choice of code).",
		"Bot aliases are created, read, listed, replaced by Update and deleted. botVersion must name an existing numbered version that holds every locale of botAliasLocaleSettings (PreconditionFailedException); locale settings take only enabled; conversation logs and sentiment detection are refused. Aliases are Available at once; CreateBotAlias checks lex:TagResource on the new alias when it carries tags. At most 100 aliases exist per bot, a simulator choice (the Quotas page lists none).",
		"Custom vocabularies, imports, exports, replicas, resource policies, recommendations, resource generation, test sets, analytics, built-in intent and slot type lists and every other official operation return UnknownOperationException with HTTP 501.",
	},
}

// lexOnBot authorizes a locale operation on its bot, the resource the
// service authorization reference lists for the locale operations.
func lexOnBot(q *request, _ string) string {
	bot, _ := q.input["botId"].(string)
	return q.lexBotARN(bot)
}

// lexBot refuses bot networks, whose members are other bots and versions
// that the simulator does not model.
func lexBot(input map[string]any) error {
	if input["botType"] == "BotNetwork" {
		return Failure("ValidationException", "Bot networks are not supported by the simulator.")
	}
	return refuseMembers(input, "ValidationException", "bot networks are not supported by the simulator.", "botMembers")
}

// lexBotUpdate applies the bot rules; the official update replaces the bot
// settings, so an omitted description and error log settings are cleared.
func lexBotUpdate(input map[string]any) error {
	if err := lexBot(input); err != nil {
		return err
	}
	replaceOmitted(input, "description", "errorLogSettings")
	return nil
}

var lexLocaleID = regexp.MustCompile(`^[a-z]{2,3}_[A-Z0-9]{2,3}$`)

// lexLocale requires the language_REGION locale identifier form.
func lexLocale(input map[string]any) error {
	if locale, _ := input["localeId"].(string); !lexLocaleID.MatchString(locale) {
		return Failure("ValidationException", "localeId must have the language_REGION form, for example en_US.")
	}
	return nil
}

// lexDraft reports numbered bot versions as missing: CreateBotVersion is
// not implemented, so only the DRAFT version exists.
func lexDraft(input map[string]any) error {
	if input["botVersion"] != "DRAFT" {
		return Failure("ResourceNotFoundException", "Only the DRAFT bot version exists in the simulator.")
	}
	return nil
}

var polly = &Service{
	Model: "polly", Title: "Amazon Polly", IAMPrefix: "polly", Issues: []int{180},
	Ops: []Op{
		{Name: "PutLexicon", Kind: Native, Handle: pollyLexicon},
		{Name: "GetLexicon", Kind: Native, Handle: pollyLexicon},
		{Name: "ListLexicons", Kind: Native, Handle: pollyLexicon},
		{Name: "DeleteLexicon", Kind: Native, Handle: pollyLexicon},
		{Name: "DescribeVoices", Kind: Native, Handle: pollyVoices},
	},
	Bounds: []string{
		"The simulator has no speech engine and fakes none: SynthesizeSpeech, StartSpeechSynthesisTask, GetSpeechSynthesisTask and ListSpeechSynthesisTasks return UnknownOperationException with HTTP 501. No audio is produced, no speech synthesis task exists or can be reported completed and nothing is written to S3.",
		"DescribeVoices is reference data and no listed voice can speak here: the 100 voices of the pinned model with the language, gender and engines that the Amazon Polly Developer Guide lists, in one page ordered by ID. Engines follow the guide's Region lists, so generative is absent in eu-west-1 and long-form is present only in us-east-1. Newer voices of the guide that the pinned model does not know are left out, LanguageName follows the form of the sample responses AWS publishes (US English, British English); most of the names are not verified against the real service, and AdditionalLanguageCodes is given only for Aditi and Kajal, the bilingual voices whose second language the guide names.",
		"Lexicons are stored PLS documents per Region, replaced by a PutLexicon of the same name and never applied to any speech. PutLexicon accepts a W3C PLS 1.0 document whose lexicon element has version 1.0, an ipa or x-sampa alphabet and an xml:lang that is one of the 42 pinned language codes or the bare code en, with at most 40,000 characters, at most 100 phoneme or alias characters per entry, and a grapheme and a phoneme or alias in every lexeme; at most 100 lexicons per Region.",
		"GetLexicon and ListLexicons report Alphabet, LanguageCode, LexemesCount (lexeme elements) and Size (characters) derived from the stored document. ListLexicons returns one page ordered by name and refuses any NextToken. Tags, PutLexicon tag arguments and the operations newer than the pinned model are not implemented.",
	},
}

var rekognition = &Service{
	Model: "rekognition", Title: "Amazon Rekognition", IAMPrefix: "rekognition", Issues: []int{181},
	Resources: []*Resource{
		// Create requests are the only official shapes that carry the
		// caller-chosen collection ID and project name.
		{Kind: "collection", Shape: "CreateCollectionRequest", ID: "name",
			ARN:       "arn:{partition}:rekognition:{region}:{account}:collection/{name}",
			ARNMember: "CollectionArn", NameMember: "CollectionId", Unique: true, Limit: 100, Cascade: true,
			Generate: map[string]any{"CollectionARN": "$arn", "FaceModelVersion": rekFaceModel, "FaceCount": 0, "UserCount": 0, "CreationTimestamp": "$now", "StatusCode": 200}},
		{Kind: "project", Shape: "CreateProjectRequest", Summary: "ProjectDescription", ID: "name",
			ARN:       "arn:{partition}:rekognition:{region}:{account}:project/{name}/1",
			ARNMember: "ProjectArn", NameMember: "ProjectName", Unique: true, Limit: 100,
			Generate: map[string]any{"Feature": "CUSTOM_LABELS", "Status": "CREATED", "CreationTimestamp": "$now", "Datasets": []any{}}},
		// IndexFaces stores the faces; every face operation is authorized on the
		// collection, and the face ARN is only the identity of the row.
		{Kind: "face", Shape: "Face", ID: "uuid", Parent: "collection",
			ARN:      "arn:{partition}:rekognition:{region}:{account}:collection/{parent}/face/{id}",
			IDMember: "FaceId", Limit: rekCollectionFaces},
	},
	Ops: []Op{
		{Name: "CreateCollection", Kind: Create, Resource: "collection"},
		{Name: "DescribeCollection", Kind: Read, Resource: "collection", Lookup: "CollectionId"},
		{Name: "DeleteCollection", Kind: Delete, Resource: "collection", Lookup: "CollectionId", Set: map[string]any{"StatusCode": 200}},
		{Name: "ListCollections", Kind: List, Resource: "collection", ListValue: "CollectionId", ListRequiresWildcard: true, Handle: rekListCollections, Described: true},
		{Name: "IndexFaces", Kind: Native, Handle: rekIndexFaces, BodyLimit: rekImageBody},
		{Name: "ListFaces", Kind: List, Resource: "face", Parent: "CollectionId", AuthorizeParent: true, Keep: rekFaceListed, Accept: []string{"FaceIds"}, Handle: rekListFaces, Described: true},
		{Name: "DeleteFaces", Kind: Native, Handle: rekDeleteFaces},
		{Name: "SearchFaces", Kind: Native, Handle: rekSearchFaces},
		{Name: "SearchFacesByImage", Kind: Native, Handle: rekSearchFacesByImage, BodyLimit: rekImageBody},
		{Name: "CompareFaces", Kind: Native, Handle: rekCompareFaces, BodyLimit: 2 * rekImageBody},
		{Name: "DetectFaces", Kind: Native, Handle: rekDetectFaces, BodyLimit: rekImageBody},
		{Name: "DetectLabels", Kind: Native, Handle: rekDetectLabels, BodyLimit: rekImageBody},
		{Name: "StartFaceSearch", Kind: Native, Handle: rekStartFaceSearch},
		{Name: "GetFaceSearch", Kind: Native, Handle: rekGetFaceSearch},
		{Name: "CreateProject", Kind: Create, Resource: "project", Check: rekognitionProject},
		{Name: "DescribeProjects", Kind: List, Resource: "project", Names: "ProjectNames"},
		{Name: "DeleteProject", Kind: Delete, Resource: "project", Lookup: "ProjectArn", Set: map[string]any{"Status": "DELETING"}},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn", Check: rekFaceTags},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn", Check: rekFaceTags},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn", Check: rekFaceTags},
	},
	Bounds: []string{
		"The simulator has no face, label or person model and recognizes nothing. DetectLabels with IMAGE_PROPERTIES is computed from the pixels of a PNG or JPEG image with the simulator's own arithmetic, for at most 8388608 pixels; SimplifiedColor, Foreground and Background are left out. GENERAL_LABELS and every face operation answer only for files whose SHA-256 the operator declared with synthetic data through POST /_simulator/v1/rekognition/media; any other file is refused with InvalidParameterException, never answered as empty.",
		"IndexFaces stores declared faces, at most 1000 in a collection; FaceCount counts them and DeleteCollection deletes them. Similarity is 100 times the cosine of the declared vectors, 0 when it is negative. QualityFilter accepts only NONE and AUTO, which filter nothing. S3Object.Version is refused. ListFaces and ListCollections return at most 100 items a page. No user is created or associated, so UserCount stays 0 and ListFaces refuses UserId.",
		"StartFaceSearch searches the declared persons of a video in the local S3 store, which is never decoded. The job is SUCCEEDED, or FAILED above 500 face matches, when the request returns; results are kept 7 days and for the newest 50 jobs. NotificationChannel is refused.",
		"Projects are stored CREATED with no datasets and no project versions, so no Custom Labels or adapter model is ever trained, started or run; AutoUpdate is accepted only for CONTENT_MODERATION. Project ARNs end in the fixed number 1 instead of a creation timestamp, so re-creating a deleted project name reuses its ARN. DescribeProjects refuses Features.",
		"Every other operation returns UnknownOperationException with HTTP 501: moderation, text, celebrities, protective equipment, users, the other video analyses, Face Liveness, datasets, project versions and project policies, and also stream processors and media analysis jobs, which AWS closed to new customers on April 30, 2026.",
	},
}

// rekognitionProject applies the documented rule that automatic updates
// apply only to content moderation adapter projects.
func rekognitionProject(input map[string]any) error {
	if _, ok := input["AutoUpdate"]; ok && input["Feature"] != "CONTENT_MODERATION" {
		return Failure("InvalidParameterException", "AutoUpdate applies only to CONTENT_MODERATION projects.")
	}
	return nil
}

var transcribe = &Service{
	Model: "transcribe", Title: "Amazon Transcribe", IAMPrefix: "transcribe", Issues: []int{184},
	Resources: []*Resource{
		// The create requests are the only official shapes holding the
		// stored phrases and words, which the official reads never return.
		{Kind: "vocabulary", Shape: "CreateVocabularyRequest", Summary: "VocabularyInfo", ID: "name",
			ARN:        "arn:{partition}:transcribe:{region}:{account}:vocabulary/{name}",
			NameMember: "VocabularyName", Unique: true, Limit: 100,
			Generate: map[string]any{"VocabularyState": "READY", "LastModifiedTime": "$now"}},
		{Kind: "vocabularyFilter", Shape: "CreateVocabularyFilterRequest", Summary: "VocabularyFilterInfo", ID: "name",
			ARN:        "arn:{partition}:transcribe:{region}:{account}:vocabulary-filter/{name}",
			NameMember: "VocabularyFilterName", Unique: true, Limit: 100,
			Generate: map[string]any{"LastModifiedTime": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateVocabulary", Kind: Create, Resource: "vocabulary", Check: inlineEntries("Phrases")},
		{Name: "GetVocabulary", Kind: Read, Resource: "vocabulary", Lookup: "VocabularyName"},
		{Name: "ListVocabularies", Kind: List, Resource: "vocabulary", Filters: map[string]string{"StateEquals": "VocabularyState"}},
		{Name: "UpdateVocabulary", Kind: Update, Resource: "vocabulary", Lookup: "VocabularyName", Check: inlineEntries("Phrases"),
			Fields: []string{"LanguageCode", "Phrases"}, Touch: []string{"LastModifiedTime"}},
		{Name: "DeleteVocabulary", Kind: Delete, Resource: "vocabulary", Lookup: "VocabularyName"},
		{Name: "CreateVocabularyFilter", Kind: Create, Resource: "vocabularyFilter", Check: inlineEntries("Words")},
		{Name: "GetVocabularyFilter", Kind: Read, Resource: "vocabularyFilter", Lookup: "VocabularyFilterName"},
		{Name: "ListVocabularyFilters", Kind: List, Resource: "vocabularyFilter"},
		{Name: "UpdateVocabularyFilter", Kind: Update, Resource: "vocabularyFilter", Lookup: "VocabularyFilterName", Check: inlineEntries("Words"),
			Fields: []string{"Words"}, Touch: []string{"LastModifiedTime"}},
		{Name: "DeleteVocabularyFilter", Kind: Delete, Resource: "vocabularyFilter", Lookup: "VocabularyFilterName"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Custom vocabularies and vocabulary filters store inline Phrases and Words that are never applied to audio; vocabularies are READY at once instead of passing through PENDING, and no DownloadUri is returned.",
		"VocabularyFileUri, VocabularyFilterFileUri and DataAccessRoleArn are refused because the simulator reads no file from Amazon S3. ListVocabularies filters only by StateEquals; NameContains is refused.",
		"Transcription, medical, call analytics and Medical Scribe jobs, medical vocabularies (which need a file), custom language models (which train) and call analytics categories return UnknownOperationException with HTTP 501.",
	},
}

// inlineEntries requires the inline list member and refuses entries that
// would be read from Amazon S3.
func inlineEntries(member string) func(map[string]any) error {
	return func(input map[string]any) error {
		if err := refuseMembers(input, "BadRequestException", "the simulator reads no file from Amazon S3.", "VocabularyFileUri", "VocabularyFilterFileUri", "DataAccessRoleArn"); err != nil {
			return err
		}
		if _, ok := input[member]; !ok {
			return Failure("BadRequestException", member+" is required because files from Amazon S3 are not read by the simulator.")
		}
		return nil
	}
}

var translate = &Service{
	Model: "translate", Title: "Amazon Translate", IAMPrefix: "translate", Issues: []int{185},
	Resources: []*Resource{
		{Kind: "terminology", Shape: "TerminologyProperties", ID: "name",
			ARN:       "arn:{partition}:translate:{region}:{account}:terminology/{name}/LATEST",
			ARNMember: "Arn", NameMember: "Name", Unique: true, Limit: 100,
			Generate: map[string]any{"CreatedAt": "$now"}},
		{Kind: "parallelData", Shape: "ParallelDataProperties", ID: "name",
			ARN:       "arn:{partition}:translate:{region}:{account}:parallel-data/{name}",
			ARNMember: "Arn", NameMember: "Name", Unique: true, Limit: 100,
			Generate: map[string]any{"Status": "CREATING", "CreatedAt": "$now", "LastUpdatedAt": "$now"}},
	},
	Ops: []Op{
		{Name: "ImportTerminology", Kind: Put, Resource: "terminology", Lookup: "Name", Check: terminologyFile, Touch: []string{"LastUpdatedAt"}},
		{Name: "GetTerminology", Kind: Read, Resource: "terminology", Lookup: "Name", Accept: []string{"TerminologyDataFormat"}},
		{Name: "ListTerminologies", Kind: List, Resource: "terminology"},
		{Name: "DeleteTerminology", Kind: Delete, Resource: "terminology", Lookup: "Name"},
		{Name: "CreateParallelData", Kind: Create, Resource: "parallelData", Check: parallelDataSource},
		{Name: "GetParallelData", Kind: Read, Resource: "parallelData", Lookup: "Name"},
		{Name: "ListParallelData", Kind: List, Resource: "parallelData"},
		{Name: "DeleteParallelData", Kind: Delete, Resource: "parallelData", Lookup: "Name", Set: map[string]any{"Status": "DELETING"}},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"ImportTerminology reads the inline CSV or TSV file (UNI directionality only; TMX and MULTI are refused): the header row names the source and target languages and each further row is one term. Only the derived properties are stored, so GetTerminology returns no TerminologyDataLocation, and re-importing replaces only the supplied properties. Terms are never applied to a translation.",
		"Parallel data stays CREATING: the ParallelDataConfig S3 file is never read, so no record is imported and no language codes or counts are reported; UpdateParallelData returns UnknownOperationException with HTTP 501.",
		"TranslateText, TranslateDocument, batch translation jobs and ListLanguages return UnknownOperationException with HTTP 501.",
	},
}

var translateLanguage = regexp.MustCompile(`^[a-z]{2,3}(-[A-Za-z]{2,4})?$`)

// terminologyFile derives the official terminology properties from the
// inline file and stores them instead of the file itself.
func terminologyFile(input map[string]any) error {
	data, _ := input["TerminologyData"].(map[string]any)
	file, _ := data["File"].([]byte)
	format, _ := data["Format"].(string)
	if format == "TMX" || data["Directionality"] == "MULTI" {
		return Failure("InvalidParameterValueException", "The simulator imports only UNI-directional CSV or TSV terminology files.")
	}
	reader := csv.NewReader(strings.NewReader(string(file)))
	if format == "TSV" {
		reader.Comma = '\t'
	}
	rows, err := reader.ReadAll()
	if err != nil || len(rows) < 2 || len(rows[0]) < 2 {
		return Failure("InvalidParameterValueException", "The terminology file needs a header row of language codes and at least one term row.")
	}
	targets := []any{}
	for i, code := range rows[0] {
		if !translateLanguage.MatchString(strings.TrimSpace(code)) {
			return Failure("InvalidParameterValueException", "The terminology header must list language codes.")
		}
		if i > 0 {
			targets = append(targets, strings.TrimSpace(code))
		}
	}
	delete(input, "TerminologyData")
	delete(input, "MergeStrategy")
	input["SourceLanguageCode"] = strings.TrimSpace(rows[0][0])
	input["TargetLanguageCodes"] = targets
	input["TermCount"] = int64(len(rows) - 1)
	input["SkippedTermCount"] = int64(0)
	input["SizeBytes"] = int64(len(file))
	input["Format"] = format
	input["Directionality"] = "UNI"
	return nil
}

// parallelDataSource requires the S3 location and format of the file,
// which the simulator records without reading.
func parallelDataSource(input map[string]any) error {
	config, _ := input["ParallelDataConfig"].(map[string]any)
	if _, uri := config["S3Uri"]; !uri || config["Format"] == nil {
		return Failure("InvalidParameterValueException", "ParallelDataConfig needs S3Uri and Format.")
	}
	return nil
}

var textract = &Service{
	Model: "textract", Title: "Amazon Textract", IAMPrefix: "textract", Issues: []int{183},
	Resources: []*Resource{
		{Kind: "adapter", Shape: "GetAdapterResponse", Summary: "AdapterOverview", ID: "hex:12",
			ARN:        "arn:{partition}:textract:{region}:{account}:/adapters/{id}",
			NameMember: "AdapterName", IDMember: "AdapterId", Limit: 100,
			Generate: map[string]any{"CreationTime": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateAdapter", Kind: Create, Resource: "adapter"},
		{Name: "GetAdapter", Kind: Read, Resource: "adapter", Lookup: "AdapterId"},
		{Name: "ListAdapters", Kind: List, Resource: "adapter"},
		{Name: "UpdateAdapter", Kind: Update, Resource: "adapter", Lookup: "AdapterId", Fields: []string{"Description", "AdapterName", "AutoUpdate"}},
		{Name: "DeleteAdapter", Kind: Delete, Resource: "adapter", Lookup: "AdapterId"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceARN"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceARN"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceARN"},
	},
	Bounds: []string{
		"Adapters are stored configuration with no adapter versions: nothing is trained, evaluated or applied to a document, so CreateAdapterVersion and the other adapter version operations return UnknownOperationException with HTTP 501.",
		"Document text detection, analysis, expense, identity and lending operations and their asynchronous jobs return UnknownOperationException with HTTP 501. ListAdapters refuses creation time filters.",
	},
}

var sageMaker = &Service{
	Model: "sagemaker", Title: "Amazon SageMaker", IAMPrefix: "sagemaker", Issues: []int{59, 161, 182},
	Resources: []*Resource{
		{Kind: "humanTaskUi", Shape: "DescribeHumanTaskUiResponse", Summary: "HumanTaskUiSummary", ID: "name",
			ARN:       "arn:{partition}:sagemaker:{region}:{account}:human-task-ui/{name}",
			ARNMember: "HumanTaskUiArn", NameMember: "HumanTaskUiName", Unique: true, Limit: 100,
			Generate: map[string]any{"HumanTaskUiStatus": "Active", "CreationTime": "$now"}, TagOnCreate: "AddTags"},
		{Kind: "flowDefinition", Shape: "DescribeFlowDefinitionResponse", Summary: "FlowDefinitionSummary", ID: "name",
			ARN:       "arn:{partition}:sagemaker:{region}:{account}:flow-definition/{name}",
			ARNMember: "FlowDefinitionArn", NameMember: "FlowDefinitionName", Unique: true, Limit: 100,
			Generate: map[string]any{"FlowDefinitionStatus": "Active", "CreationTime": "$now"}, TagOnCreate: "AddTags"},
		{Kind: "experiment", Shape: "DescribeExperimentResponse", Summary: "ExperimentSummary", ID: "name",
			ARN:       "arn:{partition}:sagemaker:{region}:{account}:experiment/{name}",
			ARNMember: "ExperimentArn", NameMember: "ExperimentName", Unique: true, Limit: 100,
			Generate: map[string]any{"CreationTime": "$now", "LastModifiedTime": "$now"}},
		{Kind: "notebookInstanceLifecycleConfig", Shape: "DescribeNotebookInstanceLifecycleConfigOutput", Summary: "NotebookInstanceLifecycleConfigSummary", ID: "name",
			ARN:       "arn:{partition}:sagemaker:{region}:{account}:notebook-instance-lifecycle-config/{name}",
			ARNMember: "NotebookInstanceLifecycleConfigArn", NameMember: "NotebookInstanceLifecycleConfigName", Unique: true, Limit: 100,
			Generate: map[string]any{"CreationTime": "$now", "LastModifiedTime": "$now"}},
		{Kind: "codeRepository", Shape: "DescribeCodeRepositoryOutput", Summary: "CodeRepositorySummary", ID: "name",
			ARN:       "arn:{partition}:sagemaker:{region}:{account}:code-repository/{name}",
			ARNMember: "CodeRepositoryArn", NameMember: "CodeRepositoryName", Unique: true, Limit: 100,
			Generate: map[string]any{"CreationTime": "$now", "LastModifiedTime": "$now"}},
		{Kind: "project", Shape: "DescribeProjectOutput", Summary: "ProjectSummary", ID: "alnum:12:p-",
			ARN:       "arn:{partition}:sagemaker:{region}:{account}:project/{name}",
			ARNMember: "ProjectArn", NameMember: "ProjectName", IDMember: "ProjectId", Unique: true, Limit: 500,
			Generate: map[string]any{"ProjectStatus": "CreateCompleted", "CreationTime": "$now", "LastModifiedTime": "$now"}},
		{Kind: "domain", Shape: "DescribeDomainResponse", Summary: "DomainDetails", ID: "alnum:12:d-",
			ARN:       "arn:{partition}:sagemaker:{region}:{account}:domain/{id}",
			ARNMember: "DomainArn", NameMember: "DomainName", IDMember: "DomainId", Limit: 10,
			Generate: map[string]any{"Status": "InService", "AppNetworkAccessType": "PublicInternetOnly", "TagPropagation": "DISABLED", "CreationTime": "$now", "LastModifiedTime": "$now"}},
		{Kind: "trainingJob", Shape: "DescribeTrainingJobResponse", Summary: "TrainingJobSummary", ID: "name",
			ARN:       "arn:{partition}:sagemaker:{region}:{account}:training-job/{name}",
			ARNMember: "TrainingJobArn", NameMember: "TrainingJobName", Limit: 100, TagOnCreate: "AddTags",
			CheckCreate: sageMakerNew("ResourceInUse", "AlgorithmSpecification.TrainingImage"),
			Generate:    map[string]any{"TrainingJobStatus": "InProgress", "CreationTime": "$now"}},
		{Kind: "model", Shape: "DescribeModelOutput", Summary: "ModelSummary", ID: "name",
			ARN:       "arn:{partition}:sagemaker:{region}:{account}:model/{name}",
			ARNMember: "ModelArn", NameMember: "ModelName", Limit: 100, TagOnCreate: "AddTags",
			CheckCreate: sageMakerNew("ValidationException", "PrimaryContainer.Image"),
			Generate:    map[string]any{"CreationTime": "$now"}},
		{Kind: "endpointConfig", Shape: "DescribeEndpointConfigOutput", Summary: "EndpointConfigSummary", ID: "name",
			ARN:       "arn:{partition}:sagemaker:{region}:{account}:endpoint-config/{name}",
			ARNMember: "EndpointConfigArn", NameMember: "EndpointConfigName", Limit: 100, TagOnCreate: "AddTags",
			CheckCreate: sageMakerNew("ValidationException", ""), RefIDs: map[string]string{"ProductionVariants[].ModelName": "model"},
			Generate: map[string]any{"CreationTime": "$now"}},
		{Kind: "endpoint", Shape: "DescribeEndpointOutput", Summary: "EndpointSummary", ID: "name",
			ARN:       "arn:{partition}:sagemaker:{region}:{account}:endpoint/{name}",
			ARNMember: "EndpointArn", NameMember: "EndpointName", Limit: 100, TagOnCreate: "AddTags",
			CheckCreate: sageMakerNew("ValidationException", ""), RefIDs: map[string]string{"EndpointConfigName": "endpointConfig"},
			Generate: map[string]any{"EndpointStatus": "Creating", "CreationTime": "$now", "LastModifiedTime": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateHumanTaskUi", Kind: Create, Resource: "humanTaskUi", Check: humanTaskTemplate},
		{Name: "DescribeHumanTaskUi", Kind: Read, Resource: "humanTaskUi", Lookup: "HumanTaskUiName"},
		{Name: "ListHumanTaskUis", Kind: List, Resource: "humanTaskUi"},
		{Name: "DeleteHumanTaskUi", Kind: Delete, Resource: "humanTaskUi", Lookup: "HumanTaskUiName"},
		{Name: "CreateFlowDefinition", Kind: Create, Resource: "flowDefinition", Check: flowDefinitionSource},
		{Name: "DescribeFlowDefinition", Kind: Read, Resource: "flowDefinition", Lookup: "FlowDefinitionName"},
		{Name: "ListFlowDefinitions", Kind: List, Resource: "flowDefinition"},
		{Name: "DeleteFlowDefinition", Kind: Delete, Resource: "flowDefinition", Lookup: "FlowDefinitionName"},
		{Name: "CreateExperiment", Kind: Create, Resource: "experiment", Check: lowercaseName("ExperimentName")},
		{Name: "DescribeExperiment", Kind: Read, Resource: "experiment", Lookup: "ExperimentName"},
		{Name: "ListExperiments", Kind: List, Resource: "experiment"},
		{Name: "UpdateExperiment", Kind: Update, Resource: "experiment", Lookup: "ExperimentName", Fields: []string{"DisplayName", "Description"}, Touch: []string{"LastModifiedTime"}},
		{Name: "DeleteExperiment", Kind: Delete, Resource: "experiment", Lookup: "ExperimentName"},
		{Name: "CreateNotebookInstanceLifecycleConfig", Kind: Create, Resource: "notebookInstanceLifecycleConfig", Check: lifecycleScripts},
		{Name: "DescribeNotebookInstanceLifecycleConfig", Kind: Read, Resource: "notebookInstanceLifecycleConfig", Lookup: "NotebookInstanceLifecycleConfigName"},
		{Name: "ListNotebookInstanceLifecycleConfigs", Kind: List, Resource: "notebookInstanceLifecycleConfig"},
		{Name: "UpdateNotebookInstanceLifecycleConfig", Kind: Update, Resource: "notebookInstanceLifecycleConfig", Lookup: "NotebookInstanceLifecycleConfigName",
			Check: lifecycleScripts, Fields: []string{"OnCreate", "OnStart"}, Touch: []string{"LastModifiedTime"}},
		{Name: "DeleteNotebookInstanceLifecycleConfig", Kind: Delete, Resource: "notebookInstanceLifecycleConfig", Lookup: "NotebookInstanceLifecycleConfigName"},
		{Name: "CreateCodeRepository", Kind: Create, Resource: "codeRepository", Check: lowercaseName("CodeRepositoryName")},
		{Name: "DescribeCodeRepository", Kind: Read, Resource: "codeRepository", Lookup: "CodeRepositoryName"},
		{Name: "ListCodeRepositories", Kind: List, Resource: "codeRepository"},
		{Name: "DeleteCodeRepository", Kind: Delete, Resource: "codeRepository", Lookup: "CodeRepositoryName"},
		{Name: "CreateProject", Kind: Create, Resource: "project", Check: sageMakerProject},
		{Name: "DescribeProject", Kind: Read, Resource: "project", Lookup: "ProjectName", By: "name"},
		{Name: "ListProjects", Kind: List, Resource: "project", ListRequiresWildcard: true, Accept: []string{"SortBy", "SortOrder"}, Check: sageMakerProjectList},
		{Name: "UpdateProject", Kind: Update, Resource: "project", Lookup: "ProjectName", By: "name", Hide: []string{"Tags", "ServiceCatalogProvisioningUpdateDetails", "TemplateProvidersToUpdate"}, Fields: []string{"ProjectDescription"}, Touch: []string{"LastModifiedTime"}, Check: sageMakerProjectUpdate},
		{Name: "DeleteProject", Kind: Delete, Resource: "project", Lookup: "ProjectName", By: "name"},
		{Name: "CreateDomain", Kind: Create, Resource: "domain", Check: sageMakerDomain},
		{Name: "DescribeDomain", Kind: Read, Resource: "domain", Lookup: "DomainId", By: "id"},
		{Name: "ListDomains", Kind: List, Resource: "domain", ListRequiresWildcard: true, DefaultPage: 10},
		{Name: "UpdateDomain", Kind: Update, Resource: "domain", Lookup: "DomainId", By: "id", Hide: []string{"DomainSettingsForUpdate", "DefaultSpaceSettings"}, Touch: []string{"LastModifiedTime"}, Check: sageMakerDomain,
			Merged: sageMakerDomainConnection, CheckReplacement: sageMakerDomainVPC,
			Fields: []string{"DefaultUserSettings", "SubnetIds", "AppNetworkAccessType", "AppSecurityGroupManagement", "VpcId", "TagPropagation"}},
		{Name: "DeleteDomain", Kind: Delete, Resource: "domain", Lookup: "DomainId", By: "id", Accept: []string{"RetentionPolicy"}},
		{Name: "CreateTrainingJob", Kind: Create, Resource: "trainingJob", Check: sageMakerTrainingJob, PassRoles: []string{"RoleArn"}, Record: sageMakerAccept},
		{Name: "DescribeTrainingJob", Kind: Read, Resource: "trainingJob", Lookup: "TrainingJobName", By: "name"},
		{Name: "ListTrainingJobs", Kind: List, Resource: "trainingJob", ListRequiresWildcard: true, DefaultPage: 10, Order: "Ascending",
			Filters: map[string]string{"StatusEquals": "TrainingJobStatus"}, Keep: sageMakerListed("TrainingJobName", false), Accept: sageMakerListFilters},
		{Name: "StopTrainingJob", Kind: Update, Resource: "trainingJob", Lookup: "TrainingJobName", By: "name", CheckUpdate: sageMakerStoppable, Record: sageMakerStop},
		{Name: "DeleteTrainingJob", Kind: Delete, Resource: "trainingJob", Lookup: "TrainingJobName", By: "name", CheckDelete: sageMakerJobDeletable},
		{Name: "CreateModel", Kind: Create, Resource: "model", Check: sageMakerCreateModel, PassRoles: []string{"ExecutionRoleArn"}},
		{Name: "DescribeModel", Kind: Read, Resource: "model", Lookup: "ModelName", By: "name"},
		{Name: "ListModels", Kind: List, Resource: "model", ListRequiresWildcard: true, DefaultPage: 10, Order: "Descending",
			Keep: sageMakerListed("ModelName", true), Accept: sageMakerListFilters},
		{Name: "DeleteModel", Kind: Delete, Resource: "model", Lookup: "ModelName", By: "name"},
		{Name: "CreateEndpointConfig", Kind: Create, Resource: "endpointConfig", Check: sageMakerCreateEndpointConfig},
		{Name: "DescribeEndpointConfig", Kind: Read, Resource: "endpointConfig", Lookup: "EndpointConfigName", By: "name"},
		{Name: "ListEndpointConfigs", Kind: List, Resource: "endpointConfig", ListRequiresWildcard: true, DefaultPage: 10, Order: "Descending",
			Keep: sageMakerListed("EndpointConfigName", true), Accept: sageMakerListFilters},
		{Name: "DeleteEndpointConfig", Kind: Delete, Resource: "endpointConfig", Lookup: "EndpointConfigName", By: "name"},
		{Name: "CreateEndpoint", Kind: Create, Resource: "endpoint", Check: sageMakerChangeEndpoint, AuthorizeEach: sageMakerEndpointTargets, Record: sageMakerAccept},
		{Name: "DescribeEndpoint", Kind: Read, Resource: "endpoint", Lookup: "EndpointName", By: "name"},
		{Name: "ListEndpoints", Kind: List, Resource: "endpoint", ListRequiresWildcard: true, DefaultPage: 10, Order: "Descending",
			Filters: map[string]string{"StatusEquals": "EndpointStatus"}, Keep: sageMakerListed("EndpointName", true), Accept: sageMakerListFilters},
		{Name: "UpdateEndpoint", Kind: Update, Resource: "endpoint", Lookup: "EndpointName", By: "name", Check: sageMakerChangeEndpoint, AuthorizeEach: sageMakerEndpointTargets,
			Fields: []string{"EndpointConfigName"}, Accept: []string{"RetainAllVariantProperties", "ExcludeRetainedVariantProperties", "RetainDeploymentConfig"}, Hide: []string{"RetainAllVariantProperties", "ExcludeRetainedVariantProperties", "RetainDeploymentConfig", "DeploymentConfig"},
			Set: map[string]any{"EndpointStatus": "Updating"}, Touch: []string{"LastModifiedTime"}, CheckUpdate: sageMakerUpdatable, Record: sageMakerAccept},
		{Name: "DeleteEndpoint", Kind: Delete, Resource: "endpoint", Lookup: "EndpointName", By: "name"},
		{Name: "AddTags", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "DeleteTags", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTags", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Augmented AI worker task templates and human review workflows (flow definitions) are stored Active configuration; the referenced work team, task UI and KMS key are not checked and no task reaches a work team. Human loops of a custom-task flow definition are served by Amazon Augmented AI Runtime (sagemaker-a2i-runtime), which writes their output to Amazon S3 with the flow definition's role. CreateFlowDefinition checks iam:PassRole on its RoleArn, and CreateHumanTaskUi and CreateFlowDefinition check sagemaker:AddTags on the new resource when the request carries tags, as the service authorization reference lists these dependent actions; both happen before anything is stored. A task template returns only its ContentSha256, not a template Url.",
		"Experiments, notebook instance lifecycle configurations and Git code repositories are stored metadata: no trial or run is recorded, no notebook instance runs a lifecycle script (OnCreate and OnStart Content must be base64) and no repository is cloned or its secret read. Names must be lowercase so ARNs keep them unchanged.",
		"List filters, sorting and name filters are refused by every list but ListTrainingJobs, ListModels, ListEndpointConfigs and ListEndpoints. UpdateCodeRepository is not implemented, AddTags returns no Tags member, and missing resources whose operations model no not-found exception return ResourceNotFoundException with HTTP 400.",
		"Projects are stored metadata with ProjectStatus CreateCompleted: no AWS Service Catalog product or template provider is provisioned, so ServiceCatalogProvisioningDetails, ServiceCatalogProvisioningUpdateDetails, TemplateProviders, TemplateProvidersToUpdate and Tags on UpdateProject are refused with ValidationException (tags change through AddTags and DeleteTags), and no ServiceCatalogProvisionedProductDetails, TemplateProviderDetails, CreatedBy or LastModifiedBy is returned. ProjectId is p- and 12 lowercase letters or digits. A duplicate name returns ConflictException, which CreateProject does not model, and a missing project returns ResourceNotFoundException with HTTP 400. At most 500 projects per Region, as the SageMaker endpoints and quotas page lists (not read by the author; taken from review), returns ResourceLimitExceeded beyond it. A project is found by ProjectName only, never by its ID or ARN, and the ARN keeps the name's case (SageMaker's own ARN casing was not verified).",
		"Domains hold identity and connection metadata only, with Status InService: DomainName, AuthMode IAM, VpcId, SubnetIds, AppNetworkAccessType, AppSecurityGroupManagement and DefaultUserSettings ExecutionRole and SecurityGroups. The VPC, subnets, security groups, role and ARNs are not checked against Amazon EC2 or IAM, and no Amazon EFS volume, Studio application, user profile, space or Url exists, so none is returned. AuthMode SSO (no IAM Identity Center), DomainSettings, DomainSettingsForUpdate, DefaultSpaceSettings, KmsKeyId, HomeEfsFileSystemKmsKeyId, TagPropagation ENABLED and every other DefaultUserSettings member are refused with ValidationException. UpdateDomain replaces each supplied member, applies at once and does not merge settings; DeleteDomain accepts RetentionPolicy because no file system exists and removes the domain. A domain name need not be unique; DomainId is d- and 12 lowercase letters or digits and is the only way to find a domain; a missing domain returns ResourceNotFound with HTTP 400; at most 10 domains per Region returns ResourceLimitExceeded beyond it (the quotas page also lists 2 in some Regions, which the simulator does not apply). AppNetworkAccessType defaults to PublicInternetOnly and TagPropagation to DISABLED, and AppNetworkAccessType VpcOnly needs VpcId and SubnetIds at creation and after every update. VpcId and SubnetIds are otherwise optional, which is the simulator's choice: the pinned model states that only for PublicInternetOnly domains created from SageMaker Unified Studio, and whether other domains need them is not verified. UpdateDomain may add a VpcId to a domain that has none and never changes an existing one. The pinned UpdateDomain text does not say how DefaultUserSettings merges, so a supplied DefaultUserSettings replaces the stored one and SecurityGroups not sent again are dropped.",
		"ListProjects and ListDomains return pages in creation order with the simulator's NextToken; the project list filters (NameContains, CreationTimeAfter, CreationTimeBefore) are refused, and SortBy and SortOrder are accepted only at their defaults (CreationTime, Ascending). The ListDomains default page size is 10, as the pinned model documents; it equals the domain limit, so one page holds every domain the simulator accepts. CreatePresignedDomainUrl, user profiles, spaces, apps, processing, transform, tuning, labeling, inference recommender and every other job, endpoint weights and capacities, inference components, notebook instances, pipelines, feature groups, model registry, work teams and workforces return UnknownOperationException with HTTP 501.",
		"No container runs. CreateTrainingJob and CreateModel take one image: the built-in Linear Learner algorithm of the Region (<registry>.dkr.ecr.<region>.amazonaws.com/linear-learner:1, with the registries that the SageMaker Python SDK lists); every other image, AlgorithmName and container setting is refused with ValidationException. The numbers of a model, its metrics and its scores come from the simulator's own trainer, not from the AWS algorithm: mini-batch gradient descent (adam or sgd at a constant learning rate, 0.1 for auto) in the order of the rows on the logistic loss (binary_classifier) or the squared loss (regressor), with l1 and wd 0 for auto, keeping the best epoch on the validation channel or else on the train channel. The hyperparameters predictor_type, feature_dim, epochs, mini_batch_size, learning_rate, optimizer, l1, wd, beta_1, beta_2, loss, normalize_data, normalize_label, use_bias, early_stopping_patience, early_stopping_tolerance and num_models (auto or 1) are honoured; multiclass_classifier and every other hyperparameter or value is refused.",
		"A training job reads the channels train, validation and test as text/csv (label first, no header) from S3 in its Region with its RoleArn, trains outside the request, and writes <S3OutputPath>/<job name>/output/model.tar.gz with the same role. The archive holds the simulator's own JSON file, not the MXNet object of AWS, so neither side can load the other's artifact. The job is Completed only when the artifact is stored; a role, data or write problem is Failed with FailureReason and leaves no artifact. A job stops at MaxRuntimeInSeconds as Stopped with MaxRuntimeExceeded, and one that StopTrainingJob stops becomes Stopping, then Stopped; neither writes an artifact. Accepted jobs run one after another and start again after a restart. Simulator limits: 8 MiB for all channels, 100 objects and 100000 rows per channel, 1000 features, 1000 epochs and 60 seconds of training. ResourceConfig is stored, but no instance is launched and BillableTimeInSeconds is not returned.",
		"CreateEndpoint and UpdateEndpoint answer Creating or Updating, then the simulator loads ModelDataUrl of every variant with the ExecutionRoleArn of its model. The endpoint is InService when all are loaded, and Failed with FailureReason otherwise. After a failed update it still answers with the variants it had before, which DescribeEndpoint returns; the AWS documentation does not say what InvokeEndpoint does then. UpdateEndpoint refuses a Failed endpoint: delete it instead. Instance types and counts are stored in the endpoint configuration, but no instance runs, so DescribeEndpoint returns the variants with their weights and without instance counts. A loaded endpoint keeps its models when the artifact, the model or the endpoint configuration is deleted. DeleteTrainingJob needs a terminal state. ListTrainingJobs, ListModels, ListEndpointConfigs and ListEndpoints sort by CreationTime only, honour SortOrder, NameContains, StatusEquals and the time filters, and return 10 items when MaxResults is absent, which is documented for ListEndpoints and the simulator's choice for the others. VPC, KMS, spot, checkpoint, debugger, multi-model, serverless, asynchronous, shadow, data capture and deployment settings are refused.",
	},
}

// humanTaskTemplate stores the template digest that DescribeHumanTaskUi
// returns instead of the Liquid template content itself.
func humanTaskTemplate(input map[string]any) error {
	template, _ := input["UiTemplate"].(map[string]any)
	content, _ := template["Content"].(string)
	digest := sha256.Sum256([]byte(content))
	input["UiTemplate"] = map[string]any{"ContentSha256": hex.EncodeToString(digest[:])}
	return nil
}

// flowDefinitionSource applies the documented rule that activation
// conditions belong to an AWS managed human loop request source.
func flowDefinitionSource(input map[string]any) error {
	_, activation := input["HumanLoopActivationConfig"]
	_, source := input["HumanLoopRequestSource"]
	if activation && !source {
		return Failure("ValidationException", "HumanLoopActivationConfig needs an AWS managed HumanLoopRequestSource.")
	}
	return nil
}

// lowercaseName refuses uppercase letters, which SageMaker lowercases in
// ARNs; the simulator keeps names and ARNs identical.
func lowercaseName(member string) func(map[string]any) error {
	return func(input map[string]any) error {
		if name, _ := input[member].(string); name != strings.ToLower(name) {
			return Failure("ValidationException", member+" must be lowercase in the simulator so the ARN keeps the name unchanged.")
		}
		return nil
	}
}

// lifecycleScripts requires lowercase names and base64 script content, as
// notebook instance lifecycle hooks are documented to carry.
func lifecycleScripts(input map[string]any) error {
	if err := lowercaseName("NotebookInstanceLifecycleConfigName")(input); err != nil {
		return err
	}
	for _, hook := range []string{"OnCreate", "OnStart"} {
		scripts, _ := input[hook].([]any)
		for _, script := range scripts {
			content, _ := script.(map[string]any)["Content"].(string)
			if _, err := base64.StdEncoding.DecodeString(content); err != nil {
				return Failure("ValidationException", hook+" Content must be a base64-encoded script.")
			}
		}
	}
	return nil
}

// sageMakerProject refuses provisioning members: no AWS Service Catalog
// product or template is provisioned, so a project holds metadata only.
func sageMakerProject(input map[string]any) error {
	if err := refuseMembers(input, "ValidationException", "the simulator provisions no AWS Service Catalog product or template provider.",
		"ServiceCatalogProvisioningDetails", "ServiceCatalogProvisioningUpdateDetails", "TemplateProviders", "TemplateProvidersToUpdate"); err != nil {
		return err
	}
	return nil
}

// sageMakerProjectUpdate also refuses Tags: the official update needs tag
// update constraints from Service Catalog, so tags change through AddTags
// and DeleteTags only.
func sageMakerProjectUpdate(input map[string]any) error {
	if err := sageMakerProject(input); err != nil {
		return err
	}
	return refuseMembers(input, "ValidationException", "change tags with AddTags and DeleteTags.", "Tags")
}

// sageMakerDomain keeps a domain to identity and connection metadata. The
// members refused here would configure Studio applications, storage
// encryption or tag propagation that nothing in the simulator performs.
func sageMakerDomain(input map[string]any) error {
	if mode, supplied := input["AuthMode"]; supplied && mode != "IAM" {
		return Failure("ValidationException", "AuthMode SSO is not supported: the simulator has no IAM Identity Center.")
	}
	if err := refuseMembers(input, "ValidationException", "the simulator runs no Studio application and creates no Amazon EFS or encryption.",
		"DomainSettings", "DomainSettingsForUpdate", "DefaultSpaceSettings", "KmsKeyId", "HomeEfsFileSystemKmsKeyId"); err != nil {
		return err
	}
	if value, supplied := input["TagPropagation"]; supplied && value != "DISABLED" {
		return Failure("ValidationException", "TagPropagation ENABLED is not supported: no resource is created in the domain.")
	}
	if input["AppNetworkAccessType"] == "VpcOnly" && (input["VpcId"] == nil || input["SubnetIds"] == nil) {
		if _, update := input["DomainId"]; !update {
			return Failure("ValidationException", "AppNetworkAccessType VpcOnly needs VpcId and SubnetIds.")
		}
	}
	settings, _ := input["DefaultUserSettings"].(map[string]any)
	for member := range settings {
		if member != "ExecutionRole" && member != "SecurityGroups" {
			return Failure("ValidationException", "DefaultUserSettings."+member+" is not supported: only ExecutionRole and SecurityGroups are stored.")
		}
	}
	return nil
}

// sageMakerProjectList accepts only the documented defaults of the sort
// members: the list is always in creation order, ascending.
func sageMakerProjectList(input map[string]any) error {
	if by, ok := input["SortBy"]; ok && by != "CreationTime" {
		return Failure("ValidationException", "SortBy Name is not supported: projects are listed by CreationTime.")
	}
	if order, ok := input["SortOrder"]; ok && order != "Ascending" {
		return Failure("ValidationException", "SortOrder Descending is not supported: projects are listed in Ascending order.")
	}
	return nil
}

// sageMakerDomainConnection requires the VPC settings that VpcOnly relies on,
// both when a domain is created and after an update.
func sageMakerDomainConnection(document, _ map[string]any) error {
	if document["AppNetworkAccessType"] != "VpcOnly" {
		return nil
	}
	if document["VpcId"] == nil || document["SubnetIds"] == nil {
		return Failure("ValidationException", "AppNetworkAccessType VpcOnly needs VpcId and SubnetIds.")
	}
	return nil
}

// sageMakerDomainVPC lets UpdateDomain add a VpcId to a domain created
// without VPC settings, and never change one that is already set.
func sageMakerDomainVPC(previous, next map[string]any) error {
	if previous["VpcId"] != nil && previous["VpcId"] != next["VpcId"] {
		return Failure("ValidationException", "VpcId can only be added to a domain created without VPC settings.")
	}
	return nil
}
