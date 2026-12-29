"""Exercise Java and Go clients against both isolated --memory servers."""

import argparse
import base64
import contextlib
import hashlib
import http.client
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile

from recovery import finished
from run import Digdag, FIXTURES, HERE, HOST, SESSION, Server, expect, server_cases


class MixedServer(Server):
    def __init__(self, host, client, java):
        super().__init__(host)
        self.client = client
        self.java = java

    def cli(self, action, *args, code=0):
        text = self.client.cli(self.client.root, action, '-e', self.endpoint, *args, code=code)
        if action in ('start', 'retry') and code == 0:
            record, = rows(text, *ATTEMPT)
            expect('submission', record, displayed(self.api('attempts/' + record[1]), self.java))
        return text


def rows(text, *labels):
    """Read complete labeled records, preserving empty fields and display order."""
    result = []
    row = []
    for line in text.splitlines():
        key, sep, value = line.strip().partition(':')
        if sep and key in labels:
            expect('CLI field', key, labels[len(row)])
            row.append(value.strip())
            if len(row) == len(labels):
                result.append(tuple(row))
                row = []
    expect('incomplete CLI record', row, [])
    return result


def versions(server, client_version, host_version):
    pair, = rows(server.cli('version'), 'Client version', 'Server version')
    expect('connected client and server', pair, (client_version, host_version))
    expect('server version', server.api('version')['version'], host_version)
    check = server.api('version/check?client=' + client_version)
    expect('checked server', check['serverVersion'], host_version)
    expect('API compatibility', check['apiCompatible'], True)
    expect('upgrade recommendation', check['upgradeRecommended'], False)
    return pair


ATTEMPT = ('session id', 'attempt id', 'uuid', 'project', 'workflow', 'session time', 'retry attempt name')


def displayed(attempt, java):
    when = SESSION + ' 00:00:00 +0000' if java else attempt['sessionTime']
    return (attempt['sessionId'], attempt['id'], attempt['sessionUuid'], attempt['project']['name'],
            attempt['workflow']['name'], when, attempt['retryAttemptName'] or '')


def history(server, spec):
    # Only the CLI dispatcher changes. Keep the pinned cases, conflict checks and marker oracle.
    server_cases(server, 'retry', spec)
    attempts = server.api('attempts?include_retried=true')['attempts']
    expect('attempt count', len(attempts), len(spec['cases']))
    latest, original = attempts[0], attempts[-1]
    sid = original['sessionId']
    for case, attempt in zip(spec['cases'], reversed(attempts)):
        name = None if case['name'] == 'original' else case['name']
        expect('retry order', attempt['retryAttemptName'], name)
        expect('session UUID', attempt['sessionUuid'], original['sessionUuid'])
        expect('status', attempt['status'], 'success' if case['success'] else 'error')

    # A named conflict must still identify the older attempt, not the latest one.
    keep = next(a for a in attempts if a['retryAttemptName'] == 'keep')
    for previous, args in ((latest, []), (keep, ['--retry', 'keep'])):
        text = server.cli('start', 'retry', 'retry', '--session', SESSION, '-p', 'changed=value', *args, code=1)
        aid = previous['id']
        for part in (f'(session_id={sid}, attempt_id={aid}, session_time={SESSION}T00:00Z)',
                     f'retry {aid} --latest-revision --all'):
            if part not in text:
                raise ValueError(f'missing conflict diagnostic: {part}')
    server.conflict(keep)
    expect('history after conflicts', server.api('attempts?include_retried=true')['attempts'], attempts)

    session = server.api('sessions/' + sid)
    expect('latest attempt', session['lastAttempt']['id'], latest['id'])
    for action, key, data, records in (
            ('attempts', sid, {'attempts': attempts}, reversed(attempts)),
            ('session', sid, session, [latest]),
            ('attempt', original['id'], original, [original])):
        text = server.cli(action, key)
        if server.java:  # Java reverses the list for display. Go returns the wire order.
            expect(action, rows(text, *ATTEMPT, 'status'),
                   [(*displayed(a, True), a['status']) for a in records])
        else:
            expect(action, json.loads(text), data)
    for attempt in (original, latest):
        aid = attempt['id']
        tasks = server.api(f'attempts/{aid}/tasks')['tasks']
        text = server.cli('tasks', aid)
        if server.java:
            expect('tasks', rows(text, 'id', 'name', 'state'),
                   [(t['id'], t['fullName'], t['state']) for t in tasks])
        else:
            expect('tasks', json.loads(text)['tasks'], tasks)
    print('  PASS history, tasks and late conflicts', flush=True)


