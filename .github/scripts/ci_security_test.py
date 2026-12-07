#!/usr/bin/env python3
"""Exercise workflow trust boundaries and reject unsafe artifact identifiers."""
from pathlib import Path
import json
import os
import re
import subprocess
import tempfile
import textwrap
import unittest

ROOT = Path(__file__).resolve().parents[2]


def job(filename, name):
    text = (ROOT / '.github/workflows' / filename).read_text()
    match = re.search(rf'^  {re.escape(name)}:\n(.*?)(?=^  [a-zA-Z0-9_-]+:\n|\Z)', text, re.M | re.S)
    if not match:
        raise AssertionError(f'Missing job {name}')
    return match[1]


def step_script(block, name):
    match = re.search(rf'(?m)^      - name: {re.escape(name)}\n(?:        .*\n)*?'
                      r'        run: \|\n((?:          .*\n|\n)+)', block)
    if not match:
        raise AssertionError(f'Missing run step {name}')
    return textwrap.dedent(match[1])


def permissions_values(text, indent):
    """Return each `permissions:` value at this indent, inline or as a block."""
    lines = text.splitlines()
    prefix = ' ' * indent + 'permissions:'
    values = []
    for index, line in enumerate(lines):
        if not line.startswith(prefix):
            continue
        value = [line[len(prefix):].split('#', 1)[0]]
        for nested in lines[index + 1:]:
            content = nested.split('#', 1)[0]
            if not content.strip():
                continue
            if len(nested) - len(nested.lstrip()) <= indent:
                break
            value.append(content)
        values.append(' '.join(value))
    return values


def grants_write(text, indent):
    # Matches block and flow-style `scope: write` as well as `write-all`.
    return any(re.search(r'\bwrite\b', value) for value in permissions_values(text, indent))


