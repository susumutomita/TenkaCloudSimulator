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
- Start-up must store no row. Three catalog tests and `test/e2e/pcs_queue_associations.py` require a fresh store to hold zero rows in `aws_catalog_resources` and the sequence `(1, 1)`.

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
- Hosted CI requires 90% line coverage of the whole module (`scripts/check-coverage.py`). Remove a branch no request can reach instead of testing it for the number.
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
