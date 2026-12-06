"""Model proposals are data; only the runtime can dispatch validated actions."""
import copy
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import sys
import threading
import time

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from playground.prompts import Planner, ProviderConfig, TOOL_NAME, validate_plan


@pytest.fixture
def scene():
    return {'generation': 'current-generation', 'scene_revision': 'scene-2',
        'robots': [
            {'id': 'go2-a', 'name': 'Alice', 'kind': 'go2', 'capabilities': ['observe', 'hold', 'navigate', 'approach_peer'],
             'estimate': {'available': True, 'position_m': [0., 0., .3], 'yaw': 0.}},
            {'id': 'go2-b', 'name': 'Bob', 'kind': 'go2', 'capabilities': ['observe', 'hold', 'navigate', 'approach_peer']},
            {'id': 'drone-a', 'kind': 'drone', 'capabilities': ['observe', 'hold', 'navigate', 'takeoff', 'land'], 'airborne': False}],
        'landmarks': [{'id': 'loading dock', 'label': 'Loading dock'}, {'id': 'courtyard', 'label': 'Courtyard'}]}


def proposal():
    return {'actions': [{'robot_id': 'go2-a', 'action': 'navigate', 'target': {'landmark': 'loading dock'}}],
            'timeout_s': 60, 'message': 'Proposed navigation to the loading dock.'}


def response(plan):
    return {'status': 'completed', 'output': [{'type': 'function_call', 'name': TOOL_NAME, 'arguments': json.dumps(plan)}]}


def test_model_plans_with_selected_robot_capabilities_and_only_allowed_context(scene):
    sent = []
    scene['api_key'] = 'host-secret'
    scene['robots'][0]['qpos'] = [999, 999]
    scene['robots'][0]['estimate']['internal_file'] = '/private/path'
    def transport(path, payload):
        sent.append((path, payload))
        return response(proposal())
    planner = Planner(ProviderConfig('openai', 'selected-model', 'https://api.openai.com/v1', 'fake-secret', 'responses'), transport=transport)
    result = planner.plan('Alice, check the loading dock.', ['go2-a'], scene)
    assert result['actions'] == proposal()['actions']
    assert planner.info()['mode'] == 'model'
    path, wire = sent[0]
    assert path == '/responses' and wire['store'] is False
    assert wire['tool_choice'] == {'type': 'function', 'name': TOOL_NAME}
    assert wire['tools'][0]['strict'] and not wire['parallel_tool_calls']
    encoded = json.dumps(wire)
    assert all(value not in encoded for value in ('host-secret', 'fake-secret', 'qpos', '/private/path', 'current-generation'))
    content = json.loads(wire['input'][0]['content'])
    assert content['scene']['selected_robot_ids'] == ['go2-a']
    assert content['scene']['robots'][0]['estimate']['position_m'] == [0., 0., .3]


@pytest.mark.parametrize('bad', ['unselected', 'unknown_robot', 'duplicate', 'coordinate', 'code', 'unknown_landmark', 'self_peer', 'unknown_peer', 'gripper', 'takeoff_go2', 'bool_budget', 'oversized_budget', 'unknown_field', 'hold_over_budget'])
def test_model_cannot_expand_capability_identity_or_budget(scene, bad):
    plan = proposal()
    action = plan['actions'][0]
    if bad == 'unselected': action['robot_id'] = 'go2-b'
    if bad == 'unknown_robot': action['robot_id'] = 'invented'
    if bad == 'duplicate': plan['actions'].append(copy.deepcopy(action))
    if bad == 'coordinate': action['target'] = {'x': 2, 'y': 3}
    if bad == 'code': action['code'] = 'print(1)'
    if bad == 'unknown_landmark': action['target'] = {'landmark': 'invented'}
    if bad in ('self_peer', 'unknown_peer'):
        action['action'] = 'approach_peer'; action['target'] = {'peer': 'go2-a' if bad == 'self_peer' else 'invented'}
    if bad == 'gripper': action['action'] = 'handoff'
    if bad == 'takeoff_go2': action.update(action='takeoff', altitude_m=1.8); action.pop('target')
    if bad == 'bool_budget': plan['timeout_s'] = True
    if bad == 'oversized_budget': plan['timeout_s'] = 9999
    if bad == 'unknown_field': plan['generation'] = 'resurrect-old-command'
    if bad == 'hold_over_budget':
        plan['timeout_s'] = 2; action.update(action='hold', duration_s=3); action.pop('target')
    with pytest.raises(ValueError):
        validate_plan(plan, ['go2-a'], scene)


