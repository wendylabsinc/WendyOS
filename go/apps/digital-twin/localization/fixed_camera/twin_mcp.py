"""Call a tool on a local or authenticated forwarded digital twin."""
import json
from http.client import HTTPConnection, HTTPSConnection
from urllib.parse import urlsplit


def call_action(endpoint, tool, arguments, *, timeout=5, limit=1 << 20):
    target = urlsplit(endpoint)
    connections = {"http": HTTPConnection, "https": HTTPSConnection}
    if target.scheme not in connections or not target.hostname or target.username or target.password or target.query or target.fragment:
        raise ValueError("Invalid digital twin MCP endpoint")
    conn = connections[target.scheme](target.hostname, target.port, timeout=timeout)
    try:
        # A dropped reply leaves the outcome unknown. Never retry a tools/call.
        payload = {"jsonrpc": "2.0", "id": 1, "method": "tools/call",
                   "params": {"name": tool, "arguments": arguments}}
        conn.request("POST", target.path or "/mcp", json.dumps(payload, allow_nan=False).encode(), {
            "Content-Type": "application/json", "Accept": "application/json, text/event-stream",
            "MCP-Protocol-Version": "2025-11-25",
        })
        with conn.getresponse() as response:
            raw = response.read(limit + 1)
            if response.status != 200 or len(raw) > limit or response.headers.get_content_type() != "application/json":
                raise ValueError(f"Twin MCP transport failed (HTTP {response.status})")
        reply = json.loads(raw)
        if not isinstance(reply, dict) or reply.get("jsonrpc") != "2.0" or reply.get("id") != 1 or "error" in reply:
            raise ValueError("Invalid twin MCP response")
        result = reply.get("result")
        if not isinstance(result, dict):
            raise ValueError("Missing twin MCP result")
        status = result.get("_meta", {}).get("httpStatus")
        content = result.get("content")
        if (type(status) is not int or not 200 <= status < 600 or bool(result.get("isError")) != (status >= 300)
                or not isinstance(content, list) or len(content) != 1 or content[0].get("type") != "text"):
            raise ValueError("Invalid twin action result")
        return status, content[0]["text"]
    finally:
        conn.close()
