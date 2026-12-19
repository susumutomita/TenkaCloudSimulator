# AWS End User Messaging SMS

The simulator serves sender IDs, pools of sender IDs, configuration sets, opt-out lists, `SendTextMessage` into a local sink and message feedback of AWS End User Messaging SMS. State lives in the team's SQLite database. No message leaves the process: there is no carrier, phone number, registration, event destination or price.

This page records what the pinned official model (botocore 1.41.6, service `pinpoint-sms-voice-v2`, API version 2022-03-31, AWS JSON 1.0, target prefix `PinpointSMSVoiceV2`, signing name `sms-voice`, 91 operations) and the AWS documentation fix, what the simulator decides for itself, and what could not be checked. The AWS pages were read on 2026-12-11.

The service is in support. The Amazon Pinpoint user guide page "Amazon Pinpoint end of support" states that support for Amazon Pinpoint ended on October 30, 2026 and that the APIs related to SMS and voice "are not impacted by this change and are supported by AWS End User Messaging".

## Operations

| Operation | Status | Notes |
| --- | --- | --- |
| CreateConfigurationSet, DescribeConfigurationSets, DeleteConfigurationSet | Served | Unchanged generic records. Event destinations and defaults cannot be set. |
| CreateOptOutList, DescribeOptOutLists, DeleteOptOutList | Served | Unchanged generic records. The name `Default` is reserved. No opted-out number can be stored. |
| TagResource, UntagResource, ListTagsForResource | Served | By ARN, for configuration sets, opt-out lists, sender IDs and pools. At most 50 tags per resource (the simulator's bound; the model allows 200). See "Tags". |
| RequestSenderId | Served | See "Sender IDs". |
| DescribeSenderIds | Served | All sender IDs of the Region, or the named `SenderIds` (a sender ID or its ARN with `IsoCountryCode`). `Filters` and `Owner` are refused. |
| ReleaseSenderId | Served | Refused while the sender ID is in a pool. |
| CreatePool | Served | From one existing sender ID. See "Pools". |
| DescribePools | Served | All pools of the Region, or the named `PoolIds` (ID or ARN). `Filters` and `Owner` are refused. |
| DeletePool | Served | Removes the pool and its associations and answers `Status` `DELETING`; the deletion is complete when the call returns. |
| AssociateOriginationIdentity, DisassociateOriginationIdentity | Served | Sender IDs only. |
| ListPoolOriginationIdentities | Served | `Filters` is refused. `NumberCapabilities` is `["SMS"]` for every sender ID. |
| SendTextMessage | Served | Into the local sink only. See "Sending". |
| PutMessageFeedback | Served | See "Message feedback". |
| The other 71 operations of the model, among them RequestPhoneNumber, DescribePhoneNumbers, UpdatePool, UpdateSenderId, SendVoiceMessage, SendMediaMessage, PutOptedOutNumber, CreateEventDestination, SetDefaultMessageType, SetDefaultMessageFeedbackEnabled, DescribeAccountAttributes, CreateRegistration, CreateProtectConfiguration, PutResourcePolicy | HTTP 501 `UnknownOperationException` | Not implemented. |

A name that the pinned model does not have answers HTTP 400 `UnknownOperationException`.

The service has no operation that returns a message. Message records are read by the team operator at a simulator endpoint, see "The local sink".

## Sender IDs

`RequestSenderId` takes the caller's `SenderId` and `IsoCountryCode`, so the simulator invents no identifier. Phone numbers are not served, because `RequestPhoneNumber` returns a number that AWS assigns.

- Countries. The simulator accepts the 22 countries that have both a destination simulator phone number (user guide page "Simulator phone numbers") and "Yes" in the "Supports Sender IDs" column of the user guide page "Supported countries and regions for SMS messaging": AT, CH, CZ, DE, DK, EE, FI, FR, HK, IL, IT, JE, LU, MX, NL, NO, PK, PL, PT, RO, SE, SG. For the countries of the simulator table whose column says "No" (BE, BR, CA, CL, HU, TW, US) it answers `ValidationException` with `Reason` `SENDER_ID_NOT_SUPPORTED`; for those whose column says "Registration required" (AU, ES, GB, IN) `SENDER_ID_REQUIRES_REGISTRATION`. Every other country, including Sudan, which has a simulator number but no row on the countries page, answers `ValidationException` without a `Reason`: this is the simulator's bound, not an AWS rule. That AWS uses these two reasons for these two cases is the reading of their names in the model; it was not checked against AWS.
- Format. The model pattern is `[A-Za-z0-9_-]+`, 1 to 11 characters. The API reference page "RequestSenderId" adds: "The sender ID must contain at least one letter and cannot start or end with a hyphen". Note 11 of the countries page adds: "As of March 1, 2026, France does not support the dash character (-) in sender IDs. Sender IDs for France must only contain alphanumeric characters (a-z, A-Z, 0-9) without any special characters or spaces." The simulator follows the second sentence, so a French sender ID with a hyphen or an underscore is refused. Each rule answers `ValidationException` with `Reason` `FIELD_VALIDATION_FAILED`.
- Singapore. The countries page marks Singapore "Yes" but its note says AWS sends through sender IDs registered on the Singapore SMS Sender ID Registry (SSIR), and "If you do not register your sender ID any message sent using a sender ID will have its ID changed to LIKELY-SCAM". The simulator has no registration and records the sender ID as sent: this is a difference from AWS.
- `MessageTypes` is stored as sent; a repeated type is refused. The default of an omitted list is not documented, so an omitted list is stored empty, and such a sender ID cannot join a pool.
- `MonthlyLeasingPrice` is `"0.00"`. The user guide page "Sender IDs" says "There's no additional charge for using a sender ID"; the exact string AWS returns was not checked. The simulator charges nothing.
- `Registered` is `false`: the operation requests "a new sender ID that doesn't require registration".
- `DeletionProtectionEnabled` `true` is refused with `ValidationException`, because `UpdateSenderId`, the only way to turn it off, is not implemented.
- A second request for the same sender ID and country answers `ConflictException` with `Reason` `RESOURCE_ALREADY_EXISTS`. The reason AWS sends was not checked.
- Sender IDs are case-sensitive in the simulator. AWS does not document whether they are.

## Pools

- `CreatePool` needs an existing sender ID (`SenderId` with `IsoCountryCode`, or its ARN) and a `MessageType` the sender ID supports. The model says a pool "inherits its configuration from the specified origination identity" and, for an association, "If the origination identity configuration doesn't match the pool's configuration, an error is returned"; the simulator answers `ConflictException` with `Reason` `MESSAGE_TYPE_MISMATCH` in both operations. The exact error of AWS was not checked.
- A phone number ID or ARN answers `ResourceNotFoundException` with `ResourceType` `phone-number`: no phone number exists.
- The pool is `ACTIVE` when `CreatePool` returns. `TwoWayEnabled`, `SelfManagedOptOutsEnabled`, `SharedRoutesEnabled` and `DeletionProtectionEnabled` are `false`. `OptOutListName` is `Default`: the quotas page says "The required Default opt-out list counts against this quota", so every account has that list, but which list AWS reports for a pool made from a sender ID was not checked, and the simulator stores no opted-out number.
- Pool IDs are `pool-` and 32 hexadecimal characters, the form of the example in the user guide page "Delete a phone pool".
- `ReleaseSenderId` of a pool member answers `ConflictException` `SENDER_ID_ASSOCIATED_TO_POOL`. "A sender ID can be associated with multiple pools" (model).
- Associating a member again answers `ConflictException` `RESOURCE_ALREADY_EXISTS`. Disassociating a sender ID that is not a member, or the last member, answers `ConflictException` without a `Reason`. The user guide page "Delete a phone pool" says to "remove all but one of originators" before deleting; the model has `LAST_PHONE_NUMBER` only for phone numbers, and the reason for a last sender ID was not checked.
- `DeletePool` follows the model: "Deleting a pool disassociates all origination identities from that pool". The simulator does not require the caller to remove the other members first.

## Sending

`SendTextMessage` stores one message in the Region's local sink and returns its `MessageId` (a UUID; the form of AWS message IDs is not documented).

- Destination. `DestinationPhoneNumber` must be one of the 66 numbers of the table on the user guide page "Simulator phone numbers" whose event type is Success or Failure, with or without the leading `+`. AWS states that these numbers "stay within AWS End User Messaging SMS, so that messages are not sent over the carrier network". Any other number answers `ValidationException`. The United States number documented as "Random (returns either Success or Failure events)" is refused too.
- Outcome. The record's outcome is `SUCCESS` or `FAILURE`, the event type the table lists for the number. The page does not say which `TEXT_*` event types the numbers generate, so the simulator names none and produces no event.
- Origination identity. `OriginationIdentity` is required: the simulator does not choose an identity for the account. It is a sender ID, a sender ID ARN, a pool ID or a pool ARN. A bare sender ID is looked up for the destination's country. A sender ID ARN of another country answers `ValidationException` with `Reason` `INVALID_IDENTITY_FOR_DESTINATION_COUNTRY`. A pool sends with its first associated sender ID of the destination's country (the order is the simulator's choice; the user guide says a pool "chooses an appropriate origination identity"); a pool without one answers `ConflictException` `NO_ORIGINATION_IDENTITIES_FOUND`. Any other identity form answers `ResourceNotFoundException` (`phone-number`). Whether AWS uses these reasons here, and whether AWS delivers from a sender ID to a destination simulator number, was not checked: the simulator page describes sending from an origination simulator phone number.
- `ConfigurationSetName` (name or ARN) must exist and is recorded. `MessageType` is recorded and not compared with the identity. `MessageBody` is required by the simulator (the model does not require it) and must contain a character that is not white space, as the model pattern says, which Go's regular expressions cannot compile.
- Refused with `ValidationException`: `Keyword`, `MaxPrice`, `TimeToLive`, `Context`, `DestinationCountryParameters`, `ProtectConfigurationId` and `DryRun` `true`.
- Not modeled: opt-out checks, the SMS sandbox and verified destination numbers, spend limits, message parts and throughput.

## Message feedback

A message sent with `MessageFeedbackEnabled` `true` has a feedback record. A configuration set cannot enable feedback, because `SetDefaultMessageFeedbackEnabled` is not implemented.

| State | When |
| --- | --- |
| `PENDING` | From acceptance until a status is put or one hour passes. |
| `RECEIVED`, `FAILED` | Set by `PutMessageFeedback`. |
| `FAILED` | One hour after acceptance when no status was put. Model: "an hour after the message feedback record is set to FAILED"; user guide page "Message feedback": "If a message feedback status record isn't set to received after one hour it is then set as failed". |

The hour is evaluated against the engine clock when the record is read; nothing runs in the background and the stored row is not rewritten. `PutMessageFeedback` is accepted at any time and the last status is kept. The user guide recommends putting `FAILED` after the hour, so a status after the hour is documented; whether AWS lets a status be replaced was not checked. For an unknown message and for a message sent without feedback, the simulator answers `ResourceNotFoundException` with `ResourceType` `message`; the answer of AWS for the second case was not checked.

## The local sink

`GET /_simulator/v1/sms/sink/<region>/messages` lists the Region's messages, newest first. `GET .../messages/<MessageId>` returns one, `DELETE .../messages/<MessageId>` removes it and answers 204. The endpoint needs the team operator's token; a participant token answers 403. A record holds the message ID, destination, country, the sender ID ARN that sent, the pool and configuration set ARNs when used, the message type when sent, the body, the outcome, the acceptance time and the feedback state. A Region holds at most 100 messages (the simulator's bound); a further send answers `ServiceQuotaExceededException` until the operator deletes messages. Deleting a pool, sender ID or configuration set leaves the records.

## Quotas, paging and tokens

| Limit | Value | Source |
| --- | --- | --- |
| Sender IDs | 200 per Region | User guide page "Quotas": "Number of SenderIDs: 200 per account"; "each quota is Region-specific". `Reason` `SENDER_IDS_PER_ACCOUNT`. |
| Pools | 25 per Region | Same page: "Number of phone number pools: 25 per account". `Reason` `POOLS_PER_ACCOUNT`. |
| Origination identities per pool | 100 | Same page. `Reason` `ORIGINATION_IDENTITIES_PER_POOL`. |
| Configuration sets, opt-out lists | 25 per Region each | Same page. |
| Tags per resource | 50 | The simulator's bound. `Reason` `TAGS_PER_RESOURCE`. |
| Sink messages | 100 per Region | The simulator's bound. |
| Page size | `MaxResults` (1 to 100, model), default 100 | The default is the simulator's choice; AWS documents none. |

The request-rate quotas of the page are not enforced. A `NextToken` is bound to its operation, Region and other members; any other token answers `ValidationException` `INVALID_NEXT_TOKEN`. A `ClientToken` of `RequestSenderId`, `CreatePool`, `AssociateOriginationIdentity` or `DisassociateOriginationIdentity` replays the first result for an identical request for 24 hours and answers `ConflictException` for a different request or when the resource is gone; AWS does not document these answers.

## Tags

Tag keys and values follow the model (key 1 to 128 characters, value 0 to 256). In addition, `RequestSenderId`, `CreatePool`, `CreateConfigurationSet`, `CreateOptOutList` and `TagResource` refuse with `ValidationException` `FIELD_VALIDATION_FAILED`:

- a key that starts with `aws:` in any letter case. The Tag Editor page "Best practices and strategies" says "System created tags that begin with aws: are reserved for AWS use" and "You can't edit or delete a tag that begins with the aws: prefix"; the letter case rule is the simulator's reading.
- a NUL character in a key or a value. The model patterns (`.+`, `.*`) accept it; refusing it is the simulator's choice.

`UntagResource` does not apply these rules, so a key stored by an earlier release can still be removed.

## Errors and IAM

Every modeled error is HTTP 400 except `InternalServerException` (500), as the Errors section of the API reference pages (for example "SendTextMessage") states; this includes `AccessDeniedException`, and the served API reference says the same. `ResourceNotFoundException` and `ConflictException` carry `ResourceType` and `ResourceId`; `Reason` is sent where this page names one.

Actions and resources follow the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/sms-voice/sms-voice.json). Its `AuthorizedActions` add `sms-voice:TagResource` to `RequestSenderId`, `CreatePool`, `CreateConfigurationSet` and `CreateOptOutList`: when the request carries `Tags`, the simulator also checks `sms-voice:TagResource` on the new resource's ARN, and a denial stores nothing. A create without tags does not check it. The reference lists no other dependent action for the served operations.

| Operation | Resource checked |
| --- | --- |
| RequestSenderId | `*`; with `Tags`, also `sms-voice:TagResource` on `sender-id/<SenderId>/<IsoCountryCode>` |
| DescribeSenderIds, DescribePools | Each named ARN, or `arn:aws:sms-voice:<region>:<account>:sender-id/*` or `pool/*` for all |
| ReleaseSenderId | The sender ID, `sender-id/<SenderId>/<IsoCountryCode>` |
| CreatePool | The origination identity (the reference lists PhoneNumber and SenderId, not the pool); with `Tags`, also `sms-voice:TagResource` on the new `pool/<PoolId>` |
| CreateConfigurationSet, CreateOptOutList | `*` (the reference lists no resource type for them); with `Tags`, also `sms-voice:TagResource` on the new `configuration-set/<name>` or `opt-out-list/<name>` |
| DeletePool, ListPoolOriginationIdentities | The pool, `pool/<PoolId>` |
| AssociateOriginationIdentity, DisassociateOriginationIdentity | The pool and the sender ID |
| SendTextMessage | The origination identity: a sender ID or pool by name or ARN, any other ARN as given, and any other value as `phone-number/<OriginationIdentity>`; the last two then answer `ResourceNotFoundException`, since the simulator stores no phone numbers. AWS checks a phone number named in E.164 form under its `phone-number/<PhoneNumberId>` ARN, which the simulator cannot know, so a policy written for that ARN does not match here. The configuration set too when named |
| PutMessageFeedback | `message/<MessageId>` |

Authorization comes before any lookup, so a denied caller cannot learn whether a resource exists, and a refused call changes nothing.

## Console and tests

The catalog page of the service shows a panel with sender IDs, pools and their members, a send form and the local sink (operator only), in English and Japanese.

- `internal/aws/catalog/sms_voice_test.go` and `internal/server/sms_sink_test.go` run in `make before-commit`.
- `tools/console/test/sms-messaging.test.mjs` runs in the pull request CI step "Check native catalog service panels".
- `test/e2e/catalog_fixtures/pinpoint-sms-voice-v2.json` runs with `test/e2e/aws_catalog_fixtures.py` (`make e2e`).
- `test/e2e/sms_messaging.py` drives the workflow with boto3 against the built binary, with a second team, a participant and a restart. No CI step runs it; it is run by hand.
- `formal/SMSLocalSink.tla` is a finite model of refused writes, pool membership, the sink and the feedback hour. It is not a proof of the Go code.
