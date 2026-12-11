package catalog

// lightsail is the bounded Amazon Lightsail profile of issue #104: block
// storage disks and static IPs as stored records, with tags. It runs no
// instance, attaches nothing and serves no network address.
var lightsail = &Service{
	Model: "lightsail", Title: "Amazon Lightsail", IAMPrefix: "lightsail", Issues: []int{104},
	// The rows live in aws_lightsail_resources and every operation is native;
	// these descriptions only give the console the kinds the service owns.
	Resources: []*Resource{
		{Kind: "disk", Shape: "Disk", ID: "uuid", ARN: "arn:{partition}:lightsail:{region}:{account}:Disk/{id}",
			ARNMember: "arn", NameMember: "name", Unique: true, Limit: lightsailDiskLimit},
		{Kind: "staticIp", Shape: "StaticIp", ID: "uuid", ARN: "arn:{partition}:lightsail:{region}:{account}:StaticIp/{id}",
			ARNMember: "arn", NameMember: "name", Unique: true, Limit: lightsailStaticLimit},
	},
	Ops: []Op{
		{Name: "CreateDisk", Kind: Native, Handle: lightsailCreateDisk},
		{Name: "GetDisk", Kind: Native, Handle: lightsailGet("Disk", "diskName", "disk")},
		{Name: "GetDisks", Kind: Native, Handle: lightsailList("Disk", "disks")},
		{Name: "DeleteDisk", Kind: Native, Handle: lightsailDelete("Disk", "diskName", "DeleteDisk")},
		{Name: "AllocateStaticIp", Kind: Native, Handle: lightsailAllocateStaticIp},
		{Name: "GetStaticIp", Kind: Native, Handle: lightsailGet("StaticIp", "staticIpName", "staticIp")},
		{Name: "GetStaticIps", Kind: Native, Handle: lightsailList("StaticIp", "staticIps")},
		{Name: "ReleaseStaticIp", Kind: Native, Handle: lightsailDelete("StaticIp", "staticIpName", "ReleaseStaticIp")},
		{Name: "TagResource", Kind: Native, Handle: lightsailTagOp},
		{Name: "UntagResource", Kind: Native, Handle: lightsailTagOp},
	},
	Bounds: []string{
		"Disks and static IPs are stored records of a name, a size or an address, a Region and tags. No virtual machine, block volume or network address exists: nothing is attached, mounted, started or served, and no workload runs. Issue #104 is therefore only partly met. Instances, instance snapshots, key pairs, attach and detach, firewall ports, load balancers, databases, containers, buckets, distributions, certificates, domains, alarms, contact methods, blueprints, bundles, Regions, operation lookups and every other operation of the pinned model return UnknownOperationException with HTTP 501.",
		"CreateDisk, DeleteDisk, AllocateStaticIp and ReleaseStaticIp change state at once and return one operation record with status Succeeded and isTerminal true (the model lists Succeeded and Completed; the AWS CLI reference examples show Succeeded for delete-disk and allocate-static-ip, but Started with isTerminal false for create-disk, which this simulator does not do because the disk is complete at once). The operation location carries the Region and, for a disk, its Availability Zone (for a static IP the zone \"all\", as the CLI examples show). The record is generated and not stored: GetOperation and GetOperations are not implemented. TagResource and UntagResource return no operations because the model has no operation type for them. Only disks can be tagged. The service authorization reference lists StaticIp as a resource type of TagResource and UntagResource, but the StaticIp shape has no tags member, so a tag on a static IP could never be read: TagResource and UntagResource answer NotFoundException for one, a simulator choice that departs from the reference.",
		"A disk is reported as available, not attached and not a system disk, with sizeInGb, location, createdAt, tags and an empty addOns list. iops, path, supportCode, attachedTo, attachmentState, gbInUse and autoMountStatus are omitted: they describe a volume, an attachment or AWS support data that do not exist here. CreateDisk accepts sizeInGb from 8 to 16000 (the documented block storage minimum and maximum), an availabilityZone that is the Region followed by one lower-case letter (Local Zones are refused; the Region's real Availability Zones are not checked, so us-east-1z is accepted), and no add-ons: a non-empty addOns list is refused with InvalidInputException. forceDeleteAddOns is accepted because no add-on can exist. Disk states other than available, and the deleting state, are never reported: DeleteDisk removes the record at once.",
		"AllocateStaticIp hands out the lowest unused host of 203.0.113.0/24, the RFC 5737 documentation block, which is never routable; an address is unique across the team's Regions and is freed by ReleaseStaticIp. The location carries the Region and the Availability Zone \"all\", as the AWS CLI examples show. At most 5 static IPs exist per Region, the documented default quota (AWS lets it be raised, this simulator does not), 50 tags per resource (documented), and 100 disks per Region (the simulator's choice).",
		"Names follow the model pattern, are at most 255 characters (the simulator's choice, the model gives no length) and are unique across disks and static IPs of a Region, as GetActiveNames lists one namespace; a duplicate, a quota or a validation failure is InvalidInputException (the exception the model offers; AWS's own code for a quota was not checked) and changes nothing. Tag keys have at most 128 and values at most 256 characters of letters, digits, spaces and + - = . _ : / @; a tag needs a key and keys are unique in one request; a tag sent without a value stays without one; resourceArn, when sent beside resourceName, must name the same disk. The aws: prefix and request-tag conditions are not checked.",
		"GetDisks and GetStaticIps list in creation order, 25 per page (the simulator's choice; the model gives none) with nextPageToken, and the token is bound to the operation, Region and caller; a foreign or altered pageToken is InvalidInputException. Authorization follows the service authorization reference: CreateDisk, AllocateStaticIp and the four Get operations check \"*\", DeleteDisk, ReleaseStaticIp, TagResource and UntagResource check the disk or static IP ARN arn:aws:lightsail:<region>:<account>:Disk/<id> or StaticIp/<id>; a name that does not exist is checked against Disk/* or StaticIp/*, so a denied caller learns nothing about names. A denial is AccessDeniedException with HTTP 400, the status the Lightsail API reference gives it for every operation. State lives in the table aws_lightsail_resources, survives restart, and is isolated by Region; start-up stores no row.",
	},
}
