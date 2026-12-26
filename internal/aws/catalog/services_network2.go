package catalog

import (
	"slices"
	"strings"
)

// Reviewed bounded specifications for AWS Direct Connect, AWS Ground Station
// and Amazon Kinesis Video Streams. Each binds only official operations whose
// effect is configuration metadata: no physical connection, traffic, satellite
// pass, receiver endpoint, media fragment or signaling message exists, and
// nothing outside the simulator is contacted.

var directConnect = &Service{
	Model: "directconnect", Title: "AWS Direct Connect", IAMPrefix: "directconnect", Issues: []int{239},
	Preflight: (*request).directConnectExpire, AccountMembers: []string{"directConnectGatewayOwnerAccount", "associatedGatewayOwnerAccount"},
	Resources: slices.Concat([]*Resource{
		{Kind: "gateway", Shape: "DirectConnectGateway", ID: "uuid", Global: true,
			ARN:        "arn:{partition}:directconnect::{account}:dx-gateway/{id}",
			NameMember: "directConnectGatewayName", IDMember: "directConnectGatewayId", Limit: 50, InUse: directConnectFault,
			Aliases:  map[string]string{"newDirectConnectGatewayName": "directConnectGatewayName"},
			Generate: map[string]any{"amazonSideAsn": 64512, "ownerAccount": "$account", "directConnectGatewayState": "pending"}},
		{Kind: "connection", Shape: "Connection", ID: "alnum:8:dxcon-",
			ARN:        "arn:{partition}:directconnect:{region}:{account}:dxcon/{id}",
			NameMember: "connectionName", IDMember: "connectionId", Limit: 10, InUse: directConnectFault,
			Generate: map[string]any{"ownerAccount": "$account", "region": "$region", "connectionState": "requested"}},
		{Kind: "virtualInterface", Shape: "VirtualInterface", Summary: "DirectConnectGatewayAttachment", ID: "alnum:8:dxvif-",
			ARN:        "arn:{partition}:directconnect:{region}:{account}:dxvif/{id}",
			NameMember: "virtualInterfaceName", IDMember: "virtualInterfaceId", Limit: 100,
			Aliases: map[string]string{"enableSiteLink": "siteLinkEnabled"},
			RefIDs:  map[string]string{"connectionId": "connection", "directConnectGatewayId": "gateway"},
			Generate: map[string]any{"ownerAccount": "$account", "region": "$region", "virtualInterfaceState": "pending",
				"mtu": 1500, "addressFamily": "ipv4", "siteLinkEnabled": false},
			InitDocument: directConnectASNs, CheckRef: directConnectInherit, CheckCreate: directConnectPlace, ProjectResponse: directConnectAttachment},
	}, directConnectAssociationResources),
	Ops: slices.Concat([]Op{
		{Name: "CreateDirectConnectGateway", Kind: Create, Resource: "gateway", Check: directConnectASN},
		{Name: "DescribeDirectConnectGateways", Kind: List, Resource: "gateway", Filters: map[string]string{"directConnectGatewayId": "directConnectGatewayId"}},
		{Name: "UpdateDirectConnectGateway", Kind: Update, Resource: "gateway", Lookup: "directConnectGatewayId", Fields: []string{"newDirectConnectGatewayName"}},
		{Name: "DeleteDirectConnectGateway", Kind: Delete, Resource: "gateway", Lookup: "directConnectGatewayId", Set: map[string]any{"directConnectGatewayState": "deleted"}, Record: directConnectForget},
		// The reference lists only dxlag, which a request without lagId does not name.
		{Name: "CreateConnection", Kind: Create, Resource: "connection", Accept: []string{"requestMACSec"}, Check: directConnectOrder,
			AuthorizeResource: func(*request, string) string { return "*" }},
		{Name: "DescribeConnections", Kind: List, Resource: "connection", Filters: map[string]string{"connectionId": "connectionId"}, AuthorizeEach: directConnectNamed("connection")},
		{Name: "UpdateConnection", Kind: Update, Resource: "connection", Lookup: "connectionId", By: "id", Fields: []string{"connectionName"}, Check: directConnectLabel},
		{Name: "DeleteConnection", Kind: Delete, Resource: "connection", Lookup: "connectionId", By: "id", Set: map[string]any{"connectionState": "deleted"}},
		{Name: "CreateTransitVirtualInterface", Kind: Create, Resource: "virtualInterface", From: "newTransitVirtualInterface", Set: map[string]any{"virtualInterfaceType": "transit"},
			Check: directConnectInterface("newTransitVirtualInterface"), AuthorizeEach: directConnectNamed("connection")},
		{Name: "CreatePrivateVirtualInterface", Kind: Create, Resource: "virtualInterface", From: "newPrivateVirtualInterface", Set: map[string]any{"virtualInterfaceType": "private"},
			Check: directConnectInterface("newPrivateVirtualInterface"), AuthorizeEach: directConnectNamed("connection")},
		{Name: "DescribeVirtualInterfaces", Kind: List, Resource: "virtualInterface", AuthorizeEach: directConnectNamed("virtualInterface", "connection"),
			Filters: map[string]string{"virtualInterfaceId": "virtualInterfaceId", "connectionId": "connectionId"}},
		{Name: "DescribeDirectConnectGatewayAttachments", Kind: List, Resource: "virtualInterface", EveryRegion: true, Check: directConnectAttachmentQuery, AuthorizeEach: directConnectNamed("gateway"),
			Filters: map[string]string{"virtualInterfaceId": "virtualInterfaceId", "directConnectGatewayId": "directConnectGatewayId"}},
		{Name: "AssociateVirtualInterface", Kind: Update, Resource: "virtualInterface", Lookup: "virtualInterfaceId", By: "id", Fields: []string{"connectionId"},
			CheckUpdate: func(tx querier, _, next row) error { return directConnectPlace(tx, next) }, AuthorizeEach: directConnectNamed("virtualInterface", "connection")},
		{Name: "UpdateVirtualInterfaceAttributes", Kind: Update, Resource: "virtualInterface", Edit: true, Lookup: "virtualInterfaceId", By: "id",
			Fields: []string{"virtualInterfaceName", "mtu", "enableSiteLink"}, Check: directConnectAttributes},
		{Name: "DeleteVirtualInterface", Kind: Delete, Resource: "virtualInterface", Lookup: "virtualInterfaceId", By: "id", Set: map[string]any{"virtualInterfaceState": "deleted"}},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: directConnectTaggable},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn", Check: directConnectTaggable},
	}, directConnectAssociationOps),
	Bounds: []string{
		"Connections, virtual interfaces and Direct Connect gateways are stored records only; no port, cross connect, BGP session, route or traffic exists. A connection therefore stays requested, a virtual interface pending, its gateway attachment attaching and a gateway pending; none ever becomes available. Deleting one removes it at once (the response reports deleted).",
		"Connections and virtual interfaces belong to the Region of the request; gateways are visible from every Region, as AWS documents. A virtual interface can be created on a requested connection, because no connection ever leaves that state here. A connection or gateway that a virtual interface still uses, or a gateway with an association, cannot be deleted.",
		"CreateConnection orders a dedicated connection of 1Gbps, 10Gbps, 100Gbps or 400Gbps, at most 10 per Region. The location code and providerName are stored as given, because AWS's list of locations is not available. lagId, requestMACSec true and encryptionMode are refused, and device, MACsec, jumbo frame and redundancy members are left out of responses.",
		"Virtual interfaces are private or transit and need a Direct Connect gateway; virtualGatewayId is refused, because the simulator joins no virtual interface to a virtual private gateway itself. VLAN IDs (1 to 4094) and peer subnets are unique on a connection, the ASN differs from the gateway's, and the documented quotas apply: 50 private, 4 transit and 51 in total per connection, 30 per gateway; the simulator keeps at most 100 per Region. Peer addresses are returned only when the request gave them, and no address is allocated. authKey is refused and never stored or generated, and bgpPeers and customerRouterConfig are not returned. enableSiteLink and mtu are configuration without effect.",
		"A gateway is associated with virtual private gateways or transit gateways of EC2 in any Region of the account. An association stays associating with the reason in stateChangeError, because no prefix is announced and nothing is forwarded; a transit gateway shows it as a pending attachment. The rules of AWS on attached VPCs, overlapping VPCs and prefixes, ASNs, private virtual interfaces and quotas (20 virtual private gateways or 6 transit gateways per gateway, 20 gateways per transit gateway, 200 prefixes of a transit gateway) apply; the simulator applies the 200 prefixes to a virtual private gateway too, and refuses adding a present prefix or removing an absent one. Detaching a virtual private gateway from its VPC ends its association.",
		"Association proposals are between gateways of this account; another account ID is refused. A proposal expires after 7 days, an accepted one is listed for 3 days, and a deleted one is gone at once. Associations and proposals cannot be tagged. Associations with a Cloud WAN core network are not available.",
		"Public and allocated virtual interfaces, BGP peers, LAGs, interconnects, hosted connections, locations, letters of authorization, router configuration, failover tests, DescribeVirtualGateways and DescribeTags return UnknownOperationException with HTTP 501; tags are returned with each resource instead.",
		"amazonSideAsn defaults to 64512 and must be 64512 to 65534 or 4200000000 to 4294967294; it cannot be changed after creation. Names are not required to be unique, as in AWS. The describe operations return an empty list for an identifier that does not exist, and a missing resource in other operations fails with DirectConnectClientException.",
	},
}

