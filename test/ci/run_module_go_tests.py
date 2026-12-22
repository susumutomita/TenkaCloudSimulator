"""Run the module's complete race/coverage sweep within Go's package deadlines."""

import json
from pathlib import Path
import re
import shlex
import subprocess
import sys
from tempfile import TemporaryDirectory

FLAGS = ('test', '-p', '1', '-race', '-coverpkg=./...')
SERVER_PARTS = 4
CATALOG_PARTS = 6
STATE_SWEEP = 'TestCompositionRefusesStateWithForeignObjectsInPlaceOfTables'
SERVER = './internal/server'
CATALOG = './internal/aws/catalog'
NAME = re.compile(r'(?:Test|Example|Fuzz)\w*')


def listed_tests(output, parts=SERVER_PARTS):
    tests = sorted(line for line in output.splitlines() if NAME.fullmatch(line))
    if len(tests) < parts or len(tests) != len(set(tests)):
        raise ValueError('test inventory is empty, incomplete, or duplicated')
    return tests


def partitions(target, inventory, parts):
    # Each state sweep can consume most of a package deadline on its own.
    # Separate them before striping so new tests cannot shift heavy cases together.
    sweeps, regular = [], []
    for name in inventory:
        if target == SERVER and name.startswith(STATE_SWEEP):
            sweeps.append([name])
        else:
            regular.append(name)
    return sweeps + [regular[i::parts] for i in range(min(parts, len(regular)))]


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
        raise ValueError(f'test partition did not pass exactly its inventory: {expected}')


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
    manifests = []

    def manifest(name, packages, profile, part=None):
        data = {'head': head, 'profile': profile.name, 'packages': packages}
        if part is not None:
            data['part'] = part
        path = scratch / f'{name}.json'
        path.write_text(json.dumps(data))
        manifests.append(str(path))

    for label, target, package, parts in (
        ('server', SERVER, server, SERVER_PARTS),
        ('catalog', CATALOG, catalog, CATALOG_PARTS),
    ):
        inventory = listed_tests(subprocess.check_output([*go, *FLAGS, '-list', '.*', target], text=True), parts)
        groups = partitions(target, inventory, parts)
        parts = len(groups)
        for index, tests in enumerate(groups):
            profile = scratch / f'{label}-{index}.out'
            selector = '^(' + '|'.join(map(re.escape, tests)) + ')$'
            print(f'{label} test partition {index + 1}/{parts}: {len(tests)} tests', flush=True)
            run_partition([*go, *FLAGS, '-timeout=15m', '-count=1', '-json',
                           f'-coverprofile={profile}', '-run', selector, target], tests, package)
            manifest(f'{label}-{index}', [package], profile,
                     {'index': index, 'count': parts, 'listed': inventory, 'tests': tests})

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
