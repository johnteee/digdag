"""Compare PyIT task logs, failure messages and handler effects, Java then Go."""

import argparse
import gzip
import hashlib
import http.client
from pathlib import Path
import re
import subprocess
import sys
import tempfile
from urllib.parse import quote

from prepared import project, push, start
from recovery import finished, serving, tasks
from run import Digdag, FIXTURES, HOST, SESSION, expect


SOURCES = {
    'stacktrace_python.dig': '83928b77e9d21ba35ee4e80fb626ebd428372ab89c567c0bb181893b45622692',
    'syntax_error_python.dig': '40d85d0ce8137db4e206ec7252f841f67e2ba7f6f1fc802a4f556905246e6f9e',
    'dup_module.dig': '374bf3a52937cab73f21bbc10d011c1cda7128da6b94fd891e3d85523a4997ce',
    'scripts/__init__.py': 'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855',
    'scripts/stacktrace.py': '1a87d522da0ae9c8ab7e657d1c8c50ab9d22affd689da92a88cc5d48dd787419',
    'scripts/syntax_error.py': 'b9772ce18f4e83a3e46ca505dbd03173a605fd952f87b4c8e921b90bd0b4af20',
    'scripts/tokenize.py': '748b838497bd0686dbaa0a5c58c2a0bc8515fa750f94d89f71185e0df27e0350',
}
CASES = {'stacktrace_python': 'stacktrace', 'syntax_error_python': 'syntax_error', 'dup_module': 'tokenize'}


def source(name):
    data = (FIXTURES / 'py' / name).read_bytes()
    expect('review fixture before dispatch: ' + name, hashlib.sha256(data).hexdigest(), SOURCES[name])
    return data.decode('utf-8')


def materialize(root, name):
    files = {name + '.dig': source(name + '.dig')}
    if name == 'dup_module':
        files['tokenize.py'] = source('scripts/tokenize.py')  # Not under scripts/ in PyIT.
    else:
        for file in ('scripts/__init__.py', f'scripts/{CASES[name]}.py'):
            files[file] = source(file)
    return project(root, name, files)


def decode(data):
    if data.startswith(b'\x1f\x8b'):
        data = gzip.decompress(data)
    return data.decode('utf-8')


def task_logs(server, attempt_id):
    files = server.api(f'logs/{attempt_id}/files?direct_download=false')['files']
    for handle in files:
        name = quote(handle['fileName'], safe='')
        conn = http.client.HTTPConnection(HOST, server.port, timeout=5)
        try:
            conn.request('GET', f'/api/logs/{attempt_id}/files/{name}')
            reply = conn.getresponse()
            expect('log download ' + name, reply.status, 200)
            yield decode(reply.read())
        finally:
            conn.close()


def inspect(name, message, logs):
    # Check the actual exception, not the interpreter's stderr or echo> preview.
    if not message.startswith('Python command failed with code 1\nError messages from python: '):
        raise ValueError(f'{name}: wrong Python failure: {message}')
    if not message.endswith(' (runtime)') or '\n\tfrom Traceback ' not in message:
        raise ValueError(f'{name}: missing traceback or runtime marker: {message}')
    reason = message.removesuffix(' (runtime)')
    if not re.search(r'\[ERROR\] [^\n]*Task failed with unexpected error: ' + re.escape(reason) + r'\n', logs):
        raise ValueError(f'{name}: ordinary task log lost the exception reason: {logs[-2600:]}')
    echoes = re.findall(r'^ERROR_MESSAGE_BEGIN (.*?) ERROR_MESSAGE_END$', logs, re.M | re.S)
    expect(name + ' _error echo', echoes, [message] if name == 'stacktrace_python' else [])
    if name == 'stacktrace_python':
        expect('raised exception', 'my error message (MyError)' in message and ', in run' in message, True)
    elif name == 'syntax_error_python':
        expect('syntax error', '(SyntaxError)' in message and 'syntax_error.py' in message, True)
    elif 'duplicate module name with standard library' not in message:
        # On newer interpreters stdlib tokenize can already be loaded.
        expect('duplicate module', "Module 'tokenize' has no attribute 'main' (AttributeError)" in message, True)
        print('  NOTE tokenize.main: AttributeError, not the older PyIT SystemExit hint', flush=True)
    # Retain file names, source lines, frame order, whitespace and exception text.
    return re.sub(r'File "(?:/private)?/tmp/[^"\n]*/([^/"\n]+)"', r'File "\1"', message)


