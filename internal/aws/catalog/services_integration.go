package catalog

import (
	"strings"
)

// Reviewed bounded specifications for application-integration, messaging,
// workflow and blockchain services. Each binds only official operations whose
// effect is configuration metadata; delivery, sending, execution and external
// sign-up operations stay unbound and return HTTP 501.

var eventBridge = &Service{
	Model: "events", Title: "Amazon EventBridge", IAMPrefix: "events", Issues: []int{79},
	Resources: []*Resource{
		{Kind: "eventBus", Shape: "DescribeEventBusResponse", Summary: "EventBus", ID: "name",
			ARN:       "arn:{partition}:events:{region}:{account}:event-bus/{name}",
			ARNMember: "Arn", NameMember: "Name", Unique: true, Limit: 100,
			Generate: map[string]any{"Arn": "$arn", "EventBusArn": "$arn", "CreationTime": "$now", "LastModifiedTime": "$now"}},
		{Kind: "rule", Shape: "DescribeRuleResponse", Summary: "Rule", Parent: "eventBus", ParentMember: "EventBusName", ID: "name",
			ARN:       "arn:{partition}:events:{region}:{account}:rule/{parentName}/{name}",
			ARNMember: "Arn", NameMember: "Name", Unique: true, Limit: 100,
			Generate: map[string]any{"Arn": "$arn", "RuleArn": "$arn", "EventBusName": "$parentName", "CreatedBy": "$account", "State": "ENABLED"}},
		{Kind: "archive", Shape: "DescribeArchiveResponse", Summary: "Archive", ID: "name",
			ARN:       "arn:{partition}:events:{region}:{account}:archive/{name}",
			ARNMember: "ArchiveArn", NameMember: "ArchiveName", Unique: true, Limit: 100,
			Generate: map[string]any{"State": "ENABLED", "CreationTime": "$now", "SizeBytes": 0, "EventCount": 0},
			Refs:     map[string]string{"EventSourceArn": "eventBus"}},
		{Kind: "connection", Shape: "DescribeConnectionResponse", Summary: "Connection", ID: "uuid",
			ARN:       "arn:{partition}:events:{region}:{account}:connection/{name}/{id}",
			ARNMember: "ConnectionArn", NameMember: "Name", Unique: true, Limit: 100,
			Generate: map[string]any{"ConnectionState": "AUTHORIZED", "CreationTime": "$now", "LastModifiedTime": "$now", "LastAuthorizedTime": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateEventBus", Kind: Create, Resource: "eventBus", Check: newEventBus},
		{Name: "DescribeEventBus", Kind: Read, Resource: "eventBus", Lookup: "Name", Check: customEventBus("Name")},
		{Name: "ListEventBuses", Kind: List, Resource: "eventBus"},
		{Name: "UpdateEventBus", Kind: Update, Resource: "eventBus", Lookup: "Name", Check: customEventBus("Name"),
			Fields: []string{"KmsKeyIdentifier", "Description", "DeadLetterConfig", "LogConfig"}, Touch: []string{"LastModifiedTime"}},
		{Name: "DeleteEventBus", Kind: Delete, Resource: "eventBus", Lookup: "Name", Check: customEventBus("Name")},
		{Name: "PutRule", Kind: Put, Resource: "rule", Lookup: "Name", Parent: "EventBusName", Check: eventsPutRule},
		{Name: "DescribeRule", Kind: Read, Resource: "rule", Lookup: "Name", Parent: "EventBusName", Check: customEventBus("EventBusName")},
		{Name: "ListRules", Kind: List, Resource: "rule", Parent: "EventBusName", Check: customEventBus("EventBusName")},
		{Name: "EnableRule", Kind: Update, Resource: "rule", Lookup: "Name", Parent: "EventBusName", Check: customEventBus("EventBusName"), Set: map[string]any{"State": "ENABLED"}},
		{Name: "DisableRule", Kind: Update, Resource: "rule", Lookup: "Name", Parent: "EventBusName", Check: customEventBus("EventBusName"), Set: map[string]any{"State": "DISABLED"}},
		{Name: "DeleteRule", Kind: Delete, Resource: "rule", Lookup: "Name", Parent: "EventBusName", Check: customEventBus("EventBusName"), Accept: []string{"Force"}, CheckDelete: eventsRuleHasTargets},
		{Name: "CreateArchive", Kind: Create, Resource: "archive", Check: eventsArchivePattern},
		{Name: "DescribeArchive", Kind: Read, Resource: "archive", Lookup: "ArchiveName"},
		{Name: "ListArchives", Kind: List, Resource: "archive", Filters: map[string]string{"EventSourceArn": "EventSourceArn", "State": "State"}},
		{Name: "UpdateArchive", Kind: Update, Resource: "archive", Lookup: "ArchiveName", Check: eventsArchivePattern,
			Fields: []string{"Description", "EventPattern", "RetentionDays", "KmsKeyIdentifier"}},
		{Name: "DeleteArchive", Kind: Delete, Resource: "archive", Lookup: "ArchiveName"},
		{Name: "CreateConnection", Kind: Create, Resource: "connection", Check: eventsCreateConnection},
		{Name: "DescribeConnection", Kind: Read, Resource: "connection", Lookup: "Name"},
		{Name: "ListConnections", Kind: List, Resource: "connection", Filters: map[string]string{"ConnectionState": "ConnectionState"}},
		{Name: "UpdateConnection", Kind: Update, Resource: "connection", Lookup: "Name", Check: eventsUpdateConnection,
			Fields: []string{"Description", "AuthorizationType", "AuthParameters", "KmsKeyIdentifier"}, Touch: []string{"LastModifiedTime"}},
		{Name: "DeleteConnection", Kind: Delete, Resource: "connection", Lookup: "Name", Set: map[string]any{"ConnectionState": "DELETING"}},
		{Name: "PutEvents", Kind: Native, Handle: eventsPutEvents, Check: eventsCheckPutEvents},
		{Name: "TestEventPattern", Kind: Native, Handle: eventsTestEventPattern},
		{Name: "PutTargets", Kind: Native, Handle: eventsPutTargets, Check: eventsCheckTargets},
		{Name: "RemoveTargets", Kind: Native, Handle: eventsRemoveTargets, Check: customEventBus("EventBusName")},
		{Name: "ListTargetsByRule", Kind: Native, Handle: eventsListTargets, Check: customEventBus("EventBusName")},
		{Name: "ListRuleNamesByTarget", Kind: Native, Handle: eventsListRuleNamesByTarget, Check: customEventBus("EventBusName")},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceARN", Check: eventsTaggable},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceARN", Check: eventsTaggable},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceARN", Check: eventsTaggable},
	},
	Bounds: []string{
		"Custom event buses, rules, targets and events work end to end. PutEvents validates each entry, matches it against the enabled rules of its custom event bus and, in one transaction, delivers it to the rule's targets and records every attempt as DELIVERED or FAILED; a failed attempt is never reported as delivered. Deliveries are listed newest first at /_simulator/v1/events/{region}/deliveries (the last 1000 per Region are kept).",
		"Event patterns use a documented subset, enforced by PutRule, CreateArchive, UpdateArchive and TestEventPattern with InvalidEventPatternException, so no stored pattern is silently ignored: nested objects, arrays of alternatives (OR) with every field required (AND), exact string, number, true, false, null and empty string, prefix, suffix, equals-ignore-case, anything-but with a string, a number or a list of them, numeric comparisons with = < <= > >= and ranges (|n| up to 2^53, compared as binary64), and exists. $or, cidr, wildcard, the nested forms of prefix, suffix and anything-but, patterns over 2048 characters or nested deeper than 10 levels are refused. An event array matches when any element matches (for anything-but, when any element is not excluded), and nested arrays are flattened at any depth; an object is not a leaf, nor is an array holding only objects, so exists:false matches either. A nested pattern under a scalar, null or an array holding no object sees no fields, so only its exists:false leaves match. Below an event array of objects the fields of one match come from one element, and an exists:false leaf is checked as event-ruler checks it: against the element chosen by the value matches of keys that sort before it by flattened path, or, while none has chosen one, against every element, so the key counts as present if any element has it. An empty event array counts as absent for exists inside an array of objects, as event-ruler treats it, and as present elsewhere; the documentation does not say how the service treats it.",
		"Targets: PutTargets accepts Id, Arn, Input, InputPath and InputTransformer only, at most 10 per request and 5 per rule, and only for a Standard SQS queue of this Region and account, another custom event bus of this Region or a response plan of Incident Manager, which starts an incident; any other target type or member (RoleArn, DeadLetterConfig, RetryPolicy, parameters) is refused with HTTP 400. Input, InputPath (JSON dot notation) and InputTransformer (JSON object or array templates, reserved aws.events variables) are applied at delivery; an InputPath that does not resolve makes that delivery FAILED, and an unresolved transformer variable is left out of the output. Event bus targets receive the event unchanged, and they and response plans refuse Input members; an event received from a bus is never forwarded to a third bus, as in AWS. RemoveTargets of an unknown Id succeeds (unverified). Delivery needs the PutEvents caller to be allowed sqs:SendMessage on the queue, events:PutEvents on the target bus or ssm-incidents:StartIncident on the response plan, which PutTargets needs too, because the simulator has no resource policies or target roles (stricter and looser than AWS).",
		"Scheduled rules are refused: ScheduleExpression is supported by AWS only on the default event bus, which is not modeled; a schedule of Amazon EventBridge Scheduler can put events on a custom event bus instead. The default event bus, partner event sources, API destinations, archives that store events, replays and endpoints stay refused or are stored as configuration only.",
		"The account's default event bus and partner event buses are not modeled: rule operations require EventBusName to name a custom event bus, schedule expressions (which AWS supports only on the default bus) are refused, and every rule needs a JSON event pattern whose values are arrays or objects.",
		"PutRule on an existing rule replaces only the members it supplies; omitted members keep their stored values instead of being cleared.",
		"Connections support BASIC and API_KEY authorization and are reported AUTHORIZED without contacting any endpoint; OAuth client credentials, private connectivity and secret invocation parameters are refused. Passwords and API key values stay in the private simulator database, are never returned, and no Secrets Manager secret is created. UpdateConnection replaces AuthParameters as a whole, so it requires AuthorizationType and complete credentials.",
		"Event buses with rules cannot be deleted; archives keep their EventSourceArn when the bus is deleted. Only rules and event buses can be tagged. The Limit member of list operations without an official paginator and NamePrefix filters are refused.",
	},
}

// newEventBus refuses event bus names the simulator cannot own: the account
// default bus and partner event buses, whose names contain a slash.
func newEventBus(input map[string]any) error {
	name, _ := input["Name"].(string)
	if name == "default" {
		return Failure("ValidationException", "The default event bus is reserved and not modeled by the simulator.")
	}
	if strings.Contains(name, "/") {
		return Failure("ValidationException", "Partner event buses need partner event sources, which the simulator does not implement.")
	}
	return nil
}

// customEventBus requires the member to name a custom event bus; requests
// that would address the account default bus are refused explicitly.
func customEventBus(member string) func(map[string]any) error {
	return func(input map[string]any) error {
		name, ok := input[member].(string)
		if !ok || name == "default" || strings.HasSuffix(name, ":event-bus/default") {
			return Failure("ValidationException", member+" must name a custom event bus; the simulator does not model the default event bus.")
		}
		return nil
	}
}

// eventsPutRule applies the documented constraints of rules on custom event buses.
func eventsPutRule(input map[string]any) error {
	if err := customEventBus("EventBusName")(input); err != nil {
		return err
	}
	if _, ok := input["ScheduleExpression"]; ok {
		return Failure("ValidationException", "ScheduleExpression is supported only on the default event bus, which the simulator does not model.")
	}
	pattern, ok := input["EventPattern"].(string)
	if !ok {
		return Failure("ValidationException", "A rule on a custom event bus needs an EventPattern.")
	}
	return validEventPattern(pattern)
}

func eventsArchivePattern(input map[string]any) error {
	if pattern, ok := input["EventPattern"].(string); ok {
		return validEventPattern(pattern)
	}
	return nil
}

// eventsConnectionScope refuses connection features that need an authorization
// endpoint call, private networking or secret storage beyond this database.
func eventsConnectionScope(input map[string]any) error {
	if input["AuthorizationType"] == "OAUTH_CLIENT_CREDENTIALS" {
		return Failure("ValidationException", "OAuth client-credential connections need an authorization endpoint call, which the simulator does not perform.")
	}
	if _, ok := input["InvocationConnectivityParameters"]; ok {
		return Failure("ValidationException", "Private connectivity through resource configurations is not supported by the simulator.")
	}
	auth, _ := input["AuthParameters"].(map[string]any)
	for _, member := range []string{"OAuthParameters", "ConnectivityParameters"} {
		if _, ok := auth[member]; ok {
			return Failure("ValidationException", "AuthParameters."+member+" is not supported by the simulator.")
		}
	}
	parameters, _ := auth["InvocationHttpParameters"].(map[string]any)
	for _, list := range []string{"HeaderParameters", "QueryStringParameters", "BodyParameters"} {
		items, _ := parameters[list].([]any)
		for _, item := range items {
			if parameter, _ := item.(map[string]any); parameter["IsValueSecret"] == true {
				return Failure("ValidationException", "Secret invocation parameters are not stored by the simulator.")
			}
		}
	}
	return nil
}

// eventsAuthBlock names the AuthParameters member and the complete credential
// members required for one supported authorization type.
func eventsAuthBlock(kind any) (string, []string) {
	if kind == "API_KEY" {
		return "ApiKeyAuthParameters", []string{"ApiKeyName", "ApiKeyValue"}
	}
	return "BasicAuthParameters", []string{"Username", "Password"}
}

// eventsConnectionCredentials requires exactly the credentials of the declared
// authorization type, complete, so that a stored block is never partial.
func eventsConnectionCredentials(input map[string]any) error {
	auth, _ := input["AuthParameters"].(map[string]any)
	member, required := eventsAuthBlock(input["AuthorizationType"])
	other := "ApiKeyAuthParameters"
	if member == other {
		other = "BasicAuthParameters"
	}
	if _, ok := auth[other]; ok {
		return Failure("ValidationException", "AuthParameters."+other+" does not match AuthorizationType.")
	}
	block, ok := auth[member].(map[string]any)
	if !ok {
		return Failure("ValidationException", "AuthParameters."+member+" is required for this AuthorizationType.")
	}
	for _, name := range required {
		if _, ok := block[name]; !ok {
			return Failure("ValidationException", "AuthParameters."+member+"."+name+" is required.")
		}
	}
	return nil
}

func eventsCreateConnection(input map[string]any) error {
	if err := eventsConnectionScope(input); err != nil {
		return err
	}
	return eventsConnectionCredentials(input)
}

// eventsUpdateConnection requires AuthorizationType and complete credentials
// whenever authorization changes, because the stored block is replaced whole.
func eventsUpdateConnection(input map[string]any) error {
	if err := eventsConnectionScope(input); err != nil {
		return err
	}
	_, auth := input["AuthParameters"]
	_, kind := input["AuthorizationType"]
	if !auth && !kind {
		return nil
	}
	if !auth || !kind {
		return Failure("ValidationException", "The simulator replaces authorization as a whole: send AuthorizationType with complete AuthParameters.")
	}
	return eventsConnectionCredentials(input)
}

// eventsTaggable limits tagging to the EventBridge resources that AWS lets
// callers tag: rules and event buses.
func eventsTaggable(input map[string]any) error {
	arn, _ := input["ResourceARN"].(string)
	if !strings.Contains(arn, ":rule/") && !strings.Contains(arn, ":event-bus/") {
		return Failure("ValidationException", "Only rules and event buses can be tagged.")
	}
	return nil
}

var mwaa = &Service{
	Model: "mwaa", Title: "Amazon Managed Workflows for Apache Airflow", IAMPrefix: "airflow", Issues: []int{81},
	Resources: []*Resource{
		{Kind: "environment", Shape: "Environment", ID: "name", ARN: "arn:{partition}:airflow:{region}:{account}:environment/{name}",
			ARNMember: "Arn", NameMember: "Name", Unique: true, Limit: 10,
			Generate: map[string]any{"Status": "CREATING", "CreatedAt": "$now"}, InitDocument: mwaaInit},
	},
	Ops: []Op{
		{Name: "CreateEnvironment", Kind: Create, Resource: "environment", PassRoles: []string{"ExecutionRoleArn"}, Record: mwaaRecordPass, Check: func(input map[string]any) error { return mwaaValidate(input, input) }},
		{Name: "GetEnvironment", Kind: Read, Resource: "environment", Lookup: "Name"},
		{Name: "ListEnvironments", Kind: List, Resource: "environment", ListValue: "Name"},
		{Name: "UpdateEnvironment", Kind: Update, Resource: "environment", Lookup: "Name", Check: func(input map[string]any) error { return mwaaValidate(input, input) }, Merged: mwaaMerged, CheckReplacement: mwaaTransition, Accept: []string{"WorkerReplacementStrategy"},
			PassRoles: []string{"ExecutionRoleArn"}, Record: mwaaRecordUpdate,
			Fields: []string{"ExecutionRoleArn", "AirflowConfigurationOptions", "AirflowVersion", "DagS3Path", "EnvironmentClass", "LoggingConfiguration",
				"MaxWorkers", "MinWorkers", "MaxWebservers", "MinWebservers", "PluginsS3Path", "PluginsS3ObjectVersion", "RequirementsS3Path",
				"RequirementsS3ObjectVersion", "Schedulers", "SourceBucketArn", "StartupScriptS3Path", "StartupScriptS3ObjectVersion",
				"WebserverAccessMode", "WeeklyMaintenanceWindowStart"}},
		{Name: "DeleteEnvironment", Kind: Delete, Resource: "environment", Lookup: "Name", Record: mwaaDeleting},
		{Name: "InvokeRestApi", Kind: Native, Handle: mwaaInvokeRestAPI},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"No Apache Airflow runs. The simulator reads the Python DAG files of DagS3Path as the execution role and interprets them in its contained CPython with a small module of its own that takes the place of Airflow 2.x. An environment is AVAILABLE after its folder was read, CREATE_FAILED with a LastUpdate error when the role, the bucket or the folder cannot be used or the AirflowVersion is not 2.x (this includes the default, 3.0.6, so give 2.10.3), UPDATE_FAILED with its previous values when an update cannot be applied, and UNAVAILABLE until an update after a fault of the simulator itself. An environment that an earlier release stored stays CREATING until UpdateEnvironment gives its ExecutionRoleArn, because nobody was checked for iam:PassRole. No VPC, web server, WebserverUrl, plugin, requirement, startup script, Airflow configuration option, log group or metric is used, and no environment class or worker count changes how DAGs run.",
		"DAG files can use DAG (also with the with statement and @dag), PythonOperator, BranchPythonOperator, ShortCircuitOperator, EmptyOperator, @task with its branch and short_circuit forms, >> << chain and cross_downstream, trigger rules, retries, execution_timeout, XComs that are JSON, params, other .py files of the folder, a small part of pendulum, and, as the execution role, the boto3 subset of native Lambda functions (S3 GetObject, PutObject and DeleteObject, SSM GetParameter and GetParameters). Another module, operator or argument of Airflow, a template, a task mapping, a time zone other than UTC or a third-party package is an import error of its file, which importErrors shows. No request leaves the simulator.",
		"Schedules are presets, five-field cron expressions in UTC and timedelta values of a minute or more. Only the latest interval that ended is run: there is no catch-up. Every environment of the team shares one worker that runs one task at a time in a new interpreter, which takes seconds to start. A task or an interpreter that reads a folder has 30 seconds and 128 MiB. A file that stops the interpreter is an import error and the others are read again, until that took 60 seconds; the rest are import errors too. A folder has 63 .py files, 256 KiB compressed; an environment 50 DAGs of 50 tasks and its last 30 runs, a team 300 runs, and a run is refused when its environment has no ended run to remove; a try the last 16 KiB of its log, a run 128 KiB of logs and 128 KiB of XComs, in which each value counts as JSON and as text, an XCom and a conf 16 KiB each. No task starts while its DAG is paused or its execution role does not trust Amazon MWAA. A task that runs when the simulator stops is a failed try. Deleting the environment stops its code and deletes all of it.",
		"InvokeRestApi serves, with the shapes of the stable REST API of Airflow 2.10.3: the list, details, pause and unpause of DAGs; the list, creation, read, end (state success or failed) and deletion of DAG runs; task instances, their logs and XComs; and importErrors. Any other path answers RestApiServerException with RestApiStatusCode 501. The caller acts as the most powerful Airflow role (Admin, Op, User, Viewer, Public) that IAM allows on arn:aws:airflow:region:account:role/environment/Role. The official Path has at most 64 characters, so a run needs a short dag_run_id to be addressed with its tasks.",
		"CreateCliToken, CreateWebLoginToken and PublishMetrics return UnknownOperationException with HTTP 501, because there is no Airflow web server or command line that could take a token.",
		"Create and update refuse AirflowVersion values outside the current API reference (2.7.2, 2.8.1, 2.9.2, 2.10.1, 2.10.3, 2.11.0, 3.0.6; the pinned model lists an older set, the user guide lists newer versions such as 3.3.1 that the API reference does not and they are refused, and deprecations cannot be told apart), EnvironmentClass values outside the documented list, MinWorkers and MaxWorkers above 25 and MinWebservers and MaxWebservers above 5 (the default service quotas, which AWS can raise; the simulator keeps the defaults), Schedulers below 1 or other than 2 to 5 on a larger-than-micro class, web server counts other than 2 to 5 on a larger-than-micro class, and any worker, web server or scheduler count above 1 on mw1.micro, which does not scale. A rule is applied to the members a request supplies, so a row written by an earlier release stays readable, and updatable until it is CREATE_FAILED. UpdateEnvironment refuses an AirflowVersion change to another major version (for example 2.x to 3.x); the simulator does not model deprecated versions, so any listed version of the same major version is accepted, up or down. Up to 10 environments exist per Region; the separate quota of 5 mw1.xlarge or mw1.2xlarge environments is not enforced.",
		"CreateEnvironment stores the latest AirflowVersion of that list (3.0.6) when none is sent, and a Schedulers count only when the class decides it (1 for mw1.micro, 2 for another class); EnvironmentClass has no documented default and stays absent.",
		"KmsKey must be an enabled customer managed key of the account and Region in the native KMS service, by key ID, key/<id> or key ARN; aliases are refused. Create and update check ExecutionRoleArn and SourceBucketArn for their shape, and iam:PassRole on the role (the iam:PassedToService condition is not evaluated); the native IAM and S3 decide when the folder is read. Subnets and security groups are checked for shape only.",
		"UpdateEnvironment cannot change NetworkConfiguration, and is refused while an environment is UPDATING or CREATE_FAILED. SDK clients must disable host-prefix injection (botocore inject_host_prefix=False) because the official api. and env. host prefixes cannot address the loopback endpoint.",
	},
}

// airflowCapacity rejects inverted worker or web server ranges in one request.
func airflowCapacity(input map[string]any) error {
	for _, pair := range [][2]string{{"MinWorkers", "MaxWorkers"}, {"MinWebservers", "MaxWebservers"}} {
		low, lowOK := Number(input[pair[0]])
		high, highOK := Number(input[pair[1]])
		if lowOK && highOK && low > high {
			return Failure("ValidationException", pair[0]+" must not exceed "+pair[1]+".")
		}
	}
	return nil
}

var managedBlockchain = &Service{
	Model: "managedblockchain", Title: "Amazon Managed Blockchain", IAMPrefix: "managedblockchain", Issues: []int{85},
	Resources: []*Resource{
		{Kind: "accessor", Shape: "Accessor", Summary: "AccessorSummary", ID: "alnum:26:ac-",
			ARN:       "arn:{partition}:managedblockchain:{region}:{account}:accessors/{id}",
			ARNMember: "Arn", IDMember: "Id", Limit: 50, Aliases: map[string]string{"AccessorType": "Type"}, TagOnCreate: "TagResource",
			Generate: map[string]any{"AccessorId": "$id", "Status": "AVAILABLE", "CreationDate": "$now", "BillingToken": "$fmt:tcsim-billing{id}"}},
	},
	Ops: []Op{
		{Name: "CreateAccessor", Kind: Create, Resource: "accessor"},
		{Name: "GetAccessor", Kind: Read, Resource: "accessor", Lookup: "AccessorId"},
		{Name: "ListAccessors", Kind: List, Resource: "accessor", Filters: map[string]string{"NetworkType": "NetworkType"}},
		{Name: "DeleteAccessor", Kind: Delete, Resource: "accessor", Lookup: "AccessorId"},
		{Name: "CreateNetwork", Kind: Native, Handle: mbOperation},
		{Name: "GetNetwork", Kind: Native, Handle: mbOperation},
		{Name: "ListNetworks", Kind: Native, Handle: mbOperation},
		{Name: "GetMember", Kind: Native, Handle: mbOperation},
		{Name: "ListMembers", Kind: Native, Handle: mbOperation},
		{Name: "UpdateMember", Kind: Native, Handle: mbOperation},
		{Name: "DeleteMember", Kind: Native, Handle: mbOperation},
		{Name: "CreateNode", Kind: Native, Handle: mbOperation},
		{Name: "GetNode", Kind: Native, Handle: mbOperation},
		{Name: "ListNodes", Kind: Native, Handle: mbOperation},
		{Name: "UpdateNode", Kind: Native, Handle: mbOperation},
		{Name: "DeleteNode", Kind: Native, Handle: mbOperation},
		{Name: "CreateMember", Kind: Native, Handle: mbOperation},
		{Name: "CreateProposal", Kind: Native, Handle: mbOperation},
		{Name: "GetProposal", Kind: Native, Handle: mbOperation},
		{Name: "ListProposals", Kind: Native, Handle: mbOperation},
		{Name: "ListProposalVotes", Kind: Native, Handle: mbOperation},
		{Name: "VoteOnProposal", Kind: Native, Handle: mbOperation},
		{Name: "ListInvitations", Kind: Native, Handle: mbOperation},
		{Name: "RejectInvitation", Kind: Native, Handle: mbOperation},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn", Handle: mbTagOperation},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn", Handle: mbTagOperation},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn", Handle: mbTagOperation},
	},
	Bounds: []string{
		"Token-based accessors keep their generic implementation: the BillingToken is a local placeholder derived from the accessor ID that grants no access, and no Ethereum or Polygon node is reachable. Deleted accessors are removed immediately instead of passing through PENDING_DELETION.",
		"Hyperledger Fabric control plane only: CreateNetwork (with its first member), GetNetwork, ListNetworks, CreateMember, GetMember, ListMembers, UpdateMember, DeleteMember, CreateNode, GetNode, ListNodes, UpdateNode, DeleteNode, CreateProposal, GetProposal, ListProposals, ListProposalVotes, VoteOnProposal, ListInvitations and RejectInvitation. Only Fabric version 2.2, the one the current guide documents, is accepted, and Ethereum networks, including the public ones, are refused or not found. There is no ledger, peer, ordering service or certificate authority: no transaction, block or chaincode exists, and the endpoints, VpcEndpointServiceName and Fabric client credentials the real service returns are omitted rather than invented. Transaction and ledger queries belong to the separate managedblockchain-query service, which is not implemented.",
		"Resources are AVAILABLE as soon as they are created and removed as soon as they are deleted: there is no CREATING, UPDATING or DELETING period, no DELETED retention and no UNHEALTHY or FAILED state. DeleteMember removes the member and its nodes; deleting the network's last member also deletes the network with its proposals, votes and invitations, as the guide documents. Members join through proposals: CreateProposal (Invitations or Removals, not both; at most 20 actions, a simulator choice; Principal must be a 12-digit account ID and a removal must name a member of the network) records how many members the network has; only those members can vote, once each, and IllegalActionException answers a second vote, a vote by a member that joined later and a vote on a decided or expired proposal. The network's ApprovalThresholdPolicy is evaluated at each vote: APPROVED when YES votes times 100 exceed (GREATER_THAN) or reach (GREATER_THAN_OR_EQUAL_TO) ThresholdPercentage times the voter count, REJECTED when that can no longer happen, and EXPIRED on read once ProposalDurationInHours have passed (evaluated against the engine clock; no background work). An approved proposal acts in the same transaction: an invitation to this account becomes a PENDING invitation expiring ProposalDurationInHours later, an invitation to another account is kept in the proposal only because no other account exists in the process, and a removal deletes the member and its nodes; a removal of a member that no longer exists or of the network's last member fails that action and the proposal reads ACTION_FAILED. CreateMember needs a PENDING invitation of the same network (other states return InvalidRequestException) and marks it ACCEPTED; RejectInvitation marks it REJECTED. CreateNetwork requires all three ApprovalThresholdPolicy members because none has a documented default; a network stored by an earlier release without them still loads, lists and deletes, and CreateProposal on it returns InvalidRequestException.",
		"Limits: six networks per edition per Region (documented account quota for networks with a member), 5 members per Starter network and 14 per Standard network (CreateMember beyond that returns ResourceLimitExceededException), Starter nodes bc.t3.small or bc.t3.medium with at most 2 peer nodes per member, Standard nodes of the twelve documented types (bc.t3.small, medium, large and xlarge, bc.m5.large, xlarge, 2xlarge and 4xlarge, bc.c5.large, xlarge, 2xlarge and 4xlarge) with at most 3 per member, as listed on the Managed Blockchain pricing page. Edition has no default in the official model, so FrameworkConfiguration.Fabric.Edition is required. StateDB defaults to CouchDB. The administrator password is validated and never stored, a customer managed KmsKeyArn is refused because nothing is encrypted (KmsKeyArn reads AWS Owned KMS Key), and log publishing settings are stored and returned but nothing is published. TagResource, UntagResource and ListTagsForResource work for networks, members, nodes, proposals, invitations and accessors; network and proposal ARNs have an empty account segment, which the simulator accepts although the model's ResourceArn pattern needs five non-empty segments. A create request with tags is also checked as managedblockchain:TagResource on the new resource. CreateNode and ListNodes are evaluated on the member and the network ARN (an explicit denial on either wins); CreateMember, CreateProposal and ListProposals on the network ARN; GetProposal, ListProposalVotes and VoteOnProposal on the proposal ARN; RejectInvitation on the invitation ARN; ListInvitations on *. Lists return 10 networks or 20 members, nodes, proposals, votes or invitations by default (a simulator choice) and reject a NextToken from another operation, filter or Region; ClientRequestToken replays are honoured for 24 hours (the administrator password is not part of the replay fingerprint) and a reused token with other parameters returns InvalidRequestException (a simulator choice). Missing parents of ListMembers, ListNodes and ListProposalVotes return InvalidRequestException because those operations model no ResourceNotFoundException.",
	},
}

