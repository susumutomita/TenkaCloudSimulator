# Elastic IP addresses and network interfaces

These EC2 Query operations keep addresses beside the [VPCs](ec2-read-discovery.md#native-vpc-lifecycle)
and [subnets](ec2-vpc-addresses.md) of a team, in its state file. They are records: no
packet reaches an address of them. Every operation takes `DryRun` and makes all checks in
it, `AllocateAddress` and `CreateNetworkInterface` take `TagSpecification.N`, and
`CreateTags`, `DeleteTags` and `DescribeTags` work on both kinds.

[Filters and pages](ec2-vpc-addresses.md#describe-vpcs-and-subnets) are those of the other
EC2 listings. The page of the EC2 networking catalog in the console lists both kinds and
shows the same state.

## Network interfaces

| Operation | IAM resources |
| --- | --- |
| [CreateNetworkInterface](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateNetworkInterface.html) | `network-interface/*`, `subnet/<id>` and every `security-group/<id>` |
| [ModifyNetworkInterfaceAttribute](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ModifyNetworkInterfaceAttribute.html) | `network-interface/<id>` and every new `security-group/<id>` |
| [DeleteNetworkInterface](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteNetworkInterface.html) | `network-interface/<id>` |
| [DescribeNetworkInterfaces](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeNetworkInterfaces.html), [DescribeNetworkInterfaceAttribute](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeNetworkInterfaceAttribute.html) | `*` |

An interface is in a subnet that EC2 created and has 1 to 5 security groups of the same
VPC. A request without a group answers `MissingParameter`, because a VPC of the simulator
has no default group.

`CreateNetworkInterface` takes `PrivateIpAddress`, `PrivateIpAddresses.N`,
`SecondaryPrivateIpAddressCount`, `Ipv6Addresses.N` and `Ipv6AddressCount`. Without an
address it takes the lowest free IPv4 address. Chosen IPv6 addresses are random. The first
four addresses and the last one of a block [belong to AWS](https://docs.aws.amazon.com/vpc/latest/userguide/subnet-sizing.html),
and no address is chosen in a [CIDR reservation](ec2-vpc-configuration.md#subnet-cidr-reservations);
a request can name one there.

| Case | Answer |
| --- | --- |
| An address that is not assignable in the subnet | `InvalidParameterValue` |
| An address of another interface or of an [EFS mount target](aws-efs.md) | `InvalidIPAddress.InUse` |
| No free address | `InsufficientFreeAddressesInSubnet` |
| More than 50 IPv4 or 50 IPv6 addresses, a limit of the simulator | `PrivateIpAddressLimitExceeded` |
| More than 1,000 interfaces in a Region, a limit of the simulator | `NetworkInterfaceLimitExceeded` |

`ModifyNetworkInterfaceAttribute` changes one of `Description`, `SourceDestCheck` and
the security groups. `DescribeNetworkInterfaceAttribute` answers `description`,
`groupSet`, `sourceDestCheck` and `attachment`, which is always empty.

While an interface exists, `DeleteSubnet`, `DeleteSecurityGroup` and
`DisassociateSubnetCidrBlock` for the block of one of its IPv6 addresses answer
`DependencyViolation`.

**No instance can have an interface.** The instances of the simulator run in networks that
a CloudFormation stack owns, and an interface exists only in a network that EC2 created.
`AttachNetworkInterface` and `DetachNetworkInterface` therefore answer
`UnsupportedOperation`, and the status of an interface that you create is always
`available`. The interface of a [NAT gateway](ec2-vpc-gateways.md#nat-gateways) is `in-use`. Address prefixes, connection tracking settings, a primary IPv6 address,
other interface types, `AssignPrivateIpAddresses` and `UnassignPrivateIpAddresses` do not
exist. An interface has no DNS name, because nothing would answer for it. Load balancers,
interface endpoints and file systems of the simulator show no interface of their own.

## Elastic IP addresses

| Operation | IAM resources |
| --- | --- |
| [AllocateAddress](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_AllocateAddress.html), [ReleaseAddress](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ReleaseAddress.html) | `elastic-ip/<id>` |
| [AssociateAddress](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_AssociateAddress.html), [DisassociateAddress](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DisassociateAddress.html) | `elastic-ip/<id>` and `network-interface/<id>` |
| [DescribeAddresses](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeAddresses.html) | `*` |

An address comes from the documentation block `198.51.100.0/24`
([RFC 5737](https://www.rfc-editor.org/rfc/rfc5737)), so it is never a public address of
anybody. It is unique in all Regions of the team. A Region has at most
[5 addresses](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/elastic-ip-addresses-eip.html)
(`AddressLimitExceeded`); AWS can raise this quota, the simulator cannot.

`AssociateAddress` maps an address to the primary IPv4 address of a network interface, or
to the one that `PrivateIpAddress` names:

- The VPC needs an attached internet gateway (`Gateway.NotAttached`), and
  `DetachInternetGateway` answers `DependencyViolation` while an address is mapped.
- An address that is mapped elsewhere moves, unless `AllowReassociation=false`
  (`Resource.AlreadyAssociated`). The same request again answers the same association.
- The address that the private address had before stays allocated.

`ReleaseAddress` answers `InvalidIPAddress.InUse` for a mapped address, and deleting an
interface ends its associations. The API reference calls `DisassociateAddress` idempotent.
The simulator does not remember an ended association, so it answers
`InvalidAssociationID.NotFound` for it.

`InstanceId`, `PublicIp` as the name of an address to change, addresses of your own, IPAM
and customer-owned pools and recovering a released address answer `UnsupportedOperation`.
