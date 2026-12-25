# VPC configuration: prefix lists, DHCP option sets and CIDR reservations

These EC2 Query operations store configuration beside the
[VPCs](ec2-read-discovery.md#native-vpc-lifecycle) and [subnets](ec2-vpc-addresses.md)
of a team, in its state file. No packet path of the simulator reads it. Every
operation takes `DryRun`, a create operation takes `TagSpecification.N`, and
`CreateTags`, `DeleteTags` and `DescribeTags` work on every kind here.

Filters and pages follow [these rules](ec2-vpc-addresses.md#describe-vpcs-and-subnets).
The console has no page for these resources; the page of the EC2 networking catalog
lists them.

## Managed prefix lists

| Operation | IAM resource |
| --- | --- |
| [CreateManagedPrefixList](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateManagedPrefixList.html), [ModifyManagedPrefixList](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ModifyManagedPrefixList.html), [RestoreManagedPrefixListVersion](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_RestoreManagedPrefixListVersion.html), [DeleteManagedPrefixList](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteManagedPrefixList.html), [GetManagedPrefixListEntries](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_GetManagedPrefixListEntries.html) | `prefix-list/<id>` |
| [DescribeManagedPrefixLists](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeManagedPrefixLists.html) | `*` |

A list holds IPv4 or IPv6 blocks. As the
[user guide](https://docs.aws.amazon.com/vpc/latest/userguide/work-with-cust-managed-prefix-lists.html)
says, a change of the entries makes a new version, and a change of the name or of
`MaxEntries` does not. The entries and `MaxEntries` cannot change in one request.
`RestoreManagedPrefixListVersion` makes a new version with the entries of an earlier
one. A Region has [at most 100 lists](https://docs.aws.amazon.com/vpc/latest/userguide/amazon-vpc-limits.html),
a list at most 1,000 entries and 1,000 versions; the oldest version is dropped.

`DescribeManagedPrefixLists` takes `PrefixListId.N` and the filters `owner-id`,
`prefix-list-id`, `prefix-list-name`, `tag:<key>` and `tag-key`.
`GetManagedPrefixListEntries` takes `TargetVersion`, and a page token of it belongs to
one version of the list.

The entries that the versions of all lists keep count towards the 32 MiB of metadata that
the service catalog stores for a team, each with 200 bytes and its description. A change
beyond that answers `ResourceLimitExceeded`; deleting a list frees its part.

The rules of [security groups](ec2-vpc-security-group-rules.md) can name a prefix list.
`GetManagedPrefixListAssociations` answers these groups, and the list cannot be deleted
before the rules. A prefix list is only a record: no route or transit gateway route table
can name one.

The EC2 list of error codes names no code for some cases, so these are choices of the
simulator:

- A `CurrentVersion` that is not the current version answers `IncorrectState`.
- Adding an entry that the list has, removing one that it does not have, more entries
  than `MaxEntries` and a CIDR block with host bits answer `InvalidParameterValue`.

A change is complete when it is answered, so the states `create-in-progress`,
`modify-in-progress`, `restore-in-progress` and `delete-in-progress` never appear.
An ID of another form answers `InvalidPrefixListId.Malformed`.
There are no AWS-managed prefix lists, no list of another account and no IPAM resolver.

## DHCP option sets

| Operation | IAM resource |
| --- | --- |
| [CreateDhcpOptions](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateDhcpOptions.html), [DeleteDhcpOptions](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteDhcpOptions.html) | `dhcp-options/<id>` |
| [AssociateDhcpOptions](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_AssociateDhcpOptions.html) | `dhcp-options/<id>` and `vpc/<id>` |
| [DescribeDhcpOptions](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeDhcpOptions.html) | `*` |

A set has one or more of the documented options, each once:

| Option | Values |
| --- | --- |
| `domain-name` | One text of 1 to 255 characters |
| `domain-name-servers` | `AmazonProvidedDNS`, or 1 to 4 IP addresses |
| `ntp-servers` | At most 4 IPv4 and 4 IPv6 addresses |
| `netbios-name-servers` | 1 to 4 IPv4 addresses |
| `netbios-node-type` | `1`, `2`, `4` or `8` |
| `ipv6-address-preferred-lease-time` | 140 to 2147483647 seconds, without a unit |

Addresses may also be given as one value separated by commas. Anything else answers
`InvalidParameterValue`. A Region has at most 100 sets, a limit of the simulator.

`DescribeVpcs` answers the set of a VPC as `dhcpOptionsId`. A new VPC has no set and
answers `default`; AWS gives it the default set of the Region, which the simulator
does not have. `AssociateDhcpOptions` with `default` removes the association, and
`DeleteVpc` does too. A set that a VPC uses answers `DependencyViolation` when it is
deleted. No DHCP server and no name server of the simulator reads a set.

`DescribeDhcpOptions` takes `DhcpOptionsId.N` and the filters `dhcp-options-id`,
`key`, `value`, `owner-id`, `tag:<key>` and `tag-key`. An ID of another form answers
`InvalidDhcpOptionsId.Malformed`.

## Subnet CIDR reservations

| Operation | IAM resource |
| --- | --- |
| [CreateSubnetCidrReservation](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateSubnetCidrReservation.html) | `subnet/<id>` |
| [GetSubnetCidrReservations](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_GetSubnetCidrReservations.html), [DeleteSubnetCidrReservation](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteSubnetCidrReservation.html) | `*` |

A reservation is a `prefix` or an `explicit` IPv4 or IPv6 block inside a block of its
subnet. As the [user guide](https://docs.aws.amazon.com/vpc/latest/userguide/subnet-cidr-reservation.html)
says, the reservations of a VPC do not overlap; the answer is `InvalidSubnet.Conflict`.
A block outside the subnet or with host bits answers `InvalidParameterValue`.

While a subnet has a reservation, `DeleteSubnet` answers `DependencyViolation`, and so
does `DisassociateSubnetCidrBlock` for the IPv6 block around it. These answers, the
code `InvalidSubnetCidrReservationId.NotFound` and the limit of 1,000 reservations in
a Region are choices of the simulator. [CreateNetworkInterface](ec2-vpc-interfaces.md)
chooses no address in a reservation.

`GetSubnetCidrReservations` takes the filters `reservationType`, `subnet-id`,
`tag:<key>` and `tag-key`. One page counts the IPv4 and IPv6 reservations together.
