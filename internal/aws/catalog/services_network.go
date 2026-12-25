package catalog

import "strings"

// Reviewed bounded specifications for networking and content delivery,
// front-end web and mobile, and location services. Each binds only official
// operations whose effect is configuration metadata: no traffic is routed, no
// DNS name is published or resolved, no connection, link or tunnel is
// established, no GraphQL or event request is served, no route or map tile is
// computed and no device runs a test.

// appMeshGenerated returns the official resource metadata of an App Mesh
// resource, repeated at the top level for its list reference shape.
func appMeshGenerated(extra map[string]any) map[string]any {
	generated := map[string]any{
		"metadata": map[string]any{"arn": "$arn", "createdAt": "$now", "lastUpdatedAt": "$now", "meshOwner": "$account",
			"resourceOwner": "$account", "uid": "$uuid", "version": 1},
		"status": map[string]any{"status": "ACTIVE"},
		"arn":    "$arn", "createdAt": "$now", "lastUpdatedAt": "$now", "meshOwner": "$account", "resourceOwner": "$account", "version": 1,
	}
	for key, value := range extra {
		generated[key] = value
	}
	return generated
}

// appMeshChild describes a mesh-scoped App Mesh resource kind.
func appMeshChild(kind, shape, summary, nameMember, arnKind string) *Resource {
	return &Resource{Kind: kind, Shape: shape, Summary: summary, Parent: "mesh", ParentMember: "meshName", ID: "name",
		ARN:        "arn:{partition}:appmesh:{region}:{account}:mesh/{parent}/" + arnKind + "/{name}",
		NameMember: nameMember, Unique: true, Limit: 50, Generate: appMeshGenerated(map[string]any{"meshName": "$parentName"})}
}

// appMeshChildOps binds the five lifecycle operations of one mesh child.
func appMeshChildOps(noun, plural, kind, nameMember string, check func(map[string]any) error) []Op {
	deleted := map[string]any{"status": map[string]any{"status": "DELETED"}}
	return []Op{
		{Name: "Create" + noun, Kind: Create, Resource: kind, Parent: "meshName", Check: check},
		{Name: "Describe" + noun, Kind: Read, Resource: kind, Parent: "meshName", Lookup: nameMember},
		{Name: "List" + plural, Kind: List, Resource: kind, Parent: "meshName"},
		{Name: "Update" + noun, Kind: Update, Resource: kind, Parent: "meshName", Lookup: nameMember, Fields: []string{"spec"}, Accept: []string{"clientToken"}, Check: check},
		{Name: "Delete" + noun, Kind: Delete, Resource: kind, Parent: "meshName", Lookup: nameMember, Set: deleted},
	}
}

var appMesh = &Service{
	Model: "appmesh", Title: "AWS App Mesh", IAMPrefix: "appmesh", Issues: []int{236},
	Resources: []*Resource{
		{Kind: "mesh", Shape: "MeshData", Summary: "MeshRef", ID: "name", ARN: "arn:{partition}:appmesh:{region}:{account}:mesh/{name}",
			NameMember: "meshName", Unique: true, Limit: 15, Generate: appMeshGenerated(map[string]any{"spec": map[string]any{"egressFilter": map[string]any{"type": "DROP_ALL"}}})},
		appMeshChild("virtualNode", "VirtualNodeData", "VirtualNodeRef", "virtualNodeName", "virtualNode"),
		appMeshChild("virtualRouter", "VirtualRouterData", "VirtualRouterRef", "virtualRouterName", "virtualRouter"),
		appMeshChild("virtualService", "VirtualServiceData", "VirtualServiceRef", "virtualServiceName", "virtualService"),
		appMeshChild("virtualGateway", "VirtualGatewayData", "VirtualGatewayRef", "virtualGatewayName", "virtualGateway"),
	},
	Ops: append(append(append(append([]Op{
		{Name: "CreateMesh", Kind: Create, Resource: "mesh"},
		{Name: "DescribeMesh", Kind: Read, Resource: "mesh", Lookup: "meshName"},
		{Name: "ListMeshes", Kind: List, Resource: "mesh"},
		{Name: "UpdateMesh", Kind: Update, Resource: "mesh", Lookup: "meshName", Fields: []string{"spec"}, Accept: []string{"clientToken"}},
		{Name: "DeleteMesh", Kind: Delete, Resource: "mesh", Lookup: "meshName", Set: map[string]any{"status": map[string]any{"status": "DELETED"}}},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	}, appMeshChildOps("VirtualNode", "VirtualNodes", "virtualNode", "virtualNodeName", nil)...),
		appMeshChildOps("VirtualRouter", "VirtualRouters", "virtualRouter", "virtualRouterName", nil)...),
		appMeshChildOps("VirtualService", "VirtualServices", "virtualService", "virtualServiceName", appMeshVirtualService)...),
		appMeshChildOps("VirtualGateway", "VirtualGateways", "virtualGateway", "virtualGatewayName", nil)...),
	AccountMembers: []string{"meshOwner"},
	Bounds: []string{
		"Meshes, virtual nodes, virtual routers, virtual services and virtual gateways are configuration metadata: no Envoy proxy configuration is served, no traffic is routed, and service discovery, backend, listener and TLS settings are stored without resolving DNS names, AWS Cloud Map services, certificates or files.",
		"Routes and gateway routes are not implemented because they are nested two levels below a mesh; CreateRoute, CreateGatewayRoute and their other operations return UnknownOperationException with HTTP 501. Virtual services therefore refuse a provider, which would name a virtual node or router.",
		"Each resource keeps metadata version 1 and its creation time as lastUpdatedAt after updates. Meshes are owned by the simulator account: meshOwner must be that account, so shared meshes are not available. Deleting a mesh that still has virtual resources is refused.",
		"Update client tokens are accepted but not recorded. ListTagsForResource returns every tag and refuses limit and nextToken.",
	},
}

// appMeshVirtualService refuses providers: virtual nodes and routers are
// stored, but the simulator does not check a provider's reference.
func appMeshVirtualService(input map[string]any) error {
	if spec, _ := input["spec"].(map[string]any); spec["provider"] != nil {
		return Failure("BadRequestException", "The simulator does not support virtual service providers; create the virtual service without spec.provider.")
	}
	return nil
}

var cloudMap = &Service{
	Model: "servicediscovery", Title: "AWS Cloud Map", IAMPrefix: "servicediscovery", Issues: []int{237},
	Resources: []*Resource{
		{Kind: "namespace", Shape: "Namespace", Summary: "NamespaceSummary", ID: "alnum:16:ns-",
			ARN:       "arn:{partition}:servicediscovery:{region}:{account}:namespace/{id}",
			ARNMember: "Arn", NameMember: "Name", IDMember: "Id", Unique: true, Limit: 50,
			Generate: map[string]any{"Type": "HTTP", "ServiceCount": 0, "CreateDate": "$now", "ResourceOwner": "$account",
				"Properties": map[string]any{"HttpProperties": map[string]any{"HttpName": "$name"}}}},
		{Kind: "service", Shape: "Service", Summary: "ServiceSummary", ID: "alnum:16:srv-", ARN: "arn:{partition}:servicediscovery:{region}:{account}:service/{id}", ARNMember: "Arn", IDMember: "Id", NameMember: "Name", Limit: 100},
	},
	Ops: []Op{
		{Name: "CreateHttpNamespace", Kind: Create, Resource: "namespace", Set: map[string]any{"OperationId": "$uuid"}},
		{Name: "GetNamespace", Kind: Read, Resource: "namespace", Lookup: "Id"},
		{Name: "ListNamespaces", Kind: List, Resource: "namespace", ListRequiresWildcard: true},
		{Name: "UpdateHttpNamespace", Kind: Update, Resource: "namespace", Lookup: "Id", From: "Namespace", Fields: []string{"Description"},
			Accept: []string{"UpdaterRequestId"}, Set: map[string]any{"OperationId": "$uuid"}},
		{Name: "DeleteNamespace", Kind: Delete, Resource: "namespace", Lookup: "Id", Set: map[string]any{"OperationId": "$uuid"}},
		{Name: "CreateService", Kind: Create, Resource: "service"},
		{Name: "GetService", Kind: Read, Resource: "service", Lookup: "Id"},
		{Name: "ListServices", Kind: List, Resource: "service"},
		{Name: "DeleteService", Kind: Delete, Resource: "service", Lookup: "Id"},
		{Name: "RegisterInstance", Kind: List, Resource: "service", Handle: (*request).cloudMapWorkflow},
		{Name: "GetInstance", Kind: List, Resource: "service", Handle: (*request).cloudMapWorkflow},
		{Name: "ListInstances", Kind: List, Resource: "service", Handle: (*request).cloudMapWorkflow},
		{Name: "DeregisterInstance", Kind: List, Resource: "service", Handle: (*request).cloudMapWorkflow},
		{Name: "DiscoverInstances", Kind: List, Resource: "service", Handle: (*request).cloudMapWorkflow},
		{Name: "DiscoverInstancesRevision", Kind: List, Resource: "service", Handle: (*request).cloudMapWorkflow},
		{Name: "GetOperation", Kind: List, Resource: "service", Handle: (*request).cloudMapWorkflow},
		{Name: "GetInstancesHealthStatus", Kind: List, Resource: "service", Handle: (*request).cloudMapWorkflow},
		{Name: "UpdateInstanceCustomHealthStatus", Kind: List, Resource: "service", Handle: (*request).cloudMapWorkflow},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceARN"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceARN"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceARN"},
	},
	Bounds: []string{
		"HTTP namespaces own API-discoverable services and instance attributes in this team's regional SQLite store. DNS namespaces, DNS records and TTL, AWS Route 53 probes, auto-discovered EC2 addresses, and shared accounts are unsupported.",
		"Registration and deregistration commit with their operation receipt. GetOperation also reads newly created namespace-operation receipts; earlier releases never stored them. Successful custom health changes take effect after 30 seconds; health alone does not change the instance revision.",
		"At most 50 namespaces, 100 services per namespace, 100 instances per service; across the team, 10,000 instances with 16 MiB of attributes and 10,000 retained operation/request receipts per team. Receipts are retained for 24 hours. Native instance discovery uses randomized order with required and optional attribute filters; it makes no connection to a registered address.",
	},
}

var recoveryControl = &Service{
	Model: "route53-recovery-control-config", Title: "Amazon Application Recovery Controller - Recovery Control Configuration",
	IAMPrefix: "route53-recovery-control-config", Issues: []int{242}, Global: true,
	Resources: []*Resource{
		{Kind: "cluster", Shape: "Cluster", ID: "uuid", ARN: "arn:{partition}:route53-recovery-control::{account}:cluster/{id}",
			ARNMember: "ClusterArn", NameMember: "Name", Limit: arcClustersPerAccount, Aliases: map[string]string{"ClusterName": "Name"},
			Generate: map[string]any{"Status": "DEPLOYED", "Owner": "$account", "NetworkType": "IPV4", "ClusterEndpoints": []any{}}},
	},
	Ops: []Op{
		{Name: "CreateCluster", Kind: Create, Resource: "cluster"},
		{Name: "DescribeCluster", Kind: Read, Resource: "cluster", Lookup: "ClusterArn"},
		{Name: "ListClusters", Kind: List, Resource: "cluster"},
		{Name: "UpdateCluster", Kind: Update, Resource: "cluster", Lookup: "ClusterArn", Fields: []string{"NetworkType"}},
		{Name: "DeleteCluster", Kind: Delete, Resource: "cluster", Lookup: "ClusterArn"},
		{Name: "CreateControlPanel", Kind: Native, Handle: (*request).arcControlPlane},
		{Name: "DescribeControlPanel", Kind: Native, Handle: (*request).arcControlPlane},
		{Name: "ListControlPanels", Kind: Native, Handle: (*request).arcControlPlane},
		{Name: "UpdateControlPanel", Kind: Native, Handle: (*request).arcControlPlane},
		{Name: "DeleteControlPanel", Kind: Native, Handle: (*request).arcControlPlane},
		{Name: "CreateRoutingControl", Kind: Native, Handle: (*request).arcControlPlane},
		{Name: "DescribeRoutingControl", Kind: Native, Handle: (*request).arcControlPlane},
		{Name: "ListRoutingControls", Kind: Native, Handle: (*request).arcControlPlane},
		{Name: "UpdateRoutingControl", Kind: Native, Handle: (*request).arcControlPlane},
		{Name: "DeleteRoutingControl", Kind: Native, Handle: (*request).arcControlPlane},
		{Name: "CreateSafetyRule", Kind: Native, Handle: (*request).arcControlPlane},
		{Name: "DescribeSafetyRule", Kind: Native, Handle: (*request).arcControlPlane},
		{Name: "ListSafetyRules", Kind: Native, Handle: (*request).arcControlPlane},
		{Name: "UpdateSafetyRule", Kind: Native, Handle: (*request).arcControlPlane},
		{Name: "DeleteSafetyRule", Kind: Native, Handle: (*request).arcControlPlane},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn", Handle: (*request).arcControlPlane},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn", Handle: (*request).arcControlPlane},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn", Handle: (*request).arcControlPlane},
	},
	Bounds: []string{
		"Clusters, control panels, routing controls and safety rules are global configuration state in this team's SQLite store, reported DEPLOYED at once. No Regional data-plane cluster is provisioned, so ClusterEndpoints stay empty: point the route53-recovery-cluster client at this simulator's endpoint. A new cluster gets one DefaultControlPanel; a cluster created by an earlier release has none, and CreateRoutingControl then names its ControlPanelArn.",
		"Limits follow the documented quotas: 2 clusters per account, 50 control panels per cluster, 100 routing controls per control panel and 300 per cluster, 20 safety rules per control panel. Only ASCII control panel names are accepted and safety rule names are unique within a control panel. A routing control starts Off (an undocumented simulator choice). The control plane lists return 100 entries by default (undocumented); ListControlPanels, ListRoutingControls and ListSafetyRules return at most 1000 per page, and ListClusters at most 100 per page although it accepts a MaxResults of up to 1000. Updates change only the cluster NetworkType, the control panel or routing control name, and the safety rule name and WaitPeriodMs.",
		"Assertion and gating safety rules are stored with their RuleConfig and enforced by the route53-recovery-cluster API. Deleting a cluster that still hosts other control panels, routing controls or safety rules, the default control panel by itself, a control panel with routing controls or rules, and a routing control that a rule names are refused; the official documentation does not state these refusals. Routing controls cannot be tagged; control panels and safety rules keep tags in this service, and aws:ResourceTag policy conditions are not evaluated for them.",
		"GetResourcePolicy and ListAssociatedRoute53HealthChecks return UnknownOperationException with HTTP 501: there is no cross-account RAM sharing and no Route 53 health check is created or associated with a routing control. Zonal shift is the separate arc-zonal-shift service. Readiness checks and Region switch are other ARC APIs and are not served.",
	},
}

