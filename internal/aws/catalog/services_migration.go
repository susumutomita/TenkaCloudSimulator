package catalog

import (
	"bytes"
	"slices"
)

// Reviewed bounded specifications for migration and transfer services. Each
// binds only official operations whose effect is stored configuration: no
// mainframe workload runs, no migration tool reports, no file moves and no
// instance launches. Source servers (source_servers.go) hold real disk blocks,
// which the team operator supplies in place of a replication agent.

// mainframeModernization serves AWS Mainframe Modernization applications
// with their stored versions, runtime environments whose networking is checked in
// the native EC2 store, and the batch jobs of deployed applications, which the
// interpreter of internal/aws/mainframe runs.
var mainframeModernization = &Service{
	Model: "m2", Title: "AWS Mainframe Modernization", IAMPrefix: "m2", Issues: []int{231},
	Resources: []*Resource{
		{Kind: "application", Shape: "GetApplicationResponse", Summary: "ApplicationSummary", ID: "alnum:10",
			ARN:       "arn:{partition}:m2:{region}:{account}:app/{id}",
			ARNMember: "applicationArn", NameMember: "name", IDMember: "applicationId", Unique: true, Limit: 20, TagOnCreate: "TagResource",
			Generate: map[string]any{"creationTime": "$now", "status": "Created", "applicationVersion": 1, "versionStatus": "Available",
				"latestVersion": map[string]any{"applicationVersion": 1, "creationTime": "$now", "status": "Available"}}},
		{Kind: "environment", Shape: "GetEnvironmentResponse", Summary: "EnvironmentSummary", ID: "alnum:10",
			ARN:       "arn:{partition}:m2:{region}:{account}:env/{id}",
			ARNMember: "environmentArn", NameMember: "name", IDMember: "environmentId", Unique: true, Limit: 20, TagOnCreate: "TagResource",
			Generate: map[string]any{"creationTime": "$now", "status": "Available"}},
	},
	Ops: []Op{
		{Name: "CreateApplication", Kind: Create, Resource: "application", Accept: []string{"definition"}, Check: m2CreateApplication, AuthorizeResource: m2Wildcard},
		{Name: "GetApplication", Kind: Read, Resource: "application", Lookup: "applicationId", Match: []string{"applicationId"}},
		{Name: "ListApplications", Kind: List, Resource: "application", Filters: map[string]string{"environmentId": "environmentId"}, ListRequiresWildcard: true},
		{Name: "UpdateApplication", Kind: Update, Resource: "application", Lookup: "applicationId", Match: []string{"applicationId"}, Fields: []string{"description"},
			Guard:  m2ReadUpdate,
			Accept: []string{"currentApplicationVersion", "definition"}, Touch: []string{"updateTime"}, Check: m2UpdateApplication, Merged: m2NewVersion},
		{Name: "DeleteApplication", Kind: Delete, Resource: "application", Lookup: "applicationId", Match: []string{"applicationId"}, Record: m2NotRunning},
		{Name: "ListApplicationVersions", Kind: Native, Handle: m2ListApplicationVersions},
		{Name: "GetApplicationVersion", Kind: Native, Handle: m2GetApplicationVersion},
		{Name: "CreateEnvironment", Kind: Create, Resource: "environment", Check: m2CreateEnvironment, AuthorizeResource: m2Wildcard},
		{Name: "GetEnvironment", Kind: Read, Resource: "environment", Lookup: "environmentId", Match: []string{"environmentId"}},
		{Name: "ListEnvironments", Kind: List, Resource: "environment", Filters: map[string]string{"engineType": "engineType"}, ListRequiresWildcard: true},
		{Name: "UpdateEnvironment", Kind: Update, Resource: "environment", Lookup: "environmentId", Match: []string{"environmentId"},
			Fields: []string{"instanceType", "preferredMaintenanceWindow"}, Accept: []string{"desiredCapacity", "forceUpdate", "applyDuringMaintenanceWindow"}, Check: m2UpdateEnvironment, Merged: m2ResizeEnvironment, Record: m2EnvironmentChange},
		{Name: "DeleteEnvironment", Kind: Delete, Resource: "environment", Lookup: "environmentId", Match: []string{"environmentId"}, Record: m2Vacant},
		{Name: "CreateDeployment", Kind: Native, Handle: m2CreateDeployment},
		{Name: "GetDeployment", Kind: Native, Handle: m2Get("deployment", "deploymentId")},
		{Name: "ListDeployments", Kind: Native, Handle: m2List("deployment", "deployments")},
		{Name: "DeleteApplicationFromEnvironment", Kind: Native, Handle: m2DeleteApplicationFromEnvironment},
		{Name: "StartApplication", Kind: Native, Handle: m2StartApplication},
		{Name: "StopApplication", Kind: Native, Handle: m2StopApplication},
		{Name: "ListBatchJobDefinitions", Kind: Native, Handle: m2ListBatchJobDefinitions},
		{Name: "StartBatchJob", Kind: Native, Handle: m2StartBatchJob, Check: m2CheckStartBatchJob},
		{Name: "GetBatchJobExecution", Kind: Native, Handle: m2Get("job", "executionId")},
		{Name: "ListBatchJobExecutions", Kind: Native, Handle: m2List("job", "batchJobExecutions")},
		{Name: "CancelBatchJobExecution", Kind: Native, Handle: m2CancelBatchJobExecution, Check: m2NoSecret},
		{Name: "CreateDataSetImportTask", Kind: Native, Handle: m2CreateDataSetImportTask, Check: m2CheckImport},
		{Name: "GetDataSetImportTask", Kind: Native, Handle: m2Get("import", "taskId")},
		{Name: "ListDataSetImportHistory", Kind: Native, Handle: m2List("import", "dataSetImportTasks")},
		{Name: "CreateDataSetExportTask", Kind: Native, Handle: m2CreateDataSetExportTask, Check: m2CheckExport},
		{Name: "GetDataSetExportTask", Kind: Native, Handle: m2Get("export", "taskId")},
		{Name: "ListDataSetExportHistory", Kind: Native, Handle: m2List("export", "dataSetExportTasks")},
		{Name: "GetDataSetDetails", Kind: Native, Handle: m2GetDataSetDetails},
		{Name: "ListDataSets", Kind: Native, Handle: m2ListDataSets},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: m2TagResource},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"The simulator runs the batch jobs of a deployed microfocus application with its own interpreter for a subset of JCL, COBOL and the usual utilities, not with the Rocket Software or AWS Transform runtime. It has no CICS transactions, no instance, load balancer or listener, and no bluage runtime. UpdateEnvironment immediately changes the maintenance window, and on an environment without deployments also the instance type and the desired capacity of an existing high availability configuration (0 to 12). It refuses forced or scheduled changes and engine upgrades. ListEngineVersions, ListBatchJobRestartPoints, GetSignedBluinsightsUrl and every other official operation return UnknownOperationException with HTTP 501.",
		"CreateApplication and UpdateApplication read the files directly in jcl-file-location, and the COBOL sources (.cbl, .cob) and COPY members (.cpy) directly in the ${source-id} folders of program-path, from the local S3 with the s3:ListBucket and s3:GetObject permissions of the caller. AWS runs compiled programs from Amazon EFS there; the simulator interprets sources and skips the folders of a file system. Each version keeps its own copy of at most 200 files and 512 KiB, all versions of the account at most 16 MiB. All programs of a version with their COPY members have at most 2 MiB and 50,000 words. A COBOL statement outside the subset refuses the version with ValidationException, its program and its line.",
		"CreateDeployment ends at once and refuses a bluage application, a version without batch-settings, a running application and an application that is deployed to another environment. The application is then Ready, Running after StartApplication, Stopped after StopApplication and Created again after DeleteApplicationFromEnvironment. StopApplication refuses while batch jobs are unfinished, unless forceStop cancels them. A running application cannot be deleted, nor an environment that has a deployed application.",
		"StartBatchJob takes a fileBatchJobIdentifier with a JCL file of the deployed version and at most 50 jobParams, which give JCL symbols that the job does not set. Script, S3 and restart identifiers, folderPath and authSecretsManagerArn are refused, as is JCL outside the subset. Jobs run one at a time in the order of submission; an application has at most 10 unfinished jobs and remembers 200. A job has at most 5,000,000 units of work, 30 seconds, 100 steps, 256 KiB of SYSOUT and 32 MiB of memory for everything that it reads, writes and translates. Return code 0 is Succeeded, 1 to 4 Succeeded With Warning, anything else and every abend Failed. Nothing that a job did is stored before its end, so a job that the simulator was stopped in runs again, once: after a second beginning without an end it is Failed.",
		"The SYSOUT of a job is one stream of the CloudWatch Logs group /aws/m2/<applicationId>/BatchJobLogs, a name that the simulator chose, with at most 500 lines. The newest 10 groups stay, each with its newest 10 streams and 512 KiB.",
		"Data sets are sequential, with records of one length in ASCII. Imports take the formats F, FB and LSEQ from one S3 object each with the s3:GetObject permission of the caller, exports write the records to one object with s3:PutObject; both end at once and need a deployed application without unfinished jobs. VSAM, GDG and partitioned data sets, EBCDIC, a list of data sets in Amazon S3 and kmsKeyId are refused. A task has at most 20 data sets, a data set 1 MiB, an application 100 data sets and the account 32 MiB of them.",
		"Applications and environments are limited by the documented quotas of 20 per Region (Max Applications Per AWS Account and Max Environments Per AWS Account, AWS Mainframe Modernization endpoints and quotas) and answer ServiceQuotaExceededException with HTTP 402. Application names are unique within the Region and environment names within the account, as the model documents for environments. The applicationId and environmentId are 10 character simulator identifiers. The names filter of ListApplications and ListEnvironments is refused with ValidationException instead of being ignored.",
		"The application definition must be inline content holding exactly one JSON object; s3Location is refused with ValidationException. CreateApplication stores version 1 and every UpdateApplication stores the next version, keeping its definition content and the application description; a request without a definition copies the previous version's content. ListApplicationVersions and GetApplicationVersion return stored versions with status Available and definitionContent. An application keeps at most 25 versions, a simulator limit refused with ValidationException. UpdateApplication refuses a currentApplicationVersion other than the latest version with ConflictException.",
		"Applications stored by the earlier catalog release keep loading: their versions were stored without definitions, so GetApplicationVersion answers ResourceNotFoundException for them, ListApplicationVersions does not list them, and UpdateApplication needs a definition until a version with content exists.",
		"CreateApplication checks m2:CreateApplication on *, iam:PassRole on roleArn and m2:TagResource on the new application when tags are given; kmsKeyId is refused. CreateEnvironment checks m2:CreateEnvironment on * and m2:TagResource when tags are given. Tag keys starting with aws: in any letter case are refused on create and TagResource.",
		"CreateEnvironment requires engineVersion (the simulator has no engine version catalog), subnetIds and securityGroupIds (it does not choose a default VPC). Every subnet and security group must exist in the native EC2 store of the Region and lie in one VPC, which is reported as vpcId; Availability Zones, IPv6 addressing for networkType dual, instance types and engine versions are not checked against AWS. kmsKeyId and storageConfigurations are refused. preferredMaintenanceWindow must have the format ddd:hh24:mi-ddd:hh24:mi and be shorter than 24 hours; when it is omitted none is assigned. highAvailabilityConfig desiredCapacity is between 1 and 100 and above the documented quota of 12 instances per high availability environment answers ServiceQuotaExceededException. An environment is Available as soon as it is created and is deleted at once; actualCapacity, loadBalancerArn and pendingMaintenance are never reported.",
		"DeleteApplication and DeleteEnvironment do not model ResourceNotFoundException, so deleting a missing application or environment fails with ValidationException. The client tokens of CreateEnvironment, CreateDeployment and the data set tasks are remembered for one hour, as their documentation states, and a CreateApplication client token for 24 hours.",
	},
}

