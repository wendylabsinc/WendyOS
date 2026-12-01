"""A synchronous stdio client for the managed Linux MCP journey specs."""
import contextlib
import json
import os
import signal
import subprocess


@contextlib.contextmanager
def deadline(seconds, operation):
    def expired(*_):
        raise TimeoutError(operation)
    previous = signal.signal(signal.SIGALRM, expired)
    signal.alarm(seconds)
    try:
        yield
    finally:
        signal.alarm(0)
        signal.signal(signal.SIGALRM, previous)


@contextlib.contextmanager
def session(builder=None):
    # The scenario supplies HOME, the covered binary on PATH and its GOCOVERDIR.
    # Inherit stderr directly so the scenario recorder drains it beside stdout.
    env = {k: os.environ[k] for k in ('HOME', 'PATH', 'TMPDIR', 'GOCOVERDIR',
                                       'WENDY_CONFIG_DIR') if k in os.environ}
    env.update(WENDY_ANALYTICS='false', WENDY_SECRET_STORE='file',
               WENDY_NO_UPDATE_CHECK='1', WENDY_RUN_NO_CLOUD_FALLBACK='1', CI='1')
    if builder:
        env.update(WENDY_BUILDX_BUILDER=builder, DOCKER_HOST='unix:///var/run/docker.sock')
    child = subprocess.Popen(['wendy', 'mcp', 'serve', '--tool-groups', 'core,setup,observability'],
                             stdin=subprocess.PIPE, stdout=subprocess.PIPE, env=env, text=True)
    request_id = 0

    def send(message):
        child.stdin.write(json.dumps({'jsonrpc': '2.0', **message}) + '\n')
        child.stdin.flush()

    def replies():
        # Tool envelopes include a JSON text fallback alongside the structured result.
        while line := child.stdout.readline(2 * 1024 * 1024):
            if not line.endswith('\n'):
                raise ValueError('incomplete or oversized MCP stdout frame')
            yield json.loads(line)

    def notification(reply):
        return (reply.get('jsonrpc') == '2.0' and 'id' not in reply
                and isinstance(reply.get('method'), str)
                and 'error' not in reply and 'result' not in reply)

    def request(method, params, timeout=30):
        nonlocal request_id
        request_id += 1
        with deadline(timeout, f'{method} {params} (id {request_id})'):
            send({'id': request_id, 'method': method, 'params': params})
            for reply in replies():
                if notification(reply):
                    continue
                if (reply.get('jsonrpc') != '2.0' or type(reply.get('id')) is not int or reply['id'] != request_id
                        or 'error' in reply or 'result' not in reply):
                    raise ValueError(f'unexpected response to {method} (id {request_id}): {reply}')
                return reply['result']
            raise EOFError(f'MCP server closed stdout during {method} (id {request_id})')

    def call(name, arguments=None, *, error=None, timeout=30):
        result = request('tools/call', {'name': name, 'arguments': arguments or {}}, timeout)
        if result.get('isError', False) != (error is not None):
            raise ValueError(f'{name}: {result}')
        if error is not None and result.get('structuredContent', {}).get('error_code') != error:
            raise ValueError(f'{name}: expected {error}, got {result}')
        if 'structuredContent' in result:
            return result['structuredContent']
        return result['content'][0]['text']

    try:
        init = request('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {},
                       'clientInfo': {'name': 'wendy-e2e', 'version': '1'}})
        if init['protocolVersion'] != '2025-06-18' or init['serverInfo']['name'] != 'wendy':
            raise ValueError(f'unexpected initialize result: {init}')
        send({'method': 'notifications/initialized'})
        yield call
        with deadline(8, 'shutdown after stdin EOF'):
            child.stdin.close()
            for reply in replies():
                if not notification(reply):
                    raise ValueError(f'unexpected response after final request: {reply}')
            if child.wait() != 0:
                raise RuntimeError(f'MCP server exited with status {child.returncode}')
    finally:
        if child.poll() is None:
            # run_process.go gives the deployment group 10s after INT and 5s
            # after TERM. Allow its final KILL, pipe drain and reap to finish.
            child.terminate()
            try:
                child.wait(timeout=20)
            except subprocess.TimeoutExpired:
                child.kill()
                child.wait()
        child.stdin.close()
        child.stdout.close()
