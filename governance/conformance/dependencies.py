"""Compare require> failure, ignore_failure and rerun_on against Java, then Go."""

import argparse
import hashlib
import http.client
from pathlib import Path
import subprocess
import sys
import tempfile

from prepared import project, push, start
from recovery import finished, serving, tasks
from run import Digdag, FIXTURES, SESSION, TIMEOUT, expect

# Only these reviewed fixture bytes may be copied into a runnable project.
SOURCES = {
    'require/parent.dig': '7f85bad2d1bea05ebc83e9949d4c29bd7574ef553ec2b9f0aaf180d1f71c4b06',
    'require/fail.dig': '572d9935c618ddb26991369c875350d8236a3bc284799c279ee676c290a529b3',
    'require/parent_ignore_failure.dig': '8662f1195ba4940aa154ce4051a15bb6bf7b7358e1a39961da48cdc27a2d7a63',
    'require/parent_rerun_on.dig': 'b25134320fa611fba3ce66d8433ad1164b81a7cedd260b30d43ff25cc1557c2d',
    'require/child_rerun_on.dig': '09d31a954bcf0ba3c497b1a5230f6a316cfaebba0fdc72a756012857b6895823',
}
# Same six RequireIT.testRerunOnParam cases: session, rerun_on, previous child failed,
# parent succeeds, child attempt count.
RERUN = (
    ('2020-05-28 12:34:01', 'none', False, True, 1),
    ('2020-05-28 12:34:02', 'none', True, False, 1),
    ('2020-05-28 12:34:11', 'all', False, True, 2),
    ('2020-05-28 12:34:12', 'all', True, True, 2),
    ('2020-05-28 12:34:21', 'failed', True, True, 2),
    ('2020-05-28 12:34:31', 'failed', False, True, 1),
)
FAILED = 'Dependent workflow failed.'
MISSING = 'Dependent workflow does not exist.'


def source(name):
    data = (FIXTURES / name).read_bytes()
    expect('review fixture before dispatch: ' + name, hashlib.sha256(data).hexdigest(), SOURCES[name])
    return data.decode('utf-8')


def local_cases(build):
    fail = source('require/fail.dig')
    for ignore in (False, True):
        parent = source('require/parent_ignore_failure.dig' if ignore else 'require/parent.dig')
        # Keep the RequireIT inputs unchanged. Only the separate controls add
        # a downstream marker or omit the target.
        for case in ('original', 'downstream', 'missing'):
            missing = case == 'missing'
            body = parent if case == 'original' else parent + '\n+after:\n  sh>: touch after.out\n'
            files = {'parent.dig': body}
            if not missing:
                files['child.dig'] = fail
            name = case + ('-ignore' if ignore else '-strict')
            folder = project(build.root, name, files)
            result = subprocess.run([*build.command, 'run', '--project', str(folder), 'parent.dig',
                                     '--session', SESSION, '-o', str(folder / 'state')],
                                    cwd=folder, env=build.env, stdin=subprocess.DEVNULL,
                                    capture_output=True, text=True, timeout=TIMEOUT)
            success = ignore and not missing
            expect(name + ' exit', result.returncode, 0 if success else 1)
            expect(name + ' failed dependency', FAILED in result.stderr, not ignore and not missing)
            expect(name + ' missing dependency', MISSING in result.stderr, missing)
            if case != 'original':
                expect(name + ' downstream', (folder / 'after.out').exists(), success)
            print(f'  PASS local {name} exit={result.returncode}', flush=True)


def child_attempts(server, attempt):
    return server.api(f"attempts/{attempt['id']}/retries")['attempts']


def require_task(server, parent):
    rows = [row for row in tasks(server, parent) if row['fullName'] == '+parent+require']
    expect('require task', len(rows), 1)
    return rows[0]