// directConnectASN applies the documented private ASN ranges.
func directConnectASN(input map[string]any) error {
	if value, sent := input["amazonSideAsn"]; sent && !privateASN(value) {
		return Failure("DirectConnectClientException", "amazonSideAsn must be 64512 to 65534 or 4200000000 to 4294967294.")
	}
	return nil
}

// privateASN reports a private 16-bit or 32-bit autonomous system number.
func privateASN(value any) bool {
	asn, ok := Number(value)
	return ok && (asn >= 64512 && asn <= 65534 || asn >= 4200000000 && asn <= 4294967294)
}

var groundStation = &Service{
	Model: "groundstation", Title: "AWS Ground Station", IAMPrefix: "groundstation", Issues: []int{251},
	Resources: []*Resource{
		// The configuration type is stored as the row name so that the ARN
		// carries the documented config/{type}/{id} form.
		{Kind: "config", Shape: "GetConfigResponse", Summary: "ConfigListItem", ID: "uuid",
			ARN:       "arn:{partition}:groundstation:{region}:{account}:config/{name}/{id}",
			ARNMember: "configArn", NameMember: "configType", IDMember: "configId", Limit: 100, InUse: "InvalidParameterException",
			Refs: map[string]string{"configData.uplinkEchoConfig.antennaUplinkConfigArn": "config"}},
		{Kind: "missionProfile", Shape: "GetMissionProfileResponse", Summary: "MissionProfileListItem", ID: "uuid",
			ARN:       "arn:{partition}:groundstation:{region}:{account}:mission-profile/{id}",
			ARNMember: "missionProfileArn", IDMember: "missionProfileId", Limit: 50,
			Refs:     map[string]string{"trackingConfigArn": "config", "dataflowEdges[][]": "config"},
			Generate: map[string]any{"region": "$region"}},
		{Kind: "satellite", Shape: "GetSatelliteResponse", Summary: "SatelliteListItem", ID: "name",
			ARN:       "arn:{partition}:groundstation:{region}:{account}:satellite/{id}",
			ARNMember: "satelliteArn", IDMember: "satelliteId", Supplied: groundStationSatellites},
		{Kind: "groundStation", Shape: "GroundStationData", ID: "name",
			ARN:        "arn:{partition}:groundstation:{region}:{account}:groundstation:{id}",
			NameMember: "groundStationName", IDMember: "groundStationId", Supplied: groundStationStations},
		{Kind: "contact", Shape: "DescribeContactResponse", Summary: "ContactData", ID: "uuid",
			ARN:      "arn:{partition}:groundstation:{region}:{account}:contact/{id}",
			IDMember: "contactId", Limit: 1000, At: groundStationContactAt,
			Generate: map[string]any{"contactStatus": "SCHEDULED", "region": "$region"}},
	},
	Ops: []Op{
		{Name: "CreateConfig", Kind: Create, Resource: "config", Check: groundStationConfig},
		{Name: "GetConfig", Kind: Read, Resource: "config", Lookup: "configId", Match: []string{"configType"}},
		{Name: "ListConfigs", Kind: List, Resource: "config"},
		{Name: "UpdateConfig", Kind: Update, Resource: "config", Lookup: "configId", Accept: []string{"configType"}, Fields: []string{"name", "configData"},
			Check: groundStationConfig, Merged: groundStationConfigType},
		{Name: "DeleteConfig", Kind: Delete, Resource: "config", Lookup: "configId", Match: []string{"configType"}},
		{Name: "CreateMissionProfile", Kind: Create, Resource: "missionProfile", Check: groundStationMissionProfile},
		{Name: "GetMissionProfile", Kind: Read, Resource: "missionProfile", Lookup: "missionProfileId"},
		{Name: "ListMissionProfiles", Kind: List, Resource: "missionProfile"},
		{Name: "UpdateMissionProfile", Kind: Update, Resource: "missionProfile", Lookup: "missionProfileId", Check: groundStationMissionProfile,
			Fields: []string{"name", "contactPrePassDurationSeconds", "contactPostPassDurationSeconds", "minimumViableContactDurationSeconds",
				"dataflowEdges", "trackingConfigArn", "streamsKmsKey", "streamsKmsRole"}},
		{Name: "DeleteMissionProfile", Kind: Delete, Resource: "missionProfile", Lookup: "missionProfileId"},
		{Name: "ListSatellites", Kind: List, Resource: "satellite", ListRequiresWildcard: true},
		{Name: "GetSatellite", Kind: Read, Resource: "satellite", Lookup: "satelliteId"},
		{Name: "ListGroundStations", Kind: List, Resource: "groundStation", ListRequiresWildcard: true,
			Accept: []string{"satelliteId"}, Keep: groundStationOnboarded},
		{Name: "ReserveContact", Kind: Create, Resource: "contact", AuthorizeResource: func(*request, string) string { return "*" },
			Check: groundStationReservation, Record: groundStationReserve},
		{Name: "DescribeContact", Kind: Read, Resource: "contact", Lookup: "contactId"},
		// The console lists every contact: the three statuses a contact can have
		// here, over the whole range of the timestamp type.
		{Name: "ListContacts", Kind: List, Resource: "contact", ListRequiresWildcard: true,
			Accept: []string{"statusList", "startTime", "endTime"}, Check: groundStationContactQuery, Keep: groundStationContactListed,
			Filters: map[string]string{"groundStation": "groundStation", "satelliteArn": "satelliteArn", "missionProfileArn": "missionProfileArn"},
			Fixed:   map[string]any{"statusList": []string{"SCHEDULED", "CANCELLED", "AWS_FAILED"}, "startTime": 0, "endTime": 253402300799}},
		{Name: "CancelContact", Kind: Update, Resource: "contact", Lookup: "contactId",
			Set: map[string]any{"contactStatus": "CANCELLED"}, CheckReplacement: groundStationCancelable},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Configs, mission profiles and contacts are stored records: no antenna, satellite pass, data delivery or receiver endpoint exists. Minute usage and the agent APIs return UnknownOperationException with HTTP 501, as do dataflow endpoint groups (their records carry receiver addresses and ports) and ephemerides (their validation and use depend on AWS-owned satellite data).",
		"Satellites and ground stations are synthetic records that the operator supplies at start-up in the file named by --ground-station-data-file. They describe no real satellite or antenna, every Region lists the same ones, and without the file there are none. No satellite reports a currentEphemeris.",
		"ReserveContact needs a satellite that is on-boarded to the ground station and a mission profile of the Region, and stores a SCHEDULED contact. The simulator computes no trajectory: it does not check that the satellite is visible or that the time is free, a contact has no elevation, visibility times or dataflow list, and ListContacts refuses the status AVAILABLE. A contact that reaches its start time becomes AWS_FAILED with an errorMessage, because the simulator has no antenna; it never becomes PREPASS, PASS or COMPLETED. CancelContact changes a SCHEDULED contact to CANCELLED at once and refuses any other status. trackingOverrides and the ephemeris filter are refused.",
		"The default quotas apply: a contact starts at most 7 days ahead and lasts at most 20 minutes, and a Region holds at most 100 scheduled contacts and 1,000 scheduled minutes. A Region keeps at most 1,000 contacts of any status (a local limit). ListContacts returns the contacts that lie within startTime and endTime; the API documents no rule for a contact that overlaps the range.",
		"A config holds exactly one configData member, which sets its type; the config ARN carries that type. A GetConfig or DeleteConfig whose path configType is not the stored type fails with ResourceNotFoundException, and UpdateConfig refuses a type change. The center frequency, bandwidth and EIRP ranges documented by the API are enforced; demodulation and decode settings, S3 bucket and role ARNs, and dataflow endpoint names are stored without being resolved.",
		"A mission profile must name an existing tracking config in trackingConfigArn, and every ARN in dataflowEdges must name an existing config; an uplink echo config must name an existing antenna-uplink config. Deleting a config that a mission profile or an uplink echo config still names fails with InvalidParameterException (the simulator's choice of the modeled exception; DependencyException is a server fault). The streamsKmsKey and streamsKmsRole are stored without resolving keys or roles.",
	},
}

