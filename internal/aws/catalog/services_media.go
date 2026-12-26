package catalog

import (
	"strconv"
	"strings"
)

// Reviewed bounded specifications for AWS Elemental media services. Each binds
// only official operations. MediaConvert converts PCM WAV audio
// (mediaconvert_jobs.go); every other effect is configuration metadata: no
// media is ingested, packaged, stitched or delivered, and no ingest, playback
// or manifest URL, credential or key is generated.

var mediaConvert = &Service{
	Model: "mediaconvert", Title: "AWS Elemental MediaConvert", IAMPrefix: "mediaconvert", Issues: []int{221},
	Resources: []*Resource{
		{Kind: "queue", Shape: "Queue", ID: "name", ARN: "arn:{partition}:mediaconvert:{region}:{account}:queues/{name}",
			ARNMember: "Arn", NameMember: "Name", Unique: true, Limit: 11, BuiltIn: []string{mjDefaultQueue}, At: mediaConvertSystem,
			Generate: map[string]any{"CreatedAt": "$now", "LastUpdated": "$now", "PricingPlan": "ON_DEMAND", "Status": "ACTIVE",
				"Type": "CUSTOM", "ProgressingJobsCount": 0, "SubmittedJobsCount": 0}},
		{Kind: "jobTemplate", Shape: "JobTemplate", ID: "name", ARN: "arn:{partition}:mediaconvert:{region}:{account}:jobTemplates/{name}",
			ARNMember: "Arn", NameMember: "Name", Unique: true, Limit: 100, Refs: map[string]string{"Queue": "queue"},
			Generate: map[string]any{"CreatedAt": "$now", "LastUpdated": "$now", "Type": "CUSTOM"}},
		{Kind: "preset", Shape: "Preset", ID: "name", ARN: "arn:{partition}:mediaconvert:{region}:{account}:presets/{name}",
			ARNMember: "Arn", NameMember: "Name", Unique: true, Limit: 100,
			Generate: map[string]any{"CreatedAt": "$now", "LastUpdated": "$now", "Type": "CUSTOM"}},
		{Kind: "policy", Shape: "Policy", Singleton: true, ID: "name",
			ARN: "arn:{partition}:mediaconvert:{region}:{account}:policy", NameMember: "HttpInputs"},
		{Kind: "job", Shape: "Job", ID: "uuid", ARN: "arn:{partition}:mediaconvert:{region}:{account}:jobs/{id}",
			ARNMember: "Arn", IDMember: "Id", Limit: mjMaxKept + mjMaxWaiting,
			Generate: map[string]any{"CreatedAt": "$now", "Status": "SUBMITTED", "Priority": 0, "AccelerationStatus": "NOT_APPLICABLE",
				"Timing": map[string]any{"SubmitTime": "$now"}}},
	},
	Preflight: mediaConvertPrepare,
	Ops: []Op{
		{Name: "CreateQueue", Kind: Create, Resource: "queue", Check: mediaConvertQueue},
		{Name: "GetQueue", Kind: Read, Resource: "queue", Lookup: "Name"},
		{Name: "ListQueues", Kind: List, Resource: "queue"},
		{Name: "UpdateQueue", Kind: Update, Resource: "queue", Lookup: "Name", Touch: []string{"LastUpdated"}, Check: mediaConvertQueue, Merged: mediaConvertQueueChange,
			Fields: []string{"ConcurrentJobs", "Description", "ReservationPlanSettings", "Status"}},
		{Name: "DeleteQueue", Kind: Delete, Resource: "queue", Lookup: "Name", CheckInUse: mediaConvertQueueInUse},
		{Name: "CreateJobTemplate", Kind: Create, Resource: "jobTemplate", Check: mediaConvertUntagged},
		{Name: "GetJobTemplate", Kind: Read, Resource: "jobTemplate", Lookup: "Name"},
		{Name: "ListJobTemplates", Kind: List, Resource: "jobTemplate", Filters: map[string]string{"Category": "Category"}},
		{Name: "UpdateJobTemplate", Kind: Update, Resource: "jobTemplate", Lookup: "Name", Touch: []string{"LastUpdated"},
			Fields: []string{"AccelerationSettings", "Category", "Description", "HopDestinations", "Priority", "Queue", "Settings", "StatusUpdateInterval"}},
		{Name: "DeleteJobTemplate", Kind: Delete, Resource: "jobTemplate", Lookup: "Name"},
		{Name: "CreatePreset", Kind: Create, Resource: "preset", Check: mediaConvertUntagged},
		{Name: "GetPreset", Kind: Read, Resource: "preset", Lookup: "Name"},
		{Name: "ListPresets", Kind: List, Resource: "preset", Filters: map[string]string{"Category": "Category"}},
		{Name: "UpdatePreset", Kind: Update, Resource: "preset", Lookup: "Name", Touch: []string{"LastUpdated"}, Fields: []string{"Category", "Description", "Settings"}},
		{Name: "DeletePreset", Kind: Delete, Resource: "preset", Lookup: "Name"},
		{Name: "GetPolicy", Kind: Read, Resource: "policy"},
		{Name: "PutPolicy", Kind: Put, Resource: "policy", From: "Policy"},
		{Name: "DeletePolicy", Kind: Delete, Resource: "policy"},
		{Name: "CreateJob", Kind: Create, Resource: "job", PassRoles: []string{"Role"}, Check: mediaConvertUntagged,
			AuthorizeEach: mediaConvertUses, Record: mediaConvertSubmit},
		{Name: "GetJob", Kind: Read, Resource: "job", Lookup: "Id"},
		{Name: "ListJobs", Kind: List, Resource: "job", Order: "Descending", Filters: map[string]string{"Status": "Status"},
			Accept: []string{"Queue"}, Keep: mediaConvertListed, AuthorizeResource: mediaConvertQueueScope},
		{Name: "SearchJobs", Kind: List, Resource: "job", Order: "Descending", Filters: map[string]string{"Status": "Status"},
			Accept: []string{"Queue", "InputFile"}, Keep: mediaConvertListed, AuthorizeResource: mediaConvertQueueScope},
		{Name: "CancelJob", Kind: Update, Resource: "job", Lookup: "Id", Set: map[string]any{"Status": "CANCELED"}, Record: mediaConvertCancel},
	},
	Bounds: []string{
		"A job converts one PCM WAV object of the local Amazon S3 into up to 4 WAV objects as its Role: 16 or 24 bits, 1 or 2 channels, the sample rate of the input, at most 8 MiB per file. Reduced bit depths and the mono downmix (left+right)/2 are rounded once to the nearest value, ties to even, without dither. CreateJob refuses every other codec, container, output group and setting by name; an input that cannot be converted ends the job in ERROR with an official ErrorCode. The simulator does not resample or clip. One job runs at a time, by priority and then submission; a Region holds 100 jobs that have not ended and the newest 100 that have, each with at most 16 KiB of settings and metadata. No EventBridge event is sent. StartJobsQuery, GetJobsQueryResults, DescribeEndpoints, Probe, AssociateCertificate, DisassociateCertificate, CreateResourceShare and ListVersions return UnknownOperationException with HTTP 501.",
		"Queues are ON_DEMAND and ACTIVE or PAUSED; a PAUSED queue holds its jobs back, ConcurrentJobs is stored and has no effect, and a queue with unprocessed jobs cannot be deleted. PricingPlan RESERVED and ReservationPlanSettings are refused because a reservation is a purchase. Every Region has the SYSTEM queue Default, which cannot be changed or deleted; the system presets and job templates that AWS owns are not served, and the queues named in the HopDestinations of a job template are stored without being resolved. Custom queues are limited to 10 per Region and every job template or preset to 100 by the simulator, which are not AWS quotas.",
		"The tag operations are not implemented because MediaConvert reads tags only through ListTagsForResource, whose nested ResourceTags output the catalog cannot render: TagResource, UntagResource and ListTagsForResource return HTTP 501, and Tags at creation are refused instead of being stored unreadable. Except in ListJobs and SearchJobs, the list members ListBy and Order are refused and listing returns creation order; Category filters job templates and presets.",
		"A job template stores and returns its settings as given, including a static encryption key value in hlsGroupSettings or another group, in plaintext and unmasked: use only throwaway values, never a real key.",
		"GetPolicy before PutPolicy returns an empty policy instead of the account default, and of the stored policy only S3Inputs DISALLOWED has an effect: jobs end in ERROR 3457. PutPolicy replaces only the members it supplies, and DeletePolicy fails with NotFoundException (HTTP 404) when no policy was stored.",
	},
}

