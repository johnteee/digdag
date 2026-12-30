"""Check a timezone-only schedule update after one timer admission."""

import argparse
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta, timezone
import http.client
from pathlib import Path
import subprocess
import sys
import tempfile
from zoneinfo import ZoneInfo

from admission import publish
from recovery import finished, serving, wait_for
from run import Digdag, expect

KATHMANDU = ZoneInfo('Asia/Kathmandu')
UTC = timezone.utc
NAMES = ('shift', 'hold')
# Two-minute timers, with 30 seconds of slack for startup or completion.
PERIOD = timedelta(minutes=2)
TIMER_TIMEOUT = 150


def instant(text):
    return datetime.fromisoformat(text.replace('Z', '+00:00'))


def workflow(zone, marker):
    return (f'timezone: {zone}\nschedule:\n  minutes_interval>: 2\n+mark:\n'
            f'  sh>: echo "${{session_time}} ${{session_tz_offset}} ${{timezone}}" >> "{marker}"\n')


def files(root, zones):
    return {name + '.dig': workflow(zones[name], root / (name + '.runs')) for name in NAMES}


def marks(root):
    return {name: path.read_text().splitlines() if (path := root / (name + '.runs')).exists() else []
            for name in NAMES}


def snapshot(server):
    workflows = {row['name']: row for row in server.api('workflows')['workflows']}
    schedules = {row['workflow']['name']: row for row in server.api('schedules')['schedules']}
    if sorted(workflows) != sorted(NAMES) or sorted(schedules) != sorted(NAMES):
        return None
    return workflows, schedules


def attempts(server):
    return server.api('attempts?include_retried=true')['attempts']


def by_workflow(rows):
    grouped = {name: [] for name in NAMES}
    for row in rows:
        grouped[row['workflow']['name']].append(row)
    for name in NAMES:
        grouped[name].sort(key=lambda row: instant(row['sessionTime']))
    return grouped


def even_minute(when, zone):
    local = when.astimezone(zone)
    expect('session offset', when.utcoffset(), local.utcoffset())
    expect('aligned session', (local.second, local.microsecond, local.minute % 2), (0, 0, 0))


def cursor(row):
    return instant(row['nextRunTime']), instant(row['nextScheduleTime'])


def check_marker(line, session, offset, zone):
    expect('marker', line, f'{session} {offset} {zone}')


