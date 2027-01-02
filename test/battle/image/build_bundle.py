#!/usr/bin/env python3
"""Build the pinned Battle guest bundle on this machine (Linux or macOS, amd64 or arm64).

Usage: build_bundle.py --out NEW_DIR [--work NEW_DIR] [--qemu PATH] [--keep-work]
                       [--exercise SCRIPT [--host NAME ...]]
                       [--disk-out NEW_DIR [--disk-url URL]]
       build_bundle.py --overlay-only --out NEW_DIR [--work NEW_DIR] [--keep-work]

This automates the procedure in ../README.md, with nothing left to fill in by hand:

1. Build guest/ssm-relay (Linux/amd64, CGO off, -trimpath) against the reviewed
   independent guest graph and package it with scripts/guest-image/session-overlay.py.
   The overlay digest must equal the one pinned in builder-user-data.sh.
2. Download the pinned official Amazon Linux 2023 KVM image and verify the RSA
   signature over SHA256SUMS with the published key, then the image checksum.
   Download the pinned Session Manager plugin of AWS for the image.
3. Boot ONE copy of the image with QEMU user networking and a NoCloud seed whose
   user-data is the unchanged builder-user-data.sh, through repo_relay.py.
   With --exercise, an earlier boot of a copy that is thrown away runs SCRIPT, the
   start script of one exercise, with the network of this machine. What asks its
   proxy, so not a container, reaches only WEB_HOSTS and each --host. The prepared
   image then holds its packages, web answers and Docker images, so the same
   script runs without the Internet.
4. Pack the emulator found on this machine, its firmware and modules, and the
   prepared disk with pack_bundle.py.
   With --disk-out, also write the prepared disk alone in the form that another
   machine downloads to make its own bundle (see ../README.md, "The disk for
   other machines").

The emulator runs later from the extracted bundle with an empty environment and
the shared libraries of THIS machine, so build the bundle where it will run.
A full build can fetch checksum-pinned Go inputs, the official image and guest
package files. --overlay-only uses cached Go inputs and never downloads an image,
runs QEMU or launches the guest relay.
The result establishes integrity of the inputs it names, not an independent
review of the image. The bundle is for local use: it holds the emulator of this
machine. Review licensing before redistributing it or the disk (see
scripts/guest-image/SESSION-IMAGE.md).
"""
import argparse
import gzip
import hashlib
import json
import os
import pathlib
import re
import shutil
import subprocess
import sys
import tempfile
import time
import urllib.request

HERE = pathlib.Path(__file__).resolve().parent
REPO = HERE.parents[2]
# The image release matches the mirror GUID pinned in builder-user-data.sh.
IMAGE_RELEASE = '2023.12.20261112.0'
IMAGE_NAME = f'al2023-kvm-{IMAGE_RELEASE}-kernel-6.1-x86_64.xfs.gpt.qcow2'
IMAGE_SHA256 = 'ef0fe2cdda2f6a8931dad1e1c66cb21d9f6b49c85e6025b185371e90028ea7e9'
IMAGE_BASE = f'https://cdn.amazonlinux.com/al2023/os-images/{IMAGE_RELEASE}/kvm/'
SIGNING_KEY = 'https://cdn.amazonlinux.com/al2023/_assets/AL2023_RSASSA_PKCS1_V1_5_SHA_256.pem'
# What `aws ssm start-session` starts. It is not in the repository of the image.
PLUGIN = 'session-manager-plugin.rpm'
PLUGIN_URL = 'https://s3.amazonaws.com/session-manager-downloads/plugin/1.2.936.0/linux_64bit/' + PLUGIN
PLUGIN_SHA256 = 'fc19705659ba96c8f007c9f421f6787abeb834c249f5c5cb0b1f595408249a12'
FIRMWARE = ('bios-256k.bin', 'efi-virtio.rom', 'kvmvapic.bin')
RELAY_MODULE = 'test/battle/image/session-relay.mod'
RELAY_SUM = 'test/battle/image/session-relay.sum'
RELAY_UNIT = 'guest/ssm-relay/tenkacloud-session-relay.service'
OVERLAY_TOOL = 'scripts/guest-image/session-overlay.py'
RELAY_PORT = 8099
HOST, HOST_RULE = '[a-z0-9.-]+', 'only a name in lower case on the usual port works'
# Where the start script of an exercise may fetch from through its proxy; --host adds one.
WEB_HOSTS = ('api.github.com', 'auth.docker.io', 'cdn.amazonlinux.com', 'codeload.github.com',
             'docker-images-prod.6aa30f8b08e16409b46e0173d6de2f56.r2.cloudflarestorage.com', 'files.pythonhosted.org', 'ghcr.io', 'github.com',
             'nodejs.org', 'objects.githubusercontent.com', 'pkg-containers.githubusercontent.com', 'production.cloudflare.docker.com',
             'production.cloudfront.docker.com', 'public.ecr.aws', 'pypi.org', 'raw.githubusercontent.com', 'registry-1.docker.io',
             'registry.npmjs.org', 'release-assets.githubusercontent.com')
