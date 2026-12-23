# AWS End User Messaging Push

AWS End User Messaging Push is the push notification part of the former Amazon Pinpoint. It keeps the Pinpoint REST API: model `pinpoint` (API version 2016-12-01, rest-json), signing name and IAM prefix `mobiletargeting`. The simulator stores projects, the GCM (Firebase Cloud Messaging) and APNs channels of a project, and sends push messages to device addresses into a local sink. Nothing is sent to Apple, Google or a device.

Issue: #94. Sources read on 2026-12-13: the pinned botocore 1.41.6 model, the service authorization reference (`https://servicereference.us-east-1.amazonaws.com/v1/mobiletargeting/mobiletargeting.json`), and these AWS pages: "Amazon Pinpoint end of support", "What is AWS End User Messaging Push?", "Creating an application and enabling push channels", "Amazon Pinpoint quotas", "Sending a message" (developer guide), and the API reference pages "Apps", "APNs Channel", "GCM Channel", "Endpoint" and "Messages".

## End of Amazon Pinpoint

"Amazon Pinpoint end of support" says: "Support for Amazon Pinpoint ended on October 30, 2026. Amazon Pinpoint stopped accepting new customers on May 20, 2025. Amazon Pinpoint engagement features (endpoints, segments, campaigns, journeys, and analytics) are no longer available." Its capability table lists push channels as "Supported for all accounts", `SendMessages` as "Supported for the channels that remain available to your account", and both `SendUsersMessages` and "Sending to a stored endpoint ID" as "Not supported". It also says "Your apps, projects, and channel configurations stay the same."

The issue's initial scope named device endpoints. Because AWS retired stored endpoints on that date, the simulator does not offer them: `UpdateEndpoint`, `GetEndpoint`, `DeleteEndpoint`, `UpdateEndpointsBatch`, `GetUserEndpoints` and `DeleteUserEndpoints` answer HTTP 501, and a `SendMessages` request with `Endpoints` is refused with 400 `BadRequestException`. Devices are addressed by their push token in `Addresses`, which AWS still supports.

## Operations

