# AWS console navigation review

This is a source ledger for the menu and catalog entry points, not the console's route table, an authorization check, or a claim of AWS console parity. The ledger and tests do not change runtime behavior. The AWS product vocabulary follows the [AWS Cloud Practitioner in-scope category list](https://docs.aws.amazon.com/aws-certification/latest/cloud-practitioner-02/clf-02-in-scope-services.html), which is not an exhaustive service list. In particular, use the category labels Analytics, Business Applications, Cloud Financial Management, Frontend Web and Mobile, and Migration and Transfer rather than putting every catalog binding under Management and Governance.

## Adding a model or route

The normal CI gate reads the pinned AWS catalog selection, the AWS entries in the console service table and five canonical regional route builders. If a new identity is not covered, add a reviewed product or child mapping, or add an issue-backed `reference-only` or `tracked-gap` disposition to the [debt fixture](../test/console/fixtures/aws-navigation-debt.json). A model disposition must name a selected operation; a route disposition must use its exact registered path. Retire inherited gaps when they are resolved and remove obsolete explicit dispositions.

The historical debt set records exact identities, not a number of missing screens. The gate does not cover deep links outside the enumerated registrations, same-ID subroutes, authorization, mounted visibility, or operation behavior. Exercise changed workflows separately in the authenticated console against the native service.

### ECR repository settings

The ECR repository detail in the AWS service catalog can edit the saved image tag mutability setting for a repository with no exclusion filters. This intentionally supports only `MUTABLE` and `IMMUTABLE`; exclusions remain read-only. The authenticated standalone console exposes the editor only on direct numeric loopback with a nondefault port, for a local owner/operator session. Other startup modes and the native ECR API are unchanged.

Opening the editor takes a revision of the selected repository. If an intervening native write or replacement invalidates that revision, the local editor rejects the save and requires refresh and reopening. The console reads the exact repository through the native ECR API before reporting success. This changes saved simulator metadata only; it does not push or pull images or execute a real registry policy.

### SES stored template preview

