"""Check pg> results and the read-only boundary on a disposable PostgreSQL cluster."""

import argparse
import base64
import http.client
import os
from pathlib import Path
import subprocess
import sys
import tempfile

from prepared import project, push, start
from recovery import finished, postgres, serving, tasks
from run import Digdag, HOST, SESSION, TIMEOUT, expect, outputs


ROWS = [dict(dec=1.25, big=9007199254740993, ts=1451617200000, missing=None),
        dict(dec=0.1, big=9007199254740995, ts=1465965000000, missing=None)]
# JS rounds on both builds. These files alone cannot prove the store is exact.
FIRST = dict(dec='1.25', big='9007199254740992', big_plus='9007199254740992',
             ts='1451617200000', missing='')
FILES = {'first': FIRST, 'all': dict(FIRST, length='2', big2_plus='9007199254740996')}


def workflow(mode):
    value = 'pg.last_results' + ('[0]' if mode == 'all' else '')
    fields = dict(dec=value + '.dec', big=value + '.big', big_plus=value + '.big + 1',
                  ts=value + '.ts', missing=value + '.missing')
    if mode == 'all':
        fields.update(length='pg.last_results.length', big2_plus='pg.last_results[1].big + 1')
    return ('timezone: UTC\n+query:\n'
            '  pg>: {data: "SELECT dec, big, ts, missing FROM samples ORDER BY id"}\n'
            f'  store_last_results: {mode}\n+record:\n  sh>: |\n' + ''.join(
                f'    echo "${{{expr}}}" > ${{outdir}}/{field}.out\n' for field, expr in fields.items()))


WRITE = """timezone: UTC
+query:
  pg>: {data: "INSERT INTO sink(id) VALUES (7) RETURNING id"}
  store_last_results: first
+after:
  sh>: echo "${pg.last_results.id}" > ${outdir}/after.out
"""


