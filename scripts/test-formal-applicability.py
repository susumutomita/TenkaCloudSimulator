"""The kinds of files and the derivation from the registry, over small Git trees."""
import json
import tempfile
import unittest
from pathlib import Path

from formal_applicability import GateError, derive, disposition, git


class DependencyAutomationClassificationTests(unittest.TestCase):
    def test_platform_fixture_manifests_are_validation_tooling(self):
        for path in ('tools/platform/package.json', 'tools/platform/package-lock.json'):
            self.assertEqual(disposition(path), 'validation-tooling')
        for path in ('tools/platform/setup.mjs', 'tools/platform/other-package.json'):
            self.assertIsNone(disposition(path))

    def test_only_exact_dependabot_config_is_build_metadata(self):
        self.assertEqual(disposition('.github/dependabot.yml'), 'build-metadata')
        for path in ('.github/dependabot.py', '.github/dependabot.yml.py',
                     '.github/other.yml', 'internal/core/dependabot.go'):
            self.assertIsNone(disposition(path), path)


class CommonVerificationClassificationTests(unittest.TestCase):
    def test_apple_native_readme_does_not_exempt_runtime_code(self):
        self.assertEqual(disposition('native/apple/README.md'), 'documentation')
        for path in ('native/apple/main.swift', 'native/apple/README.md.swift', 'native/apple/other.swift'):
            self.assertIsNone(disposition(path), path)

    def test_only_reviewed_development_adapter_paths_are_classified(self):
        expected = {
            'validation-tooling': ('scripts/verification/run.py',
                'scripts/verification/vendor/verify.py',
                'scripts/verification/upstream.json', 'verification.json'),
            'test-support': ('scripts/verification/test_adapter.py',),
            'documentation': ('scripts/verification/vendor/LICENSE',),
        }
        for kind, paths in expected.items():
            for path in paths:
                self.assertEqual(disposition(path), kind, path)

    def test_adjacent_unreviewed_and_runtime_paths_remain_unclassified(self):
        for path in ('scripts/verification/other.py',
                     'scripts/verification/test_other.py',
                     'scripts/verification/vendor/other.py',
                     'scripts/verification/vendor/LICENSE.py',
                     'scripts/verification/upstream.json.py',
                     'verification-extra.json',
                     'internal/core/verification.go'):
            self.assertIsNone(disposition(path), path)


class BattleFixtureClassificationTests(unittest.TestCase):
    def test_only_exact_reviewed_battle_documents_and_fixtures_are_nonruntime(self):
        expected = {
            'documentation': ('guest/ssm-relay/README.md', 'scripts/guest-image/SESSION-IMAGE.md'),
            'test-support': ('internal/aws/testdata/hello-world-battle-original.yaml', 'internal/aws/testdata/host-battle-bootstrap/provenance.json', 'internal/aws/testdata/host-battle-bootstrap/template.json', 'internal/server/testdata/battle-deployment-key-v1.json', 'scripts/guest-image/test_session_overlay.py'),
        }
        for kind, paths in expected.items():
            for path in paths:
                self.assertEqual(disposition(path), kind, path)

    def test_adjacent_runtime_and_unreviewed_fixtures_remain_unclassified(self):
        for path in ('guest/ssm-relay/other.md', 'guest/ssm-relay/main_linux.go',
                     'scripts/guest-image/session-overlay.py', 'scripts/guest-image/other.py',
                     'scripts/guest-image/test_other_overlay.py', 'scripts/guest-image/OTHER-IMAGE.md',
                     'internal/aws/testdata/host-battle-bootstrap/other.json',
                     'internal/aws/testdata/host-battle-bootstrap/template.json.py',
                     'internal/server/testdata/other.json',
                     'internal/aws/testdata/hello-world-other.yaml'):
            self.assertIsNone(disposition(path), path)


