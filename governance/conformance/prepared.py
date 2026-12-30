"""Run reviewed, materialized Java acceptance projects, not raw inventory directories."""

import argparse
import contextlib
from datetime import datetime, timedelta, timezone
import gzip
import hashlib
import http.client
import http.server
import io
import json
from pathlib import Path
import re
import subprocess
import sys
import tarfile
import tempfile
import threading
import time

from recovery import finished, serving, tasks, wait_for
from run import Digdag, FIXTURES, HERE, HOST, SESSION, TIMEOUT, Server, expect, outputs

# Only these bytes and the fixed layouts below are executable. Neither the raw
# inventory, an operator name nor an additional project can select a source.
SOURCES = {
    'server_graceful_shutdown/sleep.dig': 'a732281624555719d54e9430bb07de69d3bfc4bb8b06eb844ea5f61377a50b08',
    'call/parent.dig': '112777f00da21e8c76146ab0bd209f41aa79a0c9bd6a14ba6c837b821804492e',
    'call/child.dig': 'e41cd529c1844a0f788d11197a1ee7e90150bf8cabae836e4d76acdbf8b876cf',
    'call/nested1.dig': '9ede48c5f87b5305c69e83cfb3eaf5a64881ab01d08fb084a2a4c848f53ac6f6',
    'call/nested2.dig': '8ca559f6113ee36bce2a3d100034efa109d57a635c923047804b39c6aaafd4da',
    'call/nested3.dig': '0449d2dcbaf5ea9925c9509b50f7e927425f50f0a3ae2d6fc85321cb3da862b1',
    'wait/wait_invalid_config.dig': '6f32296f897188f1a716dc75bc2d4cdac25231784a573cc318388a57dc993bf3',
    'parallel/parallel_variable_group.dig': 'd126a3cccbb8dffb3192f9ca809344dd70f63122898acc6aa4e18fd93a30b6c3',
    'parallel/parallel_variable_loop.dig': 'c303a6e5ce67f6ab0e1e3c9275555300ba6501363fcb8bca0e318da36932d973',
    'parallel/invalid_parallel_variable_loop.dig': '68e05b55da7f51b8c887d6a44e57f28fae5ac29eb56cba586f5b4c42fc4abda9',
    'schedule/invalid_schedule.dig': '2eea41e9f41f4b50a27178c04c0f0e35b3b15545bd95ca686447ad79bdaea3a6',
    'params_visibility/dynamic_tasks_visibility.dig': '1d1eb1d96df81fe41380e80a3997fe281ccb3501b363ec586d5449c6215c7761',
    'params_visibility/helper.py': '99599f0dd95864b726d3f786f2c52f6b9049d64d7b9a8dc25fb4c85b7f1ecb39',
    'require/parent_another_project.dig': '347532b75eff04184d1266b44e4c0a1e3125e17d7fcab287f63ab237cc36731b',
    'require/child_another_project.dig': '1c53d796af439a896401bf11b81cfdcd71e2c1f146e279572e413398ec2ece6f',
    'runtime_params/params1_no_sch.dig': '0f4662243bcc53ea78490df543202d34352696b615d34bbe83894ab2b7840a0e',
    'runtime_params/params2_sch.dig': '99fda9f9dc9a3491eb9fbd8ad65758d2b74c92703ba4c456592a8b04e3ec6dfd',
    'sla/time_alert_default.dig': '2bb01c67a6303f2796424d58de7d6205343ffe72e1dbb011fc5ff0572735288a',
    'sla/time_alert_disabled.dig': 'f1c1bcd16f9d02fc7b0337b414f69be0a82175d30a8d5778360ad0f2998a9820',
}
EXAMPLES = HERE.parents[1] / 'examples'
INCLUDE = {
    'include.dig': 'ef4a2f2d402e938e7ec536590ff4339bf1510159e2b43c2fa0c46e7d95a9a91c',
    'basic.dig': '0b56ed8913a20db1a4c2281a560f23aa5aa0f6365cdf47c3c355c3fd3854c870',
    'conditions.dig': '74403d8971abb3e36609bf9004a385eb4af2ce59e9e620f24426396d3581a644',
    'tasks/conditions.py': 'fc2ed0392a0f80a31bffcbaf348734c2f0cfcf8668b06d8a1aaadbc9742d6ce4',
    'tasks/__init__.py': 'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855',
}
PARAMS = {
    'params.dig': '479a9fa4ccf288570269426140dd365b39e703db928ac052d4b8f075d4d62c62',
    'params_child.dig': '6191a799e1327625363b72cd40748913e4e9a7129fbf6a3fd0e3a5447406ab09',
    'tasks/params.py': '3d7f2f3bd30313184fce3df28455d3c4593b3e2588220156e5e0d2b73d8487a5',
    'tasks/__init__.py': INCLUDE['tasks/__init__.py'],
}
INCLUDE_FILES = {'output.Z': 'zzzzzzzzzz', 'output.gz': 'defldefl', 'output.bzip2': 'bz2bz2'}
INCLUDE_STORES = {
    '+include+conditions+algorithms+try+zlib': {'path_zlib': 'output.Z', 'size_zlib': 10},
    '+include+conditions+algorithms+try+gzip': {'path_deflate': 'output.gz', 'size_deflate': 8},
    '+include+conditions+algorithms+try+bzip2': {'path_deflate': 'output.bz2', 'size_deflate': 6},
    '+include+conditions+algorithms+decide': {'best_path': 'output.bz2'},
}
INCLUDE_LINES = (
    'this task runs first.', 'this task runs next.', 'tasks can be nested like this.',
    'nesting is useful for grouping', 'bar and baz run in parallel',
    'if parallel: true is set, child tasks run in parallel',
    'please check other examples in examples/ directory for more features.',
    'using file: output.bz2',
)
# Tasks within a stage are independent. Compare successive stages, not the
# directory order of log files or the finish order of parallel siblings.
INCLUDE_STAGES = (
    ('basic+my_task_1',), ('basic+my_task_2',),
    ('basic+any_task_name_here+nested_task',), ('basic+any_task_name_here+nested_task_2',),
    ('basic+parallel_task_foo+bar', 'basic+parallel_task_foo+baz'), ('basic+abc',),
    tuple('conditions+algorithms+try+' + name for name in ('zlib', 'gzip', 'bzip2')),
    ('conditions+algorithms+decide',), ('conditions+show',),
)


def source(name):
    expected = SOURCES[name]
    data = (FIXTURES / name).read_bytes()
    expect('review fixture before dispatch: ' + name, hashlib.sha256(data).hexdigest(), expected)
    return data.decode('utf-8')


