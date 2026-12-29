"""Check concurrent attempt admission and schedule-clear revision PUTs on both servers."""

import argparse
from concurrent.futures import ThreadPoolExecutor
import contextlib
from datetime import datetime, timezone
import http.client
import io
import json
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import threading
from urllib.parse import urlencode

from recovery import finished, identity, serving, tasks, wait_for
from run import Digdag, HOST, SESSION, TIMEOUT, expect


def request(server, method, path, body, media='application/json'):
    with contextlib.closing(http.client.HTTPConnection(HOST, server.port, timeout=10)) as conn:
        conn.request(method, '/api/' + path, body, {'Content-Type': media})
        response = conn.getresponse()
        if not (method == 'PUT' and path == 'attempts'):
            expect(path, response.status, 200)
        return response.status, json.load(response)


def publish(server, name, revision, files, **query):
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode='w:gz') as archive:
        for path, text in files.items():
            data = text.encode('utf-8')
            info = tarfile.TarInfo(path)
            info.size = len(data)
            archive.addfile(info, io.BytesIO(data))
    params = urlencode(dict(project=name, revision=revision, **query), doseq=True)
    _, project = request(server, 'PUT', 'projects?' + params, buf.getvalue(), 'application/gzip')
    expect('published revision', (project['name'], project['revision']), (name, revision))
    return project


def race(server, wid, retry=None):
    barrier = threading.Barrier(2, timeout=TIMEOUT)
    labels = ('left', 'right') if retry is None else ('retry-left', 'retry-right')

    def submit(label):
        body = dict(workflowId=wid, sessionTime=SESSION + 'T00:00:00Z', params={'label': label})
        if retry is not None:
            body['retryAttemptName'] = retry
        data = json.dumps(body)
        barrier.wait()
        return request(server, 'PUT', 'attempts', data)

    with ThreadPoolExecutor(max_workers=2) as pool:
        results = sorted(pool.map(submit, labels), key=lambda pair: pair[0])
    expect('admission statuses', [code for code, _ in results], [200, 409])
    (_, winner), (_, conflict) = results
    expect('conflict identity', identity(conflict), identity(winner))
    expect('winning label', winner['params']['label'] in labels, True)
    expect('retry name', winner['retryAttemptName'], retry)
    expect('logical second', winner['sessionTime'].replace('Z', '+00:00'), SESSION + 'T00:00:00+00:00')
    stored = finished(server, winner)
    expect('stored winner', stored['params'], winner['params'])
    expect('winning task', [row['state'] for row in tasks(server, winner)[1:]], ['success'])
    return winner


def attempts_case(server, root):
    marker = root / 'writes'
    project = publish(server, 'race', 'one', {
        'race.dig': f'timezone: UTC\n+write:\n  sh>: printf \'%s\\n\' "${{label}}" >> "{marker}"\n',
    })
    flow, = server.api(f'projects/{project["id"]}/workflows')['workflows']
    original = race(server, flow['id'])
    expect('original effect once', marker.read_text().splitlines(), [original['params']['label']])
    retry = race(server, flow['id'], 'again')
    expect('retry session', (retry['sessionId'], retry['sessionUuid']),
           (original['sessionId'], original['sessionUuid']))
    if retry['id'] == original['id']:
        raise ValueError('retry reused the original attempt id')
    expect('effects once each', marker.read_text().splitlines(),
           [original['params']['label'], retry['params']['label']])
    session = 'sessions/' + original['sessionId']
    for path in ('attempts', session + '/attempts'):
        history = server.api(path + '?include_retried=true')['attempts']
        expect(path, list(map(identity, history)), [identity(retry), identity(original)])
    expect('latest attempt', server.api(session)['lastAttempt']['id'], retry['id'])
    print('  PASS concurrent original and named retry: 200 + 409, winner effect once each', flush=True)


