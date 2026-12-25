# AWS Elemental MediaPackage

The simulator serves AWS Elemental MediaPackage live channels and origin endpoints (botocore model `mediapackage`) and MediaPackage VOD packaging groups and packaging configurations (`mediapackage-vod`) from the pinned botocore 1.41.6 models (REST JSON) against the team's SQLite database. A live channel ingests HLS and its origin endpoints deliver HLS: an encoder PUTs segments and playlists to the ingest URL, and a player GETs the endpoint's `Url`. Segments are delivered as they arrived. Nothing is repackaged or encrypted, and VOD packaging groups and configurations are stored configuration only. MediaPackage v2 (`mediapackagev2`) keeps its channel groups and channels as before and is not changed here.

This is a part of issue #223. Its minimal scope is "channels, origin endpoints and packaging policy; bounded local manifest/package path and explicit DRM limits". The DRM limit is explicit: every `Encryption` member is refused. VOD assets (CreateAsset ingests a source from Amazon S3), harvest jobs, DASH, CMAF and Microsoft Smooth Streaming output are not implemented and say so.

## HLS ingest and delivery

```sh
TOKEN=$(cat simulator-token)   # or the access token of a participant
ffmpeg -re -i input.mp4 -c:v libx264 -g 50 -c:a aac \
  -f hls -method PUT -headers "X-Simulator-Token: $TOKEN"$'\r\n' \
  -hls_time 2 -hls_list_size 5 -hls_flags omit_endlist -master_pl_name channel.m3u8 \
  -hls_segment_filename "$INGEST_URL-%05d.ts" "$INGEST_URL-main.m3u8"
ffplay -headers "X-Simulator-Token: $TOKEN"$'\r\n' "$ENDPOINT_URL"
```

`INGEST_URL` is `HlsIngest.IngestEndpoints[0].Url` of the channel and `ENDPOINT_URL` is `Url` of the origin endpoint.

### Addresses

| Path | Use |
| --- | --- |
| `/_mediapackage/REGION/in/v2/CHANNEL/GENERATION/channel` + file | Ingest. As in AWS, the returned URL ends in `channel`, the base name of all files. |
| `/_mediapackage/REGION/out/v1/ENDPOINT/GENERATION/MANIFEST.m3u8` | Multivariant playlist. It leads to `MANIFEST_1.m3u8` and `MANIFEST_1_1.ts`. |

The path, not `X-Simulator-Service`, selects the service, because encoders and players do not send that header. `CHANNEL` and `ENDPOINT` are the IDs in base64url. `GENERATION` is derived from the ARN and the row of the resource, so a deleted and re-created resource has another URL; it is not a secret. The URLs name the loopback listener that answered the request and are absent when the simulator was reached another way. AWS returns two ingest endpoints for input redundancy; the simulator has no input failover and returns one.

### Authentication and authorization

Both URLs are behind the simulator's ordinary entry: an access token in `X-Simulator-Token` or a console session. A request with only a SigV4 signature is refused, because the simulator does not verify signatures of these paths. AWS uses digest authentication with a username and password for ingest and leaves playback open unless CDN authorization or an IP allow list is set. The simulator issues, stores and returns no ingest password: `Username` and `Password` are absent, and RotateIngestEndpointCredentials and RotateChannelCredentials answer HTTP 501.

The service authorization reference has no action for ingest or playback. The simulator checks the control-plane actions that give the same power, which is a simulator choice:

| Request | IAM action | Resource | Why |
| --- | --- | --- | --- |
| PUT to the ingest URL | `mediapackage:RotateIngestEndpointCredentials` | channel ARN | In AWS this action returns a new username and password for the ingest endpoint, so its holder can ingest. |
| GET or HEAD of the playback URL | `mediapackage:DescribeOriginEndpoint` | endpoint ARN | In AWS this action returns the playback URL, which is all a player needs. |

The decision comes before anything is read, so a caller without the permission does not learn whether the resource exists.

### Ingest