// mediaConvertUntagged refuses tags that no implemented operation could return.
func mediaConvertUntagged(input map[string]any) error {
	if tags, _ := input["Tags"].(map[string]any); len(tags) > 0 {
		return Failure("BadRequestException", "The simulator does not implement the MediaConvert tag APIs, so tags cannot be stored.")
	}
	delete(input, "Tags")
	return nil
}

// mediaConvertQueue refuses reserved queues, which are bought with a
// twelve-month commitment, and queue tags.
func mediaConvertQueue(input map[string]any) error {
	if input["PricingPlan"] == "RESERVED" || input["ReservationPlanSettings"] != nil {
		return Failure("BadRequestException", "Reserved queues are a purchase and are not available in the simulator.")
	}
	return mediaConvertUntagged(input)
}

var mediaPackage = &Service{
	Model: "mediapackage", Title: "AWS Elemental MediaPackage", IAMPrefix: "mediapackage", Issues: []int{223},
	Resources: []*Resource{
		{Kind: "channel", Shape: "Channel", ID: "name", ARN: "arn:{partition}:mediapackage:{region}:{account}:channels/{id}",
			ARNMember: "Arn", NameMember: "Id", Unique: true, Limit: mpChannelLimit, TagOnCreate: "TagResource",
			Generate: map[string]any{"CreatedAt": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateChannel", Kind: Create, Resource: "channel", Check: mpTagCheck},
		{Name: "DescribeChannel", Kind: Read, Resource: "channel", Lookup: "Id"},
		{Name: "ListChannels", Kind: List, Resource: "channel"},
		{Name: "UpdateChannel", Kind: Update, Resource: "channel", Lookup: "Id", Fields: []string{"Description"}},
		{Name: "DeleteChannel", Kind: Delete, Resource: "channel", Lookup: "Id", CheckInUse: mpChannelInUse},
		{Name: "CreateOriginEndpoint", Kind: Native, Handle: mediaPackageCreateOriginEndpoint},
		{Name: "DescribeOriginEndpoint", Kind: Native, Handle: mediaPackageDescribeOriginEndpoint},
		{Name: "ListOriginEndpoints", Kind: Native, Handle: mediaPackageListOriginEndpoints},
		{Name: "UpdateOriginEndpoint", Kind: Native, Handle: mediaPackageUpdateOriginEndpoint},
		{Name: "DeleteOriginEndpoint", Kind: Native, Handle: mediaPackageDeleteOriginEndpoint},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn", Check: mpTagCheck},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"HLS is ingested and delivered. DescribeChannel, CreateChannel, UpdateChannel and ListChannels return one HLS ingest endpoint with its Id and Url (AWS returns two for redundancy; the simulator has no input failover), never with Username and Password: an encoder sends the simulator's own access token (X-Simulator-Token; a SigV4 signature alone is not accepted) and needs mediapackage:RotateIngestEndpointCredentials on the channel. An endpoint with HlsPackage returns Url; a player needs mediapackage:DescribeOriginEndpoint on the endpoint. The service authorization reference has no action for either, so both choices are the simulator's. The URLs are on the listener that answered the request and are absent when that is not a loopback address. ConfigureLogs, RotateChannelCredentials, RotateIngestEndpointCredentials and the harvest job operations return UnknownOperationException with HTTP 501, and no access log is written.",
		"Ingest: PUT of a multivariant playlist named channel.m3u8, media playlists (.m3u8) and MPEG-TS segments (.ts) with H.264 or H.265 video and AAC, AC-3 or E-AC-3 audio, all in one directory. A segment must arrive before the playlist that lists it, or within 5 seconds after. A lost segment is refused with the playlist that ends with it (HTTP 409), and the stream goes on after a discontinuity when a later one arrived. An encoder that starts again with the same names and content continues the stream after a discontinuity. Refused with a reason: other methods, encrypted segments, fragmented MP4 (CMAF), packed audio, WebVTT, DVB subtitles, EXT-X-KEY, EXT-X-MAP, EXT-X-BYTERANGE, EXT-X-DATERANGE and SUBTITLES, VIDEO or I-frame renditions. Unknown tags are ignored, as RFC 8216 requires.",
		"Delivery: {ManifestName}.m3u8 and the playlists and segments it leads to. Segments are delivered as they arrived; nothing is repackaged. PlaylistWindowSeconds (1 to 300; 60 when absent, a simulator choice; at least three target durations), ProgramDateTimeIntervalSeconds, PlaylistType, AdMarkers NONE and PASSTHROUGH, StreamSelection (by the BANDWIDTH the encoder declared), TimeDelaySeconds, StartoverWindowSeconds with the start and end query parameters, Origination and Whitelist take effect. An endpoint is not delivered, and says why, when it packages DASH, CMAF or Microsoft Smooth Streaming, has Authorization (CDN authorization), IncludeIframeOnlyStream, IncludeDvbSubtitles, AdMarkers SCTE35_ENHANCED or DATERANGE, a SegmentDurationSeconds that would join ingested segments, or a UseAudioRenditionGroup that differs from how the encoder sent audio. Manifest filtering (aws.manifestfilter) is refused.",
		"Media limits: 20 ingest streams per channel (documented); 16 MiB per segment, 256 KiB, 200 variants and renditions and 2,000 segments per playlist, 60 seconds of target duration, 5,000 segments and 256 MiB per channel and 512 MiB in all; at one time 128 MiB of ingest requests in memory and 128 playlists in progress, of which a channel gets half of what the others leave, otherwise HTTP 503 (simulator choices). Segments that no playback URL of the channel can reach are removed as the stream goes on; in a full channel the oldest part of the startover window goes first, and a segment that would push out live content or finds the 512 MiB taken by other channels is refused with HTTP 507. Deleting the channel deletes its media.",
		"Origin endpoints: CreateOriginEndpoint, DescribeOriginEndpoint, ListOriginEndpoints (ChannelId filter, MaxResults, NextToken; 100 per page when MaxResults is omitted, a simulator choice), UpdateOriginEndpoint and DeleteOriginEndpoint (HTTP 202). The channel must exist in the Region and IDs are unique per Region (UnprocessableEntityException, HTTP 422). Every Encryption member (SPEKE DRM for HLS, DASH, MSS and CMAF) is refused with UnprocessableEntityException because no key server is contacted and nothing is encrypted. The packaging members are stored as given; the API reference states no rule that exactly one is present and no ranges for their durations, so none is enforced. ManifestName defaults to index, Origination to ALLOW, StartoverWindowSeconds and TimeDelaySeconds to 0 and Whitelist to empty; as the API reference says, an update resets every modifiable member it leaves out to its default. Authorization stores a Secrets Manager secret ARN and an IAM role ARN without reading the secret or assuming the role, so such an endpoint is not delivered. ARNs end in the endpoint ID (AWS uses a generated identifier) and CreatedAt is an RFC 3339 time with second precision.",
		"IAM: CreateOriginEndpoint is authorized on *, and the service authorization reference's dependent actions are checked: mediapackage:TagResource on the new endpoint ARN when Tags are given and iam:PassRole on Authorization.SecretsRoleArn when it is given; UpdateOriginEndpoint checks iam:PassRole the same way. CreateChannel checks mediapackage:TagResource on the new channel when Tags are given. Denials answer ForbiddenException (HTTP 403), which every channel and endpoint operation models. Tag keys starting with aws: in any letter case are refused. TagResource, UntagResource and ListTagsForResource model no errors, so they answer the catalog defaults (ValidationException 400, ResourceNotFoundException 404, AccessDeniedException 403).",
		"Quotas from the AWS General Reference: 30 channels per Region and 10 origin endpoints per channel, answered with TooManyRequestsException (HTTP 429), the status the API reference gives for an exceeded resource quota. A channel with origin endpoints cannot be deleted (UnprocessableEntityException), as the user guide requires. Channel IDs are unique per Region and cannot change; Description is the only editable member. The official model gives no ID pattern; an ID must not be empty or contain a slash, because it is used in request paths. Invalid generic channel input answers ValidationException (HTTP 400), which the channel operations do not model; AWS answers UnprocessableEntityException (HTTP 422). Channel CreatedAt is an RFC 3339 time.",
	},
}

var mediaPackageV2 = &Service{
	Model: "mediapackagev2", Title: "AWS Elemental MediaPackage v2", IAMPrefix: "mediapackagev2", Issues: []int{223},
	Resources: []*Resource{
		{Kind: "channelGroup", Shape: "GetChannelGroupResponse", Summary: "ChannelGroupListConfiguration", ID: "name",
			ARN:       "arn:{partition}:mediapackagev2:{region}:{account}:channelGroup/{name}",
			ARNMember: "Arn", NameMember: "ChannelGroupName", Unique: true, Limit: 100,
			Generate: map[string]any{"CreatedAt": "$now", "ModifiedAt": "$now"}},
		{Kind: "channel", Shape: "GetChannelResponse", Summary: "ChannelListConfiguration", ID: "name", Parent: "channelGroup",
			ARN:       "arn:{partition}:mediapackagev2:{region}:{account}:channelGroup/{parentName}/channel/{name}",
			ARNMember: "Arn", NameMember: "ChannelName", Unique: true, Limit: 100,
			Generate: map[string]any{"ChannelGroupName": "$parentName", "CreatedAt": "$now", "ModifiedAt": "$now", "InputType": "HLS"}},
	},
	Ops: []Op{
		{Name: "CreateChannelGroup", Kind: Create, Resource: "channelGroup"},
		{Name: "GetChannelGroup", Kind: Read, Resource: "channelGroup", Lookup: "ChannelGroupName"},
		{Name: "ListChannelGroups", Kind: List, Resource: "channelGroup"},
		{Name: "UpdateChannelGroup", Kind: Update, Resource: "channelGroup", Lookup: "ChannelGroupName", Touch: []string{"ModifiedAt"}, Fields: []string{"Description"}},
		{Name: "DeleteChannelGroup", Kind: Delete, Resource: "channelGroup", Lookup: "ChannelGroupName"},
		{Name: "CreateChannel", Kind: Create, Resource: "channel", Parent: "ChannelGroupName", Check: mediaPackageV2Channel},
		{Name: "GetChannel", Kind: Read, Resource: "channel", Parent: "ChannelGroupName", Lookup: "ChannelName"},
		{Name: "ListChannels", Kind: List, Resource: "channel", Parent: "ChannelGroupName"},
		{Name: "UpdateChannel", Kind: Update, Resource: "channel", Parent: "ChannelGroupName", Lookup: "ChannelName", Touch: []string{"ModifiedAt"},
			Fields: []string{"Description", "InputSwitchConfiguration", "OutputHeaderConfiguration"},
			Merged: func(document, _ map[string]any) error { return mediaPackageV2Channel(document) }},
		{Name: "DeleteChannel", Kind: Delete, Resource: "channel", Parent: "ChannelGroupName", Lookup: "ChannelName"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Channel groups and channels are stored records: nothing is ingested, packaged or delivered, and no egress domain, ingest endpoint or URL is issued, so EgressDomain and IngestEndpoints are never returned. Origin endpoints are not served because they sit a third level below the channel group, which the catalog cannot address; CreateOriginEndpoint, GetOriginEndpoint, ListOriginEndpoints, UpdateOriginEndpoint, DeleteOriginEndpoint, ResetOriginEndpointState and the origin endpoint policy operations return UnknownOperationException with HTTP 501. So do the channel policy operations (the policy would be a third-level child of a channel), ResetChannelState and the harvest job operations (which copy content to Amazon S3).",
		"Channel groups and channels are identified by name. A channel group with channels cannot be deleted (ConflictException, HTTP 409). Channels are created and edited within a group; InputType defaults to HLS and cannot change, and MQCSInputSwitching and PublishMQCS require the CMAF input type. No ETag is generated, so ETag on UpdateChannelGroup or UpdateChannel is refused. The simulator allows 100 channel groups per Region and 100 channels per group, which are not AWS quotas.",
	},
}

// mediaPackageV2Channel applies the documented rule that media quality
// confidence score (MQCS) settings are valid only for the CMAF input type.
func mediaPackageV2Channel(input map[string]any) error {
	if input["InputType"] == "CMAF" {
		return nil
	}
	switching, _ := input["InputSwitchConfiguration"].(map[string]any)
	header, _ := input["OutputHeaderConfiguration"].(map[string]any)
	if switching["MQCSInputSwitching"] == true || header["PublishMQCS"] == true {
		return Failure("ValidationException", "MQCSInputSwitching and PublishMQCS are valid only when InputType is CMAF.")
	}
	return nil
}

var mediaPackageVOD = &Service{
	Model: "mediapackage-vod", Title: "AWS Elemental MediaPackage VOD", IAMPrefix: "mediapackage-vod", Issues: []int{223},
	Resources: []*Resource{
		{Kind: "packagingGroup", Shape: "PackagingGroup", ID: "name", ARN: "arn:{partition}:mediapackage-vod:{region}:{account}:packaging-groups/{id}",
			ARNMember: "Arn", NameMember: "Id", Unique: true, Limit: mpGroupLimit, TagOnCreate: "TagResource",
			Generate: map[string]any{"CreatedAt": "$now", "ApproximateAssetCount": 0}},
	},
	Ops: []Op{
		{Name: "CreatePackagingGroup", Kind: Create, Resource: "packagingGroup", Check: func(input map[string]any) error {
			if err := mpTagCheck(input); err != nil {
				return err
			}
			return mediaPackageVODAuthorization(input)
		}},
		{Name: "DescribePackagingGroup", Kind: Read, Resource: "packagingGroup", Lookup: "Id"},
		{Name: "ListPackagingGroups", Kind: List, Resource: "packagingGroup"},
		{Name: "UpdatePackagingGroup", Kind: Update, Resource: "packagingGroup", Lookup: "Id", Fields: []string{"Authorization"}, Check: mediaPackageVODAuthorization},
		{Name: "DeletePackagingGroup", Kind: Delete, Resource: "packagingGroup", Lookup: "Id", CheckInUse: mpGroupInUse},
		{Name: "CreatePackagingConfiguration", Kind: Native, Handle: mediaPackageCreatePackagingConfiguration},
		{Name: "DescribePackagingConfiguration", Kind: Native, Handle: mediaPackageDescribePackagingConfiguration},
		{Name: "ListPackagingConfigurations", Kind: Native, Handle: mediaPackageListPackagingConfigurations},
		{Name: "DeletePackagingConfiguration", Kind: Native, Handle: mediaPackageDeletePackagingConfiguration},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn", Check: mpTagCheck},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Packaging groups and packaging configurations are stored records: no asset is ingested or packaged, no manifest is generated and no domain name or egress URL is issued, so DomainName is never returned and ApproximateAssetCount stays 0. The asset operations (CreateAsset ingests an HLS, DASH or CMAF source from Amazon S3 and returns egress endpoints whose manifests the simulator cannot serve) and ConfigureLogs return UnknownOperationException with HTTP 501.",
		"Packaging configurations: CreatePackagingConfiguration, DescribePackagingConfiguration, ListPackagingConfigurations (PackagingGroupId filter, MaxResults, NextToken; 100 per page by default, a simulator choice) and DeletePackagingConfiguration (HTTP 202). The packaging group must exist in the Region and IDs are unique per Region (UnprocessableEntityException). Every Encryption member (SPEKE DRM) is refused with UnprocessableEntityException, so no SPEKE role is ever passed; the packaging members are stored as given. ARNs end in the configuration ID and CreatedAt is an RFC 3339 time.",
		"IAM: creates are authorized on *; CreatePackagingGroup and CreatePackagingConfiguration check mediapackage-vod:TagResource on the new ARN when Tags are given, and CreatePackagingGroup and UpdatePackagingGroup check iam:PassRole on Authorization.SecretsRoleArn when it is given. Denials answer ForbiddenException (HTTP 403). Tag keys starting with aws: in any letter case are refused; the tag operations model no errors and answer the catalog defaults.",
		"Authorization is stored without reading the secret or assuming the role: CdnIdentifierSecret must be a Secrets Manager secret ARN and SecretsRoleArn an IAM role ARN. Only Authorization can change after creation. Quotas from the AWS General Reference: 10 packaging groups per Region and 10 packaging configurations per group, answered with TooManyRequestsException (HTTP 429). A packaging group with packaging configurations cannot be deleted (UnprocessableEntityException), as the user guide requires. Group IDs are unique per Region; a duplicate group ID answers ConflictException (HTTP 409) and invalid group input ValidationException (HTTP 400), neither of which the official operations model. EgressAccessLogs names a log group that is never written.",
	},
}

// mediaPackageVODAuthorization requires the documented ARN kinds for CDN
// authorization: a Secrets Manager secret and an IAM role.
func mediaPackageVODAuthorization(input map[string]any) error {
	authorization, ok := input["Authorization"].(map[string]any)
	if !ok {
		return nil
	}
	secret, _ := authorization["CdnIdentifierSecret"].(string)
	role, _ := authorization["SecretsRoleArn"].(string)
	if !strings.HasPrefix(secret, "arn:aws:secretsmanager:") || !strings.Contains(secret, ":secret:") {
		return Failure("ValidationException", "CdnIdentifierSecret must be the ARN of a Secrets Manager secret.")
	}
	if !iamRoleARN.MatchString(role) {
		return Failure("ValidationException", "SecretsRoleArn must be an IAM role ARN.")
	}
	return nil
}

var mediaTailor = &Service{
	Model: "mediatailor", Title: "AWS Elemental MediaTailor", IAMPrefix: "mediatailor", Issues: []int{224},
	Resources: []*Resource{
		{Kind: "playbackConfiguration", TagOnCreate: "TagResource", Shape: "PlaybackConfiguration", ID: "name",
			ARN:       "arn:{partition}:mediatailor:{region}:{account}:playbackConfiguration/{name}",
			ARNMember: "PlaybackConfigurationArn", NameMember: "Name", Unique: true, Limit: 100},
		{Kind: "prefetchSchedule", TagOnCreate: "TagResource", Shape: "PrefetchSchedule", ID: "name", Parent: "playbackConfiguration",
			ARN:       "arn:{partition}:mediatailor:{region}:{account}:prefetchSchedule/{parentName}/{name}",
			ARNMember: "Arn", NameMember: "Name", Unique: true, Limit: 100,
			Generate: map[string]any{"PlaybackConfigurationName": "$parentName", "ScheduleType": "SINGLE"}},
		{Kind: "sourceLocation", TagOnCreate: "TagResource", Shape: "SourceLocation", ID: "name", ARN: "arn:{partition}:mediatailor:{region}:{account}:sourceLocation/{name}",
			ARNMember: "Arn", NameMember: "SourceLocationName", Unique: true, Limit: 100,
			Generate: map[string]any{"CreationTime": "$now", "LastModifiedTime": "$now"}},
		{Kind: "vodSource", TagOnCreate: "TagResource", Shape: "VodSource", ID: "name", Parent: "sourceLocation",
			ARN:       "arn:{partition}:mediatailor:{region}:{account}:vodSource/{parentName}/{name}",
			ARNMember: "Arn", NameMember: "VodSourceName", Unique: true, Limit: 100,
			Generate: map[string]any{"SourceLocationName": "$parentName", "CreationTime": "$now", "LastModifiedTime": "$now"}},
		{Kind: "liveSource", TagOnCreate: "TagResource", Shape: "LiveSource", ID: "name", Parent: "sourceLocation",
			ARN:       "arn:{partition}:mediatailor:{region}:{account}:liveSource/{parentName}/{name}",
			ARNMember: "Arn", NameMember: "LiveSourceName", Unique: true, Limit: 100,
			Generate: map[string]any{"SourceLocationName": "$parentName", "CreationTime": "$now", "LastModifiedTime": "$now"}},
		{Kind: "channel", TagOnCreate: "TagResource", Shape: "DescribeChannelResponse", Summary: "Channel", ID: "name", ARN: "arn:{partition}:mediatailor:{region}:{account}:channel/{name}",
			ARNMember: "Arn", NameMember: "ChannelName", Unique: true, Limit: 100,
			Generate: map[string]any{"ChannelState": "STOPPED", "CreationTime": "$now", "LastModifiedTime": "$now",
				"LogConfiguration": map[string]any{"LogTypes": []any{}}}},
	},
	Ops: []Op{
		{Name: "PutPlaybackConfiguration", Kind: Put, Resource: "playbackConfiguration", Lookup: "Name", Check: mtTagged(mtPlaybackInput), Handle: (*request).mtPlayback, Described: true,
			// The service authorization reference lists no resource type for this action.
			AuthorizeResource: func(*request, string) string { return "*" }},
		{Name: "GetPlaybackConfiguration", Kind: Read, Resource: "playbackConfiguration", Lookup: "Name", Handle: (*request).mtPlayback, Described: true},
		{Name: "ListPlaybackConfigurations", Kind: List, Resource: "playbackConfiguration", Handle: (*request).mtPlayback, Described: true, ListRequiresWildcard: true},
		{Name: "DeletePlaybackConfiguration", Kind: Delete, Resource: "playbackConfiguration", Lookup: "Name", Handle: (*request).mtPlayback, Described: true},
		{Name: "CreatePrefetchSchedule", Kind: Create, Resource: "prefetchSchedule", Parent: "PlaybackConfigurationName", Check: mediaTailorPrefetch},
		{Name: "GetPrefetchSchedule", Kind: Read, Resource: "prefetchSchedule", Parent: "PlaybackConfigurationName", Lookup: "Name"},
		{Name: "ListPrefetchSchedules", Kind: List, Resource: "prefetchSchedule", Parent: "PlaybackConfigurationName",
			Check:   mediaTailorPrefetchList,
			Filters: map[string]string{"ScheduleType": "ScheduleType", "StreamId": "StreamId"}},
		{Name: "DeletePrefetchSchedule", Kind: Delete, Resource: "prefetchSchedule", Parent: "PlaybackConfigurationName", Lookup: "Name"},
		{Name: "CreateSourceLocation", Kind: Create, Resource: "sourceLocation", Check: mtTagged(mediaTailorSourceLocation)},
		{Name: "DescribeSourceLocation", Kind: Read, Resource: "sourceLocation", Lookup: "SourceLocationName"},
		{Name: "ListSourceLocations", Kind: List, Resource: "sourceLocation"},
		{Name: "UpdateSourceLocation", Kind: Update, Resource: "sourceLocation", Lookup: "SourceLocationName", Touch: []string{"LastModifiedTime"}, Check: mediaTailorSourceLocation,
			Fields: []string{"AccessConfiguration", "DefaultSegmentDeliveryConfiguration", "HttpConfiguration", "SegmentDeliveryConfigurations"}},
		{Name: "DeleteSourceLocation", Kind: Delete, Resource: "sourceLocation", Lookup: "SourceLocationName"},
		{Name: "CreateVodSource", Kind: Create, Resource: "vodSource", Parent: "SourceLocationName", Check: mtTagged(nil)},
		{Name: "DescribeVodSource", Kind: Read, Resource: "vodSource", Parent: "SourceLocationName", Lookup: "VodSourceName"},
		{Name: "ListVodSources", Kind: List, Resource: "vodSource", Parent: "SourceLocationName"},
		{Name: "UpdateVodSource", Kind: Update, Resource: "vodSource", Parent: "SourceLocationName", Lookup: "VodSourceName", Touch: []string{"LastModifiedTime"},
			Fields: []string{"HttpPackageConfigurations"}},
		{Name: "DeleteVodSource", Kind: Delete, Resource: "vodSource", Parent: "SourceLocationName", Lookup: "VodSourceName"},
		{Name: "CreateLiveSource", Kind: Create, Resource: "liveSource", Parent: "SourceLocationName", Check: mtTagged(nil)},
		{Name: "DescribeLiveSource", Kind: Read, Resource: "liveSource", Parent: "SourceLocationName", Lookup: "LiveSourceName"},
		{Name: "ListLiveSources", Kind: List, Resource: "liveSource", Parent: "SourceLocationName"},
		{Name: "UpdateLiveSource", Kind: Update, Resource: "liveSource", Parent: "SourceLocationName", Lookup: "LiveSourceName", Touch: []string{"LastModifiedTime"},
			Fields: []string{"HttpPackageConfigurations"}},
		{Name: "DeleteLiveSource", Kind: Delete, Resource: "liveSource", Parent: "SourceLocationName", Lookup: "LiveSourceName"},
		{Name: "CreateChannel", Kind: Create, Resource: "channel", Check: mtTagged(mediaTailorChannel)},
		{Name: "DescribeChannel", Kind: Read, Resource: "channel", Lookup: "ChannelName"},
		{Name: "ListChannels", Kind: List, Resource: "channel"},
		{Name: "UpdateChannel", Kind: Update, Resource: "channel", Lookup: "ChannelName", Touch: []string{"LastModifiedTime"}, Check: mediaTailorChannel,
			Fields: []string{"Audiences", "FillerSlate", "Outputs", "TimeShiftConfiguration"},
			Merged: func(document, _ map[string]any) error { return mediaTailorSlate(document) }},
		{Name: "DeleteChannel", Kind: Delete, Resource: "channel", Lookup: "ChannelName"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn", Handle: (*request).mtTagResource},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Playback configurations return HlsConfiguration.ManifestEndpointPrefix, SessionInitializationEndpointPrefix and PlaybackEndpointPrefix as paths on the simulator's own origin (/_simulator/providers/aws/v1/master|session/<hashed account>/<name>/); requests to them need the signing service mediatailor (SigV4 or X-Simulator-Service). DashConfiguration.ManifestEndpointPrefix is not returned and /v1/dash answers HTTP 501: only HLS is served. A session (server-side GET /v1/master, or client-side POST /v1/session with reportingMode) reads the origin manifest at VideoContentSourceUrl plus the asset path only from a same-Region object of the simulator's S3 store, after s3:GetObject is authorized for the caller; other origin hosts are never contacted and answer HTTP 502. Variants point at per-session /v1/manifest playlists, content, key and map URIs become absolute (or use CdnConfiguration.ContentSegmentUrlPrefix) and ad markers are removed unless ManifestProcessingRules.AdMarkerPassthrough keeps EXT-X-CUE-OUT, EXT-X-CUE-IN and EXT-X-SPLICEPOINT-SCTE35. The ad decision server is never contacted and no ad, slate or bumper is inserted, because the simulator transcodes nothing: every avail keeps the underlying content and /v1/tracking lists no avails. adsParams and ads.* parameters are refused. Sessions are stored per Region (at most 1,000, a simulator limit), belong to the configuration as created (deleting it ends them) and expire at ten times the last media playlist's duration (ten minutes before the first one), evaluated on read and answered with HTTP 400.",
		"Prefetch schedules, source locations, VOD and live sources and channels are stored records: no ad is prefetched, no source or Secrets Manager secret is contacted and output PlaybackUrl is omitted. Channels stay STOPPED and StartChannel and StopChannel return UnknownOperationException with HTTP 501, as do programs (which refer to source locations and sources by name, which the catalog cannot check), the channel policy operations, ConfigureLogsForChannel, ConfigureLogsForPlaybackConfiguration, GetChannelSchedule and ListAlerts.",
		"PutPlaybackConfiguration replaces only the members it supplies instead of the whole configuration. A playback configuration with prefetch schedules, and a source location with VOD or live sources, cannot be deleted. Slate and FillerSlate references, TranscodeProfileName, secret ARNs and the VOD source group names are stored without being resolved. LINEAR channels require FillerSlate and LOOP channels refuse it; Tier is returned only when supplied; PlaybackMode and Tier cannot change; Outputs are stored without a PlaybackUrl, and LogConfiguration reports no log types.",
		"The official operations model no exceptions, so failures answer with the generic names ValidationException (HTTP 400), ResourceNotFoundException (HTTP 404) and ConflictException (HTTP 409), where AWS answers BadRequestException. The simulator allows 100 of each resource kind per scope, which is not an AWS quota. Tag keys starting with aws: in any letter case are refused on creates and TagResource, and a tagged create or a tagged PutPlaybackConfiguration of an existing configuration also needs mediatailor:TagResource on the resource, as the service authorization reference lists.",
	},
}

// mediaTailorURLLimit is the documented maximum length of ad decision server
// URLs.
const mediaTailorURLLimit = 25000

// mediaTailorPlayback applies the documented URL length limits.
func mediaTailorPlayback(input map[string]any) error {
	if url, _ := input["AdDecisionServerUrl"].(string); len(url) > mediaTailorURLLimit {
		return Failure("ValidationException", "AdDecisionServerUrl is at most 25,000 characters.")
	}
	if pre, _ := input["LivePreRollConfiguration"].(map[string]any); pre != nil {
		if url, _ := pre["AdDecisionServerUrl"].(string); len(url) > mediaTailorURLLimit {
			return Failure("ValidationException", "The pre-roll AdDecisionServerUrl is at most 25,000 characters.")
		}
	}
	if url, _ := input["VideoContentSourceUrl"].(string); len(url) > 512 {
		return Failure("ValidationException", "VideoContentSourceUrl is at most 512 characters.")
	}
	return nil
}

// mediaTailorPrefetch requires the recurring settings of recurring schedules.
// mediaTailorPrefetchList reads ScheduleType ALL as no schedule type filter,
// as the official enum documents; SINGLE and RECURRING filter the stored type,
// which defaults to SINGLE.
func mediaTailorPrefetchList(input map[string]any) error {
	if input["ScheduleType"] == "ALL" {
		delete(input, "ScheduleType")
	}
	return nil
}

func mediaTailorPrefetch(input map[string]any) error {
	if input["ScheduleType"] == "RECURRING" && input["RecurringPrefetchConfiguration"] == nil {
		return Failure("ValidationException", "RECURRING prefetch schedules require RecurringPrefetchConfiguration.")
	}
	return nil
}

// mediaTailorSourceLocation requires the protocol in base URLs, as the
// official members document, and unique segment delivery configuration names.
func mediaTailorSourceLocation(input map[string]any) error {
	absolute := func(url string) bool { return strings.HasPrefix(url, "http://") || strings.HasPrefix(url, "https://") }
	if http, _ := input["HttpConfiguration"].(map[string]any); http != nil {
		if url, _ := http["BaseUrl"].(string); !absolute(url) {
			return Failure("ValidationException", "HttpConfiguration BaseUrl must include the protocol, such as https://.")
		}
	}
	if def, _ := input["DefaultSegmentDeliveryConfiguration"].(map[string]any); def != nil {
		if url, _ := def["BaseUrl"].(string); url != "" && !absolute(url) {
			return Failure("ValidationException", "DefaultSegmentDeliveryConfiguration BaseUrl must be an absolute URL.")
		}
	}
	names := map[string]bool{}
	configs, _ := input["SegmentDeliveryConfigurations"].([]any)
	for _, item := range configs {
		config, _ := item.(map[string]any)
		if url, _ := config["BaseUrl"].(string); url != "" && !absolute(url) && !strings.HasPrefix(url, "/") {
			return Failure("ValidationException", "A segment delivery BaseUrl must be an absolute URL or a relative path starting with /.")
		}
		if name, _ := config["Name"].(string); name != "" {
			if names[name] {
				return Failure("ValidationException", "Segment delivery configuration names must be unique within a source location.")
			}
			names[name] = true
		}
	}
	return nil
}

// mediaTailorChannel applies the documented playlist and time shift ranges
// and the filler slate rule of the playback modes.
func mediaTailorChannel(input map[string]any) error {
	ranges := map[string][2]int64{"ManifestWindowSeconds": {30, 3600}, "MinBufferTimeSeconds": {2, 60}, "MinUpdatePeriodSeconds": {2, 60},
		"SuggestedPresentationDelaySeconds": {2, 60}}
	outputs, _ := input["Outputs"].([]any)
	for _, item := range outputs {
		output, _ := item.(map[string]any)
		for _, settings := range []string{"DashPlaylistSettings", "HlsPlaylistSettings"} {
			playlist, _ := output[settings].(map[string]any)
			for member, bounds := range ranges {
				if value, ok := Number(playlist[member]); ok && (value < float64(bounds[0]) || value > float64(bounds[1])) {
					return Failure("ValidationException", member+" must be between "+strconv.FormatInt(bounds[0], 10)+" and "+strconv.FormatInt(bounds[1], 10)+" seconds.")
				}
			}
		}
	}
	if shift, _ := input["TimeShiftConfiguration"].(map[string]any); shift != nil {
		if value, ok := Number(shift["MaxTimeDelaySeconds"]); ok && (value < 0 || value > 21600) {
			return Failure("ValidationException", "MaxTimeDelaySeconds must be between 0 and 21600 seconds.")
		}
	}
	if _, creating := input["PlaybackMode"]; creating {
		return mediaTailorSlate(input)
	}
	return nil
}

// mediaTailorSlate requires a filler slate for LINEAR channels and refuses
// one for LOOP channels.
func mediaTailorSlate(document map[string]any) error {
	slate := document["FillerSlate"] != nil
	switch document["PlaybackMode"] {
	case "LINEAR":
		if !slate {
			return Failure("ValidationException", "A LINEAR channel requires FillerSlate.")
		}
	case "LOOP":
		if slate {
			return Failure("ValidationException", "A LOOP channel does not support FillerSlate.")
		}
	}
	return nil
}
