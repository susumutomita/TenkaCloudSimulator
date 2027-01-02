# Start the local simulator

From the source checkout, with Go1.26 installed:

```sh
make start
```

This builds **current source** and runs the simulator in the foreground at
`http://127.0.0.1:4566/_simulator/console/`. Authentication is enabled. On an
interactive stdout terminal with `CI` completely unset, startup displays the
operator token for sign-in and saves the same value in `./simulator-token`.
Redirected output, pipes, `/dev/null` and CI output contain the file location and
sign-in guidance but no token value. Even `CI=''` or `CI=false` suppresses it.
Protect terminal scrollback/screen recordings containing the deliberately shown
token, and never share the operator token with participants. Integrations should
read the private file without logging its contents.

## State, token and overrides

Default paths are relative to the checkout root, including `make -C <checkout>`:

| Setting | Default | Meaning |
| --- | --- | --- |
| START_LISTEN | 127.0.0.1:4566 | Numeric loopback address/port only; IPv6 loopback is also accepted |
| START_STATE | ./practice.db | Persistent SQLite state; reuses the existing file |
| START_TOKEN_FILE | ./simulator-token | Existing private regular file is reused, without token rotation |
| GO | go | Go executable name or exact path; paths containing spaces are supported |

```sh
make start START_LISTEN=127.0.0.1:4567 \
  START_STATE=/private/path/team.db \
  START_TOKEN_FILE=/private/path/operator-token
```

New parent directories/files are created with a private umask; the token file is
0600. On Linux and macOS the binary sets the same umask when you start it
directly, so the SQLite journal beside the state file is private as well.
Existing files and permissions are not reset, erased or automatically repaired.
The CLI rejects symlinks, public permissions, invalid lengths and nonregular
operator-token files. Use separate state and token paths. Default paths already
match the previous README manual command; no migration or copying is performed.
The defaults are ignored by Git; custom private token paths must also be kept
out of version control.

`START_STATE=:memory:` deliberately opts into an ephemeral database; normal
`make start` persists state. Each team still needs its own process/DB/token
boundary and host authorization. Participant tokens remain ephemeral. Startup
does not expose externally, configure real AWS, deploy or provide a daemon.
There is no free-form extra-flags override to disable auth or allow remote
binding through `make start`.

Ctrl+C sends SIGINT to the foreground terminal process group; SIGTERM to make
is forwarded to the foreground CLI. Both stop its listener/state. When sending
SIGINT programmatically, target the CLI or its process group, not make alone.
Restart preserves the operator token and SQLite resources. There is no automatic
browser launch or background process to clean up. Port-in-use and invalid token
errors are printed without token contents.

## Fresh builds and existing binaries

Every `make start` invokes Go's incremental build cache, with CGO disabled and
the host OS/architecture (ignoring leftover cross-build GOOS/GOARCH settings).
It stages and atomically installs a complete executable. A compiler error, missing
Go or empty/nonexecutable compiler output **does not run an older dist binary**.
The previous executable and state/token files are preserved on build failure.
If Go cannot be found, install it or set `GO=/path/to/go`; this requirement also
applies when dist is already present. First builds may need the normal pinned Go
module/toolchain downloads; runtime does not need Go, Node, Python or Docker.

For a verified prebuilt binary without a compiler, run it explicitly:

```sh
./dist/tenkacloud-simulator --listen=127.0.0.1:4566 \
  --state=./practice.db --token-file=./simulator-token --show-token
```

The CLI's default remains file-only. `--show-token` is an explicit opt-in and
independently requires a real stdout terminal and `CI` unset. Noninteractive
output is suppressed even with that flag. Combining it with `--unsafe-no-auth`
is rejected. On other console platforms where terminal detection has not been
implemented, output stays file-only. Linux behavior is tested with actual PTYs;
macOS/Windows helpers require their native console APIs and are cross-compiled,
not claimed executed by Linux tests. `make start` itself uses a POSIX shell and
GNU make; Windows users can use WSL or the standalone binary.

`make build`, `make dev` and direct CLI commands retain their previous behavior.
In particular, `make dev` is not the new persistent-start alias: the CLI's direct
`--state` default remains ephemeral memory.

## Start an application with the current simulator

An application can have a start script of its own that starts the simulator. Run that
command through `scripts/start-with.sh`, in the directory of the application:

```sh
/path/to/TenkaCloudSimulator/scripts/start-with.sh make local
```

It updates this checkout, builds it, and runs the command with the result, so that the
script cannot find an older version. The command keeps its directory, output and exit
status. It finds the simulator in two ways: `TENKA_SIMULATOR` holds the absolute path,
and `PATH` starts with its directory.

- Only a clean `main` is updated, with `git pull --ff-only`. On another branch, with
  changes that are not committed, or without a connection, the script says so and builds
  the source that you have. `START_WITH_UPDATE=0` turns the update off.