def project(root, name, files):
    folder = root / name
    folder.mkdir()
    for path, text in files.items():
        if Path(path).is_absolute() or '..' in Path(path).parts:
            raise ValueError('invalid fixture destination')
        target = folder / path
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(text, encoding='utf-8')
    return folder


def call_project(root, out):
    child = source('call/child.dig').replace('${outdir}', str(out))
    return project(root, 'calls', {
        'parent.dig': source('call/parent.dig'), 'child.dig': child,
        'sub/child.dig': child, 'sub/subsub/child.dig': child,
        'nested1.dig': source('call/nested1.dig'), 'nested2/nested2.dig': source('call/nested2.dig'),
        'nested2/nested3/nested3.dig': source('call/nested3.dig'),
    })


def check_dirs(out, local):
    paths = {k: Path(v) for k, v in outputs(out).items()}
    expect('child outputs', sorted(paths), ['call_by_file', 'call_by_name', 'call_sub', 'call_subsub'])
    if local:
        base = paths['call_by_name']
        expect('file call', paths['call_by_file'], base)
        expect('child workdir', paths['call_sub'], base / 'sub')
        expect('grandchild workdir', paths['call_subsub'], base / 'sub/subsub')
    else:  # Each server task can have a different extracted workspace.
        expect('child workdir', paths['call_sub'].name, 'sub')
        expect('grandchild workdir', paths['call_subsub'].parts[-2:], ('sub', 'subsub'))


def local_cases(build):
    root = build.root
    out = root / 'effects'
    out.mkdir()
    calls = call_project(root, out)
    args = ['-t', SESSION, '-o', 'state']
    build.cli(calls, 'run', 'parent.dig', *args, '-p', f'outdir={out}')
    check_dirs(out, True)
    nested = root / 'nested'
    nested.mkdir()
    build.cli(calls, 'run', 'nested1.dig', *args, '-p', f'outdir={nested}')
    expect('nested call contents', outputs(nested),
           {'nested1': 'undefined', 'nested2': 'nested2', 'nested3': 'nested2/nested3'})
    wait = project(root, 'wait', {'wait.dig': source('wait/wait_invalid_config.dig')})
    error = build.cli(wait, 'run', 'wait.dig', *args, code=1)
    if "poll_interval can't be specified with blocking:true" not in error or '+wait+wait' not in error:
        raise ValueError('wrong wait failure: ' + error[-1000:])
    expect('invalid wait effects', outputs(wait), {})
    print('  PASS local call paths, nested contents and conflicting wait options', flush=True)

    dynamic = project(root, 'dynamic', {name: source('params_visibility/' + name)
                                        for name in ('dynamic_tasks_visibility.dig', 'helper.py')})
    build.cli(dynamic, 'run', 'dynamic_tasks_visibility.dig', *args, '--max-task-threads', '4')
    expected = {}
    for i in range(1, 6):
        for j in range(1, 6):
            expected[f'parallel_get_first_{i}_{j}'] = 'initial'
            expected[f'parallel_override_{i}_{j}'] = f'override_{i}_{j}'
    expect('dynamic iteration contents', outputs(dynamic), expected)
    print('  PASS local nested parallel parameter isolation (50 outputs)', flush=True)


def push(server, folder, code=0):
    return server.cli('push', folder.name, '--project', str(folder), '-r', 'one',
                      '--schedule-from', '2291-02-06 10:00:00 +0000', code=code)


def start(server, folder, workflow, *args, when=SESSION):
    text = server.cli('start', folder.name, workflow, '--session', when, *args)
    aid, = re.findall(r'^  attempt id: (\d+)$', text, re.M)
    attempt = server.api('attempts/' + aid)
    expect('started workflow', (attempt['project']['name'], attempt['workflow']['name']), (folder.name, workflow))
    return attempt


def publication(server):
    root = server.digdag.root
    out = root / 'effects'
    out.mkdir()
    calls = call_project(root, out)
    push(server, calls)
    finished(server, start(server, calls, 'parent'))
    check_dirs(out, False)
    before = server.api('attempts?include_retried=true')
    for fixture, key in [('parallel/parallel_variable_group.dig', '_parallel'),
                         ('schedule/invalid_schedule.dig', 'hourly')]:
        folder = project(root, Path(fixture).stem, {Path(fixture).name: source(fixture)})
        error = push(server, folder, code=1)
        if key not in error:
            raise ValueError('wrong publication failure: ' + error[-1000:])
        expect('no rejected project', server.api('projects?name=' + folder.name)['projects'], [])
    expect('no attempts on rejected publish', server.api('attempts?include_retried=true'), before)
    expect('no invalid schedule', server.api('schedules')['schedules'], [])
    for name, valid in [('parallel_variable_loop', True), ('invalid_parallel_variable_loop', False)]:
        folder = project(root, name, {name + '.dig': source('parallel/' + name + '.dig')})
        push(server, folder)
        result = finished(server, start(server, folder, name), valid)
        rows = tasks(server, result)
        loop, = [t for t in rows if t['fullName'] == f'+{name}+loop']
        expect('loop outcome', loop['state'], 'success' if valid else 'error')
        if valid:
            lines = server.cli('log', result['id']).splitlines()
            expect('loop outputs', sorted(s for s in lines if s.startswith('loop')),
                   [f'loop{i},task{j}' for i in range(2) for j in range(1, 4)])
        else:
            expect('loop failure', '_parallel' in loop['error']['message'], True)
            expect('invalid loop dispatched no iterations', [t['fullName'] for t in rows if '^sub' in t['fullName']], [])
    print('  PASS server call directories, group/schedule publication refusal, valid and invalid loops', flush=True)


