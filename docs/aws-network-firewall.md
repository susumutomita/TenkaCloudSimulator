# AWS Network Firewall

The simulator stores AWS Network Firewall firewalls, firewall policies, rule groups and TLS inspection configurations of the local account in the team's SQLite database, per Region. Operation names, members, enumerations and errors come from the pinned botocore 1.41.6 model (`network-firewall` 2020-11-12). Each AWS rule below links to the official page that was read; rules the simulator chose itself are marked as simulator choices.

**No traffic is inspected.** The simulator has no firewall endpoint, VPC route table integration or packet path, so no rule is evaluated on any traffic and no packet is filtered, decrypted or logged. The bounded rule enforcement on a local traffic path that issue #263 names is therefore not implemented: Network Firewall has no API operation that accepts traffic, and the simulator's catalog has no data path a firewall could sit on. Firewalls report the status `PROVISIONING` for that reason.

## What is stored

| Resource | Operations | Local behaviour |
| --- | --- | --- |
| Firewalls | CreateFirewall, DescribeFirewall, ListFirewalls, DeleteFirewall, AssociateFirewallPolicy, AssociateSubnets, DisassociateSubnets, UpdateFirewallDescription, UpdateFirewallDeleteProtection, UpdateSubnetChangeProtection, UpdateFirewallPolicyChangeProtection | Native handlers. ARN `arn:aws:network-firewall:<region>:<account>:firewall/<name>`, names unique per Region. A VPC firewall only: `VpcId` and at least one subnet mapping are required, and `TransitGatewayId`, `AvailabilityZoneMappings` and a non-empty `EnabledAnalysisTypes` are refused with InvalidRequestException. Subnet IDs must match `subnet-[0-9a-f]+` (the official `AzSubnet` pattern, applied to `SubnetMapping.SubnetId` as a simulator choice) and appear once; the VPC and subnets are not looked up, so the rule that each subnet belongs to a different Availability Zone ([CreateFirewall](https://docs.aws.amazon.com/network-firewall/latest/APIReference/API_CreateFirewall.html)) is not checked. A firewall keeps at least one subnet (simulator choice; delete the firewall instead). |
| Firewall policies | Create, Describe, List, Update, Delete | Generic catalog rows. `NumberOfAssociations` is the number of firewalls in the Region that use the policy, evaluated on read by DescribeFirewallPolicy and UpdateFirewallPolicy. DeleteFirewallPolicy refuses a policy a firewall uses with InvalidOperationException ("you might have tried to delete a rule group or firewall policy that's in use", [DeleteFirewallPolicy](https://docs.aws.amazon.com/network-firewall/latest/APIReference/API_DeleteFirewallPolicy.html)). |
| Rule groups, TLS inspection configurations | Create, Describe, List, Update, Delete | Unchanged by this release: stored configuration whose Suricata rules are never parsed or evaluated. |
| Tags | TagResource, UntagResource, ListTagsForResource | Work on firewall, policy, rule group and TLS inspection configuration ARNs. |

### Firewall status

Every firewall reports `FirewallStatus` `{Status: PROVISIONING, ConfigurationSyncStateSummary: PENDING}` without `SyncStates`, because no firewall endpoint is ever created; `DeleteFirewall` answers with `Status` `DELETING` and removes the firewall at once. `NumberOfAssociations` of a firewall counts VPC endpoint associations, which are not implemented, so it is 0. `EncryptionConfiguration` is returned as given, or as `{Type: AWS_OWNED_KMS_KEY}` when it was omitted, since data "is encrypted by default with an Amazon Web Services owned key" (model documentation of `EncryptionConfiguration`); a `CUSTOMER_KMS` configuration needs a `KeyId`, which is stored without resolving the key.

### Protections

The [CreateFirewall](https://docs.aws.amazon.com/network-firewall/latest/APIReference/API_CreateFirewall.html) reference says for `DeleteProtection`, `SubnetChangeProtection` and `FirewallPolicyChangeProtection`: "When you create a firewall, the operation initializes this flag to TRUE." The simulator sets each to TRUE when it is omitted. While a flag is TRUE, DeleteFirewall, AssociateSubnets and DisassociateSubnets, or AssociateFirewallPolicy answer InvalidOperationException and change nothing. The API reference pages of those operations name no specific error for a protected firewall; InvalidOperationException ("The operation failed because it's not valid") is the simulator's reading. `AvailabilityZoneChangeProtection` applies to transit gateway-attached firewalls only and is stored and returned as given.

### Tokens, lookup and paging

Firewall operations take `FirewallName`, `FirewallArn` or both; both must name the same firewall, otherwise InvalidRequestException (simulator choice). An ARN of another Region or account answers ResourceNotFoundException and nothing is read or changed. `UpdateToken` is optional, as documented: when supplied it must equal the current token (InvalidTokenException), and every successful change issues a new token. UpdateFirewallDescription without `Description` removes the description ("If you omit this setting, Network Firewall removes the description").

ListFirewalls filters by `VpcIds`, accepts `MaxResults` 1 to 100 ([ListFirewalls](https://docs.aws.amazon.com/network-firewall/latest/APIReference/API_ListFirewalls.html)) and returns every firewall when `MaxResults` is omitted (the reference states no default). A `NextToken` is bound to the Region and the `VpcIds` filter; another token answers InvalidRequestException.

## Quotas

From [Network Firewall quotas](https://docs.aws.amazon.com/network-firewall/latest/developerguide/quotas.html): 5 firewalls per account per Region (LimitExceededException, counted inside the write transaction). The earlier limits of 20 firewall policies and 20 TLS inspection configurations per Region match the quotas page; the limit of 50 rule groups per Region counts both types together, below the documented 50 stateful and 50 stateless rule groups. The fixed quota of 1,000 firewalls per firewall policy cannot be reached under the firewall quota.

## Authorization and errors

Each firewall operation evaluates `network-firewall:<Operation>` on the firewall ARN before anything is read, as the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/network-firewall/network-firewall.json) lists the Firewall resource for it. CreateFirewall and AssociateFirewallPolicy are also evaluated on the firewall policy ARN, which the reference lists as their second resource; ListFirewalls is evaluated on `*`. The reference lists no dependent actions for these operations. A denied request answers AccessDeniedException with HTTP 403, as the [common errors](https://docs.aws.amazon.com/network-firewall/latest/APIReference/CommonErrors.html) page documents, whether or not the firewall exists. A refused or failed request changes nothing.

Not implemented, HTTP 501 UnknownOperationException: DescribeFirewallMetadata, UpdateFirewallEncryptionConfiguration, UpdateFirewallAnalysisSettings, AssociateAvailabilityZones, DisassociateAvailabilityZones, UpdateAvailabilityZoneChangeProtection, the transit gateway attachment operations, VPC endpoint associations, proxies, resource policies, logging configuration, analysis reports and flow operations (StartFlowCapture, StartFlowFlush, DescribeFlowOperation, ListFlowOperations, ListFlowOperationResults).

## Console and tests

In **AWS service catalog**, select **AWS Network Firewall**. The **Firewalls** panel lists the firewalls of the selected Region, following every NextToken, shows the selected firewall's details, turns delete protection on and off, deletes an unprotected firewall and creates a firewall from a listed policy. Selecting another firewall aborts the previous detail load, and a list, detail or change failure is reported under its own name.

`internal/aws/catalog/network_firewall_test.go` covers the wire shapes, refusals without side effects, the quota, Region isolation, IAM allow, explicit deny and implicit deny, paging tokens, a restart, a policy row stored by the previous release, concurrent updates and the 501 operations. `test/e2e/catalog_fixtures/network-firewall.json` runs under `test/e2e/aws_catalog_fixtures.py`. `test/e2e/network_firewall_firewalls.py` drives the firewall workflow with boto3 against the built binary, including a restart; no CI step runs it, so it is run by hand. The finite model `formal/NetworkFirewallFirewalls.tla` checks policy integrity, the quota, the refusal frame, the three protections and their defaults, the read-time association count and peer Region isolation; it is not a proof of the implementation and models no packet path.
