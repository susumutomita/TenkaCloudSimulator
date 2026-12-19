# Amazon DataZone

The simulator serves Amazon DataZone domains and projects, and inside them custom asset types, assets with their revisions, asset listings, catalog search, subscription requests and subscriptions, as control-plane state in the team's SQLite database. A publishing project publishes an asset, another project finds the listing and asks for access, and the publishing project accepts or rejects the request; the decision and the approved subscription are kept across restarts. **An approved subscription grants nothing.** AWS grants access to a managed asset through Lake Formation or Amazon Redshift and leaves access to a custom (unmanaged) asset to the publisher; the simulator creates no S3, Lake Formation, Redshift, Glue, IAM or other permission, has no data portal, no data source runs and no environments, and never contacts AWS.

This page records what the pinned official model (botocore 1.41.6, API version 2018-05-10, REST-JSON, signing name `datazone`, 172 operations) and the AWS documentation fix, what the simulator decides for itself, and what could not be checked. Pages read on 2026-12-19: the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/datazone/datazone.json); the AWS General Reference page "Amazon DataZone endpoints and quotas"; the API reference pages "Common Errors" and CreateAssetType and DeleteSubscriptionRequest; and the user guide pages "Approve or reject a subscription request", "Revoke an existing subscription", "Delete an Amazon DataZone asset" and "Unpublish an asset from the Amazon DataZone catalog". The other API reference pages were not read; their members, defaults and errors come from the pinned model. No discontinuation notice for the served operations was found on these pages; no further search for one was made.

## Operations

| Operation | Status | Notes |
| --- | --- | --- |
| CreateDomain, GetDomain, ListDomains, UpdateDomain, DeleteDomain | Served (previous release) | V1 domains without IAM Identity Center; see the catalog page for their limits. |
| CreateProject, GetProject, ListProjects, UpdateProject, DeleteProject | Served (previous release) | `createdBy` is now the calling principal (it was always `simulator`). DeleteProject refuses a project that still owns asset types or assets or is a party to a subscription request. |
| TagResource, UntagResource, ListTagsForResource | Served (previous release) | Domains by ARN. |
| CreateAssetType (201), GetAssetType, DeleteAssetType (204) | Served | Custom types without forms. |
| CreateAsset (201), CreateAssetRevision, GetAsset, ListAssetRevisions, DeleteAsset (204) | Served | Assets of a custom type of the same project. |
| CreateListingChangeSet, GetListing, SearchListings | Served | `entityType` `ASSET` only. |
| CreateSubscriptionRequest, GetSubscriptionRequestDetails, ListSubscriptionRequests, AcceptSubscriptionRequest, RejectSubscriptionRequest, DeleteSubscriptionRequest (204) | Served | One listing and one project per request. |
| ListSubscriptions, GetSubscription, RevokeSubscription | Served | |
| Every other official operation, including CancelSubscription, UpdateSubscriptionRequest, CreateSubscriptionGrant, CreateSubscriptionTarget, CreateFormType, CreateGlossary, CreateDataSource, CreateEnvironment and CreateDataProduct | HTTP 501 `UnknownOperationException` | Not implemented. |

Nothing runs in the background: every change completes inside its call, so a listing is never `CREATING` and timestamps come from the engine clock in milliseconds.

## Authorization and project membership

