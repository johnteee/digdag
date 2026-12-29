"""Check a Go PostgreSQL standby after its active writer is SIGKILLed or SIGSTOPped.

Each scenario uses a fresh private PostgreSQL cluster and temporary store. Ambient PG* settings are not read.
The active POST is held open by a local receiver until the standby has taken over, so a repeated POST is counted.
"""
import argparse
import contextlib
import functools
import http.client
import json
import os
from pathlib import Path
import signal
import socket
import subprocess
import sys
import tempfile
import time

from recovery import check_history, finished, persistent, postgres, receiver, record, serving, submit, tasks, wait_for
from run import Digdag, HOST, SESSION, TIMEOUT, Server, expect, stop

# Advisory lock held by the Go PostgreSQL writer (see ownsLock in postgres.go).
LOCK_HOLDERS = ("SELECT pid FROM pg_locks WHERE locktype = 'advisory' AND granted"
                " AND classid = 1684629351 AND objid = 1 AND objsubid = 2")
STANDBY_WAIT = 'Standby waiting for PostgreSQL writer lock'


def sql(bin_dir, config, query):
    # Connect to the private cluster through its generated server.properties and .pgpass.
    props = dict(line.split('=', 1) for line in config.read_text().splitlines())
    env = dict(HOME=str(config.parent), PATH=os.environ['PATH'], LC_ALL='C',
               PGPASSFILE=str(config.parent / '.pgpass'))
    text = subprocess.check_output([bin_dir / 'psql', '-XAtw', '-h', HOST, '-p', props['database.port'],
                                    '-U', props['database.user'], '-d', 'postgres', '-c', query],
                                   env=env, cwd=config.parent, stdin=subprocess.DEVNULL, text=True, timeout=TIMEOUT)
    return [line for line in text.splitlines() if line]


@contextlib.contextmanager
def launched(build, server, name, storage, *flags, workers=8):
    # Same arguments as recovery.serving, without waiting for readiness: a standby has no listener while it waits.
    args = ['server', *storage, '--bind', HOST, '--port', str(server.port),
            '-H', 'X-Conformance=' + server.token, '--max-task-threads', str(workers), *flags]
    with (build.root / f'{name}.log').open('w') as log:
        process = build.launch(build.root, args, log)
    try:
        yield process
    finally:
        process.send_signal(signal.SIGCONT)  # A suspended process cannot act on SIGTERM.
        stop(process)


def ready(server, process):
    start = time.monotonic()
    while process.poll() is None and time.monotonic() - start < TIMEOUT:
        try:
            version = server.api('version')['version']
        except ConnectionRefusedError:
            time.sleep(0.02)
            continue
        expect('server version', version, '0.10.6-go')
        return
    raise RuntimeError(f'server not ready (exit {process.poll()})')


def logged(process, path, text):
    # A standby that exits before waiting must report its own log, not a bare timeout.
    try:
        return wait_for(f'standby log {text!r}', path.read_text, lambda s: text in s)
    except TimeoutError:
        raise RuntimeError(f'standby did not wait (exit {process.poll()})\n{path.read_text()[-2000:]}') from None


def refused(port):
    # A waiting standby has no API, runtime-info update, scheduling or task dispatch.
    try:
        socket.create_connection((HOST, port), timeout=1).close()
    except ConnectionRefusedError:
        return
    raise ValueError('standby listened before taking the writer lock')


