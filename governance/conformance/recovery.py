"""Check persistent Digdag servers in fresh stores; never attach to a running site."""

import argparse
import contextlib
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta
import http.client
import http.server
import json
import os
from pathlib import Path
import signal
import socket
import statistics
import subprocess
import sys
import tempfile
import threading
import time

from run import Digdag, HOST, SESSION, TIMEOUT, Server, expect, stop


@contextlib.contextmanager
def postgres(root, bin_dir):
    # A private cluster, not a DSN or a database selected by ambient PG* variables.
    env = dict(HOME=str(root), PATH=os.environ['PATH'], LC_ALL='C')
    data = root / 'data'
    password = os.urandom(24).hex()
    pwfile = root / 'password'
    pwfile.write_text(password + '\n')
    with socket.socket() as sock:
        sock.bind((HOST, 0))
        port = str(sock.getsockname()[1])

    def run(program, *args):
        return subprocess.check_output([bin_dir / program, *args], env=env, cwd=root,
                                       stdin=subprocess.DEVNULL, text=True, timeout=TIMEOUT)

    run('initdb', '-D', data, '-U', 'fixture', '--pwfile', pwfile, '--auth=scram-sha-256',
        '--encoding=UTF8', '--locale=C')
    config = root / 'server.properties'
    config.write_text(f'database.type=postgresql\ndatabase.host={HOST}\ndatabase.port={port}\n'
                      f'database.user=fixture\ndatabase.database=postgres\ndatabase.password={password}\n')
    pgpass = root / '.pgpass'
    pgpass.write_text(f'{HOST}:{port}:postgres:fixture:{password}\n')
    pgpass.chmod(0o600)
    env['PGPASSFILE'] = str(pgpass)

    def footprint():
        result = run('psql', '-XAtw', '-h', HOST, '-p', port, '-U', 'fixture', '-d', 'postgres', '-c',
                     "SELECT pg_total_relation_size('digdag_go.head') + pg_total_relation_size('digdag_go.journal'),"
                     " position FROM digdag_go.head")
        return tuple(map(int, result.strip().split('|')))

    try:
        run('pg_ctl', 'start', '-w', '-t', '15', '-D', data, '-l', root / 'postgres.log', '-o',
            f"-h {HOST} -p {port} -c unix_socket_directories='' -c shared_buffers=12MB -c max_connections=12")
        yield ['-c', str(config)], footprint
    finally:
        if (data / 'postmaster.pid').exists():
            run('pg_ctl', 'stop', '-w', '-t', '15', '-D', data, '-m', 'fast')


@contextlib.contextmanager
def serving(build, storage, *flags, workers=8, command='server'):
    server = Server(build)  # New port and identity token for each incarnation.
    args = [command, *storage, '--bind', HOST, '--port', str(server.port),
            '-H', 'X-Conformance=' + server.token, '--max-task-threads', str(workers), *flags]
    with (build.root / 'server.log').open('w') as log:
        start = time.monotonic()
        process = build.launch(build.root, args, log)
        try:
            while process.poll() is None and time.monotonic() - start < TIMEOUT:
                try:
                    version = server.api('version')['version']
                    break
                except ConnectionRefusedError:
                    time.sleep(0.01)
            else:
                raise RuntimeError(f'server not ready (exit {process.poll()})')
            ready_ms = round((time.monotonic() - start) * 1000, 1)
            expect('server version', version, '0.10.6-SNAPSHOT' if build.command[0] == 'java' else '0.10.6-go')
            yield server, process, ready_ms
            if process.returncode is None:
                if process.poll() is not None:
                    raise RuntimeError(f'unexpected server exit: {process.returncode}')
                process.terminate()
                status = process.wait(timeout=TIMEOUT)
                if status != 0 and not (build.command[0] == 'java' and status in (-signal.SIGTERM, 143)):
                    raise RuntimeError(f'unexpected shutdown: {status}')
        finally:
            stop(process)


def wait_for(label, read, ready, *, timeout=TIMEOUT, interval=0.02):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        value = read()
        if ready(value):
            return value
        time.sleep(interval)
    raise TimeoutError(label)


def tasks(server, attempt):
    return server.api(f"attempts/{attempt['id']}/tasks")['tasks']


def identity(row):
    return tuple(row[k] for k in ('id', 'sessionId', 'sessionUuid', 'sessionTime', 'workflow', 'retryAttemptName'))


def finished(server, attempt, success=True):
    path = 'attempts/' + attempt['id']
    row = wait_for(path, lambda: server.api(path), lambda a: a['done'] is True)
    expect(path, identity(row), identity(attempt))
    expect(path + ' success', row['success'], success)
    expect(path + ' status', row['status'], 'success' if success else 'error')
    return row


