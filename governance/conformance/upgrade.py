"""Reopen Go history written by an earlier binary; never attach to an existing store."""

import argparse
import contextlib
import hashlib
import http.client
from pathlib import Path
import subprocess
import sys
import tempfile
import time

from recovery import check_history, finished, identity, postgres, record, serving, submit, tasks
from run import Digdag, HOST, SESSION, TIMEOUT, Server, expect, stop

CHANGED = ('-X', 'eval.extended-syntax=false')
REFUSAL = 'unfinished attempts require the original server parameters'


def sha256(path):
    digest = hashlib.sha256()
    with path.open('rb') as source:
        for chunk in iter(lambda: source.read(1 << 20), b''):
            digest.update(chunk)
    return digest.hexdigest()


def version(path):
    return subprocess.check_output([path, '--version'], stdin=subprocess.DEVNULL, text=True, timeout=TIMEOUT).strip()


def directory_position(history):
    return (history / 'digdag-go-v1.log').stat().st_size


def refused(build, storage, log):
    # A changed execution setting must fail before the listener or any dispatch.
    server = Server(build)
    args = ['server', *storage, '--bind', HOST, '--port', str(server.port),
            '-H', 'X-Conformance=' + server.token, '--max-task-threads', '8', *CHANGED]
    with log.open('w') as output:
        process = build.launch(build.root, args, output)
        try:
            deadline = time.monotonic() + TIMEOUT
            while process.poll() is None and time.monotonic() < deadline:
                try:
                    server.api('version')
                except ConnectionRefusedError:
                    time.sleep(0.02)
                    continue
                raise RuntimeError('changed execution setting started a listener')
            expect('changed setting exit', process.poll() is not None, True)
            expect('changed setting status', process.returncode, 1)
        finally:
            stop(process)
    text = log.read_text()
    if REFUSAL not in text:
        raise RuntimeError(f'changed setting did not refuse unfinished work\n{text[-2000:]}')


def snapshot(server, data):
    original, retry, held = data['original'], data['retry'], data['held']
    expected = {}
    for row in (original, retry, held):
        record(expected, row)
        expect('stored attempt ' + row['id'], server.api('attempts/' + row['id']), row)
    check_history(server, expected)
    expect('retry session', identity(retry)[1:4], identity(original)[1:4])
    expect('original tasks', tasks(server, original), data['original_tasks'])
    expect('retry tasks', tasks(server, retry), data['retry_tasks'])
    expect('held tasks', tasks(server, held), data['held_tasks'])
    expect('disabled schedule', server.api('schedules')['schedules'], [data['timer']])
    # Both a late ordinary start and a repeated name identify the retry.
    server.conflict(dict(retry, retryAttemptName=None))
    server.conflict(retry)
    server.conflict(held)


def seed(build, storage, project, trace):
    with serving(build, storage) as (server, _, _):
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
        original = submit(server, flows['probe'], 'original')
        record_original = finished(server, original)
        retry = submit(server, flows['probe'], 'again', retryAttemptName='again')
        expect('same session', identity(retry)[1:4], identity(original)[1:4])
        record_retry = finished(server, retry)
        expect('completed effects', trace.read_text(), 'original\nagain\n')
        original_tasks, retry_tasks = tasks(server, original), tasks(server, retry)
    with serving(build, storage, '--disable-executor-loop') as (server, _, _):
        held = submit(server, flows['probe'], 'held', '2016-01-02T00:00:00Z')
        held_tasks = tasks(server, held)
        expect('held task', (held_tasks[1]['fullName'], held_tasks[1]['state'], trace.read_text()),
               ('+probe+write', 'blocked', 'original\nagain\n'))
        data = dict(original=record_original, retry=record_retry, held=held, timer=timer,
                    original_tasks=original_tasks, retry_tasks=retry_tasks, held_tasks=held_tasks)
        snapshot(server, data)
    return data


