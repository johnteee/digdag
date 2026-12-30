"""Check start/retry receipts and stored parameters with both clients on each server."""

import argparse
from datetime import datetime, timedelta, timezone
import http.client
import json
from pathlib import Path
import re
import subprocess
import sys
import tempfile

from prepared import project, push
from recovery import finished, serving, tasks
from run import Digdag, SESSION, TIMEOUT, expect

START_PARAMS = {'color': 'blue', 'count': '3'}
OVERRIDE = {'color': 'red', 'count': '3', 'extra': 'yes'}


def check_receipt(stdout, stderr, program, formatted, name, when, retry, params, row):
    dry = row is None
    if dry and not formatted:
        expect('default preview stderr', stderr, '')
        expect('default preview', stdout, f'Session attempt (dry run):\n  project: {name}\n'
               f'  workflow: job\n  session time: {when}T00:00:00Z\n')
        return
    if dry:
        sid = aid = uuid = '(dry run)'
    else:
        sid, aid, uuid = row['sessionId'], row['id'], row['sessionUuid']
        created = datetime.fromisoformat(row['createdAt'].replace('Z', '+00:00'))
    heading = 'Session attempt:' if dry else 'Started a session attempt:'
    # The two Java-style clients run in Taipei. The dry request is an Instant;
    # an accepted attempt retains the workflow's UTC session offset.
    session = when + 'T00:00:00+00:00'
    if formatted:
        session = when + (' 08:00:00 +0800' if dry else ' 00:00:00 +0000')
    text = (f'{heading}\n  session id: {sid}\n  attempt id: {aid}\n  uuid: {uuid}\n'
            f'  project: {name}\n  workflow: job\n  session time: {session}\n  retry attempt name: {retry or ""}\n')
    hints = ''
    if formatted:
        # -p argument map order need not be identical between clients.
        raw, = re.findall(r'^  params: (.*)$', stdout, re.M)
        expect('receipt parameters', json.loads(raw), params)
        text += f'  params: {raw}\n'
        if dry:
            hints = 'Session attempt is not started.\n'
        else:
            local = created.astimezone(timezone(timedelta(hours=8)))
            text += f'  created at: {local:%Y-%m-%d %H:%M:%S %z}\n'
            hints = (f'* Use `{program} session {sid}` to show session status.\n'
                     f'* Use `{program} task {aid}` and `{program} log {aid}` to show task status and logs.\n')
        text += '\n'
    else:
        text += f'  created at: {created:%Y-%m-%dT%H:%M:%SZ}\n'
    expect('receipt stdout', stdout, text)
    expect('receipt stderr', stderr, hints)