BUILD_TIMEOUT = 3600
RECORD_TIMEOUT = 3 * 3600
CARGO_BYTES = 24 << 30  # sparse
DISK, PACKAGES = 'battle-disk.qcow2.gz', 'battle-disk.packages.txt'
NOTICE = f'''This disk is {IMAGE_NAME} of Amazon
with the changes of test/battle/image/builder-user-data.sh in
https://github.com/susumutomita/TenkaCloudSimulator: packages for exercises,
settings, and a session relay (MIT, built from that repository). Amazon neither
makes nor supports this changed disk.

Each package has its own licence, listed below. The disk holds the texts in
/usr/share/licenses, and the packages themselves are not changed. Their source
packages, named in the last column, are in the repository of Amazon Linux:
https://cdn.amazonlinux.com/al2023/core/mirrors/{IMAGE_RELEASE.rsplit('.', 1)[0]}/SRPMS/mirror.list
The source of session-manager-plugin is https://github.com/aws/session-manager-plugin

name\tversion\tlicence\tsource package
'''


def log(message):
    print(f'[build-bundle {time.strftime("%H:%M:%S")}] {message}', flush=True)


def sha256(path):
    digest = hashlib.sha256()
    with open(path, 'rb') as source:
        for chunk in iter(lambda: source.read(1 << 20), b''):
            digest.update(chunk)
    return digest.hexdigest()


def pinned_overlay_digest(user_data):
    """OVERLAY_SHA256 from builder-user-data.sh; the guest checks the served tar against it."""
    found = re.findall(r'^OVERLAY_SHA256=([0-9a-f]{64})\b', user_data, re.MULTILINE)
    if len(found) != 1:
        raise SystemExit('builder-user-data.sh must pin exactly one OVERLAY_SHA256')
    return found[0]


def validate_overlay_provenance(repo, receipt, user_data):
    """Reject stale build inputs before downloading an image or launching QEMU."""
    files = {RELAY_MODULE, RELAY_SUM, 'LICENSE', RELAY_UNIT, OVERLAY_TOOL}
    for folder in ('guest/ssm-relay', 'internal/workload/guestsession'):
        files.update(str(p.relative_to(repo)) for p in (repo / folder).glob('*.go')
                     if not p.name.endswith('_test.go'))
    if (receipt.get('version') != 1 or receipt.get('toolchain') != 'go1.26.11'
            or receipt.get('target') != {'GOOS': 'linux', 'GOARCH': 'amd64',
                                        'CGO_ENABLED': '0', 'GOAMD64': 'v1'}
            or receipt.get('flags') != ['-trimpath', '-buildvcs=false']
            or set(receipt.get('source_sha256', {})) != files
            or receipt.get('overlay_sha256') != pinned_overlay_digest(user_data)
            or not re.fullmatch(r'[0-9a-f]{64}', receipt.get('binary_sha256', ''))):
        raise SystemExit('invalid session overlay provenance; review and regenerate the pinned artifact')
    for name, expected in receipt['source_sha256'].items():
        path = repo / name
        if path.is_symlink() or not path.is_file() or sha256(path) != expected:
            raise SystemExit(f'session overlay source drift: {name}; review and regenerate the pinned artifact')


