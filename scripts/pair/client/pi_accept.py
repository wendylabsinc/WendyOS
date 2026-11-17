"""Exercise installed Pi against an existing localhost Wendy Net forward."""
import argparse
import ast
import json
import os
from pathlib import Path
import shutil
import signal
import subprocess
import time
import urllib.request


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--output', type=Path, required=True, help='New directory for isolated fixture and evidence')
    args = parser.parse_args()
    root = args.output.resolve()
    root.mkdir(parents=True, exist_ok=False)
    agent = root / 'agent'
    fixture = root / 'fixture'
    agent.mkdir()
    fixture.mkdir()
    shutil.copyfile(Path(__file__).with_name('pi-models.json'), agent / 'models.json')
    source = fixture / 'calculator.py'
    source.write_text('def add(a, b):\n    return a - b\n')
    model = 'inference-coder30b:latest'
    with urllib.request.urlopen('http://127.0.0.1:18080/v1/models', timeout=15) as response:
        inventory = json.load(response)
    if model not in [entry['id'] for entry in inventory.get('data', [])]:
        raise RuntimeError('Expected model is not advertised through the Wendy Net forward')
    (root / 'inventory.json').write_text(json.dumps(inventory, indent=2))
    env = dict(os.environ, PI_CODING_AGENT_DIR=str(agent), PI_TELEMETRY='0', PI_OFFLINE='1')
    command = ['pi', '--provider', 'wendy-pair', '--model', model,
               '--thinking', 'off', '--mode', 'json', '--print', '--offline',
               '--no-session', '--no-extensions', '--no-mcp', '--no-skills',
               '--no-context-files', '--no-prompt-templates', '--no-themes',
               '--tools', 'read,edit',
               'Read calculator.py using the read tool. Its add(a, b) function incorrectly subtracts. '
               'Use the edit tool to make it return a + b. Keep the function signature and change '
               'nothing else. After the successful edit, briefly explain what you fixed.']
    version = subprocess.run(['pi', '--version'], capture_output=True, text=True, check=True).stdout.strip()
    started = time.monotonic()
    process = subprocess.Popen(command, cwd=fixture, env=env, stdout=subprocess.PIPE,
                               stderr=subprocess.PIPE, text=True, start_new_session=True)
    try:
        stdout, stderr = process.communicate(timeout=600)
    except subprocess.TimeoutExpired:
        os.killpg(process.pid, signal.SIGKILL)
        stdout, stderr = process.communicate()
        (root / 'pi.jsonl').write_text(stdout)
        (root / 'pi.stderr').write_text(stderr)
        raise RuntimeError('Pi timed out after 600 seconds; evidence retained') from None
    duration = time.monotonic() - started
    (root / 'pi.jsonl').write_text(stdout)
    (root / 'pi.stderr').write_text(stderr)
    events = []
    for line in stdout.splitlines():
        try:
            events.append(json.loads(line))
        except json.JSONDecodeError:
            pass
    tools = [e for e in events if e.get('type') == 'tool_execution_end']
    succeeded = {e.get('toolName') for e in tools if e.get('isError') is False}
    deltas = sum(e.get('type') == 'message_update' and
                 e.get('assistantMessageEvent', {}).get('type') == 'text_delta' for e in events)
    errors = [e for e in events if e.get('type') == 'message_end' and
              e.get('message', {}).get('stopReason') == 'error']
    if process.returncode or errors or not {'read', 'edit'} <= succeeded or deltas < 2:
        raise RuntimeError(f'Pi acceptance failed: exit={process.returncode}, tools={succeeded}, '
                           f'text_delta_events={deltas}, model_errors={len(errors)}')
    # Inspect before executing: this fixture permits exactly a single addition function.
    actual = ast.parse(source.read_text())
    wanted = ast.parse('def add(a, b):\n    return a + b\n')
    if ast.dump(actual) != ast.dump(wanted):
        raise RuntimeError('Pi changed more than the requested addition function')
    namespace = {}
    exec(compile(actual, 'calculator.py', 'exec'), {'__builtins__': {}}, namespace)
    cases = [(2, 3, 5), (-2, 3, 1), (0, 0, 0), (1.5, 2.25, 3.75)]
    for a, b, expected in cases:
        if namespace['add'](a, b) != expected:
            raise RuntimeError('Edited function failed an arithmetic check')
    result = {'pi_version': version, 'seconds': round(duration, 3), 'exit_code': process.returncode,
              'text_delta_events': deltas, 'successful_tools': sorted(succeeded),
              'arithmetic_cases_passed': len(cases), 'model': model,
              'transport': 'existing localhost:18080 Wendy Net forward'}
    (root / 'result.json').write_text(json.dumps(result, indent=2) + '\n')
    print(json.dumps(result, indent=2))


if __name__ == '__main__':
    main()
