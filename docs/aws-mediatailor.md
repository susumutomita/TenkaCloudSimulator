# AWS Elemental MediaTailor

The simulator serves the MediaTailor control plane (`mediatailor`, rest-json) and a local HLS playback data plane: ad insertion sessions with deterministic manifest rewriting. Operation names, members and errors come from the pinned botocore 1.41.6 model. Each AWS rule below links to the official page that was read; rules the simulator chose itself are marked as simulator choices.

## Playback configurations

PutPlaybackConfiguration, GetPlaybackConfiguration, ListPlaybackConfigurations and DeletePlaybackConfiguration keep their earlier catalog storage, so configurations stored before this change still load. Every read now returns the playback endpoints:

| Member | Value in the simulator |
| --- | --- |
| `HlsConfiguration.ManifestEndpointPrefix` | `/_simulator/providers/aws/v1/master/<hashed account>/<name>/` |
| `SessionInitializationEndpointPrefix` | `/_simulator/providers/aws/v1/session/<hashed account>/<name>/` |
| `PlaybackEndpointPrefix` | `/_simulator/providers/aws` |
| `DashConfiguration.ManifestEndpointPrefix` | not returned: only HLS is served |

AWS returns host names under `mediatailor.<region>.amazonaws.com`; the [guide](https://docs.aws.amazon.com/mediatailor/latest/ug/configurations-get-prefixes.html) gives no format the simulator could check, so the paths on the simulator's own origin are a simulator choice. The hashed account is derived from the configured account. Requests to these paths need the signing service `mediatailor`, as SigV4 credential scope or the `X-Simulator-Service` header, like every other local catalog request; without it the path is not routed to MediaTailor.

Names have 1 to 512 characters ([creating a configuration](https://docs.aws.amazon.com/mediatailor/latest/ug/configurations-create.html)) and no control characters. VideoContentSourceUrl (at most 512 characters), AdDecisionServerUrl (at most 25,000) and SlateAdUrl must be absolute HTTP or HTTPS URLs without control characters (the URL form is a simulator check). Tag keys starting with `aws:` in any letter case are refused on PutPlaybackConfiguration, the creates of the other resources and TagResource.

IAM, from the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/mediatailor/mediatailor.json): PutPlaybackConfiguration and ListPlaybackConfigurations are authorized on `*` (the reference lists no resource type), Get and Delete on the configuration ARN. A PutPlaybackConfiguration with tags also needs `mediatailor:TagResource` on the configuration, whether it creates or replaces it, and so do tagged CreateSourceLocation, CreateVodSource, CreateLiveSource and CreateChannel. CreatePrefetchSchedule lists the same dependent action, but the pinned model has no tags member for it. A denied request answers AccessDeniedException with HTTP 403 ([common errors](https://docs.aws.amazon.com/mediatailor/latest/apireference/CommonErrors.html)) and changes nothing.

## Playback sessions

| Request | Behaviour |
| --- | --- |
| `GET <HLS prefix><asset>.m3u8` | Starts a server-side session and returns the multivariant playlist ([server-side reporting](https://docs.aws.amazon.com/mediatailor/latest/ug/ad-reporting-server-side.html)). With `?aws.sessionId=<id>` it continues a client-side session for the same asset. |
| `POST <session prefix><asset>.m3u8` | Starts a client-side session and returns `manifestUrl` and, for `reportingMode` `client` (the default), `trackingUrl` ([client-side reporting](https://docs.aws.amazon.com/mediatailor/latest/ug/ad-reporting-client-side.html)). |
| `GET /v1/manifest/<hashed account>/<name>/<session>/<n>.m3u8` | One rendition of the session. |
| `GET /v1/tracking/<hashed account>/<name>/<session>` | `{"avails": []}`: no ad is ever inserted. |
| `/v1/dash/...` | HTTP 501. |

The origin manifest is VideoContentSourceUrl followed by the asset path. The simulator reads it only from an object of its own S3 store in the request's Region, named by a virtual-hosted (`https://<bucket>.s3.<region>.amazonaws.com/<key>`, or without the Region for us-east-1) or path-style (`https://s3.<region>.amazonaws.com/<bucket>/<key>`) URL, after `s3:GetObject` on that object is authorized for the caller; a denied caller learns nothing about the object. The caller's policy is read once per playback request, before the session transaction opens, and the console Play action follows the HTTP 302 of a media playlist asset only to a session manifest of the simulator. Any other origin is never contacted and answers HTTP 502, as do a missing object, an object over the 2 MB manifest quota ([quotas](https://docs.aws.amazon.com/mediatailor/latest/ug/quotas.html)) and a document that is not an HLS playlist. Origin URLs with dynamic variables are refused.

The rewrite is deterministic:

- Variant and rendition (`#EXT-X-MEDIA`) URIs of the multivariant playlist point at the session's `/v1/manifest` playlists; I-frame playlists, `#EXT-X-SESSION-KEY` and `#EXT-X-SESSION-DATA` URIs of the multivariant playlist, media segments, `#EXT-X-KEY` and `#EXT-X-MAP` URIs become absolute origin URLs, or use `CdnConfiguration.ContentSegmentUrlPrefix` for paths under the content source. A media playlist at the asset path is the only rendition: `GET /v1/master` starts a session and answers HTTP 302 to that session's `/v1/manifest/.../0.m3u8` playlist (a simulator choice), so playlist reloads refresh the one session instead of starting a new one each time. A refused media playlist is refused on the first request and stores no session.
- Ad markers (`EXT-X-CUE-OUT`, `EXT-X-CUE-OUT-CONT`, `EXT-X-CUE-IN`, `EXT-X-SPLICEPOINT-SCTE35` and `EXT-X-DATERANGE` with SCTE35 attributes, [HLS ad markers, linked from ad behavior](https://docs.aws.amazon.com/mediatailor/latest/ug/ad-behavior.html)) are removed. With `ManifestProcessingRules.AdMarkerPassthrough.Enabled`, `EXT-X-CUE-IN`, `EXT-X-CUE-OUT` and `EXT-X-SPLICEPOINT-SCTE35` are kept as the guide lists.
- The ad decision server is never contacted and no ad, slate or bumper is inserted. AWS inserts only ads it has transcoded ([how ad insertion works](https://docs.aws.amazon.com/mediatailor/latest/ug/what-is-flow.html)) and, without a slate, resumes the underlying content when no ad can fill a break ([ad behavior](https://docs.aws.amazon.com/mediatailor/latest/ug/ad-behavior.html)); the simulator transcodes nothing, so every break keeps the underlying content. A configured slate is not inserted either. `adsParams` with members and `ads.*` query parameters are refused because they could not reach an ad server; other query parameters and session members are refused as unsupported.

Sessions are stored in the team's SQLite database per Region and survive a restart. A session belongs to the configuration as created: replacing the configuration keeps it, deleting it ends it (a configuration created again under the same name does not adopt it). The quotas page says a session expires at ten times the manifest duration and is then answered with HTTP 400; the simulator uses the duration of the last media playlist it served for the session, and ten minutes before the first one (a simulator choice), evaluated on read. At most 1,000 sessions are kept per Region (a simulator limit, HTTP 429); expired sessions are removed first. Deleting a configuration immediately stops playback for its sessions. Their stored rows still count toward the regional limit until they expire.

## Not implemented

Channel assembly playback, programs, StartChannel and StopChannel, the channel policy operations, ConfigureLogsForChannel, ConfigureLogsForPlaybackConfiguration, GetChannelSchedule and ListAlerts answer HTTP 501. Prefetch schedules, source locations, VOD and live sources and channels remain stored records. DASH, server-guided ad insertion, ad prefetching, beacons and live pre-roll are not served.

## Console and tests

In **AWS service catalog**, select **AWS Elemental MediaTailor**. The **Playback sessions** panel lists playback configurations (following every NextToken), shows their endpoint prefixes, starts a server-side session for an asset path and shows the rewritten playlist, or initializes a client-side session and shows its URLs. A failed list or request is reported under its own name.

`test/e2e/mediatailor_playback.py` drives both session kinds with boto3 and the S3 store against the built binary, including a restart and a second team; no CI step runs it, so it is run by hand. `test/e2e/catalog_fixtures/mediatailor.json` runs under `test/e2e/aws_catalog_fixtures.py`. The finite model `formal/MediaTailorSessions.tla` checks that only a live, unexpired session of the configuration as it now exists is served, the session quota, fresh sequence numbers and refusal frames. It does not model manifest parsing or the rewrite, which the Go tests check. The model is not a proof of the implementation.
