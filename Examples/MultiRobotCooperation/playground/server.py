"""Serve the local robot playground. This process opens no physical robot connection."""
from __future__ import annotations

import argparse
import copy
import gzip
import hashlib
import hmac
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
import re
import secrets
import signal
import threading
import time
from urllib.parse import urlparse
import uuid

ROOT = Path(__file__).resolve().parent
THREE = ROOT.parents[1] / 'DroneFormationMujoco/drone_formation/static/three'
TERMINAL = {'succeeded', 'answered', 'failed', 'cancelled', 'rejected'}


class Conflict(ValueError):
    pass


class Application:
    """Keep inference outside the motion owner and reject late planning results."""

    def __init__(self, runtime, planner):
        self.runtime, self.planner = runtime, planner
        self.lock = threading.RLock()
        self.jobs = {}
        self.worker_count = 0
        self.closed = False

    def _refresh(self, state):
        tasks = state.get('tasks', [])
        tasks = list(tasks.values()) if isinstance(tasks, dict) else tasks
        indexed = {t.get('task_id', t.get('id')): t for t in tasks}
        for job in self.jobs.values():
            if job['status'] != 'running':
                continue
            items = [indexed.get(t) for t in job['task_ids']]
            if not all(items):
                continue
            states = [t.get('state', t.get('status')) for t in items]
            if all(s in TERMINAL for s in states):
                job['status'] = ('succeeded' if all(s == 'succeeded' for s in states)
                                 else 'cancelled' if all(s == 'cancelled' for s in states)
                                 else 'failed')
                job['results'] = copy.deepcopy(items)

    def state(self):
        with self.lock:
            state = self.runtime.state()
            self._refresh(state)
            state['prompt_jobs'] = copy.deepcopy(list(self.jobs.values())[-60:])
            state['planner'] = self.planner.info()
            state['planning'] = any(j['status'] == 'planning' for j in self.jobs.values())
            return state

    def _cancel_jobs(self, reason):
        for job in self.jobs.values():
            if job['status'] not in TERMINAL:
                job.update(status='cancelled', message=reason)

    def stop(self):
        with self.lock:
            self._cancel_jobs('Stopped by operator. Send a new instruction to continue.')
            return self.runtime.stop()

    def edit(self, operation, payload):
        with self.lock:
            if self.closed:
                raise Conflict('The playground is closing.')
            state = self.runtime.state()
            self._refresh(state)
            if any(j['status'] in {'planning', 'running'} for j in self.jobs.values()):
                raise Conflict('Stop the current instruction before editing the scene.')
            if state.get('can_edit') is False:
                raise Conflict('Wait for all robots to stop and drones to land before editing.')
            if operation == 'spawn':
                result = self.runtime.spawn(payload)
            elif operation == 'remove':
                if set(payload) != {'robot_id'}:
                    raise ValueError('Provide the robot_id to remove.')
                result = self.runtime.remove(payload['robot_id'])
            elif operation == 'reset':
                if payload:
                    raise ValueError('Reset takes an empty object.')
                result = self.runtime.reset()
            else:
                raise ValueError('Unknown scene edit.')
            self._cancel_jobs('The scene changed. Send a new instruction.')
            return result

    def prompt(self, payload):
        if not isinstance(payload, dict) or set(payload) != {'prompt', 'robot_ids', 'request_id', 'generation'}:
            raise ValueError('Provide prompt, robot_ids, request_id and generation.')
        prompt, ids = payload['prompt'], payload['robot_ids']
        request_id, generation = payload['request_id'], payload['generation']
        if not isinstance(prompt, str) or not 1 <= len(prompt.strip()) <= 2000:
            raise ValueError('Instructions must contain 1 to 2000 characters.')
        if (not isinstance(ids, list) or not 1 <= len(ids) <= 6
                or any(not isinstance(i, str) or not i for i in ids)
                or len(set(ids)) != len(ids)):
            raise ValueError('Select one to six distinct robots.')
        if not isinstance(request_id, str) or not re.fullmatch(r'[A-Za-z0-9_-]{8,80}', request_id):
            raise ValueError('request_id must be a unique identifier of 8 to 80 characters.')
        if not isinstance(generation, str) or not generation:
            raise ValueError('A current scene generation is required.')
        fingerprint = hashlib.sha256(json.dumps(payload, sort_keys=True).encode()).hexdigest()
        with self.lock:
            if self.closed:
                raise Conflict('The playground is closing.')
            previous = self.jobs.get(request_id)
            if previous:
                if previous['_fingerprint'] != fingerprint:
                    raise Conflict('This request_id was already used for a different instruction.')
                return self._public(previous)
            context = self.runtime.context()
            if generation != context['generation']:
                raise Conflict('The scene changed or Stop was pressed. Send a new instruction.')
            known = {r['id'] for r in context['robots']}
            if not set(ids) <= known:
                raise ValueError('A selected robot is no longer in this scene.')
            is_stop = prompt.strip().lower().rstrip('.!') in {'stop', 'stop all', 'stop all robots', 'stop everything'}
            if self.worker_count >= 2 and not is_stop:
                raise Conflict('A previous model request is still finishing. Try again shortly.')
            if len(self.jobs) >= 100 and not is_stop:
                raise Conflict('This session has reached its 100 instruction limit. Restart the playground.')
            job = {'id': request_id, 'request_id': request_id, 'prompt': prompt.strip(),
                   'robot_ids': list(ids), 'generation': generation, 'status': 'planning',
                   'message': 'Reading the scene and planning the instruction.', 'task_ids': [],
                   'planner': self.planner.info(), 'created_at': time.time(),
                   '_fingerprint': fingerprint, '_created_monotonic': time.monotonic()}
            # Stop never waits for a model and cannot be undone by its reply.
            if is_stop:
                self.stop()
                # All old jobs are terminal after Stop; keep its receipt without
                # allowing repeated emergency requests to grow history forever.
                if len(self.jobs) >= 100:
                    del self.jobs[next(iter(self.jobs))]
                job.update(status='succeeded', message='All robots stopped. Drones finish landing cleanup.')
                self.jobs[request_id] = job
                return self._public(job)
            self.jobs[request_id] = job
            self.worker_count += 1
            threading.Thread(target=self._plan, args=(request_id, copy.deepcopy(context)), daemon=True).start()
            return self._public(job)

    @staticmethod
    def _public(job):
        return {k: copy.deepcopy(v) for k, v in job.items() if not k.startswith('_')}

    def _plan(self, request_id, context):
        try:
            with self.lock:
                job = copy.deepcopy(self.jobs[request_id])
            plan = self.planner.plan(job['prompt'], job['robot_ids'], context)
            with self.lock:
                current = self.jobs[request_id]
                if current['status'] != 'planning' or self.closed:
                    return
                if self.runtime.context()['generation'] != job['generation']:
                    current.update(status='cancelled', message='The scene changed while planning. Nothing was dispatched.')
                    return
                if time.monotonic() - job['_created_monotonic'] > 40:
                    current.update(status='failed', error='The instruction expired while planning.', message='Send a new instruction.')
                    return
                result = self.runtime.submit_plan(plan, request_id, job['generation'])
                current.update(task_ids=result['task_ids'], message=plan.get('message', 'Instruction accepted.'),
                               status='running' if result['task_ids'] else 'answered', plan=copy.deepcopy(plan))
        except Exception as error:
            with self.lock:
                current = self.jobs[request_id]
                if current['status'] == 'planning':
                    # The planner exposes sanitized errors. Never return arbitrary
                    # exception details from a client library or credentials file.
                    detail = str(error)[:500] if isinstance(error, ValueError) else 'Planning failed. Check the configured model and try again.'
                    current.update(status='failed', error=detail, message=detail)
        finally:
            with self.lock:
                self.worker_count -= 1

    def close(self):
        with self.lock:
            self.closed = True
            self._cancel_jobs('The playground closed.')
            self.runtime.close()


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def _host(self):
        port = self.server.server_port
        if self.headers.get('Host') not in {f'127.0.0.1:{port}', f'localhost:{port}'}:
            raise PermissionError('Use this playground through its local address.')

    def send(self, value, code=200):
        self.raw(json.dumps(value, allow_nan=False, separators=(',', ':')).encode(), 'application/json', code)

    def raw(self, raw, mime, code=200, encoding=None):
        self.send_response(code)
        self.send_header('Content-Type', mime)
        self.send_header('Content-Length', str(len(raw)))
        self.send_header('Cache-Control', 'no-store')
        self.send_header('X-Content-Type-Options', 'nosniff')
        self.send_header('Referrer-Policy', 'no-referrer')
        self.send_header('Content-Security-Policy', "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'none'")
        if encoding:
            self.send_header('Content-Encoding', encoding)
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self):
        try:
            self._host()
            path = urlparse(self.path).path
            app = self.server.application
            if path == '/api/config':
                return self.send({'csrf_token': self.server.token, 'planner': app.planner.info()})
            if path == '/api/catalog':
                catalog = app.runtime.catalog()
                return self.send(catalog if isinstance(catalog, dict) else {'robots': catalog})
            if path == '/api/state':
                state = app.state()
                state['prompt_jobs'] = [app._public(j) for j in state['prompt_jobs']]
                return self.send(state)
            if path == '/api/context':
                return self.send(app.runtime.context())
            if path == '/api/scene':
                raw = json.dumps(app.runtime.scene(), allow_nan=False, separators=(',', ':')).encode()
                if 'gzip' in self.headers.get('Accept-Encoding', ''):
                    return self.raw(gzip.compress(raw), 'application/json', encoding='gzip')
                return self.raw(raw, 'application/json')
            static = {'/': (ROOT/'static/index.html', 'text/html'),
                      '/app.js': (ROOT/'static/app.js', 'text/javascript'),
                      '/viewer.js': (ROOT/'static/viewer.js', 'text/javascript'),
                      '/style.css': (ROOT/'static/style.css', 'text/css')}
            for name in ('three.module.js', 'three.core.js', 'addons/controls/OrbitControls.js'):
                static['/three/'+name] = THREE/name, 'text/javascript'
            if path not in static:
                return self.send({'error': 'Not found.'}, 404)
            file, mime = static[path]
            return self.raw(file.read_bytes(), mime)
        except PermissionError as error:
            self.send({'error': str(error)}, 403)
        except (ValueError, KeyError) as error:
            self.send({'error': str(error)}, 400)
        except (BrokenPipeError, ConnectionResetError):
            pass

    def do_POST(self):
        try:
            self._host()
            port = self.server.server_port
            origin = self.headers.get('Origin')
            if origin and origin not in {f'http://127.0.0.1:{port}', f'http://localhost:{port}'}:
                raise PermissionError('Cross-origin controls are refused.')
            if not hmac.compare_digest(self.headers.get('X-Playground-Token', ''), self.server.token):
                raise PermissionError('Reload the playground before sending controls.')
            if self.headers.get('Content-Type', '').split(';')[0].strip().lower() != 'application/json':
                raise ValueError('Controls require application/json.')
            if self.headers.get('Transfer-Encoding'):
                raise ValueError('Chunked requests are not supported.')
            size = int(self.headers.get('Content-Length', '0'))
            if not 0 < size <= 16384:
                raise ValueError('The request exceeds the 16 KiB limit.')
            def reject_constant(value):
                raise ValueError('JSON numbers must be finite.')
            payload = json.loads(self.rfile.read(size), parse_constant=reject_constant)
            if not isinstance(payload, dict):
                raise ValueError('The request must be a JSON object.')
            path = urlparse(self.path).path
            app = self.server.application
            if path == '/api/prompt':
                return self.send(app.prompt(payload), 202)
            if path == '/api/stop':
                if payload:
                    raise ValueError('Stop takes an empty object.')
                return self.send(app.stop())
            if path == '/api/robots':
                return self.send(app.edit('spawn', payload), 201)
            if path == '/api/robots/remove':
                return self.send(app.edit('remove', payload))
            if path == '/api/reset':
                return self.send(app.edit('reset', payload))
            return self.send({'error': 'Not found.'}, 404)
        except PermissionError as error:
            self.send({'error': str(error)}, 403)
        except Conflict as error:
            self.send({'error': str(error)}, 409)
        except (ValueError, KeyError, TypeError) as error:
            self.send({'error': str(error)}, 400)
        except (BrokenPipeError, ConnectionResetError):
            pass


def serve(runtime, planner, port=8945):
    server = ThreadingHTTPServer(('127.0.0.1', port), Handler)
    server.daemon_threads = True
    server.token = secrets.token_urlsafe(32)
    server.application = Application(runtime, planner)
    return server


def main():
    from .runtime import Runtime
    from .prompts import Planner
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--port', type=int, default=8945)
    args = parser.parse_args()
    planner = Planner.from_environment()
    runtime = Runtime()
    server = serve(runtime, planner, args.port)
    runtime.start()
    def stop(*_):
        server.application.stop()
        threading.Thread(target=server.shutdown, daemon=True).start()
    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGINT, stop)
    print(f'Robot playground at http://127.0.0.1:{server.server_port}; planner: {planner.info()["mode"]}', flush=True)
    try:
        server.serve_forever()
    finally:
        server.application.close()
        server.server_close()


if __name__ == '__main__':
    main()
