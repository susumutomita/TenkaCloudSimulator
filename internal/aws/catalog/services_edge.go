package catalog

import (
	"encoding/json"
	"net"
	"regexp"
	"strings"
)

// Reviewed bounded specifications for end-user computing, game technology and
// IoT services. Each binds only official operations whose effect is
// configuration metadata: no desktop, application stream, game server, game
// session, device, telemetry or deployment is
// provisioned, and no external system is contacted.

var workSpaces = &Service{
	Model: "workspaces", Title: "Amazon WorkSpaces", IAMPrefix: "workspaces", Issues: []int{142, 144},
	Resources: []*Resource{
		{Kind: "ipGroup", Shape: "WorkspacesIpGroup", ID: "alnum:9:wsipg-",
			ARN:        "arn:{partition}:workspaces:{region}:{account}:workspaceipgroup/{id}",
			NameMember: "groupName", IDMember: "groupId", Unique: true, Limit: 100,
			Aliases:  map[string]string{"GroupName": "groupName", "GroupDesc": "groupDesc", "UserRules": "userRules"},
			Generate: map[string]any{"GroupId": "$id", "userRules": []any{}}},
		{Kind: "connectionAlias", Shape: "ConnectionAlias", ID: "alnum:9:wsca-",
			ARN:        "arn:{partition}:workspaces:{region}:{account}:connectionalias/{id}",
			NameMember: "ConnectionString", IDMember: "AliasId", Unique: true, Limit: 20,
			Generate: map[string]any{"State": "CREATED", "OwnerAccountId": "$account", "Associations": []any{}}},
	},
	Ops: []Op{
		{Name: "CreateIpGroup", Kind: Create, Resource: "ipGroup", Check: workSpacesIPGroup},
		{Name: "DescribeIpGroups", Kind: List, Resource: "ipGroup", Names: "GroupIds"},
		{Name: "UpdateRulesOfIpGroup", Kind: Update, Resource: "ipGroup", Lookup: "GroupId", Fields: []string{"UserRules"}, Check: workSpacesIPGroup},
		{Name: "DeleteIpGroup", Kind: Delete, Resource: "ipGroup", Lookup: "GroupId"},
		{Name: "CreateConnectionAlias", Kind: Create, Resource: "connectionAlias", Check: workSpacesNoTags},
		{Name: "DescribeConnectionAliases", Kind: List, Resource: "connectionAlias", Names: "AliasIds"},
		{Name: "DeleteConnectionAlias", Kind: Delete, Resource: "connectionAlias", Lookup: "AliasId"},
		{Name: "RegisterWorkspaceDirectory", Kind: Native, Handle: wspHandle},
		{Name: "DescribeWorkspaceDirectories", Kind: Native, Handle: wspHandle},
		{Name: "DeregisterWorkspaceDirectory", Kind: Native, Handle: wspHandle},
		{Name: "ImportWorkspaceImage", Kind: Native, Handle: wspHandle},
		{Name: "DescribeWorkspaceImages", Kind: Native, Handle: wspHandle},
		{Name: "DeleteWorkspaceImage", Kind: Native, Handle: wspHandle},
		{Name: "CreateWorkspaceBundle", Kind: Native, Handle: wspHandle},
		{Name: "DescribeWorkspaceBundles", Kind: Native, Handle: wspHandle},
		{Name: "DeleteWorkspaceBundle", Kind: Native, Handle: wspHandle},
		{Name: "CreateWorkspaces", Kind: Native, Handle: wspHandle},
		{Name: "DescribeWorkspaces", Kind: Native, Handle: wspHandle},
		{Name: "StartWorkspaces", Kind: Native, Handle: wspHandle},
		{Name: "StopWorkspaces", Kind: Native, Handle: wspHandle},
		{Name: "TerminateWorkspaces", Kind: Native, Handle: wspHandle},
	},
	Bounds: []string{
		"Directories, images, bundles and WorkSpaces are native control-plane records: no desktop, volume, network interface, IP address, computer name, domain controller, identity source or client session exists, and nothing is contacted. Registration, import, creation, start, stop, termination and deregistration each complete after 2 seconds on the engine clock (a simulator choice; AWS documents no duration), evaluated on read with no background work. TERMINATED and DEREGISTERED are described for one further interval, then the record is no longer described and is removed by the next successful write in that Region. AutoStop WorkSpaces never stop by themselves, because AWS stops them only after a client disconnects and no client connects.",
		"RegisterWorkspaceDirectory serves registrations without a DirectoryId: WorkspaceDirectoryName and UserIdentityType CUSTOMER_MANAGED or AWS_IAM_IDENTITY_CENTER are required, AWS_IAM_IDENTITY_CENTER also needs IdcInstanceArn, and a wsd- identifier is assigned. A DirectoryId answers ResourceNotFoundException (or ResourceAlreadyExistsException for a registered wsd- identifier) because WorkSpaces does not use the directories of AWS Directory Service, which are records without a domain controller. The native IAM role workspaces_DefaultRole must exist (WorkspacesDefaultRoleNotFoundException) and its ARN is reported as IamRoleId; its trust and permissions are not read. Every SubnetId must exist in the native EC2 store of the Region (InvalidParameterValuesException), lie in one VPC (UnsupportedNetworkConfigurationException) and in separate Availability Zones (OperationNotSupportedException). The subnets are checked only at registration: deleting one later in native EC2 succeeds and the directory keeps naming it. IdcInstanceArn, MicrosoftEntraConfig and ActiveDirectoryConfig are stored and echoed without being resolved; EnableSelfService true is refused. WorkspaceType defaults to PERSONAL and Tenancy to SHARED (simulator choices; the reference states no defaults); DEDICATED tenancy and BYOL imports are accepted although the account's BYOL eligibility is not modelled. No RegistrationCode, DNS address, security group, self-service, SAML, certificate or streaming property is reported. Deregistration needs a REGISTERED directory (InvalidResourceStateException) without WorkSpaces that are not TERMINATED (OperationNotSupportedException).",
		"ImportWorkspaceImage stores a Windows image with RequiredTenancy DEDICATED that is PENDING and then AVAILABLE; the EC2 AMI is not looked up because no native EC2 image store exists. IngestionProcess BYOL_REGULAR, BYOL_REGULAR_WSP, BYOL_GRAPHICS_G4DN and BYOL_GRAPHICS_G4DN_WSP are served; the retired Graphics and GraphicsPro values and the WorkSpaces Core _BYOP values, Applications and tags are refused. Image names are unique per Region (ResourceAlreadyExistsException). DeleteWorkspaceImage needs an AVAILABLE image (InvalidResourceStateException) without bundles (ResourceAssociatedException). ImageType SHARED describes nothing because image sharing is not served.",
		"CreateWorkspaceBundle needs an existing (ResourceNotFoundException) AVAILABLE (ResourceUnavailableException) image, a ComputeType Name, a compute type that matches the image (Graphics.g4dn types for G4DN imports, the other offered types otherwise) and capacities written as whole GiB; the retired GRAPHICS and GRAPHICSPRO types are refused, names are unique per Region and bundles are AVAILABLE and REGULAR at once. DescribeWorkspaceBundles describes this account's bundles; Owner AMAZON is refused because the bundles provided by AWS are not served, and any other Owner value is refused. DeleteWorkspaceBundle refuses a bundle used by WorkSpaces that are not TERMINATED (ResourceAssociatedException).",
		"CreateWorkspaces needs a REGISTERED PERSONAL directory and an existing bundle per request; failures are reported in FailedRequests with ErrorCode ResourceNotFoundException, InvalidResourceStateException, InvalidParameterValuesException or ResourceLimitExceededException (the codes are a simulator choice). RunningMode defaults to ALWAYS_ON (a simulator choice) and RunningModeAutoStopTimeoutInMinutes to 60 for AUTO_STOP; the timeout must be a positive multiple of 60, and it is accepted and echoed with ALWAYS_ON as well (whether AWS accepts that is not verified). ComputeTypeName, RootVolumeSizeGib, UserVolumeSizeGib and Protocols come from the bundle and its image and are refused when they differ. MANUAL, user-decoupled WorkSpaces (WorkspaceName or UserName [UNDEFINED]), Ipv6Address, volume encryption, OperatingSystemName, GlobalAccelerator and tags refuse the whole request with InvalidParameterValuesException. The SubnetId is the directory's first subnet. User names are matched without regard to case by DescribeWorkspaces and are not checked against any directory.",
		"StartWorkspaces needs an AUTO_STOP WorkSpace in STOPPED, StopWorkspaces an AUTO_STOP WorkSpace in AVAILABLE, and TerminateWorkspaces any state; other cases are reported in FailedRequests as OperationNotSupportedException, InvalidResourceStateException or ResourceNotFoundException. Every named WorkSpace is authorized before anything changes, and one denial refuses the whole request. Quotas are the documented defaults per Region: 1 WorkSpace (counted until TERMINATED), 0 Graphics.g4dn and GraphicsPro.g4dn WorkSpaces, 40 images, 50 custom bundles and 50 registered directories; increases are not modelled.",
		"Authorization follows the service authorization reference (its additional CreateTags action applies to tags at creation, which are refused before authorization): the new or named directory, bundle, image and WorkSpace ARNs, CreateWorkspaces on the directory, the bundle and the new WorkSpace, CreateWorkspaceBundle on the new bundle and the image, and * for the Describe operations and ImportWorkspaceImage. AccessDeniedException is HTTP 400, as the API reference documents for the operations that model it; the others answer the same. Pages hold 25 records when no Limit or MaxResults is given (a simulator choice) and NextToken continues after the last identifier. Operations that model no validation exception (DescribeWorkspaceImages, StartWorkspaces, StopWorkspaces, TerminateWorkspaces) answer the engine's ValidationException for malformed input.",
		"IP access control groups and connection aliases are configuration metadata: no client traffic is filtered and no connection string is resolved. Connection aliases are CREATED at once and cannot be associated, shared or redirected; DescribeConnectionAliases ResourceId is refused. UpdateRulesOfIpGroup replaces the whole rule list, every rule must be an IPv4 address or CIDR range, and AuthorizeIpRules, RevokeIpRules and AssociateIpGroups return HTTP 501.",
		"CreateTags, DeleteTags and DescribeTags address resources by identifier rather than ARN and are not implemented, so Tags at creation are refused instead of being stored unreadable. RebootWorkspaces, RebuildWorkspaces, RestoreWorkspace, ModifyWorkspaceProperties, ModifyWorkspaceState, UpdateWorkspaceBundle, CreateWorkspaceImage, CopyWorkspaceImage, WorkSpaces Pools, account BYOL settings (DescribeAccount, ModifyAccount) and the other official operations return UnknownOperationException with HTTP 501; the WorkSpaces Instances API is a separate service. DescribeIpGroups and DescribeConnectionAliases fail with ResourceNotFoundException (HTTP 400), which they do not model, when a requested identifier does not exist. Malformed input answers InvalidParameterValuesException where the operation models it and ValidationException otherwise.",
	},
}

// workSpacesIPGroup requires IPv4 addresses or CIDR ranges in IP access
// control rules, as the official rule format documents.
func workSpacesIPGroup(input map[string]any) error {
	if err := workSpacesNoTags(input); err != nil {
		return err
	}
	rules, _ := input["UserRules"].([]any)
	for _, item := range rules {
		rule, _ := item.(map[string]any)
		text, _ := rule["ipRule"].(string)
		if ip := net.ParseIP(text); ip != nil && ip.To4() != nil {
			continue
		}
		if ip, _, err := net.ParseCIDR(text); err == nil && ip.To4() != nil {
			continue
		}
		return Failure("InvalidParameterValuesException", "Each IP rule must be an IPv4 address or CIDR range.")
	}
	return nil
}

// workSpacesNoTags refuses tags that no implemented operation could return.
func workSpacesNoTags(input map[string]any) error {
	if tags, _ := input["Tags"].([]any); len(tags) > 0 {
		return Failure("InvalidParameterValuesException", "The simulator does not implement the WorkSpaces tag APIs, so tags cannot be stored.")
	}
	delete(input, "Tags")
	return nil
}

