#!/usr/bin/env python3
"""Publish with a real ROS 2 node until terminated.

Prints {"ready": true} once the publisher exists, then publishes
sensor_msgs/msg/Temperature messages at --rate per second. The temperature
counts up from 1 and the frame ID is --frame-id, so a reader can tell which
run of the publisher a message came from.
"""
import argparse
import json

import rclpy
from rclpy.qos import DurabilityPolicy, HistoryPolicy, QoSProfile, ReliabilityPolicy
from sensor_msgs.msg import Temperature


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--topic', required=True)
    parser.add_argument('--frame-id', required=True)
    parser.add_argument('--reliability', choices=['reliable', 'best_effort'], default='reliable')
    parser.add_argument('--rate', type=float, default=25.0)
    args = parser.parse_args()

    rclpy.init()
    node = rclpy.create_node('wendy_interop_talker')
    reliability = (ReliabilityPolicy.RELIABLE if args.reliability == 'reliable'
                   else ReliabilityPolicy.BEST_EFFORT)
    qos = QoSProfile(
        history=HistoryPolicy.KEEP_LAST, depth=10,
        reliability=reliability, durability=DurabilityPolicy.VOLATILE)
    publisher = node.create_publisher(Temperature, args.topic, qos)
    sent = 0

    def publish():
        nonlocal sent
        sent += 1
        msg = Temperature()
        msg.header.stamp = node.get_clock().now().to_msg()
        msg.header.frame_id = args.frame_id
        msg.temperature = float(sent)
        publisher.publish(msg)

    node.create_timer(1.0 / args.rate, publish)
    print(json.dumps({'ready': True}), flush=True)
    try:
        rclpy.spin(node)
    except (KeyboardInterrupt, rclpy.executors.ExternalShutdownException):
        pass
    finally:
        node.destroy_node()
        rclpy.try_shutdown()


if __name__ == '__main__':
    main()
