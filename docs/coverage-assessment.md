# Coverage assessment: services the simulator does not serve

The simulator implements a product only when the pinned official API model offers
configuration resources that it can store honestly as bounded metadata. It never
fakes success for real work: running workloads, sending messages, inference,
purchases, physical provisioning or AWS- and Google-owned data. This page records
the products assessed and not served, with the evidence behind each decision.
Each entry links to its issue. A product moves back into scope when its pinned
model gains an honest configuration surface, or when an engine feature named here
is added.

Pinned sources:
- AWS: botocore 1.41.6 service models. The services in `tools/awsmodels/versions.json`,
  whose models require a later revision, come from botocore 1.45.8.
- Google Cloud: the discovery documents bundled with google-api-python-client 2.199.0.
  A product that this package lacks may still have a document that Google
  publishes on its own host, as Managed Lustre (#330) and Earth Engine (#398) have.

## End of support

| Issue | Product | Evidence |
| --- | --- | --- |
| #288 | Amazon Lookout for Equipment | AWS ended support on 2026-10-07 (<https://aws.amazon.com/lookout-for-equipment>). It stopped accepting new customers on 2024-10-17. |
| #89 | Amazon Chime (application) | AWS ended support on 2026-02-20 (<https://docs.aws.amazon.com/chime/latest/ag/amazon-chime-transition-features.html>). The Chime SDK (#90) is unaffected and is served. |

## AWS Managed Services Advanced (#120)

AWS publishes a Change Management API for creating, reading, updating and canceling requests for change (RFCs). The official `amscm` and `amsskms` SDK models are distributed through the AMS console Developer’s Resources page. Both are absent from the repository’s pinned botocore 1.41.6 package. The local simulator has no verified RFC approval or execution workflow. [Change Management API](https://docs.aws.amazon.com/managedservices/latest/ApiReference-cm/Welcome.html) · [SDK distribution](https://docs.aws.amazon.com/managedservices/latest/onboardingguide/install-cli.html)

The official incident-reporting workflow uses an AWS Support case with `serviceCode` set to `sentinel-report-incident`. AWS has announced that AMS Advanced will end support on June 30, 2027. Its transition guide identifies AMS Accelerate as a separate option. [Incident reporting](https://docs.aws.amazon.com/managedservices/latest/userguide/report-manage-incidents-api.html) · [AMS Advanced end of support](https://docs.aws.amazon.com/managedservices/latest/userguide/SunsetPlan.html)

## No public API in the pinned official models

“No botocore model” is about botocore 1.41.6. Version 1.45.8 has a model of the
services in `tools/awsmodels/versions.json`; each leaves this table when the
simulator serves it.

| Issue | Product | Finding |
| --- | --- | --- |
| #134 | AWS CloudShell | No botocore model. The console has it with [calls of its own](cloudshell.md). |
| #114 | Red Hat OpenShift Service on AWS | No botocore model. An optional provider serves [local cluster settings through the OpenShift Cluster Manager API](rosa.md). |
| #93 | Amazon Connect Talent | No botocore model. |
| #227 | AWS Data Transfer Terminal | No botocore model. |
| #234 | AWS Transform | No botocore model. AWS Transform MGN (#235) is served through `mgn`. |
| #287 | Amazon Q Developer | No `q`, `qdeveloper` or `codewhisperer` model; `qconnect` and `qapps` are other products. |
| #177 | Amazon Monitron | No botocore model. |
| #164 | Claude Platform on AWS | No botocore model; it serves the Claude API, so the catalog has no configuration to serve. The console, Anthropic AWS SDK and API reference share workspaces and list mapped models. The API also serves files and, with an opt-in local model, text messages. [Local workflow](aws-claude-platform.md) |
| #289 | Amazon PartyRock | No botocore model; it is a consumer web application. |
| #299 | AWS DeepRacer | No botocore model. |
| #87 | AWS App Studio | No botocore model. |
| #209 | AWS Service Management Connector | No botocore model; it is distributed as an integration package. |
| #192 | AWS Assurance | No model in botocore 1.41.6. That of 1.45.8 (`assurance`) offers only the Smithy RPC v2 CBOR protocol, which the catalog does not speak. |
| #215 | AWS Well-Architected Agent | No separate API; the Well-Architected Tool (#216) is served. |
| #285 | VMware Cloud on AWS | No AWS API; `evs` is Amazon Elastic VMware Service, a different product. The simulator separately serves its SDDC configuration through VMware's own API, without vSphere. [Details](#vmware-cloud-on-aws) |
| #398 | Earth Engine | No discovery document among the 598 pinned documents; Google publishes that of `earthengine.v1` on its own host. Its assets hold imagery and its other methods compute over it, so the catalog has no configuration to serve. The simulator separately imports GeoTIFF objects of its own Cloud Storage and evaluates expressions over them. [Local workflow](gcp-earth-engine.md) |
| #393 | Data Studio Pro | No discovery document. |
| #370 | Telecom Network Automation | The pinned package lacks a `telcoautomation` discovery document. The [blueprint provider](gcp-telco-automation.md) implements the v1 HTTP bindings used by Google’s Python client. |
| #380 | Assured Open Source Software | No discovery document. |
| #387 | Google Device Cloud | No discovery document. |

## Google Cloud APIs outside the pinned discovery corpus

The 2026-11-07 assessment found no discovery document for these three APIs in
`google-api-python-client` 2.199.0. Google also publishes the contracts below.
Each section says what the simulator serves of its API. The issues are part of
[#317](https://github.com/susumutomita/TenkaCloudSimulator/issues/317).

### Data Studio

[#392](https://github.com/susumutomita/TenkaCloudSimulator/issues/392) covers
Data Studio, the name Google gave Looker Studio on 2026-04-16. Data Studio Pro
is the paid edition (#393). Looker (Google Cloud core) instances have a separate
API (#402). [Release notes](https://docs.cloud.google.com/data-studio/release-notes#April_16_2026)
and [Google Cloud services summary](https://cloud.google.com/terms/services).

`GET https://datastudio.googleapis.com/v1/assets:search` searches existing
assets of exactly one requested type. The API also reads and changes asset
permissions. Access requires a Google Workspace or Cloud Identity organization
whose administrator authorizes the app. The simulator serves all methods over
synthetic assets that the operator supplies in a file. [Data Studio](gcp-data-studio.md),
[asset search](https://developers.google.com/data-studio/integrate/api/reference/assets/search),
[API reference](https://developers.google.com/data-studio/integrate/api/reference)
and [authorization guide](https://developers.google.com/data-studio/integrate/api).

### License Manager

[#325](https://github.com/susumutomita/TenkaCloudSimulator/issues/325) covers
Google Cloud's per-user third-party licensing service, generally available since
2025-08-13. The pinned `licensing.v1` document covers Workspace Enterprise
License Manager. [Compute Engine release notes](https://docs.cloud.google.com/compute/docs/release-notes#August_13_2025).

At `licensemanager.googleapis.com`, v1 lists configurations at
`/v1/projects/{project}/locations/{location}/configurations`. Configuration
creation and deletion return long-running operations. Google documents one
configuration per product per region and a default limit of 5,000 licenses per
configuration. P0 must distinguish locally stored counts and configuration
state from VM-agent activation and the billing obligation that creating a
configuration can incur. [v1 service definition](https://github.com/googleapis/googleapis/blob/4fdff74be5e1d12849d1650f6fb58bd3179fb13f/google/cloud/licensemanager/v1/licensemanager.proto)
and [License Manager guide](https://docs.cloud.google.com/compute/docs/instances/windows/license-manager).

### Google Cloud Universal Ledger

[#323](https://github.com/susumutomita/TenkaCloudSimulator/issues/323) covers
Google Cloud Universal Ledger (GCUL). Blockchain Node Engine has a separate
node resource (#320). At `universalledger.googleapis.com`, v1
lists endpoints at `/v1/projects/{project}/locations/{location}/endpoints` and
gets an endpoint by name. The published discovery document (revision
`20261216`) also defines transaction submission and queries. Project IAM grants
endpoint reads through `roles/universalledger.viewer`. Submitting signed
transactions requires a ledger account created by a privileged ledger
administrator. The simulator keeps one local ledger, which begins with a public
key that the operator supplies. [Universal Ledger](gcp-universal-ledger.md),
[REST reference](https://docs.cloud.google.com/universal-ledger/reference/rest),
[v1 discovery document](https://universalledger.googleapis.com/$discovery/rest?version=v1)
and [onboarding guide](https://docs.cloud.google.com/universal-ledger/getting-started).

### VMware Cloud on AWS

[#285](https://github.com/susumutomita/TenkaCloudSimulator/issues/285) was checked
on 2026-12-26. The service has not ended: Broadcom sells it, and AWS has not resold
it since 2024-04-30. Its Go client takes the addresses of the service and of the
token service, so both can be the simulator. The client is under BSD-2-Clause, and
nothing of it is copied. The optional provider serves the organization, the
connected AWS account, compatible subnets, SDDCs, clusters, hosts and tasks as
configuration. An SDDC is always `FAILED`, because no ESXi host, vCenter Server or
NSX runs. NSX, vCenter, SDDC groups, billing and templates are refused.
[Limits and sources](vmware-cloud-on-aws.md)

## Every operation performs real work or reads provider-owned data

| Issue | Product | Finding |
| --- | --- | --- |
| #167 | Amazon Comprehend Medical | Only Detect*, Infer* and analysis-job operations. AWS analyzes real clinical text with a trained model, which the simulator does not have. DetectPHI and PHI detection jobs find only written forms of protected health information with the simulator's own rules; the other jobs are recorded as FAILED, and the other Detect* and Infer* are refused. [Rules and job lifecycle](aws-comprehend-medical.md) |
| #176 | Amazon Machine Learning | Data sources read S3, RDS or Redshift; models train; predictions infer; endpoints are provisioned. |
| #230 | Amazon Elastic VMware Service | ESX hosts are EC2 bare-metal instances that run VMware Cloud Foundation, and connectors reach its appliances. The simulator separately creates self-deployed environments with real VLAN subnets, records hosts as CREATE_FAILED and stores requests with a VCF version as CREATING. The Elastic IP association of VLANs, the account settings and the connector and entitlement operations are not served yet. [Local workflow](aws-evs.md) |
| #96 | AWS End User Messaging Social | Every resource links a WhatsApp Business Account through Meta, or sends templates and messages to Meta. The simulator separately links local fixture accounts and keeps text messages in a local sink. [Local workflow](aws-socialmessaging.md) |
| #102 | Savings Plans | Plans are purchased commitments; offerings and rates are AWS price data. |
| #213 | AWS Trusted Advisor | Checks and recommendations are AWS-owned data. The simulator evaluates two checks with published criteria (HCP4007jGY and R365s2Qddf) over its own security groups and buckets, and separately stores lifecycle stages and resource exclusions, also over operator-supplied synthetic data. [Local workflow](aws-trusted-advisor.md) |
| #198 | AWS Health | Events and entities are AWS-owned data; the rest is organization-level. The simulator separately serves operator-supplied synthetic events, event types and affected entities read from a file. [Local workflow](aws-health.md) |
| #217 | AWS Marketplace | AWS reviews listings and handles purchases and billing. Local SaaS drafts support a free trial agreement with a single entitlement that ends on cancellation or expiry. [Local workflow](aws-marketplace-catalog.md) |
| #301 | AWS Support | AWS handles real support cases. The simulator separately stores participant-authored local practice cases, communications and attachments. [Local workflow](aws-support.md) |
| #195 | AWS Control Tower | Landing zones, controls and baselines deploy across an AWS Organizations organization; catalogs are AWS-owned. The simulator separately stores enabled controls, a landing zone and registered organizational units with their member accounts as governance records, over operator-supplied synthetic controls. [Local workflow](aws-control-tower.md) |
| #199 | AWS Launch Wizard | Deployments provision workloads; workloads and patterns are AWS-owned catalogs. The simulator separately validates deployment specifications against operator-supplied workload definitions, and records each accepted deployment as FAILED with the events that say why. [Local workflow](aws-launch-wizard.md) |
| #395 | Dataflow | Jobs, templates and snapshots run or derive from running pipelines. The simulator separately runs jobs of the classic batch template Word_Count over its own Cloud Storage. [Local workflow](gcp-dataflow.md) |
| #391 | Cloud Life Sciences | The only resource method, `pipelines.run`, runs a workload. |
| #319 | Batch (Google Cloud) | Only jobs (which run work) and tasks exist in `batch.v1`. The simulator separately runs jobs with one Python script per task in its contained interpreter. [Local workflow](gcp-batch.md) |
| #386 | Firebase Test Lab | Test matrices run tests on devices; the environment catalog is Google-owned data. |
| #378 | Android Device Streaming | Every device session reserves a physical device. |
| #352 | Cloud Network Insights | [Google documents](https://docs.cloud.google.com/network-intelligence-center/docs/cloud-network-insights/apis) its methods in the Network Management API v1. The pinned `networkmanagement.v1` document (revision `20260724`) has them under `networkMonitoringProviders`. A provider links an external monitoring platform, and its monitoring points, network paths and web paths report what that platform observed. The simulator separately keeps the provider, which never becomes active, and measures nothing. [Local behaviour](gcp-catalog.md#cloud-network-insights) |
| #369 | Spectrum Access System | Alpha only; device registration and signing are regulated real-world actions. |
| #360 | Media CDN | The pinned `networkservices` document has only IAM policy methods for edge cache services, origins and keysets, but Google publishes their full REST reference. The simulator separately keeps these resources, and a local path of its own evaluates their routes, signed requests and cache over local Cloud Storage buckets. [Local workflow](gcp-media-cdn.md) |
| #334 | Cloud Storage for Firebase | The default bucket belongs to Google's Spark pricing plan, and Security Rules decide the access of the client SDKs. The simulator separately links the buckets of its own Cloud Storage to a registered project. [Bucket links](gcp-firebase-storage.md) |
| #383 | Cloud Source Repositories | The `sourcerepo.v1` discovery document states end of sales from 2024-06-17: only projects that enabled the API before then can use it. |
| #346 | Dedicated Interconnect | [Published colocation facilities](gcp-interconnect-locations.md) can be listed and inspected through Compute v1. Physical circuit and link-count orders require a provider. |
| #348 | Cross-Cloud Interconnect | [Remote locations and their permitted Google-side facilities](gcp-interconnect-locations.md) are available through Compute v1. Cross-cloud circuit orders and provider-side resources are outside the offline scope. |

## Cross-Site Interconnect

Google announced general availability of Cross-Site Interconnect on
2025-10-23. [GA announcement](https://cloud.google.com/blog/products/networking/cross-site-interconnect-now-ga-simplifies-l2-connectivity).

[#349](https://github.com/susumutomita/TenkaCloudSimulator/issues/349) has a
bounded configuration workflow. A `CrossSiteNetwork` is a project-global
container. Google's CLI creates it with a name and optional description, then
adds wire groups in a separate command. The console combines those steps in one
wizard. Each wire group needs Interconnect connections and bandwidth. Billing
for the wires starts when they are created. The simulator stores empty network
containers. Requests to order connections and add wires return HTTP 501. [Creation guide](https://docs.cloud.google.com/network-connectivity/docs/interconnect/how-to/cross-site/create-network)
and [product overview](https://docs.cloud.google.com/network-connectivity/docs/interconnect/concepts/cross-site-overview).

### Contract for the empty container

Use the Compute Engine v1 collection at
`https://compute.googleapis.com/compute/v1/projects/{project}/global/crossSiteNetworks`.
Member paths append `/{crossSiteNetwork}`. Mutations return a global Compute
`Operation`. Polling it requires `compute.globalOperations.get`. The official
Go client is `compute/apiv1.CrossSiteNetworksClient`. [Client reference](https://pkg.go.dev/cloud.google.com/go/compute/apiv1#CrossSiteNetworksClient)
and [global operation lookup](https://docs.cloud.google.com/compute/docs/reference/rest/v1/globalOperations/get).

| Method | Request and result | IAM permission suffix under `compute.crossSiteNetworks.` |
| --- | --- | --- |
| [insert](https://docs.cloud.google.com/compute/docs/reference/rest/v1/crossSiteNetworks/insert) | POST collection with a 1–63 character RFC 1035 name and optional description | `create` |
| [get](https://docs.cloud.google.com/compute/docs/reference/rest/v1/crossSiteNetworks/get) | GET member for its name, description and server-generated identity | `get` |
| [list](https://docs.cloud.google.com/compute/docs/reference/rest/v1/crossSiteNetworks/list) | GET collection for `items[]` and optional `nextPageToken` | `list` |
| [patch](https://docs.cloud.google.com/compute/docs/reference/rest/v1/crossSiteNetworks/patch) | PATCH member to change its description and preserve its identity | `get`, `update` |
| [delete](https://docs.cloud.google.com/compute/docs/reference/rest/v1/crossSiteNetworks/delete) | DELETE member with an empty body after removing any wire groups | `delete` |

The pinned discovery document (revision `20260807`) defines all five methods
and marks `kind`, `id`, `selfLink` and `creationTimestamp` as output-only.
Its PATCH query includes `updateMask`. The local API accepts an unmasked
description change or `updateMask=description`. A different name or an unknown
field is rejected. Client-supplied output-only fields are ignored. The project must have the Compute Engine API enabled on Google
Cloud. The service guide lists Compute Network Admin (`roles/compute.networkAdmin`)
among the roles for the workflow. The local catalog authorizes one configured
project owner. Organization/folder role inheritance and Service Usage enablement
are outside that local authorization model. [Pinned Compute Engine discovery document](https://github.com/googleapis/google-api-python-client/blob/v2.199.0/googleapiclient/discovery_cache/documents/compute.v1.json),
[simulator extraction and license](gcp-catalog.md),
[project service enablement](https://docs.cloud.google.com/service-usage/docs/enable-disable)
and [creation permissions](https://docs.cloud.google.com/network-connectivity/docs/interconnect/how-to/cross-site/create-network).

### Implementation acceptance

- Create, read, change the description, restart, and delete the same SQLite
  record through the native REST client. Surface the same record in the local
  console and API reference. Exercise the Networks list, details and delete
  action on desktop and at 390 px using the keyboard. Label the empty-container
  creation separately from Google's wizard for a connected network.
  [View networks](https://docs.cloud.google.com/network-connectivity/docs/interconnect/how-to/cross-site/view-networks)
  and [deletion guide](https://docs.cloud.google.com/network-connectivity/docs/interconnect/how-to/cross-site/delete-network).
- Check two projects in separate team processes and databases with separate
  tokens. Wrong project and denied subject must leave both databases unchanged.
  There is no region or zone in this resource name. Verify 400 for malformed
  input, 404 for a missing member and 409 for a duplicate name. Concurrent
  inserts must create one record. [Compute errors](https://docs.cloud.google.com/compute/docs/reference/rest/v1/errors).
- Exercise a nonzero UUID `requestId` retry for each mutation within the
  catalog's 24-hour replay window, including after restart. A successful retry
  must return its original operation. Inject
  interruption between the state change and replay recording. Verify that
  `validateOnly=true` on insert and patch leaves resources and stored operations
  unchanged. Test ordered paging with `maxResults` and `pageToken`, including the
  official range of 0–500 and default of 500. Existing catalog-wide limits differ.
  Google's resource quota is per project. The local limit is 100 containers
  per project. [List parameters](https://docs.cloud.google.com/compute/docs/reference/rest/v1/crossSiteNetworks/list)
  and [Cloud Interconnect quotas](https://docs.cloud.google.com/network-connectivity/quotas).
- Physical connection orders, wire group provisioning and packet transport stay
  outside this workflow. Verify the official unimplemented mutation routes
  refuse requests and leave no simulated wire or connection. The finite
  [transaction model](../formal/CrossSiteNetworkMutation.tla) checks two team
  stores, one mutation and one retry. Its controls alter owner or project
  authorization, publish staged or discarded state, affect a peer, drop
  the operation or receipt, or return the wrong retry result. The SQLite
  fault tests separately interrupt receipt storage for each verb. [Catalog bounds](gcp-catalog.md)
  and [reviewed method selection](../internal/gcp/catalog/selection.json).

## Amazon Connect Health and AWS Elemental Inference

[#92](https://github.com/susumutomita/TenkaCloudSimulator/issues/92) serves 12 of
23 operations: domains, subscriptions and tags. The other 11 need a clinical model,
a voice stream or patient data. The API has no operation that creates an agent or a
record of a conversation. [Limits](aws-connect-health.md)

[#219](https://github.com/susumutomita/TenkaCloudSimulator/issues/219) serves all
37 operations: dictionaries, question sets, functions, feeds, schedules, feed
policies, tags, and synthetic sports fixtures from a file of the operator.
Sending video and reading results are not in the AWS SDKs, and the API has no
processing job: feeds and their schedules stand in for it.
[Limits](aws-elemental-inference.md)

## Service Quotas

[#210](https://github.com/susumutomita/TenkaCloudSimulator/issues/210) now serves
five read operations for the [regional B2BI Profiles limit](aws-catalog.md#b2b-data-interchange-profile-quota),
including its published default and the actual local applied capacity. Four
additional operations submit and read local increase requests. A request does
not change the enforced B2BI limit or open an external Support case.