var appStream = &Service{
	Model: "appstream", Title: "Amazon WorkSpaces Applications", IAMPrefix: "appstream", Issues: []int{143},
	Resources: []*Resource{
		{Kind: "stack", Shape: "Stack", ID: "name", ARN: "arn:{partition}:appstream:{region}:{account}:stack/{name}",
			ARNMember: "Arn", NameMember: "Name", Unique: true, Limit: 10, TagOnCreate: "TagResource",
			Generate: map[string]any{"CreatedTime": "$now", "StackErrors": []any{}}},
		{Kind: "fleet", Shape: "Fleet", ID: "name", ARN: "arn:{partition}:appstream:{region}:{account}:fleet/{name}",
			ARNMember: "Arn", NameMember: "Name", Unique: true, Limit: 10, TagOnCreate: "TagResource",
			Generate: map[string]any{"CreatedTime": "$now", "State": "STOPPED", "FleetErrors": []any{}, "StreamView": "APP", "IdleDisconnectTimeoutInSeconds": 0,
				"ComputeCapacityStatus": map[string]any{"Desired": 0, "Running": 0, "InUse": 0, "Available": 0}}},
		{Kind: "appBlock", Shape: "AppBlock", ID: "name", ARN: "arn:{partition}:appstream:{region}:{account}:app-block/{name}",
			ARNMember: "Arn", NameMember: "Name", Unique: true, Limit: 100, TagOnCreate: "TagResource",
			Generate: map[string]any{"CreatedTime": "$now", "State": "INACTIVE", "PackagingType": "CUSTOM", "AppBlockErrors": []any{}}},
		{Kind: "application", Shape: "Application", ID: "name", ARN: "arn:{partition}:appstream:{region}:{account}:application/{name}",
			ARNMember: "Arn", NameMember: "Name", Unique: true, Limit: 100, Refs: map[string]string{"AppBlockArn": "appBlock"}, TagOnCreate: "TagResource",
			Generate: map[string]any{"CreatedTime": "$now", "Enabled": true, "Metadata": map[string]any{}}},
	},
	Ops: []Op{
		{Name: "CreateStack", Kind: Create, Resource: "stack", Check: appStreamTags},
		{Name: "DescribeStacks", Kind: List, Resource: "stack", Names: "Names"},
		{Name: "UpdateStack", Kind: Update, Resource: "stack", Lookup: "Name",
			Fields: []string{"DisplayName", "Description", "StorageConnectors", "RedirectURL", "FeedbackURL", "UserSettings", "ApplicationSettings",
				"AccessEndpoints", "EmbedHostDomains", "StreamingExperienceSettings"}},
		{Name: "DeleteStack", Kind: Delete, Resource: "stack", Lookup: "Name", CheckDelete: appStreamNotAssociated},
		{Name: "CreateFleet", Kind: Create, Resource: "fleet", Check: appStreamCreateFleet, Handle: appStreamCreateFleetOp, Described: true},
		{Name: "DescribeFleets", Kind: List, Resource: "fleet", Names: "Names"},
		{Name: "UpdateFleet", Kind: Native, Handle: appStreamUpdateFleet},
		{Name: "DeleteFleet", Kind: Delete, Resource: "fleet", Lookup: "Name", CheckDelete: appStreamNotAssociated},
		// The state is never written: a start fails and leaves its reason, and a
		// stop returns the fleet to the state it was created in.
		{Name: "StartFleet", Kind: Update, Resource: "fleet", Lookup: "Name", By: "name", Set: map[string]any{"FleetErrors": appStreamNotProvisioned}},
		{Name: "StopFleet", Kind: Update, Resource: "fleet", Lookup: "Name", By: "name", Set: map[string]any{"FleetErrors": []any{}}},
		{Name: "AssociateFleet", Kind: Native, Handle: appStreamAssociation, Check: appStreamInputText},
		{Name: "DisassociateFleet", Kind: Native, Handle: appStreamAssociation, Check: appStreamInputText},
		{Name: "ListAssociatedStacks", Kind: Native, Handle: appStreamListAssociated},
		{Name: "ListAssociatedFleets", Kind: Native, Handle: appStreamListAssociated},
		{Name: "DescribeSessions", Kind: Native, Handle: appStreamDescribeSessions, Check: appStreamInputText},
		{Name: "CreateStreamingURL", Kind: Native, Handle: appStreamStreamingURL, Check: appStreamStreamingURLInput},
		{Name: "ExpireSession", Kind: Native, Handle: appStreamExpireSession},
		{Name: "CreateUser", Kind: Native, Handle: appStreamUser},
		{Name: "DescribeUsers", Kind: Native, Handle: appStreamDescribeUsers},
		{Name: "EnableUser", Kind: Native, Handle: appStreamUser},
		{Name: "DisableUser", Kind: Native, Handle: appStreamUser},
		{Name: "DeleteUser", Kind: Native, Handle: appStreamUser},
		{Name: "BatchAssociateUserStack", Kind: Native, Handle: appStreamUserStacks},
		{Name: "BatchDisassociateUserStack", Kind: Native, Handle: appStreamUserStacks},
		{Name: "DescribeUserStackAssociations", Kind: Native, Handle: appStreamUserStackList},
		{Name: "CreateAppBlock", Kind: Create, Resource: "appBlock", Check: appStreamAppBlock},
		{Name: "DescribeAppBlocks", Kind: List, Resource: "appBlock", Names: "Arns"},
		{Name: "DeleteAppBlock", Kind: Delete, Resource: "appBlock", Lookup: "Name"},
		{Name: "CreateApplication", Kind: Create, Resource: "application", Check: appStreamTags},
		{Name: "DescribeApplications", Kind: List, Resource: "application", Names: "Arns"},
		{Name: "UpdateApplication", Kind: Update, Resource: "application", Lookup: "Name",
			Fields: []string{"DisplayName", "Description", "IconS3Location", "LaunchPath", "WorkingDirectory", "LaunchParameters", "AppBlockArn"}},
		{Name: "DeleteApplication", Kind: Delete, Resource: "application", Lookup: "Name"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn", Check: appStreamTags},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Fleets are ELASTIC only and always STOPPED: the simulator has no images, image builders or streaming instances, so ALWAYS_ON and ON_DEMAND fleets (which need an image) and any ImageName or ImageArn are refused, and ComputeCapacityStatus reports 0. StartFleet answers HTTP 200 like the official operation, but the start fails: the fleet stays STOPPED with a FLEET_INSTANCE_PROVISIONING_FAILURE entry in FleetErrors and is never STARTING or RUNNING. StopFleet removes that entry (a simulator choice). CreateStreamingURL checks the request, the permissions and the fleet-stack association and then always answers ResourceNotAvailableException, because it needs a RUNNING fleet and a URL would lead nowhere. No streaming session therefore exists: DescribeSessions always returns an empty list and ExpireSession answers ResourceNotFoundException for every SessionId. Images, image builders, app block builders, application-fleet associations, entitlements, directory configurations, themes and usage reports return HTTP 501.",
		"CreateFleet follows the documented Elastic rules: an Elastic instance type (stream.standard.small to 2xlarge), Platform WINDOWS_SERVER_2019 or AMAZON_LINUX2, MaxConcurrentSessions from 1 to the documented per-instance-type quota (10, 10, 5, 2, 2), a VpcConfig with at least two distinct subnets (their existence and Availability Zones are not looked up), no ComputeCapacity or DomainJoinInfo, and the documented duration, timeout and root volume ranges. StreamView defaults to APP and IdleDisconnectTimeoutInSeconds to 0. IamRoleArn needs iam:PassRole and tags need appstream:TagResource; SessionScriptS3Location is stored without reading Amazon S3.",
		"UpdateFleet applies any attribute but the name to a STOPPED fleet and supports AttributesToDelete except VPC_CONFIGURATION; DeleteVpcConfig true is refused. AssociateFleet and DisassociateFleet authorize the fleet and the stack and are idempotent; DeleteFleet and DeleteStack answer ResourceInUseException while a fleet-stack association exists (simulator rule). ListAssociatedStacks and ListAssociatedFleets return every name in one page.",
		"The user pool accepts only USERPOOL users created with MessageAction SUPPRESS, because the simulator sends no welcome email (OperationNotPermittedException otherwise, as is SendEmailNotification true). User names are case-sensitive; users are UNCONFIRMED and enabled on creation and carry no Arn. BatchAssociateUserStack and BatchDisassociateUserStack authorize every named stack, then report STACK_NOT_FOUND and USER_NAME_NOT_FOUND per item. Deleting a stack or a user removes its user-stack assignments. Quotas per Region follow the documented 10 stacks, 10 fleets and 50 users; stacks stored by an earlier release beyond 10 remain readable.",
		"App blocks stay INACTIVE and no virtual hard disk, setup script or icon is read from Amazon S3; CUSTOM app blocks require SetupScriptDetails and applications report no IconURL. Storage connectors, access endpoints, embed host domains and application settings are stored without creating buckets, endpoints or identity provider links. UpdateStack DeleteStorageConnectors and AttributesToDelete, and UpdateApplication AttributesToDelete, are refused; deleting an app block does not check the applications that reference it. Tag keys follow the TagKey pattern, and text with control characters other than tab and line breaks is refused.",
	},
}

// appStreamSetupScript enforces the documented script constraints for the
// packaging type. Omitted PackagingType uses the CUSTOM rules.
func appStreamSetupScript(input map[string]any) error {
	if input["PackagingType"] == "APPSTREAM2" {
		return nil
	}
	if _, ok := input["SetupScriptDetails"]; !ok {
		return Failure("InvalidParameterCombinationException", "SetupScriptDetails must be provided for the CUSTOM packaging type.")
	}
	if _, ok := input["PostSetupScriptDetails"]; ok {
		return Failure("ValidationException", "PostSetupScriptDetails requires the APPSTREAM2 packaging type.")
	}
	return nil
}

var thinClient = &Service{
	Model: "workspaces-thin-client", Title: "Amazon WorkSpaces Thin Client", IAMPrefix: "thinclient", Issues: []int{145},
	Resources: []*Resource{
		{Kind: "environment", Shape: "Environment", Summary: "EnvironmentSummary", ID: "alnum:9",
			ARN:       "arn:{partition}:thinclient:{region}:{account}:environment/{id}",
			ARNMember: "arn", NameMember: "name", IDMember: "id", Limit: 50,
			Generate: map[string]any{"createdAt": "$now", "updatedAt": "$now", "registeredDevicesCount": 0, "softwareSetComplianceStatus": "NO_REGISTERED_DEVICES",
				"activationCode": "$thinClientActivationCode"}},
		// No operation creates a device; see ThinClientRegister.
		{Kind: "device", Shape: "Device", Summary: "DeviceSummary", ID: "alnum:24",
			ARN:       "arn:{partition}:thinclient:{region}:{account}:device/{id}",
			ARNMember: "arn", NameMember: "name", IDMember: "id", IdentityOnly: true, Limit: 100,
			Generate: map[string]any{"arn": "$arn", "id": "$id", "createdAt": "$now", "updatedAt": "$now", "status": "REGISTERED", "softwareSetComplianceStatus": "NONE"}},
	},
	Ops: []Op{
		// The service authorization reference lists no resource type for
		// CreateEnvironment, so it is authorized on "*".
		{Name: "CreateEnvironment", Kind: Create, Resource: "environment", Check: thinClientEnvironment,
			AuthorizeResource: func(*request, string) string { return "*" }},
		{Name: "GetEnvironment", Kind: Read, Resource: "environment", Lookup: "id", Handle: thinClientEnvironmentRead, Described: true, Check: thinClientInput},
		{Name: "ListEnvironments", Kind: List, Resource: "environment", Handle: thinClientList, Described: true, Check: thinClientInput, ListRequiresWildcard: true},
		{Name: "UpdateEnvironment", Kind: Update, Resource: "environment", Lookup: "id", Touch: []string{"updatedAt"}, Check: thinClientEnvironment,
			Fields: []string{"name", "desktopArn", "desktopType", "desktopEndpoint", "softwareSetUpdateSchedule", "maintenanceWindow",
				"softwareSetUpdateMode", "desiredSoftwareSetId", "deviceCreationTags"}},
		{Name: "DeleteEnvironment", Kind: Delete, Resource: "environment", Lookup: "id", Handle: thinClientDelete, CheckDelete: thinClientVacant, Check: thinClientInput},
		{Name: "GetDevice", Kind: Read, Resource: "device", Lookup: "id"},
		{Name: "ListDevices", Kind: List, Resource: "device", Check: thinClientInput, ListRequiresWildcard: true},
		{Name: "UpdateDevice", Kind: Update, Resource: "device", Lookup: "id", Touch: []string{"updatedAt"}, Check: thinClientDeviceInput,
			Fields: []string{"name", "softwareSetUpdateSchedule"}},
		{Name: "DeregisterDevice", Kind: Update, Resource: "device", Lookup: "id", Handle: thinClientDeregister, Check: thinClientInput},
		{Name: "DeleteDevice", Kind: Delete, Resource: "device", Lookup: "id", Handle: thinClientDelete, Described: true, CheckDelete: thinClientRetired, Check: thinClientInput},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: thinClientInput},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn", Check: thinClientInput},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn", Check: thinClientInput},
	},
	Bounds: []string{
		"Environments are configuration metadata with a generated activationCode of the documented pattern. No device registers by itself, because the simulator has no WorkSpaces Thin Client hardware: the simulator operator registers a synthetic device with an activation code through the operator-only control POST /_simulator/v1/thinclient/devices (activationCode, serialNumber and optionally model), which is not an AWS API and which participants cannot call. The device is REGISTERED and takes the environment's deviceCreationTags as its tags. It never connects or reports software, so lastConnectedAt, lastPostureAt, lastUserId, kmsKeyArn, softwareSetUpdateStatus and the current and pending software set members are absent and softwareSetComplianceStatus is NONE.",
		"DeregisterDevice moves a REGISTERED device to DEREGISTERING and answers ConflictException in every other status. The device stays there until the operator reports its reset with POST /_simulator/v1/thinclient/resets (deviceId), which moves it to the requested targetDeviceStatus, DEREGISTERED when omitted or ARCHIVED. DeleteDevice refuses a REGISTERED device, and DeleteEnvironment an environment that still has devices, with ConflictException. UpdateDevice changes name and softwareSetUpdateSchedule. GetEnvironment counts the REGISTERED devices in registeredDevicesCount; softwareSetComplianceStatus is NO_REGISTERED_DEVICES without one and absent otherwise, because no device reports its software. Software sets are software releases that AWS publishes and the simulator does not have: GetSoftwareSet, ListSoftwareSets and UpdateSoftwareSet return UnknownOperationException with HTTP 501.",
		"desktopArn must be a WorkSpaces directory, WorkSpaces Applications stack or WorkSpaces Secure Browser portal ARN; desktopType is derived from it, but the desktop and its endpoint are neither looked up nor contacted. desiredSoftwareSetId and the USE_DESIRED update mode are refused with ResourceNotFoundException because no software set exists; KMS keys are stored without resolving them. CUSTOM maintenance windows require start and end hours and minutes.",
		"Environment names, device names (without =) and deviceCreationTags keys are checked against their official patterns, which RE2 cannot compile ([0-9\\p{IsAlphabetic}+:,.@'\" -] then also =; keys from [A-Za-z0-9 _=@:+,-./] and not starting with aws:), resource tag keys that begin with aws: (as written; the tagging guide reserves the prefix for AWS) are refused on create and TagResource, and U+0000 is refused in every string member. thinclient:TagResource, which the service authorization reference lists for CreateEnvironment and UpdateEnvironment, is checked on the environment when the request sets tags or deviceCreationTags. CreateEnvironment, DeleteEnvironment, DeregisterDevice and DeleteDevice record client tokens for 24 hours: a retry with the same token and parameters answers the first result, different parameters answer ConflictException (the pinned model declares no IdempotentParameterMismatchException). A retried delete of a deleted environment succeeds; when the simulator-wide client-token budget is full, a delete or deregistration with a token answers ThrottlingException and changes nothing.",
		"The service answers only in the Regions of its pinned botocore endpoint data (of the simulator's Regions: us-east-1, us-west-2 and eu-west-1); ap-northeast-1 permits only listing, reading and deleting legacy environments. An empty list there returns ValidationException. The limits of 50 environments and 100 devices per Region are simulator choices, not documented quotas. AWS stopped accepting new WorkSpaces Thin Client customers on April 20, 2026 and ends support on March 31, 2027; the simulator does not change behaviour at either date. SDK clients must disable host-prefix injection (botocore inject_host_prefix=False) because the official api. host prefix cannot address the loopback endpoint.",
	},
}

// thinClientDesktops maps the service of a desktop ARN to its desktop type
// and required resource type.
var thinClientDesktops = map[string][2]string{
	"workspaces":     {"workspaces", "directory/"},
	"appstream":      {"appstream", "stack/"},
	"workspaces-web": {"workspaces-web", "portal/"},
}

