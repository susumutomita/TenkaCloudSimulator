# Finite state models

## SNS native fanout candidate, 2026-11-10

Based on main `36e72c4`, this source inventory has **70 models and 666 required
controls (736 executions)**. Every existing entry is preserved. `SNSQueueFanout`
adds one finite single-publication transaction model and nine controls for queue
authorization/existence, topic existence, count/byte budgets, commit failure,
audit acknowledgement, complete fanout and refused-operation rollback. It assumes
a captured immutable identity policy and subscription set; native tests separately
exercise policy changes, actual SQLite faults and queue lifecycle. It does not
prove Go/SQL refinement or AWS resource-policy and asynchronous delivery behavior.
Local `7a1e022` passed this baseline and all nine registered controls in 10.746
seconds with the pinned TLC jar and immutable before/after source hashes. The
whole 736-case aggregate remains pending; this focused receipt does not replace it.

The following inventory notes and receipts are historical for their named sources.

STS/event integration inventory: **57 models / 474 literal-protected controls
(531 required executions)**. The 55 public-base model entries are preserved
unchanged. STSSessionLifecycle adds eight guard-removal controls for issuance and
generation-bound session use. CFNEventHistory adds sixteen controls for local
transactional event/history publication, retention and generation-scoped reads.
Neither is cryptographic, SQL/Go refinement or full cloud-behavior proof.
Exact-HEAD whole-gate validation for this candidate is pending. See the
[event model scope](../docs/formal-cfn-event-history.md). Main's 52/415 inventory is preserved: the previous
50/398 plus CatalogResourceLifecycle (twelve controls) and CatalogConsoleEpoch
(five). LoginInputIntent adds one baseline and fourteen controls. SNSAdmission/SNSLifecycle
add two finite admission/local-record models and twenty-one controls, not Go/SQL refinement. The two landing
models retain their 17 controls added to the older 48/381 inventory. Required
inventory and exact source bindings live in `models.json` and the protected
policy in `scripts/formal_model_gate.py`.

