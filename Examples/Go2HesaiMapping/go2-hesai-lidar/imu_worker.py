#!/usr/bin/env python3
"""Isolated Unitree Go2 IMU + leg-odometry streamer on enP8p1s0 (Domain 0).

Subscribes to rt/sportmodestate (and rt/lowstate fallback) via unitree_sdk2py
in a separate process to avoid CycloneDDS Domain-0 collisions with rclpy.
Streams newline-delimited JSON at ~25 Hz to stdout.
"""
import json
import os
import sys
import threading
import time

os.environ.pop("CYCLONEDDS_URI", None)

from unitree_sdk2py.core.channel import ChannelFactoryInitialize, ChannelSubscriber
from unitree_sdk2py.idl.unitree_go.msg.dds_ import LowState_, SportModeState_


def main():
    iface = sys.argv[1] if len(sys.argv) > 1 else "enP8p1s0"
    lock = threading.Lock()
    latest = {
        "sport_count": 0,
        "low_count": 0,
        "roll": 0.0,
        "pitch": 0.0,
        "yaw": 0.0,
        "gz": 0.0,
        "px": 0.0,
        "py": 0.0,
        "pz": 0.0,
        "vx": 0.0,
        "vy": 0.0,
        "wz": 0.0,
        "mode": -1,
        "body_height": 0.0,
        "ts": 0.0,
    }

    try:
        ChannelFactoryInitialize(0, iface)
    except Exception as exc:
        print(json.dumps({"ok": False, "error": str(exc)}), flush=True)
        sys.exit(1)

    def on_sport(msg):
        now = time.monotonic()
        with lock:
            latest["sport_count"] += 1
            imu = msg.imu_state
            latest["roll"] = float(imu.rpy[0])
            latest["pitch"] = float(imu.rpy[1])
            latest["yaw"] = float(imu.rpy[2])
            latest["gz"] = float(imu.gyroscope[2])
            latest["px"] = float(msg.position[0])
            latest["py"] = float(msg.position[1])
            latest["pz"] = float(msg.position[2])
            latest["vx"] = float(msg.velocity[0])
            latest["vy"] = float(msg.velocity[1])
            latest["wz"] = float(msg.yaw_speed)
            latest["mode"] = int(msg.mode)
            latest["body_height"] = float(msg.body_height)
            latest["ts"] = now

    def on_low(msg):
        now = time.monotonic()
        with lock:
            latest["low_count"] += 1
            if latest["sport_count"] == 0:
                imu = msg.imu_state
                latest["roll"] = float(imu.rpy[0])
                latest["pitch"] = float(imu.rpy[1])
                latest["yaw"] = float(imu.rpy[2])
                latest["gz"] = float(imu.gyroscope[2])
                latest["ts"] = now

    sub_sport = ChannelSubscriber("rt/sportmodestate", SportModeState_)
    sub_sport.Init(on_sport, 1)
    sub_low = ChannelSubscriber("rt/lowstate", LowState_)
    sub_low.Init(on_low, 1)

    print(json.dumps({"ok": True, "ready": True, "iface": iface}), flush=True)

    while True:
        time.sleep(0.04)  # 25 Hz stream
        with lock:
            if latest["ts"] <= 0.0:
                continue
            out = dict(latest)
        out["age_s"] = round(time.monotonic() - out["ts"], 3)
        try:
            print(json.dumps(out), flush=True)
        except BrokenPipeError:
            break


if __name__ == "__main__":
    main()
