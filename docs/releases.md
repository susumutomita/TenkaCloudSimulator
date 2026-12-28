# Standalone binary releases

A manual run of `release.yml` on `main` runs the complete existing CI workflow
(including browser/SDK, coverage, security and bounded formal checks) and builds
artifacts. With `publish` selected it then waits for [the approval of the owner](#who-can-release),
creates the `vX.Y.Z` tag and publishes the artifacts to a GitHub Release. Without
`publish` it builds reviewable candidates only, on any branch. Prerelease suffixes produce
prereleases. The separate publication job alone has `contents: write`. Publication also
requires the reusable immutable-head Formal validation workflow, including its
exact applicability and negative-control gates. A pushed tag starts nothing.

```sh
gh api -X POST repos/susumutomita/TenkaCloudSimulator/actions/workflows/release.yml/dispatches \
  -f ref=main -f 'inputs[version]=vX.Y.Z' -F 'inputs[publish]=true'
```

The run takes the commit that `main` has at that moment and keeps it, whatever is
merged meanwhile. A run that fails a check or is rejected leaves no tag. The rerun
rules below also apply; a repeated `publish` asks for the approval again and keeps
the tag that it made. Existing
releases are never overwritten; a retry after publication must be reviewed.
The initial proposed stable version is `v0.1.0`; it is not a published release.
Do not select `publish` without explicit authorization for that version/source.

## Who can release

Only the owner of the repository. Anyone who may write to it, a program included,
can start the workflow, but it publishes nothing until the owner opens the run, compares
version and commit, and presses *Review deployments*, *release*, *Approve and deploy*.
GitHub waits 30 days for that, but the built artifacts are kept for 14. While a run waits,
the next one on `main` does not start; *Reject* ends it without a tag.

These settings of the repository do that. The workflow refuses to publish if the
first one is missing.

| Where | What |
| --- | --- |
| *Settings*, *Environments*, `release` | The owner is the only required reviewer. *Prevent self-review* is off, because the owner starts the run as well. *Allow administrators to bypass* is off. Only the branch `main` may use it |
| *Settings*, *Rules*, a ruleset for all tags | Nobody creates, moves or deletes a tag. Only *Deploy keys* may bypass it |
| *Settings*, *Deploy keys* | One key with write access. Its private half is the secret `RELEASE_TAG_KEY` of the environment `release`, and nowhere else. A second key with write access could make tags too |
| *Settings*, *General*, *Releases* | Published releases are immutable |

They do not stop a program that is signed in as the owner with full access, such as
`gh` on the owner's own computer: it can approve a run or change these settings.

## Asset contract

Each release contains these uncompressed executable files:

- `tenkacloud-simulator_linux_amd64`
- `tenkacloud-simulator_linux_arm64`
- `tenkacloud-simulator_darwin_amd64`
- `tenkacloud-simulator_darwin_arm64`
- `SHA256SUMS` (SHA-256, two spaces, basename; includes all four binaries and BUILDINFO)
- `BUILDINFO.json` (full source commit, version, toolchain and build options)

Consumers resolve a compatible stable release, fetch its checksum file and
matching binary, verify SHA-256 before execution, and apply executable permissions.
A host may retain the selected version/checksums in its local lock and update it
explicitly; simulator releases do not require host-source version/hash changes.
Checksums detect corruption, not a compromised publisher. No artifact here is
signed or notarized. Darwin execution and Gatekeeper behavior require actual
Mac testing; cross-compilation does not validate them.

## Host compatibility contract

BUILDINFO declares integer `host_protocol: 1`. It describes the launcher contract:
`--listen`, `--state` and `--token-file`, numeric loopback/local token authority,
health/capability control APIs used by the host, and graceful SIGTERM shutdown.
An incompatible launcher/control-API change must bump this protocol; a release
version change alone does not require a bump. Hosts reject unknown protocols
before running a downloaded binary, then still perform their live capability
preflight. This metadata declaration is not proof of full service compatibility.

This protocol does not guarantee SQLite downgrade or rollback compatibility.
Hosts must not silently execute an older binary after a newer binary has touched
persistent state. The same-release checksum manifest detects corruption or
mismatches, not a compromised publisher replacing both binary and manifest;
locally locked hashes detect later same-version replacement.

After verifying the downloaded release checksums, each native smoke job runs
the selected executable with an empty PATH. Its help must declare the SDK
routing and storage options (`aws-route`, `aws-emulator-dir`, `aws-sdk-dir`,
`ssm-key-file`), the `entra-graph register-application` command and the
`entra-saml` switch `wait-for-sp`. Each help command must exit successfully.
The job records the tested binary's SHA-256 and continues with the existing
startup, authentication and restart checks. These checks do not exercise
a delegated deployment or a federated sign-in.

GitHub cancels a native smoke job when no hosted runner takes it, most often
for macOS on arm64. The workflow then publishes nothing. When the run has ended,
list every job that did not succeed:

```sh
gh run view <run> --json jobs --jq '.jobs[]
  | select(.conclusion != "success" and .conclusion != "skipped")
  | "\(.name): \(.conclusion), \(.steps | length) steps"'
```

If every line is a native smoke job that was cancelled with 0 steps, and no
release or draft exists for the tag, `gh run rerun <run> --failed` repeats those
jobs and publishes after they succeed. The tag, the commit and the built
artifacts stay the same. The command repeats every unsuccessful job, so do not
use it when the list has another job: that failure is a defect to correct.

One other case may be repeated: `publish` alone failed with `HTTP 403: Resource
not accessible by integration`, and no release or draft exists for the tag.
As observed with v0.3.6, GitHub refuses the token of a workflow a release whose
target commit has a workflow file that is on no branch with the same path and
content: its `publish` still passed the commit as `--target`, and `main` had
changed `ci.yml` after the tagged commit. After a branch had the `ci.yml` of the
tag again, repeating `publish` succeeded. A rerun uses the workflow of the
commit that it started with, so a correction on `main` does not reach it.

## Prepare from a fixed source

Use Python 3.11+ with tarfile's data filter and Go 1.26.12. The repository embeds
its runtime/UI assets. Building needs the Go modules cached or registry access;
running the binary needs no Go, Python, Node, Docker or external database.

```sh
python3 scripts/build-release.py --ref <full-commit-or-tag> --version v0.1.0 --output dist/release
(cd dist/release && sha256sum --check SHA256SUMS)
```

The script extracts a Git archive of the resolved commit, so uncommitted local
source changes never enter artifacts. It verifies embedded assets and module
checksums and builds with CGO disabled. Workspace/user Go configuration, ambient
build flags and automatic toolchain selection are disabled; the pinned toolchain
is checked inside the extracted source. It refuses nonempty output directories.
Failed builds leave partial candidates that must not be published.

Before publication, run `make before-commit`, `make test` and required repository acceptance
gates on the exact release source, inspect the artifact BUILDINFO and checksums,
and smoke-test each platform where possible. Review the normal CI and formal
workflow for the exact source commit; the release workflow reuses CI rather than replacing its gates. Never move an existing tag. Publication checks the
remote tag (including annotated tags) against the built source before draft
creation, again before making it public and once more afterwards. This detects observed tag movement;
the [ruleset for tags](#who-can-release) prevents it. If only the last
check fails, the release is already public and a rerun cannot repair it: check
the tag by hand, and return the release to draft if the tag is wrong.
Upload the six files together to the matching GitHub Release only after approval.
Do not substitute a CI artifact URL for an official release asset URL or claim
that a local candidate has been published.
