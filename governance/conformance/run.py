"""Run the same Digdag CLI and HTTP scenarios against one or two local builds."""

import argparse
import base64
import contextlib
import functools
import http.client
import http.server
import json
import os
from pathlib import Path
import re
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time

HERE = Path(__file__).resolve().parent
FIXTURES = HERE.parents[1] / 'digdag-tests/src/test/resources/acceptance'
SESSION = '2016-01-01'
HOST = '127.0.0.1'
TIMEOUT = 60


def expect(label, actual, expected):
    if actual != expected or (isinstance(expected, bool) and actual is not expected):
        raise ValueError(f'{label}: expected {expected!r}, got {actual!r}')


def outputs(folder):
    return {p.stem: p.read_text().removesuffix('\n') for p in folder.glob('*.out')}


def stop(process):
    if process.poll() is None:
        os.killpg(process.pid, signal.SIGTERM)
        try:
            process.wait(timeout=5)
        except subprocess.TimeoutExpired:
            os.killpg(process.pid, signal.SIGKILL)
            process.wait()


class Digdag:
    def __init__(self, binary, root):
        self.root = root
        self.home = root / 'home'
        self.home.mkdir()
        self.env = dict(PATH=os.environ['PATH'], TZ='UTC', HOME=str(self.home),
                        DIGDAG_CONFIG_HOME=str(self.home / 'config'),
                        XDG_CONFIG_HOME=str(self.home / 'xdg'), TMPDIR=str(root))
        self.command = [str(binary)]
        if binary.suffix == '.jar':
            self.command = ['java', '-XX:TieredStopAtLevel=1', f'-Duser.home={self.home}',
                            f'-Djava.io.tmpdir={root}', '-jar', str(binary)]

    def launch(self, cwd, args, stdout=subprocess.PIPE):
        return subprocess.Popen([*self.command, *args], cwd=cwd, env=self.env,
                                stdin=subprocess.DEVNULL, stdout=stdout, stderr=subprocess.STDOUT,
                                text=True, start_new_session=True)

    def cli(self, cwd, *args, code=0):
        process = self.launch(cwd, args)
        try:
            text, _ = process.communicate(timeout=TIMEOUT)
        finally:
            stop(process)
        if process.returncode != code:
            raise ValueError(f'{args}: expected exit {code}, got {process.returncode}\n{text[-3000:]}')
        return text


def local_cases(digdag, group, spec):
    if group == 'config':
        config_home = Path(digdag.env['DIGDAG_CONFIG_HOME'])
        config_home.mkdir()
        (config_home / 'config').write_text(spec['default'])
    for case in spec['cases']:
        project = digdag.root / case['name']
        project.mkdir()
        args = ['run', '--session', SESSION, '-o', 'state']
        if group == 'config':
            shutil.copy(FIXTURES / 'params.dig', project)
            shutil.copy(HERE / 'config.dig', project)
            (project / 'explicit.properties').write_text(spec['explicit'])
            (project / 'params.yml').write_text(spec['yaml'])
            digdag.env['DIGDAG_CONFIG'] = case['env']
            args.append('config.dig')
        elif group == 'parallel':
            source = FIXTURES / 'params_visibility'
            shutil.copy(source / 'helper.py', project)
            if case['workflow'] == 'ordered.dig':
                shutil.copy(HERE / 'wait.sh', project)
                source = HERE
            shutil.copy(source / case['workflow'], project)
            args.extend([case['workflow'], '--max-task-threads', '4', '-p', f'python={sys.executable}'])
        else:
            shutil.copy(FIXTURES / 'resume/resume.dig', project)
            args.append('resume.dig')
            digdag.cli(project, *args, '--rerun')
            expect('seed', sorted(outputs(project)), sorted(spec['seed']))
            for marker in project.glob('*.out'):
                marker.unlink()  # Keep saved success state for the next invocation.
        digdag.cli(project, *args, *case['args'])
        actual = outputs(project)
        if group == 'local':
            expect(case['name'], sorted(actual), sorted(case['markers']))
        else:
            expect(case['name'], actual, case['outputs'])
        print(f"  PASS {case['name']}", flush=True)