- PUT only. The simulator removes old segments by itself; DELETE and WebDAV methods answer HTTP 405.
- `channel.m3u8` is the multivariant playlist and is required for playback. Other `.m3u8` files are media playlists and `.ts` files are segments. All are in one directory, and their names have letters, digits, dots, hyphens and underscores.
- A segment must be clear MPEG-TS with one program, H.264 or H.265 video and AAC, AC-3 or E-AC-3 audio; timed metadata and SCTE-35 streams are allowed. Packets, the program association table and the program map table are checked; pictures and sound are not decoded.
- A segment arrives before the playlist that lists it. A playlist waits up to 5 seconds for a listed segment, because an encoder may send both at once. A segment that did not arrive by then is lost. A playlist that ends with it answers HTTP 409 and changes nothing, also with `EXT-X-ENDLIST`; when a later segment arrived, the stream goes on with that one after a discontinuity, and a lost segment that still arrives is not added. A rendition begins with the first segment that arrived, because a channel can join a running encoder.
- A segment belongs to one playlist. Another playlist that lists it answers HTTP 409.
- A playlist is processed to the end even when its sender closed the connection, as FFmpeg does. With `-http_persistent 1`, FFmpeg can reset the connection at the end after an answer that came late, and its last segment and playlist then do not arrive. With `-hls_playlist_type vod` that is the only playlist, so the whole presentation is lost.
- A playlist that lists the last segment so far, with the same name, media sequence number and content, appends what follows it; the encoder may have repeated its last requests. A playlist without that segment, or one whose segments all came again, comes from an encoder that started again: its segments are appended even when their names and content are those of the run before. When more than the last segment came again but not all, the playlist waits up to 5 seconds for the others, because it may have overtaken a segment of a new run. Then it counts as a repeat, also when it is of a new run that lost a segment, and adds only what follows the last segment; the answer to a repeat of two or more segments therefore takes 5 seconds. An encoder that starts again after a single segment therefore looks like one that repeats a request, and a segment that comes again with other content is another segment.
- A gap in the encoder's media sequence, a restart or an `EXT-X-DISCONTINUITY` of the encoder becomes a discontinuity. A playlist with `EXT-X-ENDLIST` ends the stream, also when it lists nothing new. A playlist that a later one overtook changes nothing.
- A segment's time is its `EXT-X-PROGRAM-DATE-TIME`, or continues from the segment before, or is its arrival less its duration.
- A new `channel.m3u8` removes the renditions it does not list, with their segments. A rendition number is not used again in its channel, so a playback URL never leads to other content.
- RFC 8216 makes a client ignore tags and attributes it does not know, and the simulator does. It refuses, with the reason, what it would have to act on: `EXT-X-KEY` other than `NONE`, `EXT-X-MAP`, `EXT-X-BYTERANGE`, `EXT-X-I-FRAMES-ONLY`, `EXT-X-GAP`, `EXT-X-DATERANGE`, `EXT-X-I-FRAME-STREAM-INF`, `EXT-X-SESSION-KEY`, `EXT-X-SESSION-DATA`, and `SUBTITLES` and `VIDEO` renditions. `EXT-X-START` and `EXT-X-PLAYLIST-TYPE` of the encoder have no effect on the output.

### Settings of an origin endpoint

Every stored setting either takes effect or makes the endpoint answer why it is not delivered; the code has one rule per setting and refuses a setting without a rule. The control plane stores a value outside the ranges below, and playback then answers HTTP 422.

