"""Connect a Go2 entity's local Wendy teleop lease to the MuJoCo physics loop."""

import http.client
import json
import math
import threading
import time
from http.server import ThreadingHTTPServer

REMOTE_PORT = 8903
STATUS_PORT = 18903
POLL_SECONDS = .02
OUTAGE_LIMIT_SECONDS = 2.
TRANSPORT_ERRORS = (OSError, http.client.IncompleteRead)


def handlers(control_class, handler_for, *, clock=time.monotonic):
    class Control(control_class):
        def __init__(self):
            # The simulation reads the leased velocity at each physics step.
            super().__init__(lambda *_: None, clock=clock)
            self.receipts_lock = threading.Lock()
            self.released_count = 0
            self.zero_drive_count = 0

        def drive(self, payload):
            with self.receipts_lock:
                response = super().drive(payload)
                if not any(response["velocity"]):
                    self.zero_drive_count += 1
                return response

        def release(self, payload):
            with self.receipts_lock:
                response = super().release(payload)
                self.released_count += 1
                return response

        def status(self):
            with self.receipts_lock:
                return dict(super().status(), released_count=self.released_count,
                            zero_drive_count=self.zero_drive_count)

    app_handler = handler_for(Control())

    class ReadOnlyStatus(app_handler):
        def do_GET(self):
            if self.path == "/api/status":
                super().do_GET()
            else:
                self.json(404, {"error": "Not found"})

        def do_POST(self):
            self.json(405, {"error": "This endpoint only serves remote status"})

    return app_handler, ReadOnlyStatus


class RemoteReceiver:
    """The physics thread alone writes commands to its Simulation instance."""

    def __init__(self, endpoint, *, clock=time.monotonic):
        self.endpoint = endpoint
        self.clock = clock
        self.next_poll = 0.
        self.deadline = 0.
        self.velocity = (0., 0., 0.)
        self.disconnected_at = None

    def _read_status(self):
        conn = http.client.HTTPConnection(self.endpoint, timeout=.25)
        try:
            conn.request("GET", "/api/status")
            response = conn.getresponse()
            if response.status != 200:
                raise RuntimeError(f"Go2 remote status failed (HTTP {response.status})")
            state = json.loads(response.read())
        finally:
            conn.close()
        def finite(value):
            return type(value) in (float, int) and math.isfinite(value)

        velocity = state.get("velocity") if isinstance(state, dict) else None
        if (not isinstance(velocity, list) or len(velocity) != 3 or not all(map(finite, velocity))
                or type(state.get("enabled")) != bool or not finite(state.get("heartbeat_remaining"))
                or not finite(state.get("deadman_seconds"))
                or not 0 <= state["heartbeat_remaining"] <= state["deadman_seconds"]
                or (not state["enabled"] and (any(velocity) or state["heartbeat_remaining"] != 0))):
            raise ValueError("invalid Go2 remote status")
        return state

    def status(self):
        # Readiness and final scoring need affirmative evidence from the guest.
        try:
            return self._read_status()
        except TRANSPORT_ERRORS:
            return self._read_status()

    def step(self, sim, owner):
        start = self.clock()
        if start >= self.next_poll:
            try:
                state = self._read_status()
                self.velocity = state["velocity"]
                # Anchor at request start so time in transit cannot extend motion.
                self.deadline = start + state["heartbeat_remaining"] if state["enabled"] else 0.
                self.disconnected_at = None
            except Exception as error:
                sim.stop(token=owner)
                self.deadline = 0.
                self.velocity = (0., 0., 0.)
                if not isinstance(error, TRANSPORT_ERRORS):
                    raise
                if self.disconnected_at is None:
                    self.disconnected_at = start
                if self.clock() - self.disconnected_at >= OUTAGE_LIMIT_SECONDS:
                    raise RuntimeError("Go2 remote status remained unreachable for 2 seconds") from error
            self.next_poll = self.clock() + POLL_SECONDS
        velocity = self.velocity if self.clock() < self.deadline else (0., 0., 0.)
        try:
            sim.command_velocity(*velocity, token=owner)
        except ValueError:
            sim.stop(token=owner)
            raise
        sim.step()
        if sim.mode not in ("standing", "moving"):
            raise RuntimeError(f"Unexpected Go2 mode: {sim.mode}")


if __name__ == "__main__":
    from teleop import TeleopControl, handler_for

    app, observer = handlers(TeleopControl, handler_for)
    with (ThreadingHTTPServer(("127.0.0.1", REMOTE_PORT), app) as local,
          ThreadingHTTPServer(("0.0.0.0", STATUS_PORT), observer) as status):
        worker = threading.Thread(target=status.serve_forever, daemon=True)
        worker.start()
        try:
            local.serve_forever()
        finally:
            status.shutdown()
            worker.join()