class Server:
    def __init__(self, digdag):
        self.digdag = digdag
        with socket.socket() as sock:
            sock.bind((HOST, 0))
            self.port = sock.getsockname()[1]
        self.endpoint = f'http://{HOST}:{self.port}'
        self.token = os.urandom(16).hex()

    def api(self, path, body=None, status=200):
        with contextlib.closing(http.client.HTTPConnection(HOST, self.port, timeout=5)) as conn:
            if body is None:
                conn.request('GET', '/api/' + path)
            else:
                conn.request('PUT', '/api/' + path, json.dumps(body), {'Content-Type': 'application/json'})
            response = conn.getresponse()
            if path == 'version':
                # Never push to another service that won the ephemeral port race.
                expect('server identity', response.getheader('X-Conformance'), self.token)
            expect(path, response.status, status)
            return json.load(response)

    @contextlib.contextmanager
    def running(self):
        root = self.digdag.root
        config = root / 'server.properties'
        key = base64.b64encode(os.urandom(16)).decode()
        config.write_text(f'server.http.headers.X-Conformance={self.token}\n'
                          f'digdag.secret-encryption-key={key}\n')
        log = root / 'server.log'
        with log.open('w') as output:
            process = self.digdag.launch(root, ['server', '--memory', '--bind', HOST,
                                               '--port', str(self.port), '-c', str(config)], output)
            try:
                deadline = time.monotonic() + TIMEOUT
                while process.poll() is None and time.monotonic() < deadline:
                    try:
                        version = self.api('version')['version']
                    except ConnectionRefusedError:
                        time.sleep(0.1)
                        continue
                    print(f'  server {version} --memory', flush=True)
                    break
                else:
                    raise RuntimeError(f'server not ready\n{log.read_text()[-2000:]}')
                yield self
            finally:
                stop(process)

    def cli(self, action, *args, code=0):
        return self.digdag.cli(self.digdag.root, action, '-e', self.endpoint, *args, code=code)

    def attempt(self, group, case, outdir, original):
        params = ['-p', f'outdir={outdir}', *case['args']]
        if original is None:
            text = self.cli('start', group, group, '--session', SESSION, *params)
        else:
            text = self.cli('retry', str(original['id']), '--name', case['name'], *params)
        match = re.search(r'^\s*attempt id:\s*(\d+)\s*$', text, re.MULTILINE)
        if not match:
            raise ValueError(f'no attempt id in CLI response: {text[-1000:]}')
        path = 'attempts/' + match[1]
        deadline = time.monotonic() + TIMEOUT
        while time.monotonic() < deadline:
            result = self.api(path)
            if result['done'] is True:
                break
            time.sleep(0.2)
        else:
            # Preserve the server's diagnostic before the scratch directory disappears.
            log = self.digdag.root / 'server.log'
            raise TimeoutError(f'{path} did not finish\n{log.read_text()[-6000:]}')
        expect('attempt id', str(result['id']), match[1])
        expect('workflow', result['workflow']['name'], group)
        expect('session time', result['sessionTime'].replace('Z', '+00:00'), SESSION + 'T00:00:00+00:00')
        expect('success', result['success'], case['success'])
        expect('attempt parameters', result['params']['outdir'], str(outdir))
        if original is not None:
            expect('session id', result['sessionId'], original['sessionId'])
            expect('retry name', result['retryAttemptName'], case['name'])
        return result

    def conflict(self, attempt):
        body = {'workflowId': attempt['workflow']['id'], 'sessionTime': attempt['sessionTime'],
                'params': {'changed': 'value'}}
        if attempt.get('retryAttemptName'):
            body['retryAttemptName'] = attempt['retryAttemptName']
        existing = self.api('attempts', body, status=409)
        for key in ('sessionId', 'id'):
            expect('conflict ' + key, existing[key], attempt[key])


@contextlib.contextmanager
def metadata_source(server):
    # s3_wait> needs a HEAD on an actual file, not an AWS account or a test-only operator.
    root = server.digdag.root / 'objects'
    (root / 'conformance').mkdir(parents=True)
    (root / 'conformance/object').write_bytes(b'abc')
    requests = []

    class Files(http.server.SimpleHTTPRequestHandler):
        def log_request(self, code='-', size='-'):
            requests.append((self.command, self.path, code))

    handler = functools.partial(Files, directory=str(root))
    with http.server.HTTPServer((HOST, 0), handler) as httpd:
        thread = threading.Thread(target=httpd.serve_forever, daemon=True)
        thread.start()
        try:
            project, = server.api('projects')['projects']
            expect('project', project['name'], 'reset')
            for key in ('access_key_id', 'secret_access_key'):
                server.api(f"projects/{project['id']}/secrets/aws.s3.{key}", {'value': os.urandom(16).hex()})
            yield f'http://{HOST}:{httpd.server_port}', requests
        finally:
            httpd.shutdown()
            thread.join()


