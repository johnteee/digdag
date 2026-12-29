"""Batch compatibility inventory over the trusted Java projects.

Projects: examples/ and each acceptance fixture directory, plus named extras that
are only scanned statically. Every top-level workflow is classified by operator.
Only the fixed VETTED cases run, on the reference and the candidate. Each run uses
a fresh private home and a workspace that holds only the vetted workflow file, so
unrelated invalid fixtures in the same directory cannot affect it. Cloud, service,
scheduler, plugin and unknown operators are reported NOT-DISPATCHED and never run.

Static: the candidate's `check --compat --target local|server|scheduler` runs on
every project and extra. Extras are never executed. The Java reference has no
compat command, so each project is characterized by its Java `check`.

Statuses:
- MATCH, CLEAN, OK, REFERENCE: pass.
- REVIEW: unresolved targets; visible, not a failed check (README).
- REFERENCE-REJECTED: Java `check` rejects a fixture; a fact, not a candidate failure.
- NOT-DISPATCHED: intentionally not run.
- FAIL, DIFFER, REFERENCE-MISMATCH, UNSUPPORTED, ISSUES: failures; exit code 1.
"""

import argparse
import hashlib
import json
import re
import shutil
import subprocess
import sys
import tempfile
from collections import Counter
from pathlib import Path

from run import Digdag, FIXTURES, HERE, SESSION, TIMEOUT, stop

REPO = HERE.parents[1]
EXAMPLES = REPO / 'examples'
TARGETS = ('local', 'server', 'scheduler')
PASS = {'MATCH', 'CLEAN', 'OK', 'REFERENCE'}
INFORMATIONAL = PASS | {'NOT-DISPATCHED', 'REFERENCE-REJECTED', 'REVIEW'}
NAME = re.compile(r'[A-Za-z0-9_.-]+\Z')
OPERATOR = re.compile(r'(?:^|[{,])\s*(?:-\s+)?([A-Za-z_][A-Za-z0-9_]*)>\s*:', re.M)
TYPE = re.compile(r'^\s*_type:\s*([A-Za-z_][A-Za-z0-9_]*)', re.M)
SUMMARY = re.compile(r'^Go compatibility: (\d+) workflows, (\d+) static issues, (\d+) review items\.$', re.M)
LOCAL = {'sh', 'echo', 'py', 'rb', 'if', 'for_each', 'loop', 'call', 'require', 'wait', 'fail'}
SCHEDULER = {'daily', 'hourly', 'weekly', 'minutes_interval', 'seconds_interval'}
SERVICE = {'pg', 'mail', 'http', 'http_call', 'notify', 'param_get', 'param_set'}
PLUGIN = {'example', 'embulk'}
CLOUD = {'td', 'bq', 'emr', 'redshift', 's3', 'gcs'}

SEQUENCE = ['last.out', 'par1.out', 'par2.out', 'par3.out', 'seq1.out', 'seq2.out', 'seq3.out']
# Each vetted case runs one workflow file alone; steps share one workspace, so effects
# accumulate. Created files exclude the copied input, `state/` (saved state) and
# `.digdag/` (runtime scratch written by Java's sh> operator).
VETTED = [
    {'name': 'examples-basic', 'source': 'examples/basic.dig',
     'sha256': '0b56ed8913a20db1a4c2281a560f23aa5aa0f6365cdf47c3c355c3fd3854c870',
     'steps': [{'args': [], 'exit': 0, 'files': [],
                'markers': ['this task runs first.', 'this task runs next.', 'tasks can be nested like this.',
                            'nesting is useful for grouping', 'bar and baz run in parallel',
                            'if parallel: true is set, child tasks run in parallel',
                            'please check other examples in examples/ directory for more features.']}]},
    {'name': 'failure', 'source': 'digdag-tests/src/test/resources/acceptance/require/fail.dig',
     'sha256': '572d9935c618ddb26991369c875350d8236a3bc284799c279ee676c290a529b3',
     'steps': [{'args': [], 'exit': 1, 'files': [], 'markers': ['expected failure']}]},
    {'name': 'dependency-order', 'source': 'digdag-tests/src/test/resources/acceptance/resume/resume.dig',
     'sha256': 'ff4f4f1678001455ac816ba0ff091eb8eb4a7959e0ab96283d0b511523f201fa',
     'steps': [
         {'args': [], 'exit': 0, 'files': SEQUENCE, 'markers': []},
         {'args': [], 'exit': 0, 'files': [], 'markers': []},
         {'args': ['--rerun'], 'exit': 0, 'files': SEQUENCE, 'markers': []},
     ]},
    # The scalar parameter selects the branch; the second step resumes the saved session.
    {'name': 'scalar-resume', 'source': 'digdag-tests/src/test/resources/acceptance/conditional/fail.dig',
     'sha256': '8abd58b6714f4a03e320951ba340567c1a64a08c8dd9f1be0610b77268504f3a',
     'steps': [
         {'args': ['-p', 'cond=fail'], 'exit': 1, 'files': [], 'markers': ['testtest']},
         {'args': ['-p', 'cond=ok'], 'exit': 0, 'files': ['ok.out'], 'markers': []},
     ]},
]


