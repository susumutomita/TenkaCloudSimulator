# Closing a per-service issue in TenkaCloudSimulator

`<scratch>` below is any directory outside the repository. Facts from closing the first per-service issues (AWS X-Ray, Amazon S3 Glacier, AWS Private CA). Paths are relative to the repository root.

```
GO=$(ls -d "$(go env GOMODCACHE)"/golang.org/toolchain@*go<version in go.mod>*/bin/go)   # the toolchain named by `go` in go.mod
PY=<virtualenv>/bin/python                                                                 # boto3 and botocore at the versions below
```

- Go: `go.mod` names the version (`go 1.26.3` at the time of writing). A `go` on `PATH` that is older or newer than that builds with the wrong version. Go downloads the matching toolchain into `$(go env GOMODCACHE)/golang.org/toolchain@*`; use the `bin/go` of the directory that matches `go.mod`.
- Python: `tools/awsmodels/extract.py` refuses to run unless botocore equals its `PINNED` constant (1.41.6 at the time of writing); `scripts/requirements-test.txt` pins boto3 (1.42.0). Create a virtualenv and install those exact versions: `python3 -m venv <dir> && <dir>/bin/pip install boto3==1.42.0 botocore==1.41.6`. The e2e scripts must run with the same virtualenv.
- Node: `tools/console/node_modules` must be installed (`npm ci` in `tools/console`) before the console build and tests.

## 1. Files that change, in order

| Order | File | Why |
| --- | --- | --- |
| 1 | `internal/aws/catalog/services_*.go` (the `var <service> = &Service{...}`) | Bind operations in `Ops`, state the limits in `Bounds`. |
| 2 | `internal/aws/catalog/<service>_*.go` (new) | Native handlers, schema constant, validation. |
| 3 | `internal/aws/catalog/engine.go` `New()` | Create the service's tables (only if it has its own tables). |
| 4 | `internal/aws/catalog/selection.json`, `models/<model>.json` | Generated: bound operations and their official shapes. |
| 5 | `internal/aws/catalog/<service>_*_test.go` (new), existing tests that pin the old 501 list | Behaviour tests. |
| 6 | `docs/aws-catalog-services.md`, `internal/server/apidocs/catalog/<model>.json`, `index.json` | Generated from the spec. |
| 7 | `test/e2e/catalog_fixtures/<model>.json`, optional `test/e2e/<service>_*.py` | SDK lifecycle with pinned boto3. |
| 8 | `tools/console/src/<panel>.jsx`, `<panel>.mjs`, `tools/console/src/catalog.jsx`, `tools/console/test/<panel>.test.mjs` | Console panel, pure helpers, registration, unit test. |
| 9 | `internal/server/web/app.js`, `tools/console/bundle-digests.json`, `tools/console/bundle-inputs.json` | Generated bundle. |
| 10 | `formal/<Model>.tla`, `formal/<Model>.cfg`, `formal/models.json`, `scripts/formal_model_gate.py`, `scripts/test-formal-gate.py` | Finite model, registry, gate. |
| 11 | `docs/aws-<service>.md`, one bullet in `README.md`, one Japanese paragraph in `docs/design/0001-go-standalone.md` | A public contract change requires all three. |
| 12 | `formal/applicability.json` | The pull request author writes it with `python3 scripts/check-formal-applicability.py init --base <sha>` and validates it with `check --base <sha>`. |

## 2. Where a handler and a table are registered

- The service list is the slice in `internal/aws/catalog/services.go`. An existing service needs no change there.
- A native operation is one `Ops` entry: `{Name: "<Operation>", Kind: Native, Handle: fn}` with `fn func(q *request) (map[string]any, error)`.
- Generic kinds (`Create`, `Read`, `List`, `Update`, `Delete`, `Put`, `Tag`, `Untag`, `ListTags`) take `Resource`, `Lookup`, `LookupAlt`, `Fields`. `Check func(input map[string]any) error` runs for every operation kind, `Native` included, before `Handle` and before authorization, and sees only the input.
- Every official operation that has no `Ops` entry answers HTTP 501 `UnknownOperationException` without further code.
- Handler order: validate input, `q.authorize(arn or "*")`, read, then `q.commit(func(tx *sql.Tx) error {...})` for writes.
- Faults: `invalid(format, args...)` for the service's validation error; `&fault{kind: "notfound"|"conflict"|"limit"|..., code: "<ModeledException>", message: "..."}` for the rest. A plain `error` becomes HTTP 500.
- Output: project through the official output shape (`enc.project(q.official.Output, value, 0)`), so only modeled members leave.
- Shared rows live in `aws_catalog_resources` through `insertRow`, `updateRow`, `deleteRow`, `findARN`, `list`, `nextSeq`, `nameTaken`. Generic tag operations work on any such row by ARN. Stored numbers come back as `json.Number`.
- Own tables: a schema constant in the service file with `CREATE TABLE IF NOT EXISTS`, executed in `engine.go` `New()` inside `for _, spec := range services` under `if spec.Model == "<model>"`.
- The store uses one SQLite connection with `foreign_keys(ON)`: `ON DELETE CASCADE` works, and `INSERT ... ON CONFLICT ... RETURNING` works.
- Start-up must store no row. Three catalog tests require a fresh store to hold zero rows in `aws_catalog_resources` and the sequence `(1, 1)`.