def server_cases(server, group, spec):
    root = server.digdag.root
    project = root / 'project'
    project.mkdir()
    original = None
    seen = set()
    observations = {}
    with contextlib.ExitStack() as stack:
        if group == 'reset':
            shutil.copy(HERE / 'reset.dig', project)
            server.cli('push', group, '--project', str(project))
            endpoint, requests = stack.enter_context(metadata_source(server))
        for case in spec['cases']:
            name = case['name']
            outdir = root / name
            outdir.mkdir()
            if 'push' in case:
                revision = str(case['push'])
                shutil.copy(FIXTURES / f'retry/retry-{revision}.dig', project / 'retry.dig')
                server.cli('push', group, '--project', str(project), '-r', revision)
            if group == 'reset':
                requests.clear()
                if original is None:
                    case = dict(case, args=[*case['args'], '-p', f'fixture_endpoint={endpoint}'])
            attempt = server.attempt(group, case, outdir, original)
            if attempt['id'] in seen:
                raise ValueError('reused attempt id')
            seen.add(attempt['id'])
            tasks = server.api(f"attempts/{attempt['id']}/tasks")['tasks']
            states = {t['fullName']: t['state'] for t in tasks}
            for task in spec['tasks']:
                expected = 'error' if task == spec['tasks'][-1] and not case['success'] else 'success'
                expect(task, states.get(task), expected)
            files = outputs(outdir)
            expect(name, sorted(files), sorted(case['markers']))
            if group == 'retry':
                definition = server.api(f"workflows/{attempt['workflow']['id']}")
                expect('revision', definition['revision'], str(case['revision']))
                if original is None:
                    error = server.cli('start', group, group, '--session', SESSION, code=1)
                    for part in (f"session_id={attempt['sessionId']}", f"attempt_id={attempt['id']}",
                                 f'session_time={SESSION}T00:00Z', f"retry {attempt['id']}"):
                        if part not in error:
                            raise ValueError(f'missing conflict diagnostic: {part}')
                if original is None or name == 'keep':
                    server.conflict(attempt)
            else:
                if 'observe' in case:
                    expect('no repeated metadata read', requests, [])
                    if files[case['observe']] not in spec['observations']:
                        raise ValueError(f'unexpected observation: {files}')
                else:
                    expect('metadata source', set(requests), {('HEAD', '/conformance/object', 200)})
                for key in case['markers']:
                    if key != case.get('observe'):
                        expect(key, files[key], spec['outputs'][key])
                observations[name] = files['old']
            if original is None:
                original = attempt
            print(f'  PASS {name}' if group == 'retry' else f"  OBSERVED {name}: stale={files['old']}", flush=True)
    history = server.api('attempts?include_retried=true')['attempts']
    expect('attempt history', sorted(a['id'] for a in history), sorted(seen))
    return observations


def run(binary, group, spec):
    print(f"{binary} | {group} | {', '.join(spec['contracts'])}", flush=True)
    # RetryIT interpolates outdir into unquoted shell commands. Use a private, shell-safe path.
    with tempfile.TemporaryDirectory(prefix='digdag-', dir='/tmp') as tmp:
        digdag = Digdag(binary, Path(tmp))
        if group in ('retry', 'reset'):
            with Server(digdag).running() as server:
                return server_cases(server, group, spec)
        local_cases(digdag, group, spec)


def main():
    specs = json.loads((HERE / 'cases.json').read_text())
    expect('case groups', set(specs), {'config', 'parallel', 'local', 'retry', 'reset'})
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('reference', type=Path, help='executable or .jar path')
    parser.add_argument('candidate', nargs='?', type=Path, help='second executable or .jar path')
    parser.add_argument('--case', choices=list(specs), help='run just one group')
    args = parser.parse_args()
    for group in [args.case] if args.case else specs:
        spec = specs[group]
        if not spec['cases']:
            raise ValueError(f'no cases for {group}')
        baseline = run(args.reference.resolve(strict=True), group, spec)
        if args.candidate:
            candidate = run(args.candidate.resolve(strict=True), group, spec)
            if candidate != baseline:
                sys.exit(f'REVIEW {group}: reference {baseline}, candidate {candidate}')


if __name__ == '__main__':
    try:
        main()
    except (OSError, ValueError, RuntimeError, KeyError, subprocess.TimeoutExpired, http.client.HTTPException) as error:
        sys.exit(f'FAIL: {error}')