var appFabric = &Service{
	Model: "appfabric", Title: "AWS AppFabric", IAMPrefix: "appfabric", Issues: []int{88},
	Resources: []*Resource{
		{Kind: "appBundle", Shape: "AppBundle", Summary: "AppBundleSummary", ID: "uuid",
			ARN:       "arn:{partition}:appfabric:{region}:{account}:appbundle/{id}",
			ARNMember: "arn", Limit: appFabricBundleQuota, TagOnCreate: "TagResource",
			Aliases: map[string]string{"customerManagedKeyIdentifier": "customerManagedKeyArn"}},
		{Kind: "appAuthorization", Shape: "AppAuthorization", Summary: "AppAuthorizationSummary", Parent: "appBundle", ParentMember: "appBundleArn", ID: "uuid",
			ARN:       "arn:{partition}:appfabric:{region}:{account}:appbundle/{parent}/appauthorization/{id}",
			ARNMember: "appAuthorizationArn", Limit: appFabricAuthorizationQuota, TagOnCreate: "TagResource", CheckCreate: appFabricRegionQuota(appFabricAuthorizationQuota),
			Generate: map[string]any{"appBundleArn": "$parentArn", "status": "PendingConnect", "createdAt": "$now", "updatedAt": "$now"}},
		{Kind: "ingestion", Shape: "Ingestion", Summary: "IngestionSummary", Parent: "appBundle", ParentMember: "appBundleArn", ID: "uuid",
			ARN:       "arn:{partition}:appfabric:{region}:{account}:appbundle/{parent}/ingestion/{id}",
			ARNMember: "arn", Limit: appFabricIngestionQuota, TagOnCreate: "TagResource", CheckCreate: appFabricRegionQuota(appFabricIngestionQuota),
			Generate: map[string]any{"appBundleArn": "$parentArn", "state": "disabled", "createdAt": "$now", "updatedAt": "$now"}},
		{Kind: "ingestionDestination", Shape: "IngestionDestination", Summary: "IngestionDestinationSummary", Parent: "ingestion", ParentMember: "ingestionArn", ID: "uuid",
			ARN:       "arn:{partition}:appfabric:{region}:{account}:appbundle/{grandparent}/ingestion/{parent}/ingestiondestination/{id}",
			ARNMember: "arn", Limit: appFabricDestinationQuota, TagOnCreate: "TagResource",
			Generate: map[string]any{"ingestionArn": "$parentArn", "createdAt": "$now", "updatedAt": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateAppBundle", Kind: Create, Resource: "appBundle", Check: appBundleKey},
		{Name: "GetAppBundle", Kind: Read, Resource: "appBundle", Lookup: "appBundleIdentifier"},
		{Name: "ListAppBundles", Kind: List, Resource: "appBundle"},
		{Name: "DeleteAppBundle", Kind: Delete, Resource: "appBundle", Lookup: "appBundleIdentifier"},
		{Name: "CreateAppAuthorization", Kind: Create, Resource: "appAuthorization", Parent: "appBundleIdentifier", AuthorizeChain: true, AuthorizeParent: true,
			Accept: []string{"credential"}, Check: appFabricAuthorizationCreate},
		{Name: "GetAppAuthorization", Kind: Read, Resource: "appAuthorization", Parent: "appBundleIdentifier", AuthorizeChain: true, Lookup: "appAuthorizationIdentifier"},
		{Name: "ListAppAuthorizations", Kind: List, Resource: "appAuthorization", Parent: "appBundleIdentifier", AuthorizeChain: true, AuthorizeParent: true},
		{Name: "UpdateAppAuthorization", Kind: Update, Resource: "appAuthorization", Parent: "appBundleIdentifier", AuthorizeChain: true, Lookup: "appAuthorizationIdentifier",
			Fields: []string{"tenant"}, Accept: []string{"credential"}, Touch: []string{"updatedAt"}, Set: map[string]any{"status": "PendingConnect"},
			Merged: appFabricAuthorizationUpdate, CheckUpdate: appFabricTenantChange},
		{Name: "ConnectAppAuthorization", Kind: Update, Resource: "appAuthorization", Parent: "appBundleIdentifier", AuthorizeChain: true, Lookup: "appAuthorizationIdentifier",
			Hide: []string{"authRequest"}, Touch: []string{"updatedAt"}, Set: map[string]any{"status": "Connected"}, Record: appFabricConnect},
		{Name: "DeleteAppAuthorization", Kind: Delete, Resource: "appAuthorization", Parent: "appBundleIdentifier", AuthorizeChain: true, Lookup: "appAuthorizationIdentifier",
			CheckDelete: appFabricAuthorizationDelete},
		{Name: "CreateIngestion", Kind: Create, Resource: "ingestion", Parent: "appBundleIdentifier", AuthorizeChain: true, AuthorizeParent: true, Check: appFabricIngestionCreate},
		{Name: "GetIngestion", Kind: Read, Resource: "ingestion", Parent: "appBundleIdentifier", AuthorizeChain: true, Lookup: "ingestionIdentifier"},
		{Name: "ListIngestions", Kind: List, Resource: "ingestion", Parent: "appBundleIdentifier", AuthorizeChain: true, AuthorizeParent: true},
		{Name: "StartIngestion", Kind: Update, Resource: "ingestion", Parent: "appBundleIdentifier", AuthorizeChain: true, Lookup: "ingestionIdentifier",
			Touch: []string{"updatedAt"}, Set: map[string]any{"state": "enabled"}, Record: appFabricCollect},
		{Name: "StopIngestion", Kind: Update, Resource: "ingestion", Parent: "appBundleIdentifier", AuthorizeChain: true, Lookup: "ingestionIdentifier",
			Touch: []string{"updatedAt"}, Set: map[string]any{"state": "disabled"}},
		{Name: "DeleteIngestion", Kind: Delete, Resource: "ingestion", Parent: "appBundleIdentifier", AuthorizeChain: true, Lookup: "ingestionIdentifier", CheckDelete: appFabricIngestionDelete},
		{Name: "CreateIngestionDestination", Kind: Create, Resource: "ingestionDestination", Parent: "ingestionIdentifier", AuthorizeChain: true, Ancestor: "appBundleIdentifier", AuthorizeParent: true, Record: appFabricDestinationWritten},
		{Name: "GetIngestionDestination", Kind: Read, Resource: "ingestionDestination", Parent: "ingestionIdentifier", AuthorizeChain: true, Ancestor: "appBundleIdentifier", Lookup: "ingestionDestinationIdentifier"},
		{Name: "ListIngestionDestinations", Kind: List, Resource: "ingestionDestination", Parent: "ingestionIdentifier", AuthorizeChain: true, Ancestor: "appBundleIdentifier", AuthorizeParent: true},
		{Name: "UpdateIngestionDestination", Kind: Update, Resource: "ingestionDestination", Parent: "ingestionIdentifier", AuthorizeChain: true, Ancestor: "appBundleIdentifier", Lookup: "ingestionDestinationIdentifier",
			Fields: []string{"destinationConfiguration"}, Touch: []string{"updatedAt"}, Record: appFabricDestinationWritten},
		{Name: "DeleteIngestionDestination", Kind: Delete, Resource: "ingestionDestination", Parent: "ingestionIdentifier", AuthorizeChain: true, Ancestor: "appBundleIdentifier", Lookup: "ingestionDestinationIdentifier"},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: appFabricBounds,
}

// appBundleKey requires a key ARN because the stored member is the key ARN
// and the simulator does not resolve KMS key IDs for another service.
func appBundleKey(input map[string]any) error {
	if key, ok := input["customerManagedKeyIdentifier"].(string); ok && !strings.HasPrefix(key, "arn:") {
		return Failure("ValidationException", "Specify the customer managed key as a key ARN.")
	}
	return nil
}

var pinpoint = &Service{
	Model: "pinpoint", Title: "Amazon Pinpoint", IAMPrefix: "mobiletargeting", Issues: []int{97, 94},
	Resources: []*Resource{
		{Kind: "app", Shape: "ApplicationResponse", ID: "hex:32", ARN: "arn:{partition}:mobiletargeting:{region}:{account}:apps/{id}",
			ARNMember: "Arn", NameMember: "Name", IDMember: "Id", Limit: 100,
			Generate: map[string]any{"CreationDate": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateApp", Kind: Create, Resource: "app", From: "CreateApplicationRequest", Check: pinpointCreate},
		{Name: "GetApp", Kind: Read, Resource: "app", Lookup: "ApplicationId"},
		{Name: "DeleteApp", Kind: Delete, Resource: "app", Lookup: "ApplicationId"},
		{Name: "GetApps", Kind: List, Resource: "app", Handle: pushGetApps, Check: pushInput, Described: true},
		{Name: "UpdateGcmChannel", Kind: Native, Handle: pushChannelOp, Check: pushInput},
		{Name: "GetGcmChannel", Kind: Native, Handle: pushChannelOp, Check: pushInput},
		{Name: "DeleteGcmChannel", Kind: Native, Handle: pushChannelOp, Check: pushInput},
		{Name: "UpdateApnsChannel", Kind: Native, Handle: pushChannelOp, Check: pushInput},
		{Name: "GetApnsChannel", Kind: Native, Handle: pushChannelOp, Check: pushInput},
		{Name: "DeleteApnsChannel", Kind: Native, Handle: pushChannelOp, Check: pushInput},
		{Name: "SendMessages", Kind: Native, Handle: pushSend, Check: pushInput},
	},
	Bounds: []string{
		"AWS ended Amazon Pinpoint on October 30, 2026; push continues as AWS End User Messaging Push on the same API. Projects (CreateApp, GetApp, GetApps, DeleteApp; at most 100 per Region, the documented quota), the GCM (FCM) and APNs channels (Update, Get and Delete) and SendMessages to device addresses are implemented. Endpoints, segments, campaigns, journeys, analytics, templates, events, SendUsersMessages and the other channels (APNs sandbox and VoIP, Baidu, ADM, email, SMS, voice) return UnknownOperationException with HTTP 501. GetApps returns every project when PageSize is omitted; its token is the simulator's creation sequence.",
		"Channel credentials are checked for completeness (GCM: ApiKey for KEY, ServiceJson as one JSON object for TOKEN; APNs: Certificate with PrivateKey for CERTIFICATE, TokenKey, TokenKeyId, TeamId and BundleId for TOKEN) and are never stored or sent to Google or Apple: only which kinds were supplied is kept, so the authentication method needs credentials in that request or an earlier one. An omitted DefaultAuthenticationMethod is KEY for GCM (documented) and, for APNs, TOKEN when only token credentials are sent, otherwise CERTIFICATE; a new channel without Enabled is enabled (simulator choices). Version starts at 1 and grows by one per update; LastModifiedBy, Id and HasCredential are not returned.",
		"SendMessages accepts up to 100 addresses of channel type GCM or APNS with DefaultMessage, DefaultPushNotificationMessage, GCMMessage and APNSMessage, Context, RawContent (one JSON object), BodyOverride, TitleOverride and TraceId. Endpoints (sending to a stored endpoint ID, which AWS no longer supports), TemplateConfiguration, Substitutions, other channel messages and other channel types are refused with BadRequestException, as is a rendered payload over the documented 4 KB push quota, and nothing is recorded. No APNs or FCM request is made: an address whose channel exists and is enabled gets DeliveryStatus SUCCESSFUL, StatusCode 200 and a MessageId, meaning delivery to the local sink only; any other address gets PERMANENT_FAILURE with StatusCode 400 (simulator status codes and messages). OPT_OUT, DUPLICATE, THROTTLED and the temporary failures are never produced.",
		"Every address result is kept as a local delivery record (address, channel, status, rendered payload, request and trace IDs) that the team operator reads or clears at /_simulator/v1/push/sink/<region>/<project-id>/messages; there is no AWS API that returns sent messages. The newest 100 records per project are kept (simulator retention bound), and a project's channels and records are deleted with it. Projects refuse tags because the tagging APIs are not implemented. Text members with control characters other than tab and line breaks are refused with BadRequestException.",
	},
}

// pinpointCreate refuses control characters, then creation tags.
func pinpointCreate(input map[string]any) error {
	if err := pushText(input); err != nil {
		return err
	}
	return pinpointUntagged(input)
}

// pinpointUntagged refuses creation tags: the tagging APIs, which use a
// wrapped TagsModel payload, are not implemented, so tags could not be read.
func pinpointUntagged(input map[string]any) error {
	if request, _ := input["CreateApplicationRequest"].(map[string]any); request["tags"] != nil {
		return Failure("BadRequestException", "Project tags are not supported by the simulator.")
	}
	return nil
}

var smsVoice = &Service{
	Model: "pinpoint-sms-voice-v2", Title: "AWS End User Messaging SMS", IAMPrefix: "sms-voice", Issues: []int{95},
	Resources: []*Resource{
		{Kind: "configurationSet", Shape: "ConfigurationSetInformation", ID: "name",
			ARN:       "arn:{partition}:sms-voice:{region}:{account}:configuration-set/{name}",
			ARNMember: "ConfigurationSetArn", NameMember: "ConfigurationSetName", Unique: true, Limit: 25, TagOnCreate: "TagResource",
			Generate: map[string]any{"CreatedTimestamp": "$now", "EventDestinations": []any{}, "DefaultMessageFeedbackEnabled": false}},
		{Kind: "optOutList", Shape: "OptOutListInformation", ID: "name",
			ARN:       "arn:{partition}:sms-voice:{region}:{account}:opt-out-list/{name}",
			ARNMember: "OptOutListArn", NameMember: "OptOutListName", Unique: true, Limit: 25, TagOnCreate: "TagResource",
			Generate: map[string]any{"CreatedTimestamp": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateConfigurationSet", Kind: Create, Resource: "configurationSet", Check: smsTagRule, AuthorizeResource: smsAnyResource},
		{Name: "DescribeConfigurationSets", Kind: List, Resource: "configurationSet", Names: "ConfigurationSetNames"},
		{Name: "DeleteConfigurationSet", Kind: Delete, Resource: "configurationSet", Lookup: "ConfigurationSetName"},
		{Name: "CreateEventDestination", Kind: Native, Handle: smsCreateEventDestination, Check: smsCreateEventDestinationCheck, PassRoles: []string{"CloudWatchLogsDestination.IamRoleArn"}},
		{Name: "UpdateEventDestination", Kind: Native, Handle: smsUpdateEventDestination, Check: smsEventDestinationCheck, PassRoles: []string{"CloudWatchLogsDestination.IamRoleArn"}},
		{Name: "DeleteEventDestination", Kind: Native, Handle: smsDeleteEventDestination},
		{Name: "CreateOptOutList", Kind: Create, Resource: "optOutList", Check: smsOptOutListName, AuthorizeResource: smsAnyResource},
		{Name: "DescribeOptOutLists", Kind: List, Resource: "optOutList", Names: "OptOutListNames"},
		{Name: "DeleteOptOutList", Kind: Delete, Resource: "optOutList", Lookup: "OptOutListName"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn", Check: smsTagRule},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
		{Name: "RequestSenderId", Kind: Native, Handle: smsRequestSenderID, Check: smsRequestSenderCheck},
		{Name: "DescribeSenderIds", Kind: Native, Handle: smsDescribeSenderIDs, Check: smsDescribeCheck},
		{Name: "ReleaseSenderId", Kind: Native, Handle: smsReleaseSenderID},
		{Name: "CreatePool", Kind: Native, Handle: smsCreatePool, Check: smsCreatePoolCheck},
		{Name: "DescribePools", Kind: Native, Handle: smsDescribePools, Check: smsDescribeCheck},
		{Name: "DeletePool", Kind: Native, Handle: smsDeletePool},
		{Name: "AssociateOriginationIdentity", Kind: Native, Handle: smsAssociate},
		{Name: "DisassociateOriginationIdentity", Kind: Native, Handle: smsDisassociate},
		{Name: "ListPoolOriginationIdentities", Kind: Native, Handle: smsListPoolIdentities, Check: smsListPoolIdentitiesCheck},
		{Name: "SendTextMessage", Kind: Native, Handle: smsSendTextMessage, Check: smsSendCheck},
		{Name: "PutMessageFeedback", Kind: Native, Handle: smsPutMessageFeedback},
	},
	Bounds: []string{
		"Sender IDs, pools of sender IDs, configuration sets and opt-out lists are stored locally. No phone number, registration, verified destination number, keyword, protect configuration, opted-out number, spend limit or resource policy exists; RequestPhoneNumber, UpdatePool, UpdateSenderId, SendVoiceMessage, SendMediaMessage and every other unbound operation return UnknownOperationException with HTTP 501.",
		"RequestSenderId accepts the 22 countries that have a documented destination simulator phone number and plain sender ID support (AT, CH, CZ, DE, DK, EE, FI, FR, HK, IL, IT, JE, LU, MX, NL, NO, PK, PL, PT, RO, SE, SG). It answers ValidationException with Reason SENDER_ID_NOT_SUPPORTED for BE, BR, CA, CL, HU, TW and US, SENDER_ID_REQUIRES_REGISTRATION for AU, ES, GB and IN, and ValidationException without a Reason for every other country. A sender ID needs a letter, cannot start or end with a hyphen, and is alphanumeric only for France. A Singapore sender ID is recorded as sent, although AWS changes an unregistered one to LIKELY-SCAM. MonthlyLeasingPrice is always \"0.00\" and Registered is always false; MessageTypes is stored as sent, and AWS's default for an omitted list is not documented. DeletionProtectionEnabled true is refused for sender IDs and pools because the update operations are not implemented.",
		"A pool is created ACTIVE from one existing sender ID that supports the pool's MessageType (otherwise ConflictException MESSAGE_TYPE_MISMATCH) and reports OptOutListName Default, TwoWayEnabled, SelfManagedOptOutsEnabled and SharedRoutesEnabled false. A phone number identity answers ResourceNotFoundException. ReleaseSenderId of a pool member answers ConflictException SENDER_ID_ASSOCIATED_TO_POOL; disassociating the last identity of a pool answers ConflictException; DeletePool removes the pool and its associations and reports DELETING. Documented quotas per Region: 200 sender IDs, 25 pools, 100 origination identities per pool, each refused with ServiceQuotaExceededException. Describe filters and Owner are refused; a page holds MaxResults or the simulator's 100 items.",
		"SendTextMessage sends nothing outside the simulator. DestinationPhoneNumber must be one of the 66 destination simulator phone numbers of the AWS user guide (the random-outcome United States number is refused), OriginationIdentity is required and names a sender ID of the destination's country or a pool, whose first associated sender ID of that country is used (none: ConflictException NO_ORIGINATION_IDENTITIES_FOUND). The message is stored in the Region's local sink and its delivery is simulated: TEXT_QUEUED (status QUEUED) when it is accepted, TEXT_PENDING (PENDING) after one second and, after two, the documented outcome of its number, TEXT_SUCCESSFUL (SUCCESSFUL) or, for a Failure number, TEXT_UNKNOWN (UNKNOWN). The two intervals and TEXT_UNKNOWN are the simulator's choice, and the record and every event say that nothing was sent to a carrier. No opt-out, sandbox, price, throughput or message-type check is made. Keyword, MaxPrice, TimeToLive, Context, DestinationCountryParameters, ProtectConfigurationId and DryRun true are refused with ValidationException. A named configuration set must exist and is recorded.",
		"CreateEventDestination, UpdateEventDestination and DeleteEventDestination keep up to 5 event destinations per configuration set. Each state of a message sent with the configuration set is published to the enabled event destinations whose MatchingEventTypes match it at that time: a Standard SNS topic of the Region whose policy allows sms-voice.amazonaws.com, or a CloudWatch Logs log group of the Region, written with the destination's IAM role to the log stream <configuration set>/<event destination> (the simulator's name). One attempt is made per state and event destination, and the local sink record shows its result; deleting the record drops its remaining events. KinesisFirehoseDestination and TEXT_SENT are refused with ValidationException, and no event reaches the EventBridge default bus. VOICE_* and MEDIA_* event types are stored but never occur. Creating or updating a CloudWatch Logs destination also checks iam:PassRole on its role.",
		"A message sent with MessageFeedbackEnabled true has a feedback record: PENDING until PutMessageFeedback sets RECEIVED or FAILED, and FAILED once one hour has passed without a status, evaluated when it is read. PutMessageFeedback answers ResourceNotFoundException for an unknown message and for one sent without feedback, and accepts a later status at any time. The sink holds at most 100 messages per Region (the simulator's bound; a further send answers ServiceQuotaExceededException) until the team operator deletes them at /_simulator/v1/sms/sink/<region>/messages, the only place records are read: the service has no operation that returns a message. AccessDeniedException is HTTP 400, as the API reference states. RequestSenderId, CreatePool, CreateConfigurationSet and CreateOptOutList with Tags also check sms-voice:TagResource on the new resource, as the service authorization reference lists. Tag keys starting with aws: in any letter case and NUL in tag keys or values are refused with ValidationException FIELD_VALIDATION_FAILED on those operations and TagResource; UntagResource still removes such keys. Client tokens replay the original result for 24 hours and answer ConflictException for a different request.",
	},
}

// smsOptOutListName reserves the name of the account's default opt-out list,
// which AWS creates itself and the simulator does not model.
func smsOptOutListName(input map[string]any) error {
	if input["OptOutListName"] == "Default" {
		return Failure("ValidationException", "The Default opt-out list is reserved and not modeled by the simulator.")
	}
	return smsTagRule(input)
}

var sesV2 = &Service{
	Model: "sesv2", Title: "Amazon Simple Email Service", IAMPrefix: "ses", Issues: []int{98},
	Resources: []*Resource{
		{Kind: "configurationSet", Shape: "GetConfigurationSetResponse", ID: "name",
			ARN:        "arn:{partition}:ses:{region}:{account}:configuration-set/{name}",
			NameMember: "ConfigurationSetName", Unique: true, Limit: 100},
		{Kind: "contactList", Shape: "GetContactListResponse", Summary: "ContactList", ID: "name",
			ARN:        "arn:{partition}:ses:{region}:{account}:contact-list/{name}",
			NameMember: "ContactListName", Unique: true, Limit: 1,
			Generate: map[string]any{"CreatedTimestamp": "$now", "LastUpdatedTimestamp": "$now"}},
		{Kind: "emailTemplate", Shape: "GetEmailTemplateResponse", Summary: "EmailTemplateMetadata", ID: "name",
			ARN:        "arn:{partition}:ses:{region}:{account}:template/{name}",
			NameMember: "TemplateName", Unique: true, Limit: 100,
			Generate: map[string]any{"CreatedTimestamp": "$now"}},
		{Kind: "domainIdentity", Shape: "GetEmailIdentityResponse", Summary: "IdentityInfo", ID: "name", NameMember: "EmailIdentity", ARN: "arn:{partition}:ses:{region}:{account}:identity/{name}", Unique: true, Limit: 100},
	},
	Ops: []Op{
		{Name: "SendEmail", Kind: Put, Resource: "domainIdentity", Lookup: "FromEmailAddress"},
		{Name: "CreateEmailIdentity", Kind: Create, Resource: "domainIdentity"},
		{Name: "GetEmailIdentity", Kind: Read, Resource: "domainIdentity", Lookup: "EmailIdentity"},
		{Name: "ListEmailIdentities", Kind: List, Resource: "domainIdentity"},
		{Name: "DeleteEmailIdentity", Kind: Delete, Resource: "domainIdentity", Lookup: "EmailIdentity"},
		{Name: "CreateConfigurationSet", Kind: Create, Resource: "configurationSet"},
		{Name: "GetConfigurationSet", Kind: Read, Resource: "configurationSet", Lookup: "ConfigurationSetName"},
		{Name: "ListConfigurationSets", Kind: List, Resource: "configurationSet", ListValue: "ConfigurationSetName"},
		{Name: "DeleteConfigurationSet", Kind: Delete, Resource: "configurationSet", Lookup: "ConfigurationSetName"},
		{Name: "CreateContactList", Kind: Create, Resource: "contactList"},
		{Name: "GetContactList", Kind: Read, Resource: "contactList", Lookup: "ContactListName"},
		{Name: "ListContactLists", Kind: List, Resource: "contactList"},
		{Name: "UpdateContactList", Kind: Update, Resource: "contactList", Lookup: "ContactListName",
			Fields: []string{"Topics", "Description"}, Replaces: true, Touch: []string{"LastUpdatedTimestamp"}},
		{Name: "DeleteContactList", Kind: Delete, Resource: "contactList", Lookup: "ContactListName"},
		{Name: "CreateEmailTemplate", Kind: Create, Resource: "emailTemplate"},
		// Keep GetEmailTemplate as the Console's primary detail read.
		{Name: "TestRenderEmailTemplate", Kind: Read, Resource: "emailTemplate", Lookup: "TemplateName", Accept: []string{"TemplateData"}},
		{Name: "GetEmailTemplate", Kind: Read, Resource: "emailTemplate", Lookup: "TemplateName"},
		{Name: "ListEmailTemplates", Kind: List, Resource: "emailTemplate"},
		{Name: "UpdateEmailTemplate", Kind: Update, Resource: "emailTemplate", Lookup: "TemplateName", Fields: []string{"TemplateContent"}},
		{Name: "DeleteEmailTemplate", Kind: Delete, Resource: "emailTemplate", Lookup: "TemplateName"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"SES v2 domain identities are limited to lowercase names under .test with one existing exact local public Route 53 zone. Three Easy DKIM CNAME records in the captured zone establish local DNS control. Get and List recheck records. Verification uses the local database without external DNS or DKIM signing. Page sizes and live identities are limited to 100 per region.",
		"Configuration sets, one contact list and email templates are stored locally. UpdateContactList replaces the description and the topics: one left out of the request is removed. TestRenderEmailTemplate previews stored subject, text and HTML as MIME using flat string replacements in simple {{name}} tags. Advanced Handlebars forms, missing values, header control characters and previews larger than 256 KiB are rejected. Template preview does not send a message.",
		"SendEmail accepts one current verified .test sender and one To recipient at inbox.ses.test. Use a UTF-8 Simple subject with Text and/or Html, or a stored TemplateName and flat TemplateData. The in-process mailbox inbox@inbox.ses.test stores the complete message, and other local mailboxes refuse it. One accepted submission receives one MessageId. The local operator may inspect or delete up to 100 saved receipts per region, with 256 KiB per MIME message. Raw email, SMTP, external destinations, bulk delivery and GetMessageInsights are unsupported.",
		"Individual email address identities, identity tags and configuration options, DKIM signing, dedicated IPs, contacts, suppression lists, event destinations, the Put*Options operations and account settings are unsupported. Configuration sets keep the options given at creation and refuse PageSize.",
	},
}
