# AWS IoT Core certificates, policies, things and messages

This page covers the part of AWS IoT Core (issue #153) that the simulator serves natively: X.509 client certificates, the policies attached to them, the things they are attached to, and [messages](#messages) between MQTT clients and the SDK. Each team runs its own process, SQLite database and token authority. The certificate operations use the AWS IoT REST JSON protocol of the pinned botocore 1.41.6 model, signed for service `iot`; the message operations belong to its `iot-data` model, signed for `iotdata`. Certificates, attachments, things and policies belong to the Region the request is signed for and are invisible from other Regions.

## What is not served

No device connects with a certificate: the simulator accepts no TLS client certificate, so a registered certificate cannot open a connection, whatever its status, and an AWS IoT policy attached to it never authorizes one. MQTT clients sign in with IAM credentials and IAM policies decide what they may do. Registering a certificate and attaching policies and things on one side, and publishing and subscribing on the other, are therefore two separate features here, not one chain. [Device Defender audits](aws-iot-device-defender.md) read the stored certificates and policies. The rules engine and device shadows do not exist. RegisterCertificate, RegisterCACertificate, CreateCertificateFromCsr, certificate transfers, CreatePolicyVersion, AttachPrincipalPolicy, ListThingPrincipalsV2, CreateTopicRule and the other unbound AWS IoT operations answer HTTP 501 `UnknownOperationException`.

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

A message comes from the `Publish` operation or an MQTT client and reaches every MQTT client of the same Region whose topic filter matches. Nothing leaves the process and no other port opens.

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

A client that can send a header may use the local access token instead: any other `TCSIM…` access key in the URL is a dummy whose signature is not verified, and `X-Simulator-Token` names the identity, as for the other services. A page in a browser must have the simulator's own origin, because the simulator refuses requests of other origins.

The credential is checked again for every packet and delivery, so an expired token or session, or a changed role, ends or limits a connection that is already open.

### Rules and limits

- Topic names and filters hold at most 256 bytes of UTF-8 and 7 forward slashes, and a payload 128 KB. `+` stands for one level and `#` for the last ones; `sensor/#` matches `sensor/` and `sensor/a` but not `sensor`, [as AWS documents](https://docs.aws.amazon.com/iot/latest/developerguide/topics.html). Topics that begin with `$` are refused.
- A connection takes 50 subscriptions, 8 per SUBSCRIBE, and 100 QoS 1 messages that it has not acknowledged. The keep-alive is 30 to 1200 seconds, a client ID has 1 to 128 bytes, and a WebSocket lasts at most 24 hours. A second connection with the same client ID ends the first. These are [documented quotas](https://docs.aws.amazon.com/general/latest/gr/iot-core.html).
- Simulator choices: 100 connections per team, 1000 retained messages per Region and 32 MiB of their payloads. For a client that reads slowly 100 messages or 1 MiB wait. Beyond them it misses QoS 0 messages, and a QoS 1 message ends its connection; no publisher and no other client waits for it. A message that matches several subscriptions of a client is sent once.
- A retained message is stored and survives a restart. It is sent for a filter that equals its topic, not for one with a wildcard, and an empty retained message deletes it, as AWS documents. Connections, subscriptions and undelivered messages end with the process.
- A denied client gets CONNACK 5, and a denied, invalid or QoS 2 subscription SUBACK `0x80`. A denied or invalid message, or one with QoS 2, closes the connection without PUBACK, and the WebSocket close frame carries the reason. A message the client may not receive is skipped. How AWS reports these cases is documented only in part; the choices are the simulator's.
- A Will needs the permissions of a publisher when the client connects and again when it is published. It is published when the connection ends without DISCONNECT, except when the simulator stops.

Not served: X.509 client certificates and MQTT over TLS on its own port, custom authorizers, Amazon Cognito identities, MQTT 5, persistent sessions (`cleanSession` 0 is refused), QoS 2, redelivery of messages that were not acknowledged, shared subscriptions, lifecycle events, DeleteConnection, the rules engine (Basic Ingest) and device shadows. The operations among them answer HTTP 501.

`internal/server/iot_mqtt_test.go` runs a signed client, the Publish operation and a participant's client against one server. `test/e2e/catalog_fixtures/iot-data.json` covers the three operations with boto3.

## Known differences outside this change

These belong to the generic catalog engine and were present before this change:

- The served OpenAPI document for `iot` lists only the responses 200, 400, 403 and 404. The wire also answers 406 (`CertificateStateException`), 409 (`DeleteConflictException`, `ResourceAlreadyExistsException`) and 410 (`LimitExceededException`) as described above.
- CreatePolicy accepts a tag key that starts with the reserved prefix `aws:` and answers 200.

## Authorization

Each operation is authorized as the IAM action of its own name, on the resource the service authorization reference lists: the certificate ARN `arn:aws:iot:<region>:<account>:cert/<certificateId>` for DescribeCertificate, UpdateCertificate, DeleteCertificate, AttachPolicy, DetachPolicy, AttachThingPrincipal, DetachThingPrincipal and ListPrincipalThings; the policy ARN for ListTargetsForPolicy and DeletePolicy; the thing ARN for ListThingPrincipals; `*` for CreateKeysAndCertificate, RegisterCertificateWithoutCA, ListCertificates and ListAttachedPolicies. CreatePolicy with tags is also authorized as `iot:TagResource` on the new policy ARN, the dependent action the reference lists. Authorization comes before any read, so a denied caller cannot tell whether a certificate exists. A denial answers `AccessDeniedException` with HTTP 403, as for every AWS IoT operation of the simulator; the AWS IoT API reference pages list `UnauthorizedException` (401) instead, and the simulator does not use it. The `iot:thingArn` condition key of the attach operations is not evaluated. [Actions, resources and condition keys for AWS IoT](https://docs.aws.amazon.com/service-authorization/latest/reference/list_awsiot.html)

## Console and tests

Open **AWS service catalog** and select **AWS IoT**. The **IoT certificates** panel lists the Region's certificates through ListCertificates (following every `nextMarker`), creates one with CreateKeysAndCertificate and shows its private key once, and for the selected certificate reads DescribeCertificate, ListAttachedPolicies and ListPrincipalThings, changes its status, attaches and detaches policies and deletes it.

`internal/aws/catalog/iot_certificates_test.go` covers the wire shapes, refusals without side effects, limits, a restart and an upgrade from a database without the certificate tables, Region isolation, allow and deny decisions, pagination tokens, concurrent attachments and the HTTP 501 operations. `test/e2e/catalog_fixtures/iot.json` runs the certificate workflow for two teams through `test/e2e/aws_catalog_fixtures.py`. `test/e2e/iot_certificates.py` drives the workflow with boto3 against the built binary across a restart; no CI step runs it, so it is run by hand. The finite model `formal/IoTCertificateAttachments.tla` checks authorization, refused-request frames, live attachments, Region isolation, the policy quota, exclusive things, final revocation and the deletion guards; it is not a proof of the implementation.
