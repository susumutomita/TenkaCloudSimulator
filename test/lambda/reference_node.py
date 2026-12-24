"""Run the tests of the Node.js layers with the version whose results they expect.

The tests compare the layers with Node.js itself, and messages, error codes and
some results differ between its versions. A machine with another version gets
the official archive of this one, which must have the digest below.

usage: python3 test/lambda/reference_node.py [test file ...]
"""
import hashlib
import io
import platform
import shutil
import subprocess
import sys
import tarfile
import tempfile
import urllib.request
from pathlib import Path

VERSION = 'v24.19.0'
# From https://nodejs.org/dist/v24.19.0/SHASUMS256.txt
DIGESTS = {
    'darwin-arm64': '3f1cf157479c1480352083105e13faf9d008ede98e7e157746b6df940d197b94',
    'darwin-x64': 'd35e95230f46f6f0751df497c56622c6735e05d5e1fb1630996a005b9d328fe4',
    'linux-arm64': '01443c1e1a29e531ccad5a46fefa6df490d2189c49f7955904aecdbb0fe86fdc',
    'linux-x64': '14b342e71204f811bde6153be8e04b62aef63c236fef92b55f9c83154b409647',
}
HERE = Path(__file__).resolve().parent


def installed():
    node = shutil.which('node')
    if node and subprocess.run([node, '--version'], capture_output=True, text=True).stdout.strip() == VERSION:
        return node
    return None


def unpack(archive, digest, name, directory):
    """Write only the node command of a verified archive into the directory."""
    if hashlib.sha256(archive).hexdigest() != digest:
        raise SystemExit(f'{name}: the archive does not have the expected SHA-256')
    with tarfile.open(fileobj=io.BytesIO(archive), mode='r:xz') as files:
        command = files.extractfile(f'{name}/bin/node')
        target = Path(directory) / 'node'
        target.write_bytes(command.read())
    target.chmod(0o700)
    return str(target)


def fetch(directory):
    machine = {'x86_64': 'x64', 'amd64': 'x64', 'aarch64': 'arm64'}.get(platform.machine().lower(), platform.machine().lower())
    system = f'{platform.system().lower()}-{machine}'
    if system not in DIGESTS:
        raise SystemExit(f'Install Node.js {VERSION} to run these tests on {system}')
    name = f'node-{VERSION}-{system}'
    with urllib.request.urlopen(f'https://nodejs.org/dist/{VERSION}/{name}.tar.xz', timeout=60) as answer:
        archive = answer.read()
    return unpack(archive, DIGESTS[system], name, directory)


def main(names):
    tests = names or sorted(str(path) for path in HERE.glob('*.test.mjs'))
    with tempfile.TemporaryDirectory(prefix='reference-node-') as directory:
        node = installed() or fetch(directory)
        print(f'Node.js {VERSION}: {node}', flush=True)
        return subprocess.run([node, '--test', *tests]).returncode


if __name__ == '__main__':
    sys.exit(main(sys.argv[1:]))