// groundStationConfigTypes maps each configData member to its config type.
var groundStationConfigTypes = map[string]string{
	"antennaDownlinkConfig": "antenna-downlink", "antennaDownlinkDemodDecodeConfig": "antenna-downlink-demod-decode",
	"trackingConfig": "tracking", "dataflowEndpointConfig": "dataflow-endpoint", "antennaUplinkConfig": "antenna-uplink",
	"uplinkEchoConfig": "uplink-echo", "s3RecordingConfig": "s3-recording",
}

// groundStationConfig derives the config type from the single configData
// member and applies the documented frequency, bandwidth and EIRP ranges.
func groundStationConfig(input map[string]any) error {
	data, _ := input["configData"].(map[string]any)
	if len(data) != 1 {
		return Failure("InvalidParameterException", "Exactly one configData member must be set.")
	}
	var member string
	for key := range data {
		member = key
	}
	kind := groundStationConfigTypes[member]
	if given, ok := input["configType"].(string); ok && given != kind {
		return Failure("InvalidParameterException", "configType "+given+" does not match the "+kind+" configData.")
	}
	input["configType"] = kind
	section, _ := data[member].(map[string]any)
	switch member {
	case "antennaDownlinkConfig":
		return groundStationSpectrum(section, 10, 54000, false)
	case "antennaDownlinkDemodDecodeConfig":
		return groundStationSpectrum(section, 125, 650000, false)
	case "antennaUplinkConfig":
		if err := groundStationSpectrum(section, 0, 0, true); err != nil {
			return err
		}
		eirp, _ := section["targetEirp"].(map[string]any)
		if value, ok := Number(eirp["value"]); !ok || value < 20 || value > 50 {
			return Failure("InvalidParameterException", "targetEirp must be from 20.0 to 50.0 dBW.")
		}
	case "uplinkEchoConfig":
		if arn, _ := section["antennaUplinkConfigArn"].(string); groundStationARNType(arn) != "antenna-uplink" {
			return Failure("InvalidParameterException", "antennaUplinkConfigArn must name an antenna-uplink config.")
		}
	}
	return nil
}