class WorkflowSecurityTests(unittest.TestCase):
    def test_permission_parser_catches_write_forms(self):
        for snippet, expected in [
            ('permissions:\n  contents: read\n  pull-requests: write\nfoo: 1\n', True),
            ('permissions: write-all\n', True),
            ('permissions: { contents: read, pull-requests: write }\n', True),
            ('permissions:\n  # never write here\n  contents: read\njobs:\n  x: write\n', False),
            ('permissions: read-all\n', False),
            ('permissions: {}\n', False),
        ]:
            with self.subTest(snippet=snippet):
                self.assertEqual(grants_write(snippet, 0), expected)
        self.assertTrue(grants_write('    permissions: write-all\n', 4))
        self.assertFalse(grants_write('      permissions: write-all\n', 4))

    def test_code_execution_jobs_have_no_write_tokens(self):
        for filename, names in [('swift-tests.yml', ['test', 'build']),
                                ('swift-lint.yml', ['lint']),
                                ('swift-e2e-tests.yml', ['swift-e2e-local-macos', 'swift-e2e-local-ubuntu'])]:
            text = (ROOT / '.github/workflows' / filename).read_text()
            defaults = text.split('\njobs:', 1)[0]
            self.assertFalse(grants_write(defaults, 0), filename)
            for name in names:
                self.assertFalse(grants_write(job(filename, name), 4), name)

    def test_lint_comment_job_does_not_execute_pr_code(self):
        comment = job('swift-lint.yml', 'lint-comment')
        self.assertNotIn('actions/checkout@', comment)
        self.assertNotRegex(comment, r'(?m)^        run:')
        self.assertIn('github.event.pull_request.head.repo.full_name == github.repository', comment)
        self.assertIn('needs.lint.outputs.lint_output', comment)
        self.assertIn('pull-requests: write', comment)

    def test_e2e_analysis_executes_base_but_reviews_tested_revision(self):
        analyze = job('swift-e2e-tests.yml', 'swift-e2e-analyze')
        self.assertIn('ref: ${{ github.event.pull_request.base.sha || github.sha }}', analyze)
        self.assertIn('persist-credentials: false', analyze)
        prepare = step_script(analyze, 'Prepare tested source as read-only review data')
        self.assertIn('TESTED_SHA: ${{ github.sha }}', analyze)
        self.assertNotIn('pull_request.head.sha', prepare)
        self.assertIn('git fetch --no-tags origin "$TESTED_SHA"', prepare)
        self.assertIn('swift-e2e-testing _source', prepare)
        self.assertNotIn('${{', prepare)
        self.assertIn('PR_DIFF_RANGE: ${{ steps.pr-head.outputs.diff_range }}', analyze)
        self.assertIn('--diff "$PR_DIFF_RANGE"', analyze)
        self.assertNotIn('git checkout', analyze)
        self.assertNotIn('git archive', analyze)
        self.assertLess(analyze.index('Prepare tested source as read-only review data'),
                        analyze.index('Aggregate Swift E2E attempts'))
        self.assertIn('--repo "$TESTED_SOURCE_REPO"', analyze)
        self.assertIn('--repo "$TESTED_SOURCE_REPO"', analyze)

    def test_source_preparation_rejects_nonimmutable_revisions(self):
        # Real raw-blob materialization, hook/filter isolation and synthetic-merge
        # controls live in ReviewSourceTests.swift and exercise this same script.
        script = step_script(job('swift-e2e-tests.yml', 'swift-e2e-analyze'),
                             'Prepare tested source as read-only review data')
        self.assertNotIn('rm -rf', script)
        self.assertNotIn('mv ', script)
        self.assertIn('--package-path "$GITHUB_WORKSPACE/swift/WendyE2ETests"', script)
        for bad in ['', 'HEAD', '-' + 'a' * 39, 'A' * 40]:
            with self.subTest(revision=bad):
                result = subprocess.run(['bash', '-c', script], capture_output=True, text=True,
                                        env={**os.environ, 'TESTED_SHA': bad, 'PR_BASE_SHA': ''})
                self.assertNotEqual(result.returncode, 0)

    def test_artifact_ids_cannot_escape_or_inject_paths(self):
        normalize = step_script(
            job('swift-e2e-tests.yml', 'swift-e2e-analyze'),
            'Normalize Swift E2E attempt artifact layout',
        )
        match = re.search(r"attempt_id=\"\$\(jq -ers '(.*?)' \"\$\{raw_dir\}/attempt.json\"\)\"", normalize, re.S)
        self.assertIsNotNone(match, 'workflow must read the attempt ID through its jq guard')
        expression = match[1]
        cases = [('swift-e2e-tests.gh123.linux.0001', 0), ('..', 1),
                 ('.', 1), ('../outside', 1), ('a/b', 1),
                 ('x\\ny', 1), ('', 1), ('a' * 201, 1), ('x;echo bad', 1)]
        with tempfile.TemporaryDirectory() as directory:
            attempt_file = Path(directory) / 'attempt.json'
            for identifier, expected in cases:
                with self.subTest(identifier=identifier):
                    attempt_file.write_text(json.dumps({'attemptID': identifier}))
                    result = subprocess.run(
                        ['jq', '-ers', expression, str(attempt_file)],
                        capture_output=True, text=True,
                    )
                    self.assertEqual(result.returncode == 0, expected == 0, result.stderr)
                    if expected == 0:
                        self.assertEqual(result.stdout.strip(), identifier)
            attempt_file.write_text(json.dumps({'attemptID': 'safe'}) + '\n' + json.dumps({'attemptID': 'also-safe'}))
            self.assertNotEqual(
                subprocess.run(['jq', '-ers', expression, str(attempt_file)],
                               capture_output=True, text=True).returncode,
                0,
            )

    def test_audit_gates_share_one_script(self):
        for filename, name in [('go-tests.yml', 'workflow-security'),
                               ('swift-e2e-tests.yml', 'swift-e2e-local-ubuntu')]:
            with self.subTest(job=name):
                block = job(filename, name)
                self.assertIn('run: bash .github/scripts/workflow-audit.sh', block)
                self.assertNotIn('zizmor', block)
        script = (ROOT / '.github/scripts/workflow-audit.sh').read_text()
        self.assertIn('--require-hashes', script)
        self.assertIn('--no-config --no-ignores', script)
        requirements = (ROOT / '.github/scripts/workflow-audit-requirements.txt').read_text()
        self.assertRegex(requirements, r'(?m)^zizmor==\d+\.\d+\.\d+ \\$')
        self.assertRegex(requirements, r'--hash=sha256:[0-9a-f]{64}')

    def test_e2e_audit_failure_fails_job_after_suite(self):
        ubuntu = job('swift-e2e-tests.yml', 'swift-e2e-local-ubuntu')
        audit = ubuntu.index('id: workflow-audit')
        suite = ubuntu.index('uses: ./.github/actions/swift-e2e-run')
        fail = ubuntu.index("steps.workflow-audit.outcome == 'failure'")
        self.assertLess(audit, suite)
        self.assertLess(suite, fail)
        self.assertIn('continue-on-error: true', ubuntu[audit:suite])
        self.assertIn('exit 1', ubuntu[fail:])

    def test_security_failure_cannot_pass_go_aggregate(self):
        aggregate = job('go-tests.yml', 'test')
        self.assertIn('workflow-security', aggregate)
        commands = re.search(r'(?m)^        run: \|\n((?:          .*\n)+)', aggregate)[1]
        commands = '\n'.join(line[10:] for line in commands.splitlines())
        names = re.findall(r'^          (\w+_RESULT):', aggregate, re.M)
        for outcome in ['success', 'failure', 'cancelled', 'skipped']:
            env = {**os.environ, **{name: 'success' for name in names}, 'WORKFLOW_SECURITY_RESULT': outcome}
            result = subprocess.run(['bash', '-e', '-c', commands], env=env)
            self.assertEqual(result.returncode == 0, outcome == 'success')


if __name__ == '__main__':
    unittest.main()
