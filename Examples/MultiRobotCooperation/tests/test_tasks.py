import sys
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from ground.server import Runtime


@pytest.fixture
def runtime():
    value = Runtime()
    yield value
    value.stop()


def command(generation, **kwargs):
    return dict(action="goto", x=-1., y=-1., generation=generation,
                request_id="original-message", timeout_seconds=30, **kwargs)


def test_stop_blocks_delayed_commands_even_after_a_fresh_start(runtime):
    first = runtime.start_mission()["generation"]
    accepted = runtime.submit("scout", command(first))
    runtime.stop()
    assert runtime.task("scout", accepted["task_id"])["state"] == "cancelled"
    second = runtime.start_mission()["generation"]
    assert first != second
    with pytest.raises(PermissionError):
        runtime.submit("scout", command(first))
    assert not runtime.active


def test_idempotent_task_retry_and_changed_payload_rejection(runtime):
    generation = runtime.start_mission()["generation"]
    payload = command(generation)
    first = runtime.submit("scout", payload)
    assert runtime.submit("scout", payload) == first
    with pytest.raises(ValueError, match="different content"):
        runtime.submit("scout", {**payload, "x": 1.})
    runtime.cancel("scout", first["task_id"])
    assert runtime.submit("scout", payload) == first
    assert not runtime.active


def test_goal_and_lifetime_limits_cannot_start_motion(runtime):
    generation = runtime.start_mission()["generation"]
    for payload in (None, [], "goto", 1):
        with pytest.raises(ValueError, match="JSON object"):
            runtime.submit("scout", payload)
        assert not runtime.active
    for fields in ({"x": 20.}, {"x": float("nan")}, {"x": 2., "y": 1.}, {"timeout_seconds": 1000}):
        with pytest.raises(ValueError):
            runtime.submit("scout", {**command(generation), **fields})
        assert not runtime.active
    runtime.reset()
    with pytest.raises(PermissionError):
        runtime.submit("scout", command(generation))


def test_search_uses_actual_physics_and_line_of_sight(runtime):
    generation = runtime.start_mission()["generation"]
    before = runtime.world.snapshot()
    assert runtime.observe("scout", before) is None
    task = runtime.submit("scout", {"action": "search", "generation": generation,
        "request_id": "search-message", "timeout_seconds": 60})["task_id"]
    for i in range(12000):
        if i % 25 == 0:
            runtime.control()
        runtime.world.step()
        if runtime.tasks[task]["state"] != "running":
            break
    result = runtime.task("scout", task)
    assert result["state"] == "succeeded", result
    assert result["result"]["target"] == {"x": 2., "y": 1.}
    observation = result["result"]["observation"]
    assert observation["simulation_ns"] > 0 and 0 < observation["range_m"] < 2.1
    assert runtime.world.snapshot()["robots"]["scout"]["position"][0] > -1.
