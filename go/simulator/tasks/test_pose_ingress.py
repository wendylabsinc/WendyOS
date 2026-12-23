"""Received odometry faults must survive the ROS-to-native transport boundary."""
import importlib.util
import math
from pathlib import Path
from types import SimpleNamespace as S
import unittest
from unittest.mock import patch

import numpy as np


class Node:
    def __init__(self, *_):
        pass
    def create_subscription(self, *_):
        pass


class Executor:
    def add_node(self, *_):
        pass


def load_sensors():
    rotation_spec = importlib.util.spec_from_file_location('go2_localization', Path(__file__).with_name('go2_localization.py'))
    rotation_module = importlib.util.module_from_spec(rotation_spec)
    rotation_spec.loader.exec_module(rotation_module)
    dependencies = {
        'go2_localization': rotation_module,
        'robot_profile': S(ROBOT='g1', module=lambda _: S(LIDAR_POSITION=np.zeros(3))),
        'nav_msgs.msg': S(Odometry=object),
        'rclpy.executors': S(SingleThreadedExecutor=Executor),
        'rclpy.node': S(Node=Node),
        'rclpy.qos': S(qos_profile_sensor_data=object()),
        'sensor_msgs.msg': S(LaserScan=object, PointCloud2=object),
    }
    spec = importlib.util.spec_from_file_location('pose_ingress_fixture', Path(__file__).with_name('localize_sensors.py'))
    module = importlib.util.module_from_spec(spec)
    with patch.dict('sys.modules', dependencies):
        spec.loader.exec_module(module)
    return module.EpisodeSensors


def odom(capture, x=5., roll=0.):
    vector = lambda x=0., y=0., z=0.: S(x=x, y=y, z=z)
    return S(header=S(stamp=S(sec=int(capture), nanosec=round((capture-int(capture))*1e9)), frame_id='odom'),
             child_frame_id='base_link',
             pose=S(pose=S(position=vector(x, 6., .8), orientation=S(x=math.sin(roll/2), y=0., z=0., w=math.cos(roll/2)))),
             twist=S(twist=S(linear=vector(), angular=vector())))


class PoseIngressTests(unittest.TestCase):
    def test_intermediate_jump_tilt_and_repeated_capture_are_preserved(self):
        sensor = load_sensors()('fifo-test', 0., stream_odometry=True)
        sensor.on_odom(odom(10.))
        sensor.on_odom(odom(10.02, x=100., roll=1.))
        sensor.on_odom(odom(10.04))
        sensor.on_odom(odom(10.04))
        frames = sensor.odometry_observations()
        self.assertEqual([f['stamp'] for f in frames], [10., 10.02, 10.04, 10.04])
        self.assertEqual(frames[1]['odom'][0], 95.)
        self.assertLess(frames[1]['up'], .9)
        self.assertEqual(frames[-1]['odom'], [0., 0., 0.])
        self.assertEqual(sensor.odometry_observations(), [])

    def test_overflow_fails_instead_of_dropping_an_unvalidated_pose(self):
        sensor = load_sensors()('overflow-test', 0., stream_odometry=True)
        for i in range(128):
            sensor.on_odom(odom(10.+i*.02))
        with self.assertRaisesRegex(RuntimeError, 'overflowed'):
            sensor.on_odom(odom(13.))
        self.assertEqual(len(sensor.pose_updates), 128)

    def test_other_sensor_consumers_do_not_accumulate_native_pose_messages(self):
        sensor = load_sensors()('legacy-test', 0.)
        for i in range(150):
            sensor.on_odom(odom(10.+i*.02))
        self.assertEqual(sensor.odometry_observations(), [])


if __name__ == '__main__':
    unittest.main()
