#!/usr/bin/env python3
"""Start a Go2-owned room on Linux without opening an Apple client."""
import argparse
import json
import time
from localization.fixed_camera.twin_mcp import call_action
from ros_contributor import request

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument('serial', help='A Go2 already paired and connected on the twin gateway')
endpoint = parser.add_mutually_exclusive_group()
endpoint.add_argument('--endpoint', help='Existing room HTTP tunnel (legacy service)')
endpoint.add_argument('--mcp-endpoint', default='http://127.0.0.1:8792/mcp',
                      help='Digital twin MCP listener or authenticated forwarded endpoint')
args = parser.parse_args()


def robot(operation, **fields):
    body = dict(Operation=operation, **fields)
    if args.endpoint:
        return request(args.endpoint, '/v1/robot', body, 'POST')
    status, text = call_action(args.mcp_endpoint, 'robot_session', body)
    if status != 200:
        raise RuntimeError(text)
    return json.loads(text)


handle = robot('open', Serial=args.serial)['Handle']
try:
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        state = robot('poll', Handle=handle)['Snapshot']
        if state['Pose']:
            result = robot('start-room', Handle=handle, Sequence=1)
            print('Created room', result['RoomID'], flush=True)
            break
        time.sleep(.2)
    else:
        raise RuntimeError('No fresh robot pose; no room was created')
finally:
    # Release control. The Linux service keeps the observation subscription.
    robot('close', Handle=handle)
