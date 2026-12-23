"""Loopback peer awareness viewer and bearer-protected simulator controls."""
import argparse
import copy
import hmac
from http.server import ThreadingHTTPServer
import json
import os
from pathlib import Path
import signal
import threading
from urllib.parse import urlparse

from ground.server import Handler as GroundHandler
from .physics import World, CAPABILITIES
from .peers import Unavailable
from .runtime import Runtime


class Handler(GroundHandler):
    def do_GET(self):
        path, runtime = urlparse(self.path).path, self.server.runtime
        if path in ('/api/map', '/api/blueprint'):
            return self.send(runtime.blueprint)
        if path == '/api/context':
            with runtime.lock:
                return self.send({'run_id': runtime.run_id, 'epoch': runtime.world.epoch,
                                  'simulation_anchor_unix_ns': runtime.anchor_unix_ns,
                                  'frame': runtime.frame, 'blueprint_sha256': runtime.blueprint['id'],
                                  'generation': runtime.generation,
                                  'robots': {name: {'capabilities': CAPABILITIES, 'manipulator': False}
                                             for name in runtime.world.robots}})
        if path in ('/api/sensors', '/api/pose'):
            with runtime.lock:
                value = copy.deepcopy(runtime.sensor_state)
                value['ready'] = runtime.sensor_ready()
                return self.send(value)
        if path == '/api/peers':
            with runtime.lock:
                return self.send(runtime.peer_snapshot())
        return super().do_GET()

    def do_POST(self):
        try:
            supplied = self.headers.get('Authorization', '')
            if not hmac.compare_digest(supplied, 'Bearer '+self.server.bridge_token):
                raise PermissionError('operator/bridge bearer token required')
            origin = self.headers.get('Origin')
            if origin and origin not in {f'http://127.0.0.1:{self.server.server_port}', f'http://localhost:{self.server.server_port}'}:
                raise PermissionError('cross-origin simulator mutation refused')
            if urlparse(self.path).path != '/api/peers':
                return super().do_POST()
            size = int(self.headers.get('Content-Length', 0))
            if not 0 < size <= 192*1024:
                raise ValueError('verified pair request exceeds budget')
            payload = json.loads(self.rfile.read(size))
            if not isinstance(payload, dict):
                raise ValueError('request body must be an object')
            return self.send(self.server.runtime.receive_pair(payload))
        except PermissionError as error:
            self.send({'error': str(error)}, 403)
        except Unavailable as error:
            self.send({'error': str(error), 'code': 'peer_position_unavailable'}, 409)
        except (ValueError, KeyError, TypeError) as error:
            self.send({'error': str(error)}, 400)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--port', type=int, default=8935)
    parser.add_argument('--seed', type=int, default=43)
    parser.add_argument('--frame-id', default='courtyard')
    parser.add_argument('--record-dir', type=Path)
    args = parser.parse_args()
    token = os.environ.get('PEER_BRIDGE_TOKEN', '')
    if len(token) < 32 or token.strip() != token:
        parser.error('set PEER_BRIDGE_TOKEN to a random secret of at least 32 characters')
    runtime = Runtime(World(seed=args.seed), record_dir=args.record_dir, frame_id=args.frame_id)
    server = ThreadingHTTPServer(('127.0.0.1', args.port), Handler)
    server.runtime, server.bridge_token = runtime, token
    server.static_root = Path(__file__).parent/'static'
    runtime.thread = threading.Thread(target=runtime.run, daemon=True)
    runtime.thread.start()
    runtime.start_sensors()
    def stop(*_):
        runtime.stop()
        runtime.quit.set()
        threading.Thread(target=server.shutdown, daemon=True).start()
    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGINT, stop)
    print(f'Peer awareness at http://127.0.0.1:{server.server_port}; waiting for authenticated Start', flush=True)
    try:
        server.serve_forever()
    finally:
        runtime.stop()
        runtime.quit.set()
        runtime.thread.join(2)
        runtime.sensor_thread.join(2)
        server.server_close()
        if runtime.recorder:
            runtime.recorder.close()


if __name__ == '__main__':
    main()
