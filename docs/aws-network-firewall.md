# AWS Network Firewall

The simulator stores AWS Network Firewall firewalls, firewall policies, rule groups and TLS inspection configurations of the local account in the team's SQLite database, per Region. Operation names, members, enumerations and errors come from the pinned botocore 1.41.6 model (`network-firewall` 2020-11-12). Each AWS rule below links to the official page that was read; rules the simulator chose itself are marked as simulator choices.

**A firewall filters one local traffic path: a request from the internet to an internet-facing load balancer**, when the route tables of the VPC send it to a firewall endpoint. A dropped request never reaches the target. [Filter requests to a load balancer](#filter-requests-to-a-load-balancer) shows the setup. Nothing else that the simulator moves passes a firewall, because nothing else has an address in a subnet and follows a VPC route table: see [what is not filtered](#what-is-not-filtered). For any other connection you can [ask what a stored policy would decide](#evaluate-a-connection), which stops nothing.

## What is stored

| Resource | Operations | Local behaviour |
| --- | --- | --- |
| Firewalls | CreateFirewall, DescribeFirewall, ListFirewalls, DeleteFirewall, AssociateFirewallPolicy, AssociateSubnets, DisassociateSubnets, UpdateFirewallDescription, UpdateFirewallDeleteProtection, UpdateSubnetChangeProtection, UpdateFirewallPolicyChangeProtection | Native handlers. ARN `arn:aws:network-firewall:<region>:<account>:firewall/<name>`, names unique per Region. A VPC firewall only: `VpcId` and at least one subnet mapping are required, and `TransitGatewayId`, `AvailabilityZoneMappings` and a non-empty `EnabledAnalysisTypes` are refused with InvalidRequestException. Subnet IDs must match `subnet-[0-9a-f]+` (the official `AzSubnet` pattern, applied to `SubnetMapping.SubnetId` as a simulator choice) and appear once; a VPC or subnet that the simulator does not hold is accepted and gets no [endpoint](#firewall-status). The rule that each subnet belongs to a different Availability Zone ([CreateFirewall](https://docs.aws.amazon.com/network-firewall/latest/APIReference/API_CreateFirewall.html)) is not checked: only the first subnet of a zone gets an endpoint. A firewall keeps at least one subnet (simulator choice; delete the firewall instead). |
| Firewall policies | Create, Describe, List, Update, Delete | Generic catalog rows. `NumberOfAssociations` is the number of firewalls in the Region that use the policy, evaluated on read by DescribeFirewallPolicy and UpdateFirewallPolicy. DeleteFirewallPolicy refuses a policy a firewall uses with InvalidOperationException ("you might have tried to delete a rule group or firewall policy that's in use", [DeleteFirewallPolicy](https://docs.aws.amazon.com/network-firewall/latest/APIReference/API_DeleteFirewallPolicy.html)). |
| Rule groups, TLS inspection configurations | Create, Describe, List, Update, Delete | Generic catalog rows. Suricata compatible rules are stored without being parsed; the evaluation below reads them. |
| Logging | DescribeLoggingConfiguration, UpdateLoggingConfiguration | One destination: the log type `ALERT` to a CloudWatch Logs log group of the simulator. See [Alert log](#alert-log). |
| Tags | TagResource, UntagResource, ListTagsForResource | Work on firewall, policy, rule group and TLS inspection configuration ARNs. Tag keys starting with `aws:` in any letter case are refused with InvalidRequestException on TagResource and on every create, because the tagging page of the Network Firewall Developer Guide says "The aws: prefix is prohibited for tags; it's reserved for AWS use." |

### Firewall status

Each subnet mapping gets a firewall endpoint, `vpce-` and 17 hex digits, if the subnet is an EC2 subnet of the simulator in the firewall's VPC. CreateFirewall answers `PROVISIONING` as AWS does, and DescribeFirewall then reports what works:

| `Status`, `ConfigurationSyncStateSummary` | When | `SyncStates` |
| --- | --- | --- |
| `READY`, `IN_SYNC` | Every subnet has an endpoint and the simulator can evaluate the policy. | `SyncStates[<zone>].Attachment.EndpointId` is the [ID for the route tables](https://docs.aws.amazon.com/network-firewall/latest/developerguide/firewall-high-level-steps.html), with `Status` `READY`. |
| `PROVISIONING`, `PENDING` | The policy has a rule that the simulator does not evaluate. | `Attachment.Status` is `ERROR` with a `StatusMessage`. Routes can name the endpoint, but requests through it answer 501. |
| `PROVISIONING`, `PENDING` | A subnet has no endpoint: it is unknown, in another VPC, in a zone that already has one, or mapped with `IPAddressType` `IPV6`. | Only the endpoints that exist. |

An endpoint keeps its ID while its subnet stays associated, and EC2 DeleteSubnet refuses the subnet with `DependencyViolation` until the firewall or the association is removed. A firewall of an earlier version of the simulator gets its endpoints with its next change. The endpoints are not in EC2 DescribeVpcEndpoints. `DeleteFirewall` answers with `Status` `DELETING` and removes the firewall and its endpoints at once; routes to them become `blackhole`.

`NumberOfAssociations` of a firewall counts VPC endpoint associations, which are not implemented, so it is 0. `EncryptionConfiguration` is returned as given, or as `{Type: AWS_OWNED_KMS_KEY}` when it was omitted, since data "is encrypted by default with an Amazon Web Services owned key" (model documentation of `EncryptionConfiguration`); a `CUSTOMER_KMS` configuration needs a `KeyId`, which is stored without resolving the key.

### Protections

The [CreateFirewall](https://docs.aws.amazon.com/network-firewall/latest/APIReference/API_CreateFirewall.html) reference says for `DeleteProtection`, `SubnetChangeProtection` and `FirewallPolicyChangeProtection`: "When you create a firewall, the operation initializes this flag to TRUE." The simulator sets each to TRUE when it is omitted. While a flag is TRUE, DeleteFirewall, AssociateSubnets and DisassociateSubnets, or AssociateFirewallPolicy answer InvalidOperationException and change nothing. The API reference pages of those operations name no specific error for a protected firewall; InvalidOperationException ("The operation failed because it's not valid") is the simulator's reading. `AvailabilityZoneChangeProtection` applies to transit gateway-attached firewalls only and is stored and returned as given.

### Tokens, lookup and paging

Firewall operations take `FirewallName`, `FirewallArn` or both; both must name the same firewall, otherwise InvalidRequestException (simulator choice). An ARN of another Region or account answers ResourceNotFoundException and nothing is read or changed. `UpdateToken` is optional, as documented: when supplied it must equal the current token (InvalidTokenException), and every successful change issues a new token. UpdateFirewallDescription without `Description` removes the description ("If you omit this setting, Network Firewall removes the description").

ListFirewalls filters by `VpcIds`, accepts `MaxResults` 1 to 100 ([ListFirewalls](https://docs.aws.amazon.com/network-firewall/latest/APIReference/API_ListFirewalls.html)) and returns every firewall when `MaxResults` is omitted (the reference states no default). A `NextToken` is bound to the Region and the `VpcIds` filter; another token answers InvalidRequestException.

## Filter requests to a load balancer

The VPC needs the layout that AWS describes for an [internet gateway](https://docs.aws.amazon.com/network-firewall/latest/developerguide/arch-single-zone-igw.html), with one firewall subnet for each Availability Zone of the load balancer:

| Route table | Associated with | Routes |
| --- | --- | --- |
| Gateway | the internet gateway (`AssociateRouteTable` with `GatewayId`) | the CIDR block of each load balancer subnet → the endpoint of its zone |
| Load balancer, one for each zone | the load balancer subnet | `0.0.0.0/0` → the endpoint of the same zone |
| Firewall | the firewall subnets | `0.0.0.0/0` → the internet gateway |

`CreateRoute` takes the endpoint as `VpcEndpointId`, and DescribeRouteTables returns it as `GatewayId`. These routes are [EC2 state](ec2-native-default-route.md#routes-to-a-firewall-endpoint).

```
aws ec2 create-route --route-table-id $LB_TABLE --destination-cidr-block 0.0.0.0/0 --vpc-endpoint-id $ENDPOINT
aws ec2 create-route --route-table-id $GATEWAY_TABLE --destination-cidr-block 10.0.1.0/24 --vpc-endpoint-id $ENDPOINT
aws ec2 associate-route-table --route-table-id $GATEWAY_TABLE --gateway-id $INTERNET_GATEWAY
curl -i -H "X-Simulator-Token: $TOKEN" -H "X-Simulator-Source-Address: 203.0.113.7:50000" -H "X-Simulator-Host: www.example.com" \
  http://127.0.0.1:$PORT/_elb/us-east-1/web/80/
```

A request to the [data plane of the load balancer](elb.md#data-plane) comes from your own computer. Two optional headers say what the client of the exercise has instead: `X-Simulator-Source-Address`, an IPv4 address and port outside the VPC, and `X-Simulator-Host`, a name. The rules and the target see them (`x-forwarded-for`, `host`). Without them the address is `127.0.0.1`.

The simulator reads both ways in the stored route tables, then evaluates the TCP connection and the HTTP request with the [rules below](#order-of-evaluation). It does this before the listener answers and outside any database transaction. A load balancer has an address in each of its subnets, and the simulator uses the fifth one of the subnet, such as `10.0.1.4`: AWS [reserves the first four](https://docs.aws.amazon.com/vpc/latest/userguide/subnet-sizing.html). A client tries the next address when one does not answer, so the request arrives if the way through any zone lets it pass.

`X-Simulator-Network-Firewall` in the answer has the verdict and the address:

| Verdict | Answer | Meaning |
| --- | --- | --- |
| no header | from the load balancer | No route of the VPC names a firewall endpoint. |
| `NONE` | from the load balancer | The routes on this way name none. |
| `PASS`, `ALERT` | from the load balancer | The firewall let the request pass. |
| `DROP` | 504 | The firewall dropped it. A real client gets no answer and waits for its timeout; the simulator answers at once. |
| `REJECT` | 502 | The firewall rejected it. A real client gets a TCP reset. |
| `UNREACHABLE` | 504 | A way through a firewall ends before its destination, for example because the firewall was deleted. |
| `ASYMMETRIC` | 501 | The request and its answer do not use the same endpoint. AWS [does not support that](https://docs.aws.amazon.com/network-firewall/latest/developerguide/asymmetric-routing.html), and what happens there is not documented. |
| `UNDECIDED` | 501, or 400 | The policy has a rule that the simulator does not evaluate, or the source address is inside the VPC. |

The status codes 504, 502, 501 and 400 and the headers are choices of the simulator: with AWS no HTTP answer exists for these. `X-Simulator-ELB-Reason` says why; it does not name the rule, which `GET /_network-firewall/evaluate` tells a caller with the permissions for it. Like the data plane, the filter needs no IAM permission.

### Alert log

UpdateLoggingConfiguration takes one destination, `LogType` `ALERT` with `LogDestinationType` `CloudWatchLogs` and `LogDestination` `{"logGroup": "<name>"}`. The log group must exist in the simulator. Each DROP, ALERT and REJECT rule and each default alert action that a request matches writes a record, as [AWS documents](https://docs.aws.amazon.com/network-firewall/latest/developerguide/firewall-logging.html), except a rule with `noalert`. The log stream is `/aws/network-firewall/alert/<firewall>_YYYY-MM-DD-HH` and the record has the [documented members](https://docs.aws.amazon.com/network-firewall/latest/developerguide/firewall-logging-contents.html) `firewall_name`, `availability_zone`, `event_timestamp` and `event`, without members that the simulator does not know. `alert.signature` is the `msg` of the rule, so it is empty for a rule without one and for a domain list. A request writes at most 100 records for each firewall in each zone that it tries. If the log group is gone, the request is still filtered and `X-Simulator-Network-Firewall-Log` says that the alert is missing. The evaluation control writes nothing.

`FLOW` (the simulator has no packet and byte counts), `TLS`, `S3`, `KinesisDataFirehose` and `EnableMonitoringDashboard` true are refused with InvalidRequestException. UpdateLoggingConfiguration without `LoggingConfiguration` turns logging off.

A request that names a log group needs, besides `network-firewall:UpdateLoggingConfiguration` on the firewall, the permissions that AWS lists for [sending logs to CloudWatch Logs](https://docs.aws.amazon.com/network-firewall/latest/developerguide/logging-cw-logs.html): `logs:CreateLogDelivery`, `GetLogDelivery`, `UpdateLogDelivery`, `DeleteLogDelivery`, `ListLogDeliveries`, `PutResourcePolicy`, `DescribeResourcePolicies` and `DescribeLogGroups`. They are evaluated before the log group is looked up, so a caller without them gets the same AccessDeniedException whether it exists or not. The [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_logs.html) has no resource type for any of them, so each needs `Resource` `*`; the example policy of the first page names the log group for the last three, which does not match here. AWS lists no `logs:` permission for turning logging off or for DescribeLoggingConfiguration, and neither needs one.

### What is not filtered

- An internal load balancer, health checks, and requests that reach a load balancer in another way: through [PrivateLink](aws-privatelink.md), VPC Lattice, RTB Fabric or a Network Load Balancer in front of it. The simulator gives none of these a client address in a subnet.
- What Lambda functions, containers and other guests send: they have no network, or none that follows a VPC route table.
- Traffic that a transit gateway takes to a firewall in another VPC.
- Security groups and network ACLs do not decide about the request either.

## Evaluate a connection

Network Firewall has no API operation that accepts or judges traffic, so this is a control of the simulator:

```
curl -G -H "X-Simulator-Token: $TOKEN" -H "X-Simulator-Service: network-firewall" -H "X-Simulator-Region: us-east-1" \
  --data-urlencode "firewall=edge" --data-urlencode "protocol=tcp" \
  --data-urlencode "source=10.0.0.5:50000" --data-urlencode "destination=203.0.113.10:443" \
  --data-urlencode "sni=www.example.com" \
  http://127.0.0.1:$PORT/_network-firewall/evaluate
```

`firewall` is a name or ARN, and `protocol` is `tcp`, `udp` or `icmp` (addresses without ports). A tcp connection can also carry `host`, the name in an HTTP request, or `sni`, the server name of a TLS client hello.

The answer has a `verdict`: `PASS`, `ALERT` (passes, and at least one alert rule matched), `DROP` or `REJECT`. `decidedBy` names the engine, the rule group and the rule, or the default action; `packets` and `alerts` give the same for each packet and alert. **`trafficMoved` is always false**: this answer sends, stores and logs nothing.

The caller needs `network-firewall:DescribeFirewall` on the firewall, `DescribeFirewallPolicy` on its policy and `DescribeRuleGroup` on every rule group the policy references, because the answer discloses them. A method other than GET answers 405.

### Order of evaluation

The simulator judges the packets that decide whether the connection can carry a request, and stops at the first one that is dropped or rejected: for tcp the SYN, the SYN ACK and the client's data with the host or server name; for udp and icmp the first packet, the answer and the next packet.

1. **Stateless engine.** Rule groups by priority, then rules by priority, first match only; otherwise the policy's `StatelessDefaultActions` ([engines](https://docs.aws.amazon.com/network-firewall/latest/developerguide/firewall-rules-engines.html), [match settings](https://docs.aws.amazon.com/network-firewall/latest/developerguide/stateless-rule-groups-5-tuple.html)). `aws:pass` and `aws:drop` end here, `aws:forward_to_sfe` continues.
2. **Stateful engine** ([evaluation order](https://docs.aws.amazon.com/network-firewall/latest/developerguide/suricata-rule-evaluation-order.html)). With `STRICT_ORDER`, rule groups by priority and rules as written, then `StatefulDefaultActions`. With `DEFAULT_ACTION_ORDER`, pass, drop, reject and alert rules in that order, sorted by the `priority` keyword inside each action. A packet that no rule or default action stops passes.
   A pass rule without a `flow` keyword lets the whole flow through. With one, it passes only the packets it matches, so `pass tcp … (flow:not_established; …)` allows the handshake and leaves the request to the other rules, as AWS's [strict order example](https://docs.aws.amazon.com/network-firewall/latest/developerguide/suricata-examples.html) needs. A rule that names only addresses, ports and `ip`, `tcp`, `udp` or `icmp`, without a negated address, judges [only the first packet in each direction](https://docs.aws.amazon.com/network-firewall/latest/developerguide/suricata-limitations-caveats.html). Both follow Suricata's [rule types](https://docs.suricata.io/en/latest/rules/rule-types.html).
3. **Domain lists** become the [rules AWS documents](https://docs.aws.amazon.com/network-firewall/latest/developerguide/stateful-rule-groups-domain-names.html) for them, matching `$HOME_NET` to `$EXTERNAL_NET`. In action order an allow list also drops other TLS or HTTP traffic; in strict order it does not.

`$HOME_NET` is the rule group's own IP set, then the policy's `PolicyVariables`, then the CIDR block that the firewall's VPC was created with, if that VPC exists in the simulator; [blocks added later](ec2-vpc-addresses.md) need an own set. Without any of them a rule that uses the variable is not evaluated. `$EXTERNAL_NET` is the rule group's own set, or the negation of the policy's `$HOME_NET`.

### Stateful rules it reads

`action protocol source port -> destination port (options)`, with `->` or `<>`, from `RulesString` or `StatefulRules`:

| Part | Accepted |
| --- | --- |
| Action | `pass`, `drop`, `alert`, and `reject` for tcp, http and tls |
| Protocol | `ip`, `tcp`, `udp`, `icmp`, `http`, `tls` |
| Addresses, ports | `any`, an address or CIDR block, a port or `from:to`, `$VARIABLE`, `!` and lists in brackets |
| Options | `sid` (required), `msg`, `rev`, `reference`, `metadata`, `priority` (action order only), `flow` with a direction, `established`, `not_established` or `stateless`, `ssl_state:client_hello`, `alert`, `noalert` |
| Names | `http.host` or `tls.sni` followed by `content` with `startswith`, `endswith`, `nocase`, `dotprefix` or a negation |

**Anything else is refused, never skipped.** The answer is then HTTP 400 UnsupportedOperationException with "Not evaluated", the rule group, the rule number and the keyword. The same holds for a rule group whose rule order differs from the policy's, an `Override`, IP set references, a TLS inspection configuration when `sni` is given, and stateless rules that forward only some packets of the connection, which is up to the stream exception policy. A policy with more than 30,000 stateful rules, the [documented quota](https://docs.aws.amazon.com/network-firewall/latest/developerguide/quotas.html), is not evaluated either. A connection that the stateless engine alone decides does not read the stateful rules.

### Differences from AWS

- Only the packets above are judged: no fragments, no server data, no idle timeout and no traffic before a rule change.
- For udp and icmp, `aws:drop_established` and `aws:drop_established_app_layer_to_server` drop every packet, as [AWS states](https://docs.aws.amazon.com/network-firewall/latest/developerguide/suricata-rule-evaluation-order.html). AWS does not say what the bidirectional `aws:drop_established_app_layer` or the alert actions do there; the simulator applies them to every udp and icmp packet too.
- Custom actions decide nothing and publish no metric.

### Checks when a policy or rule group is written

The evaluation needs a defined order, so creates and updates refuse with InvalidRequestException what the reference rules out: more or less than one standard stateless action or an undefined custom action, repeated priorities, `StatefulDefaultActions` that are unknown, combined against the [FirewallPolicy](https://docs.aws.amazon.com/network-firewall/latest/APIReference/API_FirewallPolicy.html) reference or used without `STRICT_ORDER`, invalid addresses or port ranges in stateless rules, TCP flags outside their masks, and domain targets with a wildcard. Rows stored earlier stay readable; evaluating one that breaks these rules is refused with the same message.

## Quotas

From [Network Firewall quotas](https://docs.aws.amazon.com/network-firewall/latest/developerguide/quotas.html): 5 firewalls per account per Region (LimitExceededException, counted inside the write transaction). The earlier limits of 20 firewall policies and 20 TLS inspection configurations per Region match the quotas page; the limit of 50 rule groups per Region counts both types together, below the documented 50 stateful and 50 stateless rule groups. The fixed quota of 1,000 firewalls per firewall policy cannot be reached under the firewall quota.

## Authorization and errors

Each firewall operation evaluates `network-firewall:<Operation>` on the firewall ARN before anything is read, as the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/network-firewall/network-firewall.json) lists the Firewall resource for it. CreateFirewall and AssociateFirewallPolicy are also evaluated on the firewall policy ARN, which the reference lists as their second resource; ListFirewalls is evaluated on `*`, because a list names no firewall, although the reference lists the Firewall resource for it. The reference's `AuthorizedActions` for CreateFirewall are AssociateFirewallPolicy, CreateFirewall and TagResource, so CreateFirewall also evaluates `network-firewall:AssociateFirewallPolicy` on the firewall policy ARN and, when the request carries tags, `network-firewall:TagResource` on the new firewall ARN; either denial refuses the create before anything is stored. The other firewall operations list only their own action; UpdateLoggingConfiguration with a log group also needs the `logs:` permissions of the [alert log](#alert-log). CreateFirewallPolicy, CreateRuleGroup and CreateTLSInspectionConfiguration with tags also evaluate `network-firewall:TagResource` on the new resource. Known difference: CreateFirewallPolicy and UpdateFirewallPolicy also list ListRuleGroups and ListTLSInspectionConfigurations, which the simulator does not evaluate. A denied request answers AccessDeniedException with HTTP 403, as the [common errors](https://docs.aws.amazon.com/network-firewall/latest/APIReference/CommonErrors.html) page documents, whether or not the firewall exists. A refused or failed request changes nothing.

Not implemented, HTTP 501 UnknownOperationException: DescribeFirewallMetadata, UpdateFirewallEncryptionConfiguration, UpdateFirewallAnalysisSettings, AssociateAvailabilityZones, DisassociateAvailabilityZones, UpdateAvailabilityZoneChangeProtection, the transit gateway attachment operations, VPC endpoint associations, proxies, resource policies, analysis reports and flow operations (StartFlowCapture, StartFlowFlush, DescribeFlowOperation, ListFlowOperations, ListFlowOperationResults).

## Console and tests

In **AWS service catalog**, select **AWS Network Firewall**. The **Firewalls** panel lists the firewalls of the selected Region, following every NextToken, shows the selected firewall's details, turns delete protection on and off, deletes an unprotected firewall and creates a firewall from a listed policy. Selecting another firewall aborts the previous detail load, and a list, detail or change failure is reported under its own name.

`internal/aws/catalog/network_firewall_test.go` covers the wire shapes, refusals without side effects, the quota, Region isolation, IAM allow, explicit deny and implicit deny, paging tokens, a restart, a policy row stored by the previous release, concurrent updates and the 501 operations. `test/e2e/catalog_fixtures/network-firewall.json` runs under `test/e2e/aws_catalog_fixtures.py`. `test/e2e/network_firewall_firewalls.py` drives the firewall workflow with boto3 against the built binary, including a restart; no CI step runs it, so it is run by hand. The finite model `formal/NetworkFirewallFirewalls.tla` checks policy integrity, the quota, the refusal frame, the three protections and their defaults, the read-time association count and peer Region isolation; it is not a proof of the implementation and does not model the evaluation, or the filter. `internal/aws/elb_firewall_test.go` sends requests through a firewall in two zones to a load balancer and reads the alert log. `internal/aws/catalog/network_firewall_evaluate_test.go` covers the evaluation in both rule orders, its refusals and its permissions.