// recoveryCluster is the routing control data plane of ARC.
var recoveryCluster = &Service{
	Model: "route53-recovery-cluster", Title: "Amazon Application Recovery Controller - Recovery Cluster",
	IAMPrefix: "route53-recovery-cluster", Issues: []int{242}, Global: true,
	Ops: []Op{
		{Name: "GetRoutingControlState", Kind: Native, Handle: (*request).arcDataPlane},
		{Name: "ListRoutingControls", Kind: Native, Handle: (*request).arcDataPlane},
		{Name: "UpdateRoutingControlState", Kind: Native, Handle: (*request).arcDataPlane},
		{Name: "UpdateRoutingControlStates", Kind: Native, Handle: (*request).arcDataPlane},
	},
	Bounds: []string{
		"Reads and changes the routing control states created through route53-recovery-control-config in this team's SQLite store. The simulator serves one endpoint for every Region and there are no five Regional cluster endpoints to try in turn; a request in any simulator Region reads and changes the same state, and the rate limit of 3 mutating calls per second is not enforced.",
		"A state change is applied atomically after the safety rules of its control panel are evaluated. An assertion rule governs its AssertedControls and is evaluated over the states after the change; a gating rule governs its TargetControls and is evaluated over the GatingControls as they were before the request. ATLEAST needs Threshold controls On, AND needs all, OR needs one, and Inverted negates the result; Threshold is stored but not used for AND and OR. A blocked request returns ConflictException naming the rule and changes nothing.",
		"A rule's WaitPeriodMs makes a request that touches its governed controls fail with ConflictException until that many milliseconds of the engine clock have passed after the last change of a governed control; it is evaluated on read with no background task. SafetyRulesToOverride skips both checks for the named rules of the request's control panel. The route53-recovery-cluster:AllowSafetyRulesOverrides condition key is not evaluated: the local policy language does not support it.",
		"One request names at most 10 routing controls, all in one control panel. ListRoutingControls lists every routing control of the team, or those of one control panel; it returns 500 entries by default as documented and pages up to 1000. In AWS the data plane is served by five Regional cluster endpoints and the control plane only from us-west-2; the simulator accepts every Region. Authorization, the evaluation order, the wait period semantics and the error codes of blocked updates follow the documentation where it is explicit; the rest are simulator decisions listed in docs/aws-arc.md.",
	},
}