def exercise(binary, python):
    java = binary.suffix == '.jar'
    print(f'{binary} | UTC | python {python}', flush=True)
    results = {}
    with tempfile.TemporaryDirectory(prefix='digdag-python-errors-', dir='/tmp') as tmp:
        root = Path(tmp)
        build = Digdag(binary, root)
        for name in CASES:
            task = '+' + name + '+' + (name if name == 'stacktrace_python' else 'task1')
            folder = materialize(root, name)
            logdir = root / ('logs-' + name)
            text = build.cli(folder, 'run', name + '.dig', '--session', SESSION, '-o', 'state',
                             '--task-log', str(logdir), '-p', 'python=' + python, code=1)
            # The CLI summary layout intentionally differs; compare its contents.
            pattern = (r'^error:\s*\n\s*\* (\+\S+):\n    (.*?)(?:\n\nTask state is saved|\Z)' if java
                       else r'^error: (\+\S+): (.*)\Z')
            match = re.search(pattern, text, re.M | re.S)
            if not match:
                raise ValueError('missing failed-task summary: ' + text[-1500:])
            expect('failed task', match[1], task)
            logs = '\n'.join(decode(p.read_bytes()) for p in logdir.rglob('*') if p.is_file())
            results['local/' + name] = inspect(name, match[2].rstrip(), logs)
            print('  PASS local ' + name, flush=True)
        published = root / 'published'
        published.mkdir()
        with serving(build, ['--memory'], '-Xlog-server.type=local',
                     f'-Xlog-server.local.path={root}/logs') as (server, _, _):
            for name in CASES:
                folder = materialize(published, name)
                push(server, folder)
                a = finished(server, start(server, folder, name, '-p', 'python=' + python), success=False)
                rows = tasks(server, a)
                failed, = [row for row in rows if row['state'] == 'error']
                expect('failed task', failed['fullName'], '+' + name + '+' + (name if name == 'stacktrace_python' else 'task1'))
                handlers = [row['state'] for row in rows if '^error' in row['fullName']]
                expect('handler state', handlers, ['success'] if name == 'stacktrace_python' else [])
                logs = '\n'.join(task_logs(server, a['id']))
                message = inspect(name, failed['error']['message'], logs)
                states = sorted((r['fullName'], r['state']) for r in rows if 'failure-alert' not in r['fullName'])
                results['server/' + name] = message, states
                print('  PASS server ' + name, flush=True)
    return results


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('jar', type=Path)
    parser.add_argument('native', type=Path)
    parser.add_argument('--python', type=Path, default=Path(sys.executable))
    args = parser.parse_args()
    java, go = args.jar.resolve(strict=True), args.native.resolve(strict=True)
    if java.suffix != '.jar' or go.suffix == '.jar' or java.samefile(go):
        parser.error('expected a Java reference jar and a distinct Go executable')
    python = str(args.python.resolve(strict=True))
    baseline = exercise(java, python)
    candidate = exercise(go, python)
    for key, value in baseline.items():
        expect(key + ' failure', candidate[key], value)
    print('PASS Python failure messages, ordinary logs, handler output and task state')


if __name__ == '__main__':
    try:
        main()
    except (OSError, ValueError, KeyError, RuntimeError, http.client.HTTPException, subprocess.SubprocessError) as error:
        sys.exit(f'FAIL: {error}')