def data_directories(help_text):
    """Directories listed by `qemu-system-x86_64 -L help`, in search order."""
    return [pathlib.Path(line.strip()) for line in help_text.splitlines() if line.strip().startswith('/')]


def module_directory(emulator):
    """The emulator's module directory relative to its prefix, or None when built without modules.

    QEMU relocates its configured module directory relative to the executable, so a
    bundle keeps the same relative path under the tree (bin/../lib/...).
    """
    prefix = emulator.parent.parent
    candidates = [prefix / 'lib/qemu', prefix / 'lib64/qemu', *sorted((prefix / 'lib').glob('*/qemu'))]
    for candidate in candidates:
        if candidate.is_dir() and any(candidate.glob('accel-tcg-x86_64.*')):
            return candidate.relative_to(prefix)
    return None


def seed_command(seed_dir, iso):
    """A NoCloud seed with volume label cidata, using this platform's tool."""
    if sys.platform == 'darwin':
        return ['hdiutil', 'makehybrid', '-quiet', '-iso', '-joliet', '-iso-volume-name', 'cidata', '-joliet-volume-name', 'cidata',
                '-default-volume-name', 'cidata', '-o', str(iso), str(seed_dir)]
    tool = shutil.which('genisoimage') or shutil.which('mkisofs')
    if tool is None:
        raise SystemExit('genisoimage (or mkisofs) is required to write the NoCloud seed')
    return [tool, '-quiet', '-output', str(iso), '-volid', 'cidata', '-joliet', '-rock', str(seed_dir / 'user-data'), str(seed_dir / 'meta-data')]


def builder_command(emulator, disk, iso, serial, cpus, cargo=None, throwaway=False):
    """The one-time image builder boot: user networking reaches the relay at 10.0.2.2.

    The cargo disk of an exercise comes third, as /dev/vdc. A throwaway boot
    writes to it and to a temporary copy of the disk."""
    extra = ['-drive', f'file={cargo},if=virtio,format=raw,readonly={"off" if throwaway else "on"}'] if cargo else []
    return [str(emulator), '-machine', 'q35', '-accel', 'tcg', '-cpu', 'max', '-smp', str(cpus), '-m', '3072',
            '-display', 'none', '-no-reboot', '-monitor', 'none',
            '-drive', f'file={disk},if=virtio,format=qcow2,discard=unmap,snapshot={"on" if throwaway else "off"}',
            '-drive', f'file={iso},if=virtio,format=raw,readonly=on', *extra,
            '-netdev', 'user,id=n0', '-device', 'virtio-net-pci,netdev=n0',
            '-serial', f'file:{serial}']


def authority_command(directory):
    """A CA for offline_web.py that only this one image will trust."""
    return ['openssl', 'req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-sha256', '-days', '3650',
            '-subj', '/CN=TenkaCloud offline web of one guest image', '-addext', 'keyUsage=critical,keyCertSign',
            '-keyout', str(directory / 'ca.key'), '-out', str(directory / 'ca.pem')]