// thinClientEnvironment derives desktopType from the desktop ARN and refuses
// software sets, which the simulator does not publish.
func thinClientEnvironment(input map[string]any) error {
	if err := thinClientInput(input); err != nil {
		return err
	}
	if arn, ok := input["desktopArn"].(string); ok {
		parts := strings.SplitN(arn, ":", 6)
		var desktop [2]string
		if len(parts) == 6 {
			desktop = thinClientDesktops[parts[2]]
		}
		if desktop[0] == "" || !strings.HasPrefix(parts[5], desktop[1]) {
			return Failure("ValidationException", "desktopArn must be a WorkSpaces directory, WorkSpaces Applications stack or WorkSpaces Secure Browser portal ARN.")
		}
		input["desktopType"] = desktop[0]
	}
	if _, ok := input["desiredSoftwareSetId"]; ok || input["softwareSetUpdateMode"] == "USE_DESIRED" {
		return errThinClientSoftwareSet
	}
	if window, ok := input["maintenanceWindow"].(map[string]any); ok && window["type"] == "CUSTOM" {
		for _, member := range []string{"startTimeHour", "startTimeMinute", "endTimeHour", "endTimeMinute"} {
			if _, set := window[member]; !set {
				return Failure("ValidationException", "CUSTOM maintenance windows require start and end hours and minutes.")
			}
		}
	}
	return nil
}

var secureBrowser = &Service{
	Model: "workspaces-web", Title: "Amazon WorkSpaces Secure Browser", IAMPrefix: "workspaces-web", Issues: []int{146},
	Resources: []*Resource{
		{Kind: "portal", Shape: "Portal", Summary: "PortalSummary", ID: "uuid",
			ARN: "arn:{partition}:workspaces-web:{region}:{account}:portal/{id}", ARNMember: "portalArn", Limit: 50, TagOnCreate: "TagResource",
			Generate: map[string]any{"portalEndpoint": "$fmt:{id}.workspaces-web.com", "portalStatus": "Incomplete", "rendererType": "AppStream",
				"browserType": "Chrome", "creationDate": "$now", "authenticationType": "Standard"}},
		{Kind: "browserSettings", Shape: "BrowserSettings", Summary: "BrowserSettingsSummary", ID: "uuid",
			ARN: "arn:{partition}:workspaces-web:{region}:{account}:browserSettings/{id}", ARNMember: "browserSettingsArn", Limit: 50, TagOnCreate: "TagResource",
			Generate: map[string]any{"associatedPortalArns": []any{}}},
		{Kind: "networkSettings", Shape: "NetworkSettings", Summary: "NetworkSettingsSummary", ID: "uuid",
			ARN: "arn:{partition}:workspaces-web:{region}:{account}:networkSettings/{id}", ARNMember: "networkSettingsArn", Limit: 50, TagOnCreate: "TagResource",
			Generate: map[string]any{"associatedPortalArns": []any{}}},
		{Kind: "userSettings", Shape: "UserSettings", Summary: "UserSettingsSummary", ID: "uuid",
			ARN: "arn:{partition}:workspaces-web:{region}:{account}:userSettings/{id}", ARNMember: "userSettingsArn", Limit: 50, TagOnCreate: "TagResource",
			Generate: map[string]any{"associatedPortalArns": []any{}}},
		{Kind: "ipAccessSettings", Shape: "IpAccessSettings", Summary: "IpAccessSettingsSummary", ID: "uuid",
			ARN: "arn:{partition}:workspaces-web:{region}:{account}:ipAccessSettings/{id}", ARNMember: "ipAccessSettingsArn", Limit: 50, TagOnCreate: "TagResource",
			Generate: map[string]any{"associatedPortalArns": []any{}, "creationDate": "$now"}},
	},
	Ops: []Op{
		{Name: "CreatePortal", Kind: Create, Resource: "portal", Check: sbChecks(sbNoCustomerKey)},
		{Name: "GetPortal", Kind: Read, Resource: "portal", Lookup: "portalArn", Check: secureBrowserPortal},
		{Name: "ListPortals", Kind: List, Resource: "portal"},
		{Name: "UpdatePortal", Kind: Update, Resource: "portal", Lookup: "portalArn", Check: secureBrowserPortal,
			Fields: []string{"displayName", "authenticationType", "instanceType", "maxConcurrentSessions"}},
		{Name: "DeletePortal", Kind: Delete, Resource: "portal", Lookup: "portalArn", IdempotentDelete: true, Check: secureBrowserPortal},
		{Name: "CreateBrowserSettings", Kind: Create, Resource: "browserSettings", Check: sbChecks(secureBrowserPolicy)},
		{Name: "GetBrowserSettings", Kind: Read, Resource: "browserSettings", Lookup: "browserSettingsArn"},
		{Name: "ListBrowserSettings", Kind: List, Resource: "browserSettings"},
		{Name: "UpdateBrowserSettings", Kind: Update, Resource: "browserSettings", Lookup: "browserSettingsArn", Accept: []string{"clientToken"},
			Fields: []string{"browserPolicy", "webContentFilteringPolicy"}, Check: secureBrowserPolicy},
		{Name: "DeleteBrowserSettings", Kind: Delete, Resource: "browserSettings", Lookup: "browserSettingsArn", IdempotentDelete: true},
		{Name: "CreateNetworkSettings", Kind: Create, Resource: "networkSettings", Check: sbChecks()},
		{Name: "GetNetworkSettings", Kind: Read, Resource: "networkSettings", Lookup: "networkSettingsArn"},
		{Name: "ListNetworkSettings", Kind: List, Resource: "networkSettings"},
		{Name: "UpdateNetworkSettings", Kind: Update, Resource: "networkSettings", Lookup: "networkSettingsArn", Accept: []string{"clientToken"},
			Fields: []string{"vpcId", "subnetIds", "securityGroupIds"}},
		{Name: "DeleteNetworkSettings", Kind: Delete, Resource: "networkSettings", Lookup: "networkSettingsArn", IdempotentDelete: true, CheckInUse: sbInUse},
		{Name: "CreateUserSettings", Kind: Create, Resource: "userSettings", Check: sbChecks(sbNoCustomerKey)},
		{Name: "GetUserSettings", Kind: Read, Resource: "userSettings", Lookup: "userSettingsArn"},
		{Name: "ListUserSettings", Kind: List, Resource: "userSettings"},
		{Name: "UpdateUserSettings", Kind: Update, Resource: "userSettings", Lookup: "userSettingsArn", Accept: []string{"clientToken"},
			Fields: []string{"copyAllowed", "pasteAllowed", "downloadAllowed", "uploadAllowed", "printAllowed", "disconnectTimeoutInMinutes",
				"idleDisconnectTimeoutInMinutes", "cookieSynchronizationConfiguration", "deepLinkAllowed", "toolbarConfiguration"}},
		{Name: "DeleteUserSettings", Kind: Delete, Resource: "userSettings", Lookup: "userSettingsArn", IdempotentDelete: true, CheckInUse: sbInUse},
		{Name: "AssociateUserSettings", Kind: Native, Handle: sbAssociate(sbUserSettings)},
		{Name: "DisassociateUserSettings", Kind: Native, Handle: sbDisassociate(sbUserSettings)},
		{Name: "AssociateNetworkSettings", Kind: Native, Handle: sbAssociate(sbNetworkSettings)},
		{Name: "DisassociateNetworkSettings", Kind: Native, Handle: sbDisassociate(sbNetworkSettings)},
		{Name: "CreateIpAccessSettings", Kind: Create, Resource: "ipAccessSettings", Check: sbChecks()},
		{Name: "GetIpAccessSettings", Kind: Read, Resource: "ipAccessSettings", Lookup: "ipAccessSettingsArn"},
		{Name: "ListIpAccessSettings", Kind: List, Resource: "ipAccessSettings"},
		{Name: "UpdateIpAccessSettings", Kind: Update, Resource: "ipAccessSettings", Lookup: "ipAccessSettingsArn", Accept: []string{"clientToken"},
			Fields: []string{"displayName", "description", "ipRules"}},
		{Name: "DeleteIpAccessSettings", Kind: Delete, Resource: "ipAccessSettings", Lookup: "ipAccessSettingsArn", IdempotentDelete: true},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: sbChecks(dropClientToken)},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Portals and browser, network, user and IP access settings are configuration metadata: portals stay Incomplete, the portal endpoint is not served, and no streaming instance, browser session, network interface or IAM Identity Center application is created, so user settings and network settings never act on a session. Sessions, identity providers, trust stores, data protection settings, session loggers and user access logging settings return UnknownOperationException with HTTP 501.",
		"User settings and network settings can be associated with portals: a portal holds one of each, a settings resource may serve several portals, and both sides are stored in one transaction. Associating other settings while a portal already has some is refused with ConflictException instead of replacing them, disassociating settings a portal does not have returns ResourceNotFoundException, deleting settings that a portal uses returns ConflictException, and deleting a portal releases its settings. Browser settings and IP access settings cannot be associated; their Associate* and Disassociate* operations and ListIdentityProviders return HTTP 501.",
		"Network settings must name a VPC, at least two subnets in two Availability Zones and security groups that exist in the native EC2 store of the Region, with every subnet and security group in that VPC; a later change to the EC2 resources is not tracked. Customer managed keys and encryption contexts are refused. Update tokens of user settings and network settings are recorded for 24 hours like create tokens; tagging tokens are accepted but not recorded. Tag keys that start with aws: in any letter case are refused on create and TagResource (a stored one stays removable); this follows the AWS tagging convention and was not checked against the service. Browser policies must be JSON objects. Deleting a missing resource succeeds, as the official delete operations model no not-found error.",
	},
}

var portalARN = regexp.MustCompile(`^arn:aws:workspaces-web:[a-z0-9-]+:[0-9]{12}:portal/[0-9a-fA-F-]+$`)

// secureBrowserPortal refuses anything but a whole portal ARN.
func secureBrowserPortal(input map[string]any) error {
	if arn, _ := input["portalArn"].(string); !portalARN.MatchString(arn) {
		return Failure("ValidationException", "portalArn must be a whole portal ARN.")
	}
	return nil
}

// secureBrowserPolicy requires a browser policy to be a JSON object.
func secureBrowserPolicy(input map[string]any) error {
	if text, ok := input["browserPolicy"].(string); ok {
		var policy map[string]any
		if json.Unmarshal([]byte(text), &policy) != nil {
			return Failure("ValidationException", "browserPolicy must be a JSON object.")
		}
	}
	return nil
}

// dropClientToken accepts an idempotency token on an operation whose effect
// is already idempotent; the token is not recorded.
func dropClientToken(input map[string]any) error {
	delete(input, "clientToken")
	return nil
}