def schedules_case(server, root):
    names = ('wf1', 'wf2')
    files = {name + '.dig': ('timezone: UTC\nschedule:\n  seconds_interval>: 2\n+mark:\n'
                             f'  sh>: echo "${{session_time}}" >> "{root}/{name}.runs"\n') for name in names}

    def effects():
        return {name: p.read_text().splitlines() if (p := root / (name + '.runs')).exists() else []
                for name in names}

    def cursors():
        rows = {row['workflow']['name']: row for row in server.api('schedules')['schedules']}
        expect('schedule names', sorted(rows), list(names))
        return rows

    def clock(row):
        return tuple(datetime.fromisoformat(row[k].replace('Z', '+00:00')) for k in ('nextRunTime', 'nextScheduleTime'))

    def advance(revision):
        now = datetime.now(timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ')
        publish(server, 'timers', revision, files, schedule_from=now, clear_schedule=names if revision != 'one' else [])
        before = cursors()
        fired = effects()
        if revision != 'one':
            for row in before.values():
                request(server, 'POST', 'schedules/' + row['id'] + '/enable', b'{}')
        wait_for('both schedules advanced', lambda: (cursors(), effects()),
                 lambda pair: all(len(pair[1][name]) > len(fired[name]) and
                                  clock(pair[0][name])[1] > clock(before[name])[1] for name in names))
        for row in before.values():
            request(server, 'POST', 'schedules/' + row['id'] + '/disable', b'')
        # Disabling does not cancel already admitted work. Wait for its effects.
        wait_for('scheduled attempts finished', lambda: server.api('attempts')['attempts'],
                 lambda rows: all(a['done'] for a in rows))
        held = cursors()
        for name in names:
            expect(name + ' disabled', bool(held[name]['disabledAt']), True)
            expect(name + ' advanced', clock(held[name])[1] > clock(before[name])[1], True)
        return held

    for revision, date, clear, params in (
            ('keep', '2291-02-06', (), {}),
            ('clear-one', '2291-02-06', ('wf1',), {'clear_schedule': 'wf1'}),
            ('clear-all', '2291-03-01', names, {'clear_schedule_all': 'true'})):
        held = advance('one' if not clear else 'rearm-' + revision)
        settled = effects()
        publish(server, 'timers', revision, files, schedule_from=date + 'T00:00:00Z', **params)
        after = cursors()
        for name in names:
            expect(name + ' stable ID', after[name]['id'], held[name]['id'])
            if name in clear:
                for instant in clock(after[name]):
                    expect(name + ' reset toward schedule_from', instant.date().isoformat(), date)
            else:
                expect(name + ' cursor preserved', clock(after[name]), clock(held[name]))
                expect(name + ' remains disabled', bool(after[name]['disabledAt']), True)
        expect('no extra effects while disabled', effects(), settled)
        print(f'  PASS {revision}: both advanced cursors and schedule IDs checked', flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('jar', type=Path)
    parser.add_argument('native', type=Path)
    parser.add_argument('--case', choices=('attempts', 'schedules'), action='append')
    args = parser.parse_args()
    java, go = args.jar.resolve(strict=True), args.native.resolve(strict=True)
    if java.suffix != '.jar' or go.suffix == '.jar' or java.samefile(go):
        parser.error('expected a Java reference jar and a distinct Go executable')
    for binary in (java, go):
        print(f'{binary} | UTC | --memory | admission', flush=True)
        with tempfile.TemporaryDirectory(prefix='digdag-admission-', dir='/tmp') as tmp:
            root = Path(tmp)
            with serving(Digdag(binary, root), ['--memory']) as (server, _, _):
                if not args.case or 'attempts' in args.case:
                    attempts_case(server, root)
                if not args.case or 'schedules' in args.case:
                    schedules_case(server, root)


if __name__ == '__main__':
    try:
        main()
    except (OSError, ValueError, RuntimeError, KeyError, http.client.HTTPException, subprocess.SubprocessError) as error:
        sys.exit(f'FAIL: {error}')