def boot(command, console, done, relay, timeout, **kwargs):
    """One boot with repo_relay.py beside it; the script inside must report that it finished."""
    earlier = refused_hosts(relay[1])
    relay_process = subprocess.Popen([sys.executable, '-I', str(HERE / 'repo_relay.py'), *relay])
    try:
        time.sleep(1)
        if relay_process.poll() is not None:
            raise SystemExit(f'repo_relay.py exited; is port {RELAY_PORT} free?')
        started = time.time()
        run(command, timeout=timeout, **kwargs)
        log(f'boot finished in {time.time() - started:.0f}s')
        finished = done in console.read_text(errors='replace')
    except (subprocess.TimeoutExpired, subprocess.CalledProcessError) as error:
        log(f'the emulator did not end by itself: {error}')
        finished = False
    finally:
        relay_process.terminate()
        relay_process.wait(timeout=30)
    if refused := refused_hosts(relay[1]) - earlier:
        log('the script asked for hosts that are not allowed; add them if it needs them: '
            + ' '.join(f'--host {host}' if re.fullmatch(HOST, host) else f'({host} cannot be allowed: {HOST_RULE})' for host in sorted(refused)))
    if not finished:
        if console.exists():
            print('\n'.join(console.read_text(errors='replace').splitlines()[-150:]), flush=True)
        raise SystemExit(f'the script in the guest did not finish; see {console}')


def refused_hosts(provenance):
    """The hosts that repo_relay.py refused, from its log."""
    path = pathlib.Path(provenance)
    entries = [json.loads(line) for line in path.read_text().splitlines()] if path.exists() else []
    return {entry['refused'] for entry in entries if 'refused' in entry}


def qcow2_header_length(path):
    """The runtime accepts a version 3 header only at its original 104-byte length."""
    with open(path, 'rb') as disk:
        header = disk.read(104)
    if header[:4] != b'QFI\xfb':
        raise SystemExit(f'{path} is not a qcow2 image')
    return int.from_bytes(header[4:8], 'big'), int.from_bytes(header[100:104], 'big')


def packages(console):
    """The packages in the disk, with licence and source package, from the console of its last boot."""
    lines = console.splitlines()
    found = sorted({line.removeprefix('PACKAGE ') for line in lines if line.startswith('PACKAGE ')})
    if f'PACKAGES {len(found)}' not in lines or not found:
        raise SystemExit('the list of packages on the console is not complete')
    return found


def write_disk(disk, console, out, url):
    """The disk alone, for a machine that adds its own emulator, and what a reader checks it against.

    A gzip member can be joined to others without being compressed again, so the
    reader makes its guest-bundle.tar.gz out of these bytes as they are."""
    listed = packages(console)
    out.mkdir(parents=True, exist_ok=False)
    with open(disk, 'rb') as source, open(out / DISK, 'xb') as raw, \
            gzip.GzipFile(filename='', fileobj=raw, mode='wb', compresslevel=6, mtime=0) as target:
        shutil.copyfileobj(source, target, 1 << 20)
    (out / PACKAGES).write_text(NOTICE + '\n'.join(listed) + '\n')
    pin = {'url': url or DISK, 'bytes': (out / DISK).stat().st_size, 'sha256': sha256(out / DISK),
           'disk_bytes': disk.stat().st_size, 'disk_sha256': sha256(disk), 'image_release': IMAGE_RELEASE}
    (out / 'battle-disk.json').write_text(json.dumps(pin, indent=2) + '\n')
    return pin


def fetch(url, target):
    log(f'download {url}')
    with urllib.request.urlopen(url, timeout=600) as response, open(target, 'wb') as out:
        shutil.copyfileobj(response, out, 1 << 20)


def scratch_directory(requested):
    """Creates the scratch directory this run owns and later removes.

    A named directory must not exist yet, so cleanup can never delete earlier
    or unrelated content."""
    if not requested:
        return pathlib.Path(tempfile.mkdtemp(prefix='battle-bundle-'))
    work = pathlib.Path(requested).resolve()
    try:
        work.mkdir(parents=True, exist_ok=False)
    except FileExistsError:
        raise SystemExit(f'--work {work} already exists; name a new directory') from None
    return work


def run(command, **kwargs):
    log('run ' + ' '.join(command[:4]) + (' ...' if len(command) > 4 else ''))
    return subprocess.run(command, check=True, **kwargs)