var globalAccelerator = &Service{
	Model: "globalaccelerator", Title: "AWS Global Accelerator", IAMPrefix: "globalaccelerator", Issues: []int{243}, Global: true,
	Resources: []*Resource{
		{Kind: "accelerator", Shape: "Accelerator", ID: "uuid", ARN: "arn:{partition}:globalaccelerator::{account}:accelerator/{id}",
			ARNMember: "AcceleratorArn", NameMember: "Name", Limit: 20,
			Generate: map[string]any{"IpAddressType": "IPV4", "Status": "DEPLOYED", "IpSets": []any{}, "Events": []any{}, "CreatedTime": "$now", "LastModifiedTime": "$now"}},
		{Kind: "customRoutingAccelerator", Shape: "CustomRoutingAccelerator", ID: "uuid", ARN: "arn:{partition}:globalaccelerator::{account}:accelerator/{id}",
			ARNMember: "AcceleratorArn", NameMember: "Name", Limit: 10,
			Generate: map[string]any{"IpAddressType": "IPV4", "Status": "DEPLOYED", "IpSets": []any{}, "CreatedTime": "$now", "LastModifiedTime": "$now"}},
		{Kind: "attachment", Shape: "Attachment", ID: "uuid", ARN: "arn:{partition}:globalaccelerator::{account}:attachment/{id}",
			ARNMember: "AttachmentArn", NameMember: "Name", Limit: 20,
			Generate: map[string]any{"Principals": []any{}, "Resources": []any{}, "CreatedTime": "$now", "LastModifiedTime": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateAccelerator", Kind: Create, Resource: "accelerator", Check: acceleratorCreate},
		{Name: "DescribeAccelerator", Kind: Read, Resource: "accelerator", Lookup: "AcceleratorArn"},
		{Name: "ListAccelerators", Kind: List, Resource: "accelerator"},
		{Name: "UpdateAccelerator", Kind: Update, Resource: "accelerator", Lookup: "AcceleratorArn", Fields: []string{"Name", "IpAddressType", "Enabled"},
			Touch: []string{"LastModifiedTime"}, Check: acceleratorUpdate},
		{Name: "DeleteAccelerator", Kind: Delete, Resource: "accelerator", Lookup: "AcceleratorArn", CheckInUse: gaAcceleratorInUse},
		{Name: "CreateListener", Kind: Native, Handle: (*request).globalAcceleratorOperation},
		{Name: "DescribeListener", Kind: Native, Handle: (*request).globalAcceleratorOperation},
		{Name: "ListListeners", Kind: Native, Handle: (*request).globalAcceleratorOperation},
		{Name: "UpdateListener", Kind: Native, Handle: (*request).globalAcceleratorOperation},
		{Name: "DeleteListener", Kind: Native, Handle: (*request).globalAcceleratorOperation},
		{Name: "CreateEndpointGroup", Kind: Native, Handle: (*request).globalAcceleratorOperation},
		{Name: "DescribeEndpointGroup", Kind: Native, Handle: (*request).globalAcceleratorOperation},
		{Name: "ListEndpointGroups", Kind: Native, Handle: (*request).globalAcceleratorOperation},
		{Name: "UpdateEndpointGroup", Kind: Native, Handle: (*request).globalAcceleratorOperation},
		{Name: "DeleteEndpointGroup", Kind: Native, Handle: (*request).globalAcceleratorOperation},
		{Name: "AddEndpoints", Kind: Native, Handle: (*request).globalAcceleratorOperation},
		{Name: "RemoveEndpoints", Kind: Native, Handle: (*request).globalAcceleratorOperation},
		{Name: "CreateCustomRoutingAccelerator", Kind: Create, Resource: "customRoutingAccelerator", Check: acceleratorCreate},
		{Name: "DescribeCustomRoutingAccelerator", Kind: Read, Resource: "customRoutingAccelerator", Lookup: "AcceleratorArn"},
		{Name: "ListCustomRoutingAccelerators", Kind: List, Resource: "customRoutingAccelerator"},
		{Name: "UpdateCustomRoutingAccelerator", Kind: Update, Resource: "customRoutingAccelerator", Lookup: "AcceleratorArn",
			Fields: []string{"Name", "IpAddressType", "Enabled"}, Touch: []string{"LastModifiedTime"}, Check: acceleratorUpdate},
		{Name: "DeleteCustomRoutingAccelerator", Kind: Delete, Resource: "customRoutingAccelerator", Lookup: "AcceleratorArn"},
		{Name: "CreateCrossAccountAttachment", Kind: Create, Resource: "attachment"},
		{Name: "DescribeCrossAccountAttachment", Kind: Read, Resource: "attachment", Lookup: "AttachmentArn"},
		{Name: "ListCrossAccountAttachments", Kind: List, Resource: "attachment"},
		{Name: "UpdateCrossAccountAttachment", Kind: Update, Resource: "attachment", Lookup: "AttachmentArn", Fields: []string{"Name"}, Touch: []string{"LastModifiedTime"}},
		{Name: "DeleteCrossAccountAttachment", Kind: Delete, Resource: "attachment", Lookup: "AttachmentArn"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Questions: []Question{{Path: gaRoutePath, Op: "DescribeListener", Required: []string{"listener", "client", "port", "nearest"}, Answer: (*request).gaRoute}},
	Bounds: []string{
		"AWS runs every Global Accelerator API operation in us-west-2 only; a request signed for another Region is refused with InvalidArgumentException before it is authorized (a simulator choice of error). Standard and custom routing accelerators are global configuration metadata reported DEPLOYED with no IpSets, DnsName or DualStackDnsName: no anycast address is allocated and no traffic is accepted or routed. Accelerators must stay disabled, so Enabled must be false at creation and cannot become true; IpAddresses (bring your own IP) is refused. At most 20 standard and 10 custom routing accelerators exist, the documented quotas (LimitExceededException). DeleteAccelerator refuses an accelerator that still has listeners with AssociatedListenerFoundException.",
		"Standard accelerators take listeners and endpoint groups stored in this team's SQLite store and looked up only by their ARNs. Listener port ranges need FromPort and ToPort with FromPort at most ToPort and may not share a port with another range or another listener of the accelerator, whatever the protocol (InvalidPortRangeException); ClientAffinity defaults to NONE. At most 10 listeners per accelerator and 10 endpoints per endpoint group (LimitExceededException), one endpoint group per listener and Region (EndpointGroupAlreadyExistsException); EndpointGroupRegion must be a Region this simulator serves, so the quota of 42 endpoint groups per accelerator cannot be reached and is not checked. DeleteListener refuses a listener with endpoint groups (AssociatedEndpointGroupFoundException).",
		"Endpoint groups store the traffic dial (default 100), health check protocol (default TCP), interval (10 or 30, default 30), threshold count (default 3), port (default the listener's first port, evaluated on read) and path (default / for HTTP and HTTPS), and port overrides whose listener port must be a port of the listener and whose endpoint port may not fall in a listener port range of the accelerator nor serve two listener ports; UpdateListener refuses to drop a port an override names. Endpoints are Application or Network Load Balancer ARNs in the endpoint group's Region and the simulator account, Elastic IP allocation IDs or EC2 instance IDs, checked by form only: the named resource is not looked up. Weight defaults to 128 and ClientIPPreservationEnabled to true for Application Load Balancers. Cross-account endpoints (AttachmentArn) are refused; AddEndpoints refuses an endpoint already in the group and RemoveEndpoints one that is not.",
		"Global Accelerator runs no health check of its own. An endpoint that is a local Application Load Balancer reports HEALTHY or UNHEALTHY from the target health checks that load balancer really ran; every other endpoint, and a load balancer without a result, reports HealthState INITIAL. HealthReason is never returned.",
		"GET /_globalaccelerator/route?listener={ListenerArn}&client={IPv4}:{source port}&port={listener port}&nearest={Region},{Region}, sent with X-Simulator-Service: globalaccelerator and X-Simulator-Region: us-west-2, is a simulator control, not an AWS API member: it names the endpoint a new connection would get from the documented traffic dial, weight, client affinity, failover and port override rules, the same for the same connection. It needs DescribeListener and ListEndpointGroups on the listener. The hash is the simulator's own, the caller states which Regions are nearest to the client, and no traffic is moved. Accelerator attributes (flow logs), custom routing listeners, endpoint groups and traffic rules, and BYOIP address ranges are not implemented; CreateCustomRoutingListener, DescribeAcceleratorAttributes, ProvisionByoipCidr and their other operations return UnknownOperationException with HTTP 501.",
		"Cross-account attachments store their principals and resources without sharing anything with another account or checking the named endpoints and CIDR ranges; UpdateCrossAccountAttachment can only rename an attachment and refuses AddPrincipals, RemovePrincipals, AddResources and RemoveResources. AccessDeniedException is returned with HTTP 400, as the API reference documents.",
	},
}

// acceleratorCreate requires a disabled accelerator without bring-your-own
// addresses; Enabled defaults to true in the official API.
func acceleratorCreate(input map[string]any) error {
	if enabled, ok := input["Enabled"].(bool); !ok || enabled {
		return Failure("InvalidArgumentException", "The simulator routes no traffic, so accelerators must be created with Enabled set to false.")
	}
	return acceleratorUpdate(input)
}

// acceleratorUpdate keeps accelerators disabled and refuses IpAddresses,
// which would name addresses from a provisioned BYOIP range.
func acceleratorUpdate(input map[string]any) error {
	if enabled, _ := input["Enabled"].(bool); enabled {
		return Failure("InvalidArgumentException", "The simulator routes no traffic, so accelerators cannot be enabled.")
	}
	if _, ok := input["IpAddresses"]; ok {
		return Failure("InvalidArgumentException", "The simulator has no BYOIP address ranges, so IpAddresses is not supported.")
	}
	return nil
}

var rtbFabric = &Service{
	Model: "rtbfabric", Title: "AWS RTB Fabric", IAMPrefix: "rtbfabric", Issues: []int{246},
	Resources: []*Resource{
		{Kind: rtbRequester, Shape: "GetRequesterGatewayResponse", ID: "alnum:16:rtb-gw-",
			ARN: "arn:{partition}:rtbfabric:{region}:{account}:gateway/{id}", IDMember: "gatewayId", Limit: 20,
			Generate: map[string]any{"status": "ACTIVE", "createdAt": "$now", "updatedAt": "$now"}},
		{Kind: rtbResponder, Shape: "GetResponderGatewayResponse", ID: "alnum:16:rtb-gw-",
			ARN: "arn:{partition}:rtbfabric:{region}:{account}:gateway/{id}", IDMember: "gatewayId", Limit: 20,
			Generate: map[string]any{"status": "ACTIVE", "createdAt": "$now", "updatedAt": "$now", "inboundLinksCount": 0}},
		// Limit is the documented default quota of links created from one gateway.
		{Kind: rtbLink, Shape: "GetLinkResponse", Summary: "ListLinksResponseStructure", Parent: rtbRequester, AlsoParent: rtbResponder, ParentMember: "gatewayId",
			ID: "alnum:16:link-", ARN: "arn:{partition}:rtbfabric:{region}:{account}:gateway/{parent}/link/{id}", IDMember: "linkId", Limit: 2,
			Beside: []string{"httpResponderAllowed"}, At: rtbLinkAt,
			Generate: map[string]any{"gatewayId": "$parentId", "direction": "REQUEST", "status": "REQUESTED", "createdAt": "$now", "updatedAt": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateRequesterGateway", Kind: Create, Resource: "requesterGateway"},
		{Name: "GetRequesterGateway", Kind: Read, Resource: "requesterGateway", Lookup: "gatewayId", Handle: rtbGateway, Described: true},
		{Name: "ListRequesterGateways", Kind: List, Resource: "requesterGateway", ListValue: "gatewayId"},
		{Name: "UpdateRequesterGateway", Kind: Update, Resource: "requesterGateway", Lookup: "gatewayId", Fields: []string{"description"},
			Accept: []string{"clientToken"}, Touch: []string{"updatedAt"}},
		{Name: "DeleteRequesterGateway", Kind: Delete, Resource: "requesterGateway", Lookup: "gatewayId", Set: map[string]any{"status": "DELETED"}},
		{Name: "CreateResponderGateway", Kind: Create, Resource: "responderGateway"},
		{Name: "GetResponderGateway", Kind: Read, Resource: "responderGateway", Lookup: "gatewayId", Handle: rtbGateway, Described: true},
		{Name: "ListResponderGateways", Kind: List, Resource: "responderGateway", ListValue: "gatewayId"},
		{Name: "UpdateResponderGateway", Kind: Update, Resource: "responderGateway", Lookup: "gatewayId",
			Fields: []string{"domainName", "port", "protocol", "trustStoreConfiguration", "managedEndpointConfiguration", "description"},
			Accept: []string{"clientToken"}, Touch: []string{"updatedAt"}},
		{Name: "DeleteResponderGateway", Kind: Delete, Resource: "responderGateway", Lookup: "gatewayId", Set: map[string]any{"status": "DELETED"}},
		{Name: "CreateLink", Kind: Create, Resource: rtbLink, Parent: "gatewayId", AuthorizeResource: rtbAnyResource, Check: rtbNoMasking, Record: rtbRequestLink},
		{Name: "GetLink", Kind: Read, Resource: rtbLink, Parent: "gatewayId", Lookup: "linkId"},
		{Name: "ListLinks", Kind: List, Resource: rtbLink, Parent: "gatewayId", AuthorizeResource: rtbAnyResource},
		{Name: "AcceptLink", Kind: Update, Resource: rtbLink, Parent: "gatewayId", Lookup: "linkId", Fields: []string{"attributes", "logSettings"}, Touch: []string{"updatedAt"},
			Set: map[string]any{"status": "ACTIVE"}, Check: rtbNoMasking, CheckUpdate: rtbAnswerable, Record: rtbAnswerLink},
		{Name: "RejectLink", Kind: Update, Resource: rtbLink, Parent: "gatewayId", Lookup: "linkId", Touch: []string{"updatedAt"},
			Set: map[string]any{"status": "REJECTED"}, CheckUpdate: rtbAnswerable, Record: rtbAnswerLink},
		{Name: "UpdateLink", Kind: Update, Resource: rtbLink, Edit: true, Parent: "gatewayId", Lookup: "linkId", Fields: []string{"logSettings"}, Touch: []string{"updatedAt"}},
		{Name: "DeleteLink", Kind: Delete, Resource: rtbLink, Parent: "gatewayId", Lookup: "linkId", Set: map[string]any{"status": "DELETED"}, Record: rtbUnlink},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Requester and responder gateways are ACTIVE configuration metadata: VPC, subnet, security group, Auto Scaling group, EKS endpoint and trust store settings are stored without checking them, no network interface or endpoint is created and no domain name is assigned to a requester gateway. A gateway that still has links cannot be deleted (ValidationException). Update client tokens are accepted but not recorded.",
		"A requester gateway requests a link to a responder gateway of the same Region and account (REQUESTED); the responder gateway accepts (ACTIVE) or rejects it (REJECTED), once. Both gateways see the link under one link ID with their own ARN, tags, attributes and log settings, and deleting it from either side removes it from both. A request nobody answered in 7 days times out; the simulator reports it FAILED, a status AWS does not document for it. A gateway creates at most 2 links, the documented default quota (ServiceQuotaExceededException, HTTP 402). Log settings are stored and no log is delivered; responderErrorMasking is refused with ValidationException.",
		"POST /_rtbfabric/{Region}/{requester gateway ID}/link/{link ID}/{path}, sent with X-Simulator-Service: rtbfabric, is the simulator's form of the gateway URL inside the VPC. A bid request crosses an ACTIVE link to the one responder endpoint the simulator can call: a responder gateway with protocol HTTP whose domainName is the DNS name of a local Application Load Balancer of the Region and whose port is one of its HTTP listeners, on a link created with httpResponderAllowed true. The load balancer answers with its fixed response or its registered Lambda function. The responder has 1.5 seconds, the documented limit, not counting the start of a function's interpreter; then the answer is HTTP 408, and HTTP 503 when the request cannot be delivered. The request body holds at most 256 KiB.",
		"Not implemented, UnknownOperationException with HTTP 501: UpdateLinkModuleFlow (modules) and the inbound and outbound external link operations. The pinned API version has no link routing rules, link timeout setting or link flows. HTTPS responders, Auto Scaling group and EKS endpoints receive no bid request.",
	},
}

func latticeTimes(extra map[string]any) map[string]any {
	generated := map[string]any{"createdAt": "$now", "lastUpdatedAt": "$now"}
	for key, value := range extra {
		generated[key] = value
	}
	return generated
}

var vpcLattice = &Service{
	Model: "vpc-lattice", Title: "Amazon VPC Lattice", IAMPrefix: "vpc-lattice", Issues: []int{249},
	Resources: []*Resource{
		{Kind: "serviceNetwork", Shape: "GetServiceNetworkResponse", Summary: "ServiceNetworkSummary", ID: "alnum:17:sn-",
			ARN: "arn:{partition}:vpc-lattice:{region}:{account}:servicenetwork/{id}", ARNMember: "arn", NameMember: "name", IDMember: "id", Unique: true, Limit: 50,
			IdentityOnly: true, TagOnCreate: "TagResource", Shareable: &Shareable{Type: "vpc-lattice:ServiceNetwork", Action: "vpc-lattice:PutResourcePolicy"},
			Generate: latticeTimes(map[string]any{"authType": "NONE", "numberOfAssociatedVPCs": 0, "numberOfAssociatedServices": 0, "numberOfAssociatedResourceConfigurations": 0})},
		{Kind: "service", Shape: "GetServiceResponse", Summary: "ServiceSummary", ID: "alnum:17:svc-",
			ARN: "arn:{partition}:vpc-lattice:{region}:{account}:service/{id}", ARNMember: "arn", NameMember: "name", IDMember: "id", Unique: true, Limit: 2000,
			IdentityOnly: true, TagOnCreate: "TagResource", Shareable: &Shareable{Type: "vpc-lattice:Service", Action: "vpc-lattice:PutResourcePolicy"},
			Cascade: true, Generate: latticeTimes(map[string]any{"authType": "NONE", "status": "ACTIVE"})},
		{Kind: "listener", Shape: "GetListenerResponse", Summary: "ListenerSummary", Parent: "service", ParentMember: "serviceId", ID: "alnum:17:listener-",
			ARN: "arn:{partition}:vpc-lattice:{region}:{account}:service/{parent}/listener/{id}", ARNMember: "arn", NameMember: "name", IDMember: "id", Unique: true, Limit: 2,
			IdentityOnly: true, TagOnCreate: "TagResource",
			CheckCreate: latticeCheckListener,
			Generate:    latticeTimes(map[string]any{"serviceArn": "$parentArn", "serviceId": "$parentId"})},
		{Kind: "targetGroup", Shape: "GetTargetGroupResponse", Summary: "TargetGroupSummary", ID: "alnum:17:tg-",
			ARN: "arn:{partition}:vpc-lattice:{region}:{account}:targetgroup/{id}", ARNMember: "arn", NameMember: "name", IDMember: "id", Unique: true, Limit: 500,
			IdentityOnly: true, TagOnCreate: "TagResource",
			Generate: latticeTimes(map[string]any{"status": "ACTIVE"})},
	},
	Ops: []Op{
		{Name: "CreateServiceNetwork", Kind: Create, Resource: "serviceNetwork", Check: latticeNameRule("", nil)},
		{Name: "GetServiceNetwork", Kind: Read, Resource: "serviceNetwork", Lookup: "serviceNetworkIdentifier"},
		{Name: "ListServiceNetworks", Kind: List, Resource: "serviceNetwork"},
		{Name: "UpdateServiceNetwork", Kind: Update, Resource: "serviceNetwork", Lookup: "serviceNetworkIdentifier", Fields: []string{"authType"}, Touch: []string{"lastUpdatedAt"}},
		{Name: "DeleteServiceNetwork", Kind: Delete, Resource: "serviceNetwork", Lookup: "serviceNetworkIdentifier", CheckInUse: latticeNetworkInUse},
		{Name: "CreateService", Kind: Create, Resource: "service", Check: latticeNameRule("svc-", nil)},
		{Name: "GetService", Kind: Read, Resource: "service", Lookup: "serviceIdentifier"},
		{Name: "ListServices", Kind: List, Resource: "service"},
		{Name: "UpdateService", Kind: Update, Resource: "service", Lookup: "serviceIdentifier", Fields: []string{"certificateArn", "authType"}, Touch: []string{"lastUpdatedAt"}},
		{Name: "DeleteService", Kind: Delete, Resource: "service", Lookup: "serviceIdentifier", Set: map[string]any{"status": "DELETE_IN_PROGRESS"}, CheckInUse: latticeServiceInUse},
		{Name: "CreateListener", Kind: Create, Resource: "listener", Parent: "serviceIdentifier", Check: latticeNameRule("listener-", latticeListener)},
		{Name: "GetListener", Kind: Read, Resource: "listener", Parent: "serviceIdentifier", Lookup: "listenerIdentifier"},
		{Name: "ListListeners", Kind: List, Resource: "listener", Parent: "serviceIdentifier"},
		{Name: "UpdateListener", Kind: Update, Resource: "listener", Parent: "serviceIdentifier", Lookup: "listenerIdentifier", Fields: []string{"defaultAction"},
			Touch: []string{"lastUpdatedAt"}, Check: latticeAction, CheckUpdate: func(tx querier, _, next row) error { return latticeCheckForward(tx, next) }},
		{Name: "DeleteListener", Kind: Delete, Resource: "listener", Parent: "serviceIdentifier", Lookup: "listenerIdentifier"},
		{Name: "CreateTargetGroup", Kind: Create, Resource: "targetGroup", Check: latticeNameRule("tg-", latticeTargetGroup)},
		{Name: "GetTargetGroup", Kind: Read, Resource: "targetGroup", Lookup: "targetGroupIdentifier"},
		{Name: "ListTargetGroups", Kind: List, Resource: "targetGroup", Filters: map[string]string{"targetGroupType": "type"}},
		{Name: "DeleteTargetGroup", Kind: Delete, Resource: "targetGroup", Lookup: "targetGroupIdentifier", Set: map[string]any{"status": "DELETE_IN_PROGRESS"}, CheckInUse: latticeGroupInUse},
		{Name: "RegisterTargets", Kind: Native, Handle: latticeTargets, Check: latticeTargetPorts},
		{Name: "DeregisterTargets", Kind: Native, Handle: latticeTargets, Check: latticeTargetPorts},
		{Name: "ListTargets", Kind: Native, Handle: latticeTargets, Check: latticeTargetPorts},
		{Name: "CreateServiceNetworkServiceAssociation", Kind: Native, Handle: latticeAssociate, Check: latticeAssociationCheck},
		{Name: "GetServiceNetworkServiceAssociation", Kind: Native, Handle: latticeAssociation},
		{Name: "ListServiceNetworkServiceAssociations", Kind: Native, Handle: latticeAssociations},
		{Name: "DeleteServiceNetworkServiceAssociation", Kind: Native, Handle: latticeAssociation},
		{Name: "CreateServiceNetworkVpcAssociation", Kind: Native, Handle: latticeAssociate, Check: latticeAssociationCheck},
		{Name: "GetServiceNetworkVpcAssociation", Kind: Native, Handle: latticeAssociation},
		{Name: "ListServiceNetworkVpcAssociations", Kind: Native, Handle: latticeAssociations},
		{Name: "UpdateServiceNetworkVpcAssociation", Kind: Native, Handle: latticeAssociation, Check: latticeSecurityGroups},
		{Name: "DeleteServiceNetworkVpcAssociation", Kind: Native, Handle: latticeAssociation},
		{Name: "PutAuthPolicy", Kind: Native, Handle: latticeAuthPolicy},
		{Name: "GetAuthPolicy", Kind: Native, Handle: latticeAuthPolicy},
		{Name: "DeleteAuthPolicy", Kind: Native, Handle: latticeAuthPolicy},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: latticeText},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Service networks, services, listeners and target groups are stored configuration. A service is ACTIVE at once and reports a DNS entry whose domainName is <name>-<ID without svc->.vpc-lattice-svcs.<Region>.simulator.invalid: AWS assigns a name under on.aws with a hosted zone ID, while the simulator has no such zone, reports no hostedZoneId and registers the name nowhere. Custom domain names and certificate ARNs are stored without checks. Names follow the pattern of the model, identifiers are matched by ID or ARN only, never by name, and tag keys and values follow the documented rule (Unicode letters, digits, white space and _ . : / = + - @, no key that begins with aws:); a tag stored by an earlier version can still be removed. The quotas are the documented defaults: 50 service networks, 2,000 services and 500 target groups per Region and 2 listeners per service. A resource keeps at most 50 tags, a simulator limit below the 200 of the model.",
		"Listeners are HTTP or HTTPS listeners whose default action is a fixed response with status code 404 or 500, the only codes the API reference supports, or a forward to exactly one LAMBDA target group of the Region. A forward to INSTANCE, IP and ALB target groups is refused with ValidationException because the simulator has nothing that could receive the request, and so are a forward to several target groups, a weight of 0 and TLS_PASSTHROUGH listeners. A missing port defaults to 80 for HTTP and 443 for HTTPS. Listener rules, UpdateTargetGroup, resource policies, access log subscriptions, resource configurations, resource gateways, domain verifications and the resource and VPC endpoint associations of a service network return UnknownOperationException with HTTP 501. Deleting a service also deletes its listeners and its auth policy. DeleteTargetGroup answers ConflictException while a listener forwards to the target group, and serviceArns names the services whose listeners do. ListTargetGroups refuses vpcIdentifier and returns summaries without port, protocol, ipAddressType and vpcIdentifier, which GetTargetGroup reports inside config.",
		"RegisterTargets registers one Lambda function of the Region and the simulator account, by its unqualified ARN and without a port, with a LAMBDA target group; the other target group types take no target (ValidationException). The function must exist. As the user guide describes, VPC Lattice adds the permission to invoke it to the resource policy of the function: a statement for vpc-lattice.amazonaws.com and the ARN of the target group, unless the policy already allows it, and the caller then also needs lambda:AddPermission on the function. A second function answers ConflictException, and a function that does not exist or whose policy has no room ValidationException; the AWS answers were not verified. DeregisterTargets removes the target at once, without DRAINING, reports a target that is not registered in unsuccessful with the simulator's own failureCode TargetNotRegistered, and leaves the statement in the policy of the function. ListTargets reports UNUSED while no listener forwards to the target group and otherwise UNAVAILABLE, because LAMBDA target groups have no health checks; it gives no reasonCode.",
		"CreateServiceNetworkServiceAssociation and CreateServiceNetworkVpcAssociation store an association that is ACTIVE at once (AWS reports CREATE_IN_PROGRESS first); the delete operations answer DELETE_IN_PROGRESS and remove it at once. The service network, the service and the association are named by ID or by an ARN of the request's Region and the simulator account; anything else is ResourceNotFoundException. A service is associated with a service network at most once, and a VPC with at most one service network per Region, as the user guide states; both repeats answer ConflictException, an error code that was not verified against AWS. A service network takes 500 service associations and 500 VPC associations, the documented default quotas; the ServiceQuotaExceededException carries no quotaCode because the simulator does not know the codes. VPC and security group IDs are stored without checking them against EC2 and security groups filter nothing. dnsOptions and privateDnsEnabled true are refused with ValidationException: they concern resource configurations, which are not simulated. A client token replays the same request for 24 hours and answers ConflictException for a different one. The list operations require the service network or the associated service or VPC as a filter (ValidationException otherwise), return associations in creation order and at most maxResults per page, or 100 without it (the simulator's choice; the model states no default). DeleteServiceNetwork and DeleteService answer ConflictException while an association names the resource, and numberOfAssociatedServices and numberOfAssociatedVPCs are counted in the transaction that changes an association.",
		"PutAuthPolicy, GetAuthPolicy and DeleteAuthPolicy keep one auth policy per service network or service; its state is Active only while the authType of the resource is AWS_IAM. A policy is at most 10 kilobytes (10,240 bytes, the documented quota) of JSON on one line. The simulator evaluates Effect, Principal (\"*\" or AWS principals), Action and Resource, and refuses with ValidationException a policy that uses Condition, NotPrincipal, NotAction, NotResource, a service or federated principal or duplicate keys, so that no stored rule is skipped. GetAuthPolicy for a resource without a policy answers ResourceNotFoundException and DeleteAuthPolicy for one succeeds; neither AWS answer was verified. DeleteAuthPolicy is accepted while authType is AWS_IAM, as the API reference describes (every request is then denied), although the user guide says such a request fails. A resource configuration identifier is ResourceNotFoundException.",
		"One local request reaches a service at /_vpc-lattice/{Region}/{VPC ID}/{service domain name}/{port}/{path}, sent with X-Simulator-Service: vpc-lattice or dummy SigV4 credentials of the vpc-lattice scope; the vpc-lattice-svcs signing name is not recognized and no signature is verified. The VPC stands for the network position of the client. The request resolves when the VPC has an association, the domain name is that of a service of the Region, the service is associated with the service network of the VPC and the service has a listener on the port; otherwise the simulator answers 404 with X-Simulator-Lattice-Reason, where AWS would not resolve the name or accept the connection. Resolution comes before authorization, so every holder of a simulator access token learns from a 404 or a 403 whether the association, the service and the listener exist. When the service network or the service uses AWS_IAM, the identity policy of the calling simulator identity must allow vpc-lattice-svcs:Invoke on <service ARN>/<path without its leading slash, as sent>, then the auth policy of the service network and then that of the service must allow it, each only if that resource uses AWS_IAM; a missing policy denies. A denial is 403 with X-Simulator-Lattice-Auth-Denied-Reason Identity, Network or Service, the values of the access log field, and a body in the simulator's own words. Every caller is an authenticated simulator identity, matched by a policy principal as the account, a role, a user or a role session of that name; anonymous callers, condition keys and resource tags are not represented. An HTTP listener with a fixed response answers with its status code, an empty body (the body AWS sends was not verified) and X-Simulator-Lattice-Listener. An HTTP listener that forwards runs the registered native Lambda function if the resource policy of the function lets vpc-lattice.amazonaws.com invoke it for the target group at that moment, and answers with the status code, the ETag, Content-Language and X-App-* headers and the body of its response, as a download. The function receives the documented V2 event or, by default, the V1 event, of at most 256 KiB (6 MB in AWS); names and values of the query are passed as sent, cookies, SigV4 authorization and simulator headers are left out, and identity.principal is the role ARN of the calling simulator identity, present when an auth policy decided. A target group without a target answers 503, and a function that fails, times out, may not be invoked, is gone or returns a malformed response 502; the codes AWS sends were not verified. An HTTPS listener answers 501 because the simulator terminates no TLS. No request leaves the simulator, and no rule, health check, access log or metric exists. The methods are GET, HEAD, POST, PUT, PATCH, DELETE and OPTIONS; any other answers 405.",
		"ResourceNotFoundException and ConflictException carry resourceId and resourceType, and ServiceQuotaExceededException also serviceCode; resourceType is the resource type word of the ARN (authpolicy for a missing auth policy), the simulator's choice because the model does not enumerate the values. ValidationException carries reason: fieldValidationFailed for a member that fails the constraints of the model and other for every other refusal, without a fieldList.",
	},
}

// latticeListener applies the documented default ports and bounds listeners
// to HTTP and HTTPS.
func latticeListener(input map[string]any) error {
	protocol, _ := input["protocol"].(string)
	if protocol != "HTTP" && protocol != "HTTPS" {
		return Failure("ValidationException", "The simulator supports HTTP and HTTPS listeners only.")
	}
	if _, ok := input["port"]; !ok {
		input["port"] = map[string]int64{"HTTP": 80, "HTTPS": 443}[protocol]
	}
	return latticeAction(input)
}

// latticeAction allows the documented fixed-response status codes and a
// forward to one target group, which receives every request.
func latticeAction(input map[string]any) error {
	action, _ := input["defaultAction"].(map[string]any)
	if forward, ok := action["forward"].(map[string]any); ok && len(action) == 1 {
		groups, _ := forward["targetGroups"].([]any)
		if len(groups) != 1 {
			return Failure("ValidationException", "The simulator forwards to exactly one target group: it does not distribute requests by weight.")
		}
		group, _ := groups[0].(map[string]any)
		if group["weight"] == int64(0) {
			return Failure("ValidationException", "The only target group of a forward action needs a weight above 0.")
		}
		return nil
	}
	fixed, ok := action["fixedResponse"].(map[string]any)
	if !ok || len(action) != 1 {
		return Failure("ValidationException", "The default action is either a fixedResponse or a forward.")
	}
	if code, _ := fixed["statusCode"].(int64); code != 404 && code != 500 {
		return Failure("ValidationException", "Fixed responses support only the 404 and 500 status codes.")
	}
	return nil
}

// latticeTargetGroup applies the documented per-type configuration rules.
func latticeTargetGroup(input map[string]any) error {
	kind, _ := input["type"].(string)
	config, _ := input["config"].(map[string]any)
	allowed := map[string][]string{
		"LAMBDA":   {"lambdaEventStructureVersion"},
		"ALB":      {"port", "protocol", "protocolVersion", "vpcIdentifier"},
		"INSTANCE": {"port", "protocol", "protocolVersion", "vpcIdentifier", "healthCheck"},
		"IP":       {"port", "protocol", "protocolVersion", "vpcIdentifier", "healthCheck", "ipAddressType"},
	}[kind]
	for member := range config {
		supported := false
		for _, name := range allowed {
			supported = supported || name == member
		}
		if !supported {
			return Failure("ValidationException", "config."+member+" is not supported for "+kind+" target groups.")
		}
	}
	if _, ok := config["vpcIdentifier"]; kind != "LAMBDA" && !ok {
		return Failure("ValidationException", kind+" target groups need config.vpcIdentifier.")
	}
	return nil
}

var networkManager = &Service{
	Model: "networkmanager", Title: "AWS Network Manager", IAMPrefix: "networkmanager", Issues: []int{296}, Global: true,
	Resources: []*Resource{
		{Kind: "globalNetwork", Shape: "GlobalNetwork", ID: "hex:17:global-network-", ARN: "arn:{partition}:networkmanager::{account}:global-network/{id}",
			ARNMember: "GlobalNetworkArn", IDMember: "GlobalNetworkId", Limit: 5, Generate: map[string]any{"State": "AVAILABLE", "CreatedAt": "$now"}},
		{Kind: "site", Shape: "Site", Parent: "globalNetwork", ParentMember: "GlobalNetworkId", ID: "hex:17:site-",
			ARN: "arn:{partition}:networkmanager::{account}:site/{parent}/{id}", ARNMember: "SiteArn", IDMember: "SiteId", Limit: 50,
			Generate: map[string]any{"GlobalNetworkId": "$parentId", "State": "AVAILABLE", "CreatedAt": "$now"}},
		{Kind: "device", Shape: "Device", Parent: "globalNetwork", ParentMember: "GlobalNetworkId", ID: "hex:17:device-",
			ARN: "arn:{partition}:networkmanager::{account}:device/{parent}/{id}", ARNMember: "DeviceArn", IDMember: "DeviceId", Limit: 50,
			Generate: map[string]any{"GlobalNetworkId": "$parentId", "State": "AVAILABLE", "CreatedAt": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateGlobalNetwork", Kind: Create, Resource: "globalNetwork"},
		{Name: "DescribeGlobalNetworks", Kind: List, Resource: "globalNetwork", Names: "GlobalNetworkIds"},
		{Name: "UpdateGlobalNetwork", Kind: Update, Resource: "globalNetwork", Lookup: "GlobalNetworkId", Fields: []string{"Description"}},
		{Name: "DeleteGlobalNetwork", Kind: Delete, Resource: "globalNetwork", Lookup: "GlobalNetworkId", Set: map[string]any{"State": "DELETING"}, CheckInUse: cwanGlobalInUse},
		{Name: "CreateSite", Kind: Create, Resource: "site", Parent: "GlobalNetworkId"},
		{Name: "GetSites", Kind: List, Resource: "site", Parent: "GlobalNetworkId", Names: "SiteIds"},
		{Name: "UpdateSite", Kind: Update, Resource: "site", Parent: "GlobalNetworkId", Lookup: "SiteId", Fields: []string{"Description", "Location"}},
		{Name: "DeleteSite", Kind: Delete, Resource: "site", Parent: "GlobalNetworkId", Lookup: "SiteId", Set: map[string]any{"State": "DELETING"}},
		{Name: "CreateDevice", Kind: Create, Resource: "device", Parent: "GlobalNetworkId", Check: networkDevice},
		{Name: "GetDevices", Kind: List, Resource: "device", Parent: "GlobalNetworkId", Names: "DeviceIds", Filters: map[string]string{"SiteId": "SiteId"}},
		{Name: "UpdateDevice", Kind: Update, Resource: "device", Parent: "GlobalNetworkId", Lookup: "DeviceId", Check: networkDevice,
			Fields: []string{"AWSLocation", "Description", "Type", "Vendor", "Model", "SerialNumber", "Location"}},
		{Name: "DeleteDevice", Kind: Delete, Resource: "device", Parent: "GlobalNetworkId", Lookup: "DeviceId", Set: map[string]any{"State": "DELETING"}},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn", Handle: (*request).cwanTagHandler},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn", Handle: (*request).cwanTagHandler},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn", Handle: (*request).cwanTagHandler},
		{Name: "CreateCoreNetwork", Kind: Native, Handle: (*request).cloudWAN},
		{Name: "GetCoreNetwork", Kind: Native, Handle: (*request).cloudWAN},
		{Name: "ListCoreNetworks", Kind: Native, Handle: (*request).cloudWAN},
		{Name: "UpdateCoreNetwork", Kind: Native, Handle: (*request).cloudWAN},
		{Name: "DeleteCoreNetwork", Kind: Native, Handle: (*request).cloudWAN},
		{Name: "PutCoreNetworkPolicy", Kind: Native, Handle: (*request).cloudWAN},
		{Name: "GetCoreNetworkPolicy", Kind: Native, Handle: (*request).cloudWAN},
		{Name: "ListCoreNetworkPolicyVersions", Kind: Native, Handle: (*request).cloudWAN},
		{Name: "DeleteCoreNetworkPolicyVersion", Kind: Native, Handle: (*request).cloudWAN},
		{Name: "RestoreCoreNetworkPolicyVersion", Kind: Native, Handle: (*request).cloudWAN},
		{Name: "GetCoreNetworkChangeSet", Kind: Native, Handle: (*request).cloudWAN},
		{Name: "ExecuteCoreNetworkChangeSet", Kind: Native, Handle: (*request).cloudWAN},
		{Name: "CreateVpcAttachment", Kind: Native, Handle: (*request).cloudWAN},
		{Name: "GetVpcAttachment", Kind: Native, Handle: (*request).cloudWAN},
		{Name: "AcceptAttachment", Kind: Native, Handle: (*request).cloudWAN},
		{Name: "RejectAttachment", Kind: Native, Handle: (*request).cloudWAN},
		{Name: "DeleteAttachment", Kind: Native, Handle: (*request).cloudWAN},
		{Name: "ListAttachments", Kind: Native, Handle: (*request).cloudWAN},
		{Name: "GetNetworkRoutes", Kind: Native, Handle: (*request).cloudWAN},
	},
	Bounds: []string{
		"Global networks, sites and devices are AVAILABLE global inventory metadata: no transit gateway is registered, no route, topology, event or monitoring data is collected, and AWS locations and subnet ARNs are stored without checks. Unknown identifiers in GlobalNetworkIds, SiteIds or DeviceIds are refused with ResourceNotFoundException.",
		"Devices cannot be placed at a site (SiteId is refused), because the simulator does not track site references; links, link and connection associations, connect peers, transit gateway registrations, Cloud WAN connect, Site-to-Site VPN, Direct Connect gateway and transit gateway route table attachments, peerings, network function groups, routing policies and prefix list associations return UnknownOperationException with HTTP 501.",
		"Cloud WAN core networks, policy versions, change sets and VPC attachments are stored natively in the team's SQLite database (one core network per global network, 10,000 policy versions, 5 attachments per VPC and 5,000 per core network). Core networks and attachments become AVAILABLE synchronously; a policy version is parsed synchronously and a refused document answers CoreNetworkPolicyException with simulator error codes and JSON paths. Network function groups, routing policies and attachment routing policy rules are refused.",
		"GetNetworkRoutes evaluates the LIVE policy on read for a CoreNetworkSegmentEdge route table: the CIDRs of AVAILABLE VPC attachments of the segment (unless it isolates attachments) and of shared segments, and create-route static routes. No traffic flows and no BGP session exists.",
		"Deleting a global network that still has sites, devices or a core network is refused.",
	},
}

// networkDevice refuses SiteId: devices are stored without a site placement.
func networkDevice(input map[string]any) error {
	if _, ok := input["SiteId"]; ok {
		return Failure("ValidationException", "The simulator does not place devices at sites; omit SiteId.")
	}
	return nil
}

var appSync = &Service{
	Model: "appsync", Title: "AWS AppSync", IAMPrefix: "appsync", Issues: []int{148}, Preflight: (*request).appSyncPreflight,
	Resources: []*Resource{
		{Kind: "graphqlApi", Shape: "GraphqlApi", ID: "alnum:26", ARN: "arn:{partition}:appsync:{region}:{account}:apis/{id}",
			ARNMember: "arn", NameMember: "name", IDMember: "apiId", Limit: 50, Cascade: true, TagOnCreate: "TagResource",
			Generate: map[string]any{"owner": "$account", "apiType": "GRAPHQL", "visibility": "GLOBAL", "xrayEnabled": false,
				"introspectionConfig": "ENABLED", "queryDepthLimit": 0, "resolverCountLimit": 0}},
		{Kind: "dataSource", Shape: "DataSource", Parent: "graphqlApi", ID: "name", ARN: "arn:{partition}:appsync:{region}:{account}:apis/{parent}/datasources/{name}",
			ARNMember: "dataSourceArn", NameMember: "name", Unique: true, Limit: 50},
		{Kind: "apiKey", Shape: "ApiKey", Parent: "graphqlApi", ID: "alnum:26:da2-", ARN: "arn:{partition}:appsync:{region}:{account}:apis/{parent}/apikeys/{id}",
			IDMember: "id", Limit: 50},
		{Kind: "api", Shape: "Api", ID: "alnum:26", ARN: "arn:{partition}:appsync:{region}:{account}:apis/{id}",
			ARNMember: "apiArn", NameMember: "name", IDMember: "apiId", Limit: 25, Cascade: true, TagOnCreate: "TagResource", Generate: map[string]any{"created": "$now", "xrayEnabled": false}},
		{Kind: "channelNamespace", Shape: "ChannelNamespace", Parent: "api", ParentMember: "apiId", ID: "name",
			ARN:       "arn:{partition}:appsync:{region}:{account}:apis/{parent}/channelNamespace/{name}",
			ARNMember: "channelNamespaceArn", NameMember: "name", Unique: true, Limit: 50, TagOnCreate: "TagResource",
			Generate: map[string]any{"apiId": "$parentId", "created": "$now", "lastModified": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateGraphqlApi", Kind: Create, Resource: "graphqlApi", Check: appSyncAuthorization},
		{Name: "GetGraphqlApi", Kind: Read, Resource: "graphqlApi", Lookup: "apiId", By: "id"},
		{Name: "ListGraphqlApis", Kind: List, Resource: "graphqlApi", Filters: map[string]string{"apiType": "apiType"}},
		{Name: "UpdateGraphqlApi", Kind: Update, Resource: "graphqlApi", Lookup: "apiId", By: "id", Check: appSyncAuthorization,
			Fields: []string{"name", "logConfig", "authenticationType", "userPoolConfig", "openIDConnectConfig", "additionalAuthenticationProviders", "xrayEnabled",
				"lambdaAuthorizerConfig", "mergedApiExecutionRoleArn", "ownerContact", "introspectionConfig", "queryDepthLimit", "resolverCountLimit", "enhancedMetricsConfig"}},
		{Name: "DeleteGraphqlApi", Kind: Delete, Resource: "graphqlApi", Lookup: "apiId", By: "id"},
		{Name: "CreateDataSource", Kind: Create, Resource: "dataSource", Parent: "apiId", Check: appSyncDataSource},
		{Name: "GetDataSource", Kind: Read, Resource: "dataSource", Parent: "apiId", Lookup: "name"},
		{Name: "ListDataSources", Kind: List, Resource: "dataSource", Parent: "apiId"},
		{Name: "UpdateDataSource", Kind: Update, Resource: "dataSource", Parent: "apiId", Lookup: "name", Check: appSyncDataSource,
			// A replacement: the configuration of the previous type never stays behind.
			Replaces: true, CheckUpdate: appSyncDataSourceUpdate,
			Fields: []string{"description", "type", "serviceRoleArn", "dynamodbConfig", "lambdaConfig", "elasticsearchConfig",
				"openSearchServiceConfig", "httpConfig", "relationalDatabaseConfig", "eventBridgeConfig", "metricsConfig"}},
		{Name: "DeleteDataSource", Kind: Delete, Resource: "dataSource", Parent: "apiId", Lookup: "name", CheckDelete: appSyncDataSourceInUse},
		{Name: "CreateApiKey", Kind: Create, Resource: "apiKey", Parent: "apiId", AuthorizeResource: appSyncKeyOwner, Record: appSyncKeyValidity},
		{Name: "ListApiKeys", Kind: List, Resource: "apiKey", Parent: "apiId", AuthorizeResource: appSyncKeyOwner},
		{Name: "UpdateApiKey", Kind: Update, Resource: "apiKey", Parent: "apiId", Lookup: "id", Fields: []string{"description", "expires"},
			AuthorizeResource: appSyncKeyOwner, Record: appSyncKeyValidity},
		{Name: "DeleteApiKey", Kind: Delete, Resource: "apiKey", Parent: "apiId", Lookup: "id", AuthorizeResource: appSyncKeyOwner},
		{Name: "StartSchemaCreation", Kind: Native, Handle: appSyncStartSchema},
		{Name: "GetSchemaCreationStatus", Kind: Native, Handle: appSyncSchemaStatus},
		{Name: "GetIntrospectionSchema", Kind: Native, Handle: appSyncIntrospection, Check: appSyncIntrospectionCheck},
		{Name: "CreateResolver", Kind: Native, Handle: appSyncPutResolver, Check: appSyncResolverCheck},
		{Name: "GetResolver", Kind: Native, Handle: appSyncGetResolver},
		{Name: "ListResolvers", Kind: Native, Handle: appSyncListResolvers},
		{Name: "UpdateResolver", Kind: Native, Handle: appSyncPutResolver, Check: appSyncResolverCheck},
		{Name: "DeleteResolver", Kind: Native, Handle: appSyncDeleteResolver},
		{Name: "CreateApi", Kind: Create, Resource: "api"},
		{Name: "GetApi", Kind: Read, Resource: "api", Lookup: "apiId"},
		{Name: "ListApis", Kind: List, Resource: "api"},
		{Name: "UpdateApi", Kind: Update, Resource: "api", Lookup: "apiId", Fields: []string{"name", "ownerContact", "eventConfig"}},
		{Name: "DeleteApi", Kind: Delete, Resource: "api", Lookup: "apiId"},
		{Name: "CreateChannelNamespace", Kind: Create, Resource: "channelNamespace", Parent: "apiId"},
		{Name: "GetChannelNamespace", Kind: Read, Resource: "channelNamespace", Parent: "apiId", Lookup: "name"},
		{Name: "ListChannelNamespaces", Kind: List, Resource: "channelNamespace", Parent: "apiId"},
		{Name: "UpdateChannelNamespace", Kind: Update, Resource: "channelNamespace", Parent: "apiId", Lookup: "name",
			Fields: []string{"subscribeAuthModes", "publishAuthModes", "codeHandlers", "handlerConfigs"}, Touch: []string{"lastModified"}},
		{Name: "DeleteChannelNamespace", Kind: Delete, Resource: "channelNamespace", Parent: "apiId", Lookup: "name"},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"GraphQL APIs, schemas, data sources, resolvers, Event APIs and channel namespaces are configuration metadata: uris and dns are not returned, no real-time or event endpoint is served, no subscription, publish, mapping template, resolver code or handler code runs, and Cognito user pools, OIDC issuers, Lambda authorizers and log groups are stored without contacting or checking them.",
		"POST /_appsync/{region}/{apiId}/graphql on the simulator port answers GraphQL queries and mutations with direct Lambda resolvers: AWS_LAMBDA data sources without mapping templates (blank ones count as absent), code, maxBatchSize, cachingConfig or syncConfig, run in the native Lambda store with the service role of the data source (it must trust appsync.amazonaws.com and allow lambda:InvokeFunction). A request whose operation can reach any other resolver, a subscription, introspection fields, PRIVATE and MERGED APIs answer HTTP 501 before a function runs. A request with the x-api-key header uses API_KEY, any other one AWS_IAM with the simulator identity, which needs appsync:GraphQL on each root field; the other authorization modes are not served. Simulator bounds: 256 KiB per request and per function event, 75 nested selection sets, 32 levels of input values with their defaults, 524288 steps to check an operation (32 for each field to resolve after expanding fragments) and a 5 MiB response.",
		"An API key lasts 7 days by default and 1 to 365 days on request, rounded down to the hour; an expired key authorizes nothing. The simulator reports deletes (60 days after expires) but keeps the key until DeleteApiKey. The 51st key of an API answers LimitExceededException with HTTP 429. API key operations authorize their action on the ARN of the GraphQL API and do not serve Event APIs.",
		"StartSchemaCreation parses the definition before it answers and returns the final status, SUCCESS or FAILED, never PROCESSING; GetSchemaCreationStatus returns that status with details, or NOT_APPLICABLE before the first attempt. The simulator checks the type-system grammar of the GraphQL specification and these rules: no user-defined scalars and no object type name starting with AWS (AWS AppSync Developer Guide, Scalar types in GraphQL); the default GraphQL scalars and the nine AWS scalars of that page are the only scalars; type, field, argument, enum value and union member names are unique and do not start with two underscores; every named type is defined and is used in a position of its kind (input or output); interfaces and union members exist; object, interface and input types have fields; no input field default contains itself; a query root operation type exists and root types are distinct object types. Directive names and arguments, interface conformance and default value types are not checked, type system extensions are refused, and rules AWS applies beyond these are not known to the simulator. A document is bounded by the 256 KiB request body (the AWS quota is 1 MB), 100000 tokens and 32 levels of nesting.",
		"A FAILED attempt keeps the last accepted definition and every resolver; a definition that no longer defines a field with a resolver is FAILED (a simulator rule: the AWS behaviour was not verified). GetIntrospectionSchema returns the accepted definition byte for byte in SDL format only: format JSON and includeDirectives false answer ValidationException with HTTP 400, and an API without an accepted definition answers NotFoundException. Schemas and resolvers of a MERGED API answer BadRequestException or NotFoundException because merged API associations are not implemented.",
		"Only UNIT resolvers are stored: kind PIPELINE and pipelineConfig answer BadRequestException because functions are not implemented. CreateResolver and UpdateResolver need an object type and field of the accepted schema and an existing data source (NotFoundException otherwise; the API reference does not say when AWS returns it), code together with runtime APPSYNC_JS 1.0.0, both VTL mapping templates unless the data source is AWS_LAMBDA or code is given, cachingConfig.ttl of 1 to 3600 and at most 25 caching keys that are entries of $context.arguments, $context.source or $context.identity; U+0000 is refused in templates, code and every other stored text member of the AppSync write operations. A second resolver on a field answers BadRequestException. UpdateResolver replaces the resolver. ListResolvers pages by maxResults (0 to 25; omitted or 0 gives 25, a simulator rule: the model states no default) and returns an empty list for a type without resolvers. A GraphQL API stores at most 200 resolvers (a simulator bound; the AWS quota table names none).",
		"UpdateDataSource replaces the data source and is refused while a resolver that uses it would lose required mapping templates; DeleteDataSource is refused with BadRequestException while a resolver uses the data source (simulator rules: the AWS behaviour was not verified). A write whose row another request changed between its read and its write answers ConcurrentModificationException (HTTP 409) and writes nothing. Schema and resolver operations authorize their one IAM action on resource * (the service authorization reference lists no resource type and no dependent action for them). CreateGraphqlApi, UpdateGraphqlApi, CreateDataSource, UpdateDataSource, CreateApi and UpdateApi also check iam:PassRole on each role ARN they pass (logConfig.cloudWatchLogsRoleArn, mergedApiExecutionRoleArn, serviceRoleArn, eventConfig.logConfig.cloudWatchLogsRoleArn), with no iam:PassedToService value, and CreateGraphqlApi, CreateApi and CreateChannelNamespace with tags check appsync:TagResource on the new resource; the dependent lambda:PassNetworkConnector is not checked because no member of the pinned model names a network connector. Tag keys follow the whole model TagKey pattern, including the aws: prefix rule (BadRequestException). Schema and resolver operations identify the API by apiId only; the data source, API key and channel namespace operations also accept the API name in apiId.",
		"Types, functions, caches, custom domain names, environment variables, merged API associations, data source introspection, EvaluateCode and EvaluateMappingTemplate return UnknownOperationException with HTTP 501.",
		"Each authentication type needs its own configuration (user pool, OpenID Connect or Lambda authorizer), merged APIs need mergedApiExecutionRoleArn, and each data source type needs exactly its own configuration. UpdateGraphqlApi changes only the supplied members. Deleting a GraphQL API deletes its schema, resolvers, data sources and API keys, and deleting an Event API deletes its channel namespaces. ListGraphqlApis refuses owner. A Region holds at most 50 GraphQL APIs (the documented quota); one more answers LimitExceededException with HTTP 429.",
	},
}

var appSyncAuthConfig = map[string]string{"AMAZON_COGNITO_USER_POOLS": "userPoolConfig", "OPENID_CONNECT": "openIDConnectConfig", "AWS_LAMBDA": "lambdaAuthorizerConfig"}

// appSyncAuthorization requires the configuration that each documented
// authentication type depends on, for the primary and additional providers.
func appSyncAuthorization(input map[string]any) error {
	providers := []map[string]any{input}
	extra, _ := input["additionalAuthenticationProviders"].([]any)
	for _, item := range extra {
		provider, _ := item.(map[string]any)
		providers = append(providers, provider)
	}
	for _, provider := range providers {
		kind, _ := provider["authenticationType"].(string)
		if member := appSyncAuthConfig[kind]; member != "" && provider[member] == nil {
			return Failure("BadRequestException", kind+" authentication needs "+member+".")
		}
	}
	if input["apiType"] == "MERGED" && input["mergedApiExecutionRoleArn"] == nil {
		return Failure("BadRequestException", "Merged APIs need mergedApiExecutionRoleArn.")
	}
	return nil
}

var appSyncDataSourceConfig = map[string]string{
	"AWS_LAMBDA": "lambdaConfig", "AMAZON_DYNAMODB": "dynamodbConfig", "AMAZON_ELASTICSEARCH": "elasticsearchConfig",
	"AMAZON_OPENSEARCH_SERVICE": "openSearchServiceConfig", "HTTP": "httpConfig", "RELATIONAL_DATABASE": "relationalDatabaseConfig",
	"AMAZON_EVENTBRIDGE": "eventBridgeConfig",
}

// appSyncDataSource requires exactly the configuration of the data source
// type: none for NONE and AMAZON_BEDROCK_RUNTIME, its own for the others.
func appSyncDataSource(input map[string]any) error {
	kind, _ := input["type"].(string)
	want := appSyncDataSourceConfig[kind]
	for _, member := range appSyncDataSourceConfig {
		if _, ok := input[member]; ok && member != want {
			return Failure("BadRequestException", member+" does not apply to "+kind+" data sources.")
		}
	}
	if _, ok := input[want]; want != "" && !ok {
		return Failure("BadRequestException", kind+" data sources need "+want+".")
	}
	return nil
}

// locationResource describes one named Amazon Location Service resource.
// The limit is the resource quota of the Amazon Location Service quotas page,
// and a create that carries tags is also authorized as geo:TagResource, as the
// service authorization reference lists for every create.
func locationResource(kind, shape, summary, arnKind, nameMember, arnMember string, limit int, extra map[string]any) *Resource {
	generated := map[string]any{"CreateTime": "$now", "UpdateTime": "$now", "Description": "", "PricingPlan": "RequestBasedUsage"}
	for key, value := range extra {
		generated[key] = value
	}
	return &Resource{Kind: kind, Shape: shape, Summary: summary, ID: "name", ARN: "arn:{partition}:geo:{region}:{account}:" + arnKind + "/{name}",
		ARNMember: arnMember, NameMember: nameMember, Unique: true, Limit: limit, Generate: generated, TagOnCreate: "TagResource"}
}

var location = &Service{
	Model: "location", Title: "Amazon Location Service", IAMPrefix: "geo", Issues: []int{150},
	Resources: []*Resource{
		locationResource("map", "DescribeMapResponse", "ListMapsResponseEntry", "map", "MapName", "MapArn", 40, nil),
		locationResource("placeIndex", "DescribePlaceIndexResponse", "ListPlaceIndexesResponseEntry", "place-index", "IndexName", "IndexArn", 40,
			map[string]any{"DataSourceConfiguration": map[string]any{"IntendedUse": "SingleUse"}}),
		locationResource("routeCalculator", "DescribeRouteCalculatorResponse", "ListRouteCalculatorsResponseEntry", "route-calculator", "CalculatorName", "CalculatorArn", 40, nil),
		locationResource("tracker", "DescribeTrackerResponse", "ListTrackersResponseEntry", "tracker", "TrackerName", "TrackerArn", 500,
			map[string]any{"PositionFiltering": "TimeBased", "EventBridgeEnabled": false}),
		locationResource("geofenceCollection", "DescribeGeofenceCollectionResponse", "ListGeofenceCollectionsResponseEntry", "geofence-collection", "CollectionName", "CollectionArn", 1500,
			map[string]any{"GeofenceCount": 0}),
	},
	Ops: []Op{
		{Name: "CreateMap", Kind: Create, Resource: "map", Check: locationMapStyle},
		{Name: "DescribeMap", Kind: Read, Resource: "map", Lookup: "MapName"},
		{Name: "ListMaps", Kind: List, Resource: "map"},
		{Name: "UpdateMap", Kind: Update, Resource: "map", Lookup: "MapName", Fields: []string{"PricingPlan", "Description"}, Touch: []string{"UpdateTime"}, Check: locationPricing},
		{Name: "DeleteMap", Kind: Delete, Resource: "map", Lookup: "MapName"},
		{Name: "CreatePlaceIndex", Kind: Create, Resource: "placeIndex", Check: locationProvider},
		{Name: "DescribePlaceIndex", Kind: Read, Resource: "placeIndex", Lookup: "IndexName"},
		{Name: "ListPlaceIndexes", Kind: List, Resource: "placeIndex"},
		{Name: "UpdatePlaceIndex", Kind: Update, Resource: "placeIndex", Lookup: "IndexName", Fields: []string{"PricingPlan", "Description", "DataSourceConfiguration"},
			Touch: []string{"UpdateTime"}, Check: locationPricing},
		{Name: "DeletePlaceIndex", Kind: Delete, Resource: "placeIndex", Lookup: "IndexName"},
		{Name: "SearchPlaceIndexForText", Kind: Native, Handle: locationSearchText, Check: locationPlaceRequest},
		{Name: "SearchPlaceIndexForPosition", Kind: Native, Handle: locationSearchPosition, Check: locationPlaceRequest},
		{Name: "SearchPlaceIndexForSuggestions", Kind: Native, Handle: locationSearchSuggestions, Check: locationPlaceRequest},
		{Name: "GetPlace", Kind: Native, Handle: locationGetPlace, Check: locationPlaceRequest},
		{Name: "CreateRouteCalculator", Kind: Create, Resource: "routeCalculator", Check: locationProvider},
		{Name: "DescribeRouteCalculator", Kind: Read, Resource: "routeCalculator", Lookup: "CalculatorName"},
		{Name: "ListRouteCalculators", Kind: List, Resource: "routeCalculator"},
		{Name: "UpdateRouteCalculator", Kind: Update, Resource: "routeCalculator", Lookup: "CalculatorName", Fields: []string{"PricingPlan", "Description"}, Touch: []string{"UpdateTime"},
			Check: locationPricing},
		{Name: "DeleteRouteCalculator", Kind: Delete, Resource: "routeCalculator", Lookup: "CalculatorName"},
		{Name: "CreateTracker", Kind: Create, Resource: "tracker", Check: locationPricing},
		{Name: "DescribeTracker", Kind: Read, Resource: "tracker", Lookup: "TrackerName"},
		{Name: "ListTrackers", Kind: List, Resource: "tracker"},
		{Name: "UpdateTracker", Kind: Update, Resource: "tracker", Lookup: "TrackerName", Touch: []string{"UpdateTime"}, Check: locationPricing,
			Fields: []string{"PricingPlan", "PricingPlanDataSource", "Description", "PositionFiltering", "EventBridgeEnabled", "KmsKeyEnableGeospatialQueries"}},
		{Name: "DeleteTracker", Kind: Delete, Resource: "tracker", Lookup: "TrackerName"},
		{Name: "CreateGeofenceCollection", Kind: Create, Resource: "geofenceCollection", Check: locationPricing},
		{Name: "DescribeGeofenceCollection", Kind: Read, Resource: "geofenceCollection", Lookup: "CollectionName", Handle: locationDescribeCollection, Described: true},
		{Name: "ListGeofenceCollections", Kind: List, Resource: "geofenceCollection"},
		{Name: "UpdateGeofenceCollection", Kind: Update, Resource: "geofenceCollection", Lookup: "CollectionName",
			Fields: []string{"PricingPlan", "PricingPlanDataSource", "Description"}, Touch: []string{"UpdateTime"}, Check: locationPricing},
		{Name: "DeleteGeofenceCollection", Kind: Delete, Resource: "geofenceCollection", Lookup: "CollectionName"},
		{Name: "PutGeofence", Kind: Native, Handle: locationPutGeofence},
		{Name: "BatchPutGeofence", Kind: Native, Handle: locationBatchPutGeofence},
		{Name: "GetGeofence", Kind: Native, Handle: locationGetGeofence},
		{Name: "ListGeofences", Kind: Native, Handle: locationListGeofences},
		{Name: "BatchDeleteGeofence", Kind: Native, Handle: locationBatchDeleteGeofence},
		{Name: "BatchEvaluateGeofences", Kind: Native, Handle: locationBatchEvaluateGeofences},
		{Name: "BatchUpdateDevicePosition", Kind: Native, Handle: locationBatchUpdateDevicePosition},
		{Name: "GetDevicePosition", Kind: Native, Handle: locationGetDevicePosition},
		{Name: "BatchGetDevicePosition", Kind: Native, Handle: locationBatchGetDevicePosition},
		{Name: "GetDevicePositionHistory", Kind: Native, Handle: locationGetDevicePositionHistory},
		{Name: "ListDevicePositions", Kind: Native, Handle: locationListDevicePositions},
		{Name: "BatchDeleteDevicePositionHistory", Kind: Native, Handle: locationBatchDeleteDevicePositionHistory},
		{Name: "AssociateTrackerConsumer", Kind: Native, Handle: locationAssociateTrackerConsumer},
		{Name: "DisassociateTrackerConsumer", Kind: Native, Handle: locationDisassociateTrackerConsumer},
		{Name: "ListTrackerConsumers", Kind: Native, Handle: locationListTrackerConsumers},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Maps and route calculators are configuration metadata: no map tile, style descriptor, glyph, sprite, route or route matrix is produced, because that needs map data from Esri, HERE, Grab or Open Data that the simulator does not have; no data provider is contacted and KMS keys are stored without checks. GetMapTile, GetMapStyleDescriptor, GetMapGlyphs, GetMapSprites, CalculateRoute and CalculateRouteMatrix return UnknownOperationException with HTTP 501, as do ForecastGeofenceEvents, VerifyDevicePosition and the API key operations.",
		"SearchPlaceIndexForText, SearchPlaceIndexForPosition, SearchPlaceIndexForSuggestions and GetPlace answer with the places that the team operator supplied at POST /_simulator/v1/location/places, a control for the administrator token that is not an AWS API (at most 1 MiB and 1,000 places, the same for every place index and Region). They are never places of Esri, HERE or Grab: DataSource in the Summary, a supplemental category of every place and the PlaceId say SimulatorOperatorData. Until places are supplied a search answers ValidationException with the reason Other, not an empty list. A text finds the places that have at least half of its words, in any language, and Relevance is that share; suggestions also take the beginnings of words. The nearest place comes first among equals. This rule is the simulator's own: spelling mistakes are not corrected. Which members and category filters an index has follows the documentation of its data provider. Suggestions refuse an index with the IntendedUse Storage, and GetPlace a Grab index with it. The key parameter is refused.",
		"Map styles must name the Esri, HERE, Grab or Open Data provider, which is reported as DataSource; place indexes and route calculators accept the Esri, Grab and Here data sources. PricingPlan is no longer used: it is reported as RequestBasedUsage, the only value accepted. UpdateMap refuses ConfigurationUpdate. Resource quotas follow the Amazon Location quotas page: 40 maps, 40 place indexes, 40 route calculators, 500 trackers and 1,500 geofence collections per Region (ServiceQuotaExceededException). A create that carries Tags is also authorized as geo:TagResource on the new resource.",
		"Geofences are stored natively: PutGeofence, BatchPutGeofence (up to 10 entries, each refused alone as ValidationError), GetGeofence (Status ACTIVE, geometry as stored), ListGeofences (ordered by GeofenceId, MaxResults 1-100, default 100, NextToken) and BatchDeleteGeofence (ResourceNotFoundError for a missing ID); DescribeGeofenceCollection reports GeofenceCount. Polygon and MultiPolygon follow the documented rules (closed rings of 4 or more vertices, counter-clockwise exterior and clockwise interior rings, no ring that touches, crosses or intersects itself, interior rings inside the exterior and not nested, at most 1,000 vertices, at most 5 crossing edges per MultiPolygon edge) and Circle a radius above 0 and up to 100,000 m; positions must be WGS 84 longitude -180..180 and latitude -90..90. Geobuf is refused with ValidationException because the simulator does not decode it. The 50,000 geofences per collection quota and the simulator's 16 MiB budget of stored geometry and properties per team answer ValidationException.",
		"Evaluation is local: a polygon holds a position on or inside its exterior ring and outside its holes, tested in the plane of longitude and latitude degrees; a circle holds a position whose haversine distance on a 6,371,008.8 m sphere is at most its radius. These are the simulator's rules; AWS does not document its own. BatchEvaluateGeofences and BatchUpdateDevicePosition on a tracker linked by AssociateTrackerConsumer compare the geofences that hold a position with those the device was last observed within, kept for 30 days after its most recent update, and record an EXIT for each geofence left and an ENTER for each geofence entered; a geofence deleted since is forgotten without an event. Events are not published to EventBridge (the simulator routes only custom event buses): they are kept in the documented EventBridge event shape, the last 1,000 per Region, and listed newest first (at most 100) at /_simulator/v1/location/{region}/events for the team operator. A tracker with EventBridgeEnabled also records a Location Device Position Event for each stored position.",
		"Device positions are stored natively for 30 days after receipt, evaluated on read against the engine clock: BatchUpdateDevicePosition (up to 10 updates), GetDevicePosition, BatchGetDevicePosition (ResourceNotFoundError for a device without a position), GetDevicePositionHistory (default window the 24 hours before the request, ordered by SampleTime, MaxResults 1-100, default 100), ListDevicePositions (each device's latest position ordered by DeviceId, optional FilterGeometry polygon of 4 to 1,000 vertices) and BatchDeleteDevicePositionHistory. PositionFiltering is applied as documented: TimeBased evaluates every update and stores a position only when no retained position of the device lies within 30 seconds of its SampleTime; DistanceBased ignores a move under 30 m and AccuracyBased a move under the sum of both horizontal accuracies (default 0), measured from the device's latest retained position. The simulator retains at most 10,000 positions per tracker and tracks geofence membership of at most 10,000 devices per collection; an update beyond either is reported as a ValidationError entry and changes nothing. ListDevicePositions models no ResourceNotFoundException, so a missing tracker answers ValidationException.",
		"AssociateTrackerConsumer links a geofence collection of the same Region and account (ValidationException otherwise, ResourceNotFoundException when it does not exist, ConflictException when already linked) to at most 5 collections per tracker (ServiceQuotaExceededException); ListTrackerConsumers pages by collection ARN and DisassociateTrackerConsumer answers ResourceNotFoundException for a collection that is not linked. Deleting a tracker or a collection deletes its positions, geofences, membership and links. SDK clients must disable host-prefix injection (botocore inject_host_prefix=False) because the official cp.maps., cp.places., cp.routes., cp.tracking., cp.geofencing., cp.metadata., tracking. and geofencing. host prefixes cannot address the loopback endpoint.",
	},
}

// locationStyleProviders maps the provider name embedded in documented map
// style names onto the reported data source.
var locationStyleProviders = []string{"Esri", "Here", "Grab", "OpenData"}

// locationPricing accepts only RequestBasedUsage, the one value the
// official API still allows for its unused pricing plan, and completes the
// data storage option of a place index with the documented default.
func locationPricing(input map[string]any) error {
	if option, ok := input["DataSourceConfiguration"].(map[string]any); ok && option["IntendedUse"] == nil {
		option["IntendedUse"] = "SingleUse"
	}
	if plan, ok := input["PricingPlan"]; ok && plan != "RequestBasedUsage" {
		return Failure("ValidationException", "PricingPlan is no longer used; the only allowed value is RequestBasedUsage.")
	}
	return nil
}

// locationMapStyle derives the official DataSource of a map from its style
// and refuses styles of no documented provider.
func locationMapStyle(input map[string]any) error {
	if err := locationPricing(input); err != nil {
		return err
	}
	configuration, _ := input["Configuration"].(map[string]any)
	style, _ := configuration["Style"].(string)
	for _, provider := range locationStyleProviders {
		if strings.Contains(style, provider) {
			input["DataSource"] = provider
			return nil
		}
	}
	return Failure("ValidationException", "Map styles must name the Esri, Here, Grab or OpenData data provider.")
}

// locationProvider accepts the documented place and route data providers.
func locationProvider(input map[string]any) error {
	if err := locationPricing(input); err != nil {
		return err
	}
	switch input["DataSource"] {
	case "Esri", "Grab", "Here":
		return nil
	}
	return Failure("ValidationException", "DataSource must be Esri, Grab or Here.")
}

var deviceFarm = &Service{
	Model: "devicefarm", Title: "AWS Device Farm", IAMPrefix: "devicefarm", Issues: []int{149},
	Resources: []*Resource{
		{Kind: "project", Shape: "Project", ID: "uuid", ARN: "arn:{partition}:devicefarm:{region}:{account}:project:{id}",
			ARNMember: "arn", NameMember: "name", Limit: 50, IdentityOnly: true, Cascade: true, Generate: map[string]any{"defaultJobTimeoutMinutes": 150, "created": "$now"}},
		{Kind: "devicePool", Shape: "DevicePool", ID: "uuid", Parent: "project", ARN: "arn:{partition}:devicefarm:{region}:{account}:devicepool:{parent}/{id}",
			ARNMember: "arn", NameMember: "name", Limit: dfPoolsPerProject},
		{Kind: "upload", Shape: "Upload", ID: "uuid", Parent: "project", ARN: "arn:{partition}:devicefarm:{region}:{account}:upload:{parent}/{id}",
			ARNMember: "arn", NameMember: "name", Limit: 100, Generate: map[string]any{"created": "$now", "status": "INITIALIZED", "category": "PRIVATE"}},
		{Kind: "run", Shape: "Run", ID: "uuid", Parent: "project", ARN: "arn:{partition}:devicefarm:{region}:{account}:run:{parent}/{id}",
			ARNMember: "arn", NameMember: "name", Limit: 100, Aliases: map[string]string{"appArn": "appUpload"}, At: dfRunAt, Generate: dfRunGenerated,
			Beside: []string{"test", "configuration", "executionConfiguration", "deviceSelectionConfiguration"}},
		{Kind: "instanceProfile", Shape: "InstanceProfile", ID: "uuid", ARN: "arn:{partition}:devicefarm:{region}:{account}:instanceprofile:{id}",
			ARNMember: "arn", NameMember: "name", Limit: 50, Generate: map[string]any{"packageCleanup": false, "rebootAfterUse": true, "excludeAppPackagesFromCleanup": []any{}}},
		{Kind: "testGridProject", Shape: "TestGridProject", ID: "uuid", ARN: "arn:{partition}:devicefarm:{region}:{account}:testgrid-project:{id}",
			ARNMember: "arn", NameMember: "name", Limit: 50, Generate: map[string]any{"created": "$now"}},
		{Kind: "vpceConfiguration", Shape: "VPCEConfiguration", ID: "uuid", ARN: "arn:{partition}:devicefarm:{region}:{account}:vpceconfiguration:{id}",
			ARNMember: "arn", NameMember: "vpceConfigurationName", Limit: 5},
	},
	Ops: []Op{
		{Name: "CreateProject", Kind: Create, Resource: "project"},
		{Name: "GetProject", Kind: Read, Resource: "project", Lookup: "arn"},
		{Name: "ListProjects", Kind: List, Resource: "project", Filters: map[string]string{"arn": "arn"}},
		{Name: "UpdateProject", Kind: Update, Resource: "project", Lookup: "arn",
			Fields: []string{"name", "defaultJobTimeoutMinutes", "vpcConfig", "environmentVariables", "executionRoleArn"}},
		{Name: "DeleteProject", Kind: Delete, Resource: "project", Lookup: "arn", CheckInUse: dfDeleteProject},
		{Name: "CreateUpload", Kind: Create, Resource: "upload", Parent: "projectArn", Check: dfUploadRequest, AuthorizeEach: dfNamed("projectArn")},
		{Name: "GetUpload", Kind: Read, Resource: "upload", EveryParent: true, Lookup: "arn"},
		{Name: "ListUploads", Kind: List, Resource: "upload", Parent: "arn", AuthorizeEach: dfNamed("arn"), Filters: map[string]string{"type": "type"}},
		{Name: "DeleteUpload", Kind: Delete, Resource: "upload", EveryParent: true, Lookup: "arn"},
		{Name: "ScheduleRun", Kind: Create, Resource: "run", Parent: "projectArn", Check: dfRunRequest, Record: dfSchedule, PassRoles: []string{"configuration.executionRoleArn"},
			AuthorizeEach: dfNamed("projectArn", "devicePoolArn", "appArn", "test.testPackageArn", "test.testSpecArn", "configuration.extraDataPackageArn", "configuration.auxiliaryApps[]")},
		{Name: "GetRun", Kind: Read, Resource: "run", EveryParent: true, Lookup: "arn"},
		{Name: "ListRuns", Kind: List, Resource: "run", Parent: "arn", AuthorizeEach: dfNamed("arn")},
		{Name: "StopRun", Kind: Update, Resource: "run", EveryParent: true, Lookup: "arn", CheckReplacement: dfStoppable,
			Set: map[string]any{"status": "COMPLETED", "result": "STOPPED", "stopped": "$now", "message": dfRunStopped}},
		{Name: "DeleteRun", Kind: Delete, Resource: "run", EveryParent: true, Lookup: "arn", CheckInUse: dfDeleteRun},
		{Name: "ListJobs", Kind: Native, Handle: (*request).dfListJobs},
		{Name: "CreateDevicePool", Kind: Native, Handle: (*request).deviceFarmOperation},
		{Name: "GetDevicePool", Kind: Native, Handle: (*request).deviceFarmOperation},
		{Name: "ListDevicePools", Kind: Native, Handle: (*request).deviceFarmOperation},
		{Name: "UpdateDevicePool", Kind: Native, Handle: (*request).deviceFarmOperation},
		{Name: "DeleteDevicePool", Kind: Native, Handle: (*request).deviceFarmOperation},
		{Name: "CreateInstanceProfile", Kind: Create, Resource: "instanceProfile"},
		{Name: "GetInstanceProfile", Kind: Read, Resource: "instanceProfile", Lookup: "arn"},
		{Name: "ListInstanceProfiles", Kind: List, Resource: "instanceProfile"},
		{Name: "UpdateInstanceProfile", Kind: Update, Resource: "instanceProfile", Lookup: "arn",
			Fields: []string{"name", "description", "packageCleanup", "excludeAppPackagesFromCleanup", "rebootAfterUse"}},
		{Name: "DeleteInstanceProfile", Kind: Delete, Resource: "instanceProfile", Lookup: "arn"},
		{Name: "CreateTestGridProject", Kind: Create, Resource: "testGridProject"},
		{Name: "GetTestGridProject", Kind: Read, Resource: "testGridProject", Lookup: "projectArn"},
		{Name: "ListTestGridProjects", Kind: List, Resource: "testGridProject"},
		{Name: "UpdateTestGridProject", Kind: Update, Resource: "testGridProject", Lookup: "projectArn", Fields: []string{"name", "description", "vpcConfig"}},
		{Name: "DeleteTestGridProject", Kind: Delete, Resource: "testGridProject", Lookup: "projectArn"},
		{Name: "CreateVPCEConfiguration", Kind: Create, Resource: "vpceConfiguration"},
		{Name: "GetVPCEConfiguration", Kind: Read, Resource: "vpceConfiguration", Lookup: "arn"},
		{Name: "ListVPCEConfigurations", Kind: List, Resource: "vpceConfiguration"},
		{Name: "UpdateVPCEConfiguration", Kind: Update, Resource: "vpceConfiguration", Lookup: "arn",
			Fields: []string{"vpceConfigurationName", "vpceServiceName", "serviceDnsName", "vpceConfigurationDescription"}},
		{Name: "DeleteVPCEConfiguration", Kind: Delete, Resource: "vpceConfiguration", Lookup: "arn"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceARN", Check: dfTaggable},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceARN", Check: dfTaggable},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceARN", Check: dfTaggable},
	},
	Bounds: []string{
		"AWS Device Farm has one API endpoint, in us-west-2 (\"AWS Device Farm endpoints and quotas\"); a request signed for another Region is refused with ArgumentException before it is authorized (a simulator choice of error). Project rows an earlier release stored in another Region are kept in the database but not served. Projects, instance profiles, Selenium test grid projects and VPC endpoint configurations are configuration metadata: no device, device slot, remote access session or test grid session exists, no test is executed, no Selenium endpoint is served and no VPC endpoint service is contacted. Projects are looked up by ARN only. DeleteProject refuses a project with an active run (ArgumentException) and otherwise also deletes the project's device pools, uploads, stored files and runs, with their tags.",
		"Device pools are stored per project and looked up only by their own ARN (devicepool:<project id>/<pool id>). CreateDevicePool and ListDevicePools are authorized on the project ARN, the other pool operations on the pool ARN, as the service authorization reference lists. Each rule needs attribute, operator and value (a simulator choice), and the operator must be one the model's documentation lists for the attribute; names, rule values and descriptions may not hold control characters (a description may hold tabs and line breaks); these refusals are ArgumentException. UpdateDevicePool replaces the whole rule list when rules is given, and refuses maxDevices together with clearMaxDevices (whatever its value); clearMaxDevices true removes maxDevices. Every pool is PRIVATE: the simulator holds no curated pool, so ListDevicePools with type CURATED returns an empty list. A project holds at most 100 pools and ListDevicePools returns pages of 50 with nextToken; AWS documents neither number, so both are simulator choices (LimitExceededException).",
		"CreateUpload returns an INITIALIZED upload whose url is an address of this simulator in place of a presigned Amazon S3 URL. An HTTP PUT with the file, within 24 hours and once, stores the bytes; GET returns them. The url carries no authority: like every request it needs the simulator token, and the PUT is authorized as devicefarm:CreateUpload on the project, the GET as devicefarm:GetUpload on the upload. The Content-Type of the PUT is not compared with contentType. A file holds at most 8 MiB and all files together 64 MiB (simulator bounds; AWS documents 4 GB for an app).",
		"The simulator processes a file while it answers the PUT, so PROCESSING is never reported. It reads only the names in the archive (AndroidManifest.xml in an .apk; Payload, the .app directory and Info.plist in an .ipa; the dependency-jars, tests, .xctest and similar entries of each test package) or the outline of a YAML test spec (version 0.1 and the four phase names). The upload is SUCCEEDED, or FAILED with a message; for an archive it starts with a code named as in the AWS troubleshooting guide. Contents are not parsed: signatures, manifest and Info.plist values, class files and Python dependencies are not checked, and metadata is never returned. Names must end with .apk for ANDROID_APP, .ipa for IOS_APP, .yml or .yaml for a test spec, .apk or .zip for INSTRUMENTATION_TEST_PACKAGE, .ipa or .zip for XCTEST_UI_TEST_PACKAGE and .zip otherwise. WEB_APP and the Calabash, UI Automation and UI Automator types, which the API reference no longer lists, are ArgumentException.",
		"No device exists, so no run ever starts. ScheduleRun checks its uploads (SUCCEEDED, of this project and of the type the test needs), device pool, VPC endpoint configurations and settings, then stores a run that is PENDING_DEVICE with result PENDING. After 5 minutes on the simulator clock (a simulator choice) it is COMPLETED with result ERRORED and a message that no device exists and no test ran; StopRun ends it earlier with result STOPPED. No run is ever PASSED, has a start time, counts a test or uses device minutes; totalJobs is 0, matchedDevicesCount is 0 and ListJobs returns an empty list for a run that exists. DeleteRun refuses an active run, and StopRun a run that ended (ArgumentException).",
		"ScheduleRun needs exactly one of devicePoolArn and deviceSelectionConfiguration, an appArn except for APPIUM_WEB tests, which refuse it, and a testPackageArn except for BUILTIN_FUZZ. networkProfileArn, reserved for internal use, and environment variables that start with DEVICEFARM_ are refused. The run's executionRoleArn, environmentVariables and jobTimeoutMinutes replace those of the project. Other settings (locale, location, radios, proxy, artifact paths, test filter and parameters, extra data, auxiliary apps, clean-up and video options) are stored and have no effect, and those that the Run shape does not have are not returned. A project holds at most 100 uploads and 100 runs (simulator choices, LimitExceededException); neither expires.",
		"A pool's rules, maxDevices and device filters are stored and returned but never evaluated. UpdateUpload, GetDevicePoolCompatibility, ListDevices, GetDevice, network profiles, GetAccountSettings, the offering APIs, CreateTestGridUrl and the other job, suite, test, artifact and session APIs return UnknownOperationException with HTTP 501.",
		"VPC, subnet, security group and role identifiers of projects and test grid projects are stored without checks. ListTestGridProjects refuses maxResult.",
	},
}
