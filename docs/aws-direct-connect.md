# AWS Direct Connect

The simulator stores Direct Connect connections, private and transit virtual interfaces and Direct Connect gateways as control-plane records in the team's SQLite database. **No circuit exists**: there is no port, cross connect, router, BGP session, route or traffic. Every state stops where AWS would need the hardware.

| Resource | State | Leaves it |
| --- | --- | --- |
| Connection | `requested`, the documented initial state of a standard connection | Never, except by deletion |
| Virtual interface | `pending`, "from the time that it is created until the virtual interface is ready to forward traffic" | Never, except by deletion |
| Attachment of an interface to a gateway | `attaching`, the documented initial state | Never; it goes with the interface |
| Direct Connect gateway | `pending` | Never, except by deletion |

A delete removes the record at once and its response reports `deleted`. AWS keeps showing a deleted interface for 15 minutes; the simulator does not.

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
| [DeleteDirectConnectGateway](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_DeleteDirectConnectGateway.html) | the gateway | Refused while a virtual interface uses the gateway |
| [TagResource](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_TagResource.html) | the resource | Connections, virtual interfaces and gateways |
| [UntagResource](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_UntagResource.html) | the resource | The same resources |

Connections and virtual interfaces belong to the Region of the request, and their ARNs name it. Gateways belong to the account and are visible from every Region.

## Rules

- A connection has a `bandwidth` of 1Gbps, 10Gbps, 100Gbps or 400Gbps ([dedicated connections](https://docs.aws.amazon.com/directconnect/latest/UserGuide/dedicated_connection.html)). `location` and `providerName` are stored as given: AWS's list of locations is not available here, so a wrong code is not noticed. The simulator keeps at most 10 connections per Region; the AWS quota is 10 per location and Region.
- A virtual interface names an existing connection of its Region and an existing Direct Connect gateway. The simulator accepts a `requested` connection, because no connection can go further. `location` and `amazonSideAsn` come from the connection and the gateway.
- The [prerequisites for virtual interfaces](https://docs.aws.amazon.com/directconnect/latest/UserGuide/WorkingWithVirtualInterfaces.html) apply: `vlan` is 1 to 4094 and unique on the connection, the interface's ASN differs from the gateway's, `mtu` is 1500 or 8500, and both peer addresses are IPv4 addresses of one subnet with the same mask. Peer subnets on one connection must not overlap; AWS documents this for AssociateVirtualInterface, and the simulator applies it to creation too.
- `asnLong` is used when both `asn` and `asnLong` are sent. Responses carry both, and `asn` is 0 when the number does not fit, as the [API reference](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_DescribeVirtualInterfaces.html) states.
- The [quotas](https://docs.aws.amazon.com/directconnect/latest/UserGuide/limits.html) are 50 private, 4 transit and 51 virtual interfaces in total per connection, and 30 per gateway. The simulator also keeps at most 100 interfaces per Region.

## Refused or left out

- **Gateway associations.** [CreateDirectConnectGatewayAssociation](https://docs.aws.amazon.com/directconnect/latest/APIReference/API_CreateDirectConnectGatewayAssociation.html), its describe, update and delete operations and the association proposals answer HTTP 501 `UnknownOperationException`. An association joins a gateway to a virtual private gateway or a transit gateway, and the simulator's EC2 has neither, so every association would name something that does not exist. For the same reason `virtualGatewayId` of a private interface is refused.
- `authKey` is refused, and no key is generated: no BGP session exists, and a key would be a stored secret. `bgpPeers` and `customerRouterConfig` are not returned.
- Peer addresses that the request leaves out stay absent; the simulator allocates none.
- `lagId`, `requestMACSec` true and `encryptionMode` are refused. Responses leave out the device, MACsec, jumbo frame and redundancy members, which describe hardware.
- Public and allocated virtual interfaces, BGP peers, link aggregation groups, interconnects, hosted connections, locations, letters of authorization, router configuration, failover tests and DescribeTags answer HTTP 501.

Refusals answer HTTP 400 `DirectConnectClientException`, the only client error the model has for them.

## Console

In **AWS service catalog**, select **AWS Direct Connect**. The generic page lists, creates, edits, tags and deletes the three resources. Its create form for virtual interfaces makes private ones; create a transit interface and move an interface with an SDK or the API reference page.

`test/e2e/catalog_fixtures/directconnect.json` runs every operation with boto3 under `test/e2e/aws_catalog_fixtures.py`, including a restart and a second team.
