# Google Cloud product status

This page lists the Google Cloud products considered in
[#317](https://github.com/susumutomita/TenkaCloudSimulator/issues/317) and says
what the simulator does with each one. It is a dated record, not a completion
percentage.

- Assessed on 2026-12-25 at
  [`567aa99a`](https://github.com/susumutomita/TenkaCloudSimulator/commit/567aa99a25465b95417c999e094d988c730a5803);
  the rows for #323, #352, #370, #392, API Gateway and Cloud Location Finder
  include subsequent changes.
- Product names come from the issues linked from #317 and from the Google Cloud
  section of the
  [Google Cloud services summary](https://cloud.google.com/terms/services), last
  modified on 2026-12-20.
- API links open the discovery document that Google publishes. The contracts in
  the simulator come from google-api-python-client 2.199.0, described in the
  [Google Cloud catalog](gcp-catalog.md). "Outside the pinned package" marks an
  API that this package lacks.
- A discovery document that is "not public" answered HTTP 403 without
  credentials on that day. One that was "not found" answered HTTP 404 or is
  absent from Google's list.

## How products are counted

#317 counts 204 scopes but names only the 86 that have an issue. The other 118
names and the way they were merged are not recorded there, so this page does not
reproduce that number. It counts 215 rows with these rules:

- The 86 products with an issue are one row each.
- Every other product or API named in the Google Cloud section of the summary is
  one row (127 rows). Rows are not merged. A mode, an umbrella name or a second
  name for the same API is marked "Part of another product".
- The sections for Premium Software, Software and SecOps are left out, as in #317.
- Cloud TPU and Pub/Sub Lite are added, as in #317.

Each row has exactly one status.

| Status | Meaning |
| --- | --- |
| Implemented in part | Stored data or real computation works for the operations in the linked guide. It does not mean the whole product. |
| Configuration records only | Resources can be created, read, listed and deleted, or a fixed list can be read. The product itself does no work. |
| Not started | A public API exists and the simulator serves none of it. |
| No separate API | A tool, physical equipment or a product for which no public API definition was found. This is not proof that none exists. |
| Part of another product | An umbrella name, a mode, a feature or the same API as another row. |
| Retired or closed to new use | The product has ended, or new customers are no longer accepted. |

The last three statuses are out of scope as rows of their own; the reason is in
each row. For "Not started" rows, the text describes what a local version would
involve. It is not a plan.

## Totals

| Status | With an issue | Without an issue | Total |
| --- | ---: | ---: | ---: |
| Implemented in part | 18 | 9 | 27 |
| Configuration records only | 60 | 2 | 62 |
| Not started | 3 | 70 | 73 |
| No separate API | 2 | 14 | 16 |
| Part of another product | 1 | 33 | 34 |
| Retired or closed to new use | 2 | 1 | 3 |
| Total | 86 | 129 | 215 |

At the original assessment, 77 issues were closed as completed, 8 were closed
as not planned and #370 was open. The local blueprint workflow now covers
part of #370. A completed issue can still be
"Configuration records only", because its accepted scope was the configuration.
[Coverage assessment](coverage-assessment.md) records the evidence for products
that are not served.

## Products with an issue

| Issue | Category | Product | Status | Scope or reason | Official API |
| --- | --- | --- | --- | --- | --- |
| [#318](https://github.com/susumutomita/TenkaCloudSimulator/issues/318) | Compute | App Engine | Implemented in part | App Engine v1 configuration and Python 3.12 WSGI applications that run. [Operations and limits](gcp-appengine.md) | — |
| [#319](https://github.com/susumutomita/TenkaCloudSimulator/issues/319) | Compute | Batch | Implemented in part | Jobs that run Python scripts. [Operations and limits](gcp-batch.md) | — |
| [#320](https://github.com/susumutomita/TenkaCloudSimulator/issues/320) | Compute | Blockchain Node Engine | Configuration records only | Blockchain nodes. [Operations and limits](gcp-catalog.md) | [blockchainnodeengine v1](https://blockchainnodeengine.googleapis.com/$discovery/rest?version=v1) |
| [#321](https://github.com/susumutomita/TenkaCloudSimulator/issues/321) | Compute | Cluster Director | Configuration records only | Clusters. [Operations and limits](gcp-catalog.md) | [hypercomputecluster v1](https://hypercomputecluster.googleapis.com/$discovery/rest?version=v1) |
| [#322](https://github.com/susumutomita/TenkaCloudSimulator/issues/322) | Compute | Compute Engine | Configuration records only | Instance templates. No virtual machine. [Operations and limits](gcp-catalog.md) | [compute v1](https://compute.googleapis.com/$discovery/rest?version=v1) |
| [#323](https://github.com/susumutomita/TenkaCloudSimulator/issues/323) | Compute | Google Cloud Universal Ledger (GCUL) | Implemented in part | One local ledger that verifies signed transactions and computes balances and settlement. No validators or contracts. [Operations and limits](gcp-universal-ledger.md) | [universalledger v1](https://universalledger.googleapis.com/$discovery/rest?version=v1) (outside the pinned package) |
| [#324](https://github.com/susumutomita/TenkaCloudSimulator/issues/324) | Compute | Google Cloud VMware Engine (GCVE) | Configuration records only | VMware Engine networks and network policies. [Operations and limits](gcp-catalog.md) | [vmwareengine v1](https://vmwareengine.googleapis.com/$discovery/rest?version=v1) |
| [#325](https://github.com/susumutomita/TenkaCloudSimulator/issues/325) | Compute | License Manager | Implemented in part | Regional configurations, product quotas, usage counts and operations. [Operations and limits](gcp-license-manager.md) | — |
| [#326](https://github.com/susumutomita/TenkaCloudSimulator/issues/326) | Compute | VM Manager | Configuration records only | Patch deployments. [Operations and limits](gcp-catalog.md) | [osconfig v1](https://osconfig.googleapis.com/$discovery/rest?version=v1) |
| [#328](https://github.com/susumutomita/TenkaCloudSimulator/issues/328) | Compute | Workload Manager | Configuration records only | Evaluations. [Operations and limits](gcp-catalog.md) | [workloadmanager v1](https://workloadmanager.googleapis.com/$discovery/rest?version=v1) |
| [#329](https://github.com/susumutomita/TenkaCloudSimulator/issues/329) | Storage | Backup for GKE | Configuration records only | Backup plans and restore plans. [Operations and limits](gcp-catalog.md) | [gkebackup v1](https://gkebackup.googleapis.com/$discovery/rest?version=v1) |
| [#330](https://github.com/susumutomita/TenkaCloudSimulator/issues/330) | Storage | Cloud Managed Lustre | Configuration records only | Instances that stay in creation; there is no file system. [Operations and limits](gcp-catalog.md) | [lustre v1](https://lustre.googleapis.com/$discovery/rest?version=v1) (outside the pinned package) |
| [#331](https://github.com/susumutomita/TenkaCloudSimulator/issues/331) | Storage | Cloud Storage | Implemented in part | Buckets and objects. [Operations and limits](gcp-storage.md) | — |
| [#332](https://github.com/susumutomita/TenkaCloudSimulator/issues/332) | Storage | Persistent Disk | Configuration records only | Disks and snapshots, without data. [Operations and limits](gcp-catalog.md) | [compute v1](https://compute.googleapis.com/$discovery/rest?version=v1) |
| [#333](https://github.com/susumutomita/TenkaCloudSimulator/issues/333) | Storage | Filestore | Configuration records only | Instances, snapshots and backups. [Operations and limits](gcp-catalog.md) | [file v1](https://file.googleapis.com/$discovery/rest?version=v1) |
| [#334](https://github.com/susumutomita/TenkaCloudSimulator/issues/334) | Storage | Cloud Storage for Firebase | Implemented in part | Links between buckets and a project. [Operations and limits](gcp-firebase-storage.md) | — |
| [#335](https://github.com/susumutomita/TenkaCloudSimulator/issues/335) | Storage | Google Cloud NetApp Volumes | Configuration records only | Storage pools, volumes, snapshots, backup vaults and backup policies. [Operations and limits](gcp-catalog.md) | [netapp v1](https://netapp.googleapis.com/$discovery/rest?version=v1) |
| [#336](https://github.com/susumutomita/TenkaCloudSimulator/issues/336) | Databases | AlloyDB | Configuration records only | Clusters, instances and users. [Operations and limits](gcp-catalog.md) | [alloydb v1](https://alloydb.googleapis.com/$discovery/rest?version=v1) |
| [#337](https://github.com/susumutomita/TenkaCloudSimulator/issues/337) | Databases | Bigtable | Implemented in part | Admin API v2 and Data API v2 over REST, with stored rows. [Operations and limits](gcp-bigtable.md) | — |
| [#338](https://github.com/susumutomita/TenkaCloudSimulator/issues/338) | Databases | Firestore | Configuration records only | Databases, backup schedules and indexes. No documents or queries. [Operations and limits](gcp-catalog.md) | [firestore v1](https://firestore.googleapis.com/$discovery/rest?version=v1) |
| [#339](https://github.com/susumutomita/TenkaCloudSimulator/issues/339) | Databases | Memorystore | Configuration records only | Redis instances and clusters, and Memcached instances. No cache runs. [Operations and limits](gcp-catalog.md) | [redis v1](https://redis.googleapis.com/$discovery/rest?version=v1); [memcache v1](https://memcache.googleapis.com/$discovery/rest?version=v1) |
| [#340](https://github.com/susumutomita/TenkaCloudSimulator/issues/340) | Databases | Spanner | Configuration records only | Instances, databases and backup schedules. No SQL. [Operations and limits](gcp-catalog.md) | [spanner v1](https://spanner.googleapis.com/$discovery/rest?version=v1) |
| [#341](https://github.com/susumutomita/TenkaCloudSimulator/issues/341) | Databases | Cloud SQL | Configuration records only | Instances, databases and users. There is no database server and instances stay in creation. [Operations and limits](gcp-cloudsql.md) | [sqladmin v1](https://sqladmin.googleapis.com/$discovery/rest?version=v1) |
| [#342](https://github.com/susumutomita/TenkaCloudSimulator/issues/342) | Networking | Cloud CDN | Configuration records only | CDN settings of backend buckets and backend services. [Operations and limits](gcp-catalog.md) | [compute v1](https://compute.googleapis.com/$discovery/rest?version=v1) |
| [#343](https://github.com/susumutomita/TenkaCloudSimulator/issues/343) | Networking | Cloud DNS | Implemented in part | Public zones, changes and record sets. No name resolution listener. [Operations and limits](acceptance/gcp-cloud-dns.md) | — |
| [#344](https://github.com/susumutomita/TenkaCloudSimulator/issues/344) | Networking | Cloud Intrusion Detection System (Cloud IDS) | Configuration records only | Endpoints. [Operations and limits](gcp-catalog.md) | [ids v1](https://ids.googleapis.com/$discovery/rest?version=v1) |
| [#345](https://github.com/susumutomita/TenkaCloudSimulator/issues/345) | Networking | Cloud Interconnect | Configuration records only | Interconnect attachments and a read-only list of locations. [Operations and limits](gcp-interconnect-locations.md) | [compute v1](https://compute.googleapis.com/$discovery/rest?version=v1) |
| [#346](https://github.com/susumutomita/TenkaCloudSimulator/issues/346) | Networking | Dedicated Interconnect | Configuration records only | A read-only list of locations. [Operations and limits](gcp-interconnect-locations.md) | [compute v1](https://compute.googleapis.com/$discovery/rest?version=v1) |
| [#347](https://github.com/susumutomita/TenkaCloudSimulator/issues/347) | Networking | Partner Interconnect | Configuration records only | Interconnect attachments. [Operations and limits](gcp-catalog.md) | [compute v1](https://compute.googleapis.com/$discovery/rest?version=v1) |
| [#348](https://github.com/susumutomita/TenkaCloudSimulator/issues/348) | Networking | Cross-Cloud Interconnect | Configuration records only | A read-only list of locations. [Operations and limits](gcp-interconnect-locations.md) | [compute v1](https://compute.googleapis.com/$discovery/rest?version=v1) |
| [#349](https://github.com/susumutomita/TenkaCloudSimulator/issues/349) | Networking | Cross-Site Interconnect (CSI) | Configuration records only | Empty Cross-Site networks. [Operations and limits](gcp-catalog.md) | [compute v1](https://compute.googleapis.com/$discovery/rest?version=v1) |
| [#350](https://github.com/susumutomita/TenkaCloudSimulator/issues/350) | Networking | Cloud Load Balancing | Configuration records only | Backend services, URL maps, proxies, forwarding rules and health checks. No traffic. [Operations and limits](gcp-catalog.md) | [compute v1](https://compute.googleapis.com/$discovery/rest?version=v1) |
| [#351](https://github.com/susumutomita/TenkaCloudSimulator/issues/351) | Networking | Cloud NAT (Network Address Translation) | Configuration records only | NAT settings of routers. [Operations and limits](gcp-catalog.md) | [compute v1](https://compute.googleapis.com/$discovery/rest?version=v1) |
| [#352](https://github.com/susumutomita/TenkaCloudSimulator/issues/352) | Networking | Cloud Network Insights | Configuration records only | The network monitoring provider. Nothing is measured, so monitoring points and paths are empty. [Operations and limits](gcp-catalog.md#cloud-network-insights) | [networkmanagement v1](https://networkmanagement.googleapis.com/$discovery/rest?version=v1) |
| [#353](https://github.com/susumutomita/TenkaCloudSimulator/issues/353) | Networking | Cloud Next Generation Firewall (Cloud NGFW) | Configuration records only | Firewall endpoints, associations and address groups. [Operations and limits](gcp-catalog.md) | [networksecurity v1](https://networksecurity.googleapis.com/$discovery/rest?version=v1) |
| [#354](https://github.com/susumutomita/TenkaCloudSimulator/issues/354) | Networking | Cloud NGFW Enterprise | Configuration records only | Security profiles, profile groups and TLS inspection policies. [Operations and limits](gcp-catalog.md) | [networksecurity v1](https://networksecurity.googleapis.com/$discovery/rest?version=v1) |
| [#355](https://github.com/susumutomita/TenkaCloudSimulator/issues/355) | Networking | Cloud Router | Configuration records only | Routers. No BGP session. [Operations and limits](gcp-catalog.md) | [compute v1](https://compute.googleapis.com/$discovery/rest?version=v1) |
| [#356](https://github.com/susumutomita/TenkaCloudSimulator/issues/356) | Networking | Cloud VPN | Configuration records only | VPN gateways and tunnels. No IKE session. [Operations and limits](gcp-catalog.md) | [compute v1](https://compute.googleapis.com/$discovery/rest?version=v1) |
| [#357](https://github.com/susumutomita/TenkaCloudSimulator/issues/357) | Networking | Firebase App Hosting | Configuration records only | Backends. [Operations and limits](gcp-catalog.md) | [firebaseapphosting v1](https://firebaseapphosting.googleapis.com/$discovery/rest?version=v1) |
| [#358](https://github.com/susumutomita/TenkaCloudSimulator/issues/358) | Networking | Google Cloud Armor | Configuration records only | Security policies. No request is filtered. [Operations and limits](gcp-catalog.md) | [compute v1](https://compute.googleapis.com/$discovery/rest?version=v1) |
| [#359](https://github.com/susumutomita/TenkaCloudSimulator/issues/359) | Networking | Google Cloud Armor Enterprise | Configuration records only | Enterprise settings of security policies. [Operations and limits](gcp-catalog.md) | [compute v1](https://compute.googleapis.com/$discovery/rest?version=v1) |
| [#360](https://github.com/susumutomita/TenkaCloudSimulator/issues/360) | Networking | Media CDN | Implemented in part | Services, origins, keysets and delivery from local buckets. [Operations and limits](gcp-media-cdn.md) | — |
| [#361](https://github.com/susumutomita/TenkaCloudSimulator/issues/361) | Networking | Network Connectivity Center | Configuration records only | Hubs and spokes. [Operations and limits](gcp-catalog.md) | [networkconnectivity v1](https://networkconnectivity.googleapis.com/$discovery/rest?version=v1) |
| [#362](https://github.com/susumutomita/TenkaCloudSimulator/issues/362) | Networking | NCC Gateway | Configuration records only | Gateway spokes and their advertised routes. [Operations and limits](gcp-catalog.md) | [networkconnectivity v1](https://networkconnectivity.googleapis.com/$discovery/rest?version=v1) |
| [#363](https://github.com/susumutomita/TenkaCloudSimulator/issues/363) | Networking | Network Intelligence Center | Configuration records only | Connectivity test definitions. Reachability is not analyzed. [Operations and limits](gcp-catalog.md) | [networkmanagement v1](https://networkmanagement.googleapis.com/$discovery/rest?version=v1) |
| [#364](https://github.com/susumutomita/TenkaCloudSimulator/issues/364) | Networking | Network Security Integration | Configuration records only | Mirroring and intercept deployments and endpoint groups. [Operations and limits](gcp-catalog.md) | [networksecurity v1](https://networksecurity.googleapis.com/$discovery/rest?version=v1) |
| [#365](https://github.com/susumutomita/TenkaCloudSimulator/issues/365) | Networking | Network Service Tiers | Configuration records only | The network tier of forwarding rules. [Operations and limits](gcp-catalog.md) | [compute v1](https://compute.googleapis.com/$discovery/rest?version=v1) |
| [#366](https://github.com/susumutomita/TenkaCloudSimulator/issues/366) | Networking | Private Service Connect | Implemented in part | Accept and reject decisions for connections. No traffic. [Operations and limits](gcp-catalog.md) | — |
| [#367](https://github.com/susumutomita/TenkaCloudSimulator/issues/367) | Networking | Secure Web Proxy (SWP) | Configuration records only | Gateway security policies, URL lists and gateways. No proxy. [Operations and limits](gcp-catalog.md) | [networksecurity v1](https://networksecurity.googleapis.com/$discovery/rest?version=v1); [networkservices v1](https://networkservices.googleapis.com/$discovery/rest?version=v1) |
| [#368](https://github.com/susumutomita/TenkaCloudSimulator/issues/368) | Networking | Service Directory | Configuration records only | Namespaces, services and endpoints. `services.resolve` is not served. [Operations and limits](gcp-catalog.md) | [servicedirectory v1](https://servicedirectory.googleapis.com/$discovery/rest?version=v1) |
| [#369](https://github.com/susumutomita/TenkaCloudSimulator/issues/369) | Networking | Spectrum Access System | Not started | Closed as not planned. Alpha API for regulated radio equipment | [sasportal v1alpha1](https://sasportal.googleapis.com/$discovery/rest?version=v1alpha1) |
| [#370](https://github.com/susumutomita/TenkaCloudSimulator/issues/370) | Networking | Telecom Network Automation | Implemented in part | Import, edit and review local blueprint files, then read approved revisions. [Operations and limits](gcp-telco-automation.md) | [v1 service definition](https://github.com/googleapis/googleapis/blob/172e6463a2dfae51c381cbeff940454b04f62bff/google/cloud/telcoautomation/v1/telcoautomation.proto) |
| [#371](https://github.com/susumutomita/TenkaCloudSimulator/issues/371) | Networking | Virtual Private Cloud | Configuration records only | Networks, subnetworks, firewalls and routes. No packet is routed. [Operations and limits](gcp-catalog.md) | [compute v1](https://compute.googleapis.com/$discovery/rest?version=v1) |
| [#372](https://github.com/susumutomita/TenkaCloudSimulator/issues/372) | Operations | Cloud Logging | Configuration records only | Sinks, exclusions, metrics, buckets and views. Entries cannot be written; `entries.list` returns only reported errors. [Operations and limits](gcp-catalog.md) | [logging v2](https://logging.googleapis.com/$discovery/rest?version=v2) |
| [#373](https://github.com/susumutomita/TenkaCloudSimulator/issues/373) | Operations | Error Reporting | Implemented in part | Event grouping and group states. [Operations and limits](gcp-error-reporting.md) | — |
| [#374](https://github.com/susumutomita/TenkaCloudSimulator/issues/374) | Operations | Cloud Monitoring | Configuration records only | Alert policies, notification channels and uptime checks. No time series. [Operations and limits](gcp-catalog.md) | [monitoring v3](https://monitoring.googleapis.com/$discovery/rest?version=v3) |
| [#375](https://github.com/susumutomita/TenkaCloudSimulator/issues/375) | Operations | Cloud Profiler | Implemented in part | Checked and stored pprof profiles. [Operations and limits](gcp-profiler.md) | — |
| [#376](https://github.com/susumutomita/TenkaCloudSimulator/issues/376) | Operations | Cloud Trace | Implemented in part | Stored and listed spans. [Operations and limits](gcp-trace.md) | — |
| [#377](https://github.com/susumutomita/TenkaCloudSimulator/issues/377) | Operations | Backup and DR Service | Configuration records only | Backup vaults, backup plans and management servers. [Operations and limits](gcp-catalog.md) | [backupdr v1](https://backupdr.googleapis.com/$discovery/rest?version=v1) |
| [#378](https://github.com/susumutomita/TenkaCloudSimulator/issues/378) | Developer Tools | Android Device Streaming | Not started | Closed as not planned. Every session reserves a physical device | [testing v1](https://testing.googleapis.com/$discovery/rest?version=v1) |
| [#379](https://github.com/susumutomita/TenkaCloudSimulator/issues/379) | Developer Tools | Artifact Registry | Configuration records only | Repositories. [Operations and limits](gcp-catalog.md) | [artifactregistry v1](https://artifactregistry.googleapis.com/$discovery/rest?version=v1) |
| [#380](https://github.com/susumutomita/TenkaCloudSimulator/issues/380) | Developer Tools | Assured Open Source Software (AOSS) | No separate API | Closed as not planned. No discovery document found | — |
| [#381](https://github.com/susumutomita/TenkaCloudSimulator/issues/381) | Developer Tools | Cloud Build | Configuration records only | Triggers and worker pools. [Operations and limits](gcp-catalog.md) | [cloudbuild v1](https://cloudbuild.googleapis.com/$discovery/rest?version=v1) |
| [#382](https://github.com/susumutomita/TenkaCloudSimulator/issues/382) | Developer Tools | Cloud Deploy | Configuration records only | Delivery pipelines, targets, custom target types and deploy policies. [Operations and limits](gcp-catalog.md) | [clouddeploy v1](https://clouddeploy.googleapis.com/$discovery/rest?version=v1) |
| [#383](https://github.com/susumutomita/TenkaCloudSimulator/issues/383) | Developer Tools | Cloud Source Repositories | Retired or closed to new use | Closed as not planned. Closed to new customers since 2024-06-17 | [sourcerepo v1](https://sourcerepo.googleapis.com/$discovery/rest?version=v1) |
| [#384](https://github.com/susumutomita/TenkaCloudSimulator/issues/384) | Developer Tools | Cloud Workstations | Configuration records only | Workstation clusters, workstation configs and workstations. [Operations and limits](gcp-catalog.md) | [workstations v1](https://workstations.googleapis.com/$discovery/rest?version=v1) |
| [#385](https://github.com/susumutomita/TenkaCloudSimulator/issues/385) | Developer Tools | Developer Connect | Configuration records only | Connections, Git repository links and account connectors. [Operations and limits](gcp-catalog.md) | [developerconnect v1](https://developerconnect.googleapis.com/$discovery/rest?version=v1) |
| [#386](https://github.com/susumutomita/TenkaCloudSimulator/issues/386) | Developer Tools | Firebase Test Lab | Not started | Closed as not planned. Runs tests on physical and virtual devices | [testing v1](https://testing.googleapis.com/$discovery/rest?version=v1) |
| [#387](https://github.com/susumutomita/TenkaCloudSimulator/issues/387) | Developer Tools | Google Device Cloud | No separate API | Closed as not planned. No discovery document found | — |
| [#388](https://github.com/susumutomita/TenkaCloudSimulator/issues/388) | Developer Tools | Secure Source Manager | Configuration records only | Instances and repositories. [Operations and limits](gcp-catalog.md) | [securesourcemanager v1](https://securesourcemanager.googleapis.com/$discovery/rest?version=v1) |
| [#389](https://github.com/susumutomita/TenkaCloudSimulator/issues/389) | Data Analytics | BigQuery | Implemented in part | Datasets, tables, rows and a subset of GoogleSQL SELECT. [Operations and limits](gcp-bigquery.md) | — |
| [#390](https://github.com/susumutomita/TenkaCloudSimulator/issues/390) | Data Analytics | Cloud Data Fusion | Configuration records only | Instances and DNS peerings. [Operations and limits](gcp-catalog.md) | [datafusion v1](https://datafusion.googleapis.com/$discovery/rest?version=v1) |
| [#391](https://github.com/susumutomita/TenkaCloudSimulator/issues/391) | Data Analytics | Cloud Life Sciences | Retired or closed to new use | Closed as not planned. Treated as retired: Google published a guide for moving to Batch in July 2023, the documentation pages are gone and Google no longer lists the API. No end notice was found. [Batch release notes](https://docs.cloud.google.com/batch/docs/release-notes) | — |
| [#392](https://github.com/susumutomita/TenkaCloudSimulator/issues/392) | Data Analytics | Data Studio | Implemented in part | Search, trash and sharing of synthetic assets that the operator supplies. No reports are rendered. [Operations and limits](gcp-data-studio.md) | — |
| [#393](https://github.com/susumutomita/TenkaCloudSimulator/issues/393) | Data Analytics | Data Studio Pro | Part of another product | Closed as not planned. The paid edition of Data Studio | — |
| [#394](https://github.com/susumutomita/TenkaCloudSimulator/issues/394) | Data Analytics | Dataform | Configuration records only | Repositories, workspaces, release configs and workflow configs. [Operations and limits](gcp-catalog.md) | [dataform v1](https://dataform.googleapis.com/$discovery/rest?version=v1) |
| [#395](https://github.com/susumutomita/TenkaCloudSimulator/issues/395) | Data Analytics | Dataflow | Implemented in part | Runs the Word_Count template. [Operations and limits](gcp-dataflow.md) | — |
| [#396](https://github.com/susumutomita/TenkaCloudSimulator/issues/396) | Data Analytics | Dataproc Metastore | Configuration records only | Services, backups and federations. [Operations and limits](gcp-catalog.md) | [metastore v1](https://metastore.googleapis.com/$discovery/rest?version=v1) |
| [#397](https://github.com/susumutomita/TenkaCloudSimulator/issues/397) | Data Analytics | Datastream | Configuration records only | Connection profiles, private connections, routes and streams. [Operations and limits](gcp-catalog.md) | [datastream v1](https://datastream.googleapis.com/$discovery/rest?version=v1) |
| [#398](https://github.com/susumutomita/TenkaCloudSimulator/issues/398) | Data Analytics | Earth Engine | Implemented in part | Computes over GeoTIFF objects of the local Cloud Storage. [Operations and limits](gcp-earth-engine.md) | — |
| [#399](https://github.com/susumutomita/TenkaCloudSimulator/issues/399) | Data Analytics | Google Cloud Managed Service for Apache Kafka | Configuration records only | Clusters, topics and Connect clusters. No broker. [Operations and limits](gcp-catalog.md) | [managedkafka v1](https://managedkafka.googleapis.com/$discovery/rest?version=v1) |
| [#400](https://github.com/susumutomita/TenkaCloudSimulator/issues/400) | Data Analytics | Knowledge Catalog | Configuration records only | Lakes, zones, assets, entry groups, entry types, aspect types and glossaries. No entries. [Operations and limits](gcp-catalog.md) | [dataplex v1](https://dataplex.googleapis.com/$discovery/rest?version=v1) |
| [#401](https://github.com/susumutomita/TenkaCloudSimulator/issues/401) | Data Analytics | Lakehouse | Configuration records only | Catalogs, databases and tables. [Operations and limits](gcp-catalog.md) | [biglake v1](https://biglake.googleapis.com/$discovery/rest?version=v1) |
| [#402](https://github.com/susumutomita/TenkaCloudSimulator/issues/402) | Data Analytics | Looker (Google Cloud core) | Configuration records only | Instances. [Operations and limits](gcp-catalog.md) | [looker v1](https://looker.googleapis.com/$discovery/rest?version=v1) |
| [#403](https://github.com/susumutomita/TenkaCloudSimulator/issues/403) | Data Analytics | Managed Service for Apache Airflow | Configuration records only | Environments. [Operations and limits](gcp-catalog.md) | [composer v1](https://composer.googleapis.com/$discovery/rest?version=v1) |
| [#404](https://github.com/susumutomita/TenkaCloudSimulator/issues/404) | Data Analytics | Managed Service for Apache Spark | Configuration records only | Autoscaling policies and session templates. [Operations and limits](gcp-catalog.md) | [dataproc v1](https://dataproc.googleapis.com/$discovery/rest?version=v1) |

## Products without an issue

The simulator serves the operations listed for products marked "Implemented in
part" or "Configuration records only".

| Category | Product | Status | Scope or reason | Official API |
| --- | --- | --- | --- | --- |
| Data Analytics | Pub/Sub | Implemented in part | Topics, pull subscriptions, redelivery, ordering, filters, dead letters, seek and snapshots. No push, export, schema or gRPC. [Operations and limits](gcp-pubsub.md) | [pubsub v1](https://pubsub.googleapis.com/$discovery/rest?version=v1) |
| AI/ML | Anti Money Laundering AI (AML AI) | Not started | Needs a trained model that the simulator does not have | [financialservices v1](https://financialservices.googleapis.com/$discovery/rest?version=v1) (outside the pinned package) |
| AI/ML | CX Agent Studio | Not started | Agent definitions | [ces v1](https://ces.googleapis.com/$discovery/rest?version=v1) |
| AI/ML | Conversational Agents | Not started | Agents, intents and conversations | [dialogflow v3](https://dialogflow.googleapis.com/$discovery/rest?version=v3) |
| AI/ML | Flows (formerly Dialogflow CX) | Part of another product | The `agents.flows` resource of Dialogflow v3 | — |
| AI/ML | Playbooks | Part of another product | The `agents.playbooks` resource of Dialogflow v3 | — |
| AI/ML | Agent Assist | Not started | Conversation records and suggestions | [dialogflow v2](https://dialogflow.googleapis.com/$discovery/rest?version=v2) |
| AI/ML | CX Insights | Not started | Conversation analysis needs a trained model | [contactcenterinsights v1](https://contactcenterinsights.googleapis.com/$discovery/rest?version=v1) |
| AI/ML | Contact Center as a Service (CCaaS) | Not started | Only an alpha management API is public | [contactcenteraiplatform v1alpha1](https://contactcenteraiplatform.googleapis.com/$discovery/rest?version=v1alpha1) |
| AI/ML | Food Ordering AI Agent | No separate API | Its discovery document is not public and no public documentation was found | — |
| AI/ML | Automotive AI Agent | No separate API | No public definition was found | — |
| AI/ML | Automotive AI Agent API | No separate API | The terms name an API, but no public definition was found | — |
| AI/ML | Document AI | Not started | Document recognition needs a trained model | [documentai v1](https://documentai.googleapis.com/$discovery/rest?version=v1) |
| AI/ML | Talent Solution | Not started | Job postings and search | [jobs v4](https://jobs.googleapis.com/$discovery/rest?version=v4) |
| AI/ML | Translation Hub | No separate API | No discovery document was found | — |
| AI/ML | Agent Search | Not started | Data stores and search | [discoveryengine v1](https://discoveryengine.googleapis.com/$discovery/rest?version=v1) |
| AI/ML | Agent Search for Industry | Part of another product | Industry settings of Agent Search | — |
| AI/ML | AI Commerce Search | Not started | Product catalog and search | [retail v2](https://retail.googleapis.com/$discovery/rest?version=v2) |
| AI/ML | Recommendations AI | Part of another product | Predictions of the Retail API | [recommendationengine v1beta1](https://recommendationengine.googleapis.com/$discovery/rest?version=v1beta1) |
| AI/ML | Agent Search API | Part of another product | The API of Agent Search | — |
| AI/ML | Cloud Natural Language API | Not started | Needs a trained model that the simulator does not have | [language v2](https://language.googleapis.com/$discovery/rest?version=v2) |
| AI/ML | Cloud Translation API | Not started | Needs a trained model that the simulator does not have | [translate v3](https://translate.googleapis.com/$discovery/rest?version=v3) |
| AI/ML | Cloud Vision API | Not started | Needs a trained model that the simulator does not have | [vision v1](https://vision.googleapis.com/$discovery/rest?version=v1) |
| AI/ML | Speech-to-Text | Not started | Needs a trained model that the simulator does not have | [speech v1](https://speech.googleapis.com/$discovery/rest?version=v1) |
| AI/ML | Text-to-Speech | Not started | Needs a trained model that the simulator does not have | [texttospeech v1](https://texttospeech.googleapis.com/$discovery/rest?version=v1) |
| AI/ML | Timeseries Insights API | No separate API | In the terms, but no discovery document or documentation was found. No end notice was found either | — |
| AI/ML | Video Intelligence API | Not started | Needs a trained model that the simulator does not have | [videointelligence v1](https://videointelligence.googleapis.com/$discovery/rest?version=v1) |
| AI/ML | Gemini platform | Not started | Datasets, models and endpoints | [aiplatform v1](https://aiplatform.googleapis.com/$discovery/rest?version=v1) |
| AI/ML | Neural Architecture Search | Part of another product | A job type of the Gemini platform | — |
| AI/ML | Gemini for Google Cloud | Not started | Settings and assistance | [geminicloudassist v1](https://geminicloudassist.googleapis.com/$discovery/rest?version=v1) (outside the pinned package) |
| AI/ML | Gemini Code Assist | No separate API | A tool for editors. Its discovery document is not public | — |
| AI/ML | Gemini in BigQuery | Part of another product | A feature of BigQuery | — |
| AI/ML | Generative AI in Gemini platform | Part of another product | Umbrella name for the APIs below | — |
| AI/ML | Gemini platform API | Not started | Text could be generated by an Ollama that the user enables | [aiplatform v1](https://aiplatform.googleapis.com/$discovery/rest?version=v1) |
| AI/ML | Live API | Part of another product | Two-way audio and video of the Gemini platform | — |
| AI/ML | Grounding with Google Search | Part of another product | A tool of the generation API that searches the web | — |
| AI/ML | Web Grounding for business | Part of another product | A tool of the generation API that searches the web | — |
| AI/ML | Grounding with Google Maps | Part of another product | A tool of the generation API that uses Google Maps | — |
| AI/ML | Embeddings API | Part of another product | One method of the Gemini platform | — |
| AI/ML | Interactions API | Part of another product | A single entry point to Gemini models | — |
| AI/ML | Gemini Notebook for business | Part of another product | The `notebooks` resource of Discovery Engine v1alpha | — |
| AI/ML | Gemini for business | Part of another product | An assistant of Discovery Engine | — |
| AI/ML | Antigravity in Gemini for business | No separate API | No public API was found | — |
| AI/ML | CodeMender | No separate API | No discovery document was found | — |
| AI/ML | Computer Use | Part of another product | A tool of Gemini models | — |
| AI/ML | Financial Research Agent | No separate API | No public API was found | — |
| AI/ML | Firebase AI Logic | Not started | Relay and settings for Gemini in applications | [firebasevertexai v1beta](https://firebasevertexai.googleapis.com/$discovery/rest?version=v1beta) (outside the pinned package) |
| API Management | Apigee | Not started | API products, developers, keys and a gateway | [apigee v1](https://apigee.googleapis.com/$discovery/rest?version=v1) |
| API Management | Apigee Edge | Not started | A separate, older management API. [Documentation](https://docs.apigee.com/api-platform/get-started/what-apigee-edge) | — |
| API Management | API Gateway | Configuration records only | Global APIs, API configs and regional gateways. [Operations and limits](gcp-catalog.md#api-gateway) | [apigateway v1](https://apigateway.googleapis.com/$discovery/rest?version=v1) |
| API Management | Application Integration | Not started | Integration definitions and runs | [integrations v1](https://integrations.googleapis.com/$discovery/rest?version=v1) |
| API Management | Cloud Endpoints | Part of another product | Service Management configuration and a proxy that the user runs | — |
| API Management | Integration Connectors | Not started | Connects to external systems | [connectors v1](https://connectors.googleapis.com/$discovery/rest?version=v1) |
| Containers | Google Kubernetes Engine (GKE) | Not started | Cluster records. There is no Kubernetes API | [container v1](https://container.googleapis.com/$discovery/rest?version=v1) |
| Containers | GKE Config Sync | Part of another product | A feature of GKE Hub | — |
| Containers | Policy Controller | Part of another product | A feature of GKE Hub | — |
| Containers | GKE Identity Service | Part of another product | A feature of GKE Hub | — |
| Containers | Cloud Service Mesh | Part of another product | A feature of GKE Hub and Network Services | — |
| Containers | GKE Autopilot | Part of another product | An operating mode of GKE | — |
| Containers | GKE Connect Agent | Part of another product | Software used to register clusters with GKE Hub | — |
| Containers | GKE Hub | Not started | Cluster registrations | [gkehub v1](https://gkehub.googleapis.com/$discovery/rest?version=v1) |
| Multi-Cloud | BigQuery Omni | Part of another product | Locations of BigQuery | — |
| Bare Metal | Bare Metal Solution | Not started | Physical servers | [baremetalsolution v2](https://baremetalsolution.googleapis.com/$discovery/rest?version=v2) |
| Migration | BigQuery Data Transfer Service | Not started | Scheduled queries could run over the local BigQuery | [bigquerydatatransfer v1](https://bigquerydatatransfer.googleapis.com/$discovery/rest?version=v1) |
| Migration | Database Migration Service | Not started | Migration records | [datamigration v1](https://datamigration.googleapis.com/$discovery/rest?version=v1) |
| Migration | Google Distributed Cloud connected Appliance Service | No separate API | A loan of physical equipment | — |
| Migration | Google Cloud Migration Center | Not started | Asset and assessment records | [migrationcenter v1](https://migrationcenter.googleapis.com/$discovery/rest?version=v1) |
| Migration | Migrate to Virtual Machines | Not started | Migration records | [vmmigration v1](https://vmmigration.googleapis.com/$discovery/rest?version=v1) |
| Migration | Storage Transfer Service | Not started | Copies between local buckets could run | [storagetransfer v1](https://storagetransfer.googleapis.com/$discovery/rest?version=v1) |
| Migration | Transfer Appliance | No separate API | Physical equipment. Its discovery document is not public | — |
| Security | Access Transparency | Part of another product | Log entries about Google staff access, shown in Cloud Logging | — |
| Security | Assured Workloads | Not started | Folder and control records | [assuredworkloads v1](https://assuredworkloads.googleapis.com/$discovery/rest?version=v1) |
| Security | Audit Manager | Not started | Audit reports | [auditmanager v1](https://auditmanager.googleapis.com/$discovery/rest?version=v1) (outside the pinned package) |
| Security | Binary Authorization | Not started | Signatures and policies could be checked locally | [binaryauthorization v1](https://binaryauthorization.googleapis.com/$discovery/rest?version=v1); [containeranalysis v1](https://containeranalysis.googleapis.com/$discovery/rest?version=v1) |
| Security | Certificate Authority Service | Implemented in part | Root and subordinate authorities that sign certificates and revocation lists, with issuance policies and templates. Nothing is published at a URL. [Operations and limits](gcp-certificate-authority-service.md) | [privateca v1](https://privateca.googleapis.com/$discovery/rest?version=v1) |
| Security | Certificate Manager | Not started | Certificate and map records | [certificatemanager v1](https://certificatemanager.googleapis.com/$discovery/rest?version=v1) |
| Security | Cloud Asset Inventory | Not started | Local resources could be listed and searched | [cloudasset v1](https://cloudasset.googleapis.com/$discovery/rest?version=v1) |
| Security | Cloud External Key Manager (Cloud EKM) | Part of another product | The `ekmConnections` resource of Cloud KMS, for external key managers | — |
| Security | Cloud HSM | Part of another product | The `HSM` protection level of Cloud KMS | — |
| Security | Cloud Key Management Service (Cloud KMS) | Implemented in part | Software keys that encrypt, sign and make MACs, with versions, rotation and scheduled destruction. No HSM, import or external keys. [Operations and limits](gcp-kms.md) | [cloudkms v1](https://cloudkms.googleapis.com/$discovery/rest?version=v1) |
| Security | Cyber Insurance Hub | No separate API | No public definition was found | — |
| Security | Key Access Justifications (KAJ) | Part of another product | A policy field of Cloud KMS | — |
| Security | Model Armor | Not started | Templates could be stored. Decisions need a trained model | [modelarmor v1](https://modelarmor.googleapis.com/$discovery/rest?version=v1) (outside the pinned package) |
| Security | Security Command Center | Not started | Finding records | [securitycenter v1](https://securitycenter.googleapis.com/$discovery/rest?version=v1) |
| Security | Sensitive Data Protection | Not started | Rules, check digits and masking could be computed locally | [dlp v2](https://dlp.googleapis.com/$discovery/rest?version=v2) |
| Security | VPC Service Controls | Part of another product | The `servicePerimeters` resource of Access Context Manager | — |
| Security | Secret Manager | Implemented in part | Global and regional secrets with versions, aliases, expiry and delayed destruction, and Parameter Manager, which renders them. No rotation or notifications. [Operations and limits](gcp-secret-manager.md) | [secretmanager v1](https://secretmanager.googleapis.com/$discovery/rest?version=v1); [parametermanager v1](https://parametermanager.googleapis.com/$discovery/rest?version=v1) |
| Security | Web Security Scanner | Not started | Scans external sites | [websecurityscanner v1](https://websecurityscanner.googleapis.com/$discovery/rest?version=v1) |
| Identity | Access Approval | Not started | Answers requests from Google staff | [accessapproval v1](https://accessapproval.googleapis.com/$discovery/rest?version=v1) |
| Identity | Access Context Manager | Not started | Access level records | [accesscontextmanager v1](https://accesscontextmanager.googleapis.com/$discovery/rest?version=v1) |
| Identity | Chrome Enterprise Premium | Not started | Connection records | [beyondcorp v1](https://beyondcorp.googleapis.com/$discovery/rest?version=v1) |
| Identity | Cloud Identity Services | Not started | Groups and memberships | [cloudidentity v1](https://cloudidentity.googleapis.com/$discovery/rest?version=v1) |
| Identity | Firebase App Check | Not started | Tokens could be issued and checked locally | [firebaseappcheck v1](https://firebaseappcheck.googleapis.com/$discovery/rest?version=v1) |
| Identity | Firebase Authentication | Part of another product | The API of Identity Platform | — |
| Identity | Firebase Phone Number Verification (Firebase PNV) | No separate API | Needs an Android library and a mobile carrier. [Documentation](https://firebase.google.com/docs/phone-number-verification) | — |
| Identity | Identity-Aware Proxy (IAP) | Not started | Access settings | [iap v1](https://iap.googleapis.com/$discovery/rest?version=v1) |
| Identity | Identity and Access Management (IAM) | Not started | Service accounts and roles. The simulator does not evaluate Google IAM | [iam v1](https://iam.googleapis.com/$discovery/rest?version=v1) |
| Identity | Identity Platform | Not started | Sign-up, sign-in and tokens could run locally | [identitytoolkit v1](https://identitytoolkit.googleapis.com/$discovery/rest?version=v1); [identitytoolkit v2](https://identitytoolkit.googleapis.com/$discovery/rest?version=v2) |
| Identity | Managed Service for Microsoft Active Directory | Not started | Domain records | [managedidentities v1](https://managedidentities.googleapis.com/$discovery/rest?version=v1) |
| Identity | Organization Policy Service | Not started | Constraint records | [orgpolicy v2](https://orgpolicy.googleapis.com/$discovery/rest?version=v2) |
| Identity | Resource Manager | Not started | Projects and folders. The simulator has one project | [cloudresourcemanager v3](https://cloudresourcemanager.googleapis.com/$discovery/rest?version=v3) |
| Distributed Cloud | Google Distributed Cloud connected | Not started | Physical equipment. Its discovery document is not public. [Documentation](https://docs.cloud.google.com/distributed-cloud/connected/latest/docs/reference/container/rest) | — |
| Partners | Data Boundary by Partners | Not started | Control records | [cloudcontrolspartner v1](https://cloudcontrolspartner.googleapis.com/$discovery/rest?version=v1) |
| User Protection | Google Cloud Fraud Defense | Not started | Keys could be recorded. Decisions are data that Google owns | [recaptchaenterprise v1](https://recaptchaenterprise.googleapis.com/$discovery/rest?version=v1) |
| User Protection | Web Risk API | Not started | Decisions are data that Google owns | [webrisk v1](https://webrisk.googleapis.com/$discovery/rest?version=v1) |
| Serverless | Cloud Run Services | Not started | The simulator does not run containers | [run v2](https://run.googleapis.com/$discovery/rest?version=v2) |
| Serverless | Cloud Run Jobs | Not started | The simulator does not run containers | [run v2](https://run.googleapis.com/$discovery/rest?version=v2) |
| Serverless | Cloud Run functions | Implemented in part | Python 3.12 functions for HTTP requests and for events, from Cloud Storage sources, run in the built-in interpreter, without packages. [Operations and limits](gcp-functions.md) | [cloudfunctions v2](https://cloudfunctions.googleapis.com/$discovery/rest?version=v2) |
| Serverless | Cloud Functions for Firebase | Part of another product | Cloud Run functions deployed through the Firebase tools | — |
| Serverless | Cloud Scheduler | Implemented in part | Jobs with unix-cron schedules, time zones and retries, which publish to Pub/Sub or call App Engine. No HTTP target. [Operations and limits](gcp-cloud-scheduler.md) | [cloudscheduler v1](https://cloudscheduler.googleapis.com/$discovery/rest?version=v1) |
| Serverless | Cloud Tasks | Implemented in part | Queues with rates and retries, which send tasks to App Engine. No HTTP target. [Operations and limits](gcp-cloud-tasks.md) | [cloudtasks v2](https://cloudtasks.googleapis.com/$discovery/rest?version=v2) |
| Serverless | Eventarc | Implemented in part | Triggers deliver object events of the local Cloud Storage to workflows and functions. [Operations and limits](gcp-eventarc.md) | [eventarc v1](https://eventarc.googleapis.com/$discovery/rest?version=v1) |
| Serverless | Workflows | Implemented in part | Runs definitions with their steps, expressions, retries, parallel branches, waits and history. No HTTP calls, connectors or callbacks. [Operations and limits](gcp-workflows.md) | [workflows v1](https://workflows.googleapis.com/$discovery/rest?version=v1); [workflowexecutions v1](https://workflowexecutions.googleapis.com/$discovery/rest?version=v1) |
| Management | Cloud Shell | Not started | The terminal needs its own runtime | [cloudshell v1](https://cloudshell.googleapis.com/$discovery/rest?version=v1) |
| Management | Cloud Location Finder | Configuration records only | [Read and filter five regions and 16 zones](gcp-catalog.md#cloud-location-finder). No latency search | [cloudlocationfinder v1](https://cloudlocationfinder.googleapis.com/$discovery/rest?version=v1) |
| Management | Infrastructure Manager | Not started | Runs Terraform | [config v1](https://config.googleapis.com/$discovery/rest?version=v1) |
| Management | Recommender | Not started | Recommendations are data that Google owns | [recommender v1](https://recommender.googleapis.com/$discovery/rest?version=v1) |
| Management | Service Infrastructure | Part of another product | Umbrella name for the four APIs below | — |
| Management | Service Management API | Not started | Service configuration versions | [servicemanagement v1](https://servicemanagement.googleapis.com/$discovery/rest?version=v1) |
| Management | Service Consumer Management API | Not started | Quotas for each consumer | [serviceconsumermanagement v1](https://serviceconsumermanagement.googleapis.com/$discovery/rest?version=v1) |
| Management | Service Control API | Not started | Admission and metering | [servicecontrol v2](https://servicecontrol.googleapis.com/$discovery/rest?version=v2) |
| Management | Service Usage API | Not started | Records of enabled APIs | [serviceusage v1](https://serviceusage.googleapis.com/$discovery/rest?version=v1) |
| Healthcare | Cloud Healthcare API | Not started | FHIR, HL7v2 and DICOM stores | [healthcare v1](https://healthcare.googleapis.com/$discovery/rest?version=v1) |
| Healthcare | Healthcare Data Engine (HDE) | No separate API | No discovery document was found | — |
| Media | Live Stream API | Not started | Needs live video encoding | [livestream v1](https://livestream.googleapis.com/$discovery/rest?version=v1) (outside the pinned package) |
| Media | Transcoder API | Not started | Needs a video encoder | [transcoder v1](https://transcoder.googleapis.com/$discovery/rest?version=v1) |
| Media | Video Stitcher API | Not started | Its discovery document is not public. [Documentation](https://docs.cloud.google.com/video-stitcher/docs/reference/rest) | — |
| Other | Cloud TPU | Not started | There is no TPU | [tpu v2](https://tpu.googleapis.com/$discovery/rest?version=v2) |
| Other | Pub/Sub Lite | Retired or closed to new use | Closed to new customers since 2024-09-24. Ends on 2027-01-31. [Documentation](https://docs.cloud.google.com/pubsub/lite/docs) | [pubsublite v1](https://pubsublite.googleapis.com/$discovery/rest?version=v1) |
