# AWS Shield

The simulator stores the AWS Shield Advanced subscription, protections, protection groups and response team settings of the local account `000000000000` in the team's SQLite database. The service is global: its state does not depend on the Region of a request and survives a restart. Thirty-one of the 36 operations of the pinned model (`shield` 2016-06-02, botocore 1.41.6) are bound. Nothing is inspected, mitigated, billed or sent: no traffic reaches a protected resource, no attack ever happens, and the Shield Response Team, e-mail addresses and phone numbers are never contacted.

| Data | Operations | Local state |
| --- | --- | --- |
| Subscription | CreateSubscription, DescribeSubscription, GetSubscriptionState, UpdateSubscription, DeleteSubscription | One subscription per account with a one-year commitment (31,536,000 seconds) and `AutoRenew` ENABLED. [CreateSubscription](https://docs.aws.amazon.com/waf/latest/DDOSAPIReference/API_CreateSubscription.html) |
| Protections | CreateProtection, DescribeProtection, ListProtections, DeleteProtection | One protection per protected resource. Needs an active subscription. |
| Protection groups | CreateProtectionGroup, DescribeProtectionGroup, ListProtectionGroups, UpdateProtectionGroup, DeleteProtectionGroup, ListResourcesInProtectionGroup | `ALL`, `BY_RESOURCE_TYPE` and `ARBITRARY` groups. Members are computed when read. |
| Attacks | ListAttacks, DescribeAttack, DescribeAttackStatistics | Always the answer for an account that was never attacked. |
| Response team access | AssociateDRTRole, DisassociateDRTRole, AssociateDRTLogBucket, DisassociateDRTLogBucket, DescribeDRTAccess | A stored role ARN and up to 10 stored bucket names. |
| Proactive engagement | AssociateProactiveEngagementDetails, EnableProactiveEngagement, DisableProactiveEngagement, UpdateEmergencyContactSettings, DescribeEmergencyContactSettings | Stored contacts and status. Nobody is contacted. |
| Tags | TagResource, UntagResource, ListTagsForResource | Work on protection and protection group ARNs, up to 50 tags per resource. |

Every operation is authorized as `shield:<Operation>` before any state is read. Protections and protection groups are authorized on their own ARNs (`arn:aws:shield::000000000000:protection/<id>` and `...:protection-group/<name>`); the other operations on `*`. A refused or failed call changes nothing.

## Subscription

`CreateSubscription` starts a term of one year on the engine clock. `DescribeSubscription` returns the term, `AutoRenew`, the per-type protection limits and the group limits. With `AutoRenew` ENABLED the subscription renews at the end of each term, so the term returned is the one that contains the present. `UpdateSubscription` changes `AutoRenew` only in the last 30 days of the term and answers `LockedSubscriptionException` earlier; a call without `AutoRenew` changes nothing. `DeleteSubscription` answers `LockedSubscriptionException` until the commitment has completed, which needs `AutoRenew` DISABLED and a term that has ended; it then removes the subscription with every protection, group, tag and setting. With `AutoRenew` DISABLED a subscription whose term has ended is INACTIVE, and `CreateSubscription` replaces it. [DeleteSubscription](https://docs.aws.amazon.com/waf/latest/DDOSAPIReference/API_DeleteSubscription.html) · [UpdateSubscription](https://docs.aws.amazon.com/waf/latest/DDOSAPIReference/API_UpdateSubscription.html)

The clock is the real time of the process, so a running simulator cannot complete the commitment: the lifecycle that deletes a subscription is tested against a settable engine clock only, not through an SDK script.

## Protections

`CreateProtection` checks the ARN against the simulator's own stores, for exactly these resource types:

| Type | Checked against |
| --- | --- |
| `CLOUDFRONT_DISTRIBUTION` | The distributions created through the simulator's CloudFront API. |
| `ROUTE_53_HOSTED_ZONE` | The hosted zones of the simulator's Route 53 API. |
| `APPLICATION_LOAD_BALANCER` | The load balancers of the simulator's Elastic Load Balancing API. |
| `GLOBAL_ACCELERATOR` | Standard accelerators of the simulator's Global Accelerator catalog. A custom routing accelerator is refused. |

A resource of one of these types that does not exist, an ARN of another account and an ARN of no documented format answer `InvalidResourceException`. Elastic IP allocations (`ELASTIC_IP_ALLOCATION`) and Classic Load Balancers (`CLASSIC_LOAD_BALANCER`) have no store in the simulator and are refused with `InvalidResourceException` too; so are Amazon EC2 instances and Network Load Balancers, which Shield protects only through an Elastic IP address. A resource that is already protected answers `ResourceAlreadyExistsException`. At most 1,000 protections exist per resource type, the documented default quota; one more answers `LimitsExceededException`. [AWS Shield quotas](https://docs.aws.amazon.com/general/latest/gr/shield.html)

`DescribeProtection` takes exactly one of `ProtectionId` and `ResourceArn`. `ListProtections` supports the documented `InclusionFilters` (`ResourceArns`, `ProtectionNames`, `ResourceTypes`, one value each, all of them must match) and pages of 20 (the documented default) up to the `MaxResults` sent; a `NextToken` is valid only for the request that produced it. Health check association and automatic application layer response are not bound, so `HealthCheckIds` is always empty and `ApplicationLayerAutomaticResponseConfiguration` is never returned.

## Protection groups

A group needs an active subscription. `Members` is allowed only with the `ARBITRARY` pattern and `ResourceType` only with `BY_RESOURCE_TYPE`, as documented. Members are ARNs in a documented resource format of this account, without repeats, at most 10,000. At most 100 groups exist, a simulator bound. Members are not required to be protected, and `DescribeProtectionGroup` returns the stored `Members`.

`ListResourcesInProtectionGroup` computes the members from the protections that exist when it is called: `ALL` lists every protected resource, `BY_RESOURCE_TYPE` those of the type, and `ARBITRARY` the stored `Members` that are currently protected. Deleting a protection therefore removes its resource from every group without touching the groups. `UpdateProtectionGroup` replaces `Aggregation`, `Pattern`, `ResourceType` and `Members` and keeps the tags.

## Attacks

`ListAttacks` always returns an empty `AttackSummaries`; a `StartTime` or `EndTime` whose `FromInclusive` is not before `ToExclusive`, and any `NextToken`, answer `InvalidParameterException`. `DescribeAttack` answers every ID with `AccessDeniedException`, the documented error for an attack that does not exist. `DescribeAttackStatistics` returns the documented range, from midnight UTC one year ago to midnight UTC today, and one data item with `AttackCount` 0 and no `AttackVolume`, which the model allows for a count of zero. [DescribeAttackStatistics](https://docs.aws.amazon.com/waf/latest/DDOSAPIReference/API_DescribeAttackStatistics.html)

## Response team access and proactive engagement

`AssociateDRTRole` stores one role ARN and replaces the previous one. `AssociateDRTLogBucket` needs an associated role (`NoAssociatedRoleException` otherwise) and stores up to 10 bucket names. Neither the role nor the buckets are resolved, assumed or read: the simulator does not check that they exist, that the managed policy is attached or that the Business or Enterprise Support plan exists. `AssociateProactiveEngagementDetails` needs at least one phone number in the contact list, stores the contacts (at most 10) and sets the status ENABLED. `EnableProactiveEngagement` and `DisableProactiveEngagement` change the status and answer `InvalidOperationException` when it would not change, or before the details were associated. `UpdateEmergencyContactSettings` replaces the contacts and needs a phone number while the status is ENABLED. The status never becomes PENDING.

## Refused operations

`AssociateHealthCheck`, `DisassociateHealthCheck`, `EnableApplicationLayerAutomaticResponse`, `UpdateApplicationLayerAutomaticResponse` and `DisableApplicationLayerAutomaticResponse` answer `UnknownOperationException` with HTTP 501. They depend on Route 53 health checks and AWS WAF web ACLs, which the simulator cannot verify for a protected resource.

## Not sourced

These decisions are not stated by the model or the pages read, and follow the closest documented behavior:

- Whether `CreateProtection` and the group, access and contact operations need an active subscription, and that they answer `ResourceNotFoundException` without one.
- Which error `DisassociateDRTRole`, `EnableProactiveEngagement` and `DisableProactiveEngagement` return when nothing would change (`InvalidOperationException`), and `DisassociateDRTLogBucket` for an unknown bucket (`ResourceNotFoundException`).
- That `DisassociateDRTRole` keeps the stored log buckets.
- The limit of 100 protection groups, the shared quota of 1,000 per resource type and its separate counting of Classic and Application Load Balancers (no Classic Load Balancer is ever protected here), and the type names in the `Limits` list.
- That `MaxResults` 0 is refused, and that `ListAttacks` refuses any `NextToken`.
- That `OptimisticLockException` is never returned: every write runs in one transaction.
- That the one data item of `DescribeAttackStatistics` covers the whole range.

## Console

The AWS Shield catalog page shows the subscription state and term, the attack count of the documented range, and every protection and protection group (it follows `NextToken` up to 50 pages and says when a list is truncated). A button creates the subscription when none is active.