def build_session_overlay(repo, work, provenance, user_data, *, offline=False):
    """Build, but never execute, the relay and match the package bytes to the pin."""
    validate_overlay_provenance(repo, provenance, user_data)
    env = dict(os.environ, CGO_ENABLED='0', GOOS='linux', GOARCH='amd64', GOAMD64='v1',
               GOFLAGS='', GOENV='off', GOEXPERIMENT='', GOWORK='off', GOTOOLCHAIN='local')
    if offline:
        env.update(GOPROXY='off', GONOPROXY='none', GOSUMDB='off', GOINSECURE='', GOVCS='*:off')
    toolchain = subprocess.run(['go', 'env', 'GOVERSION'], cwd=repo, env=env,
                               capture_output=True, text=True, check=True).stdout.strip()
    if toolchain != provenance['toolchain']:
        raise SystemExit(f'session overlay requires {provenance["toolchain"]}, found {toolchain}')

    source_pins = provenance['source_sha256']
    local = work / 'local'
    local.mkdir()
    graph = work / 'relay-graph'
    graph.mkdir()
    # The alternate .mod and its same-stem .sum come from the exact reviewed
    # bytes. Go can maintain a .sum even in readonly module mode; build from
    # private copies and reject any modification instead of touching the pins.
    for name in (RELAY_MODULE, RELAY_SUM):
        source = repo / name
        shutil.copyfile(source, graph / source.name)

    def check_graph():
        for name in (RELAY_MODULE, RELAY_SUM):
            if sha256(graph / pathlib.Path(name).name) != source_pins[name]:
                raise SystemExit(f'session relay staged graph drift: {name}')

    check_graph()
    relay = work / 'tenkacloud-session-relay'
    run(['go', 'build', '-mod=readonly', f'-modfile={graph / pathlib.Path(RELAY_MODULE).name}',
         *provenance['flags'], '-o', str(relay), './guest/ssm-relay'], cwd=repo, env=env)
    check_graph()
    if sha256(relay) != provenance['binary_sha256']:
        raise SystemExit('session relay binary differs from reviewed provenance')

    overlay = local / 'session-overlay.tar'
    receipt = json.loads(run([sys.executable, '-I', str(repo / OVERLAY_TOOL),
                              '--binary', str(relay), '--binary-sha256', provenance['binary_sha256'],
                              '--unit', str(repo / RELAY_UNIT), '--unit-sha256', source_pins[RELAY_UNIT],
                              '--license', str(repo / 'LICENSE'), '--license-sha256', source_pins['LICENSE'],
                              '--output', str(overlay)], capture_output=True, text=True).stdout)
    expected = pinned_overlay_digest(user_data)
    observed = sha256(overlay)
    if receipt['overlaySHA256'] != observed or observed != expected:
        raise SystemExit(f'session overlay {observed} differs from the pinned receipt or user-data pin {expected}')
    return receipt


