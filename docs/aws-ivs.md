# Amazon IVS channels, stream keys, playback keys and tags

Issue #225 adds IVS channels, stream keys, playback key pairs and tags to the existing playback restriction policies and recording configurations. They are rows of `aws_catalog_resources` in each team's SQLite database: kind `channel`, kind `streamKey` with the channel ID as parent, and kind `playbackKeyPair`. boto3, Scalar and the console use the same IVS REST JSON protocol (`POST /<Operation>`). Unsigned first-party requests (Scalar, the console) need `X-Simulator-Service: ivs`; the served API reference marks that header as required. The shapes come from the pinned botocore 1.41.6 model.

The simulator has no RTMPS, SRT or WebRTC ingest server, no transcoder and no playback server. No stream is ever live. Channels therefore report no `ingestEndpoint`, `playbackUrl` or `srt` endpoint, rather than AWS hostnames that a streaming client would try to reach. Video transport, stream sessions, the verification of playback authorization tokens and recording output are not available: issue #225 asks for the control plane with these limits stated.

## Operations

| Operation | IAM (checked before any lookup) | Behaviour |
| --- | --- | --- |
| [CreateChannel](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_CreateChannel.html) | `ivs:CreateChannel` on the new channel and stream-key ARNs; `ivs:TagResource` on the channel with tags | Stores the channel and its stream key atomically. Returns both, the key with its value. |
| [GetChannel](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_GetChannel.html), [BatchGetChannel](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_BatchGetChannel.html) | Their action on each channel ARN | Batch: 1 to 50 ARNs. Unknown ones are `ResourceNotFoundException` entries in `errors`. |
| [ListChannels](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_ListChannels.html) | `ivs:ListChannels` on `*` | `filterByName`, `filterByRecordingConfigurationArn` or `filterByPlaybackRestrictionPolicyArn`. More than one answers 409 `ConflictException`, as documented. maxResults 1 to 100, default 100. |
| [UpdateChannel](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_UpdateChannel.html) | `ivs:UpdateChannel` on the channel | Replaces only the supplied members, applying the same rules as create. |
| [DeleteChannel](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_DeleteChannel.html) | `ivs:DeleteChannel` on the channel, then on each of its stream keys | Deletes the channel and its keys. A key replaced between authorization and the write answers `ConflictException` and nothing is deleted. |
| [CreateStreamKey](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_CreateStreamKey.html) | `ivs:CreateStreamKey` on the new key; `ivs:TagResource` on it with tags | One key per channel (documented): a second answers 402 `ServiceQuotaExceededException`. |
| [GetStreamKey](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_GetStreamKey.html), [BatchGetStreamKey](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_BatchGetStreamKey.html), [DeleteStreamKey](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_DeleteStreamKey.html), [ListStreamKeys](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_ListStreamKeys.html) | Their action on the key ARN (ListStreamKeys on the channel) | Get and batch return the value; summaries do not. maxResults 1 to 50, default 1. |
| [GetStream](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_GetStream.html), [StopStream](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_StopStream.html), [PutMetadata](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_PutMetadata.html) | Their action on the channel | An existing channel answers 404 `ChannelNotBroadcasting` ("The stream is offline for the given channel ARN"). PutMetadata first refuses metadata over the documented 1 KB. |
| [GetStreamSession](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_GetStreamSession.html), [ListStreamSessions](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_ListStreamSessions.html), [ListStreams](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_ListStreams.html) | Their action on the channel (ListStreams on `*`) | No session or stream exists. GetStreamSession answers `ResourceNotFoundException` (the reference lists no specific error for a channel that never streamed). The lists are empty. |
| [ImportPlaybackKeyPair](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_ImportPlaybackKeyPair.html) | `ivs:ImportPlaybackKeyPair` on the new key; `ivs:TagResource` on it with tags | Checks the public key, stores its fingerprint and drops the key. A fourth key pair in a Region answers 402 `ServiceQuotaExceededException`. |
| [GetPlaybackKeyPair](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_GetPlaybackKeyPair.html), [DeletePlaybackKeyPair](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_DeletePlaybackKeyPair.html), [ListPlaybackKeyPairs](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_ListPlaybackKeyPairs.html) | Their action on the key ARN (the list on `*`) | The list returns arn, name and tags, without the fingerprint. maxResults 1 to 100, default 100. |
| [TagResource](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_TagResource.html), [UntagResource](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_UntagResource.html), [ListTagsForResource](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_ListTagsForResource.html) | Their action on the resource ARN | Every stored IVS resource: channels, stream keys, playback key pairs, playback restriction policies and recording configurations, and the stages, encoder configurations and storage configurations of the real-time API. |

[StartViewerSessionRevocation](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_StartViewerSessionRevocation.html) and [BatchStartViewerSessionRevocation](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_BatchStartViewerSessionRevocation.html) return HTTP 501 `UnknownOperationException`, because no viewer session exists.