def test_capability_revocation_and_missing_robot_are_rechecked(scene):
    planner = Planner(ProviderConfig('local', 'model', 'http://127.0.0.1:1234/v1', api='responses'), transport=lambda *_: response(proposal()))
    scene['robots'][0]['capabilities'] = ['observe']
    with pytest.raises(ValueError): planner.plan('go there', ['go2-a'], scene)
    with pytest.raises(ValueError): planner.plan('go there', ['deleted-robot'], scene)


def test_takeoff_limits_null_fields_and_finite_flight_are_explicit(scene):
    plan = {'actions': [{'robot_id': 'drone-a', 'action': 'takeoff', 'target': None, 'altitude_m': None, 'duration_s': None}],
            'timeout_s': 60, 'message': 'Proposed takeoff.'}
    result = validate_plan(plan, ['drone-a'], scene)
    assert result['actions'] == [{'robot_id': 'drone-a', 'action': 'takeoff', 'altitude_m': 1.8}]
    assert 'return to launch and land' in result['message']
    plan['message'] = 'Sky will return to launch and land after taking off.'
    assert validate_plan(plan, ['drone-a'], scene)['message'] == plan['message']
    for altitude in (1., 3., float('nan'), True):
        plan['actions'][0]['altitude_m'] = altitude
        with pytest.raises(ValueError): validate_plan(plan, ['drone-a'], scene)


def test_offline_is_labelled_and_does_not_guess_arbitrary_prompts(scene):
    planner = Planner()
    assert planner.info()['mode'] == 'commands'
    assert planner.plan('go to loading dock', ['go2-a'], scene)['actions'] == proposal()['actions']
    unknown = planner.plan('Go hunt for snacks and bring them back.', ['go2-a'], scene)
    assert unknown['actions'] == [] and 'Built-in command mode' in unknown['message']
    with pytest.raises(ValueError): planner.plan('take off', ['go2-a'], scene)
    assert planner.plan('approach go2-b', ['go2-a'], scene)['actions'][0]['target'] == {'peer': 'go2-b'}


def test_grounded_drone_hold_has_no_flight_note_and_drone_tasks_are_serial(scene):
    plan = {'actions': [{'robot_id': 'drone-a', 'action': 'hold', 'duration_s': 2}],
            'timeout_s': 60, 'message': 'Hold on the ground.'}
    assert validate_plan(plan, ['drone-a'], scene)['message'] == plan['message']
    scene['robots'].append({**scene['robots'][-1], 'id': 'drone-b'})
    plan['actions'].append({'robot_id': 'drone-b', 'action': 'takeoff'})
    with pytest.raises(ValueError, match='only one drone'):
        validate_plan(plan, ['drone-a', 'drone-b'], scene)


@pytest.mark.parametrize('bad', ['incomplete', 'no_call', 'wrong_tool', 'two_calls', 'duplicate_json', 'nan_json', 'invalid_json'])
def test_invalid_model_output_never_falls_back_to_commands(scene, bad):
    value = response(proposal())
    if bad == 'incomplete': value['status'] = 'incomplete'
    if bad == 'no_call': value['output'] = []
    if bad == 'wrong_tool': value['output'][0]['name'] = 'run_shell'
    if bad == 'two_calls': value['output'].append(copy.deepcopy(value['output'][0]))
    if bad == 'duplicate_json': value['output'][0]['arguments'] = '{"actions":[],"actions":[],"timeout_s":60,"message":"No"}'
    if bad == 'nan_json': value['output'][0]['arguments'] = '{"actions":[],"timeout_s":NaN,"message":"No"}'
    if bad == 'invalid_json': value['output'][0]['arguments'] = 'not a JSON proposal'
    planner = Planner(ProviderConfig('local', 'model', 'http://127.0.0.1:1234/v1', api='responses'), transport=lambda *_: value)
    with pytest.raises((ValueError, RuntimeError)): planner.plan('go to loading dock', ['go2-a'], scene)


