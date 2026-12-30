"""Compare param_set> and param_get> across two projects on isolated backends."""

import argparse
import base64
import contextlib
import http.client
import json
import os
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import time

from prepared import project, push, start
from recovery import finished, postgres, serving, tasks
from run import Digdag, HOST, SESSION, TIMEOUT, expect, outputs, stop

# Unquoted YAML scalars. Java stores the String conversion, not the YAML type.
WRITER = '''timezone: UTC
+save:
  param_set>:
  n: 123
  flag: false
  day: 2016-01-01
'''
READER = '''timezone: UTC
+load:
  param_get>:
  n: n
  flag: flag
  day: day
  missing: missing
+show:
  sh>: |
    echo "n=${n}" > "${outdir}/n.out"
    echo "flag=${flag}" > "${outdir}/flag.out"
    echo "day=${day}" > "${outdir}/day.out"
    echo "missing=${missing}" > "${outdir}/missing.out"
    echo "typeof=${typeof n}" > "${outdir}/typeof.out"
    echo "plus=${n+1}" > "${outdir}/plus.out"
'''
OVERWRITE = '''timezone: UTC
+save:
  param_set>:
  day: 2016-06-15
'''
FIRST = {'n': '123', 'flag': 'false', 'day': '2016-01-01'}
AFTER = dict(FIRST, day='2016-06-15')
READ = {'n': 'n=123', 'flag': 'flag=false', 'day': 'day=2016-01-01',
        'missing': 'missing=', 'typeof': 'typeof=string', 'plus': 'plus=1231'}
STORE = dict(FIRST, missing='')
REREAD = dict(READ, day='day=2016-06-15')


def pg_sql(cluster, bin_dir, statement, database='postgres'):
    props = dict(line.split('=', 1) for line in (cluster / 'server.properties').read_text().splitlines())
    env = dict(HOME=str(cluster), PATH=os.environ['PATH'], LC_ALL='C',
               PGPASSFILE=str(cluster / '.pgpass'))
    return subprocess.check_output(
        [bin_dir / 'psql', '-XAtqw', '-v', 'ON_ERROR_STOP=1', '-h', HOST, '-p', props['database.port'],
         '-U', 'fixture', '-d', database],
        input=statement, env=env, cwd=cluster, text=True, stderr=subprocess.PIPE, timeout=TIMEOUT)


def pg_records(cluster, bin_dir, database):
    rows = {}
    for line in pg_sql(cluster, bin_dir, 'SELECT key, value, value_type, site_id FROM params ORDER BY key',
                       database).splitlines():
        key, value, kind, site = line.split('|')
        expect(key + ' value_type', kind, '0')
        expect(key + ' site_id', site, '0')
        inner = json.loads(value)
        expect(key + ' inner keys', sorted(inner), ['value'])
        expect(key + ' inner type', type(inner['value']).__name__, 'str')
        expect(key + ' raw inner', value, json.dumps({'value': inner['value']}, separators=(',', ':')))
        rows[key] = inner['value']
    return rows


def redis_records(cli):
    keys = sorted(cli('KEYS', '*').splitlines())
    expect('redis keys', keys, ['0:day', '0:flag', '0:n'])
    rows = {}
    for key in keys:
        raw = cli('GET', key)
        body = json.loads(raw)
        expect(key + ' envelope', sorted(body), ['value', 'value_type'])
        expect(key + ' value_type', body['value_type'], 0)
        inner = body['value']
        expect(key + ' inner keys', sorted(inner), ['value'])
        expect(key + ' inner type', type(inner['value']).__name__, 'str')
        rows[key.split(':', 1)[1]] = inner['value']
    return rows


@contextlib.contextmanager
def redis_backend(root, bin_dir):
    with socket.socket() as sock:
        sock.bind((HOST, 0))
        port = sock.getsockname()[1]
    password = os.urandom(18).hex()
    env = dict(PATH=os.environ['PATH'], HOME=str(root), LC_ALL='C')
    settings = write_config(root / 'redis.conf', [
        'bind ' + HOST, f'port {port}', 'save ""', 'appendonly no', 'requirepass ' + password])
    config = write_config(root / 'param.properties', [
        'param_server.type=redis', f'param_server.host={HOST}', f'param_server.port={port}',
        'param_server.ssl=false', 'param_server.password=' + password])

    def cli(*args):
        return subprocess.check_output(
            [bin_dir / 'redis-cli', '-h', HOST, '-p', str(port), '--raw', *args],
            cwd=root, env=dict(env, REDISCLI_AUTH=password), stdin=subprocess.DEVNULL,
            stderr=subprocess.PIPE, text=True, timeout=5)

    log = root / 'redis.log'
    with log.open('w') as output:
        process = subprocess.Popen(
            [bin_dir / 'redis-server', settings], cwd=root, env=env, start_new_session=True,
            stdin=subprocess.DEVNULL, stdout=output, stderr=subprocess.STDOUT)
        try:
            deadline = time.monotonic() + 10
            while process.poll() is None and time.monotonic() < deadline:
                try:
                    info = cli('INFO', 'server')
                except subprocess.CalledProcessError:
                    time.sleep(0.05)
                    continue
                expect('private Redis process', f'process_id:{process.pid}' in info.splitlines(), True)
                break
            else:
                raise RuntimeError('redis not ready\n' + log.read_text()[-1000:])
            yield config, lambda: redis_records(cli)
        finally:
            stop(process)


def write_config(path, lines):
    path.write_text(''.join(line + '\n' for line in lines))
    path.chmod(0o600)
    return path


