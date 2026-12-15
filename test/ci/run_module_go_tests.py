"""Run the module's complete race/coverage sweep within Go's package deadlines."""

import json
from pathlib import Path
import re
import shlex
import subprocess
import sys
from tempfile import TemporaryDirectory

FLAGS = ('test', '-p', '1', '-race', '-coverpkg=./...')
PARTS = 3  # Same server partition count as the hosted race matrix.
SERVER = './internal/server'
CATALOG = './internal/aws/catalog'
NAME = re.compile(r'(?:Test|Example|Fuzz)\w*')


def listed_tests(output):
    tests = sorted(line for line in output.splitlines() if NAME.fullmatch(line))
    if len(tests) < PARTS or len(tests) != len(set(tests)):
        raise ValueError('server test inventory is empty, incomplete, or duplicated')
    return tests


def run_partition(command, expected, package):
    ran, passed = [], []
    with subprocess.Popen(command, stdout=subprocess.PIPE, text=True) as child:
        for line in child.stdout:
            try:
                event = json.loads(line)
            except json.JSONDecodeError:
                print(line, end='')
                continue
            if 'Output' in event:
                print(event['Output'], end='')
            if event.get('Package') != package:
                continue
            test = event.get('Test', '')
            if '/' in test or not NAME.fullmatch(test):
                continue
            if event.get('Action') == 'run':
                ran.append(test)
            if event.get('Action') == 'pass':
                passed.append(test)
        if child.wait():
            raise subprocess.CalledProcessError(child.returncode, command)
    if sorted(ran) != expected or sorted(passed) != expected:
        raise ValueError(f'server test partition did not pass exactly its inventory: {expected}')


def run(go, output, scratch):
    head = subprocess.check_output(['git', 'rev-parse', 'HEAD'], text=True).strip()
    server, = subprocess.check_output([*go, 'list', SERVER], text=True).split()
    catalog, = subprocess.check_output([*go, 'list', CATALOG], text=True).split()
    packages = subprocess.check_output([*go, 'list', './...'], text=True).split()
    rest = [package for package in packages if package not in (server, catalog)]
    if server == catalog or len(rest) != len(packages) - 2 or not rest:
        raise ValueError('expected distinct server and AWS catalog packages in the module')
    expected = scratch / 'packages.txt'
    expected.write_text('\n'.join(packages) + '\n')
    inventory = listed_tests(subprocess.check_output([*go, *FLAGS, '-list', '.*', SERVER], text=True))
    manifests = []

    def manifest(name, packages, profile, part=None):
        data = {'head': head, 'profile': profile.name, 'packages': packages}
        if part is not None:
            data['part'] = part
        path = scratch / f'{name}.json'
        path.write_text(json.dumps(data))
        manifests.append(str(path))

    for index in range(PARTS):
        tests = inventory[index::PARTS]
        profile = scratch / f'server-{index}.out'
        selector = '^(' + '|'.join(map(re.escape, tests)) + ')$'
        print(f'Server test partition {index + 1}/{PARTS}: {len(tests)} tests', flush=True)
        run_partition([*go, *FLAGS, '-timeout=15m', '-count=1', '-json',
                       f'-coverprofile={profile}', '-run', selector, SERVER], tests, server)
        manifest(f'server-{index}', [server], profile,
                 {'index': index, 'count': PARTS, 'listed': inventory, 'tests': tests})

    # Hosted CI already runs this catalog package with a 15-minute limit.
    profile = scratch / 'catalog.out'
    subprocess.run([*go, *FLAGS, '-timeout=15m', '-count=1', f'-coverprofile={profile}', CATALOG], check=True)
    manifest('catalog', [catalog], profile)

    profile = scratch / 'rest.out'
    subprocess.run([*go, *FLAGS, '-count=1', f'-coverprofile={profile}', *rest], check=True)
    manifest('rest', rest, profile)
    subprocess.run([sys.executable, str(Path(__file__).resolve().parents[2] / 'scripts' / 'check-coverage.py'),
                    'merge', str(output), str(expected), head, *manifests], check=True)


def main(go, output):
    output = Path(output)
    output.unlink(missing_ok=True)
    with TemporaryDirectory(prefix='go-module-tests-') as directory:
        run(shlex.split(go), output, Path(directory))


if __name__ == '__main__':
    main(*sys.argv[1:])
