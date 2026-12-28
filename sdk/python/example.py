"""A simulated lamp and room thermometer. No device drivers required."""
from wendy_capabilities import App

wendy = App("dev.wendy.examples.capabilities", interval=.25)
lamp = wendy.entity("desk", name="Desk lamp", kind="light")
state = {"power": True, "brightness": 35, "color": "#ffd688", "flashes": 0}


def update(key, value):
    state[key] = value
    return True


lamp.power(get=lambda: state["power"], set=lambda on: update("power", on))
lamp.brightness(get=lambda: state["brightness"], set=lambda level: update("brightness", level))
lamp.color(get=lambda: state["color"], set=lambda color: update("color", color))
lamp.reading("flashes", "Identify count", type="number", min=0, max=1e9, get=lambda: state["flashes"])


@lamp.action("Identify")
async def identify():
    return update("flashes", state["flashes"] + 1)


sensor = wendy.entity("room", name="Room thermometer", kind="sensor")
sensor.temperature(get=lambda: 21.5)

if __name__ == "__main__":
    wendy.serve(port=18766)
