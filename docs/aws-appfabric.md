# AWS AppFabric

The simulator serves the AppFabric REST JSON control plane for app bundles, app authorizations, ingestions and ingestion destinations. It stores configuration only: no SaaS application, Amazon S3 bucket, Amazon Data Firehose stream or AWS KMS key is contacted, no audit log is collected, and nothing is delivered. The issue's idea of ingesting a local audit fixture has no AppFabric operation to carry it, so it is not offered. [AppFabric API reference](https://docs.aws.amazon.com/appfabric/latest/api/Welcome.html)

Operations are fixed from the botocore 1.41.6 model that the catalog embeds, the API reference pages and the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/appfabric/appfabric.json).

| Data | Implemented operations | Local state |
| --- | --- | --- |
| App bundle | CreateAppBundle, GetAppBundle, ListAppBundles, DeleteAppBundle | One bundle per Region. The customer managed key must be a key ARN and is not used for encryption. |
| App authorization | CreateAppAuthorization, GetAppAuthorization, ListAppAuthorizations, UpdateAppAuthorization, DeleteAppAuthorization | Created in `PendingConnect`. The credential must match `authType` (`oauth2Credential` for `oauth2`, `apiKeyCredential` for `apiKey`), is checked and then discarded: it is never stored, logged or returned. Update replaces the tenant and sets the status back to `PendingConnect`, as documented. `authUrl` and `persona` are optional and not reported. |
| Ingestion | CreateIngestion, GetIngestion, ListIngestions, DeleteIngestion | Always `disabled`. It needs no matching authorization to be created (the documentation does not require one). |
| Ingestion destination | CreateIngestionDestination, GetIngestionDestination, ListIngestionDestinations, UpdateIngestionDestination, DeleteIngestionDestination | Exactly one of an S3 bucket or a Firehose stream, plus the schema (`ocsf`, `raw`) and format (`json`, `parquet`). Update replaces only the destination configuration. `status` and `statusReason` are optional and not reported, because nothing verifies or uses the destination. |
| Tags | TagResource, UntagResource, ListTagsForResource | On all four resource kinds. |

Refused with HTTP 501 `UnknownOperationException`: ConnectAppAuthorization (it would exchange OAuth2 codes or validate keys against the application), StartIngestion and StopIngestion (they would start and stop data collection), StartUserAccessTasks and BatchGetUserAccessTasks (they query the application).

## Rules

- **Quotas** come from the [AppFabric endpoints and quotas page](https://docs.aws.amazon.com/general/latest/gr/appfabric.html), none adjustable: 1 app bundle, 50 app authorizations and 50 ingestions per Region, and 5 ingestion destinations per ingestion. Exceeding one returns HTTP 402 `ServiceQuotaExceededException`. Earlier releases allowed 10 bundles; rows already stored stay readable and listable, and only new bundles are refused while the Region holds one or more.
- **App names** must be one of the values the create operations list: SLACK, ASANA, JIRA, M365, M365AUDITLOGS, ZOOM, ZENDESK, OKTA, GOOGLE, DROPBOX, SMARTSHEET, CISCO. Stored ingestions with another name still read back. The official model types the member as a free string, so enforcing the list is the documented reading, not a modeled constraint.
- **Deletion order** follows the operation descriptions. An app bundle needs its app authorizations (and, as a simulator rule, its ingestions) deleted first. An app authorization needs every ingestion of the same app and tenant (`tenantId` equal to its tenant identifier) deleted first. An ingestion needs its destinations deleted first; it is always disabled, so the "stop first" rule holds. DeleteAppBundle returns `ConflictException`. DeleteAppAuthorization and DeleteIngestion declare no conflict error in the model, so the refusal is `ValidationException`; the real error code could not be checked.
- **Identifiers** accept the UUID or the ARN. A destination is reached only through the ingestion and bundle that own it; another bundle in the URL answers not found. ARNs follow the authorization reference: `appbundle/<id>`, `appbundle/<id>/appauthorization/<id>`, `appbundle/<id>/ingestion/<id>` and `appbundle/<id>/ingestion/<id>/ingestiondestination/<id>`.
- **Idempotency** uses `clientToken` on every create: a replay with the same input returns the stored resource, and a different input returns `ConflictException`. A credential is part of the fingerprint only as a hash.
- **Pagination** uses `maxResults` (1 to 100) and `nextToken`; an invalid token is a `ValidationException`.
- **Regions** are isolated: resources, quotas and listings are per Region. The documented endpoints exist in us-east-1, ap-northeast-1 and eu-west-1; the simulator does not restrict Regions beyond its own configuration.
- **IAM**: each operation checks only its own `appfabric:` action. Creating a resource with tags also checks `appfabric:TagResource`. Create operations and the list operations of a bundle or ingestion are checked against the parent ARN, because the authorization reference lists the bundle (and the ingestion for destinations) and not the new resource for them; reads, updates, deletes and tags are checked against the resource ARN. The authorization reference lists both the bundle and the child as resource types for the latter operations, and the exact evaluated ARN is not stated, so the child ARN is the documented reading. A refused call changes nothing and discloses nothing.
- **Upgrade**: rows written before this change (bundles and ingestions) are unchanged and still load. Start-up writes no row.

## Not verified against the real service

The conflict conditions of StartIngestion and StopIngestion, whether an ingestion requires an authorization, uniqueness of an app and tenant pair, the status a destination reports, any constraint between schema and format, and the code of the dependency refusals above are not stated in the pinned model or the pages read. The simulator does not guess a refusal for them.

## Console and checks

Open **AWS service catalog**, select **AWS AppFabric** and open an ingestion: the **Destinations** table lists its destinations from the native API. Everything else uses the generic catalog forms.

The catalog fixture `test/e2e/catalog_fixtures/appfabric.json` runs in `make e2e`. `test/e2e/appfabric_destinations.py` (boto3, with a restart) is run by hand: `python test/e2e/appfabric_destinations.py` against `dist/tenkacloud-simulator`. The finite model `formal/AppFabricResources.tla` checks parent existence, deletion order, the quota, the fixed statuses and that credentials are not stored; it does not prove the implementation.
