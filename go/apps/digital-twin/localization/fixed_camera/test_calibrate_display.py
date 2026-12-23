import concurrent.futures
from pathlib import Path
import tempfile
import unittest

import numpy as np

try:
    import onnx
except ImportError as exc:
    raise unittest.SkipTest("ONNX export tooling is required for calibration tests") from exc
from onnx import TensorProto, helper

from calibrate_display import export, freeze_support, publish_pair, session
from reference_views import spatial_splits


class DisplayCalibrationTests(unittest.TestCase):
    def test_reference_score_uses_same_embedding_as_pose(self):
        embedding = helper.make_tensor_value_info("rgb", TensorProto.FLOAT, [1, 2])
        poses = helper.make_tensor_value_info("heads", TensorProto.FLOAT, [1, 2])
        graph = helper.make_graph(
            [helper.make_node("Identity", ["rgb"], ["heads"])], "test", [embedding], [poses]
        )
        model = helper.make_model(graph, opset_imports=[helper.make_opsetid("", 17)], ir_version=8)
        center = np.array([4.0, 7.0], np.float32)
        references = center + np.eye(2, dtype=np.float32)
        freeze_support(model, "rgb", center, references)
        network = session(model)
        for vector, score in (([5, 7], 1.0), ([3, 6], -(2**-0.5))):
            rgb = np.array([vector], np.float32)
            heads, room_similarity = network.run(["heads", "room_similarity"], {"rgb": rgb})
            np.testing.assert_array_equal(heads, rgb)
            np.testing.assert_allclose(room_similarity, [score], atol=1e-6)

    def test_every_view_from_one_tile_belongs_to_one_split(self):
        tiles = [(x, y) for x in range(10) for y in range(4)]
        repeated = tiles * 4
        assignments = spatial_splits(repeated, 1427)
        self.assertEqual({"test", "train", "calibration"}, set(assignments))
        self.assertEqual(assignments, spatial_splits(tiles, 1427) * 4)

    def test_publication_is_atomic_and_idempotent_for_concurrent_exports(self):
        with tempfile.TemporaryDirectory() as name:
            root = Path(name)

            def write_pair(folder, payload):
                folder.mkdir()
                for file in ("pose.onnx", "pose-model.json"):
                    (folder / file).write_bytes(payload)

            out = root / "result"
            staging = [root / str(i) for i in range(3)]
            for path in staging:
                write_pair(path, b"a")
            with concurrent.futures.ThreadPoolExecutor(3) as executor:
                list(executor.map(lambda path: publish_pair(path, out), staging))
            conflicting = root / "conflicting"
            write_pair(conflicting, b"b")
            with self.assertRaises(FileExistsError):
                publish_pair(conflicting, out)
            self.assertEqual([b"a", b"a"], sorted(file.read_bytes() for file in out.iterdir()))
            with self.assertRaisesRegex(ValueError, "separate directory"):
                export(None, out, None, [], out)


if __name__ == "__main__":
    unittest.main()