// groundStationConfigType refuses an update that would change the config type.
func groundStationConfigType(document, supplied map[string]any) error {
	if supplied["configType"] != document["configType"] {
		return Failure("InvalidParameterException", "The type of a config cannot be changed.")
	}
	return nil
}

// groundStationSpectrum checks the center frequency (MHz) and, for downlink,
// the bandwidth (kHz) against the documented limits.
func groundStationSpectrum(section map[string]any, lowKHz, highKHz float64, uplink bool) error {
	spectrum, _ := section["spectrumConfig"].(map[string]any)
	center, _ := spectrum["centerFrequency"].(map[string]any)
	mhz, ok := groundStationScale(center, map[string]float64{"GHz": 1000, "MHz": 1, "kHz": 0.001})
	switch {
	case uplink && (!ok || mhz < 2025 || mhz > 2120):
		return Failure("InvalidParameterException", "The uplink center frequency must be from 2025 to 2120 MHz.")
	case !uplink && (!ok || mhz < 2200 || mhz > 2300 && mhz < 7750 || mhz > 8400):
		return Failure("InvalidParameterException", "The downlink center frequency must be from 2200 to 2300 MHz or 7750 to 8400 MHz.")
	}
	if uplink {
		return nil
	}
	width, _ := spectrum["bandwidth"].(map[string]any)
	if khz, ok := groundStationScale(width, map[string]float64{"GHz": 1e6, "MHz": 1000, "kHz": 1}); !ok || khz < lowKHz || khz > highKHz {
		return Failure("InvalidParameterException", "The bandwidth is outside the documented limits for this config type.")
	}
	return nil
}