def inspect(build, storage, data, trace, position, label):
    with serving(build, storage, '--disable-executor-loop') as (server, _, _):
        snapshot(server, data)
        expect(label + ' idle effects', trace.read_text(), 'original\nagain\n')
        expect(label + ' idle history', position(), data['position'])


def complete(build, storage, data, trace):
    with serving(build, storage) as (server, _, _):
        done = finished(server, data['held'])
        held_tasks = tasks(server, data['held'])
        expect('held task ids after completion', [t['id'] for t in held_tasks], [t['id'] for t in data['held_tasks']])
        expect('held task success', held_tasks[1]['state'], 'success')
        expect('held effects once', trace.read_text(), 'original\nagain\nheld\n')
        expect('held params after completion', done['params'], data['held']['params'])
        data['held'] = done
        data['held_tasks'] = held_tasks
        snapshot(server, data)
    with serving(build, storage) as (server, _, _):
        snapshot(server, data)
        expect('restart effects', trace.read_text(), 'original\nagain\nheld\n')


def scenario(source, target, backend, pg_bin, label):
    with tempfile.TemporaryDirectory(prefix='digdag-upgrade-', dir='/tmp') as tmp, contextlib.ExitStack() as stack:
        root = Path(tmp)
        source_root, target_root = root / 'source', root / 'target'
        source_root.mkdir()
        target_root.mkdir()
        old, new = Digdag(source, source_root), Digdag(target, target_root)
        project = root / 'project'
        project.mkdir()
        trace = root / 'trace'
        (project / 'probe.dig').write_text(
            "timezone: UTC\nschedule: {daily>: '10:00:00'}\n+write: {sh>: 'sh write.sh ${label}'}\n")
        (project / 'write.sh').write_text(f'echo "$1" >> {trace}\n')
        if backend == 'postgresql':
            storage, footprint = stack.enter_context(postgres(root, pg_bin))
            position = lambda: footprint()[1]
        else:
            history = root / 'history'
            storage = ['--database', str(history)]
            position = lambda: directory_position(history)
        data = seed(old, storage, project, trace)
        data['position'] = position()
        inspect(new, storage, data, trace, position, label)
        refused(new, storage, target_root / 'changed.log')
        expect(label + ' refused effects', trace.read_text(), 'original\nagain\n')
        expect(label + ' refused history', position(), data['position'])
        inspect(new, storage, data, trace, position, label + ' after refusal')
        complete(new, storage, data, trace)
    print(f'PASS {label}', flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('old', type=Path, help='Earlier Go executable that writes the store')
    parser.add_argument('new', type=Path, help='Candidate Go executable that reopens the store')
    parser.add_argument('--pg-bin', type=Path, required=True, help='initdb, pg_ctl and psql directory')
    args = parser.parse_args()
    old, new = args.old.resolve(strict=True), args.new.resolve(strict=True)
    pg_bin = args.pg_bin.resolve(strict=True)
    if old.suffix == '.jar' or new.suffix == '.jar':
        parser.error('upgrade checks Go executables, not a Java jar')
    old_version, new_version = version(old), version(new)
    old_digest, new_digest = sha256(old), sha256(new)
    print(f'old {old} | {old_version} | {old_digest}', flush=True)
    print(f'new {new} | {new_version} | {new_digest}', flush=True)
    expect('same --version', old_version, new_version)
    expect('Go version', new_version, '0.10.6-go')
    if old_digest == new_digest:
        parser.error('upgrade requires distinct old and new binaries')
    print(f'UTC {SESSION} | private directory and PostgreSQL stores', flush=True)
    for backend in ('directory', 'postgresql'):
        scenario(new, new, backend, pg_bin, f'same-build {backend}')
        scenario(old, new, backend, pg_bin, f'upgrade {backend}')


if __name__ == '__main__':
    try:
        main()
    except (OSError, ValueError, RuntimeError, KeyError, subprocess.SubprocessError, http.client.HTTPException) as error:
        sys.exit(f'FAIL: {error}')