## 3. Regeneration, in this order

```
CATALOG_WRITE_SELECTION=1 $GO test ./internal/aws/catalog -run TestSelection     # selection.json
$PY tools/awsmodels/extract.py                                                   # models/<model>.json
CATALOG_WRITE_DOCS=1 $GO test -count=1 -run 'TestServedReferenceMatchesEmbeddedOfficialModels|TestServiceTableMatchesReviewedSpecifications|TestConsoleDescriptorFixtureIsFresh' ./internal/aws/catalog/
node tools/console/build.mjs                                                     # app.js, bundle-digests.json, bundle-inputs.json
python3 -B scripts/check-assets.py
CGO_ENABLED=0 $GO build -trimpath -ldflags='-s -w' -o dist/tenkacloud-simulator ./cmd/simulator
```

- The third command writes `docs/aws-catalog-services.md`, `internal/server/apidocs/catalog/<model>.json`, `index.json` and `tools/console/tests/fixtures/catalog-descriptors.json`. Run the same four tests again without the variables to confirm nothing is stale.
- Any change to a `Bounds` string requires the third command again.
- Any change under `tools/console/src` requires the bundle build and a new binary before the e2e.
- `dist/` and `reports/` are never committed.

## 4. Formal model

1. Write `formal/<Model>.tla` and `formal/<Model>.cfg`. The `INVARIANT` lines of the cfg must equal `properties` in the registry entry.
2. Append one entry to `models` in `formal/models.json` (top-level keys `version`, `tool`, `models`). Fields: `id`, `model`, `config`, `bounds`, `properties`, `limits`, `source_scope`, `mutants`. Rewrite the file as exactly `json.dumps(data, indent=2, ensure_ascii=False) + '\n'`.
3. A mutant is `{"id", "edits": [{"old", "new", "count"}], "expect_invariant"}`. `old` must occur exactly `count` times in the `.tla`. The mutated model must end with TLC exit code 12 and `Invariant <expect_invariant> is violated`; the base model must print `No error has been found`.
4. Append to the end of `scripts/formal_model_gate.py`: `BASE_MODELS.add('<Id>')`, `BASE_INVARIANTS['<Id>'] = {...}` (all properties), `REQUIRED_MUTANTS['<Id>'] = {...}` (mutant ids), `REQUIRED_SOURCE_SCOPES['<Id>'] = {...}` (equal to the registry `source_scope`).
5. Add the id to the explicit set of registry ids in `scripts/test-formal-gate.py` (the assertion on `{model['id'] for model in registry['models']}`).
6. `source_scope`: every changed implementation, test and fixture path must be in some model's `source_scope`, or the applicability check fails. A path that is in any model's scope must be declared `modeled`. Only these have a non-formal disposition: `README.md` and `docs/**` (documentation); `formal/models.json`, `scripts/formal_model_gate.py`, `scripts/test-formal-gate.py`, `.github/workflows/**` (formal infrastructure); `tools/console/**`, `internal/server/web/**`, `internal/server/apidocs/**` (presentation); tests and fixtures by pattern (test support). `internal/aws/catalog/*.go`, `selection.json`, `models/<model>.json` and `formal/*.tla|cfg` have none and must be modeled. Shared files such as `engine.go`, `services_ops.go`, `selection.json`, `catalog.jsx`, `app.js`, `bundle-*.json`, `apidocs/catalog/index.json` and `aws_catalog_fixtures.py` are already in other models' scopes.
7. Run one model with its mutants, from the repository root. The jar is the TLC release whose SHA-256 is in `formal/tla2tools.sha256`; verify it with `sha256sum` before use. The repository runs all models through `make formal` (`scripts/check-formal.py`, which needs `TLA_JAR` set to the jar), and has no single-model entry point. To run one model, write a short script (outside the repository) that imports `scripts/formal_model_gate.py` and, for the entry of `load_registry(root)` whose `id` matches, runs the base `.tla` and one `apply_mutant(source, id, mutant)` text per mutant through `java -cp <jar> tlc2.TLC -workers 1 -metadir <dir> -config <cfg> <tla>` (the `.cfg` copied next to each `.tla`), then checks each result with `validate_result(returncode, output, expected_invariant)`; the base model passes `expected=None`. Every case must pass.
8. Run the gate's own tests: `python3 -B scripts/test-formal-gate.py` (204 tests). `FORMAL_GATE_TEST_WORKERS=2 python3 -B scripts/test-formal-gate.py` runs the same tests in two processes and prints one summary line at the end.