def category(op):
    if op in LOCAL:
        return 'local'
    if op in SCHEDULER:
        return 'scheduler'
    if op.split('_')[0] in CLOUD:
        return 'cloud'
    if op in SERVICE:
        return 'service'
    if op in PLUGIN:
        return 'plugin'
    return 'unknown'


def scan(path):
    text = path.read_text()
    return {op: category(op) for op in sorted(set(OPERATOR.findall(text)) | set(TYPE.findall(text)))}


def reason(categories):
    blocked = {}
    for op, kind in categories.items():
        if kind != 'local':
            blocked.setdefault(kind, []).append(op)
    if not blocked:
        return 'local operators, not a vetted case'
    return '; '.join(f'{kind} {", ".join(ops)}' for kind, ops in sorted(blocked.items()))


def projects():
    found = {'examples': EXAMPLES}
    for child in sorted(FIXTURES.iterdir()):
        if child.is_dir() and not child.name.startswith(('.', '__')):
            found[f'acceptance/{child.name}'] = child
    return found


def parse_extra(spec):
    name, sep, path = spec.partition('=')
    target = Path(path)
    if not sep or not NAME.match(name) or not target.is_dir():
        raise ValueError(f'--extra expects NAME=DIR with an existing directory: {name!r}')
    return f'extra/{name}', target.resolve(strict=True)


def materialize_dir(ws, source):
    project = ws / 'project'
    shutil.copytree(source, project, symlinks=True, ignore=shutil.ignore_patterns('__pycache__'))
    return project


def materialize_file(ws, case):
    # The operator inventory is heuristic. Only reviewed bytes authorize execution.
    source = REPO / case['source']
    data = source.read_bytes()
    if hashlib.sha256(data).hexdigest() != case['sha256']:
        raise ValueError(f"{case['name']}: changed executable fixture; review before dispatch")
    project = ws / 'project'
    project.mkdir()
    (project / source.name).write_bytes(data)
    return project


def files(project):
    result = set()
    for path in project.rglob('*'):
        if path.is_file():
            relative = path.relative_to(project)
            if relative.parts[0] not in ('state', '.digdag'):
                result.add(relative.as_posix())
    return result


def snapshot(project):
    return {p.relative_to(project).as_posix(): digest(p) for p in project.rglob('*')
            if not p.is_symlink() and p.is_file()}


def invoke(digdag, cwd, args):
    process = digdag.launch(cwd, args)
    try:
        text, _ = process.communicate(timeout=TIMEOUT)
    finally:
        stop(process)
    return process.returncode, text


def tail(text):
    return text[-800:]


def digest(path):
    sha = hashlib.sha256()
    with path.open('rb') as stream:
        for chunk in iter(lambda: stream.read(1 << 20), b''):
            sha.update(chunk)
    return sha.hexdigest()


