"""Exercise the passive pose endpoint without a camera, robot or saved room."""
import threading
import time
import unittest
from types import SimpleNamespace
from unittest.mock import Mock, patch

from g1_site_localization import G1SiteLocalization, MAX_AGE
from service import RoomService


class PoseObservationTest(unittest.TestCase):
    def setUp(self):
        # Only the alignment and recording hooks are stubs. add_state and
        # status use the same validated packet and freshness gate as production.
        g1 = self.g1 = G1SiteLocalization.__new__(G1SiteLocalization)
        g1.lock = threading.Lock()
        g1.samples = [1]
        g1.trajectory = []
        g1.engine = SimpleNamespace(
            lock=threading.Lock(), identity={}, state="placed", source=None,
            transform={"yaw_rad": 0.0, "translation_xy_m": [0.5, 1.5]}, confidence={})
        g1.room_map_frames = g1.room_map_walls = 0
        g1.room_map_score = g1.verified_view = g1.state = g1.still_pose = g1.anchor = None
        g1.auto_reverify = False
        g1.epoch = g1.aligned_epoch = 1
        g1.alignment_checks = lambda: []
        g1.placement_id = lambda fit: "test"
        g1.can_walk = lambda fit: True
        g1.record_room_map = Mock()
        self.packet = dict(frames=10, x=1., y=2., yaw=0.1, mode="idle",
                           calibrated=True, lidar_age_s=0.1, odom_epoch="a")
        g1.scan_at = time.monotonic()
        g1.add_state(self.packet)
        self.service = RoomService.__new__(RoomService)
        self.service.g1_localization = g1

    def observe(self):
        return self.service.result("/v1/console/g1-pose/observation", {})

    def test_passive_observation_does_not_refresh_or_record(self):
        first = self.observe()
        self.assertTrue(first["connected"])
        observed = first["observed_at_ms"]
        self.assertGreater(observed, 0)
        self.assertEqual((first["pose"]["x"], first["pose"]["y"]), (1.5, 3.5))
        with patch("time.time_ns", return_value=(observed + 10) * 1_000_000):
            self.g1.add_state(self.packet)
            self.assertEqual(self.observe()["observed_at_ms"], observed)
            self.g1.add_state({**self.packet, "frames": 11})
            self.assertEqual(self.observe()["observed_at_ms"], observed + 10)
        self.g1.record_room_map.assert_not_called()
        normal = self.service.result("/v1/console/g1-pose", {})
        self.assertNotIn("observed_at_ms", normal)
        self.g1.record_room_map.assert_called_once()

    def test_expired_data_and_absent_mapper(self):
        self.g1.frames_at -= MAX_AGE + 1
        state = self.observe()
        self.assertFalse(state["connected"])
        self.assertIsNone(state["observed_at_ms"])
        self.assertIsNone(state["pose"])
        self.g1.record_room_map.assert_not_called()
        self.service.g1_localization = None
        with self.assertRaises(KeyError):
            self.observe()

    def test_epoch_reset_cannot_relabel_the_previous_frame(self):
        self.assertIsNotNone(self.observe()["observed_at_ms"])
        frame_at = self.g1.frames_at
        self.g1.add_state({**self.packet, "odom_epoch": "b"})
        self.assertEqual(self.g1.frames_at, frame_at)
        self.assertIsNone(self.observe()["observed_at_ms"])
        self.g1.record_room_map.assert_not_called()
