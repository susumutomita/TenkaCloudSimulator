# AWS IoT SiteWise

AWS IoT SiteWise in the simulator stores asset models, assets, asset associations and asset property values locally, with a clock-evaluated lifecycle, and serves the ingestion and query APIs from those stored values. No SiteWise Edge gateway, formula engine, AWS IoT Core rule, storage tier or other AWS service is involved.

The service uses the rest-json protocol of the pinned botocore model (1.41.6, API version 2019-12-02) with the IAM prefix `iotsitewise`. Each team keeps its own process, SQLite database and token authority, and Regions are isolated. SDK clients must turn off host-prefix injection (`botocore.config.Config(inject_host_prefix=False)`), because the official `api.`, `data.` and `monitor.` host prefixes cannot address the loopback endpoint.

## Operations

| Area | Operations | Local behaviour |
| --- | --- | --- |
| Asset models | CreateAssetModel, DescribeAssetModel, ListAssetModels, DeleteAssetModel | Native. ARN `arn:aws:iotsitewise:<region>:<account>:asset-model/<id>`. |
| Assets | CreateAsset, DescribeAsset, ListAssets, DeleteAsset | Native. ARN `arn:aws:iotsitewise:<region>:<account>:asset/<id>`. |
| Associations | AssociateAssets, DisassociateAssets, ListAssociatedAssets | Native. |
| Property values | BatchPutAssetPropertyValue, GetAssetPropertyValue, GetAssetPropertyValueHistory | Native; values are stored per asset property. |
| Gateways and logging | CreateGateway, DescribeGateway, ListGateways, UpdateGateway, DeleteGateway, DescribeLoggingOptions, PutLoggingOptions | Generic configuration records, as before this change. |
| Tags | TagResource, UntagResource, ListTagsForResource | Asset models, assets and gateways. |

Every other operation of the pinned model answers HTTP 501 `UnknownOperationException`, among them UpdateAssetModel, UpdateAsset, DescribeAssetProperty, ListAssetProperties, UpdateAssetProperty, ListAssetModelProperties, ListAssetRelationships, the composite model and interface operations, BatchGetAssetPropertyValue, BatchGetAssetPropertyValueHistory, GetAssetPropertyAggregates, BatchGetAssetPropertyAggregates, GetInterpolatedAssetPropertyValues, ExecuteQuery, the bulk import, time series, portal, project, dashboard, access policy, dataset, computation model, action and assistant operations.

## Sources

- Operations, members, enums, required members and errors: the pinned botocore model. HTTP status per error comes from the model and the API reference (InvalidRequestException 400, ResourceNotFoundException 404, ResourceAlreadyExistsException and ConflictingOperationException 409, LimitExceededException 410); "Common Error Types" gives AccessDeniedException HTTP 403.
- IAM: the service authorization reference (`https://servicereference.us-east-1.amazonaws.com/v1/iotsitewise/iotsitewise.json`), read on 2026-12-19.
- Quotas: "AWS IoT SiteWise endpoints and quotas" (asset models per Region 10,000; assets per asset model 10,000; child assets per parent asset 2,000; hierarchy definitions per asset model 30; properties at the root of an ASSET_MODEL 500; data points per second per data quality per asset property 10). The member documentation of the pinned model still says 200 properties and 10 hierarchies; the quota page is newer and is used.
- "Asset and model states": ACTIVE is the only state in which assets and models can be queried and interacted with.
- "Delete assets in AWS IoT SiteWise" and the DeleteAsset and DeleteAssetModel API documentation: an asset must be disassociated from its parent and children first, an asset model's assets must be deleted first, and deleting an asset deletes its property data.
- The BatchPutAssetPropertyValue API reference: the inclusive [-7 days, +10 minutes] timestamp window and TimestampOutOfRangeException, overwriting of a value with the same timestamp and quality, per-entry authorization, up to 10 entries and 10 values per entry.
- The Variant documentation (doubles in [-10^10, 10^10], strings of "max length 1024", checked as 1024 bytes, without control characters) and "Define static data (attributes)" (32-bit integers, doubles in [-10^100, 10^100] for attribute defaults).

## Asset models

- Only the type ASSET_MODEL is supported; COMPONENT_MODEL and INTERFACE are refused. Properties are attributes (with an optional default value checked against the data type) or measurements (the forwarding configuration is stored and echoed); transform and metric properties are refused because the simulator evaluates no formula. Data types are STRING, INTEGER, DOUBLE and BOOLEAN; STRUCT, `dataTypeSpec`, composite models and every external ID are refused with InvalidRequestException.
- A hierarchy names a child asset model that must exist in the Region, or the model itself when the request supplies its own `assetModelId`. At most 500 properties and 30 hierarchies (documented quotas; LimitExceededException).
- IDs may be supplied as UUIDs (not the all-zero UUID) and must be unique within the model; an asset model ID or name already used in the Region answers ResourceAlreadyExistsException with `resourceId` and `resourceArn`.
- A model is CREATING for 2 seconds and then ACTIVE (a simulator duration). DescribeAssetModel returns the stored definition; `excludeProperties` returns an empty property list. `assetModelVersion` and the model version are not modeled; `ifMatch`, `ifNoneMatch` and `matchForVersionType` are refused.
- DeleteAssetModel refuses a model that still has assets, or that another model's hierarchy names (ConflictingOperationException), and otherwise removes it at once and answers DELETING.

## Assets and associations