class SeedReplayInfrastructureClassificationTests(unittest.TestCase):
    def test_only_reviewed_seed_replay_paths_are_formal_infrastructure(self):
        for path in ('scripts/formal_seed_replay.py', 'scripts/formal_support/NICSessionSeedReachability.tla', 'scripts/formal_support/NICSessionSeedReachability.cfg', 'scripts/formal_support/ProbeOperationSeedReachability.tla', 'scripts/formal_support/ProbeOperationSeedReachability.cfg'):
            self.assertEqual(disposition(path), 'formal-infrastructure', path)

    def test_unknown_helpers_and_support_are_not_exempt(self):
        for path in ('scripts/formal_seed_replay_other.py', 'scripts/formal_seed_replay.sh',
                     'scripts/formal_support/Unknown.tla', 'scripts/formal_support/Unknown.cfg',
                     'scripts/formal_support/helper.py', 'scripts/formal_support/helper.sh',
                     'scripts/formal_support/NICSessionSeedReachability.tla.py',
                     'scripts/formal_support/nested/NICSessionSeedReachability.tla',
                     'formal/Unknown.md', 'internal/workload/guesttcp/unknown.go'):
            self.assertIsNone(disposition(path), path)


class SmithyFixtureClassificationTests(unittest.TestCase):
    def test_only_selected_smithy_sources_are_test_support(self):
        for name in ('LICENSE.txt', 'NOTICE.txt', 'source.json', 'sqs.json', 'sqs-contracts.json'):
            self.assertEqual(disposition('internal/aws/testdata/smithy/' + name), 'test-support')
        self.assertEqual(disposition('scripts/smithy-contracts.py'), 'validation-tooling')
        for path in ('internal/aws/testdata/smithy/runtime.go',
                     'internal/aws/testdata/smithy/sqs.json.go',
                     'internal/aws/testdata/smithy/unknown.json',
                     'internal/aws/smithy.go',
                     'scripts/smithy-runtime.py'):
            self.assertIsNone(disposition(path), path)


class LandingPresentationBoundaryTests(unittest.TestCase):
    def test_only_named_static_landing_documents_are_presentation(self):
        for path in ('internal/server/landing/index.html', 'internal/server/landing/landing.css'):
            self.assertEqual(disposition(path), 'presentation')
        for path in ('internal/server/landing/landing.mjs',
                     'internal/server/landing/topology-canvas.mjs',
                     'internal/server/landing/topology-data.mjs',
                     'internal/server/landing/unknown.html',
                     'internal/server/landing/unknown.css',
                     'internal/server/landing.go'):
            self.assertIsNone(disposition(path), path)


class PromptDocumentationClassificationTests(unittest.TestCase):
    def test_only_prompt_markdown_categories_are_documentation(self):
        for path in ('CLAUDE.md', '.claude/agents/code-reviewer.md',
                     '.claude/rules/test-authoring.md', '.claude/skills/feature/SKILL.md'):
            self.assertEqual(disposition(path), 'documentation', path)

    def test_runnable_hooks_settings_and_security_controls_are_not_exempt(self):
        for path in ('CLAUDE.py', '.claude/settings.json', '.claude/settings.local.json',
                     '.claude/hooks/pre-tool.sh', '.claude/hooks/guard.py',
                     '.claude/hooks/policy.md', '.claude/permissions.json',
                     '.claude/agents/code-reviewer.py', '.claude/rules/policy.json',
                     '.claude/skills/feature/run.py', '.claude/skills/feature/run.sh',
                     '.claude/skills/feature/SKILL.md.py',
                     '.claude/agents/hooks/policy.md', '.claude/rules/hooks/policy.md',
                     '.claude/skills/feature/hooks/SKILL.md', 'internal/server/access.go'):
            self.assertIsNone(disposition(path), path)


