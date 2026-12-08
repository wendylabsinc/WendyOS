"""A latest-frame preview for viewers, independent of detector sampling."""
from contextlib import contextmanager
import json
import threading
import time


class CameraVideo:
    def __init__(self, read, hz=12, max_age_s=1):
        self.read = read
        self.interval = 1 / hz
        self.max_age_s = max_age_s
        self.changed = threading.Condition()
        self.latest = None
        self.subscribers = 0
        self.worker = None

    @contextmanager
    def subscribe(self):
        with self.changed:
            self.subscribers += 1
            if self.worker is None:
                self.worker = threading.Thread(target=self.poll, daemon=True)
                self.worker.start()
        try:
            yield self.events()
        finally:
            with self.changed:
                self.subscribers -= 1
                self.changed.notify_all()

    def poll(self):
        while True:
            with self.changed:
                if not self.subscribers:
                    self.worker = None
                    self.latest = None
                    return
            start = time.monotonic()
            try:
                frame = self.read()
            except (OSError, ValueError, TypeError, KeyError):
                frame = None
            with self.changed:
                if frame and (not self.latest or self.latest[0] != frame['frame_id']):
                    event = ('event: frame\ndata: ' + json.dumps(frame, separators=(',', ':')) + '\n\n').encode()
                    self.latest = frame['frame_id'], frame['source_received_at'], event
                    self.changed.notify_all()
                self.changed.wait_for(lambda: not self.subscribers, timeout=max(0, self.interval - (time.monotonic() - start)))

    def events(self):
        previous = None
        deadline = time.monotonic() + 90
        while time.monotonic() < deadline:
            with self.changed:
                def fresh():
                    frame = self.latest
                    return frame and frame[0] != previous and 0 <= time.time() - frame[1] <= self.max_age_s
                if self.changed.wait_for(fresh, timeout=1):
                    previous, _, event = self.latest
                else:
                    event = b': keep-alive\n\n'
            yield event
