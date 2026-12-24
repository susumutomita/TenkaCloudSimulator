# AWS AppFabric

The simulator serves the AppFabric REST JSON control plane for app bundles, app authorizations, ingestions and ingestion destinations. It contacts no SaaS application. An ingestion collects only audit records that the simulator operator supplies in a file, and delivers them to a local Amazon S3 bucket as raw JSON. [AppFabric API reference](https://docs.aws.amazon.com/appfabric/latest/api/Welcome.html)

Operations are fixed from the botocore 1.41.6 model that the catalog embeds, the API reference pages and the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/appfabric/appfabric.json).

| Data | Implemented operations | Local state |
| --- | --- | --- |
| App bundle | CreateAppBundle, GetAppBundle, ListAppBundles, DeleteAppBundle | One bundle per Region. The customer managed key must be a key ARN and is not used for encryption. |
| App authorization | CreateAppAuthorization, GetAppAuthorization, ListAppAuthorizations, UpdateAppAuthorization, [ConnectAppAuthorization](https://docs.aws.amazon.com/appfabric/latest/api/API_ConnectAppAuthorization.html), DeleteAppAuthorization | Created in `PendingConnect`. The credential must match `authType` (`oauth2Credential` for `oauth2`, `apiKeyCredential` for `apiKey`), is checked and then discarded: it is not stored in the resource, logged or returned. The idempotency record keeps an unsalted SHA-256 of the whole create request, credentials included. Update replaces the tenant and sets the status back to `PendingConnect`, as documented. `authUrl` and `persona` are optional and not reported. |
| Ingestion | CreateIngestion, GetIngestion, ListIngestions, [StartIngestion](https://docs.aws.amazon.com/appfabric/latest/api/API_StartIngestion.html), [StopIngestion](https://docs.aws.amazon.com/appfabric/latest/api/API_StopIngestion.html), DeleteIngestion | Created `disabled`; started and stopped as described below. It needs no matching authorization to be created (the documentation does not require one). |
| Ingestion destination | CreateIngestionDestination, GetIngestionDestination, ListIngestionDestinations, UpdateIngestionDestination, DeleteIngestionDestination | Exactly one of an S3 bucket or a Firehose stream, plus the schema (`ocsf`, `raw`) and format (`json`, `parquet`). Update replaces only the destination configuration. `status` and `statusReason` report the last delivery and are absent before the first one. |
| Tags | TagResource, UntagResource, ListTagsForResource | On all four resource kinds. |

Refused with HTTP 501 `UnknownOperationException`: StartUserAccessTasks and BatchGetUserAccessTasks (they query the application).

## Collect audit records from an operator file

No AppFabric operation accepts audit data, so the process operator names a file at start-up. Participants cannot supply or change it.

```json
{
  "tenants": [
    {
      "app": "OKTA",
      "tenantIdentifier": "example.okta.com",
      "auditLogs": [
        {"eventType": "user.session.start", "actor": "synthetic@example.test"}
      ]
    }
  ]
}
```

```sh
tenkacloud-simulator --appfabric-tenants-file tenants.json
```

The records are synthetic data of the operator, not data of a real application. The file holds at most 1 MiB, 50 tenants, and 1 to 1000 JSON objects per tenant. A file with an unknown member, a repeated member or tenant, or an unlisted app name stops the start. The file is read once; its SHA-256 is printed at start-up.

1. **Connect.** ConnectAppAuthorization sets `Connected` when the file declares the app and tenant identifier of the authorization. Otherwise it returns `ValidationException` and changes nothing. `Connected` means that the operator declared the tenant: no credential is validated. An `oauth2` authorization and the member `authRequest` are refused, because no authorization code is exchanged with an application.
2. **Start.** StartIngestion needs a `Connected` authorization of the same app and tenant in the bundle; otherwise it returns `ConflictException` (HTTP 409). In the same transaction it writes the records of the tenant to each destination and sets the ingestion to `enabled`.
3. **Read the outcome.** GetIngestionDestination reports `Active` after the object was written, or `Failed` with a `statusReason`. A failed destination does not stop the others.

| Destination | Result |
| --- | --- |
| Amazon S3, schema `raw`, format `json` | `Active`. The records are written unchanged, without white space, as one JSON list. |
| Amazon S3, schema `ocsf` or format `parquet` | `Failed`. The AppFabric guide gives no field mapping to OCSF, so the simulator does not invent one, and it writes no Parquet. |
| A bucket that does not exist in the Region | `Failed` |
| Amazon Data Firehose | `Failed`. Only Amazon S3 is served. |

- **Object key:** `<prefix>/appfabric/<app>/<ingestion ID>/<destination ID>/<digest>.json`. The digest is of the records, so starting again with the same file rewrites the same object. The guide does not document the key layout of the real service; this one is the simulator's.
- **While enabled**, a destination that is created or updated receives the records at once. Nothing is collected in the background: after the file changed, restart the process and start the ingestion again.
- **StopIngestion** sets `disabled`. Delivered objects stay. Starting an enabled ingestion repeats the delivery, and stopping a disabled one succeeds.
- **Permission to write:** the real service writes with its [service-linked role](https://docs.aws.amazon.com/appfabric/latest/adminguide/using-service-linked-roles.html), so the caller needs no Amazon S3 permission. The simulator does not create that role and evaluates no bucket policy for it.
- **Not done:** the documentation says that an enabled ingestion whose destination is deleted fails and is eventually disabled; here it stays `enabled`. UpdateAppAuthorization returns an authorization to `PendingConnect` and leaves the ingestion `enabled`, but nothing more is delivered until the authorization is connected again. `ConnectionValidationFailed` and `TokenAutoRotationFailed` never occur, and no CloudWatch metric is published.

## Rules

- **Quotas** come from the [AppFabric endpoints and quotas page](https://docs.aws.amazon.com/general/latest/gr/appfabric.html), none adjustable: 1 app bundle, 50 app authorizations and 50 ingestions per Region (counted across bundles), and 5 ingestion destinations per ingestion. Exceeding one returns HTTP 402 `ServiceQuotaExceededException`. Earlier releases allowed 10 bundles; rows already stored stay readable and listable, and only new bundles are refused while the Region holds one or more.
- **App names** must be one of the values the create operations list: SLACK, ASANA, JIRA, M365, M365AUDITLOGS, ZOOM, ZENDESK, OKTA, GOOGLE, DROPBOX, SMARTSHEET, CISCO. Stored ingestions with another name still read back. The official model types the member as a free string, so enforcing the list is the documented reading, not a modeled constraint.
- **Deletion order** follows the operation descriptions. An app bundle needs its app authorizations (and, as a simulator rule, its ingestions) deleted first. An app authorization needs every ingestion of the same app and tenant (`tenantId` equal to its tenant identifier) deleted first, and UpdateAppAuthorization refuses to change the tenant identifier while such an ingestion exists (changing only the display name is allowed). An ingestion must be stopped and its destinations deleted first. DeleteAppBundle returns `ConflictException`. DeleteAppAuthorization and DeleteIngestion declare no conflict error in the model, so the refusal is `ValidationException`; the real error code could not be checked.
- **Identifiers** accept the UUID or the ARN. A destination is reached only through the ingestion and bundle that own it; another bundle in the URL answers not found. ARNs follow the authorization reference: `appbundle/<id>`, `appbundle/<id>/appauthorization/<id>`, `appbundle/<id>/ingestion/<id>` and `appbundle/<id>/ingestion/<id>/ingestiondestination/<id>`.
- **Idempotency** uses `clientToken` on every create: a replay with the same input returns the stored resource, and a different input returns `ConflictException`. The fingerprint is an unsalted SHA-256 of the request, so it includes the credential only as a hash. A reused token with a different input returns `ConflictException`, the nearest declared error; the model documents no `IdempotentParameterMismatch` shape.
- **Pagination** uses `maxResults` (1 to 100) and `nextToken`; an invalid token is a `ValidationException`.
- **Regions** are isolated: resources, quotas and listings are per Region. The documented endpoints exist in us-east-1, ap-northeast-1 and eu-west-1; the simulator does not restrict Regions beyond its own configuration.
- **IAM**: each operation checks only its own `appfabric:` action. Creating a resource with tags also checks `appfabric:TagResource` on the new resource, so a tagged CreateAppBundle or CreateIngestion needs that action as well. The authorization reference marks both the bundle and the child resource types as required for the child operations, so every check covers the whole chain: Create and List operations check the parent ARNs (the bundle, and the ingestion for destinations); Get, Update, Connect, Start, Stop and Delete check the bundle, the ingestion where one is named, and the resource itself. A deny on any of them wins, and a policy limited to `appbundle/<id>/ingestion/*`, `appbundle/<id>/appauthorization/*` or `appbundle/<id>/*` no longer allows any child operation (CreateIngestion, ListIngestions, GetIngestion, DeleteIngestion and the authorization and destination operations all check the bundle ARN too); allow the bundle ARN as well. A refused call changes nothing and discloses nothing. For a missing bundle or ingestion the same actions are checked on the same ARNs before the not-found answer, built from the identifiers in the request (an identifier given as an ARN is used as that ARN): the bundle, the ingestion where one is named, and the resource itself. A deny on `appbundle/*/ingestion/*`, for example, refuses GetIngestion whether or not the bundle exists.
- **Upgrade**: rows written before this change (bundles and ingestions) are unchanged and still load. Start-up writes no row.

## Not verified against the real service

The conflict conditions of StartIngestion and StopIngestion (the one above is the simulator's rule), whether an ingestion requires an authorization, uniqueness of an app and tenant pair, the status a destination reports, any constraint between schema and format, and the code of the dependency refusals above are not stated in the pinned model or the pages read. The simulator does not guess a refusal for them.

## Console and checks

Open **AWS service catalog**, select **AWS AppFabric** and open an ingestion: the **Destinations** table lists its destinations and their delivery status from the native API. Everything else uses the generic catalog forms; on the **Ingestion destinations** tab the app bundle and then the ingestion are chosen first, and every destination request names both.

The catalog fixture `test/e2e/catalog_fixtures/appfabric.json` runs in `make e2e`. `test/e2e/appfabric_destinations.py` (boto3, with a restart) is run by hand: `python test/e2e/appfabric_destinations.py` against `dist/tenkacloud-simulator`. The finite model `formal/AppFabricResources.tla` checks parent existence, deletion order, the quota, the condition for `Connected` and `enabled`, and the decision not to keep credentials; Region isolation, IAM and pagination are covered by tests only. It does not prove the implementation.