class FactoryClassificationTests(unittest.TestCase):
    def test_only_exact_local_factory_gate_is_validation_tooling(self):
        self.assertEqual(disposition('scripts/software_factory.py'), 'validation-tooling')
        self.assertEqual(disposition('scripts/factory_acceptance.py'), 'validation-tooling')
        self.assertIsNone(disposition('scripts/factory_acceptance_extra.py'))
        self.assertIsNone(disposition('internal/core/factory_acceptance.go'))
        for path in ('scripts/software_factory_extra.py', 'scripts/software_factory.sh',
                     'internal/core/software_factory.go', '.claude/hooks/software_factory.py'):
            self.assertIsNone(disposition(path), path)


class ReleaseClassificationTests(unittest.TestCase):
    def test_release_validation_classification_is_exact(self):
        for name in ('build-release.py', 'verify-release.py', 'verify-release-tag.py'):
            self.assertEqual(disposition('scripts/' + name), 'validation-tooling')
        for path in ('scripts/build-release-other.py', 'scripts/verify-release-wrapper.py',
                     'internal/aws/release.go'):
            self.assertIsNone(disposition(path), path)


class STSFixtureClassificationTests(unittest.TestCase):
    def test_exact_hello_battle_iam_fixture_classification(self):
        self.assertEqual(disposition('internal/aws/testdata/hello-world-battle-iam-fragment.yaml'), 'test-support')
        for path in ('internal/aws/testdata/hello-world-battle-iam-fragment.go',
                     'internal/aws/testdata/hello-world-battle-other.yaml',
                     'internal/aws/testdata/hello-world-battle-iam-fragment.yaml.go',
                     'internal/aws/hello-world-battle-iam-fragment.yaml'):
            self.assertIsNone(disposition(path))

    def test_exact_sts_fixture_and_helper_classification(self):
        self.assertEqual(disposition('scripts/check-sts-formal-candidate.py'), 'validation-tooling')
        self.assertEqual(disposition('internal/aws/testdata/sts-original/hello-world.yaml'), 'test-support')
        for name in ('README.md', 'LICENSE'):
            self.assertEqual(disposition('internal/aws/testdata/sts-original/' + name), 'documentation')
        for path in ('scripts/check-sts-other.py',
                     'internal/aws/testdata/sts-original/other.yaml',
                     'internal/aws/testdata/sts-original/hello-world.go',
                     'internal/aws/testdata/sts-original/helper.py',
                     'internal/aws/sts_roles.go', 'internal/server/access_sdk.go'):
            self.assertIsNone(disposition(path), path)


