# Amazon Quick Sight

Issue #76. The simulator serves a bounded Amazon Quick Sight workflow over the official REST JSON protocol (`quicksight`, API version 2018-04-01, botocore 1.41.6): an Amazon S3 data source, a SPICE dataset imported from CSV or TSV files in the native S3 store, analyses and dashboards built from definitions, dashboard versions and publishing, and dashboard sharing with groups that decides what `SearchDashboards` returns. Folders and namespaces remain the generic stored records they were before. Each team runs its own process, SQLite database and token authority; every Region keeps its own records.

Nothing is rendered, queried or embedded. The simulator counts the rows of the files it imports; it keeps no row values, so no visual, query or export can read them.

## Operations

| Area | Operations | Behaviour |
| --- | --- | --- |
| Data sources | CreateDataSource, DescribeDataSource, ListDataSources, UpdateDataSource, DeleteDataSource | Type `S3` with `S3Parameters.ManifestFileLocation` only. The manifest is read by ingestions, not when the data source is written. |
| Datasets | CreateDataSet, DescribeDataSet, ListDataSets, UpdateDataSet, DeleteDataSet | `ImportMode` `SPICE`, exactly one `S3Source` table of `STRING` input columns. Create and update start an ingestion inside the request and return its `IngestionArn` and `IngestionId`. |
| Ingestions | CreateIngestion, DescribeIngestion, ListIngestions | `FULL_REFRESH` reads the manifest and its files again. `CancelIngestion` is not bound (501): an ingestion has finished before the request returns. |
| Groups | CreateGroup, DescribeGroup, ListGroups, DeleteGroup | Default namespace only; the sharing principals. |
| Analyses | CreateAnalysis, DescribeAnalysis, DescribeAnalysisDefinition, ListAnalyses, UpdateAnalysis, DeleteAnalysis, RestoreAnalysis | Definition-based; recovery window evaluated on read. |
| Dashboards | CreateDashboard, DescribeDashboard, DescribeDashboardDefinition, ListDashboards, ListDashboardVersions, UpdateDashboard, UpdateDashboardPublishedVersion, DeleteDashboard | Definition-based, with versions and a published version. |
| Sharing | DescribeDashboardPermissions, UpdateDashboardPermissions, SearchDashboards | Grants to groups; search by group or name. |
| Generic records | CreateFolder, DescribeFolder, ListFolders, UpdateFolder, DeleteFolder, CreateNamespace, DescribeNamespace, ListNamespaces, DeleteNamespace, TagResource, UntagResource, ListTagsForResource | Unchanged from the previous release. |

API reference page of each native operation:

- Data sources: [CreateDataSource](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_CreateDataSource.html) · [DescribeDataSource](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_DescribeDataSource.html) · [ListDataSources](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_ListDataSources.html) · [UpdateDataSource](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_UpdateDataSource.html) · [DeleteDataSource](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_DeleteDataSource.html)
- Datasets: [CreateDataSet](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_CreateDataSet.html) · [DescribeDataSet](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_DescribeDataSet.html) · [ListDataSets](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_ListDataSets.html) · [UpdateDataSet](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_UpdateDataSet.html) · [DeleteDataSet](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_DeleteDataSet.html)
- Ingestions: [CreateIngestion](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_CreateIngestion.html) · [DescribeIngestion](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_DescribeIngestion.html) · [ListIngestions](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_ListIngestions.html)
- Groups: [CreateGroup](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_CreateGroup.html) · [DescribeGroup](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_DescribeGroup.html) · [ListGroups](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_ListGroups.html) · [DeleteGroup](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_DeleteGroup.html)
- Analyses: [CreateAnalysis](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_CreateAnalysis.html) · [DescribeAnalysis](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_DescribeAnalysis.html) · [DescribeAnalysisDefinition](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_DescribeAnalysisDefinition.html) · [ListAnalyses](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_ListAnalyses.html) · [UpdateAnalysis](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_UpdateAnalysis.html) · [DeleteAnalysis](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_DeleteAnalysis.html) · [RestoreAnalysis](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_RestoreAnalysis.html)
- Dashboards: [CreateDashboard](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_CreateDashboard.html) · [DescribeDashboard](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_DescribeDashboard.html) · [DescribeDashboardDefinition](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_DescribeDashboardDefinition.html) · [ListDashboards](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_ListDashboards.html) · [ListDashboardVersions](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_ListDashboardVersions.html) · [UpdateDashboard](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_UpdateDashboard.html) · [UpdateDashboardPublishedVersion](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_UpdateDashboardPublishedVersion.html) · [DeleteDashboard](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_DeleteDashboard.html)
- Sharing: [DescribeDashboardPermissions](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_DescribeDashboardPermissions.html) · [UpdateDashboardPermissions](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_UpdateDashboardPermissions.html) · [SearchDashboards](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_SearchDashboards.html)