For an existing Email template in the AWS service catalog, the authenticated console offers a preview of its saved content using the native [SES v2 MIME preview](https://docs.aws.amazon.com/ses/latest/APIReference-V2/API_TestRenderEmailTemplate.html). The action accepts a flat JSON object of example strings and displays the returned MIME as text only, not as active HTML. It uses the existing exact template and Region, and still requires native `ses:TestRenderEmailTemplate` authorization. The preview does not change template settings, send mail or simulate delivery. The catalog preview is limited to ordinary template names beginning with a letter, digit, underscore or hyphen (up to 128 characters; additional letters, digits, underscores, dots and hyphens); this includes the [standard template identifier range used by AWS CloudFormation](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-properties-ses-template-template.html#cfn-ses-template-template-templatename). The native API is unchanged.

## Read the ledger

[`aws-navigation-coverage.mjs`](../tools/console/src/aws-navigation-coverage.mjs) assigns each reviewed product an explicit primary landing and, when appropriate, child destinations. A primary landing is a proposed menu entry, not evidence of an existing menu card. A child may have a valid direct URL or native API while sharing its parent's product card. Examples:

- [AWS Systems Manager](https://docs.aws.amazon.com/systems-manager/latest/userguide/) owns Parameter Store, Documents, Inventory and Session Manager. The [AWS AppConfig Applications pane](https://docs.aws.amazon.com/appconfig/latest/userguide/appconfig-creating-namespace.html) is a regional Systems Manager child, not a second service card. Restricted handoffs keep their own targets and do not expose that child.
- [AWS CloudTrail trails](https://docs.aws.amazon.com/awscloudtrail/latest/userguide/cloudtrail-trails.html) have a separate Management and Governance product entry. The local operator pane reads saved regional trail configuration and logging state and looks up the local event history; no log file is delivered. The native SDK/model entry and the product route are separate evidence.
- [CloudWatch Logs](https://docs.aws.amazon.com/AmazonCloudWatch/latest/logs/WhatIsCloudWatchLogs.html) and [AI Operations configuration](https://docs.aws.amazon.com/AmazonCloudWatch/latest/monitoring/Investigations-GetStarted-Group.html) are related to CloudWatch. The catalog's `aiops` destination represents saved investigation-group configuration, not a working investigation or a dedicated CloudWatch page on the reviewed base.
- [EC2 Image Builder](https://aws.amazon.com/products/compute/) is one distinct Compute product, not an EC2 instance or EC2 image operation. The dedicated pane reads local [distribution settings](https://docs.aws.amazon.com/imagebuilder/latest/userguide/manage-distribution-settings.html) and [lifecycle policy](https://docs.aws.amazon.com/imagebuilder/latest/userguide/manage-image-lifecycles.html) definitions; neither pane executes what it displays.
- [Amazon EMR](https://docs.aws.amazon.com/emr/latest/ManagementGuide/whats-new-in-console.html) includes [Serverless](https://docs.aws.amazon.com/emr/latest/EMR-Serverless-UserGuide/gs-console.html) in the product family. Reviewed catalog destinations are security configurations, EMR on EKS virtual-cluster definitions and Serverless application definitions. No running cluster, job or Studio is counted.
- [AWS Data Exports](https://docs.aws.amazon.com/cur/latest/userguide/dataexports-manage.html) encompasses legacy CUR. The reviewed local CUR control plane is in `us-east-1`; its simulator-specific CSV delivery does not imply that the newer Data Exports model delivers files or dashboards. The [Migration Hub Discover view](https://docs.aws.amazon.com/application-discovery/latest/userguide/view-servers.html) gives the inventory an explicit home without merging its distinct SDK model or changing a Region automatically.
- [Amazon Timestream for LiveAnalytics](https://docs.aws.amazon.com/timestream/latest/developerguide/console_timestream.html) has one Database product identity. Its named regional catalog landing selects the Write model; the distinct Query model can link to the local table panel and is not a second product. This is not an arbitrary SQL editor or a scheduled-query feature, and does not cover [Timestream for InfluxDB](https://docs.aws.amazon.com/timestream/latest/developerguide/timestream-for-influx-getting-started-creating-db-instance.html).

The types intentionally differ:

| Source disposition | What it establishes | What it does not establish |
| --- | --- | --- |
| `dedicated-route` | The actual route inventory contains a registered path that round-trips through the hash parser. | That it is visible or allowed in every session, or that the page's operations passed. |
| `catalog-resource` | One reviewed catalog model has a selected operation for its bounded resource surface. | A named top-level link, all UI actions, or AWS feature parity. |
| `catalog-panel` | Source inspection identified a model-specific panel reached inside the generic catalog. | A separate product or a completed run. |
| `named-catalog-landing` | An advertised product can use a validated existing catalog route to select one exact model and Region. | A new dedicated route or SDK model, or a successful native operation. |
| `catalog-bridge` | Source inspection identified the existing table query bridge for the resource-less Timestream Query model. | A standalone Query editor or automatic query/write on entry. |
| `reference-only` | The operation is selected but no console action is counted for it. An example is Timestream `DescribeEndpoints`. | An unsupported native API, a product card, or a runnable browser workflow. |
| `not-selected` | The pinned official model knows the operation, but the reviewed local selection deliberately omits it. | Any inference about accepted operations not included in this ledger. |

Examples of `not-selected` are Athena `StartCalculationExecution`, CloudTrail `PutEventSelectors`, ECR `InitiateLayerUpload`, EMR `AddInstanceFleet` and Serverless `StartJobRun`, AppConfig `StartDeployment`, Image Builder `CreateImage` and `StartImagePipelineExecution`, and Timestream `CreateScheduledQuery`. InfluxDB is explicitly a different, unselected model. The generic simulator `Service catalog` tool is not the *AWS Service Catalog* product, which has its own `servicecatalog` model.

## Exact source observations

### Historical published baseline

At `8d95c9851fe5cb8e41938ea28f3efb368e5f01bf`, the reviewed subset (not a restoration of a previously staged taxonomy file) contained 63 product rows, 17 category headings, 23 registered route targets, 52 selected catalog model targets and 11 explicit limits. `selection.json` had 177 models and 2,220 selected operations. The real `servicesForProvider` selector, with a finite capability fixture and the complete catalog title projection, found two families represented twice: `ssm` plus `ssm-documents`, and `cloudwatch` plus `logs`. Searches for `Kinesis`, `Amplify` or `Timestream` found only the generic catalog. The source menu declared seven category filters, leaving ten of the reviewed headings absent. These are historical source observations, not evidence of the current menu.

### Reconciled navigation source

At `bb0e0bd9c4be3a138f679ec8ddefe17a6697314c`, the same 63 products had **25 registered reviewed routes (+2)**, 52 selected catalog model witnesses and 11 explicit limits. The two added parser/mount registrations were `cloudtrail` and `ssm-appconfig`. The separate Timestream product uses the existing `catalog` route and adds no third model or route registration.

At `b9959cc3ea01ac7d012bd8e371f854cc455ba54a`, which preserves the Image Builder product files from `7bf9400ae635875d1ba9b800b62c5173ceaa753b`, this review adds one product, one parser/mount registration and one reviewed model witness for `imagebuilder`: **64 product rows, 26 registered reviewed routes, 53 selected catalog model witnesses and 13 explicit limits**. The model was already in the pinned native selection. This is a classification change, not a model or implementation increase; there are still 177 models and 2,220 selected operations.

| Product scope | Observation at `b9959cc` |
| --- | --- |
| CloudTrail | One Management and Governance entry for a normal authenticated local operator selecting the owner, with canonical `#/cloudtrail?region=…` and regional `ListTrails`, `GetTrail`, `GetTrailStatus`, `StartLogging`, `StopLogging` and `LookupEvents` in the dedicated view. Legacy generic catalog access is not a second named product. |
| EC2 Image Builder | One Compute entry for an authenticated local operator selecting the owner on numeric loopback, with canonical `#/imagebuilder?region=…`. Distribution settings use `ListDistributionConfigurations` and `GetDistributionConfiguration`; Lifecycle policies use `ListLifecyclePolicies` and `GetLifecyclePolicy`. Reads are scoped to the selected Region and an exact listed ARN. The generic Catalog picker and its bounded definition operations remain separate. No image build, deployment, distribution, policy execution or full schema parity is asserted. |
| Systems Manager / AppConfig | One Systems Manager product. Its sidebar exposes `#/ssm-appconfig?region=…` only in the normal authenticated local owner scope. The pane reads applications, environments and configuration profiles, not configuration contents or deployments. Global AppConfig title search still finds the generic catalog in this source; it is not counted as a second card or a named global-search landing. |
| Timestream for LiveAnalytics | One Database product when both local models are advertised in that Region. Its only counted landing is canonical `#/catalog?region=…&service=timestream-write`. The old model-qualified links and the separately guarded table bridge do not imply two cards, a direct Query editor or an automatic data operation. An exact Query product alias still selects the same Write landing; a generic substring hit does not. |

The separate Image Builder acceptance on exact `7bf9400` used the served embedded console in JSDOM against an authenticated numeric-loopback standalone binary and its real SQLite state. It observed one Compute card, a 25 + 1 distribution inventory page boundary, exact ARN detail reads, Region and tab retirement of held responses, scoped refusal without native reads, the separate generic Catalog picker, zero writes from the dedicated UI, and fixture cleanup. This is not Chromium/layout evidence, live AWS, full schema parity, or an image, policy or deployment run. The audit itself does not rerun that witness.

### Kinesis Data Streams follow-up

Runtime `44b7e8d91ce37cf1b4daacfb9b4effd51e6ce2f3` adds one [Amazon Kinesis Data Streams](https://docs.aws.amazon.com/streams/latest/dev/updating-a-stream.html) landing in Analytics, not a new native model. The canonical `#/kinesis?region=…` route is for a signed-in local operator selecting the owner. It uses only regional `ListStreams` and exact `DescribeStreamSummary`. The generic picker, Firehose and Kinesis Video models remain separate.

Exact authenticated loopback acceptance with the served Cloudscape bundle in JSDOM observed 25 + 1 West rows, a same-name East row, both exact saved configurations, and all 27 local fixtures removed. It did not run shards, process records, or verify Chromium layout.

With Kinesis, eight menu category filters are declared and nine headings remain absent from the reviewed taxonomy. It leaves **124 selected models unreviewed** (125 before reviewing Image Builder), including `account`, `acm-pca`, `amp`, `appmesh`, `appsync` and `auditmanager`. Among registered route IDs, `autoscaling-plans`, `codestar-notifications`, `elasticloadbalancing` and `simpledb` remain outside this sample. Unmapped means not reviewed here, not unsupported. No coverage percentage divides these different units.

### AWS Amplify regional apps

One **Frontend Web and Mobile** product uses `#/amplify?region=…` for an authenticated local owner on numeric loopback. Exact Amplify search, the AWS Amplify breadcrumb, and the Applications sidebar link reach the same regional route. Selecting a different Region updates both navigation links. The generic Service catalog remains independently available. The dedicated pane reads only native `ListApps` and exact selected `GetApp`; it does not host, build, deploy, or change any saved application.

## Repeat the check

```sh
node --test tools/console/test/aws-navigation-coverage.test.mjs
```

The test checks the real route parser/builders and pinned SDK/native selection, exact selector aliases, the guard and child links in the Systems Manager sidebar source, duplicate-product and category diagnostics, malformed regional links, and handoff visibility. No fixture data or APIs are requested. `auditAWSNavigation` consumes actual selector entries, optional observed sidebar entries (`provider`, `parentId`, `id`, `href`), registered AWS route IDs, selected catalog operations, and the menu's category IDs. To compare presentation categories, populate each observed entry's `category` from the presentation source; missing values stay missing. The receipt keeps `regionalLandings` (including the selected model where different from its route), `childLinks`, registration, and model witnesses separate. Neither a selected native operation nor a generic hit alone certifies a visible link. The observer does not fetch data, authorize an operation, or add a route.

After any menu change, repeat authenticated checks on the exact standalone build, compare the served asset and current native descriptor, and exercise each newly promised journey (including scope, regional bookmarks, and history). No such runtime, screenshot or AWS service test is supplied by this source ledger.
