"""Observations for one shipped RobotCompanion joining and leaving a Wendy MCP session."""
import hashlib
import json
import re
import shutil
import subprocess
import time
import uuid
from pathlib import Path

from mcp_app_recovery import ready
from mcp_stdio import protocol_session


def prepare(app, wheelhouse):
    support = Path(__file__).resolve().parent
    example = support.parents[2] / 'Examples' / 'RobotCompanion'
    config = json.loads((example / 'wendy.json').read_text())
    assert config['entitlements'] == [{'type': 'network', 'mode': 'host'}, {'type': 'mcp', 'port': 8091}], config
    config['appId'] = app
    project = Path(app)
    project.mkdir()
    (project / 'wendy.json').write_text(json.dumps(config))
    shutil.copyfile(example / 'main.py', project / 'main.py')
    for name in ['Dockerfile', 'requirements.lock']:
        shutil.copyfile(support / 'RobotCompanion' / name, project / name)
    expected = set(re.findall(r'--hash=sha256:([0-9a-f]{64})$', (project / 'requirements.lock').read_text(), re.M))
    wheels = Path(wheelhouse)
    assert expected and wheels.is_absolute() and wheels.is_dir() and not wheels.is_symlink(), wheels
    dest = project / 'wheels'
    dest.mkdir()
    for wheel in sorted(wheels.iterdir()):
        assert wheel.is_file() and not wheel.is_symlink() and wheel.suffix == '.whl', wheel
        copied = shutil.copyfile(wheel, dest / wheel.name)
        with copied.open('rb') as stream:
            digest = hashlib.file_digest(stream, 'sha256').hexdigest()
        assert digest in expected, (wheel.name, digest)
        expected.remove(digest)
    assert not expected, f'missing wheel hashes: {expected}'


def output(*args):
    return subprocess.check_output(args, timeout=12, text=True)


def task_and_listener(app):
    info = json.loads(output('ctr', '-n', 'default', 'containers', 'info', app))
    assert info['ID'] == info['Labels']['sh.wendy/app.id'] == app and info['Labels']['sh.wendy/mcp.port'] == '8091', app
    rows = [r.split() for r in output('ctr', '-n', 'default', 'tasks', 'ls').splitlines() if r.split()[:1] == [app]]
    (name, task, status), = rows
    assert name == app and status == 'RUNNING', rows
    line, = output('ss', '-H', '-ltnp', 'sport = :8091').splitlines()
    assert line.split()[3] == '127.0.0.1:8091', line
    listener, = re.findall(r'pid=(\d+),', line)
    pid = listener
    while True:
        stat = Path(f'/proc/{pid}/stat').read_text().rsplit(')', 1)[1].split()
        if pid == task:
            return dict(task=task, birth=stat[19], listener=listener, app=app, port=8091)
        assert int(pid) > 1, (listener, task)
        pid = stat[1]


def direct_status(app):
    # This SDK client dials the app directly, without the Wendy stdio proxy or Agent RPC.
    source = """
import asyncio, json
from mcp import ClientSession
from mcp.client.streamable_http import streamable_http_client

async def read():
    async with streamable_http_client('http://127.0.0.1:8091/') as (rx, tx, _):
        async with ClientSession(rx, tx) as session:
            await session.initialize()
            result = await session.call_tool('get_status', {})
            assert not result.isError, result
            print(result.content[0].text)

asyncio.run(asyncio.wait_for(read(), 8))
"""
    return json.loads(output('ctr', '-n', 'default', 'tasks', 'exec', '--exec-id', uuid.uuid4().hex,
                             app, '/usr/local/bin/python', '-I', '-c', source))


def descriptors(request, changes, prefix, present, since=None, baseline=None):
    until = time.monotonic() + 25
    expected = {prefix + 'get_status', prefix + 'set_message'} if present else set()
    while time.monotonic() < until:
        result = request('tools/list', {}, timeout=5)
        # This server uses an unpaginated tool catalog.
        assert not result.get('nextCursor'), result
        tools = {t['name']: t for t in result['tools']}
        assert len(tools) == len(result['tools']) and 'container_list' in tools and 'device_connect' in tools, tools.keys()
        matches = {k: v for k, v in tools.items() if k.startswith(prefix)}
        builtins = {name for name in tools if '__' not in name}
        if baseline is not None:
            assert builtins == baseline, (builtins - baseline, baseline - builtins)
        if matches.keys() == expected and (since is None or changes() > since):
            return matches, builtins
        if since is None:
            raise AssertionError(('unexpected initial catalog', list(matches)))
        time.sleep(0.25)
    raise TimeoutError((prefix, expected, list(matches), since, changes()))


