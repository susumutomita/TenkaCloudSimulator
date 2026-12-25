# NAT gateways and egress-only internet gateways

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
