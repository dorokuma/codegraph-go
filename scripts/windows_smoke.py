"""Exercise the release binary using a disposable, explicitly allowed project."""
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import threading
import time


def smoke(exe, base):
    project = base / 'project #50%'
    project.mkdir()
    (project / 'sample.go').write_text('package sample\nfunc WindowsPortProbe() int { return 7391 }\n')
    config = base / 'config.yaml'
    config.write_text(json.dumps({'workdirs': [str(project)]}), encoding='utf-8')
    cmd = [exe, '-config', str(config), '-workdir', str(project)]
    with subprocess.Popen(cmd, cwd=project, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                          stderr=subprocess.DEVNULL, text=True, encoding='utf-8') as proc:
        timer = threading.Timer(60, proc.kill)
        timer.start()
        sequence = 0

        def send(method, params, notify=False):
            nonlocal sequence
            message = {'jsonrpc': '2.0', 'method': method, 'params': params}
            if not notify:
                sequence += 1
                message['id'] = sequence
            proc.stdin.write(json.dumps(message) + '\n')
            proc.stdin.flush()
            if not notify:
                while line := proc.stdout.readline():
                    reply = json.loads(line)
                    if reply.get('id') == sequence:
                        return reply['result']
                raise RuntimeError('server closed stdout before replying to ' + method)

        try:
            result = send('initialize', {'protocolVersion': '2025-03-26', 'capabilities': {},
                                         'clientInfo': {'name': 'windows-smoke', 'version': '1'}})
            print('initialize', result['protocolVersion'])
            send('notifications/initialized', {}, notify=True)
            assert [t['name'] for t in send('tools/list', {})['tools']] == ['codegraph']
            print('tools/list: codegraph')
            for _ in range(30):
                node = send('tools/call', {'name': 'codegraph', 'arguments': {
                    'action': 'node', 'name': 'WindowsPortProbe', 'includeCode': True}})
                if not node.get('isError') and '7391' in str(node) and 'sample.go' in str(node):
                    break
                time.sleep(0.3)
            else:
                raise RuntimeError('node lookup did not return sample.go and its function body')
            print('node: sample.go WindowsPortProbe returned 7391')
            second = subprocess.run(cmd, cwd=project, input=b'', capture_output=True, timeout=10)
            assert second.returncode != 0 and b'database in use' in second.stderr
            print('second writer refused, exit', second.returncode)
            index = project / '.codegraph'
            for held in (index / 'codegraph.lock', index / 'codegraph.db', index):
                try:
                    held.rename(held.with_name(held.name + '.moved'))
                except PermissionError:
                    pass
                else:
                    raise RuntimeError('held index path could be renamed')
            print('held directory, database and lock refused rename')
            proc.stdin.close()
            assert proc.wait(timeout=15) == 0
        finally:
            timer.cancel()
            if proc.poll() is None:
                proc.kill()
    assert (project / '.codegraph' / 'codegraph.db').is_file()
    env = dict(os.environ, CODEGRAPH_CONFIG=str(config))
    def init(root):
        return subprocess.run([exe, 'init', str(root)], env=env, capture_output=True, timeout=15)

    assert init(project).returncode == 0
    print('lock reacquired after close')
    outside = base / 'outside'
    outside.mkdir()
    assert init(outside).returncode != 0 and not list(outside.iterdir())
    child = project / 'nested'
    child.mkdir()
    index = child / '.codegraph'
    subprocess.run(['cmd.exe', '/d', '/c', 'mklink', '/J', str(index), str(outside)],
                   capture_output=True, check=True)
    assert init(child).returncode != 0 and not list(outside.iterdir())
    index.rmdir()
    index.mkdir()
    sentinel = outside / 'sentinel'
    sentinel.write_bytes(b'untouched')
    for name in ('codegraph.lock', 'codegraph.db', 'codegraph.db-wal', 'codegraph.db-shm', 'codegraph.db-journal'):
        leaf = index / name
        leaf.hardlink_to(sentinel)
        result = init(child)
        assert result.returncode != 0 and b'unsafe index path' in result.stderr
        assert sentinel.read_bytes() == b'untouched'
        leaf.unlink()
        (index / 'codegraph.lock').unlink(missing_ok=True)
    print('allowlist, junction and five hard-link checks passed')


if __name__ == '__main__':
    with tempfile.TemporaryDirectory() as temp:
        smoke(str(Path(sys.argv[1]).resolve()), Path(temp))