The IAM actions are those that the service authorization reference lists for each operation, in the [table](https://docs.aws.amazon.com/service-authorization/latest/reference/list_amazoninteractivevideoservice.html) and in `AuthorizedActions` of the [JSON file](https://servicereference.us-east-1.amazonaws.com/v1/ivs/ivs.json) ([for chat](https://servicereference.us-east-1.amazonaws.com/v1/ivschat/ivschat.json)): `ivs:TagResource` on the new resource is the dependent action of CreateChannel, CreateStreamKey, ImportPlaybackKeyPair, CreatePlaybackRestrictionPolicy, CreateRecordingConfiguration, CreateStage, CreateEncoderConfiguration and CreateStorageConfiguration with tags, and `ivschat:TagResource` of CreateRoom and CreateLoggingConfiguration with tags. A create without tags needs only its own action. A denial answers 403 `AccessDeniedException`, the status the API reference gives.

## Playback key pairs

- `publicKeyMaterial` must be one PEM `PUBLIC KEY` block with an ECDSA key on P-384: the [documented commands](https://docs.aws.amazon.com/ivs/latest/LowLatencyUserGuide/private-channels-create-key.html) create a `secp384r1` key, and [viewer tokens](https://docs.aws.amazon.com/ivs/latest/LowLatencyUserGuide/private-channels-generate-tokens.html) are signed with ES384. Any other text, curve or key type answers `ValidationException`, and so does a private key. A refused key is neither stored nor repeated in the answer.
- The simulator keeps only the fingerprint, because no operation returns the key and no playback server verifies tokens with it. A private channel (`authorized`) is a stored setting.
- AWS documents a fingerprint of 16 bytes in hexadecimal, but not how it is computed. The simulator returns the MD5 digest of the DER public key. No common digest of the key in the [CloudFormation example](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-resource-ivs-playbackkeypair.html) gives the fingerprint printed there, so do not compare fingerprints with those of the real service.
- The same key may be imported twice, and names need not be unique. The reference lists `ConflictException` without saying when it applies; `PendingVerification` concerns account verification and never occurs here.

## Tags

- The official `resourceArn` pattern admits only a one-character resource type, which no IVS ARN has. The [AWS CLI example](https://docs.aws.amazon.com/cli/latest/reference/ivs/tag-resource.html) tags a channel, so the simulator accepts a whole resource type. The rest of the pattern still applies.
- The low-latency and real-time APIs share the signing name and the path of these operations. The resource type of the ARN decides which of them answers, so either SDK client can be used for any IVS resource.
- A resource has at most 50 tags. More, or a key starting with `aws:`, answers `ValidationException` and changes nothing. The API reference also limits the characters of keys and values to letters, digits, separators and `_.:/=+-@`; the pinned model has no such pattern, and the simulator refuses only control characters.

## Channel rules

- Defaults from the CreateChannel reference: type `STANDARD`, latencyMode `LOW`, containerFormat `TS`, authorized and insecureIngest false, recording and playback restriction ARNs empty, and preset empty except `HIGHER_BANDWIDTH_DELIVERY` for `ADVANCED_SD` and `ADVANCED_HD`. Changing a channel to BASIC or STANDARD clears its preset.
- The following answer `ValidationException`:
  - a preset given for BASIC or STANDARD ("selectable only for ADVANCED_HD and ADVANCED_SD");
  - enabled multitrack input on a channel that is not STANDARD, without policy and maximumResolution, or without containerFormat `FRAGMENTED_MP4` (MultitrackInputConfiguration documentation).
- A named recording configuration or playback restriction policy must exist in the request's Region. It is checked inside the write transaction, and a missing one answers `ResourceNotFoundException`.
- DeleteRecordingConfiguration answers 409 `ConflictException` while a channel names the configuration, as documented. DeletePlaybackRestrictionPolicy does the same; that is the simulator's reading of its `ConflictException` ("Updating or deleting a resource can cause an inconsistent state"), because its page says nothing about attached channels.
- The stream key value is a random secret of the simulator's own form `sk_<region>_<36 letters and digits>`. The API reference documents no format. The value is stored in SQLite so that GetStreamKey can return it; nothing can stream with it.
- Tag keys starting with `aws:` in any letter case, and control characters in tags, answer `ValidationException`. This applies to every IVS create, including the generic playback restriction policy and recording configuration creates.

## Quotas

From [IVS service quotas](https://docs.aws.amazon.com/ivs/latest/LowLatencyUserGuide/service-quotas.html):

| Quota | Value |
| --- | --- |
| Channels per Region | 5,000 (402 `ServiceQuotaExceededException`) |
| Stream keys per channel | 1 |
| Playback authorization key pairs per Region | 3 |
| Playback restriction policies per Region | 3 (before this change the catalog allowed 100) |
| Recording configurations per Region | 20 |
| PutMetadata payload | 1 KB |

API call rate quotas are not enforced. Pagination tokens are bound to the operation, the Region and the filters.

## Console and tests

Open **AWS service catalog** and select **Amazon Interactive Video Service**. The **IVS channels** panel lists every channel, following `nextToken`. For the selected channel it shows the stream keys and the stream state, which is always offline. It can create a channel (the new key value is shown masked), replace the stream key and delete the channel. The **Playback key pairs** tab lists the key pairs, imports a pasted public key, shows the fingerprint, edits the tags and deletes a key pair, like the tabs of the other stored resources.

`test/e2e/catalog_fixtures/ivs.json` runs every bound operation through `test/e2e/aws_catalog_fixtures.py`, part of `make e2e`, which hosted CI runs on release tags and manual runs. GetStream, StopStream, PutMetadata and GetStreamSession can never succeed; the fixture lists them under `not_exercised` and asserts their documented refusals. `test/e2e/ivs_channels.py` drives the lifecycle of channels, stream keys and playback key pairs, and the tags of both SDK clients, across a restart against the built binary. After the restart it reads the same channel, stream state and playback key pair in the console, and sends `GetChannel` and `GetPlaybackKeyPair` from the API reference page. The `service-scripts` job of a manual CI run starts it. `formal/IVSChannelStreamKeys.tla` is a finite model of the stream key quota, reference guards, refusal frame and authorized key deletion; it does not cover playback key pairs or tags, and it is not a proof of the implementation.
