"""Physical integration tests; no robot network, renderer or pose animation."""

import math
from pathlib import Path
import sys

import mujoco
import numpy as np
import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from ground.physics import COMMAND_TIMEOUT, DEFAULT_ASSETS, TIMESTEP, World


class Clock:
    now = 100.0

    def __call__(self):
        return self.now


@pytest.fixture(scope="module")
def shared_world():
    if not (DEFAULT_ASSETS / "policy/policy.onnx").is_file():
        pytest.skip("fetch the pinned Go2 assets before physics integration tests")
    clock = Clock()
    return World(monotonic=clock), clock


@pytest.fixture
def world(shared_world):
    result, clock = shared_world
    result.reset()
    return result, clock


def advance(world, seconds, commands=None):
    sim, clock = world
    for tick in range(round(seconds / TIMESTEP)):
        if commands and tick % 25 == 0:
            for robot, command in commands.items():
                sim.command(robot, *command)
        clock.now += TIMESTEP
        sim.step()
    return sim.snapshot()


def test_two_independent_controllers_walk_through_shared_physics(world):
    sim, clock = world
    assert (sim.model.nq, sim.model.nv, sim.model.nu) == (38, 36, 24)
    assert sim.robots["scout"].policy is not sim.robots["inspector"].policy
    advance(world, 2)
    before = sim.snapshot()
    q_before = sim.data.qpos.copy()
    sim.command("scout", .35, 0, 0)
    np.testing.assert_array_equal(sim.data.qpos, q_before)
    touched_floor = set()
    joint_travel = {key: 0.0 for key in sim.robots}
    for tick in range(1500):
        if tick % 25 == 0:
            sim.command("scout", .35, 0, 0)
            sim.command("inspector", -.25, 0, 0)
        old_q = sim.data.qpos.copy()
        clock.now += TIMESTEP
        sim.step()
        for key, robot in sim.robots.items():
            # Free-root displacement must be integrated from physical velocity.
            velocity = (sim.data.qpos[robot.root_q:robot.root_q + 3]
                        - old_q[robot.root_q:robot.root_q + 3]) / TIMESTEP
            np.testing.assert_allclose(velocity, sim.data.qvel[robot.root_v:robot.root_v + 3],
                                       atol=.03, rtol=.05)
            joint_travel[key] = max(joint_travel[key], float(np.max(
                np.abs(sim.data.qpos[robot.qaddr] - q_before[robot.qaddr]))))
        for contact in sim.data.contact:
            bodies = sim.model.geom_bodyid[[contact.geom1, contact.geom2]]
            if 0 in bodies:
                touched_floor.add(int(sim.model.body_rootid[max(bodies)]))
    after = sim.snapshot()
    assert after["robots"]["scout"]["position"][0] - before["robots"]["scout"]["position"][0] > .5
    assert after["robots"]["inspector"]["position"][0] - before["robots"]["inspector"]["position"][0] < -.25
    for key, robot in sim.robots.items():
        assert robot.body_id in touched_floor
        assert joint_travel[key] > .05
        assert .15 < after["robots"][key]["position"][2] < .6
        assert after["robots"][key]["mode"] == "moving"
        assert np.any(np.abs(sim.data.ctrl[robot.actuators]) > .1)
    assert np.isfinite(sim.data.qpos).all()


def test_expiry_stop_and_reset_clear_commands(world):
    sim, _ = world
    advance(world, 2)
    advance(world, 1.5, {"scout": (.35, 0, 0), "inspector": (.25, 0, 0)})
    sim.stop("scout")
    assert sim.snapshot()["robots"]["scout"]["command"] == [0, 0, 0]
    assert sim.snapshot()["robots"]["inspector"]["command"] == [.25, 0, 0]
    advance(world, COMMAND_TIMEOUT + .02)
    assert all(value["command"] == [0, 0, 0] for value in sim.snapshot()["robots"].values())
    state = advance(world, 2)
    for value in state["robots"].values():
        assert np.linalg.norm(value["linear_velocity_world"][:2]) < .15
    epoch = sim.epoch
    sim.reset()
    assert sim.epoch == epoch + 1 and sim.data.time == 0
    assert all(value["command"] == [0, 0, 0] for value in sim.snapshot()["robots"].values())
    assert sim.robots["scout"].policy.history == sim.robots["inspector"].policy.history == {}


def test_wall_clock_expiry_and_invalid_commands(world):
    sim, clock = world
    sim.command("scout", .35, 0, 0)
    clock.now += COMMAND_TIMEOUT + .01
    sim.step()
    assert sim.snapshot()["robots"]["scout"]["command"] == [0, 0, 0]
    sim.command("scout", .35, 0, 0)
    clock.now -= 1
    sim.step()
    assert sim.snapshot()["robots"]["scout"]["command"] == [0, 0, 0]
    for command in ((math.nan, 0, 0), (0, math.inf, 0), (.81, 0, 0),
                    (True, 0, 0), (10 ** 400, 0, 0), (np.complex128(1j), 0, 0)):
        with pytest.raises(ValueError):
            sim.command("scout", *command)
    with pytest.raises(KeyError):
        sim.command("missing", 0, 0, 0)


def test_scene_contains_both_bodies_and_physical_target(world):
    sim, _ = world
    scene = sim.scene()
    assert set(scene["robot_bodies"]) == {"scout", "inspector"}
    assert {item["name"] for item in scene["geoms"]} >= {"red_target", "floor"}
    assert all(not item["name"].endswith("base_box") for item in scene["geoms"])
    target = sim.model.geom("red_target").id
    assert sim.model.geom_contype[target] != 0
    assert scene["target"]["position"] == [2, 1, .25]
    state = sim.snapshot()
    poses = np.asarray(state["body_positions"]).reshape(-1, 3)
    for key, body in scene["robot_bodies"].items():
        np.testing.assert_allclose(poses[body], state["robots"][key]["position"])
    scene["robot_bodies"]["scout"] = -1
    assert sim.scene()["robot_bodies"]["scout"] >= 0