def shutdown_case(build):
    root = build.root
    java = build.command[0] == 'java'
    storage = ['--database', str(root / 'history')]
    text = source('server_graceful_shutdown/sleep.dig').replace('${outdir}', str(root))
    folder = project(root, 'shutdown', {'sleep.dig': text})
    # A running task row does not prove the command started. Count real starts
    # and successful touches, including any duplicate dispatch after restart.
    for command, body in (
            ('sleep', f'echo start >> {root}/starts\nexec /bin/sleep "$@"'),
            ('touch', f'/usr/bin/touch "$@" && echo "${{1##*/}}" >> {root}/touches')):
        path = root / command
        path.write_text('#!/bin/sh\n' + body + '\n')
        path.chmod(0o700)
    build.env['PATH'] = str(root) + ':' + build.env['PATH']

    def lines(name):
        path = root / name
        return path.read_text().splitlines() if path.exists() else []

    def effects(expected):
        expect('command starts', lines('starts'), ['start', 'start'])
        expect('touch order', lines('touches'), expected)
        expect('actual files', sorted(p.name for p in root.glob('*.out')), sorted(expected))

    running = ('+sleep+sleep+sleep', '+sleep+sleep+sleep_and_touch')
    with serving(build, storage) as (server, process, _):
        push(server, folder)
        a = start(server, folder, 'sleep')
        before = wait_for('two commands in flight',
                          lambda: {t['fullName']: t for t in tasks(server, a)},
                          lambda rows: rows['+sleep+sleep+start_checker']['state'] == 'success'
                          and len(lines('starts')) >= 2)
        expect('in flight', [before[k]['state'] for k in running], ['running', 'running'])
        expect('downstream', before['+sleep+after_sleep']['state'], 'blocked')
        effects([])
        begin = time.monotonic()
        process.terminate()  # SIGTERM to the server PID only, not its children.
        reads = 0
        while process.poll() is None and time.monotonic() - begin < 20:
            try:
                row = server.api('attempts/' + a['id'])
            except (ConnectionError, http.client.RemoteDisconnected):
                break
            expect('same attempt during shutdown', row['id'], a['id'])
            expect('shutdown is not a kill', row['cancelRequested'], False)
            reads += 1
            try:
                process.wait(timeout=1)
            except subprocess.TimeoutExpired:
                pass
        code = process.wait(timeout=10)
        expect('shutdown exit', code in (0, 143, -15) if java else code == 0, True)
        effects(['done.out'] if java else [])
        print(f'  SIGTERM exit={code} seconds={time.monotonic()-begin:.2f} API reads={reads}'
              f' touches={lines("touches")}', flush=True)
        if java:
            expect('API available while draining', reads > 3, True)

    with serving(build, storage) as (server, _, _):
        result = finished(server, a, success=java)
        expect('not canceled', result['cancelRequested'], False)
        rows = {t['fullName']: t for t in tasks(server, a)}
        expect('stable task IDs', {k: t['id'] for k, t in rows.items()}, {k: t['id'] for k, t in before.items()})
        expect('completed sibling', rows['+sleep+sleep+start_checker']['state'], 'success')
        for name in running:
            expect(name, rows[name]['state'], 'success' if java else 'error')
            if not java:
                expect(name + ' outcome', rows[name]['error']['code'], 'OUTCOME_UNKNOWN')
        expect('downstream after restart', rows['+sleep+after_sleep']['state'], 'success' if java else 'blocked')
        effects(['done.out', 'after_sleep.out'] if java else [])
        print(f'  PASS restart status={result["status"]} touches={lines("touches")} no redispatch', flush=True)


def catalog_cases(server, clients):
    java, go = clients

    def query(action, *args, code=0):
        def read(client, *flags):
            result = subprocess.run([*client.command, action, '-e', server.endpoint, *args, *flags],
                                    cwd=client.root, env=client.env, stdin=subprocess.DEVNULL,
                                    capture_output=True, timeout=TIMEOUT, text=True)
            expect(f'{action} {args} exit: {result.stderr}', result.returncode, code)
            return result.stdout, result.stderr

        text, stderr = read(java)
        # Exclude Java's launch banner, not errors or usage hints.
        banner = re.search(r'^.*: Digdag v0\.10\.6-SNAPSHOT\n', stderr, re.M)
        if not banner:
            raise ValueError('missing Java version banner: ' + stderr)
        hint = stderr[banner.end():].replace('`digdag workflows ', '`digdag-go workflows ')
        expect(f'{action} {args} stdout/stderr', read(go, '--format', 'java'), (text, hint))
        return text

    expect('empty projects', query('projects'), 'Projects\n')
    expect('empty workflows', query('workflows'), '\n')
    root = server.digdag.root
    for name in ('foo', 'bar'):
        push(server, project(root, name, {
            'job.dig': """timezone: UTC
_export:
  flag: true
  num: 1.5
  arr: ['one', 'true', 2, null]
  data: {"on": "n", "1a": 12, "foo bar": "s", "hi: test": "s"}
  body: |
    first
    second
+hello:
  echo>: "two: words"
+loop:
  for_each>:
    i: [1, 2]
  _do:
    +item:
      echo>: ${i}
""",
            'sub.dig': '+sub: {echo>: hi}\n',
        }))
    projects = server.api('projects')['projects']
    flows = server.api('workflows')['workflows']
    expect('Java project labels', re.findall('^  name: (.*)$', query('projects'), re.M), ['foo', 'bar'])
    query('project', 'foo')
    query('projects', '--name', 'fo')
    query('projects', '--count', '1', '--last-id', projects[0]['id'])
    query('projects', 'none', code=1)
    query('workflows')
    query('workflows', 'foo')
    query('workflows', '--name', 'ub')
    query('workflows', '--order', 'desc', '--count', '1', '--last-id', flows[-1]['id'])
    query('workflows', '--order', 'desc')
    query('workflows', '--name', 'absent')
    query('workflows', 'none', code=1)
    query('workflows', 'foo', 'none', code=1)
    text = query('workflow', 'foo', 'job')
    expect('definition in task order', re.findall(r'^"(\+\w+)":$', text, re.M), ['+hello', '+loop'])
    for action, page in [('projects', projects), ('workflows', flows)]:
        expect('default JSON list', json.loads(go.cli(go.root, action, '-e', server.endpoint)), {action: page})
        args = ['foo'] if action == 'projects' else ['foo', 'job']
        single = next(row for row in page if row['name'] == args[-1] and
                      (action == 'projects' or row['project']['name'] == 'foo'))
        expect('default JSON lookup', json.loads(go.cli(go.root, action, '-e', server.endpoint, *args)), single)
    print('  PASS catalog text, filters, pages, lookup errors, ordered YAML and default JSON', flush=True)


def session_text(server, clients, action, *args):
    # Compare stdout only. Version banners and empty-list hints go to stderr.
    def read(build, *flags):
        command = [*build.command, action, '-e', server.endpoint, *args, *flags]
        return subprocess.run(command, env=build.env, cwd=build.root, stdin=subprocess.DEVNULL,
                              stdout=subprocess.PIPE, check=True, timeout=TIMEOUT).stdout

    java, go = clients
    reference = read(java)
    expect(f'{action} {args}', read(go, '--format', 'java'), reference)
    return reference.decode('utf-8')