var gameLift = &Service{
	Model: "gamelift", Title: "Amazon GameLift Servers", IAMPrefix: "gamelift", Issues: []int{151},
	Resources: []*Resource{
		{Kind: "alias", Shape: "Alias", ID: "hex:32:alias-", ARN: "arn:{partition}:gamelift:{region}:{account}:alias/{id}",
			ARNMember: "AliasArn", NameMember: "Name", IDMember: "AliasId", Limit: 100,
			Generate: map[string]any{"CreationTime": "$now", "LastUpdatedTime": "$now"}},
		{Kind: "location", Shape: "LocationModel", ID: "name", ARN: "arn:{partition}:gamelift:{region}:{account}:location/{name}",
			ARNMember: "LocationArn", NameMember: "LocationName", Unique: true, Limit: 100},
		{Kind: "gameSessionQueue", Shape: "GameSessionQueue", ID: "name", ARN: "arn:{partition}:gamelift:{region}:{account}:gamesessionqueue/{name}",
			ARNMember: "GameSessionQueueArn", NameMember: "Name", Unique: true, Limit: 100,
			Generate: map[string]any{"TimeoutInSeconds": 600, "Destinations": []any{}, "PlayerLatencyPolicies": []any{}}},
		{Kind: "matchmakingRuleSet", Shape: "MatchmakingRuleSet", ID: "name", ARN: "arn:{partition}:gamelift:{region}:{account}:matchmakingruleset/{name}",
			ARNMember: "RuleSetArn", NameMember: "RuleSetName", Unique: true, Limit: 100,
			Aliases: map[string]string{"Name": "RuleSetName"}, Generate: map[string]any{"CreationTime": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateAlias", Kind: Create, Resource: "alias", Check: gameLiftRouting},
		{Name: "DescribeAlias", Kind: Read, Resource: "alias", Lookup: "AliasId"},
		{Name: "ListAliases", Kind: List, Resource: "alias", Filters: map[string]string{"Name": "Name"}},
		{Name: "UpdateAlias", Kind: Update, Resource: "alias", Lookup: "AliasId", Fields: []string{"Name", "Description", "RoutingStrategy"},
			Touch: []string{"LastUpdatedTime"}, Check: gameLiftRouting},
		{Name: "DeleteAlias", Kind: Delete, Resource: "alias", Lookup: "AliasId"},
		{Name: "CreateLocation", Kind: Create, Resource: "location"},
		{Name: "ListLocations", Kind: List, Resource: "location"},
		{Name: "DeleteLocation", Kind: Delete, Resource: "location", Lookup: "LocationName", CheckInUse: glLocationUsed},
		{Name: "CreateGameSessionQueue", Kind: Create, Resource: "gameSessionQueue", Check: gameLiftDestinations},
		{Name: "DescribeGameSessionQueues", Kind: List, Resource: "gameSessionQueue", Names: "Names"},
		{Name: "UpdateGameSessionQueue", Kind: Update, Resource: "gameSessionQueue", Lookup: "Name", Check: gameLiftDestinations,
			Fields: []string{"TimeoutInSeconds", "PlayerLatencyPolicies", "Destinations", "FilterConfiguration", "PriorityConfiguration", "CustomEventData", "NotificationTarget"}},
		{Name: "DeleteGameSessionQueue", Kind: Delete, Resource: "gameSessionQueue", Lookup: "Name"},
		{Name: "CreateMatchmakingRuleSet", Kind: Create, Resource: "matchmakingRuleSet", Check: gameLiftRuleSet},
		{Name: "DescribeMatchmakingRuleSets", Kind: List, Resource: "matchmakingRuleSet", Names: "Names"},
		{Name: "DeleteMatchmakingRuleSet", Kind: Delete, Resource: "matchmakingRuleSet", Lookup: "Name"},
		{Name: "CreateBuild", Kind: Native, Handle: gameLiftCreateBuild},
		{Name: "DescribeBuild", Kind: Native, Handle: gameLiftDescribeBuild},
		{Name: "ListBuilds", Kind: Native, Handle: gameLiftListBuilds},
		{Name: "UpdateBuild", Kind: Native, Handle: gameLiftUpdateBuild},
		{Name: "DeleteBuild", Kind: Native, Handle: gameLiftDeleteBuild},
		{Name: "CreateFleet", Kind: Native, Handle: gameLiftCreateFleet},
		{Name: "DescribeFleetAttributes", Kind: Native, Handle: gameLiftDescribeFleetAttributes},
		{Name: "DescribeFleetLocationAttributes", Kind: Native, Handle: gameLiftDescribeFleetLocationAttributes},
		{Name: "ListFleets", Kind: Native, Handle: gameLiftListFleets},
		{Name: "UpdateFleetAttributes", Kind: Native, Handle: gameLiftUpdateFleetAttributes},
		{Name: "DeleteFleet", Kind: Native, Handle: gameLiftDeleteFleet},
		{Name: "RegisterCompute", Kind: Native, Handle: gameLiftRegisterCompute},
		{Name: "DescribeCompute", Kind: Native, Handle: gameLiftDescribeCompute},
		{Name: "ListCompute", Kind: Native, Handle: gameLiftListCompute},
		{Name: "DeregisterCompute", Kind: Native, Handle: gameLiftDeregisterCompute},
		{Name: "CreateGameSession", Kind: Native, Handle: gameLiftCreateGameSession},
		{Name: "DescribeGameSessions", Kind: Native, Handle: gameLiftGameSessions},
		{Name: "DescribeGameSessionDetails", Kind: Native, Handle: gameLiftGameSessions},
		// "The maximum number of results returned is 20, even if this value is not set or is set higher than 20."
		{Name: "SearchGameSessions", Kind: Native, Handle: gameLiftGameSessions, DefaultPage: 20},
		{Name: "UpdateGameSession", Kind: Native, Handle: gameLiftUpdateGameSession},
		{Name: "TerminateGameSession", Kind: Native, Handle: gameLiftTerminateGameSession},
		{Name: "CreatePlayerSession", Kind: Native, Handle: gameLiftCreatePlayerSessions},
		{Name: "CreatePlayerSessions", Kind: Native, Handle: gameLiftCreatePlayerSessions},
		{Name: "DescribePlayerSessions", Kind: Native, Handle: gameLiftDescribePlayerSessions},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceARN"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceARN"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceARN"},
	},
	Bounds: []string{
		"No game server process runs in the simulator and it serves no Amazon GameLift Servers server SDK endpoint. The simulator operator, and nobody else, reports what a synthetic process on a registered compute would tell the service (ProcessReady, ActivateGameSession, AcceptPlayerSession, RemovePlayerSession and ProcessEnding) with POST /_simulator/v1/gamelift/server-reports, which is not an AWS API. A game session or player session changes only by such a report, by an API request or by the documented timeout; nothing listens on the reported address.",
		"Game sessions: CreateGameSession takes FleetId (an alias is always terminal and answers TerminalRoutingStrategyException) and a Location of the fleet, and assigns a reported process of that location that never hosted a session, or answers FleetCapacityExceededException. The session is ACTIVATING without connection information until its process reports ActivateGameSession; there is no activation timeout, because an Anywhere fleet without the GameLift Agent has no runtime configuration here. IdempotencyToken (or its deprecated name GameSessionId) names the session and answers the same session again until 30 days after it ended; other parameters give IdempotentParameterMismatchException. ResourceCreationLimitPolicy, or without it one session per CreatorId and second, counts the sessions created in the fleet and answers LimitExceededException; refused requests do not count. UpdateGameSession needs an ACTIVE session. TerminateGameSession accepts only TRIGGER_ON_PROCESS_TERMINATE, as documented for Anywhere fleets without the Agent, and leaves the session TERMINATING until its process reports ProcessEnding. A session that ends because its process ended or its compute was deregistered is TERMINATED without a StatusReason. ERROR never occurs. ComputeName and PlayerGatewayStatus, which are newer than the pinned model, are not returned.",
		"SearchGameSessions evaluates the documented filter and sort expressions over ACTIVE sessions, at most 20 per page. Strings must be in single quotes with a backslash before special characters, AND, OR, NOT, ASC and DESC are uppercase, a session without a compared game property differs from every value, property keys with a period are refused, and without SortExpression sessions come in creation order (AWS: random).",
		"Player sessions: CreatePlayerSession and CreatePlayerSessions need an ACTIVE session with the policy ACCEPT_ALL (else InvalidGameSessionStatusException) and a free slot for every player (else GameSessionFullException and none is created). RESERVED and ACTIVE player sessions hold a slot and make CurrentPlayerSessionCount; a reservation that no process accepts is TIMEDOUT after 60 seconds. The same player may reserve again in a later request, which AWS does not document either way.",
		"Placements, matchmaking (StartMatchmaking, AcceptMatch), game session logs, scripts, container fleets, game server groups, GetComputeAuthToken, RequestUploadCredentials, fleet capacity, scaling, events and every other operation that is not bound return UnknownOperationException with HTTP 501. The service authorization reference lists no resource type for the game session and player session operations, so they are authorized on *.",
		"Builds: CreateBuild requires OperatingSystem and a StorageLocation (Bucket, Key, RoleArn, optional ObjectVersion); a build without a storage location, which would need upload credentials for a GameLift-owned bucket, is refused. The caller needs gamelift:CreateBuild on *, iam:PassRole on RoleArn and, when Tags are given, gamelift:TagResource on the new build ARN, the dependent actions the service authorization reference lists. In the request transaction the role must be a role of the simulator account that trusts gamelift.amazonaws.com and whose identity policy allows s3:GetObject on the object (s3:GetObjectVersion with ObjectVersion), the bucket must be in the build's Region with no dot in its name, and the object or named version must exist; otherwise InvalidRequestException and nothing is stored. The file is checked, not copied or unpacked. The build is READY at once (AWS creates it INITIALIZED and makes it READY after its own copy), SizeOnDisk is 0 as documented for a custom S3 location, ServerSdkVersion defaults to 4.0.2, and INITIALIZED and FAILED never occur. Operating system values are accepted as modeled; their end-of-support rules were not verified.",
		"Anywhere fleets: CreateFleet accepts only ComputeType ANYWHERE with one to ten existing custom locations of the Region and creates the fleet ACTIVE, as documented for Anywhere fleets. Members for managed EC2 hosting, Realtime scripts or the GameLift Agent (BuildId, ScriptId, EC2InstanceType, EC2InboundPermissions, RuntimeConfiguration, FleetType, InstanceRoleArn, InstanceRoleCredentialsProvider, PeerVpcAwsAccountId, PeerVpcId, ServerLaunchPath, ServerLaunchParameters, LogPaths) and CertificateConfiguration GENERATED are refused with InvalidRequestException. A tagged CreateFleet also needs gamelift:TagResource on the new fleet ARN; the reference also lists iam:PassRole, whose only role member, InstanceRoleArn, is refused. Name, Description, NewGameSessionProtectionPolicy (default NoProtection), ResourceCreationLimitPolicy (at most 10 sessions per creator and 60 minutes, the documented quotas, else LimitExceededException), MetricGroups and AnywhereConfiguration are stored and returned, and UpdateFleetAttributes changes them. The protection policy is copied to new game sessions and the creation limit applies to CreateGameSession; the other members have no effect. ListFleets with BuildId or ScriptId returns no fleet. DescribeFleetLocationAttributes reports each location ACTIVE. DeleteFleet removes the fleet with its registered computes, game sessions and player sessions at once (no DELETING or TERMINATED fleet is kept), and DeleteLocation refuses a custom location a fleet uses with InvalidRequestException (a simulator choice).",
		"Computes: RegisterCompute requires IpAddress and a Location of the fleet; names are unique per fleet (ConflictException). A compute is Active (the value of the RegisterCompute CLI example), its ARN is arn:aws:gamelift:REGION:ACCOUNT:compute/NAME, CertificatePath is stored but not returned, and no GameLiftServiceSdkEndpoint or GameLiftAgentEndpoint is returned because none is served. ListCompute filters by Location; ContainerGroupDefinitionName and ComputeStatus, which apply to container fleets, are refused. Computes cannot be tagged.",
		"Quotas from the AWS General Reference are enforced in the write transaction with LimitExceededException: 1,000 builds and 30 Anywhere fleets per Region, 100 computes per fleet, 10 locations per fleet and 200 player sessions per game session (InvalidRequestException for a larger MaximumPlayerSessionCount). Simulator bounds are 50 processes per compute, 1,000 game sessions and 32 MiB of their data per Region and 1,000 player sessions per game session, including ended ones that are kept for 30 days; the 256 KiB request bound also limits GameSessionData. List pages hold at most 100 items when Limit is omitted or larger (a simulator choice) and NextToken is bound to the operation, Region and filter; DescribeFleetAttributes ignores Limit and NextToken when FleetIds are given and omits fleets that do not exist, as documented. Text members refuse control characters. IDs and ARNs are resolved only in the request's Region and account; an identity denial answers AccessDeniedException with HTTP 403, as the API reference Common Errors page documents. Builds and fleets keep at most 50 tags (a simulator limit, TaggingFailedException); tag keys starting with aws: in any letter case are refused on CreateBuild and CreateFleet (TaggingFailedException), keys with spaces are accepted as AWS tagging rules allow, and the generic TagResource keeps its earlier key checks.",
		"Aliases support only TERMINAL routing: the simulator does not route an alias to a fleet; alias identifiers are alias- followed by 32 hexadecimal digits. Game session queues refuse destinations, and notification targets and allowed locations are stored without contacting Amazon SNS or checking locations. ListAliases RoutingStrategyType and ListLocations Filters are refused, and ListLocations lists only custom locations, not AWS Regions or Local Zones.",
		"Rule set bodies must be JSON objects with ruleLanguageVersion and teams; no further FlexMatch validation is performed and rule sets cannot be updated, as in the official API. Matchmaking configurations and ValidateMatchmakingRuleSet return HTTP 501.",
	},
}

// gameLiftRouting allows only terminal aliases, which name no fleet.
func gameLiftRouting(input map[string]any) error {
	strategy, ok := input["RoutingStrategy"].(map[string]any)
	if ok && (strategy["Type"] != "TERMINAL" || strategy["FleetId"] != nil) {
		return Failure("InvalidRequestException", "The simulator does not route an alias to a fleet; aliases support only the TERMINAL routing strategy.")
	}
	return nil
}

// gameLiftDestinations refuses queue destinations, which name fleets or
// fleet aliases the simulator cannot place game sessions on.
func gameLiftDestinations(input map[string]any) error {
	if destinations, _ := input["Destinations"].([]any); len(destinations) > 0 {
		return Failure("InvalidRequestException", "Game session queue destinations are not resolved by the simulator.")
	}
	return nil
}

// gameLiftRuleSet requires the documented top-level rule set members.
func gameLiftRuleSet(input map[string]any) error {
	var body map[string]any
	text, _ := input["RuleSetBody"].(string)
	if json.Unmarshal([]byte(text), &body) != nil || body["ruleLanguageVersion"] == nil {
		return Failure("InvalidRequestException", "RuleSetBody must be a JSON object with ruleLanguageVersion and teams.")
	}
	if teams, _ := body["teams"].([]any); len(teams) == 0 {
		return Failure("InvalidRequestException", "RuleSetBody must be a JSON object with ruleLanguageVersion and teams.")
	}
	return nil
}

var iotCore = &Service{
	Model: "iot", Title: "AWS IoT", IAMPrefix: "iot", Issues: []int{153, 154, 155}, Preflight: iotRuleStored,
	Resources: []*Resource{
		{Kind: "thing", Shape: "DescribeThingResponse", Summary: "ThingAttribute", ID: "uuid",
			ARN:       "arn:{partition}:iot:{region}:{account}:thing/{name}",
			ARNMember: "thingArn", NameMember: "thingName", IDMember: "thingId", Unique: true, Limit: 500,
			Generate: map[string]any{"defaultClientId": "$name", "version": 1, "attributes": map[string]any{}}},
		{Kind: "thingType", Shape: "DescribeThingTypeResponse", Summary: "ThingTypeDefinition", ID: "uuid",
			ARN:       "arn:{partition}:iot:{region}:{account}:thingtype/{name}",
			ARNMember: "thingTypeArn", NameMember: "thingTypeName", IDMember: "thingTypeId", Unique: true, Limit: 100,
			Generate: map[string]any{"thingTypeMetadata": map[string]any{"deprecated": false, "creationDate": "$now"}}},
		{Kind: "policy", Shape: "GetPolicyResponse", Summary: "Policy", ID: "name",
			ARN:       "arn:{partition}:iot:{region}:{account}:policy/{name}",
			ARNMember: "policyArn", NameMember: "policyName", Unique: true, Limit: 100, TagOnCreate: "TagResource",
			Generate: map[string]any{"defaultVersionId": "1", "policyVersionId": "1", "generationId": "$uuid", "creationDate": "$now", "lastModifiedDate": "$now"}},
		{Kind: "thingGroup", Shape: "DescribeThingGroupResponse", Summary: "GroupNameAndArn", ID: "uuid",
			ARN:       "arn:{partition}:iot:{region}:{account}:thinggroup/{name}",
			ARNMember: "thingGroupArn", NameMember: "thingGroupName", IDMember: "thingGroupId", Unique: true, Limit: 100,
			Generate: map[string]any{"groupName": "$name", "groupArn": "$arn", "version": 1,
				"thingGroupMetadata": map[string]any{"rootToParentThingGroups": []any{}, "creationDate": "$now"}}},
		{Kind: "securityProfile", Shape: "DescribeSecurityProfileResponse", Summary: "SecurityProfileIdentifier", ID: "name",
			ARN:       "arn:{partition}:iot:{region}:{account}:securityprofile/{name}",
			ARNMember: "securityProfileArn", NameMember: "securityProfileName", Unique: true, Limit: 100,
			Generate: map[string]any{"name": "$name", "arn": "$arn", "version": 1, "creationDate": "$now", "lastModifiedDate": "$now"}},
		{Kind: "topicRule", Shape: "TopicRule", Summary: "TopicRuleListItem", ID: "name",
			ARN:       "arn:{partition}:iot:{region}:{account}:rule/{name}",
			ARNMember: "ruleArn", NameMember: "ruleName", Unique: true, Limit: 100, Missing: "UnauthorizedException",
			Generate: map[string]any{"createdAt": "$now", "ruleDisabled": false}, InitDocument: iotRulePattern},
		// The ARN is only the storage identity: the audit actions have no IAM resource.
		{Kind: "auditConfiguration", Shape: "DescribeAccountAuditConfigurationResponse", Singleton: true, ID: "name",
			ARN: "arn:{partition}:iot:{region}:{account}:auditconfiguration", NameMember: "roleArn",
			Generate: map[string]any{"auditCheckConfigurations": iotAuditDefaults(), "auditNotificationTargetConfigurations": map[string]any{}}},
	},
	Ops: []Op{
		{Name: "CreateThing", Kind: Create, Resource: "thing", Check: iotThing},
		{Name: "DescribeThing", Kind: Read, Resource: "thing", Lookup: "thingName"},
		{Name: "ListThings", Kind: List, Resource: "thing", Filters: map[string]string{"thingTypeName": "thingTypeName"}},
		{Name: "UpdateThing", Kind: Update, Resource: "thing", Lookup: "thingName", Fields: []string{"thingTypeName", "attributes"},
			Accept: []string{"expectedVersion"}, Check: iotThing},
		{Name: "DeleteThing", Kind: Delete, Resource: "thing", Lookup: "thingName", Accept: []string{"expectedVersion"}, IdempotentDelete: true, Check: iotExpectedVersion,
			CheckDelete: iotThingUnattached},
		{Name: "CreateThingType", Kind: Create, Resource: "thingType"},
		{Name: "DescribeThingType", Kind: Read, Resource: "thingType", Lookup: "thingTypeName"},
		{Name: "ListThingTypes", Kind: List, Resource: "thingType", Filters: map[string]string{"thingTypeName": "thingTypeName"}},
		{Name: "UpdateThingType", Kind: Update, Resource: "thingType", Lookup: "thingTypeName", Fields: []string{"thingTypeProperties"}},
		{Name: "DeleteThingType", Kind: Delete, Resource: "thingType", Lookup: "thingTypeName"},
		{Name: "CreatePolicy", Kind: Create, Resource: "policy", Check: iotPolicyDocument},
		{Name: "GetPolicy", Kind: Read, Resource: "policy", Lookup: "policyName"},
		{Name: "ListPolicies", Kind: List, Resource: "policy"},
		{Name: "DeletePolicy", Kind: Delete, Resource: "policy", Lookup: "policyName", CheckDelete: iotPolicyUnattached},
		{Name: "CreateThingGroup", Kind: Create, Resource: "thingGroup", Check: iotThingGroup},
		{Name: "DescribeThingGroup", Kind: Read, Resource: "thingGroup", Lookup: "thingGroupName"},
		{Name: "ListThingGroups", Kind: List, Resource: "thingGroup"},
		{Name: "UpdateThingGroup", Kind: Update, Resource: "thingGroup", Lookup: "thingGroupName", Fields: []string{"thingGroupProperties"},
			Accept: []string{"expectedVersion"}, Check: iotThingGroup},
		{Name: "DeleteThingGroup", Kind: Delete, Resource: "thingGroup", Lookup: "thingGroupName", Accept: []string{"expectedVersion"},
			IdempotentDelete: true, Check: iotExpectedVersion},
		{Name: "CreateSecurityProfile", Kind: Create, Resource: "securityProfile", Check: iotSecurityProfile},
		{Name: "DescribeSecurityProfile", Kind: Read, Resource: "securityProfile", Lookup: "securityProfileName"},
		{Name: "ListSecurityProfiles", Kind: List, Resource: "securityProfile"},
		{Name: "UpdateSecurityProfile", Kind: Update, Resource: "securityProfile", Lookup: "securityProfileName", Accept: []string{"expectedVersion"},
			Touch: []string{"lastModifiedDate"}, Check: iotSecurityProfile,
			Fields: []string{"securityProfileDescription", "behaviors", "alertTargets", "additionalMetricsToRetain", "additionalMetricsToRetainV2", "metricsExportConfig"}},
		{Name: "DeleteSecurityProfile", Kind: Delete, Resource: "securityProfile", Lookup: "securityProfileName", Accept: []string{"expectedVersion"},
			IdempotentDelete: true, Check: iotExpectedVersion},
		{Name: "AttachSecurityProfile", Kind: Native, Handle: iotProfileChange},
		{Name: "DetachSecurityProfile", Kind: Native, Handle: iotProfileChange},
		{Name: "ListTargetsForSecurityProfile", Kind: Native, Handle: iotListProfileTargets},
		{Name: "ListSecurityProfilesForTarget", Kind: Native, Handle: iotListTargetProfiles},
		{Name: "ListActiveViolations", Kind: Native, Handle: iotListViolations},
		{Name: "ListViolationEvents", Kind: Native, Handle: iotListViolations},
		{Name: "DescribeAccountAuditConfiguration", Kind: Read, Resource: "auditConfiguration", AuthorizeResource: iotAnyResource},
		{Name: "UpdateAccountAuditConfiguration", Kind: Update, Resource: "auditConfiguration", AuthorizeResource: iotAnyResource,
			Fields: []string{"roleArn", "auditCheckConfigurations"}, Check: iotAuditSettings, Patch: iotMergeAuditSettings},
		// No scheduled audit exists that deleteScheduledAudits could delete.
		{Name: "DeleteAccountAuditConfiguration", Kind: Delete, Resource: "auditConfiguration", AuthorizeResource: iotAnyResource, Accept: []string{"deleteScheduledAudits"}},
		{Name: "StartOnDemandAuditTask", Kind: Native, Handle: iotStartAudit},
		{Name: "DescribeAuditTask", Kind: Native, Handle: iotDescribeAudit},
		{Name: "ListAuditTasks", Kind: Native, Handle: iotListAudits},
		{Name: "ListAuditFindings", Kind: Native, Handle: iotListFindings},
		{Name: "DescribeAuditFinding", Kind: Native, Handle: iotDescribeFinding},
		{Name: "CreateTopicRule", Kind: Create, Resource: "topicRule", From: "topicRulePayload", Accept: []string{"tags"}, Check: iotCheckRule, PassRoles: iotRuleRoles, Record: iotRuleTags},
		{Name: "GetTopicRule", Kind: Read, Resource: "topicRule", Lookup: "ruleName"},
		{Name: "ListTopicRules", Kind: List, Resource: "topicRule", ListRequiresWildcard: true, Filters: map[string]string{"ruleDisabled": "ruleDisabled"}},
		{Name: "ReplaceTopicRule", Kind: Update, Resource: "topicRule", Lookup: "ruleName", From: "topicRulePayload", Check: iotCheckRule, PassRoles: iotRuleRoles,
			Fields: []string{"sql", "description", "actions", "ruleDisabled", "awsIotSqlVersion", "errorAction"}, Replaces: true, Merged: iotRuleMerged, Record: iotRuleDisabled},
		{Name: "EnableTopicRule", Kind: Update, Resource: "topicRule", Lookup: "ruleName", Set: map[string]any{"ruleDisabled": false}},
		{Name: "DisableTopicRule", Kind: Update, Resource: "topicRule", Lookup: "ruleName", Set: map[string]any{"ruleDisabled": true}, Record: iotRuleDisabled},
		{Name: "DeleteTopicRule", Kind: Delete, Resource: "topicRule", Lookup: "ruleName"},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: iotTaggable},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn", Check: iotTaggable},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn", Check: iotTaggable},
		{Name: "AddThingToThingGroup", Kind: Native, Handle: iotGroupChange},
		{Name: "RemoveThingFromThingGroup", Kind: Native, Handle: iotGroupChange},
		{Name: "ListThingsInThingGroup", Kind: Native, Handle: iotGroupList},
		{Name: "ListThingGroupsForThing", Kind: Native, Handle: iotGroupList},
		{Name: "CreateJob", Kind: Native, Handle: iotCreateJob, Check: iotCheckCreateJob},
		{Name: "DescribeJob", Kind: Native, Handle: iotDescribeJob},
		{Name: "GetJobDocument", Kind: Native, Handle: iotDescribeJob},
		{Name: "ListJobs", Kind: Native, Handle: iotListJobs},
		{Name: "UpdateJob", Kind: Native, Handle: iotJobChange, Check: iotCheckUpdateJob},
		{Name: "CancelJob", Kind: Native, Handle: iotJobChange, Check: iotCheckJobState},
		{Name: "DeleteJob", Kind: Native, Handle: iotJobChange, Check: iotCheckJobState},
		{Name: "DescribeJobExecution", Kind: Native, Handle: iotDescribeExecution},
		{Name: "ListJobExecutionsForJob", Kind: Native, Handle: iotListExecutions},
		{Name: "ListJobExecutionsForThing", Kind: Native, Handle: iotListExecutions},
		{Name: "CancelJobExecution", Kind: Native, Handle: iotExecutionChange, Check: iotCheckJobState},
		{Name: "DeleteJobExecution", Kind: Native, Handle: iotExecutionChange, Check: iotCheckJobState},
		{Name: "CreateKeysAndCertificate", Kind: Native, Handle: iotCreateKeysAndCertificate},
		{Name: "RegisterCertificateWithoutCA", Kind: Native, Handle: iotRegisterCertificateWithoutCA},
		{Name: "DescribeCertificate", Kind: Native, Handle: iotDescribeCertificate},
		{Name: "ListCertificates", Kind: Native, Handle: iotListCertificates},
		{Name: "UpdateCertificate", Kind: Native, Handle: iotUpdateCertificate},
		{Name: "DeleteCertificate", Kind: Native, Handle: iotDeleteCertificate},
		{Name: "AttachPolicy", Kind: Native, Handle: iotAttachPolicy},
		{Name: "DetachPolicy", Kind: Native, Handle: iotDetachPolicy},
		{Name: "ListAttachedPolicies", Kind: Native, Handle: iotListAttachedPolicies},
		{Name: "ListTargetsForPolicy", Kind: Native, Handle: iotListTargetsForPolicy},
		{Name: "AttachThingPrincipal", Kind: Native, Handle: iotAttachThingPrincipal},
		{Name: "DetachThingPrincipal", Kind: Native, Handle: iotDetachThingPrincipal},
		{Name: "ListThingPrincipals", Kind: Native, Handle: iotListThingPrincipals},
		{Name: "ListPrincipalThings", Kind: Native, Handle: iotListPrincipalThings},
	},
	Bounds: []string{
		"Things, thing types, policies, static thing groups and Device Defender security profiles are registry metadata that only the audits and operator reports described below read. Messages, retained messages and MQTT over WebSocket belong to the AWS IoT data plane (iot-data) of the simulator, whose clients sign in with IAM credentials and are not tied to a thing; no device shadow exists. RegisterCertificate, RegisterCACertificate, CreateCertificateFromCsr, certificate transfers, CreatePolicyVersion, AttachPrincipalPolicy, ListThingPrincipalsV2, CreateTopicRuleDestination, UpdateThingGroupsForThing, dynamic thing groups, job templates, AssociateTargetsWithJob and the other device and data APIs return UnknownOperationException with HTTP 501.",
		"A topic rule runs its actions for messages that match its FROM clause, from Publish, MQTT clients, Wills, republish actions and AWS IoT Wireless destinations. CreateTopicRule and ReplaceTopicRule refuse what cannot run: the SQL subset in SqlParseException (no CASE, IN, EXISTS, nested query, object or array literal, SET, protobuf or function that calls a service; a selected expression that is no attribute needs AS) and action types other than sqs, sns, lambda, s3, dynamoDB (INSERT only), dynamoDBv2, cloudwatchLogs and republish, republish headers, SNS JSON format, S3 ACLs other than private and batchMode in InvalidRequestException. SQL versions 2015-10-08 (default) and 2016-03-23. A target without a template is checked when the rule is stored: FIFO queues, other Regions and accounts, reserved topics ($ or $$) and services that --aws-route hands to another backend are refused. Every action runs with what its role allows, which must trust iot.amazonaws.com without a condition; a function's own resource policy must allow the rule. A missing rule answers UnauthorizedException, and the topic filter of ListTopicRules is refused (simulator choices).",
		"Messages wait for a rule in the database, and what the actions of one message write and the end of its wait are one transaction: a stop undoes both and the next start runs it again, so only a Lambda function can run twice. A message whose run cannot finish, or that was the first to run at three starts without an end, is dropped with a record. A failed action is undone, not tried again, does not stop the others, starts the error action once per message with the documented JSON, and is recorded for the team operator at POST /_simulator/v1/iot/rule-actions, which is no AWS API and refuses participants. Disabling or deleting a rule drops its waiting messages. Limits: 10 actions per rule (documented); 100 rules per Region, 64 KiB per rule, 8 KiB, 256 values and operators and 32 levels per SQL statement, 1 MiB that the statement and all templates of a rule read, compare and make for one message, 1024 characters per number, 2 KB per parameter with its templates replaced, 128 KB per message of an action (also of the error action), 512 bytes of the target and of the reason in a record, 1000 messages and 32 MiB waiting, 1000 accepted Lambda events, 1000 records per Region and 10 republish actions in a row (simulator choices); a message beyond them is recorded as failed.",
		"AddThingToThingGroup and RemoveThingFromThingGroup name the thing and the static thing group by name or ARN (both, when sent, must name the same resource) and are authorized on both ARNs. A thing belongs to at most 10 thing groups (the documented AWS IoT Core quota; an 11th answers InvalidRequestException); adding a member again and removing a thing that is not a member succeed without change (a simulator choice). Membership binds the thing's and the group's ids, so deleting either ends it and a new thing or group of the same name starts without members. ListThingsInThingGroup and ListThingGroupsForThing list members in the order they were added; recursive is accepted because groups have no children. Lists return 100 entries when maxResults is absent (a simulator choice) and signed nextToken values.",
		"CreateJob stores a SNAPSHOT job with an inline document (up to 32768 characters; tabs and line breaks are allowed, other control characters are refused) and 1 to 100 targets (the documented Job Targets quota), each the ARN of a thing or a static thing group of this Region and account that exists, and creates one QUEUED execution (executionNumber 1, versionNumber 1) for each distinct thing named or in a named group at that moment. It is authorized as iot:CreateJob on the job ARN and on every target ARN. targetSelection CONTINUOUS, documentSource, presigned URLs, rollout, abort, timeout, retry and scheduling configurations, namespaces, job templates, document parameters, package versions and tags are refused with InvalidRequestException. A Region holds at most 100000 jobs (the documented active snapshot jobs quota, applied to every stored job), 10000 job executions and 32 MiB of job ids, targets, documents and texts (simulator choices); beyond them CreateJob answers LimitExceededException.",
		"A job is IN_PROGRESS until it is canceled, and COMPLETED, evaluated on read, once none of its executions is QUEUED or IN_PROGRESS (also when it has none); completedAt is the latest execution update. An execution whose thing was deleted reads as REMOVED and counts as terminal, with its last stored lastUpdatedAt. UpdateJob changes only description. CancelJob of an IN_PROGRESS job cancels its QUEUED executions, and with force also its IN_PROGRESS ones, setting forceCanceled to the force value; canceling a COMPLETED or CANCELED job answers InvalidRequestException (a simulator choice, the API reference names no error). DeleteJob removes the job and its executions at once, so DELETION_IN_PROGRESS is never reported; an IN_PROGRESS job needs force, else InvalidStateTransitionException. Jobs are kept until DeleteJob; the documented 730-day retention of inactive jobs is not applied.",
		"CancelJobExecution cancels a QUEUED execution, and an IN_PROGRESS one only with force (else InvalidStateTransitionException, also for a terminal execution); an expectedVersion that is not the current version answers VersionConflictException. DeleteJobExecution removes an execution, an IN_PROGRESS one only with force. executionNumber must be 1. statusDetails hold at most 10 pairs with values of at most 1024 characters (documented). No execution ever becomes TIMED_OUT, no notification is published and ListJobs, ListJobExecutionsForJob and ListJobExecutionsForThing list in creation order; namespaceId is refused.",
		"CreateKeysAndCertificate creates a 2048-bit RSA key pair and a self-signed X.509 client certificate (subject TenkaCloud Simulator IoT certificate, valid until 2049-12-31T23:59:59Z, a simulator choice) and returns the private key once; it is never stored. RegisterCertificateWithoutCA accepts exactly one PEM CERTIFICATE block with RSA keys of at least 2048 bits or ECC NIST P-256, P-384 or P-521 keys and the documented signature algorithms (others answer CertificateValidationException); status ACTIVE or INACTIVE, INACTIVE when omitted (a simulator choice), certificateMode SNI_ONLY. certificateId is the SHA-256 of the DER certificate; registering it again in the same Region answers ResourceAlreadyExistsException. A Region holds at most 10000 certificates and the team 32 MiB of certificate PEM (simulator choices; beyond them InvalidRequestException). Certificates never authenticate a connection (no TLS client certificate is accepted), and only a Device Defender audit looks at their expiry.",
		"UpdateCertificate sets ACTIVE, INACTIVE or REVOKED (PENDING_TRANSFER, PENDING_ACTIVATION and the deprecated REGISTER_INACTIVE answer InvalidRequestException); setting the current status changes nothing; a REVOKED certificate cannot change status (CertificateStateException, the error code is a simulator choice). DeleteCertificate refuses an ACTIVE certificate with CertificateStateException and a certificate attached to a thing, or to a policy without forceDelete, with DeleteConflictException; forceDelete detaches its policies. ListCertificates lists newest first unless isAscendingOrder is true, 25 per page by default (documented).",
		"AttachPolicy, DetachPolicy and ListAttachedPolicies take only certificate ARNs of this Region and account as target; thing groups and Amazon Cognito identities answer InvalidRequestException, and certificate ARNs of another Region or account answer ResourceNotFoundException (DetachPolicy succeeds without change). A certificate holds at most 10 policies (the documented quota; an 11th answers LimitExceededException); attaching an attached policy again and detaching one that is not attached succeed without change (simulator choices). DeletePolicy of an attached policy answers DeleteConflictException. These policies never authorize an MQTT client, which IAM policies do; only a Device Defender audit reads them.",
		"AttachThingPrincipal and DetachThingPrincipal take certificate ARNs only. thingPrincipalType defaults to NON_EXCLUSIVE_THING (a simulator choice) and attaching again replaces the type; a certificate attached exclusively to one thing cannot be attached to another, and a certificate attached to other things cannot be attached exclusively (InvalidRequestException). Detaching a principal that is not attached succeeds. A Region holds at most 10000 thing-principal attachments (a simulator choice). DeleteThing of a thing with principals answers InvalidRequestException (the API reference does not say; a simulator choice). ListThingPrincipals, ListPrincipalThings, ListAttachedPolicies and ListTargetsForPolicy list in attachment order, 25 per page by default (a simulator choice), with tokens bound to the operation, Region and target. An identity policy denial answers AccessDeniedException with HTTP 403, as for every AWS IoT operation of the simulator.",
		"Versions of things, thing groups and security profiles stay 1, so expectedVersion must be 1. Creating an existing name fails with ResourceAlreadyExistsException even when the configuration is identical. Things store thingTypeName without checking that the type exists; billing groups, thing group parents, attribute merging and removeThingType are refused, and empty attribute values remove the attribute.",
		"Thing types cannot be deprecated (DeprecateThingType returns HTTP 501) and are deleted at once without checking things that use them. Policies hold only version 1, policy documents must be JSON objects with a Statement and at most 2048 characters excluding whitespace, and CreatePolicy with tags is also authorized as iot:TagResource on the policy ARN. UpdateThingGroup replaces thingGroupProperties as a whole, and UpdateSecurityProfile delete flags are refused.",
		"Things cannot be tagged, as in the official API. ListThings attribute filters, ListThingGroups parent, prefix and recursive filters, ListSecurityProfiles dimension and metric filters, ListPolicies ascendingOrder and ListTagsForResource nextToken are refused. Deleting a missing thing succeeds, as documented, and so does deleting a missing thing group or security profile, whose official operations model no not-found error.",
		"Device Defender Audit: UpdateAccountAuditConfiguration enables IOT_POLICY_OVERLY_PERMISSIVE_CHECK, DEVICE_CERTIFICATE_EXPIRING_CHECK and DEVICE_CERTIFICATE_AGE_CHECK; enabling any of the 14 other official checks is refused with the reason, and auditNotificationTargetConfigurations is refused because nothing is published. The first call needs roleArn (also authorized as iam:PassRole) and an enabled check, as documented; the role is stored, never assumed. StartOnDemandAuditTask evaluates the stored certificates and policies at once, so an audit is always COMPLETED. IOT_POLICY_OVERLY_PERMISSIVE_CHECK follows a simulator rule built from the examples of the official check page: an Allow statement gives a data plane action on a resource whose first wildcard stands at or before the device name; Deny statements and conditions other than iot:Connection.Thing.IsAttached are not considered, and a finding says that the rule is the simulator's. The age of a certificate counts from when it last became ACTIVE. Audits and findings are kept 90 days (documented), and at most 100 audits and 25000 findings per Region (simulator choices; the oldest go first).",
		"Scheduled audits, CancelAuditTask, audit suppressions, mitigation actions and tasks, custom metrics, dimensions, behavior model training, ValidateSecurityProfileBehaviors, PutVerificationStateOnViolation and ListMetricValues return HTTP 501.",
		"Device Defender Detect: AttachSecurityProfile takes a static thing group of this Region and account, all/things or all/registered-things (all/unregistered-things answers InvalidRequestException: MQTT clients are not observed as devices), at most 5 profiles per target (documented). Attaching again and detaching what is not attached succeed (simulator choices); deleting the profile, the group or a membership ends what followed from it. No device sends metrics: the team operator reports one datapoint per metric of a registered thing with POST /_simulator/v1/iot/device-metrics, which is no AWS API and refuses participants. Each datapoint is judged at once against the static criteria of every covering profile, with consecutiveDatapointsToAlarm and consecutiveDatapointsToClear (1 when absent); durationSeconds is taken as already aggregated. Statistical thresholds, ML Detect and metric dimensions are reported as not evaluated. A changed behavior starts anew and its violation is no longer active; alarm-invalidated is never reported. No alert is sent to alertTargets. Violation events are kept 30 days (documented) and at most 10000 per Region (a simulator choice).",
	},
}

