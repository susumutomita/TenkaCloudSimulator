# NAT gateways, egress-only internet gateways and VPC peering

These EC2 Query operations keep gateways of a [VPC](ec2-read-discovery.md#native-vpc-lifecycle)
that EC2 created, in the state file of the team. They are records for the
[route tables](ec2-native-default-route.md#routes-to-other-targets): no address is translated
and no packet passes them. Every operation takes `DryRun` and makes all checks in it, the
`Create` operations take `TagSpecification.N`, and `CreateTags`, `DeleteTags` and
`DescribeTags` work on every kind.

[Filters and pages](ec2-vpc-addresses.md#describe-vpcs-and-subnets) are those of the other EC2
listings. The page of the EC2 networking catalog in the console lists these kinds and shows
the same state.

A change is complete when it is answered: a gateway is `available` or `attached` at once. A
deleted one is gone at once, where AWS lists it as `deleted` for a while. The routes to it stay
as `blackhole`.

`GET /_ec2/route`, the [question of this simulator](aws-transit-gateway.md#where-an-address-is-sent)
about where an address is sent, follows the stored routes through a NAT gateway and to a peer
VPC.

## NAT gateways

| Operation | IAM resources |
| --- | --- |
| [CreateNatGateway](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateNatGateway.html) | `natgateway/*`, `subnet/<id>` and, with `AllocationId`, `elastic-ip/<id>` |
| [DeleteNatGateway](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteNatGateway.html) | `natgateway/<id>` |
| [DescribeNatGateways](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeNatGateways.html) | `*` |

A gateway gets a [network interface](ec2-vpc-interfaces.md) with the type `nat_gateway` in its
subnet, at `PrivateIpAddress` or at the lowest free address. Only `DeleteNatGateway` removes
this interface, so `DeleteSubnet` answers `DependencyViolation` before that. A public gateway,
the default, also needs an [Elastic IP address](ec2-vpc-interfaces.md#elastic-ip-addresses) in
`AllocationId`, which stays allocated after the deletion.

| Case | Answer |
| --- | --- |
| A public gateway in a VPC without an attached internet gateway | `Gateway.NotAttached` |
| An address that is mapped already | `Resource.AlreadyAssociated` |
| A public gateway without `AllocationId` | `MissingParameter` |
| `AllocationId` with `ConnectivityType=private` | `InvalidParameterCombination` |
| More than [5 gateways](https://docs.aws.amazon.com/vpc/latest/userguide/amazon-vpc-limits.html) in an Availability Zone | `NatGatewayLimitExceeded` |

AWS makes a gateway with the state `failed` in the first two cases. The simulator refuses the
request and makes nothing.

Regional gateways and secondary addresses answer `UnsupportedOperation`, and there are no
metrics of a gateway.

## Egress-only internet gateways

| Operation | IAM resources |
| --- | --- |
| [CreateEgressOnlyInternetGateway](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateEgressOnlyInternetGateway.html) | `egress-only-internet-gateway/*` and `vpc/<id>` |
| [DeleteEgressOnlyInternetGateway](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteEgressOnlyInternetGateway.html) | `egress-only-internet-gateway/<id>` |
| [DescribeEgressOnlyInternetGateways](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeEgressOnlyInternetGateways.html) | `*` |

A gateway belongs to one VPC, which cannot be deleted before it (`DependencyViolation`). A
VPC has at most one (`Resource.AlreadyAssociated`) and a Region
[5](https://docs.aws.amazon.com/vpc/latest/userguide/amazon-vpc-limits.html). The VPC needs no
[IPv6 block](ec2-vpc-addresses.md#ipv6-blocks) for it.

## VPC peering connections

| Operation | IAM resources |
| --- | --- |
| [CreateVpcPeeringConnection](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateVpcPeeringConnection.html) | `vpc-peering-connection/*` and the requester `vpc/<id>` |
| [AcceptVpcPeeringConnection](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_AcceptVpcPeeringConnection.html) | `vpc-peering-connection/<id>` and the accepter `vpc/<id>` |
| [RejectVpcPeeringConnection](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_RejectVpcPeeringConnection.html), [DeleteVpcPeeringConnection](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteVpcPeeringConnection.html) | `vpc-peering-connection/<id>` |
| [DescribeVpcPeeringConnections](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeVpcPeeringConnections.html) | `*` |

Both VPCs are in the same account and Region; another `PeerOwnerId` or `PeerRegion` answers
`UnsupportedOperation`. The [status](https://docs.aws.amazon.com/vpc/latest/peering/vpc-peering-basics.html)
is one of these:

| Status | Meaning |
| --- | --- |
| `pending-acceptance` | The accepter can accept or reject the request until `ExpirationTime`, 7 days after it. Routes can already name the connection and are `blackhole`. |
| `active` | The connection is accepted. The answer has the CIDR blocks that both VPCs have now, and the routes to it are `active`. |
| `failed` | The VPCs have overlapping IPv4 blocks, at the request or at the acceptance. |
| `rejected`, `expired` | The request ended. |

Accepting or rejecting in another status answers `InvalidStateTransition`. AWS removes a failed,
rejected or expired connection after some hours or days and refuses to delete it before. Here it
stays until `DeleteVpcPeeringConnection` or the deletion of a VPC removes it.

While a connection is active, `AssociateVpcCidrBlock` refuses a block that overlaps one of the
peer VPC. A second request between the same VPCs answers `VpcPeeringConnectionAlreadyExists`. A
connection leads only to the subnets of the peer VPC, not to what that VPC is connected to.

`DeleteVpc` removes the connections of the VPC, in every status, and the review of
[Delete VPC](ec2-vpc-console.md#delete-a-vpc-with-its-components) in the console does not list
them. The routes of the other VPC stay as `blackhole`.

A Region has at most 25 pending requests and a VPC 50 active connections, the
[quotas](https://docs.aws.amazon.com/vpc/latest/peering/vpc-peering-connection-quotas.html) of
AWS, and a Region 1,000 connections in all, a limit of the simulator.
`ModifyVpcPeeringConnectionOptions` answers `UnsupportedOperation`: no name is resolved over a
connection.
