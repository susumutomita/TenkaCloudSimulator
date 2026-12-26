# Real TenkaCloud local integration

hello-world.ts imports the existing **real** TenkaCloud catalog acquisition, HostingService, HostStore and CloudFormationEngine. It starts two actual Go executables, distinct SQLite files and token authorities, then uses AWS SDK HTTP calls. Scoring is the platform's submission/ledger implementation, not a substitute presence check.

It is a development integration runner, not a production host adapter or native STS. The explicit synthetic STS routing seam selects a process by simulated team account, strips its routing placeholder before HTTP, and never contacts AWS. Native federation/CLI credential routes are unavailable. Only hello-world is selectable; the battle is filtered out. Original problem metadata/templates are not modified.

Reviewed versions for this run:

- TenkaCloud: f99b3d9a00076a2a5e97f1d4d9b0b20a7e02245c
- TenkaCloudChallenge: a749b142416770abee3f173673702c55df3856aa
- Simulator: this checkout (`git rev-parse HEAD`, plus any explicitly recorded local changes); CI builds and tests its exact target HEAD

With the platform's locked development dependencies available and Bun 1.4.4:

```sh
make build
TENKACLOUD_ROOT=/path/to/TenkaCloud CHALLENGE_ROOT=/path/to/TenkaCloudChallenge bun test/platform/hello-world.ts
```

The runner uses a disposable temp directory, the real hash/sealed catalog snapshot installer, host bootstrap and authenticated HTTP APIs. It creates/deploys/schedules an event; obtains the SSM flag with a participant-bound identity; checks private-output redaction and 403, cross-process participant/operator tokens 401, unique flags, other-team answer wrong with penalty, eight concurrent correct answers with exactly one award, final scores 100 and 95, and DeleteStack/DELETED. It destroys temporary state and stops children even on failure. Output never includes credentials or flags.

No AWS config, real credentials, catalog scripts, Docker, native federation or public exposure are required. Existing problem instructions still describe real AWS; a future production host adapter must present explicit local console/endpoint instructions and authenticated team routing before this is offered as an ordinary event.

## Participant-driven practice

```sh
SIMULATOR_PRACTICE=1 TENKACLOUD_ROOT=/path/to/TenkaCloud CHALLENGE_ROOT=/path/to/TenkaCloudChallenge bun test/platform/hello-world.ts
```

This imports/deploys/schedules the real hello-world automatically, then stays alive
for participant operations. Open the printed loopback portal. The two printed
**file paths**, not tokens, identify private 0600 JSON files with each team's
teamKey, local consoleUrl and participant consoleToken. Give each team only its
own file. The simple development portal explains the local workflow and submits
to the real authenticated platform API; it is not an AWS-console imitation.
Open the Simulator's actual Cloudscape Systems Manager UI, choose ap-northeast-1,
read the value, then submit in the practice portal. No expected answer is printed.
Ctrl-C tears down stacks, closes listeners/children and removes temporary files.
This is a disposable ten-minute local rehearsal, without production team proxy,
resume, token renewal or AWS federation. Do not publish these listeners.

CI and clean local setup can use the minimal development-only locked tools:

```sh
npm ci --prefix tools/platform --ignore-scripts --no-audit --no-fund
node tools/platform/setup.mjs /path/to/fresh/TenkaCloud
export BUN="$PWD/tools/platform/node_modules/@oven/bun-linux-x64/bin/bun"
export TENKACLOUD_ROOT=/path/to/fresh/TenkaCloud CHALLENGE_ROOT=/path/to/TenkaCloudChallenge
"$BUN" test/platform/hello-world.ts
/tmp/tcsim-tests/bin/python test/platform/browser.py
```

The checked-in tooling Bun binary package targets Linux x64 CI. Other development
hosts can use their own Bun 1.4.4 with the same platform dependencies. setup.mjs
creates resolution symlinks only if absent or already correct; it never replaces
an existing node_modules or platform source. Browser coverage drives both teams'
real Cloudscape login, Services/region navigation, SSM Overview value read and
practice portal submission, checks 100/95, no external requests, mobile width and
stack cleanup. Flags/tokens are never printed.

## The WordPress incident: import, seven flags and cleanup

`wp-lifecycle.ts` drives the original `wp2shell-friday-night-patch` through the
platform's own code: the catalog import, the stack deployment and teardown of its
deployment handlers, and the multi-flag scoring with its SQL repositories, here on
SQLite in memory. The same checkouts, tools and variables as above apply;
`SIMULATOR_BINARY` names another executable than `dist/tenkacloud-simulator`, and
with `WP_LIFECYCLE_TRACE=1` stderr also shows the stack trace of an error that ended
the run.

```sh
"$BUN" test/platform/wp-lifecycle.ts
```

**It is expected to end with status 1 today.** The JSON on stdout names every
capability that the original problem needs and does not get, and each step that was
not reached or not passed. A run in which anything was missing is never complete,
even when all later steps pass. As of the reviewed versions, missing are:

| Capability | Where |
| --- | --- |
| The local host offers the problem and scores multi-flag cloud problems | TenkaCloud |
| A template Description within the CloudFormation quota of 1,024 bytes (it has 1,105) | TenkaCloudChallenge |
| A value for the template parameter `FlagSeed` in `cfnParameters` of `metadata.json` | TenkaCloudChallenge |
| The trailing `/` of a request path in `pathParameters` of a `{proxy+}` route | undecided: the AWS documentation does not specify it |

To find the rest, the runner goes on after the first three with a named replacement
in memory: a shortened Description and a random value for that parameter. Everything
else, including the function code and the grader, is the original, pinned by SHA-256
and not copied into this repository. The platform must be at the commit above
without local changes.

Two processes hold a team each, with the same resource names in both. The runner
checks that no remediation flag is ready beforehand; reads the evidence, repairs the
site through SSM and WAF and calls the grader with the participant's identity only;
submits wrong, unknown, duplicate (eight at once) and the other team's answers; and
compares the ledger with the points in the metadata.

The evidence bucket is versioned, so CloudFormation cannot delete it while versions
remain. The runner records the version IDs when the stack is complete. After
`DELETE_FAILED` it deletes exactly those versions and one delete marker for each of
their keys. If the bucket holds anything else it deletes nothing and names the
unknown entry; the test puts one there to prove it. Flags and tokens are never
printed. `wp-lifecycle-report.mjs` holds the verdict and the ownership rule, tested
by `test/console/wp-lifecycle-report.test.mjs`.

The problem stays out of every catalog until this run is complete.

## CloudFormation and SDK coverage

After `make build`, run `python test/platform/sdk-lifecycle.py -v` with
`scripts/requirements-test.txt` installed. Each case uses a fresh authenticated
local simulator. Hosted CI runs it in the `platform-audit` job of a full run
(a release tag or a manual run), not on pull requests.

- Descriptions of 1,025 and 1,105 UTF-8 bytes must fail with a validation error
  and leave no stack, parameter, REST API or Lambda function.
- A 1,024-byte description must succeed. The SDK deploys the checked-in
  `examples/cloudformation-rest-lambda.json` application, reads its SSM
  parameter and calls its HTTP route. Changing a WAF rule from Count to Block
  makes that same request return 403. Removing the association restores access,
  and deleting the stack removes the application's resources.

These cases exercise an ordinary application. Replaying and grading external
security challenges are outside this check.
