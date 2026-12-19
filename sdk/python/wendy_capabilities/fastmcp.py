"""Optional adapter for apps already using the Python MCP SDK."""
from contextlib import asynccontextmanager

from mcp.server.fastmcp import FastMCP
from mcp.server.transport_security import TransportSecuritySettings
from mcp.types import CallToolResult, Tool
from starlette.routing import Route

from .app import App
from .server import TOOLS, dispatch, sampling

RESERVED_TOOLS = frozenset(tool["name"] for tool in TOOLS)


class CapabilityMCP(FastMCP):
    """FastMCP with Wendy capability tools on the same streamable HTTP port."""

    def __init__(self, app: App, *, port=18766, **options):
        self.capabilities = app
        options.setdefault("transport_security", TransportSecuritySettings(
            enable_dns_rebinding_protection=True,
            allowed_hosts=["127.0.0.1", "127.0.0.1:*", "localhost:*"],
            allowed_origins=[],
        ))
        super().__init__(app.app_id, host="127.0.0.1", port=port, **options)

    async def list_tools(self):
        existing = await super().list_tools()
        if any(tool.name in RESERVED_TOOLS for tool in existing):
            raise ValueError("Reserve twin_snapshot, twin_watch and twin_action for Wendy capabilities")
        result = await dispatch(self.capabilities, "tools/list", {})
        return existing + [Tool.model_validate(spec) for spec in result["tools"]]

    async def call_tool(self, name, arguments):
        if name not in RESERVED_TOOLS:
            return await super().call_tool(name, arguments)
        # Dispatch the original JSON. Automatic string-to-number conversion
        # would change the type of the value reviewed in Bridge.
        result = await dispatch(self.capabilities, "tools/call", {"name": name, "arguments": arguments})
        return CallToolResult.model_validate(result)

    def streamable_http_app(self):
        http = super().streamable_http_app()
        original = http.router.lifespan_context

        @asynccontextmanager
        async def lifespan(server):
            async with original(server) as state, sampling(self.capabilities):
                yield state

        http.router.lifespan_context = lifespan
        # The CLI uses / and Bridge uses /mcp. Keep the same endpoint,
        # including FastMCP's authentication middleware, on both paths.
        path = self.settings.streamable_http_path
        route = next(r for r in http.routes if r.path == path)
        for alias in ("/", "/mcp"):
            if not any(r.path == alias for r in http.routes):
                http.routes.append(Route(alias, endpoint=route.endpoint))
        return http
