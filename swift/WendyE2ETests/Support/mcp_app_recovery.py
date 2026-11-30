"""Observations for the signed-out, two-app MCP recovery scenario on Linux."""
import http.client
import json
import socket
import time
import urllib.parse
import uuid


def ready(app, port):
    connection = http.client.HTTPConnection('127.0.0.1', port, timeout=2)
    try:
        connection.request('GET', '/ready')
        response = connection.getresponse()
        assert response.status == 200, (app, response.status)
        body = json.load(response)
    finally:
        connection.close()
    assert body['app'] == app and body['version'] == '1.0.0', body
    uuid.UUID(body['instance'])
    assert body['requests'] > 0, body
    return body


def diagnose_exec(call, app):
    def execute(source, *args, **options):
        expected = options.pop('error', None)
        return call('container_exec', {'app_name': app, 'command': ['python3', '-c', source, *args],
                                       **options}, error=expected)

    # Diagnose a missing app config, preserving useful context on each stream.
    path = '/tmp/' + app + '.conf'
    failure = execute(
        "import os, sys; from pathlib import Path; print(os.environ['WENDY_APP_ID']); "
        "missing = not Path(sys.argv[1]).exists(); "
        "print('missing ' + sys.argv[1] if missing else 'present', file=sys.stderr); "
        "sys.exit(7 if missing else 0)", path, error='COMMAND_FAILED')
    assert (failure['exit_code'], failure['stdout'], failure['stderr'], failure['truncated']) == (
        7, app + '\n', 'missing ' + path + '\n', False), failure

    # Both streams individually fit. Only the combined size exceeds the second budget.
    source = ("import os, sys; from pathlib import Path; "
              "sys.stdout.buffer.write(Path('/etc/os-release').read_bytes()); "
              "print('app=' + os.environ['WENDY_APP_ID'], file=sys.stderr)")
    full = execute(source)
    stdout, stderr = full['stdout'].encode(), full['stderr'].encode()
    assert full['exit_code'] == 0 and full['truncated'] is False, full
    assert b'PRETTY_NAME=' in stdout and stderr == ('app=' + app + '\n').encode(), full
    budget = max(len(stdout), len(stderr))
    limited = execute(source, max_bytes=budget)
    out, err = limited['stdout'].encode(), limited['stderr'].encode()
    assert limited['exit_code'] == 0 and limited['truncated'] is True, limited
    assert len(out) + len(err) == budget and stdout.startswith(out) and stderr.startswith(err), limited

    # Identify the actual in-container exec before waiting for the missing config.
    # The direct Python process would otherwise stay alive for at least 120 seconds.
    waiting = """
import os, sys, time
from pathlib import Path
print(os.getpid(), Path('/proc/self/stat').read_text().rsplit(')', 1)[1].split()[19], flush=True)
until = time.monotonic() + 120
while not Path(sys.argv[1]).exists() and time.monotonic() < until:
    time.sleep(0.25)
"""
    started = time.monotonic()
    timed = execute(waiting, path, timeout_seconds=3, error='TIMEOUT')
    elapsed = time.monotonic() - started
    # The local receive bound is 30s. Distinguish a 3s tool deadline from an
    # immediate refusal or a wait until the default exec deadline.
    assert 2.5 <= elapsed < 15, (elapsed, timed)
    assert 'exit_code' not in timed and timed['truncated'] is False and timed['stderr'] == '', timed
    pid, birth = map(int, timed['stdout'].split())
    assert pid > 1 and birth > 0, timed
    # The Agent can still be reaping the exec when the MCP deadline is returned.
    verify_exit = """
import sys, time
from pathlib import Path
stat = Path('/proc') / sys.argv[1] / 'stat'
end = time.monotonic() + 10
while True:
    try:
        actual = stat.read_text().rsplit(')', 1)[1].split()[19]
    except FileNotFoundError:
        break
    if actual != sys.argv[2]:
        break
    if time.monotonic() >= end:
        sys.exit('timed-out exec still present: ' + str(stat))
    time.sleep(0.1)
print('gone', *sys.argv[1:])
"""
    gone = execute(verify_exit, str(pid), str(birth), timeout_seconds=15)
    assert gone['stdout'] == f'gone {pid} {birth}\n' and gone['exit_code'] == 0, gone
    assert time.monotonic() - started < 60, 'natural expiry could obscure timeout cleanup'
    return dict(failure=failure, limited=limited, max_bytes=budget, timeout=timed,
                timeout_seconds_observed=elapsed, reaped=gone)


def diagnose_and_recover(call, app, port, peer, peer_port):
    run = call('run', {'project_path': peer, 'wait_ready': True, 'timeout_seconds': 240,
                       'readiness_timeout_seconds': 30}, timeout=260)
    assert (run['app'], run['status'], run['readiness']) == (peer, 'ready', 'passed'), run
    url = urllib.parse.urlsplit(run['url'])
    assert url.scheme == 'http' and url.port == peer_port, run
    assert run['target']['device'] == '127.0.0.1:50051' and run['target']['transport'] == 'direct', run
    original = ready(app, port)
    peer_before = ready(peer, peer_port)
    peer_requests = [peer_before['requests']]

    def check_peer():
        current = ready(peer, peer_port)
        assert current['instance'] == peer_before['instance'], current
        assert current['requests'] > peer_requests[-1], current
        peer_requests.append(current['requests'])

    def state(expected):
        inventory = call('container_list')['containers']
        for name, status in [(app, expected), (peer, 'RUNNING')]:
            assert [(r['running_state'], r['app_version']) for r in inventory
                    if r['app_name'] == name] == [(status, '1.0.0')], inventory

    def restart():
        # One flushed startup record is emitted after the fixture binds its HTTP listener.
        message = call('container_start', {'app_name': app, 'max_chunks': 1}, timeout=40)
        deadline = time.monotonic() + 5
        while True:
            try:
                current = ready(app, port)
                break
            except ConnectionRefusedError:
                if time.monotonic() >= deadline:
                    raise
                time.sleep(0.1)
        greeting = f"serving {app} instance={current['instance']}\n"
        # The tool returns chunks, which need not coincide with line boundaries.
        assert message and (greeting.startswith(message) or message == f'container {app} started'), (message, current)
        state('RUNNING')
        check_peer()
        return current['instance']

    state('RUNNING')
    diagnostics = diagnose_exec(call, app)
    assert ready(app, port)['instance'] == original['instance'], 'exec changed the running app'
    check_peer()
    second = restart()
    assert second != original['instance'], 'starting the running target did not replace its process'
    stopped = call('container_stop', {'app_name': app}, timeout=45)
    assert stopped == f'container {app} stopped', stopped
    state('STOPPED')
    try:
        with socket.create_connection(('127.0.0.1', port), timeout=2):
            raise AssertionError(f'stopped app still accepts connections on {port}')
    except ConnectionRefusedError:
        pass
    check_peer()
    third = restart()
    assert third not in (original['instance'], second), 'recovery reused an earlier process identity'
    return dict(peer_run=run, exec=diagnostics, target_instances=[original['instance'], second, third],
                peer_instance=peer_before['instance'], peer_requests=peer_requests)