| Setting | Effect |
| --- | --- |
| `ManifestName` | Name of the files; letters, digits, dots, hyphens and underscores, otherwise HTTP 501. |
| `Origination` | `DENY` answers HTTP 403. |
| `Whitelist` | The address of the connection must be in one of the CIDR blocks, otherwise HTTP 403. In the simulator that address is on the loopback interface. |
| `Authorization` | HTTP 501: the simulator does not read the CDN secret. |
| `TimeDelaySeconds` | 5 to 86,400, documented; shows only segments that arrived that long ago. It must be less than the startover window, otherwise HTTP 422. |
| `StartoverWindowSeconds` | Up to 14 days, documented. `?start=` and `&end=` (ISO 8601 or seconds since 1970, at most 24 hours apart) give that period; a start outside the window answers HTTP 404. The playlist has every segment from the first to the last of the period, also when the encoder set its clock back in between. `end` alone has no effect, as documented. The path form of these parameters answers HTTP 404. |
| `HlsPackage.PlaylistWindowSeconds` | 1 to 300 (the documented quota is 5 minutes); 60 when absent, a simulator choice. A playlist keeps at least three target durations, as RFC 8216 requires. |
| `HlsPackage.SegmentDurationSeconds` | AWS rounds it to a multiple of the ingested segment duration. The simulator delivers when that multiple is one and answers HTTP 501 otherwise. |
| `HlsPackage.ProgramDateTimeIntervalSeconds` | `EXT-X-PROGRAM-DATE-TIME` on the first segment, after discontinuities and at this interval; none when 0 or absent. |
| `HlsPackage.PlaylistType` | `EVENT` and `VOD` add `EXT-X-PLAYLIST-TYPE`, which is all that AWS documents of them. The playlist window still moves on, although RFC 8216 lets an `EVENT` playlist only grow and a `VOD` playlist not change, so a player may take the content for complete. Use `NONE` for a live stream. |
| `HlsPackage.AdMarkers` | `PASSTHROUGH` copies the encoder's `EXT-X-CUE`, `EXT-X-CUE-OUT`, `EXT-X-CUE-OUT-CONT`, `EXT-X-CUE-IN`, `EXT-OATCLS-SCTE35` and `EXT-X-ASSET` lines; `NONE` omits them. `SCTE35_ENHANCED` and `DATERANGE` answer HTTP 501. |
| `HlsPackage.AdTriggers`, `AdsOnDeliveryRestrictions` | No effect without ad markers; HTTP 501 with `PASSTHROUGH`, because the simulator reads no SCTE-35 message. |
| `HlsPackage.StreamSelection` | Orders and filters the variants by the `BANDWIDTH` the encoder declared, which includes audio; AWS uses the video bitrate. Variants without video are not filtered. |
| `HlsPackage.UseAudioRenditionGroup` | Must match the ingest: `true` when the encoder sends audio as `EXT-X-MEDIA` renditions, otherwise `false`. A mismatch answers HTTP 501, because tracks are not separated or combined. |
| `HlsPackage.IncludeIframeOnlyStream`, `IncludeDvbSubtitles` | `true` answers HTTP 501. |
| `DashPackage`, `CmafPackage`, `MssPackage` | HTTP 501. |

The first audio and the first captions rendition get `DEFAULT=YES` and `AUTOSELECT=YES`, as documented. Media playlists carry the documented headers `X-MediaPackage-Manifest-Last-Sequence` and `X-MediaPackage-Manifest-Last-Updated`. An `EXT-X-ENDLIST` from the encoder ends the output playlist until new segments arrive. Manifest filtering (`aws.manifestfilter`) answers HTTP 400.

### Limits and retention

| Limit | Value | Source |
| --- | --- | --- |
| Ingest streams per channel | 20 | MediaPackage quotas |
| Segment | 16 MiB | simulator |
| Playlist | 256 KiB, 200 variants and renditions, 2,000 segments, target duration of 60 seconds, 8 KiB of ad markers per segment | simulator |
| Segments held per channel | 5,000 and 256 MiB | simulator |
| Segments held in all | 512 MiB | simulator |
| Ingest requests in memory at one time | 128 MiB, of which a channel gets half of what the others leave, otherwise HTTP 503 | simulator |
| Playlists in progress at one time, such as those that wait for a segment | 128, of which a channel gets half of what the others leave, otherwise HTTP 503; one whose sender closed the connection gives way first | simulator |

A segment is stored and read in parts of 256 KiB, so a slow player holds one part and neither the database nor a place that another player needs. The listener ends a request or an answer after 30 seconds. The shares are per channel, not per caller, so somebody who may upload to many channels can still hold back the others. Playlists that wait for a lost segment and whose sender left can push each other out: with 20 renditions, segments of 1 second and `-hls_list_size 0`, a segment lost in every rendition holds the stream until the encoder pauses. Nothing is lost then; use longer segments or a shorter list.

A channel keeps, for each rendition, the longest time delay and startover window of its endpoints plus two playlist windows and a target duration; what is older is removed when the rendition gets a playlist. In a full channel the oldest part of the startover window is removed first, and a `start` before what is left answers HTTP 404. When only live content is left to remove, or when other channels hold the 512 MiB, a new segment answers HTTP 507 and says which.

A segment that no playlist lists stays while its channel receives segments, so that the only playlist of a presentation (`-hls_playlist_type vod`) finds them all at its end, within the limits above. It is removed when a playlist of the channel lists segments that arrived more than 10 minutes after it, or, 10 minutes after the last segment of its channel, when the next segment arrives in any channel. A channel that took 256 MiB of segments without a playlist therefore refuses more until 10 minutes after the last one it accepted, or until a playlist lists segments that arrived more than 10 minutes after the oldest.

