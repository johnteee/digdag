"""Mutation checks on disposable copies of the actual Digdag evidence."""

import json
from pathlib import Path
import shutil
import tempfile
import unittest

from governance import check


class GovernanceTest(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name).resolve()
        self.guide = self.root / check.GUIDE
        self.cases = self.root / check.CASES
        self.baseline = self.root / check.BASELINE

        # Only the referenced evidence, not the checkout, Gradle outputs or a running JVM.
        paths = {'README.md', 'AGENTS.md', check.GUIDE, check.CASES, check.BASELINE}
        for _, target in check.LINK.findall((check.ROOT / check.GUIDE).read_text(encoding='utf-8')):
            path = target.partition('#')[0]
            if path and not path.startswith(('https://', 'http://')):
                paths.add((check.ROOT / 'governance' / path).resolve().relative_to(check.ROOT))
        for key in check.load(check.ROOT / check.BASELINE):
            if key.startswith('file:'):
                paths.add((check.ROOT / key[5:]).resolve().relative_to(check.ROOT))
        for path in paths:
            dest = self.root / path
            if (check.ROOT / path).is_dir():
                dest.mkdir(parents=True, exist_ok=True)
            else:
                dest.parent.mkdir(parents=True, exist_ok=True)
                shutil.copyfile(check.ROOT / path, dest)

    def test_changed_and_missing_observations(self):
        data = check.load(self.cases)
        cases = {(group, case['name']): case for group, spec in data.items() for case in spec['cases']}
        cases['config', 'explicit']['outputs']['home'] = 'present'
        cases['parallel', 'b-first']['outputs']['join'] = 'a'
        data['local']['cases'].remove(cases['local', 'rerun-end'])
        cases['retry', 'keep']['success'] = 0  # equals False in Python, not the same JSON type
        data['reset']['observations'].remove('previous')
        self.cases.write_text(json.dumps(data))
        with self.assertRaises(ValueError) as error:
            check.verify(self.root)
        for item in ('changed case:config/explicit', 'changed case:parallel/b-first',
                     'missing case:local/rerun-end', 'changed case:retry/2/keep', 'changed inputs:reset'):
            self.assertIn(item, str(error.exception))

    def test_attempt_order_is_part_of_the_input(self):
        data = check.load(self.cases)
        data['retry']['cases'].reverse()
        self.cases.write_text(json.dumps(data))
        with self.assertRaisesRegex(ValueError, 'missing case:retry/1/original'):
            check.verify(self.root)

    def test_duplicate_keys_cannot_hide_expectations(self):
        self.cases.write_text('{"config": {},' + self.cases.read_text()[1:])
        with self.assertRaisesRegex(ValueError, 'duplicate JSON key: config'):
            check.verify(self.root)

    def test_duplicate_case_names(self):
        data = check.load(self.cases)
        data['local']['cases'].append({'name': 'repeat', 'args': ['--rerun'], 'markers': []})
        self.cases.write_text(json.dumps(data))
        with self.assertRaisesRegex(ValueError, 'duplicate case repeat'):
            check.verify(self.root)

    def test_valid_link_to_unrelated_contract(self):
        self.guide.write_text(self.guide.read_text().replace('#inv-param-001-parameter-visibility',
                                                           '#inv-session-001-session-identity'))
        with self.assertRaisesRegex(ValueError, 'G02: unrelated contract INV-SESSION-001'):
            check.verify(self.root)

    def test_unknown_contract(self):
        data = check.load(self.cases)
        data['retry']['contracts'][0] = 'INV-SESSION-009'
        self.cases.write_text(json.dumps(data))
        with self.assertRaisesRegex(ValueError, 'retry: unknown contract INV-SESSION-009'):
            check.verify(self.root)

    def test_commented_method_is_not_evidence(self):
        self.guide.write_text(self.guide.read_text().replace('RunWithResumeIT.testStartSeq2',
                                                           'RunWithResumeIT.testStartPar1'))
        with self.assertRaisesRegex(ValueError, 'unresolved JUnit check RunWithResumeIT.testStartPar1'):
            check.verify(self.root)

    def test_ignored_upgrade_check_linked_only_from_goals(self):
        test = self.root / 'digdag-core/src/test/java/io/digdag/core/database/DatabaseSessionStoreManagerTest.java'
        method = 'verifyStoredArchiveTaskBackwardCompatibility'
        test.write_text(test.read_text().replace(f'public void {method}', f'@Ignore\n    public void {method}'))
        with self.assertRaisesRegex(ValueError, f'unresolved JUnit check DatabaseSessionStoreManagerTest.{method}'):
            check.verify(self.root)

    def test_out_of_bounds_line_in_existing_file(self):
        guide = self.guide.read_text()
        target = next(link for _, link in check.LINK.findall(guide) if '#L' in link)
        self.guide.write_text(guide.replace(target, target.partition('#')[0] + '#L999999'))
        with self.assertRaisesRegex(ValueError, 'unresolved anchor .*#L999999'):
            check.verify(self.root)

    def test_same_id_but_opposite_rule(self):
        self.guide.write_text(self.guide.read_text().replace('not completion order', 'in completion order'))
        with self.assertRaisesRegex(ValueError, 'changed contract:INV-PARAM-001'):
            check.verify(self.root)

    def test_driver_and_upstream_fixture_are_inputs(self):
        (self.root / 'governance/conformance/run.py').write_text('raise SystemExit(0)\n')
        (self.root / 'digdag-tests/src/test/resources/acceptance/resume/resume.dig').write_text('')
        with self.assertRaises(ValueError) as error:
            check.verify(self.root)
        self.assertIn('changed file:governance/conformance/run.py', str(error.exception))
        self.assertIn('resume/resume.dig', str(error.exception))

    def test_order_insensitive_inputs_and_reviewed_addition(self):
        data = check.load(self.cases)
        data['local']['cases'].reverse()
        data['local']['seed'].reverse()
        extra = {'name': 'short-range', 'args': ['--rerun', '--end', '+seq2'], 'markers': ['seq1']}
        data['local']['cases'].append(extra)
        self.cases.write_text(json.dumps(data, sort_keys=True))
        with self.assertRaisesRegex(ValueError, 'new case:local/short-range'):
            check.verify(self.root)
        baseline = check.load(self.baseline)
        baseline['case:local/short-range'] = check.digest(extra)
        self.baseline.write_text(json.dumps(baseline))
        count = sum(len(group['cases']) for group in data.values())
        self.assertIn(f'{count} cases', check.verify(self.root))
