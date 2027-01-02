"""Exercise the actual coverage CLI: missing or low reports must fail CI."""
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

SCRIPT = Path(__file__).with_name('check-coverage.py').resolve()


class CoverageGate(unittest.TestCase):
    def run_gate(self, profile, xml):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            source, report, summary = root/'coverage.out', root/'coverage.xml', root/'job-summary.md'
            if profile is not None:
                source.write_text(profile)
            if xml is not None:
                report.write_text(xml)
            result = subprocess.run([sys.executable, str(SCRIPT), str(source), str(report)], env={**os.environ, 'GITHUB_STEP_SUMMARY': str(summary)}, capture_output=True, text=True)
            return result.returncode, summary.read_text() if summary.exists() else ''

    def test_valid_reports_publish_visible_summary(self):
        code, summary = self.run_gate('mode: atomic\nf.go:1.1,2.1 9 1\nf.go:3.1,4.1 1 0\n', '<coverage lines-covered="89" lines-valid="100"/>')
        self.assertEqual(code, 0)
        self.assertIn('**PASS**', summary)
        self.assertIn('90.00% | 90%', summary)
        self.assertIn('89.00% | 89%', summary)

    def test_each_floor_independently_fails(self):
        for statements, lines in [(89, 100), (100, 88)]:
            with self.subTest(statements=statements, lines=lines):
                profile = f'mode: count\nf.go:1.1,2.1 {statements} 1\nf.go:3.1,4.1 {100-statements} 0\n'
                code, summary = self.run_gate(profile, f'<coverage lines-covered="{lines}" lines-valid="100"/>')
                self.assertNotEqual(code, 0)
                self.assertIn('**FAIL**', summary)

    def test_duplicate_blocks_do_not_inflate_coverage(self):
        profile = 'mode: count\nf.go:1.1,2.1 89 1\nf.go:1.1,2.1 89 1\nf.go:3.1,4.1 11 0\n'
        code, _ = self.run_gate(profile, '<coverage lines-covered="100" lines-valid="100"/>')
        self.assertNotEqual(code, 0)

    def test_missing_empty_and_malformed_reports_fail(self):
        valid_profile = 'mode: atomic\nf.go:1.1,2.1 1 1\n'
        valid_xml = '<coverage lines-covered="1" lines-valid="1"/>'
        for profile, xml in [(None, valid_xml), ('', valid_xml), ('mode: atomic\n', valid_xml), ('invalid', valid_xml), (valid_profile, None), (valid_profile, ''), (valid_profile, '<coverage lines-covered="0" lines-valid="0"/>'), (valid_profile, '<coverage lines-covered="2" lines-valid="1"/>')]:
            with self.subTest(profile=profile, xml=xml):
                code, _ = self.run_gate(profile, xml)
                self.assertNotEqual(code, 0)


HEAD = 'a' * 40
EXPECTED = ['example/a', 'example/b', 'example/c']
VALID_SHARDS = [('first', HEAD, ['example/a'], 'mode: atomic\na.go:1.1,2.1 3 1\nb.go:1.1,2.1 2 0\n'),
                ('second', HEAD, ['example/b', 'example/c'], 'mode: atomic\na.go:1.1,2.1 3 0\nb.go:1.1,2.1 2 4\n')]


