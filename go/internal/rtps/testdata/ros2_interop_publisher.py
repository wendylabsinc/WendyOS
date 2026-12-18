#!/usr/bin/env python3
"""Publish with a real ROS 2 node whose publishers exist from start-up.

Creates one CompressedImage (or RGB8 Image with --image) publisher per --topic, prints
{"ready": true}, and publishes on each until it is killed or --timeout
seconds have passed.
"""
import argparse
import json
import time

import rclpy
from rclpy.qos import qos_profile_sensor_data
from sensor_msgs.msg import CompressedImage, Image


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--topic', action='append', required=True)
    parser.add_argument('--timeout', type=float, required=True)
    parser.add_argument('--image', action='store_true')
    args = parser.parse_args()

    rclpy.init()
    node = rclpy.create_node('wendy_interop_publisher')
    message_type = Image if args.image else CompressedImage
    publishers = [node.create_publisher(message_type, topic, qos_profile_sensor_data)
                  for topic in args.topic]
    print(json.dumps({'ready': True}), flush=True)

    msg = message_type()
    if args.image:
        msg.width, msg.height = 32, 24
        msg.encoding, msg.step = 'rgb8', 96
        msg.data = bytes(range(256)) * 9
    else:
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