Every other operation of the pinned model answers `UnknownOperationException` with HTTP 501. That includes templates, themes, topics, users, embedding, refresh schedules, folder membership, `CancelIngestion`, `SearchAnalyses`, `SearchDataSets`, `SearchDataSources`, and the permission operations of analyses, datasets and data sources.

## Sources

The operations, members, enums, length limits and error shapes come from the pinned botocore model. The IAM actions come from the service authorization reference (`https://servicereference.us-east-1.amazonaws.com/v1/quicksight/quicksight.json`, version v1.5, read on 2026-12-13). Other rules come from these pages, read on 2026-12-13:

- [Supported formats for Amazon S3 manifest files](https://docs.aws.amazon.com/quicksight/latest/user/supported-manifest-file-format.html): `fileLocations` with `URIs` or `URIPrefixes`; `globalUploadSettings` with `format` (default CSV), `delimiter` (default comma), `textqualifier` (default double quote) and `containsHeader` (default true).
- [Data source quotas](https://docs.aws.amazon.com/quicksight/latest/user/data-source-limits.html): 2,000 columns per file, 127 characters per column name, 2,047 characters per field, 1,000 files per manifest.
- [CreateIngestion](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_CreateIngestion.html) and the [Quick Sight quotas](https://docs.aws.amazon.com/general/latest/gr/quicksight.html): 32 manual refreshes per dataset in 24 hours in Enterprise edition (8 in Standard edition).
- [CreateDataSet](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_CreateDataSet.html): an ingestion is triggered by creating a SPICE dataset.
- [DeleteAnalysis](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_DeleteAnalysis.html): `RecoveryWindowInDays` 7 to 30, default 30, not with `ForceDeleteWithoutRecovery`; the analysis remains visible in the API until it is deleted.
- [UpdateDashboard](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_UpdateDashboard.html): an update creates a new version and does not publish it. [DescribeDashboard](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_DescribeDashboard.html): without a version number the latest published version is described. [DeleteDashboard](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_DeleteDashboard.html): with a version number only that version is deleted.
- [DashboardSearchFilter](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_DashboardSearchFilter.html): exactly one filter; `StringLike` only for `DASHBOARD_NAME`, which matches a substring; the `DIRECT_` filters ignore implicit permissions from folders or groups.
- [CreateGroup](https://docs.aws.amazon.com/quicksight/latest/APIReference/API_CreateGroup.html): up to 10,000 groups in a namespace; the group ARN is `arn:aws:quicksight:<region>:<account>:group/default/<group-name>`.
- [Common Errors](https://docs.aws.amazon.com/quicksight/latest/APIReference/CommonErrors.html) lists `AccessDeniedException` with HTTP 403, while the model and the operation pages (for example DescribeDashboard) give 401. The simulator answers 401, the status of the model's error shape.

Not checked, because no page the simulator's authors could read states it: which action lists AWS accepts for dashboard viewers and owners, whether `ListAnalyses` returns analyses scheduled for deletion, which error AWS returns for restoring an analysis that is not scheduled for deletion, how AWS orders list results, and whether AWS matches `DASHBOARD_NAME` case-insensitively. The simulator's choices for these are listed below.

## Dependencies

| Dependency | Need | State |
| --- | --- | --- |
| Amazon S3 (native object store) | Required: the manifest and the files an ingestion reads | Implemented in the simulator; read through `core.ReadObjectSnapshot` in the request's database snapshot. |
| IAM (local identity policies) | Required: every `quicksight:` action, `quicksight:PassDataSource`, `quicksight:PassDataSet` and `s3:GetObject` | Implemented; evaluated by the local policy engine. |
| Quick Sight service role, VPC connections, Secrets Manager, KMS | Optional in AWS | Not used: `RoleArn`, `VpcConnectionProperties`, `Credentials` and customer managed keys are refused or not modeled. |
| Other data engines (Athena, RDS, Redshift and others) | Optional in AWS | Not available: every non-S3 data source type is refused. |

No other issue is a prerequisite: both required dependencies are already native in the simulator, so no dependency issue number applies.

## IAM

Each operation checks exactly the actions the reference lists for the request shapes the simulator accepts. Members that would need another listed action (`Tags` for `TagResource`, `FolderArns` for `CreateFolderMembership`, `RoleArn` for `iam:PassRole`, templates and themes for `DescribeTemplate` and `DescribeTheme`) are refused instead.

| Operation | Actions and resources |
| --- | --- |
| CreateDataSource, ListDataSources, ListDataSets, ListIngestions, ListGroups, ListAnalyses, ListDashboards, SearchDashboards | `quicksight:<Operation>` on `*` |
| Describe, Update, DeleteDataSource | the operation on `datasource/<id>` |
| CreateDataSet | `quicksight:CreateDataSet` and `quicksight:PassDataSource` on the data source ARN |
| UpdateDataSet | `quicksight:UpdateDataSet` on `dataset/<id>` and on the data source ARN, `quicksight:PassDataSource` on the data source ARN |
| Describe, DeleteDataSet | the operation on `dataset/<id>` |
| CreateIngestion, DescribeIngestion | the operation on `dataset/<id>/ingestion/<ingestion-id>` |
| Create, Describe, DeleteGroup | the operation on `group/default/<name>` |
| CreateAnalysis, UpdateAnalysis, CreateDashboard, UpdateDashboard | the operation on the analysis or dashboard ARN, `quicksight:PassDataSet` on each declared dataset |
| DescribeAnalysisDefinition, DescribeDashboardDefinition | `quicksight:DescribeAnalysis`, `quicksight:DescribeDashboard` |
| Other analysis and dashboard operations | the operation on the analysis or dashboard ARN |

An ingestion also evaluates `s3:GetObject` for the caller: on the manifest before the manifest is read, and on every object the manifest lists before any of them is read. AWS reads with the Quick Sight service role or the data source's role; the simulator has no such role, so it uses the caller's identity policy and refuses `S3Parameters.RoleArn`. A denied read is a `FAILED` ingestion with `PERMISSION_DENIED`, not a refused request, whether or not the object exists, and its message names no object, so a caller learns nothing it may not read. Authorization precedes every read of stored state, and a denied request changes nothing.

`ListAnalyses`, `ListDashboards`, `SearchDashboards` and `ListGroups` are authorized on `*`. The reference lists the analysis, dashboard and group resource types for them, but which ARN AWS evaluates for a list is not stated, so a policy that allows them only on `dashboard/*` (for example) is refused here. This is unverified.

## Data sources, datasets and ingestions

A data source names a manifest by bucket and key. A dataset declares one `S3Source` table: its `DataSourceArn` must name a data source of this account and Region, its columns are `STRING` (the model: for files that aren't JSON, only STRING data types are supported), names unique, at most 127 characters and without control characters. Optional `UploadSettings` take `Format` CSV or TSV, `Delimiter` (one printable character other than a double quote, or a tab), `ContainsHeader`, `StartFromRow` and `TextQualifier` `DOUBLE_QUOTE`; they take precedence over the manifest's `globalUploadSettings`, which take precedence over the documented defaults. TSV without a delimiter uses a tab.

An ingestion reads the data source, authorizes and reads the manifest (at most 64 KiB), authorizes every `s3://bucket/key` URI it lists (at most 16 files), and then, in one database snapshot, checks that the data source and the manifest are unchanged and reads the files (at most 1 MiB each and 4 MiB in total). The bucket must be in the same Region. It finally writes the result and the dataset's row count in one transaction. If the dataset, the data source or the manifest changed in between, the ingestion is `INGESTION_SUPERSEDED`; a dataset write whose data source changed after the files were read answers `ConflictException`. A request cancelled by its client stores nothing. A UTF-8 byte order mark is ignored. Values are matched to columns by position; the header and the rows before `StartFromRow` are skipped and not compared with the column names. A row with another number of fields, or with a field over 2,047 characters, is dropped and counted.

| ErrorInfo.Type | Cause |
| --- | --- |
| DATA_SOURCE_NOT_FOUND | The data source was deleted. |
| S3_MANIFEST_ERROR | The manifest is missing, too large, not the documented JSON (unknown members and trailing text are refused), uses `URIPrefixes` or a URI other than `s3://bucket/key`, names no file, or has an unsupported setting. |
| S3_FILE_INACCESSIBLE | A file is missing, in another Region or over 1 MiB. |
| PERMISSION_DENIED | `s3:GetObject` was not allowed on the manifest or on an object it lists, whether or not that object exists. |
| DATA_SET_SIZE_LIMIT_EXCEEDED | More than 16 files or 4 MiB. |
| CUSTOMER_ERROR | A file is not UTF-8, contains NUL or is not valid delimited text (the simulator's mapping). |
| INGESTION_SUPERSEDED | The dataset, the data source or the manifest changed while the files were authorized or read. |

A `FAILED` ingestion has no `RowInfo` and keeps the dataset's previous row count. `CreateIngestion` allows the documented 32 manual refreshes of a dataset in any 24 hours on the engine clock (Enterprise edition), then answers `LimitExceededException`; a duplicate `IngestionId` answers `ResourceExistsException`. The newest 100 ingestions of a dataset are kept; manual refreshes are counted from records of their own that are removed only after 24 hours, so pruning the history never frees quota (FULL_REFRESH ingestions stored by the previous release count too). A data source is identified by its stored row as well as its generation, so one deleted and created again under the same ARN while an ingestion runs supersedes that ingestion. Upload settings stored with a dataset, such as `StartFromRow`, apply to every later refresh. Deleting a dataset deletes its ingestions; deleting a data source leaves its datasets, whose next ingestion fails.

## Analyses and dashboards

Both need a `Definition`; the request is validated against the full official shape. Each `DataSetIdentifierDeclarations` entry must name a stored dataset of this Region (`ResourceNotFoundException`) and identifiers must be unique. Every object anywhere in the definition that has a `DataSetIdentifier` must name a declared identifier, and a `ColumnName` beside it must be a column of that dataset or a calculated field declared for it; otherwise `InvalidParameterValueException`. AWS reports some of these as asset errors with a failed status instead. Expressions, visuals and layouts are stored and returned unchanged; nothing evaluates them. At most 20 sheets.

A deleted analysis is `DELETED` until its recovery window ends on the engine clock; then it is gone, and the next analysis write removes the row. `RestoreAnalysis` restores a `DELETED` analysis; otherwise it answers `InvalidParameterValueException` (the simulator's choice). Updating or deleting again without force a `DELETED` analysis answers `ConflictException` (the simulator's choice).

A new dashboard has version 1, published. `UpdateDashboard` stores the next version, unpublished, and may rename the dashboard; `DashboardPublishOptions` and `VersionDescription` belong to a version. Deleting the published version answers `ConflictException` (the simulator's choice). Version numbers are not reused.

## Sharing

`CreateDashboard` `Permissions` and `UpdateDashboardPermissions` grant `quicksight:` actions to group ARNs of the default namespace in this Region. User and namespace principals are refused because the simulator has no users and does not model namespace membership. Grants add actions, revokes remove them, and a principal left with none is removed. The response and `DescribeDashboardPermissions` list principals in ARN order.

`SearchDashboards` evaluates its one filter on stored grants. A group is a viewer of a dashboard when it holds any action and an owner when it holds `quicksight:UpdateDashboardPermissions`; that owner rule is the simulator's, because the documented action lists could not be read. `DIRECT_QUICKSIGHT_SOLE_OWNER` requires that no other principal is an owner. The non-direct filters give the same answer as the direct ones: groups have no members, folders have no permissions. `QUICKSIGHT_USER` is refused.

## Limits

| Limit | Value | Source |
| --- | --- | --- |
| Manual refreshes per dataset | 32 per 24 hours | Documented (Enterprise edition) |
| Groups per namespace | 10,000 | Documented |
| Columns, column name, field | 2,000, 127, 2,047 characters | Documented |
| Actions per principal, principals per dashboard | 20, 64 | Model list maximums |
| Data sources, datasets, analyses, dashboards per Region | 100 each | Simulator |
| Versions per dashboard | 100 | Simulator |
| Manifest, files, file size, total per ingestion | 64 KiB, 16, 1 MiB, 4 MiB | Simulator (AWS allows 1,000 files) |
| Ingestions kept per dataset | 100 | Simulator |
| Page size | 1 to 100, default 100 | Model range; default is the simulator's |

## Console and SDK

Open **AWS service catalog** and select **Amazon Quick Sight**. The panel lists data sources, datasets with their ingestions, dashboards with their versions and permissions, following every `NextToken`; each list shows its own error. It starts a refresh of the selected dataset and publishes a version. It calls the same API as boto3. The served API reference marks `X-Simulator-Service: quicksight` as required with that default on every path, so Scalar's Send reaches Quick Sight rather than the S3 router, and it documents `AccessDeniedException` as HTTP 401.

`test/e2e/quicksight_dashboard.py` drives the workflow with boto3 against a built binary, including a restart. No CI step runs it; it is run by hand.