def session_cases(server, clients):
    def show(*args):
        return session_text(server, clients, 'sessions', *args)

    expect('empty sessions', show(), 'Sessions:\n')
    root = server.digdag.root
    p = project(root, 'history', {
        'job.dig': 'timezone: America/Los_Angeles\n+check:\n  if>: ${bad}\n  _do: {fail>: failed}\n',
        'pause.dig': '+pause:\n  wait>: 2m\n  poll_interval: 1s\n',
    })
    push(server, p)
    original = finished(server, start(server, p, 'job', '-p', 'bad=true'), False)
    expect('failed session', '  status: error\n' in show('history', 'job'), True)
    retry = finished(server, start(server, p, 'job', '--retry', 'again', '-p', 'bad=false'))
    expect('retry in same session', retry['sessionId'], original['sessionId'])
    text = session_text(server, clients, 'session', original['sessionId'])
    for field in ('status: success', 'retry attempt name: again', 'session time: 2016-01-01 00:00:00 -0800'):
        expect(field, '  ' + field in text.splitlines(), True)
    paused = start(server, p, 'pause')
    expect('active session', '  status: running\n' in show('history', 'pause'), True)
    server.cli('kill', paused['id'])
    path = 'attempts/' + paused['id']
    stopped = wait_for('canceled attempt', lambda: server.api(path), lambda a: a['done'])
    expect('canceled', (stopped['cancelRequested'], stopped['success']), (True, False))
    text = show('history', '-s', '1')
    expect('canceled page', re.findall(r'^  status: (.*)$', text, re.M), ['error'])
    expect('canceled flag', '  kill requested: true\n' in text, True)
    text = show('history', '--last-id', paused['sessionId'], '--page-size', '1')
    expect('older page', re.findall(r'^  attempt id: (\d+)$', text, re.M), [retry['id']])
    text = show('-s', '1')  # Java ignores the page size on a global query.
    expect('page order', re.findall(r'^  attempt id: (\d+)$', text, re.M), [retry['id'], paused['id']])
    expect('default JSON', json.loads(clients[1].cli(clients[1].root, 'sessions', '-e', server.endpoint)),
           server.api('sessions'))
    print('  PASS session text, pages, named retry, error, cancellation, offsets and default JSON', flush=True)

    child = project(root, 'child_another', {'child_another_project.dig': source('require/child_another_project.dig')})
    push(server, child)
    info, = server.api('projects?name=' + child.name)['projects']
    if not re.fullmatch('[0-9]+', info['id']):
        raise ValueError('invalid child project ID')
    template = source('require/parent_another_project.dig')
    for index, selector in enumerate(('project_id: ' + info['id'], 'project_name: ' + child.name), 1):
        parent = project(root, 'parent_by_' + ('id' if index == 1 else 'name'),
                         {'parent_another_project.dig': template.replace('__CHILD_PROJECT__', selector)})
        push(server, parent)
        a = finished(server, start(server, parent, 'parent_another_project', when=f'2020-06-05 00:00:0{index}'))
        for directory, name in ((parent, 'parent_another_project'), (child, 'child_another_project')):
            text = show(directory.name, name, '-s', '1')
            expect('require success', '  status: success\n' in text, True)
            aid, = re.findall(r'^  attempt id: (\d+)$', text, re.M)
            latest = server.api('attempts/' + aid)
            expect('require identity', (latest['project']['name'], latest['workflow']['name'], latest['sessionTime']),
                   (directory.name, name, a['sessionTime']))
    print('  PASS cross-project require by ID and name, parent and child session status', flush=True)


def runtime_params(server):
    supplied = dict(project_id='-1', session_id='-2', attempt_id='-3', session_time='2010-02-02T11:22:33+00:00',
                    next_session_time='2010-03-03T11:22:33+00:00', last_session_time='2010-01-01T11:22:33+00:00',
                    session_uuid='012345', timezone='JST', task_name='tasktasktask', retry_attempt_name='retryretryretry')
    for flow in ('params1_no_sch', 'params2_sch'):
        out = server.digdag.root / (flow + '.out')
        definition = source('runtime_params/' + flow + '.dig').replace('__FILE__', str(out))
        folder = project(server.digdag.root, flow, {flow + '.dig': definition})
        push(server, folder)
        a = finished(server, start(server, folder, flow, '--retry', 'retry01', '--param',
                                   ','.join(f'{k}={v}' for k, v in supplied.items()), when=SESSION + ' 11:22:33'))
        expected = supplied.copy()
        if flow == 'params2_sch':
            expected.update(last_session_time='2016-01-01T00:00:00+00:00', next_session_time='2016-01-02T00:00:00+00:00')
        expect('stored attempt parameters', a['params'], expected)
        expect('retry identity', a['retryAttemptName'], 'retry01')
        expect('logical time', a['sessionTime'].replace('Z', '+00:00'), '2016-01-01T11:22:33+00:00')
        expected.update(project_id=a['project']['id'], session_id=a['sessionId'], attempt_id=a['id'],
                        session_time='2016-01-01T11:22:33+00:00', session_uuid=a['sessionUuid'], timezone='UTC',
                        task_name=f'+{flow}+t_task_name', retry_attempt_name='retry01')
        expect(flow + ' task values', out.read_text().splitlines(), [f'{k}: {v}' for k, v in expected.items()])
    print('  PASS server runtime values with and without a daily schedule', flush=True)


@contextlib.contextmanager
def receiver():
    received = []

    class Sink(http.server.BaseHTTPRequestHandler):
        def do_POST(self):
            received.append((self.path, self.rfile.read(int(self.headers['Content-Length']))))
            self.send_response(200)
            self.send_header('Content-Length', '0')
            self.end_headers()

    with http.server.HTTPServer((HOST, 0), Sink) as sink:
        thread = threading.Thread(target=sink.serve_forever, args=(0.05,), daemon=True)
        thread.start()
        try:
            yield sink.server_port, received
        finally:
            sink.shutdown()
            thread.join()


def sla_cases(build, host):
    with receiver() as (port, received):
        flags = ['-Xnotification.type=http', f'-Xnotification.http.url=http://{host}:{port}/notification']
        if host == 'localhost' and build.command[0] != 'java':
            text = build.cli(build.root, 'server', '--memory', '--bind', HOST, '--port', str(Server(build).port),
                             *flags, code=1)
            expect('notification host refusal', 'numeric loopback' in text, True)
            expect('no delivery', received, [])
            print('  PASS localhost refused by Go before serving (intentional difference)', flush=True)
            return
        with serving(build, ['--memory'], *flags) as (server, _, _):
            for mode in ('default', 'disabled'):
                clock = (datetime.now(timezone.utc) + timedelta(seconds=5)).strftime('%H:%M:%S')
                text = source(f'sla/time_alert_{mode}.dig').replace('${TIME}', clock)
                folder = project(build.root, 'sla_' + mode, {'sla-test-wf.dig': text})
                push(server, folder)
                a = finished(server, start(server, folder, 'sla-test-wf', when='now'))
                names = sorted(t['fullName'] for t in tasks(server, a) if t['state'] == 'success')
                expected = ['+sla-test-wf', '+sla-test-wf+sleep', '+sla-test-wf^sla']
                if mode == 'default':
                    expected.append('+sla-test-wf^sla^alert')
                expect('deadline fired before completion', names, expected)
                expect('notification count', len(received), 1)
                if mode == 'default':
                    path, raw = received[0]
                    event = json.loads(raw)
                    expect('notification route', path, '/notification')
                    expect('SLA notification', (event['message'], str(event['attempt_id']), event['project_name'],
                                                event['workflow_name'], event['session_uuid']),
                           ('SLA violation', a['id'], folder.name, 'sla-test-wf', a['sessionUuid']))
        expect('no late notification', len(received), 1)
        print(f'  PASS {host} SLA clock, default delivery and disabled silence', flush=True)


