"""The bounded snapshot, watch and single-use action protocol."""
import asyncio
import re
import secrets
from collections import deque
from time import monotonic
from uuid import UUID

from .entity import MOBILE, Entity, Target, identifier, invoke, now_ms, number

WRITE_FIELDS = {"instance", "observedAt", "requestId", "entity", "action", "value"}
FRESH_SECONDS = 25
WATCH_SECONDS = 5


class Refused(Exception):
    """The operation cannot be verified or was not acknowledged."""


class App:
    def __init__(self, app_id: str, *, interval=1):
        if (not isinstance(app_id, str) or len(app_id) > 160
                or not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_-]*(?:\.[a-zA-Z0-9_-]+)+", app_id)):
            raise ValueError("Choose the appId from wendy.json")
        if not number(interval) or interval < .05:
            raise ValueError("Choose a sampling interval of at least 50 ms")
        self.app_id = app_id
        self.interval = interval
        self.instance = secrets.token_hex(16)
        self._entities: dict[str, Entity] = {}
        self._sealed = False
        self._revision = 0
        self._event = asyncio.Event()
        self._last_stamp = 0
        self._snapshots = {}
        self._requests = deque(maxlen=1024)
        self._availability = {}

    def entity(self, id, *, kind="other", name=None, ttl=15):
        if self._sealed:
            raise RuntimeError("Register entities before starting the app")
        item = Entity(id, id if name is None else name, kind, ttl, self._changed)
        if id in self._entities or len(self._entities) >= 64:
            raise ValueError("Duplicate ID or more than 64 entities")
        self._entities[id] = item
        return item

    def _seal(self):
        if not self._sealed:
            for entity in self._entities.values():
                if not entity._bindings:
                    raise ValueError("Register at least one capability per entity")
            for entity in self._entities.values():
                entity._sealed = True
            self._sealed = True

    @property
    def has_actions(self):
        return any(b.setter is not None for e in self._entities.values() for b in e._bindings.values())

    def _changed(self):
        self._revision += 1
        self._event.set()
        self._event = asyncio.Event()

    async def sample(self):
        """Read all registered getters once. serve() runs this automatically."""
        await asyncio.gather(*(item.sample() for item in self._entities.values()))
        self._rows()

    def _row(self, entity):
        row = entity.describe()
        # Readiness and expiry can change without an explicit observation.
        available = (row["online"], tuple(k for k, item in row["capabilities"].items() if item["writable"]))
        if self._availability.get(entity.id) != available:
            entity._changed()
            self._availability[entity.id] = available
        return row

    def _rows(self):
        return [self._row(entity) for entity in self._entities.values()]

    def snapshot(self):
        self._seal()
        rows = self._rows()
        stamp = max(now_ms(), self._last_stamp + 1)
        self._last_stamp = stamp
        now = monotonic()
        while self._snapshots:
            first = next(iter(self._snapshots))
            if len(self._snapshots) < 128 and now - self._snapshots[first][0] <= FRESH_SECONDS:
                break
            self._snapshots.pop(first)
        self._snapshots[stamp] = (now, {
            (row["id"], key): self._entities[row["id"]]._epoch
            for row in rows for key, binding in row["capabilities"].items() if binding["writable"]
        })
        return {"schema": 2, "instance": self.instance, "observedAt": stamp,
                "revision": self._revision, "entities": rows}

    async def watch(self, args):
        """Bound each subscription so the same MCP request works over a device tunnel."""
        if (not isinstance(args, dict) or args.keys() != {"instance", "revision"}
                or not isinstance(args["instance"], str) or not re.fullmatch("[a-f0-9]{32}", args["instance"])
                or type(args["revision"]) is not int or not 0 <= args["revision"] <= 2**53 - 1):
            raise Refused
        self._rows()
        if args["instance"] == self.instance and args["revision"] == self._revision:
            try:
                await asyncio.wait_for(self._event.wait(), WATCH_SECONDS)
            except asyncio.TimeoutError:
                pass
        return self.snapshot()

    async def perform(self, request):
        if (not isinstance(request, dict) or request.keys() != WRITE_FIELDS
                or request["instance"] != self.instance or type(request["observedAt"]) is not int):
            raise Refused
        target, key, rid = request["entity"], request["action"], request["requestId"]
        if not identifier(target) or not identifier(key) or not isinstance(rid, str) or len(rid) != 36:
            raise Refused
        try:
            token = UUID(rid)
        except ValueError:
            raise Refused from None
        if token.version != 4 or str(token) != rid.lower() or token in self._requests:
            raise Refused
        snapshot = self._snapshots.get(request["observedAt"])
        entity = self._entities.get(target)
        if not snapshot or not entity or entity.kind in MOBILE or entity._busy:
            raise Refused
        available = self._row(entity)["capabilities"].get(key)
        if (not available or not available["writable"] or monotonic() - snapshot[0] > FRESH_SECONDS
                or snapshot[1].get((target, key)) != entity._epoch):
            raise Refused
        binding = entity._bindings[key]
        value = request["value"]
        if not binding.accepts(value):
            raise Refused
        if binding.type == "point":
            value = Target(**value)
        args = () if binding.type == "trigger" else (value,)
        # Consume all reviews for this entity before the first await. Even
        # cancellation, a driver timeout or a lost response must not replay it.
        self._requests.append(token)
        entity._busy = True
        entity._changed()
        try:
            if await asyncio.wait_for(invoke(binding.setter, *args), timeout=5) is not True:
                raise Refused
        finally:
            entity._busy = False
            entity._changed()
        return {"ok": True, "requestId": rid}

    def web_app(self):
        from .server import web_app
        self._seal()
        return web_app(self)

    def serve(self, *, port=18766):
        from aiohttp import web
        web.run_app(self.web_app(), host="127.0.0.1", port=port, access_log=None)
