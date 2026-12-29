"""Keep decision code independent from the host, databases and wire formats."""
import json
from pathlib import Path
import re
import subprocess

root = Path(__file__).resolve().parent
manifest = root / "crates/rules/Cargo.toml"
metadata = json.loads(subprocess.check_output(
    ["cargo", "metadata", "--locked", "--no-deps", "--format-version=1"],
    cwd=root,
))
package, = [p for p in metadata["packages"] if Path(p["manifest_path"]) == manifest]
# Check actual package names, including renamed, optional and target-specific
# dependencies. Serde traits describe values. Codecs live in the adapters.
for dep in package["dependencies"]:
    if (dep["name"] not in {"serde", "unicode-case-mapping"}
            or dep["source"] != "registry+https://github.com/rust-lang/crates.io-index"
            or dep["kind"] is not None):
        raise SystemExit(f"rules cannot depend on {dep['name']}")
    if dep["name"] == "serde" and (dep["uses_default_features"]
                                  or set(dep["features"]) - {"alloc", "derive"}):
        raise SystemExit("rules require alloc-only serde")
if [t["kind"] for t in package["targets"]] != [["lib"]]:
    raise SystemExit("rules must contain only a library target")
lib = manifest.parent / "src/lib.rs"
if Path(package["targets"][0]["src_path"]) != lib or "#![no_std]" not in lib.read_text().splitlines():
    raise SystemExit("rules must remain a no_std library")
for source in manifest.parent.rglob("*.rs"):
    if re.search(r"\bstd\b", source.read_text()):
        raise SystemExit(f"{source}: standard library access belongs in the adapter")