def example_files(pins):
    files = {}
    for name, expected in pins.items():
        data = (EXAMPLES / name).read_bytes()
        expect('review example before dispatch: ' + name, hashlib.sha256(data).hexdigest(), expected)
        files[name] = data.decode('utf-8')
    return files


def include_outputs(folder):
    return {p.name: p.read_text() for p in folder.glob('output.*')}


def check_include_text(label, text, ordered=False):
    # The operator trace includes the echo command even if it never ran.
    lines = text.splitlines()
    for line in INCLUDE_LINES:
        expect(label + ' ' + line, lines.count(line), 1)
    if ordered:
        # The two parallel echo tasks can appear in either order.
        positions = [lines.index(line) for line in INCLUDE_LINES]
        positions[4:6] = sorted(positions[4:6])
        expect(label + ' order', positions, sorted(positions))


def check_include_logs(label, folder):
    times = {}
    logs = []
    for path in folder.rglob('*'):
        if not path.is_file():
            continue
        data = path.read_bytes()
        text = (gzip.decompress(data) if data.startswith(b'\x1f\x8b') else data).decode('utf-8')
        logs.append(text)
        match = re.search(r'(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}\.\d+)', text)
        if match:
            name = path.name.split('@')[0].removeprefix('+include+')
            expect(label + ' duplicate task log ' + name, name in times, False)
            times[name] = datetime.strptime(match.group(1), '%Y-%m-%d %H:%M:%S.%f')
    check_include_text(label, '\n'.join(logs))
    for prev, following in zip(INCLUDE_STAGES, INCLUDE_STAGES[1:]):
        expect(label + ' before ' + following[0], max(times[t] for t in prev) <= min(times[t] for t in following), True)


def local_stores(build, state):
    stores = {}
    if build.command[0] == 'java':
        folder, = [p for p in state.iterdir() if p.is_dir()]
        for path in folder.glob('*.yml'):
            text = path.read_text()
            name, = re.findall(r'^fullName: "([^"]+)"$', text, re.M)
            block = re.search(r'^  storeParams:\n((?:    .*\n)*)', text, re.M)
            if block:
                stores[name] = {k: (int(v) if v.isdigit() else v.strip('"'))
                                for k, v in re.findall(r'^    ([^:]+): (.*)$', block.group(1), re.M)}
            elif re.search(r'^  storeParams: \{\}$', text, re.M):
                stores[name] = {}
    else:
        journal, = [p for p in state.rglob('*') if p.is_file()]
        for line in journal.read_text().splitlines():
            if line.startswith('result '):
                name, raw = line[7:].split('\t', 1)
                stores[name] = json.loads(raw).get('store_params', {})
    return {name: value for name, value in stores.items() if value}


def archive_members(server, project, revision):
    with contextlib.closing(http.client.HTTPConnection(HOST, server.port, timeout=5)) as conn:
        conn.request('GET', f'/api/projects/{project}/archive?revision={revision}&direct_download=false')
        reply = conn.getresponse()
        expect('archive status', reply.status, 200)
        body = reply.read()
    members = {}
    with tarfile.open(fileobj=io.BytesIO(body), mode='r:gz') as archive:
        for member in archive.getmembers():
            if member.isfile():
                members[member.name] = archive.extractfile(member).read()
    return members


def include_local(build):
    root = build.root / 'local'
    root.mkdir()
    folder = project(root, 'include', example_files(INCLUDE))
    logs = root / 'logs'
    text = build.cli(folder, 'run', 'include.dig', '-t', SESSION, '-o', str(root / 'state'),
                     '--task-log', str(logs), '-p', 'python=' + sys.executable, '--max-task-threads', '4')
    check_include_text('local cli', text, ordered=True)
    check_include_logs('local logs', logs)
    expect('local branch files', include_outputs(folder), INCLUDE_FILES)
    expect('local stored parameters', local_stores(build, root / 'state'), INCLUDE_STORES)
    files = example_files(INCLUDE)
    del files['conditions.dig']
    missing = project(root, 'missing', files)
    error = build.cli(missing, 'run', 'include.dig', '-t', SESSION, '-o', str(root / 'missing-state'),
                      '--task-log', str(root / 'missing-logs'), '-p', 'python=' + sys.executable, code=1)
    if 'conditions.dig' not in error:
        raise ValueError('missing include was not diagnosed: ' + error[-1000:])
    expect('missing include files', include_outputs(missing), {})
    expect('missing include sources only', sorted(str(p.relative_to(missing)) for p in missing.rglob('*') if p.is_file()),
           sorted(files))
    for directory in ('missing-state', 'missing-logs'):
        expect(directory, [p for p in (root / directory).rglob('*') if p.is_file()], [])
    print('  PASS local include files, stores, selection, order and missing include', flush=True)


def include_order(build):
    # Server tasks do not share a workspace, so finish order is forced on local run.
    stores = []
    for first in ('gzip', 'bzip2'):
        root = build.root / ('order-' + first)
        root.mkdir()
        files = {name: data for name, data in example_files(INCLUDE).items() if name.startswith('tasks/')}
        branches = ''
        for name, method in (('gzip', 'deflate'), ('bzip2', 'bzip2')):
            branches += f'''    +{name}:
      +gate:
        sh>: |
          n=0
          while [ {name} != {first} ] && [ ! -s order.out ]; do
            n=$((n+1)); [ "$n" -lt 400 ] || exit 1
            sleep 0.05
          done
      +run:
        py>: tasks.conditions.Algorithm.{method}
      +mark:
        sh>: echo {name} >> order.out
'''
        files['order.dig'] = f'''timezone: UTC
+algorithms:
  +try:
    _parallel: true
    +zlib:
      py>: tasks.conditions.Algorithm.zlib
{branches}  +decide:
    py>: tasks.conditions.Algorithm.decide_algorithm
+show:
  py>: tasks.conditions.show_algorithm
'''
        folder = project(root, 'order', files)
        text = build.cli(folder, 'run', 'order.dig', '-t', SESSION, '-o', str(root / 'state'),
                         '-p', 'python=' + sys.executable, '--max-task-threads', '4')
        other = 'bzip2' if first == 'gzip' else 'gzip'
        expect(first + ' finish order', (folder / 'order.out').read_text().splitlines(), [first, other])
        expect(first + ' branch files', include_outputs(folder), INCLUDE_FILES)
        expect(first + ' printed selection', 'using file: output.bz2' in text, True)
        stores.append(local_stores(build, root / 'state'))
    expect('forced orders keep the same merge', stores[0], stores[1])
    expect('forced merge selection', stores[0]['+order+algorithms+decide'], {'best_path': 'output.bz2'})
    print('  PASS opposite finish orders keep graph-order path_deflate merge', flush=True)