// groundStationScale converts a value and units structure.
func groundStationScale(quantity map[string]any, factors map[string]float64) (float64, bool) {
	value, ok := Number(quantity["value"])
	units, _ := quantity["units"].(string)
	factor, known := factors[units]
	return value * factor, ok && known
}

// groundStationARNType returns the type segment of a config ARN.
func groundStationARNType(arn string) string {
	_, rest, found := strings.Cut(arn, ":config/")
	if !found {
		return ""
	}
	kind, _, _ := strings.Cut(rest, "/")
	return kind
}

// groundStationMissionProfile requires the tracking config ARN to name a
// tracking config and every dataflow edge to join two config ARNs.
func groundStationMissionProfile(input map[string]any) error {
	if arn, ok := input["trackingConfigArn"].(string); ok && groundStationARNType(arn) != "tracking" {
		return Failure("InvalidParameterException", "trackingConfigArn must name a tracking config.")
	}
	edges, _ := input["dataflowEdges"].([]any)
	for _, item := range edges {
		edge, _ := item.([]any)
		for _, end := range edge {
			if arn, _ := end.(string); groundStationARNType(arn) == "" {
				return Failure("InvalidParameterException", "Every dataflow edge must join two config ARNs.")
			}
		}
	}
	return nil
}

var kinesisVideo = &Service{
	Model: "kinesisvideo", Title: "Amazon Kinesis Video Streams", IAMPrefix: "kinesisvideo", Issues: []int{280},
	Resources: []*Resource{
		{Kind: "stream", Shape: "StreamInfo", ID: "name",
			ARN:       "arn:{partition}:kinesisvideo:{region}:{account}:stream/{name}/*",
			ARNMember: "StreamARN", NameMember: "StreamName", Unique: true, Limit: 50, Token: "Version", TokenID: "alnum:20",
			Generate: map[string]any{"Status": "CREATING", "CreationTime": "$now", "DataRetentionInHours": 0, "KmsKeyId": "alias/aws/kinesisvideo"}},
		{Kind: "channel", Shape: "ChannelInfo", ID: "name",
			ARN:       "arn:{partition}:kinesisvideo:{region}:{account}:channel/{name}/1",
			ARNMember: "ChannelARN", NameMember: "ChannelName", Unique: true, Limit: 50, Token: "Version", TokenID: "alnum:20",
			Generate: map[string]any{"ChannelStatus": "CREATING", "ChannelType": "SINGLE_MASTER", "CreationTime": "$now",
				"SingleMasterConfiguration": map[string]any{"MessageTtlSeconds": 60}}},
	},
	Ops: []Op{
		{Name: "CreateStream", Kind: Create, Resource: "stream", Check: kinesisVideoStream},
		{Name: "GetDataEndpoint", Kind: Read, Resource: "stream", Lookup: "StreamName", LookupAlt: []string{"StreamARN"}, Accept: []string{"APIName"}},
		// The generic console opens a stream with DescribeStream. Its read slot
		// is the last registered Read, while discovery has its own media panel.
		{Name: "DescribeStream", Kind: Read, Resource: "stream", Lookup: "StreamName", LookupAlt: []string{"StreamARN"}, Check: kinesisVideoStreamSelector},
		{Name: "ListStreams", Kind: List, Resource: "stream"},
		{Name: "UpdateStream", Kind: Update, Resource: "stream", Lookup: "StreamName", LookupAlt: []string{"StreamARN"}, Check: kinesisVideoStreamSelector, Token: "CurrentVersion",
			Fields: []string{"DeviceName", "MediaType"}},
		{Name: "UpdateDataRetention", Kind: Update, Resource: "stream", Edit: true, Lookup: "StreamName", LookupAlt: []string{"StreamARN"}, Check: kinesisVideoStreamSelector, Token: "CurrentVersion",
			Accept: []string{"Operation", "DataRetentionChangeInHours"}, Merged: kinesisVideoRetention},
		{Name: "DeleteStream", Kind: Delete, Resource: "stream", Lookup: "StreamARN", Token: "CurrentVersion"},
		{Name: "CreateSignalingChannel", Kind: Create, Resource: "channel", Check: kinesisVideoChannel},
		{Name: "DescribeSignalingChannel", Kind: Read, Resource: "channel", Lookup: "ChannelName", LookupAlt: []string{"ChannelARN"}},
		{Name: "ListSignalingChannels", Kind: List, Resource: "channel"},
		{Name: "UpdateSignalingChannel", Kind: Update, Resource: "channel", Lookup: "ChannelARN", Token: "CurrentVersion",
			Fields: []string{"SingleMasterConfiguration"}},
		{Name: "DeleteSignalingChannel", Kind: Delete, Resource: "channel", Lookup: "ChannelARN", Token: "CurrentVersion"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceARN"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceARN"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceARN"},
	},
	Bounds: []string{
		"GetDataEndpoint returns the active numeric loopback origin for PUT_MEDIA and GET_MEDIA. PutMedia accepts one finite Matroska/AVC video track and cluster, at most 4 MiB and 512 unlaced frames spanning at most ten seconds. A retained fragment receives PERSISTED only after SQLite commits. Zero retention returns BUFFERING and RECEIVED. GetMedia returns a finite EARLIEST or CONTINUATION_TOKEN snapshot with five fragment metadata tags and the original encoded AVC bytes.",
		"The local media store serves default-key streams. New stream ARNs include a durable creation timestamp. Existing default-key /1 streams keep their ARN, tags and version across upgrade. Explicit customer-key streams and signaling channels stay in metadata state. The simulator stores media in its local database and does not provision a KMS key. WebRTC, signaling endpoints, archive and image APIs, edge agents and stream storage configuration are outside this media profile.",
		"Updates require CurrentVersion, which must equal the stored Version or the request fails with VersionMismatchException; every successful update gives the resource a new Version. UpdateDataRetention adds or subtracts the change from the retention in hours, which must stay from 0 to 87600. DeleteStream and DeleteSignalingChannel delete the latest version, or refuse with VersionMismatchException a CurrentVersion that is not the stored Version; ListStreams and ListSignalingChannels refuse the name condition. Only SINGLE_MASTER channels can be created.",
		"Tags are read and changed through TagResource, UntagResource and ListTagsForResource by ARN; TagStream, UntagStream and ListTagsForStream are not bound. A tag count above 50 reached through TagResource fails with ClientLimitExceededException and a channel count above the simulator limit fails the same way, because the engine cannot name the more specific modeled exceptions.",
	},
}

// kinesisVideoStreamSelector rejects a request with no stream identifier.
func kinesisVideoStreamSelector(input map[string]any) error {
	name, _ := input["StreamName"].(string)
	arn, _ := input["StreamARN"].(string)
	if name == "" && arn == "" {
		return Failure("InvalidArgumentException", "StreamName or StreamARN is required.")
	}
	return nil
}

// kinesisVideoStream applies the documented retention range.
func kinesisVideoStream(input map[string]any) error {
	if hours, ok := Number(input["DataRetentionInHours"]); ok && hours > 87600 {
		return Failure("InvalidArgumentException", "DataRetentionInHours must be from 0 to 87600.")
	}
	if _, ok := input["StreamStorageConfiguration"]; ok {
		return Failure("InvalidArgumentException", "StreamStorageConfiguration is not supported by the simulator.")
	}
	return nil
}

// kinesisVideoChannel accepts SINGLE_MASTER, the only channel type the API
// documents as supported.
func kinesisVideoChannel(input map[string]any) error {
	if kind, ok := input["ChannelType"].(string); ok && kind != "SINGLE_MASTER" {
		return Failure("InvalidArgumentException", "SINGLE_MASTER is the only supported channel type.")
	}
	return nil
}

// kinesisVideoRetention applies an increase or decrease of the retention
// period; the engine has already compared CurrentVersion.
func kinesisVideoRetention(document, supplied map[string]any) error {
	current, _ := Number(document["DataRetentionInHours"])
	change, _ := Number(supplied["DataRetentionChangeInHours"])
	switch supplied["Operation"] {
	case "INCREASE_DATA_RETENTION":
		current += change
	case "DECREASE_DATA_RETENTION":
		current -= change
	}
	if current < 0 || current > 87600 {
		return Failure("InvalidArgumentException", "The data retention period must stay from 0 to 87600 hours.")
	}
	document["DataRetentionInHours"] = int64(current)
	return nil
}