def exercise(server, client, name, flags=()):
    java = client.command[0] == 'java'
    program = 'digdag' if java else 'digdag-go'
    formatted = java or bool(flags)
    if formatted:
        client.env['TZ'] = 'Asia/Taipei'
    push(server, project(server.digdag.root, name, {'job.dig': 'timezone: UTC\n+show: {echo>: done}\n'}))

    def history():
        return server.api('attempts?include_retried=true')['attempts']

    def invoke(action, *args, code=0):
        result = subprocess.run([*client.command, action, '-e', server.endpoint, *args],
                                cwd=client.root, env=client.env, stdin=subprocess.DEVNULL,
                                capture_output=True, text=True, timeout=TIMEOUT)
        expect(f'{action} {args} exit: {result.stderr}', result.returncode, code)
        err = result.stderr
        # Unknown options fail in the Java argument parser, before normal CLI startup.
        if java and not (action == 'retry' and '--dry-run' in args):
            banner = re.search(r'^.*: Digdag v0\.10\.6-SNAPSHOT\n', err, re.M)
            if not banner:
                raise ValueError('missing Java version banner: ' + err)
            err = err[banner.end():]
        return result.stdout, err

    def submit(params, *args, when=SESSION, source=None, retry=None, dry=False, conflict=None):
        before = history()
        if source:
            command = ['retry', source['id'], '--latest-revision', '--all', '--name', retry]
        else:
            command = ['start', name, 'job', '--session', when]
            if retry:
                command.extend(['--retry', retry])
            if dry:
                command.append('--dry-run')
        out, err = invoke(*command, *args, *flags, code=1 if conflict else 0)
        if dry or conflict:
            expect('no writes on preview/conflict', history(), before)
        if conflict:
            expect('conflict stdout', out, '')
            if source and java:
                body = json.loads(err.split('Request conflicted:', 1)[1].strip())
                for key in ('id', 'sessionId', 'retryAttemptName', 'params'):
                    expect('Java retry conflict ' + key, body[key], conflict[key])
            else:
                for part in (f'session_id={conflict["sessionId"]}', f'attempt_id={conflict["id"]}',
                             f'session_time={when}T00:00Z', f'retry {conflict["id"]} --latest-revision --all'):
                    expect('conflict diagnostic ' + part, part in err, True)
                expect('no conflict parameter dump', any(s in err for s in ('params', 'blue', 'red', 'changed')), False)
            return
        row = None
        if not dry:
            aid, = re.findall(r'^  attempt id: (\d+)$', out, re.M)
            row = finished(server, server.api('attempts/' + aid))
            expect('one new attempt', history(), [row, *before])
            expect('stored identity', (row['project']['name'], row['workflow']['name'], row['sessionTime']),
                   (name, 'job', when + 'T00:00:00+00:00'))
            expect('stored params and name', (row['params'], row['retryAttemptName']), (params, retry))
            expect('completed task', [t['state'] for t in tasks(server, row)[1:]], ['success'])
            if source:
                expect('same session', (row['sessionId'], row['sessionUuid']), (source['sessionId'], source['sessionUuid']))
                expect('distinct retry', aid != source['id'], True)
        check_receipt(out, err, program, formatted, name, when, retry, params, row)
        return row

    inputs = ('-p', 'color=blue', '-p', 'count=3')
    submit(START_PARAMS, *inputs, dry=True, retry='preview')
    start = submit(START_PARAMS, *inputs)
    submit({}, dry=True)  # A preview neither reserves nor checks the session.
    submit(None, '-p', 'color=changed', conflict=start)
    inherited = submit(START_PARAMS, source=start, retry='again')
    overridden = submit(OVERRIDE, '-p', 'color=red', '-p', 'extra=yes', source=inherited, retry='override')
    last = submit(OVERRIDE, source=overridden, retry='empty')
    submit(None, '-p', 'color=changed', source=last, retry='again', conflict=inherited)
    expect('latest named retry', server.api('sessions/' + start['sessionId'])['lastAttempt']['id'], last['id'])
    submit({}, when='2016-01-02')

    before = history()
    java_host = server.digdag.command[0] == 'java'
    out, err = invoke('retry', last['id'], '--name', 'preview', '--latest-revision', '--all', '--dry-run',
                      *flags, code=1 if java or java_host or flags else 0)
    expect('no retry preview writes', history(), before)
    if java or java_host or flags:
        reason = 'Unknown option: --dry-run' if java else ('omit --format' if flags else 'HTTP 405')
        expect('unsupported retry preview', (out, reason in err), ('', True))
    else:
        plan = json.loads(out)
        expect('Go-only preview', (err, plan['mode'], plan['candidates']), ('', 'all', []))
    print(f'  PASS {program} {" ".join(flags)}: start, preview, retry inheritance/override, conflicts and history', flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('jar', type=Path)
    parser.add_argument('native', type=Path)
    args = parser.parse_args()
    java, go = args.jar.resolve(strict=True), args.native.resolve(strict=True)
    if java.suffix != '.jar' or go.suffix == '.jar' or java.samefile(go):
        parser.error('expected a Java reference jar and a distinct Go executable')
    for binary in (java, go):
        print(f'{binary} | --memory | UTC server | Asia/Taipei Java output, UTC Go default', flush=True)
        with tempfile.TemporaryDirectory(prefix='digdag-receipts-', dir='/tmp') as tmp:
            root = Path(tmp)
            with serving(Digdag(binary, root), ['--memory']) as (server, _, _):
                for name, cli, flags in (('reference', java, ()), ('native', go, ()),
                                         ('formatted', go, ('--format', 'java'))):
                    client = root / (name + '-client')
                    client.mkdir()
                    exercise(server, Digdag(cli, client), name, flags)


if __name__ == '__main__':
    try:
        main()
    except (OSError, ValueError, RuntimeError, KeyError, http.client.HTTPException, subprocess.SubprocessError) as error:
        sys.exit(f'FAIL: {error}')