def handover(build, storage, footprint, query, flows, expected, trace, barrier, mode):
    received, release, effects = barrier
    downstream = build.root / 'after'
    active_server, standby_server = Server(build), Server(build)
    with launched(build, active_server, 'active', storage, workers=1) as active:
        ready(active_server, active)
        lost = submit(active_server, flows['send'], 'sent')
        if not received.wait(TIMEOUT):
            raise TimeoutError('POST never arrived')
        sending = tasks(active_server, lost)[1]
        expect('in flight', sending['state'], 'running')
        expect('only the POST obtained the worker', trace.read_text(), 'original\nagain\n')
        expect('POST held by active', effects, [b'sent'])
        with launched(build, standby_server, 'standby', storage, '-Xserver.standby=true') as standby:
            logged(standby, build.root / 'standby.log', STANDBY_WAIT)
            refused(standby_server.port)
            queued = submit(active_server, flows['probe'], 'queued', '2016-01-02T00:00:00Z')
            waiting = wait_for('queued task', lambda: tasks(active_server, queued)[1],
                               lambda t: t['state'] == 'running')
            time.sleep(2)  # Several lock retries while the holder is alive.
            refused(standby_server.port)
            expect('standby alive while active holds the lock', standby.poll(), None)
            if mode == 'kill':
                active.kill()
                expect('abrupt active exit', active.wait(TIMEOUT), -signal.SIGKILL)
            else:
                active.send_signal(signal.SIGSTOP)
                time.sleep(2)
                refused(standby_server.port)
                expect('standby waits for a suspended holder', standby.poll(), None)
                holders = query(LOCK_HOLDERS)
                expect('one lock holder', len(holders), 1)
                expect('only the holder disconnected', query(f'SELECT pg_terminate_backend({holders[0]})'), ['t'])
            release.set()  # The original sender never gets a response, as after a crash.
            ready(standby_server, standby)
            delivery = finished(standby_server, lost, False)
            expect('standby did not repeat the active POST', effects, [b'sent'])
            resumed = finished(standby_server, queued)
            record(expected, delivery)
            record(expected, resumed)
            _, send, held_after = tasks(standby_server, lost)
            expect('same delivery task', send['id'], sending['id'])
            expect('unacknowledged delivery', (send['state'], send['error']['code'], held_after['state']),
                   ('error', 'OUTCOME_UNKNOWN', 'blocked'))
            ran = tasks(standby_server, queued)[1]
            expect('queued work ran once on standby', (ran['id'], ran['state']), (waiting['id'], 'success'))
            for resume in ({'mode': 'failed'}, {'mode': 'from', 'from': '+after'}):
                body = dict(workflowId=flows['send'], params=lost['params'], sessionTime=lost['sessionTime'],
                            retryAttemptName='unsafe', resume=dict(attemptId=lost['id'], **resume))
                error = standby_server.api('attempts', body, status=400)
                expect('resume rejected for unknown outcome', 'outcome unknown' in error['message'], True)
            standby_server.conflict(delivery)
            check_history(standby_server, expected)
            expect('queued effect once', trace.read_text(), 'original\nagain\nqueued\n')
            expect('no downstream after unknown outcome', downstream.exists(), False)
            if mode == 'suspend':
                # Resume the old writer after takeover: it must stop without writing history or repeating the POST.
                before = footprint()[1]
                active.send_signal(signal.SIGCONT)
                status = active.wait(TIMEOUT)
                expect('stale writer fenced', status != 0, True)
                expect('stale writer wrote no history', footprint()[1], before)
                expect('stale writer did not repeat POST', effects, [b'sent'])
                expect('stale writer did not rerun queued work', trace.read_text(), 'original\nagain\nqueued\n')
                check_history(standby_server, expected)
            else:
                status = active.returncode
    # Both processes are stopped. A normal start reopens the store without new history or effects.
    before = footprint()[1]
    with serving(build, storage, workers=1) as (server, _, _):
        check_history(server, expected)
        _, send, after_task = tasks(server, lost)
        expect('reopened unknown outcome', (send['state'], send['error']['code'], after_task['state']),
               ('error', 'OUTCOME_UNKNOWN', 'blocked'))
        finished(server, lost, False)
        expect('reopen wrote no history', footprint()[1], before)
    expect('reopen effects', (effects, trace.read_text()), ([b'sent'], 'original\nagain\nqueued\n'))
    return dict(mode=mode, active_exit=status, attempts=len(expected), posts=len(effects),
                trace=trace.read_text().split())


def scenario(binary, pg_bin, mode):
    with tempfile.TemporaryDirectory(prefix='digdag-standby-', dir='/tmp') as tmp, contextlib.ExitStack() as stack:
        root = Path(tmp)
        build = Digdag(binary, root)
        storage, footprint = stack.enter_context(postgres(root, pg_bin))
        config = Path(storage[1])
        query = functools.partial(sql, pg_bin, config)
        project = root / 'project'
        project.mkdir()
        trace = root / 'trace'
        (project / 'probe.dig').write_text("timezone: UTC\nschedule: {daily>: '10:00:00'}\n"
                                           "+write: {sh>: 'sh write.sh ${label}'}\n")
        (project / 'write.sh').write_text(f'echo "$1" >> {trace}\n')
        url, *barrier = stack.enter_context(receiver())
        (project / 'send.dig').write_text(f'+post:\n  http>: {url}\n  method: POST\n  content: ${{label}}\n'
                                          f'  _retry: 2\n+after: {{sh>: echo after >> {root}/after}}\n')
        flows, expected = persistent(build, storage, project, trace)
        print(json.dumps(handover(build, storage, footprint, query, flows, expected, trace, barrier, mode)),
              flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('binary', type=Path, help='built Go executable; the standby check has no Java reference')
    parser.add_argument('--pg-bin', type=Path, required=True,
                        help='PostgreSQL bin directory with initdb, pg_ctl and psql')
    args = parser.parse_args()
    binary = args.binary.resolve(strict=True)
    if binary.suffix == '.jar':
        parser.error('standby handover is verified only for the Go candidate')
    pg_bin = args.pg_bin.resolve(strict=True)
    for mode in ('kill', 'suspend'):
        print(f'{binary} | {mode} active | session {SESSION}', flush=True)
        scenario(binary, pg_bin, mode)
    print('PASS standby takeover after SIGKILL and SIGSTOP of the active writer', flush=True)


if __name__ == '__main__':
    try:
        main()
    except (OSError, ValueError, RuntimeError, KeyError, subprocess.SubprocessError, http.client.HTTPException) as error:
        sys.exit(f'FAIL: {error}')