// iotExpectedVersion compares optimistic-locking versions with the single
// version the simulator stores.
func iotExpectedVersion(input map[string]any) error {
	if version, ok := input["expectedVersion"].(int64); ok && version != 1 {
		return Failure("VersionConflictException", "The simulator stores version 1 of every IoT registry resource.")
	}
	return nil
}

// iotAttributes flattens an attribute payload into the stored attribute map,
// dropping empty values (which remove an attribute) and refusing merges.
func iotAttributes(payload map[string]any) (map[string]any, error) {
	if merge, _ := payload["merge"].(bool); merge {
		return nil, Failure("InvalidRequestException", "Attribute merging is not supported by the simulator; send the complete attribute map.")
	}
	attributes := map[string]any{}
	values, _ := payload["attributes"].(map[string]any)
	for key, value := range values {
		if value != "" {
			attributes[key] = value
		}
	}
	return attributes, nil
}

// iotThing converts the attribute payload of thing writes into the stored
// attributes member and refuses references the simulator does not model.
func iotThing(input map[string]any) error {
	if err := iotExpectedVersion(input); err != nil {
		return err
	}
	if _, ok := input["billingGroupName"]; ok {
		return Failure("InvalidRequestException", "Billing groups are not implemented by the simulator.")
	}
	if remove, _ := input["removeThingType"].(bool); remove {
		return Failure("InvalidRequestException", "removeThingType is not supported by the simulator.")
	}
	delete(input, "removeThingType")
	if payload, ok := input["attributePayload"].(map[string]any); ok {
		attributes, err := iotAttributes(payload)
		if err != nil {
			return err
		}
		delete(input, "attributePayload")
		input["attributes"] = attributes
	}
	return nil
}