def include_server(build):
    logs = build.root / 'logs'
    with serving(build, ['--memory'], '-Xlog-server.type=local',
                 f'-Xlog-server.local.path={logs}') as (server, _, _):
        files = example_files(INCLUDE)
        missing = project(build.root, 'missing', {name: data for name, data in files.items() if name != 'conditions.dig'})
        error = push(server, missing, code=1)
        if 'conditions.dig' not in error:
            raise ValueError('missing include was not diagnosed at push: ' + error[-1000:])
        expect('no rejected include project', server.api('projects?name=missing')['projects'], [])
        expect('no attempts after rejected include', server.api('attempts?include_retried=true')['attempts'], [])
        folder = project(build.root, 'include', files)
        push(server, folder)
        info, = server.api('projects?name=include')['projects']
        members = archive_members(server, info['id'], 'one')
        expect('archive paths and bytes', members, {name: data.encode('utf-8') for name, data in files.items()})
        workflows = sorted(w['name'] for w in server.api('workflows')['workflows'] if w['project']['name'] == 'include')
        expect('published include workflows', workflows, ['basic', 'conditions', 'include'])
        attempt = finished(server, start(server, folder, 'include', '-p', 'python=' + sys.executable))
        expect('attempt python', attempt['params'].get('python'), sys.executable)
        complete = tasks(server, attempt)
        rows = {t['fullName']: t for t in complete}
        groups = ('basic', 'basic+any_task_name_here', 'basic+parallel_task_foo',
                  'conditions', 'conditions+algorithms', 'conditions+algorithms+try')
        names = list(groups) + [name for stage in INCLUDE_STAGES for name in stage]
        expect('terminal include tasks', sorted(t['fullName'] for t in complete),
               sorted(['+include'] + ['+include+' + name for name in names]))
        expect('all include tasks succeeded', {t['state'] for t in complete}, {'success'})
        for chain in (('basic', 'conditions'),
                      ('basic+my_task_1', 'basic+my_task_2', 'basic+any_task_name_here', 'basic+parallel_task_foo', 'basic+abc'),
                      INCLUDE_STAGES[2] + INCLUDE_STAGES[3],
                      ('conditions+algorithms', 'conditions+show'),
                      ('conditions+algorithms+try', 'conditions+algorithms+decide')):
            for prev, name in zip(chain, chain[1:]):
                expect(name + ' upstream', rows['+include+' + name]['upstreams'], [rows['+include+' + prev]['id']])
        for stage in INCLUDE_STAGES:
            if len(stage) > 1:
                for name in stage:
                    expect(name + ' parallel', rows['+include+' + name]['upstreams'], [])
        expect('server stored parameters',
               {name: row['storeParams'] for name, row in rows.items() if row['storeParams']}, INCLUDE_STORES)
        check_include_text('server cli logs', server.cli('log', attempt['id']))
        check_include_logs('server logs', logs)
        expect('server project has no task files', include_outputs(folder), {})
        expect('server sources unchanged',
               {str(p.relative_to(folder)): p.read_text() for p in folder.rglob('*') if p.is_file()}, files)
    print('  PASS server include archive, tasks, stores, logs and missing publication', flush=True)


def include_cases(build):
    include_local(build)
    include_order(build)
    include_server(build)


def task_graph(rows):
    names = {row['id']: row['fullName'] for row in rows}
    return [(row['fullName'], names[row['parentId']] if row.get('parentId') is not None else None,
             [names[i] for i in row['upstreams']]) for row in rows]


def generated_project(root):
    # The independent task distinguishes --resume from --resume-from. Its
    # effects have no ordering constraint relative to the generated tasks.
    return project(root, 'generated', {
        'generated.dig': """timezone: UTC
_parallel: true
+other:
  sh>: echo "$seed" >> "$outdir/other"
+branch:
  if>: true
  _do:
    +save:
      py>: jobs.save
    +gate:
      sh>: echo gate=$seed/$carried >> "$outdir/trace"; test -f "$outdir/ready"
  _check:
    sh>: echo check=$seed/$carried >> "$outdir/trace"
+after:
  _after: [+other, +branch]
  sh>: echo after=$seed/$carried >> "$outdir/trace"
""",
        'jobs.py': """import digdag
from pathlib import Path

def save(outdir, seed):
    with (Path(outdir) / 'trace').open('a') as f:
        print('save=' + seed, file=f)
    digdag.env.store(carried=seed)
""",
    })


def generated_local(build, rerun):
    folder = generated_project(build.root)
    out = build.root / 'effects'
    out.mkdir()
    args = ['run', 'generated.dig', '-t', SESSION, '-o', 'state', '-p', f'outdir={out}',
            '-p', 'python=' + sys.executable]
    build.cli(folder, *args, '-p', 'seed=old', code=1)
    trace = ['save=old', 'gate=old/old']
    expect('failed writes', (out / 'trace').read_text().splitlines(), trace)
    expect('independent write', (out / 'other').read_text().splitlines(), ['old'])

    (out / 'ready').touch()
    flags = ['--rerun'] if rerun else []
    build.cli(folder, *args, '-p', 'seed=new', *flags)
    name = 'rerun' if rerun else 'resume'
    value = 'new' if rerun else 'old'
    if rerun:
        trace.append('save=new')
    trace.extend(f'{task}=new/{value}' for task in ('gate', 'check', 'after'))
    expect(name + ' writes', (out / 'trace').read_text().splitlines(), trace)
    expect(name + ' independent writes', (out / 'other').read_text().splitlines(), ['old', 'new'] if rerun else ['old'])
    print(f'  PASS generated local {name}, stored value, check and downstream effects', flush=True)


def generated_failure(server):
    root = server.digdag.root
    folder = generated_project(root)
    push(server, folder)
    out = root / 'retry-effects'
    out.mkdir()
    original = server.attempt(folder.name, {'success': False, 'args': ['-p', 'seed=old', '-p',
                                                                       'python=' + sys.executable]}, out, None)
    return original, tasks(server, original), out