def archive_bytes(server, project, revision):
    with contextlib.closing(http.client.HTTPConnection(HOST, server.port, timeout=5)) as conn:
        conn.request('GET', f'/api/projects/{project}/archive?revision={revision}&direct_download=false')
        reply = conn.getresponse()
        expect('archive status', reply.status, 200)
        expect('archive media type', reply.headers.get_content_type(), 'application/gzip')
        return reply.read()


def catalog(server, info):
    text = server.cli('projects', 'bundle')
    workflows = server.cli('workflows', 'bundle')
    if server.java:
        expect('project', rows(text, 'name', 'id', 'revision'), [('bundle', info['id'], 'new')])
        names = [line.strip() for line in workflows.splitlines() if line.startswith('    ')]
    else:
        expect('project', json.loads(text), info)
        names = [w['name'] for w in json.loads(workflows)['workflows']]
    # File enumeration order is not portable; task order within a workflow is.
    expect('latest workflows', sorted(names), ['bundle', 'daily10'])


def archives(server, packer):
    root = server.client.root
    project = root / 'source'
    (project / 'lib').mkdir(parents=True)
    old = {'bundle.dig': b'+emit:\n  sh>: sh lib/emit "${outdir}"\n',
           'lib/emit': b'#!/bin/sh\ncat lib/data > "$1/value.out" && echo bundle-emitted\n',
           'lib/data': b'red\x00\n'}
    for name, data in old.items():
        (project / name).write_bytes(data)
    (project / 'lib/emit').chmod(0o700)
    (project / '.digdagignore').write_text('omit.txt\n')
    (project / 'omit.txt').write_text('excluded')
    archive = root / 'old.tar.gz'
    # The server build makes the offline archive, so a mixed client reads a foreign tar.
    packer.cli(packer.root, 'archive', '--project', str(project), '-o', str(archive))
    packed = archive.read_bytes()
    new = {**old, 'lib/data': b'blue\x00\n', 'daily10.dig': (FIXTURES / 'schedule/daily10.dig').read_bytes()}
    (project / 'lib/data').write_bytes(new['lib/data'])
    (project / 'daily10.dig').write_bytes(new['daily10.dig'])
    upload = server.cli('upload', str(archive), 'bundle', '-r', 'old')
    push = server.cli('push', 'bundle', '--project', str(project), '-r', 'new',
                      '--schedule-from', '2291-02-06 10:00:00 +0000')
    project.rename(root / 'unused')
    info, = server.api('projects?name=bundle')['projects']
    pid = info['id']
    expect('latest project', (info['name'], info['revision']), ('bundle', 'new'))
    catalog(server, info)
    revisions = server.api(f'projects/{pid}/revisions')['revisions']
    expect('revision order', [r['revision'] for r in revisions], ['new', 'old'])
    original = None
    for rev, text, files, args in ((revisions[1], upload, old, ['-r', 'old']), (revisions[0], push, new, [])):
        label = rev['revision']
        expect('publication', rows(text, 'id', 'name', 'revision', 'archive type'), [(pid, 'bundle', label, 'db')])
        body = archive_bytes(server, pid, label)
        if label == 'old':
            expect('unchanged upload', body == packed, True)
        # archiveMd5 is wire metadata, not an authenticity check.
        checksum = hashlib.md5(body, usedforsecurity=False).digest()
        expect('archiveMd5', rev['archiveMd5'], base64.b64encode(checksum).decode())
        dest = root / ('download-' + label)
        server.cli('download', 'bundle', *args, '-o', str(dest))
        paths = list(dest.rglob('*'))
        expect('no links', any(p.is_symlink() for p in paths), False)
        expect('download ' + label, {str(p.relative_to(dest)): p.read_bytes() for p in paths if p.is_file()}, files)
        expect('script executable', bool((dest / 'lib/emit').stat().st_mode & 0o100), True)
        out = root / ('effects-' + label)
        out.mkdir()
        case = {'name': 'latest', 'success': True,
                'args': ['--revision', 'old'] if original is None else ['--latest-revision', '--all']}
        attempt = server.attempt('bundle', case, out, original)
        expect('project id', attempt['project']['id'], pid)
        expect('executed revision', server.api('workflows/' + attempt['workflow']['id'])['revision'], label)
        expect('executed data', (out / 'value.out').read_bytes(), files['lib/data'])
        log = server.cli('log', attempt['id'], '+bundle+emit')
        expect('script log', log.count('bundle-emitted'), 1)
        if original is None:
            original = attempt
    missing = root / 'missing'
    error = server.cli('download', 'bundle', '-r', 'absent', '-o', str(missing), code=1)
    if "Project archive of revision 'absent' does not exist." not in error or any(missing.rglob('*')):
        raise ValueError('missing revision: wrong diagnostic or partial download')
    print('  PASS archive, upload, push, downloads, revision execution and logs', flush=True)
    return pid