def main():
    parser = argparse.ArgumentParser(description=__doc__.split('\n')[0])
    parser.add_argument('--out', required=True, help='new directory for the verified bundle or overlay artifacts')
    parser.add_argument('--overlay-only', action='store_true',
                        help='build only the pinned relay and tar offline from cached Go inputs; never run QEMU')
    parser.add_argument('--work', help='new scratch directory (default: a temporary directory)')
    parser.add_argument('--qemu', help='qemu-system-x86_64 to bundle (default: the one on PATH)')
    parser.add_argument('--exercise', metavar='SCRIPT',
                        help='start script of one exercise (its rendered UserData) that must later run without the Internet')
    parser.add_argument('--host', action='append', default=[], metavar='NAME',
                        help='one more host, such as tools.example.com, that the script of --exercise may fetch from')
    parser.add_argument('--disk-out', metavar='NEW_DIR', help='also write the prepared disk alone, for other machines')
    parser.add_argument('--disk-url', metavar='URL', help='where that disk will be downloaded from, for its battle-disk.json')
    parser.add_argument('--cpus', type=int, default=max(1, min(4, os.cpu_count() or 1)))
    parser.add_argument('--keep-work', action='store_true')
    args = parser.parse_args()

    if args.host and not args.exercise:
        parser.error('--host is for the script of --exercise')
    for host in args.host:
        if not re.fullmatch(HOST, host):
            parser.error(f'--host {host}: {HOST_RULE}')
    if args.overlay_only and (args.qemu or args.exercise or args.disk_out):
        parser.error('--qemu, --exercise and --disk-out are not used with --overlay-only')
    if args.disk_url and not args.disk_out:
        parser.error('--disk-url is for the disk of --disk-out')
    if args.exercise and args.disk_out:
        parser.error('--disk-out is not for an exercise: its image holds a private key and what its script downloaded')
    exercise = pathlib.Path(args.exercise).read_bytes() if args.exercise else None
    if not args.overlay_only:
        if sys.platform not in ('linux', 'darwin') or os.uname().machine not in ('x86_64', 'aarch64', 'arm64'):
            raise SystemExit('the Battle runtime is qualified on Linux and macOS (amd64 or arm64) only; use WSL2 on Windows')
        found = args.qemu or shutil.which('qemu-system-x86_64')
        if not found:
            raise SystemExit('qemu-system-x86_64 not found (macOS: brew install qemu; Ubuntu: apt install qemu-system-x86)')
        emulator = pathlib.Path(found).resolve()
        version = subprocess.run([str(emulator), '--version'], capture_output=True, text=True, check=True).stdout.splitlines()[0]
        help_text = subprocess.run([str(emulator), '-L', 'help'], capture_output=True, text=True, check=True).stdout
        firmware = {}
        for name in FIRMWARE:
            match = next((d / name for d in data_directories(help_text) if (d / name).is_file()), None)
            if match is None:
                raise SystemExit(f'{name} not found in the emulator data directories')
            firmware[name] = match.resolve()
        modules = module_directory(emulator)

    user_data = (HERE / 'builder-user-data.sh').read_text()
    provenance = json.loads((HERE / 'session-overlay-provenance.json').read_text())

    out = pathlib.Path(args.out).resolve()
    if out.exists():
        raise SystemExit(f'--out {out} already exists; name a new directory')
    disk_out = pathlib.Path(args.disk_out).resolve() if args.disk_out else None
    if disk_out and disk_out.exists():
        raise SystemExit(f'--disk-out {disk_out} already exists; name a new directory')
    work = scratch_directory(args.work)
    try:
        # Always verify and build the exact guest artifact before any fetch or boot.
        receipt = build_session_overlay(REPO, work, provenance, user_data, offline=args.overlay_only)
        out.mkdir(parents=True, exist_ok=False)
        local = work / 'local'
        if args.overlay_only:
            shutil.copyfile(work / 'tenkacloud-session-relay', out / 'tenkacloud-session-relay')
            shutil.copyfile(local / 'session-overlay.tar', out / 'session-overlay.tar')
            print(json.dumps(receipt, sort_keys=True))
            return

        log(f'emulator {emulator} ({version}); modules {modules}; work {work}')
        # Official image, verified before use.
        download = work / 'download'
        download.mkdir()
        for name in ('SHA256SUMS', 'SHA256SUMS.RSASSA_PKCS1_V1_5_SHA_256', IMAGE_NAME):
            fetch(IMAGE_BASE + name, download / name)
        fetch(SIGNING_KEY, download / 'AL2023.pem')
        run(['openssl', 'dgst', '-sha256', '-verify', str(download / 'AL2023.pem'), '-signature',
             str(download / 'SHA256SUMS.RSASSA_PKCS1_V1_5_SHA_256'), str(download / 'SHA256SUMS')])
        listed = dict(reversed(line.split()) for line in (download / 'SHA256SUMS').read_text().splitlines() if line.strip())
        actual = sha256(download / IMAGE_NAME)
        if listed.get(IMAGE_NAME) != actual or actual != IMAGE_SHA256:
            raise SystemExit(f'image checksum mismatch: {actual}')
        fetch(PLUGIN_URL, local / PLUGIN)
        if sha256(local / PLUGIN) != PLUGIN_SHA256:
            raise SystemExit(f'checksum mismatch: {PLUGIN_URL}')

        # 3. One builder boot of a copy, through the loopback relay.
        disk = work / 'al2023-battle.qcow2'
        shutil.copyfile(download / IMAGE_NAME, disk)
        (download / IMAGE_NAME).unlink()
        seed = work / 'seed'
        seed.mkdir()
        (seed / 'user-data').write_text(user_data)
        (seed / 'meta-data').write_text('instance-id: tenkacloud-builder-1\nlocal-hostname: builder\n')
        iso = work / 'seed.iso'
        run(seed_command(seed, iso))
        shutil.copyfile(HERE / 'stack_database.py', local / 'stack_database.py')
        relay = [str(local), str(work / 'provenance.jsonl'), str(RELAY_PORT)]
        cargo = None
        if exercise is not None:
            cargo = work / 'exercise.raw'
            with open(cargo, 'wb') as empty:
                empty.truncate(CARGO_BYTES)
            (local / 'exercise.sh').write_bytes(exercise)
            shutil.copyfile(HERE / 'offline_web.py', local / 'offline_web.py')
            run(authority_command(local), capture_output=True)
            serial = work / 'recorder-serial.log'
            boot(builder_command(emulator, disk, iso, serial, args.cpus, cargo, throwaway=True), serial, 'RECORDER-DONE',
                 [*relay, *WEB_HOSTS, *args.host], RECORD_TIMEOUT, env=dict(os.environ, TMPDIR=str(work)))
        serial = work / 'builder-serial.log'
        boot(builder_command(emulator, disk, iso, serial, args.cpus, cargo), serial, 'BUILDER-DONE', relay, BUILD_TIMEOUT)
        if qcow2_header_length(disk) != (3, 104):
            raise SystemExit('prepared disk header is not the shipped version 3 / 104-byte header')
        if disk_out:
            log('compress the disk')
            log(json.dumps(write_disk(disk, serial.read_text(errors='replace'), disk_out, args.disk_url)))

        # 4. Bundle tree and pinned archive.
        tree = work / 'tree'
        (tree / 'bin').mkdir(parents=True)
        (tree / 'firmware').mkdir()
        (tree / 'images').mkdir()
        shutil.copyfile(emulator, tree / 'bin/qemu-system-x86_64')
        for name, path in firmware.items():
            shutil.copyfile(path, tree / 'firmware' / name)
        if modules is not None:
            (tree / modules).mkdir(parents=True)
            for module in (emulator.parent.parent / modules).glob('accel-tcg-x86_64.*'):
                shutil.copyfile(module, tree / modules / module.name)
        shutil.move(str(disk), tree / 'images/al2023-battle.qcow2')
        summary = json.loads(run([sys.executable, '-I', str(HERE.parent / 'pack_bundle.py'), str(tree),
                                  str(out / 'guest-bundle.tar.gz'), str(out / 'manifest.json'), 'bin/qemu-system-x86_64'],
                                 capture_output=True, text=True).stdout)
        summary.update(emulator=str(emulator), emulatorVersion=version, imageRelease=IMAGE_RELEASE,
                       baseDiskSha256=sha256(tree / 'images/al2023-battle.qcow2'), overlaySha256=receipt['overlaySHA256'],
                       platform=f'{sys.platform}/{os.uname().machine}')
        if exercise is not None:
            summary.update(exerciseSha256=hashlib.sha256(exercise).hexdigest())
        (out / 'build-summary.json').write_text(json.dumps(summary, indent=1, sort_keys=True) + '\n')
        print(json.dumps(summary, sort_keys=True))
    finally:
        if not args.keep_work:
            shutil.rmtree(work, ignore_errors=True)


if __name__ == '__main__':
    main()
