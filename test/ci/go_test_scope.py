"""Exit successfully only for a complete, Rust-source-only PR merge diff."""

import os
import re
import subprocess
import sys

SOURCE = re.compile(
    rb"rust/crates/(?!parity/)[a-z0-9_-]+/(src|tests|examples)/"
    rb"([a-zA-Z0-9_-]+/)*[a-zA-Z0-9_-]+\.rs"
)
DATA = {b"fixtures", b"testdata", b"generated", b"models", b"schemas", b"shared"}


def rust_only(diff, expected):
    # --raw -z --no-renames gives one header and path per change. A rename
    # includes a deletion, so even moving an input into src/ runs Go tests.
    fields = diff.split(b"\0")
    if expected <= 0 or len(fields) != 2 * expected + 1 or fields[-1]:
        return False
    for header, path in zip(fields[::2], fields[1::2]):
        if not re.fullmatch(rb":(000000|100644) 100644 [0-9a-f]+ [0-9a-f]+ [AM]", header):
            return False
        if not SOURCE.fullmatch(path) or DATA.intersection(path.split(b"/")):
            return False
    return True


def check(base, head, expected):
    if not expected.isdecimal():
        return False
    parents = subprocess.check_output(["git", "rev-parse", "HEAD^1", "HEAD^2"], text=True)
    if parents.splitlines() != [base, head]:
        return False
    diff = subprocess.check_output(["git", "diff", "--raw", "-z", "--no-renames", base, "HEAD", "--"])
    return rust_only(diff, int(expected))


if __name__ == "__main__":
    sys.exit(0 if check(os.environ["BASE"], os.environ["PR_HEAD"], os.environ["CHANGED"]) else 1)
