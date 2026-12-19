# AWS Elemental MediaLive

The simulator serves AWS Elemental MediaLive (`medialive`, rest-json, paths under `/prod/`) from the pinned botocore 1.41.6 model in each team's own process and SQLite database. It has no encoder: **no channel ever runs**. Pull inputs, the attachment of inputs to channels and the channel schedule are stored and checked; nothing contacts a source URL, ingests media, writes an output or executes a schedule action. Issue: #222. [Pinned model](https://github.com/boto/botocore/blob/1.41.6/botocore/data/medialive/2017-10-14/service-2.json)

## Operations

| Operation | Local behaviour |
| --- | --- |
| CreateInput, DescribeInput, ListInputs, UpdateInput, DeleteInput | Pull inputs only: `URL_PULL`, `MP4_FILE`, `TS_FILE`, `RTMP_PULL`. One source makes a `SINGLE_PIPELINE` input and two sources a `STANDARD` input ("A standard input has two sources and a single pipeline input only has one.", [inputs](https://docs.aws.amazon.com/medialive/latest/apireference/inputs.html)). Each source `Url` must look like `scheme://location`; the pages read list no allowed schemes, so none is checked. Push, MediaConnect, device, CDI, SRT, multicast, SMPTE 2110, SDI and router inputs, `Destinations`, `InputSecurityGroups`, `RoleArn`, `Vpc`, `InputNetworkLocation` `ON_PREMISES`, source `Username` and `PasswordParam`, and dynamic sources (`$urlPath$`) answer `BadRequestException`. An input is `DETACHED` at creation (AWS reports `CREATING` first; nothing is created here) and `ATTACHED`, with the channel in `AttachedChannels`, while a channel attaches it. `UpdateInput` changes `Name` and `Sources`. `DeleteInput` of an attached input answers `ConflictException` (HTTP 409; the reference lists 409 without naming its cause, so this cause is the simulator's). `RequestId` makes creation idempotent. |
| CreateChannel, DescribeChannel, ListChannels, UpdateChannel, DeleteChannel | `InputAttachments` are checked in the write transaction (below). A channel is `IDLE` with no pipeline or egress endpoint. `UpdateChannel` replaces the attachments and detaches dropped inputs; `DeleteChannel` detaches its inputs and deletes its schedule in the same transaction. `Vpc`, `AnywhereSettings`, `Reserved`, `DryRun` true and any stream name, user name or password parameter in `Destinations` or `EncoderSettings` are refused. Role ARNs and destination URLs are stored, not resolved or contacted. |
| BatchUpdateSchedule, DescribeSchedule, DeleteSchedule | The channel schedule (below). |
| Input security groups, networks, SDI sources, tags | Stored records, unchanged by this work except for the IAM checks below. |
| StartChannel, StopChannel, RestartChannelPipelines, UpdateChannelClass and every other official operation | HTTP 501 `UnknownOperationException`. |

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
  - An input switch must name an input attachment of the channel. `UrlPath` (dynamic inputs) is refused.
  - The other action settings (SCTE-35, static images, motion graphics, pause, timed metadata and so on) are stored as given.
- A deleted action must be in the schedule. An action that a remaining follow action references cannot be deleted alone: "To delete an action that is in a follow chain, you must delete the entire follow chain" ([managing input switch actions](https://docs.aws.amazon.com/medialive/latest/ug/ips-manage-schedule.html)).
- "The schedule can contain a maximum of 1500 actions."
- Validation refusals answer HTTP 422 `UnprocessableEntityException` with `ValidationErrors`; an empty batch or a name repeated in `Deletes` answers `BadRequestException`.
- Actions may be added while the channel is `IDLE`; the pages that could be read do not say whether AWS accepts immediate actions or past fixed times on an idle channel, so both are stored. Fixed times are not compared with the clock, and the documented hourly clean-up of past actions is not simulated, because no channel runs.
- `DescribeSchedule` lists actions in creation order, 100 per page by default and at most (the model gives `MaxResults` no range; a simulator choice), with a `NextToken` bound to the channel and Region. `DeleteSchedule` removes every action.

## IAM

From the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/medialive/medialive.json):

- `CreateChannel` and `UpdateChannel` check `iam:PassRole` on `RoleArn` first.
- `CreateInput`, `CreateChannel` and `CreateInputSecurityGroup` check `medialive:CreateTags` on the new ARN when tags are given. `UpdateChannel` also lists `CreateTags`, but it has no `Tags` member, so nothing is checked for it. `CreateInput` and `UpdateInput` list `iam:PassRole`; their `RoleArn` is refused, so no role is passed.
- The schedule operations check their own action on `arn:aws:medialive:<region>:<account>:channel:<id>` before the channel is read, so a denied caller learns nothing about whether it exists.
- A denial answers HTTP 403 `ForbiddenException`, the exception every MediaLive operation models.
- Tag keys starting with `aws:` (any letter case) are refused on creates and `CreateTags`.

## Limits

| Limit | Value | Source |
| --- | --- | --- |
| Inputs attached to a channel | 20 | MediaLive limitations and rules |
| Schedule actions per channel | 1500 | MediaLive limitations and rules |
| Inputs per Region | 50 | Simulator choice (the quota page defers to the Service Quotas console) |
| Channels per Region | 20 | Simulator choice, as before |
| Schedule page | 100 | Simulator choice |

## State, isolation and upgrades

Inputs and channels live in `aws_catalog_resources`; an input's `State` and `AttachedChannels` are written in the same transaction as the channel change that attaches or detaches it. Schedule actions live in `aws_medialive_schedule`, keyed by the channel record's internal sequence number. Everything survives a restart. Each Region and each team is separate. Channels stored by the earlier release (without `InputAttachments`) load, can be modified and deleted, and take schedule actions other than input switches.

Unsigned first-party requests are routed by the `X-Simulator-Service: medialive` header, which the served API reference marks required.

## Console

Open **AWS service catalog** and select **AWS Elemental MediaLive**. The schedule panel lists the Region's channels (following `nextToken`), shows the selected channel's schedule, adds an input switch at a fixed time, deletes selected actions and deletes the schedule. Inputs and channels can be created and edited on the generic tabs below it.

## Tests

- `go test -run 'TestMediaLive|TestMedia2' ./internal/aws/catalog/`: wire shapes, refusals without side effects, attachments, schedules, paging, limits, IAM allow and explicit deny, Region isolation, restart, earlier channel rows, damaged rows, concurrency and the served reference.
- `test/e2e/catalog_fixtures/medialive.json` (run by `test/e2e/aws_catalog_fixtures.py`): boto3 against the built binary with a denied participant, a second team, a restart and cleanup.
- `test/e2e/medialive_schedule.py`: a boto3 workflow across a restart. No CI step runs it; it was run by hand.
- `node --test tools/console/test/medialive-schedule.test.mjs`: the console helpers.
- `formal/MediaLiveSchedule.tla`: a finite model of the attachment and schedule rules. It is not a proof of the implementation.

## Not provided

Live media: starting, stopping or running a channel, ingest, encoding, outputs, egress endpoints, push inputs, MediaConnect, devices, multiplexes, clusters and Anywhere. The issue's scope "configure/start/stop with explicitly demonstrated live-media capability" therefore remains open.
