# Cloud Storage provider console

The simulator uses a dedicated Google Cloud shell for its bounded Cloud Storage
workflow. It supports saved bucket metadata, object operations, and the local
project-owner policy described below. The validation notes distinguish the
Objects workflow from the newer Configuration tab; neither establishes current
Google Cloud console pixel parity.

No Google account was signed into and no real cloud resource was created. The
React/CSS implementation is independent source; Kumo is architectural reference
only, with no copied upstream service code or new dependencies.

## Telecom Network Automation

Start with `--enable-telco-automation` and open **Services → Telecom Network Automation** as the project owner. Import a local example, edit its file and propose the draft. Approval saves a revision that you can open after later edits. [Blueprint workflow and limits](gcp-telco-automation.md)

## License Manager

An enrolled project exposes **License Manager** to its configured owner. Select a location to create a configuration or edit the current and next month’s license counts. The console confirms each operation against the native API. [Supported regional configuration workflow](gcp-license-manager.md)

## Cloud Storage for Firebase

A project registered with `--enable-firebase-storage` exposes **Cloud Storage for Firebase** to its owner. Choose an existing bucket and select **Link bucket**, or select **Unlink** on a linked one. The page reads the links and the buckets again after every change. [Bucket links and limits](gcp-firebase-storage.md)

## Trace explorer

The **Trace** service opens the project owner’s Trace explorer. Set a time range to list saved traces, open a trace ID to inspect its span observations, and use the page controls for longer results. [Cloud Trace v1 operations and limits](gcp-trace.md)

The **Profiler** service lists the project owner’s collected profiles, newest start time first, with their type, service, start time and size. It draws no flame graph. [Cloud Profiler v2 methods and limits](gcp-profiler.md)

The project owner can open **Error Reporting → Error groups**, select a reporting period and inspect the individual events in each group. Saving a resolution status updates the native API record. [Reporting and source logs](gcp-error-reporting.md)

## Batch

The project owner can open **Batch → Jobs**, select a location, create a job from a Python script and read its tasks, exit codes and events. Jobs can be cancelled and deleted. [Batch operations and limits](gcp-batch.md)

## Cloud SQL

The project owner can open **Cloud SQL → Instances**, create an instance, add and delete its databases and users, and read its operations. Without a database server, instances stay `PENDING_CREATE`. [Cloud SQL operations and limits](gcp-cloudsql.md)

## Managed Lustre