def schedule(server, pid):
    timer, = server.api('schedules')['schedules']
    expect('timer project', timer['project']['id'], pid)
    key = timer['id']
    text = server.cli('schedules')
    record, = rows(text, 'id', 'project', 'workflow', 'disabled at', 'next session time', 'next scheduled to run at')
    expect('schedule', record[:-1], (key, 'bundle', 'daily10', '', '2291-02-06 00:00:00 +0000'))
    expect('next run', record[-1].partition(' (')[0], '2291-02-06 10:00:00 +0000')
    server.cli('disable', key)
    expect('disabled', bool(server.api('schedules/' + key)['disabledAt']), True)
    before = server.api('attempts?include_retried=true')
    preview = server.cli('backfill', key, '--from', SESSION, '--count', '2', '--name', 'preview', '--dry-run')
    expect('backfill', rows(preview, 'project', 'workflow', 'session time', 'retry attempt name'),
           [('bundle', 'daily10', f'2016-01-0{day} 00:00:00 +0000', 'preview') for day in (1, 2)])
    server.cli('enable', 'bundle', 'daily10')
    expect('enabled', server.api('schedules/' + key)['disabledAt'], None)
    expect('no backfill submission', server.api('attempts?include_retried=true'), before)
    print('  PASS schedule, disable, dry-run backfill and enable', flush=True)


def secrets(server, pid):
    source = server.client.root / 'synthetic'
    value = os.urandom(16).hex()
    source.write_text(value)
    for change, keys in ((['--set', f'fixture.key=@{source}'], ['fixture.key']), (['--delete', 'fixture.key'], [])):
        message = server.cli('secrets', '--project', 'bundle', *change)
        listing = server.cli('secrets', '--project', 'bundle')
        if value in message or value in listing:
            raise ValueError('secret value in CLI output')
        expect('listed keys', [line for line in listing.splitlines() if line == 'fixture.key'], keys)
        expect('key metadata only', server.api(f'projects/{pid}/secrets')['secrets'], [{'key': k} for k in keys])
    print('  PASS project secret set, list and delete', flush=True)


