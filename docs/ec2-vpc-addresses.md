# VPC addresses: more CIDR blocks and IPv6

These EC2 Query operations change the address ranges of [native VPCs](ec2-read-discovery.md#native-vpc-lifecycle)
and [subnets](ec2-native-subnet.md). They store configuration in the state file of
the team: no address is given to an instance and no packet path changes. A VPC or
subnet of a CloudFormation stack is refused with `UnsupportedOperation`.

| Operation | Supported members |
| --- | --- |
| [AssociateVpcCidrBlock](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_AssociateVpcCidrBlock.html) | `VpcId` with `CidrBlock`, or with `AmazonProvidedIpv6CidrBlock=true` and optionally the Region as `Ipv6CidrBlockNetworkBorderGroup` |
| [DisassociateVpcCidrBlock](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DisassociateVpcCidrBlock.html), [DisassociateSubnetCidrBlock](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DisassociateSubnetCidrBlock.html) | `AssociationId` |
| [AssociateSubnetCidrBlock](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_AssociateSubnetCidrBlock.html) | `SubnetId`, `Ipv6CidrBlock` |
| [CreateVpc](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateVpc.html), [CreateSubnet](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateSubnet.html) | also `AmazonProvidedIpv6CidrBlock` and `Ipv6CidrBlock` |

`CreateVpc` and `CreateSubnet` take `DryRun`; the EC2 API has none for the others. Their
dry run checks the form of the request and the permissions, but not the VPC, its blocks
or a limit. The operations on [prefix lists, DHCP option sets and
reservations](ec2-vpc-configuration.md) make every check in a dry run.
The caller needs the action of the same name on the
VPC or subnet ARN.

## IPv4 blocks

A VPC has [at most 5 IPv4 blocks](https://docs.aws.amazon.com/vpc/latest/userguide/amazon-vpc-limits.html),
the one it was created with included. A new block follows the
[rules of the user guide](https://docs.aws.amazon.com/vpc/latest/userguide/vpc-cidr-blocks.html),
and `InvalidVpc.Range` refuses anything else:

- It is a `/16` to `/28` block that overlaps no block of the VPC.
- It is not the same as or larger than the destination of a route of the VPC.
- A block of `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16` or `198.19.0.0/16`
  needs a block of the same range in the VPC. `172.31.0.0/16` is refused, and so is
  a block of `10.0.0.0/16` beside one of `10.0.0.0/15`.
- Loopback, link-local, multicast and `0.0.0.0/8` addresses are refused.
- It overlaps no block of a VPC that has an active
  [peering connection](ec2-vpc-gateways.md#vpc-peering-connections) with this one.
- It overlaps no VPC that shares the [Direct Connect gateway](aws-direct-connect.md) of
  the VPC, by their virtual private gateways.

Each block gives every custom and main route table of the VPC a `local` route, and
subnets can be created in it. A transit gateway and Cloud WAN propagate every block of
an attached VPC. An association with a Direct Connect gateway allows, unless it names
prefixes, the blocks that the VPC has when the association is made; add a later one with
[UpdateDirectConnectGatewayAssociation](aws-direct-connect.md). The default `$HOME_NET`
of a [network firewall](aws-network-firewall.md) is the first block alone.

A block that a subnet uses answers `DependencyViolation`, and the first block of a
VPC `OperationNotPermitted`.

## IPv6 blocks

A VPC has one `/56` block. It comes from the documentation prefix `2001:db8::/32`,
so that it can never be mistaken for a public address; AWS gives a block of its own
pool. A subnet has one block of `/44` to `/64` in steps of 4 inside the block of the
VPC. A [network interface](ec2-vpc-interfaces.md) can have addresses of it. [Security group rules](ec2-vpc-security-group-rules.md)
and [network ACL rules](ec2-detached-network-acls.md) can name IPv6 blocks, and an IPv6 block can be the
[destination of a route](ec2-native-default-route.md#routes-to-other-targets). IPv6 addresses of
instances do not exist.

An unknown association answers `InvalidVpcCidrBlockAssociationID.NotFound` or
`InvalidSubnetCidrBlockAssociationID.NotFound`. The EC2 list of error codes names no
code for this case, so these are a choice of the simulator. IPAM pools and address
pools of your own answer `UnsupportedOperation`. A change is complete when it is
answered, so the states `associating` and `disassociating` never appear.

## Describe VPCs and subnets

Both take `VpcId.N` or `SubnetId.N`, `Filter.N`, `MaxResults` (5 to 1000), `NextToken`
and `DryRun`. A missing ID answers `InvalidVpcID.NotFound` or `InvalidSubnetID.NotFound`.
The filters are `tag:<key>`, `tag-key` and:

- [DescribeVpcs](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeVpcs.html):
  `cidr`, `cidr-block-association.*`, `dhcp-options-id`, `ipv6-cidr-block-association.*`,
  `is-default`, `owner-id`, `state`, `vpc-id`
- [DescribeSubnets](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeSubnets.html):
  `availability-zone`, `availability-zone-id`, `cidr-block`, `default-for-az`,
  `ipv6-cidr-block-association.*`, `ipv6-native`, `map-public-ip-on-launch`, `owner-id`,
  `state`, `subnet-arn`, `subnet-id`, `vpc-id`

The filters of these two operations, of `DescribeTags`, of the
[EBS listings](aws-ebs.md) and of the EC2 networking catalog follow the
[user guide](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/Using_Filtering.html):
`*` is any characters, `?` at most one, and a backslash makes the next character literal;
a value has at most 255 characters, and a request 50 filters with 200 values together
(`FilterLimitExceeded`). The simulator adds one limit: the values with a wildcard have at
most 1,000 characters together.

A `NextToken` of `DescribeVpcs`, `DescribeSubnets`, `DescribeTags` or
`DescribeNetworkInterfaces` is a position in the listing, so a row can be repeated or left out when a resource is created or deleted
between two pages.

`availableIpAddressCount` is not answered, because the simulator does not count the
addresses that its services use. There is no default VPC and no default subnet. The zone IDs are those of
[ARC zonal shift](aws-arc.md).