def scenario(server, root, mode, republish):
    workflows, schedules = wait_for('published schedules', lambda: snapshot(server), lambda pair: pair is not None)
    ids = {name: schedules[name]['id'] for name in NAMES}
    first_rev = {name: workflows[name]['revision'] for name in NAMES}
    for name in NAMES:
        expect(name + ' initial timezone', workflows[name]['timezone'], 'Asia/Kathmandu')
        run_at, session_at = cursor(schedules[name])
        expect(name + ' initial run equals session', run_at, session_at)
        even_minute(session_at, KATHMANDU)

    def admitted(count):
        rows = wait_for(f'{count} admissions per workflow', lambda: attempts(server),
                        lambda rows: len(rows) >= count * len(NAMES) and all(row['done'] for row in rows),
                        timeout=TIMER_TIMEOUT, interval=0.5)
        grouped = by_workflow(rows)
        for name in NAMES:
            expect(name + ' admissions', len(grouped[name]), count)
        return grouped, marks(root)

    grouped, written = admitted(1)
    first = {}
    for name in NAMES:
        row = finished(server, grouped[name][0])
        first[name] = row
        session = instant(row['sessionTime'])
        even_minute(session, KATHMANDU)
        expect(name + ' first marker count', len(written[name]), 1)
        check_marker(written[name][0], row['sessionTime'], '+0545', 'Asia/Kathmandu')
        expect(name + ' first workflow', row['workflow']['id'], workflows[name]['id'])
    expect('shared first session', instant(first['shift']['sessionTime']), instant(first['hold']['sessionTime']))
    expect('distinct first sessions', first['shift']['sessionId'] != first['hold']['sessionId'], True)

    workflows, schedules = snapshot(server)
    held_next = {name: cursor(schedules[name]) for name in NAMES}
    last = instant(first['shift']['sessionTime'])
    for name in NAMES:
        expect(name + ' cursor after first', held_next[name], (last + PERIOD, last + PERIOD))
    # Kathmandu's 45-minute offset puts the first admission on an odd UTC minute.
    # Realigning to an even UTC minute must preempt the unchanged timer by one minute.
    proposed_shift = last.astimezone(UTC) + timedelta(minutes=1)
    even_minute(proposed_shift, UTC)
    remain = proposed_shift - datetime.now(UTC)
    if remain < timedelta(seconds=25):
        raise TimeoutError(f'reload window {remain.total_seconds():.1f}s before {proposed_shift.isoformat()}')

    republish()
    workflows, schedules = wait_for(
        'timezone revision registered', lambda: snapshot(server),
        lambda pair: pair is not None and pair[0]['shift']['timezone'] == 'UTC'
        and pair[0]['shift']['revision'] != first_rev['shift'], timeout=20, interval=0.2)
    registered = datetime.now(UTC)
    expect('reload before next shift period', registered < proposed_shift, True)
    expect('hold timezone unchanged', workflows['hold']['timezone'], 'Asia/Kathmandu')
    for name in NAMES:
        expect(name + ' stable schedule id', schedules[name]['id'], ids[name])
        expect(name + ' still enabled', schedules[name]['disabledAt'], None)
        expect(name + ' new revision', workflows[name]['revision'] != first_rev[name], True)
        expect(name + ' scheduled revision', schedules[name]['workflow']['id'], workflows[name]['id'])
    hold_run, hold_session = cursor(schedules['hold'])
    shift_run, shift_session = cursor(schedules['shift'])
    expect('hold proposed session preserved', hold_session, held_next['hold'][1])
    expect('hold proposed run preserved', hold_run, held_next['hold'][0])
    expect('shift proposed session', shift_session, proposed_shift)
    expect('shift proposed run', shift_run, proposed_shift)
    even_minute(hold_session, KATHMANDU)
    even_minute(shift_session, UTC)
    expect('no extra admission during reload',
           sorted(row['id'] for row in attempts(server)),
           sorted((first['hold']['id'], first['shift']['id'])))

    grouped, written = admitted(2)
    _, schedules = snapshot(server)
    second = {}
    for name, want, zone, stamp in [('shift', proposed_shift, UTC, '+0000'),
                                     ('hold', last + PERIOD, KATHMANDU, '+0545')]:
        previous, current = grouped[name]
        for key in ('id', 'sessionId', 'sessionTime', 'workflow'):
            expect(name + ' prior ' + key, previous[key], first[name][key])
        row = finished(server, current)
        second[name] = row
        session = instant(row['sessionTime'])
        even_minute(session, zone)
        expect(name + ' second session', session, want)
        expect(name + ' executed predecessor', row['params']['last_executed_session_time'],
               last.astimezone(zone).isoformat())
        expect(name + ' second workflow', row['workflow']['id'], workflows[name]['id'])
        expect(name + ' distinct session', row['sessionId'] != first[name]['sessionId'], True)
        expect(name + ' marker count', len(written[name]), 2)
        check_marker(written[name][0], first[name]['sessionTime'], '+0545', 'Asia/Kathmandu')
        check_marker(written[name][1], row['sessionTime'], stamp, str(zone))
        run_at, session_at = cursor(schedules[name])
        even_minute(session_at, zone)
        expect(name + ' later run equals session', run_at, session_at)
        expect(name + ' later cursor', session_at, session + PERIOD)
        expect(name + ' stable schedule id', schedules[name]['id'], ids[name])
    expect('shifted session differs from control', instant(second['shift']['sessionTime']),
           instant(second['hold']['sessionTime']) - timedelta(minutes=1))
    return (f'{mode} first={first["shift"]["sessionTime"]} '
            f'shift={second["shift"]["sessionTime"]} hold={second["hold"]["sessionTime"]} '
            f'ids={ids["shift"]}/{ids["hold"]} markers={written}')


def server_case(binary):
    with tempfile.TemporaryDirectory(prefix='digdag-rezoning-', dir='/tmp') as tmp:
        root = Path(tmp)
        zones = {name: 'Asia/Kathmandu' for name in NAMES}
        with serving(Digdag(binary, root), ['--memory']) as (server, _, _):
            publish(server, 'timers', 'one', files(root, zones))

            def republish():
                publish(server, 'timers', 'two', files(root, {'shift': 'UTC', 'hold': 'Asia/Kathmandu'}))

            return scenario(server, root, 'server', republish)


def scheduler_case(binary):
    with tempfile.TemporaryDirectory(prefix='digdag-rezoning-', dir='/tmp') as tmp:
        root = Path(tmp)
        project = root / 'project'
        project.mkdir()
        for name, text in files(root, {n: 'Asia/Kathmandu' for n in NAMES}).items():
            (project / name).write_text(text)
        with serving(Digdag(binary, root), ['--memory'], '--project', str(project),
                     command='scheduler') as (server, _, _):
            def republish():
                update = root / 'update'
                update.write_text(workflow('UTC', root / 'shift.runs'))
                update.replace(project / 'shift.dig')

            return scenario(server, root, 'scheduler', republish)


def exercise(binary, mode):
    return (server_case if mode == 'server' else scheduler_case)(binary)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('jar', type=Path)
    parser.add_argument('native', type=Path)
    args = parser.parse_args()
    java, go = args.jar.resolve(strict=True), args.native.resolve(strict=True)
    if java.suffix != '.jar' or go.suffix == '.jar' or java.samefile(go):
        parser.error('expected a Java reference jar and a distinct Go executable')
    jobs = [(binary, mode) for binary in (java, go) for mode in ('server', 'scheduler')]
    with ThreadPoolExecutor(max_workers=4) as pool:
        futures = [pool.submit(exercise, binary, mode) for binary, mode in jobs]
        for (binary, mode), future in zip(jobs, futures):
            print(f'{binary} | {mode} | --memory | timezone reload', flush=True)
            print('  PASS ' + future.result(), flush=True)


if __name__ == '__main__':
    try:
        main()
    except (OSError, ValueError, RuntimeError, KeyError, http.client.HTTPException, subprocess.SubprocessError) as error:
        sys.exit(f'FAIL: {error}')
