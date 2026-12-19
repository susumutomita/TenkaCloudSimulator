# Amazon Application Recovery Controller routing control

Issue #242 asked for routing controls, safety rules and zonal shift state with bounded failover constraints. This page records the decisions behind the part that is implemented: the routing control configuration API (`route53-recovery-control-config`) and the routing control data plane (`route53-recovery-cluster`). Zonal shift is not implemented, so the pull request says "Part of #242".

Both APIs follow the pinned botocore 1.41.6 models. Each team runs its own process, SQLite database and token authority. In AWS the control plane is served only from us-west-2, and the data plane through five Regional cluster endpoints (one per Region, tried in turn). The simulator has one listener per team and both services are global there: a request signed for any supported simulator Region reads and changes the same state, and no endpoint list exists to try.

## Operations

| API | Implemented | Refused with HTTP 501 `UnknownOperationException` |
| --- | --- | --- |
| Configuration | Create, Describe, List, Update, Delete of clusters, control panels, routing controls and safety rules; TagResource, UntagResource, ListTagsForResource | GetResourcePolicy, ListAssociatedRoute53HealthChecks |
| Data plane | GetRoutingControlState, ListRoutingControls, UpdateRoutingControlState, UpdateRoutingControlStates | none |

## Official rules that are enforced

| Rule | Source |
| --- | --- |
| Quotas: 2 clusters per account, 50 control panels per cluster, 100 routing controls per control panel and 300 per cluster, 20 safety rules per control panel, 10 routing controls per UpdateRoutingControlStates call | [Quotas for routing control](https://docs.aws.amazon.com/r53recovery/latest/dg/routing-control.quotas.html) |
| Every cluster has a default control panel; control panel names are ASCII only; safety rule names are unique in a control panel | [Creating a control panel](https://docs.aws.amazon.com/r53recovery/latest/dg/routing-control.create-control-panel.html) · [Safety rules](https://docs.aws.amazon.com/r53recovery/latest/dg/routing-control.safety-rules.html) |
| An assertion rule must hold after a change or the states are not changed; a gating rule controls whether its target controls can change; the error names the blocking rule; SafetyRulesToOverride bypasses named rules | [Safety rules](https://docs.aws.amazon.com/r53recovery/latest/dg/routing-control.safety-rules.html) · [Overriding safety rules](https://docs.aws.amazon.com/r53recovery/latest/dg/routing-control.override-safety-rule.html) |
| Rule types ATLEAST (Threshold controls On), AND, OR and Inverted; WaitPeriodMs is a period during which requests against the target controls fail | botocore `RuleConfig`, `AssertionRule`, `GatingRule` |
| Updates change only the cluster network type, the control panel or routing control name, and the safety rule name and WaitPeriodMs | botocore operation documentation |
| IAM actions are the operation names under the prefixes `route53-recovery-control-config` and `route53-recovery-cluster`; the resources are the ARNs `arn:aws:route53-recovery-control::<account>:cluster/<id>`, `controlpanel/<id>`, `controlpanel/<id>/routingcontrol/<id>` and `controlpanel/<id>/safetyrule/<id>`; the list actions of the data plane and ListControlPanels have no resource type | [Service Authorization Reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_route53-recovery-control-config.html) · [data plane](https://docs.aws.amazon.com/service-authorization/latest/reference/list_route53-recovery-cluster.html) |
| Data plane client errors are HTTP 400; AccessDeniedException is therefore 400 there and 403 in the configuration API | [UpdateRoutingControlState](https://docs.aws.amazon.com/routing-control/latest/APIReference/API_UpdateRoutingControlState.html) |

## Simulator decisions the documentation leaves open

These were not verified against AWS and are the simulator's reading.

- A routing control starts Off. The documentation gives no initial state; this is the simulator's choice.
- Control panel names need not be unique, and neither need routing control names.
- Identifiers inside ARNs may be any 1 to 64 alphanumeric characters (cluster identifiers also allow hyphens), because the model only gives the pattern `^[A-Za-z0-9:.\/_-]*$` and the developer guide's example identifiers are not the 32 hexadecimal characters the simulator generates. A well-formed ARN of an unknown identifier is `ResourceNotFoundException`; other shapes are `ValidationException`.
- A gating rule may name the same routing control as gating and target control. An assertion rule may be created while it is already violated; it then blocks every request that names one of its controls, even one that changes nothing, until the states satisfy it or the rule is overridden or deleted.
- ListRoutingControls of the data plane returns up to 500 entries by default, as its model documents. The models document no default for the control plane lists, so the simulator returns 100; both accept 1 to 1000 and refuse more. ListClusters returns at most 100 entries per page even when `MaxResults` asks for more.
- A blocked update returns `ConflictException` with the blocking rule ARN in `resourceId` and the message. Every blocking rule is named in the message.
- A gating rule is evaluated over its GatingControls as they were before the request, so one call cannot open a gate and pass it. An assertion rule is evaluated over the states after the request. A rule is consulted only when the request names one of its governed controls (AssertedControls or TargetControls).
- WaitPeriodMs counts engine-clock milliseconds from the last change of a governed control. Evaluation happens when a request arrives; no background task runs. A restart keeps it. An override skips the wait of the overridden rule.
- ATLEAST needs 1 to the number of evaluated controls as Threshold. Threshold is required by the model for AND and OR, is stored and returned, and is not used. WaitPeriodMs is bounded to 24 hours.
- One request names routing controls of one control panel; duplicates are refused. Override ARNs must name existing rules of that panel; duplicates are collapsed.
- Deleting a cluster that still hosts other control panels, routing controls or rules, deleting a default control panel by itself, deleting a control panel that holds routing controls or rules, and deleting a routing control that a rule names are refused with `ConflictException`.
- The default control panel is named `DefaultControlPanel`. A cluster created by an earlier release has none; CreateRoutingControl then needs ControlPanelArn.
- The `limitCode` and `serviceCode` members of `ServiceLimitExceededException` and the `resourceType` values are simulator-chosen identifiers.
- CreateSafetyRule documents no quota or conflict exception, so those failures use `ValidationException`.

## Limits and what is not done

- No Regional cluster endpoints exist: ClusterEndpoints stay empty and the SDK is pointed at the simulator endpoint. Per-endpoint throttling (3 mutating calls per second) and `EndpointTemporarilyUnavailableException` are not simulated.
- The `route53-recovery-cluster:AllowSafetyRulesOverrides` condition key is not evaluated; the local policy language rejects unsupported condition keys at attach time. `aws:ResourceTag` conditions are not evaluated for control panels and safety rules.
- Routing controls are not connected to Route 53 health checks, so changing a state redirects no traffic. Cross-account sharing through RAM and resource policies are unsupported.
- Readiness checks, Region switch and **zonal shift are not implemented**. Zonal shift manages load balancers and Auto Scaling groups per Availability Zone. The simulator's load balancers have no Availability Zone traffic model, so a StartZonalShift success would claim a traffic shift that nothing observes. No `arc-zonal-shift` operation is bound.
- Other AWS services are not required: no dependency on EC2, ELB or Route 53 exists in this subset.

## Re-check of the open items (2026-12-11, main 93cc32a)

- **Zonal shift** stays unbound. The native Elastic Load Balancing service still forwards only to one Python Lambda target per target group, and a Lambda target is registered with the Availability Zone `all` (docs/elb.md). No request reaches a load balancer through one zone, so a StartZonalShift success would describe a traffic change that nothing in the simulator performs. The botocore model of `arc-zonal-shift` (API version 2022-10-30) is not extracted and no catalog service claims its requests: a boto3 `arc-zonal-shift` call such as ListZonalShifts (GET /zonalshifts) currently falls through to the simulator's S3 endpoint, which answers HTTP 501 `NotImplemented` as if `zonalshifts` were a bucket. Nothing is stored either way.
- **Route 53 health checks**: the simulator has no native Route 53 health check (no `CreateHealthCheck`), so ListAssociatedRoute53HealthChecks could only ever report an empty list and no DNS answer would follow a routing control. It stays HTTP 501.
- **Readiness checks** (`route53-recovery-readiness`) evaluate the configuration of resources in each cell. The simulator has no rules engine over those resources, so readiness is not served. It is not part of the scope named in issue #242.

## Console and SDK

Open **AWS service catalog**, select **Amazon Application Recovery Controller - Recovery Cluster** to list routing controls, set them On or Off and name safety rules to override. The generic catalog views of both services and the API reference use the same API and state as boto3.

Selecting **Amazon Application Recovery Controller - Recovery Cluster** in the catalog crashed the console page on main 93cc32a. That service has no catalog resource, but the page still drew the generic resource view below the routing control panel. The generic view is now drawn only for a service that has a resource (tools/console/src/catalog.jsx), and `tools/console/test/arc-routing.test.mjs` checks this.

## Runs

`test/e2e/arc_console_runs.py` drives the following against the built binary:

- two teams, each with its own process, database and token: team B sees none of team A's clusters or routing controls, and team B's token is refused by team A's listener with HTTP 401;
- a participant allowed only GetRoutingControlState and ListRoutingControls: UpdateRoutingControlState answers AccessDeniedException with HTTP 400 and changes nothing;
- a client that disconnects in the middle of an UpdateRoutingControlState body: the state does not change;
- the console at 1440x960: listing a control panel, a blocked Set Off that names the assertion rule while the state stays On, and a Set On that the SDK reads back; then the same page at 390x844 with no horizontal scroll;
- the Scalar API reference's Send button for ListRoutingControls, which returns the same states as boto3;
- a restart, then cleanup.

It is not part of test/e2e/check.py or CI and is run by hand:
`SIMULATOR_BINARY=dist/tenkacloud-simulator python -B test/e2e/arc_console_runs.py`. `test/e2e/arc_failover.py` covers the failover itself: gating, the wait period, an override and a restart.