| Operation | IAM action and resource | Behaviour |
| --- | --- | --- |
| [`CreateApp`](https://docs.aws.amazon.com/pinpoint/latest/apireference/apps.html), [`GetApp`](https://docs.aws.amazon.com/pinpoint/latest/apireference/apps-application-id.html), [`DeleteApp`](https://docs.aws.amazon.com/pinpoint/latest/apireference/apps-application-id.html) | `mobiletargeting:<Operation>` | Unchanged generic project rows; `DeleteApp` also removes the project's channels and delivery records. `CreateApp` refuses `tags` because the tagging APIs are not implemented. |
| [`GetApps`](https://docs.aws.amazon.com/pinpoint/latest/apireference/apps.html) | `GetApps` on `arn:aws:mobiletargeting:<region>:<account>:apps/*` | All projects of the Region in creation order. `PageSize` must be a positive integer; without it every project is returned (at most 100, see quotas). `Token` is the creation sequence of the last project of the previous page (a simulator token), so a project deleted between pages neither repeats nor shifts the rest. |
| [`UpdateGcmChannel`](https://docs.aws.amazon.com/pinpoint/latest/apireference/apps-application-id-channels-gcm.html), [`GetGcmChannel`](https://docs.aws.amazon.com/pinpoint/latest/apireference/apps-application-id-channels-gcm.html), [`DeleteGcmChannel`](https://docs.aws.amazon.com/pinpoint/latest/apireference/apps-application-id-channels-gcm.html) | the action on `arn:...:apps/<project-id>/channels/gcm` | See channels. |
| [`UpdateApnsChannel`](https://docs.aws.amazon.com/pinpoint/latest/apireference/apps-application-id-channels-apns.html), [`GetApnsChannel`](https://docs.aws.amazon.com/pinpoint/latest/apireference/apps-application-id-channels-apns.html), [`DeleteApnsChannel`](https://docs.aws.amazon.com/pinpoint/latest/apireference/apps-application-id-channels-apns.html) | the action on `arn:...:apps/<project-id>/channels/apns` | See channels. |
| [`SendMessages`](https://docs.aws.amazon.com/pinpoint/latest/apireference/apps-application-id-messages.html) | `SendMessages` on `arn:...:apps/<project-id>/messages` | See sending. |

The service authorization reference lists no dependent actions for these operations except `CreateApp`, which lists `mobiletargeting:TagResource`; the simulator refuses tagged creates, so that action is never needed. Every other operation of the pinned model, including the other channels (APNs sandbox and VoIP, Baidu, ADM, email, SMS, voice), templates, events, segments, campaigns, journeys, `SendUsersMessages`, `GetChannels` and the tagging APIs, answers HTTP 501 `UnknownOperationException`.

Authorization happens before any read: a denied caller gets HTTP 403 `ForbiddenException` (the status and code every API reference page lists) whether or not the project exists, and nothing changes. A missing project or channel is HTTP 404 `NotFoundException`; invalid input is HTTP 400 `BadRequestException`. All error bodies carry `Message`. Text members containing control characters other than tab and line breaks are refused with `BadRequestException` (a simulator rule; the model has no patterns for them).

Projects and everything under them are Regional: a project ID sent to another Region's endpoint is not found there.

## Channels

`UpdateGcmChannel` and `UpdateApnsChannel` create the channel on first use and update it afterwards; `Delete*Channel` returns the last settings and removes them. Both return HTTP 200, as the API reference lists.

- GCM (FCM): `DefaultAuthenticationMethod` is `KEY` or `TOKEN` and defaults to `KEY` (documented: 'Defaults to "KEY"'). `KEY` needs `ApiKey`; `TOKEN` needs `ServiceJson`, which must be exactly one JSON object. "Creating an application and enabling push channels" offers "Token credentials (recommended)" with the service JSON file and "Key credentials" with an API key; the simulator accepts both because no AWS page read says the API key is refused.
- APNs: certificate credentials are `Certificate` with `PrivateKey`; token credentials are `TokenKey`, `TokenKeyId`, `TeamId` and `BundleId` (the guide lists key ID, bundle identifier, team identifier and the .p8 key). A partial set is refused. `DefaultAuthenticationMethod` is `CERTIFICATE` or `TOKEN` (case-insensitive), the values the model gives for `APNSMessage.PreferredAuthenticationMethod`; the API reference text for the channel request says "KEY or TOKEN" and for the response "key or certificate", which disagree, so `KEY` is not accepted. When omitted on a new channel, the method is `TOKEN` if only token credentials are sent and `CERTIFICATE` otherwise (simulator choice).
- Credentials are never stored or returned. Only which kinds were supplied is kept (`HasFcmServiceCredentials`, `HasTokenKey`). A later update may omit credentials it already supplied, but switching the method needs that method's credentials in this or an earlier request (simulator rule; not verified against AWS). Credentials are not checked with Apple or Google.
- A new channel without `Enabled` is enabled (simulator choice). `Version` starts at 1 and grows by one per update. `IsArchived` is always false. `LastModifiedBy`, the deprecated `Id`, `HasCredential` ("Not used") and `Credential` are not returned.

## Sending

`SendMessages` accepts up to 100 addresses ("You can send a direct message to as many as 100 recipients"). Each address needs `ChannelType` `GCM` or `APNS`. Supported members are `DefaultMessage`, `DefaultPushNotificationMessage`, `GCMMessage`, `APNSMessage`, `Context`, `TraceId`, and per address `BodyOverride`, `TitleOverride`, `RawContent` and `Context`. The rendered payload of an address is the members of `DefaultMessage`, then `DefaultPushNotificationMessage`, then the channel message, then the overrides; `RawContent` (one JSON object) replaces all of them, as the model documents. The two `Context` maps are merged.

Refused with 400 `BadRequestException`, recording nothing: `Endpoints`, `TemplateConfiguration`, `Substitutions` at any level, the email, SMS, voice, ADM and Baidu messages, any other channel type, no addresses, more than 100 addresses, `RawContent` that is not one JSON object, and a rendered payload (the JSON of the message members and context) over 4096 bytes, after the documented "4 KB per message" APNs and FCM payload quotas. Refusing the whole request for an oversized payload is a simulator choice.

Results, one per address, in `Result`:

- The channel of that type exists and is enabled: `DeliveryStatus` `SUCCESSFUL`, `StatusCode` 200, a new `MessageId`. This means the payload was written to the local sink; no device was contacted.
- Otherwise: `PERMANENT_FAILURE`, `StatusCode` 400, no `MessageId`. AWS documents only "Make sure that the push channel is enabled for the project that you choose"; the status code and message for this case are simulator choices.
- `THROTTLED`, `TEMPORARY_FAILURE`, `UNKNOWN_FAILURE`, `OPT_OUT` and `DUPLICATE` are never produced. The API reference states that `SendMessages` does not use `OPT_OUT`.

## Local delivery records

Every address result is stored as a local delivery record: request ID, message ID (successful only), address, channel type, delivery status, status code and message, trace ID, the rendered payload and the time. No AWS API returns sent messages, so the team operator reads them at

- `GET /_simulator/v1/push/sink/<region>/<project-id>/messages` (newest first, `{"messages": [...]}`), and clears them with
- `DELETE` on the same path (HTTP 204).

Participants and console scopes get 403; another Region or project gets 404. The newest 100 records per project are kept and older ones are removed in the same transaction as the send (simulator retention bound). Records and channels are deleted with their project. The Cloudscape console's Push panel lists projects (following every `NextToken`), shows and saves channels, sends a message and reads and clears these records.

## Quotas

- Projects: "In each AWS Region, you can have up to 100 projects" (Amazon Pinpoint quotas). The 101st `CreateApp` in a Region is refused with 400 `BadRequestException` (the model has no limit exception).
- 100 recipients per `SendMessages` and 4 KB per APNs and FCM message, as above.
- The newest 100 delivery records per project (simulator choice).
- Request rates (for example 4,000 `SendMessages` per second) are not enforced.

## State, restart and teams

Channels (`aws_push_channels`) and delivery records (`aws_push_messages`) are SQLite tables that reference the project's catalog row with `ON DELETE CASCADE`, so they survive a restart and belong to the team's own process and database. Project rows written by the previous release (the generic `CreateApp`) load unchanged; nothing is written at start-up. Writes run in one transaction after authorization; concurrent channel updates and sends serialize without errors.

## Verification

- `internal/aws/catalog/pinpoint_push_test.go`: wire shapes, refusals without side effects, the 100-address and 4 KB bounds, IAM allow and explicit deny per action and resource, denial before disclosure, Region isolation, restart, rows of the previous release, `GetApps` paging, retention, concurrency, damaged rows, 501 for unbound operations, and the 403 `ForbiddenException` of the wire and the served reference.
- `internal/server/push_sink_test.go`: the operator-only sink route, two teams, restart, and a participant's implicit deny, explicit deny and allow through the real server.
- `test/e2e/catalog_fixtures/pinpoint.json` (run by `test/e2e/aws_catalog_fixtures.py`) and `test/e2e/push_messaging.py` drive the built binary with boto3, including a restart. `push_messaging.py` also reads the channels and the delivery records in the console and sends GetGcmChannel from the API reference; the `service-scripts` job of a manual CI run starts it.
- `formal/PushLocalSink.tla` is a finite model of delivery status against the channel state, the retention bound, refusals that change nothing, Region isolation and removal with the project. It is not a proof of the implementation.
- `tools/console/test/push-messaging.test.mjs` covers the console's paging, selection changes and per-section errors.
