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
    with protocol_session(builder) as (call, *_):
        yield call


@contextlib.contextmanager
def protocol_session(builder=None, trace=None):
    # The scenario supplies HOME, the covered binary on PATH and its GOCOVERDIR.
    # Inherit stderr directly so the scenario recorder drains it beside stdout.
    env = {k: os.environ[k] for k in ('HOME', 'PATH', 'TMPDIR', 'GOCOVERDIR',
                                       'WENDY_CONFIG_DIR') if k in os.environ}
    env.update(WENDY_ANALYTICS='false', WENDY_SECRET_STORE='file',
               WENDY_NO_UPDATE_CHECK='1', WENDY_RUN_NO_CLOUD_FALLBACK='1', CI='1')
    if builder:
        env.update(WENDY_BUILDX_BUILDER=builder, DOCKER_HOST='unix:///var/run/docker.sock')
    child = subprocess.Popen(['wendy', 'mcp', 'serve', '--tool-groups', 'core,setup,observability'],
                             stdin=subprocess.PIPE, stdout=subprocess.PIPE, env=env)
    request_id = 0
    list_changes = 0

    def record(direction, frame):
        if trace is not None:
            print(json.dumps([direction, frame]), file=trace, flush=True)

    def send(message):
        frame = {'jsonrpc': '2.0', **message}
        child.stdin.write((json.dumps(frame) + '\n').encode())
        child.stdin.flush()
        record('send', frame)

    def pending_output():
        # peek sees both Python read-ahead and the pipe. A blocking peek would
        # wait for future traffic when the server is idle.
        fd = child.stdout.fileno()
        os.set_blocking(fd, False)
        try:
            return bool(child.stdout.peek(1))
        finally:
            os.set_blocking(fd, True)

    def replies(pending_only=False):
        # Tool envelopes include a JSON text fallback alongside the structured result.
        while not pending_only or pending_output():
            line = child.stdout.readline(2 * 1024 * 1024)
            if not line:
                return
            if not line.endswith(b'\n'):
                raise ValueError('incomplete or oversized MCP stdout frame')
            frame = json.loads(line.decode('utf-8'))
            record('receive', frame)
            yield frame

    def notification(reply):
        nonlocal list_changes
        if (reply.get('jsonrpc') != '2.0' or 'id' in reply or not isinstance(reply.get('method'), str)
                or 'error' in reply or 'result' in reply):
            return False
        if reply['method'] == 'notifications/tools/list_changed':
            list_changes += 1
        return True

    def changes():
        # Finish even a partially queued frame before taking the watermark.
        # An incomplete frame or continuous unsolicited stream fails boundedly.
        with deadline(5, 'draining queued MCP notifications'):
            for reply in replies(pending_only=True):
                if not notification(reply):
                    raise ValueError(f'unexpected response between requests: {reply}')
        return list_changes

    def request(method, params, timeout=30, *, error_code=None):
        nonlocal request_id
        request_id += 1
        with deadline(timeout, f'{method} {params} (id {request_id})'):
            send({'id': request_id, 'method': method, 'params': params})
            for reply in replies():
                if notification(reply):
                    continue
                if (reply.get('jsonrpc') != '2.0' or type(reply.get('id')) is not int or reply['id'] != request_id):
                    raise ValueError(f'unexpected response to {method} (id {request_id}): {reply}')
                if error_code is not None:
                    error = reply.get('error')
                    if ('result' not in reply and isinstance(error, dict) and type(error.get('code')) is int
                            and error['code'] == error_code and isinstance(error.get('message'), str)):
                        return error
                    raise ValueError(f'expected error {error_code} from {method} (id {request_id}): {reply}')
                if 'error' in reply or 'result' not in reply:
                    raise ValueError(f'unexpected response to {method} (id {request_id}): {reply}')
                return reply['result']
            raise EOFError(f'MCP server closed stdout during {method} (id {request_id})')

    def call(name, arguments=None, *, error=None, timeout=30, mark_changes=False):
        before = changes() if mark_changes else None
        result = request('tools/call', {'name': name, 'arguments': arguments or {}}, timeout)
        if result.get('isError', False) != (error is not None):
            raise ValueError(f'{name}: {result}')
        if error is not None and result.get('structuredContent', {}).get('error_code') != error:
            raise ValueError(f'{name}: expected {error}, got {result}')
        value = result['structuredContent'] if 'structuredContent' in result else result['content'][0]['text']
        return (value, before) if mark_changes else value

    try:
        init = request('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {},
                       'clientInfo': {'name': 'wendy-e2e', 'version': '1'}})
        if init['protocolVersion'] != '2025-06-18' or init['serverInfo']['name'] != 'wendy':
            raise ValueError(f'unexpected initialize result: {init}')
        send({'method': 'notifications/initialized'})
        yield call, request, changes, init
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
