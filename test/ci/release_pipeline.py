"""Offline regressions for immutable packaging and fail-closed release validation."""
import ast
import contextlib
import hashlib
import importlib.util
import inspect
import io
import json
import os
from pathlib import Path
import re
import shlex
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[2]


def load(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


build = load('release_build', ROOT / 'scripts/build-release.py')
verify = load('release_verify', ROOT / 'scripts/verify-release.py')
tag_check = load('release_tag', ROOT / 'scripts/verify-release-tag.py')
smoke = load('release_smoke', ROOT / 'test/ci/release_smoke.py')
COMMIT = 'a' * 40
FLAGS = ['-mod=readonly', '-trimpath', '-buildvcs=false', '-ldflags=-s -w']


class ReleaseCLITests(unittest.TestCase):
    root = ('Usage of simulator:\n  -aws-route value\n  -aws-emulator-dir string\n'
            '  -aws-sdk-dir string\n  -ssm-key-file string\n')
    graph = 'entra-graph register-application --directory DIR --display-name NAME\n'
    saml = 'Usage of entra-saml:\n  -wait-for-sp\n'

    def check(self, replace=None, status=None):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            binary = directory / 'candidate'
            commands = {'--help': self.root, 'entra-graph --help': self.graph, 'entra-saml --help': self.saml}
            commands.update(replace or {})
            cases = [f'{shlex.quote(cmd)}) printf "%s" {shlex.quote(text)}; exit {1 if status == cmd else 0};;'
                     for cmd, text in commands.items()]
            binary.write_text('#!/bin/sh\ncase "$*" in\n' + '\n'.join(cases) + '\n*) exit 2;;\nesac\n')
            binary.chmod(0o700)
            smoke.check_cli(binary, directory)

    def test_complete_help(self):
        self.check()

    def test_old_or_similarly_named_flags_do_not_count(self):
        with self.assertRaisesRegex(ValueError, 'aws-route'):
            self.check({'--help': 'Usage of simulator:\n  -listen string\n'})
        for flag in ('aws-route', 'aws-emulator-dir', 'aws-sdk-dir', 'ssm-key-file'):
            with self.subTest(flag=flag), self.assertRaisesRegex(ValueError, flag):
                text = self.root.replace('-' + flag, '-' + flag + '-legacy')
                self.check({'--help': text + f'    See --{flag} in another command\n'})
        with self.assertRaisesRegex(ValueError, 'wait-for-sp'):
            self.check({'entra-saml --help': self.saml.replace('wait-for-sp', 'wait-for-sp-timeout')})

    def test_only_the_graph_registration_command_counts(self):
        for line in ('entra-graph register-application-old --directory DIR',
                     'See entra-graph register-application --directory DIR', 'register-application'):
            with self.subTest(line=line), self.assertRaisesRegex(ValueError, 'register-application'):
                self.check({'entra-graph --help': line})

    def test_empty_or_unsuccessful_help_is_rejected_even_when_flags_are_printed(self):
        for cmd in ('--help', 'entra-graph --help', 'entra-saml --help'):
            with self.subTest(command=cmd), self.assertRaises(ValueError):
                self.check({cmd: ''})
            with self.subTest(command=cmd), self.assertRaises(subprocess.CalledProcessError):
                self.check(status=cmd)


class ManifestTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.directory = Path(self.temporary.name)
        self.info = {'source_commit': COMMIT, 'version': 'v0.1.0', 'host_protocol': 1,
                     'source_repository': 'https://github.com/susumutomita/TenkaCloudSimulator',
                     'toolchain': 'go version go1.26.12 linux/amd64',
                     'cgo_enabled': False, 'build_flags': FLAGS,
                     'targets': [t.replace('_', '/') for t in verify.TARGETS]}
        for name in verify.ASSETS - {'BUILDINFO.json'}:
            (self.directory / name).write_bytes(b'fixture-binary-' + name.encode())
        self.refresh()

    def refresh(self):
        (self.directory / 'BUILDINFO.json').write_text(json.dumps(self.info))
        (self.directory / 'SHA256SUMS').write_text(''.join(
            f'{hashlib.sha256((self.directory / n).read_bytes()).hexdigest()}  {n}\n'
            for n in sorted(verify.ASSETS)))

    def check(self):
        return verify.verify(self.directory, COMMIT, 'v0.1.0')

    def test_complete_candidate(self):
        self.assertEqual(self.check(), self.info)

    def test_wrong_source_and_version(self):
        with self.assertRaises(ValueError):
            verify.verify(self.directory, 'b' * 40)
        with self.assertRaises(ValueError):
            verify.verify(self.directory, COMMIT, 'v0.2.0')
        with self.assertRaises(ValueError):
            verify.verify(self.directory, 'HEAD')

    def test_corrupted_asset(self):
        (self.directory / sorted(verify.ASSETS)[-1]).write_bytes(b'tampered')
        with self.assertRaisesRegex(ValueError, 'checksum mismatch'):
            self.check()

    def test_extra_missing_and_link_assets(self):
        extra = self.directory / 'extra'
        extra.write_bytes(b'extra')
        with self.assertRaises(ValueError):
            self.check()
        extra.unlink()
        target = self.directory / 'tenkacloud-simulator_linux_amd64'
        data = target.read_bytes()
        target.unlink()
        with self.assertRaises(ValueError):
            self.check()
        outside = self.directory.parent / (self.directory.name + '-link-target')
        outside.write_bytes(data)
        self.addCleanup(outside.unlink)
        target.symlink_to(outside)
        with self.assertRaisesRegex(ValueError, 'regular files'):
            self.check()

    def test_manifest_entry_rejections(self):
        manifest = self.directory / 'SHA256SUMS'
        good = manifest.read_text()
        first = good.splitlines()[0]
        for bad in (good + first + '\n', '\n'.join(good.splitlines()[1:]) + '\n',
                    good.replace('  BUILDINFO.json', '  ../BUILDINFO.json'),
                    good.replace('  BUILDINFO.json', '  unexpected'),
                    good.replace('  BUILDINFO.json', ' BUILDINFO.json'),
                    good + '\n'):
            with self.subTest(manifest=bad):
                manifest.write_text(bad)
                with self.assertRaises(ValueError):
                    self.check()

    def test_provenance_rejections(self):
        for key, value in [('source_commit', 'b' * 40), ('version', 'v0.2.0'),
                           ('toolchain', 'go version go1.25.0 linux/amd64'),
                           ('targets', ['linux/amd64']), ('cgo_enabled', True),
                           ('source_repository', 'https://example.invalid/fork'),
                           ('build_flags', ['-race']), ('host_protocol', 2),
                           ('host_protocol', True), ('host_protocol', '1')]:
            with self.subTest(key=key):
                old = self.info[key]
                self.info[key] = value
                self.refresh()
                with self.assertRaises(ValueError):
                    self.check()
                self.info[key] = old

    def test_previous_patch_toolchain_refused(self):
        self.info['toolchain'] = 'go version go1.26.11 linux/amd64'
        self.refresh()
        with self.assertRaisesRegex(ValueError, 'pinned Go 1.26.12'):
            self.check()

    def test_missing_host_protocol_refused(self):
        del self.info['host_protocol']
        self.refresh()
        with self.assertRaises(ValueError):
            self.check()


class TagTests(unittest.TestCase):
    def check(self, objects):
        with patch.object(tag_check.subprocess, 'check_output', side_effect=[
                json.dumps({'object': obj}) for obj in objects]) as api:
            tag_check.verify_tag('owner/repo', 'v0.1.0', COMMIT)
            return api.call_args_list

    def test_lightweight_and_annotated_tags(self):
        self.assertEqual(len(self.check([{'sha': COMMIT, 'type': 'commit'}])), 1)
        calls = self.check([{'sha': 'b' * 40, 'type': 'tag'}, {'sha': COMMIT, 'type': 'commit'}])
        self.assertEqual(calls[1].args[0], ['gh', 'api', 'repos/owner/repo/git/tags/' + 'b' * 40])

    def test_moved_malformed_or_nested_tags_fail_closed(self):
        for objects in ([{'sha': 'b' * 40, 'type': 'commit'}],
                        [{'sha': COMMIT, 'type': 'tree'}],
                        [{'sha': '--unexpected', 'type': 'tag'}],
                        [{'sha': 'b' * 40, 'type': 'tag'}] * 16):
            with self.subTest(objects=objects), self.assertRaises(ValueError):
                self.check(objects)


class WorkflowTests(unittest.TestCase):
    def test_go_security_patch_pin_is_consistent(self):
        for name, count in [('ci.yml', 11), ('release.yml', 1)]:
            workflow = (ROOT / '.github/workflows' / name).read_text()
            pins = [line.strip() for line in workflow.splitlines()
                    if line.strip().startswith('go-version:')]
            self.assertEqual(pins, ["go-version: '1.26.12'"] * count)

    FULL_RUN = "startsWith(github.ref, 'refs/tags/') || github.event_name == 'workflow_dispatch'"
    HEAVY_JOBS = ('console-acceptance', 'go-test', 'platform-audit', 'ssm-documents-browser')
    QUICK_JOBS = ('checks', 'go-static')
    # Everything a step of `checks` that also runs in a quick run may run. A
    # command must match one line in full, so that a new kind of command has to
    # be added here, where a reviewer sees it. No line starts the Go toolchain,
    # a browser script or an end-to-end script.
    QUICK_COMMANDS = (
        r'npm ci --prefix tools/(scalar|console) --ignore-scripts --no-audit --no-fund',
        r'npm audit --prefix tools/(scalar|console) --audit-level=high',
        r'node tools/(scalar|console)/build\.mjs',
        r'python3 tools/scalar/notices\.py',
        r'git diff --exit-code --( [\w./-]+)+',
        r'node --test( (test/console|tools/console/tests?)/[\w.*-]+\.test\.mjs)+',
        r'python3 test/ci/release_pipeline\.py',
        # The Node.js that the layers are compared with; its version and digest are pinned.
        r'python3 test/lambda/reference_node\.py',
        r'python3 test/lambda/test_pkgutil\.py',
        r'python3 test/lambda/test_python_runtime\.py',
        # The native pydantic_core to compare with; its versions are pinned.
        r'python3 -m venv /tmp/simulator-pydantic',
        r'/tmp/simulator-pydantic/bin/pip install -r test/lambda/requirements\.txt',
        r'/tmp/simulator-pydantic/bin/python test/lambda/test_pydantic_core\.py',
        r'make verify-assets',
        r"python3 -m unittest discover -s (scripts/verification|test/battle/image) -p 'test_\*\.py'",
        r'python3 scripts/smithy-contracts\.py --check',
        r'python3 scripts/test-(smithy-contracts|software-factory|factory-acceptance|coverage-gate)\.py',
    )
    # Whatever the list above comes to allow, a quick step names none of these:
    # the go command, a .cjs browser script, a path under test/e2e/.
    NEVER_QUICK = re.compile(r'(^|[^\w./-])go\s|\.cjs\b|test/e2e/')

    def quick_command_allowed(self, command):
        return (any(re.fullmatch(allowed, command) for allowed in self.QUICK_COMMANDS)
                and not self.NEVER_QUICK.search(command))

    def quick_steps(self):
        """The actions and the commands of the steps of `checks` that are not full-run steps."""
        workflow = (ROOT / '.github/workflows/ci.yml').read_text()
        checks = workflow.split('\n  checks:\n', 1)[1].split('\n  go-static:\n', 1)[0]
        actions, commands = [], []
        for step in checks.split('\n      - ')[1:]:
            lines = [line for line in step.splitlines() if not line.lstrip().startswith('#')]
            if '        if: ' + self.FULL_RUN in lines:
                continue
            runs = [index for index, line in enumerate(lines) if line.startswith('        run:')]
            if not runs:
                # A step without a command is an action; nothing else is a step.
                self.assertTrue(lines[0].startswith('uses: '), step)
                actions.append(lines[0][6:].split('@')[0])
                continue
            self.assertEqual(len(runs), 1, step)
            self.assertNotIn('uses:', step)
            value = lines[runs[0]][12:].strip()
            script = [line[10:] for line in lines[runs[0] + 1:] if line.startswith(' ' * 10)]
            if value == '|':
                commands += script  # A literal block: one command a line.
            elif value == '>-':
                commands.append(' '.join(line.strip() for line in script))  # A folded block: one command.
            else:
                self.assertEqual(script, [], step)
                commands.append(value)
        return actions, commands

    @staticmethod
    def make_rules(makefile, target):
        """Every rule line of the Makefile whose targets include the target."""
        return [line for line in makefile.splitlines()
                if re.match(r'[^\t#:=]+:(?!=)', line) and target in line.split(':', 1)[0].split()]

    @staticmethod
    def make_recipe(makefile, rule):
        recipe = []
        for line in makefile.split('\n' + rule + '\n', 1)[1].splitlines():
            if line.startswith('\t'):
                recipe.append(line[1:])
            elif line.strip() and not line.startswith('#'):
                break  # Neither a blank line nor a comment ends a recipe; the next rule does.
        return recipe

    def gate_script(self):
        workflow = (ROOT / '.github/workflows/ci.yml').read_text()
        final = workflow.split('\n  ci:\n', 1)[1].split('\n  e2e:\n', 1)[0]
        step = final.split('      - name: Require every gate job of this run to succeed\n', 1)[1]
        body = step.split('        run: |\n', 1)[1].split('\n      - ', 1)[0]
        return '\n'.join(line[10:] for line in body.splitlines())

    def gate(self, full, **results):
        env = {'PATH': os.environ['PATH'], 'FULL_RUN': full}
        for job in self.HEAVY_JOBS + self.QUICK_JOBS:
            env[job.upper().replace('-', '_')] = results.get(job.replace('-', '_'), 'success')
        return subprocess.run(['bash', '-e', '-c', self.gate_script()], env=env,
                              stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True).returncode

    def test_pull_requests_and_main_run_only_the_quick_jobs(self):
        workflow = (ROOT / '.github/workflows/ci.yml').read_text()
        for name in self.HEAVY_JOBS + ('e2e',):
            head = workflow.split('\n  %s:\n' % name, 1)[1].split('\n    steps:\n', 1)[0]
            self.assertEqual([line for line in head.splitlines() if line.startswith('    if:')],
                             ['    if: ' + self.FULL_RUN], name)
        for name in self.QUICK_JOBS:
            head = workflow.split('\n  %s:\n' % name, 1)[1].split('\n    steps:\n', 1)[0]
            self.assertNotIn('if:', head, name)
        final = workflow.split('\n  ci:\n', 1)[1].split('\n  e2e:\n', 1)[0]
        self.assertIn('    needs: [console-acceptance, checks, go-static, go-test, platform-audit, ssm-documents-browser]\n'
                      '    if: always()\n', final)
        self.assertIn('      FULL_RUN: ${{ ' + self.FULL_RUN + ' }}\n', final)

    def test_quick_checks_start_no_go_test_or_build(self):
        workflow = (ROOT / '.github/workflows/ci.yml').read_text()
        checks = workflow.split('\n  checks:\n', 1)[1].split('\n  go-static:\n', 1)[0]
        full = '        if: ' + self.FULL_RUN + '\n'
        acceptance = 'python3 scripts/factory_acceptance.py'
        provision = full + '        run: go mod download\n'
        accept = full + '        run: ' + acceptance + '\n'
        self.assertIn(provision + '      - name: Run the registered factory acceptance suites\n' + accept, checks)
        self.assertIn(full + '        run: make build cross-check\n', checks)
        # A step of the job is either unconditional or a full-run step; none is switched off.
        self.assertEqual([line + '\n' for line in checks.splitlines() if 'if:' in line], [full] * 4)
        self.assertNotIn('shell:', checks)
        for step in checks.split('\n      - ')[1:]:
            if full in step + '\n':
                continue
            lines = [line for line in step.splitlines() if not line.lstrip().startswith('#')]
            for command in ('go test', 'go build', 'go run', 'make test', 'make build', 'make before-commit',
                            'make e2e', 'factory_acceptance', 'govulncheck', 'cross-check',
                            'playwright', 'test/e2e/check.py'):
                self.assertNotIn(command, '\n'.join(lines).lower(), command)
        # The quick step lists the commands of make test-scripts itself, so that it
        # can leave the Go acceptance run out; it must not drift from the Makefile.
        makefile = (ROOT / 'Makefile').read_text()
        self.assertEqual(self.make_rules(makefile, 'test-scripts'), ['test-scripts:'])
        recipe = [line.replace('$(PYTHON)', 'python3') for line in self.make_recipe(makefile, 'test-scripts:')]
        self.assertEqual(recipe.count(acceptance), 1)
        quick = checks.split('      - name: Check embedded assets and script gates\n', 1)[1]
        quick = quick.split('        run: |\n', 1)[1].split('\n      - ', 1)[0]
        self.assertEqual([line[10:] for line in quick.splitlines()],
                         ['make verify-assets'] + [line for line in recipe if line != acceptance])

    def test_quick_checks_run_only_the_listed_commands(self):
        # The list of forbidden words above cannot name every way to start a
        # browser, an end-to-end script or Go; these spellings got past it.
        for spelling in ('node test/console/ec2_vpc_create_browser.cjs', 'python3 test/e2e/aws_catalog_fixtures.py',
                         'go vet ./...', 'python3 scripts/factory_acceptance.py', 'python3 scripts/check-cross-build.py',
                         'node --test test/e2e/case.test.mjs', 'make verify-assets test',
                         'git diff --exit-code -- Makefile && go vet ./...',
                         'node --test test/console/sns-subscriptions.test.mjs; go version'):
            self.assertFalse(self.quick_command_allowed(spelling), spelling)
        actions, commands = self.quick_steps()
        self.assertEqual(actions, ['actions/checkout', 'actions/setup-go'])
        self.assertIn('make verify-assets', commands)
        for command in commands:
            self.assertTrue(self.quick_command_allowed(command), command)

    def test_make_test_is_the_script_gates_the_go_gate_and_the_statement_floor(self):
        # The quick run mirrors make test-scripts and a full run make test-go;
        # a third gate must not join make test without this test noticing.
        makefile = (ROOT / 'Makefile').read_text()
        self.assertEqual(self.make_rules(makefile, 'test'), ['test: test-scripts test-go'])
        self.assertEqual(self.make_recipe(makefile, 'test: test-scripts test-go'),
                         ['$(PYTHON) scripts/check-coverage.py $(COVERAGE_PROFILE)'])

    def test_quick_jobs_and_the_gate_cannot_pass_by_being_switched_off(self):
        workflow = (ROOT / '.github/workflows/ci.yml').read_text()
        self.assertNotIn('continue-on-error', workflow)
        self.assertNotIn('defaults:', workflow)
        static = workflow.split('\n  go-static:\n', 1)[1].split('\n  go-test:\n', 1)[0]
        self.assertTrue(static.endswith('      - name: Check Go format, vet and module integrity\n'
                                        '        run: |\n'
                                        '          make format-check vet\n'
                                        '          go mod verify'), static)
        self.assertNotIn('if:', static)
        self.assertNotIn('shell:', static)
        self.assertEqual(static.count('run:'), 1)
        final = workflow.split('\n  ci:\n', 1)[1].split('\n  e2e:\n', 1)[0]
        for job in self.HEAVY_JOBS + self.QUICK_JOBS:
            self.assertIn('          %s: ${{ needs.%s.result }}\n' % (job.upper().replace('-', '_'), job), final)
        # The gate step always runs; every later step of the job belongs to a full run.
        full = "        if: env.FULL_RUN == 'true'"
        self.assertEqual([line for line in final.splitlines() if 'if:' in line],
                         ['    if: always()'] + [full] * 5 + ["        if: always() && env.FULL_RUN == 'true'"])
        gate = final.split('      - name: Require every gate job of this run to succeed\n', 1)[1].split('\n      - ', 1)[0]
        self.assertNotIn('if:', gate)
        self.assertEqual(final.split('\n    steps:\n', 1)[1].split('\n', 1)[0],
                         '      - name: Require every gate job of this run to succeed')

    def test_gate_requires_the_quick_jobs_and_skipped_heavy_jobs_outside_full_runs(self):
        skipped = {job.replace('-', '_'): 'skipped' for job in self.HEAVY_JOBS}
        self.assertEqual(self.gate('false', **skipped), 0)
        for job in self.QUICK_JOBS:
            for result in ('failure', 'cancelled', 'skipped', ''):
                with self.subTest(job=job, result=result):
                    self.assertNotEqual(self.gate('false', **{**skipped, job.replace('-', '_'): result}), 0)
        for job in self.HEAVY_JOBS:
            for result in ('failure', 'cancelled', 'success', ''):
                with self.subTest(job=job, result=result):
                    self.assertNotEqual(self.gate('false', **{**skipped, job.replace('-', '_'): result}), 0)

    def test_gate_requires_every_job_in_a_full_run(self):
        self.assertEqual(self.gate('true'), 0)
        for job in self.HEAVY_JOBS + self.QUICK_JOBS:
            for result in ('failure', 'cancelled', 'skipped', ''):
                with self.subTest(job=job, result=result):
                    self.assertNotEqual(self.gate('true', **{job.replace('-', '_'): result}), 0)
        skipped = {job.replace('-', '_'): 'skipped' for job in self.HEAVY_JOBS}
        for full in ('', 'True', '1'):
            with self.subTest(full=full):
                self.assertNotEqual(self.gate(full), 0)
                self.assertNotEqual(self.gate(full, **skipped), 0)

    def test_ssm_browser_remains_an_independent_sandbox_gate_of_full_runs(self):
        workflow = (ROOT / '.github/workflows/ci.yml').read_text()
        job = workflow.split('\n  ssm-documents-browser:\n', 1)[1].split('\n  ci:\n', 1)[0]
        final = workflow.split('\n  ci:\n', 1)[1].split('\n  e2e:\n', 1)[0]
        fixture = (ROOT / 'test/e2e/ssm_documents_console.py').read_text()
        self.assertIn('    runs-on: ubuntu-22.04\n', job)
        self.assertEqual([line for line in job.splitlines() if 'if:' in line], ['    if: ' + self.FULL_RUN])
        self.assertNotIn('continue-on-error:', job)
        self.assertNotIn('sysctl', job)
        self.assertNotIn('apparmor', job)
        self.assertIn('playwright install --with-deps chromium', job)
        self.assertIn('test/e2e/ssm_documents_console.py', job)
        self.assertEqual(workflow.count('test/e2e/ssm_documents_console.py'), 1)
        self.assertIn('chromium_sandbox=True', fixture)
        self.assertNotIn('--no-sandbox', fixture)
        self.assertIn('SSM_DOCUMENTS_BROWSER: ${{ needs.ssm-documents-browser.result }}', final)
        self.assertIn('require ssm-documents-browser "$SSM_DOCUMENTS_BROWSER" "$heavy"', final)

    def test_release_publication_retains_all_gates_and_draft_first(self):
        workflow = (ROOT / '.github/workflows/release.yml').read_text()
        self.assertIn('needs: [validate, formal, build, smoke]', workflow)
        self.assertIn('uses: ./.github/workflows/ci.yml', workflow)
        release_formal = workflow.split('\n  formal:\n', 1)[1].split('\n  build:\n', 1)[0]
        self.assertIn("if: github.event_name != 'pull_request'", release_formal)
        self.assertIn('uses: ./.github/workflows/formal.yml\n    with:\n      full_suite: true',
                      release_formal)
        self.assertIn("if: github.event_name == 'push' && startsWith(github.ref, 'refs/tags/v')", workflow)
        called_inputs = (ROOT / '.github/workflows/formal.yml').read_text().split(
            '\n  workflow_call:\n', 1)[1].split('\npermissions:', 1)[0]
        self.assertIn('    inputs:\n      full_suite:', called_inputs)
        self.assertIn('type: boolean', called_inputs)
        self.assertIn('--draft ', workflow)
        self.assertEqual(workflow.count('scripts/verify-release-tag.py --repository'), 2)
        self.assertLess(workflow.index('--draft '), workflow.index('--draft=false'))
        for target in verify.TARGETS:
            self.assertIn('target: ' + target, workflow)

    # Between building a binary and publishing it, nothing but these parts of
    # release.yml checks it. They must match in full, so that a removed command,
    # an added `if:` or a changed runner is a change to this file too.
    RELEASE_HEAD = """\
permissions:
  contents: read
concurrency:
  group: release-${{ github.ref }}
  cancel-in-progress: false
"""
    RELEASE_SMOKE = """\
    needs: build
    strategy:
      fail-fast: false
      matrix:
        include:
          - runner: ubuntu-24.04
            target: linux_amd64
          - runner: ubuntu-24.04-arm
            target: linux_arm64
          - runner: macos-15-intel
            target: darwin_amd64
          - runner: macos-15
            target: darwin_arm64
    runs-on: ${{ matrix.runner }}
    timeout-minutes: N
    steps:
      - uses: actions/checkout@V
        with:
          ref: ${{ github.event.pull_request.head.sha || github.sha }}
          persist-credentials: false
      - uses: actions/download-artifact@V
        with:
          name: simulator-release-${{ github.event.pull_request.head.sha || github.sha }}
          path: release
      - name: Verify every checksum and execute the native artifact
        env:
          SOURCE_COMMIT: ${{ github.event.pull_request.head.sha || github.sha }}
          TARGET: ${{ matrix.target }}
        run: |
          python3 scripts/verify-release.py release --commit "$SOURCE_COMMIT"
          python3 test/ci/release_smoke.py "release/tenkacloud-simulator_$TARGET"
"""
    RELEASE_PUBLISH = r"""
    if: github.event_name == 'push' && startsWith(github.ref, 'refs/tags/v')
    needs: [validate, formal, build, smoke]
    runs-on: ubuntu-latest
    timeout-minutes: N
    permissions:
      contents: write
    steps:
      - uses: actions/checkout@V
        with:
          persist-credentials: false
      - uses: actions/download-artifact@V
        with:
          name: simulator-release-${{ github.sha }}
          path: release
      - name: Verify and publish tagged assets
        env:
          GH_TOKEN: ${{ github.token }}
          GH_REPO: ${{ github.repository }}
          RELEASE_TAG: ${{ github.ref_name }}
        shell: bash
        run: |
          set -euo pipefail
          python3 scripts/verify-release.py release --commit "$GITHUB_SHA" --version "$RELEASE_TAG"
          python3 scripts/verify-release-tag.py --repository "$GH_REPO" --tag "$RELEASE_TAG" --commit "$GITHUB_SHA"
          cd release
          flags=()
          if [[ "$RELEASE_TAG" == *-* ]]; then flags+=(--prerelease); fi
          gh release create "$RELEASE_TAG" --verify-tag --target "$GITHUB_SHA" --draft \
            --title "$RELEASE_TAG" --notes "Standalone simulator from source $GITHUB_SHA. See BUILDINFO.json and SHA256SUMS for provenance and integrity. Darwin binaries are not signed or notarized. Windows is not a release target." \
            "${flags[@]}" tenkacloud-simulator_* BUILDINFO.json SHA256SUMS
          gh release view "$RELEASE_TAG" --json assets > "$RUNNER_TEMP/release-assets.json"
          python3 - <<'PYTHON'
          import json, os
          from pathlib import Path
          expected = {p.name: p.stat().st_size for p in Path('.').iterdir()}
          assets = json.load(open(os.environ['RUNNER_TEMP'] + '/release-assets.json'))['assets']
          assert len(assets) == len(expected)
          assert {a['name']: a['size'] for a in assets} == expected
          assert all(a['state'] == 'uploaded' for a in assets)
          PYTHON
          python3 ../scripts/verify-release-tag.py --repository "$GH_REPO" --tag "$RELEASE_TAG" --commit "$GITHUB_SHA"
          gh release edit "$RELEASE_TAG" --draft=false
"""[1:]

    def check_release_verification(self, workflow):
        """Refuse a release workflow that could publish a binary nobody checked."""
        lines = [line for line in workflow.splitlines() if not line.lstrip().startswith('#')]
        # A newer action or another time limit does not change what is checked.
        text = re.sub(r'(?m)^( +timeout-minutes: )\d+$', r'\1N', '\n'.join(lines) + '\n')
        text = re.sub(r'(?m)^( +(?:- )?uses: actions/[\w-]+@)v\d+(?:\.\d+)*$', r'\1V', text)
        self.assertEqual([line for line in lines if re.match(r'\S', line)],
                         ['name: Release standalone simulator', 'on:', 'permissions:', 'concurrency:', 'jobs:'])
        head, jobs = text.split('\njobs:\n')
        self.assertEqual(head[head.index('\npermissions:\n') + 1:] + '\n', self.RELEASE_HEAD)
        parts = re.split(r'(?m)^  (\S.*)\n', jobs)
        self.assertEqual(parts[0], '')
        self.assertEqual(parts[1::2], ['validate:', 'formal:', 'build:', 'smoke:', 'publish:'])
        job = {name[:-1]: body for name, body in zip(parts[1::2], parts[2::2])}
        self.assertEqual(job['smoke'], self.RELEASE_SMOKE)
        self.assertEqual(job['publish'], self.RELEASE_PUBLISH)
        # No other job may take more than the read permission of the head, or
        # go on after a failed command.
        self.assertEqual(text.count('permissions'), 2)
        self.assertNotIn('defaults', text)
        self.assertNotIn('continue-on-error', text)

    def test_release_checks_every_binary_before_publication(self):
        workflow = (ROOT / '.github/workflows/release.yml').read_text()
        self.check_release_verification(workflow)
        verify_run = '          python3 scripts/verify-release.py release --commit "$SOURCE_COMMIT"\n'
        smoke_run = '          python3 test/ci/release_smoke.py "release/tenkacloud-simulator_$TARGET"\n'
        smoke_step = '      - name: Verify every checksum and execute the native artifact\n'
        enter_release = '          cd release\n'
        compare_upload = "          assert {a['name']: a['size'] for a in assets} == expected\n"
        publish_needs = '    needs: [validate, formal, build, smoke]\n'
        publish_if = "    if: github.event_name == 'push' && startsWith(github.ref, 'refs/tags/v')\n"
        for name, before, after in [
                ('binary not run', smoke_run, ''),
                ('failed run ignored', smoke_run, smoke_run[:-1] + ' || true\n'),
                ('checksums not compared', verify_run, ''),
                ('binary run before the comparison', verify_run + smoke_run, smoke_run + verify_run),
                ('failed step ignored', smoke_step, smoke_step + '        continue-on-error: true\n'),
                ('step switched off', smoke_step, smoke_step + '        if: false\n'),
                ('failed job ignored', '  smoke:\n', '  smoke:\n    continue-on-error: true\n'),
                ('build not awaited', '    needs: build\n', ''),
                ('other operating system', '- runner: macos-15\n', '- runner: ubuntu-24.04\n'),
                ('other processor', '- runner: ubuntu-24.04-arm\n', '- runner: ubuntu-24.04\n'),
                ('target left out', '          - runner: macos-15-intel\n            target: darwin_amd64\n', ''),
                ('write by default', 'permissions:\n  contents: read\n', 'permissions:\n  contents: write\n'),
                ('all permissions', 'permissions:\n  contents: read\n', 'permissions: write-all\n'),
                ('write in the build', '  build:\n', '  build:\n    permissions:\n      contents: write\n'),
                ('write in the build, quoted', '  build:\n', '  build:\n    "permissions":\n      contents: write\n'),
                ('build that goes on after a failure', '  build:\n',
                 '  build:\n    defaults:\n      run:\n        shell: bash {0}\n'),
                ('one more job', '  smoke:\n', '  other: # helper\n    uses: ./.github/workflows/ci.yml\n  smoke:\n'),
                ('one more job on one line', '  smoke:\n', '  other: {uses: ./.github/workflows/ci.yml}\n  smoke:\n'),
                ('shell that goes on after a failure', 'jobs:\n',
                 'defaults:\n  run:\n    shell: bash {0}\njobs:\n'),
                ('binary replaced after the check', enter_release, enter_release + '          rm SHA256SUMS\n'),
                ('uploaded files not compared', compare_upload, ''),
                ('publication without the smoke job', publish_needs, '    needs: [validate, formal, build]\n'),
                ('publication after a failure', publish_if, publish_if[:-1] + ' && !cancelled()\n')]:
            with self.subTest(name):
                self.assertEqual(workflow.count(before), 1)
                with self.assertRaises(AssertionError):
                    self.check_release_verification(workflow.replace(before, after))
        # Updating an action or a time limit needs no change here.
        updated = re.sub(r'timeout-minutes: \d+', 'timeout-minutes: 45', workflow)
        updated = re.sub(r'(actions/[\w-]+)@v[\d.]+', r'\1@v99.1', updated)
        self.assertNotEqual(updated, workflow)
        self.check_release_verification(updated)

    def test_release_validation_still_runs_e2e(self):
        workflow = (ROOT / '.github/workflows/ci.yml').read_text()
        job = workflow.split('\n  e2e:\n', 1)[1].split('\n  service-scripts:\n', 1)[0]
        self.assertIn("    if: startsWith(github.ref, 'refs/tags/') || github.event_name == 'workflow_dispatch'\n", job)
        lines = [line.strip() for line in job.splitlines()]
        for line in (
                'runs-on: ubuntu-22.04',
                'python="$RUNNER_TOOL_CACHE/Python/3.12.16/x64/bin/python3.12"',
                '"$python" -c \'import sys; assert sys.version_info[:3] == (3, 12, 16)\'',
                '"$python" -m venv /tmp/simulator-tests',
                '/tmp/simulator-tests/bin/pip install -r scripts/requirements-test.txt',
                'run: /tmp/simulator-tests/bin/playwright install-deps chromium',
                'run: /tmp/simulator-tests/bin/playwright install chromium',
                'test -z "$(git status --porcelain)"',
                'AXE_SCRIPT=/tmp/simulator-audit/axe.min.js make e2e PYTHON=/tmp/simulator-tests/bin/python',
                'reports/s3-multipart-paging.json'):
            self.assertIn(line, lines)
        self.assertNotIn('continue-on-error:', job)
        # The same tests took between 31.6 and 44.8 minutes on hosted runners.
        self.assertGreaterEqual(int(re.search(r'^    timeout-minutes: (\d+)$', job, re.M)[1]), 55)
        self.assertIn('  workflow_call:', workflow)

    def service_scripts(self):
        name = 'service_scripts_under_test'
        spec = importlib.util.spec_from_file_location(name, ROOT / 'test/e2e/service_scripts.py')
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        return module

    def test_full_runs_start_every_end_to_end_script(self):
        workflow = (ROOT / '.github/workflows/ci.yml').read_text()
        job = workflow.split('\n  service-scripts:\n', 1)[1].split('\n  s3-multipart-paging-trial:\n', 1)[0]
        self.assertEqual([line for line in job.splitlines() if 'if:' in line],
                         ["    if: github.event_name == 'workflow_dispatch'", '        if: always()'])
        self.assertIn('          make build\n          AXE_SCRIPT=/tmp/simulator-audit/axe.min.js '
                      '/tmp/simulator-tests/bin/python test/e2e/service_scripts.py\n', job)
        self.assertIn('make audit PYTHON=', workflow)
        module = self.service_scripts()
        selected, elsewhere, special = set(module.scripts()), module.started_elsewhere(), set(module.SPECIAL)
        self.assertLessEqual(special, module.startable())
        self.assertFalse(special & elsewhere, 'explained although another step starts it')
        for path in (ROOT / 'test/e2e').glob('*.py'):
            if 'TestCase)' in path.read_text():
                self.assertIn(path.stem, selected | elsewhere | special, 'tests that nothing starts')
        # A start that runs nothing ends well, so the runner would report it as passed.
        for name in selected:
            text = (ROOT / 'test/e2e' / (name + '.py')).read_text()
            tree = ast.parse(text)
            self.assertFalse(module.idle(tree), name + ' runs nothing when it is started')
            if 'TestCase)' in text:
                self.assertTrue(module.guarded(tree), name + ' does not start its tests')
        # Every switch of a selected script is turned on, or is known to choose a lesser mode.
        lesser = {'codestar_notification_console': ['--native'], 'codestar_notification_scalar': ['--native'], 'ses_local_mail': ['--direct-local']}
        switches = {name: re.findall(r'''add_argument\(\s*['"](--[\w-]+)['"]\s*,\s*action''', (ROOT / 'test/e2e' / (name + '.py')).read_text()) for name in selected}
        self.assertEqual({name: found for name, found in switches.items() if found}, {**lesser, **module.OPTIONS})
        self.assertLessEqual({'swf_workflow', 'simpledb_select_sessions'}, selected)
        self.assertLessEqual({'login_paste', 'service_scripts', 'sakura_sdk', 'reflow_test', 'audit'}, elsewhere)

    def test_a_start_that_runs_nothing_is_recognised(self):
        idle = self.service_scripts().idle
        setup = '"what it does"\nimport sys\nsys.path.insert(0, "x")\nx: int = 1\nclass One(TestCase): pass\n'
        self.assertTrue(idle(ast.parse(setup + 'def main(): pass\n')))
        for act in ('main()', 'if x: main()', 'with x: pass', 'assert x'):
            self.assertFalse(idle(ast.parse(setup + act)), act)

    def test_the_runner_turns_the_accessibility_checks_on(self):
        module = self.service_scripts()
        environment = inspect.getsource(module.environment)
        for name in ('AXE_CORE_JS', 'AXE_CORE', 'CLOUDMAP_BROWSER_REPORTS'):
            self.assertIn(name + '=', environment)
            self.assertTrue(any(re.search(r'''environ|getenv''', line) and "'%s'" % name in line for path in (ROOT / 'test/e2e').glob('*.py')
                                for line in path.read_text().splitlines()), name + ' is no longer read')

    def test_every_node_script_has_a_starter(self):
        by_hand = {'codebuild_worker_reads.mjs': 'docs/aws-codebuild.md', 'local_sso_strict_browser.cjs': 'docs/local-sso.md',
                   'local_saml_setup_chromium.cjs': 'cmd/simulator/local_saml_setup_chromium_test.go'}
        starters = '\n'.join(path.read_text() for path in (ROOT / 'test/e2e').glob('*.py'))
        for path in (ROOT / 'test/e2e').glob('*.*js'):
            text = (ROOT / by_hand[path.name]).read_text() if path.name in by_hand else starters
            self.assertIn(path.name + ('' if path.name in by_hand else "'"), text)

    def test_a_new_script_is_started_without_registration(self):
        module = self.service_scripts()
        with tempfile.TemporaryDirectory() as folder:
            module.ROOT, module.HERE, module.SPECIAL = Path(folder), Path(folder) / 'test/e2e', {'by_hand': 'a reason'}
            module.HERE.mkdir(parents=True)
            workflows = Path(folder) / '.github/workflows'
            workflows.mkdir(parents=True)
            for name, text in {
                    'check': "def test_one():\n    run('checked.py')  # commented.py\nif __name__ == '__main__': test_one()",
                    'checked': 'print(1)', 'commented': 'print(1)', 'made': 'print(1)', 'mentioned': 'print(1)', 'optional': 'print(1)',
                    'filtered': 'print(1)', 'worked': 'print(1)', 'by_hand': 'print(1)', 'helper': 'x = 1',
                    'plain': 'from helper import x\nprint(x)', 'both': 'x = 1\nif "__main__" == __name__: print(x)',
                    'user': 'import both\nif(__name__ == "__main__"): print(both.x)'}.items():
                (module.HERE / (name + '.py')).write_text(text)
            (Path(folder) / 'Makefile').write_text('# mentioned.py\ne2e: build\n\t$(PYTHON) test/e2e/made.py\n\t$(PYTHON) test/e2e/check.py\n\n'
                                                   'audit:\n\ttrue\n\ne2e-optional:\n\t$(PYTHON) test/e2e/optional.py\n')
            (workflows / 'ci.yml').write_text("on:\n  push:\n    paths:\n      - 'test/e2e/filtered.py'\njobs:\n  # python3 test/e2e/plain.py\n"
                                              '  one:\n    run: /tmp/x/bin/python -B test/e2e/worked.py --binary x\n')
            self.assertEqual(module.scripts(), ['both', 'commented', 'filtered', 'mentioned', 'optional', 'plain', 'user'])
            self.assertEqual(module.started_elsewhere(), {'check', 'checked', 'made', 'worked'})

    def test_service_scripts_report_a_failure_and_a_script_that_does_not_end(self):
        module = self.service_scripts()
        with tempfile.TemporaryDirectory() as folder:
            module.HERE, module.LIMIT, module.OPTIONS = Path(folder), 2, {'good': ['--more']}
            left = Path(folder) / 'left'
            for name, text in {
                    'good': 'import argparse\np = argparse.ArgumentParser()\np.add_argument("--more", action="store_true")\n'
                            'p.add_argument(\n    "--binary", required=True)\nassert p.parse_args().binary == "/the/binary" and p.parse_args().more',
                    'bad': 'import subprocess, sys\nchild = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(60)"])\n'
                           'open(%r, "w").write(str(child.pid))\nprint("the reason"); raise SystemExit(3)' % str(left),
                    'endless': 'import time; print("the last step"); time.sleep(60)'}.items():
                (Path(folder) / (name + '.py')).write_text(text)
            output = io.StringIO()
            with contextlib.redirect_stdout(output):
                failed = module.run_all(['good', 'bad', 'endless'], {'PATH': os.environ['PATH'], 'SIMULATOR_BINARY': '/the/binary'}, Path(folder))
            state = Path('/proc/%s/stat' % left.read_text())
            self.assertTrue(not state.exists() or state.read_text().rsplit(')', 1)[1].split()[0] == 'Z', 'a child was left behind')
        self.assertEqual(failed, ['bad', 'endless'])
        for part in ('ok     good', 'FAILED bad', 'exit 3', 'the reason', 'FAILED endless', 'no end after 2 seconds', 'the last step'):
            self.assertIn(part, output.getvalue())

    def test_release_runs_tlc_and_every_change_checks_applicability(self):
        workflow = (ROOT / '.github/workflows/formal.yml').read_text()
        release_only = "    if: startsWith(github.ref, 'refs/tags/') || github.event_name == 'workflow_dispatch'\n"
        tlc = workflow[workflow.index('\n  tlc:\n'):workflow.index('\n  formal:\n')]
        gate = workflow[workflow.index('\n  gate-tests:\n'):workflow.index('\n  tlc:\n')]
        final = workflow[workflow.index('\n  formal:\n'):]
        self.assertIn(release_only, tlc)
        self.assertIn(release_only, gate)
        self.assertIn('    name: Formal validation\n    needs: [gate-tests, tlc]\n    if: always()\n', final)
        check = final[final.index('Validate exact changed blobs'):final.index('Require the gate tests')]
        self.assertNotIn('if:', check)
        self.assertIn('check-formal-applicability.py check --base "$base"', check)
        # A release tag must select the full model set even without dispatch inputs.
        full_selection = "(startsWith(github.ref, 'refs/tags/') || inputs.full_suite == true)"
        profile = "TLC_PROFILE: ${{ " + full_selection + " && 'full' || 'security' }}"
        for job in (gate, tlc, final):
            self.assertIn(profile, job)
        self.assertIn("shard: ${{ fromJSON(" + full_selection
                      + " && '[0,1,2,3,4,5,6,7,8,9]' || '[0,1,2,3]') }}", tlc)
        self.assertIn("SHARD_COUNT: ${{ " + full_selection + " && '10' || '4' }}", tlc)
        self.assertIn('RUN_TLC: ${{ ' + release_only.strip().removeprefix('if: ') + ' }}', final)

        steps = final.split('\n      - ')
        guarded = "if: env.RUN_TLC == 'true'"
        required = next(step for step in steps if step.startswith('name: Require the gate tests'))
        self.assertIn(guarded, required)
        self.assertIn('test "$GATE_TESTS" = success && test "$TLC" = success', required)
        download = next(step for step in steps if 'uses: actions/download-artifact@' in step)
        self.assertIn(guarded, download)
        self.assertIn('pattern: formal-shard-*-', download)
        combine = next(step for step in steps if '--combine reports/formal/shards/' in step)
        self.assertIn(guarded, combine)
        self.assertIn('--profile "$TLC_PROFILE"', combine)
        self.assertTrue(final.index(required) < final.index(download) < final.index(combine))
        self.assertNotIn('continue-on-error:', final)


class BuildTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        (self.root / 'scripts').mkdir()
        (self.root / 'scripts/check-assets.py').write_text("from pathlib import Path\nassert Path('source.txt').read_text() == 'committed'\n")
        (self.root / 'source.txt').write_text('committed')
        self.git('init', '-q')
        self.git('add', '.')
        self.git('-c', 'user.name=Release Test', '-c', 'user.email=release@example.invalid',
                 'commit', '-qm', 'fixture')
        self.commit = self.git('rev-parse', 'HEAD')
        (self.root / 'source.txt').write_text('uncommitted')
        self.go = self.root / 'fake-go'
        self.go.write_text('''#!''' + sys.executable + '''
import json, os, pathlib, sys
args = sys.argv[1:]
if args == ['version']:
    print('go version go1.26.12 linux/amd64')
elif args == ['mod', 'verify']:
    assert pathlib.Path('source.txt').read_text() == 'committed'
else:
    assert args == ['build', '-mod=readonly', '-trimpath', '-buildvcs=false', '-ldflags=-s -w', '-o', args[6], './cmd/simulator'], args
    assert os.environ['CGO_ENABLED'] == '0'
    assert os.environ.get('GOFLAGS', '') == '', 'inherited GOFLAGS'
    assert os.environ.get('GOEXPERIMENT', '') == '', 'inherited GOEXPERIMENT'
    assert os.environ['GOWORK'] == 'off'
    assert os.environ['GOENV'] == 'off'
    assert os.environ['GOTOOLCHAIN'] == 'local'
    pathlib.Path(args[6]).write_text(pathlib.Path('source.txt').read_text() + os.environ['GOOS'] + os.environ['GOARCH'])
''')
        self.go.chmod(0o700)
        self.output = self.root / 'output'

    def git(self, *args):
        return subprocess.check_output(['git', *args], cwd=self.root, text=True).strip()

    def invoke(self, ref=None, version='v0.1.0', env=None):
        with patch.object(build, '__file__', str(self.root / 'scripts/build-release.py')), \
                patch.dict(os.environ, {'GO': str(self.go), **(env or {})}), \
                patch.object(sys, 'argv', ['build-release.py', '--ref=' + (ref or self.commit),
                                         '--version', version, '--output', str(self.output)]), \
                contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
            build.main()

    def test_immutable_source_and_complete_manifest(self):
        self.invoke()
        info = verify.verify(self.output, self.commit, 'v0.1.0')
        self.assertEqual(info['build_flags'], FLAGS)
        self.assertEqual(info['host_protocol'], 1)
        for target in verify.TARGETS:
            self.assertEqual((self.output / ('tenkacloud-simulator_' + target)).read_text(),
                             'committed' + target.replace('_', ''))
        self.assertEqual((self.root / 'source.txt').read_text(), 'uncommitted')

    def test_ambient_build_flags_do_not_change_release(self):
        self.invoke(env={'GOFLAGS': '-tags=ambient', 'GOEXPERIMENT': 'ambient'})
        verify.verify(self.output, self.commit, 'v0.1.0')

    def test_nonempty_output_is_preserved(self):
        self.output.mkdir()
        existing = self.output / 'existing'
        existing.write_text('keep')
        with self.assertRaises(SystemExit):
            self.invoke()
        self.assertEqual(existing.read_text(), 'keep')

    def test_invalid_version_or_ref_refused(self):
        for version in ('1.0.0', 'v1.0', 'v1.0.0/evil', 'v1.0.0\n'):
            with self.subTest(version=version), self.assertRaises(SystemExit):
                self.invoke(version=version)
        with self.assertRaises(subprocess.CalledProcessError):
            self.invoke(ref='--help')

    def test_failed_build_has_no_complete_manifest(self):
        self.go.write_text(self.go.read_text().replace("else:\n    assert args", "else:\n    raise SystemExit(1)\n    assert args"))
        with self.assertRaises(subprocess.CalledProcessError):
            self.invoke()
        self.assertFalse((self.output / 'SHA256SUMS').exists())
        self.assertFalse((self.output / 'BUILDINFO.json').exists())

    def test_previous_patch_toolchain_refused_before_build(self):
        self.go.write_text(self.go.read_text().replace('go1.26.12', 'go1.26.11'))
        with self.assertRaises(SystemExit):
            self.invoke()
        self.assertEqual(list(self.output.iterdir()), [])

    def test_wrong_toolchain_refused(self):
        self.go.write_text(self.go.read_text().replace('go1.26.12', 'go1.25.0'))
        with self.assertRaises(SystemExit):
            self.invoke()
        self.assertEqual(list(self.output.iterdir()), [])


if __name__ == '__main__':
    unittest.main()