Historical `28d37d1` checked 13 input cases/73 distinct states before focus capture.
Scoped `5b270e9` checked 14 cases: 77 distinct states, 94 generated, empty queue,
and all 13 declared noninitial counterexamples. The focus control failed at state
3 under a controlled-reset assumption, not an established cause of the hosted
login failure. This is not a combined 482-case or browser proof.
Scoped keyboard source `7bd15bf` subsequently checked 15 cases: 83 distinct
baseline states (101 generated, empty queue) and all 14 required noninitial
counterexamples. The keyboard control first violated `AdoptedValueExact` at
state 5. The controlled reset remains an explicit assumption; the original
empty-error/no-POST browser assertions are independent required checks.
Any 463-execution or 102-pure-test receipt at `8149cac` applies to the pre-merge
base, not this new 505-execution inventory.
See [input correspondence](../docs/login-token-file.md#bounded-input-intent-model)
and the [dated failed login CI](../docs/login-token-file.md#dated-validation-and-current-candidate).

Historical evidence: the complete 48-baseline/381-control gate (429 executions)
passed at `c298972`. Its documentation-only successor `414c902` passed all 61
E2E/start checks; its then-pending hosted checks concern that revision, not the
current landing implementation. The four Sakura models retain their separate
35 metadata/admission/startup and 17 view controls, including stale frames,
ACK/form exit, read-only retry and locale continuity. Their scoped results are
not additional counts on top of the current inventory. Registration and source
review do not substitute for execution of the exact revision.
The initial Startup enumeration failure and UI wrong-first-invariant attempt
remain recorded. The UI retains its original15 faults and adds two targeted
publication controls; all14 UI properties and bounds remain unchanged.
No concrete parser/regex, DB lease, constructor atomicity, physical VM/storage,
React/compiler/SQLite/Go refinement or authenticated console parity is implied.
See [Sakura scope](../docs/sakura.md). Four preserved customer-alias models cover catalog admission, concrete-key crypto, UI epochs/refresh and first-use transaction bootstrap; their finite scopes remain separate from native/SDK/whole-quality results.
The prior native projection/routing model bounds and properties remain intact.
IAMManagedPolicies retains its four API-reachable seeds and two-request suffixes;
the earlier four-request exploration timed out and is not claimed.
Registration is source evidence, not itself evidence of successful execution. Dated receipts below
refer to their recorded inputs; later revisions require their own checks. These
finite models do not prove Go/SQL/HTTP/UI refinement or complete cloud compatibility.

## Bounded service catalog

`CatalogResourceLifecycle` checks two service/region scopes, IDs 1..3, three
names, quota two, two child slots, one client token and three steps. Its fourteen
controls cover the abstract authorization/commit, allocation, generation, child
reference, naming and replay boundaries. Official shape and wire validation, pagination,
tags, ARNs, SQL/locking/crashes and Go refinement are outside this finite model.

`CatalogConsoleEpoch` checks two services, epochs 0..3, one mounted view and
unmount, with five controls for accepted view state and write sequencing. Native
requests, DOM rendering, keyboard focus, accessibility, form conversion and React
scheduling remain independent test obligations. The
[service catalog](../docs/aws-catalog.md) implements bounded configuration
metadata for CodeConnections, Step Functions, ECR and Amplify; this is not workload
execution, image storage, hosting, OAuth or all-service AWS compatibility.

`GCPServiceOperations` adds what the Google Cloud services with their own store
share beyond those resource rules: a change and its operation are written
together or not at all, an operation that waits ends when its resource is
deleted, a failed import leaves its operation and nothing else, and accepted work
survives a stop and stores its result with its final state at most once. It has
one database, two generations of one name, four requests, three runs and two
stops, with sixteen controls. Batch, Dataflow, Cloud SQL, Bigtable, Media CDN,
BigQuery, Managed Lustre and Earth Engine are in its source scope. It does not
prove their Go code, SQL or HTTP, and it says nothing about Google Cloud.

## Landing admission and selection

`LandingAccessAdmission` checks ten literal paths, three methods and trusted
host/origin/authentication verdicts through one request/response transition:
five invariants and six controls. It describes the exact five public read-only
landing assets; it does not verify the middleware, token/session logic, URL
decoding, ServeMux behavior or actual HTTP implementation.

`LandingTopologyState` checks nine nodes/three providers, a known initial node or
Absent fragment result, two selection inputs and two paint callbacks, one mount
and one retirement: twelve invariants and eleven controls. Explicit completion
stutters only after the bounded inputs are exhausted. URL parsing/history,
native focus/Tab behavior, DOM/layout/SVG geometry, canvas drawing and JavaScript
refinement remain independent browser/native obligations; there is no liveness
claim or fake browser support branch.

On 2026-11-06, scoped 19-case checking passed at `4382ec4`; that revision's full
448-case attempt failed at DynamoDBAdmission. The eight actual landing browser
cases at `fad3b8a` passed on Chromium 154, including six strict accessibility
audits. These are dated, separate results. Chromium 154 lacks the current
HTML-in-Canvas API, so native Chrome 157 drawing and other engines are unverified.
No successful combined 505-case or later exact-head acceptance is claimed here.

CFNConditionAdmission adds fourteen invariants and fourteen semantic controls over
234 immutable inputs. Its isolated `f69fb46` SANY/baseline/control run passed
(792 reachable states); the initial ungrouped IF assignment produced exit75,
was corrected without changing bounds/properties, and that failure is retained.
This is historical scoped evidence, not the combined historical 365-case candidate gate.

The CFN binding covers only named pure parameter/condition/selection and
compile-plan admission contracts in `cloudformation_conditions.go`,
`cloudformation_conditions_link.go` and `cloudformation.go`. Equality and invalid
syntax/graph/link are finite witnesses, not Go evaluator/parser/number/regex/UTF8
proofs. Both-arm raw symbols, dependency ordering, actual resource allowlists,
SQL/lifecycle/grants and output privacy remain native test obligations. The
compiler validates outer declarations before parameters; the abstract phase
order makes no error-priority claim. See [CFN boundaries](../docs/cloudformation-rest.md#parameters-and-conditions).

CFNFinalCleanupACK adds five properties and four controls for final selected
stack/owned-claim acknowledgement and rollback/peer-frame abstraction. Its source
and native regression are imported from standalone `7d56d9d`; the combined registered gate passed at `c298972`. Physical resource handler success
is assumed, not proved: this is not an all-resource DELETE acknowledgement model.
CFNConditionMemoDepth adds twelve properties and nine controls for the condition
cache, independently bounded graph validity/height and root-order admission.
Its exact `cca79267` source passed scoped SANY, baseline and nine named-invariant
counterexamples (10,608 states, 4,116 initial configurations); the old-cache
mutation has a concrete over-depth witness. This finite three-name/bound2-or3
check is not a Go/unbounded-depth/SQL/parser proof. The native32/33 regressions
remain separate; the earlier 365-case source preparation and the successful
429-case gate at `c298972` are historical.


CFNPhysicalResourceACK adds five properties and seven controls for selected SSM/S3 SQLite-row absence after all cleanup writes, rollback and peer frames. Its 196 scoped source run passed 8 SANY and 8 TLC phases; the canonical CFG formatting passed a fresh 16-phase SANY/TLC run at `c298972`. It does not prove native S3 deletion, other resource handlers, cloud hardware, SQL/Go refinement or host scoring. The historical combined 429-execution gate passed at `c298972`; its later documentation-only successor `414c902` passed all 61 E2E/start checks. Those receipts and hosted-check reservations belong to those revisions, not the current landing runtime.

## Aggregate CI execution capacity

On pull requests and main pushes the required `Formal validation` job only
places the changed files against the registered models. Manual runs default to four TLC shards over
the security profile. The release workflow (both tagged and manual candidate
builds) and explicit full manual **Formal validation** runs start ten TLC
shards over the complete registry. Each shard visits every Nth case in
its profile and keeps the existing 60-second default per-case deadline. The
aggregation job requires a complete run of the requested profile and exact
HEAD; a security receipt cannot satisfy a full run.

The earlier 15-minute job on `8bb8a3d` ended cancelled after roughly 15 minutes;
the returned log did not identify its cancellation actor or definitive reason.
That incomplete run is not evidence of successful 391-case execution. GitHub
[documents automatic cancellation when a job exceeds its configured timeout](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-syntax#jobsjob_idtimeout-minutes).
A fresh exact-HEAD named-job success remains required; a different CI job or a
historical scoped receipt does not replace it.

Legacy integration sections below retain historical counts and status statements
for traceability. Their word “current” refers to the recorded integration, not
today's registry. The combined catalog/login inventory above requires 53 models /
429 controls (482 executions), with the new exact-HEAD whole gate pending. Historical
48/381 results retain their recorded revision; source-specific landing and login
results do not substitute for combined acceptance.

`ObjectStore.tla` models two buckets and two keys, shared object ownership, create/put/delete transitions, and an abstract identity decision `allow /\ ~deny`. `ObjectStore.cfg` checks type correctness, no orphan objects, no unauthorized mutation, and explicit-deny precedence.

**Security profile.** Manual workflow runs default to the named security
profile. This profile is defined by explicit invariant and counterexample
requirements for authentication, session revocation, role/grant authority,
secret redaction, and authenticated routing. It runs all registered controls
for those models; it is not a proof of implementation security or of models
outside the selection. An explicit `full_suite` manual run and release runs
keep the full inventory and full tooling regression suite. A security-only run
still tests profile selection, immutable input snapshots, shard aggregation
and the placement of changed files with negative controls, without running unrelated
service-model tooling tests. The PR-required check places the changed files
without running the TLC matrix.

To run only the security profile locally use
`TLA_JAR=/path/to/tla2tools.jar python3 scripts/check-formal.py --profile security`.
Scoped evidence cannot satisfy the full profile's evidence combiner.

Run `TLA_JAR=/path/to/tla2tools.jar make formal`. The jar is TLC 1.7.4 from the official tlaplus/tlaplus release and checked against `tla2tools.sha256`. The script also removes the nonempty-delete guard in a temporary mutant and requires TLC to detect a NoOrphans violation. No Java/TLC dependency is needed at application runtime.

Correspondence: Create → Store.Create; Put → Store.Put; DeleteObject → Store.Delete; DeleteBucket → Store.DeleteBucket; object parent relation → SQLite FK and transaction; authorization predicate → selected principal policy decision before provider operations. Go tests exercise those concrete paths and concurrency.

The model abstracts object bytes, time, limits, policy patterns/ARN/action matching, policy document parsing, SQLite internals, crashes, external-process writers, and HTTP/UI behavior. It verifies 125 distinct reachable states for this finite configuration, not an unbounded theorem or refinement proof. There are no liveness claims. Policy state in the model is a two-Boolean abstraction; full IAM semantics are not proven.

No `Poteto` toolchain or configuration was found in the cloud checkout or its available repository instructions. That name is not assumed to mean TLC, Apalache, or a proof assistant.

The reported NoOrphans counterexample is **intentional negative control** in ObjectStoreMutant, generated only inside a temporary directory. It is not an unresolved bug in ObjectStore or the Go implementation. The normal model retains `ObjectsFor(b) = {}`; Store.DeleteBucket checks child count inside its transaction and SQLite also has a restrictive FK. The fresh run and concrete lifecycle/concurrent-write tests both confirm nonempty deletion is rejected without changing stored bytes.

## Stack ownership and drift

StackOwnership.tla models two owners and two names. Create reserves a name;
manual deletion removes the resource but preserves its claim; stack cleanup
releases only its own claims/resources. OwnershipExclusive prohibits two owners
from claiming the same name, including drift. The normal finite model must pass;
a mutant that allows reclaiming an absent resource must fail this invariant.
This corresponds to aws_cfn_ownership and transactional create/delete in the Go
AWS provider. It does not prove SQL crash behavior, authentication or IAM semantics.

## Native IAM and legacy identities

NativeIAMOwnership.tla models two case-folded role names, native active/retired claims, inline permissions and legacy identities. Native creation and legacy writes are atomic steps, native deletion preserves its claim, and policy-bearing roles cannot be deleted. TypeOK and OwnershipExclusive must hold; removing the LegacyPut native-claim guard must produce an OwnershipExclusive counterexample. This abstracts SQLite transactions, role case folding, trust/ARN parsing, HTTP authorization and process isolation. Actual concurrent Go/SDK/browser tests verify those paths separately. It is a finite state check, not an implementation refinement proof.

S3Versions.tla separately models enabled versioning, retained versions/delete markers and bucket deletion. Its mutation replaces the empty-history guard with an empty-current-view guard and must violate NoHistoryOrphans. Suspension, payload quotas, SQL failures and concrete IDs remain native test responsibilities.

## REST deployment snapshots

RESTDeploymentSnapshot.tla bounds one API, two deployment IDs, two handler configurations and one stage. Mutable routing edits or removal preserve frozen snapshots, stage references cannot dangle, and API deletion removes its dependent snapshots/stage. A mutation that rewrites old snapshots when draft configuration changes must violate SnapshotsFrozen. The fifth normal model and fifth mutation control run in the same checked-TLC workflow. This abstracts SQL, permissions, actual handlers, crashes and team isolation; native HTTP/SDK/Python and two-process tests separately check those paths. It is not an implementation refinement or liveness proof.

## Required gate and applicability

The executable inventory is now `formal/models.json`; all registered models, including the original five,
and their exact sensitivity mutations remain mandatory. See
[formal validation](../docs/formal-validation.md) for the placement of changed
files, negative controls, evidence and the distinction between a workflow check,
human scope review and separately configured repository merge protection.
New runtime/state transitions are not covered by the existing five models merely
because this suite passes. No new service, callback or Python/HTTP state-machine
proof is implied by this inventory.


## SSM latest parameter state

`SSMParameterState.tla` is the sixth registered finite model. It bounds two
regions by two names, two validated abstract values and latest-row versions
1–2, with a success-prefix cutoff rather than an API version cap. It checks
explicit-Deny preservation, no-overwrite refusal, successful version advance,
exact-key deletion/frame conditions and region/name read isolation. Five
specified mutations must fail the appropriate named property. Existing five
models and their controls remain mandatory. SSM adds one baseline and five
negative controls; the complete combined inventory is stated below.

See [the SSM contract and source/test correspondence](../docs/formal-ssm.md).
The native HTTP integration test uses distinct values and runtime versions
1–4; there is no version-history/selector, live-AWS differential, liveness or
Go refinement claim. New candidate execution and hosted CI must be checked separately; model checking is not Go refinement.


## Startup token visibility

`StartupTokenVisibility.tla` models one fixed configured token file, two abstract
token values, three initial file states and at most two historical emissions.
It checks existing-file identity, private creation, invalid-file refusal and
emission-time auth/explicit-show/TTY/CI-presence guards. Removing the CI or TTY
guard must violate `HistoryVisibility`; overwriting an existing token must
violate `FileIdentityFrozen`. Original model/config and exact mutation anchors
are preserved.

`source_scope` binds CLI/launcher code and its real PTY/native tests. It does not
prove terminal syscalls, OS ACLs, entropy, crash safety, build freshness, process
shutdown or all Go behavior. The metadata-only `go.mod` annotation change uses
the separate narrow recognizer and is not bound to token-state invariants.

## Browser session revocation

BrowserSessions is required alongside StartupTokenVisibility, SSMParameterState and the original five models. Its two clients, three fresh browser
credentials, one operator and one participant parent, clock0..3 and TTL2/1 bound
login→cookie use→logout/replay→parent expiry/invalidation. Five named mutants
retain a revoked session, ignore parent validity, accept raw operator cookies,
clear other sessions or remove SDK authority; each must violate its declared
invariant. Existing five models and protected invariants remain unchanged.

The registry is the only executable inventory; there is no checked-in companion
registration fragment. access.go is the runtime seam; main.jsx is the account
menu's caller, and access_browser_test.go/console_logout.py hold separate native
and actual browser assertions. Listing those paths binds source review, not Go
refinement or a UI/TLS/cryptography proof. See
[session contract](../docs/console-sessions.md) for the independent checks.

Startup, SSM and Browser inventory/property removal are rejected. Source
integration is not a new-head TLC or runtime execution result.

## SQS lifecycle and physical storage budget

SQSLifecycle bounds two valid queue scopes, one queue/message lifetime per scope,
two deliveries and a coarse clock; its eleven mutations cover parent lifetime,
IAM/scope, delay/retention eligibility, atomic failure and receipt rotation.
SQSStorageBudget separately checks two trusted queue scopes, up to three legacy
rows plus one fresh ID, abstract payload weights 1–2, caps of two rows/three
units and preserved legacy over-cap state. Its seven mutations exercise row/byte
admission, expired foreign charging, scoped purge, failure rollback, live-row
preservation and available legacy maintenance. The 729 unique-ID initial row
sets use an equivalent seed-assignment product, avoiding enumeration of every
subset of the larger record universe. Accounting invariants apply to accepted
admissions; failures independently preserve the complete prior physical state.

The earlier BrowserSessions/SQS integration contributed ten baselines and thirty-six mandatory mutants; the current union is listed below.
All original, SSM and Startup required properties remain protected. Model/source
integration must pass the immutable-head gate separately for each new head. These finite abstractions do not
prove Go/SQLite refinement, actual byte/JSON/Unicode arithmetic, filesystem size,
concurrency scheduling, persistence/crashes, distributed delivery or liveness.
See [SQS limits and concrete test boundaries](../docs/sqs.md).

BrowserSessions, SQSLifecycle and SQSStorageBudget remain mandatory in the larger current registry. A source integration is not a new-head TLC or Go execution result.


## Multi-cloud storage integration models

The registry adds ProviderActor (7 properties/6 sensitivity controls),
GCPStorageState (10 properties/8 controls), and AzureBlobState (10 properties/11
controls), plus ProjectAuthority (10 properties/6 controls), BlobRange (11 properties/8 controls), and ProviderPath (finite carrier properties/7 controls), retaining all existing models/controls. The current source registry
has19 models/98 controls in main before this KMS restack. Individual finite runs and the final immutable integrated
run are recorded separately; registration alone is not a successful TLC run.

ProviderActor abstracts post-authentication emission, selected identity and
participant binding. GCPStorageState abstracts bounded state/checksum-independent
generation and authorization decisions; AzureBlobState abstracts owner/budget,
transaction frames, current data and conditional Put. New factory initialization,
URI parsing, HTTP Range, UI/SDK behavior, credential cryptography and SQL behavior
require native/integration tests and are not automatically covered by leaf models.
ProjectAuthority is registered as a source candidate for fixed GCP project-owner bindings, refusal frames and actual-owner decisions. Its execution is recorded separately; it does not prove the SQL implementation, authentication extractor, growing project roster, Azure RBAC or API success/liveness.

Azure's finite owner function uses the exact `Owners <- AccountOwners` CFG binding.
The parser permits only that binding for AzureBlobState, requires its presence,
and rejects duplicate/other bindings, invariant substitution, views and constraints.
Registry metadata cannot grant a general substitution exception. The original
model/config bytes and finite state space are preserved.


BlobRange checks normalized finite response selection (body length0–3, starts/ends0–4,
checksum limit2 abstract units), authorization/condition gates, bounds/refusals,
selected bytes and persistent frame. It does not parse HTTP headers or prove real
MD5 correctness/Go slicing/SQL behavior. Its initial lexical parse failure was
retained; the corrected same-domain model explored9,600 distinct states and all8
specified mutants reached their intended invariant counterexamples.

ProviderPath checks13 finite decoded/escaped carrier pairs, known/unknown/encoded
provider modes and opaque contexts. It preserves carrier pairs and contexts; it
does not claim that all distinct URI representations must name different logical
objects, parse Go percent encoding, or prove the outer server dispatch ordering.
Its independent baseline explored13,104 states and all7 specified mutants failed
at their intended invariants. Final immutable integrated checking is separate.

Typed Azure listing XML is a state-stuttering projection of already-authorized,
bounded page data. The state models' frame properties apply only to persistence;
XML order, escaping, disclosure, actual SDK parsing and SQL initialization are not
proved by this association. Independent serializer byte-goldens and native HTTP
checks cover the wire format separately.

All98 established sensitivity-control IDs (including36 earlier baseline controls) have literal per-model minimum sets. Real-filesystem tests remove each control individually and require rejection. This protects the checked inventory, not semantic completeness or a Go implementation proof.


## Bounded KMS key-state registration

KMSKeyState adds two fixed team/key namespaces sharing one home region, two request
regions, two contexts/blob slots and an abstract two-encryption counter ceiling.
Eight named controls exercise missing permission/team/region/state/context/key
binding guards and the counter ceiling. Create/SetEnabled/Encrypt/Decrypt are
atomic successful-event transitions; rejection frames, actual AES/nonce behavior,
policy/JSON parsing, metadata/list outputs, SQL write acknowledgment/rollback,
constructor wiring and host authentication remain native/integration obligations.
The existing ten model entries and their36 controls are preserved; the new model
and all four invariants are required by the loader and removal-negative fixtures.
The registry is canonical; the old standalone KMS fragment is preserved outside
production history as a handoff artifact and removed from the current tree.
The immutable91172d0 source passed12 baselines/48 required controls and34 exact
changed-blob declarations. Native/SDK/browser/whole-quality results are separate
in [KMS service evidence](../docs/kms.md); current hosted CI remains required.


## KMS protocol admission and policy snapshot

KMSProtocolAdmission independently normalizes KMS/other/missing target, service
hint and signing-scope metadata, credential-format/region consistency, four identity
lookup outcomes and one immutable permission snapshot. One optional live-policy
change after lookup must not replace the captured request permit. Five safety
properties plus TypeOK reject KMS-to-S3 fallback, authority inferred from wire
metadata,500-to403 outage masking, missing identity success and missing/conflicting
KMS target success. Rejected/error replies expose no abstract resource data or
mutation. Four controls remove signing intent, mask an outage, ignore the target
or read live policy instead of the snapshot. Type/parse errors are not acceptable
counterexamples. Actual91172d0 runs produced all four named invariant violations
with exit12 and transition traces; the atomic model baseline and eight controls
also passed their intended checks.
This is not raw-header/SigV4 parsing, local token authentication, real IAM/SQL,
other AWS branch authorization or a Go refinement proof. Atomic KMSKeyState and
its eight controls remain unchanged; protocol claims are not assigned to that
successful-event model. Real Gateway metadata/conflict cases, identity DB failure
frames/retry and a real body-read-barrier snapshot test provide separate native
bridge obligations. The registry is12/48, preserving all earlier models/invariants/controls.
Native bridge results are recorded separately in [KMS](../docs/kms.md).
Documentation-only children do not change model bytes; each final HEAD still
requires its own immutable input/applicability gate before publication.


Current main-preserving KMS restack:18 baselines/94 controls, retaining every main16/82 entry and adding only the two owned KMS models. The current merged source has not run TLC, native/browser or whole-profile acceptance. Earlier911/8ccc receipts do not establish current-head success.

## Current SQS console main integration

Mainfcf contributes18 baselines/94 mandatory controls, including the two
merged KMS models. SQSConsoleEpoch adds one baseline/four literal-protected
controls:19 baselines/98 controls,117 planned executions. Every existing
main model/property/bound/control/config and removal fixture is retained.
This source union has not run TLC; old99/base5c97 actual103 success is historical.
The SQS epoch model covers bounded accepted replies/private receipt custody,
not native receipt validity, authentication, React/DOM/thread execution or
Go/SQLite refinement. See [correspondence](../docs/formal-sqs-console.md).

## Current Secrets mutation/read integration

The current registry preserves those 26 main models and 149 controls and adds only
SecretsMutationRefresh (five properties/four named controls): 27 models, 153
controls, 180 planned executions. Every original model/config/property/control is
retained. The new property mapping separates acknowledged writes from read-only
metadata recovery; it does not prove React/HTTP/native idempotency or ambiguous
write outcomes. [Contract](../docs/formal-secrets-mutation-refresh.md). Full new-HEAD
immutable applicability/TLC and whole-quality/hosted CI remain required.


## Azure properties lifecycle candidate

Historical registration at `8e656eb` preserved 27 prior models/153 controls
and added AzurePropertiesEpoch (nine invariants/five controls), producing
28 baselines + 158 controls = 186 executions. The merged `ce622018` subsequently
passed the full 186-case gate and its main CI. Later Container Properties adds
AzurePropertiesTarget without changing those TLA/CFG files, bounds, properties
or controls. Use the current inventory above and exact-revision CI; older
receipts do not certify later source changes.

The model abstracts component lifecycle/request epochs, successful HEAD publication,
close/open clearing and locale-stable state; it does not prove JavaScript, native
HTTP parsing, Go/SQLite authorization, SDK compatibility or full Azure parity.
New immutable formal/application checks and hosted gates remain required.


## Azure Properties typed targets

The Container Properties extension preserves every maince622 model/config/control
and adds `AzurePropertiesTarget`: complete kind/parent/name target identity,
read-only HEAD route carriers and exact container/blob displayed field sets.
All seven invariants and six literal controls are mandatory. A pinned scoped run
passed the baseline (85 generated / 20 distinct states) and all six expected
semantic counterexamples. Registration plus this scoped result is not a full
193-execution or implementation/refinement proof.

[Source correspondence and limits](../docs/formal-azure-properties-target.md) explain
ghost capture provenance, the separately checked lifecycle/epoch assumptions and
concrete native/browser obligations.


## Independent REST route and proxy-event boundaries

RESTRouteMatching checks nine pre-tokenized template cases and eleven request
segment carriers in one evaluation step: literal constraints, exact or nonempty
greedy cardinality, literal score, actual captures (including final duplicate
name wins), and rejected-result shape. Its independent accepted-pair/value oracle
covers root, interior empty/dot/escaped data, invalid unnamed captures and
nonterminal greedy templates. It does not parse raw template/path bytes or prove
SplitPath, URL decoding, method/ANY selection, global best-route tie rules,
provider dispatch, deployment routing or Go refinement.

RESTProxyEventBoundary checks finite canonical header/query classes, representative
local credential/signature suppression, accepted application Bearer/multi-value
preservation, actual path versus resource template, read-only event results,
malformed-query refusal and symbolic raw/final-encoded-size admission. The two-unit
size bound is a threshold abstraction, not concrete256KiB enumeration. It does
not prove Go JSON allocation, total memory bounds, raw UTF8/query/header parsing,
case-fold/sorting, all prefix strings, host token authentication, snapshots of
mutable native inputs or implementation refinement. Native tests independently
cover those concrete contracts. The model emits no guest event on refusal.

Both exact source scopes are protected: path.go for route matching and event.go
for event projection. Generic RESTDeploymentSnapshot and ProviderPath properties
are not substituted for these contracts. All fourteen properties and sixteen
literal sensitivity IDs are mandatory. Each scoped negative actually exited12
with its exact named semantic invariant and a transition trace; both baselines
completed (100 and145 distinct states). These scoped results and unchanged
model/CFG relocation bytes do not certify later rewritten Go files or the new
full230-case/current-HEAD integration. CHECK_DEADLOCK FALSE permits the deliberate
one-evaluation horizon; there are no liveness claims.

The CFGs were normalized mechanically from the independently checked named-list
continuation into canonical INVARIANT lines. Ordered properties, constants and
behavior declarations remain identical; both TLA files remain byte-identical.
The two baselines and all16 controls were rerun after this CFG-byte change and
passed. The original strict CFG parser is unchanged; no named-continuation,
view/constraint/substitution exception was added.

## Explicit native wire-object projection

NativeWireProjection binds only internal/aws/wire_json_projection.go. Three fixed
ordered field positions, independent provider omission flags and abstract value
kinds zero/false/nil/empty/scalar/bad exercise successful complete projection,
exact omission/order/kind identity, omitted bad-value skipping and encoding-error
return with no published partial prefix. The provider chooses omission; this
model does not determine each caller's contract. It does not prove actual JSON
escaping/bytes/types, map-key order, timestamps, Go encoder behavior, memory,
XML/IAM, persistence or full cloud serialization. Existing IAM/API/KMS lifecycle
models do not thereby acquire serialization guarantees.

The baseline completed1,729 distinct states; six semantic controls each exited12
with the named expected invariant and a real transition trace. FirstBad identifies
the partial-prefix negative only, not a new native implementation. These scoped
results are independent model evidence, not the historical230-case gate or the current282-case gate
or a refinement proof. The entire original30/175 inventory, timeouts and tool pin
remain unchanged. All three exact native source scopes and all new properties
and control IDs are protected by the loader and failure tests.


## Secret version metadata listing

SecretVersionListing adds nine invariants and thirteen literal-protected semantic
controls, preserving all prior33 registry objects and197 controls and their
TLA/CFG bytes. At the listing-only registration checkpoint the inventory was34 baselines
+210 controls =244 required executions. That historical registration and scoped
results do not establish a complete integration or hosted-CI result.

Four-transition suffixes cover four ordered symbolic version keys, two database
authorities/regions, two physical generations and page size one. List permission
is independent of value-read permission. The finite query resolves the parent
before saved-ARN authorization; only an admitted request scans version/stage
metadata and validates its continuation. Cursor predicates bind database key,
region, domain, physical generation, IncludeDeprecated and expiry. Filtering
precedes the page limit, resume positions advance strictly, and reads preserve
version/stage state. Add/promote/delete/recreate/reopen expose live keyset changes;
this is not a stable snapshot or a proof of eventual termination.

Correspondence is limited to ListSecretVersionIDs metadata enumeration/cursor
logic in `secrets_manager_versions.go` and the exact added operation dispatch in
`secret_http.go`; the other seven operations do not acquire new guarantees. Native
store and HTTP tests named in source_scope separately exercise denied frames,
physical recreation, database reopen, malformed requests and fault recovery.
The public reference is [AWS ListSecretVersionIds](https://docs.aws.amazon.com/secretsmanager/latest/apireference/API_ListSecretVersionIds.html),
reviewed2026-11-05. No server capability or generic Gateway parsing guarantee is
inferred from this state projection.

The token validity/key/expiry fields are abstractions, not HMAC, time or encoding
proofs. SQL isolation/commit faults, concrete IAM/host authentication, JSON/UTF8/ARN
parsing, actual timestamp/UUID order, variable page sizes, secret-value redaction,
retention, UI and Go refinement remain native/integration obligations. All thirteen
controls must fail their exact named semantic invariant with a behavioral trace;
syntax/type/config failures or timeouts are not accepted counterexamples.


## Secret metadata view epoch

`SecretMetadataViewEpoch` checks six transitions, at most two reads and five
separate seeds for overlap, scope changes, paging, locale and parent tab entry.
A valid page has one symbolic row; a second row exposes accidental accumulation.
Render and committed scopes are distinct. Old callbacks remain schedulable after
Abort so the finite epoch/identity guards are checked independently of transport
cancellation. Concrete browser cancellation may prevent JavaScript delivery and
is not evidence that every post-Abort callback branch executed.

Thirteen properties cover metadata-only requests, cursor provenance, stale
acceptance/render/error refusal, loading ownership, clearing on new reads/errors,
validated current-page rows, same-mount locale retention and clearing a prior
parent reveal on metadata-tab entry. Fourteen named controls must each produce
its specified invariant violation, not a parser/type/runtime error or timeout.
The source projection includes `secret_versions.jsx`, the parent's tab-invalidate
call and the derived bundle. It excludes old asyncRetrieve behavior, secret-byte
zeroization, SQL, host authentication and whole React scheduling/refinement.
Cursor provenance and response validation are abstract predicates, not HMAC or
JSON parser proofs; the live pager is not a stable complete history snapshot.


| Finite action / carrier | Concrete scope |
| --- | --- |
| Begin / current callback / Settle | Child `load`, captured scope/ticket/controller, `current()` success/catch/finally guard |
| Cancel / Unmount / scope commit | `clear` and layout-effect cleanup; render result/error scope checks |
| Next / cursor provenance | Next uses only the displayed page cursor, unchanged ARN/filter; current rows replace prior page |
| Payload validity | `metadataPage` validation abstracted as a Boolean; malformed-payload implementation remains a test obligation |
| LocaleFlip | `useLocale` static rendering; locale absent from the query-scope memo dependencies |
| EnterMetadata | Parent tab-change `invalidate()`; prior visible-reveal Boolean only |

The actual helper exercises 23 native versions as20+3 rows, list-only authority,
metadata-read failure/repair, scope transitions, cancellation and peer frames.
The no-reload language round trip passed on the unchanged canonical embedded
product: same metadata DOM node, ARN/filter/page IDs and host scope, no additional
reads or value requests. Earlier Japanese-after-reload checks are a distinct
oracle; neither focused result replaces the complete immutable integration gate.

## Customer-alias crypto and aliases UI

KMSAliasCrypto adds fourteen mandatory properties and thirteen sensitivity
controls for one same-region crypto transaction over two preexisting keys and
one customer alias. It represents alias resolution, concrete-key permission
before crypto/mismatch, omitted-KeyId decrypt, checked counter acknowledgment,
transaction failure frames and publication after commit. It does **not** model
alias Create/List/Update/Delete admission, paging, quotas or name parsing. Its
file-level source declaration references only the crypto orchestration portions
of kms_aliases.go and kms_store.go; it is not proof of every operation in those
files, AES, IAM parsing, SQLite or Go refinement.

KMSAliasesViewEpoch adds eleven mandatory properties and eleven controls for two
context incarnations, two known keys, one alias, at most two list and selected
metadata requests, one form intent per context and one acknowledged write/read
retry. Explicit UI state captures stale list/target rejection, cleared failure
rows and cancelled targets, verified submission, exact delete confirmation,
ACK closing/clearing before refresh, read-only retry and locale preservation.
Initial picker completion is abstracted; retired-life defenses are modeled as a
paired bypass, not separate necessary guards. This is not React/HTTP/IAM/SQL
refinement, backend admission coverage or liveness.

The scoped model executions are separate evidence: the UI baseline visited
431,932 distinct states and all eleven controls produced their named invariant
violations; the crypto author's scoped evidence records its fourteen cases.
At the customer-alias registration checkpoint, 40 baselines and 295 controls (335 executions) were required, with
all main 36 models and 234 controls retained. A fresh immutable combined gate
must actually execute before reporting this inventory as current-HEAD passed.
Catalog/CRUD/paging is represented separately below; neither of these two
entries supplies catalog behavior or native implementation proof.

## Customer-alias catalog admission and paging

KMSAliasCatalog adds seventeen required properties and twenty-four protected
behavioral controls. Its four API-reachable seeds and three-request suffix bound
two regions, two concrete keys, three names, a global row cap two, per-key cap one
and page sizes one/two. Stored aliases, creation identities and regional revision
are explicit. A single per-request key-permission map ensures same-key old/new
checks agree while distinct-key retarget denials remain independent. Failed
mutations preserve the frame; successful mutations require checked acknowledgment
and advance revision. Listing authenticates before publication, filters before
limit, binds cursor revision/authority/integrity/filter/limit, resumes strictly
after its position and refuses partial read failure.

The corrected scoped baseline completed13,025 distinct states in47.395 seconds;
all twenty-four controls exited12 with their exact named invariant and a
transition trace. The earlier same-key contradictory-permission witnesses are
not reused. Source review and existing scoped logs were independently checked;
registration is not a fresh320-case current-HEAD gate or Go/SQL refinement proof.

Only catalog portions of kms_aliases.go correspond to this model; crypto and UI
remain separate entries. MAC integrity/authority are abstract predicates, not
HMAC/JSON/wire parsing or entropy proofs. Markers have no expiry. Fixed concrete
key parents exclude DeleteKey/recreation, AWS-managed aliases, alias targets,
grants and alias ABAC. Limits two/one are abstractions of native1000/50, not
unbounded-quota proofs. Public JSON projection, authentication, physical clock,
locking, SQL acknowledgments and commit behavior require native/SDK evidence.

## First-use alias transaction bootstrap

KMSBootstrapTransaction adds ten properties and thirteen semantic controls over
two regions and one finite request. Tentative schema, regional cursor authority
and operation data are explicit; failed/missing authorization, operation or
commit cannot publish or persist that tentative frame. A successful operation
is applied once and publication follows commit. Trusted explicit initializing
NewKMSAliasStore calls are excluded from the denied-HTTP no-write promise.

The corrected scoped baseline visited15,860 distinct states; all thirteen
controls produced their specific named invariant and a transition trace. This
scoped evidence is not the fresh320-case integration gate. Operation predicates
and SQLite transactions/DDL/commit are abstract; actual cold known-policy403,
real SQLite failure/rollback and SDK tests independently check the native seam.
Catalog/crypto/UI remain separate; no raw JSON/IAM/HMAC/SQL or Go refinement,
unbounded concurrency, liveness or full AWS behavior is inferred.

## S3 multipart increment

`S3MultipartState` adds a bounded upload/part/object budget, parent, cleanup and
refusal-state model with five required controls. Its source correspondence and
limits are in `formal/models.json` and [the multipart contract](../docs/s3-multipart.md).
SANY and limited seeded simulation/control checks passed locally; exhaustive BFS
could not start because the sandbox denies TLC RMI listeners. Exact-HEAD hosted
validation remains required. It does not prove Go/SQLite/React refinement.

`CFNNativeIAMTransaction` specifies bounded native IAM/CFN composition admission,
request-derived authority, generation/frame preservation and final post-event
acknowledgement. See [the correspondence boundary](../docs/formal-cfn-native-iam-transaction.md).
Its observed fingerprint is deliberately not a requested-state oracle; known
pre-fix source counterexamples are not certified by a passing model.

`IAMBuiltinPinTransaction` adds the bounded readonly builtin pin and native/CFN
attachment transaction boundary without replacing customer-managed policy or
no-builtin CFN models. See [its source correspondence and verification status](../docs/formal-iam-builtin-pin-transaction.md).

## Bedrock Runtime admission

`BedrockRuntimeAdmission` bounds two requests, one slot, one shutdown and six
backend outcomes for the opt-in local Bedrock Runtime. It checks that only
admitted, IAM-allowed requests reach the one configured backend, that a closed
runtime admits nothing, that slots are bounded and released, and that results
are never synthesized, rerouted, misreported or persisted. Fourteen named
controls must each violate their declared invariant. See the
[model contract and source correspondence](../docs/formal-bedrock-runtime.md);
it is not a Go/HTTP refinement or a real-model result.

The native Internet Gateway and VPC link model
[`EC2InternetGatewayAttachment`](EC2InternetGatewayAttachment.tla) checks a
two-by-two endpoint relation, required grants on both endpoints, ownership,
durable attach/detach, and current exact and complete regional readback before a
console notice. The existing gateway inventory and allocation models retain the
empty-page, authorization and dependency controls. These finite witnesses do
not prove SQL/Go/UI refinement, VPC routing or packet forwarding.

The console VPC deletion model
[`EC2NativeVPCDeleteReview`](EC2NativeVPCDeleteReview.tla) bounds one VPC with
one route, subnet association, custom route table, internet gateway and subnet,
a second subnet another session may add, one load balancer that may be placed
in the subnet, and one component of another VPC. It checks that the console
writes only after a clean review that still matches at confirmation, deletes
only reviewed components of the selected VPC in dependency order, stops on a
changed kind or refused write with an exact deleted/remaining report, reports
done only after the server removed the VPC, and that `DeleteVpc` never
cascades. Seven mutations remove each of these controls. Security groups and
network ACLs are abstracted into the subnet kind. It does not prove SQL/Go/UI
refinement, pagination or the load balancer placement query.

The Amazon S3 Glacier vault model
[`GlacierArchiveJobs`](GlacierArchiveJobs.tla) bounds one vault with two
archives, one archive-retrieval and one inventory-retrieval job, three clock
values and an unchanged vault of another Region. Every request carries its own
permission, validity and storage outcome, of which at most one refuses. It
checks that a refused request changes nothing, that job output goes only to a
permitted caller for a completed job that is still held, that a vault holding
an archive or written since its last inventory is never deleted, that a
retrieval needs a stored archive and keeps its own copy, that `CreateVault` for
an existing vault changes nothing, that the inventory lists exactly the
archives unless the vault was written since, and that a deleted vault leaves
no archive, job or inventory. Twenty-four mutations remove each of these
controls. Validity stands for the tree hash, request members, retrieval policy
and simulator limits as one outcome. It does not prove SQL/Go/HTTP refinement,
archive bytes, byte ranges, checksums or pagination.


## Opt-in EC2 instance stack console

[EC2InstanceStackConsole](EC2InstanceStackConsole.tla) bounds three view
generations, six actor scopes, one held reply and one mutation per open form.
It separates configured-capability admission, receipt, verified regional
stack/EC2 readback and guest liveness. Seven exact mutations exercise late
receipt, missing or untrusted capability, replay, incomplete/mismatched
observation and false liveness. It does not prove actual VM launch, SQL/HTTP
behavior, React/browser refinement or freshness between network requests.
