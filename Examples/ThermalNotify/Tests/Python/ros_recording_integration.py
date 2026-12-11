#!/usr/bin/env python3
"""Linux container test: real DDS temperature images -> app -> fake Data socket.

No device connection or Cloud notification is made. This verifies event framing,
not Wendy Data episode creation or actual TC001 hardware capture.
"""
import array
import json
import os
from pathlib import Path
import socket
import struct
import subprocess
import sys
import tempfile
import threading
import time

import rclpy
from rclpy.node import Node
from sensor_msgs.msg import Image

TOPIC = "/wendy_device/tc001_max/temperature"
events = []
errors = []


def exact(conn, count):
    result = b""
    while len(result) < count:
        part = conn.recv(count - len(result))
        if not part:
            raise RuntimeError("truncated application record")
        result += part
    return result


def serve(server):
    try:
        while len(events) < 2:
            conn, _ = server.accept()
            with conn:
                conn.settimeout(5)
                size = struct.unpack(">I", exact(conn, 4))[0]
                assert 0 < size <= 65536
                event = json.loads(exact(conn, size))
                events.append(event)
                if len(events) == 1:
                    # Exercise partial acknowledgement reads.
                    reply = json.dumps({"state": "recorded"}).encode()
                    framed = struct.pack(">I", len(reply)) + reply
                    conn.sendall(framed[:2])
                    time.sleep(0.02)
                    conn.sendall(framed[2:])
                # The second ACK is deliberately lost. No automatic retrigger.
    except Exception as error:
        errors.append(repr(error))


with tempfile.TemporaryDirectory(prefix="thermalnotify-test-") as temp:
    server = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    path = str(Path(temp) / "data.sock")
    server.bind(path)
    server.listen(4)
    server.settimeout(45)
    worker = threading.Thread(target=serve, args=(server,), daemon=True)
    worker.start()
    env = dict(os.environ, THERMAL_SENSOR_TOPIC=TOPIC,
               THERMAL_NOTIFY_THRESHOLD_CELSIUS="50", THERMAL_NOTIFY_HOLD_SECONDS="2",
               THERMAL_NOTIFY_DELIVERY="monitor-only", THERMAL_RECORDING_CAMPAIGN="exxon-thermal-alerts",
               WENDY_DATA_SOCKET=path)
    output = Path(temp) / "monitor.log"
    with output.open("w") as log:
        app = subprocess.Popen([sys.executable, "-u", "/app/sensor_source.py", "/ThermalNotify"],
                               env=env, stdout=log, stderr=subprocess.STDOUT)
        rclpy.init()
        node = Node("thermalnotify_test_publisher")
        publisher = node.create_publisher(Image, TOPIC, 10)

        def publish(celsius, seconds, encoding="16SC1", frozen=False):
            deadline = time.monotonic() + seconds
            fixed = time.time_ns()
            while time.monotonic() < deadline:
                assert app.poll() is None, output.read_text()
                msg = Image()
                stamp = fixed if frozen else time.time_ns()
                msg.header.stamp.sec, msg.header.stamp.nanosec = divmod(stamp, 10**9)
                msg.header.frame_id = "wendy_device/tc001_max/temperature"
                msg.width, msg.height, msg.step = 256, 192, 512
                msg.encoding = encoding
                values = array.array("h", [1250] * (256 * 192))
                values[0] = -32768
                values[9 * 256 + 12] = round(celsius * 50)
                msg.is_bigendian = sys.byteorder == "big"
                msg.data = values.tobytes()
                publisher.publish(msg)
                time.sleep(0.1)

        try:
            publish(25, 3)  # Discovery and reader warmup.
            publish(60, 0.4)
            publish(25, 2.5)
            publish(60, 2.5, encoding="rgb8")
            publish(60, 3.5, frozen=True)
            assert len(events) == 0, events
            publish(62.4, 3.5)
            assert len(events) == 1, (events, output.read_text())
            publish(70, 2)
            assert len(events) == 1, events
            publish(25, 3)
            publish(63, 3.5)
            assert len(events) == 2, (events, output.read_text())
            publish(65, 1)
            worker.join(timeout=5)
            assert not errors, errors
            assert len({e["attributes"]["notification_id"] for e in events}) == 2
            for event in events:
                assert event["type"] == "event" and event["name"] == "thermal_threshold_exceeded"
                assert event["client_boottime_nanos"] > 0 and event["boot_id"]
                attrs = event["attributes"]
                assert attrs["threshold_celsius"] == 50 and attrs["max_celsius"] > 50
                assert attrs["source_id"] == "ros2:" + TOPIC
                assert attrs["pixel_x"] == 12 and attrs["pixel_y"] == 9
                assert attrs["recording_campaign"] == "exxon-thermal-alerts"
            text = output.read_text()
            assert "acknowledgement uncertain" in text, text
            assert "MONITOR ONLY" in text, text
            print("PASS: real ROS thermal grids -> confirmed heat -> two framed Wendy Data events")
            print("PASS: short spikes, preview images and frozen frames produce no events")
            print("PASS: sustained heat is latched; cooling rearms; lost ACK does not retrigger")
            print("PASS: source time, Celsius maximum, threshold, coordinates and UUID preserved")
            print(text)
        finally:
            app.terminate()
            try:
                app.wait(timeout=8)
            except subprocess.TimeoutExpired:
                app.kill()
                app.wait()
            node.destroy_node()
            rclpy.shutdown()
            server.close()