class ShardMerge(unittest.TestCase):
    def run_merge(self, shards, expected=EXPECTED):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root/'expected.txt').write_text('\n'.join(expected) + '\n')
            manifests = []
            for name, head, packages, profile, *part in shards:
                if profile is not None:
                    (root/f'coverage-{name}.out').write_text(profile)
                manifest = {'head': head, 'packages': packages, 'profile': f'coverage-{name}.out'}
                if part:
                    manifest['part'] = part[0]
                (root/f'{name}.json').write_text(json.dumps(manifest))
                manifests.append(str(root/f'{name}.json'))
            result = subprocess.run([sys.executable, str(SCRIPT), 'merge', str(root/'merged.out'), str(root/'expected.txt'), HEAD, *manifests], capture_output=True, text=True)
            merged = (root/'merged.out').read_text() if (root/'merged.out').exists() else None
            return result.returncode, merged

    def test_shards_covering_each_package_once_merge_into_one_profile(self):
        code, merged = self.run_merge(VALID_SHARDS)
        self.assertEqual(code, 0)
        self.assertEqual(merged, 'mode: atomic\na.go:1.1,2.1 3 1\nb.go:1.1,2.1 2 0\na.go:1.1,2.1 3 0\nb.go:1.1,2.1 2 4\n')

    def test_merged_shard_blocks_count_as_hit_when_any_shard_hit_them(self):
        code, merged = self.run_merge(VALID_SHARDS)
        self.assertEqual(code, 0)
        with tempfile.NamedTemporaryFile('w', suffix='.out') as profile:
            profile.write(merged)
            profile.flush()
            result = subprocess.run([sys.executable, str(SCRIPT), profile.name], capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('5/5 (100.00%', result.stdout)

    def test_missing_duplicate_foreign_or_mismatched_shards_fail(self):
        first, second = VALID_SHARDS
        cases = {
            'missing package': [first, (second[0], HEAD, ['example/b'], second[3])],
            'package in two shards': [first, (second[0], HEAD, ['example/a', 'example/b', 'example/c'], second[3])],
            'unexpected package': [first, (second[0], HEAD, ['example/b', 'example/c', 'example/d'], second[3])],
            'other head': [first, (second[0], 'b' * 40, second[2], second[3])],
            'mode mismatch': [first, (second[0], HEAD, second[2], 'mode: count\na.go:1.1,2.1 3 0\n')],
            'missing profile': [first, (second[0], HEAD, second[2], None)],
            'empty package list': [first, second, ('third', HEAD, [], 'mode: atomic\n')],
            'no manifests': [],
        }
        for name, shards in cases.items():
            with self.subTest(name):
                code, merged = self.run_merge(shards)
                self.assertNotEqual(code, 0)
                self.assertIsNone(merged)

    def split(self, *parts):
        profile = 'mode: atomic\nb.go:1.1,2.1 2 1\n'
        return [VALID_SHARDS[0]] + [(f'part-{i}', HEAD, ['example/b', 'example/c'], profile, part) for i, part in enumerate(parts)]

    def test_split_package_parts_that_run_every_listed_test_once_merge(self):
        listed = ['TestA', 'TestB', 'TestC']
        code, merged = self.run_merge(self.split({'index': 0, 'count': 2, 'listed': listed, 'tests': ['TestA', 'TestC']},
                                                 {'index': 1, 'count': 2, 'listed': listed, 'tests': ['TestB']}))
        self.assertEqual(code, 0)
        self.assertEqual(merged.count('mode: atomic'), 1)

    def test_split_package_parts_with_gaps_or_overlaps_fail(self):
        listed = ['TestA', 'TestB', 'TestC']
        first = {'index': 0, 'count': 2, 'listed': listed, 'tests': ['TestA', 'TestC']}
        cases = {
            'missing part': [first],
            'repeated part': [first, dict(first)],
            'repeated index covering every test': [first, {'index': 0, 'count': 2, 'listed': listed, 'tests': ['TestB']}],
            'test not run': [first, {'index': 1, 'count': 2, 'listed': listed, 'tests': []}],
            'test run twice': [first, {'index': 1, 'count': 2, 'listed': listed, 'tests': ['TestB', 'TestC']}],
            'unlisted test': [first, {'index': 1, 'count': 2, 'listed': listed, 'tests': ['TestB', 'TestD']}],
            'other listing': [first, {'index': 1, 'count': 2, 'listed': ['TestB'], 'tests': ['TestB']}],
            'other count': [first, {'index': 1, 'count': 3, 'listed': listed, 'tests': ['TestB']}],
            'empty listing': [{'index': 0, 'count': 1, 'listed': [], 'tests': []}],
            'boolean index': [{'index': False, 'count': 2, 'listed': listed, 'tests': ['TestA', 'TestC']},
                              {'index': True, 'count': 2, 'listed': listed, 'tests': ['TestB']}],
        }
        for name, parts in cases.items():
            with self.subTest(name):
                code, merged = self.run_merge(self.split(*parts))
                self.assertNotEqual(code, 0)
                self.assertIsNone(merged)

    def test_split_package_also_claimed_elsewhere_fails(self):
        listed = ['TestA', 'TestB']
        whole = {'index': 0, 'count': 1, 'listed': listed, 'tests': listed}
        profile = 'mode: atomic\nb.go:1.1,2.1 2 1\n'
        cases = {
            'split and unsplit': self.split(whole) + [('unsplit', HEAD, ['example/b'], profile)],
            'overlapping split groups': self.split(whole) + [('other', HEAD, ['example/c'], profile, whole)],
        }
        for name, shards in cases.items():
            with self.subTest(name):
                code, merged = self.run_merge(shards)
                self.assertNotEqual(code, 0)
                self.assertIsNone(merged)


MODULE_RUNNER = Path(__file__).resolve().parents[1] / 'test' / 'ci' / 'run_module_go_tests.py'
module_spec = importlib.util.spec_from_file_location('run_module_go_tests', MODULE_RUNNER)
runner = importlib.util.module_from_spec(module_spec)
module_spec.loader.exec_module(runner)


class ModuleGoTests(unittest.TestCase):
    def test_inventory_retains_examples_and_fuzz_seeds(self):
        self.assertEqual(
            runner.listed_tests('TestOne\nExample\nFuzzExample\nTestÉ\nok example/server 0.1s\n'),
            ['Example', 'FuzzExample', 'TestOne', 'TestÉ'],
        )

    def test_invalid_inventory_does_not_split(self):
        for text in ('', 'TestOne\n', 'TestA\nTestA\nTestB\n'):
            with self.subTest(text=text), self.assertRaises(ValueError):
                runner.listed_tests(text)

    def test_each_race_inventory_requires_enough_distinct_tests_for_its_own_shards(self):
        for _, package, parts, _ in runner.SPLITS:
            with self.subTest(package=package):
                names = [f'TestItem{i:03}' for i in range(parts)]
                self.assertEqual(runner.listed_tests('\n'.join(reversed(names)), parts), names)
                with self.assertRaises(ValueError):
                    runner.listed_tests('\n'.join(names[:-1]), parts)
                # There are enough distinct names here. Only the duplicate can cause rejection.
                with self.assertRaises(ValueError):
                    runner.listed_tests('\n'.join(names + names[:1]), parts)

    def test_long_server_sweeps_run_alone_without_losing_other_tests(self):
        prefix = 'TestCompositionRefusesStateWithForeignObjectsInPlaceOfTables'
        sweeps = [prefix + suffix for suffix in ('', 'Remaining', 'Third', 'Fourth')]
        for extra in (0, 1, 223):
            inventory = sorted(sweeps + [f'TestOther{i}' for i in range(extra)])
            groups = runner.partitions(runner.SERVER, inventory, runner.SERVER_PARTS)
            self.assertTrue(all(groups))
            self.assertEqual(sorted(t for group in groups for t in group), inventory)
            for name in sweeps:
                self.assertIn([name], groups)

    def test_catalog_partitions_cover_an_uneven_inventory_exactly_once(self):
        inventory = sorted(f'TestCatalog{i}' for i in range(3509))
        groups = runner.partitions(runner.CATALOG, inventory, runner.CATALOG_PARTS)
        self.assertEqual(len(groups), runner.CATALOG_PARTS)
        self.assertLessEqual(max(map(len, groups)), 600)
        self.assertEqual(sorted(t for group in groups for t in group), inventory)

    def test_aws_root_keeps_its_original_deadline_and_complete_inventory(self):
        aws, = [spec for spec in runner.SPLITS if spec[1] == './internal/aws']
        _, target, parts, deadline = aws
        self.assertEqual(deadline, '10m')
        self.assertGreater(parts, 1)
        inventory = sorted(f'TestAWS{i}' for i in range(101))
        groups = runner.partitions(target, inventory, parts)
        self.assertEqual(len(groups), parts)
        self.assertEqual(sorted(t for group in groups for t in group), inventory)

    def invoke(self, events, expected=('TestA',), code=0, inactive=()):
        payload = '\n'.join(json.dumps({'Package': package, 'Action': action, 'Test': test})
                            for package, action, test in events)
        runner.run_partition([sys.executable, '-c', f'import sys; print({payload!r}); sys.exit({code})'],
                             list(expected), 'example/server', inactive)

    def test_one_run_and_pass_per_named_test_ignores_nested_events(self):
        self.invoke([('example/server', a, t) for t in ('TestA', 'TestA/sub')
                     for a in ('run', 'pass')] + [('example/other', 'run', 'TestOther')])

    def test_green_process_does_not_hide_skips_missing_or_duplicate_runs(self):
        a = ('example/server', 'run', 'TestA')
        b = ('example/server', 'pass', 'TestA')
        for events in ([], [a], [a, ('example/server', 'skip', 'TestA')], [a, b, a, b],
                       [a, ('example/other', 'pass', 'TestA')]):
            with self.subTest(events=events), self.assertRaises(ValueError):
                self.invoke(events)

    def test_only_unconfigured_external_aws_integrations_can_report_skip(self):
        self.assertEqual(runner.inactive_opt_ins(runner.SERVER, {}), set())
        self.assertEqual(runner.inactive_opt_ins(runner.CATALOG, {}), set())
        for name, inputs in runner.AWS_OPT_INS.items():
            events = [('example/server', a, name) for a in ('run', 'skip')]
            inactive = runner.inactive_opt_ins(runner.AWS, {})
            self.invoke(events, (name,), inactive=inactive)
            for key in inputs:
                with self.subTest(key=key), self.assertRaises(ValueError):
                    self.invoke(events, (name,), inactive=runner.inactive_opt_ins(runner.AWS, {key: 'set'}))
            for invalid in (events[:1], events[1:], events + events[1:], events + [('example/server', 'pass', name)]):
                with self.assertRaises(ValueError):
                    self.invoke(invalid, (name,), inactive=inactive)
        with self.assertRaises(ValueError):
            self.invoke([('example/server', a, 'TestA') for a in ('run', 'skip')], inactive=inactive)

    def test_nonzero_process_rejects_even_complete_events(self):
        with self.assertRaises(subprocess.CalledProcessError):
            self.invoke([('example/server', 'run', 'TestA'), ('example/server', 'pass', 'TestA')], code=2)


if __name__ == '__main__':
    unittest.main()