// iotThingGroup refuses thing group hierarchies and attribute merging.
func iotThingGroup(input map[string]any) error {
	if err := iotExpectedVersion(input); err != nil {
		return err
	}
	if _, ok := input["parentGroupName"]; ok {
		return Failure("InvalidRequestException", "Thing group hierarchies are not modeled by the simulator.")
	}
	properties, _ := input["thingGroupProperties"].(map[string]any)
	if payload, ok := properties["attributePayload"].(map[string]any); ok {
		attributes, err := iotAttributes(payload)
		if err != nil {
			return err
		}
		properties["attributePayload"] = map[string]any{"attributes": attributes}
	}
	return nil
}

// iotPolicyDocument requires a JSON policy document with statements of at
// most 2048 characters excluding whitespace, as documented.
func iotPolicyDocument(input map[string]any) error {
	var document map[string]any
	text, _ := input["policyDocument"].(string)
	if json.Unmarshal([]byte(text), &document) != nil || document["Statement"] == nil || len(strings.Join(strings.Fields(text), "")) > 2048 {
		return Failure("MalformedPolicyException", "The policy document must be a JSON object with a Statement and at most 2048 characters excluding whitespace.")
	}
	return nil
}

// iotSecurityProfile requires unique behavior names and refuses the delete
// flags of updates, whose removal semantics the simulator does not apply.
func iotSecurityProfile(input map[string]any) error {
	if err := iotExpectedVersion(input); err != nil {
		return err
	}
	for _, flag := range []string{"deleteBehaviors", "deleteAlertTargets", "deleteAdditionalMetricsToRetain", "deleteMetricsExportConfig"} {
		if set, _ := input[flag].(bool); set {
			return Failure("InvalidRequestException", "Security profile delete flags are not supported by the simulator; send the replacement members instead.")
		}
		delete(input, flag)
	}
	names := map[string]bool{}
	behaviors, _ := input["behaviors"].([]any)
	for _, item := range behaviors {
		behavior, _ := item.(map[string]any)
		name, _ := behavior["name"].(string)
		if names[name] {
			return Failure("InvalidRequestException", "Behavior names must be unique within a security profile.")
		}
		names[name] = true
	}
	return nil
}

// iotTaggable refuses thing ARNs: things carry attributes, not tags.
func iotTaggable(input map[string]any) error {
	arn, _ := input["resourceArn"].(string)
	if strings.Contains(arn, ":thing/") {
		return Failure("InvalidRequestException", "Things cannot be tagged; use thing attributes.")
	}
	if strings.HasSuffix(arn, ":auditconfiguration") {
		return Failure("InvalidRequestException", "The audit configuration has no ARN and cannot be tagged.")
	}
	return nil
}

var greengrassV2 = &Service{
	Model: "greengrassv2", Title: "AWS IoT Greengrass", IAMPrefix: "greengrass", Issues: []int{157},
	Resources: []*Resource{
		{Kind: "serviceRole", Shape: "GetServiceRoleForAccountResponse", Singleton: true, ID: "name",
			ARN: "arn:{partition}:greengrass:{region}:{account}:servicerole", NameMember: "roleArn"},
	},
	Ops: []Op{
		{Name: "AssociateServiceRoleToAccount", Kind: Put, Resource: "serviceRole", Touch: []string{"associatedAt"}, Check: greengrassRole},
		{Name: "GetServiceRoleForAccount", Kind: Read, Resource: "serviceRole"},
		{Name: "DisassociateServiceRoleFromAccount", Kind: Delete, Resource: "serviceRole", Set: map[string]any{"disassociatedAt": "$now"}},
		{Name: "CreateComponentVersion", Kind: Native, Handle: greengrassComponents},
		{Name: "DescribeComponent", Kind: Native, Handle: greengrassComponents},
		{Name: "GetComponent", Kind: Native, Handle: greengrassComponents},
		{Name: "ListComponents", Kind: Native, Handle: greengrassComponents},
		{Name: "ListComponentVersions", Kind: Native, Handle: greengrassComponents},
		{Name: "DeleteComponent", Kind: Native, Handle: greengrassComponents},
		{Name: "CreateDeployment", Kind: Native, Handle: greengrassOperation},
		{Name: "GetDeployment", Kind: Native, Handle: greengrassOperation},
		{Name: "ListDeployments", Kind: Native, Handle: greengrassOperation},
		{Name: "CancelDeployment", Kind: Native, Handle: greengrassOperation},
		{Name: "DeleteDeployment", Kind: Native, Handle: greengrassOperation},
		{Name: "ListCoreDevices", Kind: Native, Handle: greengrassOperation},
		{Name: "GetCoreDevice", Kind: Native, Handle: greengrassOperation},
		{Name: "DeleteCoreDevice", Kind: Native, Handle: greengrassOperation},
		{Name: "ListInstalledComponents", Kind: Native, Handle: greengrassOperation},
		{Name: "ListEffectiveDeployments", Kind: Native, Handle: greengrassOperation},
		{Name: "GetConnectivityInfo", Kind: Native, Handle: greengrassOperation},
		{Name: "UpdateConnectivityInfo", Kind: Native, Handle: greengrassOperation},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Handle: greengrassOperation},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn", Handle: greengrassOperation},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn", Handle: greengrassOperation},
	},
	Bounds: []string{
		"Greengrass V2 control plane only; no Greengrass nucleus, IoT job or device runs, and nothing is sent over MQTT. The V1 API (groups, definitions, bulk deployments) is not served: AWS ended support for AWS IoT Greengrass V1 on October 7, 2026 and its API operations are no longer available, so V1-only paths answer UnknownOperationException with HTTP 404. The paths both versions share (service role, connectivity information) are served once with the V2 wire shapes: their members match V1 except the optional response message, which the simulator never returns, and V1 clients receive the V2 errors ValidationException and InternalServerException instead of BadRequestException and InternalServerErrorException. The Regional service role association needs iam:PassRole on the role and is stored without checking that the role exists or carries AWSGreengrassResourceAccessRolePolicy, nothing assumes it, and disassociating when no role is associated fails with ResourceNotFoundException (HTTP 404).",
		"Components are private component versions created from an inline JSON or YAML recipe (RecipeFormatVersion 2020-01-25, a ComponentName without colons and a semantic ComponentVersion whose parts are at most 999999). A version is DEPLOYABLE as soon as it is created. Recipes that declare Artifacts are refused because nothing can be fetched, lambdaFunction is refused, and AWS-provided public components are not catalogued: ListComponents scope PUBLIC and component ARNs of account aws are refused with ValidationException. GetComponent returns the recipe as it was sent in its own format, or converted to the other format; without recipeOutputFormat it uses the format the recipe was sent in (a simulator choice). DescribeComponent platforms come from the recipe manifests. Tags sent with CreateComponentVersion belong to the component version; a component ARN has its own tags, which go when its last version is deleted. Quotas: 5,000 components per Region, 5,000 versions per component and 16 KB per recipe (documented), answered with ServiceQuotaExceededException whose quotaCode is a simulator label. ResolveComponentCandidates and GetComponentVersionArtifact return UnknownOperationException with HTTP 501.",
		"Deployments target an AWS IoT thing or thing group that exists in this Region of the simulator's AWS IoT store, and every component version they name must be a private version in this Region (ResourceNotFoundException otherwise). A deployment is ACTIVE until it is canceled or a new deployment for the same target replaces it; the replaced revision becomes CANCELED, as the Cancel deployments guide says previous deployments cancel. COMPLETED, FAILED and INACTIVE never occur because no device runs a deployment. No IoT job is created, so iotJobId and iotJobArn are omitted; job and deployment policies are stored and returned (with the documented policy defaults) but never applied. Only an ACTIVE deployment can be canceled and only a deployment that is not ACTIVE can be deleted (ConflictException otherwise). parentTargetArn on CreateDeployment is refused; the deployment document size quotas are not enforced; at most 1,000 deployments are kept per Region (a simulator limit).",
		"Core devices are synthetic: on AWS the Greengrass nucleus running on a device registers one, and the simulator runs none, so a core device exists only after the simulator operator reports one for an existing AWS IoT thing of the Region through the operator-only control POST /_simulator/v1/greengrass/core-devices (not an AWS API; participants cannot call it). GetCoreDevice, ListCoreDevices and ListInstalledComponents return the operator's last report; the times are those of the reports, and lastInstallationSource is omitted because no deployment installed anything. ListInstalledComponents lists root components unless topologyFilter is ALL, as documented. ListEffectiveDeployments lists every stored deployment that targets the thing or a thing group it belongs to now: QUEUED while the deployment is ACTIVE and CANCELED afterwards, always with a reason that says it was never delivered; no other status occurs, no deployment changes a report, and iotJobId is omitted. ListCoreDevices with thingGroupArn is empty, because the filter selects devices that successfully deployed a deployment of the group. DeleteCoreDevice removes the report and keeps the thing. At most 1,000 core devices are kept per Region (a simulator limit); thing names longer than the documented 124 bytes are refused. The client device association operations return UnknownOperationException with HTTP 501.",
		"Connectivity information is stored per thing name and returned as sent, with a new version ID on every update; reading a thing that has none returns no ConnectivityInfo (a simulator choice). Lists return 50 items by default (documented for ListDeployments, a simulator choice for the others), and ClientToken replays are honoured for the documented 8 hours; a reused token with other parameters returns ConflictException (a simulator choice). Tags follow the Tag Editor naming limits: at most 50 per resource and no aws: prefix; a CreateComponentVersion or CreateDeployment that carries tags also needs greengrass:TagResource on the new resource.",
	},
}