def test_chat_compatible_function_response(scene):
    def transport(path, payload):
        assert path == '/chat/completions' and payload['tools'][0]['function']['name'] == TOOL_NAME
        return {'choices': [{'finish_reason': 'tool_calls', 'message': {'tool_calls': [
            {'type': 'function', 'function': {'name': TOOL_NAME, 'arguments': json.dumps(proposal())}}]}}]}
    planner = Planner(ProviderConfig('local', 'local-model', 'http://127.0.0.1:1234/v1'), transport=transport)
    assert planner.plan('check the dock', ['go2-a'], scene)['actions'] == proposal()['actions']


def test_saved_config_and_explicit_endpoint_never_mix_credentials(tmp_path, monkeypatch):
    monkeypatch.setattr(Path, 'home', classmethod(lambda cls: tmp_path))
    for name in list(os.environ):
        if name.startswith(('PLAYGROUND_', 'WENDY_CHAT_', 'OPENAI_')): monkeypatch.delenv(name)
    directory = tmp_path/'.wendy'; directory.mkdir()
    (directory/'chat.json').write_text(json.dumps({'provider': 'openai', 'model': 'saved-model', 'base_url': 'https://api.openai.com/v1', 'api_key': 'saved-private-key'}))
    planner = Planner.from_environment()
    assert planner.config.api == 'responses' and planner.config.api_key == 'saved-private-key'
    assert 'saved-private-key' not in repr(planner.config)+json.dumps(planner.info())
    monkeypatch.setenv('PLAYGROUND_LLM_PROVIDER', 'local')
    monkeypatch.setenv('PLAYGROUND_LLM_BASE_URL', 'http://127.0.0.1:1234/v1')
    monkeypatch.setenv('PLAYGROUND_LLM_MODEL', 'local-model')
    monkeypatch.setenv('OPENAI_API_KEY', 'also-private')
    local = Planner.from_environment()
    assert local.config.api_key == '' and local.config.model == 'local-model'
    monkeypatch.setenv('PLAYGROUND_PLANNER', 'commands')
    assert Planner.from_environment().info()['mode'] == 'commands'


def test_network_timeout_is_bounded_and_errors_do_not_expose_provider_body(scene):
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *_): pass
        def do_POST(self):
            self.rfile.read(int(self.headers['Content-Length']))
            if self.path.startswith('/slow/'): time.sleep(.35)
            try:
                self.send_response(401); self.end_headers(); self.wfile.write(b'private-provider-body fake-secret')
            except OSError:
                pass
    server = ThreadingHTTPServer(('127.0.0.1', 0), Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True); thread.start()
    try:
        base = f'http://127.0.0.1:{server.server_port}'
        planner = Planner(ProviderConfig('local', 'model', base, 'fake-secret', 'responses', .5))
        with pytest.raises(RuntimeError) as error: planner.plan('observe', ['go2-a'], scene)
        assert '401' in str(error.value) and 'private-provider-body' not in str(error.value) and 'fake-secret' not in str(error.value)
        slow = Planner(ProviderConfig('local', 'model', base+'/slow', 'fake-secret', 'responses', .15))
        started = time.monotonic()
        with pytest.raises(RuntimeError): slow.plan('observe', ['go2-a'], scene)
        assert time.monotonic()-started < .3
    finally:
        server.shutdown(); server.server_close(); thread.join(2)


def test_redirect_does_not_forward_credentials(scene):
    arrived = []
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *_): pass
        def do_POST(self):
            self.rfile.read(int(self.headers['Content-Length']))
            if self.path == '/destination': arrived.append(self.headers.get('Authorization'))
            self.send_response(307); self.send_header('Location', '/destination'); self.end_headers()
    server = ThreadingHTTPServer(('127.0.0.1', 0), Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True); thread.start()
    try:
        planner = Planner(ProviderConfig('local', 'model', f'http://127.0.0.1:{server.server_port}', 'fake-secret', 'responses', 1))
        with pytest.raises(RuntimeError): planner.plan('observe', ['go2-a'], scene)
        assert not arrived
    finally:
        server.shutdown(); server.server_close(); thread.join(2)