// migrationHub serves progress update streams and the migration tasks
// imported into them as stored tracking records.
var migrationHub = &Service{
	Model: "mgh", Title: "AWS Migration Hub", IAMPrefix: "mgh", Issues: []int{232},
	Resources: []*Resource{
		{Kind: "progressUpdateStream", Shape: "ProgressUpdateStreamSummary", ID: "name",
			ARN:        "arn:{partition}:mgh:{region}:{account}:progressUpdateStream/{name}",
			NameMember: "ProgressUpdateStreamName", Unique: true, Limit: 100, Cascade: true},
		{Kind: "migrationTask", Shape: "MigrationTask", ID: "name", Parent: "progressUpdateStream",
			ARN:        "arn:{partition}:mgh:{region}:{account}:progressUpdateStream/{parentName}/migrationTask/{name}",
			NameMember: "MigrationTaskName", Unique: true, Limit: 200,
			Generate: map[string]any{"ProgressUpdateStream": "$parentName", "UpdateDateTime": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateProgressUpdateStream", Kind: Create, Resource: "progressUpdateStream"},
		{Name: "ListProgressUpdateStreams", Kind: List, Resource: "progressUpdateStream"},
		{Name: "DeleteProgressUpdateStream", Kind: Delete, Resource: "progressUpdateStream", Lookup: "ProgressUpdateStreamName"},
		{Name: "ImportMigrationTask", Kind: Create, Resource: "migrationTask", Parent: "ProgressUpdateStream"},
		{Name: "DescribeMigrationTask", Kind: Read, Resource: "migrationTask", Parent: "ProgressUpdateStream", Lookup: "MigrationTaskName"},
		{Name: "NotifyMigrationTaskState", Kind: Update, Resource: "migrationTask", Parent: "ProgressUpdateStream", Lookup: "MigrationTaskName", Handle: migrationWorkflow},
		{Name: "ListMigrationTasks", Kind: List, Handle: migrationWorkflow},
		{Name: "ListMigrationTaskUpdates", Kind: List, Resource: "migrationTask", Parent: "ProgressUpdateStream", Lookup: "MigrationTaskName", Handle: migrationWorkflow},
		{Name: "AssociateDiscoveredResource", Kind: Put, Resource: "migrationTask", Parent: "ProgressUpdateStream", Lookup: "MigrationTaskName", Handle: migrationWorkflow},
		{Name: "ListDiscoveredResources", Kind: List, Resource: "migrationTask", Parent: "ProgressUpdateStream", Lookup: "MigrationTaskName", Handle: migrationWorkflow},
		{Name: "DisassociateDiscoveredResource", Kind: Delete, Resource: "migrationTask", Parent: "ProgressUpdateStream", Lookup: "MigrationTaskName", Handle: migrationWorkflow},
		{Name: "NotifyApplicationState", Kind: Update, Lookup: "ApplicationId", Handle: migrationWorkflow},
		{Name: "DescribeApplicationState", Kind: Read, Lookup: "ApplicationId", Handle: migrationWorkflow},
		{Name: "ListApplicationStates", Kind: List, Handle: migrationWorkflow},
	},
	Bounds: []string{
		"Import local server and application membership from a same-Region native S3 CSV using the bounded Application Discovery Service. Migration Hub accepts the stored server IDs for task associations and the stored application IDs for application notifications. Metadata operations do not run a discovery agent or migrate a workload.",
		"Task history records successful notifications and expires list cursors after 24 hours. Stream deletion removes its tasks, history and discovered-resource associations. Existing task state remains readable, and past notifications are not fabricated. Application state is explicitly reported; before the first report an imported application is NOT_STARTED with no last-updated timestamp.",
		"The shared inventory and application workflow uses us-east-1 as the local home Region. Existing independent stream and task records remain regional. Local limits are 100 streams, 200 tasks per stream, 100 associations per task and 1000 reported updates per task. DryRun returns the modeled permission result without mutation; no migration tool, agent, VM, subtool or AWS account is contacted.",
	},
}

// transferFamily serves AWS Transfer Family workflows, AS2 profiles,
// connectors, servers, service-managed users and accesses as stored
// configuration. An SFTP server with service-managed users also has an endpoint
// for Amazon S3 (transfer_sftp.go); no other protocol does.
var transferFamily = &Service{
	Model: "transfer", Title: "AWS Transfer Family", IAMPrefix: "transfer", Issues: []int{233}, Ports: transferPorts,
	Resources: []*Resource{
		{Kind: "workflow", Shape: "DescribedWorkflow", Summary: "ListedWorkflow", ID: "alnum:17:w-",
			ARN:       "arn:{partition}:transfer:{region}:{account}:workflow/{id}",
			ARNMember: "Arn", IDMember: "WorkflowId", Limit: 50},
		{Kind: "profile", Shape: "DescribedProfile", Summary: "ListedProfile", ID: "hex:17:p-",
			ARN:       "arn:{partition}:transfer:{region}:{account}:profile/{id}",
			ARNMember: "Arn", IDMember: "ProfileId", Limit: 100},
		{Kind: "connector", Shape: "DescribedConnector", Summary: "ListedConnector", ID: "hex:17:c-",
			ARN:       "arn:{partition}:transfer:{region}:{account}:connector/{id}",
			ARNMember: "Arn", IDMember: "ConnectorId", Limit: 100,
			Generate: map[string]any{"Status": "PENDING", "EgressType": "SERVICE_MANAGED"}},
		{Kind: "server", Shape: "DescribedServer", Summary: "ListedServer", ID: "hex:17:s-",
			ARN:       "arn:{partition}:transfer:{region}:{account}:server/{id}",
			ARNMember: "Arn", IDMember: "ServerId", Limit: 20, Cascade: true,
			Generate: map[string]any{"State": "OFFLINE", "UserCount": 0, "Domain": "S3", "EndpointType": "PUBLIC",
				"IdentityProviderType": "SERVICE_MANAGED", "Protocols": []any{"SFTP"}}},
		// Users and accesses are served by transferPrincipals; they are declared
		// so that deleting a server deletes them, as the user guide documents.
		{Kind: "user", Shape: "DescribedUser", Summary: "ListedUser", Parent: "server", ParentMember: "ServerId", ID: "name",
			ARN:       "arn:{partition}:transfer:{region}:{account}:user/{parent}/{name}",
			ARNMember: "Arn", NameMember: "UserName", Limit: transferMaxUsers},
		// An access has no ARN in AWS. The template is its storage identity only:
		// transferTaggable keeps it out of the tag operations.
		{Kind: "access", Shape: "DescribedAccess", Summary: "ListedAccess", Parent: "server", ParentMember: "ServerId", ID: "name",
			ARN:      "arn:{partition}:transfer:{region}:{account}:access/{parent}/{name}",
			IDMember: "ExternalId", Limit: transferMaxAccesses},
	},
	Ops: []Op{
		{Name: "CreateWorkflow", Kind: Create, Resource: "workflow", Check: transferWorkflow},
		{Name: "DescribeWorkflow", Kind: Read, Resource: "workflow", Lookup: "WorkflowId"},
		{Name: "ListWorkflows", Kind: List, Resource: "workflow"},
		{Name: "DeleteWorkflow", Kind: Delete, Resource: "workflow", Lookup: "WorkflowId"},
		{Name: "CreateProfile", Kind: Create, Resource: "profile", Check: transferProfile},
		{Name: "DescribeProfile", Kind: Read, Resource: "profile", Lookup: "ProfileId"},
		{Name: "ListProfiles", Kind: List, Resource: "profile", Filters: map[string]string{"ProfileType": "ProfileType"}},
		{Name: "UpdateProfile", Kind: Update, Resource: "profile", Lookup: "ProfileId", Fields: []string{"CertificateIds"}},
		{Name: "DeleteProfile", Kind: Delete, Resource: "profile", Lookup: "ProfileId"},
		{Name: "CreateConnector", Kind: Create, Resource: "connector", Check: transferConnectorCreate},
		{Name: "DescribeConnector", Kind: Read, Resource: "connector", Lookup: "ConnectorId"},
		{Name: "ListConnectors", Kind: List, Resource: "connector"},
		{Name: "UpdateConnector", Kind: Update, Resource: "connector", Lookup: "ConnectorId",
			Fields: []string{"Url", "As2Config", "AccessRole", "LoggingRole", "SftpConfig", "SecurityPolicyName"}, Check: transferConnector},
		{Name: "DeleteConnector", Kind: Delete, Resource: "connector", Lookup: "ConnectorId"},
		{Name: "CreateServer", Kind: Create, Resource: "server", Check: transferServerCreate},
		{Name: "DescribeServer", Kind: Read, Resource: "server", Lookup: "ServerId", Handle: transferServers, Described: true},
		{Name: "ListServers", Kind: List, Resource: "server", Handle: transferServers, Described: true},
		{Name: "StartServer", Kind: Native, Handle: transferSwitch},
		{Name: "StopServer", Kind: Native, Handle: transferSwitch},
		{Name: "UpdateServer", Kind: Update, Resource: "server", Lookup: "ServerId",
			Fields: []string{"Certificate", "ProtocolDetails", "EndpointDetails", "EndpointType", "IdentityProviderDetails", "IdentityProviderType",
				"LoggingRole", "PostAuthenticationLoginBanner", "PreAuthenticationLoginBanner", "Protocols", "SecurityPolicyName", "WorkflowDetails",
				"StructuredLogDestinations", "S3StorageOptions", "IpAddressType"},
			Merged: func(document, _ map[string]any) error { return transferServerRules(document) }},
		{Name: "DeleteServer", Kind: Delete, Resource: "server", Lookup: "ServerId"},
		// The user and access operations are served by transferPrincipals. The
		// kinds and lookups only publish them to the console descriptors.
		{Name: "CreateUser", Kind: Create, Resource: "user", Parent: "ServerId", Handle: transferPrincipals, Described: true},
		{Name: "DescribeUser", Kind: Read, Resource: "user", Parent: "ServerId", Lookup: "UserName", Handle: transferPrincipals, Described: true},
		{Name: "ListUsers", Kind: List, Resource: "user", Parent: "ServerId", Handle: transferPrincipals, Described: true},
		{Name: "UpdateUser", Kind: Update, Resource: "user", Parent: "ServerId", Lookup: "UserName", Handle: transferPrincipals, Described: true,
			Fields: []string{"HomeDirectory", "HomeDirectoryType", "HomeDirectoryMappings", "Policy", "PosixProfile", "Role"}},
		{Name: "DeleteUser", Kind: Delete, Resource: "user", Parent: "ServerId", Lookup: "UserName", Handle: transferPrincipals, Described: true},
		{Name: "ImportSshPublicKey", Kind: Native, Handle: transferPrincipals},
		{Name: "DeleteSshPublicKey", Kind: Native, Handle: transferPrincipals},
		{Name: "CreateAccess", Kind: Create, Resource: "access", Parent: "ServerId", Handle: transferPrincipals, Described: true},
		{Name: "DescribeAccess", Kind: Read, Resource: "access", Parent: "ServerId", Lookup: "ExternalId", Handle: transferPrincipals, Described: true},
		{Name: "ListAccesses", Kind: List, Resource: "access", Parent: "ServerId", Handle: transferPrincipals, Described: true},
		{Name: "UpdateAccess", Kind: Update, Resource: "access", Parent: "ServerId", Lookup: "ExternalId", Handle: transferPrincipals, Described: true,
			Fields: []string{"HomeDirectory", "HomeDirectoryType", "HomeDirectoryMappings", "Policy", "PosixProfile", "Role"}},
		{Name: "DeleteAccess", Kind: Delete, Resource: "access", Parent: "ServerId", Lookup: "ExternalId", Handle: transferPrincipals, Described: true},
		{Name: "TagResource", Kind: Tag, Lookup: "Arn", Check: transferTaggable},
		{Name: "UntagResource", Kind: Untag, Lookup: "Arn", Check: transferTaggable},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "Arn", Check: transferTaggable},
	},
	Bounds: []string{
		"Workflows, AS2 profiles and connectors are stored configuration. A connector stays PENDING and never becomes ACTIVE, because nothing is provisioned. A server has an SFTP endpoint when its Protocols is SFTP alone, its EndpointType PUBLIC, its IdentityProviderType SERVICE_MANAGED, its Domain S3 and its SftpAuthenticationMethods demands no password: a TCP port on 127.0.0.1 only, listed with its number by GET /_simulator/v1/local-ports, while the simulator listens on loopback with authentication. State is ONLINE exactly while clients can connect, STOPPING for up to a second after StopServer, and OFFLINE otherwise; StartServer refuses every other server with InvalidRequestException. No host name is invented. StartFileTransfer, ListFileTransferResults, StartDirectoryListing, StartRemoteDelete, StartRemoteMove, TestConnection, TestIdentityProvider, workflow executions and every other official operation without a binding return UnknownOperationException with HTTP 501. No workflow step runs, also not after an upload.",
		"SFTP clients sign in only with the private key of an SSH public key of a service-managed user; passwords, the user root, commands, shells, SCP and forwarding are refused, and an unknown user and a wrong key get the same answer. The server, the user and the key are checked again for each request. Every request on objects of the local S3, also a read from an open file, needs the action (s3:GetObject, s3:PutObject, s3:DeleteObject, s3:ListBucket) both from the IAM role of the user, which must trust transfer.amazonaws.com without a condition, and from its session Policy, in which the documented transfer variables are replaced and s3:prefix conditions are evaluated; a Policy that the simulator's IAM cannot evaluate allows nothing. PATH and LOGICAL home directories are applied. Files are read as a whole at open and written as one object at close; a missing part, a refused part or a lost connection stores nothing, where AWS keeps the part that arrived. Appending, random access writes, renaming directories, replacing by a rename, links and SFTP extensions are refused, and SETSTAT is unless SetStatOption is ENABLE_NO_OP. Simulator limits: 8 MiB per file, 64 open files and directories and 256 KiB per request in a session, 128 MiB in memory for the clients of all ports together, and 2 seconds of the database at a time, besides the limits of every local port; as in AWS, a connection carries at most 10 sessions. SecurityPolicyName does not change the algorithms, LoggingRole and StructuredLogDestinations receive no log, and IpAddressType DUALSTACK and DirectoryListingOptimization have no effect.",
		"CreateUser, DescribeUser, ListUsers, UpdateUser, DeleteUser, ImportSshPublicKey and DeleteSshPublicKey manage service-managed users of a server whose IdentityProviderType is SERVICE_MANAGED (InvalidRequestException otherwise), and CreateAccess, DescribeAccess, ListAccesses, UpdateAccess and DeleteAccess manage directory-group accesses of a server whose IdentityProviderType is AWS_DIRECTORY_SERVICE; that the latter is required is the simulator's reading, not a rule the API reference states. For SFTP requests Role, Policy, HomeDirectory, HomeDirectoryType and HomeDirectoryMappings of a user are evaluated; PosixProfile and every setting of an access are stored and returned only, and no directory or group SID is resolved. Policy must be one JSON object and an empty Policy removes it; mappings are required with HomeDirectoryType LOGICAL and refused otherwise, get the documented default Type DIRECTORY, and are dropped by an update to PATH (the last three rules for Policy and PATH are simulator decisions the reference does not state). Policy and PosixProfile are accepted for either storage domain.",
		"An SSH public key must be a well-formed ssh-rsa, ssh-ed25519, ecdsa-sha2-nistp256, ecdsa-sha2-nistp384 or ecdsa-sha2-nistp521 key; RSA key length is not checked. It is stored with its import time and returned as given; a key the user already has is ResourceExistsException whatever its comment. Documented quotas apply: 10,000 service-managed users per server, 50 SSH keys per user and 100 accesses per server, each answered with InvalidRequestException (the error AWS uses was not verified). Logical directory mappings are limited to 1,000 per user or access, a simulator limit below the documented 2,000 per user because the simulator's 4,096-node request bound cannot carry 2,000 mappings. The simulator's 64 KiB per-resource limit (InvalidRequestException) can stop a user earlier: long mapping paths, or about 42 RSA-4096 keys, fill it. Requests are also bounded at 256 KiB and 4,096 decoded nodes, so many mappings together with many tags can be refused by that bound first. Tag keys starting with aws: are accepted; whether AWS refuses them here was not verified. An existing user or access is ResourceExistsException and a missing server, user, access or key is ResourceNotFoundException with Resource and ResourceType. ListUsers and ListAccesses return creation order, 100 items when MaxResults is omitted (a simulator choice; 1 to 1,000 as modeled) and InvalidNextTokenException for a token of another request. DeleteServer deletes the server's users and accesses, as the user guide documents for users. UserCount is the number of stored users; it is kept on the server row, so a user created or deleted while the same server is updated, tagged or deleted can make that other request fail with ConflictException or InvalidRequestException (the resource changed concurrently), never with a partial write. IAM: CreateUser, ListUsers and the access operations are authorized on the server ARN except UpdateAccess on *, the other user operations on the user ARN, a supplied Role also needs iam:PassRole and CreateUser with Tags also transfer:TagResource on the user; a refused user, access or other operation is AccessDeniedException with HTTP 403 (the common error type), except CreateServer, UpdateServer, DeleteServer, CreateWorkflow and DeleteWorkflow, which model the exception and answer HTTP 400 as their API reference pages state. Users are tagged by ARN; an access has no ARN and no tags.",
		"Private key material is never accepted: ImportCertificate, ImportHostKey and the host key, certificate, agreement and web app operations are not implemented, and the HostKey member is refused. The simulator makes one Ed25519 host key for each server that can have an endpoint, keeps it in the local state file until the server is deleted, and returns only its HostKeyFingerprint. Public keys are stored as given and returned: the SSH public keys of users and the host keys of a connector's SftpConfig.TrustedHostKeys. Profile CertificateIds and server Certificate are stored as given and not resolved, as are connector profile IDs, secret IDs, IAM roles, workflow IDs, VPC settings and Lambda functions.",
		"Connectors need the URL and exactly one of As2Config and SftpConfig, are service-managed connectors with the URL as given: EgressConfig (VPC Lattice) is refused and no egress IP address is reported. Servers default to the documented S3 domain, PUBLIC endpoint type, SERVICE_MANAGED identity provider and SFTP protocol, and report no security policy default. FTP and FTPS need a VPC endpoint type and a directory, Lambda or API Gateway identity provider, FTPS needs a certificate, and each identity provider type needs its documented details; VPC_ENDPOINT servers cannot be created. At most 20 servers, 50 workflows, 100 profiles and 100 connectors exist per Region as local limits. The workflow, profile, connector and server operations check neither iam:PassRole nor transfer:TagResource on create.",
	},
}

// transferStepDetails maps a workflow step type to its details member.
var transferStepDetails = map[string]string{"COPY": "CopyStepDetails", "CUSTOM": "CustomStepDetails", "TAG": "TagStepDetails",
	"DELETE": "DeleteStepDetails", "DECRYPT": "DecryptStepDetails"}

// transferWorkflow requires each step to carry exactly the details member of
// its type.
func transferWorkflow(input map[string]any) error {
	for _, member := range []string{"Steps", "OnExceptionSteps"} {
		steps, _ := input[member].([]any)
		for _, item := range steps {
			step, _ := item.(map[string]any)
			count, matches := 0, true
			stepType, _ := step["Type"].(string)
			for kind, details := range transferStepDetails {
				if _, ok := step[details]; ok {
					count++
					matches = matches && kind == stepType
				}
			}
			if count != 1 || !matches {
				return invalid("Each workflow step needs a Type and exactly the matching details member, such as COPY with CopyStepDetails.")
			}
		}
	}
	return nil
}

// transferProfile applies the documented rule that an AS2 ID has no spaces.
func transferProfile(input map[string]any) error {
	if id, _ := input["As2Id"].(string); bytes.ContainsAny([]byte(id), " \t\n\r") {
		return invalid("The As2Id cannot include spaces.")
	}
	return nil
}

// transferConnector requires the partner URL that service-managed connectors
// document and refuses VPC Lattice egress, which the record cannot express.
func transferConnector(input map[string]any) error {
	if _, ok := input["EgressConfig"]; ok {
		return invalid("EgressConfig is not supported by the simulator; connectors use service-managed egress.")
	}
	if url, ok := input["Url"].(string); ok && url == "" {
		return invalid("A service-managed connector needs the URL of the partner endpoint.")
	}
	return nil
}

// transferConnectorCreate adds what a new connector requires: the partner URL
// and exactly one of the AS2 and SFTP protocol configurations.
func transferConnectorCreate(input map[string]any) error {
	if err := transferConnector(input); err != nil {
		return err
	}
	if url, _ := input["Url"].(string); url == "" {
		return invalid("A new connector needs the URL of the partner endpoint.")
	}
	_, as2 := input["As2Config"]
	_, sftp := input["SftpConfig"]
	if as2 == sftp {
		return invalid("A new connector needs exactly one of As2Config and SftpConfig.")
	}
	return nil
}

// transferServerCreate applies the server rules to the request with the
// documented defaults filled in, and refuses the deprecated endpoint type.
func transferServerCreate(input map[string]any) error {
	if input["EndpointType"] == "VPC_ENDPOINT" {
		return invalid("Servers can no longer be created with EndpointType VPC_ENDPOINT; use VPC.")
	}
	return transferServerRules(input)
}

// transferServerRules applies the documented relations between a server's
// protocols, endpoint type, identity provider and certificate.
func transferServerRules(server map[string]any) error {
	protocols := []string{"SFTP"}
	if list, ok := server["Protocols"].([]any); ok {
		protocols = protocols[:0]
		for _, item := range list {
			text, _ := item.(string)
			protocols = append(protocols, text)
		}
	}
	endpoint, _ := server["EndpointType"].(string)
	if endpoint == "" {
		endpoint = "PUBLIC"
	}
	provider, _ := server["IdentityProviderType"].(string)
	if provider == "" {
		provider = "SERVICE_MANAGED"
	}
	if slices.Contains(protocols, "FTP") || slices.Contains(protocols, "FTPS") {
		if endpoint != "VPC" {
			return invalid("FTP and FTPS need EndpointType VPC.")
		}
		if provider == "SERVICE_MANAGED" {
			return invalid("FTP and FTPS need IdentityProviderType AWS_DIRECTORY_SERVICE, AWS_LAMBDA or API_GATEWAY.")
		}
	}
	if certificate, _ := server["Certificate"].(string); slices.Contains(protocols, "FTPS") && certificate == "" {
		return invalid("FTPS needs a Certificate.")
	}
	details, _ := server["IdentityProviderDetails"].(map[string]any)
	required := map[string][]string{"AWS_DIRECTORY_SERVICE": {"DirectoryId"}, "API_GATEWAY": {"Url", "InvocationRole"}, "AWS_LAMBDA": {"Function"}}[provider]
	for _, member := range required {
		if text, _ := details[member].(string); text == "" {
			return invalid("IdentityProviderType %s needs IdentityProviderDetails.%s.", provider, member)
		}
	}
	return nil
}

// applicationMigration serves Application Migration Service applications,
// waves, connectors and the launch and replication templates as stored
// configuration, and imported source servers with their launch jobs, whose
// disks are real EBS snapshots and volumes.
var applicationMigration = &Service{
	Model: "mgn", Title: "Application Migration Service", IAMPrefix: "mgn", Issues: []int{235},
	AccountMembers: []string{"accountID"},
	Resources: []*Resource{
		{Kind: "application", Shape: "Application", ID: "alnum:17:app-", ARN: "arn:{partition}:mgn:{region}:{account}:application/{id}",
			ARNMember: "arn", NameMember: "name", IDMember: "applicationID", TagOnCreate: "TagResource", Limit: 50,
			Generate: map[string]any{"creationDateTime": "$now", "lastModifiedDateTime": "$now", "isArchived": false}},
		{Kind: "wave", Shape: "Wave", ID: "alnum:17:wave-", ARN: "arn:{partition}:mgn:{region}:{account}:wave/{id}",
			ARNMember: "arn", NameMember: "name", IDMember: "waveID", TagOnCreate: "TagResource", Limit: 50,
			Generate: map[string]any{"creationDateTime": "$now", "lastModifiedDateTime": "$now", "isArchived": false}},
		{Kind: "connector", Shape: "Connector", ID: "alnum:17:connector-", ARN: "arn:{partition}:mgn:{region}:{account}:connector/{id}",
			ARNMember: "arn", NameMember: "name", IDMember: "connectorID", TagOnCreate: "TagResource", Limit: 20},
		{Kind: "launchConfigurationTemplate", Shape: "LaunchConfigurationTemplate", ID: "alnum:17:lct-",
			ARN:       "arn:{partition}:mgn:{region}:{account}:launch-configuration-template/{id}",
			ARNMember: "arn", IDMember: "launchConfigurationTemplateID", TagOnCreate: "TagResource", Limit: 20},
		{Kind: "replicationConfigurationTemplate", Shape: "ReplicationConfigurationTemplate", ID: "alnum:17:rct-",
			ARN:       "arn:{partition}:mgn:{region}:{account}:replication-configuration-template/{id}",
			ARNMember: "arn", IDMember: "replicationConfigurationTemplateID", TagOnCreate: "TagResource", Limit: 20},
		{Kind: "sourceServer", Shape: "SourceServer", ID: "alnum:17:s-", ARN: "arn:{partition}:mgn:{region}:{account}:source-server/{id}",
			ARNMember: "arn", IDMember: "sourceServerID", Limit: mgnServerQuota},
		{Kind: "import", Shape: "ImportTask", ID: "alnum:17:import-", ARN: "arn:{partition}:mgn:{region}:{account}:import/{id}",
			IDMember: "importID", Limit: mgnImports},
		{Kind: "job", Shape: "Job", ID: "alnum:17:mgnjob-", ARN: "arn:{partition}:mgn:{region}:{account}:job/{id}",
			ARNMember: "arn", IDMember: "jobID", Limit: launchJobLimit},
	},
	Ops: []Op{
		{Name: "CreateApplication", Kind: Create, Resource: "application", Check: mgnCheckTags},
		{Name: "ListApplications", Kind: List, Resource: "application"},
		{Name: "UpdateApplication", Kind: Update, Resource: "application", Lookup: "applicationID", Match: []string{"applicationID"}, Fields: []string{"name", "description"}, Touch: []string{"lastModifiedDateTime"}},
		{Name: "ArchiveApplication", Kind: Update, Resource: "application", Lookup: "applicationID", Match: []string{"applicationID"}, Touch: []string{"lastModifiedDateTime"}, Set: map[string]any{"isArchived": true}},
		{Name: "UnarchiveApplication", Kind: Update, Resource: "application", Lookup: "applicationID", Match: []string{"applicationID"}, Touch: []string{"lastModifiedDateTime"}, Set: map[string]any{"isArchived": false}},
		{Name: "DeleteApplication", Kind: Delete, Resource: "application", Lookup: "applicationID", Match: []string{"applicationID"}, CheckInUse: mgnContainerInUse(mgnServersOfApplication)},
		{Name: "CreateWave", Kind: Create, Resource: "wave", Check: mgnCheckTags},
		{Name: "ListWaves", Kind: List, Resource: "wave"},
		{Name: "UpdateWave", Kind: Update, Resource: "wave", Lookup: "waveID", Fields: []string{"name", "description"}, Touch: []string{"lastModifiedDateTime"}},
		{Name: "ArchiveWave", Kind: Update, Resource: "wave", Lookup: "waveID", Touch: []string{"lastModifiedDateTime"}, Set: map[string]any{"isArchived": true}},
		{Name: "UnarchiveWave", Kind: Update, Resource: "wave", Lookup: "waveID", Touch: []string{"lastModifiedDateTime"}, Set: map[string]any{"isArchived": false}},
		{Name: "DeleteWave", Kind: Delete, Resource: "wave", Lookup: "waveID", CheckInUse: mgnContainerInUse(mgnApplicationsOfWave)},
		{Name: "CreateConnector", Kind: Create, Resource: "connector", Check: mgnCheckTags},
		{Name: "ListConnectors", Kind: List, Resource: "connector"},
		{Name: "UpdateConnector", Kind: Update, Resource: "connector", Lookup: "connectorID", Fields: []string{"name", "ssmCommandConfig"}},
		{Name: "DeleteConnector", Kind: Delete, Resource: "connector", Lookup: "connectorID", CheckInUse: mgnConnectorInUse},
		{Name: "CreateLaunchConfigurationTemplate", Kind: Create, Resource: "launchConfigurationTemplate", Check: mgnCheckTags},
		{Name: "DescribeLaunchConfigurationTemplates", Kind: List, Resource: "launchConfigurationTemplate", Names: "launchConfigurationTemplateIDs"},
		{Name: "UpdateLaunchConfigurationTemplate", Kind: Update, Resource: "launchConfigurationTemplate", Lookup: "launchConfigurationTemplateID",
			Fields: []string{"associatePublicIpAddress", "bootMode", "copyPrivateIp", "copyTags", "enableMapAutoTagging", "largeVolumeConf", "launchDisposition",
				"licensing", "mapAutoTaggingMpeID", "postLaunchActions", "smallVolumeConf", "smallVolumeMaxSize", "targetInstanceTypeRightSizingMethod"}},
		{Name: "DeleteLaunchConfigurationTemplate", Kind: Delete, Resource: "launchConfigurationTemplate", Lookup: "launchConfigurationTemplateID"},
		{Name: "CreateReplicationConfigurationTemplate", Kind: Create, Resource: "replicationConfigurationTemplate", Check: mgnCheckTags},
		{Name: "DescribeReplicationConfigurationTemplates", Kind: List, Resource: "replicationConfigurationTemplate", Names: "replicationConfigurationTemplateIDs"},
		{Name: "UpdateReplicationConfigurationTemplate", Kind: Update, Resource: "replicationConfigurationTemplate", Lookup: "replicationConfigurationTemplateID",
			Fields: []string{"associateDefaultSecurityGroup", "bandwidthThrottling", "createPublicIP", "dataPlaneRouting", "defaultLargeStagingDiskType", "ebsEncryption",
				"ebsEncryptionKeyArn", "replicationServerInstanceType", "replicationServersSecurityGroupsIDs", "stagingAreaSubnetId", "stagingAreaTags",
				"useDedicatedReplicationServer", "useFipsEndpoint"}},
		{Name: "DeleteReplicationConfigurationTemplate", Kind: Delete, Resource: "replicationConfigurationTemplate", Lookup: "replicationConfigurationTemplateID"},
		{Name: "StartImport", Kind: Native, Handle: mgnStartImport},
		{Name: "ListImports", Kind: Native, Handle: mgnListImports},
		{Name: "ListImportErrors", Kind: Native, Handle: documentList("import", "importID", "errors")},
		{Name: "DescribeSourceServers", Kind: Native, Handle: mgnDescribeServers},
		{Name: "UpdateSourceServer", Kind: Native, Handle: serverAction(mgnUpdateServer, mgnServerOutput)},
		{Name: "DisconnectFromService", Kind: Native, Handle: serverAction(mgnDisconnect, mgnServerOutput)},
		{Name: "MarkAsArchived", Kind: Native, Handle: serverAction(mgnArchive, mgnServerOutput)},
		{Name: "DeleteSourceServer", Kind: Native, Handle: serverAction(mgnDelete, noOutput)},
		{Name: "ChangeServerLifeCycleState", Kind: Native, Handle: serverAction(mgnLifeCycle, mgnServerOutput)},
		{Name: "StartTest", Kind: Native, Handle: mgnStart("START_TEST", "READY_FOR_TEST", "TESTING", "lastTest")},
		{Name: "StartCutover", Kind: Native, Handle: mgnStart("START_CUTOVER", "READY_FOR_CUTOVER", "CUTTING_OVER", "lastCutover")},
		{Name: "DescribeJobs", Kind: List, Resource: "job", ListRequiresWildcard: true, Order: "Descending", Accept: []string{"filters"}, Check: launchJobFilter, Keep: launchJobListed},
		{Name: "DescribeJobLogItems", Kind: Native, Handle: documentList("job", "jobID", "log")},
		{Name: "DeleteJob", Kind: Delete, Resource: "job", Lookup: "jobID"},
		{Name: "GetLaunchConfiguration", Kind: Native, Handle: mgnLaunchSettings.get},
		{Name: "UpdateLaunchConfiguration", Kind: Native, Handle: mgnLaunchSettings.update},
		{Name: "GetReplicationConfiguration", Kind: Native, Handle: mgnReplicationSettings.get},
		{Name: "UpdateReplicationConfiguration", Kind: Native, Handle: mgnReplicationSettings.update},
		{Name: "AssociateSourceServers", Kind: Native, Handle: mgnAssociate(mgnServersOfApplication, true)},
		{Name: "DisassociateSourceServers", Kind: Native, Handle: mgnAssociate(mgnServersOfApplication, false)},
		{Name: "AssociateApplications", Kind: Native, Handle: mgnAssociate(mgnApplicationsOfWave, true)},
		{Name: "DisassociateApplications", Kind: Native, Handle: mgnAssociate(mgnApplicationsOfWave, false)},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: mgnCheckTags},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Source servers come only from StartImport: it reads an inventory CSV of at most 256 KiB and 1000 data rows from the native S3 store of the request's Region after mgn:StartImport and s3:GetObject on the object are allowed, and creates or updates source servers, applications and waves row by row, each row in its own savepoint. The import finishes inside the request, so StartImport answers SUCCEEDED (or FAILED when every row failed) instead of PENDING. A row that names a column the simulator does not apply (platform, network interfaces, volumes, EC2 launch template members, post-launch actions, instance profile, instance type, placement, map tag key, storage type, FSx, internet protocol, Local Zone snapshots and storage defaults) fails with an import error; at most 200 errors are kept per import and 100 imports per Region.",
		"No AWS Replication Agent, vCenter client or connector runs, so an imported source server stays PENDING_INSTALLATION until the team operator reports its disk blocks through the operator-only control /_simulator/v1/source-servers/disks (at most 4 disks and 16 blocks of 512 KiB per report). Each report becomes one completed EBS snapshot per disk, only the newest is kept, and the server becomes READY_FOR_TEST. Its data replication state is STALLED with AGENT_NOT_SEEN or DISCONNECTED, never CONTINUOUS. A server with ebsEncryption CUSTOM takes no report and no launch job, because the snapshots and volumes are not encrypted; DEFAULT has no effect. DisconnectFromService and DeleteSourceServer delete the EBS snapshots.",
		"StartTest accepts READY_FOR_TEST or TESTING servers and StartCutover READY_FOR_CUTOVER or CUTTING_OVER servers, at most 20 in one job and 100 jobs per Region. A job creates one gp3 EBS volume per disk from the staged snapshots, compares the block checksums and finishes inside the request. The job is COMPLETED and the launch status of every server is FAILED, because no conversion runs and no instance is launched; the job log names the volumes. The caller also needs ec2:CreateVolume on each volume and snapshot and ec2:CreateTags on each volume, and the volumes stay until ec2:DeleteVolume deletes them. ChangeServerLifeCycleState changes a server with staged data to READY_FOR_TEST or READY_FOR_CUTOVER and refuses CUTOVER, because no cutover instance exists.",
		"MarkAsArchived accepts only DISCONNECTED or CUTOVER servers. StartReplication, StopReplication, PauseReplication, ResumeReplication, RetryDataReplication, FinalizeCutover, TerminateTargetInstances, exports, actions, vCenter clients, InitializeService and the other official operations return UnknownOperationException with HTTP 501; UninitializedAccountException is never returned because no service-linked role is needed.",
		"Launch and replication configurations of a server are stored and returned as set by imports and Update calls; only stagingAreaTags has an effect, on the EBS snapshots of later reports; an Update call accepts the 50 tags of the official model except the key AWSApplicationMigrationServiceManaged, which the service sets, and a report is refused while a server has more than 49 staging tags, a key outside 1 to 128 bytes or a value over 256 bytes, because an EBS snapshot cannot carry them; members never set are absent, no EC2 launch template exists so ec2LaunchTemplateID is never reported, postLaunchActions and replicatedDisks are refused, and subnet, security group, KMS key, IAM, SSM and Secrets Manager references are stored as given and never resolved. A source server belongs to at most one application and an application to at most one wave; associating a member of another container is refused with ConflictException instead of moving it, deleting an application with servers or a wave with applications is refused with ConflictException, archived applications and waves take no new members, and a connector named by a source server cannot be deleted (ValidationException, the only error DeleteConnector models). Max source servers per application (200), Max applications per wave (1000) and Max non-archived source servers (4000) come from the MGN service quota page.",
		"Applications and waves have no read operation, so they are read through their List operations, whose filters member is refused instead of being ignored; names are not required to be unique and an import finds an application or wave by its first matching name. Archive and Unarchive only set isArchived. Template members that are not supplied are not defaulted. Tag keys starting with aws: in any letter case are refused on creates, TagResource and imports. The ARN forms application/{id}, wave/{id}, connector/{id}, source-server/{id}, import/{id}, launch-configuration-template/{id} and replication-configuration-template/{id} follow the service authorization reference. At most 50 applications, 50 waves, 20 connectors and 20 templates of each kind exist per Region as local limits.",
	},
}