## Sources

Read on 2026-12-13:

- The pinned botocore 1.41.6 `mediapackage` and `mediapackage-vod` models: operations, members, enumerations, errors and HTTP status codes of the error shapes.
- The service authorization references `https://servicereference.us-east-1.amazonaws.com/v1/mediapackage/mediapackage.json` and `.../mediapackage-vod/mediapackage-vod.json` (actions, resource types and the dependent actions under `Operations[].AuthorizedActions`).
- The [endpoints and quotas page](https://docs.aws.amazon.com/general/latest/gr/mediapackage.html) of the AWS General Reference and the user guide quota pages for live and VOD.
- The API reference pages [origin_endpoints](https://docs.aws.amazon.com/mediapackage/latest/apireference/origin_endpoints.html), [origin_endpoints-id](https://docs.aws.amazon.com/mediapackage/latest/apireference/origin_endpoints-id.html), [channels-id](https://docs.aws.amazon.com/mediapackage/latest/apireference/channels-id.html), [packaging_configurations](https://docs.aws.amazon.com/mediapackage-vod/latest/apireference/packaging_configurations.html) and [packaging_configurations-id](https://docs.aws.amazon.com/mediapackage-vod/latest/apireference/packaging_configurations-id.html).
- The user guide pages "Creating an endpoint", "Deleting a channel" (`channels-delete.html`), "Creating a packaging configuration" and "Deleting a packaging group" (`pkg-group-delete.html`), and "What is AWS Elemental MediaPackage?".

Read on 2026-12-24 for HLS ingest and delivery:

- The user guide pages [Live supported codecs and input types](https://docs.aws.amazon.com/mediapackage/latest/ug/supported-inputs-live.html), [Rotating credentials on an input URL](https://docs.aws.amazon.com/mediapackage/latest/ug/channels-rotate-creds.html), [Packager settings fields](https://docs.aws.amazon.com/mediapackage/latest/ug/endpoints-hls-packager.html), [Access control settings fields](https://docs.aws.amazon.com/mediapackage/latest/ug/endpoints-hls-access-control.html), [Stream selection fields](https://docs.aws.amazon.com/mediapackage/latest/ug/endpoints-hls-include-streams.html), [CDN authorization](https://docs.aws.amazon.com/mediapackage/latest/ug/cdn-auth.html), [Time-shifted viewing](https://docs.aws.amazon.com/mediapackage/latest/ug/time-shifted.html), [Manifest filtering](https://docs.aws.amazon.com/mediapackage/latest/ug/manifest-filtering.html), [Rendition groups](https://docs.aws.amazon.com/mediapackage/latest/ug/rendition-groups.html), [Live and VOD manifest reference](https://docs.aws.amazon.com/mediapackage/latest/ug/what-is-manifest.html), [SCTE-35 message options](https://docs.aws.amazon.com/mediapackage/latest/ug/scte.html), [Monitoring manifest update time](https://docs.aws.amazon.com/mediapackage/latest/ug/monitoring-manifest-last-updated.html) and [Live content quotas](https://docs.aws.amazon.com/mediapackage/latest/ug/live-quotas.html).
- The AWS Elemental MediaLive pages with the [form of the ingest URLs](https://docs.aws.amazon.com/medialive/latest/ug/hls-destinations-emp-info.html), an [example of the file names](https://docs.aws.amazon.com/medialive/latest/ug/hls-example-mediapackage.html) and the [ad marker tags](https://docs.aws.amazon.com/medialive/latest/ug/sample-manifests-hls.html).
- [RFC 8216](https://www.rfc-editor.org/rfc/rfc8216.html), HTTP Live Streaming.

No end-of-support or deprecation notice was found on these pages. The API reference "Common Errors" page returned no content. The control plane enforces no range for segment durations or windows; delivery does.

## Operations

| Operation | IAM actions checked | Behaviour |
| --- | --- | --- |
| CreateChannel | `mediapackage:CreateChannel` on `*`; `mediapackage:TagResource` on the new channel when Tags are given | As before, plus the documented quota and the tag check. |
| DeleteChannel | `mediapackage:DeleteChannel` on the channel | Refused while the channel has origin endpoints. |
| CreateOriginEndpoint | `mediapackage:CreateOriginEndpoint` on `*`; `mediapackage:TagResource` on the new endpoint when Tags are given; `iam:PassRole` on `Authorization.SecretsRoleArn` when given | Stores the endpoint under an existing channel. |
| DescribeOriginEndpoint, DeleteOriginEndpoint | `mediapackage:<operation>` on the endpoint ARN | Delete answers HTTP 202. |
| UpdateOriginEndpoint | `mediapackage:UpdateOriginEndpoint` on the endpoint ARN; `iam:PassRole` on `Authorization.SecretsRoleArn` when given | Replaces every modifiable member. |
| PUT to the ingest URL | `mediapackage:RotateIngestEndpointCredentials` on the channel ARN | See HLS ingest and delivery. |
| GET, HEAD of the playback URL | `mediapackage:DescribeOriginEndpoint` on the endpoint ARN | See HLS ingest and delivery. |
| ListOriginEndpoints | `mediapackage:ListOriginEndpoints` on `*` | `ChannelId` filter, `MaxResults`, `NextToken`. |
| CreatePackagingGroup | `mediapackage-vod:CreatePackagingGroup` on `*`; `mediapackage-vod:TagResource` when Tags are given; `iam:PassRole` on `Authorization.SecretsRoleArn` when given | As before, plus the quota and the dependent actions. |
| UpdatePackagingGroup | `mediapackage-vod:UpdatePackagingGroup` on the group; `iam:PassRole` on `Authorization.SecretsRoleArn` when given | As before. |
| DeletePackagingGroup | `mediapackage-vod:DeletePackagingGroup` on the group | Refused while the group has packaging configurations. |
| CreatePackagingConfiguration | `mediapackage-vod:CreatePackagingConfiguration` on `*`; `mediapackage-vod:TagResource` when Tags are given | Stores the configuration under an existing group. |
| DescribePackagingConfiguration, DeletePackagingConfiguration | `mediapackage-vod:<operation>` on the configuration ARN | Delete answers HTTP 202. |
| ListPackagingConfigurations | `mediapackage-vod:ListPackagingConfigurations` on `*` | `PackagingGroupId` filter, `MaxResults`, `NextToken`. |
| ConfigureLogs, harvest jobs, RotateChannelCredentials, RotateIngestEndpointCredentials, CreateAsset, DescribeAsset, ListAssets, DeleteAsset | none | HTTP 501 `UnknownOperationException`. |

The service authorization reference lists `iam:PassRole` as a dependent action of CreatePackagingConfiguration; the only role a packaging configuration can carry is the SPEKE key provider's `RoleArn` inside `Encryption`, which is refused, so no role is ever passed. A denied caller gets the same answer whether or not the resource exists, because the ARN is built from the ID before anything is read.

## Origin endpoints

- The channel must exist in the Region (`NotFoundException`, HTTP 404) and the ID must be unique in the Region (`UnprocessableEntityException`, HTTP 422). The API reference says the ID "must be unique for your account in this region" and gives no length or character rules; the simulator refuses an empty ID, an ID with a slash (it is used in request paths) and control characters.
- Every `Encryption` member of `HlsPackage`, `DashPackage`, `MssPackage` and `CmafPackage` is refused with `UnprocessableEntityException`: the simulator contacts no SPEKE key server and encrypts nothing. This is the explicit DRM limit.
- The packaging members are stored as given. The API reference marks each as optional and states no rule that exactly one is present and no ranges for durations and windows, so none is enforced.
- Defaults: `ManifestName` `index`, `Origination` `ALLOW`, `StartoverWindowSeconds` and `TimeDelaySeconds` 0 ("Omit this attribute or enter `0`"), `Whitelist` empty. UpdateOriginEndpoint follows the API reference: "all modifiable attributes that weren't specifically included in the request will reset to default values". The channel, ID, ARN, creation time and tags do not change.
- `Authorization` must name a Secrets Manager secret ARN and an IAM role ARN; the secret is not read and the role is not assumed.
- `Url` is returned for an endpoint with `HlsPackage`; it answers with the stream or with the reason there is none. Other endpoints have no `Url`, and no `HlsManifests[].Url` is returned.
- ARNs are `arn:aws:mediapackage:REGION:ACCOUNT:origin_endpoints/ID`; AWS uses a generated identifier in place of the ID. `CreatedAt` is an RFC 3339 time with second precision.

## Packaging configurations

- The packaging group must exist in the Region (`NotFoundException`) and the ID must be unique in the Region (`UnprocessableEntityException`). The same ID rules as for endpoints apply.
- Every `Encryption` member is refused with `UnprocessableEntityException`. The packaging members, including their required manifest lists, are stored as given.
- ARNs are `arn:aws:mediapackage-vod:REGION:ACCOUNT:packaging-configurations/ID`.

## Limits and errors

| Limit | Value | Source |
| --- | --- | --- |
| Channels per Region | 30 | AWS General Reference quota |
| Origin endpoints per channel | 10 | AWS General Reference quota |
| Packaging groups per Region | 10 | AWS General Reference quota |
| Packaging configurations per packaging group | 10 | AWS General Reference quota |
| Page size | 100 when `MaxResults` is omitted | simulator choice; the reference states no default |

A quota answers `TooManyRequestsException` (HTTP 429): the API reference describes 429 as "Your account has exceeded the quota allotted for the resource that you're creating". The user guide requires deleting a channel's endpoints before the channel and a group's packaging configurations before the group; the simulator refuses both with `UnprocessableEntityException`. A `NextToken` is bound to the operation, Region and filter; another token answers `UnprocessableEntityException`. Identity denials answer `ForbiddenException` (HTTP 403), which every channel, endpoint, group and configuration operation models ("cannot authorize the request"). TagResource, UntagResource and ListTagsForResource model no errors, so they answer the catalog defaults (`ValidationException` 400, `ResourceNotFoundException` 404, `AccessDeniedException` 403). Tag keys starting with `aws:` in any letter case are refused on creates and on TagResource. Generic channel and packaging group validation keeps its earlier answers (`ValidationException` 400, `ConflictException` 409 for a duplicate ID), which the official operations do not model.

Unsigned console and API reference requests must send `X-Simulator-Service: mediapackage` or `mediapackage-vod`; without it the gateway routes the path to Amazon S3. The API reference marks the header as required for both services.

## Restart and upgrade

Origin endpoints and packaging configurations are rows of the shared catalog table (kinds `originEndpoint` and `packagingConfiguration`), so they survive a restart and the generic tag operations reach them by ARN. Channels and packaging groups stored by earlier releases load unchanged; start-up writes no row. Ingested media is in the tables `aws_mediapackage_channels`, `aws_mediapackage_playlists`, `aws_mediapackage_segments` and `aws_mediapackage_parts` and survives a restart; database triggers delete it with the row of its channel.

## Verification

- Go tests: `internal/aws/catalog/mediapackage_endpoints_test.go` (wire shapes, defaults and update reset, DRM refusals, quotas pinned by literal, paging tokens, parent protection, `ForbiddenException`, the TagResource and PassRole dependent actions with allow, explicit deny and implicit deny, authorization before disclosure, Region isolation, concurrent updates, restart, 501 for unbound operations).
- Go tests of HLS: `internal/aws/catalog/mediapackage_hls_test.go` (playlists, discontinuity, the same stream again, lost and late segments, the shares of a channel, time delay, startover, refused settings and input, limits, deletion) and `internal/server/mediapackage_hls_test.go` (credentials, IAM and a restart through the authenticated listener).
- `test/e2e/mediapackage_hls.py` sends a synthetic picture and tone with FFmpeg and plays them with FFmpeg and ffprobe against the built binary; no CI step runs it.
- `test/e2e/catalog_fixtures/mediapackage.json` and `mediapackage-vod.json` run in `test/e2e/aws_catalog_fixtures.py`. `test/e2e/mediapackage_origins.py` drives both services with boto3 against the built binary for two teams with a restart; no CI step runs it, so it is run by hand.
- The console panels in `tools/console/src/mediapackage-origins.jsx` list, create and delete endpoints and packaging configurations with their own paging; helpers are tested in `tools/console/test/mediapackage-origins.test.mjs`.
- The finite model `formal/MediaPackageOrigins.tla` checks parent existence and protection, the quotas, that no DRM settings are stored, that a denied request changes nothing and Region isolation. It does not cover HLS ingest and delivery. It is a bounded model, not a proof of the implementation.
