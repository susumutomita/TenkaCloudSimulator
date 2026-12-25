package catalog

import "net"

// Reviewed bounded specifications for AWS Elemental MediaConnect, AWS Elemental
// MediaLive and Amazon Interactive Video Service. Each binds only official
// operations whose effect is a stored configuration record: no flow, channel,
// input, stage or room carries media, no ingest or playback endpoint is
// created, and no stream key, token or other secret is generated or returned.

var mediaConnect = &Service{
	Model: "mediaconnect", Title: "AWS Elemental MediaConnect", IAMPrefix: "mediaconnect", Issues: []int{220},
	Resources: []*Resource{
		{Kind: "gateway", Shape: "Gateway", Summary: "ListedGateway", ID: "alnum:12",
			ARN:       "arn:{partition}:mediaconnect:{region}:{account}:gateway:{id}:{name}",
			ARNMember: "GatewayArn", NameMember: "Name", Limit: 20,
			Generate: map[string]any{"GatewayState": "ACTIVE", "GatewayMessages": []any{}}},
		{Kind: "routerNetworkInterface", Shape: "RouterNetworkInterface", Summary: "ListedRouterNetworkInterface", ID: "alnum:12",
			ARN:       "arn:{partition}:mediaconnect:{region}:{account}:routerNetworkInterface:{id}",
			ARNMember: "Arn", NameMember: "Name", IDMember: "Id", Limit: 20, TagOnCreate: "TagResource",
			Generate: map[string]any{"State": "ACTIVE", "AssociatedOutputCount": 0, "AssociatedInputCount": 0, "RegionName": "$region",
				"CreatedAt": "$now", "UpdatedAt": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateGateway", Kind: Create, Resource: "gateway", Check: mediaConnectGateway},
		{Name: "DescribeGateway", Kind: Read, Resource: "gateway", Lookup: "GatewayArn"},
		{Name: "ListGateways", Kind: List, Resource: "gateway"},
		{Name: "DeleteGateway", Kind: Delete, Resource: "gateway", Lookup: "GatewayArn"},
		{Name: "CreateRouterNetworkInterface", Kind: Create, Resource: "routerNetworkInterface", Check: mediaConnectTaggedNetworkInterface},
		{Name: "GetRouterNetworkInterface", Kind: Read, Resource: "routerNetworkInterface", Lookup: "Arn"},
		{Name: "ListRouterNetworkInterfaces", Kind: List, Resource: "routerNetworkInterface"},
		{Name: "UpdateRouterNetworkInterface", Kind: Update, Resource: "routerNetworkInterface", Lookup: "Arn", Touch: []string{"UpdatedAt"},
			Fields: []string{"Name", "Configuration"}, Check: mediaConnectNetworkInterface},
		{Name: "DeleteRouterNetworkInterface", Kind: Delete, Resource: "routerNetworkInterface", Lookup: "Arn"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn", Check: mcTagCheck("Tags")},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
		{Name: "TagGlobalResource", Kind: Tag, Lookup: "ResourceArn", Check: mcTagCheck("Tags")},
		{Name: "UntagGlobalResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForGlobalResource", Kind: ListTags, Lookup: "ResourceArn"},
		{Name: "CreateFlow", Kind: Native, Handle: mcCreateFlow},
		{Name: "DescribeFlow", Kind: Native, Handle: mcDescribeFlow},
		{Name: "ListFlows", Kind: Native, Handle: mcListFlows},
		{Name: "UpdateFlow", Kind: Native, Handle: mcUpdateFlow},
		{Name: "StartFlow", Kind: Native, Handle: mcSwitch(mcStandby, "STARTING", mcError)},
		{Name: "StopFlow", Kind: Native, Handle: mcSwitch(mcError, "STOPPING", mcStandby)},
		{Name: "DeleteFlow", Kind: Native, Handle: mcDeleteFlow},
		{Name: "AddFlowSources", Kind: Native, Handle: mcAddFlowSources},
		{Name: "UpdateFlowSource", Kind: Native, Handle: mcUpdateFlowSource},
		{Name: "RemoveFlowSource", Kind: Native, Handle: mcRemoveFlowSource},
		{Name: "AddFlowOutputs", Kind: Native, Handle: mcAddFlowOutputs},
		{Name: "UpdateFlowOutput", Kind: Native, Handle: mcUpdateFlowOutput},
		{Name: "RemoveFlowOutput", Kind: Native, Handle: mcRemoveFlowOutput},
	},
	Bounds: []string{
		"Flows, their sources and their outputs are stored configuration records (CreateFlow, DescribeFlow, ListFlows, UpdateFlow, StartFlow, StopFlow, DeleteFlow, AddFlowSources, UpdateFlowSource, RemoveFlowSource, AddFlowOutputs, UpdateFlowOutput, RemoveFlowOutput): no media is received, carried or delivered. A flow is created in STANDBY. StartFlow answers STARTING, the status when the process begins, and leaves the flow in ERROR, because no media transport exists; it is never ACTIVE. DescribeFlow then states the reason in Messages.Errors and otherwise omits Messages. StopFlow answers STOPPING and returns the flow to STANDBY. StartFlow and DeleteFlow need a flow in STANDBY and StopFlow a flow in ERROR; otherwise they answer BadRequestException. No ingest IP, egress IP, listener address or peer address is assigned, started or not, and no status or health event and no metric is sent. The flow's AvailabilityZone is the simulator's one zone per Region, <region>a, which is also the default.",
		"CreateFlow needs exactly one of Source or Sources (one or two sources); entitlement sources, Entitlements, MediaStreams, VpcInterfaces, SourceMonitoringConfig, NdiConfig and FlowSize LARGE are refused with BadRequestException. Sources and outputs use zixi-push, zixi-pull, rtp, rtp-fec, rist, srt-listener, srt-caller or udp; cdi, st2110-jpegxs, ndi-speed-hq and fujitsu-qos are refused, as are Decryption, Encryption, EntitlementArn, MediaStream configurations, VPC interfaces, gateway bridge sources, NDI settings and RouterIntegrationState ENABLED. A Zixi source's IngestPort must be 2088; ports are 1 to 65535, latencies and bitrates are not negative, addresses are IPv4 and allow lists are IPv4 CIDR ranges. Other protocol-specific combinations are not validated.",
		"Quotas: 20 flows per Region (the AWS default), 2 sources and 50 outputs per flow (documented, not adjustable); a refusal is BadRequestException with HTTP 400 because the 420 exceptions are not documented for quotas. A Zixi pull source cannot share a flow with a second source. Output names, and source names, are unique within a flow; OutputStatus defaults to ENABLED and is stored, but nothing is sent either way. RemoveFlowSource needs more than one source and refuses the source named as PrimarySource. SourceFailoverConfig and Maintenance (MaintenanceDay and a whole MaintenanceStartHour) are stored and nothing fails over or is maintained; MaintenanceScheduledDate is refused, and a first maintenance window needs both members. ListFlows returns 10 flows per page by default and reports Description as an empty string and SourceType OWNED.",
		"Authorization uses the service authorization reference: each flow operation is authorized on the flow ARN, and a source or output operation also on the source or output ARN. CreateFlow also needs AddFlowSources and AddFlowOutputs for its sources and outputs and TagResource for each tagged flow, source or output; AddFlowSources and AddFlowOutputs need TagResource for tagged entries; DeleteFlow needs RemoveFlowSource and RemoveFlowOutput for each source and output it removes. iam:PassRole is never evaluated because every member that carries a role is refused. A denial answers ForbiddenException with HTTP 403, except ListFlows, which models no ForbiddenException and answers AccessDeniedException with HTTP 403.",
		"Gateways and router network interfaces are stored records: no bridge, gateway instance, router input or router output exists, nothing is ingested or delivered, and no endpoint, IP address or thumbnail is generated. Gateways are ACTIVE and router network interfaces ACTIVE at once; nothing registers an on-premises instance with a gateway. Bridges, router inputs and router outputs, entitlements, media streams, VPC interfaces, StartRouterInput, StartRouterOutput, StopRouterInput, StopRouterOutput, Restart*, Take*, source metadata and thumbnail reads, gateway instances, offerings and reservations (purchases) all return UnknownOperationException with HTTP 501.",
		"A bridge list entry needs a BridgeType value the model does not enumerate, and router inputs and outputs are themselves ingest and delivery endpoints, so none of these kinds is bound. Gateway networks and egress CIDR blocks must be IPv4 CIDR ranges and are not contacted; gateways have no update operation and are not checked against bridges because bridges are not stored.",
		"RouterNetworkInterface NetworkInterfaceType is derived from the configuration (public or vpc); VPC subnets and security groups are stored without being resolved, and RegionName must be the request Region. A tagged CreateRouterNetworkInterface also needs mediaconnect:TagResource. TagResource and TagGlobalResource, and their Untag and ListTags counterparts, address the same stored tags of gateways, router network interfaces, flows, sources and outputs; tag keys starting with aws: in any letter case are refused. Limits per Region of gateways and router network interfaces are simulator limits, not AWS quotas.",
	},
}

// mediaConnectGateway requires IPv4 CIDR ranges for the gateway egress and
// its networks.
func mediaConnectGateway(input map[string]any) error {
	blocks, _ := input["EgressCidrBlocks"].([]any)
	for _, item := range blocks {
		if !ipv4CIDR(item) {
			return Failure("BadRequestException", "EgressCidrBlocks must be IPv4 CIDR ranges.")
		}
	}
	networks, _ := input["Networks"].([]any)
	for _, item := range networks {
		network, _ := item.(map[string]any)
		if !ipv4CIDR(network["CidrBlock"]) {
			return Failure("BadRequestException", "Network CidrBlock values must be IPv4 CIDR ranges.")
		}
	}
	return nil
}

// ipv4CIDR reports whether a value is an IPv4 CIDR range.
func ipv4CIDR(value any) bool {
	text, _ := value.(string)
	ip, network, err := net.ParseCIDR(text)
	if err != nil || ip.To4() == nil {
		return false
	}
	// To4 accepts IPv4-mapped IPv6 addresses, but their CIDR mask is 128-bit.
	_, bits := network.Mask.Size()
	return bits == net.IPv4len*8
}

// mediaConnectTaggedNetworkInterface also refuses reserved tag keys.
func mediaConnectTaggedNetworkInterface(input map[string]any) error {
	if err := mcTagCheck("Tags")(input); err != nil {
		return err
	}
	return mediaConnectNetworkInterface(input)
}

// mediaConnectNetworkInterface derives the interface type from its configuration
// and requires the request Region.
func mediaConnectNetworkInterface(input map[string]any) error {
	if name, ok := input["RegionName"].(string); ok {
		if name != "us-east-1" && name != "ap-northeast-1" {
			return Failure("BadRequestException", "RegionName must be a Region the simulator serves.")
		}
		delete(input, "RegionName")
	}
	if configuration, ok := input["Configuration"].(map[string]any); ok {
		_, public := configuration["Public"]
		_, vpc := configuration["Vpc"]
		switch {
		case public == vpc:
			return Failure("BadRequestException", "Configuration must hold exactly one of Public or Vpc.")
		case public:
			input["NetworkInterfaceType"] = "PUBLIC"
		default:
			input["NetworkInterfaceType"] = "VPC"
		}
		if public, _ := configuration["Public"].(map[string]any); public != nil {
			return cidrRules(public["AllowRules"], "Cidr", "Allow rules")
		}
	}
	return nil
}

var mediaLive = &Service{
	Model: "medialive", Title: "AWS Elemental MediaLive", IAMPrefix: "medialive", Issues: []int{222},
	Resources: []*Resource{
		{Kind: "inputSecurityGroup", Shape: "InputSecurityGroup", ID: "alnum:7",
			ARN:       "arn:{partition}:medialive:{region}:{account}:inputSecurityGroup:{id}",
			ARNMember: "Arn", IDMember: "Id", Limit: 5, TagOnCreate: "CreateTags",
			Generate: map[string]any{"State": "IDLE", "Inputs": []any{}}},
		{Kind: "input", Shape: "Input", ID: "alnum:7",
			ARN:       "arn:{partition}:medialive:{region}:{account}:input:{id}",
			ARNMember: "Arn", NameMember: "Name", IDMember: "Id", Limit: mediaLiveInputLimit, TagOnCreate: "CreateTags",
			Generate: map[string]any{"State": "DETACHED", "AttachedChannels": []any{}, "Destinations": []any{}, "SecurityGroups": []any{},
				"InputSourceType": "STATIC", "InputNetworkLocation": "AWS", "MediaConnectFlows": []any{}, "InputDevices": []any{}, "InputPartnerIds": []any{}}},
		{Kind: "network", Shape: "DescribeNetworkResponse", Summary: "DescribeNetworkSummary", ID: "alnum:7",
			ARN:       "arn:{partition}:medialive:{region}:{account}:network:{id}",
			ARNMember: "Arn", NameMember: "Name", IDMember: "Id", Limit: 20,
			Generate: map[string]any{"State": "IDLE", "AssociatedClusterIds": []any{}}},
		{Kind: "sdiSource", Shape: "SdiSource", Summary: "SdiSourceSummary", ID: "alnum:7",
			ARN:       "arn:{partition}:medialive:{region}:{account}:sdiSource:{id}",
			ARNMember: "Arn", NameMember: "Name", IDMember: "Id", Limit: 20,
			Generate: map[string]any{"State": "IDLE", "Inputs": []any{}}},
		{Kind: "channel", Shape: "Channel", Summary: "ChannelSummary", ID: "alnum:7",
			ARN:       "arn:{partition}:medialive:{region}:{account}:channel:{id}",
			ARNMember: "Arn", NameMember: "Name", IDMember: "Id", Limit: 20, TagOnCreate: "CreateTags", CheckCreate: mediaLiveAttachments,
			Generate: map[string]any{"State": "IDLE", "PipelinesRunningCount": 0, "ChannelClass": "STANDARD", "EgressEndpoints": []any{}, "InputAttachments": []any{}}},
	},
	Ops: []Op{
		{Name: "CreateInputSecurityGroup", Kind: Create, Resource: "inputSecurityGroup", Check: mediaLiveWhitelist},
		{Name: "CreateInput", Kind: Create, Resource: "input", Check: mediaLiveInput},
		{Name: "DescribeInput", Kind: Read, Resource: "input", Lookup: "InputId", By: "id"},
		{Name: "ListInputs", Kind: List, Resource: "input"},
		{Name: "UpdateInput", Kind: Update, Resource: "input", Lookup: "InputId", By: "id", Fields: []string{"Name", "Sources", "InputClass"},
			Check: mediaLiveInput, CheckUpdate: mediaLiveInputUpdate},
		{Name: "DeleteInput", Kind: Delete, Resource: "input", Lookup: "InputId", By: "id", CheckInUse: mediaLiveInputDeletable},
		{Name: "DescribeInputSecurityGroup", Kind: Read, Resource: "inputSecurityGroup", Lookup: "InputSecurityGroupId"},
		{Name: "ListInputSecurityGroups", Kind: List, Resource: "inputSecurityGroup"},
		{Name: "UpdateInputSecurityGroup", Kind: Update, Resource: "inputSecurityGroup", Lookup: "InputSecurityGroupId",
			Fields: []string{"WhitelistRules"}, Check: mediaLiveWhitelist},
		{Name: "DeleteInputSecurityGroup", Kind: Delete, Resource: "inputSecurityGroup", Lookup: "InputSecurityGroupId"},
		{Name: "CreateNetwork", Kind: Create, Resource: "network", Check: mediaLiveNetwork},
		{Name: "DescribeNetwork", Kind: Read, Resource: "network", Lookup: "NetworkId"},
		{Name: "ListNetworks", Kind: List, Resource: "network"},
		{Name: "UpdateNetwork", Kind: Update, Resource: "network", Lookup: "NetworkId", Fields: []string{"Name", "IpPools", "Routes"}, Check: mediaLiveNetwork},
		{Name: "DeleteNetwork", Kind: Delete, Resource: "network", Lookup: "NetworkId"},
		{Name: "CreateSdiSource", Kind: Create, Resource: "sdiSource"},
		{Name: "DescribeSdiSource", Kind: Read, Resource: "sdiSource", Lookup: "SdiSourceId"},
		{Name: "ListSdiSources", Kind: List, Resource: "sdiSource"},
		{Name: "UpdateSdiSource", Kind: Update, Resource: "sdiSource", Lookup: "SdiSourceId", Fields: []string{"Name", "Mode", "Type"}},
		{Name: "DeleteSdiSource", Kind: Delete, Resource: "sdiSource", Lookup: "SdiSourceId"},
		{Name: "CreateChannel", Kind: Create, Resource: "channel", Check: mediaLiveChannel},
		{Name: "DescribeChannel", Kind: Read, Resource: "channel", Lookup: "ChannelId"},
		{Name: "ListChannels", Kind: List, Resource: "channel"},
		// The console edits with the last Update of a kind, which must be UpdateChannel.
		{Name: "StartChannel", Kind: Update, Resource: "channel", Lookup: "ChannelId", Set: map[string]any{"State": "STARTING"}, CheckUpdate: mediaLiveStart},
		{Name: "StopChannel", Kind: Update, Resource: "channel", Lookup: "ChannelId", Set: map[string]any{"State": "STOPPING"}, CheckUpdate: mediaLiveStop},
		// "If you do not specify this on an update call but the role was previously
		// set that role will be removed." So nobody runs a channel that they
		// changed with a role that they may not pass.
		{Name: "UpdateChannel", Kind: Update, Resource: "channel", Lookup: "ChannelId", Check: mediaLiveChannel, CheckUpdate: mediaLiveChannelUpdate, Replaces: []string{"RoleArn"},
			Fields: []string{"CdiInputSpecification", "Destinations", "EncoderSettings", "InputAttachments", "InputSpecification", "LogLevel", "Maintenance", "Name", "RoleArn", "ChannelEngineVersion"}},
		{Name: "DeleteChannel", Kind: Delete, Resource: "channel", Lookup: "ChannelId", CheckInUse: mediaLiveChannelDeletable},
		{Name: "ListAlerts", Kind: Native, Handle: mediaLiveListAlerts},
		{Name: "BatchUpdateSchedule", Kind: Native, Handle: mediaLiveBatchUpdateSchedule, Check: mediaLiveScheduleInput},
		{Name: "DescribeSchedule", Kind: Native, Handle: mediaLiveDescribeSchedule},
		{Name: "DeleteSchedule", Kind: Native, Handle: mediaLiveDeleteSchedule},
		{Name: "CreateTags", Kind: Tag, Lookup: "ResourceArn", Check: mediaLiveTags},
		{Name: "DeleteTags", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Running channels: the simulator has no encoder, so video and AAC do not work, and a channel can start only when nothing has to be encoded. That is the documented passthrough of Dolby audio: each AudioDescription has PassThroughSettings, each output is an audio-only output of an HLS output group in the simulator's own Amazon S3 (HlsS3Settings, SegmentType AAC, which is packed audio), and the AC-3 or E-AC-3 frames arrive there unchanged. Video, AAC, resampling, captions, encryption, SCTE-35 and every other output group (MediaPackage among them, which takes no input without video) make StartChannel answer BadRequestException with the path of the setting; CreateChannel stores them as before. InputLossAction must be PAUSE_OUTPUT, because EMIT_OUTPUT makes MediaLive encode content of its own.",
		"Inputs of a running channel: a TS_FILE at s3ssl://bucket/key, or a URL_PULL of an HLS playlist (.m3u8) in the simulator's own Amazon S3 or at an origin endpoint of its own AWS Elemental MediaPackage. No other server is contacted. The first program with a video stream is read (of the first 32 programs); an AudioSelector chooses by PID, language or one track number, and without selectors it is the first audio. HlsInputSettings takes Bandwidth and BufferSegments. Simulator limits: a file or segment has at most 8 MiB, 65,536 audio frames in what the outputs use (counted for each different selection) and 16 bytes for each sample; a playlist has at most 256 KiB, 200 variants and renditions and 2,000 segments. The buckets of the inputs and of the outputs must be in the Region of the channel. An InputAttachmentName and an action name have at most 255 bytes while a channel runs. The role of the channel must trust medialive.amazonaws.com and allow s3:GetObject, s3:PutObject and s3:DeleteObject, and mediapackage:DescribeOriginEndpoint for an origin endpoint (a simulator choice for the last one).",
		"States: StartChannel answers STARTING and the channel is RUNNING when each pipeline has read its input. When a first read fails the channel goes back to IDLE with an alert, as MediaLive documents. StopChannel answers STOPPING, then the channel is IDLE; when its last files cannot be written, that alert stays set. A running channel cannot be updated or deleted, and neither can its inputs be updated (ConflictException). Input switches of the schedule run in real time: fixed, immediate and follow (FollowPoint END); the most recent fixed or immediate switch and its follow chain cannot be deleted while the channel runs, and other actions are refused then. SourceEndBehavior LOOP repeats an input, which must have a quarter of a second of audio for each output of each pipeline, and at least one second as every input. After a restart of the simulator a running channel is RECOVERING and starts again on the input that the schedule names now; what was playing is not kept. When the simulator was not stopped but ended three times within 30 seconds after it began a channel, the channel goes to IDLE with an alert. At most 5 channels run at a time (a simulator limit, TooManyRequestsException). ListAlerts gives the alerts of a channel until 5 minutes after they are cleared; without StateFilter it gives all.",
		"HLS output: files are baseFilename + NameModifier + SegmentModifier + _00001.ac3 (or .eac3), counted from 1 at each start, with one media playlist for each output and one main manifest for each pipeline. Mode LIVE lists IndexNSegments and deletes the segments after KeepSegments; mode VOD lists all, as EVENT until the channel stops. SegmentLength is 1 to 60 seconds (default 10), IndexNSegments 3 to 499 (default 10), KeepSegments at most 500 (default 21) and greater than IndexNSegments; the reference states no defaults, so these are the simulator's. EXT-X-DISCONTINUITY follows each input switch, each recovery of the input, each gap in the source that crosses the end of a segment and each segment that could not be written. A channel has at most 20 audio descriptions and 20 outputs and writes at most 240 segments a minute by its SegmentLength (outputs x pipelines x 60 / SegmentLength). Each round of a looped input, each input switch and a segment of more than 8 MiB end a segment early and so add some: the rounds at most 240 more a minute. Outputs use the Amazon S3 capacity of the team (64 MiB and 10,000 objects, versions and delete markers included): mode VOD deletes nothing, and in a versioned bucket mode LIVE frees nothing. When it is full, every write of the team to Amazon S3 is refused; the channel goes on with the alert Failed to Write to Output, loses the segments and tries again every 10 seconds. Variable data ($dt$ and so on) in names, FRAGMENTED_MP4 segments and subdirectories are refused.",
		"Not provided: RestartChannelPipelines and UpdateChannelClass, inputs of other types and partner inputs, input devices, clusters, nodes, channel placement groups, multiplexes, signal maps, the CloudWatch alarm and EventBridge rule templates and groups, offerings and reservations, thumbnails, alerts of clusters and multiplexes, account configuration and ListVersions return UnknownOperationException with HTTP 501. Channels have no egress endpoint, no channel log (LogLevel must be DISABLED to start), no metric and no EventBridge event.",
		"Inputs: CreateInput accepts only the pull types URL_PULL, MP4_FILE, TS_FILE and RTMP_PULL with one source (InputClass SINGLE_PIPELINE) or two sources (STANDARD), each a Url of the form scheme://location; the AWS pages that were read list no allowed schemes, so none is checked. Every other type, Destinations, InputSecurityGroups, InputDevices, MediaConnectFlows, RoleArn, Vpc, SrtSettings, MulticastSettings, Smpte2110ReceiverGroupSettings, SdiSources, RouterSettings, InputNetworkLocation ON_PREMISES, source Username and PasswordParam, and dynamic sources ($urlPath$) answer BadRequestException. An input is DETACHED when created (AWS reports CREATING first; nothing is created here) and ATTACHED while a channel attaches it, with that channel in AttachedChannels. UpdateInput changes Name and Sources; an input attached to a STANDARD channel cannot become single-pipeline. DeleteInput of an attached input answers ConflictException (the DeleteInput reference lists HTTP 409 without naming a cause; this cause is a simulator choice). RequestId makes CreateInput and CreateChannel idempotent. At most 50 inputs exist per Region (a simulator limit: the quota pages that were read give no number).",
		"Channels attach inputs through InputAttachments, checked in the write transaction: each InputId must be an input of the same Region, an input can be attached to only one channel and only once per channel, attachment names are unique, a channel attaches at most 20 inputs (MediaLive limitations and rules), and a STANDARD channel attaches only STANDARD inputs while a SINGLE_PIPELINE channel attaches either class. A refusal answers UnprocessableEntityException with ValidationErrors (ElementPath and ErrorMessage). UpdateChannel replaces the attachments, detaching dropped inputs, cannot remove an attachment an input switch action of the schedule names, and removes the role of the channel when it has no RoleArn, as its reference says; DeleteChannel detaches its inputs and deletes its schedule in the same transaction. Vpc, AnywhereSettings, Reserved and DryRun true are refused, and so is any stream name, user name or password parameter in Destinations or EncoderSettings; role ARNs and destination URLs are stored without being resolved until the channel starts. The official model requires none of the channel members, so a channel without encoder settings is accepted where AWS demands them. Maintenance is stored and has no effect: the simulator does no maintenance.",
		"Schedules: BatchUpdateSchedule applies Deletes, then Creates, in one transaction, so either every change is made or none. Each created action needs a unique ActionName without control characters, exactly one start setting (fixed with a UTC Time of the form yyyy-mm-ddThh:mm:ss.nnnZ, follow with a ReferenceActionName in the schedule or the same batch, or immediate) and exactly one action setting; an input switch must name an input attachment of the channel, two input switches cannot follow one action (\"Branching is not allowed in the chain\"), and UrlPath (dynamic inputs) is refused. A deleted action must be in the schedule, and an action that a remaining follow action references cannot be deleted without it (\"you must delete the entire follow chain\"). A schedule holds at most 1500 actions (MediaLive limitations and rules). These refusals answer UnprocessableEntityException with ValidationErrors; an empty batch or a name repeated in Deletes answers BadRequestException. Actions may be added to the IDLE channel; the AWS pages that were read do not say whether AWS allows immediate actions or past fixed times on an idle channel, so both are stored, and the most recent switch that is due decides the first input at the start. The action names of a running channel have at most 255 bytes (a simulator limit). Past actions are not cleaned up. DescribeSchedule lists actions in creation order, 100 per page by default and at most (the model gives MaxResults no range), with a NextToken bound to the channel. DeleteSchedule removes every action.",
		"IAM: CreateChannel and UpdateChannel check iam:PassRole on RoleArn before anything else; CreateInput, CreateChannel and CreateInputSecurityGroup check medialive:CreateTags on the new ARN when tags are given, as the service authorization reference lists. UpdateChannel lists CreateTags too but has no Tags member, so nothing is checked for it. The schedule operations check their own action on the channel ARN before the channel is read. A denied request answers ForbiddenException with HTTP 403, the exception every MediaLive operation models. Tag keys starting with aws: (any letter case) are refused on creates and CreateTags.",
		"Input security groups are IDLE with no inputs and accept IPv4 CIDR whitelist rules; UpdateInputSecurityGroup changes the rules and refuses Tags (use CreateTags and DeleteTags). Networks are IDLE with no associated clusters, and their CIDRs must be IPv4 ranges. Update operations replace the supplied members whole. Limits per Region other than the documented ones above are simulator limits, not AWS quotas.",
	},
}

// cidrRules requires an IPv4 CIDR range in the named member of each rule.
func cidrRules(items any, member, label string) error {
	list, _ := items.([]any)
	for _, item := range list {
		rule, _ := item.(map[string]any)
		if !ipv4CIDR(rule[member]) {
			return Failure("BadRequestException", label+" must be IPv4 CIDR ranges.")
		}
	}
	return nil
}

func mediaLiveWhitelist(input map[string]any) error {
	if err := mediaLiveTags(input); err != nil {
		return err
	}
	return cidrRules(input["WhitelistRules"], "Cidr", "Whitelist rules")
}

func mediaLiveNetwork(input map[string]any) error {
	if err := cidrRules(input["IpPools"], "Cidr", "IP pools"); err != nil {
		return err
	}
	return cidrRules(input["Routes"], "Cidr", "Routes")
}

// mediaLiveChannelRefused lists channel input members whose targets (inputs,
// VPC network interfaces, clusters) the catalog does not store.
var mediaLiveChannelRefused = []string{"Vpc", "AnywhereSettings", "Reserved"}

// mediaLiveSecrets are members that name a stream key or a credential.
var mediaLiveSecrets = map[string]bool{"StreamName": true, "PasswordParam": true, "Username": true}

func mediaLiveChannel(input map[string]any) error {
	for _, member := range mediaLiveChannelRefused {
		if _, ok := input[member]; ok {
			return Failure("BadRequestException", member+" is not supported: the simulator stores no input, VPC or cluster for a channel to use.")
		}
	}
	if input["DryRun"] == true {
		return Failure("BadRequestException", "DryRun is not supported.")
	}
	delete(input, "DryRun")
	if hasSecretMember(input) {
		return Failure("BadRequestException", "Stream names, user names and password parameters are not stored by the simulator.")
	}
	return mediaLiveTags(input)
}

// hasSecretMember reports a stream key or credential member at any depth.
func hasSecretMember(value any) bool {
	switch v := value.(type) {
	case map[string]any:
		for key, item := range v {
			if mediaLiveSecrets[key] || hasSecretMember(item) {
				return true
			}
		}
	case []any:
		for _, item := range v {
			if hasSecretMember(item) {
				return true
			}
		}
	}
	return false
}

// Amazon Interactive Video Service is three official models. ivs and
// ivs-realtime share the signing name "ivs"; their routes differ except for the
// tag routes, where the resource type of the ARN decides (ivsForeignTag).

var ivs = &Service{
	Model: "ivs", Title: "Amazon Interactive Video Service", IAMPrefix: "ivs", Issues: []int{225},
	Resources: []*Resource{
		{Kind: "playbackRestrictionPolicy", Shape: "PlaybackRestrictionPolicy", Summary: "PlaybackRestrictionPolicySummary", ID: "alnum:12",
			ARN:       "arn:{partition}:ivs:{region}:{account}:playback-restriction-policy/{id}",
			ARNMember: "arn", NameMember: "name", Limit: 3, TagOnCreate: "TagResource",
			Generate: map[string]any{"enableStrictOriginEnforcement": false}},
		{Kind: "recordingConfiguration", Shape: "RecordingConfiguration", Summary: "RecordingConfigurationSummary", ID: "alnum:12",
			ARN:       "arn:{partition}:ivs:{region}:{account}:recording-configuration/{id}",
			ARNMember: "arn", NameMember: "name", Limit: 20, TagOnCreate: "TagResource",
			Generate: map[string]any{"state": "ACTIVE", "recordingReconnectWindowSeconds": 0}},
		{Kind: "playbackKeyPair", Shape: "PlaybackKeyPair", Summary: "PlaybackKeyPairSummary", ID: "alnum:12",
			ARN:       "arn:{partition}:ivs:{region}:{account}:playback-key/{id}",
			ARNMember: "arn", NameMember: "name", Limit: 3, TagOnCreate: "TagResource",
			Aliases: map[string]string{"publicKeyMaterial": "fingerprint"}, InitDocument: ivsFingerprint},
	},
	Ops: []Op{
		{Name: "CreatePlaybackRestrictionPolicy", Kind: Create, Resource: "playbackRestrictionPolicy", Check: ivsReservedTags},
		{Name: "GetPlaybackRestrictionPolicy", Kind: Read, Resource: "playbackRestrictionPolicy", Lookup: "arn"},
		{Name: "ListPlaybackRestrictionPolicies", Kind: List, Resource: "playbackRestrictionPolicy"},
		{Name: "UpdatePlaybackRestrictionPolicy", Kind: Update, Resource: "playbackRestrictionPolicy", Lookup: "arn",
			Fields: []string{"allowedCountries", "allowedOrigins", "enableStrictOriginEnforcement", "name"}},
		{Name: "DeletePlaybackRestrictionPolicy", Kind: Delete, Resource: "playbackRestrictionPolicy", Lookup: "arn", CheckInUse: ivsReferencedBy("playbackRestrictionPolicyArn")},
		{Name: "CreateRecordingConfiguration", Kind: Create, Resource: "recordingConfiguration", Check: ivsRecording},
		{Name: "GetRecordingConfiguration", Kind: Read, Resource: "recordingConfiguration", Lookup: "arn"},
		{Name: "ListRecordingConfigurations", Kind: List, Resource: "recordingConfiguration"},
		{Name: "DeleteRecordingConfiguration", Kind: Delete, Resource: "recordingConfiguration", Lookup: "arn", CheckInUse: ivsReferencedBy("recordingConfigurationArn")},
		{Name: "ImportPlaybackKeyPair", Kind: Create, Resource: "playbackKeyPair", Check: ivsPlaybackKey},
		{Name: "GetPlaybackKeyPair", Kind: Read, Resource: "playbackKeyPair", Lookup: "arn"},
		{Name: "ListPlaybackKeyPairs", Kind: List, Resource: "playbackKeyPair"},
		{Name: "DeletePlaybackKeyPair", Kind: Delete, Resource: "playbackKeyPair", Lookup: "arn"},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: ivsReservedTags},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
		{Name: "CreateChannel", Kind: Native, Handle: ivsCreateChannel},
		{Name: "GetChannel", Kind: Native, Handle: ivsGetChannel},
		{Name: "BatchGetChannel", Kind: Native, Handle: ivsBatchGetChannel},
		{Name: "ListChannels", Kind: Native, Handle: ivsListChannels},
		{Name: "UpdateChannel", Kind: Native, Handle: ivsUpdateChannel},
		{Name: "DeleteChannel", Kind: Native, Handle: ivsDeleteChannel},
		{Name: "CreateStreamKey", Kind: Native, Handle: ivsCreateStreamKey},
		{Name: "GetStreamKey", Kind: Native, Handle: ivsGetStreamKey},
		{Name: "BatchGetStreamKey", Kind: Native, Handle: ivsBatchGetStreamKey},
		{Name: "ListStreamKeys", Kind: Native, Handle: ivsListStreamKeys},
		{Name: "DeleteStreamKey", Kind: Native, Handle: ivsDeleteStreamKey},
		{Name: "GetStream", Kind: Native, Handle: ivsOffline},
		{Name: "StopStream", Kind: Native, Handle: ivsOffline},
		{Name: "PutMetadata", Kind: Native, Handle: ivsOffline},
		{Name: "GetStreamSession", Kind: Native, Handle: ivsOffline},
		{Name: "ListStreamSessions", Kind: Native, Handle: ivsOffline},
		{Name: "ListStreams", Kind: Native, Handle: ivsListStreams},
	},
	Bounds: []string{
		"Channels and stream keys are native: CreateChannel, GetChannel, BatchGetChannel, ListChannels, UpdateChannel, DeleteChannel, CreateStreamKey, GetStreamKey, BatchGetStreamKey, ListStreamKeys and DeleteStreamKey keep them in SQLite. CreateChannel stores the channel and its one stream key atomically and returns the key with its value, a random secret of the simulator's own form sk_<region>_<36 letters and digits> (AWS documents no format). Defaults follow the CreateChannel reference: type STANDARD, latencyMode LOW, containerFormat TS, authorized and insecureIngest false, preset empty except HIGHER_BANDWIDTH_DELIVERY for ADVANCED_SD and ADVANCED_HD, recording and playback restriction ARNs empty. preset given for BASIC or STANDARD, multitrack input on a non-STANDARD channel, enabled multitrack input without policy and maximumResolution, or with a containerFormat other than FRAGMENTED_MP4 answer ValidationException. A named recording configuration or playback restriction policy must exist in the Region (ResourceNotFoundException); UpdateChannel replaces only the supplied members.",
		"No ingest, transcoding or playback server exists. Channels report no ingestEndpoint, playbackUrl or srt endpoint rather than AWS hostnames, and no stream ever goes live: GetStream, StopStream and PutMetadata on an existing channel answer ChannelNotBroadcasting (HTTP 404), GetStreamSession answers ResourceNotFoundException, and ListStreams and ListStreamSessions return empty lists. PutMetadata refuses metadata over the documented 1 KB first. Channel names, tags and stream-key tags are stored; tag keys starting with aws: in any letter case and control characters are refused with ValidationException, here and on the generic creates.",
		"Documented quotas from the IVS service quotas page: 5,000 channels per Region and 1 stream key per channel (ServiceQuotaExceededException, HTTP 402; delete the key to create another), 3 playback restriction policies and 20 recording configurations per Region. BatchGetChannel and BatchGetStreamKey take 1 to 50 ARNs and report unknown ones as ResourceNotFoundException entries in errors. ListChannels pages 1 to 100 (default 100) and refuses more than one filter with ConflictException, as documented; ListStreamKeys pages 1 to 50 (default 1). Tokens are bound to the operation, Region and filters. API call rate quotas are not enforced.",
		"Authorization follows the service authorization reference and precedes every lookup: CreateChannel checks ivs:CreateChannel on the new channel and stream-key ARNs and ivs:TagResource on the channel with tags; CreateStreamKey checks ivs:CreateStreamKey and, with tags, ivs:TagResource on the new key; the other creates check their action and, with tags, ivs:TagResource on the new resource; DeleteChannel checks ivs:DeleteChannel on the channel and then on each of its stream keys; the reads and stream operations check their action on the channel or key ARN, the batch operations on every ARN, and ListChannels and ListStreams on *. Resources are found only by ARN; an ARN of another Region or account is not found. DeleteRecordingConfiguration (documented) and DeletePlaybackRestrictionPolicy (the simulator's reading of its ConflictException) answer ConflictException while a channel names the resource.",
		"Playback restriction policies and recording configurations are stored records: nothing is written to Amazon S3, a recording configuration is ACTIVE at once, its bucket is stored by name and not looked up, and rendition and thumbnail settings produce nothing. BatchStartViewerSessionRevocation and StartViewerSessionRevocation return UnknownOperationException with HTTP 501. Update operations replace the supplied members whole.",
		"Playback key pairs are stored records that verify nothing, because no playback server exists: ImportPlaybackKeyPair checks that publicKeyMaterial is one PEM PUBLIC KEY block holding an ECDSA key on P-384, the curve of the documented openssl commands and of the ES384 token signature, refuses anything else (a private key included) with ValidationException, keeps the fingerprint and discards the key. AWS documents the form of the fingerprint (16 bytes in hexadecimal) but not its computation; the simulator uses the MD5 digest of the DER public key. The documented quota of 3 playback authorization key pairs per Region answers ServiceQuotaExceededException. The same key may be imported twice.",
		"TagResource, UntagResource and ListTagsForResource act on every stored IVS resource. The official resourceArn pattern admits only a one-character resource type, which no IVS ARN has, although the AWS CLI examples tag a channel; the simulator accepts a whole resource type. The low-latency and real-time APIs share these routes, and the resource type of the ARN decides which of them answers. At most 50 tags, and tag keys starting with aws: and control characters in tags are refused.",
	},
}

// ivsRecording checks the S3 destination and custom rendition selection.
func ivsRecording(input map[string]any) error {
	if err := ivsReservedTags(input); err != nil {
		return err
	}
	destination, _ := input["destinationConfiguration"].(map[string]any)
	if _, ok := destination["s3"]; !ok {
		return Failure("ValidationException", "destinationConfiguration must name an S3 bucket.")
	}
	rendition, _ := input["renditionConfiguration"].(map[string]any)
	if rendition["renditionSelection"] == "CUSTOM" {
		selected, _ := rendition["renditions"].([]any)
		if len(selected) == 0 {
			return Failure("ValidationException", "renditions must not be empty when renditionSelection is CUSTOM.")
		}
	}
	return nil
}

var ivsChat = &Service{
	Model: "ivschat", Title: "Amazon Interactive Video Service Chat", IAMPrefix: "ivschat", Issues: []int{225},
	Resources: []*Resource{
		{Kind: "room", Shape: "GetRoomResponse", Summary: "RoomSummary", ID: "alnum:12",
			ARN:       "arn:{partition}:ivschat:{region}:{account}:room/{id}",
			ARNMember: "arn", NameMember: "name", IDMember: "id", Limit: 100, TagOnCreate: "TagResource",
			Generate: map[string]any{"createTime": "$now", "updateTime": "$now", "maximumMessageRatePerSecond": 10, "maximumMessageLength": 500,
				"loggingConfigurationIdentifiers": []any{}}},
		{Kind: "loggingConfiguration", Shape: "GetLoggingConfigurationResponse", Summary: "LoggingConfigurationSummary", ID: "alnum:12",
			ARN:       "arn:{partition}:ivschat:{region}:{account}:logging-configuration/{id}",
			ARNMember: "arn", NameMember: "name", IDMember: "id", Limit: 10, TagOnCreate: "TagResource",
			Generate: map[string]any{"createTime": "$now", "updateTime": "$now", "state": "ACTIVE"}},
	},
	Ops: []Op{
		{Name: "CreateRoom", Kind: Create, Resource: "room", Check: ivsReservedTags},
		{Name: "GetRoom", Kind: Read, Resource: "room", Lookup: "identifier"},
		{Name: "ListRooms", Kind: List, Resource: "room", Filters: map[string]string{"name": "name"}},
		{Name: "UpdateRoom", Kind: Update, Resource: "room", Lookup: "identifier", Touch: []string{"updateTime"},
			Fields: []string{"name", "maximumMessageRatePerSecond", "maximumMessageLength", "messageReviewHandler", "loggingConfigurationIdentifiers"}},
		{Name: "DeleteRoom", Kind: Delete, Resource: "room", Lookup: "identifier"},
		{Name: "CreateLoggingConfiguration", Kind: Create, Resource: "loggingConfiguration", Check: ivsChatDestination},
		{Name: "GetLoggingConfiguration", Kind: Read, Resource: "loggingConfiguration", Lookup: "identifier"},
		{Name: "ListLoggingConfigurations", Kind: List, Resource: "loggingConfiguration"},
		{Name: "UpdateLoggingConfiguration", Kind: Update, Resource: "loggingConfiguration", Lookup: "identifier", Touch: []string{"updateTime"},
			Fields: []string{"name", "destinationConfiguration"}, Check: ivsChatDestination},
		{Name: "DeleteLoggingConfiguration", Kind: Delete, Resource: "loggingConfiguration", Lookup: "identifier"},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: ivsReservedTags},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Chat rooms and logging configurations are stored records: no chat connection, message or user exists and no message is logged to the destination. CreateChatToken (which mints a credential), SendEvent, DeleteMessage and DisconnectUser return UnknownOperationException with HTTP 501. CreateRoom and CreateLoggingConfiguration with tags also check ivschat:TagResource on the new resource.",
		"A logging configuration is ACTIVE at once and its CloudWatch Logs, Firehose or S3 destination is stored by name without being looked up. loggingConfigurationIdentifiers of a room are stored without checking that the configurations exist, and deleting a logging configuration does not check the rooms that name it. The message review handler Lambda function is stored without being invoked. TagResource, UntagResource and ListTagsForResource accept the ARN of a room or a logging configuration, whose resource type the official resourceArn pattern does not admit; tag keys starting with aws: and control characters in tags are refused. ListRooms filters only by name; messageReviewHandlerUri and loggingConfigurationIdentifier filters are refused. Limits per Region are simulator limits, not AWS quotas.",
	},
}

// ivsChatDestination requires exactly one destination, as the official
// documentation states.
func ivsChatDestination(input map[string]any) error {
	destination, ok := input["destinationConfiguration"].(map[string]any)
	if ok && len(destination) != 1 {
		return Failure("ValidationException", "destinationConfiguration must name exactly one of s3, cloudWatchLogs or firehose.")
	}
	return ivsReservedTags(input)
}

var ivsRealtime = &Service{
	Model: "ivs-realtime", Title: "Amazon Interactive Video Service RealTime", IAMPrefix: "ivs", Issues: []int{225},
	Resources: []*Resource{
		{Kind: "encoderConfiguration", Shape: "EncoderConfiguration", Summary: "EncoderConfigurationSummary", ID: "alnum:12",
			ARN:       "arn:{partition}:ivs:{region}:{account}:encoder-configuration/{id}",
			ARNMember: "arn", NameMember: "name", Limit: 20, TagOnCreate: "TagResource"},
		{Kind: "storageConfiguration", Shape: "StorageConfiguration", Summary: "StorageConfigurationSummary", ID: "alnum:12",
			ARN:       "arn:{partition}:ivs:{region}:{account}:storage-configuration/{id}",
			ARNMember: "arn", NameMember: "name", Limit: 20, TagOnCreate: "TagResource"},
		{Kind: "stage", Shape: "Stage", Summary: "StageSummary", ID: "alnum:12",
			ARN:       "arn:{partition}:ivs:{region}:{account}:stage/{id}",
			ARNMember: "arn", NameMember: "name", Limit: 20, TagOnCreate: "TagResource"},
	},
	Ops: []Op{
		{Name: "CreateEncoderConfiguration", Kind: Create, Resource: "encoderConfiguration", Check: ivsReservedTags},
		{Name: "GetEncoderConfiguration", Kind: Read, Resource: "encoderConfiguration", Lookup: "arn"},
		{Name: "ListEncoderConfigurations", Kind: List, Resource: "encoderConfiguration"},
		{Name: "DeleteEncoderConfiguration", Kind: Delete, Resource: "encoderConfiguration", Lookup: "arn"},
		{Name: "CreateStorageConfiguration", Kind: Create, Resource: "storageConfiguration", Check: ivsReservedTags},
		{Name: "GetStorageConfiguration", Kind: Read, Resource: "storageConfiguration", Lookup: "arn"},
		{Name: "ListStorageConfigurations", Kind: List, Resource: "storageConfiguration"},
		{Name: "DeleteStorageConfiguration", Kind: Delete, Resource: "storageConfiguration", Lookup: "arn"},
		{Name: "CreateStage", Kind: Create, Resource: "stage", Check: ivsRealtimeStage},
		{Name: "GetStage", Kind: Read, Resource: "stage", Lookup: "arn"},
		{Name: "ListStages", Kind: List, Resource: "stage"},
		{Name: "UpdateStage", Kind: Update, Resource: "stage", Lookup: "arn", Fields: []string{"name", "autoParticipantRecordingConfiguration"}},
		{Name: "DeleteStage", Kind: Delete, Resource: "stage", Lookup: "arn"},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: ivsReservedTags},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Encoder configurations, storage configurations and stages are stored records: no participant, session, composition or recording exists, a stage reports no activeSessionId and none of its WHIP, RTMP or events endpoints, and no S3 bucket is looked up or written to. CreateStage refuses participantTokenConfigurations because the catalog mints no participant token, so it never returns participantTokens; CreateParticipantToken and DisconnectParticipant, participants, stage sessions, compositions and participant replication return UnknownOperationException with HTTP 501.",
		"Ingest configurations (their create output carries a stream key) and public keys (they store key material) are not bound. TagResource, UntagResource and ListTagsForResource accept the ARN of a stage, an encoder configuration or a storage configuration, whose resource type the official resourceArn pattern does not admit; tag keys starting with aws: and control characters in tags are refused. The storage configuration named by a stage's autoParticipantRecordingConfiguration is stored without being checked, and a storage configuration in use by a stage can be deleted. Limits per Region are simulator limits, not AWS quotas.",
	},
}

// ivsRealtimeStage refuses participant tokens, which the catalog never mints.
func ivsRealtimeStage(input map[string]any) error {
	if _, ok := input["participantTokenConfigurations"]; ok {
		return Failure("ValidationException", "participantTokenConfigurations is not supported: the simulator mints no participant token.")
	}
	return ivsReservedTags(input)
}
