# AWS Outposts

The simulator stores AWS Outposts **sites** and **Outposts** as records in each team's SQLite database. It does not provision, order, ship, install or power on hardware. Nothing here runs on an Outpost rack. The asset and asset-instance inventory of an Outpost is computed from that state, and it is empty: no hardware is ever installed. The service is regional: every Region keeps its own sites and Outposts, and a team's process, database and token authority are its own. The behaviour below follows the pinned botocore 1.41.6 model and the [AWS Outposts API reference](https://docs.aws.amazon.com/outposts/latest/APIReference/Welcome.html). Where the official text does not decide a case, this page says so.

## Operations

| Area | Operations | Local behaviour |
| --- | --- | --- |
| Sites | CreateSite, GetSite, UpdateSite, DeleteSite, ListSites | Names need not be unique. A site holds its description, notes, tags, rack physical properties and, optionally, an operating and a shipping address. Each Region holds at most 50 sites (a local limit). DeleteSite is refused with `ConflictException` while an Outpost names the site. |
| Site addresses | GetSiteAddress, UpdateSiteAddress | An address is stored whole, as given, under its AddressType. A site reports `OperatingAddressCountryCode`, `OperatingAddressStateOrRegion` and `OperatingAddressCity` from the stored operating address. UpdateSiteAddress replaces the whole address of one type. GetSiteAddress of a type that was never stored returns `NotFoundException`; the official page lists that error but not this case. Addresses are not verified. |
| Rack properties | UpdateSiteRackPhysicalProperties | Members that are sent change; the others keep their value. Only the official enumerations are checked. Whether a power connector suits a power phase, or an optical standard suits an uplink, is not checked, because the pinned model states no rule that the simulator could enforce without guessing. |
| Outposts | CreateOutpost, GetOutpost, UpdateOutpost, DeleteOutpost, ListOutposts | CreateOutpost requires the site to exist in the Region, by ID or by ARN, and reports `SiteId` and `SiteArn`. A new Outpost reports no `LifeCycleStatus`: the model documents no value, and no hardware is ever installed. Availability Zone members are stored unchecked and neither is required. Each Region holds at most 50 Outposts (a local limit). |
| Inventory | ListAssets, ListAssetInstances | The Outpost is named by ID or ARN (`OutpostIdentifier`) and must be stored in the Region; otherwise `NotFoundException`. Both return an empty list: the simulator installs no asset, and no simulated service places an instance on an Outpost (nothing reads an Outpost ARN on a subnet or an instance). The filters and `MaxResults` are validated against the model and then have nothing to filter. The lists never issue a `NextToken`, so a request that sends one is refused with `ValidationException`. |
| Tags | TagResource, UntagResource, ListTagsForResource | Both kinds, by ARN. |

Every other Outposts operation returns `UnknownOperationException` with HTTP 501. That covers:

- the catalog (GetCatalogItem, ListCatalogItems): the catalog is data AWS publishes per account and Region, and the simulator does not hold it. Inventing items would present data AWS never returned;
- orders (CreateOrder, GetOrder, ListOrders, CancelOrder): an order names catalog items (`LineItems[].CatalogItemId`) that the simulator cannot check without a catalog;
- capacity tasks (StartCapacityTask, GetCapacityTask, ListCapacityTasks, CancelCapacityTask, ListBlockingInstancesForCapacityTask) and the instance type reads (GetOutpostInstanceTypes, GetOutpostSupportedInstanceTypes): they need installed capacity;
- connections, billing information and decommissioning (StartConnection, GetConnection, GetOutpostBillingInformation, StartOutpostDecommission). The Generation and RackScalingType members and the operations that the live documentation adds after botocore 1.41.6 are not in the pinned model and are not implemented.

## Lists and pagination

ListSites and ListOutposts return resources in creation order. `NextToken` has the official form (digits, `##`, then a digest) and is bound to the operation, Region and filters that issued it; a token from another request, or one that is malformed, returns `ValidationException`. A page holds at most `MaxResults` (1 to 1000) and 100 without it. The default is the simulator's choice. The official page states none, and the local limit of 50 per kind means a list without `MaxResults` is never cut short. Each filter keeps the resources equal to any of its values and the filters combine with AND. Matching is exact and case-sensitive. The official minimum of one value and maximum of five apply to the Outpost filters.

## Authorization

Each operation checks the `outposts:` actions that the machine-readable [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/outposts/outposts.json) lists for it under `Operations[].AuthorizedActions`: its own action, and for CreateSite and CreateOutpost also `TagResource`. The human-readable action table of the reference shows no dependent action for them, so the two sources differ; the simulator follows the operation list, and a call without `Tags` checks only its own action. The resources are:

- CreateSite and the two list operations: `*`. The reference lists no resource type for them.
- CreateOutpost: the site ARN named by the request, not the new Outpost.
- ListAssets and ListAssetInstances: the Outpost ARN, the only resource the reference lists for them, with no dependent action. An Outpost that is not stored is authorized on the ARN it would have, then answers `NotFoundException`. A site ARN of another account or Region is authorized as written and then answers `NotFoundException`.
- All other operations: the site or Outpost ARN.
- `TagResource` (only when `Tags` is sent): the new site or Outpost.

Authorization comes before any disclosure, so a denied caller cannot tell a missing site from an existing one. A refused call changes nothing.

## Earlier versions

Rows written by earlier releases stay readable as stored and are not promoted. ListAssets and ListAssetInstances also answer for an Outpost an earlier release stored, whatever site it names. An Outpost may name a site that does not exist and have no `SiteArn`. It may carry `LifeCycleStatus: REQUESTED`, which the earlier release invented; the model does not document that value, and a `LifeCycleStatusFilter` of `REQUESTED` still finds those rows. Sites have no addresses until one is stored. Nothing is written at start-up.

## Console and checks

Open **AWS service catalog**, select **AWS Outposts**, and use the generic resource tabs for sites and Outposts. The tables list through ListSites and ListOutposts and follow `NextToken`. The **Site address** panel reads and replaces an address through the native API, the same calls boto3 and Scalar make. The **Outpost inventory** panel calls ListAssets and ListAssetInstances for an Outpost ID or ARN, follows every `NextToken`, and keeps a separate error for each list; loading another Outpost drops the answers for the previous one. `test/e2e/outposts_inventory.py` drives sites, addresses, rack properties, paging, the inventory reads, a participant with a narrowed policy and an explicit deny, a second team with its own process, database and token, a client that disconnects in the middle of a request body, and a restart, with boto3 against the built binary. It is run by hand; `test/e2e/aws_catalog_fixtures.py outposts` runs the catalog fixture. `formal/OutpostsSiteInventory.tla` is a bounded model of the site reference, the refusal frame, Region isolation, the reported city, paging and the inventory read (authorization first, the Region's own Outpost, no fabricated asset); it is not a proof of the implementation.