## 5. Tests and e2e

```
$GO test -race -count=1 -run 'Test<Service>' ./internal/aws/catalog/
$GO test -count=1 -coverprofile=<scratch>/catalog.cover ./internal/aws/catalog/   # whole package, 2 to 4 minutes
$GO tool cover -func=<scratch>/catalog.cover | grep <service>_
gofmt -l internal/aws/catalog/ ; $GO vet ./internal/aws/catalog/ ./internal/server/...
$GO test -count=1 -run 'TestApplicationScalingServedReference|TestCatalogDescriptorsAreServedApartFromCapabilities|TestCatalogQuery' ./internal/server/
node --test tools/console/test/<panel>.test.mjs
$PY -B test/e2e/aws_catalog_fixtures.py <model>          # needs dist/tenkacloud-simulator
$PY -B test/e2e/<service>_*.py
```

- Test harness: `newHarness(t, <service>)` gives `h.db`, `h.now` (settable clock), `h.policy.deny["<prefix>:<Operation>"]`, `h.policy.calls`. `newHarness(t)` without a service binds all services.
- Storage faults: `sweepFaultsMode(t, mode, setup)` in `sqlfault_test.go` reruns the operation on a fresh database once per driver operation, failing a different one each time. `faultAtomic` requires every table unchanged after a failed run, `faultRecover` requires a fault-free retry to succeed, `faultReported` only requires the error to surface. The callback must return an error for a failed request.
- Damaged rows: `inject(t, h.db, "<SQL>")`, then assert HTTP 500 and that the row is left as it was.
- A full hosted run (release tag or manual run) requires 90% line coverage of the whole module (`scripts/check-coverage.py`). The quick run of a pull request runs no Go test and measures no coverage (see [CI](ci.md)). `make before-commit` on the exact head runs the race tests and checks the 90% statement floor; the line floor is checked only by a full run, so measure the lines of the files you add. Remove a branch no request can reach instead of testing it for the number.
- Console unit tests are listed one by one in `.github/workflows/ci.yml`; a new test file runs in CI only after it is added there.
- A standalone `test/e2e/<service>_*.py` is not run by `test/e2e/check.py` or CI unless wired in. `aws_catalog_fixtures.py` runs every fixture under `test/e2e/catalog_fixtures/`.
- A fixture that needs run-time values (current trace IDs, time windows) gets them through a hook in `test/e2e/aws_catalog_fixtures.py` keyed on the model name.

## 6. Pitfalls that were hit

