"""Run codesign-files.sh against a local stub of the code-signing service."""
import base64
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import subprocess
import tempfile
import threading
import unittest

SCRIPT = Path(__file__).resolve().parent / 'codesign-files.sh'
TOKEN = 'stub-oidc-token-must-not-leak'


class Stub(BaseHTTPRequestHandler):
    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
        self.server.requests.append((self.path, self.headers['Authorization'], body))
        status = self.server.statuses.pop(0) if self.server.statuses else 200
        if status == 200:
            envelope = base64.b64encode(f'{body["algorithm"]}:{body["digest"]}'.encode()).decode()
            payload = {'format': 'cms', 'envelope': envelope, 'request_id': 'r'}
        else:
            payload = {'code': 'RATE_LIMITED' if status == 429 else 'RULE_NOT_MATCHED', 'message': 'stub'}
        data = json.dumps(payload).encode()
        self.send_response(status)
        if status == 429:
            self.send_header('Retry-After', '1')
        self.send_header('Content-Type', 'application/json')
        self.send_header('Content-Length', str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, *args):
        pass


class CodesignFilesTests(unittest.TestCase):
    def setUp(self):
        self.server = ThreadingHTTPServer(('127.0.0.1', 0), Stub)
        self.server.requests, self.server.statuses = [], []
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.server.shutdown)
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = Path(tmp.name)
        self.files = [self.dir / 'agent with spaces.tar.gz', self.dir / 'cli.zip']
        for i, path in enumerate(self.files):
            path.write_bytes(b'release bytes %d' % i)

    def run_script(self):
        env = dict(os.environ, FILES='\n'.join(map(str, self.files)), CODESIGN_TOKEN=TOKEN,
                   CODESIGN_URL=f'http://127.0.0.1:{self.server.server_port}/v1/sign/blob')
        result = subprocess.run(['bash', str(SCRIPT)], env=env, text=True, capture_output=True, timeout=60)
        self.assertNotIn(TOKEN, result.stdout + result.stderr)
        return result

    def test_signs_each_file_with_both_algorithms_over_sha384(self):
        result = self.run_script()
        self.assertEqual(result.returncode, 0, result.stderr)
        expected = [f'{f}.{s}.p7s' for f in self.files for s in ('mldsa', 'ecdsa')]
        self.assertEqual(result.stdout.splitlines(), expected)
        self.assertEqual(len(self.server.requests), 4)
        for path, auth, body in self.server.requests:
            self.assertEqual((path, auth), ('/v1/sign/blob', f'Bearer {TOKEN}'))
        for f in self.files:
            digest = hashlib.sha384(f.read_bytes()).hexdigest()
            for suffix, algorithm in (('mldsa', 'ml-dsa'), ('ecdsa', 'ecdsa')):
                self.assertIn({'digest': digest, 'digest_alg': 'sha384', 'format': 'cms',
                               'request_timestamp': True, 'algorithm': algorithm},
                              [body for _, _, body in self.server.requests])
                self.assertEqual(Path(f'{f}.{suffix}.p7s').read_bytes(), f'{algorithm}:{digest}'.encode())

    def test_rate_limit_is_retried(self):
        self.server.statuses = [429]
        result = self.run_script()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(len(self.server.requests), 5)

    def test_refusal_fails_without_retry(self):
        self.server.statuses = [403]
        result = self.run_script()
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(len(self.server.requests), 1)
        self.assertIn('RULE_NOT_MATCHED', result.stderr)
        self.assertEqual(result.stdout, '')


if __name__ == '__main__':
    unittest.main()