def submit(server, workflow, label, when=SESSION + 'T00:00:00Z', **extra):
    body = dict(workflowId=workflow, sessionTime=when, params={'label': label}, **extra)
    row = server.api('attempts', body)
    expect('logical time', row['sessionTime'].replace('Z', '+00:00'), when.replace('Z', '+00:00'))
    expect('workflow', row['workflow']['id'], workflow)
    expect('parameter', row['params']['label'], label)
    expect('retry name', row['retryAttemptName'], extra.get('retryAttemptName'))
    if not all(row[k] for k in ('id', 'sessionId', 'sessionUuid')):
        raise ValueError('missing attempt or session identity')
    return row


def check_history(server, expected):
    # Include retries and read through the empty page. The latest 100 successes
    # cannot establish that older submissions finished, or even survived.
    ids = iter(sorted(expected, key=int, reverse=True))
    cursor = ''
    while True:
        rows = server.api('attempts?include_retried=true&page_size=100' + cursor)['attempts']
        if not rows:
            expect('missing attempt', next(ids, None), None)
            return
        for row in rows:
            aid = row['id']
            expect('attempt order', aid, next(ids, None))
            expect('stored attempt ' + aid, row, expected[aid])
        cursor = '&last_id=' + rows[-1]['id']


def record(expected, row):
    if row['id'] in expected:
        raise ValueError('reused attempt id')
    expected[row['id']] = row


def persistent(build, storage, project, trace):
    with serving(build, storage, '--disable-executor-loop') as (server, _, _):
        server.cli('push', 'probe', '--project', str(project), '-r', 'one',
                   '--schedule-from', '2291-02-06 10:00:00 +0000')
        project.rename(build.root / 'unused')
        flows = {row['name']: row['id'] for row in server.api('workflows')['workflows']}
        timer, = server.api('schedules')['schedules']
        server.cli('disable', timer['id'])
        timer, = server.api('schedules')['schedules']
        expect('disabled', bool(timer['disabledAt']), True)
        expect('next period', timer['nextScheduleTime'].replace('Z', '+00:00'), '2291-02-06T00:00:00+00:00')
        expect('next run', timer['nextRunTime'].replace('Z', '+00:00'), '2291-02-06T10:00:00+00:00')
        held = submit(server, flows['probe'], 'original')
        root, child = tasks(server, held)
        expect('held task', (child['fullName'], child['state'], trace.exists()), ('+probe+write', 'blocked', False))
    expected = {}
    with serving(build, storage) as (server, _, _):
        record(expected, finished(server, held))
        done = tasks(server, held)
        expect('restored task ids', [r['id'] for r in done], [root['id'], child['id']])
        expect('restored task state', done[1]['state'], 'success')
        server.conflict(held)
        retry = submit(server, flows['probe'], 'again', retryAttemptName='again')
        expect('same session', identity(retry)[1:4], identity(held)[1:4])
        record(expected, finished(server, retry))
        check_history(server, expected)
    with serving(build, storage) as (server, _, _):
        server.conflict(retry)
        expect('tasks after second restart', tasks(server, held), done)
        expect('disabled schedule', server.api('schedules')['schedules'], [timer])
        expect('latest attempt', server.api('sessions/' + held['sessionId'])['lastAttempt']['id'], retry['id'])
        check_history(server, expected)
        expect('archived script effects', trace.read_text(), 'original\nagain\n')
    print('PASS held submission, stored script, retry, conflicts, task ids and disabled schedule across two restarts', flush=True)
    return flows, expected


def rss_kib(process):
    return int(subprocess.check_output(['ps', '-o', 'rss=', '-p', str(process.pid)], timeout=5))


def load(server, workflow, expected, start, end, pause):
    def send(i):
        when = datetime.fromisoformat(SESSION) + timedelta(minutes=i)
        return submit(server, workflow, str(i), when.isoformat() + 'Z')

    sessions = {a['sessionId'] for a in expected.values()}
    uuids = {a['sessionUuid'] for a in expected.values()}
    with ThreadPoolExecutor(max_workers=8) as pool:
        for offset in range(start, end, 32):
            if offset > start and pause:
                time.sleep(pause)
            batch = list(pool.map(send, range(offset, min(offset + 32, end))))
            page = f'attempts?include_retried=true&page_size={len(batch)}'
            rows = wait_for(f'completion at {offset}', lambda: server.api(page)['attempts'],
                            lambda rows: len(rows) == len(batch) and all(a['done'] is True for a in rows))
            for row, ack in zip(rows, sorted(batch, key=lambda a: int(a['id']), reverse=True)):
                expect('completed identity', identity(row), identity(ack))
                expect('completed params', row['params'], ack['params'])
                expect('completed outcome', (row['success'], row['status']), (True, 'success'))
                if row['sessionId'] in sessions or row['sessionUuid'] in uuids:
                    raise ValueError('different periods reused a session')
                sessions.add(row['sessionId'])
                uuids.add(row['sessionUuid'])
                record(expected, row)


