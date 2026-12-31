"""Exit successfully only for a complete, Rust-only PR merge diff."""

import json
import os
import re
import subprocess
import sys

CRATE = re.compile(
    rb"rust/crates/(?!parity/)[a-z0-9_-]+/"
    rb"(Cargo\.toml|build\.rs|(src|tests|examples)/([a-zA-Z0-9_-]+/)*[a-zA-Z0-9_-]+\.rs)"
)
DATA = {b"fixtures", b"testdata", b"generated", b"models", b"schemas", b"shared"}
WORKSPACE = {b"rust/Cargo.toml", b"rust/Cargo.lock", b"rust/crates/simulator/services.rs"}
REGISTRY = "formal/models.json"


def rust_file(path):
    if path in WORKSPACE:
        return True
    return CRATE.fullmatch(path) and not DATA.intersection(path.split(b"/"))


def mapping_additions(base, paths):
    """Removing the new Rust paths must restore the entire old registry."""
    def registry(ref):
        return json.loads(subprocess.check_output(["git", "show", f"{ref}:{REGISTRY}"]))

    old, new = registry(base), registry("HEAD")
    added = False
    for before, after in zip(old["models"], new["models"], strict=True):
        extra = set(after["source_scope"]) - set(before["source_scope"])
        if not extra <= paths:
            return False
        if extra:
            added = True
            after["source_scope"] = [p for p in after["source_scope"] if p not in extra]
    return added and old == new


def check(base, head, expected):
    # GitHub expression comparisons ignore case. Require the exact target here.
    if os.environ.get("GITHUB_BASE_REF") != "develop":
        return False
    if not expected.isdecimal() or int(expected) <= 0:
        return False
    parents = subprocess.check_output(["git", "rev-parse", "HEAD^1", "HEAD^2"], text=True)
    if parents.splitlines() != [base, head]:
        return False
    # With rename detection disabled a move includes a deletion, even into src/.
    diff = subprocess.check_output(["git", "diff", "--raw", "-z", "--no-renames", base, "HEAD", "--"])
    fields = diff.split(b"\0")
    if len(fields) != 2 * int(expected) + 1 or fields[-1]:
        return False
    paths = set()
    for header, path in zip(fields[::2], fields[1::2]):
        if not re.fullmatch(rb":(000000|100644) 100644 [0-9a-f]+ [0-9a-f]+ [AM]", header):
            return False
        if path != REGISTRY.encode() and not rust_file(path):
            return False
        paths.add(path.decode("ascii"))
    if REGISTRY in paths:
        paths.remove(REGISTRY)
        return bool(paths) and mapping_additions(base, paths)
    return True


if __name__ == "__main__":
    sys.exit(0 if check(os.environ["BASE"], os.environ["PR_HEAD"], os.environ["CHANGED"]) else 1)
