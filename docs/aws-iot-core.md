# AWS IoT Core certificates, policies, things, messages and rules

This page covers the part of AWS IoT Core (issue #153) that the simulator serves natively: X.509 client certificates, the policies attached to them, the things they are attached to, [messages](#messages) between MQTT clients and the SDK, and the [rules](#rules) that act on them. Each team runs its own process, SQLite database and token authority. The certificate and rule operations use the AWS IoT REST JSON protocol of the pinned botocore 1.41.6 model, signed for service `iot`; the message operations belong to its `iot-data` model, signed for `iotdata`. Certificates, attachments, things and policies belong to the Region the request is signed for and are invisible from other Regions.

## What is not served

No device connects with a certificate: the simulator accepts no TLS client certificate, so a registered certificate cannot open a connection, whatever its status, and an AWS IoT policy attached to it never authorizes one. MQTT clients sign in with IAM credentials and IAM policies decide what they may do. Registering a certificate and attaching policies and things on one side, and publishing and subscribing on the other, are therefore two separate features here, not one chain. [Device Defender audits](aws-iot-device-defender.md) read the stored certificates and policies. Device shadows do not exist. RegisterCertificate, RegisterCACertificate, CreateCertificateFromCsr, certificate transfers, CreatePolicyVersion, AttachPrincipalPolicy, ListThingPrincipalsV2, the topic rule destinations and the other unbound AWS IoT operations answer HTTP 501 `UnknownOperationException`.

## Operations

| Operations | Local behaviour | Reference |
| --- | --- | --- |
| CreateKeysAndCertificate | Creates a 2048-bit RSA key pair and a self-signed X.509 client certificate (subject `TenkaCloud Simulator IoT certificate`, valid until 2049-12-31T23:59:59Z; both are simulator choices, the issuer is not Amazon). The private key is returned once and never stored. `setAsActive` defaults to false, so the certificate is `INACTIVE`. certificateMode is `DEFAULT`. | [API_CreateKeysAndCertificate](https://docs.aws.amazon.com/iot/latest/apireference/API_CreateKeysAndCertificate.html) |
| RegisterCertificateWithoutCA | Accepts exactly one PEM `CERTIFICATE` block with only white space around it. Keys must be RSA of at least 2048 bits or ECC NIST P-256, P-384 or P-521, and the signature one of SHA256/384/512 with RSA, RSASSA-PSS or ECDSA, as listed under "Certificate signing algorithms supported by AWS IoT"; anything else (including DSA and SHA-1 signatures, control characters and trailing text) answers `CertificateValidationException` (400). `status` may be `ACTIVE` or `INACTIVE` and is `INACTIVE` when omitted (the API reference states no default; a simulator choice). The certificate is stored in `SNI_ONLY` mode, the mode the model documents for certificates registered without an issuer CA. Registering the same certificate again in the same Region answers `ResourceAlreadyExistsException` (409) with `resourceId` and `resourceArn`. | [API_RegisterCertificateWithoutCA](https://docs.aws.amazon.com/iot/latest/apireference/API_RegisterCertificateWithoutCA.html), [X.509 client certificates](https://docs.aws.amazon.com/iot/latest/developerguide/x509-client-certs.html) |
| DescribeCertificate, ListCertificates | The certificate ID is the SHA-256 of the DER certificate (64 lower-case hexadecimal digits; the path also accepts upper case and the `0x` prefix the model pattern allows). Timestamps are epoch seconds with milliseconds. ListCertificates lists newest first unless `isAscendingOrder` is true, 25 per page by default as documented, with a `nextMarker` bound to the operation, Region and order. | [API_DescribeCertificate](https://docs.aws.amazon.com/iot/latest/apireference/API_DescribeCertificate.html), [API_ListCertificates](https://docs.aws.amazon.com/iot/latest/apireference/API_ListCertificates.html) |
| UpdateCertificate | Sets `ACTIVE`, `INACTIVE` or `REVOKED`. The API reference says `PENDING_TRANSFER` and `PENDING_ACTIVATION` "will result in an exception" without naming it, and calls `REGISTER_INACTIVE` deprecated; the simulator answers `InvalidRequestException` for all three. Setting the current status changes nothing (the operation is documented as idempotent). The developer guide's "Revoke a client certificate" page says a revoked certificate's status can't be changed; the page names no error, and the simulator answers `CertificateStateException` (406). | [API_UpdateCertificate](https://docs.aws.amazon.com/iot/latest/apireference/API_UpdateCertificate.html) |
| DeleteCertificate | As documented, a certificate that is `ACTIVE` or has a policy or thing attached cannot be deleted. The simulator answers `CertificateStateException` (406) for `ACTIVE` and `DeleteConflictException` (409) for attachments. `forceDelete` deletes an inactive certificate that is attached to no thing and detaches its policies. | [API_DeleteCertificate](https://docs.aws.amazon.com/iot/latest/apireference/API_DeleteCertificate.html) |
| AttachPolicy, DetachPolicy, ListAttachedPolicies, ListTargetsForPolicy | Targets are certificate ARNs of this Region and account only. Thing groups and Amazon Cognito identities answer `InvalidRequestException`; certificate ARNs of another Region or account answer `ResourceNotFoundException`, except DetachPolicy, which models no not-found error and succeeds without change. A certificate holds at most 10 policies, the quota "Maximum number of policies that can be attached to a certificate or Amazon Cognito identity" on the AWS IoT Core endpoints and quotas page; an 11th answers `LimitExceededException` (410). Attaching an attached policy again and detaching one that is not attached succeed without change (the API reference does not say; simulator choices). ListAttachedPolicies accepts `recursive`, which has no effect on a certificate. DeletePolicy of an attached policy answers `DeleteConflictException`. | [API_AttachPolicy](https://docs.aws.amazon.com/iot/latest/apireference/API_AttachPolicy.html), [API_DetachPolicy](https://docs.aws.amazon.com/iot/latest/apireference/API_DetachPolicy.html), [API_DeletePolicy](https://docs.aws.amazon.com/iot/latest/apireference/API_DeletePolicy.html) |
| AttachThingPrincipal, DetachThingPrincipal, ListThingPrincipals, ListPrincipalThings | Principals are certificate ARNs only. A thing is identified by its name, never by its generated ID. `thingPrincipalType` defaults to `NON_EXCLUSIVE_THING` (the API reference states no default; a simulator choice) and attaching the same pair again replaces the type. The "exclusive thing" page says a certificate associated with an exclusive thing can only be associated with other things after it is detached; the simulator refuses such an attach, and an exclusive attach of a certificate that other things hold, with `InvalidRequestException` (the page names no error). Detaching a principal that is not attached succeeds. DeleteThing of a thing that still has principals answers `InvalidRequestException`: the API reference does not say what AWS does, and the simulator refuses so that no attachment disappears silently. | [API_AttachThingPrincipal](https://docs.aws.amazon.com/iot/latest/apireference/API_AttachThingPrincipal.html), [Exclusive things](https://docs.aws.amazon.com/iot/latest/developerguide/exclusive-thing.html) |

The thing, attachment and target lists return 25 entries per page when no page size is sent (a simulator choice) with tokens bound to the operation, Region and target. Simulator budgets, which are not AWS quotas: 10000 certificates per Region, 32 MiB of certificate PEM per team and 10000 thing-principal attachments per Region; beyond them the write answers `InvalidRequestException` and stores nothing. The quotas page lists no per-Region certificate count and no limit on things per certificate.

## Messages

A message comes from the `Publish` operation or an MQTT client and reaches every MQTT client and every [rule](#rules) of the same Region whose topic filter matches. Nothing leaves the process and no other port opens.

| Operation | Local behaviour | IAM action and resource |
| --- | --- | --- |
| [Publish](https://docs.aws.amazon.com/iot/latest/apireference/API_iotdata_Publish.html) | `POST /topics/{topic}` with the topic URL-encoded, `qos` 0 or 1 and `retain`. It does not wait for subscribers. The MQTT 5 members (`contentType`, `correlationData`, `messageExpiry`, `payloadFormatIndicator`, `responseTopic`, `userProperties`) answer `InvalidRequestException`. | `iot:Publish`, and with `retain` also `iot:RetainPublish`, on `topic/<topic>` |
| [GetRetainedMessage](https://docs.aws.amazon.com/iot/latest/apireference/API_iotdata_GetRetainedMessage.html) | Returns the message of one topic. | `iot:GetRetainedMessage` on `topic/<topic>` |
| [ListRetainedMessages](https://docs.aws.amazon.com/iot/latest/apireference/API_iotdata_ListRetainedMessages.html) | Lists topics without payloads in the order they were first retained, 25 per page by default (simulator choices). | `iot:ListRetainedMessages` on `*` |
| MQTT 3.1.1 at `/mqtt` ([protocols](https://docs.aws.amazon.com/iot/latest/developerguide/protocols.html), [MQTT](https://docs.aws.amazon.com/iot/latest/developerguide/mqtt.html)) | A WebSocket with the subprotocol `mqtt` on the simulator's own address: CONNECT, PUBLISH, SUBSCRIBE, UNSUBSCRIBE, PINGREQ, DISCONNECT and a Will. | [Policy actions](https://docs.aws.amazon.com/iot/latest/developerguide/iot-policy-actions.html): `iot:Connect` on `client/<client ID>`, `iot:Subscribe` on `topicfilter/<filter>`, `iot:Publish` and `iot:RetainPublish` as above, and `iot:Receive` on `topic/<topic>` at every delivery |

### Connect a client

Presign `ws://127.0.0.1:<port>/mqtt` (`wss` when the simulator serves HTTPS) with Signature Version 4: a `GET` of `/mqtt` for the service `iotdevicegateway`, with `host`, including the port, as the only signed header. Append `X-Amz-Security-Token` after signing, [as AWS documents](https://docs.aws.amazon.com/iot/latest/developerguide/iam-users-groups-roles.html). The access keys are those of `sts:AssumeRole` of the simulator, or `TCSIMOPERATOR` with the operator token as the secret. Their signature is verified, and a URL is valid for five minutes.

```python
from botocore.auth import SigV4QueryAuth
from botocore.awsrequest import AWSRequest
from botocore.credentials import Credentials
import paho.mqtt.client as mqtt

keys = sts.assume_role(RoleArn=role, RoleSessionName="sensor")["Credentials"]
request = AWSRequest("GET", "http://127.0.0.1:4566/mqtt")
SigV4QueryAuth(Credentials(keys["AccessKeyId"], keys["SecretAccessKey"]), "iotdevicegateway", "us-east-1", expires=300).add_auth(request)
query = request.url.split("?", 1)[1] + "&X-Amz-Security-Token=" + keys["SessionToken"]

client = mqtt.Client(mqtt.CallbackAPIVersion.VERSION2, "sensor-1", transport="websockets")
client.ws_set_options(path="/mqtt?" + query)
client.connect("127.0.0.1", 4566)
```

A client that can send a header may use the local access token instead: any other `TCSIM…` access key in the URL is a dummy whose signature is not verified, and `X-Simulator-Token` names the identity, as for the other services. A page in a browser must have the simulator's own origin, because the simulator refuses requests of other origins. A page that is signed in to the simulator sends the login cookie, and a URL that is signed by a role session or the operator is refused with it; use a dummy key there.

The credential is checked again for every packet and delivery, so an expired token or session, or a changed role, ends or limits a connection that is already open.

### Rules and limits

- Topic names and filters hold at most 256 bytes of UTF-8 and 7 forward slashes, and a payload 128 KB. `+` stands for one level and `#` for the last ones; `sensor/#` matches `sensor/` and `sensor/a` but not `sensor`, [as AWS documents](https://docs.aws.amazon.com/iot/latest/developerguide/topics.html). Topics that begin with `$` are refused, except to publish to `$aws/rules/<rule name>` ([Basic Ingest](#rules)).
- A connection takes 50 subscriptions, 8 per SUBSCRIBE, and 100 QoS 1 messages that it has not acknowledged. The keep-alive is 30 to 1200 seconds, a client ID has 1 to 128 bytes, and a WebSocket lasts at most 24 hours. A second connection with the same client ID ends the first. These are [documented quotas](https://docs.aws.amazon.com/general/latest/gr/iot-core.html).
- Simulator choices: 100 connections per team, of which 25 per identity may wait for their CONNECT, 1000 retained messages per Region and 32 MiB of their payloads. For a client that reads slowly 100 messages or 1 MiB wait. Beyond them it misses QoS 0 messages, and a QoS 1 message ends its connection; no publisher and no other client waits for it. A message that matches several subscriptions of a client is sent once.
- A retained message is stored and survives a restart. It is sent for a filter that equals its topic, not for one with a wildcard, and an empty retained message deletes it, as AWS documents. Connections, subscriptions and undelivered messages end with the process.
- A denied client gets CONNACK 5, and a denied, invalid or QoS 2 subscription SUBACK `0x80`. A denied or invalid message, or one with QoS 2, closes the connection without PUBACK, and the WebSocket close frame carries the reason. A message the client may not receive is skipped. How AWS reports these cases is documented only in part; the choices are the simulator's.
- A Will needs the permissions of a publisher when the client connects and again when it is published. It is published when the connection ends without DISCONNECT, except when the simulator stops or the credentials are no longer valid. A client that takes over a client ID gets its CONNACK only after the Will of the former connection, so that it can publish the present state.

Not served: X.509 client certificates and MQTT over TLS on its own port, custom authorizers, Amazon Cognito identities, MQTT 5, persistent sessions (`cleanSession` 0 is refused), QoS 2, redelivery of messages that were not acknowledged, shared subscriptions, lifecycle events, DeleteConnection and device shadows. The operations among them answer HTTP 501.

`internal/server/iot_mqtt_test.go` runs a signed client, the Publish operation and a participant's client against one server. `test/e2e/catalog_fixtures/iot-data.json` covers the three operations with boto3.

## Rules

A [rule](https://docs.aws.amazon.com/iot/latest/developerguide/iot-rules.html) takes messages whose topic matches its FROM clause, selects data from them with SQL and runs its actions, each with the authority of its role. The messages come from `Publish`, MQTT clients and Wills, republish actions and [AWS IoT Wireless](aws-iot-wireless.md) destinations.

| Operation | Local behaviour | IAM action and resource |
| --- | --- | --- |
| [CreateTopicRule](https://docs.aws.amazon.com/iot/latest/apireference/API_CreateTopicRule.html) | Checks the SQL (`SqlParseException`) and the actions (`InvalidRequestException`) before it stores the rule. `tags` is the query string of the `x-amz-tagging` header. | `iot:CreateTopicRule` on `rule/<name>`, `iam:PassRole` on every role of the actions, and with tags `iot:TagResource` |
| [ReplaceTopicRule](https://docs.aws.amazon.com/iot/latest/apireference/API_ReplaceTopicRule.html) | Replaces the whole rule: optional members that are left out are removed, and `ruleDisabled` becomes false. | `iot:ReplaceTopicRule` on `rule/<name>` and `iam:PassRole` |
| [GetTopicRule](https://docs.aws.amazon.com/iot/latest/apireference/API_GetTopicRule.html), [EnableTopicRule](https://docs.aws.amazon.com/iot/latest/apireference/API_EnableTopicRule.html), [DisableTopicRule](https://docs.aws.amazon.com/iot/latest/apireference/API_DisableTopicRule.html), [DeleteTopicRule](https://docs.aws.amazon.com/iot/latest/apireference/API_DeleteTopicRule.html) | A rule that does not exist answers `UnauthorizedException` (401), the only fitting error these operations model (a simulator choice). | The action of the same name on `rule/<name>` |
| [ListTopicRules](https://docs.aws.amazon.com/iot/latest/apireference/API_ListTopicRules.html) | Filters by `ruleDisabled`; the `topic` filter is refused. | `iot:ListTopicRules` on `*` |

### SQL

The statement is `SELECT … FROM 'topic/filter' WHERE …` in the versions `2015-10-08` (the default) and `2016-03-23`, by the [SQL reference](https://docs.aws.amazon.com/iot/latest/developerguide/iot-sql-reference.html). What is not in this list answers `SqlParseException` when the rule is stored:

- `*`, attributes with dots (`color.red`), `AS` with a name that may hold dots, and `SELECT VALUE`. Only an attribute may stand without `AS`; it then keeps its last name (a simulator choice). `SELECT *` alone passes the message on byte for byte, also when it is not JSON.
- Numbers, strings, `true`, `false`, `null`, parentheses, `AND`, `OR`, `NOT`, `=`, `<>`, `<`, `<=`, `>`, `>=`, `+`, `-`, `*`, `/` and `%` with the documented conversions and Undefined. A whole number has up to 34 digits as documented; a decimal is computed with double precision (a simulator choice).
- The functions `abs`, `accountid`, `ceil`, `clientid`, `concat`, `endswith`, `floor`, `get`, `lower`, `newuuid`, `replace`, `round`, `startswith`, `substring`, `timestamp`, `topic`, `trim` and `upper`, and in version `2016-03-23` also `decode` and `encode` with `'base64'`, `isNull`, `isUndefined` and `length`.

Not supported are CASE, IN, EXISTS, nested queries, object and array literals, variables (SET), protobuf decoding, functions that call other services and the other functions. FROM may be left out for a rule that only Basic Ingest or a wireless destination uses. Action parameters may hold [substitution templates](https://docs.aws.amazon.com/iot/latest/developerguide/iot-substitution-templates.html) `${expression}` where the action reference allows them; they read the original message, and an Undefined value becomes an empty text (a simulator choice).

### Actions

| Action | What it does | What it needs |
| --- | --- | --- |
| `sqs` | Sends the result to a Standard queue, in base64 with `useBase64`. | `sqs:SendMessage` |
| `sns` | Publishes it as `RAW` text on a Standard topic. | `sns:Publish`, and `sqs:SendMessage` on every subscribed queue, because the simulator has no queue policies |
| `lambda` | Hands a JSON result to a function without a version or alias. | No role: AddPermission lets `iot.amazonaws.com` invoke the function with the rule ARN as `SourceArn` ([as documented](https://docs.aws.amazon.com/iot/latest/developerguide/lambda-rule-action.html)). The simulator's AddPermission refuses `SourceAccount`. |
| `s3` | Stores it as an object of a bucket in the same Region. | `s3:PutObject` |
| `dynamoDB` | Writes the keys and the result in the column `payloadField` (`payload` by default); only the operation `INSERT`. | `dynamodb:PutItem` |
| `dynamoDBv2` | Writes each member of a JSON object in its own column. | `dynamodb:PutItem` |
| `cloudwatchLogs` | Writes it as one event of the stream that has the name of the rule (a simulator choice; the documentation gives no name). | `logs:PutLogEvents` on the stream, and `logs:CreateLogStream` to create it |
| `republish` | Publishes it on another topic, for clients and rules. | `iot:Publish` on `topic/<topic>` |

The role must trust `iot.amazonaws.com` in a statement without a condition; the policies are evaluated for every run. Every other action type, republish `headers`, the SNS format `JSON`, a `cannedAcl` other than `private` and `batchMode` are refused. FIFO queues and topics are not supported, as in AWS.

### When actions run

- A message waits in the database for each rule it triggers, from the moment it is accepted. `Publish` and PUBACK do not wait for the actions, as documented. A worker looks once per second and runs the oldest message first, with the rule as it is then.
- **Once or twice.** What the actions of one message write, their records and the end of the wait are one transaction. A stop of the simulator undoes all of it, and the next start runs the message again, so these actions happen exactly once. Only the function of a `lambda` action can run twice for one message, when the simulator stops while it runs. Two equal messages are two messages: nothing is deduplicated.
- **Cancel.** Disabling or deleting a rule drops the messages that wait for it; enabling it again does not bring them back. What Lambda has accepted still runs.
- **Failures and time.** A failed action is not tried again (a simulator choice), leaves nothing behind and does not stop the other actions. A waiting message never expires. When the simulator cannot store what a run writes, it drops the message and leaves only a `FAILED` record, so that the messages behind it still run. An accepted Lambda event is discarded after 6 hours, the default of Lambda, and the function has its own timeout.
- **Error action.** When actions failed, the error action runs once per message with the [documented message](https://docs.aws.amazon.com/iot/latest/developerguide/rule-error-handling.html): `ruleName`, `topic`, `cloudwatchTraceId`, `clientId`, `base64OriginalPayload` and `failures`. `failedAction` is the name of the action type in the API (`S3Action`, `SqsAction`, …); the documentation shows only one example. An error of the SQL statement or of a function that Lambda accepted does not start it.
- **Records.** The team operator reads the newest 100 results of a Region with `POST /_simulator/v1/iot/rule-actions` and `{"region": "us-east-1"}`, which is no AWS API and refuses participants. Each record names the rule, topic, action, target, `DELIVERED`, `FAILED` or `SKIPPED` and the reason, but no message content. AWS writes such entries to CloudWatch Logs and metrics; the simulator does not.
- **Basic Ingest.** A message to `$aws/rules/<rule>/<topic>` runs that rule only, whatever its FROM says, and reaches no subscriber. It needs `iot:Publish` on that topic. The first three levels do not count for the limits and for `topic()`. A rule that does not exist or is disabled leaves a `RuleNotFound` record, while Publish succeeds, as documented. The message cannot be retained, and nobody can subscribe to these topics.

Limits: a rule holds at most 10 actions (documented). Simulator choices: 100 rules per Region and 64 KiB per rule (AWS documents 1000 per account and 128 KB); 8 KiB, 256 values and operators and 32 nested levels per statement; 1 MiB that one evaluation makes or compares and 128 KB per result; 1000 messages and 32 MiB that wait for rules, 1000 accepted Lambda events, 1000 records per Region and 10 republish actions in a row. A message beyond the waiting limit still reaches the subscribers, and its rule gets a `RuleMessageThrottled` record.

`internal/aws/catalog/iot_rule_sql_test.go` and `iot_rules_test.go` cover the SQL, the transaction of a run, cancellation and refusals. `test/e2e/iot_topic_rules.py` runs every action with boto3 against the built binary, across a restart and for two teams; no CI step runs it.

## Known differences outside this change

These belong to the generic catalog engine and were present before this change:

- The served OpenAPI document for `iot` lists only the responses 200, 400, 403 and 404. The wire also answers 406 (`CertificateStateException`), 409 (`DeleteConflictException`, `ResourceAlreadyExistsException`) and 410 (`LimitExceededException`) as described above.
- CreatePolicy accepts a tag key that starts with the reserved prefix `aws:` and answers 200.

## Authorization

Each operation is authorized as the IAM action of its own name, on the resource the service authorization reference lists: the certificate ARN `arn:aws:iot:<region>:<account>:cert/<certificateId>` for DescribeCertificate, UpdateCertificate, DeleteCertificate, AttachPolicy, DetachPolicy, AttachThingPrincipal, DetachThingPrincipal and ListPrincipalThings; the policy ARN for ListTargetsForPolicy and DeletePolicy; the thing ARN for ListThingPrincipals; `*` for CreateKeysAndCertificate, RegisterCertificateWithoutCA, ListCertificates and ListAttachedPolicies. CreatePolicy with tags is also authorized as `iot:TagResource` on the new policy ARN, the dependent action the reference lists. Authorization comes before any read, so a denied caller cannot tell whether a certificate exists. A denial answers `AccessDeniedException` with HTTP 403, as for every AWS IoT operation of the simulator; the AWS IoT API reference pages list `UnauthorizedException` (401) instead, and the simulator does not use it. The `iot:thingArn` condition key of the attach operations is not evaluated. [Actions, resources and condition keys for AWS IoT](https://docs.aws.amazon.com/service-authorization/latest/reference/list_awsiot.html)

## Console and tests

Open **AWS service catalog** and select **AWS IoT**. The **IoT certificates** panel lists the Region's certificates through ListCertificates (following every `nextMarker`), creates one with CreateKeysAndCertificate and shows its private key once, and for the selected certificate reads DescribeCertificate, ListAttachedPolicies and ListPrincipalThings, changes its status, attaches and detaches policies and deletes it.

`internal/aws/catalog/iot_certificates_test.go` covers the wire shapes, refusals without side effects, limits, a restart and an upgrade from a database without the certificate tables, Region isolation, allow and deny decisions, pagination tokens, concurrent attachments and the HTTP 501 operations. `test/e2e/catalog_fixtures/iot.json` runs the certificate workflow for two teams through `test/e2e/aws_catalog_fixtures.py`. `test/e2e/iot_certificates.py` drives the workflow with boto3 against the built binary across a restart; no CI step runs it, so it is run by hand. The finite model `formal/IoTCertificateAttachments.tla` checks authorization, refused-request frames, live attachments, Region isolation, the policy quota, exclusive things, final revocation and the deletion guards; it is not a proof of the implementation.
