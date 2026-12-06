import json
import sys
import threading
from pathlib import Path

import mujoco
import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from air_ground import server
from air_ground.flight import FlightCancelled
from air_ground.physics import World


@pytest.fixture
def runtime():
    value = server.AirGroundRuntime(World(mavlink_bind=("127.0.0.1", 0)))
    yield value
    value.stop()
    if value.flight_thread:
        value.flight_thread.join(2)
    value.world.close()


def test_sighting_requires_airborne_camera_cone_and_real_target_ray(runtime):
    json.dumps(runtime.snapshot(), allow_nan=False)
    assert runtime.air_observation() is None
    world = runtime.world
    q = world.scout.root_q
    world.data.qpos[q:q+3] = [2., 1., 1.4]
    mujoco.mj_forward(world.model, world.data)
    assert runtime.air_observation() is None  # Disarmed observations cannot dispatch a mission.
    world.mavlink.vehicles[0].armed = True
    found = runtime.air_observation()
    assert found["target"] == {"x": 2., "y": 1.}
    assert .7 < found["observation"]["range_m"] < 1.4
    assert found["observation"]["epoch"] == world.epoch
    world.data.qpos[q:q+3] = [-2., -1., 1.4]
    mujoco.mj_forward(world.model, world.data)
    assert runtime.air_observation() is None


def test_start_and_reset_wait_for_airborne_scout(runtime):
    q = runtime.world.scout.root_q
    runtime.world.data.qpos[q+2] = 1.
    mujoco.mj_forward(runtime.world.model, runtime.world.data)
    for action in (runtime.start_mission, runtime.reset):
        with pytest.raises(ValueError, match="landing and disarm"):
            action()
    assert runtime.generation is None


def test_stop_cancels_pending_takeoff_and_rejects_delayed_generation(runtime, monkeypatch):
    entered = threading.Event()
    class PausedFlight:
        armed_requested = False
        def __init__(self, port, cancelled, check):
            self.cancelled = cancelled
        def takeoff(self):
            entered.set()
            assert self.cancelled.wait(2)
            raise FlightCancelled("stopped before takeoff")
        def close(self):
            pass
    monkeypatch.setattr(server, "FlightClient", PausedFlight)
    generation = runtime.start_mission()["generation"]
    request = dict(action="search", request_id="survey", generation=generation)
    task = runtime.submit("scout", request)
    assert entered.wait(1)
    assert runtime.submit("scout", request) == task
    runtime.stop()
    runtime.flight_thread.join(2)
    assert not runtime.flight_busy()
    assert runtime.task("scout", task["task_id"])["state"] == "cancelled"
    assert not runtime.world.mavlink.vehicles[0].armed
    runtime.start_mission()
    with pytest.raises(PermissionError):
        runtime.submit("scout", request)
    with pytest.raises(ValueError, match="active scout survey"):
        runtime.submit("scout", dict(action="land", request_id="late-land", generation=runtime.generation))
