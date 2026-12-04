"""Record a simulated, operator-driven Go2 survey in the prepared test room."""

import argparse
import tempfile
from contextlib import nullcontext
from pathlib import Path
from types import SimpleNamespace

import mujoco
import numpy as np
from capture import make_sim, sha256
from go2_sim import lidar
from go2_sim.sensors import SCAN_MAX, SCAN_MIN, PhysicsSampler

# Simulated gamepad inputs (seconds, forward, sideways, yaw rate). Changing
# direction gives the lidar a second view of the benches and the rack.
LEGS = (
    (1.5, 0, 0, 0),
    (7, 0.35, 0, 0),
    (2, 0, 0, 0.45),
    (2, 0.28, 0, 0),
    (2, 0, 0, -0.45),
    (6.5, -0.35, 0, 0),
    (3, 0, -0.22, 0),
    (1, 0, 0, 0),
)


def yaw_matrix(angle):
    c, s = np.cos(angle), np.sin(angle)
    return np.array([[c, -s, 0], [s, c, 0], [0, 0, 1]])


def odometry_step(previous, current, estimate):
    """Integrate incremental lidar odometry with scale bias and heading drift."""
    step = current[:2] - previous[:2]
    heading = np.arctan2(
        np.sin(current[2] - previous[2]), np.cos(current[2] - previous[2])
    )
    xy = estimate[:2] + 1.06 * (yaw_matrix(estimate[2] - previous[2])[:2, :2] @ step)
    return np.r_[xy, estimate[2] + 1.03 * heading + 0.035 * np.linalg.norm(step)]


def record(scene, directory, seed):
    if directory.exists():
        raise FileExistsError(f"choose a new recording directory: {directory}")
    directory.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=directory.parent) as temp:
        recording = Path(temp) / "recording"
        recording.mkdir()
        capture_sweeps(scene, recording, seed)
        recording.rename(directory)


def range_sweep(sampler, rotation, rng):
    # MuJoCo 4 accepts the full batch against the capture-time physics data.
    # Keep the managed Go2's ray order and group mask, excluding robot links.
    directions = np.ascontiguousarray(
        np.einsum("ij,nj->ni", rotation, lidar.DIRECTIONS)
    )
    distance = np.empty(lidar.RAY_COUNT)
    mujoco.mj_multiRay(
        sampler.model,
        sampler.data,
        sampler.data.site_xpos[sampler.lidar_id],
        directions.ravel(),
        sampler.geom_group,
        True,
        -1,
        np.empty(lidar.RAY_COUNT, np.int32),
        distance,
        None,
        lidar.RAY_COUNT,
        SCAN_MAX,
    )
    valid = (
        (distance >= SCAN_MIN)
        & (distance <= SCAN_MAX)
        & (rng.random(lidar.RAY_COUNT) >= 0.12)
    )
    distance += rng.normal(0, 0.008, size=lidar.RAY_COUNT)
    valid &= (distance >= SCAN_MIN) & (distance <= SCAN_MAX)
    return np.where(valid, distance, 0).astype(np.float32)


def capture_sweeps(scene, directory, seed):
    sim, owner = make_sim(scene)
    if mujoco.mj_name2id(sim.model, mujoco.mjtObj.mjOBJ_SITE, "lidar") < 0:
        raise ValueError(
            "this scene predates the lidar mount; rebuild it with prepare.py"
        )
    runtime = SimpleNamespace(lock=nullcontext(), sim=sim)
    sampler = PhysicsSampler(sim)
    noise = np.random.default_rng(seed)
    times, sweeps, tilts, heights, odom, truth = [], [], [], [], [], []
    commands = []
    tick = 0
    estimate = np.zeros(3)
    # Sample synchronously at 5 Hz. The private sampler recomputes all
    # transforms at the capture instant, including leg-induced roll and pitch.
    stride = round(0.2 / sim.model.opt.timestep)
    for seconds, vx, vy, wz in LEGS:
        for _ in range(round(seconds / sim.model.opt.timestep)):
            sim.command_velocity(vx, vy, wz, token=owner)
            sim.step()
            tick += 1
            if sim.mode not in ("standing", "moving"):
                raise RuntimeError(f"survey interrupted in mode {sim.mode}")
            if tick % stride or sim.data.time < 1.0:
                continue
            if not sampler.capture(runtime):
                raise RuntimeError("failed to capture the walking robot")
            rotation = sampler.data.site_xmat[sampler.lidar_id].reshape(3, 3)
            position = sampler.data.site_xpos[sampler.lidar_id]
            yaw = np.arctan2(rotation[1, 0], rotation[0, 0])
            pose = np.r_[position[:2], yaw]
            if truth:
                estimate = odometry_step(truth[-1], pose, estimate)
            sweeps.append(range_sweep(sampler, rotation, noise))
            times.append(round(sampler.data.time * 1e9))
            # Ideal gravity attitude and relative vertical odometry are
            # explicit simulation assumptions. Absolute XY and yaw stay in truth.
            tilts.append(yaw_matrix(-yaw) @ rotation)
            heights.append(position[2])
            truth.append(pose)
            odom.append(estimate)
            commands.append((vx, vy, wz))
    with (directory / "survey.npz").open("xb") as f:
        np.savez_compressed(
            f,
            schema="wendy.simlab.go2-ray-survey.v1",
            scene_sha256=sha256(scene),
            seed=seed,
            time_ns=times,
            ranges_m=sweeps,
            directions=lidar.DIRECTIONS,
            tilt=tilts,
            height_m=np.asarray(heights) - heights[0],
            odom=odom,
            commanded_vx_vy_wz=commands,
        )
    with (directory / "truth.npz").open("xb") as f:
        np.savez_compressed(f, time_ns=times, xy_yaw=truth, height_m=heights)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--scene", type=Path, required=True)
    parser.add_argument(
        "--out", type=Path, required=True, help="new recording directory"
    )
    parser.add_argument("--seed", type=int, default=7)
    args = parser.parse_args()
    if args.seed < 0:
        parser.error("seed must be nonnegative")
    record(args.scene.resolve(), args.out, args.seed)