def reference_check(binary, ws, source):
    project = materialize_dir(ws, source)
    code, text = invoke(Digdag(binary, ws), project, ['check'])
    if code == 0:
        return 'OK', 'Java check accepts', ''
    if code == 1:
        return 'REFERENCE-REJECTED', 'Java check rejects the fixture (exit 1)', tail(text)
    return 'FAIL', f'Java check unexpected exit {code}', tail(text)


def static_compat(candidate, ws, source, target):
    project = materialize_dir(ws, source)
    before = snapshot(project)
    code, text = invoke(Digdag(candidate, ws), project,
                        ['check', '--compat', '--target', target, '--project', str(project)])
    if snapshot(project) != before:
        return 'FAIL', 'compat modified the project', ''
    if 'unsupported check --compat option' in text:
        return 'UNSUPPORTED', f'candidate lacks --target {target}', ''
    found = SUMMARY.search(text)
    if found is None:
        return 'FAIL', f'no compat summary, exit {code}', ''
    workflows, issues, reviews = map(int, found.groups())
    detail = f'{workflows} workflows, {issues} issues, {reviews} review items, exit {code}'
    lines = '\n'.join(line for line in text.splitlines() if line.startswith(('ISSUE ', 'REVIEW ')))
    if code == 0 and issues == 0 and reviews == 0:
        return 'CLEAN', detail, ''
    if code == 0 and issues == 0:
        return 'REVIEW', detail, lines
    if code == 1 and issues > 0:
        return 'ISSUES', detail, lines
    return 'FAIL', f'inconsistent {detail}', ''


def observe(binary, ws, case):
    digdag = Digdag(binary, ws)
    project = materialize_file(ws, case)
    inputs = files(project)
    observed = []
    for step in case['steps']:
        args = ['run', '--session', SESSION, '-o', 'state', Path(case['source']).name, *step['args']]
        code, text = invoke(digdag, project, args)
        created = sorted(files(project) - inputs)
        observed.append((code, created, text))
        # Clear only the effects, not the session. A cached success must
        # leave the files absent; --rerun must recreate them.
        for name in created:
            (project / name).unlink()
    return observed


def output_problem(case, step, text):
    if case['name'] == 'examples-basic':
        # Java also logs the echo command. Only count actual output lines.
        markers = step['markers']
        lines = [line for line in text.splitlines() if line in markers]
        lines[4:6] = sorted(lines[4:6])  # bar and baz may finish in either order
        if lines != markers:
            return f'unexpected task output or order: {lines}'
    elif case['name'] == 'dependency-order':
        # The seven empty files alone cannot distinguish a broken dependency.
        # Java logs "+name) ...: sh>: command"; Go logs "+name: sh>".
        starts = re.findall(r'(\+resume(?:\+\w+)+)(?:\) \S+)?: sh>(?::|$)', text, re.M)
        starts[3:6] = sorted(starts[3:6])
        expected = ['+resume+seq+seq1', '+resume+seq+seq2+nest', '+resume+seq+seq3',
                    '+resume+par+par1', '+resume+par+par2+nest', '+resume+par+par3',
                    '+resume+last'] if step['files'] else []
        if starts != expected:
            return f'unexpected shell dispatch order: {starts}'
    else:
        missing = [m for m in step['markers'] if m not in text]
        if missing:
            return f'output lacks {missing}'


def compare(case, reference, candidate):
    for index, (step, (code, created, text)) in enumerate(zip(case['steps'], reference)):
        if (code, created) != (step['exit'], sorted(step['files'])):
            return ('REFERENCE-MISMATCH',
                    f"step {index}: expected {step['exit']} {sorted(step['files'])}, Java {code} {created}",
                    tail(text))
        problem = output_problem(case, step, text)
        if problem:
            return 'REFERENCE-MISMATCH', f'step {index}: Java {problem}', tail(text)
    if candidate is None:
        return 'REFERENCE', 'Java matches the stated effects; no candidate given', ''
    for index, (code, created, text) in enumerate(candidate):
        java_code, java_created, _ = reference[index]
        if (code, created) != (java_code, java_created):
            return 'DIFFER', f'step {index}: Java {java_code} {java_created}, candidate {code} {created}', tail(text)
        problem = output_problem(case, case['steps'][index], text)
        if problem:
            return 'DIFFER', f'step {index}: candidate {problem}', tail(text)
    return 'MATCH', 'exit codes, created files and task traces match Java and the stated effects', ''


