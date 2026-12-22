"""Run the module's complete race/coverage sweep within Go's package deadlines."""

import json
import os
from pathlib import Path
import re
import shlex
import subprocess
import sys
from tempfile import TemporaryDirectory

FLAGS = ('test', '-p', '1', '-race', '-coverpkg=./...')
SERVER_PARTS = 4
CATALOG_PARTS = 6
AWS_PARTS = 3
STATE_SWEEP = 'TestCompositionRefusesStateWithForeignObjectsInPlaceOfTables'
SERVER = './internal/server'
CATALOG = './internal/aws/catalog'
AWS = './internal/aws'
SPLITS = (
    ('server', SERVER, SERVER_PARTS, '15m'),
    ('catalog', CATALOG, CATALOG_PARTS, '15m'),
    ('aws', AWS, AWS_PARTS, '10m'),
)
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


# These external integrations were opt-in when AWS ran in the unsplit go
# test invocation. Keep running the tests themselves and accounting for
# their actual events, including when a partial configuration must fail.
PG_INPUTS = ('TCSIM_PG_TEST_BUNDLE', 'TCSIM_PG_TEST_PIN')
AWS_OPT_INS = {
    'TestDynamoDBSemanticSizeSDKHTTP': ('DYNAMODB_SIZE_SDK_PYTHON',),
    'TestEC2NetworkACLAssociationSDKLoopback': ('TCSIM_TEST_BOTO3_PYTHONPATH',),
    'TestPrivatePostgresGuestAndOwnedDatabase': PG_INPUTS,
    'TestRDSOwnedPrivatePostgresQuery': PG_INPUTS,
}


def inactive_opt_ins(target, env):
    if target != AWS:
        return set()
    return {name for name, inputs in AWS_OPT_INS.items() if not any(env.get(key) for key in inputs)}


def run_partition(command, expected, package, inactive=()):
    ran, passed, skipped = [], [], []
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
            if event.get('Action') == 'skip':
                skipped.append(test)
        if child.wait():
            raise subprocess.CalledProcessError(child.returncode, command)
    if set(skipped).difference(inactive):
        raise ValueError(f'unexpected skipped tests: {skipped}')
    if skipped:
        print(f'Optional integrations not configured (skipped): {skipped}', flush=True)
    if sorted(ran) != expected or sorted(passed + skipped) != expected:
        raise ValueError(f'test partition did not pass exactly its inventory: {expected}')


def run(go, output, scratch):
    head = subprocess.check_output(['git', 'rev-parse', 'HEAD'], text=True).strip()
    split_packages = {}
    for _, target, _, _ in SPLITS:
        package, = subprocess.check_output([*go, 'list', target], text=True).split()
        split_packages[target] = package
    packages = subprocess.check_output([*go, 'list', './...'], text=True).split()
    selected = set(split_packages.values())
    rest = [package for package in packages if package not in selected]
    if len(selected) != len(SPLITS) or len(rest) != len(packages) - len(SPLITS) or not rest:
        raise ValueError('expected distinct split packages in the module')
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

    for label, target, parts, deadline in SPLITS:
        package = split_packages[target]
        inventory = listed_tests(subprocess.check_output([*go, *FLAGS, '-list', '.*', target], text=True), parts)
        groups = partitions(target, inventory, parts)
        parts = len(groups)
        for index, tests in enumerate(groups):
            profile = scratch / f'{label}-{index}.out'
            selector = '^(' + '|'.join(map(re.escape, tests)) + ')$'
            print(f'{label} test partition {index + 1}/{parts}: {len(tests)} tests', flush=True)
            run_partition([*go, *FLAGS, f'-timeout={deadline}', '-count=1', '-json',
                           f'-coverprofile={profile}', '-run', selector, target], tests, package,
                          inactive_opt_ins(target, os.environ))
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