- CreateAsset needs an ACTIVE model (ConflictingOperationException otherwise). An asset is CREATING for 2 seconds and then ACTIVE. Its properties and hierarchies are those of its model; an attribute's default value is not reported as a current value.
- AssociateAssets needs ACTIVE parent and child assets, a hierarchy of the parent's model and a child of that hierarchy's model. An asset has at most one parent; an association that would form a cycle is refused (InvalidRequestException); a repeated association answers ResourceAlreadyExistsException; a parent has at most 2,000 children (LimitExceededException). These refusal codes are the simulator's choice where the API reference names none.
- ListAssets with `filter` ALL (the default) needs `assetModelId`; TOP_LEVEL lists assets without a parent, optionally of one model. ListAssociatedAssets lists children (CHILD, the default) or the parent (PARENT), optionally through one hierarchy. Lists hold 1 to 250 items per page, 50 by default (documented), with a `nextToken` bound to the operation and Region.
- DeleteAsset refuses an asset with a parent or children (ConflictingOperationException) and otherwise removes the asset, its tags and all its property values at once and answers DELETING.
- `clientToken` on CreateAssetModel and CreateAsset replays the earlier answer for 24 hours; a token reused with other parameters, or naming a deleted resource, is refused with InvalidRequestException.

## Ingestion and queries

- BatchPutAssetPropertyValue takes 1 to 10 entries with distinct `entryId`s, each naming `assetId` and `propertyId` with 1 to 10 values. `propertyAlias` is refused because no alias can be set (UpdateAssetProperty is not implemented). Each entry is authorized on its asset on its own; a denied entry is reported as AccessDeniedException in `errorEntries` and the other entries are processed.
- An entry for a missing asset or property is ResourceNotFoundException, for an asset that is not ACTIVE ConflictingOperationException. A value whose timestamp is more than 7 days before or more than 10 minutes after the engine clock is TimestampOutOfRangeException. The value must set exactly one Variant member matching the data type: INTEGER a 32-bit integer, DOUBLE in [-10^10, 10^10], STRING at most 1024 bytes without control characters, BOOLEAN; `nullValue` needs the quality BAD or UNCERTAIN and the matching `valueType` (S, I, D or B). Quality defaults to GOOD.
- Without `enablePartialEntryProcessing` an invalid value fails its whole entry; with it the valid values are stored. Errors are grouped by code with the timestamps of the values they concern.
- A value with the timestamp and quality of a stored one replaces it; one with another quality is kept beside it. At most 10 values per second per quality are stored for an asset property (documented quota) and at most 10,000 values per asset property (a simulator choice); more answer LimitExceededException for those values.
- GetAssetPropertyValue returns the value with the latest timestamp (at the same instant GOOD before UNCERTAIN before BAD, a simulator choice), or no `propertyValue` when none was ingested. GetAssetPropertyValueHistory returns values after `startDate` and at or before `endDate` (both optional), optionally of one quality, ASCENDING by default, with at most `maxResults` per page (20,000 documented; 100 by default, a simulator choice). Both need an ACTIVE asset (InvalidRequestException otherwise).

## IAM

| Operation | Action | Resource checked |
| --- | --- | --- |
| CreateAssetModel | iotsitewise:CreateAssetModel | `*` (the reference lists no resource type) |
| DescribeAssetModel, DeleteAssetModel | iotsitewise:DescribeAssetModel, iotsitewise:DeleteAssetModel | the asset model |
| ListAssetModels | iotsitewise:ListAssetModels | `*` |
| CreateAsset | iotsitewise:CreateAsset | the asset model |
| ListAssets | iotsitewise:ListAssets | the asset model, or `*` without `assetModelId` |
| DescribeAsset, DeleteAsset, ListAssociatedAssets | the action of the same name | the asset |
| AssociateAssets, DisassociateAssets | the action of the same name | the parent asset |
| BatchPutAssetPropertyValue | iotsitewise:BatchPutAssetPropertyValue | each entry's asset |
| GetAssetPropertyValue, GetAssetPropertyValueHistory | the action of the same name | the asset |

The asset or model ARN is built from the requested UUID, so a denial answers AccessDeniedException whether or not the resource exists. Creates with tags (asset models, assets and gateways) also need iotsitewise:TagResource on the new resource. The reference lists iam:PassRole for CreateGateway, which names no role, so it is not evaluated. The `time-series` resource type is not modeled.

## Console

The AWS service catalog page for AWS IoT SiteWise shows an assets panel above the generic gateway and logging tabs: it lists every page of asset models, the assets of the selected model and the current value of each property of the selected asset. Each list keeps its own error, and a selection change drops a load for the previous selection.

## What is not implemented

Asset model and asset updates, asset property aliases and notifications, formula properties (transforms and metrics), composite models, component and interface models, external IDs, aggregates and interpolation, batch queries, SQL queries, bulk import, time series, storage configuration and the SiteWise Monitor portal APIs. No data is forwarded to AWS IoT Core, Amazon S3 or any other service.

## Tests

- Go: `internal/aws/catalog/sitewise_test.go` (lifecycle against the clock with a millisecond boundary, the timestamp window at both inclusive edges and after a further period, data types and qualities, duplicates and quotas, history ranges and pages, list pages, validation, associations and cycles, Region isolation, restart, rows of the previous release, damaged rows, allow, explicit deny and implicit deny per operation, per-entry authorization, TagResource on create, client tokens, HTTP 501, concurrent writes) and `sitewise_faults_test.go` (every native operation rerun with each storage operation failing; writes stay atomic and a retry recovers).
- E2E: `test/e2e/catalog_fixtures/iotsitewise.json` runs in `test/e2e/aws_catalog_fixtures.py` against the built binary with a second team and a restart. `test/e2e/iot_sitewise_workflow.py` drives the workflow with boto3, including a restart and pagination; no CI step runs it, it is run by hand.
- Console: `tools/console/test/sitewise-assets.test.mjs`.
- Formal: `formal/SiteWiseAssets.tla` (a bounded model; not a proof of the implementation).
