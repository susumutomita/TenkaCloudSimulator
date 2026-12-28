# Session overlay pin provenance

`session-overlay-provenance.json` binds the reviewed Go1.26.11 Linux/amd64,
CGO-disabled, `-trimpath -buildvcs=false` relay build to its source inputs,
binary SHA256 and deterministic tar SHA256. The builder validates those input
hashes before downloading an image, then checks both the built binary and tar.
The guest retains the independent `OVERLAY_SHA256` check before extracting it.

The [comparison run](https://github.com/susumutomita/TenkaCloudSimulator/actions/runs/44367447160)
uses immutable diagnostic workflow d1250bcfffda542f368c174282aaebb9ff018ce5 and
source revisions recorded in its artifact. With the same compiler and flags:

| Source | Relay SHA256 | Overlay SHA256 |
| --- | --- | --- |
| main94a0ae2 and lock6233bc7 | 931a371af27390aec9f64aa06ff5e3b90ada70efecfd8354dcd4bcb1a8eabad5 | 22993580ff7a55b918bd062269a192dc647172e6dd906e6fd93bb7d15e4528eb |
| main241cb37 and lockdad073d | 26fb67b5b69a602f8d25f366866d245c03199de88c4bd3c964b34cb59607595b | f553a660f9cd672dc30867b90f28c283e565ad9bf7ee98a30a255e1fc3a789d9 |

Two later source changes led to the relay now in use. Each was built twice from a
clean worktree with the same compiler, flags and module graph:

| Source | Change | Relay SHA256 | Overlay SHA256 |
| --- | --- | --- | --- |
| 97acccd99f947f4843f5f11621bb88f0d0a2e951 | The relay rests while no session is open (`io_linux.go`). | 5bf449cd4bd83ce6639572593256a0555cb22334a09e5bb5f5dccdffdb46cdde | 7f557caae269cc006d9ca82af4c8948b8c6b949e569bae4c9dc658979f6159f2 |
| 4741292d83737e3e89bc7532cd7c597ada62337e | The shell finds `/usr/local/bin`, the time limit counts from the start of a session, input and output have no total limit, a long paste is written in parts, a closed channel is noticed while a program leaves its input unread, and the unit has no start limit. | ceb06fbe7f50df45ffd3ee64903cdf63233e9920982466f576428cce29c3f093 | e898588dc4a0ab27a78f75dc7b175c9f9eaaa12aed553c7b42d08274095864d4 |

The lock introduction does not change either artifact of the comparison run. The gVisor repair in
#492 requires the root module's `go` directive to rise from1.26.0 to1.26.3.
Changing only that directive back in a diagnostic copy of main241cb37 reproduced
the old relay binary exactly, despite retaining the new gVisor version. The
relay itself imports x/sys v0.44.0 and guestsession, not gVisor; its build ID
changes with the directive. The binary build-info dependency list, unit and
license hashes are otherwise unchanged. Lowering the directive is not a fix.

The Battle builder now selects `session-relay.mod` and the same-stem
`session-relay.sum` explicitly; do not build a production overlay against the
root simulator module graph. These files are the **exact** previously reviewed
Go graph bytes, not a fresh resolution or a minimal redefinition. The receipt
names the `source_revision` of the current artifact bytes and the comparison run
as their baseline. The host can independently select SAML and newer x/sys for its
normal executable; the guest still selects x/sys v0.44.0. The builder validates
both alternate input paths and their bytes, compiles with `-mod=readonly` from
private scratch copies, and also verifies that the Go invocation did not alter
those copies. Host `go.mod` and `go.sum` are not guest input pins.

To check the relay and overlay without starting QEMU or downloading an image
or dependencies, use Go1.26.11 and a cache populated with the pinned modules:

```sh
python3 test/battle/image/build_bundle.py --overlay-only --out /abs/new-overlay-check
```

The command emits the checked binary and deterministic tar after their full
digests match the old reviewed receipt; it neither installs nor executes them.
Using an alternate module graph is **not** a new guest boot or rehearsal result.

For a future input or compiler update, reproduce the build at an immutable
revision in a separate worktree, use `scripts/guest-image/session-overlay.py`
with the observed binary/unit/license digests, and independently review the
resulting binary, tar, source hashes and compiler. Update the receipt and
user-data pin together, then run the negative helper tests and the complete
three-host Battle workflow. Do not copy an unexplained failure hash into the
pin, remove build IDs, disable the comparison, or claim a pre-boot mismatch
proves a successful guest rehearsal. The diagnostic run builds but never
executes a guest binary; actual VM evidence comes from the Battle jobs.