def growth(build, storage, footprint, workflow, expected, checkpoints, pause):
    count = 0
    _, position = footprint()
    for target in checkpoints:
        with serving(build, storage, '--disable-scheduler') as (server, process, _):
            start = time.monotonic()
            load(server, workflow, expected, count, target, pause)
            elapsed = time.monotonic() - start
            expect('history count', len(expected), target + 2)
            check_history(server, expected)
            sample = expected[max(expected, key=int)]
            snapshot = tasks(server, sample)
            expect('load tasks', [(r['fullName'], r['state']) for r in snapshot[1:]],
                   [('+load+a', 'success'), ('+load+b', 'success')])
            times = []
            for _ in range(5):
                then = time.monotonic()
                page = server.api('attempts?page_size=100')['attempts']
                times.append((time.monotonic() - then) * 1000)
                expect('latest sessions', len(page), min(target + 1, 100))
                expect('latest attempt', page[0], sample)
            before = rss_kib(process)
        stored, end = footprint()
        if end <= position:
            raise ValueError('completed work did not advance history')
        with serving(build, storage, '--disable-scheduler') as (server, process, ready):
            after = rss_kib(process)
            check_history(server, expected)
            expect('replayed load tasks', tasks(server, sample), snapshot)
            server.conflict(sample)
        # PostgreSQL relation size can change under vacuum. Compare the committed
        # position, not allocated space, to detect writes on an idle replay.
        _, position = footprint()
        expect('no new history on clean restart and conflict', position, end)
        print(json.dumps(dict(completed=target, total_attempts=len(expected), batch=target-count,
                              elapsed_s=round(elapsed, 3), history_bytes=stored, ready_ms=ready,
                              rss_kib=before, restart_rss_kib=after, list_ms=round(statistics.median(times), 2))), flush=True)
        count = target


@contextlib.contextmanager
def receiver():
    received = threading.Event()
    release = threading.Event()
    effects = []

    class Sink(http.server.BaseHTTPRequestHandler):
        def do_POST(self):
            effects.append(self.rfile.read(int(self.headers['Content-Length'])))
            received.set()
            if len(effects) == 1:
                if not release.wait(TIMEOUT):
                    effects.append(b'barrier timed out')
                return  # The original sender is dead. Never acknowledge its POST.
            self.send_response(200)
            self.send_header('Content-Length', '0')
            self.end_headers()

    with http.server.HTTPServer((HOST, 0), Sink) as httpd:
        thread = threading.Thread(target=httpd.serve_forever, args=(0.05,), daemon=True)
        thread.start()
        try:
            yield f'http://{HOST}:{httpd.server_port}/effect', received, release, effects
        finally:
            release.set()
            httpd.shutdown()
            thread.join()


