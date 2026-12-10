# AWS Marketplace Catalog API

The simulator serves a seller's draft SaaS products through the AWS Marketplace Catalog API (`marketplace-catalog`, REST-JSON, signing name `aws-marketplace`) against its own SQLite tables. A boto3 client creates a SaaS product, fills in its product information through change sets, cancels an open change set, reads, lists and tags its entities and change sets. Nothing is published, reviewed, priced or sold: a product never leaves the `Draft` visibility, so no buyer can subscribe and no agreement or entitlement ever exists.

Sources read for this contract (2026-12-10):

* The pinned botocore 1.41.6 service model `marketplace-catalog` 2018-09-17: operations, members, patterns, limits, errors and HTTP statuses.
* AWS Marketplace API Reference: [Work with seller products](https://docs.aws.amazon.com/marketplace/latest/APIReference/work-with-seller-products.html) (CreateProduct, UpdateInformation with its synchronous validation table and asynchronous errors, UpdateVisibility, ReleaseProduct, the DescribeChangeSet failure example), [Using the AWS Marketplace Catalog API](https://docs.aws.amazon.com/marketplace/latest/APIReference/catalog-apis.html) (identifiers with `@RevisionId`, change set statuses, cancellation only while `PREPARING`, `ResourceInUseException` for conflicting change sets), [Service quotas for the Catalog API](https://docs.aws.amazon.com/marketplace/latest/APIReference/catalog-service-quotas.html) (250 open change sets per account, 90-day change request retention, entities never deleted) and [Work with SaaS products](https://docs.aws.amazon.com/marketplace/latest/APIReference/work-with-saas-products.html).
* The AWS-published DetailsDocument shapes, [aws-marketplace-catalog-api-shapes-for-python](https://github.com/awslabs/aws-marketplace-catalog-api-shapes-for-python) at commit `79649f9`: `SaaSProductEntityDetail` and the SaaSProduct@1.0 `CreateProduct` and `UpdateInformation` change details.
* [AWS Marketplace endpoints and quotas](https://docs.aws.amazon.com/general/latest/gr/aws-marketplace.html): the Catalog API endpoint is `catalog.marketplace.us-east-1.amazonaws.com` only.
* The service authorization reference `https://servicereference.us-east-1.amazonaws.com/v1/aws-marketplace/aws-marketplace.json` (version v1.5): actions, resource ARN formats and the actions each operation authorizes.

## Operations

| Operation | IAM action and resource | Behaviour |
| --- | --- | --- |
| StartChangeSet | `aws-marketplace:StartChangeSet` on each target entity (the new entity's ARN for CreateProduct); `DescribeEntity` on each existing target; `TagResource` on the entity or change set when `EntityTags` or `ChangeSetTags` are sent; `DescribeChangeSet` on the new change set; `DescribeAgreement` and `GetAgreementTerms` on `*` | Validates every change, stores a `PREPARING` change set and locks its entities. |
| DescribeChangeSet | `DescribeChangeSet` on the change set | Returns the change set with each change's `Details`, `DetailsDocument` and `ErrorDetailList`. |
| CancelChangeSet | `CancelChangeSet` on the change set | `PREPARING` becomes `CANCELLED`; any other status answers `ResourceInUseException` (423). |
| ListChangeSets | `ListChangeSets` on `*` | Filters, sorting and pages described below. |
| DescribeEntity | `DescribeEntity` on the entity | `EntityType` `SaaSProduct@1.0`, `EntityIdentifier` `ID@revision`, `Details` and `DetailsDocument`. |
| BatchDescribeEntities | `DescribeEntity` on each entity (the operation's documented permission) | Up to 20 entities; failures per entity in `Errors`. |
| ListEntities | `ListEntities` on `*`; `DescribeEntity` on `arn:aws:aws-marketplace:us-east-1:ACCOUNT:AWSMarketplace/SaaSProduct/*` (both listed for the operation; the resource is the simulator's choice, so a policy scoped to that pattern or wider grants it) | SaaS products of the caller's account. |
| TagResource, UntagResource, ListTagsForResource | the same-named action on the entity or change set ARN | Tags of a stored entity or retained change set. |
| PutResourcePolicy, GetResourcePolicy, DeleteResourcePolicy | none | HTTP 501 `UnknownOperationException`: resource policies share entities with other accounts, which a single-account simulator cannot honour. |

ARNs follow the authorization reference: `arn:aws:aws-marketplace:us-east-1:ACCOUNT:AWSMarketplace/SaaSProduct/prod-...` and `arn:aws:aws-marketplace:us-east-1:ACCOUNT:AWSMarketplace/ChangeSet/ID`. Authorization runs before anything is read, so a denied caller cannot learn whether an entity or change set exists, and a denied request settles nothing. The reference lists `DescribeChangeSet`, `DescribeAgreement` and `GetAgreementTerms` for StartChangeSet without saying when they apply, so the simulator checks them on every StartChangeSet (the agreement actions on `*`, since the reference gives agreements no resource). It also lists `iam:PassRole` with the context `iam:PassedToService` `assets.marketplace.amazonaws.com` and `dataexchange:PublishDataSet`; these are not checked because no accepted change type passes a role or names a data set. IAM condition keys (`catalog:ChangeType`, `aws-marketplace:Intent`, `aws-marketplace:Catalog`, `aws:RequestTag`, `aws:TagKeys`, `aws:ResourceTag`) are not evaluated. A denial answers `AccessDeniedException` with HTTP 403, the model's status.

Only the `AWSMarketplace` catalog exists; another `Catalog` value answers `ValidationException`. Requests signed for a Region other than `us-east-1` answer `ValidationException` (422) before authorization. That answer is the simulator's choice: AWS has no Catalog API endpoint in other Regions (`catalog.marketplace.<region>.amazonaws.com` does not exist), so a real client gets no HTTP answer there.

## Change sets

| Change type | Entity | Accepted details |
| --- | --- | --- |
| CreateProduct | `SaaSProduct@1.0`, no `Identifier` | Only `ProductTitle` (at most 72 characters, matching `^\S+[\S\s]*`); the document may be empty. |
| UpdateInformation | `SaaSProduct@1.0`, `Identifier` `prod-...` or `prod-...@revision` | `ProductTitle` (72), `ShortDescription` (1000), `LongDescription` (5000), `Sku` (100, or `null` to unset), `LogoUrl`, `VideoUrls` (at most one), `Highlights` (1-3, each at most 500), `AdditionalResources` (at most 3 of `Text` (500) and `Url`), `SupportDescription` (2000), `Categories` (1-3), `SearchKeywords` (1-15, each at most 50), and `AssociatedProducts` or `PromotionalMedia` only as `null`. |

Every other change type (ReleaseProduct, UpdateVisibility, AddDimensions, UpdateTargeting, AddDeliveryOptions, offers, resale authorizations, private marketplace) and every other entity type answers `ValidationException` (422) with nothing stored. So do `Intent` `VALIDATE` (documented only for adding versions to single-AMI products), references to other changes (`$ChangeName...`), both or neither of `Details` and `DetailsDocument`, `Details` that is not exactly one JSON object, unknown fields, `TrustCenter` (the SaaSProduct entity shape has no trust center) and promotional media (AWS copies the files from Amazon S3; nothing is copied here). The same change type twice against one entity in a change set answers `ValidationException`, as the StartChangeSet documentation states. Strings must not contain the control characters U+0000-U+0008 or U+000B-U+001F. The AWS-published change type shapes add these patterns, applied the way their Python `re.match` applies them: `ProductTitle`, `ShortDescription`, `LongDescription`, `Sku`, `SupportDescription` and `AdditionalResources[].Text` must match `^\S+[\S\s]*` (not empty and not starting with whitespace; whitespace is Unicode whitespace); `LogoUrl` must match `^https://(www\.)?[-a-zA-Z0-9@._]{1,256}\.[a-zA-Z0-9()]{2,63}\b([-a-zA-Z0-9@_+./]*)` at its start; `AdditionalResources[].Url` must match `^https?://(www\.)?[-a-zA-Z0-9@:%._+~#=]{1,256}\.[a-zA-Z0-9()]{2,63}\b([-a-zA-Z0-9()@:%_+.~#?&/=, ]*)$`. `VideoUrls` has no shape pattern; it must match the API reference's pattern, published without its closing repetition, which the simulator restores. `Sku` follows the validation table's 100 characters; the published shape allows 5000. The documentation gives HTTP 400 for these synchronous validations; the model's `ValidationException` is 422 and the simulator uses 422.

An `Identifier` with `@revision` must name the latest revision, otherwise `ValidationException` names the latest `ID@revision`. An identifier that names no stored product answers `ResourceNotFoundException` (404). An entity named by an open change set is locked: another StartChangeSet naming it answers `ResourceInUseException` (423).

Lifecycle: a change set is `PREPARING` for 10 seconds after StartChangeSet, the simulator's choice (AWS documents minutes to days), and may be cancelled in that window. The next Catalog request after the due time settles it, inside one transaction and with `EndTime` equal to the due time:

* every change applies: `SUCCEEDED`; a created product gets a `prod-` identifier of 13 lowercase letters or digits, a 25-character product code, `Visibility` `Draft` and revision 1, and each successful change set adds one revision and sets `LastModifiedDate` to the due time; `EntityTags` are applied to the entity;
* or none applies: `FAILED` with `FailureCode` `CLIENT_ERROR`, the documented `FailureDescription` and each failing change's `ErrorDetailList`.

The documented asynchronous UpdateInformation errors are produced: `MISSING_DATA` for an empty document; `INVALID_INPUT` `Provide LogoUrl.`, `Provide ProductTitle.`, `Provide ShortDescription.`, `Provide LongDescription.`, `Provide SupportDescription.`, `Provide at least one search keyword.`, `Provide at least one highlight.` and `Provide between 1 and 3 product categories.` when the product would lack that field (the first UpdateInformation of a draft must populate all of them); `INVALID_INPUT` `Search keywords must be no more than 250 combined characters.`. Category names are not checked against the AWS Marketplace category list, and no inappropriate-content, trademark, media or URL reachability screening is done, so the corresponding AWS errors (among them `INVALID_CATEGORY_NAMES` and `INVALID_ADDITIONAL_RESOURCES`) never occur. `APPLYING` is never observed. Only a string of the form `$ChangeName.Path` is treated as a reference to another change and refused; other strings may start with `$`. A `ChangeSetName` defaults to `Submitted by ACCOUNT`, as in the documented example.

`ClientRequestToken` replays: the same token with the same request returns the original change set while it is retained; the same token with a different request answers `ValidationException` (the model has no idempotency mismatch error).

## Entities

`DescribeEntity` returns the stored `SaaSProductEntityDetail`: `Description` (`ProductTitle`, `ProductCode`, `ShortDescription`, `LongDescription`, `Sku`, `Highlights`, `SearchKeywords`, `Categories`, `Visibility` `Draft`), `PromotionalResources` (`LogoUrl`, `Videos` with only `Url`, `AdditionalResources` with `Text` and `Url`; the `Type` and video `Title` members that AWS fills in are not invented), `SupportInformation.Description`, and empty `Dimensions` and `Versions`.

`ListEntities` accepts `EntityType` `SaaSProduct` with `OwnershipType` `SELF` (the default). Any other entity type, `SHARED` ownership (no AWS RAM share exists) and other entity-type filters or sorts answer `ValidationException`. Filters: `FilterList` `EntityId`, and `SaaSProductFilters` `EntityId`, `ProductTitle` (`ValueList` or `WildCardValue` substring), `Visibility` and `LastModifiedDate.DateRange` (both bounds inclusive, as the model documents; second precision). Sorting: `LastModifiedDate` (default, `DESCENDING` by default), `EntityId`, `ProductTitle` or `Visibility`; `DeliveryOptionTypes` is refused. `BatchDescribeEntities` reports a missing entity as `ResourceNotFoundException`, a foreign catalog as `ValidationException` and a denied entity as `AccessDeniedException` in `Errors` (the simulator's choice of codes) and lists a repeated ID once.

`ListChangeSets` filters: `ChangeSetName`, `Status`, `EntityId` (a CreateProduct names its entity only once it succeeded), and `BeforeStartTime`, `AfterStartTime`, `BeforeEndTime`, `AfterEndTime` with exactly one `YYYY-MM-DDTHH:MM:SSZ` value each, exclusive (the simulator's reading of the model's "before" and "after"). Different filters combine with AND, values of one filter with OR. Sorting: `StartTime` (the simulator's default) or `EndTime` (open change sets sort as latest), `DESCENDING` by default.

Pages: 20 items by default (documented for both list operations), at most 20 for ListChangeSets and 50 for ListEntities (the model). A `NextToken` is bound to the operation and its filters, sort and page size, is unsigned and does not expire. The official `NextToken` and `ChangeName` patterns omit a repetition (they admit one character only) and the `EntityType` pattern does not admit the documented `@1.0` suffix; the simulator relaxes these three patterns.

## Limits

| Limit | Value | Source |
| --- | --- | --- |
| Open change sets per account | 250, `ServiceQuotaExceededException` (402) | Documented quota |
| Changes per change set | 1-20 | Model |
| Change set retention | 90 days after the end time, then the change set and its tags are deleted | The quotas page says 90 days; the model's ListChangeSets and CancelChangeSet documentation says 60. The simulator follows the quotas page. |
| Entities | Never deleted | Documented |
| SaaS products per account | 1000, `ServiceQuotaExceededException` | Simulator |
| Retained change sets per account | 10000, `ServiceQuotaExceededException` | Simulator |
| Tags per resource | 50, `ValidationException` | Simulator; TagResource documents 1-50 per request |
| Region | `us-east-1`; other Regions answer `ValidationException` | Documented endpoint; the answer elsewhere is the simulator's choice |

State survives a restart. Each team has its own process, database and token, so teams never see each other's products.

## Not served

* Agreements (`marketplace-agreement`), entitlements (`marketplace-entitlement`), metering (`meteringmarketplace`), deployment parameters (`marketplace-deployment`), buyer dashboards (`marketplace-reporting`) and commerce analytics (`marketplacecommerceanalytics`) are not in the simulator's catalog. Agreements and entitlements come into existence only when a buyer accepts an offer, which needs a released, public product and a purchase; metering bills buyers; the others read AWS-owned data. None of them can be represented without inventing purchases.
* Offers, pricing dimensions, delivery options, targeting, visibility changes and release are refused as above, so the listing lifecycle ends at a populated draft.
* Operations the current API reference lists but the pinned model does not (for example assessments) are not part of the model: no official route matches them, so they answer HTTP 404 `UnknownOperationException`.

## Tests

* Go: `go test -race -run TestMarketplaceCatalog ./internal/aws/catalog/` covers the wire shapes, settlement at the due time, all-or-nothing failure, cancellation, locks, revisions, every synchronous refusal without side effects, Region and 501 refusals, authorization and its order, pagination, filters, tags, retention, quotas, idempotency, concurrency, damaged rows and storage faults.
* SDK: `test/e2e/catalog_fixtures/marketplace-catalog.json` runs under `test/e2e/aws_catalog_fixtures.py` (two teams, a denied participant, a restart). `test/e2e/marketplace_catalog.py` drives the same workflow with boto3 including a failed change set, a cancellation, another Region and a restart; no CI step runs it, it is run by hand against `dist/tenkacloud-simulator`.
* Console: the AWS Marketplace Catalog panel lists SaaS products and change sets (following `NextToken`), creates a draft product and cancels a `PREPARING` change set; `tools/console/test/marketplace-catalog.test.mjs` covers its helpers.
* Formal: `formal/MarketplaceChangeSets.tla` checks entity locks, the open change set quota, all-or-nothing settlement, cancellation before the due time, settlement at the due time and stable terminal states on a finite model; it is not a proof of the Go code.