The project owner can open **Service catalog → Google Cloud Managed Lustre → instances**, select a zone and create, inspect and delete instances. Without a file system, instances stay `CREATING`, and the page says so after a create. The network must exist in Compute Engine first. [Managed Lustre operations and limits](gcp-catalog.md#managed-lustre)

## BigQuery

The project owner can open **BigQuery**, run a GoogleSQL `SELECT` query in the editor, and browse datasets, table schemas and rows. [BigQuery operations and limits](gcp-bigquery.md)

## Bigtable

The project owner can open **Bigtable → Instances**, create an instance and its tables, write a cell, and read rows by a key prefix. No node runs, and the gRPC client libraries do not connect. [Bigtable operations and limits](gcp-bigtable.md)

## Media CDN

The project owner can open **Media CDN**, create services, origins and keysets, read the routes of a service, and send a request through its local path to see the route, the origin and the cache result. [Media CDN operations and limits](gcp-media-cdn.md)

## Dataflow

The project owner can open **Dataflow**, launch a job of the template Word_Count over Cloud Storage objects, follow its messages and metrics, and cancel it. [Dataflow operations and limits](gcp-dataflow.md)

## Pub/Sub, Cloud Tasks and Cloud Scheduler

The project owner can open **Pub/Sub** to create topics and subscriptions, publish a message, pull and acknowledge; **Cloud Tasks** to create, pause, resume and purge queues, add a task for App Engine and read its last response; and **Cloud Scheduler** to create a job for Pub/Sub or App Engine, run, pause and resume it, and read the status of its last run. The pages show the common settings; the API has the others. [Pub/Sub](gcp-pubsub.md), [Cloud Tasks](gcp-cloud-tasks.md) and [Cloud Scheduler](gcp-cloud-scheduler.md) operations and limits

## Earth Engine

The project owner can open **Earth Engine**, create folders, import a GeoTIFF object as an image, and read the values and statistics of a region of a band or of a normalized difference. There is no map and no public data catalog. [Earth Engine operations and limits](gcp-earth-engine.md)

## Check eleven services in two teams

`test/e2e/gcp_services_browser.py` runs Batch, Managed Lustre, Cloud Storage for Firebase, Bigtable, Cloud SQL, Media CDN, Private Service Connect, Profiler, BigQuery, Dataflow and Earth Engine in two simulator processes with their own database, token and project. CI starts it only in a manual run, with the other scripts of `test/e2e/service_scripts.py`. A pull request does not run it.

```sh
SIMULATOR_BINARY=dist/tenkacloud-simulator CHROMIUM_EXECUTABLE=/path/to/chromium AXE_SCRIPT=/path/to/axe.min.js \
  python test/e2e/gcp_services_browser.py          # or some of them: batch bigquery
```

For each service, one team creates a resource with google-api-python-client, or with plain HTTP where version 2.199.0 has no method. The check then expects that:

- another identity, and a request that names another project, get `403` with the missing permission;
- malformed, conflicting, unknown and unsupported requests change nothing. Cloud Storage for Firebase has no conflict, because a second link of a bucket keeps the first;
- the resource is used for real, for example by a job, a query, a row read, a request through the CDN or a computation over pixels, or its operation waits where the simulator has no server;
- the page works at 1440 px and 390 px with the keyboard alone, its lists included, does not scroll sideways and passes the axe rules for WCAG 2.1 A and AA. At 390 px it also shows an error and, if it can delete, deletes the resource. The error is a refusal of the simulator. Only Profiler, whose page has nothing to refuse, shows a lost connection instead;
- a second location of Batch, Dataflow, Managed Lustre and Private Service Connect does not have the resource, and the API and the page of the other team show nothing;
- a restart keeps everything. A Batch job and a Dataflow job that have not ended in the database of the stopped process end after the start;
- after the deletion the database holds only finished operations, jobs and profiles that the APIs keep.

Not checked: the screens of the real Google Cloud console, which need an account, and every method that a service serves. `test/e2e/gcp_earth_engine_sdk.py` checks Earth Engine with its own Python client.

## Shell, language and integration

```jsx
import GCPConsoleShell from './gcp-console-shell.jsx';
import GCPStorageView from './gcp-storage.jsx';

<GCPConsoleShell controls={neutralControls}>
  <GCPStorageView key={'gcp:' + exerciseIdentity + ':' + project}
    request={providerRequest} project={project} />
</GCPConsoleShell>
```

The shell default export accepts `{children, controls}`. The integration owner
supplies neutral provider/service/language/local-session controls; the Google
shell owns its Cloud Storage resource rail, configured project display and local
breadcrumbs. AWS Cloudscape AppLayout must wrap AWS only, never this provider.
The project is read-only host configuration, not a project selector, provisioner
or source of authorization. No unsupported Google service is advertised as an
operational destination. The mobile rail can be expanded with its labelled
navigation button; the table has its own bounded scrolling region.

`useLocale` from `./i18n.jsx` supplies English/Japanese presentation. English is
the default; an explicit Japanese preference is stored by the shared language
owner. Language is not part of component keys, request/effect dependencies or
project/identity authority. Switching language must preserve the form draft,
selected file, creation step and current resource. Resource names, API enum
values, generation identifiers and server error messages/codes are not translated.
Success notices retain a canonical kind and exact resource name and are translated
at render time, including notices completed after a language change. Only typed
internal validation errors use the fixed presentation dictionary; a matching
server error string remains opaque. Names are never parsed to infer notice kinds.

`request(path, options)` retains the existing same-origin authenticated host
transport and returns a raw Fetch `Response`. It must reject non-2xx replies,
handle401 through the host's login flow and accept AbortSignal, ArrayBuffer and
Content-Type. No AWS identity/region/service headers, Google credentials, Actor
or token are created by this UI. Caller remount on exercise-identity/project
change and backend checks on every operation remain required. Locale changes
must not remount the view or mint a session.

Root owns navigation composition, generated assets, authentication, shared locale,
licenses and final acceptance. The Google slice owns only its view, shell and
scoped CSS; no remote fonts, logos or runtime cloud calls are added.

## Buckets and five-step creation

Open **Cloud Storage → Buckets → Create bucket**. The form has these stages:

1. **Get started**: enter the bucket name. The server remains authoritative for
   reserved names and uniqueness within the local environment.
2. **Choose where to store your data**: choose the supported Region or
   Multi-region location type and one supported location value. This saves
   metadata only; no geographic replication or dual-region behavior occurs.
3. **Choose how to store your data**: Standard is fixed. Autoclass, other storage
   classes, hierarchical namespaces and caches are unavailable.
4. **Choose how to control access to objects**: explains the configured local
   project-owner policy. Google IAM, ACL, public access and IP filtering settings
   cannot be configured here.
5. **Choose how to protect object data**: explains unsupported soft delete,
   retention, Object Versioning, encryption options and recovery, then shows the
   name/location/Standard summary. Deletion is immediate locally.

Use **Continue** four times, then **Create**. Back preserves entered settings;
Cancel submits no write. The final Create sends the existing bounded bucket
POST, with no invented access-control or data-protection settings. The local
namespace, metadata-only location and immediate deletion differ from Google
Cloud defaults; the form explicitly describes these limits.

Lists retain native maxResults100 and opaque nextPageToken with Previous/Next
navigation. This is live pagination, not a snapshot or a global-search promise.

## Bucket configuration

Click a bucket name to open **Bucket details**. **Objects** opens by default.
Select **Configuration** to view the saved bucket name, location, default
storage class (Standard), project number, metageneration, and created and
updated timestamps. **Refresh configuration** reads these values again.
Opening a bucket or moving keyboard focus between tabs does not read its
configuration; activating that tab does.

The tab uses the existing native [buckets.get](https://docs.cloud.google.com/storage/docs/json_api/v1/buckets/get)
request. It shows metadata only after the reply matches the selected bucket
name and project number. A failed read does not display metadata from an
earlier selection. The location is saved metadata, not proof of geographic
replication. The tab cannot change storage, replication, IAM, retention,
or other bucket settings.

## Objects, live details and deletion

In **Bucket details → Objects**, select **Upload → Upload files**, choose one
UTF-8 text file of at most 1 MiB and review its editable exact
object name. Slash, percent and Unicode remain name content. The create-only
media upload sends `ifGenerationMatch=0`, so an existing object is not silently
overwritten. File validation occurs before upload; Cancel performs no write.

Click an object name to open **Object details**. The view performs a real native
metadata GET with `ifGenerationMatch` from the selected list row and displays the
returned name, bucket, size, content type, generation and timestamps when present.
A changed generation or failed request does not become a fabricated successful
detail response. Metadata editing, prior generations and access grants are
unavailable. **Back to objects** returns to the list.

Downloads use the actual authenticated `alt=media` response with the selected
generation precondition. The UI creates a temporary download URL and revokes it
after dispatch; object HTML is never rendered in-page. Actual browser/CSP
behavior still needs the integrated acceptance below.

Deleting an object requires its exact name and sends the selected generation;
a stale generation must fail rather than delete changed data. A successful
object deletion clears its old detail view. Bucket deletion also requires the
exact name; the backend must refuse a nonempty bucket without cascading its
objects. Only successful server replies produce success notices. Loading,
empty, denied and other failure states remain distinct; failed actions retain
input for correction.403 is explained as an exercise-authorization refusal.

## Native request contract and limits

Same-origin prefixes remain:

- `/_simulator/providers/gcp/storage/v1`: bucket list/create/get/delete and object
  list/get/delete.
- `/_simulator/providers/gcp/upload/storage/v1`: object media POST.

Existing request sites retain their methods, paths, bodies, pagination and
preconditions. Object details and Bucket configuration use the existing object
and bucket metadata APIs. Bucket configuration sends only
`GET /_simulator/providers/gcp/storage/v1/b/BUCKET` on the existing same-origin
transport, with no request body, parameter expansion, or authorization changes.
Object names are encoded once with encodeURIComponent as one whole path segment;
project/query fields use URLSearchParams. Do not clean, decode twice or reinterpret
encoded object slashes as JSON API subresource separators. Abort/revision guards
reject old callbacks after navigation, unmount or authority changes.

Backend ceilings remain authoritative; see [Cloud Storage API scope](gcp-storage.md).
There is no Google IAM/OAuth, project provisioning, billing, Cloud Shell, public
sharing, resumable upload, signed URL, retention or version-history UI. Neither
visible labels nor source presence establish complete Google Cloud support.

## Reference observations and visual gap

Public primary **text** was reviewed2026-11-05:

- [Create a bucket](https://docs.cloud.google.com/storage/docs/creating-buckets)
  documents the five sections, Continue sequence and final Create. The real
  service supports substantially more options than this bounded form.
- [Upload objects](https://docs.cloud.google.com/storage/docs/uploading-objects)
  documents bucket selection, Objects and Upload → Upload files.
- [Get bucket metadata](https://docs.cloud.google.com/storage/docs/getting-bucket-metadata)
  documents the Configuration tab. The simulator shows only the local metadata
  listed above.
- [List buckets](https://docs.cloud.google.com/storage/docs/listing-buckets)
  documents project-scoped lists.
- [View object metadata](https://docs.cloud.google.com/storage/docs/viewing-editing-metadata)
  documents Bucket details/Objects → object name → Object details.
- [Discover object storage](https://docs.cloud.google.com/storage/docs/discover-object-storage-console)
  documents the project/bucket/object workflow.

The public console endpoint redirected to Google sign-in; the authentication
wall was not crossed. Four public reference-image retrieval attempts failed
with proxy `Tunnel connection failed:403 Forbidden`; none was retried through
another route and none of those image pixels was inspected. The exact stopped
targets are recorded here to prevent accidental retries:

- `https://storage.googleapis.com/gweb-cloudblog-publish/images/Figure_2_Bucket_Detail.max-1100x1100.jpg`
- `https://codelabs.developers.google.com/static/codelabs/image-classification-bqml/img/a6f6b26cffb53ae0.png`
- `https://codelabs.developers.google.com/static/codelabs/image-classification-bqml/img/1280366a42b7bdf6.png`
- `https://codelabs.developers.google.com/static/codelabs/image-classification-bqml/img/2629ff3eda214946.png`

A current local Simulator screenshot was inspected separately. It is evidence
of the previous AWS-shaped outer shell and duplicated breadcrumbs, not an image
of Google Cloud. This implementation follows documented information architecture;
authenticated current-screen and pixel-parity verification remain unperformed.

## Validation and remaining acceptance

Earlier Objects revision: esbuild syntax transforms for the two JSX
modules and scoped CSS, with zero warnings;11 isolated presentation checks,
including one structured notice rendered in both languages, exact resource names,
opaque native errors and absence of disconnected tab roles. A readable source
comparison confirms the five preexisting request sites/seven flows retain their
native request options and key guards, and identifies the additional metadata GET.
These checks do not execute React in a browser or prove native compatibility.

Focused Objects acceptance passed against the actual embedded CLI at
PC1440/mobile390: all five create stages; upload; stale-generation metadata412
and fresh conditional200 details; exact native metadata/download bytes; confirmed
object and empty-bucket deletion; two-process/DB/token isolation; reader403 and
cross-token/cookie401; language changes during drafts and an in-flight actual
create without replay; current-locale notices; keyboard focus/search cursor keys;
12 language and22 cross-provider audit states with zero axe violations, external
requests or page errors. Reports are `reports/console-language.json` and
`reports/crossprovider-console.json`. This is native HTTP/browser evidence,
not official Google SDK or real-cloud comparison. It does not cover the new
Configuration tab.

Configuration has a focused Node test for the current local request and response
contract, plus a mounted DOM fixture for opening, refreshing and retiring the
tab. Its scoped native check uses the actual Cloud Storage handler and SQLite
on loopback with test-only authentication, not the compiled standalone console
or a Chromium layout check.

Full before-commit/E2E/audit/formal/coverage and exact-HEAD hosted CI remain
required for the final integration commit. Official SDK execution, complete
restart/edge-case compatibility and authenticated current-screen pixel parity
are separate claims and are not established by these focused browser results.
