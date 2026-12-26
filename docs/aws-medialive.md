# AWS Elemental MediaLive

The simulator serves AWS Elemental MediaLive (`medialive`, rest-json, paths under `/prod/`) from the pinned botocore 1.41.6 model in each team's own process and SQLite database. It has no encoder, so **a channel runs only when nothing has to be encoded. Video and AAC do not work**: a channel passes Dolby audio through from the simulator's own Amazon S3 or AWS Elemental MediaPackage to audio-only HLS in the simulator's own Amazon S3, and carries out the input switches of its schedule in real time. A channel that would need an encoder is stored, and StartChannel says which setting it cannot serve. No other server is contacted. Issue: #222. [Pinned model](https://github.com/boto/botocore/blob/1.41.6/botocore/data/medialive/2017-10-14/service-2.json)

## Operations

| Operation | Local behaviour |
| --- | --- |
| CreateInput, DescribeInput, ListInputs, UpdateInput, DeleteInput | Pull inputs only: `URL_PULL`, `MP4_FILE`, `TS_FILE`, `RTMP_PULL`. One source makes a `SINGLE_PIPELINE` input and two sources a `STANDARD` input ("A standard input has two sources and a single pipeline input only has one.", [inputs](https://docs.aws.amazon.com/medialive/latest/apireference/inputs.html)). Each source `Url` must look like `scheme://location`; the pages read list no allowed schemes, so none is checked. Push, MediaConnect, device, CDI, SRT, multicast, SMPTE 2110, SDI and router inputs, `Destinations`, `InputSecurityGroups`, `RoleArn`, `Vpc`, `InputNetworkLocation` `ON_PREMISES`, source `Username` and `PasswordParam`, and dynamic sources (`$urlPath$`) answer `BadRequestException`. An input is `DETACHED` at creation (AWS reports `CREATING` first; nothing is created here) and `ATTACHED`, with the channel in `AttachedChannels`, while a channel attaches it. `UpdateInput` changes `Name` and `Sources`. `DeleteInput` of an attached input answers `ConflictException` (HTTP 409; the reference lists 409 without naming its cause, so this cause is the simulator's). `RequestId` makes creation idempotent. |
| CreateChannel, DescribeChannel, ListChannels, UpdateChannel, DeleteChannel | `InputAttachments` are checked in the write transaction (below). A new channel is `IDLE` with no pipeline or egress endpoint. `UpdateChannel` and `DeleteChannel` need an `IDLE` channel, and so does `UpdateInput` of an attached input (`ConflictException`). `UpdateChannel` replaces the attachments and detaches dropped inputs; `DeleteChannel` detaches its inputs and deletes its schedule in the same transaction. `Vpc`, `AnywhereSettings`, `Reserved`, `DryRun` true and any stream name, user name or password parameter in `Destinations` or `EncoderSettings` are refused. Role ARNs and destination URLs are stored, and resolved only when the channel starts. |
| BatchUpdateSchedule, DescribeSchedule, DeleteSchedule | The channel schedule (below). |
| Input security groups, networks, SDI sources, tags | Stored records, unchanged by this work except for the IAM checks below. |
| StartChannel, StopChannel, ListAlerts | Run a channel (below). |
| RestartChannelPipelines, UpdateChannelClass and every other official operation | HTTP 501 `UnknownOperationException`. |

## Running a channel

### Why Dolby passthrough

MediaLive decodes and encodes every video output, and `VideoCodecSettings` has no passthrough, so a video output of the simulator would be a picture that MediaLive never made. Audio has one codec setting that encodes nothing: "The Passthrough option for a codec allows for the ability to ingest audio that is in Dolby Digital, Dolby Digital Plus, or Dolby Atmos and in any coding mode, and pass it through without transcoding it." ([assess audio](https://docs.aws.amazon.com/medialive/latest/ug/ips-assess-audio.html), `AudioCodecSettings.PassThroughSettings`). An HLS output group takes such audio in an [audio-only output](https://docs.aws.amazon.com/medialive/latest/ug/audio-only-outputs-and-outputgroups.html). MediaPackage is a source but not a destination: "The input must contain at least one video track. MediaPackage doesn't support inputs that contain no video track." ([supported inputs](https://docs.aws.amazon.com/mediapackage/latest/ug/supported-inputs-live.html)).

### What a channel needs

- `RoleArn`: a role that trusts `medialive.amazonaws.com` and allows `s3:GetObject` on the sources, `s3:PutObject` on the outputs, `s3:DeleteObject` for a live playlist that forgets old segments, and `mediapackage:DescribeOriginEndpoint` for an origin endpoint (AWS has no action for playback; this is the action that the simulator's endpoints check for every viewer).
- Inputs, each in a source for every pipeline:
  - `TS_FILE` at `s3ssl://bucket/key` (or `s3://`): an MPEG transport stream of at most 8 MiB;
  - `URL_PULL` at `s3ssl://bucket/key.m3u8`: an HLS playlist with transport stream segments beside it;
  - `URL_PULL` at the URL of a local MediaPackage origin endpoint, on `localhost` or a loopback address.
- The buckets of the inputs and of the outputs are in the Region of the channel.
- An input has at least one second of audio. With `SourceEndBehavior` `LOOP` it also has a quarter of a second for each output of each pipeline (10 seconds for 20 outputs of two pipelines), because every round ends a segment of each output.
- The first program with a video stream is read (the simulator looks at the first 32 programs), because a source with audio alone must come from MediaConnect or RTP ([audio-only inputs](https://docs.aws.amazon.com/medialive/latest/ug/audio-only-inputs.html)).
- `AudioSelectors` by PID, by language (`STRICT`) or by one track number. An attachment without selectors gives its first audio. The chosen audio must be AC-3 or E-AC-3.
- `HlsInputSettings`: `Bandwidth` ("the HLS stream with the m3u8 BANDWIDTH that most closely matches this value will be chosen, otherwise the highest bandwidth stream in the m3u8 will be chosen") and `BufferSegments` ("reading of the HLS input will begin this many buffer segments from the end"). Without `BufferSegments` a live playlist is read from its oldest segment, and the channel shows the alert that MediaLive documents for it.
- `AudioDescriptions` with `PassThroughSettings` (players show the `Name`, because the simulator stores no `StreamName`; one that no output uses is not read); `VideoDescriptions` empty; `TimecodeConfig` as given (no output carries a timecode).
- `Maintenance` is stored and has no effect: the simulator does no maintenance.
- `HlsGroupSettings` with `HlsS3Settings`, `InputLossAction` `PAUSE_OUTPUT` (`EMIT_OUTPUT` makes MediaLive encode content of its own), and a `Destination` with one `Url` for each pipeline. Every output has a `NameModifier`, `AudioOnlyHlsSettings` with `SegmentType` `AAC` (packed audio) and one audio description. A group needs an `AUDIO_ONLY_VARIANT_STREAM`; an alternate audio needs the `AudioGroupId` of one.

Every other setting that would change the output makes StartChannel answer `BadRequestException` with its path.

### Output

For the base file name `index`, the name modifier `-en` and no segment modifier: `index.m3u8` (main manifest), `index-en.m3u8` (media playlist) and `index-en_00001.ac3`, `index-en_00002.ac3` and so on. A segment is packed audio (RFC 8216, section 3.4): an ID3 tag with the timestamp, then the frames of the source, byte for byte.

- `LIVE` lists the last `IndexNSegments` segments and deletes them after `KeepSegments`. `VOD` lists all of them: "VOD mode uses HLS EXT-X-PLAYLIST-TYPE of EVENT while the channel is running, converting it to a "VOD" type manifest on completion of the stream."
- `SegmentLength`, `ProgramDateTime`, `ProgramDateTimePeriod`, `ManifestDurationFormat`, `DiscontinuityTags`, `ClientCache`, `OutputSelection` and `IncompleteSegmentBehavior` have their documented effect.
- A gap in the audio of the source is not filled. A gap across the end of a segment gives the next one `EXT-X-DISCONTINUITY`; inside a segment the audio after it plays early until the next segment begins, because packed audio has one timestamp for each segment.
- Outputs use the Amazon S3 capacity of the team, 64 MiB and 10,000 objects with their versions and delete markers. `VOD` deletes nothing, and in a versioned bucket `LIVE` frees nothing. **When it is full, every write of the team to Amazon S3 is refused**, not only those of the channel. The channel goes on with the alert *Failed to Write to Output*: it loses the segments and tries again every 10 seconds, and at the end of the input or of the channel, as after every other refused write.
- Simulator choices, where the pages that were read state nothing: the defaults 10 s, 10 segments, 21 segments and 600 s; the extensions `.ac3` and `.eac3` (FFmpeg plays both by default); five digits after an underscore; `EXT-X-DISCONTINUITY` at each input switch, after a lost input, after a gap and after a segment that could not be written; `EXT-X-ENDLIST` when the channel stops; counting from 1 at each start, so a channel that starts again replaces the segments of the last run with the same numbers and leaves the others.

### States, switches and failures

- StartChannel answers `STARTING`; the channel is `RUNNING` when every pipeline has read its input. If a first read fails, the channel is `IDLE` again with an alert: "If the detection fails, then the input and the channel fails immediately. You must resolve the problem and restart the channel." ([input loss](https://docs.aws.amazon.com/medialive/latest/ug/feature-input-loss.html)).
- `DescribeChannel` shows the active input attachment and switch action in `PipelineDetails`.
- The channel starts on the most recent fixed or immediate switch that is due, otherwise on its first input attachment ([start behaviour](https://docs.aws.amazon.com/medialive/latest/ug/ips-start-channel-multi-inputs.html)). When two switches are due in the same second, only the later one is carried out.
- A follow switch starts when the input before it has ended; an HLS input ends at `EXT-X-ENDLIST`. `SourceEndBehavior` `LOOP` repeats the input instead.
- While a channel runs, only input switches may be added, and the most recent fixed or immediate switch and its follow chain cannot be deleted ([managing input switch actions](https://docs.aws.amazon.com/medialive/latest/ug/ips-manage-schedule.html)).
- When an input ends or cannot be read, the output pauses. A failed read is tried again after 10 seconds; a segment that cannot be read is left out.
- StopChannel answers `STOPPING`; the last manifests are written and the channel is `IDLE`. Its alerts are cleared, except *Failed to Write to Output* when the last files could not be written: nothing writes them again.
- A restart or a pause of more than 30 seconds of the simulator is a failure of the channel: it is `RECOVERING`, and starts again on the switch that is due now with segment 1.
- When the simulator was not stopped but ended (a crash, a kill) three times within 30 seconds after it began a channel, it does not begin the channel a fourth time: the channel is `IDLE` with the alert *Input Resource is Inaccessible*. StartChannel counts from the start again.
- The two pipelines of a `STANDARD` channel run on their own; they are not locked to each other.
- `ListAlerts` gives the alerts of the last run with the documented alert types: *Input Resource is Inaccessible*, *HTTP Get Failed*, *Live HLS Input Has No BufferSegments Set*, *Audio Not Detected*, *Audio PID Missing*, *Video Not Detected*, *Failed to Write to Output*, *Failed to Delete Output File*, *Output Group is Paused*. A cleared alert stays for 5 minutes.

## Attachments

From "MediaLive limitations and rules" and the API reference:

- Every `InputId` must be an input of the request's Region; an input of another Region or a missing one is refused.
- "Currently an input can only be attached to one channel" (the `attachedChannels` description), and only once per channel. Attachment names must be unique within the channel.
- "You can attach up to 20 inputs to a channel." All simulated inputs are pull inputs.
- "Standard channel – You can attach only standard-class inputs." A single-pipeline channel attaches either class. An input attached to a `STANDARD` channel cannot be updated to one source.
- An attachment that an input switch action of the schedule names cannot be removed by `UpdateChannel` (a simulator rule that keeps the schedule consistent).

These refusals answer HTTP 422 `UnprocessableEntityException` with `ValidationErrors` (`ElementPath`, `ErrorMessage`), the shape the model gives that exception.

## Schedule

- `BatchUpdateSchedule` applies `Deletes`, then `Creates`, in one transaction: every change is made or none.
- Each created action needs a unique `ActionName` ("must be unique within the schedule") without control characters, exactly one start setting and exactly one action setting.
  - Fixed: `Time` in the documented form `yyyy-mm-ddThh:mm:ss.nnnZ`.
  - Follow: `ReferenceActionName` must name an action in the schedule or in the same batch.
  - Immediate: accepted.
  - Two input switches cannot follow one action: "Branching is not allowed in the chain." ([modifying actions](https://docs.aws.amazon.com/medialive/latest/ug/schedule-modify.html))
  - An input switch must name an input attachment of the channel. `UrlPath` (dynamic inputs) is refused.
  - The other action settings (SCTE-35, static images, motion graphics, pause, timed metadata and so on) are stored as given.
- A deleted action must be in the schedule. An action that a remaining follow action references cannot be deleted alone: "To delete an action that is in a follow chain, you must delete the entire follow chain" ([managing input switch actions](https://docs.aws.amazon.com/medialive/latest/ug/ips-manage-schedule.html)).
- "The schedule can contain a maximum of 1500 actions."
- Validation refusals answer HTTP 422 `UnprocessableEntityException` with `ValidationErrors`; an empty batch or a name repeated in `Deletes` answers `BadRequestException`.
- Actions may be added while the channel is `IDLE`; the pages that could be read do not say whether AWS accepts immediate actions or past fixed times on an idle channel, so both are stored. The documented hourly clean-up of past actions is not simulated.
- `DescribeSchedule` lists actions in creation order, 100 per page by default and at most (the model gives `MaxResults` no range; a simulator choice), with a `NextToken` bound to the channel and Region. `DeleteSchedule` removes every action.

## IAM

From the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/medialive/medialive.json):

- `CreateChannel` and `UpdateChannel` check `iam:PassRole` on `RoleArn` first. `UpdateChannel` without `RoleArn` removes the role: "If you do not specify this on an update call but the role was previously set that role will be removed." So a principal that may not pass the role cannot run a channel that it has changed with that role.
- `CreateInput`, `CreateChannel` and `CreateInputSecurityGroup` check `medialive:CreateTags` on the new ARN when tags are given. `UpdateChannel` also lists `CreateTags`, but it has no `Tags` member, so nothing is checked for it. `CreateInput` and `UpdateInput` list `iam:PassRole`; their `RoleArn` is refused, so no role is passed.
- The schedule operations check their own action on `arn:aws:medialive:<region>:<account>:channel:<id>` before the channel is read, so a denied caller learns nothing about whether it exists.
- A denial answers HTTP 403 `ForbiddenException`, the exception every MediaLive operation models.
- `StartChannel`, `StopChannel` and `ListAlerts` check their own action on the channel ARN. The reference lists no resource type for `ListAlerts`; the simulator checks it on the channel too.
- Tag keys starting with `aws:` (any letter case) are refused on creates and `CreateTags`.

## Limits

| Limit | Value | Source |
| --- | --- | --- |
| Inputs attached to a channel | 20 | MediaLive limitations and rules |
| Schedule actions per channel | 1500 | MediaLive limitations and rules |
| Inputs per Region | 50 | Simulator choice (the quota page defers to the Service Quotas console) |
| Channels per Region | 20 | Simulator choice, as before |
| Schedule and alert page | 100 | Simulator choice |
| Channels that run at a time, per team | 5 (`TooManyRequestsException`) | Simulator choice |
| Outputs, and audio descriptions, of a channel that runs | 20 | Simulator choice |
| Segments that a channel writes in a minute (outputs × pipelines × 60 / `SegmentLength`) | 240, which 20 outputs of two pipelines reach with the default `SegmentLength`. The rounds of a looped input add at most 240; each input switch of the schedule and each segment of 8 MiB adds one for each output that it ends early | Simulator choice |
| Shortest looped input | outputs × pipelines ÷ 4 seconds, at least 1. An HLS source must have that much audio in its first 16 MiB | Simulator choice |
| Source file or segment, also of an origin endpoint | 8 MiB; 65,536 audio frames in what the outputs use (every AC-3 file of 8 MiB has fewer; a stream that different selectors choose counts for each of them); 16 bytes for each sample (6.144 Mbit/s at 48 kHz) | Simulator choice |
| Audio of an HLS source that a pipeline reads before it is due | 15 seconds or 16 MiB, whichever is less, and the segment that reaches it | Simulator choice |
| Source playlist | 256 KiB, 200 variants and renditions, 2,000 segments | Simulator choice |
| Segment that a channel writes | 8 MiB; a longer one ends early | Simulator choice |
| Action name and `InputAttachmentName` of a running channel | 255 bytes | Simulator choice |
| `SegmentLength` | 1 to 60 seconds | Simulator choice |
| `KeepSegments` | 500 | Simulator choice |

## State, isolation and upgrades

Inputs and channels live in `aws_catalog_resources`; an input's `State` and `AttachedChannels` are written in the same transaction as the channel change that attaches or detaches it. Schedule actions live in `aws_medialive_schedule`, keyed by the channel record's internal sequence number. Alerts live in `aws_medialive_alerts`, and the count of starts that ended the simulator in `aws_medialive_starts`; both go with the channel. The objects that a channel wrote stay in Amazon S3. Everything survives a restart. Each Region and each team is separate. Channels stored by the earlier release (without `InputAttachments`) load, can be modified and deleted, and take schedule actions other than input switches.

Unsigned first-party requests are routed by the `X-Simulator-Service: medialive` header, which the served API reference marks required.

## Console

Open **AWS service catalog** and select **AWS Elemental MediaLive**. The schedule panel lists the Region's channels (following `nextToken`), shows the selected channel's schedule and alerts, which say why a channel did not start, adds an input switch at a fixed time, deletes selected actions, deletes the schedule, and starts and stops the channel. Inputs and channels can be created and edited on the generic tabs below it. An edit sends the `RoleArn` that the form shows; an empty one removes the role.

## Tests

- `go test -run 'TestMediaLive|TestMedia2' ./internal/aws/catalog/`: wire shapes, refusals without side effects, attachments, schedules, paging, limits, IAM allow and explicit deny, Region isolation, restart, earlier channel rows, damaged rows, concurrency and the served reference.
- `test/e2e/catalog_fixtures/medialive.json` (run by `test/e2e/aws_catalog_fixtures.py`): boto3 against the built binary with a denied participant, a second team, a restart and cleanup.
- `test/e2e/medialive_channel.py`: real sources made with FFmpeg, boto3 against the built binary: every frame of the output is compared with the source, FFmpeg plays the output, and the schedule, alerts, refusals, permissions, a killed simulator, a second team and deletion are checked. It needs FFmpeg and is run by hand.
- `test/e2e/medialive_schedule.py`: a boto3 workflow across a restart. No CI step runs it; it was run by hand.
- `node --test tools/console/test/medialive-schedule.test.mjs`: the console helpers.
- `formal/MediaLiveSchedule.tla`: a finite model of the attachment and schedule rules. It is not a proof of the implementation.

## Not provided

Everything that needs an encoder or decoder: video, AAC and other audio codecs, captions, thumbnails, static images and motion graphics. Also: outputs to MediaPackage, MediaStore, RTMP, UDP, SRT, CMAF, multiplexes and archives, egress endpoints, push inputs, MediaConnect, devices, clusters and Anywhere, input failover, RestartChannelPipelines, UpdateChannelClass, channel logs, metrics and EventBridge events.
