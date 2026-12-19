# Amazon IVS channels and stream keys

Issue #225 adds IVS channels and stream keys to the existing playback restriction policies and recording configurations. They are rows of `aws_catalog_resources` in each team's SQLite database: kind `channel`, and kind `streamKey` with the channel ID as parent. boto3, Scalar and the console use the same IVS REST JSON protocol (`POST /<Operation>`). Unsigned first-party requests (Scalar, the console) need `X-Simulator-Service: ivs`; the served API reference marks that header as required. The shapes come from the pinned botocore 1.41.6 model.

The simulator has no RTMPS, SRT or WebRTC ingest server, no transcoder and no playback server. No stream is ever live. Channels therefore report no `ingestEndpoint`, `playbackUrl` or `srt` endpoint, rather than AWS hostnames that a streaming client would try to reach. Video transport, stream sessions, playback authorization tokens and recording output are not available, so issue #225 is only partly met.

## Operations

| Operation | IAM (checked before any lookup) | Behaviour |
| --- | --- | --- |
| [CreateChannel](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_CreateChannel.html) | `ivs:CreateChannel` on the new channel and stream-key ARNs; `ivs:TagResource` on the channel with tags | Stores the channel and its stream key atomically. Returns both, the key with its value. |
| GetChannel, [BatchGetChannel](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_BatchGetChannel.html) | Their action on each channel ARN | Batch: 1 to 50 ARNs. Unknown ones are `ResourceNotFoundException` entries in `errors`. |
| ListChannels | `ivs:ListChannels` on `*` | `filterByName`, `filterByRecordingConfigurationArn` or `filterByPlaybackRestrictionPolicyArn`. More than one answers 409 `ConflictException`, as documented. maxResults 1 to 100, default 100. |
| UpdateChannel | `ivs:UpdateChannel` on the channel | Replaces only the supplied members, applying the same rules as create. |
| DeleteChannel | `ivs:DeleteChannel` on the channel, then on each of its stream keys | Deletes the channel and its keys. A key replaced between authorization and the write answers `ConflictException` and nothing is deleted. |
| CreateStreamKey | `ivs:CreateStreamKey` on the new key; `ivs:TagResource` on it with tags | One key per channel (documented): a second answers 402 `ServiceQuotaExceededException`. |
| GetStreamKey, BatchGetStreamKey, DeleteStreamKey, ListStreamKeys | Their action on the key ARN (ListStreamKeys on the channel) | Get and batch return the value; summaries do not. maxResults 1 to 50, default 1. |
| [GetStream](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_GetStream.html), [StopStream](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_StopStream.html), [PutMetadata](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_PutMetadata.html) | Their action on the channel | An existing channel answers 404 `ChannelNotBroadcasting` ("The stream is offline for the given channel ARN"). PutMetadata first refuses metadata over the documented 1 KB. |
| [GetStreamSession](https://docs.aws.amazon.com/ivs/latest/LowLatencyAPIReference/API_GetStreamSession.html), ListStreamSessions, ListStreams | Their action on the channel (ListStreams on `*`) | No session or stream exists. GetStreamSession answers `ResourceNotFoundException` (the reference lists no specific error for a channel that never streamed). The lists are empty. |

ImportPlaybackKeyPair and the other playback key pair operations, and StartViewerSessionRevocation and BatchStartViewerSessionRevocation, return HTTP 501 `UnknownOperationException`. TagResource, UntagResource and ListTagsForResource stay unbound: the official `resourceArn` pattern admits only a one-character resource type, so no real IVS ARN passes the catalog's input validation. Tags can be set on creates and read back.

The IAM actions are those that the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/ivs/ivs.json) lists for each operation: `ivs:TagResource` is the dependent action of CreateChannel and CreateStreamKey. The other bound operations list no dependent action. A denial answers 403 `AccessDeniedException`, the status the API reference gives.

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
| Playback restriction policies per Region | 3 (before this change the catalog allowed 100) |
| Recording configurations per Region | 20 |
| PutMetadata payload | 1 KB |

API call rate quotas are not enforced. Pagination tokens are bound to the operation, the Region and the filters.

## Console and tests

Open **AWS service catalog** and select **Amazon Interactive Video Service**. The **IVS channels** panel lists every channel, following `nextToken`. For the selected channel it shows the stream keys and the stream state, which is always offline. It can create a channel (the new key value is shown masked), replace the stream key and delete the channel.

`test/e2e/catalog_fixtures/ivs.json` runs every bound operation through `test/e2e/aws_catalog_fixtures.py`, part of `make e2e`, which hosted CI runs on release tags and manual runs. GetStream, StopStream, PutMetadata and GetStreamSession can never succeed; the fixture lists them under `not_exercised` and asserts their documented refusals. `test/e2e/ivs_channels.py` drives the lifecycle across a restart against the built binary. No CI step runs that script; run it by hand with `python3 -B test/e2e/ivs_channels.py`. `formal/IVSChannelStreamKeys.tla` is a finite model of the key quota, reference guards, refusal frame and authorized key deletion; it is not a proof of the implementation.
