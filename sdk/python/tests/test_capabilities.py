import asyncio
import unittest
from unittest.mock import AsyncMock, Mock, patch
from uuid import uuid4

from wendy_capabilities import App, Target
from wendy_capabilities.app import Refused


def request(snapshot, action="power", value=True, entity="desk"):
    return {"instance": snapshot["instance"], "observedAt": snapshot["observedAt"], "requestId": str(uuid4()),
            "entity": entity, "action": action, "value": value}


def cursor(snapshot):
    return {key: snapshot[key] for key in ("instance", "revision")}


def row(snapshot, index=0):
    return snapshot["entities"][index]


class TestCapabilities(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        self.app = App("dev.example.lamp")
        self.lamp = self.app.entity("desk", name="Desk lamp", kind="light")
        self.power = AsyncMock(return_value=True)
        self.ready = True
        self.lamp.power(set=self.power, ready=lambda: self.ready)
        self.lamp.observe("power", False)

    def test_static_contract(self):
        for name in ("", "white space", ".lamp", "noDot"):
            with self.assertRaises(ValueError):
                App(name)
        for name in ("desk", "", "a/b", "invalid\n", "a" * 97):
            with self.assertRaises(ValueError):
                self.app.entity(name)
        with self.assertRaises(ValueError):
            self.lamp.power()
        for key in ("power", "navigate", "color", "prototype", "temperature", "lookAt"):
            with self.assertRaises(ValueError):
                self.lamp.action("test", id=key)(lambda: True)
        with self.assertRaises(ValueError):
            self.lamp.reading("bad", "Bad", type="number", min=0, max=float("inf"))
        with self.assertRaises(ValueError):
            self.lamp.reading("text", "Text", set=print)
        snap = self.app.snapshot()
        self.assertEqual(row(snap)["capabilities"]["power"],
                         {"type": "boolean", "name": "Power", "value": False, "writable": True})
        with self.assertRaises(RuntimeError):
            self.lamp.color()
        with self.assertRaises(RuntimeError):
            self.app.entity("other")

    async def test_number_color_and_custom(self):
        write = Mock(return_value=True)
        self.lamp.brightness(get=lambda: 35, set=write)
        self.lamp.color(get=AsyncMock(return_value="#ff0088"), set=write)
        self.lamp.temperature(get=lambda: 21.5)
        self.lamp.reading("label", "Label", get=lambda: "Reading")
        self.lamp.reading("speed", "Speed", type="number", min=1, max=3, set=write, get=lambda: 1)
        await self.app.sample()
        snap = self.app.snapshot()
        self.assertEqual(row(snap)["capabilities"]["brightness"],
                         {"name": "Brightness", "type": "number", "unit": "%", "min": 0, "max": 100,
                          "value": 35, "writable": True})
        for action, bad in (("brightness", [-1, 101, False, "90", float("nan"), float("inf")]),
                            ("color", ["red", "#FFF", "#abcdxx", "#12345678", True, None, {}]),
                            ("power", [0, "true", None]), ("temperature", [20]), ("speed", [0, 4]),
                            ("label", ["new"]), ("navigate", [None]), ("unknown", [None])):
            for value in bad:
                with self.subTest(action=action, value=value), self.assertRaises(Refused):
                    await self.app.perform(request(snap, action, value))
        write.assert_not_called()
        for action, value in (("brightness", 90), ("brightness", 0), ("brightness", 100), ("color", "#0000FF"), ("speed", 2)):
            cmd = request(self.app.snapshot(), action, value)
            self.assertEqual(await self.app.perform(cmd), {"ok": True, "requestId": cmd["requestId"]})
            write.assert_called_with(value)
        self.assertEqual(row(self.app.snapshot())["capabilities"]["brightness"]["value"], 35)

    async def test_no_replay_or_silent_rebinding(self):
        snap = self.app.snapshot()
        cmd = request(snap)
        for bad in [{"instance": "f" * 32}, {"observedAt": True}, {"entity": "other"}, {"entity": []},
                    {"requestId": "123"}, {"action": "/method"}, {"gateway": "other"}, {"value": "true"}]:
            with self.subTest(bad=bad), self.assertRaises(Refused):
                await self.app.perform(cmd | bad)
        other = request(self.app.snapshot())
        await self.app.perform(cmd)
        for replay in (cmd, other, request(snap), request(self.app.snapshot()) | {"requestId": cmd["requestId"]}):
            with self.assertRaises(Refused):
                await self.app.perform(replay)
        self.power.assert_awaited_once_with(True)
        self.assertIs(row(self.app.snapshot())["capabilities"]["power"]["value"], False)

    async def test_live_meter_updates_do_not_block_switching(self):
        self.lamp.reading("load", "Consumption", type="number", min=0, max=200, unit="W")
        self.lamp.observe("load", 1)
        first = self.app.snapshot()
        self.lamp.observe("load", 1.5)
        second = await asyncio.wait_for(self.app.watch(cursor(first)), .5)
        self.assertGreater(second["revision"], first["revision"])
        await self.app.perform(request(first))
        self.power.assert_awaited_once()
        stale = request(self.app.snapshot())
        self.lamp.observe("load", None)
        self.lamp.observe("load", 1.5)
        with self.assertRaises(Refused):
            await self.app.perform(stale)

    async def test_in_flight_sample_cannot_overwrite_a_push(self):
        started, resume = asyncio.Event(), asyncio.Event()

        async def measure():
            started.set()
            await resume.wait()
            return 15

        self.lamp.temperature(get=measure)
        self.lamp.observe("temperature", 16)
        reading = asyncio.create_task(self.app.sample())
        await asyncio.wait_for(started.wait(), .5)
        self.lamp.observe("temperature", 17)
        resume.set()
        await reading
        self.assertEqual(row(self.app.snapshot())["capabilities"]["temperature"]["value"], 17)

    async def test_consumed_on_failure_and_while_busy(self):
        entered, finish = asyncio.Event(), asyncio.Event()

        async def handler(value):
            entered.set()
            await finish.wait()
            return False

        self.power.side_effect = handler
        cmd = request(self.app.snapshot())
        pending = asyncio.create_task(self.app.perform(cmd))
        await asyncio.wait_for(entered.wait(), 1)
        busy = self.app.snapshot()
        self.assertFalse(row(busy)["capabilities"]["power"]["writable"])
        with self.assertRaises(Refused):
            await self.app.perform(request(busy))
        finish.set()
        with self.assertRaises(Refused):
            await pending
        for stale in (cmd, request(busy)):
            with self.assertRaises(Refused):
                await self.app.perform(stale)
        self.power.assert_awaited_once()

    async def test_readiness_telemetry_and_expiry(self):
        first = self.app.snapshot()
        self.ready = False
        with self.assertRaises(Refused):
            await self.app.perform(request(first))
        disabled = self.app.snapshot()
        self.assertFalse(row(disabled)["capabilities"]["power"]["writable"])
        self.ready = True
        with self.assertRaises(Refused):
            await self.app.perform(request(disabled))
        self.lamp.offline()
        self.assertFalse(row(self.app.snapshot())["online"])
        self.lamp.online()
        self.assertFalse(row(self.app.snapshot())["online"])
        self.lamp.observe("power", False)
        with self.assertRaises(Refused):
            await self.app.perform(request(first))
        snap = self.app.snapshot()
        self.lamp.observe("power", True)
        self.lamp.observe("power", False)
        with self.assertRaises(Refused):
            await self.app.perform(request(snap))
        with patch("wendy_capabilities.app.monotonic", return_value=100) as now:
            snap = self.app.snapshot()
            now.return_value += 26
            with self.assertRaises(Refused):
                await self.app.perform(request(snap))
        with patch("wendy_capabilities.entity.monotonic", return_value=1e15):
            self.assertFalse(row(self.app.snapshot())["online"])
        self.power.assert_not_called()

    async def test_watch_push_heartbeat_and_new_instance(self):
        snap = self.app.snapshot()
        waiting = asyncio.create_task(self.app.watch(cursor(snap)))
        await asyncio.sleep(0)
        self.lamp.observe("power", False)
        self.assertFalse(waiting.done())
        self.lamp.observe("power", True)
        next_snap = await asyncio.wait_for(waiting, 1)
        self.assertGreater(next_snap["revision"], snap["revision"])
        self.assertTrue(row(next_snap)["capabilities"]["power"]["value"])
        with patch("wendy_capabilities.app.WATCH_SECONDS", .01):
            beat = await self.app.watch(cursor(next_snap))
        self.assertEqual(beat["revision"], next_snap["revision"])
        self.assertGreater(beat["observedAt"], next_snap["observedAt"])
        reset = await asyncio.wait_for(self.app.watch(cursor(beat) | {"instance": "a" * 32}), 1)
        self.assertEqual(reset["instance"], self.app.instance)
        for invalid in [None, {}, cursor(snap) | {"revision": True}, cursor(snap) | {"extra": "value"}]:
            with self.assertRaises(Refused):
                await self.app.watch(invalid)

    async def test_bad_reading_withdraws_controls_and_does_not_leak(self):
        sensor = self.app.entity("sensor", kind="sensor")
        sensor.temperature(get=Mock(side_effect=RuntimeError("private error")))
        await self.app.sample()
        snap = self.app.snapshot()
        self.assertTrue(row(snap)["online"])
        self.assertFalse(row(snap, 1)["online"])
        self.assertNotIn("private error", str(snap))
        with self.assertRaises(ValueError):
            self.lamp.observe("power", 2)
        self.assertFalse(row(self.app.snapshot())["online"])

    async def test_registered_trigger_has_no_arguments(self):
        fired = []

        @self.lamp.action("Identify")
        async def identify():
            fired.append(True)
            return True

        before = self.app.snapshot()
        with self.assertRaises(Refused):
            await self.app.perform(request(before, "identify", True))
        await self.app.perform(request(before, "identify", None))
        self.assertEqual(fired, [True])

    async def test_mobile_actions_cannot_enter_the_dispatcher(self):
        robot = self.app.entity("cart", kind="robot")
        robot.navigate()
        vacuum = self.app.entity("cleaner", kind="vacuum")
        vacuum.reading("status", "Status")
        with self.assertRaises(ValueError):
            self.lamp.navigate()
        for item in (robot, vacuum):
            with self.assertRaises(ValueError):
                item.action("Walk", id="walk")(lambda: True)
            with self.assertRaises(ValueError):
                item.power(set=self.power)
        snap = self.app.snapshot()
        self.assertFalse(row(snap, 1)["capabilities"]["navigate"]["writable"])
        for value in [None, True, {"x": 1, "z": 2}]:
            with self.assertRaises(Refused):
                await self.app.perform(request(snap, "navigate", value, "cart"))
        self.power.assert_not_called()

    async def test_camera_is_bound_to_matching_scan(self):
        camera = self.app.entity("north", kind="camera")
        with self.assertRaises(ValueError):
            camera.look_at(frame="bad", set=self.power)
        with self.assertRaises(ValueError):
            self.lamp.look_at(frame="a" * 64, set=self.power)
        camera.look_at(frame="a" * 64, set=self.power)
        snap = self.app.snapshot()
        target = {"frame": "a" * 64, "x": 3.2, "y": 2, "z": -5}
        for change in ({"frame": "b" * 64}, {"x": True}, {"z": float("inf")}, {"y": 10000}, {"device": "any"}):
            with self.assertRaises(Refused):
                await self.app.perform(request(snap, "lookAt", target | change, "north"))
        await self.app.perform(request(snap, "lookAt", target, "north"))
        self.power.assert_awaited_once_with(Target(**target))
