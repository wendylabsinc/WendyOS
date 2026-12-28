import asyncio
import unittest
from unittest.mock import AsyncMock
from uuid import uuid4

from aiohttp.test_utils import TestClient, TestServer

from wendy_capabilities import App
from wendy_capabilities.server import dispatch


class TestMCP(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self):
        self.app = App("dev.example.lamp", interval=.1)
        self.item = self.app.entity("desk", kind="light")
        self.handler = AsyncMock(return_value=True)
        self.item.brightness(set=self.handler)
        self.item.observe("brightness", 35)
        self.client = TestClient(TestServer(self.app.web_app()))
        await self.client.start_server()
        self.addAsyncCleanup(self.client.close)

    async def rpc(self, method, params, path="/mcp"):
        response = await self.client.post(path, json={"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
        self.assertEqual(response.status, 200)
        self.assertEqual(response.headers["Cache-Control"], "no-store")
        body = await response.json()
        self.assertEqual(body["id"], 1)
        return body["result"]

    async def call(self, name, args):
        return await self.rpc("tools/call", {"name": name, "arguments": args})

    async def test_list_subscribe_and_acknowledge(self):
        init = await self.rpc("initialize", {"protocolVersion": "2025-11-25"}, "/")
        self.assertEqual(init["serverInfo"]["name"], self.app.app_id)
        self.assertEqual(init["protocolVersion"], "2025-11-25")
        tools = (await self.rpc("tools/list", {}, "/mcp/"))["tools"]
        self.assertEqual([t["name"] for t in tools], ["twin_snapshot", "twin_watch", "twin_action"])
        self.assertEqual([t["annotations"]["readOnlyHint"] for t in tools], [True, True, False])
        self.assertEqual(tools[0]["outputSchema"], tools[1]["outputSchema"])
        self.assertEqual(tools[0]["outputSchema"]["properties"]["schema"], {"const": 2})
        self.assertEqual(tools[2]["outputSchema"]["required"], ["ok", "requestId"])
        snapshot = (await self.call("twin_snapshot", {}))["structuredContent"]
        self.assertEqual(snapshot["schema"], 2)
        command = {k: snapshot[k] for k in ("instance", "observedAt")}
        command.update(requestId=str(uuid4()), entity="desk", action="brightness", value=90)
        result = await self.call("twin_action", command)
        self.assertEqual(result["structuredContent"], {"ok": True, "requestId": command["requestId"]})
        self.assertTrue((await self.call("twin_action", command))["isError"])
        self.handler.assert_awaited_once_with(90)
        last = (await self.call("twin_snapshot", {}))["structuredContent"]
        self.assertEqual(last["entities"][0]["capabilities"]["brightness"]["value"], 35)
        watch = asyncio.create_task(self.call("twin_watch", {k: last[k] for k in ("instance", "revision")}))
        await asyncio.sleep(.03)
        self.assertFalse(watch.done())
        self.item.observe("brightness", 90)
        new = (await asyncio.wait_for(watch, 1))["structuredContent"]
        self.assertEqual(new["entities"][0]["capabilities"]["brightness"]["value"], 90)

    async def test_only_read_tools_for_observers_and_navigation(self):
        app = App("dev.unitree.test")
        app.entity("cart", kind="robot").navigate()
        app.entity("meter", kind="sensor").temperature(get=lambda: 22)
        listed = await dispatch(app, "tools/list", {})
        self.assertEqual([t["name"] for t in listed["tools"]], ["twin_snapshot", "twin_watch"])
        self.assertTrue((await dispatch(app, "tools/call", {"name": "twin_action"}))["isError"])

    async def test_driver_error_redaction_and_consumption(self):
        self.handler.side_effect = RuntimeError("private message")
        snap = self.app.snapshot()
        cmd = {k: snap[k] for k in ("instance", "observedAt")}
        cmd.update(requestId=str(uuid4()), entity="desk", action="brightness", value=0)
        for _ in range(2):
            failed = await self.call("twin_action", cmd)
            self.assertTrue(failed["isError"])
            self.assertNotIn("private message", str(failed))
        self.handler.assert_awaited_once()

    async def test_reject_browser_origins_and_do_not_dispatch_notifications(self):
        data = {"jsonrpc": "2.0", "method": "tools/call", "params": {"name": "twin_action"}}
        response = await self.client.post("/mcp", headers={"Origin": "https://example.org"}, json=data)
        self.assertEqual(response.status, 403)
        self.assertEqual((await self.client.post("/mcp", json=data)).status, 202)
        self.assertEqual((await self.client.post("/mcp", json=[data])).status, 400)
        self.assertTrue((await self.call("twin_snapshot", {"target": "other"}))["isError"])
        self.assertTrue((await self.call("unknown", {}))["isError"])
        self.handler.assert_not_called()

    async def test_inventory_must_fit_worker(self):
        app = App("dev.example.large")
        for i in range(64):
            item = app.entity(str(i))
            for j in range(4):
                item.reading(str(j), "Measurement")
                item.observe(str(j), "a" * 256)
        self.assertTrue((await dispatch(app, "tools/call", {"name": "twin_snapshot"}))["isError"])
