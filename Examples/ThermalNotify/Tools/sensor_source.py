#!/usr/bin/env python3
"""Read Martien's TC001 Max ROS temperature topic; supervise ThermalNotify.

Only temperature measurements cross the pipe. Preview/RGB encodings are refused.
The Python boundary is rclpy; detection, notifications and recording stay in Swift.
"""
import array
import json
import os
import re
import subprocess
import sys
import time


def decode(message, topic, now_ns):
    stamp = message.header.stamp.sec * 1_000_000_000 + message.header.stamp.nanosec
    if not 0 <= message.header.stamp.nanosec < 1_000_000_000 or stamp <= 0:
        raise ValueError("missing or malformed sensor acquisition time")
    if not -2_000_000_000 <= now_ns - stamp < 3_000_000_000:
        raise ValueError("sensor acquisition time is stale or in the future")
    if message.encoding != "16SC1" or (message.width, message.height) != (256, 192):
        raise ValueError("expected TC001 Max 256×192 signed Celsius × 50 grid")
    stride = message.step
    if stride < 512 or stride > 4096 or len(message.data) != stride * 192:
        raise ValueError("malformed thermal grid stride or payload")
    raw = bytes(message.data)
    pixels = array.array("h")
    pixels.frombytes(b"".join(raw[y * stride:y * stride + 512] for y in range(192)))
    if pixels.itemsize != 2:
        raise ValueError("unsupported signed-short representation")
    if bool(message.is_bigendian) != (sys.byteorder == "big"):
        pixels.byteswap()
    # The agent declares -32768 as no reading; never treat it as a cold sample.
    valid = [(n, value) for n, value in enumerate(pixels) if value != -32768]
    if not valid or any(value / 50 < -273.15 for _, value in valid):
        raise ValueError("thermal grid has no valid temperatures or invalid Celsius values")
    index, hottest = max(valid, key=lambda item: item[1])
    return {"topic": topic, "stampNs": stamp, "celsius": hottest / 50,
            "x": index % 256, "y": index // 256, "width": 256, "height": 192}


def main():
    import rclpy
    from rclpy.node import Node
    from rclpy.qos import qos_profile_sensor_data
    from sensor_msgs.msg import Image

    topic = os.environ.get("THERMAL_SENSOR_TOPIC", "")
    if re.fullmatch(r"/wendy_device/[A-Za-z0-9_/]+/temperature", topic) is None:
        raise ValueError("THERMAL_SENSOR_TOPIC must name the discovered device temperature topic")
    command = sys.argv[1:]
    if not command:
        raise ValueError("missing ThermalNotify executable")
    rclpy.init()
    node = Node("thermalnotify_temperature_reader")
    child = subprocess.Popen(command + ["--sensor-stdin"], stdin=subprocess.PIPE,
                             text=True, bufsize=1)
    last_stamp = None
    last_fresh = time.monotonic()
    last_problem = None

    def emit(value):
        if child.poll() is not None:
            raise RuntimeError(f"ThermalNotify exited with status {child.returncode}")
        child.stdin.write(json.dumps(value, allow_nan=False) + "\n")
        child.stdin.flush()

    def unavailable(message):
        nonlocal last_problem
        if message != last_problem:
            emit({"topic": topic, "stampNs": 0, "error": message})
            last_problem = message

    def receive(message):
        nonlocal last_stamp, last_fresh, last_problem
        try:
            reading = decode(message, topic, time.time_ns())
            if last_stamp is not None and reading["stampNs"] <= last_stamp:
                raise ValueError("repeated or out-of-order sensor acquisition time")
        except ValueError as error:
            unavailable(str(error))
            return
        last_stamp = reading["stampNs"]
        last_fresh = time.monotonic()
        last_problem = None
        emit(reading)

    def check():
        if child.poll() is not None:
            raise RuntimeError(f"ThermalNotify exited with status {child.returncode}")
        if time.monotonic() - last_fresh >= 3:
            unavailable("No fresh temperature grid for three seconds")

    try:
        node.create_subscription(Image, topic, receive, qos_profile_sensor_data)
        node.create_timer(0.5, check)
        rclpy.spin(node)
    except (KeyboardInterrupt, rclpy.executors.ExternalShutdownException):
        pass
    finally:
        node.destroy_node()
        if rclpy.ok():
            rclpy.shutdown()
        child.stdin.close()
        if child.poll() is None:
            child.terminate()
        try:
            child.wait(timeout=5)
        except subprocess.TimeoutExpired:
            child.kill()
            child.wait()


if __name__ == "__main__":
    main()