- IAM is evaluated first. The service authorization reference lists, for each of the twenty operations above, exactly one authorized action, `datazone:<operation>`, with no resource type and no dependent action, so each asks for that action on `*` before the domain is read. A caller IAM denies (implicitly or explicitly) gets `AccessDeniedException` (HTTP 403, as the Common Errors page states) whether or not the domain or record exists, and nothing changes.
- A project has one member, its owner: the principal that called CreateProject, which `createdBy` reports. AWS projects have owners and contributors and can hold IAM Identity Center users and groups; the simulator has no membership operations. A project stored by the previous release says `createdBy: simulator` and is owned by the team administrator, so no participant takes over a project the old release created.
- Membership then decides, as the user guide pages describe ("You must be a member of the owning project (the project that published the asset) to approve or reject a subscription request" and the same for revoking): asset types, assets, revisions, publishing, unpublishing, accepting, rejecting and revoking belong to the owner of the owning (publishing) project; CreateSubscriptionRequest and DeleteSubscriptionRequest to the owner of the subscribing project; GetSubscriptionRequestDetails and GetSubscription to the owner of either project; SearchListings and GetListing to the owner of any project of the domain. Anyone else gets `AccessDeniedException` once the record was found, so a caller IAM allows can tell an existing record (403) from a missing one (404).
- ListSubscriptionRequests and ListSubscriptions return only records in which the caller owns the publishing or the subscribing project.
- The domain and project operations keep the authorization of the previous release: IAM only (on the domain ARN or the simulator's project ARN), without a membership check. Any caller IAM allows can therefore rename or delete a project another principal owns, once the project holds no DataZone records; AWS lets only project owners do that.

## Asset types and assets

- CreateAssetType takes `formsInput: {}` only (the model requires the member; the API reference allows an empty map); any form is refused with `ValidationException` because form types are not implemented. The API reference states that the name must be unique within the domain and that duplicates fail; the simulator answers `ConflictException` for an existing name. AWS adds `AssetCommonDetailsForm` to `formsOutput` in its example; the simulator returns `formsOutput: {}` and revision `1`.
- Type names are letters, digits and underscores (a simulator rule): the model's `TypeName` pattern `^[^\.]*` lets any text through, but the identifier pattern `^(?!\.)[\w\.]*\w$` of GetAssetType and CreateAsset allows only word characters and periods, so a name with other characters could never be read back. The identifier pattern itself, whose lookahead Go's regular expressions cannot compile, is restored by hand.
- Managed types (identifiers with a period, such as `amazon.datazone.RelationalTableAssetType`), metadata forms, glossary terms, `externalIdentifier` and `predictionConfiguration` are refused with `ValidationException`. `typeRevision`, when given, must be `1`; another value is `ResourceNotFoundException`. An asset uses a type of its own project (`ValidationException` otherwise).
- CreateAssetType has no `ResourceNotFoundException` in the model, so a missing domain or project answers `ValidationException`, as does a missing domain for SearchListings.
- CreateAssetRevision adds the next revision (`2`, `3`, ...) with the given name and description; an omitted description is empty, not copied from the previous revision (whether AWS copies it is unverified). GetAsset reads the latest or the given revision, ListAssetRevisions lists revisions in ascending order. Asset names, descriptions, request reasons, decision comments, search text and client tokens are refused with `ValidationException` when they contain a control character.
- An asset type that an asset uses cannot be deleted (`ConflictException`).

## Listings and search

- CreateListingChangeSet `PUBLISH` lists the latest revision or `entityRevision` and answers `ACTIVE`; `UNPUBLISH` answers `INACTIVE`. An asset has one listing ID; publishing another asset revision, or publishing after an unpublish, adds a listing revision, and publishing the listed revision again changes nothing. `entityRevision` is refused on `UNPUBLISH`; unpublishing an asset that was never published is `ResourceNotFoundException`, unpublishing an inactive listing `ConflictException`. `DATA_PRODUCT` is refused.
- The model limits `ListingName` to 64 characters while asset names may have 256, so publishing an asset revision whose name is longer than 64 characters is `ValidationException`.
- A new asset revision changes neither the listing nor the requests made for it until it is published.
- Unpublishing removes the listing from search and from new requests and keeps existing subscriptions ("all existing subscriptions remain the same").
- SearchListings returns the `ACTIVE` listings of the domain in publish order. `searchText` matches case-insensitively as a substring of the listed name or description; AWS runs semantic and lexical search with ranking and quoting rules, which the simulator does not. `filters`, `aggregations`, `searchIn`, `sort` and `additionalAttributes` are refused with `ValidationException`. `totalMatchCount` counts every match. GetListing reads the current or a given `listingRevision`, `ACTIVE` or `INACTIVE`.

## Subscription requests and subscriptions

- CreateSubscriptionRequest takes exactly one listing and one project (the model allows one of each); users, groups, `assetScopes`, `assetPermissions` and `metadataForms` are refused with `ValidationException`. The listing must be `ACTIVE` (`ConflictException` otherwise) and the subscribing project must differ from the publishing project (`ValidationException`). A project holds at most one pending request and one approved subscription per listing (`ConflictException`).
- Automatic approval: the user guide approves a request at once when the requester is a member of both the publishing and the subscribing project. The simulator does so for the owner of both projects: the request is `ACCEPTED` and an `APPROVED` subscription is stored in the same transaction. Approval disabled at publish time is not implemented.
- Otherwise the request is `PENDING` until the publishing project accepts or rejects it, once; a second decision is `ConflictException`. Accepting refuses (`ConflictException`) when the listing was unpublished or published again since the request was made, so a subscription is only ever approved for the revision that was requested; such a request can still be rejected or withdrawn. `assetScopes` and `assetPermissions` are refused on accept. Accepting stores one `APPROVED` subscription with its own ID.
- DeleteSubscriptionRequest removes a `PENDING` or `REJECTED` request of the caller's subscribing project and refuses an `ACCEPTED` one (`ConflictException`): its subscription stays until the publisher revokes it. Whether AWS deletes rejected requests is unverified.
- RevokeSubscription moves an `APPROVED` subscription to `REVOKED`. `retainPermissions: true` is refused because nothing was granted; `false` is accepted and echoed. A revoked subscription is never approved again ("You can't re-approve a subscription after you revoke it"); the subscriber requests again and gets a new request ID. `CANCELLED` never occurs because CancelSubscription is not implemented.
- ListSubscriptionRequests lists `PENDING` and ListSubscriptions `APPROVED` records when `status` is omitted (both defaults are documented in the model). Filters: `owningProjectId` (the subscribing project), `approverProjectId` (the publishing project), `subscribedListingId` and, for subscriptions, `subscriptionRequestIdentifier`. `sortBy` defaults to `CREATED_AT` and `sortOrder` to `ASCENDING`, both the simulator's choice; ties keep creation order. `owningUserId` and `owningGroupId` are refused.

## Deletion

- DeleteAsset refuses (`ConflictException`) while the listing has an approved subscription or a pending request: the user guide requires revoking all subscriptions before deleting an asset listing. It then removes the asset, its revisions, its listing and the finished requests and subscriptions of that listing in one transaction, and the limits count them no longer.
- DeleteProject refuses a project that owns asset types or assets or is a party to a subscription request. DeleteProject declares no `ConflictException`, so the refusal is `ValidationException`, whether or not `skipDeletionCheck` is sent (AWS deletes child entities when it is true; the simulator does not). DeleteDomain still refuses a domain with projects.

## Idempotency, pages and limits

- `clientToken` is honoured on CreateAsset, CreateAssetRevision, CreateListingChangeSet and CreateSubscriptionRequest, per caller and domain, for 24 hours (the simulator's choice). The same input returns the recorded result; other input, or a record deleted since, is `ConflictException`, so a replay never recreates deleted data.
- Pages hold up to `maxResults` (1 to 50 in the model) and 50 when it is omitted (the simulator's choice). A `nextToken` is bound to the operation, Region, caller, domain and filters; another token is `ValidationException`. Sorted subscription lists continue at an offset, so records that change between pages can move.
- Simulator limits: 64 asset types and 256 assets per domain (`ServiceQuotaExceededException`, HTTP 402; the documented quotas are 1,000 asset types and 1,000,000 assets per domain), 32 revisions per asset (`ConflictException`, because CreateAssetRevision declares no quota error), 32 revisions per listing and 512 subscription requests of any status per domain (`ServiceQuotaExceededException`).
- The embedded API reference (Scalar) requires the `X-Simulator-Service: datazone` routing header on every operation, because `/v2/domains/...` paths are shared with other REST services; a Send then reads and writes the same records as the SDK and the console. Scalar's example body of RevokeSubscription carries `retainPermissions: true`, which is refused; remove it or send `false`.
- Regions are isolated: every record belongs to a domain of one Region, and the same request to another Region finds no domain.

## Upgrade

Domains and projects written by the previous release load unchanged. Their projects belong to the team administrator (see above); new records live in their own tables, created at start-up without writing any row. Rows of the previous release are not rewritten.

## Evidence

- Go tests: `internal/aws/catalog/datazone_test.go` and `datazone_rules_test.go` cover the wire shapes, publish, search, request, accept, reject, withdraw, revoke and delete over HTTP; refusals without side effects; membership; IAM allow, implicit deny and explicit deny for every operation; Region isolation; restart; previous-release projects; client tokens; limits; pagination and sorting; concurrent decisions; HTTP 501 for unbound operations; and storage faults on every operation.
- `test/e2e/catalog_fixtures/datazone.json` runs the workflow as the team administrator (who owns both projects, so the request is approved automatically) with the pinned boto3. `test/e2e/datazone_subscriptions.py` drives two participants across a restart; no CI step runs it, so it is run by hand: `SIMULATOR_BINARY=dist/tenkacloud-simulator python -B test/e2e/datazone_subscriptions.py`.
- Formal model: `formal/DataZoneSubscriptions.tla` (registered in `formal/models.json`). It is a bounded model, not a proof of the Go implementation.
