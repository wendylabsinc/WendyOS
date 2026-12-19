# Wendy capabilities for Python

Describe your devices once and expose their readings and actions through the Model Context Protocol (MCP). Wendy Bridge renders controls for each device.

## Try the simulated lamp

From `sdk/python`, run `wendy run --build-type docker --device <name>` with your WendyOS device name. The [example](example.py) starts a lamp at 35% and a thermometer at 21.5 °C.

In a Bridge room, open **Tools → App devices**, choose the gateway and `dev.wendy.examples.capabilities`, then select **Desk lamp**. Type or say “90% light”, check the proposed change and choose **Run action**. The tile shows 90% when the app reports the new reading.

## Connect a driver

Install this directory with `python -m pip install .` (Python 3.10+). Match the app ID and port in [wendy.json](wendy.json), including the host network and `mcp` entitlements. Keep the entity ID stable so saved room pins still resolve after a restart.

In this example, `driver` is your device driver.

```python
from wendy_capabilities import App

wendy = App("dev.example.lighting")
lamp = wendy.entity("counter", name="Counter lamp", kind="light")
lamp.power(get=driver.is_on, set=driver.set_power)
lamp.brightness(get=driver.level, set=driver.set_level)

@lamp.action("Identify")
async def identify():
    return await driver.blink()

wendy.serve(port=18766)
```

| Entity method | Bridge control | Driver value |
| --- | --- | --- |
| `power()` | Switch | `True` or `False` |
| `brightness()` | Slider | 0–100 percent |
| `color()` | Color picker | Hex color such as `#ffd688` |
| `temperature()` | Read-only value | °C by default, or °F or K |
| `@lamp.action("Identify")` | Button | No arguments |
| `reading()` | Custom value | Text, boolean or bounded number |
| `navigate()` | **Move here** for a mapped robot | Bridge’s robot controller reviews the destination |
| `look_at(frame=scan_digest, set=aim)` | Surface picker for a camera | `Target` with the matching scan digest and coordinates in metres |

Use fast synchronous or async callbacks. Setters and actions return `True` to acknowledge a request. Omit a setter for a read-only value. For push updates, omit the getter and call `lamp.observe("brightness", level)` on the event loop. Missing or expired readings disable controls. Call `lamp.offline()` on disconnect and `lamp.online()` on reconnect.

## Use an existing MCP server

For the Python MCP SDK, install `python -m pip install '.[fastmcp]'` and replace `wendy.serve(...)` with the following code. Register your existing `@mcp.tool()` functions before `mcp.run()`.

```python
from wendy_capabilities.fastmcp import CapabilityMCP

mcp = CapabilityMCP(wendy, port=18766)
mcp.run(transport="streamable-http")
```

Clients read `twin_snapshot` and pass its `instance` and `revision` to `twin_watch` for updates. For a confirmed change, call `twin_action` once with the reviewed `instance` and `observedAt`, a fresh UUIDv4 as `requestId`, the entity ID as `entity`, the capability key as `action` and a typed `value` (`null` for buttons). Check the next reading before retrying an uncertain request.

Bridge asks for confirmation. The loopback server has no operator identity, so expose only operations that trusted local and MCP clients may call. Enforce device readiness in your driver.