def rerun_cases(server):
    root = server.digdag.root
    folder = project(root, 'require', {
        'parent.dig': source('require/parent_rerun_on.dig'),
        'child.dig': source('require/child_rerun_on.dig'),
    })
    push(server, folder)
    observed = {}
    for when, rerun, prev_fail, parent_ok, count in RERUN:
        child = finished(server, start(server, folder, 'child', '-p',
                                       'child_fail=' + ('yes' if prev_fail else 'no'), when=when),
                         success=not prev_fail)
        parent = finished(server, start(server, folder, 'parent', '-p', 'param_rerun_on=' + rerun,
                                        '-p', 'child_fail=no', when=when), success=parent_ok)
        attempts = child_attempts(server, child)
        task = require_task(server, parent)
        state = task['stateParams']
        expect(when + ' child count', len(attempts), count)
        target = attempts[-1]
        expect(when + ' original child retained', attempts[0]['id'], child['id'])
        expect(when + ' child UUIDs', {a['sessionUuid'] for a in attempts}, {child['sessionUuid']})
        expect(when + ' child identity',
               {(a['sessionId'], a['sessionTime'], a['workflow']['name'], a['index']) for a in attempts},
               {(child['sessionId'], child['sessionTime'], 'child', i) for i in range(1, count + 1)})
        expect(when + ' parent time', parent['sessionTime'], child['sessionTime'])
        expect(when + ' distinct sessions', parent['sessionId'] != child['sessionId'], True)
        expect(when + ' target session', str(state['target_session_id']), child['sessionId'])
        expect(when + ' target attempt', str(state['target_attempt_id']), target['id'])
        expect(when + ' target workflow', target['workflow']['name'], 'child')
        if count == 1:
            expect(when + ' reused original', target['id'], child['id'])
            expect(when + ' original result', child['success'], not prev_fail)
        else:
            expect(when + ' new attempt', target['id'] != child['id'], True)
            expect(when + ' rerun succeeded', (target['success'], target['done']), (True, True))
            expect(when + ' retry name', target['retryAttemptName'], state['rerun_on_retry_attempt_name'])
            expect(when + ' kicked', state.get('require_kicked'), True)
        expect(when + ' parent result', (parent['success'], task['state']),
               (parent_ok, 'success' if parent_ok else 'error'))
        if not parent_ok:
            expect(when + ' parent error', FAILED in task['error']['message'], True)
        key = f'rerun/{rerun}/prev={"fail" if prev_fail else "success"}'
        observed[key] = (parent['success'], len(attempts), count == 1, target['success'])
        print(f'  PASS {key} parent={"success" if parent_ok else "error"} '
              f'children={len(attempts)} target={target["id"]} session={child["sessionId"]}', flush=True)
    return observed


def exercise(binary):
    print(f'{binary} | UTC | require dependencies', flush=True)
    with tempfile.TemporaryDirectory(prefix='digdag-dependencies-', dir='/tmp') as tmp:
        root = Path(tmp)
        local = root / 'local'
        local.mkdir()
        local_cases(Digdag(binary, local))
        server_root = root / 'server'
        server_root.mkdir()
        with serving(Digdag(binary, server_root), ['--memory']) as (server, _, _):
            return rerun_cases(server)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('jar', type=Path)
    parser.add_argument('native', type=Path)
    args = parser.parse_args()
    java, go = args.jar.resolve(strict=True), args.native.resolve(strict=True)
    if java.suffix != '.jar' or go.suffix == '.jar' or java.samefile(go):
        parser.error('expected a Java reference jar and a distinct Go executable')
    baseline = exercise(java)
    candidate = exercise(go)
    for key, value in baseline.items():
        expect(key, candidate[key], value)
    print('PASS require failure, ignore_failure, missing target and rerun_on matrix')


if __name__ == '__main__':
    try:
        main()
    except (OSError, ValueError, KeyError, RuntimeError, http.client.HTTPException,
            subprocess.SubprocessError) as error:
        sys.exit(f'FAIL: {error}')
