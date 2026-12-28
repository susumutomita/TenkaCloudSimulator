# TenkaCloudSimulator agent contract

Normative rules for every agent, subagent, and reviewer. Read this file at the working base and any applicable nested AGENTS.md before edits. Keys below are acceptance criteria, not executable configuration.

```yaml
start:
  reconcile: [current main, code, tests, open/closed issues and PRs, live ownership]
  handoff_transport: agent-to-agent only; no routine human handoff or review; ask the owner only for missing scope or authorization
  handoff_required: [issue, base_sha, scoped_operations, owned_paths, acceptance_checks]
  public_contract_change_requires: [README.md, docs/design/0001-go-standalone.md]
  parallel_rules: docs/contributing/parallel-development.md
  parallel: independent worktrees; one active writer per shared file; fill available authorized capacity without duplicates or resource overcommit
  continue: consume results and start the next executable stage immediately; block only the affected work, record cause and resume condition, then advance other work
  progress_excludes: [polling, assignment alone, status reports]
  integrity: preserve history and unrelated changes; inspect uncertain outcomes before safe retry; never bypass access restrictions or read/write .env, credentials, or secret files/directories
  authorization: PR, push, merge, release, deploy, and cloud operations and external agent access or transfer each require existing scoped approval
architecture:
  rust: "rust/ is the rewrite agreed in #1214. Read #1225 first. All Go rules still apply. Keep rust.yml optional."
  artifact: standalone Go binary; embedded console, Scalar, SQLite, and pinned CPython/WASI; no host Python/Node/Docker, external DB, or real cloud runtime dependency
  core: provider-neutral storage and policy primitives; no provider dispatch or exercise IDs
  providers: concurrent, distinct protocols, models, namespaces, authorization, and UI; do not inherit AWS semantics
  aws: own IAM actions/ARNs and protocol/state; native and legacy ownership/mutation remain atomic; reject cross-adoption; own function state and restricted execution-role SDK bridge
  state: shared actual HTTP API and SQLite state across console/Scalar/SDK; preserve atomicity, foreign keys, and input bounds
  unsupported: reject unsupported operations and policy fields; no fake success or runtime claims for catalog metadata, stubs, mocks, or placeholder UI
  perimeter: numeric loopback and local token auth by default; no outbound cloud calls; distinct authenticated and selected exercise identities; participants cannot select admin
  tenant: one process, SQLite database, and token authority per team
  guest: deny host FS/env/process/network; maintain pinned runtime rights/provenance and negative containment tests; only trusted providers supply bounded capabilities and read-only modules; guests never select authority
  inference: only opt-in numeric-loopback Ollama or explicitly selected absolute-path Apple helper; no backend/cloud/synthetic fallback or prompt/response storage or logging
  bedrock: AWS owns wire shapes, bedrock:InvokeModel evaluation, and operator model mapping
  worker_boundary: Keep application names, artifact keys, commands, and release sequences in caller input or test fixtures. Define SDK operations and their owners in the AWS provider. Verify project routing with the standalone binary and test Logs routing independently of project ownership. The build catalog owns lifecycle and role snapshots, the worker transports requests, and the CLI accepts explicit grants. Test one unrelated workload with the minimum grants and one denied operation before claiming compatibility.
  boundary: TenkaCloudChallenge owns questions/scenarios/scoring/required capabilities; TenkaCloud owns platform integration; no problem-specific simulator logic
done:
  define_before_edit: official spec + issue -> operations, inputs, observable state, errors, cleanup, applicable entry points; evidence in existing issue, PR, or tests
  environment: actual simulator built from one candidate SHA; approved isolated hosted runner; no owner's Mac or live cloud
  quality: put a rule where the code cannot be built, started or registered without it (types, one shared handler instead of copies, the specification check at start, source_scope, a build that refuses the wrong shape); write a test only for behavior that structure cannot hold, one compact test per operation group
  verification: run the changed operations once against the built simulator; verify real behavior when it is the issue's deliverable
  ci_budget: a draft pull request runs no checks, so mark it ready only when it is finished and reviewed; the required checks then take two minutes: `make structure` and the placement of the changed files against the formal models; never add a test suite, a coverage floor or a new required job there; `go-tests.yml` runs every Go test beside them without being required, so read its failures before a merge
  optional_e2e: no blanket merge gate for make e2e, browser, Scalar Send, or Terraform; run only if specifically requested or needed to demonstrate a claimed behavior; do not claim skipped coverage
  checks:
    always: make before-commit (format, vet, build, start, embedded assets)
    on_demand: make test, make e2e and full CI runs belong to releases and to a stated doubt, not to every change
    model: TLA_JAR=... make formal
    finder_fixer: docs/contributing/software-factory.md; register independent acceptance before claim; run make test on clean exact HEAD and include acceptance report in independent review
    invalid_evidence: [required check failed or not run, required test skipped or missing, failed cleanup, stale SHA, altered log, weakened regression]
  claims: cross-build != cross-platform execution; bounded model checking != implementation proof; optional skills/role prompts != gates
  worker_receipt: [candidate_sha, operations, compatibility, commands_and_evidence, passed_failed_not_run_not_applicable_with_reason, blockers, next_step]
  merge: integration owner verifies independent agent review of exact SHA + required CI, then normal authorized merge per service or agreed scope
  after_merge: verify remote merge and main; repeat impacted checks if tested source changed; only then report done; no service-wide claims from partial coverage
```