class ApplicabilityTests(unittest.TestCase):
    """The derivation over a small real Git tree with one registered model."""

    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        git(self.root, 'init', '-q')
        for name in ('user.name', 'user.email'):
            git(self.root, 'config', name, 'fixture@example.invalid')
        self.model = {'id': 'Sample', 'model': 'formal/Sample.tla', 'config': 'formal/Sample.cfg',
                      'properties': ['TypeOK', 'Safe'], 'source_scope': ['internal/store.go']}
        self.write({'formal/Sample.tla': 'x', 'formal/Sample.cfg': 'x', 'internal/store.go': 'package a', 'README.md': 'x'})
        self.commit()

    def write(self, files):
        for path, text in files.items():
            (self.root / path).parent.mkdir(parents=True, exist_ok=True)
            (self.root / path).write_text(text)

    def commit(self, *models):
        self.models = list(models) or [self.model]
        self.write({'formal/models.json': json.dumps({'models': self.models})})
        git(self.root, 'add', '-A')
        git(self.root, 'commit', '-qm', 'fixture')

    def derive(self):
        return {item['path']: (item['disposition'], item['models'])
                for item in derive(self.root, 'HEAD^1', {'models': self.models})['changes']}

    def test_changed_files_are_placed_without_a_record(self):
        self.write({'internal/store.go': 'package b', 'README.md': 'y'})
        self.commit()
        self.assertEqual(self.derive(), {'README.md': ('documentation', []), 'internal/store.go': ('modeled', ['Sample'])})

    def test_a_runtime_file_without_a_model_is_refused(self):
        self.write({'internal/new.go': 'package a'})
        self.commit()
        with self.assertRaisesRegex(GateError, r'source_scope .*: internal/new\.go$'):
            self.derive()
        self.commit({**self.model, 'source_scope': ['internal/store.go', 'internal/new.go']})
        git(self.root, 'reset', '-q', '--soft', 'HEAD^1')
        git(self.root, 'commit', '-q', '--amend', '-m', 'fixture')
        self.assertEqual(self.derive()['internal/new.go'], ('modeled', ['Sample']))

    def test_a_deleted_file_stays_with_the_model_that_named_it(self):
        (self.root / 'internal/store.go').unlink()
        self.commit({**self.model, 'source_scope': []})
        self.assertEqual(self.derive()['internal/store.go'], ('modeled', ['Sample']))

    def test_a_file_that_stays_cannot_leave_every_scope(self):
        self.write({'internal/store.go': 'package b'})
        self.commit({**self.model, 'source_scope': []})
        with self.assertRaisesRegex(GateError, r'internal/store\.go$'):
            self.derive()

    def test_models_and_invariants_cannot_disappear(self):
        for model in ({**self.model, 'id': 'Other'}, {**self.model, 'properties': ['TypeOK']}):
            self.commit(model)
            with self.assertRaisesRegex(GateError, 'cannot silently disappear'):
                self.derive()
            self.commit()

    def test_symlinks_executable_prompts_and_a_dirty_tree_are_refused(self):
        (self.root / 'docs').mkdir()
        (self.root / 'docs/link.md').symlink_to('../README.md')
        self.commit()
        with self.assertRaisesRegex(GateError, 'symlinks'):
            self.derive()
        self.write({'CLAUDE.md': 'x'})
        (self.root / 'CLAUDE.md').chmod(0o755)
        self.commit()
        with self.assertRaisesRegex(GateError, 'executable'):
            self.derive()
        self.write({'README.md': 'dirty'})
        with self.assertRaises(GateError):
            self.derive()


class MacPreparationClassificationTests(unittest.TestCase):
    def test_exact_documents_and_tests(self):
        for path in ['internal/workload/guesthvf/README.md', 'internal/workload/probeclock/DARWIN.md', 'tools/guesthvf-preflight/README.md', 'tools/mac-hvf-probe/ARM-IMAGE-BUILD.md', 'tools/mac-hvf-probe/README.md', 'tools/mac-supervisor-test/README.md', 'tools/mac-hvf-probe/arm-relay-preparation.json']:
            self.assertEqual(disposition(path), 'documentation')
        for path in ['tools/mac-hvf-probe/test_boot_probe.py', 'tools/mac-hvf-probe/test_builder_launch.py', 'tools/mac-hvf-probe/test_builder_plan.py', 'tools/mac-hvf-probe/test_image_probe.py', 'tools/mac-hvf-probe/test_probe.py', 'tools/mac-supervisor-test/test_launchd_owned_child.py']:
            self.assertEqual(disposition(path), 'test-support')
    def test_runtime_is_not_exempt(self):
        for path in ['internal/workload/guesthvf/plan.go', 'internal/workload/guesthvf/image_unix.go', 'internal/workload/guesthvf/supervision.go', 'tools/guesthvf-preflight/main.go', 'tools/mac-hvf-probe/builder_plan.py', 'tools/mac-hvf-probe/probe.py', 'tools/mac-hvf-probe/boot_probe.py', 'tools/mac-hvf-probe/image_probe.py', 'tools/mac-hvf-probe/builder_launch.py', 'tools/mac-supervisor-test/launchd_owned_child.py', 'tools/mac-hvf-probe/debian-seed/meta-data', 'tools/mac-hvf-probe/debian-seed/network-config', 'tools/mac-hvf-probe/debian-seed/user-data', 'tools/mac-hvf-probe/test_unknown.py', 'tools/mac-hvf-probe/unknown.json', 'internal/workload/probeclock/clock_darwin.go']:
            self.assertIsNone(disposition(path), path)

if __name__ == '__main__':
    unittest.main()