var iamRoleARN = regexp.MustCompile(`^arn:aws:iam::[0-9]{12}:role/.+$`)

// greengrassRole requires an IAM role ARN for the service role.
func greengrassRole(input map[string]any) error {
	if arn, _ := input["roleArn"].(string); !iamRoleARN.MatchString(arn) {
		return Failure("ValidationException", "roleArn must be an IAM role ARN.")
	}
	return nil
}

var iotSiteWise = &Service{
	Model: "iotsitewise", Title: "AWS IoT SiteWise", IAMPrefix: "iotsitewise", Issues: []int{158},
	Resources: []*Resource{
		{Kind: "gateway", Shape: "DescribeGatewayResponse", Summary: "GatewaySummary", ID: "uuid",
			ARN:       "arn:{partition}:iotsitewise:{region}:{account}:gateway/{id}",
			ARNMember: "gatewayArn", NameMember: "gatewayName", IDMember: "gatewayId", Limit: 100, TagOnCreate: "TagResource",
			Generate: map[string]any{"gatewayCapabilitySummaries": []any{}, "creationDate": "$now", "lastUpdateDate": "$now"}},
		{Kind: "loggingOptions", Shape: "DescribeLoggingOptionsResponse", Singleton: true, ID: "name",
			ARN: "arn:{partition}:iotsitewise:{region}:{account}:logging-options", NameMember: "loggingOptions",
			Generate: map[string]any{"loggingOptions": map[string]any{"level": "OFF"}}},
	},
	Ops: []Op{
		{Name: "CreateGateway", Kind: Create, Resource: "gateway", Check: siteWiseGatewayPlatform},
		{Name: "DescribeGateway", Kind: Read, Resource: "gateway", Lookup: "gatewayId"},
		{Name: "ListGateways", Kind: List, Resource: "gateway"},
		{Name: "UpdateGateway", Kind: Update, Resource: "gateway", Lookup: "gatewayId", Fields: []string{"gatewayName"}, Touch: []string{"lastUpdateDate"}},
		{Name: "DeleteGateway", Kind: Delete, Resource: "gateway", Lookup: "gatewayId"},
		{Name: "DescribeLoggingOptions", Kind: Read, Resource: "loggingOptions"},
		{Name: "PutLoggingOptions", Kind: Put, Resource: "loggingOptions"},
		{Name: "CreateAssetModel", Kind: Native, Handle: swCreateAssetModel},
		{Name: "DescribeAssetModel", Kind: Native, Handle: swDescribeAssetModel},
		{Name: "ListAssetModels", Kind: Native, Handle: swListAssetModels},
		{Name: "DeleteAssetModel", Kind: Native, Handle: swDeleteAssetModel},
		{Name: "CreateAsset", Kind: Native, Handle: swCreateAsset},
		{Name: "DescribeAsset", Kind: Native, Handle: swDescribeAsset},
		{Name: "ListAssets", Kind: Native, Handle: swListAssets},
		{Name: "DeleteAsset", Kind: Native, Handle: swDeleteAsset},
		{Name: "AssociateAssets", Kind: Native, Handle: swAssociateAssets},
		{Name: "DisassociateAssets", Kind: Native, Handle: swDisassociateAssets},
		{Name: "ListAssociatedAssets", Kind: Native, Handle: swListAssociatedAssets},
		{Name: "BatchPutAssetPropertyValue", Kind: Native, Handle: swBatchPut},
		{Name: "GetAssetPropertyValue", Kind: Native, Handle: swGetValue},
		{Name: "GetAssetPropertyValueHistory", Kind: Native, Handle: swGetHistory},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Asset models, assets, asset associations and asset property values are native: CreateAssetModel, DescribeAssetModel, ListAssetModels, DeleteAssetModel, CreateAsset, DescribeAsset, ListAssets, DeleteAsset, AssociateAssets, DisassociateAssets, ListAssociatedAssets, BatchPutAssetPropertyValue, GetAssetPropertyValue and GetAssetPropertyValueHistory. UpdateAssetModel, UpdateAsset, the asset property, composite model, interface, aggregate, interpolation, batch query, bulk import, time series, portal, project, dashboard, access policy, dataset, computation model, action, query and assistant operations return UnknownOperationException with HTTP 501.",
		"Asset models are of type ASSET_MODEL with attribute and measurement properties of type STRING, INTEGER, DOUBLE or BOOLEAN (at most 500, the documented root-property quota) and hierarchies (at most 30, the documented quota) whose child model must exist in the Region; transform and metric properties (no formula is evaluated), STRUCT properties, composite models, COMPONENT_MODEL and INTERFACE types, external IDs and the If-Match, If-None-Match and Match-For-Version-Type headers are refused with InvalidRequestException. Attribute defaults are checked against the documented ranges (32-bit integers, doubles in [-10^100, 10^100], true or false, strings of at most 1024 bytes) and are reported by DescribeAssetModel only: an attribute has no current value until one is ingested. Asset model names are unique per Region (ResourceAlreadyExistsException); at most 10,000 asset models per Region and 10,000 assets per asset model exist (documented quotas, LimitExceededException with HTTP 410).",
		"Asset models and assets are CREATING for 2 seconds (a simulator choice) and then ACTIVE, evaluated against the engine clock; FAILED, UPDATING and PROPAGATING are never reported. CreateAsset needs an ACTIVE model and AssociateAssets and BatchPutAssetPropertyValue an ACTIVE asset (ConflictingOperationException); GetAssetPropertyValue and GetAssetPropertyValueHistory refuse an asset that is not ACTIVE with InvalidRequestException. DeleteAssetModel refuses a model that still has assets or that another model's hierarchy names, and DeleteAsset an asset with a parent or children (ConflictingOperationException with resourceId and resourceArn); both remove the resource at once and answer DELETING, and a deleted asset's property data is removed with it. clientToken replays the earlier create for 24 hours; a token reused with other parameters, or naming a deleted resource, is refused with InvalidRequestException.",
		"AssociateAssets requires a hierarchy of the parent's model whose child model is the child asset's model; an asset has at most one parent, a cycle is refused, a repeated association answers ResourceAlreadyExistsException, and a parent has at most 2,000 children (documented quota). ListAssets lists the assets of one model (filter ALL, the default, requires assetModelId) or the assets without a parent (TOP_LEVEL); list pages hold 1 to 250 items, 50 by default (documented), with a nextToken bound to the operation and Region.",
		"BatchPutAssetPropertyValue takes 1 to 10 entries of 1 to 10 values that name assetId and propertyId; propertyAlias is refused because no alias can be set. Each entry is authorized on its asset on its own and a denied entry is reported as AccessDeniedException. Timestamps outside [-7 days, +10 minutes] of the engine clock are TimestampOutOfRangeException; values must match the property data type (32-bit integers, doubles in [-10^10, 10^10], strings of at most 1024 bytes without control characters, booleans), and nullValue needs the quality BAD or UNCERTAIN and the matching valueType. Without enablePartialEntryProcessing an invalid value fails its whole entry. A value with the timestamp and quality of a stored one replaces it; at most 10 values per second per quality (documented quota) and 10,000 values per asset property (a simulator choice) are stored, otherwise LimitExceededException.",
		"GetAssetPropertyValue returns the value with the latest timestamp (GOOD before UNCERTAIN before BAD at the same instant, a simulator choice) or no propertyValue. GetAssetPropertyValueHistory returns values with a timestamp after startDate and at or before endDate, optionally of one quality, ASCENDING by default, at most maxResults (20,000, documented; 100 by default, a simulator choice) per page. No value is sent to AWS IoT Core, Amazon S3 or any other service.",
		"Gateways are configuration metadata: no SiteWise Edge software, Greengrass core device or Siemens Industrial Edge device is contacted, no capability configuration is synchronized and no data is ingested through them. Portals, projects, dashboards, access policies, datasets, computation models and time series return UnknownOperationException with HTTP 501.",
		"Gateway platforms must name exactly one of greengrass, greengrassV2 or siemensIE; the referenced group, core device or thing is not checked, and iam:PassRole, which the service authorization reference lists for CreateGateway, is not evaluated because CreateGateway names no role. Creates with tags also need iotsitewise:TagResource on the new resource. Logging options default to OFF and no log is written. SDK clients must disable host-prefix injection (botocore inject_host_prefix=False) because the official api., data. and monitor. host prefixes cannot address the loopback endpoint.",
	},
}

// siteWiseGatewayPlatform requires exactly one gateway platform, as the
// official union-like structure documents.
func siteWiseGatewayPlatform(input map[string]any) error {
	if platform, _ := input["gatewayPlatform"].(map[string]any); len(platform) != 1 {
		return Failure("InvalidRequestException", "gatewayPlatform must name exactly one of greengrass, greengrassV2 or siemensIE.")
	}
	return nil
}

