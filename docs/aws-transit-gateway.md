# AWS Transit Gateway

[Transit gateways](https://docs.aws.amazon.com/vpc/latest/tgw/what-is-transit-gateway.html), their attachments and their route tables belong to the EC2 Query API (`2016-11-15`, signing name `ec2`). They are configuration in the team's SQLite database, by Region, and they survive a restart.

**No packet moves.** The simulator stores the configuration, derives the propagated routes from it and answers [where an address would be sent](#where-an-address-is-sent). A change is complete at once, so a new resource is `available`, an association is `associated`, and a deleted resource answers `deleted` and is gone.

## Operations

| Operation | Local behavior | IAM action and resource |
| --- | --- | --- |
| [CreateTransitGateway](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateTransitGateway.html) | Makes the default route table too, unless both `DefaultRouteTableAssociation` and `DefaultRouteTablePropagation` are `disable`. | `ec2:CreateTransitGateway` on the transit gateway |
| [DeleteTransitGateway](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteTransitGateway.html) | Refused with `IncorrectState` while it has an attachment, also one to a Direct Connect gateway. Its route tables go with it. | `ec2:DeleteTransitGateway` on the transit gateway |
| [CreateTransitGatewayVpcAttachment](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateTransitGatewayVpcAttachment.html) | A VPC and one of its subnets in each Availability Zone to cover. The default route tables of the transit gateway get the association and the propagation. | `ec2:CreateTransitGatewayVpcAttachment` on the attachment, the transit gateway, the VPC and each subnet |
| [ModifyTransitGatewayVpcAttachment](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ModifyTransitGatewayVpcAttachment.html) | Adds and removes subnets and changes options. | `ec2:ModifyTransitGatewayVpcAttachment` on the attachment and each subnet |
| [DeleteTransitGatewayVpcAttachment](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteTransitGatewayVpcAttachment.html) | Static routes to it stay and become `blackhole`. | `ec2:DeleteTransitGatewayVpcAttachment` on the attachment |
| [CreateTransitGatewayRouteTable](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateTransitGatewayRouteTable.html) | An empty route table. | `ec2:CreateTransitGatewayRouteTable` on the route table and the transit gateway |
| [DeleteTransitGatewayRouteTable](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteTransitGatewayRouteTable.html) | Refused with `IncorrectState` for a default route table and while an attachment is associated. | `ec2:DeleteTransitGatewayRouteTable` on the route table |
| [AssociateTransitGatewayRouteTable](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_AssociateTransitGatewayRouteTable.html), [DisassociateTransitGatewayRouteTable](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DisassociateTransitGatewayRouteTable.html) | One route table for an attachment: it decides about what arrives from that attachment. | The action of the same name on the attachment and the route table |
| [EnableTransitGatewayRouteTablePropagation](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_EnableTransitGatewayRouteTablePropagation.html), [DisableTransitGatewayRouteTablePropagation](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DisableTransitGatewayRouteTablePropagation.html) | The CIDR block of the attached VPC appears in, or leaves, the route table. | The action of the same name on the attachment and the route table |
| [CreateTransitGatewayRoute](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateTransitGatewayRoute.html), [ReplaceTransitGatewayRoute](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ReplaceTransitGatewayRoute.html) | A static IPv4 route to the attachment of a VPC, or `Blackhole=true`. `ReplaceTransitGatewayRoute` needs a static route to the block. | The action of the same name on the route table, and on the attachment if one is sent |
| [DeleteTransitGatewayRoute](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteTransitGatewayRoute.html) | Static routes only. | `ec2:DeleteTransitGatewayRoute` on the route table |
| [SearchTransitGatewayRoutes](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_SearchTransitGatewayRoutes.html) | Filters `type`, `state`, `attachment.*` and the four `route-search.*` filters, but not `prefix-list-id`. | `ec2:SearchTransitGatewayRoutes` on the route table |
| [GetTransitGatewayRouteTableAssociations](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_GetTransitGatewayRouteTableAssociations.html), [GetTransitGatewayRouteTablePropagations](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_GetTransitGatewayRouteTablePropagations.html), [GetTransitGatewayAttachmentPropagations](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_GetTransitGatewayAttachmentPropagations.html) | Read the associations and propagations. | The action of the same name on `*` |
| [DescribeTransitGateways](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeTransitGateways.html), [DescribeTransitGatewayAttachments](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeTransitGatewayAttachments.html), [DescribeTransitGatewayVpcAttachments](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeTransitGatewayVpcAttachments.html), [DescribeTransitGatewayRouteTables](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeTransitGatewayRouteTables.html) | IDs and the documented filters that a stored member answers, `tag:<key>` and `tag-key`. An unknown filter is refused. | The action of the same name on `*` |
| [CreateTags](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateTags.html), [DeleteTags](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteTags.html) | The tags of these resources, by the [rules of the other EC2 resources](ec2-read-discovery.md#native-vpc-tag-editing). | `ec2:CreateTags`, `ec2:DeleteTags` on the resource |

Actions follow the [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_amazonec2.html). Tags in a create request also need `ec2:CreateTags` on the new resource. `DryRun=true` makes every check and answers `DryRunOperation`. The API reference lists no error codes for these operations; `DuplicateTransitGatewayAttachment`, `DuplicateSubnetsInSameZone`, `Resource.AlreadyAssociated` and the `TransitGatewayRouteTablePropagation` codes are the ones that clients of AWS report.

## Routes

A transit gateway route table shows its static routes and the [propagated routes](https://docs.aws.amazon.com/vpc/latest/tgw/how-transit-gateways-work.html#tgw-route-propagation-overview). Propagated routes are derived on every read, never stored. Of [VPCs with overlapping CIDR blocks](https://docs.aws.amazon.com/vpc/latest/tgw/tgw-vpc-attachments.html) that propagate to one route table, only the one attached first appears. A static route wins over a propagated one to the same block, and among different blocks the [longest prefix](https://docs.aws.amazon.com/vpc/latest/tgw/how-transit-gateways-work.html#tgw-route-evaluation-overview) wins.

In a VPC route table, [CreateRoute](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateRoute.html) accepts `TransitGatewayId`, with the same permission as before: `ec2:CreateRoute` on the route table. The VPC must have an attachment to the transit gateway (`InvalidTransitGatewayID.NotFound`). The other rules are those of a [route to a virtual private gateway](aws-vpn.md#routes-in-a-vpc-route-table); the route is `blackhole` once the attachment is deleted. Creating an attachment adds no route to a VPC route table, as on AWS. While an attachment uses them, a subnet and a VPC cannot be deleted (`DependencyViolation`).

## The attachment of a Direct Connect gateway

An [association](aws-direct-connect.md#associations-with-gateways-of-ec2) of a Direct Connect gateway with the transit gateway makes an attachment of type `direct-connect-gateway`, which `DescribeTransitGatewayAttachments` shows with the ID of the Direct Connect gateway in `ResourceId`. Its state stays `pending`, because no circuit exists. It gets the default association, [as on AWS](https://aws.amazon.com/transit-gateway/faqs/), and the default propagation of the transit gateway. It can be associated with a route table, propagate to one and carry tags. It propagates no route, because routes from on premises need a BGP session.

Only `DeleteDirectConnectGatewayAssociation` deletes it: the operations on VPC attachments leave it out or refuse it. A static route to it is refused, because AWS documents [static routes](https://docs.aws.amazon.com/vpc/latest/tgw/tgw-create-static-route.html) to VPC, VPN and peering attachments only.

## Where an address is sent

`GET /_ec2/route?subnet=<subnet ID>&destination=<IPv4 address>` with the header `X-Simulator-Service: ec2` follows the stored route tables. It is a rule of this simulator, not an AWS API, and it changes nothing.

1. The route table of the subnet, or the main one, selects the longest prefix. Every VPC route table has the `local` route.
2. A route to a transit gateway needs an attachment of the VPC with a subnet in the [Availability Zone](https://docs.aws.amazon.com/vpc/latest/tgw/tgw-vpc-attachments.html) where the address is: the zone of the source subnet at first, and later the zone of the subnet from step 4.
3. A route to a [firewall endpoint](aws-network-firewall.md) goes on from the subnet of the endpoint, as if the firewall lets the address pass.
   A route to a [NAT gateway](ec2-vpc-gateways.md#nat-gateways) goes on from its subnet.
   A route to a [peering connection](ec2-vpc-gateways.md#vpc-peering-connections) ends in the
   subnet of the peer VPC with the address, and nowhere if there is none.
4. The route table associated with that attachment selects the next attachment. The address comes out in the subnet of that attachment in the same zone, or in its first subnet if it has none there. Step 1 repeats from that subnet, up to 8 times.

Where the simulator takes the first subnet, AWS [uses a random zone](https://docs.aws.amazon.com/vpc/latest/tgw/how-transit-gateways-work.html) of the attachment, and with appliance mode it may use any zone of the attachment. The answer holds for all of them only if the subnets of the attachment have the same routes.

The answer has the chosen routes in `steps`, a `reason` and one `result`:

| `result` | Meaning |
| --- | --- |
| `REACHED` | The address is in a subnet of the simulator, `destinationSubnet`. |
| `LEAVES` | The route goes to an internet gateway. Nothing behind it is evaluated. |
| `NONE` | No route, a blackhole, a deleted firewall endpoint, or a virtual private gateway, whose tunnels are always `DOWN`. Nothing is forwarded over Direct Connect, and `reason` says so where a Direct Connect gateway propagates to the route table. |
| `UNKNOWN` | No route table is recorded, which can be so in a VPC of a CloudFormation stack. |

Only the way to the destination is followed: ask again with a subnet of the destination to check the way back. Security groups, network ACLs and the rules of a firewall are not evaluated. The caller needs `ec2:DescribeSubnets`, `ec2:DescribeRouteTables` and `ec2:DescribeTransitGatewayAttachments` on `*`, and `ec2:SearchTransitGatewayRoutes` on each transit gateway route table that was read, also one without a route to the address. It also needs `network-firewall:DescribeFirewall` on each firewall on the way, and `ec2:DescribeNatGateways` or `ec2:DescribeVpcPeeringConnections` on `*` where the way goes through a NAT gateway or a peering connection.

## Limits

5 transit gateways in a Region, 20 route tables of one transit gateway and 5 transit gateways for one VPC, as the [quotas](https://docs.aws.amazon.com/vpc/latest/tgw/transit-gateway-quotas.html) of AWS. Limits of the simulator are 100 attachments and 100 route tables in a Region, 100 static routes in a route table and 20 subnets in a request.

## Not available

- VPN, Connect and peering attachments, multicast domains, prefix list references, policy tables, route table announcements, flow logs, IPv6 routes, `Ipv6Support=enable` and `TransitGatewayCidrBlocks`. `ModifyTransitGateway` and `ExportTransitGatewayRoutes` return `UnsupportedOperation`.
- Use by other accounts, so no attachment waits for acceptance. A [resource share](aws-resource-access-manager.md#shared-resources) of AWS RAM can hold a transit gateway, but only as a record; deleting the transit gateway removes it from the share. `AutoAcceptSharedAttachments`, `DnsSupport`, `VpnEcmpSupport`, `SecurityGroupReferencingSupport` and `ApplianceModeSupport` are stored and change nothing here.
- VPCs and route tables of a CloudFormation stack, and the `AWS::EC2::TransitGateway` family of resource types: the stack would meet a dependency that it does not know.
- Registration in [AWS Network Manager](aws-cloud-wan.md), and firewalls attached to a transit gateway.

The catalog page of the console lists the resources, and the route table pages show the routes to a transit gateway; only the API changes those, except that [Delete VPC](ec2-vpc-console.md#delete-a-vpc-with-its-components) removes the routes that a deleted attachment left.