def crash(build, storage, flows, expected, trace, barrier):
    received, release, effects = barrier
    java = build.command[0] == 'java'
    if java:
        # Flush H2 commits before killing the JVM; shorten lease expiry, not task retries.
        storage = [*storage, '-X', 'database.opts.WRITE_DELAY=0', '-X', 'agent.lock-retention-time=8',
                   '-X', 'agent.heartbeat-interval=2', '-X', 'database.queue.expireLockInterval=1']
    with serving(build, storage, workers=1) as (server, process, _):
        lost = submit(server, flows['send'], 'sent')
        if not received.wait(TIMEOUT):
            raise TimeoutError('POST never arrived')
        queued = submit(server, flows['probe'], 'queued', '2016-01-02T00:00:00Z')
        waiting = wait_for('queued task', lambda: tasks(server, queued)[1], lambda t: t['state'] == 'running')
        sending = tasks(server, lost)[1]
        expect('in flight', sending['state'], 'running')
        expect('only the POST obtained the worker', trace.read_text(), 'original\nagain\n')
        expect('received body', effects, [b'sent'])
        process.kill()
        expect('abrupt server exit', process.wait(timeout=TIMEOUT), -signal.SIGKILL)
        release.set()
    for restart in range(2):
        with serving(build, storage, workers=1) as (server, _, _):
            delivery = finished(server, lost, java)
            resumed = finished(server, queued)
            if restart == 0:
                record(expected, delivery)
                record(expected, resumed)
            _, send, after = tasks(server, lost)
            expect('same delivery task', send['id'], sending['id'])
            ran = tasks(server, queued)[1]
            expect('recovered queued task', (ran['id'], ran['state']), (waiting['id'], 'success'))
            if java:
                expect('lease redelivery', effects, [b'sent', b'sent'])
                expect('completed after redelivery', (send['state'], after['state']), ('success', 'success'))
            else:
                expect('no repeated POST', effects, [b'sent'])
                expect('unacknowledged delivery', (send['state'], send['error']['code'], after['state']),
                       ('error', 'OUTCOME_UNKNOWN', 'blocked'))
                for mode in ({'mode': 'failed'}, {'mode': 'from', 'from': '+after'}):
                    body = dict(workflowId=flows['send'], params=lost['params'], sessionTime=lost['sessionTime'],
                                retryAttemptName='unsafe', resume=dict(attemptId=lost['id'], **mode))
                    error = server.api('attempts', body, status=400)
                    expect('resume rejected for unknown outcome', 'outcome unknown' in error['message'], True)
            check_history(server, expected)
            expect('external effects', trace.read_text(), 'original\nagain\nqueued\n')
            downstream = build.root / 'after'
            expect('downstream effects', downstream.read_text() if downstream.exists() else '', 'after\n' if java else '')
    outcome = 'Java lease redelivery' if java else 'Go OUTCOME_UNKNOWN and both resume refusals'
    print(f'PASS SIGKILL after POST, queued work, {outcome} and second replay', flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('binary', type=Path, help='Java reference .jar or Go executable')
    store = parser.add_mutually_exclusive_group()
    store.add_argument('--pg-bin', type=Path, help='Go only: initdb, pg_ctl and psql directory')
    store.add_argument('--sqlite', action='store_true', help='Go only: use a fresh SQLite directory')
    parser.add_argument('--checkpoints', type=int, nargs='+', help='Go only: cumulative completed load attempts')
    parser.add_argument('--pause', type=int, default=0, help='Go only: seconds between bursts of 32 submissions')
    args = parser.parse_args()
    binary = args.binary.resolve(strict=True)
    java = binary.suffix == '.jar'
    if java and (args.pg_bin or args.sqlite or args.checkpoints or args.pause):
        parser.error('Java runs only the portable --database control')
    points = args.checkpoints or [8, 104]
    if points[0] < 1 or points != sorted(set(points)) or args.pause < 0:
        parser.error('expected increasing positive checkpoints and a nonnegative pause')
    backend = 'H2' if java else 'PostgreSQL' if args.pg_bin else 'SQLite' if args.sqlite else 'directory'
    print(f'{binary} | server {backend} | UTC {SESSION}', flush=True)
    with tempfile.TemporaryDirectory(prefix='digdag-replay-', dir='/tmp') as tmp, contextlib.ExitStack() as stack:
        root = Path(tmp)
        build = Digdag(binary, root)
        history = root / 'history'
        if args.pg_bin:
            storage, footprint = stack.enter_context(postgres(root, args.pg_bin.resolve(strict=True)))
        elif args.sqlite:
            import sqlite3
            storage = ['--sqlite', str(history)]

            def footprint():
                path = history / 'digdag-go.sqlite'
                with contextlib.closing(sqlite3.connect(path.as_uri() + '?mode=ro', uri=True)) as db:
                    position, = db.execute('SELECT position FROM digdag_go_head WHERE version=1').fetchone()
                return path.stat().st_size, position
        else:
            storage = ['--database', str(history)]

            def footprint():
                return (sum(p.stat().st_size for p in history.iterdir() if p.is_file()),
                        (history / 'digdag-go-v1.log').stat().st_size)

        project = root / 'project'
        project.mkdir()
        trace = root / 'trace'
        (project / 'probe.dig').write_text("timezone: UTC\nschedule: {daily>: '10:00:00'}\n+write: {sh>: 'sh write.sh ${label}'}\n")
        (project / 'write.sh').write_text(f'echo "$1" >> {trace}\n')
        url, *barrier = stack.enter_context(receiver())
        (project / 'send.dig').write_text(f'+post:\n  http>: {url}\n  method: POST\n  content: ${{label}}\n'
                                          f'  _retry: 2\n+after: {{sh>: echo after >> {root}/after}}\n')
        (project / 'load.dig').write_text('timezone: UTC\n+a: {echo>: x}\n+b: {echo>: y}\n')
        flows, expected = persistent(build, storage, project, trace)
        if not java:
            growth(build, storage, footprint, flows['load'], expected, points, args.pause)
        crash(build, storage, flows, expected, trace, barrier)


if __name__ == '__main__':
    try:
        main()
    except (OSError, ValueError, RuntimeError, KeyError, subprocess.SubprocessError, http.client.HTTPException) as error:
        sys.exit(f'FAIL: {error}')