- If the build fails, the command does not run.
- `START_WITH_RUST=1` builds and starts the Rust program of `rust/` instead of the Go
  program. It needs Rust from [rustup](https://rustup.rs/) and no Go.
- The script warns if `docker info` reports less than 7 GB of memory. The official AWS
  emulator, functions and builds share it. For Colima, use
  `colima stop && colima start --memory 8`, which also stops your other containers.

## Optional local SSO sample

`./dist/tenkacloud-simulator local-sso` starts disposable numeric-loopback
HTTPS listeners for local Entra SAML, Cognito and the sample app. It does
not use the ordinary state database or operator token. Use the
[local SSO guide](local-sso.md) to keep per-run browser trust private.

## Verification and finite model

`make test-start` uses real source builds in a temporary checkout, then checks
unbuilt/built launch, stale-source refresh, missing/failed compiler refusal,
private persistent files, restart data, actual PTY/CI/redirection output,
authentication and SIGINT/SIGTERM cleanup. Tests use their own temporary tokens;
reports contain booleans only. It is also run by `make e2e`. CLI Go tests cover
terminal detection and explicit-display/authentication boundaries.

`formal/StartupTokenVisibility.tla` models one configured operator-token file,
two abstract token values and at most two captured emissions. It checks private
first creation, existing-file identity preservation, invalid-file refusal and
historical emission guards (explicit show, actual TTY, CI unset, auth enabled).
Each emission saves its own context; a later terminal/CI change cannot relabel an
older emission. Guard-removal and token-overwrite mutations test sensitivity.
This is a bounded design safety model, not a proof of OS permissions, syscalls,
randomness, file-write/crash atomicity, build freshness, process shutdown or
implementation refinement. Real file/PTY/build/HTTP tests are independent checks.


### Formal registry and source correspondence

The original model/config and three mutation anchors are registered without
changing the Startup implementation. Registry-safe mutation IDs are
`OmittedCIGuard`, `OmittedTTYGuard` and `OverwriteExistingToken`; their expected
invariants remain `HistoryVisibility`, `HistoryVisibility` and
`FileIdentityFrozen`. Existing five models/rules remain mandatory; the registry
contains seven positives and thirteen required counterexamples. The checker also
requires the Startup model and all five of its original invariants, so removing
both a declaration and its files or removing a property in both registry/CFG
cannot silently reduce protection.

| Source / existing concrete test | Bounded correspondence and limits |
|---|---|
| `cmd/simulator/main.go` / `TestTokenDisplayCannotDisableAuthentication` | Explicit display cannot opt out of authentication; this does not prove the entire HTTP/server path |
| `cmd/simulator/terminal.go` / `TestTokenDisplayRejectsRedirectsAndCI` | CI means variable **presence**, including empty/false values; non-file/nonterminal output remains file-only. Actual terminal detection is an input abstraction in TLA+ |
| `cmd/simulator/terminal_linux.go` and `terminal_linux_test.go` / `TestExplicitTokenDisplayUsesActualTerminalAndPreservesFile` | Real Linux PTY assertions separately cover explicit visibility and unchanged saved token; they are not an OS-level mathematical proof |
| Darwin/Windows/other terminal helpers | Platform implementations select the TTY input; unverified platforms conservatively return false. Native Darwin/Windows execution is not claimed by Linux/cross-compile evidence |
| `Makefile`, `scripts/start.sh`, `test/start/check_start.py` | Launcher forwards authenticated/file-only or explicitly interactive context. Real temporary build/file/PTY/HTTP/signal checks cover other behavior separately; freshness, process cleanup and file-write atomicity are not token-model guarantees |

The `go.mod` change only removes an indirect annotation for an already pinned,
directly imported dependency; versions and go.sum are unchanged. It is classified
by the separate strict metadata recognizer and direct HEAD byte/mode guards,
**not** by a token invariant or a general dependency exemption.

The current registry combines StartupTokenVisibility, SSMParameterState and the
original five protected models. Exact changed-blob records and required model/
property guards are maintained together. New integration-head Go/PTY/TLC and
hosted CI are separate checks; source-only restacking is not fresh execution.

### Explicit Battle runtime (Linux and macOS)

`--battle-runtime-config /absolute/private/runtime.json` selects the bounded
VM provider on Linux or macOS, on amd64 or arm64 (Intel or Apple silicon). Every
host runs the same x86_64 guest under QEMU TCG; none uses KVM or HVF, so the host
architecture only selects the emulator build. On Windows use the Linux build in
WSL2. It requires authenticated
numeric loopback operation;
`--unsafe-no-auth` and `--allow-remote` cannot be combined with it. Default startup
still does not enable VM workloads. The configuration file and runtime directory
must be private; the directory cannot be a symlink.

The JSON contains `bundleManifest`, `bundleArchive`, `manifestSha256`,
`runtimeDirectory`, `layout` (`emulator`, `firmware`, `baseDisk`), `imageIds`,
`lifetimeUntilMs`, and `clock` (`domain`, `validFromMs`, `validUntilMs`). Paths to
files/directories are absolute. Layout entries are distinct manifest-listed
relative paths. Image IDs are explicit aliases for that pinned bundle, not
requests to download an image. Template SSM parameter types that reference the
AWS public Amazon Linux AMI aliases (`/aws/service/ami-amazon-linux-latest/...`)
resolve to the first image ID unless a local parameter of that name exists.
Runtime lifetime is bounded to 24 hours from
startup and defaults to 8 hours when `lifetimeUntilMs` is omitted; every VM in
the runtime shares that window. Unknown or duplicate configuration fields are
rejected.

The archive is a gzip-compressed tar of exactly the manifest's regular files and
must end with the two end-of-archive blocks and nothing else. GNU tar and Python
`tarfile` pad archives to 10240-byte records; startup refuses that padding with
`trailing or corrupt guest bundle data`. The emulator runs from the extracted
tree with an empty environment, so every module and ROM it loads must be listed
in the manifest at the relative path the emulator expects.
`CreateStack` for a stack with an instance answers only after the guest agent
responds, about a minute without hardware acceleration: give the client a longer
read timeout and no automatic retry. [The local rehearsal](../test/battle/README.md)
shows a working tree, image preparation and what stays on disk afterwards.

#### The instance and its public ports

A stack can have one `AWS::EC2::Instance`. `t3.micro`, `t3.small` and
`t3.medium` get 1, 2 and 4 GiB of memory, each with one emulated CPU.
`MetadataOptions` accepts `HttpTokens: required`, `HttpEndpoint: enabled` and an
`HttpPutResponseHopLimit` from 1 to 64; without it the limit is 2. As in AWS, the
limit applies to the answer that carries the token, and here also to later answers
on the same connection. So with 1 a container behind the instance's own bridge
never receives a token.

The public DNS name `{instance-id}.simulator.invalid` has no address. To reach a
web server of the guest, send the same HTTP request to

```text
/_simulator/providers/aws/_ec2/{region}/{instance-id}/{port}/{path}
```

with the usual `X-Simulator-Token` and GET, HEAD, POST, PUT, PATCH, DELETE or
OPTIONS. Method, path, query, body and ordinary
headers reach the guest; the token, cookies and `X-Simulator-*` do not. The guest
sees the DNS name and port as `Host` and `198.51.100.2` as the client. Reachable
are 80, 8080 and up to six more ports that a security group of the instance opens
as a single TCP port, and only while a rule allows that client address. A closed
port answers 504, as a dropped packet would end; a port without a listener
answers 502. An [Application Load Balancer](elb.md#instance-targets) of the stack
can stand in front of the instance and reach ports that only its security group opens.

A request may have 256 KiB, an answer 512 KiB, and one exchange eight seconds and
about 4,000 packets. An instance takes seven connections at once, 1,024 in four
minutes and about 64 MiB or 57,000 packets in one minute, the probes of its own
scoring included. More of them wait and get 504 in the end. A host with more than
four CPU cores takes fewer at once.

The answer keeps its status and body but is an `application/octet-stream` download,
because it shares the origin of the simulator. Of the other headers only
`Content-Language`, `ETag` and `X-App-*` are returned, so not `Set-Cookie`,
`Location` or `Content-Type`. A scoring host or an SDK can use it; it is not a
browser view of the site.

Use only an independently trusted bundle. The manifest SHA-256 and archive/file
hash checks establish integrity, not vendor authenticity or containment. Loading
configuration extracts verified assets but does not start a VM. A CloudFormation
instance becomes ready only through the configured provider's real launch path;
metadata, a stack ID, or an HTTP capability handle is not physical authority.

The clock domain and interval are **not Host clock qualification**. Host must also
supply an independently qualified conservative mapping from its original
monotonic deadlines into this domain. Without that mapping, the Host must keep
Battle unavailable. No automatic synchronizer or real-machine qualification is
provided by the configuration file.

On macOS, Darwin has neither pidfd nor PDEATHSIG. Each emulator therefore runs
under a private supervisor: the simulator executable re-entered with an internal
argument. The supervisor holds one end of a private control socket, SIGKILLs and
reaps the emulator when that socket reaches EOF (an explicit stop, or loss of the
simulator for any reason), and only then reports the reap. QEMU's seccomp
`-sandbox` is Linux-only and is not passed on macOS; no syscall filter is claimed
for the emulator there. Unix socket paths are limited to 103 bytes on macOS (107
on Linux), so keep `runtimeDirectory` short. The owned-clock launch
(`--battle-clock-proof-fd`) still requires the Linux FD4 executable contract and
is refused on macOS; only the configured clock domain is available there.
After a forced kill no emulator is left, but its files stay in `runtimeDirectory`
(several GB). The Rust binary removes them at its next start with the same
directory. It keeps the directories of a simulator that still runs, and those of
the Go binary.
[The local rehearsal](../test/battle/README.md) builds a bundle on either host.

The metadata of a guest also gives it the credentials of its instance role, and
takes its calls to the AWS API: see [the role of a virtual machine](ec2-instance-role.md).

The provider's `PublicDnsName`/IMDS hostname is a reserved `.simulator.invalid`
label, not publicly resolvable DNS. Host probing uses authenticated, owner-bound
local capabilities instead of fetching that label. Shutdown reports unresolved
cleanup as an error and retains its database/bundle rather than claiming cleanup
from an HTTP timeout.
