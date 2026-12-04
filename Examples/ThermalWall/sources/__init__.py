"""Where the wall's readings come from.

A source pushes readings into a sensors.SensorHub and reports one thing
about itself: `error`, a sentence for the dashboard when it cannot deliver,
or None. There is no fallback between sources: a live source that cannot
start says so and stays empty; it never shows simulated numbers.

The live ROS 2 source also reports `graph`: how many topics it sees, how many
of them are sensors and when it last looked, so that an empty wall can say
why it is empty.

Cameras are read beside the sensor source, whichever it is (camera.py): the
video nodes the agent gives the app in live mode, one simulated camera in
simulated mode. They have a hub of their own and no part in rules.

Recorded moments are not a source: they are replayed beside the live wall
(moments.py), with or without one.
"""

MODE_ROS2 = "ros2"
MODE_SIM = "sim"
# No live source at all: a laptop that only replays recorded moments.
MODE_NONE = "none"
MODES = (MODE_ROS2, MODE_SIM, MODE_NONE)


class NoSource:
    """The source of a wall that only replays: it delivers nothing."""

    mode = MODE_NONE
    error = None

    def start(self) -> None:
        pass

    def stop(self) -> None:
        pass