def backfill(server):
    # Keep this project off the bundle/daily10 schedule used above.
    root = server.client.root
    effects = root / 'fill-effects'
    effects.mkdir()
    project = root / 'fillproj'
    project.mkdir()
    (project / 'daily.dig').write_text(
        'timezone: UTC\n\n'
        'schedule:\n'
        '  daily>: 10:00:00\n\n'
        '+mark:\n'
        '  sh>: |\n'
        f'    printf \'%s|%s\\n\' "${{session_date_compact}}" "${{last_executed_session_time}}" >> {effects}/order\n'
        f'    printf \'%s\\n\' "${{last_executed_session_time}}" > {effects}/prev_${{session_date_compact}}\n'
        '    test "${session_date_compact}" != 20160102\n')
    server.cli('push', 'fillproj', '--project', str(project), '--schedule-from', '2291-02-06 10:00:00 +0000')
    sched, = [row for row in server.api('schedules')['schedules'] if row['project']['name'] == 'fillproj']
    key = sched['id']
    expect('fill workflow', sched['workflow']['name'], 'daily')
    position = (sched['nextRunTime'], sched['nextScheduleTime'])
    expect('future schedule', position, ('2291-02-06T10:00:00Z', '2291-02-06T00:00:00+00:00'))
    text = server.cli('backfill', key, '--from', SESSION, '--count', '3', '--name', 'jan')
    expect('named periods', rows(text, 'project', 'workflow', 'session time', 'retry attempt name'),
           [('fillproj', 'daily', f'2016-01-0{day} 00:00:00 +0000', 'jan') for day in (1, 2, 3)])
    submitted = [a for a in server.api('attempts?include_retried=true')['attempts']
                 if a['project']['name'] == 'fillproj']
    expect('submitted count', len(submitted), 3)
    done = [finished(server, a, success=i != 2)
            for i, a in enumerate(sorted(submitted, key=lambda a: a['sessionTime']), 1)]
    expect('recorded names', [a['retryAttemptName'] for a in done], ['jan'] * 3)
    expect('period status', [(a['sessionTime'], a['status'], a['success']) for a in done],
           [('2016-01-01T00:00:00+00:00', 'success', True),
            ('2016-01-02T00:00:00+00:00', 'error', False),
            ('2016-01-03T00:00:00+00:00', 'success', True)])
    expect('previous executed', [a['params'].get('last_executed_session_time') for a in done],
           [None, '2016-01-01T00:00:00+00:00', '2016-01-02T00:00:00+00:00'])
    expect('execution order', (effects / 'order').read_text(),
           '20160101|\n20160102|2016-01-01T00:00:00+00:00\n20160103|2016-01-02T00:00:00+00:00\n')
    expect('period markers', sorted(p.name for p in effects.iterdir()),
           ['order', 'prev_20160101', 'prev_20160102', 'prev_20160103'])
    expect('marker predecessors', [(effects / f'prev_2016010{day}').read_text() for day in (1, 2, 3)],
           ['\n', '2016-01-01T00:00:00+00:00\n', '2016-01-02T00:00:00+00:00\n'])
    held = server.api('schedules/' + key)
    expect('schedule after named backfill', (held['nextRunTime'], held['nextScheduleTime']), position)

    before = server.api('attempts?include_retried=true')['attempts']
    files = {p.name: p.read_bytes() for p in effects.iterdir()}
    # Last period already has this name; an earlier new day must not be published.
    body = {'fromTime': '2015-12-31T00:00:00Z', 'count': 2, 'attemptName': 'jan', 'dryRun': False}
    with contextlib.closing(http.client.HTTPConnection(HOST, server.port, timeout=5)) as conn:
        conn.request('POST', f'/api/schedules/{key}/backfill', json.dumps(body), {'Content-Type': 'application/json'})
        reply = conn.getresponse()
        expect('overlap HTTP status', reply.status, 409)
        expect('conflict status', json.load(reply)['status'], 409)
    text = server.cli('backfill', key, '--from', '2015-12-31', '--count', '2', '--name', 'jan', code=1)
    if '409' not in text:
        raise ValueError('CLI conflict omitted HTTP 409')
    expect('no partial attempt', server.api('attempts?include_retried=true')['attempts'], before)
    expect('no extra marker', {p.name: p.read_bytes() for p in effects.iterdir()}, files)

    text = server.cli('backfill', 'fillproj', 'daily', '--from', '2016-01-06', '--count', '1', '--name', 'gap')
    expect('gap period', rows(text, 'project', 'workflow', 'session time', 'retry attempt name'),
           [('fillproj', 'daily', '2016-01-06 00:00:00 +0000', 'gap')])
    gap, = [a for a in server.api('attempts?include_retried=true')['attempts']
            if a['project']['name'] == 'fillproj' and a['retryAttemptName'] == 'gap']
    gap = finished(server, gap)
    expect('gap status', (gap['sessionTime'], gap['status'], gap['success']),
           ('2016-01-06T00:00:00+00:00', 'success', True))
    expect('gap predecessor', gap['params'].get('last_executed_session_time'), '2016-01-03T00:00:00+00:00')
    expect('order after gap', (effects / 'order').read_text(),
           '20160101|\n20160102|2016-01-01T00:00:00+00:00\n'
           '20160103|2016-01-02T00:00:00+00:00\n20160106|2016-01-03T00:00:00+00:00\n')
    expect('markers after gap', sorted(p.name for p in effects.iterdir()),
           ['order', 'prev_20160101', 'prev_20160102', 'prev_20160103', 'prev_20160106'])
    expect('gap marker', (effects / 'prev_20160106').read_text(), '2016-01-03T00:00:00+00:00\n')
    held = server.api('schedules/' + key)
    expect('schedule after gap', (held['nextRunTime'], held['nextScheduleTime']), position)
    print('  PASS named backfill, failure continue, gap, overlap conflict', flush=True)