def generated_retry(server, original, source_rows, out):
    path = 'attempts/' + original['id']
    expect('source attempt before retry', server.api(path), original)
    expect('source tasks before retry', tasks(server, original), source_rows)
    flow = '+generated'
    other, branch = flow + '+other', flow + '+branch'
    sub = branch + '^sub'
    graph = [(flow, None, []), (other, flow, []), (branch, flow, []), (flow + '+after', flow, [other, branch]),
             (sub, branch, []), (sub + '+save', sub, []), (sub + '+gate', sub, [sub + '+save']),
             (branch + '^check', branch, [sub])]
    expect('failure graph', task_graph(source_rows), graph + [(flow + '^failure-alert', flow, [])])
    expect('failed gate', [r['state'] for r in source_rows],
           ['group_error', 'success', 'group_error', 'blocked', 'group_error', 'success', 'error', 'blocked', 'success'])
    expect('original store', source_rows[5]['storeParams'], {'carried': 'old'})
    trace, independent = ['save=old', 'gate=old/old'], ['old']
    expect('failed writes', (out / 'trace').read_text().splitlines(), trace)
    expect('independent write', (out / 'other').read_text().splitlines(), independent)
    (out / 'ready').touch()
    ids = [original['id']]
    for name, flags in [('resume', ['--resume']), ('from', ['--resume-from', '+branch^sub+gate']), ('all', ['--all'])]:
        case = dict(name=name, success=True, args=['--keep-revision', *flags, '-p', 'seed=new'])
        attempt = server.attempt(original['workflow']['name'], case, out, original)
        ids.append(attempt['id'])
        expect(name + ' session UUID', attempt['sessionUuid'], original['sessionUuid'])
        expect(name + ' pinned workflow', attempt['workflow'], original['workflow'])
        rows = tasks(server, attempt)
        expect(name + ' graph', task_graph(rows), graph)
        expect(name + ' states', {r['state'] for r in rows}, {'success'})
        value = 'new' if name == 'all' else 'old'
        expect(name + ' store', rows[5]['storeParams'], {'carried': value})
        if name == 'all':
            trace.append('save=new')
        if name != 'resume':
            independent.append('new')
        trace.extend(f'{task}=new/{value}' for task in ('gate', 'check', 'after'))
        expect(name + ' writes', (out / 'trace').read_text().splitlines(), trace)
        expect(name + ' independent writes', (out / 'other').read_text().splitlines(), independent)
    expect('attempt history', [a['id'] for a in server.api(path + '/retries')['attempts']], ids)
    expect('original failure retained', server.api(path), original)
    expect('original tasks retained', tasks(server, original), source_rows)
    print('  PASS generated retry scopes, stored values, check, downstream effects and history', flush=True)


def params_example(build):
    files = example_files(PARAMS)
    local = project(build.root, 'local', files)
    python = 'python=' + sys.executable
    stamp = SESSION + 'T00:00:00+00:00'
    carried = 'show_export: table = carried information'
    expected = [
        'workflow is running for ' + stamp,
        'simple: data = local data',
        'simple: number = local number',
        "export_params_step1: mysql = {'user': 'exported'}",
        "export_params_step2: mysql = {'user': 'exported'}",
        'export_params_step2: table = local table',
        "export_overwrite: mysql = {'user': 'overwrite'}",
        "export_params_step3: mysql = {'user': 'exported'}",
        carried, carried,
    ]

    def output(text):
        # The sh> trace contains the command, not proof of its output.
        return [line for line in text.splitlines()
                if line.startswith(('workflow is running for ', 'simple:', 'export_', 'show_export:'))]

    text = build.cli(local, 'run', 'params.dig', '-t', SESSION, '-o', str(build.root / 'state'), '-p', python)
    expect('local params output in order', output(text), expected)

    # Publish a fresh copy, not Python caches or state left by the local run.
    folder = project(build.root, 'carried', files)
    with serving(build, ['--memory'], '-Xlog-server.type=local',
                 f'-Xlog-server.local.path={build.root}/logs') as (server, _, _):
        push(server, folder)
        folder.rename(build.root / 'moved')
        info, = server.api('projects?name=carried')['projects']
        expect('params archive', archive_members(server, info['id'], 'one'),
               {name: data.encode('utf-8') for name, data in files.items()})
        attempt = finished(server, start(server, folder, 'params', '-p', python))
        expect('params session', attempt['sessionTime'], stamp)
        rows = tasks(server, attempt)
        group = '+params+export_params_1'
        nested = group + '+export_overwrite'
        second = '+params+export_params_2'
        producer = second + '+set_export_and_call_child'
        call = producer + '^sub+subtask0'
        child = call + '^sub'
        readers = [child + '+export_params_dependent' + n for n in ('1', '2')]
        expect('params graph', task_graph(rows), [
            ('+params', None, []),
            ('+params+builtin', '+params', []),
            ('+params+simple', '+params', ['+params+builtin']),
            (group, '+params', ['+params+simple']),
            (group + '+step1', group, []),
            (group + '+step2', group, [group + '+step1']),
            (nested, group, [group + '+step2']),
            (nested + '+nested', nested, []),
            (group + '+step3', group, [nested]),
            (second, '+params', [group]),
            (producer, second, []),
            (producer + '^sub', producer, []),
            (call, producer + '^sub', []),
            (child, call, []),
            (readers[0], child, []),
            (readers[1], child, [readers[0]]),
        ])
        expect('params task states', {row['state'] for row in rows}, {'success'})
        expect('scoped exports', {r['fullName']: r['exportParams'] for r in rows if r['exportParams']}, {
            group: {'mysql': {'user': 'exported'}},
            nested: {'mysql': {'user': 'overwrite'}},
            producer: {'table': 'carried information'},
        })
        expect('exports are not stores', [r['storeParams'] for r in rows if r['storeParams']], [])
        # The server can return log files in a different order. Check both
        # readers individually: two identical lines from one would not suffice.
        expect('params logs', sorted(output(server.cli('log', attempt['id']))), sorted(expected))
        for reader in readers:
            expect(reader, output(server.cli('log', attempt['id'], reader)), [carried])
    print('  PASS params local output, published archive, scoped exports and generated call graph', flush=True)


