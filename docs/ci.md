# CI for the standalone Go simulator

A draft pull request runs nothing. When it is marked ready for review, and on
every push after that, it runs one job, `ci`, with one command,
`make structure`; so does a push to main. The budget is two minutes. Beside it, and
without holding the merge, `go-tests.yml` selects [the Go tests](#go-tests-of-a-pull-request).
Browsers, SDK scripts, coverage floors and the full set of finite models run for a
release or another manual run only. Node/npm, Python/Chromium/SDK and Java are development tools;
the resulting statically linked executable does not require them at runtime.

The release candidate (`release.yml`: five builds and native starts) and the Battle rehearsal
on macOS and arm64 hosts (`battle-hosts.yml`, 20 to 50 minutes) run by hand only.
[Publishing a candidate needs the approval of the owner](releases.md#the-approval). With its input
`exercise` the rehearsal records and starts one exercise that needs the Internet instead (see
`test/battle/README.md`). The Sakura SDK acceptance runs for changes to that provider.

The separate `Verify action dependency lockfile` workflow checks every workflow's
official action lockfile coverage and upstream pins with read-only permissions.
See [maintain workflow dependencies](contributing/workflow-dependencies.md) for
generation, review, Dependabot updates, and rollout limits.

Open a pull request as a draft, finish the work and the review there with
`make before-commit`, and mark it ready once: that starts the checks for the first
time. Going back to a draft stops them again. The names of the two required jobs
depend on the draft state, because GitHub counts a skipped required check as passed:
a draft has no check named `ci` or `Formal validation`, so marking it ready does not
make it mergeable before the run ends (unless a manual full run already passed on the
same commit). A newer push cancels the run of the
older one. The CodeQL analysis is a repository setting and not one of these
workflows, so it also runs for drafts.

## What every change must pass

`make structure` runs two halves at the same time:

- `structure-go`: Go format, `go vet ./...` (which also type-checks every test),
  the static binary, `go mod verify`, and one start of that binary
  (`test/ci/starts.py`). Starting binds each AWS service specification to its
  embedded official model and refuses an operation that is neither served nor
  refused by name, an unknown member, a resource without an identity and a
  duplicate. The same binary prints the table of the AWS catalog services, which
  must equal `docs/aws-catalog-services.md`.
- `structure-web`: the embedded assets, the Scalar and Cloudscape bundles rebuilt
  from their locked sources and compared with the committed files, and the npm
  audits (high and critical fail).

The checkout of a pull request is the change merged into its base, so a change
that no longer fits main fails here.

The quality of a change comes from the structure of the code and not from the
amount of tests. When something can go wrong in the same way twice, put the rule
where the code cannot be built, started or registered without it: a type, one
shared handler instead of copies, a check of the specification at start, or a
build that refuses the wrong shape. Such a rule costs no CI time and also holds
for the next service. Write a test only for behavior that structure cannot hold,
and keep it to one compact test per operation group. Do not add a suite, a
coverage floor or another job to the required checks of a pull request, and do
not raise the time limit of the step.

What this does not find: a change that compiles, starts and is wrong in behavior.
The author runs the changed operations once against the built simulator and says
so in the pull request; a release still needs a full run. Where another document
says that CI or main CI runs a catalog fixture, a browser check or an SDK script, or
a Go test with the race detector or a coverage floor, it means a full run.

## Go tests of a pull request

On a ready pull request and each subsequent push, `go-tests.yml` compares the
merge commit to its first parent. The base branch's classifier checks both
parents, the file count and every path. Only additions and edits of regular,
non-executable files on this list can skip the eight optional Go jobs.

- Rust crate sources under `src`, `tests` and `examples`, crate build scripts and
  `rust/crates/simulator/services.rs`. Parity and data directories are excluded.
- Rust workspace and non-parity crate Cargo manifests and the Rust lockfile.
- Rust schema exports under `rust/generated/schema` (SQL, `startup.json` and
  `source-only.json`). The Rust parity exporter writes these from the observed
  Go database. The Rust simulator consumes them.
- Only additions to existing `source_scope` lists in `formal/models.json` for
  eligible Rust files changed in the same PR. Mapping-only PRs run Go tests.

The Go test suite does not run the standalone `tools/catalogspec` generators.
Keep their catalog files, parity inputs, models, fixtures, scripts, workflow
changes, unknown paths, deletions and renames on the full Go path. Incomplete
diffs and classifier failures also run the suite. Narrow the list before adding
a Go dependency on a listed file. Required checks, Rust checks, formal checks
and Go reference comparisons still apply.

Run `python3 test/ci/test_go_test_scope.py` for local synthetic merge tests.
For the daily run, select `go-tests.yml` with `workflow_dispatch` on `develop`.
This always runs all eight shares on the dispatched SHA. The workflow has no
timer. Check the run history for the day before dispatching.

The eight jobs named `Go tests (…)` run without the race detector and measure
no coverage, because a full run does both.
`internal/server`, `internal/aws` and `internal/aws/catalog` are split by test name,
and `rest` is every package that no other job names, so a new package needs no
registration. When you name a package in a job, add it to `exclude` of `rest` as well.
The jobs run at the same time, and the slowest one takes about 12 minutes.

These jobs are not required checks: GitHub lets you merge while they run or after one
failed. Read a failure before you merge. If the test also fails on main, say so in the
pull request; otherwise fix the change or the expectation of the test.

## Full runs

A full run is a release or another manual run (`workflow_dispatch`). The release
workflow calls this workflow, so a release still requires one. Do not start one
for an ordinary change: its 36 jobs hold every hosted runner of the repository for
up to 45 minutes and keep the checks of all pull requests waiting. Its required
`ci` job passes only when `console-acceptance`, `checks`, every `go-test` shard,
`platform-audit` and `ssm-documents-browser` succeeded, and then runs
`make structure` too:

1. `checks`: the console, release and token script tests, the script gates of
   `make test-scripts`, the registered factory acceptance suites
   (`scripts/factory_acceptance.py`, which compiles and runs Go tests), the static
   binary, the five OS/architecture targets and the canonical Go govulncheck.
2. `go-test`: sixteen shards run the full-module race tests with `-coverpkg=./...`.
   Each shard runs its packages with `-p 1` and records its head and package list.
   `internal/server` is split into four shards, `internal/aws` into three and
   `internal/aws/catalog` into five: each lists the package's tests with
   `go test -list`, runs every fourth, third or fifth name with `-run`, and fails
   unless the verbose log shows that exactly those top-level tests ran. Every shard
   gives a package 15 minutes instead of the 10-minute `go test` default
   (`GOFLAGS=-timeout=15m`). The tests in the largest share of `internal/server`
   took 414 to 538 seconds together in four full runs of December 2026, a slow
   hosted runner has run the same tests 1.5 times slower, and the composition sweep, which more than one
   share holds a part of, grows with every service that adds a table. The tests of
   `internal/aws/catalog` take about 1,300 seconds together, and each new test
   shifts the shares, so slow tests can gather in one: of three shares, the largest
   took 600 seconds on an ordinary runner and passed 15 minutes on a slower one.
   The job's 20-minute limit still applies.
3. `platform-audit`: the actual platform hello-world lifecycle, participant browser,
   responsive reflow, the `make start` token check and the existing console
   accessibility audit. `console-acceptance` runs the focused service console checks,
   and `ssm-documents-browser` the sandboxed SSM Documents browser acceptance.
4. `ci`: merges the shard profiles, then runs unfiltered Cobertura conversion and the
   Go HTML coverage view. Both full-module statement coverage and source-line
   coverage must be at least 90%.

The real-binary/SDK/console/Scalar regression (`make e2e`) runs in the `e2e` job only
for releases and other manual runs, with the rest of a full run. Run `make e2e` locally
for the changes AGENTS.md names. The current source registers 80 Conformance cases
and 64 finite TLC baselines/547 named sensitivity counterexamples; only completed
exact-head runs count as verified. Official Google/Azure storage SDK acceptance runs
against local CLIs with pinned development dependencies and documented transport
limits; native HTTP and browser proof must not be labelled official SDK compatibility.

The `service-scripts` job of a manual run, and so of a release, starts every other
end-to-end script: `test/e2e/service_scripts.py` runs each Python file of `test/e2e`
against one build, three at a time, each for at most 300 seconds. It leaves out the
modules that other scripts import, the scripts that a workflow, `make e2e`,
`make audit` or `check.py` starts, and those in its `SPECIAL` table. A new script
needs no registration. The table says what the job does not have for a script; most of
these are run by hand, and the reason names the script or input that starts the others.
A second step of the job starts the scripts whose reason is `NEWER`, and the catalog
fixtures of the services that only the newer SDK of `tools/awsmodels/versions.json`
knows, in an environment with `test/e2e/requirements-newer-models.txt`
(`service_scripts.py --newer`).
`test/ci/release_pipeline.py` fails when a script of the table is gone or started
elsewhere, when a selected script would run nothing, when a switch of a selected
script (`add_argument("--name", action=…)`) is neither given by the runner nor listed
as a lesser mode, and when a Node.js file of the folder is neither started by a script
nor explained. It does not notice a check that a script turns on in another way, such
as an environment variable or an option that takes a value. The job is not part of the
required `ci` job; a failure fails the manual run. Many service documents and scripts
were written before this job and say that no CI step runs a script: that now holds only
for the scripts that are run by hand. To run some of them locally:

```bash
SIMULATOR_BINARY=dist/tenkacloud-simulator python -B test/e2e/service_scripts.py swf_workflow
```

Coverage generation and threshold checks are ordinary required steps of a full run. An absent,
empty, malformed or below-floor report exits nonzero. Regression tests exercise
both floors independently, repeated statement blocks and missing/invalid reports.
No source files or packages are removed from the coverage reports: `cmd/simulator`
and all internal packages are included. `check-coverage.py merge` refuses the shard
profiles unless every shard ran at the same head and the shards together list each
package of `go list ./...` exactly once. A split package passes only when its
shards share one test listing and together run each listed test exactly once.
Its regression tests cover a missing, repeated or unexpected package or test,
another head, mismatched modes and a missing profile. Foreign builds are compile checks, not
foreign-platform runtime tests. TLC is bounded checking, not an implementation proof.

The embedded CPython/WASI/stdlib and original rights inventory are verified offline
by tools/python/check.py. Race/SDK/browser tests execute actual Python with SQL,
check guest containment and cancellation, exercise atomic Lambda persistence and
compare independent team processes. The fixed JIT compiler may clean up asynchronously;
a deterministic compiler barrier checks that shutdown/client cancellation return
without waiting and that no runtime is published after Close. This is not a claim
that the finite object/stack models prove the Python interpreter or full AWS behavior.

The coverage step writes a table and PASS/FAIL result to `GITHUB_STEP_SUMMARY`.
A pinned `actions/upload-artifact` stores the raw Go profile, unfiltered XML, HTML
source view and Markdown summary for 14 days. Evidence is retained even after a
failed threshold check; uploading an artifact does not change the failed result.
Missing evidence cannot make generation or validation succeed.

The `e2e` job's safe-audit artifact also retains `reports/landing-topology/**` for
14 days, including after a failed E2E step. These are public landing-page
screenshots, layout/keyboard observations, pinned asset hashes and strict axe
findings from eight fresh anonymous desktop/mobile contexts. The helper receives
only a loopback endpoint, blocks API and external requests, and records no access
token, cookie value, request header or user resource data. Failure screenshots
mask editable fields; diagnostic errors retain their types rather than messages.
This is test evidence, not a release binary or certification of native
HTML-in-Canvas support. Artifact retention does not make a failed check pass.

The same artifact retains the login test's failure-only native-input reports and
incomplete-observer statuses for both insertion and native-clear cases, when
produced. This test starts its own disposable
instance with a fresh dummy token. Reports contain field-state booleans, bounded
request/response counts, HTTP status codes and exception types; they contain no
token value or hash, clipboard content, body, header, cookie or real user file.
Observer problems are reported separately and never replace the original test
failure. Diagnostic collection is not a real 1Password or Dia reproduction.

A later near-floor pass does not repair an earlier below-floor result. Add
meaningful native contract tests for uncovered behavior and verify a new single
full-module profile without exclusions or a lower floor. The DynamoDB storage
recovery tests exercise sanitized failures, unchanged owner/peer-region state,
authorization before corrupted-state access, and repaired native operations.
These injected SQLite faults test local persistence contracts, not behavior
observed on real AWS. Focused coverage differences are diagnostic evidence;
never merge them into a profile presented as a whole-suite result. The validated
shard merges in CI and the default module sweep are the exceptions, because `check-coverage.py merge` proves that
the shards ran every package once at the same head.

## Reproducing the Go gate locally

Run `make test` with a real Go 1.26 toolchain on `PATH` and
`GOTOOLCHAIN=local`, as CI does. An older `go` that switches itself to 1.26 runs
every test but fails the coverage run for a package without tests with
`go: no such tool "covdata"`, so the gate exits 2 with all packages `ok`.

The default module sweep (`test/ci/run_module_go_tests.py`) also splits the
three large packages by test name, but not into the shards of CI. It runs
`internal/server` in four parts and each sweep that refuses foreign state on its
own, and `internal/aws/catalog` in six parts, with 15 minutes for each part. It
runs `internal/aws` in three parts of 10 minutes. It verifies that each named
test ran and passed exactly once, except four opt-in integration tests of
`internal/aws`, which are skipped when their inputs are not set. The remaining
packages run with the race detector and their default deadlines. The existing
validator merges every profile before applying the same full-module coverage floor.
Focused CI invocations of `make test-go` retain their explicit package or
test filter. No test or test-internal deadline is removed.


## Why Code Quality upload was replaced

At head 7dfc3c8000be9abe047ce07156e0f8d929795fb6, both the PR and push runs
completed the actual tests and coverage checks, then failed with HTTP 404 from
`PUT /repos/susumutomita/TenkaCloudSimulator/code-coverage/report`. The report was
124,916 bytes; full-module statement coverage was 94.6% and source line coverage
was 1018/1124 (90.57%). The runtime token explicitly had CodeQuality write access.
The workflow used the current pinned official upload action and correct PR/head.

GitHub's [Code Quality coverage prerequisites](https://docs.github.com/en/code-security/how-tos/maintain-quality-code/set-up-code-coverage)
require repository enablement; its [enablement documentation](https://docs.github.com/en/code-security/how-tos/maintain-quality-code/enable-code-quality)
also specifies feature availability. A [maintainer response about the same 404](https://github.com/actions/upload-code-coverage/issues/16)
asks users to verify enablement and investigate continued failures. The available
connection cannot inspect that administration setting, so disabled service versus
entitlement/API access is not established by the 404 alone.

The Go test/coverage gates do not need this service. Following the user's CI
migration request, only the unavailable Code Quality upload and its extra token
permission were removed. This is not `continue-on-error`, a lower threshold, a
fake status or a ruleset bypass. Repository protections and external CodeQL/
GitGuardian checks are unchanged and remain authoritative for merge eligibility.

GitHub documents [workflow artifacts](https://docs.github.com/en/actions/tutorials/store-and-share-data)
as a way to retain test/coverage output, and [job summaries](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-commands#adding-a-job-summary)
as the native way to display Markdown in a workflow run. Those mechanisms expose
and preserve the same required local coverage evidence without calling Code Quality.

## Cloudscape / local catalog increment

The console has its own locked, development-only npm build in tools/console.
CI rebuilds the actual official component graph and original notices, compares
embedded assets/digests/inventories, and audits both console and Scalar dependencies.
Python remains only for active SDK/browser, coverage, build, formal and license
verification; it is not part of the runtime. SSM/CloudFormation/auth transaction
and isolation tests belong to the full-module race/coverage gates. StackOwnership
adds drift-reservation invariants and a required negative control to TLC.

The real-platform catalog runner and participant browser run only in a full run (a release or another manual run), in its `platform-audit` job: see test/platform/README.md. That job fetches immutable reviewed TenkaCloud/Challenge commits and installs only tools/platform/package-lock.json development dependencies; setup refuses to overwrite existing module directories. No catalog scripts or real AWS are run. A failed acquisition or lifecycle fails the full run. A pull request or a main push starts neither the runner nor the browser, so it cannot fail on them.
Remote checks remain authoritative only for their exact tested commit. Historical
reports below predate this increment and do not certify the changed working tree.

S3 versioning increment adds the enabled-history S3Versions model and a mandatory mutant that incorrectly guards bucket deletion using only current objects. TLC must reject that mutant with NoHistoryOrphans. This finite abstraction does not prove the implementation or model suspended versions/quota; native race/SQLite/SDK/browser tests cover those contracts. The browser audit now captures 23 states, including version settings, public-access confirmation, version table, bucket tag editor and mobile reflow. Existing 90% statement and unfiltered source-line floors remain unchanged.

Each `go-test` shard runs its packages with `-p 1`, on its own runner: several test binaries independently JIT-compile the fixed embedded CPython/SQLite WASM. Cross-package CPU competition caused non-performance containment tests to hit their existing execution deadlines on the cloud worker. Packages run sequentially; goroutine concurrency, race instrumentation, cancellation/deadline negative assertions and both 90% floors remain enforced. The positive four-invocation state-isolation test uses a supported15-second budget for two queued waves of fresh interpreter startup under race instrumentation; every payload must still be1. It is not a startup performance benchmark. No failed test is skipped or retried by CI.

## Responsive layout synchronization

The main f790403 run41706632955 passed Go/coverage/security but caught an SSM mobile width assertion immediately after viewport change/Cancel. Cloudscape processes resize asynchronously; E2E now waits up to3s for the exact document.scrollWidth<=innerWidth geometry to stay stable100ms. A real Chromium regression first observes temporary overflow, then waits for a delayed responsive update, and requires permanent1000px overflow at390px to fail. No width tolerance, ignored failure or coverage change is introduced. All viewport geometry assertions use this gate; persistent overflow reports geometry only, without text/input/token data.

IAM console increment: twelve actual-binary/SDK/browser E2E cases and28scoped axe/keyboard/reflow states now include local role creation/read/edit, existing-role selection and ZIP deployment. Conditional identity creation races must yield exactly one success without overwriting prior permissions; a delayed detail read must not replace a new role form. That legacy control flow remains as a regression. Native IAM is tested separately through real Query/SDK/Cloudscape, including service trust; STS remains unsupported.

Native IAM reference examples execute all nine Query operations. Native/legacy simultaneous name creation, retired ownership and policy rollback have Go race tests; the original legacy-browser flow is preserved separately. NativeIAMOwnership adds a two-name finite model and a mutation that removes the legacy ownership guard; it supplements, rather than proves, concrete transactional behavior.

The local SDK bridge tests exercise actual CPython, native SSM/S3 shared state, execution-role rather than caller authority, private-resource denial, two authenticated team processes, explicitDeny, frame/message/aggregate limits, unconsumed replies, canceled stdin/callback and four independent concurrent capability channels.

A required pinned-catalog subset rehearsal runs the unchanged original wp2shell handler (SHA2568d559b2b8ad72f7a281d3ef5cd3ba804d76cb01d6f2d45049baf56ee4c8a4f03) through real Python/SQLite and native role-bound SSM. The test-only projection excludes unsupported resources and supplies a dummy unavailable HTTP URL. It observes the original SQL/routing defects, then native SSM configuration changes produce400/401. This is explicitly not a full-template deployment, seven-check grading or permission to select the problem.

## Formal validation merge check

The standalone `Formal validation` job provides the stable required check;
its inventory/applicability contract is documented in
[formal-validation.md](formal-validation.md). On pull requests and main pushes
it only places the changed files against the registered models, so model changes
must be checked locally with `TLA_JAR=... make formal` as AGENTS.md requires. Releases and other
manual runs run all registered models and require the intended invariant
counterexamples: ten `Formal TLC shard` jobs each run every tenth registered case serially, in registry
order and with the unchanged 60-second per-case deadline. The `Formal validation`
job passes only when the gate tests and every shard succeeded and
`check-formal.py --combine` confirms that the shards together are one full
merge-gate run of the same head: every case exactly once, seed replays once and
identical inputs. The
placement is derived from `source_scope`; a changed implementation file that no
model names fails. This validates declared bounded correspondence, not Go
refinement or a review.
Read-only inspection on 2026-11-06 observed an active ruleset for `main` requiring
both `ci` and `Formal validation` from GitHub Actions. Those settings are separate
from this source change; no repository settings were changed here. A later base
update still requires integration review and fresh checks. Composio and alternate
settings routes are not used. A green workflow is distinct
from verified merge enforcement.


## Pinned TLC download transport

TLC runs only in Formal validation, for releases and other manual runs, where it
runs every registered model under `--merge-gate`; the `ci` job no longer
repeats the same registry without it.
The Formal validation invocation keeps the official `tlaplus/tlaplus` 1.7.4 release URL
and the repository SHA-256 check before Java. A transient transfer can retry at
most three times after the first request. Connection and per-transfer limits
are 10s/30s with a 60s retry window; the outer Ubuntu `timeout` sends TERM at
95s and KILL after a further 5s if required. These limits apply to download
transport, separately from unchanged model bounds and TLC deadlines.

The six required loopback tests run before Formal validation downloads the tool.
They read the actual configured command, refuse a TLC download in `ci.yml`, and verify 504 recovery, 403 refusal
without retry, exhausted retries, a shortened fixture-only outer deadline, and
rejection of dummy bytes by the real checksum checker before any Java/model run.
Checksum failure is outside the transport retry. Exhaustion or refusal remains
a failed job; no model run is inferred from another job. The local fixture used
a 0.2s outer deadline; full 95s expiry, SIGKILL fallback and real CDN availability
are not established by that fixture. Hosted checks validate the actual runner.

## Browser acquisition budgets

Every browser job (`console-acceptance`, `platform-audit`, `e2e` and `service-scripts`) installs the pinned Python test requirements, the complete
Playwright Chromium system dependencies (including fonts), and the matching
browser in separate required steps, with budgets of 3, 12 and 5 minutes. The
focused Japanese job has a 30-minute overall budget for build, acquisition,
acceptance and evidence upload. The individual maxima do not promise that all
steps can consume their full budgets simultaneously.

A failed acquisition step fails its job; skipped UI checks do not establish
acceptance. Browser test deadlines, dependency inputs, Action pins, permissions,
coverage floors and formal gates are unchanged. No package or browser cache,
alternate download source, or host-validation bypass is introduced.

The WAF increment registers ordered three-rule evaluation and seven required sensitivity controls in `formal/models.json`. Count continues, first Allow/Block terminates, live associations prevent ACL/stage deletion, and a load balancer takes its association with it. `WAFRateLimit` checks how a rate-based rule counts and forgets requests. See [the scope and limits](../formal/WAFRequestEvaluation.md); concrete SQLi matching and Go refinement are not proved.