def exercise(build, cluster, bin_dir, name):
    java = build.command[0] == 'java'
    config = dict(line.split('=', 1) for line in (cluster / 'server.properties').read_text().splitlines())
    port = config['database.port']
    env = dict(HOME=str(cluster), PATH=os.environ['PATH'], LC_ALL='C', TZ='UTC',
               PGPASSFILE=str(cluster / '.pgpass'))

    def sql(statement, database=name):
        # Keep the generated login password off argv and out of exceptions.
        return subprocess.check_output(
            [bin_dir / 'psql', '-XAtqw', '-v', 'ON_ERROR_STOP=1', '-h', HOST, '-p', port,
             '-U', 'fixture', '-d', database], input=statement, env=env, cwd=cluster,
            text=True, stderr=subprocess.PIPE, timeout=TIMEOUT).splitlines()

    password = os.urandom(18).hex()
    sql(f"CREATE ROLE {name} LOGIN PASSWORD '{password}'; CREATE DATABASE {name};"
        f'REVOKE ALL ON DATABASE {name} FROM PUBLIC; GRANT CONNECT ON DATABASE {name} TO {name};', 'postgres')
    # The restricted role may insert: an empty sink must prove a read-only
    # transaction, not missing grants. Neither history store uses this database.
    sql('CREATE TABLE samples (id int PRIMARY KEY, dec numeric, big numeric, ts timestamptz, missing text);'
        "INSERT INTO samples VALUES (1,1.25,9007199254740993,'2016-01-01 12:00:00+09',NULL),"
        " (2,0.1,9007199254740995,'2016-06-15 00:30:00-04',NULL);"
        f'CREATE TABLE sink (id int); GRANT SELECT ON samples TO {name}; GRANT SELECT, INSERT ON sink TO {name};')
    original = sql("SELECT dec, big, ts AT TIME ZONE 'UTC', missing IS NULL FROM samples ORDER BY id")
    expect('source', original, ['1.25|9007199254740993|2016-01-01 03:00:00|t',
                                '0.1|9007199254740995|2016-06-15 04:30:00|t'])
    pg = dict(host=HOST, port=port, database=name, user=name, password=password)
    local = build.root / 'local.properties'
    local.write_text(''.join(f'secrets.pg.{key}={value}\n' for key, value in pg.items()))
    local.chmod(0o600)
    definitions = {mode + '.dig': workflow(mode) for mode in FILES}
    definitions['write.dig'] = WRITE
    folder = project(build.root, 'numbers', definitions)
    expected = {**FILES, 'write': {'after': '7'} if java else {}}
    for mode, markers in expected.items():
        out = build.root / ('local-' + mode)
        out.mkdir()
        refuse = mode == 'write' and not java
        text = build.cli(folder, 'run', mode + '.dig', '--session', SESSION, '-o', str(out / 'state'),
                         '-c', str(local), '-p', f'outdir={out}', code=1 if refuse else 0)
        if refuse:
            expect('local refusal reason', 'pg> read-only query failed' in text, True)
        expect('local ' + mode, outputs(out), markers)
    expect('local sink', sql('SELECT id FROM sink'), ['7'] if java else [])
    sql('TRUNCATE sink')
    key = base64.b64encode(os.urandom(16)).decode()
    cfg = build.root / 'server.properties'
    cfg.write_text(f'digdag.secret-encryption-key={key}\n')
    cfg.chmod(0o600)
    with serving(build, ['--memory'], '-c', str(cfg)) as (api, _, _):
        push(api, project(build.root, 'published', definitions))
        info, = api.api('projects')['projects']
        for key, value in pg.items():
            api.api(f'projects/{info["id"]}/secrets/pg.{key}', {'value': value})
        for mode, markers in expected.items():
            out = build.root / ('server-' + mode)
            out.mkdir()
            refuse = mode == 'write' and not java
            a = start(api, build.root / 'published', mode, '-p', f'outdir={out}')
            finished(api, a, success=not refuse)
            row, = [t for t in tasks(api, a) if t['fullName'] == f'+{mode}+query']
            expect('server ' + mode, outputs(out), markers)
            if refuse:
                expect('server refusal reason', 'pg> read-only query failed' in row['error']['message'], True)
                expect('no result on failure', row.get('storeParams') or {}, {})
            else:
                stored = row['storeParams']['pg']['last_results']
                expect('stored ' + mode, stored, {'first': ROWS[0], 'all': ROWS, 'write': {'id': 7}}[mode])
                if mode in FILES:
                    for item in stored if mode == 'all' else [stored]:
                        expect('integer JSON', type(item['big']), int)
                    print(f'  PASS {mode} store={stored} local/server files={markers}', flush=True)
    expect('server sink', sql('SELECT id FROM sink'), ['7'] if java else [])
    print(f'  PASS INSERT RETURNING: local and server rows per execution={int(java)}', flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('jar', type=Path)
    parser.add_argument('native', type=Path)
    parser.add_argument('--pg-bin', type=Path, required=True)
    args = parser.parse_args()
    java, go = args.jar.resolve(strict=True), args.native.resolve(strict=True)
    if java.suffix != '.jar' or go.suffix == '.jar' or java.samefile(go):
        parser.error('expected a Java reference jar and a distinct Go executable')
    bin_dir = args.pg_bin.resolve(strict=True)
    with tempfile.TemporaryDirectory(prefix='digdag-pg-results-', dir='/tmp') as tmp:
        cluster = Path(tmp)
        with postgres(cluster, bin_dir):
            with (cluster / '.pgpass').open('a') as file:
                file.write((cluster / '.pgpass').read_text().replace(':postgres:', ':*:'))
            for binary, name in ((java, 'wf_java'), (go, 'wf_go')):
                root = cluster / name
                root.mkdir()
                print(f'{binary} | local + server --memory | private PostgreSQL | UTC {SESSION}', flush=True)
                exercise(Digdag(binary, root), cluster, bin_dir, name)


if __name__ == '__main__':
    try:
        main()
    except (OSError, ValueError, KeyError, RuntimeError, http.client.HTTPException, subprocess.SubprocessError) as error:
        sys.exit(f'FAIL: {error}')
