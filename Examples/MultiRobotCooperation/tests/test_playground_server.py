"""HTTP authority and delayed language-model cancellation without physics fixtures."""
import copy
from http.client import HTTPConnection
import json
from pathlib import Path
import sys
import threading
import time

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from playground.server import Application, Conflict, serve


class Runtime:
    def __init__(self):
        self.generation = 'generation-1'
        self.dispatched = []
        self.stops = 0

    def context(self):
        return {'generation': self.generation, 'robots': [{'id': 'go2-1'}], 'landmarks': []}

    def state(self):
        return {**self.context(), 'tasks': [], 'can_edit': True}

    def stop(self):
        self.stops += 1
        self.generation = f'generation-{self.stops+1}'
        return {'generation': self.generation}

    def submit_plan(self, plan, prompt_id, generation):
        assert generation == self.generation
        self.dispatched.append(copy.deepcopy(plan))
        return {'task_ids': []}

    def catalog(self):
        return []

    def close(self):
        self.stop()


class Planner:
    def __init__(self):
        self.started, self.release = threading.Event(), threading.Event()
        self.calls = 0

    def info(self):
        return {'mode': 'commands', 'provider': None, 'model': None, 'description': 'Test planner'}

    def plan(self, prompt, ids, context):
        self.calls += 1
        self.started.set()
        assert self.release.wait(3)
        return {'actions': [], 'message': 'Observed the scene.', 'timeout_s': 10}


def request(runtime, **overrides):
    return {'prompt': 'Where are you?', 'robot_ids': ['go2-1'], 'request_id': 'request_123',
            'generation': runtime.generation, **overrides}


def finish(application, planner):
    planner.release.set()
    deadline = time.monotonic()+3
    while application.worker_count and time.monotonic() < deadline:
        time.sleep(.005)
    assert application.worker_count == 0


def test_stop_revokes_delayed_model_result_and_duplicate_cannot_restart():
    runtime, planner = Runtime(), Planner()
    app = Application(runtime, planner)
    payload = request(runtime)
    assert app.prompt(payload)['status'] == 'planning'
    assert planner.started.wait(1)
    assert app.prompt(payload)['status'] == 'planning'
    app.stop()
    finish(app, planner)
    assert runtime.dispatched == []
    assert app.prompt(payload)['status'] == 'cancelled'
    assert planner.calls == 1
    with pytest.raises(Conflict, match='already used'):
        app.prompt({**payload, 'prompt': 'Move now'})
    with pytest.raises(Conflict, match='scene changed'):
        app.prompt({**payload, 'request_id': 'new_request'})


def test_query_plan_completes_once_and_job_does_not_expose_internal_fields():
    runtime, planner = Runtime(), Planner()
    app = Application(runtime, planner)
    result = app.prompt(request(runtime))
    assert not any(key.startswith('_') for key in result)
    finish(app, planner)
    result = app.prompt(request(runtime))
    assert result['status'] == 'answered'
    assert len(runtime.dispatched) == 1
    assert planner.calls == 1


def test_stop_text_does_not_call_model():
    runtime, planner = Runtime(), Planner()
    app = Application(runtime, planner)
    result = app.prompt(request(runtime, prompt='Stop all robots!'))
    assert result['status'] == 'succeeded'
    assert runtime.stops == 1
    assert planner.calls == 0


def test_stop_text_works_with_full_history_and_saturated_planning_workers():
    runtime, planner = Runtime(), Planner()
    app = Application(runtime, planner)
    app.worker_count = 2
    app.jobs = {f'old-{i}': {'status': 'cancelled'} for i in range(100)}
    result = app.prompt(request(runtime, prompt='Stop all robots'))
    assert result['status'] == 'succeeded'
    assert runtime.stops == 1 and planner.calls == 0
    assert len(app.jobs) == 100


@pytest.mark.parametrize('overrides', [
    {'robot_ids': ['go2-1', 'go2-1']}, {'robot_ids': ['unknown']},
    {'prompt': ' '}, {'prompt': 'a'*2001}, {'request_id': '../x'}, {'generation': None},
])
def test_invalid_prompt_does_not_reach_model(overrides):
    runtime, planner = Runtime(), Planner()
    with pytest.raises(ValueError):
        Application(runtime, planner).prompt(request(runtime, **overrides))
    assert planner.calls == 0


def test_scene_edit_cannot_race_pending_plan():
    runtime, planner = Runtime(), Planner()
    app = Application(runtime, planner)
    app.prompt(request(runtime))
    with pytest.raises(Conflict, match='Stop'):
        app.edit('spawn', {'kind': 'go2', 'name': 'helper'})
    app.stop()
    finish(app, planner)


def test_loopback_http_checks_origin_token_host_and_json_before_stop():
    runtime, planner = Runtime(), Planner()
    server = serve(runtime, planner, port=0)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    port = server.server_port

    def http(method, path, body=None, headers=None):
        connection = HTTPConnection('127.0.0.1', port, timeout=3)
        connection.request(method, path, body=body, headers=headers or {})
        response = connection.getresponse()
        result = response.status, json.loads(response.read())
        connection.close()
        return result

    try:
        status, config = http('GET', '/api/config')
        assert status == 200 and len(config['csrf_token']) >= 32
        headers = {'Content-Type': 'application/json', 'X-Playground-Token': config['csrf_token']}
        assert http('POST', '/api/stop', '{}', {'Content-Type': 'application/json'})[0] == 403
        assert http('POST', '/api/stop', '{}', {**headers, 'Origin': 'http://127.0.0.1:9999'})[0] == 403
        assert http('POST', '/api/stop', '{}', {**headers, 'Host': f'evil.example:{port}'})[0] == 403
        assert http('GET', '/api/config', headers={'Host': f'evil.example:{port}'})[0] == 403
        assert http('POST', '/api/stop', '{}', {**headers, 'Content-Type': 'text/plain'})[0] == 400
        assert http('POST', '/api/stop', '{"x": NaN}', headers)[0] == 400
        assert runtime.stops == 0
        assert http('POST', '/api/stop', '{}', headers)[0] == 200
        assert runtime.stops == 1
    finally:
        server.shutdown()
        server.server_close()
        thread.join(2)
