# Amazon GameLift Streams

The simulator serves the control plane of Amazon GameLift Streams: applications and stream groups, with their locations, capacities and application associations. It streams no media. Every stream session operation answers `UnknownOperationException` with HTTP 501.

Issue: #152. Model: `gameliftstreams` (rest-json), pinned botocore model. Code: `internal/aws/catalog/gameliftstreams.go`, the S3 bridge `internal/aws/gameliftstreams_s3.go`, the console panel `tools/console/src/gameliftstreams-groups.jsx`, and the formal model `formal/GameLiftStreamsAssociations.tla`.

## Operations

| Operation | What the simulator does |
| --- | --- |
| CreateApplication | Validates the request and stores the application. It then checks the local S3 store, inside the same transaction, for the object `<ApplicationSourceUri>/<ExecutablePath>` in a bucket of the request's Region. The application is `READY` when the object exists, with one `COMPLETED` replication status for the Region. Otherwise it is `ERROR` with `StatusReason` `accessDenied`. Answers 201. |
| GetApplication, ListApplications | Read the stored applications of the Region. `ListApplications` pages with `MaxResults` (default 25) and `NextToken`. |
| UpdateApplication | Changes `Description`, `ApplicationLogPaths` and `ApplicationLogOutputUri`. |
| DeleteApplication | Refused with `ValidationException` while any stream group is associated with the application. A stream group's default application is always associated, so this also covers the default. |
| CreateStreamGroup | Creates the group with its primary location (the request's Region) and every location in `LocationConfigurations`. With `DefaultApplicationIdentifier`, the application must be `READY`; it becomes the default application and is associated with the group. The response says `ACTIVATING` for the group and its locations. Answers 201. |
| GetStreamGroup, ListStreamGroups | Read the group. It is `ACTIVE`, or `EXPIRED` from `ExpiresAt` on (365 days after creation), evaluated on read against the engine clock. `ListStreamGroups` pages with `MaxResults` (default 25) and `NextToken`. |
| UpdateStreamGroup | Changes `Description`, the capacities of locations already in the group, and the default application. The new default must already be associated and `READY`. |
| AddStreamGroupLocations, RemoveStreamGroupLocations | Add new locations (answered as `ACTIVATING`) or remove existing ones. The primary location cannot be removed. |
| AssociateApplications | Associates `READY` applications. A group without a default takes the first application as its default. |
| DisassociateApplications | Removes associations. When the default application is removed, the first remaining associated application becomes the default; with none left, the group has no default. Applications that are not associated are left out of `ApplicationArns`. |
| DeleteStreamGroup | Deletes the group in any status and removes every association that refers to it. Answers 204. |
| TagResource, UntagResource, ListTagsForResource | Tags of applications and stream groups by ARN. |

## Rules and where they come from

- **Runtime environments** (CreateApplication `RuntimeEnvironment` reference): `UBUNTU`/`22_04_LTS`, `WINDOWS`/`2022`, and `PROTON`/`20250516`, `20241007` and `20230704`. Any other pair is a `ValidationException`.
- **Executable** (`ExecutablePath` reference): the path is relative to `ApplicationSourceUri` and must stay inside it. Absolute paths and `..` segments are refused. A backslash counts as a path separator. Windows and Proton executables must end with `.exe`, `.cmd` or `.bat`.
- **Logs** (`ApplicationLogOutputUri` reference): the output URI is required when `ApplicationLogPaths` lists a path. This is checked on create and on the merged result of an update. Log paths follow the executable's containment rule.
- **Capacity** (CreateStreamGroup and UpdateStreamGroup references): capacities are whole multiples of the stream class tenancy. Tenancy is 2 for the `_high` classes and 1 otherwise. A new location defaults to an always-on capacity equal to the tenancy and an on-demand capacity of 0. `RequestedCapacity` reports the always-on capacity.
- **Locations** ("Regions, quotas, and limitations" in the developer guide): the 12 streaming locations `us-east-1`, `us-east-2`, `us-west-2`, `ap-south-1`, `ap-northeast-2`, `ap-southeast-2`, `ap-northeast-1`, `eu-central-1`, `eu-west-1`, `eu-west-2`, `eu-north-1` and `sa-east-1`. A location may appear only once in a request. Adding a location that the group already has is refused, and so is updating or removing one that it does not have.
- **ACTIVE only** (operation references): updates, location changes, associations and disassociations require an `ACTIVE` group. An `EXPIRED` group answers `ValidationException`.
- **Age** (CreateStreamGroup reference): a group that is 180 days old or older takes no new association (`ValidationException`). It expires 365 days after creation.
- **Quotas** (Amazon GameLift Streams endpoints and quotas): 20 applications and 5 stream groups per Region. Exceeding either answers `ServiceQuotaExceededException` (HTTP 402).
- **Client tokens**: `CreateApplication` uses the catalog's generic token handling. `CreateStreamGroup` replays the same group for the same token and parameters within 24 hours. The same token with other parameters, or for a deleted group, answers `ConflictException`. The replay lookup and the purge of old tokens use the same 24-hour lifetime.

## Authorization

Actions follow the service authorization reference (`Operations[].AuthorizedActions`):

- `CreateApplication` is authorized against `*`. With `Tags`, `TagResource` is also authorized on the new ARN.
- `CreateStreamGroup` is authorized against `*`. With `Tags`, `TagResource` is authorized on the new group's ARN. With `DefaultApplicationIdentifier`, `AssociateApplications` is authorized on the application and on the new group.
- `AssociateApplications` and `DisassociateApplications` are authorized on the stream group and on every named application. A missing application is checked against its would-be ARN before `ResourceNotFoundException` is returned, so a denied caller learns nothing.
- Every other operation is authorized on its target ARN, or on `*` for the list operations. `UpdateStreamGroup` lists only the stream group, so a new default application gets no further check.
- A denial answers `AccessDeniedException` (HTTP 403), as the model declares, and changes nothing.

## Limits

- Nothing is copied from Amazon S3, cached or replicated. Only the executable's presence is checked: bucket policies are not evaluated, its content (for example the shebang line of a Linux script) is not inspected, and the size and file-count quotas are not enforced. Removing the object later does not change a `READY` application. Nothing is written to `ApplicationLogOutputUri`.
- Applications stored by an earlier simulator version stay `INITIALIZED`. They can be read and deleted, but not associated.
- No compute is provisioned. `AllocatedCapacity` and `IdleCapacity` are never reported, the per-location GPU quotas (0 by default in AWS, adjustable per account) are not enforced, and `ACTIVE_WITH_ERRORS`, `ERROR` and `noAvailableInstances` never occur.
- A group and its locations are `ACTIVE` once the creating or adding request completes, because there is nothing to provision.
- The primary location is the request's Region, which must be a streaming location. The four primary-location endpoints (us-east-2, us-west-2, ap-northeast-1, eu-central-1) are not enforced.
- Stream sessions and everything that depends on them return 501: `StartStreamSession`, `GetStreamSession`, `ListStreamSessions`, `ListStreamSessionsByAccount`, `TerminateStreamSession`, `CreateStreamSessionConnection` and `ExportStreamSessionFiles`. A session needs WebRTC signaling and a running application, which the simulator does not provide. The rule that an application in a running session cannot be deleted therefore never applies.
- IAM condition keys (`aws:RequestTag`, `aws:TagKeys`, `aws:ResourceTag`) are not evaluated.

## Verification

- `go test ./internal/aws/catalog -run TestGameLiftStreams` covers the wire shapes, every refusal without side effects, the quotas, the age and expiry rules on the engine clock, client tokens, paging, Region isolation, restart, rows written by the previous version, allow, implicit deny and explicit deny for every bound operation, the 501 boundary, and storage failures.
- `go test ./internal/aws -run TestGameLiftStreamsContent` covers the S3 bridge.
- `python3 -B test/e2e/aws_catalog_fixtures.py gameliftstreams` and `python3 -B test/e2e/gameliftstreams_control.py` drive the built binary with boto3, including a restart.
- `formal/GameLiftStreamsAssociations.tla` checks the association, default, deletion, location, authorization, age and Region-isolation invariants, with one mutant per property.
- `node --test tools/console/test/gameliftstreams-groups.test.mjs` covers the console panel's helpers.