def check_schema(tools, prefix):
    for name, readonly in [('get_status', True), ('set_message', False)]:
        tool = tools[prefix + name]
        assert tool['annotations']['readOnlyHint'] is readonly and tool['annotations']['idempotentHint'] is True, tool
        schema = tool['inputSchema']
        assert schema['type'] == 'object', schema
        if readonly:
            assert not schema.get('properties') and not schema.get('required'), schema
        else:
            assert schema['required'] == ['text'] and schema['properties']['text']['type'] == 'string', schema


def journey(device, peer, peer_port, app, trace_path):
    prefix = app.replace('-', '_') + '__'
    read = prefix + 'get_status'
    nonce = 'display ' + uuid.uuid4().hex
    peers = []
    with open(trace_path, 'x') as trace, protocol_session(peer, trace) as (call, request, changes, init):
        def observed(label, value):
            # Flush independent observations even if a later deployment or assertion fails.
            print(json.dumps(['observe', {label: value}]), file=trace, flush=True)
            return value

        def observe_peer():
            peers.append(observed('peer', ready(peer, int(peer_port))))
            assert peers[-1]['instance'] == peers[0]['instance'], peers
            assert len(peers) == 1 or peers[-1]['requests'] > peers[-2]['requests'], peers

        def connect():
            result, before = call('device_connect', {'device': device}, mark_changes=True)
            assert result == 'connected to ' + device, result
            status = call('wendy_status')
            assert status['command_target']['device'] == device and status['auth'] == 'logged_out', status
            return call('device_info'), before

        def deploy(name, wait):
            args = {'project_path': name, 'build_type': 'docker', 'wait_ready': wait, 'timeout_seconds': 240}
            if wait:
                args['readiness_timeout_seconds'] = 30
            receipt, before = call('run', args, timeout=260, mark_changes=True)
            assert receipt['app'] == name and receipt['target']['device'] == device, receipt
            assert receipt['target']['transport'] == 'direct', receipt
            if wait:
                assert receipt['status'] == 'ready' and receipt['readiness'] == 'passed', receipt
            else:
                assert receipt['status'] in ('started', 'running') and receipt['readiness'] == 'not_checked', receipt
            return before

        def app_call(name, args=None):
            value = call(name, args)
            return json.loads(value) if isinstance(value, str) else value

        assert init['capabilities']['tools']['listChanged'] is True, init
        first, _ = connect()
        deploy(peer, True)
        observe_peer()
        _, baseline = descriptors(request, changes, prefix, False)
        start = deploy(app, False)
        tools, _ = descriptors(request, changes, prefix, True, start, baseline)
        check_schema(tools, prefix)
        identity = observed('published_task', task_and_listener(app))
        initial = app_call(read)
        assert initial['ready'] is True and initial['uptime_seconds'] >= 0, initial
        assert initial['message'] == 'Ready to talk to ChatGPT.', initial
        assert app_call(prefix + 'set_message', {'text': nonce}) == {'message': nonce}
        direct = observed('direct', direct_status(app))
        assert direct['message'] == nonce and direct['ready'] is True, direct
        observe_peer()

        result, start = call('device_disconnect', mark_changes=True)
        assert result == 'disconnected', result
        descriptors(request, changes, prefix, False, start, baseline)
        disconnected = observed('disconnected', direct_status(app))
        assert disconnected['message'] == nonce and disconnected['ready'] is True, disconnected
        second, start = connect()
        assert descriptors(request, changes, prefix, True, start, baseline)[0] == tools
        assert observed('reconnected_task', task_and_listener(app)) == identity, identity
        after = app_call(read)
        assert after['message'] == nonce and after['ready'] is True, after
        assert after['uptime_seconds'] >= initial['uptime_seconds'], (after, initial)
        observe_peer()

        result, start = call('container_delete', {'app_name': app, 'delete_image': False,
                                                  'delete_volumes': False}, mark_changes=True)
        assert result == f'container {app} deleted', result
        descriptors(request, changes, prefix, False, start, baseline)
        stale = request('tools/call', {'name': read, 'arguments': {}}, error_code=-32602)
        assert read in stale['message'] and 'not found' in stale['message'], stale
        assert app not in output('ctr', '-n', 'default', 'tasks', 'ls', '-q').splitlines()
        assert app not in output('ctr', '-n', 'default', 'containers', 'ls', '-q').splitlines()
        assert not output('ss', '-H', '-ltnp', 'sport = :8091').strip()
        rows = call('container_list')['containers']
        assert not any(r['app_name'] == app for r in rows), rows
        assert [r['running_state'] for r in rows if r['app_name'] == peer] == ['RUNNING'], rows
        observe_peer()
        assert call('device_disconnect') == 'disconnected'
    return dict(first=first, second=second, nonce=nonce, direct=direct, disconnected=disconnected,
                after=after, identity=identity, peers=peers)
