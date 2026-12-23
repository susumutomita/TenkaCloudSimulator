package catalog

// lightsail is the bounded Amazon Lightsail profile of issue #104: instances,
// block storage disks and static IPs as stored records, their attachments,
// tags, and the blueprints and bundles an instance is created from. It runs no
// instance and serves no network address.
var lightsail = &Service{
	Model: "lightsail", Title: "Amazon Lightsail", IAMPrefix: "lightsail", Issues: []int{104},
	// Disks, static IPs and instances live in aws_lightsail_resources and their
	// operations are native; those descriptions only give the console the kinds
	// the service owns. Blueprints and bundles have no ARN at AWS and none in a
	// response: their lists authorize "*".
	Resources: []*Resource{
		{Kind: "disk", Shape: "Disk", ID: "uuid", ARN: "arn:{partition}:lightsail:{region}:{account}:Disk/{id}",
			ARNMember: "arn", NameMember: "name", Unique: true, Limit: lightsailDiskLimit,
			Unsearched: "kept in aws_lightsail_resources"},
		{Kind: "staticIp", Shape: "StaticIp", ID: "uuid", ARN: "arn:{partition}:lightsail:{region}:{account}:StaticIp/{id}",
			ARNMember: "arn", NameMember: "name", Unique: true, Limit: lightsailStaticLimit,
			Unsearched: "kept in aws_lightsail_resources"},
		{Kind: "instance", Shape: "Instance", ID: "uuid", ARN: "arn:{partition}:lightsail:{region}:{account}:Instance/{id}",
			ARNMember: "arn", NameMember: "name", Unique: true, Limit: lightsailInstanceLimit,
			Unsearched: "kept in aws_lightsail_resources"},
		{Kind: "blueprint", Shape: "Blueprint", ID: "name", ARN: "arn:{partition}:lightsail:{region}:{account}:Blueprint/{id}",
			NameMember: "name", IDMember: "blueprintId", Supplied: lightsailSupplied(lightsailBlueprints)},
		{Kind: "bundle", Shape: "Bundle", ID: "name", ARN: "arn:{partition}:lightsail:{region}:{account}:Bundle/{id}",
			NameMember: "name", IDMember: "bundleId", Supplied: lightsailSupplied(lightsailBundles)},
	},
	Ops: []Op{
		{Name: "CreateInstances", Kind: Native, Handle: lightsailCreateInstances},
		{Name: "GetInstance", Kind: Native, Handle: lightsailGet("Instance", "instanceName", "instance")},
		{Name: "GetInstances", Kind: Native, Handle: lightsailList("Instance", "instances")},
		{Name: "GetInstanceState", Kind: Native, Handle: lightsailGetState},
		{Name: "StartInstance", Kind: Native, Handle: lightsailSwitch("pending")},
		{Name: "StopInstance", Kind: Native, Handle: lightsailSwitch("stopped")},
		{Name: "DeleteInstance", Kind: Native, Handle: lightsailDelete("Instance", "instanceName", "DeleteInstance")},
		// Every record is active and none is for Lightsail for Research, so
		// includeInactive changes nothing and appCategory selects nothing.
		{Name: "GetBlueprints", Kind: List, Resource: "blueprint", ListRequiresWildcard: true,
			Accept: []string{"includeInactive"}, Filters: map[string]string{"appCategory": "appCategory"}},
		{Name: "GetBundles", Kind: List, Resource: "bundle", ListRequiresWildcard: true,
			Accept: []string{"includeInactive"}, Filters: map[string]string{"appCategory": "supportedAppCategories"}},
		{Name: "CreateDisk", Kind: Native, Handle: lightsailCreateDisk},
		{Name: "GetDisk", Kind: Native, Handle: lightsailGet("Disk", "diskName", "disk")},
		{Name: "GetDisks", Kind: Native, Handle: lightsailList("Disk", "disks")},
		{Name: "AttachDisk", Kind: Native, Handle: lightsailAttach("Disk", "diskName")},
		{Name: "DetachDisk", Kind: Native, Handle: lightsailDetach("Disk", "diskName")},
		{Name: "DeleteDisk", Kind: Native, Handle: lightsailDelete("Disk", "diskName", "DeleteDisk")},
		{Name: "AllocateStaticIp", Kind: Native, Handle: lightsailAllocateStaticIp},
		{Name: "GetStaticIp", Kind: Native, Handle: lightsailGet("StaticIp", "staticIpName", "staticIp")},
		{Name: "GetStaticIps", Kind: Native, Handle: lightsailList("StaticIp", "staticIps")},
		{Name: "AttachStaticIp", Kind: Native, Handle: lightsailAttach("StaticIp", "staticIpName")},
		{Name: "DetachStaticIp", Kind: Native, Handle: lightsailDetach("StaticIp", "staticIpName")},
		{Name: "ReleaseStaticIp", Kind: Native, Handle: lightsailDelete("StaticIp", "staticIpName", "ReleaseStaticIp")},
		{Name: "TagResource", Kind: Native, Handle: lightsailTagOp},
		{Name: "UntagResource", Kind: Native, Handle: lightsailTagOp},
	},
	Bounds: []string{
		"Instances, disks and static IPs are stored records. No virtual machine, block volume or network address exists: nothing boots, is mounted or served, and no workload runs. Reboot, instance access details, instance snapshots, key pairs, firewall ports, metadata options, load balancers, databases, containers, buckets, distributions, certificates, domains, alarms, contact methods, Regions, operation lookups and every other operation of the pinned model return UnknownOperationException with HTTP 501.",
		"An instance is pending after CreateInstances and StartInstance and stopped after StopInstance; it is never running, and no other state is reported. A launch answers with an operation of status Started that is not terminal and whose operationDetails say that the simulator runs no virtual machine, so the instance stays pending. Where AWS asks for a running instance, the simulator takes a pending one: StopInstance stops it at once. StartInstance needs a stopped instance; StopInstance on a stopped one is refused unless force is true. The code is 0 for pending and 80 for stopped, the codes of Amazon EC2 instance states; the Lightsail reference shows only 16 for running. A state that does not allow a change is OperationFailureException; AWS's own code was not checked.",
		"GetBlueprints lists wordpress, lamp_8_bitnami and nodejs and GetBundles lists nano_3_0, micro_3_0 and small_3_0, the records of the AWS CLI reference examples without the descriptions; AWS offers more and other versions. All are active and for LINUX_UNIX, so includeInactive changes nothing; appCategory LfR lists nothing. CreateInstances refuses every other identifier with NotFoundException, and userData, keyPairName, customImageName, add-ons and ipAddressType ipv6 (the IPv6-only bundles are not listed) with InvalidInputException. All instances of a request are created or none. A Region holds at most 10 instances: the default quota is 20 vCPUs and each bundle has 2.",
		"An instance reports its blueprint, its bundle, the vCPUs, memory and monthly transfer of the bundle, its attached disks, its state and tags. publicIpAddress appears only while a static IP is attached and is that documentation address; privateIpAddress, ipv6Addresses, ports, username, sshKeyName, metadataOptions, supportCode and the system disk are omitted because they do not exist here.",
		"AttachDisk needs a disk that is not attached, an instance in the same Availability Zone, whether pending or stopped, and a disk path the instance does not use; at most 15 disks per instance and 20000 GB of attached disks per Region, the documented quotas. An attached disk is in-use with attachedTo and path: a record, nothing is mounted. autoMounting true is refused: it belongs to Lightsail for Research. DetachDisk needs a stopped instance, and DeleteDisk a disk that is not attached. An instance has at most one static IP, and an attached one must be detached before it is attached elsewhere. DeleteInstance detaches the disks and the static IP, which stay, and ReleaseStaticIp also takes an attached address away.",
		"Every change other than a launch is complete when the call returns and answers with operation records of status Succeeded and isTerminal true; an attachment answers with one record for each of the two resources. (The AWS CLI reference examples show Started with isTerminal false for create-disk, attach-disk and stop-instance.) The operation location carries the Region and the Availability Zone, for a static IP the zone \"all\", as the CLI examples show. The records are generated and not stored: GetOperation and GetOperations are not implemented. TagResource and UntagResource return no operations because the model has no operation type for them. Only disks and instances can be tagged. The service authorization reference lists StaticIp as a resource type of TagResource and UntagResource, but the StaticIp shape has no tags member, so a tag on a static IP could never be read: TagResource and UntagResource answer NotFoundException for one, a simulator choice that departs from the reference.",
		"A disk reports sizeInGb, location, createdAt, tags, state, isAttached and an empty addOns list, and is never a system disk. iops, supportCode, attachmentState, gbInUse and autoMountStatus are omitted: they describe a volume or AWS support data that do not exist here. CreateDisk accepts sizeInGb from 8 to 16000 (the documented block storage minimum and maximum), and no add-ons: a non-empty addOns list is refused with InvalidInputException. The availabilityZone of a disk or an instance is the Region followed by one lower-case letter (Local Zones are refused; the Region's real Availability Zones are not checked, so us-east-1z is accepted). forceDeleteAddOns is accepted because no add-on can exist. DeleteDisk removes the record at once, so the deleting state is never reported.",
		"AllocateStaticIp hands out the lowest unused host of 203.0.113.0/24, the RFC 5737 documentation block, which is never routable; an address is unique across the team's Regions and is freed by ReleaseStaticIp. The location carries the Region and the Availability Zone \"all\", as the AWS CLI examples show. At most 5 static IPs exist per Region, the documented default quota (AWS lets it be raised, this simulator does not), 50 tags per resource (documented), and 100 disks per Region (the simulator's choice).",
		"Names follow the model pattern, are at most 255 characters (the simulator's choice, the model gives no length) and are unique across the disks, static IPs and instances of a Region, as GetActiveNames lists one namespace; a duplicate, a quota or a validation failure is InvalidInputException (the exception the model offers; AWS's own code for a quota was not checked) and changes nothing. Tag keys have at most 128 and values at most 256 characters of letters, digits, spaces and + - = . _ : / @; a tag needs a key and keys are unique in one request; a tag sent without a value stays without one; resourceArn, when sent beside resourceName, must name the same resource. The aws: prefix and request-tag conditions are not checked.",
		"GetInstances, GetDisks and GetStaticIps list in creation order, 25 per page (the simulator's choice; the model gives none) with nextPageToken, and the token is bound to the operation, Region and caller; a foreign or altered pageToken is InvalidInputException. Authorization follows the service authorization reference: CreateInstances, CreateDisk, AllocateStaticIp and the Get operations check \"*\"; every other operation checks the ARN of the resource it changes, arn:aws:lightsail:<region>:<account>:Instance/<id>, Disk/<id> or StaticIp/<id>; AttachStaticIp checks the static IP and the instance, AttachDisk the disk only. A name that does not exist is checked against the wildcard of its kind (Disk/* for a tag operation), so a denied caller learns nothing about names. A denial is AccessDeniedException with HTTP 400, the status the Lightsail API reference gives it for every operation. State lives in the table aws_lightsail_resources, survives restart, and is isolated by Region; start-up stores no row.",
	},
}
