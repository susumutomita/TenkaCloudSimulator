# AWS Site-to-Site VPN

Customer gateways, virtual private gateways and [Site-to-Site VPN](https://docs.aws.amazon.com/vpn/latest/s2svpn/VPC_VPN.html) connections belong to the EC2 Query API (`2016-11-15`, signing name `ec2`). They are configuration records in the team's SQLite database, by Region, and they survive a restart.

**No tunnel exists.** The simulator contacts no customer gateway device and negotiates no IPsec tunnel. A connection is `available`: this is the [state of the connection](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_VpnConnection.html) as a record, and each tunnel has a state of its own in [`VgwTelemetry`](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_VgwTelemetry.html). Both tunnels stay `DOWN`, as on AWS while no device is connected, with the reason in `StatusMessage` and no outside address.

## Operations

| Operation | Local behavior | IAM action and resource |
| --- | --- | --- |
| [CreateCustomerGateway](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateCustomerGateway.html) | A public or private IPv4 `IpAddress` (or the deprecated `PublicIp`), `BgpAsn` or `BgpAsnExtended` (65000 without one) and `DeviceName`. An identical request answers the existing gateway. | `ec2:CreateCustomerGateway` on the customer gateway |
| [DeleteCustomerGateway](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteCustomerGateway.html) | Refused with `IncorrectState` while a connection uses it. | `ec2:DeleteCustomerGateway` on the customer gateway |
| [CreateVpnGateway](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateVpnGateway.html) | `AmazonSideAsn` (64512 without one). `AvailabilityZone` is refused. | `ec2:CreateVpnGateway` on the virtual private gateway |
| [AttachVpnGateway](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_AttachVpnGateway.html) | One VPC for a gateway and one gateway for a VPC. The state is `attached` at once. | `ec2:AttachVpnGateway` on the gateway and the VPC |
| [DetachVpnGateway](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DetachVpnGateway.html) | Routes to the gateway become `blackhole`, its route propagation ends, and so does its [association with a Direct Connect gateway](aws-direct-connect.md#associations-with-gateways-of-ec2), [as AWS documents](https://docs.aws.amazon.com/directconnect/latest/UserGuide/virtualgateways.html). | `ec2:DetachVpnGateway` on the gateway and the VPC |
| [DeleteVpnGateway](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteVpnGateway.html) | Refused with `IncorrectState` while the gateway is attached or has a connection. | `ec2:DeleteVpnGateway` on the gateway |
| [CreateVpnConnection](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateVpnConnection.html) | Between a customer gateway and a virtual private gateway with different ASNs. Options: `StaticRoutesOnly`, `LocalIpv4NetworkCidr`, `RemoteIpv4NetworkCidr`; every other option only with its default. An identical request answers the existing connection. | `ec2:CreateVpnConnection` on the connection and both gateways |
| [DeleteVpnConnection](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteVpnConnection.html) | Its static routes go with it. | `ec2:DeleteVpnConnection` on the connection |
| [CreateVpnConnectionRoute](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateVpnConnectionRoute.html), [DeleteVpnConnectionRoute](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteVpnConnectionRoute.html) | IPv4 blocks, only with `StaticRoutesOnly=true`. | The action of the same name on the connection |
| [EnableVgwRoutePropagation](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_EnableVgwRoutePropagation.html), [DisableVgwRoutePropagation](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DisableVgwRoutePropagation.html) | The setting of a route table for the gateway of its VPC, shown in `propagatingVgwSet`. No route appears: AWS propagates the routes of a tunnel that is up, and none is. | The action of the same name on the route table and the gateway |
| [DescribeCustomerGateways](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeCustomerGateways.html), [DescribeVpnGateways](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeVpnGateways.html), [DescribeVpnConnections](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeVpnConnections.html) | IDs and filters, among them `state`, `type`, `attachment.vpc-id`, `vpn-gateway-id`, `tag:<key>` and `tag-key`. An unknown filter is refused. | The action of the same name on `*` |
| [CreateTags](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateTags.html), [DeleteTags](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteTags.html) | The tags of these resources, by the [rules of the other EC2 resources](ec2-read-discovery.md#native-vpc-tag-editing). | `ec2:CreateTags`, `ec2:DeleteTags` on the resource |

Actions follow the [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_amazonec2.html). Tags in a create request also need `ec2:CreateTags` on the new resource. `DryRun=true` makes every check and answers `DryRunOperation`.

## Routes in a VPC route table

[CreateRoute](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateRoute.html) accepts the ID of a virtual private gateway in `GatewayId`, with the same permission as before: `ec2:CreateRoute` on the route table. The gateway must be attached to the VPC of the route table. The destination may contain the VPC's own block, but may not lie inside it or inside `169.254.168.0/22`. The route counts toward the [16 routes of a table](ec2-native-default-route.md), and its state is `active` while the gateway is attached and `blackhole` afterwards. It is configuration: it moves no traffic. Deleting the route table deletes its routes. A VPC with an attached gateway cannot be deleted (`DependencyViolation`).

The route table pages of the console show these routes; only the API creates and deletes them, except that [Delete VPC](ec2-vpc-console.md#delete-a-vpc-with-its-components) removes those that a detached gateway left.

## Keys

AWS makes two pre-shared keys for a connection and returns them in `CustomerGatewayConfiguration` to everyone who may call `ec2:DescribeVpnConnections`. Since no tunnel would ever use a key, the simulator makes none, accepts none and stores none. `CustomerGatewayConfiguration` and `TunnelOptions` are therefore never in an answer (`StatusMessage` of each tunnel says that there is no configuration), and a request with `Options.TunnelOptions` or `PreSharedKeyStorage` is refused without repeating the value.

## Limits

50 customer gateways, 5 virtual private gateways and 50 connections in a Region, and 10 connections of one gateway, as the [quotas](https://docs.aws.amazon.com/vpn/latest/s2svpn/vpn-limits.html) of AWS. A connection keeps at most 100 static routes, a limit of the simulator.

## Not available

- Tunnels, their options, status and replacement, BGP sessions and learned routes, logs, certificates, accelerated, IPv6 and private-address connections. Changing a connection (`ModifyVpnConnection` and the other `Modify` operations) and `GetVpnConnectionDeviceSampleConfiguration` return `UnsupportedOperation`.
- A connection without a virtual private gateway, also one to a [transit gateway](aws-transit-gateway.md).
- VPCs and route tables of a CloudFormation stack, and the `AWS::EC2::VPNGateway` family of resource types: the stack would meet a dependency that it does not know.
- The state `deleted`. AWS lists a deleted connection for a while; here it is gone at once, so a waiter for the deletion must accept `InvalidVpnConnectionID.NotFound`.
- [AWS Client VPN](https://docs.aws.amazon.com/vpn/latest/clientvpn-admin/what-is.html). A Direct Connect gateway can be associated with the gateway, but [no circuit exists](aws-direct-connect.md), so that forwards nothing either.
