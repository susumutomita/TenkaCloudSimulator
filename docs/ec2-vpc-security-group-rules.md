# Security group rules

A rule of a security group that EC2 created is a record of its own, with an ID and tags,
beside the [group](ec2-read-discovery.md#security-group-readback). No rule of such a
group filters a packet: the simulator saves, checks and answers them. Every operation takes `DryRun` and
makes all checks in it. `CreateTags`, `DeleteTags` and `DescribeTags` work on
`sgr-` IDs, and the authorize operations take `TagSpecification.N`.

| Operation | IAM resources |
| --- | --- |
| [AuthorizeSecurityGroupIngress](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_AuthorizeSecurityGroupIngress.html), [AuthorizeSecurityGroupEgress](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_AuthorizeSecurityGroupEgress.html) | `security-group/<id>`; with tags also `ec2:CreateTags` on `security-group-rule/*` |
| [RevokeSecurityGroupIngress](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_RevokeSecurityGroupIngress.html), [RevokeSecurityGroupEgress](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_RevokeSecurityGroupEgress.html) | `security-group/<id>` |
| [ModifySecurityGroupRules](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ModifySecurityGroupRules.html) | `security-group/<id>`, each `security-group-rule/<id>` and each named `prefix-list/<id>` |
| [UpdateSecurityGroupRuleDescriptionsIngress](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_UpdateSecurityGroupRuleDescriptionsIngress.html), [UpdateSecurityGroupRuleDescriptionsEgress](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_UpdateSecurityGroupRuleDescriptionsEgress.html) | `security-group/<id>` |
| [DescribeSecurityGroupRules](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeSecurityGroupRules.html) | `*` |
| [GetManagedPrefixListAssociations](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_GetManagedPrefixListAssociations.html) | `prefix-list/<id>` |

`security-group/<id>` is decided with the tags of the group, so a policy can have a
condition on `aws:ResourceTag/<key>` or `ec2:ResourceTag/<key>`.

## What a rule allows

A request names the group by `GroupId` and gives `IpPermissions.N`. Each source of a
permission becomes one rule.

| Member | Values |
| --- | --- |
| `IpProtocol` | `tcp`, `udp`, `icmp`, `icmpv6`, `-1` for all, or a number from 0 to 255. `6`, `17`, `1` and `58` are answered by name. |
| `FromPort`, `ToPort` | 0 to 65535 for TCP and UDP, or the ICMP type and code from -1 to 255. `icmpv6` can leave them out. Other protocols have no port, and a port in the request is ignored, as in AWS. |
| `IpRanges.N.CidrIp`, `Ipv6Ranges.N.CidrIpv6` | A CIDR block without host bits. Any block is allowed, also outside the VPC. |
| `PrefixListIds.N.PrefixListId` | A [managed prefix list](ec2-vpc-configuration.md#managed-prefix-lists) of the Region. |
| `UserIdGroupPairs.N.GroupId` | A security group that EC2 created in the same VPC, the group itself included. |
| `Description` | At most 255 characters of the set that the API reference names. |

| Case | Answer |
| --- | --- |
| A rule that the group has, or the same rule twice in a request | `InvalidPermission.Duplicate` |
| Revoking a rule that the group does not have | `InvalidPermission.NotFound`; no rule of the request is removed |
| A source group of another VPC | `InvalidParameter` |
| More than [60 rules](https://docs.aws.amazon.com/vpc/latest/userguide/amazon-vpc-limits.html#vpc-limits-security-groups) in one direction and address family | `RulesPerSecurityGroupLimitExceeded` |
| Deleting a group that a rule of another group names, or a prefix list that a rule names | `DependencyViolation` |

A rule that names a group counts once in each address family. A rule that names a prefix
list counts as many as its `MaxEntries`, so `ModifyManagedPrefixList` is refused when a
greater `MaxEntries` would put a group over the quota. AWS can raise the quota, the
simulator cannot.

`ModifySecurityGroupRules` replaces everything that a rule allows, also its description;
its ID, direction and tags stay. `DescribeSecurityGroupRules` takes the filters
`group-id`, `security-group-rule-id`, `tag:<key>` and `tag-key`. `DescribeSecurityGroups`
answers the same rules with one permission for each protocol and port range.

## Differences from AWS

- A new group has no rule. AWS gives it an egress rule that allows all traffic, for IPv6
  also when the VPC has a block.
- `GroupName` and the flat members `CidrIp`, `IpProtocol`, `FromPort`, `ToPort` and
  `SourceSecurityGroupName` are refused; use `GroupId` and `IpPermissions`.
- A rule cannot name a group of a peered VPC or of another account, and no rule is stale.
- The groups of a CloudFormation stack take only one of these operations, see below.

## Groups of a CloudFormation stack

The ingress rules of these groups filter the connections to the virtual machine of the
stack. They have no IDs, and `DescribeSecurityGroupRules` does not list them.

`RevokeSecurityGroupIngress` with `IpPermissions` removes such rules, also while the
machine runs. After the answer no new connection to the machine uses them. The groups
of a load balancer [filter nothing](elb.md), so this closes no listener. The rest of
the stack stays as it is, and `DeleteStack` works as before. What is different from AWS:

- A connection that is open goes on until it ends, after 8 seconds at the latest. AWS
  tracks connections in the same way, but [ends at once those that it does not
  track](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/security-group-connection-tracking.html),
  such as those of a rule for `0.0.0.0/0` in a group that lets everything out.
- All other operations that change rules answer `UnsupportedOperation`, also
  `AuthorizeSecurityGroupIngress`: the machine gets its ports when it starts. So a
  rule that was removed comes back only with a new stack.
- So does the group of the [database of the stack](aws-rds.md#a-database-in-a-cloudformation-stack),
  which gets its rules when the machine starts.
- A request waits at most 10 seconds for a packet that the machine does not take, then
  fails and changes nothing.

## Console

A page of an EC2-managed security group, in **VPC → Security groups**, lists the rules of
both directions with their source and description, and adds and removes them. It reads the
state again after every change. The IDs and tags of the rules are on the page of the EC2
networking catalog.

## State of earlier versions

Earlier versions kept TCP rules of IPv4 blocks in a table without IDs. When this version
opens such a state file, it moves them once, in one transaction, gives each an ID and
drops the table. An older version that opens the file later sees no rules, so keep a copy
of the file if you may go back.
