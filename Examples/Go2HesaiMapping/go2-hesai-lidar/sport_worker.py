#!/usr/bin/env python3
"""Isolated subprocess for Unitree Go2 SportClient (avoids CycloneDDS domain-0 conflict with rclpy).

Reads newline-delimited JSON commands on stdin:
  {"cmd": "ping"}
  {"cmd": "move", "vx": 0.55, "vy": 0.0, "wz": 0.0}
  {"cmd": "stop"}
  {"cmd": "stand"}
Replies with one JSON line per command on stdout. Always calls StopMove() on EOF/exit.
"""
import json
import os
import sys

# Clear any rclpy/Wendy CYCLONEDDS_URI so unitree_sdk2py initializes Domain 0 cleanly on enP8p1s0.
os.environ.pop("CYCLONEDDS_URI", None)

from unitree_sdk2py.core.channel import ChannelFactoryInitialize
from unitree_sdk2py.go2.sport.sport_client import SportClient


def main():
    iface = sys.argv[1] if len(sys.argv) > 1 else "enP8p1s0"
    try:
        ChannelFactoryInitialize(0, iface)
        client = SportClient(enableLease=False)
        client.SetTimeout(0.3)
        client.Init()
        print(json.dumps({"ok": True, "ready": True, "iface": iface}), flush=True)
    except Exception as exc:
        print(json.dumps({"ok": False, "error": str(exc)}), flush=True)
        sys.exit(1)

    try:
        for line in sys.stdin:
            line = line.strip()
            if not line:
                continue
            try:
                req = json.loads(line)
                cmd = req.get("cmd")
                if cmd == "ping":
                    print(json.dumps({"ok": True}), flush=True)
                elif cmd == "move":
                    code = client.Move(float(req["vx"]), float(req.get("vy", 0.0)), float(req["wz"]))
                    print(json.dumps({"ok": code in (0, None), "code": code}), flush=True)
                elif cmd == "stop":
                    code = client.StopMove()
                    print(json.dumps({"ok": True, "code": code}), flush=True)
                elif cmd == "stand":
                    code1 = client.RecoveryStand()
                    import time as _t
                    _t.sleep(1.5)
                    code2 = client.BalanceStand()
                    print(json.dumps({"ok": code1 in (0, None) and code2 in (0, None), "code": [code1, code2]}), flush=True)
                else:
                    print(json.dumps({"ok": False, "error": f"unknown cmd {cmd}"}), flush=True)
            except Exception as exc:
                print(json.dumps({"ok": False, "error": str(exc)}), flush=True)
    finally:
        try:
            client.StopMove()
        except Exception:
            pass


if __name__ == "__main__":
    main()
