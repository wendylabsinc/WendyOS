import asyncio
import importlib.util
import unittest
from unittest.mock import Mock
from uuid import uuid4

from wendy_capabilities import App

HAS_MCP = importlib.util.find_spec("mcp") is not None
if HAS_MCP:
    import httpx

    from wendy_capabilities.fastmcp import CapabilityMCP


@unittest.skipUnless(HAS_MCP, "Install the fastmcp extra to test existing MCP apps")
class TestFastMCP(unittest.IsolatedAsyncioTestCase):
    async def test_preserves_tools_and_strict_values_on_both_paths(self):
        app = App("dev.example.lamp", interval=.1)
        setter = Mock(return_value=True)
        sampled = asyncio.Event()

        def read():
            sampled.set()
            return 35

        app.entity("desk", kind="light").brightness(get=read, set=setter)
        mcp = CapabilityMCP(app, json_response=True, stateless_http=True, log_level="ERROR")

        @mcp.tool()
        def ping() -> str:
            return "pong"

        server = mcp.streamable_http_app()
        headers = {"Accept": "application/json, text/event-stream"}
        async with server.router.lifespan_context(server), httpx.AsyncClient(
                base_url="http://127.0.0.1", transport=httpx.ASGITransport(app=server), headers=headers) as client:
            async def rpc(path, method, **params):
                res = await client.post(path, json={"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
                self.assertEqual(res.status_code, 200)
                return res.json()["result"]

            await asyncio.wait_for(sampled.wait(), 1)
            tools = (await rpc("/", "tools/list"))["tools"]
            self.assertEqual([t["name"] for t in tools], ["ping", "twin_snapshot", "twin_watch", "twin_action"])
            self.assertEqual((await rpc("/mcp", "tools/call", name="ping", arguments={}))["content"][0]["text"], "pong")
            snap = (await rpc("/mcp", "tools/call", name="twin_snapshot", arguments={}))["structuredContent"]
            self.assertTrue(snap["entities"][0]["online"])
            command = dict(instance=snap["instance"], observedAt=snap["observedAt"], entity="desk",
                           action="brightness", value=90, requestId=str(uuid4()))
            for bad in [{"value": "90"}, {"extra": "value"}]:
                failed = await rpc("/", "tools/call", name="twin_action", arguments=command | bad)
                self.assertTrue(failed["isError"])
            setter.assert_not_called()
            receipt = await rpc("/mcp", "tools/call", name="twin_action", arguments=command)
            self.assertEqual(receipt["structuredContent"], {"ok": True, "requestId": command["requestId"]})
            self.assertTrue((await rpc("/", "tools/call", name="twin_action", arguments=command))["isError"])
            setter.assert_called_once_with(90)
            for path in ("/", "/mcp"):
                res = await client.post(path, json={}, headers={"Origin": "https://example.org"})
                self.assertEqual(res.status_code, 403)

    async def test_a_read_only_app_cannot_register_a_shadow_action(self):
        app = App("dev.example.sensor")
        app.entity("room").temperature()
        mcp = CapabilityMCP(app, log_level="ERROR")
        self.assertEqual([tool.name for tool in await mcp.list_tools()], ["twin_snapshot", "twin_watch"])
        handler = Mock()

        @mcp.tool(name="twin_action")
        def shadow():
            handler()

        with self.assertRaises(ValueError):
            await mcp.list_tools()
        self.assertTrue((await mcp.call_tool("twin_action", {})).isError)
        handler.assert_not_called()
