"""Compare skip_on_overtime after a kill or attempt timeout, with and without workers."""

import argparse
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta, timezone
import http.client
from pathlib import Path
import subprocess
import sys
import tempfile

from admission import publish, request
from recovery import finished, serving, tasks, wait_for
from run import Digdag, expect


def scenario(server, held, ttl):
    root = server.digdag.root
    java = server.digdag.command[0] == 'java'
    trace, release = root / 'effects', root / 'release'
    # Gate the first command, not the scheduler. A second command can finish
    # before release only if it really overlaps the first one on Java.
    body = f'''
+work:
  sh>: |
    echo "start $session_time" >> {trace}
    if mkdir {root}/first 2>/dev/null; then
      n=0
      while [ ! -f {release} ]; do
        n=$((n+1)); [ "$n" -lt 600 ] || exit 1
        sleep 0.05
      done
    fi
    echo "end $session_time" >> {trace}
'''
    names = ('job', 'uncanceled', 'noskip') if held and not ttl else ('job',)
    files = {name + '.dig': 'timezone: UTC\nschedule:\n  seconds_interval>: 5\n'
             + '  skip_on_overtime: ' + ('false' if name == 'noskip' else 'true') + body for name in names}
    # Leave a full interval for observing the first command and the TTL reaper.
    start = datetime.now(timezone.utc) + timedelta(seconds=2)
    publish(server, 'timers', 'one', files, schedule_from=start.strftime('%Y-%m-%dT%H:%M:%SZ'))

    def effects():
        return trace.read_text().splitlines() if trace.exists() else []

    def attempts():
        return server.api('attempts?include_retried=true')['attempts']

    def cursors():
        return {s['workflow']['name']: s for s in server.api('schedules')['schedules']}

    def ready(rows):
        return (len(rows) >= len(names) and (held or effects())
                and all(tasks(server, row)[-1]['state'] == 'running' for row in rows))

    initial = wait_for('first tasks queued or running', attempts, ready)
    expect('initial workflows', sorted(a['workflow']['name'] for a in initial), sorted(names))
    first = {a['workflow']['name']: a for a in initial}
    stamp = first['job']['sessionTime']
    expect('first effects', effects(), [] if held else ['start ' + stamp])
    for name, a in first.items():
        if name == 'uncanceled':
            continue
        path = 'attempts/' + a['id']
        if not ttl:
            _, before = request(server, 'POST', path + '/kill', b'')
            expect('kill returns old snapshot', (before['id'], before['cancelRequested']), (a['id'], False))
        flagged = wait_for('cancellation recorded', lambda: server.api(path),
                           lambda row: row['cancelRequested'] and (held or java or row['done']))
        expect(name + ' done before next tick', flagged['done'], not held and not java)

    # Require a complete, observed cursor transition after the flag. A late
    # observation is not evidence for either admission policy.
    due = datetime.fromisoformat(stamp) + timedelta(seconds=5)
    before = cursors()
    for name in names:
        expect(name + ' next period', datetime.fromisoformat(before[name]['nextScheduleTime']), due)
    wait_for('post-cancel tick', cursors,
             lambda rows: all(datetime.fromisoformat(rows[n]['nextScheduleTime']) > due for n in names))
    for timer in before.values():
        request(server, 'POST', 'schedules/' + timer['id'] + '/disable', b'')
    after = cursors()
    rows = attempts()
    for name, original in first.items():
        expect(name + ' cursor', datetime.fromisoformat(after[name]['nextScheduleTime']), due + timedelta(seconds=5))
        old, = [a for a in rows if a['id'] == original['id']]
        expect(name + ' after tick', (old['sessionTime'], old['cancelRequested'], old['done']),
               (stamp, name != 'uncanceled', not held and not java))
        admitted = name == 'noskip' or name == 'job' and (java or not held)
        period = [a for a in rows if a['workflow']['name'] == name and a['id'] != old['id']]
        expect(name + ' new sessions', [a['sessionTime'] for a in period], [due.isoformat()] if admitted else [])
        if admitted:
            expect(name + ' distinct session', period[0]['sessionId'] != old['sessionId'], True)
            expect(name + ' predecessor', period[0]['params']['last_executed_session_time'], stamp)
    if held:
        expect('queued only', effects(), [])
    else:
        new, = [a for a in rows if a['id'] != first['job']['id']]
        finished(server, new)
        expected = ['start ' + stamp, 'start ' + new['sessionTime'], 'end ' + new['sessionTime']]
        expect('before release', effects(), expected)
        release.touch()
        done = wait_for('canceled command finished', lambda: server.api('attempts/' + first['job']['id']),
                        lambda row: row['done'])
        expect('canceled result', (done['status'], done['success'], done['cancelRequested']), ('killed', False, True))
        expect('final effects', effects(), expected + (['end ' + stamp] if java else []))
        if not java:
            expect('interrupted command', tasks(server, done)[-1]['error']['code'], 'OUTCOME_UNKNOWN')
    return (f'{"held" if held else "live"} {"ttl" if ttl else "kill"} cursor={due.isoformat()} -> '
            f'{after["job"]["nextScheduleTime"]} sessions={sorted((r["workflow"]["name"], r["sessionTime"]) for r in rows)} '
            f'effects={effects()}')


def exercise(binary, held, ttl):
    flags = ['--disable-local-agent'] if held else []
    if ttl:
        flags.extend(['-Xexecutor.attempt_ttl=2s', '-Xexecutor.ttl_reaping_interval=1s'])
    with tempfile.TemporaryDirectory(prefix='digdag-overtime-', dir='/tmp') as tmp:
        with serving(Digdag(binary, Path(tmp)), ['--memory'], *flags) as (server, _, _):
            try:
                return scenario(server, held, ttl)
            finally:
                (Path(tmp) / 'release').touch()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('jar', type=Path)
    parser.add_argument('native', type=Path)
    args = parser.parse_args()
    java, go = args.jar.resolve(strict=True), args.native.resolve(strict=True)
    if java.suffix != '.jar' or go.suffix == '.jar' or java.samefile(go):
        parser.error('expected a Java reference jar and a distinct Go executable')
    for binary in (java, go):
        print(f'{binary} | UTC | --memory | skip_on_overtime', flush=True)
        with ThreadPoolExecutor(max_workers=2) as pool:
            runs = [pool.submit(exercise, binary, held, ttl) for held in (True, False) for ttl in (False, True)]
            for run in runs:
                print('  PASS ' + run.result(), flush=True)


if __name__ == '__main__':
    try:
        main()
    except (OSError, ValueError, RuntimeError, KeyError, http.client.HTTPException, subprocess.SubprocessError) as error:
        sys.exit(f'FAIL: {error}')
