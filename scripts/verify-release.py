#!/usr/bin/env python3
"""Verify the closed release manifest before executing or publishing any asset."""
import argparse
import hashlib
import json
from pathlib import Path
import re

TARGETS = ('linux_amd64', 'linux_arm64', 'darwin_amd64', 'darwin_arm64')
ASSETS = {f'tenkacloud-simulator_{target}' for target in TARGETS} | {'BUILDINFO.json'}
RUST = {f'tenkacloud-simulator-rust_{target}' for target in TARGETS}


def verify(directory, commit, version=None, *, with_rust=False):
    assets = ASSETS | RUST if with_rust else ASSETS
    directory = Path(directory)
    names = {p.name for p in directory.iterdir()}
    if names != assets | {'SHA256SUMS'}:
        raise ValueError('unexpected release contents')
    if any(p.is_symlink() or not p.is_file() for p in directory.iterdir()):
        raise ValueError('release assets must be regular files, not links')
    entries = {}
    for line in (directory / 'SHA256SUMS').read_text().splitlines():
        match = re.fullmatch(r'([0-9a-f]{64})  ([A-Za-z0-9_.-]+)', line)
        if not match or match[2] not in assets or match[2] in entries:
            raise ValueError('invalid, duplicate or unexpected checksum entry')
        entries[match[2]] = match[1]
    if set(entries) != assets:
        raise ValueError('checksum manifest is incomplete')
    for name, expected in entries.items():
        if name in RUST and not (directory / name).stat().st_size:
            raise ValueError('empty native Rust binary')
        with (directory / name).open('rb') as stream:
            actual = hashlib.file_digest(stream, 'sha256').hexdigest()
        if actual != expected:
            raise ValueError('checksum mismatch: ' + name)
    info = json.loads((directory / 'BUILDINFO.json').read_text())
    if not re.fullmatch(r'[0-9a-f]{40}', commit) or info['source_commit'] != commit:
        raise ValueError('release source commit does not match the selected source')
    if version is not None and info['version'] != version:
        raise ValueError('release version does not match the selected tag')
    if type(info.get('host_protocol')) is not int or info['host_protocol'] != 1:
        raise ValueError('unsupported launcher/token-control host protocol')
    if info['source_repository'] != 'https://github.com/susumutomita/TenkaCloudSimulator':
        raise ValueError('unexpected source repository')
    if info['build_flags'] != ['-mod=readonly', '-trimpath', '-buildvcs=false', '-ldflags=-s -w']:
        raise ValueError('unexpected release build flags')
    if info['targets'] != [t.replace('_', '/') for t in TARGETS] or info['cgo_enabled'] is not False:
        raise ValueError('unexpected build targets or CGO configuration')
    if not info['toolchain'].startswith('go version go1.26.12 '):
        raise ValueError('release requires the pinned Go 1.26.12 toolchain')
    return info


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('directory', type=Path)
    parser.add_argument('--commit', required=True)
    parser.add_argument('--version')
    parser.add_argument('--with-rust', action='store_true')
    args = parser.parse_args()
    verify(args.directory, args.commit, args.version, with_rust=args.with_rust)
    print('Complete release manifest, checksums, toolchain and source verified.')


if __name__ == '__main__':
    main()
