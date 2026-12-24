# VPC configuration: managed prefix lists

These EC2 Query operations store configuration beside the
[VPCs](ec2-read-discovery.md#native-vpc-lifecycle) and [subnets](ec2-vpc-addresses.md)
of a team, in its state file. No packet path of the simulator reads it. Every
operation takes `DryRun`, a create operation takes `TagSpecification.N`, and
`CreateTags`, `DeleteTags` and `DescribeTags` work on every kind here.

The console has no page for these resources; the page of the EC2 networking catalog
lists them.

## Managed prefix lists

| Operation | IAM resource |
| --- | --- |
| [CreateManagedPrefixList](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateManagedPrefixList.html), [ModifyManagedPrefixList](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ModifyManagedPrefixList.html), [RestoreManagedPrefixListVersion](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_RestoreManagedPrefixListVersion.html), [DeleteManagedPrefixList](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteManagedPrefixList.html), [GetManagedPrefixListEntries](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_GetManagedPrefixListEntries.html) | `prefix-list/<id>` |
| [DescribeManagedPrefixLists](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeManagedPrefixLists.html) | `*` |

A list holds IPv4 or IPv6 blocks. As the
[user guide](https://docs.aws.amazon.com/vpc/latest/userguide/work-with-cust-managed-prefix-lists.html)
says, a change of the entries makes a new version, and a change of the name or of
`MaxEntries` does not. The entries and `MaxEntries` cannot change in one request.
`RestoreManagedPrefixListVersion` makes a new version with the entries of an earlier
one. A Region has [at most 100 lists](https://docs.aws.amazon.com/vpc/latest/userguide/amazon-vpc-limits.html),
a list at most 1,000 entries and 1,000 versions; the oldest version is dropped.

`DescribeManagedPrefixLists` takes `PrefixListId.N` and the filters `owner-id`,
`prefix-list-id`, `prefix-list-name`, `tag:<key>` and `tag-key`.
`GetManagedPrefixListEntries` takes `TargetVersion`.

The EC2 list of error codes names no code for some cases, so these are choices of the
simulator:

- A `CurrentVersion` that is not the current version answers `IncorrectState`.
- Adding an entry that the list has, removing one that it does not have, more entries
  than `MaxEntries` and a CIDR block with host bits answer `InvalidParameterValue`.

A change is complete when it is answered, so the states `create-in-progress`,
`modify-in-progress`, `restore-in-progress` and `delete-in-progress` never appear.
There are no AWS-managed prefix lists, no list of another account and no IPAM resolver.