// elasticDisasterRecovery serves Elastic Disaster Recovery launch and
// replication configuration templates and their launch actions as stored
// configuration, and source servers, points in time and launch jobs whose
// disks are real EBS snapshots and volumes.
var elasticDisasterRecovery = &Service{
	Model: "drs", Title: "AWS Elastic Disaster Recovery", IAMPrefix: "drs", Issues: []int{276},
	Resources: []*Resource{
		{Kind: "launchConfigurationTemplate", Shape: "LaunchConfigurationTemplate", ID: "alnum:17:lct-",
			ARN:       "arn:{partition}:drs:{region}:{account}:launch-configuration-template/{id}",
			ARNMember: "arn", IDMember: "launchConfigurationTemplateID", Limit: 20, Cascade: true},
		{Kind: "replicationConfigurationTemplate", Shape: "ReplicationConfigurationTemplate", ID: "alnum:17:rct-",
			ARN:       "arn:{partition}:drs:{region}:{account}:replication-configuration-template/{id}",
			ARNMember: "arn", IDMember: "replicationConfigurationTemplateID", Limit: 20},
		{Kind: "launchAction", Shape: "LaunchAction", ID: "name", Parent: "launchConfigurationTemplate",
			ARN:        "arn:{partition}:drs:{region}:{account}:launch-configuration-template/{parent}/launch-action/{name}",
			NameMember: "actionId", Unique: true, Limit: 50, Generate: map[string]any{"resourceId": "$parentId"}},
		{Kind: "sourceServer", Shape: "SourceServer", ID: "alnum:17:s-", ARN: "arn:{partition}:drs:{region}:{account}:source-server/{id}",
			ARNMember: "arn", IDMember: "sourceServerID", Limit: 20, At: replicationLag},
		{Kind: "job", Shape: "Job", ID: "alnum:17:drsjob-", ARN: "arn:{partition}:drs:{region}:{account}:job/{id}",
			ARNMember: "arn", IDMember: "jobID", Limit: launchJobLimit},
	},
	Ops: []Op{
		{Name: "CreateLaunchConfigurationTemplate", Kind: Create, Resource: "launchConfigurationTemplate"},
		{Name: "DescribeLaunchConfigurationTemplates", Kind: List, Resource: "launchConfigurationTemplate", Names: "launchConfigurationTemplateIDs"},
		{Name: "UpdateLaunchConfigurationTemplate", Kind: Update, Resource: "launchConfigurationTemplate", Lookup: "launchConfigurationTemplateID",
			Fields: []string{"copyPrivateIp", "copyTags", "exportBucketArn", "launchDisposition", "launchIntoSourceInstance", "licensing", "postLaunchEnabled",
				"targetInstanceTypeRightSizingMethod"}},
		{Name: "DeleteLaunchConfigurationTemplate", Kind: Delete, Resource: "launchConfigurationTemplate", Lookup: "launchConfigurationTemplateID"},
		{Name: "CreateReplicationConfigurationTemplate", Kind: Create, Resource: "replicationConfigurationTemplate"},
		{Name: "DescribeReplicationConfigurationTemplates", Kind: List, Resource: "replicationConfigurationTemplate", Names: "replicationConfigurationTemplateIDs"},
		{Name: "UpdateReplicationConfigurationTemplate", Kind: Update, Resource: "replicationConfigurationTemplate", Lookup: "replicationConfigurationTemplateID",
			Fields: []string{"associateDefaultSecurityGroup", "autoReplicateNewDisks", "bandwidthThrottling", "createPublicIP", "dataPlaneRouting",
				"defaultLargeStagingDiskType", "ebsEncryption", "ebsEncryptionKeyArn", "pitPolicy", "replicationServerInstanceType",
				"replicationServersSecurityGroupsIDs", "stagingAreaSubnetId", "stagingAreaTags", "useDedicatedReplicationServer"}},
		{Name: "DeleteReplicationConfigurationTemplate", Kind: Delete, Resource: "replicationConfigurationTemplate", Lookup: "replicationConfigurationTemplateID"},
		{Name: "PutLaunchAction", Kind: Put, Resource: "launchAction", Parent: "resourceId", Lookup: "actionId"},
		{Name: "ListLaunchActions", Kind: List, Resource: "launchAction", Parent: "resourceId"},
		{Name: "DeleteLaunchAction", Kind: Delete, Resource: "launchAction", Parent: "resourceId", Lookup: "actionId"},
		{Name: "DescribeSourceServers", Kind: List, Resource: "sourceServer", ListRequiresWildcard: true, Accept: []string{"filters"}, Keep: drsServerListed},
		{Name: "GetReplicationConfiguration", Kind: Native, Handle: drsReplication.get},
		{Name: "UpdateReplicationConfiguration", Kind: Native, Handle: drsReplication.update},
		{Name: "StopReplication", Kind: Update, Resource: "sourceServer", Lookup: "sourceServerID", Record: drsEndReplication(replicationStopped)},
		{Name: "StartReplication", Kind: Update, Resource: "sourceServer", Lookup: "sourceServerID", Record: drsStartReplication},
		{Name: "DisconnectSourceServer", Kind: Update, Resource: "sourceServer", Lookup: "sourceServerID", Record: drsEndReplication(replicationDisconnected)},
		{Name: "DeleteSourceServer", Kind: Delete, Resource: "sourceServer", Lookup: "sourceServerID", CheckDelete: drsDeletable},
		{Name: "DescribeRecoverySnapshots", Kind: Native, Handle: drsRecoverySnapshots},
		{Name: "StartRecovery", Kind: Native, Handle: drsStartRecovery},
		{Name: "DescribeJobs", Kind: List, Resource: "job", ListRequiresWildcard: true, Order: "Descending", Accept: []string{"filters"}, Check: launchJobFilter, Keep: launchJobListed},
		{Name: "DescribeJobLogItems", Kind: Native, Handle: documentList("job", "jobID", "log")},
		{Name: "DeleteJob", Kind: Delete, Resource: "job", Lookup: "jobID"},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Launch and replication configuration templates and the launch actions of launch templates are stored configuration that nothing applies: no replication server, conversion server or recovery instance is ever launched. Recovery instance, failback, reverse replication, source network and extended source server operations, the launch configuration of a source server, RetryDataReplication, InitializeService and the other official operations return UnknownOperationException with HTTP 501. UninitializedAccountException is never returned because no service-linked role is needed.",
		"No AWS Replication Agent can connect. The team operator reports the disk blocks of a source server through the operator-only control /_simulator/v1/source-servers/disks (at most 4 disks and 16 blocks of 512 KiB per report), and each report becomes one point in time with one completed EBS snapshot per disk. A source server is therefore STALLED with AGENT_NOT_SEEN, STOPPED or DISCONNECTED, never CONTINUOUS. The 10 newest points in time of a server are kept, and at most 20 source servers and 100 jobs per Region. The EBS limits of the team also apply.",
		"StartRecovery creates one gp3 EBS volume per disk from the chosen or newest point in time, compares its block checksums with those recorded at the report, and finishes inside the request. The job is COMPLETED and the launch status of every server is FAILED, because no conversion runs and no instance is launched; the job log names the volumes. The caller also needs ec2:CreateVolume on each volume and snapshot and ec2:CreateTags on each volume. One job takes at most 20 source servers, and the volumes stay until ec2:DeleteVolume deletes them.",
		"UpdateReplicationConfiguration stores the staging area settings of a source server. Only stagingAreaTags has an effect: the EBS snapshots of later reports carry them, so at most 49 tags with keys of 1 to 128 bytes and values of at most 256 bytes are accepted and not the key AWSElasticDisasterRecoveryManaged, which the service sets. ebsEncryption other than NONE, ebsEncryptionKeyArn, pitPolicy, autoReplicateNewDisks and replicatedDisks are refused.",
		"PutLaunchAction accepts only a launch configuration template ID as resourceId; a source server ID fails with ResourceNotFoundException, because the simulator keeps no launch configuration of a source server. The action type member is never reported because the service derives it from the SSM document, which is not resolved, and the filters member of ListLaunchActions is refused instead of being ignored. Deleting a launch configuration template deletes its launch actions.",
		"Template members that are not supplied are not defaulted, and subnet, security group, KMS key, S3 bucket and SSM document references are stored as given and never resolved. The ARN forms launch-configuration-template/{id}, replication-configuration-template/{id} and launch-configuration-template/{id}/launch-action/{actionId} are the simulator's reading of the authorization reference. At most 20 templates of each kind and 50 launch actions per template exist per Region as local limits.",
	},
}