def local_run(binary, root, folder, workflow, config, out, session=SESSION):
    root.mkdir()
    out.mkdir()
    Digdag(binary, root).cli(folder, 'run', workflow, '--session', session, '-o', str(out / 'state'),
                             '-c', str(config), '-p', f'outdir={out}')
    return outputs(out)


def check_store(api, attempt, expected):
    row, = [task for task in tasks(api, attempt) if task['fullName'].endswith('+load')]
    stored = row.get('storeParams') or {}
    expect('storeParams', stored, expected)


def exercise_local(binary, root, config, records):
    writer = project(root, 'writer', {'writer.dig': WRITER, 'overwrite.dig': OVERWRITE})
    reader = project(root, 'reader', {'reader.dig': READER})
    local_run(binary, root / 'write', writer, 'writer.dig', config, root / 'wout')
    expect('local stored', records(), FIRST)
    expect('local read', local_run(binary, root / 'read', reader, 'reader.dig', config, root / 'rout'), READ)
    local_run(binary, root / 'over', writer, 'overwrite.dig', config, root / 'oout')
    expect('local overwrite', records(), AFTER)
    expect('local reread', local_run(binary, root / 'fresh', reader, 'reader.dig', config, root / 'fout',
                                     session='2016-01-02'), REREAD)


def exercise_server(binary, root, config, records):
    writer = project(root, 'writer', {'writer.dig': WRITER, 'overwrite.dig': OVERWRITE})
    reader = project(root, 'reader', {'reader.dig': READER})
    server_root = root / 'server'
    server_root.mkdir()
    key = base64.b64encode(os.urandom(16)).decode()
    cfg = write_config(server_root / 'server.properties',
                       [*config.read_text().splitlines(), f'digdag.secret-encryption-key={key}'])
    build = Digdag(binary, server_root)
    with serving(build, ['--memory'], '-c', str(cfg)) as (api, _, _):
        push(api, writer)
        push(api, reader)
        finished(api, start(api, writer, 'writer'))
        expect('server stored', records(), FIRST)
        out = server_root / 'sout'
        out.mkdir()
        loaded = start(api, reader, 'reader', '-p', f'outdir={out}')
        finished(api, loaded)
        check_store(api, loaded, STORE)
        expect('server read', outputs(out), READ)
        finished(api, start(api, writer, 'overwrite'))
        expect('server overwrite', records(), AFTER)
        fresh = server_root / 'fout'
        fresh.mkdir()
        reread = start(api, reader, 'reader', '-p', f'outdir={fresh}', when='2016-01-02')
        finished(api, reread)
        expect('new reader session', reread['sessionId'] != loaded['sessionId'], True)
        check_store(api, reread, dict(AFTER, missing=''))
        check_store(api, loaded, STORE)
        expect('server reread', outputs(fresh), REREAD)


@contextlib.contextmanager
def postgres_backend(root, bin_dir):
    cluster = root / 'pg'
    cluster.mkdir()
    with postgres(cluster, bin_dir):
        with (cluster / '.pgpass').open('a') as file:
            file.write((cluster / '.pgpass').read_text().replace(':postgres:', ':*:'))
        password = os.urandom(18).hex()
        pg_sql(cluster, bin_dir,
               f"CREATE ROLE params LOGIN PASSWORD '{password}'; CREATE DATABASE params OWNER params;"
               "REVOKE ALL ON DATABASE params FROM PUBLIC;")
        props = dict(line.split('=', 1) for line in (cluster / 'server.properties').read_text().splitlines())
        config = write_config(root / 'param.properties', [
            'param_server.type=postgresql', f'param_server.host={HOST}',
            f'param_server.port={props["database.port"]}', 'param_server.database=params',
            'param_server.user=params', f'param_server.password={password}',
            'param_server.maximumPoolSize=2', 'param_server.minimumPoolSize=0'])
        yield config, lambda: pg_records(cluster, bin_dir, 'params')


def run_case(binary, label, backend, mode, pg_bin, redis_bin):
    with tempfile.TemporaryDirectory(prefix='digdag-parameters-', dir='/tmp') as tmp:
        root = Path(tmp)
        starter = postgres_backend if backend == 'postgresql' else redis_backend
        bin_dir = pg_bin if backend == 'postgresql' else redis_bin
        with starter(root, bin_dir) as (config, records):
            print(f'  {label} {mode} {backend}', flush=True)
            if mode == 'local':
                exercise_local(binary, root, config, records)
            else:
                exercise_server(binary, root, config, records)
            print(f'  PASS {label} {mode} {backend}', flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('jar', type=Path)
    parser.add_argument('native', type=Path)
    parser.add_argument('--pg-bin', type=Path, required=True)
    parser.add_argument('--redis-bin', type=Path, required=True)
    args = parser.parse_args()
    java, go = args.jar.resolve(strict=True), args.native.resolve(strict=True)
    if java.suffix != '.jar' or go.suffix == '.jar' or java.samefile(go):
        parser.error('expected a Java reference jar and a distinct Go executable')
    pg_bin, redis_bin = args.pg_bin.resolve(strict=True), args.redis_bin.resolve(strict=True)
    for binary, label in ((java, 'java'), (go, 'go')):
        print(f'{binary} | local + server --memory | PostgreSQL + Redis | UTC {SESSION}', flush=True)
        for backend in ('postgresql', 'redis'):
            for mode in ('local', 'server'):
                run_case(binary, label, backend, mode, pg_bin, redis_bin)
    print('PASS param_set>/param_get> scalars, missing keys, overwrites and shared backends')


if __name__ == '__main__':
    try:
        main()
    except (OSError, ValueError, KeyError, RuntimeError, http.client.HTTPException, subprocess.SubprocessError) as error:
        sys.exit(f'FAIL: {error}')
