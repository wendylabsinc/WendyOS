"""Independent ROS participant. Publish heartbeats and observe them across removal."""
import json
import os
from pathlib import Path
import time

import rclpy
from rclpy.executors import SingleThreadedExecutor
from sensor_msgs.msg import Image
from std_msgs.msg import UInt8, UInt64

name = Path("/perception/identity").read_text().strip()
topic = "/" + name + "/image_raw"
rclpy.init()
peer = rclpy.create_node(name + "_peer")
listener = rclpy.create_node(name + "_receiver")
executor = SingleThreadedExecutor()
executor.add_node(peer)
executor.add_node(listener)
heartbeat = peer.create_publisher(UInt64, "/" + name + "/heartbeat", 10)
phase = peer.create_publisher(UInt8, "/" + name + "/phase", 10)
received = sent = images = 0

def beat(message):
    global received
    received = message.data

def image(message):
    global images
    if message.header.frame_id == name:
        images += 1

listener.create_subscription(UInt64, "/" + name + "/heartbeat", beat, 10)
listener.create_subscription(Image, topic, image, 10)

def sample():
    global sent
    sent += 1
    heartbeat.publish(UInt64(data=sent))
    control = Path("/tmp/request-phase")
    if control.exists():
        phase.publish(UInt8(data=int(control.read_text())))
    state = dict(time=time.monotonic(), heartbeat=received, images=images,
                 nodes=sorted(peer.get_node_names()),
                 writers=sorted(e.node_name for e in peer.get_publishers_info_by_topic(topic)),
                 readers=sorted(e.node_name for e in peer.get_subscriptions_info_by_topic(topic)))
    Path("/tmp/sample.new").write_text(json.dumps(state))
    os.replace("/tmp/sample.new", "/tmp/sample.json")

peer.create_timer(0.2, sample)
executor.spin()
