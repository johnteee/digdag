"""Run reviewed, materialized Java acceptance projects, not raw inventory directories."""

import argparse
import contextlib
from datetime import datetime, timedelta, timezone
import hashlib
import http.client
import http.server
import json
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import threading
import time

from recovery import finished, serving, tasks, wait_for
from run import Digdag, FIXTURES, HOST, SESSION, TIMEOUT, Server, expect, outputs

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


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('jar', type=Path)
    parser.add_argument('native', type=Path)
    cases = ('local', 'publication', 'sessions', 'runtime', 'sla', 'shutdown', 'catalog')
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
            if selected.intersection(('publication', 'sessions', 'runtime')):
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
            if 'sla' in selected:
                for host in ('localhost', HOST):
                    sla_cases(runtime('clock-' + host), host)


if __name__ == '__main__':
    try:
        main()
    except (OSError, ValueError, KeyError, RuntimeError, http.client.HTTPException, subprocess.SubprocessError) as error:
        sys.exit(f'FAIL: {error}')
