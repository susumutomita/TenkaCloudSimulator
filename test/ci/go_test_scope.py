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


def mapping_additions(base, tip, paths):
    """Removing the new Rust paths must restore the entire old registry."""
    def registry(ref):
        return json.loads(subprocess.check_output(["git", "show", f"{ref}:{REGISTRY}"]))

    old, new = registry(base), registry(tip)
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
    if not all(re.fullmatch("[0-9a-f]{40}", sha) for sha in (base, head)):
        return False
    parents = subprocess.check_output(["git", "show", "-s", "--format=%P", "HEAD"], text=True).split()
    if len(parents) != 2 or parents[1] != head:
        return False
    parent = parents[0]
    # develop may advance between the event and GitHub's test merge.
    subprocess.run(["git", "merge-base", "--is-ancestor", base, parent], check=True)
    roots = subprocess.check_output(["git", "merge-base", "--all", base, head], text=True).split()
    if len(roots) != 1:
        return False
    proposed = verified_paths(roots[0], head, int(expected))
    return bool(proposed) and proposed == verified_paths(parent, "HEAD", int(expected))


def verified_paths(base, tip, expected):
    # With rename detection disabled a move includes a deletion, even into src/.
    diff = subprocess.check_output(["git", "diff", "--raw", "-z", "--no-renames", base, tip, "--"])
    fields = diff.split(b"\0")
    if len(fields) != 2 * expected + 1 or fields[-1]:
        return None
    paths = set()
    for header, path in zip(fields[::2], fields[1::2]):
        if not re.fullmatch(rb":(000000|100644) 100644 [0-9a-f]+ [0-9a-f]+ [AM]", header):
            return None
        if path != REGISTRY.encode() and not rust_file(path):
            return None
        paths.add(path.decode("ascii"))
    if REGISTRY in paths and not mapping_additions(base, tip, paths - {REGISTRY}):
        return None
    return paths


if __name__ == "__main__":
    sys.exit(0 if check(os.environ["BASE"], os.environ["PR_HEAD"], os.environ["CHANGED"]) else 1)
