# Regional VPC console pages

Open **VPC** in the simulator console and use the sidebar to reach **Subnets**,
**Route tables**, **Internet gateways**, **Network ACLs**, and **Security groups**.
The separate pages need an ordinary signed-in local console session with the
corresponding EC2 Query operations advertised. The current exercise identity
still needs the server's IAM permission for each actual resource and operation.

| Page | Saved configuration in this simulator |
| --- | --- |
| VPCs | [Native IPv4 VPCs and the limited CloudFormation option](ec2-read-discovery.md#console-vpc-and-one-subnet). Select a VPC to view [DNS settings](ec2-vpc-dns-attributes.md), open its [read-only Resource map](#read-only-resource-map), or [delete it with its components](#delete-a-vpc-with-its-components). |
| Subnets | [Regional inventory, native IPv4 creation, and verified implicit or explicit route-table association](ec2-native-subnet.md). On eligible native subnets, use Actions to [change the saved network ACL](ec2-detached-network-acls.md#change-a-subnets-saved-network-acl). |
| Route tables | Tags, saved IPv4 routes, and subnet associations. Native operations are available where backed by the [route table](ec2-read-discovery.md#route-table-readback) and [route](ec2-native-default-route.md) APIs. [Tags on custom EC2-managed tables](ec2-read-discovery.md#native-route-table-tag-editing) can be edited; the main table keeps no tags. |
| Internet gateways | [Regional inventory, detached creation/deletion, VPC attachment/detachment, and tags](ec2-internet-gateways.md#console-and-reference). Select a row and use **Actions**, as in the AWS console. CloudFormation-owned gateways remain read-only here. |
| Network ACLs | [Stored ACLs, IPv4 and IPv6 rules and associations](ec2-detached-network-acls.md). Rules are editable only while a custom ACL is detached. This does not filter traffic. |
| Security groups | Select a VPC to see stored groups. [Native detached groups](ec2-read-discovery.md#security-group-readback) and [their rules](ec2-vpc-security-group-rules.md) can be managed where advertised, including [their tags](ec2-read-discovery.md#native-security-group-tag-editing); CloudFormation groups are read-only here. |

The links use the selected region. A resolved subnet can link to its actual
route table and VPC. Route-table references only appear as links to destinations
available in this session. A security group is opened under its exact parent
VPC. Back and Forward revisit the prior address; Reload confirms the resource
from the API again. Changing region returns to the corresponding inventory,
without reusing another region's selection. After a confirmed mutation the
console can replace the address with the saved resource or, on deletion, the
remaining inventory. An unconfirmed write is not automatically replayed.

DNS resolution and DNS hostnames are separate saved VPC settings. **Edit VPC
settings** writes one attribute per request and reads it back. A previous
change can remain if a later request fails; the console shows the confirmed
state rather than retrying a write. A CloudFormation-owned VPC is read-only in
this pane. These settings do not run a DNS server or assign DNS names.

## Delete a VPC with its components

As in the [AWS VPC console](https://docs.aws.amazon.com/vpc/latest/userguide/delete-vpc.html#delete-vpc-console),
**Delete VPC** first lists what will be deleted with the selected EC2-managed
VPC and what you must delete yourself. It reads the VPC's subnets, route
tables, internet gateways, security groups, network ACLs, virtual private
gateways (`DescribeVpnGateways`), transit gateway attachments
(`DescribeTransitGatewayVpcAttachments`), VPC endpoints
(`DescribeVpcEndpoints`), NAT gateways (`DescribeNatGateways`), network interfaces
(`DescribeNetworkInterfaces`) and egress-only internet gateways
(`DescribeEgressOnlyInternetGateways`), and the region's load balancers.
Nothing is deleted while that review is loading or has failed.

| Listed for deletion, in this order | Delete yourself first |
| --- | --- |
| Saved routes, including those in the main route table | A load balancer that uses a subnet or security group of this VPC |
| Explicit subnet associations | An internet gateway attached to this VPC and managed by CloudFormation |
| Route tables other than the main route table | An attached [virtual private gateway](aws-vpn.md): detach it. A route table [associated with the internet gateway](ec2-native-default-route.md#routes-to-a-firewall-endpoint): disassociate it with the API |
| The attached EC2-managed internet gateway (detached, then deleted) | An attachment to a [transit gateway](aws-transit-gateway.md) |
| Security groups, network ACLs and subnets | A [VPC endpoint](aws-privatelink.md), a [NAT gateway or an egress-only internet gateway](ec2-vpc-gateways.md), or a [network interface](ec2-vpc-interfaces.md) |

The saved routes include IPv6 routes and those to other gateways, which
stay as `blackhole` after the gateway is detached or deleted. The main route table goes with
`DeleteVpc`. While anything is in the second column, or a list could not be read,
**Delete** stays disabled and **Check again** reads the VPC again. Without
permission for one of the operations named above, the review only warns
that it could not check them: if the VPC has one, the deletion stops at a security
group, a subnet or the VPC, after the resources before it are deleted.
The review does not list AWS Network Firewall: delete the firewalls of the VPC
first, or the deletion stops at the subnet of a firewall endpoint, after the
resources before it are deleted.
After you type `delete`, the console reads the VPC again.
If anything changed since the review, it deletes nothing and shows the new list.
Otherwise it calls the ordinary per-resource API for each listed item, reads it
back, and finally calls `DeleteVpc`. Each step uses your own IAM permission.

The deletion is not one transaction. Each phase reads its resources again and
stops if it finds one that was not reviewed, so a component created in another
session meanwhile is not deleted. On the first refusal or unconfirmed result the
console stops. It shows what it deleted, the step that stopped and a fresh review
of what remains; it never reports the VPC as deleted. `DeleteVpc` through an SDK
or the CLI still deletes only an empty VPC and refuses with `DependencyViolation`
otherwise.

An internet gateway is detached and then deleted. If the console stops at a
gateway after the detach took effect, the gateway is no longer attached to this
VPC, so the fresh review does not list it. The stop notice names that gateway,
whether or not the console could confirm the detach. Check it on the Internet
gateways page. The notice does not appear while the gateway is still attached or
when the gateway list could not be read.

The review needs every list above. Without one of them, for example in a session
that cannot list load balancers, the dialog says so and deletes only the VPC,
as before. An end-to-end check with a fresh simulator and Chromium is
[`test/console/ec2_vpc_delete_browser.cjs`](../test/console/ec2_vpc_delete_browser.cjs):

```sh
SIMULATOR_BINARY=dist/tenkacloud-simulator PLAYWRIGHT_MODULE=playwright \
  node test/console/ec2_vpc_delete_browser.cjs
```

## Read-only Resource map

In **VPCs**, select a VPC and choose **Resource map** (**リソースマップ**).
**Details** is the default tab and still contains DNS settings. The map
requires an ordinary signed-in local session, a VPC confirmed by
`DescribeVpcs` in the current region, and at least one supported map read
advertised in that session. It does not appear in a restricted handoff session.

- **Subnet to route table:** Shows the recorded explicit association where
  confirmed. Without one, it shows an implicit association only when the
  subnet and route-table inventories agree and the simulator confirms the
  native main table and its matching IPv4 `local` route. It does not infer a
  main table for a CloudFormation-owned VPC or a legacy VPC that lacks that
  record.
- **IPv4 route to internet gateway:** Shows a saved destination and its gateway
  only when the target is confirmed as attached to that same VPC. Detached
  gateways and gateways attached to another VPC are not displayed as targets.

The map independently reads `DescribeSubnets`, `DescribeRouteTables`, and
`DescribeInternetGateways` as available. It does not take an atomic snapshot
across those reads. A denied, unavailable, or inconsistent inventory is not
shown as empty. If only some routes can be matched, the map shows the
confirmed relationships and reports that others could not be confirmed.
Links appear only for destinations supported in the current session and do
not grant additional permissions.

Use **Refresh resource map** to request fresh data. Pending results are
discarded when you leave the tab or change the VPC or region. A save in
**Details**, such as a DNS update, prevents switching tabs until the
result has been read back or the attempt has ended. The map displays
saved simulator configuration only. It does not route traffic, verify
Internet access, or launch an EC2 instance.

AWS references: [route tables](https://docs.aws.amazon.com/vpc/latest/userguide/VPC_Route_Tables.html),
[internet gateways](https://docs.aws.amazon.com/vpc/latest/userguide/VPC_Internet_Gateway.html),
[network ACLs](https://docs.aws.amazon.com/vpc/latest/userguide/vpc-network-acls.html), and
[security groups](https://docs.aws.amazon.com/vpc/latest/userguide/vpc-security-groups.html).
The corresponding simulator settings do **not** forward packets, establish
Internet access, evaluate guest reachability, or turn a native subnet and
security group into an EC2 launch target.
