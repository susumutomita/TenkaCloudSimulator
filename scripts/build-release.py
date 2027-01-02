#!/usr/bin/env python3
"""Build standalone assets from an immutable Git commit; never publish them."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import platform
import shutil
import subprocess
import tarfile
import tempfile

TARGETS = (('linux', 'amd64'), ('linux', 'arm64'), ('darwin', 'amd64'), ('darwin', 'arm64'))


def run(*args, **kwargs):
    return subprocess.check_output(args, text=True, **kwargs).strip()


def check_native(binary, system, arch):
    """Check little-endian ELF64 e_machine or thin Mach-O 64 cputype."""
    with binary.open('rb') as stream:
        header = stream.read(32)
    if system == 'linux':
        matches = (header[:6] == b'\x7fELF\x02\x01'
                   and int.from_bytes(header[18:20], 'little') == {'amd64': 62, 'arm64': 183}[arch])
    else:
        matches = (header[:4] == bytes.fromhex('cffaedfe')
                   and int.from_bytes(header[4:8], 'little') == {'amd64': 0x1000007, 'arm64': 0x100000C}[arch])
    if len(header) != 32 or not matches:
        raise ValueError(f'expected native executable for {system}/{arch}')


def native_rust(root, output, commit, version):
    system = {'Linux': 'linux', 'Darwin': 'darwin'}[platform.system()]
    arch = {'x86_64': 'amd64', 'aarch64': 'arm64', 'arm64': 'arm64'}[platform.machine()]
    name = f'tenkacloud-simulator-rust_{system}_{arch}'
    cpu = {'amd64': 'x86_64', 'arm64': 'aarch64'}[arch]
    target = cpu + {'linux': '-unknown-linux-gnu', 'darwin': '-apple-darwin'}[system]
    project = root / 'rust'
    messages = run('cargo', 'build', '--locked', '--release', '-p', 'tenkacloud-simulator',
                   '--target', target, '--message-format=json-render-diagnostics', cwd=project)
    executable, = (item['executable'] for item in map(json.loads, messages.splitlines())
                   if item.get('executable') and item['target']['name'] == 'tenkacloud-simulator')
    binary = output / name
    check_native(Path(executable), system, arch)
    shutil.copy2(executable, binary)
    with binary.open('rb') as stream:
        digest = hashlib.file_digest(stream, 'sha256').hexdigest()
    (output / (name + '.receipt')).write_text(
        f'{commit}  {version}  {digest}  {name}\n')


def assemble(directory, native, commit, version):
    """Extend a freshly built Go candidate with four native builds."""
    names = {f"tenkacloud-simulator-rust_{system}_{arch}" for system, arch in TARGETS}
    expected = names | {name + '.receipt' for name in names}
    if {p.name for p in native.iterdir()} != expected or any(
            p.is_symlink() or not p.is_file() for p in native.iterdir()):
        raise ValueError('expected four native binaries and their build receipts')
    for name in sorted(names):
        binary = native / name
        check_native(binary, *name.rsplit('_', 2)[1:])
        with binary.open('rb') as stream:
            digest = hashlib.file_digest(stream, 'sha256').hexdigest()
        receipt = (native / (name + '.receipt')).read_text()
        if not binary.stat().st_size or receipt != f'{commit}  {version}  {digest}  {name}\n':
            raise ValueError('unexpected build receipt for ' + name)
    for name in sorted(names):
        shutil.copy2(native / name, directory / name)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--ref', required=True, help='Git tag or immutable source commit')
    parser.add_argument('--version', required=True, help='Candidate version, e.g. v0.1.0')
    parser.add_argument('--output', required=True, type=Path, help='New or empty output directory')
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument('--native-rust', action='store_true', help='Build only the current native Rust candidate')
    mode.add_argument('--rust-dir', type=Path, help='Require all four native Rust candidates alongside Go')
    args = parser.parse_args()
    if not re.fullmatch(r'v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?', args.version):
        parser.error('version must be a v-prefixed semantic release version')
    root = Path(__file__).resolve().parents[1]
    commit = run('git', 'rev-parse', '--verify', '--end-of-options', args.ref + '^{commit}', cwd=root)
    output = args.output.resolve()
    output.mkdir(parents=True, exist_ok=True)
    if any(output.iterdir()):
        parser.error('output directory must be empty; existing artifacts will not be overwritten')
    go = os.environ.get('GO', 'go')
    # An ambient overlay/workspace/user config must not replace committed bytes.
    env = {k: v for k, v in os.environ.items() if not k.startswith('GO')}
    for key in ('GOCACHE', 'GOPATH', 'GOPROXY', 'GOSUMDB'):
        if key in os.environ:
            env[key] = os.environ[key]
    env.update({'GOENV': 'off', 'GOWORK': 'off', 'GOTOOLCHAIN': 'local',
                'GOFLAGS': '', 'GOEXPERIMENT': '', 'CGO_ENABLED': '0'})
    with tempfile.TemporaryDirectory(prefix='tenkacloud-release-') as temporary:
        temporary = Path(temporary)
        archive = temporary / 'source.tar'
        subprocess.run(['git', 'archive', '--format=tar', '--output=' + str(archive), commit], cwd=root, check=True)
        source = temporary / 'source'
        source.mkdir()
        with tarfile.open(archive) as tar:
            tar.extractall(source, filter='data')
        if args.native_rust:
            native_rust(source, output, commit, args.version)
            return
        toolchain = run(go, 'version', cwd=source, env=env)
        if not toolchain.startswith('go version go1.26.12 '):
            parser.error('release builds require Go 1.26.12')
        subprocess.run(['python3', 'scripts/check-assets.py'], cwd=source, check=True)
        subprocess.run([go, 'mod', 'verify'], cwd=source, check=True, env=env)
        for target, arch in TARGETS:
            name = f'tenkacloud-simulator_{target}_{arch}'
            subprocess.run([go, 'build', '-mod=readonly', '-trimpath', '-buildvcs=false',
                            '-ldflags=-s -w', '-o', str(output / name), './cmd/simulator'],
                           cwd=source, check=True, env={**env, 'GOOS': target, 'GOARCH': arch})
            print(name, flush=True)
    (output / 'BUILDINFO.json').write_text(json.dumps({
        'version': args.version, 'source_commit': commit, 'host_protocol': 1,
        'source_repository': 'https://github.com/susumutomita/TenkaCloudSimulator',
        'toolchain': toolchain, 'cgo_enabled': False,
        'build_flags': ['-mod=readonly', '-trimpath', '-buildvcs=false', '-ldflags=-s -w'],
        'targets': [f'{target}/{arch}' for target, arch in TARGETS],
    }, indent=2) + '\n')
    if args.rust_dir:
        assemble(output, args.rust_dir, commit, args.version)
    assets = sorted(output.iterdir())
    with (output / 'SHA256SUMS').open('w') as sums:
        for asset in assets:
            with asset.open('rb') as stream:
                digest = hashlib.file_digest(stream, 'sha256').hexdigest()
            sums.write(f'{digest}  {asset.name}\n')


if __name__ == '__main__':
    main()