var iotTwinMaker = &Service{
	Model: "iottwinmaker", Title: "AWS IoT TwinMaker", IAMPrefix: "iottwinmaker", Issues: []int{159},
	Resources: []*Resource{
		{Kind: "workspace", Shape: "GetWorkspaceResponse", Summary: "WorkspaceSummary", ID: "name",
			ARN:       "arn:{partition}:iottwinmaker:{region}:{account}:workspace/{name}",
			ARNMember: "arn", NameMember: "workspaceId", Unique: true, Limit: 15,
			Generate: map[string]any{"creationDateTime": "$now", "updateDateTime": "$now", "linkedServices": []any{}}},
		{Kind: "scene", Shape: "GetSceneResponse", Summary: "SceneSummary", ID: "name", Parent: "workspace", ParentMember: "workspaceId",
			ARN:       "arn:{partition}:iottwinmaker:{region}:{account}:workspace/{parent}/scene/{name}",
			ARNMember: "arn", NameMember: "sceneId", Unique: true, Limit: 100,
			Generate: map[string]any{"workspaceId": "$parentId", "creationDateTime": "$now", "updateDateTime": "$now"}},
		{Kind: "componentType", Shape: "GetComponentTypeResponse", Summary: "ComponentTypeSummary", ID: "name", Parent: "workspace", ParentMember: "workspaceId",
			ARN:       "arn:{partition}:iottwinmaker:{region}:{account}:workspace/{parent}/component-type/{name}",
			ARNMember: "arn", NameMember: "componentTypeId", Unique: true, Limit: tmMaxComponentTypes},
		{Kind: "entity", Shape: "GetEntityResponse", Summary: "EntitySummary", ID: "name", Parent: "workspace", ParentMember: "workspaceId",
			ARN:       "arn:{partition}:iottwinmaker:{region}:{account}:workspace/{parent}/entity/{name}",
			ARNMember: "arn", NameMember: "entityId", Unique: true, Limit: tmMaxEntities},
	},
	Ops: []Op{
		{Name: "CreateWorkspace", Kind: Create, Resource: "workspace"},
		{Name: "GetWorkspace", Kind: Read, Resource: "workspace", Lookup: "workspaceId"},
		{Name: "ListWorkspaces", Kind: List, Resource: "workspace"},
		{Name: "UpdateWorkspace", Kind: Update, Resource: "workspace", Lookup: "workspaceId", Fields: []string{"description", "role", "s3Location"}, Touch: []string{"updateDateTime"}},
		{Name: "DeleteWorkspace", Kind: Delete, Resource: "workspace", Lookup: "workspaceId"},
		{Name: "CreateScene", Kind: Create, Resource: "scene", Parent: "workspaceId", AuthorizeParent: true},
		{Name: "GetScene", Kind: Read, Resource: "scene", Parent: "workspaceId", Lookup: "sceneId", AuthorizeChain: true},
		{Name: "ListScenes", Kind: List, Resource: "scene", Parent: "workspaceId", AuthorizeParent: true},
		{Name: "UpdateScene", Kind: Update, Resource: "scene", Parent: "workspaceId", Lookup: "sceneId", AuthorizeChain: true,
			Fields: []string{"contentLocation", "description", "capabilities", "sceneMetadata"}, Touch: []string{"updateDateTime"}},
		{Name: "DeleteScene", Kind: Delete, Resource: "scene", Parent: "workspaceId", Lookup: "sceneId", AuthorizeChain: true},
		{Name: "CreateComponentType", Kind: Native, Handle: tmCreateComponentType},
		{Name: "GetComponentType", Kind: Read, Resource: "componentType", Parent: "workspaceId", Lookup: "componentTypeId", Handle: tmGetComponentType, Described: true},
		{Name: "UpdateComponentType", Kind: Native, Handle: tmUpdateComponentType},
		{Name: "DeleteComponentType", Kind: Delete, Resource: "componentType", Parent: "workspaceId", Lookup: "componentTypeId", Handle: tmDeleteComponentType, Described: true},
		{Name: "ListComponentTypes", Kind: List, Resource: "componentType", Parent: "workspaceId", Handle: tmListComponentTypes, Described: true},
		{Name: "CreateEntity", Kind: Native, Handle: tmCreateEntity},
		{Name: "GetEntity", Kind: Read, Resource: "entity", Parent: "workspaceId", Lookup: "entityId", Handle: tmGetEntity, Described: true},
		{Name: "UpdateEntity", Kind: Native, Handle: tmUpdateEntity},
		{Name: "DeleteEntity", Kind: Delete, Resource: "entity", Parent: "workspaceId", Lookup: "entityId", Handle: tmDeleteEntity, Described: true},
		{Name: "ListEntities", Kind: List, Resource: "entity", Parent: "workspaceId", Handle: tmListEntities, Described: true},
		{Name: "ListComponents", Kind: Native, Handle: tmListComponents},
		{Name: "ListProperties", Kind: Native, Handle: tmListProperties},
		{Name: "GetPropertyValue", Kind: Native, Handle: tmGetPropertyValue},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceARN"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceARN"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceARN"},
	},
	Bounds: []string{
		"Workspaces, scenes, component types and entities are stored per team, Region and workspace. Workspace buckets, IAM roles and scene files in Amazon S3 are neither read nor checked, no pricing plan is modeled and scenes report no generated scene metadata. Quotas follow the AWS IoT TwinMaker endpoints and quotas page: 15 workspaces per Region, 100 scenes and 1,000 component types and 50,000 entities per workspace, 30 components per entity, 800 properties per component type or component, 10 parent component types, a component type hierarchy 10 deep and an entity hierarchy 30 deep; each refusal is ServiceQuotaExceededException with HTTP 402.",
		"Component types hold static property definitions only. functions (data connectors), compositeComponentTypes, propertyGroups, time-series properties (isTimeSeries) and parameter expressions in values are refused with ValidationException. A property with isStoredExternally makes the component type abstract, as the user guide describes for a type without a function to retrieve it, and an abstract type cannot be added to an entity. extendsFrom inherits property definitions from up to 10 parents; a property name declared by two different component types on one inheritance path is refused, and so is a cycle. isFinal, isImported and isSchemaInitialized are always false. AWS's built-in component types (com.amazon.*) are not present.",
		"Property values are checked against the data type: the value member that matches the type, every element of a LIST or MAP against nestedType when it is given, allowedValues, INTEGER in the 32-bit range and no control characters in text. A RELATIONSHIP value must name an entity of the workspace (and, with targetComponentName, one of its components) when it is stored; deleting the target later leaves the stored value as it is. Required properties need a value or a default. A singleton component type may appear once per entity. Component property definitions of their own, composite components and property groups are refused.",
		"UpdateComponentType replaces each member it is given and is refused with ValidationException when an existing entity would no longer validate. DeleteComponentType is refused while an entity component uses the type or another type extends it, DeleteEntity is refused while the entity has children unless isRecursive is set, and DeleteWorkspace is refused while the workspace has scenes, component types or entities; these refusals are the simulator's, with ValidationException. Create, update and delete responses report the CREATING, UPDATING and DELETING states, and the change is complete when the response is sent: every later read reports ACTIVE.",
		"ListEntities, ListComponentTypes, ListComponents and ListProperties page with the documented default of 25 and an opaque nextToken bound to the operation, Region and filters; several ListEntities filters must all match, a ListComponentTypes extendsFrom filter matches direct parents and namespace matches the component type ID up to its last period (the simulator's reading). ListProperties needs componentName. GetPropertyValue answers entity-specific queries (entityId and componentName) for static properties with the stored value or else the default; componentTypeId-only, componentPath, propertyGroupName, tabularConditions, maxResults and nextToken are refused with ValidationException.",
		"BatchPutPropertyValues, GetPropertyValueHistory and ExecuteQuery need a time-series store or the knowledge-graph query engine, and sync jobs, metadata transfer jobs and pricing plans are not modeled; those operations return UnknownOperationException with HTTP 501. Every operation checks the IAM actions on the resource types the service authorization reference lists, workspace first. ListTagsForResource paging members are refused. SDK clients must disable host-prefix injection (botocore inject_host_prefix=False) because the official api. and data. host prefixes cannot address the loopback endpoint.",
	},
}

var iotWireless = &Service{
	Model: "iotwireless", Title: "AWS IoT Wireless", IAMPrefix: "iotwireless", Issues: []int{160},
	Resources: []*Resource{
		{Kind: "destination", Shape: "GetDestinationResponse", Summary: "Destinations", ID: "name",
			ARN:       "arn:{partition}:iotwireless:{region}:{account}:Destination/{name}",
			ARNMember: "Arn", NameMember: "Name", Unique: true, Limit: 100, TagOnCreate: "TagResource"},
		{Kind: "deviceProfile", Shape: "GetDeviceProfileResponse", Summary: "DeviceProfile", ID: "uuid",
			ARN:       "arn:{partition}:iotwireless:{region}:{account}:DeviceProfile/{id}",
			ARNMember: "Arn", NameMember: "Name", IDMember: "Id", Limit: 100, TagOnCreate: "TagResource"},
		{Kind: "serviceProfile", Shape: "GetServiceProfileResponse", Summary: "ServiceProfile", ID: "uuid",
			ARN:       "arn:{partition}:iotwireless:{region}:{account}:ServiceProfile/{id}",
			ARNMember: "Arn", NameMember: "Name", IDMember: "Id", Limit: 100, TagOnCreate: "TagResource"},
		{Kind: "wirelessGateway", Shape: "GetWirelessGatewayResponse", Summary: "WirelessGatewayStatistics", ID: "uuid",
			ARN:       "arn:{partition}:iotwireless:{region}:{account}:WirelessGateway/{id}",
			ARNMember: "Arn", NameMember: "Name", IDMember: "Id", Limit: 100, TagOnCreate: "TagResource", CheckCreate: iwCheckGateway},
		{Kind: "wirelessDevice", Shape: "GetWirelessDeviceResponse", Summary: "WirelessDeviceStatistics", ID: "uuid",
			ARN:       "arn:{partition}:iotwireless:{region}:{account}:WirelessDevice/{id}",
			ARNMember: "Arn", NameMember: "Name", IDMember: "Id", Limit: 100, TagOnCreate: "TagResource", CheckCreate: iwCheckDevice},
	},
	Ops: []Op{
		{Name: "CreateDestination", Kind: Create, Resource: "destination", Handle: iwDestinationRole, AuthorizeResource: iwCreateAuthorization},
		{Name: "GetDestination", Kind: Read, Resource: "destination", Lookup: "Name", By: "name"},
		{Name: "ListDestinations", Kind: List, Resource: "destination", ListRequiresWildcard: true},
		{Name: "UpdateDestination", Kind: Update, Resource: "destination", Lookup: "Name", By: "name", Handle: iwDestinationRole,
			Fields: []string{"ExpressionType", "Expression", "Description", "RoleArn"}},
		{Name: "DeleteDestination", Kind: Delete, Resource: "destination", Lookup: "Name", By: "name", CheckInUse: iwInUse},
		{Name: "CreateDeviceProfile", Kind: Create, Resource: "deviceProfile", Check: iwProfileInput, AuthorizeResource: iwCreateAuthorization},
		{Name: "GetDeviceProfile", Kind: Read, Resource: "deviceProfile", Lookup: "Id", By: "id"},
		{Name: "ListDeviceProfiles", Kind: List, Resource: "deviceProfile", ListRequiresWildcard: true},
		{Name: "DeleteDeviceProfile", Kind: Delete, Resource: "deviceProfile", Lookup: "Id", By: "id", CheckInUse: iwInUse},
		{Name: "CreateServiceProfile", Kind: Create, Resource: "serviceProfile", Check: iwTags, AuthorizeResource: iwCreateAuthorization},
		{Name: "GetServiceProfile", Kind: Read, Resource: "serviceProfile", Lookup: "Id", By: "id"},
		{Name: "ListServiceProfiles", Kind: List, Resource: "serviceProfile", ListRequiresWildcard: true},
		{Name: "DeleteServiceProfile", Kind: Delete, Resource: "serviceProfile", Lookup: "Id", By: "id", CheckInUse: iwInUse},
		{Name: "CreateWirelessGateway", Kind: Create, Resource: "wirelessGateway", Check: iwGatewayInput, AuthorizeResource: iwCreateAuthorization},
		{Name: "GetWirelessGateway", Kind: Native, Handle: iwGet},
		{Name: "ListWirelessGateways", Kind: List, Resource: "wirelessGateway", ListRequiresWildcard: true},
		{Name: "UpdateWirelessGateway", Kind: Native, Handle: iwUpdateGateway},
		{Name: "DeleteWirelessGateway", Kind: Delete, Resource: "wirelessGateway", Lookup: "Id", By: "id"},
		{Name: "GetWirelessGatewayStatistics", Kind: Native, Handle: iwStatistics},
		{Name: "CreateWirelessDevice", Kind: Create, Resource: "wirelessDevice", Handle: iwCreateDevice, Check: iwDeviceInput, AuthorizeResource: iwCreateAuthorization},
		{Name: "GetWirelessDevice", Kind: Native, Handle: iwGet},
		{Name: "ListWirelessDevices", Kind: Native, Handle: iwListDevices, Described: true},
		{Name: "UpdateWirelessDevice", Kind: Native, Handle: iwUpdateDevice},
		{Name: "DeleteWirelessDevice", Kind: Delete, Resource: "wirelessDevice", Lookup: "Id", By: "id"},
		{Name: "GetWirelessDeviceStatistics", Kind: Native, Handle: iwStatistics},
		{Name: "TestWirelessDevice", Kind: Native, Handle: iwTestDevice},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn", Check: iwTags},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Destinations, LoRaWAN device and service profiles, LoRaWAN wireless gateways and LoRaWAN wireless devices are stored per Region. TestWirelessDevice routes the documented uplink payload Hello from a device to the destination it names and records it as the device's last uplink (one per device, replaced by the next test and removed with the device); GetWirelessDeviceStatistics and ListWirelessDevices report its time as LastUplinkReceivedAt, and GetWirelessDeviceStatistics reports LoRaWAN DevEui and Timestamp only. The test hands the documented uplink JSON (WirelessDeviceId, PayloadData in base64, WirelessMetadata.LoRaWAN with DevEui and Timestamp) to the AWS IoT rule that RuleName names, whose FROM is ignored as documented, or publishes it on the MqttTopic for MQTT clients and matching rules. The role of the destination must trust iotwireless.amazonaws.com without a condition and allow iot:Publish on topic/$aws/rules/<rule> (a simulator choice) or topic/<topic>; when it does not, or the rule does not exist or is disabled, the uplink is recorded, nothing is delivered or tried again and the Result text gives the reason. Every test is a new uplink. The simulator has no radio or LoRaWAN network server: no gateway connects (GetWirelessGatewayStatistics reports ConnectionStatus Disconnected), no real uplink or downlink exists, and the data rate, frequency, frame counter, port, gateways and other radio members are left out of the uplink. SendDataToWirelessDevice, thing and certificate associations, FUOTA tasks, multicast groups, network analyzers, positions, partner accounts, import tasks, gateway tasks and the other operations return UnknownOperationException with HTTP 501.",
		"Amazon Sidewalk devices and device profiles are refused because they carry keys and certificates the simulator does not generate. Positioning Enabled and LoRaWAN FPorts Positioning and Applications (the Device Location feature) are refused; ListWirelessDevices FuotaTaskId and MulticastGroupId filters are refused with ValidationException. Service profiles report only the supplied LoRaWAN members, not the network server's derived values. ListDeviceProfiles DeviceProfileType is refused.",
		"A GatewayEui or DevEui already used by a gateway or device of the Region is refused with ConflictException, compared without separators and ignoring case. CreateWirelessDevice and UpdateWirelessDevice refuse a destination, device profile or service profile that does not exist with ResourceNotFoundException; DeleteDestination, DeleteDeviceProfile and DeleteServiceProfile refuse a resource a wireless device still names with ConflictException. Names containing any of <>^#~$, control characters in names, descriptions and expressions, and tag keys starting with aws: in any case (the model gives TagKey no pattern; AWS's answer for this service is unverified) are refused with ValidationException; such keys stored earlier can still be removed. Activation keys are stored and returned as given; their combination is not checked. GetWirelessGateway and GetWirelessDevice by ThingName or SidewalkManufacturingSn answer ResourceNotFoundException because no thing association or Sidewalk device exists.",
		"Authorization follows the service authorization reference: creates and lists on \"*\" (CreateWirelessDevice on the destination and the named profiles), every create with tags also iotwireless:TagResource on the new ARN, CreateDestination and UpdateDestination also iam:PassRole on RoleArn (the iam:PassedToService condition is not evaluated), UpdateWirelessDevice on the device and every destination or profile it names. A caller denied a specific gateway or device learns from 403 against 404 whether an EUI lookup matched. MaxResults below 1 is refused; a list returns at most 100 items per page (a simulator choice) with a NextToken bound to the operation, Region and filters. The service quotas page lists only request-rate quotas, which are not enforced; the 100 resources per kind and Region are simulator limits. Client request tokens replay for 24 hours.",
	},
}

// wirelessNoSidewalk refuses Sidewalk profiles, whose official description
// holds keys and certificates the simulator does not generate.
func wirelessNoSidewalk(input map[string]any) error {
	if _, ok := input["Sidewalk"]; ok {
		return Failure("ValidationException", "Amazon Sidewalk device profiles are not supported by the simulator.")
	}
	return nil
}
