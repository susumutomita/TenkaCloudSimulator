# Amazon GameLift Servers

The simulator serves Amazon GameLift Servers builds, Anywhere fleets and registered computes from the pinned botocore 1.41.6 `gamelift` model (JSON 1.1, target prefix `GameLift`, signing name `gamelift`) against the team's SQLite database. Aliases, custom locations, game session queues and FlexMatch rule sets keep their earlier generic behaviour.

This is a part of issue #151, not all of it. The issue's minimal scope is "fleets, builds and game sessions; create/search/accept/terminate a bounded session lifecycle". Builds and fleets are served. Game sessions are not: in Amazon GameLift Servers a game session is hosted by a game server process that connects to the service through the server SDK (`InitSDK`, `ProcessReady`, `ActivateGameSession`, `AcceptPlayerSession`) over a WebSocket endpoint that `RegisterCompute` returns as `GameLiftServiceSdkEndpoint`. The simulator serves no such endpoint, so no process can become ready, and a `CreateGameSession` that succeeded would claim a session that nothing hosts. Every game session, player session, placement and matchmaking operation therefore answers HTTP 501. What is missing for the issue to close is a loopback server SDK endpoint authenticated by `GetComputeAuthToken`, which would add a new long-lived connection type to the gateway and the local token perimeter; that decision belongs to the integration owner.

## Sources

Read on 2026-12-13:

- The pinned botocore 1.41.6 `gamelift` model: operations, members, patterns, enumerations, errors and their documentation strings.
- The service authorization reference `https://servicereference.us-east-1.amazonaws.com/v1/gamelift/gamelift.json` (actions, resource types and ARN formats).
- The developer guide pages [Create a build with files in Amazon S3](https://docs.aws.amazon.com/gameliftservers/latest/developerguide/gamelift-build-cli-uploading-create-build.html), [IAM permission examples](https://docs.aws.amazon.com/gameliftservers/latest/developerguide/gamelift-iam-policy-examples.html), [Identity-based policy examples](https://docs.aws.amazon.com/gameliftservers/latest/developerguide/security_iam_id-based-policy-examples.html), [Set up an IAM service role](https://docs.aws.amazon.com/gameliftservers/latest/developerguide/setting-up-role.html) and [Create an Anywhere fleet](https://docs.aws.amazon.com/gameliftservers/latest/developerguide/fleets-creating-anywhere.html).
- The API reference pages [DeleteFleet](https://docs.aws.amazon.com/gameliftservers/latest/apireference/API_DeleteFleet.html), [DeleteBuild](https://docs.aws.amazon.com/gameliftservers/latest/apireference/API_DeleteBuild.html), [RegisterCompute](https://docs.aws.amazon.com/gameliftservers/latest/apireference/API_RegisterCompute.html) and [Common Errors](https://docs.aws.amazon.com/gameliftservers/latest/apireference/CommonErrors.html).
- The [endpoints and quotas page](https://docs.aws.amazon.com/general/latest/gr/gamelift.html) of the AWS General Reference.
- The Amazon GameLift Servers Go server SDK v5.6.1 source (module `github.com/amazon-gamelift/amazon-gamelift-servers-go-server-sdk/v5`), to confirm that game server processes talk to the service over a WebSocket connection, not over the HTTP API.

The pages "Register a compute" (`fleets-anywhere-register.html`), "Migrate to Amazon Linux 2023" and the operating system support page returned no readable content, so the end-of-support rules for `WINDOWS_2012`, `AMAZON_LINUX` and `AMAZON_LINUX_2` were not verified. The model's own documentation says that Amazon Linux 2 reaches end of support on 6/30/2025. The simulator accepts every modeled `OperatingSystem` value; a build is never deployed anywhere.

## Operations

| Operation | IAM actions checked | Behaviour |
| --- | --- | --- |
| CreateBuild | `gamelift:CreateBuild` on `*`, `iam:PassRole` on `StorageLocation.RoleArn`, `gamelift:TagResource` on the new build ARN when Tags are given | Checks that the storage role can read the build zip file in the local S3 store, then stores a READY build. |
| DescribeBuild, UpdateBuild, DeleteBuild | `gamelift:<operation>` on the build ARN | Build ID or build ARN of this Region and account. UpdateBuild changes `Name` and `Version`. |
| ListBuilds | `gamelift:ListBuilds` on `*` | Optional `Status` filter, `Limit` and `NextToken`. |
| CreateFleet | `gamelift:CreateFleet` on `*`, `gamelift:TagResource` on the new fleet ARN when Tags are given | Anywhere fleets only, created ACTIVE. |
| DescribeFleetAttributes, ListFleets | `gamelift:<operation>` on `*` | `FleetIds`, or every fleet of the Region in pages. |
| DescribeFleetLocationAttributes, UpdateFleetAttributes, DeleteFleet | `gamelift:<operation>` on the fleet ARN | Fleet ID or fleet ARN. |
| RegisterCompute, DescribeCompute, ListCompute, DeregisterCompute | `gamelift:<operation>` on the fleet ARN | Computes of an Anywhere fleet. |
| TagResource, UntagResource, ListTagsForResource | `gamelift:<operation>` on the resource ARN | Also reach builds and fleets. Computes have no tags. |
| CreateGameSession, SearchGameSessions, TerminateGameSession, CreatePlayerSession(s), DescribeGameSessions, StartGameSessionPlacement, StartMatchmaking, RequestUploadCredentials, GetComputeAuthToken, CreateScript, CreateContainerFleet, DescribeFleetCapacity, UpdateFleetCapacity and every other operation not listed here or in the catalog table | none | HTTP 501 `UnknownOperationException`. |

The service authorization reference lists no resource type for CreateBuild, CreateFleet, ListBuilds, ListFleets and DescribeFleetAttributes, so they are authorized on `*`. It lists `fleet` (and `containerFleet`) for the compute operations, so they are authorized on the fleet ARN. Its `Operations` list gives CreateBuild and CreateFleet the dependent actions `iam:PassRole` and `gamelift:TagResource` and every other bound operation only its own action. The simulator checks `iam:PassRole` on the build's storage role (the developer guide also says "You must have the `PassRole` permission" to create a build from Amazon S3) and `gamelift:TagResource` on the new ARN when a create carries tags. The only role a fleet can pass is `InstanceRoleArn`, which is refused, so CreateFleet never passes a role. Authorization comes before any read: a denied caller gets the same answer whether or not the build or fleet exists.

## Builds

- `OperatingSystem` and `StorageLocation` with `Bucket`, `Key` and `RoleArn` are required. The model says "You must specify a valid operating system in this request. There is no default value." A build without a storage location, which AWS answers with temporary upload credentials for a GameLift-owned bucket, is refused with `InvalidRequestException`, and RequestUploadCredentials answers 501.
- Inside the create transaction the role must be a role of the simulator account, trust `gamelift.amazonaws.com` (the trust policy of "Set up an IAM service role"), and its identity policy must allow `s3:GetObject` on `arn:aws:s3:::BUCKET/KEY`, or `s3:GetObjectVersion` when `ObjectVersion` is given (the "Access a game build file in Amazon S3" example grants both). The bucket must exist in the build's Region; the model says "The S3 bucket and your new build must be in the same Region." A bucket name with a dot is refused; the model says GameLift "doesn't support uploading from Amazon S3 buckets with names that contain a dot". The object, or the named version, must exist and must not be a delete marker. Any refusal answers `InvalidRequestException` with the reason and stores nothing; a storage fault answers `InternalServiceException`.
- The file is checked, not copied or unpacked. The build becomes READY in the same request; AWS creates it INITIALIZED and makes it READY after its own copy. `SizeOnDisk` is 0 as the model documents for a custom S3 location. `ServerSdkVersion` defaults to 4.0.2 as documented. INITIALIZED and FAILED never occur, so a `Status` filter of either lists nothing.
- Build IDs are `build-` followed by a UUID; ARNs are `arn:aws:gamelift:REGION:ACCOUNT:build/ID` as in the service authorization reference.

## Anywhere fleets and computes

- CreateFleet needs `ComputeType` `ANYWHERE`; the default `EC2` is refused because the simulator launches no instance. `Locations` must name one to ten existing custom locations of the Region, without repeats. The developer guide says a new Anywhere fleet "quickly moves through fleet statuses from `NEW` to `ACTIVE`"; the simulator creates it ACTIVE and reports each location ACTIVE.
- Members for managed EC2 hosting, Realtime scripts or the GameLift Agent (`BuildId`, `ScriptId`, `EC2InstanceType`, `EC2InboundPermissions`, `RuntimeConfiguration`, `FleetType`, `InstanceRoleArn`, `InstanceRoleCredentialsProvider`, `PeerVpcAwsAccountId`, `PeerVpcId`, `ServerLaunchPath`, `ServerLaunchParameters`, `LogPaths`) and `CertificateConfiguration` `GENERATED` are refused with `InvalidRequestException`. `CertificateConfiguration` `DISABLED` is accepted and is the documented default.
- `Name`, `Description`, `NewGameSessionProtectionPolicy` (default `NoProtection`), `ResourceCreationLimitPolicy`, `MetricGroups` and `AnywhereConfiguration` are stored, returned and changed by UpdateFleetAttributes. They have no effect because no game session exists.
- ListFleets with `BuildId` or `ScriptId` returns no fleet, because an Anywhere fleet deploys neither. DescribeFleetAttributes ignores `Limit` and `NextToken` when `FleetIds` are given and returns attributes only for fleets that exist, as documented.
- DeleteFleet removes the fleet and its registered computes in one transaction. No DELETING or TERMINATED fleet is kept. DeleteLocation refuses a custom location that a fleet uses with `InvalidRequestException`; this is a simulator choice, the reference does not say what AWS does.
- RegisterCompute requires `IpAddress` ("When registering an Anywhere fleet, an IP address is required") and a `Location` of the fleet; `DnsName` is optional. Names are unique within the fleet (`ConflictException`). A compute's status is `Active`, the value of the AWS CLI example and of the model's note that non-container fleets may return "Active". Its ARN is `arn:aws:gamelift:REGION:ACCOUNT:compute/NAME`. `CertificatePath` is stored but not returned, as the `Compute` shape has no such member. No `GameLiftServiceSdkEndpoint` or `GameLiftAgentEndpoint` is returned because none is served.
- DescribeCompute and DeregisterCompute take a compute name or a compute ARN of this Region and account. ListCompute filters by `Location`; `ContainerGroupDefinitionName` and `ComputeStatus` apply to container fleets and are refused. A missing fleet is `InvalidRequestException` for ListCompute, which models no `NotFoundException`.

## Limits

| Limit | Value | Source |
| --- | --- | --- |
| Builds per Region | 1,000 | AWS General Reference quota |
| Anywhere fleets per Region | 30 | AWS General Reference quota |
| Computes per Anywhere fleet | 100 | AWS General Reference quota |
| Locations in a fleet | 10 | AWS General Reference quota |
| `NewGameSessionsPerCreator` / `PolicyPeriodInMinutes` | at most 10 / 60 | AWS General Reference quotas |
| Tags per build or fleet | 50 | simulator limit (`TaggingFailedException`) |
| Reserved tag keys | `aws:` in any letter case refused on CreateBuild and CreateFleet (`TaggingFailedException`); keys with spaces are accepted, as AWS tagging rules allow; the generic TagResource keeps its earlier checks | simulator rule |
| Page size | 100 when `Limit` is omitted or larger | simulator choice; the reference states no default |

Quotas count stored rows inside the write transaction and answer `LimitExceededException`. A `NextToken` is bound to the operation, Region and filter; any other token is `InvalidRequestException`. Text members refuse control characters with `InvalidRequestException`. An ARN of another Region or account names nothing and is not found. Builds, fleets and computes of one Region are invisible from another, and each team has its own process and database.

## Errors

The DeleteFleet, DeleteBuild and RegisterCompute API reference pages document their client exceptions (`InvalidRequestException`, `NotFoundException`, `ConflictException`, `LimitExceededException`, `TaggingFailedException`, `InvalidFleetStatusException`, `NotReadyException`, `UnauthorizedException`) with HTTP 400 and `InternalServiceException` with HTTP 500; the simulator answers every GameLift client exception with HTTP 400 and internal faults with 500. An identity policy denial answers `AccessDeniedException` with HTTP 403, as the API reference Common Errors page lists it.

## Restart and upgrade

Builds and fleets are rows of the shared catalog table; computes are rows of `aws_gamelift_computes`. Both survive a restart. Rows that earlier releases stored (aliases, custom locations, queues and rule sets) are unchanged, and start-up writes no row.

## Verification

- Go tests: `internal/aws/catalog/gamelift_hosting_test.go` (wire shapes and timestamps, refusals without side effects, `iam:PassRole`, authorization before disclosure, quotas, paging tokens, Region isolation, concurrent writes, a target deleted during authorization, restart, 501 for unbound operations) and `internal/aws/gamelift_s3_test.go` (the S3 and IAM bridge against the real local stores).
- `test/e2e/catalog_fixtures/gamelift.json` runs in `test/e2e/aws_catalog_fixtures.py` with two teams and a restart. `test/e2e/gamelift_hosting.py` drives the whole workflow with boto3 against the built binary, including a denied participant, two teams and a restart. No CI step runs the standalone script; it is run by hand.
- The console panel `tools/console/src/gamelift-hosting.jsx` lists builds, fleets and a fleet's computes with their own paging, creates and deletes them, and drops a fleet's computes when another fleet is selected. Its helpers are tested in `tools/console/test/gamelift-hosting.test.mjs`.
- The finite model `formal/GameLiftAnywhereHosting.tla` checks authorization before change, the fleet and compute quotas, removal of computes with their fleet, builds only from readable storage and Region isolation. It is a bounded model, not a proof of the implementation.
