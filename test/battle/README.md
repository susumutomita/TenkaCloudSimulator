# Local Battle rehearsal on the real VM runtime

`rehearsal.py` runs the **unchanged** `battles/hello-world-battle` problem from a
TenkaCloudChallenge checkout against a Simulator started with
`--battle-runtime-config`: a real QEMU guest boots, the original UserData runs
in it, and the script drives initialize → operate → grade → cleanup through the
Simulator's authenticated HTTP surfaces. No real AWS endpoint is used.

It is an opt-in local rehearsal for Linux and macOS on amd64 or arm64 (on Windows,
use WSL2). The required `ci` job does not run it, because it needs an emulator and
a guest image that are not in this repository. The `battle-hosts` workflow builds
both and runs it on GitHub's macOS (Apple silicon and Intel) and Linux arm64
runners when it is started by hand; Linux/amd64 is the original rehearsal host.

## Check the Host bootstrap without a guest

To check just the prerequisite for a Host-managed Battle, build the Simulator
and use a local TenkaCloud checkout at
[`5e360d56`](https://github.com/susumutomita/TenkaCloud/blob/5e360d563e03e23ea431470559399dfc33ff2cca/scripts/local-host/simulator-bootstrap.ts)
with its Bun dependencies already installed. Pass a Simulator binary and a
checkout with installed dependencies you trust: this check executes the
binary and loads those dependencies. The fixture pin covers only the Host's
bootstrap source and generated template.

```sh
make build
bun --no-env-file --no-install test/battle/host-bootstrap.mjs "$PWD/dist/tenkacloud-simulator" /abs/TenkaCloud
```

This command verifies the Host source and its generated template against the
[pinned fixture](../../internal/aws/testdata/host-battle-bootstrap/provenance.json).
On a fresh authenticated loopback Simulator, it calls the Host's own bootstrap
to create a normal stack, upgrade it to the two Battle roles, and reuse that
stack. It assumes both roles through STS and deletes the test stack. Each SDK
request has a five-second deadline. Setting the bootstrap's Battle option
here tests **only role provisioning**. It does not
enable a VM runtime, start the Host/Portal, run probes, or award points.

## Quick start

```sh
# macOS: brew install qemu        Ubuntu 24.04 (amd64 or arm64): apt install qemu-system-x86 qemu-utils genisoimage
make build
python3 test/battle/image/build_bundle.py --out /abs/new-bundle
python3 test/battle/rehearsal.py --binary "$PWD/dist/tenkacloud-simulator" \
  --bundle /abs/new-bundle --challenge-root /abs/TenkaCloudChallenge --work /tmp/hwb/r1
```

`build_bundle.py` performs every step under [Guest image](#guest-image) on the
machine that will run the bundle, with the seed tool and builder QEMU arguments
fixed in the script. It needs Go, network access to `cdn.amazonlinux.com` and
`s3.amazonaws.com`, and about 6 GB of free disk. Keep `--work` short: guest control sockets live below
it, and Unix socket paths are limited to 107 bytes on Linux and 103 on macOS. A
longer path fails `CreateStack` before any guest starts.

## What a pass means, and what it does not

A pass shows, for the binary and bundle named in `report.json`:

- `CreateStack` with the unchanged template launches one guest and returns
  `CREATE_COMPLETE` only after the private guest agent answers.
- EC2 Query with dummy SDK signing is refused without the same Simulator's
  local access token. Its authenticated SDK view starts empty and then returns
  one instance. The instance ID matches both the stack output and the committed same-stack
  EC2 event. Its VPC, subnet and security group match that stack's committed
  events, and the image alias and instance type match the fixed fixture.
- The original UserData installs nginx with `dnf`, starts both services and
  reads the instance hostname from the local metadata service.
- A participant assumes the template's own viewer role, opens a Session Manager
  terminal, keeps it attached for more than a minute while only watching output,
  and recovers nginx with `systemctl start nginx`.
- The owned probes return 200 for `/` and `/healthz`, fail for the stopped
  frontend after the catalog's `AWS-RunShellScript` disruption, and recover.
  The driver records a round only after both probes settle with the receipt's
  route and original execution window. A successful observation must arrive
  before its execution deadline, even if settlement takes longer. A failed command,
  cancellation, unallocated route (including expiry before start), or missing
  settlement during grading fails the rehearsal without adding a round. Before
  opening the terminal, readiness may retry a retained, settled error
  before route allocation, provided its original window is valid. Each retry
  uses a fresh key and cannot establish HTTP readiness or affect the score.
  Other control or evidence errors still fail closed. The public operate phase
  reports an allowlisted readiness reason and command, never the payload,
  owner identifiers, deadlines, or raw error.
  A completed probe on
  the right route can still fail and incur the catalog penalty. Only the registry's
  specific sealed-admission response proves a later start was refused.
- The grading driver removes its own temporary disruption-operator IAM inline
  policy and role, even if a grading check raises. Only the named IAM role's
  confirmed absence counts as cleanup; deleting the Challenge stack alone does
  not remove the role. `formal/BattleDisruptionRoleCleanup.tla` checks this
  ordering and reporting boundary, not real guest cleanup or scoring.
- Sealing the capability and deleting the stack restore the same SDK instance
  view to its initial empty state. Physical cleanup and Simulator shutdown leave
  no guest process, and the Simulator exits 0. An empty SDK view does not itself
  prove process exit or audit hidden database rows.

On macOS each emulator also runs under a private supervisor process (the
simulator executable re-entered by `guestprocess`); the cleanup checks require that
no supervisor remains either. QEMU's seccomp `-sandbox` exists only on Linux.

It does **not** test the [Host Battle integration](https://github.com/susumutomita/TenkaCloud/blob/5e360d563e03e23ea431470559399dfc33ff2cca/scripts/local-host/integration/simulator-battle.ts)
or Portal. The instance readback is for this CloudFormation-owned guest only;
it does not test a Console launch or native EC2 `RunInstances`. It does not add
a guest, modify the Challenge template, or change scoring. This rehearsal stands
in for the Host and computes points itself from `metadata.json` (`uptime-flat`, +100 / −100); the
Simulator never calculates points. The probe deadline uses the same machine's
wall clock for both sides, which is not the independent Host clock qualification
a real event needs. The 600-second automatic revert is a host timer and is not
waited for; only its revert command is run. One team is exercised, not two.

## What the bundle must contain

The runtime takes a pinned archive plus manifest (see
[opt-in runtime setup](../../docs/start.md#explicit-battle-runtime-linux-and-macos)).
`pack_bundle.py TREE ARCHIVE MANIFEST bin/qemu-system-x86_64` writes both from a
directory tree. The rehearsal used this tree:

| Path | Source |
| --- | --- |
| `bin/qemu-system-x86_64` | distribution QEMU (Ubuntu 24.04 `qemu-system-x86` 8.2.2) |
| `lib/x86_64-linux-gnu/qemu/accel-tcg-x86_64.so` | same package; this build loads TCG as a module found relative to the emulator |
| `firmware/bios-256k.bin` | `seabios` |
| `firmware/efi-virtio.rom` | `ipxe-qemu`, loaded by the fixed `virtio-net-pci` device |
| `firmware/kvmvapic.bin` | `qemu-system-data` |
| `images/al2023-battle.qcow2` | official AL2023 KVM image, prepared as below |

On macOS `build_bundle.py` takes the emulator from Homebrew's `qemu` and the
firmware from the directories that `qemu-system-x86_64 -L help` lists. It adds a
TCG module only when the emulator was built with loadable modules.

The emulator starts with an empty environment and uses the shared libraries of
the machine it runs on, so build the bundle on the machine that will run it.

## Guest image

Start from the official Amazon Linux 2023 KVM qcow2 and verify its
`SHA256SUMS` and the RSA signature over that file with the published AL2023
key. Work on a copy; keep its qcow2 header as shipped (the runtime accepts a
version 3 header only at its original 104-byte length, which a fresh
`qemu-img convert` does not produce).

The guest has no DNS and no Internet at Battle time, so everything the UserData
installs must already be on the disk as an offline repository. One builder boot
of the copy prepares it:

1. `image/repo_relay.py LOCAL_DIR PROVENANCE.jsonl 8099` on the build machine.
   It relays `cdn.amazonlinux.com` over verified TLS and records the SHA-256 of
   every file it serves. It uses the build machine's system CA trust by default;
   set `SSL_CERT_FILE` to a valid PEM CA bundle when an explicit trust source is
   needed. A missing or invalid explicit CA file stops the relay; certificate and
   hostname verification remain enabled. RPM signatures are still checked inside
   the guest.
2. Run `python3 test/battle/image/build_bundle.py --overlay-only --out /abs/new-overlay-check`
   from the repository root with the pinned toolchain and module cache. The
   builder verifies the dedicated guest dependency graph and existing overlay
   digest before producing the tar. Put that checked tar in `LOCAL_DIR`; do
   not change the digest in `image/builder-user-data.sh` just to accept a new
   result. See [overlay provenance](image/OVERLAY-PROVENANCE.md) for the
   separate procedure for intentional input changes.
3. Boot the copy once with QEMU user networking and a NoCloud seed whose
   `user-data` is `image/builder-user-data.sh` (volume label `cidata`, written by
   `genisoimage` on Linux or `hdiutil makehybrid` on macOS; see
   `builder_command` in `image/build_bundle.py` for the QEMU arguments). The script installs
   `qemu-guest-agent`, stores nginx and its missing dependencies in a
   signature-checked `file://` repository, disables the network repositories,
   installs the relay overlay, checks that `dnf` resolves nginx offline and that
   nginx is **not** preinstalled, installs PostgreSQL 15 for the
   [DB instance of a stack](../../docs/aws-rds.md#a-database-in-a-cloudformation-stack)
   (`image/stack_database.py` starts it only in a machine whose stack has one), installs the
   Session Manager plugin of AWS for `aws ssm start-session` in
   [CloudShell](../../docs/cloudshell.md), cleans cloud-init state and powers off.
   `build_bundle.py` downloads the plugin and pins its version and SHA-256. A bundle from before
   that has no plugin until you build it again.

### The disk for other machines

The emulator of a bundle fits one machine, but the disk in it is the same
everywhere. `--disk-out` writes that disk alone, so that TenkaCloud can download it
and add the QEMU that it finds there. Nobody has to build a bundle then.

```sh
python3 test/battle/image/build_bundle.py --out /abs/new-bundle --disk-out /abs/new-disk \
  --disk-url https://PLACE/battle-disk.qcow2.gz
```

| File | What it is |
| --- | --- |
| `battle-disk.qcow2.gz` | The disk, as one gzip member. A bundle takes it as it is, without compressing it again |
| `battle-disk.json` | The address of `--disk-url`, and size and SHA-256 of the packed and of the unpacked disk. TenkaCloud is built with this file |
| `battle-disk.packages.txt` | Where the disk comes from and what was changed, and each package with its licence and source package |

Any HTTPS server that answers range requests can hold the first file: the place is
only the one address in `battle-disk.json`. To publish a disk:

1. Build it from a clean checkout of `main` with the command above, on Linux.
2. Play Hello World Battle on the bundle that the same build wrote, with
   [`rehearsal.py`](#run).
3. Compare `battle-disk.packages.txt` with the one published before, and review what is
   new ([licences](../../scripts/guest-image/SESSION-IMAGE.md)).
4. Put the three files in the place of `--disk-url`. Never change a file that is
   published: an executable names the disk by its digest. A new disk gets a new address,
   and the old one stays as long as an older TenkaCloud should work.
5. Commit `battle-disk.json` to TenkaCloud. Its next release offers the disk.

A disk needs to be published again when `builder-user-data.sh` changes, or when the
Simulator needs something new in it. `--disk-out` refuses `--exercise`: such an image
also holds a private key and what the script of the exercise downloaded.

### An exercise that needs the Internet at start

A UserData that clones a repository, downloads a tool or builds container images
cannot do so in the guest. `build_bundle.py --exercise SCRIPT` makes a bundle for
one such exercise:

```sh
go run ./tools/stack-user-data exercise /abs/TenkaCloudChallenge/battles/PROBLEM/template.yaml \
  NamePrefix=tc-problem-team1 Other=value > /tmp/start.sh
python3 test/battle/image/build_bundle.py --out /abs/problem-bundle --exercise /tmp/start.sh
```

1. The first command prints the UserData as the simulator will hand it to the guest
   in a stack called `exercise`, the name that `exercise.py` uses below. If an address
   that the script fetches contains `AWS::StackName`, only a stack with the recorded
   name gets the answer.
2. A copy of the image boots with this machine's network, runs that script and is
   thrown away. What the script got from outside stays: RPMs, HTTP(S) answers, and
   the images and build cache of Docker, without its containers and volumes. Its
   proxy fetches from GitHub, Docker Hub and the usual package sites (`WEB_HOSTS` in
   `build_bundle.py`). It answers 403 for any other host, then and in the finished
   image: the build prints the name, and `--host NAME` allows it. This list is no
   wall around the script: a container, and so a `RUN` step of an image build, does
   not use the proxy and has the network of this machine.
3. The image of the bundle gets these. `image/offline_web.py` answers the same
   requests on the guest's loopback, where `HTTPS_PROXY` of cloud-init, dockerd and
   login shells points. A request that was not recorded gets a 504.

`exercise.py` then deploys the unchanged template with that bundle and waits until
the instance answers. Use the parameters of the recording:

```sh
python3 test/battle/exercise.py --binary "$PWD/dist/tenkacloud-simulator" --bundle /abs/problem-bundle \
  --template /abs/TenkaCloudChallenge/battles/PROBLEM/template.yaml --work /tmp/ex/r1 --get 80/ \
  NamePrefix=tc-problem-team1 Other=value
```

It checks that each `--get` answered 200 once through its published port, and the
cleanup. It does not see whether the start script ended without an error, so name a
page that only a finished start answers. `--get alb:80/healthz` asks through the load
balancer of the stack instead, for an instance that admits nobody else. It does not play the exercise or score it.
The `battle-hosts` workflow does both steps on a GitHub
runner when it is started with the input `exercise`. Its log and files are public,
so give it made-up parameters only.

So the exercise starts with its unchanged UserData, and the guest still has no
route to the Internet. A signed request to AWS is not recorded: in the guest the
simulator answers it for the [role of the instance](../../docs/ec2-instance-role.md).
The limits follow from that:

- The recording has no AWS and no instance metadata. A script that stops at a call to
  AWS is recorded up to there, so it must fetch from the Internet before that call. The
  log then has a line with `RECORDER-AWS` and the name of the service: check that it is
  the last call you expect. A script that goes on after a failed call and then stops
  for another reason can look the same. A script that never called AWS and stops, for
  example at a request to the metadata, is not recorded.
- The bundle fits the parameters it was recorded with. A UserData that clones
  `main` gets the commit of the day of the recording.
- Only the start script is recorded. A program that a container downloads when it
  starts is not, because a container does not use the proxy. Download it while the
  image is built. A participant's own `docker pull` fails too.
- The answers are kept as they came. Do not record a script that sends secrets.
- The recording takes the time of the original start under TCG, and the unpacked
  bundle must stay under 4 GiB.

The disk digest in the packed manifest is the session image pin the runtime
requires. This procedure establishes integrity of the inputs it names, not an
independent review of the resulting image.

## Run

```sh
make build
python3 test/battle/rehearsal.py --binary "$PWD/dist/tenkacloud-simulator" \
  --bundle /abs/bundle --challenge-root /abs/TenkaCloudChallenge --work /abs/new-run-dir
```

Python needs the pinned `boto3` from `scripts/requirements-test.txt`. The run
takes about six minutes under TCG and writes `report.json`, `simulator.log`
and `runtime.json` to the work directory. The exit status is nonzero when any
check fails; the failed check stays in the report.

## Optional EC2 console form witness

Pass `--console-form-smoke` to the same rehearsal with a new short
`--work` directory, the same pinned bundle and a Node.js 20+ executable.
This separate invocation creates one private instance through the actual
console form's query generator, authenticated browser session and
response-validation code. It then independently compares the CloudFormation
and native EC2 SDK state, observes the private QEMU process, deletes the
exact stack and checks that the process and stack/instance/IAM-role
inventories return to their pre-test state. It does not run the Challenge.

The hosted rehearsal does not pass it. This is not a real-browser layout check, a guest application
health check, or a claim that default startup can create instances.

## After the run

Deleting the stack ends the guest process, but the runtime keeps that guest's
directory (its full disk copy, seed and stale socket files) under
`WORK/rt`; there is no removal API. Remove the work directory yourself once the
Simulator has exited 0. If it exited nonzero, keep the directory: the Simulator
is reporting cleanup it could not confirm.