def authentication(daemon, cli, java):
    """Exercise a protected server separately from the anonymous retry cases."""
    password = os.urandom(16).hex()
    daemon.env['DIGDAG_CONFIG'] = ('server.authenticator.type=basic\n'
                                   'server.authenticator.basic.username=fixture\n'
                                   f'server.authenticator.basic.password={password}\n')
    with MixedServer(daemon, cli, java).running() as server:
        for path in ('version/check?client=1', 'projects'):
            expect('protected ' + path, server.api(path, status=401),
                   {'message': 'Missing Authorization header', 'status': 401})
        project = cli.root / 'protected'
        project.mkdir()
        (project / 'job.dig').write_text('+ok: {echo>: ready}\n')
        cfg = cli.root / 'client.properties'
        push = ('push', 'protected', '--project', str(project), '-c', str(cfg))
        if '401' not in server.cli('projects', code=1):
            raise ValueError('missing credentials did not fail version preflight')
        for accepted, secret in ((False, os.urandom(16).hex()), (True, password)):
            token = base64.b64encode(f'fixture:{secret}'.encode()).decode()
            cfg.write_text(f'client.http.endpoint={server.endpoint}\n'
                           f'client.http.headers.Authorization=Basic {token}\n')
            if not accepted:
                text = server.cli(*push, '-r', 'denied', '--disable-version-check', code=1)
                if '401' not in text:
                    raise ValueError('wrong credentials did not fail at upload')
            else:
                text = server.cli(*push, '-r', 'allowed')
                expect('authorized push', rows(text, 'name', 'revision'), [('protected', 'allowed')])
            if secret in text or token in text:
                raise ValueError('credential exposed by the CLI')
        with contextlib.closing(http.client.HTTPConnection(HOST, server.port, timeout=5)) as conn:
            (pid,), = rows(text, 'id')
            conn.request('GET', f'/api/projects/{pid}/revisions', headers={'Authorization': 'Basic ' + token})
            reply = conn.getresponse()
            expect('authenticated revisions', reply.status, 200)
            expect('no denied revision', [r['revision'] for r in json.load(reply)['revisions']], ['allowed'])
    print('  PASS Basic authentication, protected preflight and publication', flush=True)


def runtime(binary, root):
    root.mkdir()
    return Digdag(binary, root)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('jar', type=Path, help='Java reference .jar')
    parser.add_argument('native', type=Path, help='Go executable')
    args = parser.parse_args()
    jar, native = args.jar.resolve(strict=True), args.native.resolve(strict=True)
    if jar.suffix != '.jar' or native.suffix == '.jar' or native.samefile(jar):
        parser.error('expected a .jar and a distinct Go executable')
    spec = json.loads((HERE / 'cases.json').read_text())['retry']
    expect('retry cases', len(spec['cases']), 5)
    with tempfile.TemporaryDirectory(prefix='digdag-versions-', dir='/tmp') as tmp:
        java = runtime(jar, Path(tmp) / 'java').cli(tmp, '--version').strip()
        go = runtime(native, Path(tmp) / 'go').cli(tmp, '--version').strip()
    expect('Java build', java, '0.10.6-SNAPSHOT')
    expect('Go build', go, '0.10.6-go')
    binaries = {java: jar, go: native}
    observed = []
    for client, host in ((java, java), (go, java), (java, go), (go, go)):
        print(f'CLI {binaries[client]} -> server {binaries[host]} | UTC {SESSION}', flush=True)
        # The reviewed retry workflows interpolate the private /tmp path in unquoted shell commands.
        with tempfile.TemporaryDirectory(prefix='digdag-mixed-', dir='/tmp') as tmp:
            root = Path(tmp)
            daemon = runtime(binaries[host], root / 'server')
            daemon.env['DIGDAG_CONFIG'] = f'log-server.type=local\nlog-server.local.path={root}/logs\n'
            cli = runtime(binaries[client], root / 'client')
            with MixedServer(daemon, cli, client == java).running() as server:
                pair = versions(server, client, host)
                history(server, spec)
                pid = archives(server, runtime(binaries[host], root / 'packer'))
                schedule(server, pid)
                secrets(server, pid)
                backfill(server)
            authentication(runtime(binaries[host], root / 'auth-server'),
                           runtime(binaries[client], root / 'auth-client'), client == java)
        observed.append(pair)
        print(f'PASS CLI {client} -> server {host}', flush=True)
    expect('completed pairs', sorted(observed), sorted((c, s) for c in binaries for s in binaries))


if __name__ == '__main__':
    try:
        main()
    except (OSError, ValueError, RuntimeError, KeyError, subprocess.TimeoutExpired, http.client.HTTPException) as error:
        sys.exit(f'FAIL: {error}')
