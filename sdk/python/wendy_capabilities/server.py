"""Stateless streamable HTTP MCP for Wendy Agent's loopback proxy."""
import asyncio
import json
from contextlib import asynccontextmanager, suppress

from aiohttp import web

from .app import App
from .entity import COLOR, FRAME, ID, KINDS

# The Bridge worker bounds the entire serialized result, including Go's
# escaping of HTML-sensitive characters, at 56,000 bytes.
MAX_RESULT = 56_000


def record(**fields):
    return {"type": "object", "properties": fields, "required": sorted(fields), "additionalProperties": False}


def string(pattern):
    return {"type": "string", "pattern": "^" + pattern + "$"}


INSTANCE = string("[a-f0-9]{32}")
REVISION = {"type": "integer", "minimum": 0, "maximum": 2**53 - 1}
TIMESTAMP = {"type": "integer", "minimum": 1}
REQUEST_ID = string("[a-fA-F0-9]{8}-[a-fA-F0-9]{4}-4[a-fA-F0-9]{3}-[89abAB][a-fA-F0-9]{3}-[a-fA-F0-9]{12}")
POINT = record(frame=string(FRAME.pattern), **{axis: {"type": "number"} for axis in "xyz"})
ACTION = record(
    instance=INSTANCE, observedAt=TIMESTAMP, entity=string(ID.pattern), action=string(ID.pattern),
    requestId=REQUEST_ID,
    value={"anyOf": [{"type": "boolean"}, {"type": "number"}, {"type": "null"}, string(COLOR.pattern), POINT]},
)
CAPABILITY = {
    "type": "object", "required": ["name", "type", "writable"], "additionalProperties": False,
    "properties": {
        "name": {"type": "string"},
        "type": {"enum": ["boolean", "number", "color", "text", "trigger", "destination", "point"]},
        "writable": {"type": "boolean"},
        "value": {"type": ["boolean", "string", "number", "null"]},
        "min": {"type": "number"}, "max": {"type": "number"}, "unit": {"type": "string"},
        "frame": string(FRAME.pattern),
    },
}
ENTITY = record(
    id=string(ID.pattern), name={"type": "string"}, kind={"enum": sorted(KINDS)}, online={"type": "boolean"},
    updatedAt={"anyOf": [TIMESTAMP, {"type": "null"}]},
    capabilities={"type": "object", "minProperties": 1, "maxProperties": 32, "propertyNames": string(ID.pattern),
                  "additionalProperties": CAPABILITY},
)
SNAPSHOT = record(schema={"const": 2}, instance=INSTANCE, observedAt=TIMESTAMP, revision=REVISION,
                  entities={"type": "array", "maxItems": 64, "items": ENTITY})
ACK = record(ok={"const": True}, requestId=REQUEST_ID)


def tool(name, description, schema, *, read=True):
    return {
        "name": name, "description": description, "inputSchema": schema, "outputSchema": SNAPSHOT if read else ACK,
        "annotations": {"readOnlyHint": read, "destructiveHint": not read, "idempotentHint": read, "openWorldHint": False},
    }


TOOLS = [
    tool("twin_snapshot", "Read entities, observed state and available capabilities.", record()),
    tool("twin_watch", "Wait for a state change or a five-second heartbeat, then return a full snapshot.",
         record(instance=INSTANCE, revision=REVISION)),
    tool("twin_action", "After user confirmation, use the reviewed instance and observedAt, entity ID, writable "
         "capability key as action, fresh UUIDv4 and typed value (null for triggers). Never retry. Verify by reading.",
         ACTION, read=False),
]


def error(message):
    return {"isError": True, "content": [{"type": "text", "text": message}]}


async def dispatch(app: App, method, params):
    if method == "initialize":
        version = params.get("protocolVersion")
        return {
            "protocolVersion": version if version in ("2025-03-26", "2025-06-18", "2025-11-25") else "2025-11-25",
            "serverInfo": {"name": app.app_id, "version": "0.1.0"}, "capabilities": {"tools": {}},
        }
    if method == "ping":
        return {}
    if method == "tools/list":
        return {"tools": TOOLS if app.has_actions else TOOLS[:2]}
    if method != "tools/call":
        return None
    name, args = params.get("name"), params.get("arguments", {})
    try:
        if name == "twin_snapshot" and args == {}:
            payload = app.snapshot()
        elif name == "twin_watch":
            payload = await app.watch(args)
        elif name == "twin_action" and app.has_actions:
            payload = await app.perform(args)
        else:
            return error("Unknown tool or invalid arguments.")
        result = {"structuredContent": payload, "content": [], "isError": False}
        encoded = json.dumps(result, separators=(",", ":"), allow_nan=False)
        if len(encoded) + 5 * sum(encoded.count(c) for c in "<>&") > MAX_RESULT:
            return error("Reduce the number or size of entities in this app.")
        return result
    except Exception:
        # Keep vendor errors and credentials local.
        return error("Check the latest observation before reviewing a new request.")


@asynccontextmanager
async def sampling(app: App):
    """Keep a single sampler alive for the lifetime of the HTTP application."""
    app._seal()

    async def sample():
        while True:
            await app.sample()
            await asyncio.sleep(app.interval)

    task = asyncio.create_task(sample())
    try:
        yield
    finally:
        task.cancel()
        with suppress(asyncio.CancelledError):
            await task


def web_app(app: App):
    async def mcp(request):
        if "Origin" in request.headers or request.content_type != "application/json":
            raise web.HTTPForbidden()
        try:
            body = await request.json()
        except (ValueError, RecursionError):
            raise web.HTTPBadRequest() from None
        if (not isinstance(body, dict) or body.get("jsonrpc") != "2.0"
                or not isinstance(body.get("method"), str) or not isinstance(body.get("params", {}), dict)):
            raise web.HTTPBadRequest()
        if "id" not in body:
            return web.Response(status=202)
        if type(body["id"]) not in (int, str):
            raise web.HTTPBadRequest()
        reply = await dispatch(app, body["method"], body.get("params", {}))
        response = {"jsonrpc": "2.0", "id": body["id"]}
        if reply is None:
            response["error"] = {"code": -32601, "message": "Method not found"}
        else:
            response["result"] = reply
        return web.json_response(response, headers={"Cache-Control": "no-store"})

    async def monitor(_):
        async with sampling(app):
            yield

    server = web.Application(client_max_size=16_384)
    for path in ("/", "/mcp", "/mcp/"):
        server.router.add_post(path, mcp)
    server.cleanup_ctx.append(monitor)
    return server
