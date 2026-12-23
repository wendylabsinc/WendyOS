import json
import unittest

from check import APP, camera_samples


class AppLogReplay(unittest.TestCase):
    def test_reassembles_stdout_chunks_and_skips_partial_lines(self):
        chunks = [
            (APP, "stdout", 'end of an old line}\n'),
            ("another-app", "stdout", '{"sequence":44}\n'),
            (APP, "stdout", '{"sequence":'),
            (APP, "stderr", "scene input unavailable\n"),
            (APP, "stdout", '7}'),
            (APP, "stdout", '\n{"sequence":8}\n{"sequ'),
        ]
        output = "\n".join(json.dumps({"service": service, "attributes": {"stream": stream}, "body": body})
                           for service, stream, body in chunks)
        self.assertEqual(list(camera_samples(output)), [{"sequence": 7}, {"sequence": 8}])
