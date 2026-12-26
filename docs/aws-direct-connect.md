# AWS Direct Connect

The simulator stores Direct Connect connections, private and transit virtual interfaces, Direct Connect gateways and their associations with gateways of EC2 as control-plane records in the team's SQLite database. **No circuit exists**: there is no port, cross connect, router, BGP session, route or traffic. Every state stops where AWS would need the hardware.

| Resource | State | Leaves it |
| --- | --- | --- |
| Connection | `requested`, the documented initial state of a standard connection | Never, except by deletion |
| Virtual interface | `pending`, "from the time that it is created until the virtual interface is ready to forward traffic" | Never, except by deletion |
| Attachment of an interface to a gateway | `attaching`, the documented initial state | Never; it goes with the interface |
| Direct Connect gateway | `pending` | Never, except by deletion |
| Association with a virtual private gateway or transit gateway | `associating`, the documented initial state, with the reason in [`stateChangeError`](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_DirectConnectGatewayAssociation.html) | Never, except by deletion |
| Association proposal | `requested`, then `accepted` | It [expires](https://docs.aws.amazon.com/directconnect/latest/UserGuide/virtualgateways.html) 7 days after it is made, and an accepted one is listed for 3 days |

A delete removes the record at once and its response reports `deleted`, or `disassociated` for an association. AWS keeps showing a deleted interface for 15 minutes; the simulator does not.

## Operations and permissions

Each operation needs the `directconnect:` action of the same name on the resource below, as in the [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_awsdirectconnect.html). An operation that names two resources needs the permission on both.

| Operation | Resource | Effect |
| --- | --- | --- |
| [CreateConnection](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_CreateConnection.html) | `*` (the reference lists only `dxlag`, and `lagId` is refused) | Stores a dedicated connection in state `requested` |
| [DescribeConnections](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_DescribeConnections.html) | `dxcon/{connectionId}`, or `dxcon/*` without one | Connections of the Region |
| [UpdateConnection](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_UpdateConnection.html) | the connection | Changes `connectionName`; `encryptionMode` is refused |
| [DeleteConnection](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_DeleteConnection.html) | the connection | Refused while a virtual interface uses the connection |
| [CreatePrivateVirtualInterface](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_CreatePrivateVirtualInterface.html) | `dxcon/{connectionId}` | Stores a private interface in state `pending` |
| [CreateTransitVirtualInterface](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_CreateTransitVirtualInterface.html) | `dxcon/{connectionId}` | Stores a transit interface in state `pending` |
| [DescribeVirtualInterfaces](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_DescribeVirtualInterfaces.html) | the `dxvif` and `dxcon` the request names, or `dxvif/*` | Interfaces of the Region |
| [UpdateVirtualInterfaceAttributes](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_UpdateVirtualInterfaceAttributes.html) | the virtual interface | Changes `virtualInterfaceName`, `mtu` and `enableSiteLink` |
| [AssociateVirtualInterface](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_AssociateVirtualInterface.html) | the virtual interface and the target connection | Moves the interface to another connection of the Region; a link aggregation group is refused |
| [DeleteVirtualInterface](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_DeleteVirtualInterface.html) | the virtual interface | Removes it and its gateway attachment |
| [DescribeDirectConnectGatewayAttachments](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_DescribeDirectConnectGatewayAttachments.html) | `dx-gateway/{directConnectGatewayId}`, or `dx-gateway/*` without one | The interfaces of every Region that use a gateway, always `attaching` |
| [CreateDirectConnectGateway](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_CreateDirectConnectGateway.html) | the new gateway | Stores a gateway in state `pending` |
| [DescribeDirectConnectGateways](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_DescribeDirectConnectGateways.html) | `dx-gateway/*` | Gateways, from every Region |
| [UpdateDirectConnectGateway](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_UpdateDirectConnectGateway.html) | the gateway | Changes its name |
| [DeleteDirectConnectGateway](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_DeleteDirectConnectGateway.html) | the gateway | [Refused](https://docs.aws.amazon.com/directconnect/latest/UserGuide/delete-direct-connect-gateway.html) while a virtual interface or an association uses the gateway. Its proposals go with it. A connection of [AWS Interconnect](aws-interconnect.md) does not stop the deletion and keeps the ID of the gateway |
| [CreateDirectConnectGatewayAssociation](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_CreateDirectConnectGatewayAssociation.html) | the gateway | Joins the gateway to a virtual private gateway or a transit gateway in any Region of the account; see [Associations](#associations-with-gateways-of-ec2) |
| [DescribeDirectConnectGatewayAssociations](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_DescribeDirectConnectGatewayAssociations.html) | `dx-gateway/{directConnectGatewayId}`, or `dx-gateway/*` without one | Needs at least one identifier |
| [UpdateDirectConnectGatewayAssociation](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_UpdateDirectConnectGatewayAssociation.html) | `*` (the reference lists none) | Adds and removes allowed prefixes |
| [DeleteDirectConnectGatewayAssociation](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_DeleteDirectConnectGatewayAssociation.html) | the gateway of the association | By `associationId`, or by `virtualGatewayId` and `directConnectGatewayId` |
| [CreateDirectConnectGatewayAssociationProposal](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_CreateDirectConnectGatewayAssociationProposal.html) | the gateway | Asks for an association, or for other prefixes of the one that exists |
| [DescribeDirectConnectGatewayAssociationProposals](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_DescribeDirectConnectGatewayAssociationProposals.html) | `dx-gateway/{directConnectGatewayId}`, or `dx-gateway/*` without one | Proposals, from every Region |
| [AcceptDirectConnectGatewayAssociationProposal](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_AcceptDirectConnectGatewayAssociationProposal.html) | the gateway | Makes the association, or replaces its prefixes, with the prefixes of the proposal or of `overrideAllowedPrefixesToDirectConnectGateway` |
| [DeleteDirectConnectGatewayAssociationProposal](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_DeleteDirectConnectGatewayAssociationProposal.html) | `*` (the reference lists none) | [Only while it is `requested`](https://docs.aws.amazon.com/directconnect/latest/UserGuide/multi-account-tgw-delete-proposal.html) |
| [TagResource](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_TagResource.html) | the resource | Connections, virtual interfaces and gateways |
| [UntagResource](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_UntagResource.html) | the resource | The same resources |

Connections and virtual interfaces belong to the Region of the request, and their ARNs name it. Gateways, associations and proposals belong to the account and are visible from every Region. The reference lists no dependent EC2 action for the association operations, so none is needed.

## Rules

- A connection has a `bandwidth` of 1Gbps, 10Gbps, 100Gbps or 400Gbps ([dedicated connections](https://docs.aws.amazon.com/directconnect/latest/UserGuide/dedicated_connection.html)). `location` and `providerName` are stored as given: AWS's list of locations is not available here, so a wrong code is not noticed. The simulator keeps at most 10 connections per Region; the AWS quota is 10 per location and Region.
- A virtual interface names an existing connection of its Region and an existing Direct Connect gateway. The simulator accepts a `requested` connection, because no connection can go further. `location` and `amazonSideAsn` come from the connection and the gateway.
- The [prerequisites for virtual interfaces](https://docs.aws.amazon.com/directconnect/latest/UserGuide/WorkingWithVirtualInterfaces.html) apply: `vlan` is 1 to 4094 and unique on the connection, the interface's ASN differs from the gateway's, `mtu` is 1500 or 8500, and both peer addresses are IPv4 addresses of one subnet with the same mask. Peer subnets on one connection must not overlap; AWS documents this for AssociateVirtualInterface, and the simulator applies it to creation too.
- `asnLong` is used when both `asn` and `asnLong` are sent. Responses carry both, and `asn` is 0 when the number does not fit, as the [API reference](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_DescribeVirtualInterfaces.html) states.
- The [quotas](https://docs.aws.amazon.com/directconnect/latest/UserGuide/limits.html) are 50 private, 4 transit and 51 virtual interfaces in total per connection, and 30 per gateway. The simulator also keeps at most 100 interfaces per Region.

## Associations with gateways of EC2

An association records which [virtual private gateways](aws-vpn.md) or [transit gateways](aws-transit-gateway.md) a Direct Connect gateway would serve. **It moves nothing**: `associated` would mean "ready to pass traffic", so the state stays `associating`. These rules are checked when an association is made, when a proposal is accepted and when prefixes change:

- One Direct Connect gateway takes [either virtual private gateways or transit gateways](https://docs.aws.amazon.com/directconnect/latest/UserGuide/direct-connect-transit-gateways.html), and no transit gateway while a private virtual interface uses it. A private virtual interface is refused in turn while a transit gateway is associated.
- A [virtual private gateway](https://docs.aws.amazon.com/directconnect/latest/UserGuide/virtualgateways.html) must be attached to a VPC and joins one Direct Connect gateway. The VPCs of one Direct Connect gateway must not overlap, also when [a block is added](ec2-vpc-addresses.md#ipv4-blocks) to one. `DetachVpnGateway` ends the association too, so a virtual private gateway is detached before it is deleted, as before.
- A transit gateway needs an ASN [other than that of the Direct Connect gateway](https://aws.amazon.com/transit-gateway/faqs/); both default to 64512. Transit gateways of different Regions need different ASNs, which the user guide asks for without naming an error.
- [Allowed prefixes](https://docs.aws.amazon.com/directconnect/latest/UserGuide/allowed-to-prefixes.html) are IPv4 blocks or IPv6 blocks of /64 or shorter. An association with a transit gateway needs at least one; a proposal may leave them out, and then the acceptance must send `overrideAllowedPrefixesToDirectConnectGateway`. Those of two transit gateways on one Direct Connect gateway must not overlap. For a virtual private gateway they are a filter; without any in the request the simulator stores the IPv4 blocks that the VPC has when the association is made, a default that the API reference does not state. A [block added later](ec2-vpc-addresses.md#ipv4-blocks) is allowed once `UpdateDirectConnectGatewayAssociation` adds it. Adding a prefix that is there, or removing one that is not, is refused: this is a rule of the simulator, so that no answer reports a change that did not happen.
- The [quotas](https://docs.aws.amazon.com/directconnect/latest/UserGuide/limits.html) are 20 virtual private gateways or 6 transit gateways per Direct Connect gateway, 20 Direct Connect gateways per transit gateway and 200 prefixes from a transit gateway to on premises. The simulator applies the limit of 200 prefixes to virtual private gateways too, and keeps at most 100 associations and 100 proposals.

EC2 shows a transit gateway's association as an attachment of type `direct-connect-gateway` in state `pending`: see [AWS Transit Gateway](aws-transit-gateway.md#the-attachment-of-a-direct-connect-gateway). [`GET /_ec2/route`](aws-transit-gateway.md#where-an-address-is-sent) never sends an address over Direct Connect and says so.

A proposal is meant for a gateway "[owned by any AWS account](https://docs.aws.amazon.com/directconnect/latest/UserGuide/direct-connect-transit-gateways.html)". A team has one account, which can propose to itself and accept; another account ID is refused.

## Refused or left out

- `virtualGatewayId` of a private virtual interface is refused: associate the virtual private gateway with a Direct Connect gateway and use that. [DescribeVirtualGateways](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_DescribeVirtualGateways.html) answers HTTP 501; use the EC2 operation `DescribeVpnGateways`.
- Associations with an AWS Cloud WAN core network, and tags on associations and proposals, which have no ARN in the service authorization reference.
- `authKey` is refused, and no key is generated: no BGP session exists, and a key would be a stored secret. `bgpPeers` and `customerRouterConfig` are not returned.
- Peer addresses that the request leaves out stay absent; the simulator allocates none.
- `lagId`, `requestMACSec` true and `encryptionMode` are refused. Responses leave out the device, MACsec, jumbo frame and redundancy members, which describe hardware.
- Public and allocated virtual interfaces, BGP peers, link aggregation groups, interconnects, hosted connections, locations, letters of authorization, router configuration, failover tests and DescribeTags answer HTTP 501.

Refusals answer HTTP 400 `DirectConnectClientException`, the only client error the model has for them.

## Console

In **AWS service catalog**, select **AWS Direct Connect**. The generic page lists, creates, edits, tags and deletes connections, virtual interfaces and gateways. It cannot list all associations, because the AWS operation needs an identifier; use an SDK or the API reference page for associations and proposals. Its create form for virtual interfaces makes private ones; create a transit interface and move an interface with an SDK or the API reference page.

`test/e2e/catalog_fixtures/directconnect.json` runs every operation with boto3 under `test/e2e/aws_catalog_fixtures.py`, including a restart and a second team.
