"""Reject any provider dependency outside the upstream registry lock."""
from pathlib import Path
import sys
import tomllib


def registry(lock):
    for entry in tomllib.loads(lock.read_text())["package"]:
        if "source" not in entry:
            continue
        if entry["source"] != "registry+https://github.com/rust-lang/crates.io-index":
            raise ValueError("Unexpected dependency source")
        yield entry["name"], entry["version"], entry["checksum"]


if __name__ == "__main__":
    work = Path(sys.argv[1])
    pinned = set(registry(work / "aws-provider/Cargo.lock"))
    actual = set(registry(work / "provider-plus/Cargo.lock"))
    if not actual or not actual <= pinned:
        raise SystemExit("Dependency mismatch")
    print(f"Verified {len(actual)} pinned dependencies")
