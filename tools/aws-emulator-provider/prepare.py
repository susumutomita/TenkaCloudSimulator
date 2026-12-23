"""Prepare an isolated, offline AWS Emulator provider from a pinned Git object."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tarfile
import tomllib

SOURCE = "bd45c90f7aaec118ad3a9e0261669980a0a3e365"
HERE = Path(__file__).resolve().parent


def services():
    manifest = tomllib.loads((HERE / "Cargo.toml").read_text())
    return [name for name in manifest["dependencies"] if name.startswith("service-com-")]


def extract(repo, dest, guest=False):
    dest.mkdir(parents=True)
    git = ["git", "--no-lazy-fetch", "-C", repo]
    # Read only the selected service crates, even in a sparse checkout.
    files = subprocess.check_output(git + ["ls-tree", "-r", "-z", SOURCE])
    selected = set(services()) | set((HERE / "dependencies.txt").read_text().splitlines())
    with subprocess.Popen(git + ["cat-file", "--batch"], stdin=subprocess.PIPE,
                          stdout=subprocess.PIPE) as blobs:
        for entry in files.split(b"\0"):
            if not entry:
                continue
            info, name = entry.decode().split("\t", 1)
            mode, kind, oid = info.split()
            path = Path(name)
            if path.is_absolute() or ".." in path.parts:
                raise ValueError("Invalid archive path")
            if path.parts[0] == "services":
                # Build scripts can embed Smithy definitions from other services.
                if (path.parts[1] not in selected
                        and path.parts[2:3] != ("smithy-model",)
                        and "/".join(path.parts[2:]) not in ("Cargo.toml", "src/lib.rs")):
                    continue
            elif name.startswith("core/router/tests/") or path.parts[0] not in {
                "Cargo.toml", "Cargo.lock", "vendor", "core", ".emulator", "LICENSE"
            }:
                continue
            if mode not in {"100644", "100755"} or kind != "blob":
                raise ValueError("Unexpected source entry")
            blobs.stdin.write((oid + "\n").encode())
            blobs.stdin.flush()
            header = blobs.stdout.readline().split()
            if len(header) != 3 or header[1] != b"blob":
                raise ValueError("Missing upstream file " + name)
            size = int(header[2])
            data = blobs.stdout.read(size)
            if len(data) != size or blobs.stdout.read(1) != b"\n":
                raise ValueError("Incomplete upstream blob")
            target = dest / name
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_bytes(data)
            if mode == "100755":
                target.chmod(0o700)
        blobs.stdin.close()
        if blobs.wait():
            raise RuntimeError("Could not export pinned upstream sources")

    patches = ["insights-policy", "software-mfa", "layers", "node-invocation",
               "provider-responses", "provider-timeout", "scalable-target-tags", "python-timers", "provider-details", "codebuild-scalar-commands"]
    if guest:
        patches.extend(["guest/python-guest", "guest/worker-limits", "guest/guest-waiters",
                        "guest/origin-transport", "guest/host-budget"])
    for name in patches:
        patch = HERE / (name + ".patch")
        subprocess.run(["git", "apply", "--unidiff-zero", patch], cwd=dest, check=True,
                       env={"PATH": os.environ["PATH"], "GIT_CEILING_DIRECTORIES": str(dest.parent.resolve())})
        for change in patch.read_text().split("diff --git ")[1:]:
            target = dest / change.splitlines()[0].split(" b/")[1]
            expected = change.splitlines()[1].split("..")[1].split()[0]
            actual = subprocess.check_output(["git", "hash-object", "--no-filters", target])
            if actual.decode().strip() != expected:
                raise ValueError("Unexpected patch result for " + name)


def guest_compiler(work, package):
    # Match the registry checksum recorded by the pinned upstream workspace.
    import io
    locks = tomllib.loads((work / "aws-provider/Cargo.lock").read_text())["package"]
    expected = next(item["checksum"] for item in locks
                    if item["name"] == "rustpython-compiler" and item["version"] == "0.6.0")
    data = package.read_bytes()
    if hashlib.sha256(data).hexdigest() != expected:
        raise ValueError("Compiler crate digest mismatch")
    root = work / "provider-plus"
    with tarfile.open(fileobj=io.BytesIO(data)) as archive:
        archive.extractall(root / "upstream", filter="data")
    dest = root / "upstream/rustpython-compiler-0.6.0"
    subprocess.run(["git", "apply", "--unidiff-zero", HERE / "guest/compiler.patch"],
                   cwd=dest, check=True,
                   env={"PATH": os.environ["PATH"], "GIT_CEILING_DIRECTORIES": str(root.resolve())})
    with (root / "Cargo.toml").open("a") as manifest:
        manifest.write('[patch.crates-io]\nrustpython-compiler = { path = "upstream/rustpython-compiler-0.6.0" }\n')


def layer(path, target):
    config = json.loads(path.read_text())
    arn, digest, name = (config[k] for k in ("arn", "sha256", "filename"))
    if not re.fullmatch(r"arn:aws:lambda:[a-z0-9-]+:[0-9]{12}:layer:[a-zA-Z0-9_-]{1,140}:[1-9][0-9]*", arn):
        raise ValueError("Expected a versioned Lambda layer ARN")
    source = path.parent / name
    if (not name or Path(name).name != name or source.is_symlink()
            or not source.is_file() or source.stat().st_size > 50 * 1024**2):
        raise ValueError("Expected a regular archive next to the descriptor")
    data = source.read_bytes()
    if hashlib.sha256(data).hexdigest() != digest:
        raise ValueError("Layer digest mismatch")
    target.write_bytes(data)
    return arn, digest


def router(work, layers):
    dest = work / "provider-plus"
    (dest / "src").mkdir(parents=True)
    shutil.copy(HERE / "Cargo.toml", dest)
    shutil.copy(work / "aws-provider/Cargo.lock", dest)
    code = [
        "#![forbid(unsafe_code)]",
        "use smithy_server_runtime::MultiServiceRouter;",
        "use std::sync::Arc;",
        "use engine::InMemoryEngine;",
    ]
    if layers:
        code.append("use service_com_amazonaws_lambda_awsgirapiservice::state::"
                    "ComAmazonawsLambdaAwsgirapiserviceState as LambdaState;")
    code.append("pub fn build_router(engine: Arc<InMemoryEngine>) -> MultiServiceRouter {")
    seen = set()
    for i, spec in enumerate(layers):
        arn, digest = layer(spec, dest / f"layer-{i}.zip")
        if arn in seen:
            raise ValueError("Duplicate layer ARN")
        seen.add(arn)
        code.append('    engine.state::<LambdaState>().lock().register_public_layer_archive('
                    f'"{arn}", include_bytes!("../layer-{i}.zip"), "{digest}")'
                    '.expect("Invalid public layer");')
    code.append("    let mut router = MultiServiceRouter::new();")
    mounts = []
    for i, service in enumerate(services()):
        crate = service.replace("-", "_")
        code.append(f"    mount_{i}(&mut router, &engine);")
        mounts.extend([
            "#[inline(never)]",
            f"fn mount_{i}(router: &mut MultiServiceRouter, engine: &Arc<InMemoryEngine>) {{",
            f"    router.register_service({crate}::EmulatedService::new(engine.clone()));",
            "}",
        ])
    (dest / "src/lib.rs").write_text("\n".join(code + ["    router", "}"] + mounts) + "\n")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("repo", type=Path)
    parser.add_argument("output", type=Path)
    parser.add_argument("--layer", action="append", type=Path, default=[])
    parser.add_argument("--guest-compiler", type=Path, help="pinned RustPython compiler crate for Python layer tools")
    args = parser.parse_args()
    args.output.mkdir(parents=True)
    extract(args.repo.resolve(), args.output / "aws-provider", guest=bool(args.guest_compiler))
    router(args.output, args.layer)
    if args.guest_compiler:
        guest_compiler(args.output, args.guest_compiler)
