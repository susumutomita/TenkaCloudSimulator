# Amazon AppFlow

Flows and connector profiles are stored as definitions. One kind of flow also runs: an `OnDemand` flow that moves objects between two Amazon S3 buckets of this simulator, started by `StartFlow`. Each team runs its own process, SQLite database and token authority, and flows, profiles, runs and tokens belong to one Region.

| Operation | Behavior |
| --- | --- |
| CreateFlow, DescribeFlow, ListFlows, UpdateFlow, DeleteFlow | Definitions are validated against the official model. The source and the single destination must be Amazon S3 (`connectorType` S3, no `connectorProfileName`); an `Event` trigger is refused; a `Scheduled` trigger needs a schedule expression and an `OnDemand` trigger takes none. At most 100 flows exist per Region (a local limit). `UpdateFlow` keeps the members it omits. [CreateFlow](https://docs.aws.amazon.com/appflow/1.0/APIReference/API_CreateFlow.html), [DescribeFlow](https://docs.aws.amazon.com/appflow/1.0/APIReference/API_DescribeFlow.html), [ListFlows](https://docs.aws.amazon.com/appflow/1.0/APIReference/API_ListFlows.html), [UpdateFlow](https://docs.aws.amazon.com/appflow/1.0/APIReference/API_UpdateFlow.html), [DeleteFlow](https://docs.aws.amazon.com/appflow/1.0/APIReference/API_DeleteFlow.html) |
| CreateFlow and UpdateFlow `clientToken` | A retry of the same request within 8 hours (the window the AWS API reference states for a `clientToken`) returns the stored flow and writes nothing, so `lastUpdatedAt` does not move. A different request under a used token is refused with `ConflictException`; a new token applies a new update. After the 8 hours the token is forgotten and a request that carries it is treated as new: CreateFlow answers `ConflictException` when the flow name is taken and otherwise creates the flow, after which the token stands for that request, and UpdateFlow applies the update. [CreateFlow](https://docs.aws.amazon.com/appflow/1.0/APIReference/API_CreateFlow.html), [UpdateFlow](https://docs.aws.amazon.com/appflow/1.0/APIReference/API_UpdateFlow.html) |
| StartFlow | Runs the flow now, in one transaction, and returns `executionId`. See below. [StartFlow](https://docs.aws.amazon.com/appflow/1.0/APIReference/API_StartFlow.html) |
| DescribeFlowExecutionRecords | Lists the runs of one flow, newest first (a simulator choice), 20 per page by default, `maxResults` 1 to 100, with a `nextToken` tied to the Region and flow. [DescribeFlowExecutionRecords](https://docs.aws.amazon.com/appflow/1.0/APIReference/API_DescribeFlowExecutionRecords.html) |
| CreateConnectorProfile, DescribeConnectorProfiles, UpdateConnectorProfile, DeleteConnectorProfile | Store, list, replace and delete the configuration of a connector profile. See below. [CreateConnectorProfile](https://docs.aws.amazon.com/appflow/1.0/APIReference/API_CreateConnectorProfile.html), [DescribeConnectorProfiles](https://docs.aws.amazon.com/appflow/1.0/APIReference/API_DescribeConnectorProfiles.html), [UpdateConnectorProfile](https://docs.aws.amazon.com/appflow/1.0/APIReference/API_UpdateConnectorProfile.html), [DeleteConnectorProfile](https://docs.aws.amazon.com/appflow/1.0/APIReference/API_DeleteConnectorProfile.html) |
| Tags | [TagResource](https://docs.aws.amazon.com/appflow/1.0/APIReference/API_TagResource.html), [UntagResource](https://docs.aws.amazon.com/appflow/1.0/APIReference/API_UntagResource.html) and [ListTagsForResource](https://docs.aws.amazon.com/appflow/1.0/APIReference/API_ListTagsForResource.html) on the flow ARN. Connector profiles take no tags. |

## What a run does

`StartFlow` runs only a definition the local transfer can honour in full; any other definition answers `ConflictException` and changes nothing. A flow runs when:

- its trigger is `OnDemand` (no scheduler exists, so a `Scheduled` flow is stored but never activated or run; its `flowStatus` still reads `Active`, as for every stored flow);
- the source and destination are S3 buckets of this simulator in the flow's Region, and the bucket and the S3 permissions named below are in place;
- it has exactly one task, `Map_all`, with no exclusions, operator other than `NO_OP`, or destination field;
- `s3InputFileType` and `fileType` are both stated and equal, CSV or JSON (not Parquet);
- none of `kmsArn`, `metadataCatalogConfig`, `incrementalPullConfig`, `prefixConfig`, `aggregationConfig` or `preserveSourceDataTyping` is set, because the run would ignore them;
- if both sides are one bucket, the two prefixes do not overlap.

The run copies every current object whose key starts with the source `bucketPrefix`, byte for byte, with its content type, to `destination bucketPrefix + the rest of the source key` (the prefixes are joined as written; no separator is added). Writes use the native S3 store, so versioning, the storage quota and the bucket default storage class apply. A run admits at most 100 objects and 16 MiB (simulator limits; `ServiceQuotaExceededException`, nothing copied). A missing bucket, or a bucket of another Region, answers `ResourceNotFoundException`. A full native S3 store (64 MiB, or 10,000 stored objects and versions) answers `ServiceQuotaExceededException` and the whole run is rolled back. Everything happens in the request: no background work, and nothing is recorded by a refused run.

Real AppFlow parses records, converts formats and names its output files differently. This simulator does none of that, so `recordsProcessed` and `numParallelProcesses` are never reported, `bytesProcessed` equals `bytesWritten`, and every stored run is `Successful`. The official documentation does not state how an S3 to S3 flow names its output, defaults the file types or counts records; those rules were not checked and are not guessed.

A `clientToken` on `StartFlow` replays the stored run of that flow instead of running again for 8 hours after that run began, as the AWS API reference states; after that the same value starts a new run. The 100 newest runs of a flow are kept; older ones are dropped. Deleting a flow deletes its runs, so a flow created again under the same name starts with none. `DescribeFlow` reports `lastRunExecutionDetails` of the latest run.

## Connector profiles

A profile is configuration only: its name, connector type, `Public` connection mode and the `connectorProfileProperties` of that connector. It survives a restart.

- **Credentials are never kept.** `connectorProfileCredentials` is checked against the official shape and must belong to the same connector, and is then discarded. It is not stored, returned, logged or used. A profile reports no `credentialsArn`, because no secret exists. Nothing connects to the connector, so a stored profile does not show that its credentials work and `ConnectorAuthenticationException` never occurs. A retried `clientToken` is compared by a digest of the request.
- **No flow can use a profile.** Flows join only Amazon S3 buckets, and `connectorProfileName` in a flow is refused.
- Refused with `ValidationException` or as an unsupported member: `Private` mode, which needs AWS PrivateLink; `kmsArn`, which encrypts credentials that are not kept; `connectorLabel` and `CustomConnector`, which need `RegisterConnector`; the types that have no profile properties (S3, EventBridge, LookoutMetrics, Upsolver, CustomerProfiles); and properties or credentials of another connector.
- Names are unique in a Region (`ConflictException`). A Region holds 100 profiles, the [default quota](https://docs.aws.amazon.com/general/latest/gr/appflow.html) (`ServiceQuotaExceededException`).
- `UpdateConnectorProfile` replaces the properties and cannot change the connector type. A `clientToken` of either write applies once for 8 hours, as for flows.
- `DescribeConnectorProfiles` filters by `connectorProfileNames`, `connectorType` and `connectorLabel`, leaves out names that do not exist, and lists 20 profiles per page by default and 100 at most.

## Authorization

IAM actions are `appflow:<Operation>` on `arn:aws:appflow:<region>:<account>:flow/<name>`. Authorization precedes any disclosure of whether a flow exists. As a simulator rule that real AppFlow does not apply, `StartFlow` also requires the caller to be allowed `s3:ListBucket` on the source bucket, `s3:GetObject` on every source object and `s3:PutObject` on every destination key; a denial refuses the whole run. [Actions](https://docs.aws.amazon.com/service-authorization/latest/reference/list_amazonappflow.html) The service authorization reference lists the `flow` resource type for `StartFlow` and `DescribeFlowExecutionRecords`, which is what they check, and no other action for either. It lists no resource type for `CreateFlow`; the flow definition checks the new flow's ARN, as before this change, and that was not revisited. It lists none for `CreateConnectorProfile` and `DescribeConnectorProfiles` either, and both are authorized on `*`. `UpdateConnectorProfile` and `DeleteConnectorProfile` are authorized on `arn:aws:appflow:<region>:<account>:connectorprofile/<name>`. Creating or updating a Redshift profile also needs `iam:PassRole` on its `roleArn` and `dataApiRoleArn`.

## Not implemented

`StopFlow`, `CancelFlowExecutions`, `RegisterConnector`, `UnregisterConnector`, `UpdateConnectorRegistration`, `ResetConnectorMetadataCache`, `DescribeConnector`, `DescribeConnectors`, `DescribeConnectorEntity`, `ListConnectors` and `ListConnectorEntities` return HTTP 501 `UnknownOperationException`. No connection to a connector exists, so no flow reads from or writes to one. The model follows the official model of botocore 1.41.6.

## Console and checks

Open **AWS service catalog**, select **Amazon AppFlow**, then open a flow. The run history, **Start flow** and its errors use the same API as boto3 and Scalar. The **Connector profiles** tab lists, creates and deletes profiles through that API. `test/e2e/appflow_transfer.py` drives the runs and the profiles against a built binary, including a restart and a second team, and reads them in the console and through the API reference; the `service-scripts` job of a manual CI run starts it. `formal/AppFlowRuns.tla` is a finite model of the run, token, retention and refusal rules, not a proof of the Go code.
