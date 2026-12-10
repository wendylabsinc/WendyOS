"""Replay recorded clouds into native readiness or matching without actuators."""
import argparse
import base64
import hashlib
import json
from pathlib import Path
import selectors
import subprocess
import time

import numpy as np


def replay(folder, room, native, profile, match=False):
    report = json.loads((folder / 'diagnostics.json').read_text())
    frames = []
    for artifact in report['artifacts']:
        path = folder / Path(artifact['path']).name
        if hashlib.sha256(path.read_bytes()).hexdigest() != artifact['sha256']:
            raise ValueError('Observation digest mismatch')
        with np.load(path, allow_pickle=False) as data:
            frames.append({k: data[k].copy() for k in data.files})
    if not frames:
        raise ValueError('No captured observations')
    # Rebase capture time for an offline replay. Original intervals and geometry remain intact.
    process = subprocess.Popen([str(native.resolve()), '--search'], stdin=subprocess.PIPE,
                               stdout=subprocess.PIPE, text=True, bufsize=1)
    selector = selectors.DefaultSelector()
    selector.register(process.stdout, selectors.EVENT_READ)
    def send(value):
        process.stdin.write(json.dumps(value) + '\n'); process.stdin.flush()
    output = []
    try:
        send(dict(type='init', room=room, profile=profile, defer_start=True))
        begin = time.monotonic()
        index, ready = 0, False
        while time.monotonic() - begin < 12:
            send(dict(type='heartbeat'))
            elapsed = time.monotonic() - begin
            if ready and index < len(frames) and elapsed >= float(frames[index]['stamp'] - frames[0]['stamp']):
                f = frames[index]
                send(dict(type='observation', points_f32=base64.b64encode(f['points'].astype('<f4').tobytes()).decode(),
                          odom=f['odom'].tolist(), height=float(f['height']), up=float(f['up']),
                          neutral=bool(f['neutral']), stamp=time.time()))
                index += 1
                if match and index == 1:
                    send(dict(type="start"))
            for key, _ in selector.select(.1):
                line = key.fileobj.readline()
                if not line:
                    raise RuntimeError('Native replay exited')
                message = json.loads(line)
                if message['type'] == 'ready': ready = True
                if message['type'] == 'command':
                    # No actuator is connected. Stop is acknowledged; movement is refused.
                    send(dict(type='ack', id=message['id'], error='' if message.get('kind') == 'stop' else 'Offline replay cannot execute motion'))
                if message['type'] in ('readiness', 'status', 'error'):
                    output.append(message)
            if index == len(frames) and output and elapsed > float(frames[-1]['stamp']-frames[0]['stamp']) + .4:
                break
        if index != len(frames) or not output:
            raise RuntimeError('Replay did not consume every captured frame')
        return dict(schema='wendy.observation-replay.v1', mode='matching-without-actuators' if match else 'readiness-only',
                    timestamps='rebased for offline replay', frames=index, reports=output)
    finally:
        selector.close()
        process.terminate()
        try: process.wait(timeout=2)
        except subprocess.TimeoutExpired: process.kill(); process.wait()


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('folder', type=Path)
    parser.add_argument('--match', action='store_true', help='Run matching with every motion command refused')
    parser.add_argument('--room', type=Path, default=Path('room.json'))
    parser.add_argument('--native', type=Path, default=Path('native-localizer'))
    args = parser.parse_args()
    from robot_profile import SEARCH_PROFILE
    print(json.dumps(replay(args.folder, json.loads(args.room.read_text()), args.native, SEARCH_PROFILE, args.match)))
