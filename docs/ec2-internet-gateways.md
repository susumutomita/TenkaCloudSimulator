# Local EC2 Internet Gateway configuration

[EC2/VPC discovery](ec2-read-discovery.md) | [CFN/EC2 contract evidence](ec2-network-contracts.md)

The Internet gateways pane and the EC2 Query API manage **EC2-owned
configuration**. Create a detached gateway, attach it to one local EC2-managed
VPC in the same region, verify the configuration, and detach it before cleanup.
AWS separates the attachment, route and address steps in its [VPC workflow][aws-console].
Attaching a gateway does not create a route or provide public addresses,
guest instances or packet forwarding.

Use the authenticated local EC2 Query endpoint, `POST /` with
`Content-Type: application/x-www-form-urlencoded`, `X-Simulator-Service: ec2`,
the local `X-Simulator-Region` (default `us-east-1`) and `Version=2016-11-15`.
SDKs use the same endpoint, selected region and existing local access token;
dummy SDK signing credentials are not authentication.

| AWS operation | Supported local request | State and permissions |
| --- | --- | --- |
| [CreateInternetGateway][create] | Optional `TagSpecification.1.ResourceType=internet-gateway` with up to 50 contiguous, unique non-reserved tags. Keys fit in 1–128 UTF-8 bytes, values in 0–256 bytes, both valid XML text. | Creates one `igw-…` with an empty attachment set. `ec2:CreateInternetGateway` on local region's `internet-gateway/*` and its generated ARN; `ec2:CreateTags` on the same resources if tagged. No client token or replay; refresh before retrying a write whose outcome is unknown. |
| [DescribeInternetGateways][describe] | No selector (all), or up to eight unique, contiguous `InternetGatewayId.N` with exact lowercase 8- or 17-hex IDs, or an unfiltered page request (`MaxResults` / `NextToken`). | Requires `ec2:DescribeInternetGateways` on `*`. Returns saved native and CloudFormation gateways in the same region, ordered by ID. An explicit missing ID is `InvalidInternetGatewayID.NotFound`; other regions do not contribute rows. |
| [AttachInternetGateway][attach] | An exact `InternetGatewayId` and `VpcId`. | Both exact local endpoint ARNs require `ec2:AttachInternetGateway`. Creates one canonical native link and returns `return=true` only after durable readback. Both endpoints must be native and free; an occupied endpoint returns `Resource.AlreadyAssociated`. |
| [DetachInternetGateway][detach] | The exact attached `InternetGatewayId` and `VpcId`. | Both exact local endpoint ARNs require `ec2:DetachInternetGateway`. Removes only that native link in one transaction, preserving both parents. A detached gateway or wrong existing VPC returns `Gateway.NotAttached`; a referenced or inconsistent link is not cleared. |
| [DeleteInternetGateway][delete] | Exactly one `InternetGatewayId`. | Requires `ec2:DeleteInternetGateway` on the exact local gateway ARN. Deletes only a detached EC2-owned row; ownership, live references and row removal are checked in the same transaction. A stack-owned gateway must be removed through its stack, even while detached. |
| [CreateTags][create-tags] / [DeleteTags][delete-tags] | One `ResourceId.1` with an exact `igw-…` ID and one explicit `Tag.1.Key`. `CreateTags` needs `Tag.1.Value` (an explicit empty value is allowed). `DeleteTags` without a value removes the key; with a value, even empty, only an exact match. | Requires `ec2:CreateTags` or `ec2:DeleteTags` on the exact local gateway ARN. Changes one tag of one EC2-owned gateway, attached or detached, and returns `return=true`. Read the result with the exact-ID `DescribeInternetGateways`. See [Gateway tags](#gateway-tags). |

The regional read uses the typed stack claims, declarations and committed network
graph to verify CloudFormation and EC2-managed gateways and their links. There
is at most [one gateway per VPC][quotas] and one VPC per gateway. Both parent
deletions refuse a saved link; detach does not silently remove routes or
adopt stack records. Only EC2-network claims and declarations participate;
an independently named non-network resource such as an S3 bucket does not.
[Explicit native IPv4 routes](ec2-native-default-route.md) can reference an
attached native gateway. Delete these routes, and disassociate a
[route table of the gateway itself](ec2-native-default-route.md#routes-to-a-firewall-endpoint),
before detaching it; address
assignment remains unsupported. A configured link also makes that VPC ineligible for the optional
private PostgreSQL topology check; this is not a network reachability check. A saved attachment is
returned with its VPC ID and `state=available`: this reports the configuration,
not successful traffic. A mismatched row or relationship fails the read without
returning partial results, even when specific IDs were requested. The local
`simulatorManagedBy` XML extension is used by the console; official SDKs ignore
it. Each team uses its own simulator process, SQLite store and token authority.

On an unfiltered read, add `MaxResults=5..1000` to start paging. A local page
contains at most 100 records, even if a higher maximum is requested. Continue
with the opaque `NextToken` until the response omits `nextToken`. If you repeat
`MaxResults`, it must match the request that started the list. As in the
[AWS Query contract][pagination], IDs and paging cannot be combined. The
unpaginated and exact-ID calls remain available.

Each page requires the usual IAM grant and a verified local actor. Its token
is bound to the authenticated credential identity, selected exercise identity
and role, region, unfiltered selection, requested limit, validated snapshot
and page offset. A different active inventory projection, simulator restart,
or scope makes the token invalid. Snapshot identity is based on content, not
a mutation counter: the same validated content can be continued by the same
caller. Start again without the token after `InvalidNextToken`.
A token is not an access credential, and pages are not served from cached
snapshots.

`DryRun=true` on Attach or Detach is a permission check only: it returns
`DryRunOperation` if both exact IAM grants pass, otherwise `UnauthorizedOperation`;
it does not read or change the attachment. Other operations still support only
`DryRun=false`. Arbitrary filters are unsupported.
The shared 1,000 network-row bound includes attachment records and is not an AWS quota.
See [IAM action and resource scope][iam] and [AWS error names][errors] for the
source contract; the local policy subset does not implement AWS condition keys.
A stack's gateway and attachments are unchanged by native mutations.

## Gateway tags

`CreateTags` and `DeleteTags` follow the [native VPC tag](ec2-read-discovery.md#native-vpc-tag-editing)
and [native subnet tag](ec2-native-subnet.md#native-subnet-tag-editing) rules:
`Name` is an ordinary case-sensitive key, the local limit is 50 tags per
gateway, keys are 1–128 UTF-8 bytes and values at most 256 bytes of valid XML
text, and reserved case-insensitive `aws:` keys, additional tags or resource
IDs, and `DryRun=true` are refused. A missing or malformed ID returns
`InvalidInternetGatewayID.NotFound` or `InvalidInternetGatewayID.Malformed`; a
gateway in another region is not found. A CloudFormation-owned gateway
returns `UnsupportedOperation`: change its tags through its stack.

The tags live in the saved gateway row. A tag change does not touch the
attachment row, its VPC, routes, or the gateway's revision, and the gateway
keeps its attachment and ownership after a restart. Deleting the gateway
removes its tags after the usual detach and dependency checks. If an
acknowledged write cannot be confirmed, read the exact ID again instead of
repeating the write.

## Console and reference

In an ordinary signed-in **VPC** console, open **Internet gateways** in the
navigation. As in the [AWS console][aws-delete], select a gateway in the list
and choose **Actions**: **Attach to VPC**, **Detach from VPC**, **Manage tags**
or **Delete internet gateway**. An unavailable action states why, for example
that an attached gateway must be detached before it is deleted. **Manage tags**
opens the gateway's details, where **Tags** adds, edits or deletes one tag at a
time. Like the VPC tag editor, it checks the exact gateway and its attachment
before and after each native request, deletes only the value shown, and reports
a change only after readback. The gateway list is then read again, so a new
`Name` appears in it. The gateway ID never changes. The details page offers
the same attach, detach and delete steps and, for an attached gateway, the
reminder to detach before deleting. CloudFormation rows are read-only.

The older **Internet gateways** pane below the VPC panel remains: create a
detached gateway with an optional Name tag, select an EC2-managed row and enter
an EC2 VPC ID from **Your VPCs** to attach, confirm the displayed VPC ID to
detach, or confirm a detached gateway's ID to delete it. Neither view appears
in an instance-scoped handoff. Each view
uses the active region and exercise identity and assembles all bounded pages
before showing the regional list. The maximum encoded 100-row page stays
below the unchanged 16 MiB per-response console bound, including XML escaping
of all 50 allowed tags per gateway. The console first reads the exact gateway ID
after Create, Attach or Detach; after every write it also verifies the expected
state or absence in a complete fresh list before showing success. An unconfirmed
result requires refresh, not automatic retry. An empty continuation is an
incomplete list, and replaced in-flight pages cannot update the current view.

The shared reference includes the **EC2 DescribeInternetGateways** preset.
Its `MaxResults=100` example reads the first page, using the EC2 routing
headers above; use the returned `nextToken` in `NextToken` to continue. The
reference does not add mutation examples. The optional
acceptance uses the existing pinned SDK and a separate JSDOM console run:

```sh
make build
SIMULATOR_BINARY="$PWD/dist/tenkacloud-simulator" python3 test/console/ec2_internet_gateway_sdk.py
SIMULATOR_BINARY="$PWD/dist/tenkacloud-simulator" JSDOM_MODULE=/path/to/jsdom \
  python3 test/console/ec2_internet_gateway_sdk.py --console
SIMULATOR_BINARY="$PWD/dist/tenkacloud-simulator" JSDOM_MODULE=/path/to/jsdom \
  python3 test/console/ec2_internet_gateway_sdk.py --paged-console
SIMULATOR_BINARY="$PWD/dist/tenkacloud-simulator" PLAYWRIGHT_MODULE=playwright \
  node test/console/ec2_internet_gateway_actions_browser.cjs
```

The last command drives the **Actions** menu and the tag editor in Chromium at
1440 and 390 pixels wide, in English and Japanese. Together they prove a local
configuration lifecycle and its readback, not a real cloud, guest or packet path.

[aws-console]: https://docs.aws.amazon.com/vpc/latest/userguide/working-with-igw.html
[aws-delete]: https://docs.aws.amazon.com/vpc/latest/userguide/delete-igw.html
[create-tags]: https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateTags.html
[delete-tags]: https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteTags.html
[create]: https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateInternetGateway.html
[describe]: https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeInternetGateways.html
[attach]: https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_AttachInternetGateway.html
[detach]: https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DetachInternetGateway.html
[delete]: https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteInternetGateway.html
[quotas]: https://docs.aws.amazon.com/vpc/latest/userguide/amazon-vpc-limits.html
[iam]: https://docs.aws.amazon.com/service-authorization/latest/reference/list_ec2.html
[pagination]: https://docs.aws.amazon.com/ec2/latest/devguide/Query-Requests.html#Pagination
[errors]: https://docs.aws.amazon.com/ec2/latest/devguide/errors-overview.html
