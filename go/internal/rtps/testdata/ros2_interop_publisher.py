#!/usr/bin/env python3
"""Publish with a real ROS 2 node whose publishers exist from start-up.

Creates one sensor_msgs/msg/CompressedImage publisher per --topic, prints
{"ready": true}, and publishes on each until it is killed or --timeout
seconds have passed.
"""
import argparse
import json
import time

import rclpy
from rclpy.qos import qos_profile_sensor_data
from sensor_msgs.msg import CompressedImage


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--topic', action='append', required=True)
    parser.add_argument('--timeout', type=float, required=True)
    args = parser.parse_args()

    rclpy.init()
    node = rclpy.create_node('wendy_interop_publisher')
    publishers = [node.create_publisher(CompressedImage, topic, qos_profile_sensor_data)
                  for topic in args.topic]
    print(json.dumps({'ready': True}), flush=True)

    msg = CompressedImage()
    msg.format = 'jpeg'
    msg.data = bytes(range(256))
    deadline = time.monotonic() + args.timeout
    while rclpy.ok() and time.monotonic() < deadline:
        msg.header.stamp = node.get_clock().now().to_msg()
        for publisher in publishers:
            publisher.publish(msg)
        time.sleep(0.1)
    node.destroy_node()
    rclpy.shutdown()


if __name__ == '__main__':
    main()