def entry(kind, name, work, **fields):
    try:
        status, detail, sample = work()
    except (OSError, ValueError, subprocess.TimeoutExpired) as error:
        status, detail, sample = 'FAIL', str(error), ''
    return {'kind': kind, 'name': name, 'status': status, 'detail': detail, 'tail': sample, **fields}


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument('reference', type=Path, help='Java executable or .jar')
    parser.add_argument('candidate', nargs='?', type=Path, help='candidate executable or .jar')
    parser.add_argument('--extra', action='append', default=[], metavar='NAME=DIR',
                        help='extra project directory; static --compat only, repeatable')
    parser.add_argument('--case', action='append', choices=[case['name'] for case in VETTED],
                        help='dispatch only this vetted case; repeatable')
    parser.add_argument('--skip-reference-check', action='store_true', help='skip Java check characterization')
    parser.add_argument('--skip-static', action='store_true', help='skip candidate check --compat')
    parser.add_argument('--report', type=Path, help='write all rows as JSON')
    args = parser.parse_args()

    reference = args.reference.resolve(strict=True)
    candidate = args.candidate.resolve(strict=True) if args.candidate else None
    extras = [parse_extra(spec) for spec in args.extra]
    if extras and (candidate is None or args.skip_static):
        raise ValueError('--extra needs a candidate and static --compat')
    known = {name: source for name, source in projects().items() if any(source.glob('*.dig'))}
    selected = [case for case in VETTED if not args.case or case['name'] in args.case]
    vetted = {case['source'] for case in selected}

    rows = []
    with tempfile.TemporaryDirectory(prefix='digdag-corpus-', dir='/tmp') as tmp:
        base = Path(tmp)
        serial = 0

        def workspace():
            nonlocal serial
            serial += 1
            ws = base / f'w{serial}'
            ws.mkdir()
            return ws

        if not args.skip_reference_check:
            for name, source in known.items():
                rows.append(entry('reference-check', name,
                                  lambda s=source: reference_check(reference, workspace(), s)))

        if candidate is not None and not args.skip_static:
            for name, source in [*known.items(), *extras]:
                for target in TARGETS:
                    rows.append(entry('compat', f'{name} --target {target}',
                                      lambda s=source, t=target: static_compat(candidate, workspace(), s, t)))

        for case in selected:
            def work(case=case):
                reference_run = observe(reference, workspace(), case)
                candidate_run = observe(candidate, workspace(), case) if candidate else None
                return compare(case, reference_run, candidate_run)

            rows.append(entry('dispatch', case['name'], work, source=case['source']))

        for name, source in known.items():
            for path in sorted(source.glob('*.dig')):
                if path.relative_to(REPO).as_posix() not in vetted:
                    rows.append({'kind': 'workflow', 'name': f'{name}/{path.name}', 'status': 'NOT-DISPATCHED',
                                 'detail': reason(scan(path)), 'tail': ''})

    for row in rows:
        if row['status'] not in PASS | {'NOT-DISPATCHED'}:
            print(f"{row['status']:<20}{row['kind']:<17}{row['name']:<48}{row['detail']}", flush=True)
            if row['tail']:
                print(row['tail'], flush=True)
    counts = Counter(row['status'] for row in rows)
    print('summary: ' + ', '.join(f'{status} {count}' for status, count in sorted(counts.items())), flush=True)
    if args.report:
        report = {
            'reference': {'path': str(reference), 'sha256': digest(reference)},
            'candidate': {'path': str(candidate), 'sha256': digest(candidate)} if candidate else None,
            'rows': rows,
        }
        args.report.write_text(json.dumps(report, indent=2, sort_keys=True) + '\n')
    return 0 if all(row['status'] in INFORMATIONAL for row in rows) else 1


if __name__ == '__main__':
    try:
        sys.exit(main())
    except (OSError, ValueError, subprocess.TimeoutExpired) as error:
        sys.exit(f'FAIL: {error}')
