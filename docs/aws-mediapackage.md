# AWS Elemental MediaPackage

The simulator serves AWS Elemental MediaPackage live channels and origin endpoints (botocore model `mediapackage`) and MediaPackage VOD packaging groups and packaging configurations (`mediapackage-vod`) from the pinned botocore 1.41.6 models (REST JSON) against the team's SQLite database. They are stored configuration: nothing is ingested, packaged, encrypted or delivered. MediaPackage v2 (`mediapackagev2`) keeps its channel groups and channels as before and is not changed here.

This is a part of issue #223, not all of it. The issue's minimal scope is "channels, origin endpoints and packaging policy; bounded local manifest/package path and explicit DRM limits". Channels, origin endpoints and packaging configurations are served, and the DRM limit is explicit: every `Encryption` member is refused. The "bounded local manifest/package path" is not delivered. A playable path would need either live ingest (HLS pushed to a WebDAV ingest endpoint) or VOD assets (CreateAsset ingests an HLS, DASH or CMAF source from Amazon S3), and an egress URL that serves the packaged manifests and segments. Those URLs are fetched without SigV4 by players, and the simulator's gateway routes an unsigned request only by `X-Simulator-Service`; without it the path falls to Amazon S3. Serving egress therefore needs a new data-plane route in the gateway and the local token perimeter, which is the integration owner's decision. Until then CreateAsset and the other asset operations answer HTTP 501 and no `Url` is ever returned.

## Sources

Read on 2026-12-13:

- The pinned botocore 1.41.6 `mediapackage` and `mediapackage-vod` models: operations, members, enumerations, errors and HTTP status codes of the error shapes.
- The service authorization references `https://servicereference.us-east-1.amazonaws.com/v1/mediapackage/mediapackage.json` and `.../mediapackage-vod/mediapackage-vod.json` (actions, resource types and the dependent actions under `Operations[].AuthorizedActions`).
- The [endpoints and quotas page](https://docs.aws.amazon.com/general/latest/gr/mediapackage.html) of the AWS General Reference and the user guide quota pages for live and VOD.
- The API reference pages [origin_endpoints](https://docs.aws.amazon.com/mediapackage/latest/apireference/origin_endpoints.html), [origin_endpoints-id](https://docs.aws.amazon.com/mediapackage/latest/apireference/origin_endpoints-id.html), [channels-id](https://docs.aws.amazon.com/mediapackage/latest/apireference/channels-id.html), [packaging_configurations](https://docs.aws.amazon.com/mediapackage-vod/latest/apireference/packaging_configurations.html) and [packaging_configurations-id](https://docs.aws.amazon.com/mediapackage-vod/latest/apireference/packaging_configurations-id.html).
- The user guide pages "Creating an endpoint", "Deleting a channel" (`channels-delete.html`), "Creating a packaging configuration" and "Deleting a packaging group" (`pkg-group-delete.html`), and "What is AWS Elemental MediaPackage?".

No end-of-support or deprecation notice was found on these pages. The API reference "Common Errors" page returned no content. The field pages linked from "Creating an endpoint" (`endpoints-hls-new.html` and others) were not read, so no range for segment durations or windows is enforced.

## Operations

| Operation | IAM actions checked | Behaviour |
| --- | --- | --- |
| CreateChannel | `mediapackage:CreateChannel` on `*`; `mediapackage:TagResource` on the new channel when Tags are given | As before, plus the documented quota and the tag check. |
| DeleteChannel | `mediapackage:DeleteChannel` on the channel | Refused while the channel has origin endpoints. |
| CreateOriginEndpoint | `mediapackage:CreateOriginEndpoint` on `*`; `mediapackage:TagResource` on the new endpoint when Tags are given; `iam:PassRole` on `Authorization.SecretsRoleArn` when given | Stores the endpoint under an existing channel. |
| DescribeOriginEndpoint, DeleteOriginEndpoint | `mediapackage:<operation>` on the endpoint ARN | Delete answers HTTP 202. |
| UpdateOriginEndpoint | `mediapackage:UpdateOriginEndpoint` on the endpoint ARN; `iam:PassRole` on `Authorization.SecretsRoleArn` when given | Replaces every modifiable member. |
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
- No `Url` (and no `HlsManifests[].Url`) is returned, because nothing is served.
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

Origin endpoints and packaging configurations are rows of the shared catalog table (kinds `originEndpoint` and `packagingConfiguration`), so they survive a restart and the generic tag operations reach them by ARN. Channels and packaging groups stored by earlier releases load unchanged; start-up writes no row.

## Verification

- Go tests: `internal/aws/catalog/mediapackage_endpoints_test.go` (wire shapes, defaults and update reset, DRM refusals, quotas pinned by literal, paging tokens, parent protection, `ForbiddenException`, the TagResource and PassRole dependent actions with allow, explicit deny and implicit deny, authorization before disclosure, Region isolation, concurrent updates, restart, 501 for unbound operations).
- `test/e2e/catalog_fixtures/mediapackage.json` and `mediapackage-vod.json` run in `test/e2e/aws_catalog_fixtures.py`. `test/e2e/mediapackage_origins.py` drives both services with boto3 against the built binary for two teams with a restart; no CI step runs it, so it is run by hand.
- The console panels in `tools/console/src/mediapackage-origins.jsx` list, create and delete endpoints and packaging configurations with their own paging; helpers are tested in `tools/console/test/mediapackage-origins.test.mjs`.
- The finite model `formal/MediaPackageOrigins.tla` checks parent existence and protection, the quotas, that no DRM settings are stored, that a denied request changes nothing and Region isolation. It is a bounded model, not a proof of the implementation.
