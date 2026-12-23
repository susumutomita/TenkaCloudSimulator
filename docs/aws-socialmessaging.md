# AWS End User Messaging Social

The simulator serves a bounded part of the AWS End User Messaging Social REST JSON API (model `socialmessaging` 2024-01-01, signing name `social-messaging`) against its own SQLite tables: linked WhatsApp Business Accounts (WABAs), their phone numbers, the WABA event destination, tags, and text messages in a local sink. State is kept per Region in the team's database and survives a restart.

Every WABA and phone number of the official API comes from Meta's embedded signup, and sending or receiving a WhatsApp message goes through Meta. The simulator never contacts Meta, WhatsApp or Amazon Connect. A documented local signup fixture stands in for Meta's part of the signup, a sent text message stays in a [local sink](#messages), the team operator supplies the messages of customers, and media and templates stay refused, see [Not implemented](#not-implemented). Issue: #96.

Sources read for this contract:

* The official service model of the pinned botocore 1.41.6: operations, members, length limits, patterns, errors and their HTTP status codes, and the documentation strings (for example the list of `dataLocalizationRegion` countries).
* The AWS service authorization reference for `social-messaging` (`https://servicereference.us-east-1.amazonaws.com/v1/social-messaging/social-messaging.json`).
* The API reference pages AssociateWhatsAppBusinessAccount, PutWhatsAppBusinessAccountEventDestinations, ListLinkedWhatsAppBusinessAccounts, TagResource and Common Errors.
* The user guide pages "Event destinations" (managing-event-destinations.html), "Add a message and event destination to AWS End User Messaging Social" (managing-event-destinations-add.html, which says "Amazon SNS FIFO topics are not supported") and "Quotas" (quotas.html), and the General Reference page "AWS End User Messaging endpoints and quotas" (end-user-messaging.html).
* For messages: the API reference page SendWhatsAppMessage and the user guide pages linked in [Messages](#messages).

The user guide's table of contents (`toc-contents.json`) and its WABA and phone number pages were read on 2026-12-11: managing-whatsapp-waba.html, managing-waba_steps.html, managing-waba-add_steps.html, whatsapp-business-account.html, whatsapp-managing-phone-numbers.html, managing-phone-numbers_body.html, managing-phone-numbers-add.html, managing-phone-numbers-status.html, managing-phone-numbers-id.html and getting-started-whatsapp.html. None of them defines the `registrationStatus` values (`COMPLETE`, `INCOMPLETE`) or says what AWS does to phone numbers on disassociation; the closest statement is that a phone number whose console status is "Incomplete setup" can be finished with "Complete setup" (managing-phone-numbers-status.html). Both are therefore not verified, and the choices below are the simulator's.

## Operations

| Operation | Behaviour |
| --- | --- |
| AssociateWhatsAppBusinessAccount | Local signup fixture in two calls, see below. |
| GetLinkedWhatsAppBusinessAccount | WABA by `waba-<id>` or its ARN, with its phone numbers. |
| ListLinkedWhatsAppBusinessAccounts | Linked WABAs of the Region in link order, paginated. |
| GetLinkedWhatsAppBusinessAccountPhoneNumber | Phone number by `phone-number-id-<id>` or its ARN, with its WABA id. |
| PutWhatsAppBusinessAccountEventDestinations | Stores or clears the single event destination. |
| DisassociateWhatsAppBusinessAccount | Removes the WABA, its phone numbers, their tags and their messages. |
| [SendWhatsAppMessage](https://docs.aws.amazon.com/social-messaging/latest/APIReference/API_SendWhatsAppMessage.html) | Stores a text message in the local sink of its phone number, see [Messages](#messages). |
| TagResource, UntagResource, ListTagsForResource | Tags of linked WABAs and phone numbers. |

Every other official operation answers HTTP 501 `UnknownOperationException`: PostWhatsAppMessageMedia, GetWhatsAppMessageMedia, DeleteWhatsAppMessageMedia, CreateWhatsAppMessageTemplate, CreateWhatsAppMessageTemplateFromLibrary, CreateWhatsAppMessageTemplateMedia, GetWhatsAppMessageTemplate, ListWhatsAppMessageTemplates, UpdateWhatsAppMessageTemplate, DeleteWhatsAppMessageTemplate and ListWhatsAppTemplateLibrary.

## Local signup fixture

The API reference says AssociateWhatsAppBusinessAccount "is only used through the AWS console during sign-up". Its input has two optional members, `signupCallback` (Meta's access token) and `setupFinalization`; the simulator requires exactly one of them per call.

1. `signupCallback` with `accessToken` set to `tcsim-local-whatsapp-signup-NN`, where `NN` is `00` to `99`, and no `callbackUrl`. Any other token answers `InvalidParametersException` (HTTP 400), because the simulator cannot ask Meta about it. The answer carries `statusCode` 200 and `signupCallbackResult` with a new `associateInProgressToken` and one entry in `linkedAccountsWithIncompleteSetup`: a new `wabaId` (`waba-` and 32 hex digits), `registrationStatus` `INCOMPLETE` and one unregistered phone number with a new `phoneNumberId` (`phone-number-id-` and 32 hex digits).
2. `setupFinalization` with that `associateInProgressToken`, `phoneNumbers` holding exactly the returned phone number id with a `twoFactorPin`, and optionally `waba` with the returned `id`, `tags` and `eventDestinations`. The WABA is then linked with `registrationStatus` `COMPLETE` and the answer is `statusCode` 200.

The fixture number is `+1206555 01NN` (for example `+12065550107` for `NN` 07), from the North American 555-0100 to 555-0199 range that is reserved for fictional use; `displayPhoneNumber` shows it as `+1 206-555-01NN`. Values that only Meta could supply are not invented: `accountName`, `wabaName`, `displayPhoneNumberName` and `qualityRating` are empty strings, and the Meta WABA id (`wabaId` in reads, the key of `linkedAccountsWithIncompleteSetup`) and `metaPhoneNumberId` are local ids starting with `local-`.

Rules of the fixture, all answering `InvalidParametersException` unless stated:

* A token links once, only in the Region that issued it, and expires one hour after the signup callback (a simulator choice). At most 25 unexpired signups are kept per Region (a simulator choice); one more answers `LimitExceededException`.
* `phoneNumberParent` (adding a number to an already linked WABA) is refused: the fixture always creates a new WABA. More or fewer than one phone number is refused.
* A fixture number already linked in the Region cannot be signed up or linked again until its WABA is disassociated. Each Region links its own copy.
* At most 25 WABAs are linked per Region, the documented default quota ("WhatsApp Business Account (WABA) | 25 per Region" on the quotas page); the finalization beyond it answers `LimitExceededException` (HTTP 400).
* `twoFactorPin` must meet the model's length (1 to 6 characters, otherwise `ValidationException`) and is never stored. `dataLocalizationRegion` must be one of the countries the model documents: AU, ID, IN, JP, SG, KR, DE, CH, GB, BR, BH, ZA, AE, CA (otherwise `ValidationException`).

## Event destinations

The user guide says "An event destination is an Amazon SNS topic or Connect Customer instance" and each WABA can have one. PutWhatsAppBusinessAccountEventDestinations and the `waba.eventDestinations` of a finalization accept at most one entry whose `eventDestinationArn` is an SNS standard topic ARN (`arn:aws:sns:REGION:ACCOUNT:NAME`; a FIFO topic, whose name ends in `.fifo`, is refused because the user guide page on adding an event destination says "Amazon SNS FIFO topics are not supported") or an Amazon Connect instance ARN (`arn:aws:connect:REGION:ACCOUNT:instance/ID`), with an optional IAM `roleArn`; any other ARN answers `InvalidParametersException`. An empty list clears the destination. Whether the topic or instance exists is not checked when the destination is stored. An SNS destination receives the event of every customer message that the operator supplies (next section); nothing is ever sent to Amazon Connect.

## Messages

### Sending

SendWhatsAppMessage never hands a message to WhatsApp. It stores the message in the local sink of `originationPhoneNumberId` (the `phone-number-id-<id>` form or the ARN) and answers a new `messageId`, which means stored, not sent.

* `message` is one JSON object of at most 64 KiB (a simulator limit) with `messaging_product` `whatsapp`, `to` (a phone number of 7 to 15 digits, optionally with `+`), `text.body` (1 to 4096 characters) and optionally `type` `text`, `recipient_type` `individual`, `text.preview_url`, `context.message_id` and `biz_opaque_callback_data`. Any other member or message type is refused with `InvalidParametersException` (HTTP 400) and nothing is stored: templates and media need Meta, and reactions, read receipts, locations, contacts and interactive messages are not implemented.
* `metaApiVersion` is `v20.0` or later. The [General Reference](https://docs.aws.amazon.com/general/latest/gr/end-user-messaging.html) lists "Version 20 and later" for every Region.
* The [user guide](https://docs.aws.amazon.com/social-messaging/latest/userguide/whatsapp-send-message.html) allows text only while a 24-hour customer service window is open. The simulator does not enforce the window. The sink shows both directions with their times.
* No [status or handover event](https://docs.aws.amazon.com/social-messaging/latest/userguide/managing-event-destinations-generated.html) (`accepted`, `sent`, `delivered`, `read`, `failed`) is produced, because nothing is handed over.

### The operator's sink

No AWS API returns a sent message or creates a customer message. The team operator (the administrator token) uses `/_simulator/v1/social/sink/<region>/<phone-number-id-...>/messages`; participants get HTTP 403.

* `GET` returns `{"messages": [...]}`, newest first, with `messageId`, `direction` (`OUTBOUND` or `INBOUND`), `customer`, `payload`, `recordedAt` and, for an inbound message, `snsMessageId`.
* `DELETE` clears the messages of the phone number (HTTP 204).

The newest 100 messages per phone number are kept (a simulator limit), across restarts, and are deleted when the WABA is disassociated.

### Receiving

The team operator supplies a customer's text message, in place of Meta's webhook, with `POST /_simulator/v1/social/inbound` and `{"region": "us-east-1", "phoneNumberId": "phone-number-id-...", "from": "+14255550150", "text": "Hi", "profileName": "Diego"}`; `profileName` is optional.

The message is published on the SNS topic of the WABA in the documented [event format](https://docs.aws.amazon.com/social-messaging/latest/userguide/managing-event-destination-dlrs.html): the `context` header, `aws_account_id`, `message_timestamp`, `messageId`, and `whatsAppWebhookEntry`, a JSON string with the WhatsApp message. The WhatsApp message id starts with `wamid.local-`; the Meta ids are the local ids of the signup. SNS stores the message and puts the notification into subscribed SQS queues, in the same transaction as the sink record, and `POST` answers `messageId` and `snsMessageId`.

The topic must exist in the same Region and its [policy](sns.md#service-topic-policies) must allow `social-messaging.amazonaws.com` to call `SNS:Publish`, as the [user guide](https://docs.aws.amazon.com/social-messaging/latest/userguide/managing-event-destinations-add.html) describes. If the WABA has no SNS destination, the topic is missing or its policy does not allow the service, or a queue cannot take the notification, `POST` answers HTTP 409 with the reason and nothing is stored. The `roleArn` of an SNS destination is stored but not used: the user guide describes the role for Connect and a topic policy for SNS. SQS queue policies are not evaluated; the operator's request authorizes the fanout.

## Reads and pagination

GetLinkedWhatsAppBusinessAccount and GetLinkedWhatsAppBusinessAccountPhoneNumber take the documented `waba-<id>` or `phone-number-id-<id>` form or the ARN of the resource (`arn:aws:social-messaging:REGION:ACCOUNT:waba/ID`, `.../phone-number-id/ID`). An id of another Region or account answers `ResourceNotFoundException` (HTTP 404). `linkDate` is epoch seconds with milliseconds on the wire.

ListLinkedWhatsAppBusinessAccounts returns 100 accounts per page unless `maxResults` (1 to 100) says otherwise; the API reference states no default, so 100 is the simulator's choice. `nextToken` is bound to the Region and signed with a key held by the running process: a token from another Region, an altered token or a token issued before a restart answers `ValidationException`.

## Tags

TagResource adds or overwrites tags, UntagResource removes the named keys (absent keys are ignored) and ListTagsForResource returns them sorted by key. Each answers `statusCode` 200. The ARN must be a linked WABA or phone number of the request's Region and account; anything else answers `InvalidParametersException`, because these operations model no not-found error. Keys follow the model (1 to 128 characters, values up to 256); a repeated key in one request answers `ValidationException`. A key starting with `aws:` in any case is refused with `ValidationException`, because AWS reserves that prefix for its own tags (AWS general tagging rules); this applies to TagResource and to the tags of a finalization. Only that exact prefix is reserved: `aws`, `awsx`, `aws-foo` and `x:aws:y` are ordinary keys. A key with a space before the prefix (` aws:z`) or before the colon (`aws :z`) is accepted too; no AWS source says whether AWS refuses these, so this is not verified. At most 50 tags are kept per resource, a simulator choice because no tag quota is documented.

## Authorization

Each operation is authorized as `social-messaging:<Operation>` on the resource the service authorization reference names: the `waba` ARN, the `phone-number-id` ARN (also for SendWhatsAppMessage), the given `resourceArn` for the tag operations, and `*` for AssociateWhatsAppBusinessAccount and ListLinkedWhatsAppBusinessAccounts. The authorization reference lists `social-messaging:TagResource` and `iam:PassRole` as further actions of AssociateWhatsAppBusinessAccount and `iam:PassRole` for PutWhatsAppBusinessAccountEventDestinations. A finalization that sets WABA or phone number tags therefore also requires `social-messaging:TagResource` on each tagged new ARN, and an event destination with a `roleArn` requires `iam:PassRole` on that role. Authorization comes before any lookup, so a denied caller learns nothing about whether a resource exists. A denial answers `AccessDeniedException` with HTTP 403 (Common Errors page) and changes nothing. IAM condition keys (`aws:RequestTag`, `aws:ResourceTag`, `aws:TagKeys`, `iam:PassedToService`) are not evaluated.

## Regions

The General Reference lists the service in 34 Regions, which include every Region the simulator serves (us-east-1, us-west-2, ap-northeast-1, eu-west-1), so no Region is refused. Regions are isolated: WABAs, phone numbers, signup tokens and page tokens of one Region are not visible from another.

## Not implemented

* Media (Post/Get/DeleteWhatsAppMessageMedia) and templates (the template operations and the template library). These deliver to or read from Meta and answer HTTP 501.
* Message types other than text, message status and handover events, the customer service window, delivery to Amazon Connect or to the default EventBridge event bus.
* `callbackUrl`, `phoneNumberParent`, request-rate quotas and FIPS endpoints.
* CloudFormation resources.

## Verification

* `go test ./internal/aws/catalog/ -run TestSocialMessaging` covers the wire shapes, refusals without side effects, the quota and pending limit, token expiry well past one lifetime, pagination tokens, Region isolation, allow, implicit deny and explicit deny for every action including `TagResource` and `iam:PassRole`, a signup row swapped during authorization, concurrent writes, damaged rows, storage faults and a restart.
* `go test ./internal/server/ -run TestSocialMessages` sends as a participant with and without permission, reads and clears the sink as the operator, and follows a customer message through the topic policy, SNS and SQS.
* `test/e2e/catalog_fixtures/socialmessaging.json` runs in `test/e2e/aws_catalog_fixtures.py` against two built binaries, with a restart. `test/e2e/social_messaging.py` drives the same workflow with boto3 and is run by hand; no CI step runs it.
* `formal/SocialMessagingLink.tla` is a finite model of the signup, finalization and disassociation rules, not of messages, and not a proof of the Go code.
* The console's AWS service catalog shows the linked WABAs of the Region and the phone numbers of the selected one; it does not link or change anything.
