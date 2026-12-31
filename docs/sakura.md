# Sakura IaaS configuration metadata

Sakura is **disabled by default**. This optional provider implements local IaaS
API 1.1 configuration records: disks, servers, and the
[network and shared resources](#network-and-shared-resources) beside them. It does
not allocate storage, create VMs, boot an OS, move packets, provide SSH/block I/O,
or report physical `Availability`. The Disk reference covers five Disk operations and
`GET /server`. The [network console](#network-console) has a separate Scalar
reference. The local views follow public documentation. We have not compared
them with an authenticated Sakura console.
The same opt-in enables [Object Storage](sakura-object-storage.md) with its
[management console](sakura-object-storage.md#local-console) and S3-compatible API and the configuration API and [console for AppRun](sakura-apprun.md#local-console). AWS
CreateBucket is not Sakura Object Storage.

## Explicit startup

Build the normal binary with `make build`, then select all four trusted scope
values and dedicated team files:

```sh
./dist/tenkacloud-simulator --listen=127.0.0.1:4566 \
  --state=./sakura-team-a.db --token-file=./sakura-team-a.token \
  --enable-sakura-disks --sakura-environment=team-a \
  --sakura-project=practice --sakura-zone=is1a --sakura-owner=learner
```

The CLI validates scope before opening a listener or creating DB/token files.
Missing scope, scope flags without enablement, and `--unsafe-no-auth` with Sakura
are rejected. Existing default commands continue to start AWS/GCP/Azure only.
The token is a simulator-generated local operator credential, not a Sakura key.
Use the existing authenticated participant issuance flow for identity `learner`.

Hosts must allocate **separate processes, DBs and token authorities per team**, and
choose distinct trusted environments. A DB permanently binds environment,
project, zone and owner; a different configured tuple is refused, including after
restart. Identical tuples pointed at the same DB cannot distinguish separate
host token authorities; this is not a DB lease or an additional tenancy boundary.
Do not share the operator token with participants or put it in logs/Git.

## Native HTTP contract

The mounted endpoint in this example is:

`/_simulator/providers/sakura/cloud/zone/is1a/api/cloud/1.1/disk`

| Operation | Method and suffix | Local behavior |
|---|---|---|
| List | `GET /disk` | `From`, `Count`, `Total`, `Disks`; count omitted/0 means the remaining rows up to100 |
| Create | `POST /disk` | `Disk` metadata saved atomically, HTTP201 and a fresh decimal-string ID |
| Read | `GET /disk/{id}` | Exact saved metadata, HTTP404 if absent |
| Update | `PUT /disk/{id}` | Name/description update, omitted values preserved, empty description clears |
| Delete | `DELETE /disk/{id}` | Remove the actual owned local row; retired numeric IDs are never reused |

List parameters use a single JSON query object, raw or once URL-encoded, for
example `?%7B%22From%22%3A0%2C%22Count%22%3A1%7D`. Form query strings are rejected.
See [Search](#search) for `Filter`, `Sort`, `Include` and `Exclude`. IDs and syntax
are validated rather than normalized.
A minimal create body is:

```json
{"Disk":{"Name":"practice","Plan":{"ID":4},"SizeMB":20480}}
```

The host authenticates the opaque simulator token. The factory reads the typed
`provider.Actor` context and compares **ExerciseIdentity** with the configured
owner; neither operator credentials nor caller headers bypass that check. Missing
or wrong actors are HTTP403. The fixed public Basic marker
`TCSIMSAKURA:dummy-local-only` is a protocol marker, **not authorization**;
missing/wrong markers after a valid actor are HTTP401. Real Sakura credentials
are neither needed nor accepted as that marker. Trusted `server.NewWithProviders`
embedding still requires `server.NewAccess`; embedding alone does not create an
owner actor. Raw environment/project/zone headers cannot retarget this provider.

Malformed/ambiguous input is HTTP400, an unknown or unsupported option is501,
a missing resource/wrong URL zone is404, quota exhaustion is406, and saved-scope,
corruption or storage faults are sanitized500. These bounded local errors are not
claimed to match every real-service error. Duplicate/case-conflicting JSON fields,
unsupported options and failed writes leave the saved resource/allocator frame
unchanged. Private generations and fixed ownership fields are not returned.

Limits are100 active disks, exactly20480 logical MB, Plan ID4 and virtio only;
local names are1–64 Unicode runes and descriptions0–512, without control
characters. Requests are limited to64KiB and queries to8KiB. No huge backing file
is created. Neutral empty KMS/placement markers do not implement those features; see
the exact [community SDK no-icon subset](sakura-sdk-compatibility.md). KMS, disk
copies, archives and resize remain unsupported.

These are deliberate local deviations from the broader public API. The primary
Disk reference includes other plans, optional source/copy and server-related
fields, Availability, and an update example containing Description null. This
local slice requires Plan4/SizeMB20480 for empty metadata creation, rejects null
descriptions, and omits physical/readiness fields. No live-cloud differential
comparison is implied by using the same endpoint names.

## Network console

Sign in as the configured owner and choose **Sakura Cloud → Network**. The
console uses the same fixed zone and SQLite records as the native API.

1. Choose **Bridge** under **Resource type** and create a bridge. Create a
   **Switch** and select the bridge on the switch's detail page.
2. Create a **Packet filter**. Add rules in evaluation order. The simulator
   stores the order without applying any rules to traffic. If another editor
   changed the rules, use **Refresh** to review their changes before editing.
3. Choose **Interface** and enter an existing local server ID. To obtain one,
   send `POST /server` to the local IaaS API with
   `{"Server":{"Name":"web","ServerPlan":{"CPU":2,"MemoryMB":4096}}}`
   and use `Server.ID` from the response. The optional read-only server
   console can stay disabled. **User IP address** is a note.
   Connect the interface to the switch and the packet filter. Only the first
   interface on a server can use the shared segment instead of a switch.
4. Disconnect the interface and the bridge before deleting the switch.
   Confirm each deletion by entering the resource ID. Refresh reads the
   current configuration without repeating a write.

**API reference** opens `/_simulator/docs/sakura-network.html`. It documents the
console fields for 20 list, create, get, update and delete operations, plus
seven connection operations. Sign in directly as the owner. The reference
uses the browser session and cannot inherit a different identity chosen in
the console's account menu. **Test Request → Send Request** adds the public
Basic marker. Writes affect the same exercise state.
The network view excludes notes, icons, SSH keys and advanced switch settings.
The native API supports additional fields and paths listed below.

See Sakura's [switch](https://manual.sakura.ad.jp/cloud/network/switch/router-switch.html),
[NIC](https://manual.sakura.ad.jp/cloud/server/nic.html) and
[packet filter](https://manual.sakura.ad.jp/cloud/network/packet-filter-instruction.html)
instructions and the [Interface API](https://manual.sakura.ad.jp/cloud-api/1.1/interface/).

## Regions, zones and plans

With Sakura enabled, `sakuraDirectory` in `/_simulator/v1/capabilities` lists
the following read-only operations. Append the path to the returned endpoint
for the zone chosen at startup. On a simulator started with `--sakura-zone=is1a`,
a request for `/zone/21001` at that endpoint reads the record for `tk1a`.
The request does not change the configured zone. Moving the request itself to
`/cloud/zone/tk1a/...` returns 404.

| List | Detail | Local records |
| --- | --- | --- |
| `GET /region` | `GET /region/{id}` | Tokyo (210) and Ishikari (310) |
| `GET /zone` | `GET /zone/{id}` | Tokyo `tk1a` and `tk1b`, Ishikari `is1a`, `is1b` and `is1c`, and the sandbox `tk1v`. Each row includes its region. |
| `GET /product/disk` | `GET /product/disk/{id}` | SSD plan 4, 20480 MB. Use its ID as `Plan.ID` and the size as `SizeMB` when creating a disk. |
| `GET /product/server` | `GET /product/server/{id}` | One local plan with lookup ID 1. Supply `CPU` 2, `MemoryMB` 4096 and `Commitment` `standard` in `ServerPlan` when creating a server. Creation requires the plan fields. The lookup ID is only used for reads. |

The lists share [IaaS search](#search). For example, `GET /zone` with the
JSON query `{"Filter":{"Region.ID":"310"},"Sort":["Name"]}` returns the three
Ishikari zones. A detail request accepts a positive decimal ID with no query.
Malformed IDs return 400, missing entries return 404, and writes to the listed
paths return 405. Other product families return 501.

These records describe the [facility](https://manual.sakura.ad.jp/cloud-api/1.1/facility/)
and [product](https://manual.sakura.ad.jp/cloud-api/1.1/product/) routes.
Zone names and IDs follow the [pinned SDK](sakura-sdk-compatibility.md).
The plans describe the local create operations only. No availability, pricing,
name servers, VNC or FTP addresses are returned. Reads require the same owner
and marker as other IaaS requests and do not allocate an ID or write to SQLite.

## Network and shared resources

These records use the same mount, owner check, Basic marker, error envelope and
database as disks and servers. The paths below follow
`/_simulator/providers/sakura/cloud/zone/is1a/api/cloud/1.1`.

| Resource | Paths beside list, create, read, update and delete | Local limit |
|---|---|---|
| `/switch` | `PUT /switch/{id}/to/bridge/{bridge}`, `DELETE /switch/{id}/to/bridge`, `GET /switch/{id}/server` | 20 |
| `/interface` | `PUT /interface/{id}/to/switch/{switch}`, `PUT …/to/switch/shared`, `DELETE …/to/switch`, `PUT …/to/packetfilter/{filter}`, `DELETE …/to/packetfilter` | 1000, and 10 for each server |
| `/packetfilter` | | 100, and 30 rules for each |
| `/bridge` | | 4 |
| `/note` | | 100, and 10000 characters for each |
| `/icon` | `GET /icon/{id}?{"Size":"small"}` (`medium`, `large`) answers a PNG of 16, 32 or 64 pixels | 100, PNG or JPEG up to 1024 x 1024 pixels in a 64 KiB request, a JPEG with at most 20 scans |
| `/sshkey` | | 200 |
| `/disk` | `PUT /disk/{id}/to/server/{server}`, `DELETE /disk/{id}/to/server` | 3 disks for each server |
| `/server` | `GET /server/{id}/interface`; `ConnectedSwitches` or `InterfaceNum` at creation; `WithDisk` at deletion | 100, with 2 CPUs and 4096 MB only |

The limits for switches, bridges, SSH keys, interfaces and disks for each server,
and rules are the documented quotas. The others are choices of the simulator. Tags
(at most 10, of 1 to 64 characters) and an `Icon` work on servers, disks, switches
and notes; an icon has tags too.

**Nothing here moves a packet.** A switch, an interface and a packet filter are saved
configuration. No filter rule is applied, a server never runs, and
`UserIPAddress` is a note, as in the real service. Power, console, traffic and
monitoring operations are refused. No global address is given to an interface on the
shared segment: its `IPAddress` and `Subnet` are null.

- An interface belongs to the server that it was created with. The API has no move:
  `POST /interface` with `Server.ID` adds one, and `DELETE /interface/{id}` removes it.
- Only the first interface of a server connects to the shared segment. A connected
  interface must be disconnected before it is connected elsewhere (HTTP409).
- A resource in use is not deleted (HTTP409): a switch with an interface or a
  bridge, a packet filter on an interface, a bridge with a switch, an icon on any
  resource, and a disk on a server. A bridge holds one switch, because this provider
  has one zone.
- An icon image is decoded when it is created. A damaged image is refused (HTTP400),
  and only the three documented sizes are kept.
- Deleting a server deletes its interfaces and disconnects its disks. `WithDisk`
  also deletes the named disks, which must be connected to that server.
- A packet filter update with an `OriginalExpressionHash` that is no longer current
  is refused (HTTP409), so two editors cannot overwrite each other.
- `ID`, `MACAddress`, the expression hash and the ID `100000000000` of the shared
  segment are local values. The SDK disconnects an interface only when its switch has
  an ID, so the shared segment has one. No ID or MAC address is used again after a
  deletion.

### Search

Every list accepts `From`, `Count`, `Sort`, `Filter`, `Include` and `Exclude`. The query
is one JSON object, sent literally or percent-encoded, also as a browser encodes it.
Without `Count`, or with 0, a list answers all the rows. In `Filter`, all keys must
match. A text matches a part of the value and spaces separate parts that must all match;
an array matches any of its values exactly; `Tags.Name` with `[["a","b"]]` asks for both
tags. The operators `<`, `<=`, `>` and `>=` after a key compare times and numbers.
`Filter` and `Sort` accept the keys that the resource answers, such as `Name` or
`Switch.Name`, but not `Index`; an unknown key at any level is HTTP400, never an empty result. The
documented `ServerPlan.ID` is accepted but selects no server, because this provider
gives its plan no ID. A search has at most 100 terms (HTTP400): the words and values in
`Filter`, the keys in `Sort`, and the names and asterisks in `Include` and `Exclude`.
This limit is a choice of the simulator. The local rows of the new resources also have
the documented `Index`.

### Not implemented

Archives and ISO images need disk contents and an FTPS upload, which this provider
does not have. Routers, global addresses, appliances, other plan families, tag
lists, disk copies and edits, and SSH key generation are refused with an error, HTTP501
for a documented resource that is missing here.

References: [switch](https://manual.sakura.ad.jp/cloud-api/1.1/switch/),
[interface and packet filter](https://manual.sakura.ad.jp/cloud-api/1.1/interface/),
[bridge](https://manual.sakura.ad.jp/cloud-api/1.1/bridge/),
[note](https://manual.sakura.ad.jp/cloud-api/1.1/note/),
[icon](https://manual.sakura.ad.jp/cloud-api/1.1/icon/),
[SSH key](https://manual.sakura.ad.jp/cloud-api/1.1/sshkey/) and
[quotas](https://manual.sakura.ad.jp/cloud/payment/resource-limit.html).

## API reference examples

The **Sakura Cloud → Sakura Disk configuration** group exposes exactly five
native operations on the collection and ID paths. The OpenAPI 3.1 schemas contain
configuration metadata and local error envelopes; they do not advertise VM or
storage readiness. The group also explains default-disabled availability.

Sign into the local reference first, or supply the host-issued
`X-Simulator-Token`. For its Basic Auth fields use only public username
`TCSIMSAKURA` and password `dummy-local-only`. This Basic marker is not host
authentication, owner authorization, real Sakura IAM or a place for cloud keys.
An operator must select the configured exercise identity; a participant stays
bound to its own identity. Examples containing `is1a` or Disk ID`1` are static:
use the configured zone and the IDs returned by actual Create/List requests.

The standard OpenAPI query builder cannot encode the unnamed JSON query syntax.
List without a query works; for paging, manually append the once-encoded JSON
suffix shown above. The reference deliberately does not invent `?From=…&Count=…`
parameters. GET/DELETE require no body and do not accept extra query fields.
The structural schemas cannot express every lexical JSON/UTF8/duplicate-member
rule enforced by the native parser; their descriptions retain those limits.
Host401 JSON, participant-selection403 text, and disabled-provider404 text differ
from the enabled leaf's local JSON error envelope. Those distinctions are kept
rather than presenting an AWS/S3 fallback or a fabricated common error.

Reference schemas/examples have static regression checks. Served Scalar Send,
actual SDK effects, private host token/session behavior and full runtime gates
remain separate acceptance evidence; selecting a static example is not a request
and does not demonstrate a saved resource.

## Verification scope

Before this main integration, the owned source checkpoints exercised21 Disk
normal/race tests; factory6 and flags4; server3 and CLI2; an actual native HTTP
probe over two standalone processes with27 request/response pairs; and the pinned
community SDK over two standalone endpoints with9 SDK plus4 native requests per
endpoint. SDK cleanup and peer preservation were checked against actual SQLite.
Those historical receipts are not a current-main global gate pass.

The native two-CLI probe is now a mandatory Conformance wrapper. The pinned community SDK
fixture is checked in as an isolated development module outside runtime
dependencies. The dedicated `Sakura SDK acceptance` workflow runs on a pull
request or main push that changes `internal/sakura/**`,
`internal/server/sakura_provider.go`, `cmd/simulator/sakura_flags.go`,
`test/sdk/sakura/**`, `test/e2e/sakura_cli.py`, `test/e2e/sakura_sdk.py`,
`test/e2e/test_sakura_sdk.py` or the workflow file, and on a manual run. Its
`Pinned Sakura SDK against two standalone CLIs` job fails when SDK acceptance
fails; repository branch-protection requirements are managed separately. It verifies the real serializer and
response decoder through a terminal loopback-only middleware, not stock SDK
credentials, default endpoint rewriting, retries, waiters or real-cloud behavior.
The initial real SDK501 for its no-icon default was preserved before the narrow
compatibility fix. No console materials or real cloud resources were used.

The current registry has44 baselines and347 controls (391 executions), preserving
main40/295. SakuraDiskMetadata/SakuraDiskAdmission add22 controls,
SakuraStartupAdmission adds13 and SakuraDisksViewEpoch adds17. All four scoped
baselines and52 controls passed separately; the full integrated391 cases remain
pending. Historical282-case source registrations are not current-revision proof.
The UI model retains14 properties and the original15 faults; two targeted
publication controls supplement the broad read-guard faults. Its first wrong
expected invariant is retained, then all17 named controls produced real traces.
Metadata models abstract atomic resource/allocator/binding/peer frames. Admission
models validated common Actor mapping, fixed configured realm, dummy-marker and
request/lookup ordering. The Startup model separately checks abstract parsed presence/validity, explicit
opt-in/authenticated-mode admission before effects, and the successful optional
construction/registration sequence. Its initial TLC baseline stopped with an
enumeration error before states; the same324-input finite domain was rewritten
as explicit membership. Corrected source passed independent SANY, baseline and
all13 named controls; integrated391-case execution is still required. The models do
not prove private context keys, host token cryptography, concrete Go flag/regex/
UTF8 parsing, exact JSON neutral markers, full Registry composition, later startup
failures or cleanup, constructor atomicity, SQLite/locking/crashes, DB leases,
VM/storage reality, actual100 quota or Go refinement. Native tests separately cover those implemented boundaries;
unimplemented behavior does not become supported through a model registration.

Public primary API references: [Disk API1.1](https://manual.sakura.ad.jp/cloud-api/1.1/disk/)
and [documented startup-script tuple](https://manual.sakura.ad.jp/cloud/startup-script/about.html).
The compatibility client is the Apache-2.0 community
[`sacloud-sdk-go` pinned source](https://github.com/sacloud/sacloud-sdk-go/tree/d8e98d8762e049e3ffd40bc70667cf9ad20029c0),
not an official-service compatibility certification or a runtime engine.

## Local Disk console

After the provider is explicitly enabled, sign in with a host-issued participant
credential whose trusted exercise identity matches `--sakura-owner`, then choose
**Sakura Cloud → Disks**. The view lists real saved configurations and supports
Create, name/description changes and confirmed Delete. The console shares the
native API's SQLite authority, fixed project/environment/zone and quotas. It does
not offer an owner selector, physical storage, attachment or VM operations.

The separate UI acceptance ran native HTTP against two isolated local CLI/DB/token
authorities at1440 and390 widths, including same-mount locale draft preservation,
real read-after-ACK failure/retry and consumed older-body rejection. Both widths
had zero serious/critical axe findings and no external requests. These focused
receipts do not replace current combined Go/E2E/formal/hosted verification.


Current mandatory acceptance inventory: **60 Conformance cases**, preserving all56
incoming main cases and adding the Sakura CLI, console, static-reference and
actual served-reference/Scalar flows. The live reference wrapper passes
`--browser` explicitly; native examples alone do not substitute for Send.
Full combined60-case execution at this merged source is still pending.

The UI model’s exact generated `app.js` binding is limited to the separately
modeled Sakura child/mount inputs. The canonical22-package build and asset
digests bridge that artifact; finite checking does not prove a JavaScript
compiler, CSS, neutral shell/catalog or unrelated cloud services.
