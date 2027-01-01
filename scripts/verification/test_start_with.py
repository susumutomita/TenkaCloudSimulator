"""scripts/start-with.sh with stand-ins for Go and Cargo, and checkouts in a temporary directory."""
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

SCRIPT = Path(__file__).resolve().parents[1] / 'start-with.sh'
COMPILER = '''#!/bin/sh
[ ! -e fail ] || exit 1
while [ "$1" != -o ]; do shift; done
printf '#!/bin/sh\\necho %s\\n' "$(cat version)" > "$2"
chmod +x "$2"
'''
# Runs in rust/ and leaves the program where Cargo does.
CARGO = '''#!/bin/sh
[ ! -e ../fail ] || exit 1
case " $* " in *' --locked --release '*) ;; *) exit 1 ;; esac
while [ "$1" != --target-dir ]; do shift; done
mkdir -p "$2/release"
printf '#!/bin/sh\\necho rust %s\\n' "$(cat ../version)" > "$2/release/tenkacloud-simulator"
'''
SHOW = '"$TENKA_SIMULATOR"; tenkacloud-simulator; pwd -P; exit 7'


class StartWith(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name).resolve()
        (self.root / 'bin').mkdir()
        (self.root / 'application').mkdir()
        self.program('go', COMPILER)
        self.program('cargo', CARGO)
        self.program('docker', '#!/bin/sh\nexit 1\n')
        self.env = {'PATH': f'{self.root}/bin:{os.environ["PATH"]}', 'HOME': str(self.root), 'GIT_CONFIG_NOSYSTEM': '1',
                    'GIT_AUTHOR_NAME': 'Test', 'GIT_AUTHOR_EMAIL': 'test@example.com',
                    'GIT_COMMITTER_NAME': 'Test', 'GIT_COMMITTER_EMAIL': 'test@example.com'}
        self.origin, self.checkout = self.root / 'origin', self.root / 'a checkout'
        (self.origin / 'scripts').mkdir(parents=True)
        shutil.copy(SCRIPT, self.origin / 'scripts')
        (self.origin / '.gitignore').write_text('dist\nfail\ntarget\n')
        (self.origin / 'rust').mkdir()
        (self.origin / 'rust/Cargo.toml').touch()
        self.git(self.origin, 'init', '--quiet', '--initial-branch=main')
        self.publish('one')
        self.git(self.root, 'clone', '--quiet', self.origin, self.checkout)
        self.publish('two')

    def program(self, name, text):
        path = self.root / 'bin' / name
        path.write_text(text)
        path.chmod(0o755)

    def git(self, directory, *args):
        subprocess.run(['git', '-C', directory, *args], env=self.env, check=True, capture_output=True)

    def publish(self, version):
        (self.origin / 'version').write_text(version)
        self.git(self.origin, 'add', '.')
        self.git(self.origin, 'commit', '--quiet', '-m', version)

    def start(self, *command, **env):
        return subprocess.run([self.checkout / 'scripts/start-with.sh', *(command or ('sh', '-c', SHOW))], cwd=self.root / 'application',
                              env=self.env | env, capture_output=True, text=True, timeout=60)

    def check(self, version, reason=None, **env):
        result = self.start(**env)
        *notes, first, second, directory = result.stdout.splitlines()
        self.assertEqual([first, second, directory], [version, version, str(self.root / 'application')], result)
        self.assertEqual(result.returncode, 7)
        self.assertEqual(any('Not updated' in note for note in notes), reason is not None, notes)
        self.assertIn(reason or 'Building', result.stdout)
        self.assertEqual([path.name for path in (self.checkout / 'dist').iterdir()], ['tenkacloud-simulator'])
        return result.stdout

    def test_runs_the_command_with_the_newest_version(self):
        self.check('two')
        self.publish('three')
        self.check('three')

    def test_leaves_other_work_as_it_is(self):
        self.check('one', 'START_WITH_UPDATE=0', START_WITH_UPDATE='0')
        self.git(self.checkout, 'switch', '--quiet', '-c', 'topic')
        self.check('one', 'is on topic')
        self.git(self.checkout, 'switch', '--quiet', 'main')
        (self.checkout / 'version').write_text('mine')
        self.check('mine', 'not committed')

    def test_uses_the_present_version_without_a_connection(self):
        self.origin.rename(self.root / 'away')
        self.check('one', 'git pull failed')

    def test_does_not_start_after_a_failed_build(self):
        self.check('two')
        (self.checkout / 'fail').touch()
        for result, message in ((self.start(), 'the build failed'), (self.start(GO='absent'), 'Go is required')):
            self.assertEqual((result.returncode, message in result.stderr), (1, True), result)
            self.assertNotIn('two', result.stdout)
        self.assertEqual([path.name for path in (self.checkout / 'dist').iterdir()], ['tenkacloud-simulator'])

    def test_builds_the_rust_program_on_request(self):
        self.check('rust two', START_WITH_RUST='1')
        self.check('two', START_WITH_RUST='0')
        (self.checkout / 'fail').touch()
        for env, message in (({'START_WITH_RUST': '1'}, 'the build failed'), ({'START_WITH_RUST': '1', 'CARGO': 'absent'}, 'Rust is required'),
                             ({'START_WITH_RUST': 'yes'}, 'START_WITH_RUST is 1')):
            result = self.start(**env)
            self.assertEqual((result.returncode, message in result.stderr, result.stdout.count('two')), (1, True, 0), result)
        self.assertEqual([path.name for path in (self.checkout / 'dist').iterdir()], ['tenkacloud-simulator'])

    def test_needs_a_command(self):
        result = subprocess.run([self.checkout / 'scripts/start-with.sh'], env=self.env, capture_output=True, text=True, timeout=60)
        self.assertEqual((result.returncode, 'name the command' in result.stderr), (1, True))

    def test_tells_when_the_engine_has_little_memory(self):
        for memory, name, hints in ((4096360448, 'colima', 2), (4096360448, 'docker-desktop', 1), (8319066112, 'colima', 0)):
            self.program('docker', f'#!/bin/sh\necho {memory} {name}\n')
            output = self.check('two')
            self.assertEqual(('only 3906 MiB' in output) + ('colima start --memory 8' in output), hints, output)


if __name__ == '__main__':
    unittest.main()
