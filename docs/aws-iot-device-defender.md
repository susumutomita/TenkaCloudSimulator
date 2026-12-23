# AWS IoT Device Defender

This page covers the part of AWS IoT Device Defender (issue #154) that the simulator serves: on-demand audits of the certificates and policies stored in [AWS IoT Core](aws-iot-core.md), and security profiles that judge metrics the team's operator reports for a device. The operations belong to the `iot` model of the pinned botocore 1.41.6. Each team has its own process, database and token authority, and all state belongs to one Region. AWS closed Detect to new customers on August 31, 2026; the API is unchanged.

No device can connect with a certificate, and the [MQTT clients](aws-iot-core.md#messages) that sign in with IAM credentials are not judged as devices. Nothing here observes their traffic, and no result comes from AWS: results are computed by the rules on this page from the stored state and the reported values.

## Audit

| Operation | Behavior |
| --- | --- |
| [DescribeAccountAuditConfiguration](https://docs.aws.amazon.com/iot/latest/apireference/API_DescribeAccountAuditConfiguration.html) | Lists the 17 official checks, all disabled until configured. |
| [UpdateAccountAuditConfiguration](https://docs.aws.amazon.com/iot/latest/apireference/API_UpdateAccountAuditConfiguration.html) | The first call must send `roleArn` and enable a check, as documented. Checks and settings that a call leaves out keep their values. The role is stored but never assumed. `auditNotificationTargetConfigurations` is refused, because nothing is published. |
| [DeleteAccountAuditConfiguration](https://docs.aws.amazon.com/iot/latest/apireference/API_DeleteAccountAuditConfiguration.html) | Restores the defaults. Finished audits stay readable. |
| [StartOnDemandAuditTask](https://docs.aws.amazon.com/iot/latest/apireference/API_StartOnDemandAuditTask.html) | Runs the named checks at once, in one transaction. Every named check must be enabled, else `InvalidRequestException`. |
| [DescribeAuditTask](https://docs.aws.amazon.com/iot/latest/apireference/API_DescribeAuditTask.html), [ListAuditTasks](https://docs.aws.amazon.com/iot/latest/apireference/API_ListAuditTasks.html) | A stored audit is always `COMPLETED`. A `startTime` more than 90 days ago is refused. |
| [ListAuditFindings](https://docs.aws.amazon.com/iot/latest/apireference/API_ListAuditFindings.html), [DescribeAuditFinding](https://docs.aws.amazon.com/iot/latest/apireference/API_DescribeAuditFinding.html) | Findings of one `taskId` or of a period, by check and resource. |

Three checks can be enabled. Names, severities, reason codes and thresholds are the official ones.

| Check | What the simulator does |
| --- | --- |
| [IOT_POLICY_OVERLY_PERMISSIVE_CHECK](https://docs.aws.amazon.com/iot-device-defender/latest/devguide/audit-chk-iot-policy-permissive.html) | A simulator rule built from the examples of the official page. A policy is noncompliant when an `Allow` statement gives a data plane action (Connect, Publish, Subscribe, and the shadow and job actions of things) on a resource whose first wildcard stands at or before the device name, such as `client/*`, `topic/$aws/things/*` or `*`. `client/${iot:ClientId}` counts as `client/*` unless the statement requires `iot:Connection.Thing.IsAttached`. `Deny` statements and other conditions are not considered; `NotAction` and `NotResource` count as `*`. The finding's text says that the rule is the simulator's. AWS may judge other policies differently. |
| [DEVICE_CERTIFICATE_EXPIRING_CHECK](https://docs.aws.amazon.com/iot-device-defender/latest/devguide/audit-chk-device-cert-approaching-expiration.html) | `ACTIVE` certificates that expired or expire within `CERT_EXPIRATION_THRESHOLD_IN_DAYS` (30 to 3652, default 30). |
| [DEVICE_CERTIFICATE_AGE_CHECK](https://docs.aws.amazon.com/iot-device-defender/latest/devguide/device-certificate-age-check.html) | Certificates `ACTIVE` for `CERT_AGE_THRESHOLD_IN_DAYS` or more (30 to 3652, default 365), counted from when the certificate last became `ACTIVE`. |

Enabling any of the 14 others is refused with the reason: no device connects with a certificate, the client IDs of connections are not recorded, no CA certificate, role alias or logging option exists, identity pools are not audited, or the rule is not implemented. `REVOKED_DEVICE_CERTIFICATE_STILL_ACTIVE_CHECK` is among them, because it compares certificates with the revocation list of their CA and the simulator stores neither.

Audits are kept for 90 days, as documented, and at most 100 audits and 25000 findings per Region (simulator choices). The oldest go first.

## Detect

| Operation | Behavior |
| --- | --- |
| [AttachSecurityProfile](https://docs.aws.amazon.com/iot/latest/apireference/API_AttachSecurityProfile.html), [DetachSecurityProfile](https://docs.aws.amazon.com/iot/latest/apireference/API_DetachSecurityProfile.html) | Targets are a static thing group, `all/registered-things` or `all/things`. `all/unregistered-things` is refused, because MQTT clients are not observed as devices. A target takes 5 profiles, the documented quota. |
| [ListTargetsForSecurityProfile](https://docs.aws.amazon.com/iot/latest/apireference/API_ListTargetsForSecurityProfile.html), [ListSecurityProfilesForTarget](https://docs.aws.amazon.com/iot/latest/apireference/API_ListSecurityProfilesForTarget.html) | Read the attachments back in the order they were made. |
| [ListActiveViolations](https://docs.aws.amazon.com/iot/latest/apireference/API_ListActiveViolations.html) | Violations that have not cleared, by thing or profile. |
| [ListViolationEvents](https://docs.aws.amazon.com/iot/latest/apireference/API_ListViolationEvents.html) | `in-alarm` and `alarm-cleared` events of a period. Events are kept for 30 days, as documented, and at most 10000 per Region. |

### Reporting device metrics

The team's operator plays the device. This control is not an AWS API; it takes only the operator's own token and answers 403 to participants.

```sh
curl -X POST "$ENDPOINT/_simulator/v1/iot/device-metrics" \
  -H "X-Simulator-Token: $OPERATOR_TOKEN" -H 'Content-Type: application/json' \
  -d '{"region": "us-east-1", "thingName": "sensor-1", "metrics": {"aws:num-messages-sent": {"count": 250}}}'
```

A value has exactly one of the official `MetricValue` members: `count`, `number`, `numbers`, `strings`, `cidrs` or `ports`. It is one datapoint, taken as already aggregated over the behavior's `durationSeconds`. The answer lists every behavior that covers the thing as `NORMAL`, `BREACHING` or `NOT_EVALUATED` with the reason, and the reported metrics that no behavior uses.

Criteria describe what is normal, so a value that does not satisfy them is a breach. `consecutiveDatapointsToAlarm` breaches in a row raise a violation and `consecutiveDatapointsToClear` normal datapoints end it (1 when absent). All 10 comparison operators are evaluated; an IP address stands for itself, and a reported range is outside a set only when it overlaps none of its ranges. Statistical thresholds, ML Detect and metric dimensions are not evaluated.

A violation is active only while its behavior is unchanged in the profile and the profile still covers the thing. Changing the behavior, detaching the profile, or deleting the profile, group, membership or thing ends it without an event; `alarm-invalidated` is never reported. No alert is sent to `alertTargets`.

## Authorization

Each operation is authorized as `iot:<Operation>`. Attach and detach need the profile ARN and, for a group, the thing group ARN. The violation lists need the ARN of the profile and thing they name. The audit operations have no resource type, so their policies need `Resource: "*"`. `UpdateAccountAuditConfiguration` with `roleArn` also needs `iam:PassRole` on the role. [Actions, resources, and condition keys for AWS IoT](https://docs.aws.amazon.com/service-authorization/latest/reference/list_awsiot.html)

## Not implemented

Scheduled audits, `CancelAuditTask`, audit suppressions, mitigation actions and their tasks, custom metrics, dimensions, behavior model training, `ValidateSecurityProfileBehaviors`, `PutVerificationStateOnViolation` and `ListMetricValues` answer HTTP 501 `UnknownOperationException`. A behavior may still name a custom metric, and the operator may report it.

## Checks

`internal/aws/catalog/iot_defender_test.go` covers an audit and a violation with their refusals. The `iot` catalog fixture runs every operation with boto3 against a built binary, including a restart.