- A row inserted at start-up (a built-in default resource) broke `TestJSONInputIsValidatedAgainstOfficialConstraints`, `TestAuthorizationPrecedesDisclosureAndMutation` and `TestSecurityServicesRefuseUnsupportedEffectsBeforeStoring`, which count all rows of `aws_catalog_resources`. Focused `-run 'Test<Service>'` runs did not show it; only the whole package did. Serve a built-in resource from code and store it on its first update.
- A built-in resource that is not stored cannot be reached by the generic tag operations. Refuse its ARN with a `Check` hook so the answer does not depend on whether it has been stored.
- `-run 'Test<Service>'` does not run the generator checks (`TestSelection`, `TestServedReference...`, `TestServiceTableMatches...`, `TestConsoleDescriptorFixtureIsFresh`). Name them.
- `models/<model>.json` holds shapes only for bound operations. Check the names of unbound operations against the pinned botocore model before writing them in docs.
- Test helpers share the package namespace with production code: a helper named like a production function or variable does not compile.
- A fault kind is resolved to an exception the operation declares. On `CreateSamplingRule`, which does not declare `TooManyTagsException`, the tag-limit kind resolved to `RuleLimitExceededException`. Use `invalid(...)` or an explicit `code` when the family default is not the documented error.
- A primary key can hide a missing duplicate check: test a duplicate through the API and assert the error code.
- `exactlyOne` maps a `UNIQUE` violation to a conflict fault, and `q.commit` maps "exactly one" errors to a conflict fault. Use both instead of hand-written checks.
- Hand-computed epoch constants in a console test were wrong. Compute them with `Date.UTC(...)` or `date -u -d ... +%s`.
- Cloudscape table columns without `minWidth` break words such as "Fault" and "In progress" in the middle at 1440 px. Check the panel in a browser at 1440x960 and 390x844.
- TLC state space: two Regions, two traces, two segment IDs and a three-step clock finish in about 10 seconds; each mutant must finish inside the gate's per-case budget.
- `python3 -B scripts/test-formal-gate.py` is slow on a loaded 4-core machine: a serial run took longer than 30 minutes (110 of 204 tests), and a run with `FORMAL_GATE_TEST_WORKERS=2` took 2315 seconds. Allow up to two hours, and do not edit `formal/` or `scripts/` while it runs. It copies `formal/` and reads the registry; it does not read Go sources.
- A mutation-testing script that edits sources in place leaves a mutation applied if the process is killed. Keep a snapshot next to the script, restore in `finally`, and compare sources with the snapshot before each run and before committing.
- `pip download` writes into the current directory. The shell's working directory is reset between calls and can be another worktree; pass absolute paths and `-d <scratch>`.
- The pinned virtualenv has no Python Playwright. Browser checks can use Node Playwright with a Chromium binary. Log in with `POST /_simulator/login` (form field `token`, answer 303), then open `/_simulator/console/#/catalog`.
- `make before-commit`, `make e2e`, `make formal` and `go test ./...` take all four cores for a long time; run them only when the machine is free.

## 7. Review findings that blocked a merge