def ordered_tasks(build):
    # Same graph, once as plain mappings and once with replacement at both
    # levels. Recursively merging +x would retain fail> alongside sh>.
    plain = """+head: {sh>: 'echo new >> ${dest}'}
+group:
  +x: {sh>: 'echo x >> ${dest}'}
  +y: {sh>: 'echo y >> ${dest}'}
  +z: {sh>: 'echo z >> ${dest}'}
+empty: {}
"""
    ordered = """+head:
  - sh>: echo old >> ${dest}
  - sh>: echo new >> ${dest}
+group:
  - +x: {fail>: replaced}
    +y: {sh>: 'echo y >> ${dest}'}
  - +x:
      - sh>: echo x >> ${dest}
  - +z: {sh>: 'echo z >> ${dest}'}
+empty: []
"""
    folder = project(build.root, 'arrays', {'plain.dig': plain, 'ordered.dig': ordered})
    expected = ['new', 'x', 'y', 'z']
    listing = build.cli(folder, 'check')
    for name in ('plain', 'ordered'):
        if name + ' (7 tasks)' not in listing:
            raise ValueError('wrong check graph: ' + listing)
        dest = build.root / ('local-' + name)
        build.cli(folder, 'run', name, '--session', SESSION, '--no-save', '-p', 'dest=' + str(dest))
        expect(name + ' local writes', dest.read_text().splitlines(), expected)

    with serving(build, ['--memory']) as (server, _, _):
        push(server, folder)
        published = server.api('workflows')['workflows']
        dest = build.root / 'rejected'
        java = build.command[0] == 'java'
        for revision, body, diagnostic in (
                ('mixed', '[{sh>: true}, 5]', 'Expected object' if java else 'expected a mapping'),
                ('operators', '[{sh>: true}, {echo>: bad}]', 'more than one operator'),
                ('duplicate', '[{sh>: true, sh>: false}]', 'Duplicated keys')):
            (folder / 'ordered.dig').write_text("+first: {sh>: 'touch ${dest}'}\n+bad: " + body + '\n')
            for args in [('check',), ('run', 'ordered', '--session', SESSION, '--no-save', '-p', 'dest=' + str(dest))]:
                text = build.cli(folder, *args, code=1)
                if diagnostic not in text:
                    raise ValueError(f'{revision} {args[0]}: wrong rejection: {text[-1000:]}')
            error = server.cli('push', folder.name, '--project', str(folder), '-r', revision, code=1)
            reason = 'HTTP 500' if java and revision == 'mixed' else diagnostic
            if reason not in error or (not java and revision == 'mixed' and 'HTTP 400' not in error):
                raise ValueError(f'{revision} push: wrong rejection: {error[-1000:]}')
            expect(revision + ' no effects', dest.exists(), False)
            expect(revision + ' unchanged workflows', server.api('workflows')['workflows'], published)
            expect(revision + ' no attempts', server.api('attempts')['attempts'], [])

        # Start the last good revision, not a re-upload of the original files.
        for name in ('plain', 'ordered'):
            dest = build.root / ('server-' + name)
            attempt = finished(server, start(server, folder, name, '-p', 'dest=' + str(dest)))
            rows = tasks(server, attempt)
            names = {row['id']: row['fullName'] for row in rows}
            graph = [(r['fullName'], [names[k] for k in r['upstreams']], r['state']) for r in rows]
            edges = [('', None), ('+head', None), ('+group', '+head'), ('+group+x', None),
                     ('+group+y', '+group+x'), ('+group+z', '+group+y'), ('+empty', '+group')]
            root = '+' + name
            expect(name + ' graph', graph, [(root + task, [root + prev] if prev else [], 'success')
                                            for task, prev in edges])
            expect(name + ' server writes', dest.read_text().splitlines(), expected)
    print('  PASS ordered task mappings, local and published graphs, rejection and retained revision', flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('jar', type=Path)
    parser.add_argument('native', type=Path)
    cases = ('local', 'publication', 'sessions', 'runtime', 'sla', 'shutdown', 'catalog', 'include', 'arrays',
             'params', 'generated-local', 'generated-retry', 'generated-restart')
    parser.add_argument('--case', choices=cases, action='append')
    args = parser.parse_args()
    java, go = args.jar.resolve(strict=True), args.native.resolve(strict=True)
    if java.suffix != '.jar' or go.suffix == '.jar' or java.samefile(go):
        parser.error('expected a Java reference jar and a distinct Go executable')
    selected = set(args.case or cases)
    for binary in (java, go):
        print(f'{binary} | UTC | prepared projects', flush=True)
        # These fixtures interpolate private output paths into shell commands.
        with tempfile.TemporaryDirectory(prefix='digdag-prepared-', dir='/tmp') as tmp:
            def runtime(label, executable=binary):
                root = Path(tmp) / label
                root.mkdir()
                return Digdag(executable, root)

            if 'shutdown' in selected:
                shutdown_case(runtime('shutdown'))
            if 'catalog' in selected:
                with serving(runtime('catalog'), ['--memory']) as (server, _, _):
                    clients = (runtime('java-catalog', java), runtime('go-catalog', go))
                    for client in clients:
                        client.env['TZ'] = 'Asia/Taipei'
                    catalog_cases(server, clients)
            if 'local' in selected:
                local_cases(runtime('local'))
            if 'generated-local' in selected:
                generated_local(runtime('generated-resume'), rerun=False)
                generated_local(runtime('generated-rerun'), rerun=True)
            if selected.intersection(('publication', 'sessions', 'runtime', 'generated-retry')):
                build = runtime('server')
                with serving(build, ['--memory'], '-Xlog-server.type=local',
                             f'-Xlog-server.local.path={build.root}/logs') as (server, _, _):
                    if 'sessions' in selected:
                        clients = (runtime('java', java), runtime('go', go))
                        for client in clients:
                            client.env['TZ'] = 'Asia/Taipei'
                        session_cases(server, clients)
                    if 'publication' in selected:
                        publication(server)
                    if 'runtime' in selected:
                        runtime_params(server)
                    if 'generated-retry' in selected:
                        generated_retry(server, *generated_failure(server))
            if 'generated-restart' in selected:
                build = runtime('generated-restart')
                storage = ['--database', str(build.root / 'history')]
                with serving(build, storage) as (server, _, _):
                    failure = generated_failure(server)
                with serving(build, storage) as (server, _, _):
                    generated_retry(server, *failure)
                print('  PASS generated retries after a clean --database restart', flush=True)
            if 'sla' in selected:
                for host in ('localhost', HOST):
                    sla_cases(runtime('clock-' + host), host)
            if 'include' in selected:
                include_cases(runtime('include'))
            if 'arrays' in selected:
                ordered_tasks(runtime('arrays'))
            if 'params' in selected:
                params_example(runtime('params'))


if __name__ == '__main__':
    try:
        main()
    except (OSError, ValueError, KeyError, RuntimeError, http.client.HTTPException, subprocess.SubprocessError) as error:
        sys.exit(f'FAIL: {error}')
