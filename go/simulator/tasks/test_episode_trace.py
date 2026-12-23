import hashlib
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace as S
import unittest

import numpy as np

from episode_trace import EpisodeTrace, odometry_message, physics_sample


class TraceTests(unittest.TestCase):
    @staticmethod
    def received(trace, stamp):
        trace.record('observation_received', cloud_capture_wall_unix_s=stamp/1e9,
                     ros_odometry={'capture_wall_unix_ns': stamp-10000})

    @staticmethod
    def processed(trace, stamp):
        trace.record('native_readiness', readiness={'pose_captured_unix_nanos': stamp})

    def test_epoch_bounds_hash_and_failure_evidence(self):
        with tempfile.TemporaryDirectory() as root:
            trace = EpisodeTrace(root, 'episode', 1, max_rows=5)
            trace.bind('epoch-a')
            self.assertFalse(trace.record('physics', sample_epoch='epoch-b'))
            self.assertTrue(trace.record('episode_error', error='guard stopped'))
            for i in range(10):
                trace.record('control', value=i)
            report = trace.close()
            data = Path(report['path']).read_bytes()
            rows = [json.loads(line) for line in data.splitlines()]
            self.assertEqual(len(rows), 5)
            self.assertEqual(report['sha256'], hashlib.sha256(data).hexdigest())
            self.assertEqual(report['bytes'], len(data))
            self.assertEqual(report['dropped']['epoch_mismatch'], 1)
            self.assertGreater(report['dropped']['row_limit'], 0)
            self.assertFalse(report['complete'])
            self.assertTrue(report['finalized'])
            self.assertTrue(any(row['kind'] == 'episode_error' for row in rows))
            self.assertTrue(all('wall_unix_ns' in row and 'monotonic_ns' in row for row in rows))
            self.assertEqual(trace.close(), report)

    def test_byte_bound_and_path_validation(self):
        with tempfile.TemporaryDirectory() as root:
            with self.assertRaises(ValueError):
                EpisodeTrace(root, '../escape', 1)
            trace = EpisodeTrace(root, 'small', 1, max_bytes=500)
            self.assertFalse(trace.record('oversize', value='x' * 1000))
            result = trace.close()
            self.assertLessEqual(result['bytes'], 500)
            self.assertGreater(result['dropped']['byte_limit'], 0)

    def test_cloud_pairs_first_last_exact_indices_and_stamp(self):
        with tempfile.TemporaryDirectory() as root:
            trace = EpisodeTrace(root, 'clouds', 2, capture_clouds=True)
            trace.bind(7)
            clean = np.array([[1., 0, 0], [0, 2, 0], [0, 0, 3]], dtype='<f4')
            indices = np.array([0, 2])
            for n in range(10):
                stamp = 1_000_000_000 + n*100_000_000
                trace.cloud_pair(clean, clean[indices] * 1.01, indices,
                                 dict(epoch=7, capture_wall_unix_ns=stamp, frame='lidar_link'))
                self.received(trace, stamp)
                self.processed(trace, stamp)
            trace.close()
            self.assertEqual([a['capture_wall_unix_ns'] for a in trace.cloud_artifacts], [1_000_000_000, 1_100_000_000, 1_800_000_000, 1_900_000_000])
            for artifact in trace.cloud_artifacts:
                with np.load(artifact['path'], allow_pickle=False) as archive:
                    np.testing.assert_array_equal(archive['source_indices'], indices)
                    np.testing.assert_allclose(archive['noisy'], archive['clean'][archive['source_indices']] * 1.01)
                    self.assertEqual(json.loads(str(archive['metadata']))['epoch'], 7)
                    self.assertEqual(json.loads(str(archive['metadata']))['selection'], 'first2_last2_native_processed')
                self.assertEqual(artifact['sha256'], hashlib.sha256(Path(artifact['path']).read_bytes()).hexdigest())

    def test_native_cloud_selection_out_of_order_missing_stamps_and_epoch(self):
        with tempfile.TemporaryDirectory() as root:
            trace = EpisodeTrace(root, 'processed', 1, capture_clouds=True)
            trace.bind(7)
            cloud = np.array([[.1, .2, -.8]], dtype='<f4')
            original = cloud.copy()
            for n in [8, 2, 9, 1, 6, 3]:
                stamp = 1_796_000_000_000_000_000+n*100_000_000
                self.processed(trace, stamp+128)  # Existing float64 timestamp precision.
                trace.cloud_pair(cloud, cloud, np.array([0]), dict(epoch=7, capture_wall_unix_ns=stamp))
                self.received(trace, stamp)
            # A matching native timestamp alone cannot retain an unreceived cloud.
            stamp = 1_797_000_000_000_000_000
            trace.cloud_pair(cloud, cloud, np.array([0]), dict(epoch=7, capture_wall_unix_ns=stamp))
            self.processed(trace, stamp)
            trace.record('native_status', robot={})
            self.assertEqual([s['metadata']['capture_wall_unix_ns'] for s in [*trace.first_clouds,*trace.last_clouds]],
                             [1_796_000_000_000_000_000+n*100_000_000 for n in [1,2,8,9]])
            np.testing.assert_array_equal(cloud, original)
            trace.bind(8)
            trace.cloud_pair(cloud, cloud, np.array([0]), dict(epoch=7, capture_wall_unix_ns=stamp))
            self.received(trace, stamp)
            self.processed(trace, stamp)
            report = trace.close()
            self.assertEqual(trace.cloud_artifacts, [])
            self.assertEqual(report['paired_cloud_capture']['counts']['epoch_rejected'], 1)
            self.assertEqual(report['paired_cloud_capture']['counts']['invalid_native_stamp'], 1)

    def test_unmatched_publisher_ring_stays_bounded(self):
        with tempfile.TemporaryDirectory() as root:
            trace = EpisodeTrace(root, 'bounded_clouds', 1, capture_clouds=True)
            trace.bind(1)
            cloud = np.zeros((1,3), dtype='<f4')
            for n in range(100):
                trace.cloud_pair(cloud, cloud, np.array([0]), dict(epoch=1, capture_wall_unix_ns=n+1))
            report = trace.close()
            self.assertEqual(len(trace.pending_clouds), 16)
            self.assertEqual(trace.cloud_artifacts, [])
            self.assertEqual(report['paired_cloud_capture']['counts']['unmatched_pair_evictions'], 84)

    def test_separate_odometry_does_not_acknowledge_a_different_cloud(self):
        with tempfile.TemporaryDirectory() as root:
            trace = EpisodeTrace(root, 'separate', 1, capture_clouds=True)
            trace.bind(1)
            cloud = np.zeros((1, 3), dtype='<f4')
            stamp = 1_796_000_000_000_000_000
            trace.cloud_pair(cloud, cloud, np.array([0]), dict(epoch=1, capture_wall_unix_ns=stamp))
            self.received(trace, stamp)
            trace.record('native_status', robot={'PoseCapturedUnixNanos': stamp, 'ScanReceivedUnixNanos': stamp-100_000_000})
            self.assertFalse(trace.pending_clouds[0].get('matched'))
            trace.record('native_readiness', readiness={'pose_captured_unix_nanos': stamp+20_000_000, 'cloud_captured_unix_nanos': stamp})
            self.assertTrue(trace.pending_clouds[0]['matched'])
            trace.close()
            self.assertEqual(len(trace.cloud_artifacts), 1)

    def test_private_physics_snapshot_and_odom_share_capture_time_without_mutation(self):
        import mujoco
        model = mujoco.MjModel.from_xml_string('''<mujoco><worldbody>
            <geom type="plane" size="2 2 .1"/>
            <body name="pelvis" pos="0 0 .2"><freejoint/><geom type="sphere" size=".05" mass="1"/>
            <body name="left_ankle_roll_link" pos="0 .1 -.18"><geom type="sphere" size=".03" mass=".1"/></body>
            <body name="right_ankle_roll_link" pos="0 -.1 -.18"><geom type="sphere" size=".03" mass=".1"/></body>
            </body></worldbody></mujoco>''')
        data = mujoco.MjData(model)
        mujoco.mj_forward(model, data)
        before = data.qpos.copy()
        vec = lambda a, b, c: S(x=a, y=b, z=c)
        odom = S(header=S(stamp=S(sec=10, nanosec=20), frame_id='odom'), child_frame_id='base_link',
                 pose=S(pose=S(position=vec(1, 2, .2), orientation=S(w=1, x=0, y=0, z=0))),
                 twist=S(twist=S(linear=vec(.1, 0, 0), angular=vec(0, 0, .2))))
        state = dict(wall_timestamp_ns=10_000_000_020, time=.4, position=data.qpos[:3].copy(),
                     quaternion_wxyz=data.qpos[3:7].copy(), linear_velocity_body=np.zeros(3),
                     angular_velocity_body=np.zeros(3), joint_position=np.zeros(0), joint_velocity=np.zeros(0), joint_effort=np.zeros(0))
        sample = physics_sample(S(model=model, data=data, sim=S(body_id=model.body('pelvis').id)), state, odom)
        self.assertEqual(sample['capture_wall_unix_ns'], sample['ros_odometry']['capture_wall_unix_ns'])
        self.assertEqual(set(sample['feet']), {'left_ankle_roll_link', 'right_ankle_roll_link'})
        self.assertTrue(all(foot['contacts'] for foot in sample['feet'].values()))
        np.testing.assert_array_equal(data.qpos, before)
        np.testing.assert_allclose(sample['com_world'], data.subtree_com[model.body('pelvis').id])


if __name__ == '__main__':
    unittest.main()