- State machines, transition tables, enums and limits come from the pinned botocore model's documentation strings or an official page you read; never widen or guess them. A transition table that allowed two transitions the reference does not list, while its docs called them documented, was rejected. Version upgrades and downgrades follow the documented upgrade paths, not only the list of valid values.
- After any change to a service's Bounds, run the regeneration in section 3, then the whole catalog package (`go test -count=1 ./internal/aws/catalog/`, about 3 minutes) before every push.
- `make before-commit`: put the Go toolchain of `go.mod` first on `PATH` as well as passing `GO=`; `scripts/factory_acceptance.py` calls plain `go` and fails on an older one.
- Run `gofmt -l` on changed Go files before committing. Remove `__pycache__` directories under `scripts/` and `formal/` before the applicability check; it refuses ignored files there. It does not look at `test/`, but remove them there too so that nothing stale is left.
- Console unit tests go on the command line of the existing ci.yml step "Check native catalog service panels"; add no step and change nothing else. A model the console navigation does not know needs an entry in `tools/console/src/aws-navigation-coverage.mjs`, or the step "Check new AWS console coverage dispositions" fails with `Unreviewed model:<id>`.
- The console must list what the API lists. The generic catalog descriptors (`internal/aws/catalog/describe.go`) leave out operations bound to a custom `Handle`, so a native list operation needs a panel that calls it, follows its `NextToken`, and a test that drives it. A console that showed "(0)" while the API returned rows was blocked.
- Start-up writes no row into `aws_catalog_resources` (see section 6).
- Upgrades: rows stored by the previous release of the service must still load, and start-up must never fail on a stored row. Test with rows written exactly as the previous code wrote them. Do not silently promote an old row to a state the new rules refuse; validate it on read or report it.
- IAM actions per operation come from the service authorization reference (`https://servicereference.us-east-1.amazonaws.com/v1/<service>/<service>.json`): check exactly the actions it lists, no more and no fewer. An extra `TagResource` check on a create operation was blocked.
- Where an operation takes a role the service will assume (`RoleArn`, `ServiceRoleArn`, `ExecutionRoleArn` and the like), the reference lists `iam:PassRole` as a dependent action. Check it on that role, as `internal/aws/catalog/firehose_delivery.go` does, with allow, deny and explicit-deny tests.
- The HTTP status of each error comes from the API reference's Errors section. Some services answer `AccessDeniedException` with 400, not 403: add the model to `accessDeniedIsBadRequest` in `internal/aws/catalog/engine.go`. The engine and the served reference both take the status from it.
- Error codes in Bounds and docs are the ones the code returns; reviewers compare them.
- Concurrency: a value read outside the write transaction must not decide what that transaction writes (next revision numbers, counters, "first export"). Do the generation-checked update first or read again inside the transaction, and test the operation from many goroutines expecting no 500. Two reviews blocked on HTTP 500 from concurrent updates.
- An operation that authorizes a row it read outside the write transaction checks, inside the transaction, that the row is still the same one (compare its id) and answers NotFound if it was replaced. Test it by swapping the row from the authorizer hook.
- Never call the authorizer, a decision snapshot or anything else that reads the store from inside a write transaction: the store has one connection, so the request deadlocks and every other request stalls. Take the snapshot before the transaction, as the pcs, ce and ses handlers do, and test with a real participant identity through the server, not only an in-memory snapshot.
- A limit that counts live resources counts them inside the write transaction, from stored state evaluated at the engine clock, without doing other resources' work as a side effect (see `emrLive` in `internal/aws/catalog/emr_cluster.go`).
- Validate at write time what you later depend on: values a later operation cannot handle are refused with 400 `ValidationException` when stored, not 500 when used.
- A run that fails or is cancelled leaves the destination as it was (a `SAVEPOINT`, or a staging key moved at the end), with a test that fills the store or forces the failure midway.
- Test fixtures must not look like real credentials (private keys, passwords, tokens); generate them at run time. A secret scanner flagged literal test keys and the history had to be squashed.
- Caps and default page sizes only where the model or the API reference states them; otherwise label the simulator's choice as such in Bounds and docs. Never stop a paginated list at a cap without a `NextToken` or a documented truncation.
- A documented quota (the service's endpoints and quotas page) is not a simulator choice; check that page and cite it before calling a limit unverified.
- Return the documented default of an optional member the caller omitted.
- Do not be stricter than AWS: when the model or docs say a member "is only applicable" to a mode, accept and echo it in the other modes. What Describe returns must round-trip through Update. Validate what the model does constrain (required members, length, patterns such as TagKey `^(?!aws:).+`, cross-member rules in the docs).
- Look a resource up only by the identifier the operation documents (a DomainId by id, a ProjectName by name, an ARN by ARN). A generic "arn or name or id" match deleted the wrong resource.
- Time-dependent rules (terms, renewals, waits) must hold after a renewal or a second period; test the clock well past one period.
- Tests that compare stored timestamps use a clock with non-zero milliseconds, or a revert to millisecond comparison goes unnoticed.
- Arithmetic and parsing edge cases: overflow at the minimum integer, every element of a set type-checked before short-circuiting, a byte-order mark or text before an XML root.
- A JSON value read with `json.Decoder` is complete only when a second `Decode` returns `io.EOF`; `More()` does not prove the input ended (`{"a":1}]` was accepted).
- Check that a parsed node exists before dereferencing it (a template parameter without Type crashed a handler).
- A list built from a join must not repeat a row (two targets with one ARN listed a rule twice and used up page slots); deduplicate before paging.
- Every Native output goes through the protocol projection (`enc.project` of the official output shape): a rest-json timestamp written as an ISO string broke the console, which expected epoch seconds. Test the wire type of each timestamp.
- Name only operations the pinned model has. An operation absent from the model gets 400 "Unknown operation", not 501; a doc that promised 501 for absent operations was blocked.
- Check the service's end-of-support, discontinuation and version deprecation pages: refuse what AWS no longer lets customers create, and record the official dates in the docs page.
- Each hand-written validation rule (regular expression, character class, length rule) needs a test that fails when the rule is loosened.
- The console handles every documented response, including 204 with an empty body, and its test drives that path.
- Console paging: keep the first page tokenless, store each returned `NextToken` at the next page's index, and test Next twice.
- Deleted rows kept for Describe need a retention bound stated in Bounds, or they are removed.
- A claim that something "is covered by tests" (in `formal/models.json` limits, Bounds, docs or the PR body) needs a test that fails when that behaviour breaks; a claim whose only test looked at a different state was blocked.
- Formal model: each property listed in `formal/models.json` is checked by an invariant that a registered mutant breaks; a mutant that drops the property must fail TLC.
- A formal invariant that every action keeps `UNCHANGED` (for example a peer Region frame) is vacuous: give an action a way to break it, with a mutant, or do not claim the property.
- The formal gate (`run_suite` in `scripts/formal_model_gate.py`) gives every TLC case 60 seconds with `-workers 1`, and `formal.yml` runs TLC only on tags or by hand, so a slow model passes the pull request's CI and breaks the release. Keep the base model and every mutant well under 60 s (aim for under 20 s) and record the times in the PR body. A model that took 11 minutes was blocked.
- An e2e script that no CI step runs is stated as run by hand in the docs and the PR body.
- Record `make before-commit` on the final head in the PR body (commit and result), not in a comment.
- "Closes #N" only when the issue's own contract and comments are met in full, including its P3 evidence; otherwise "Part of #N" with the reason.
