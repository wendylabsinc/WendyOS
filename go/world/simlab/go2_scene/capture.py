"""Run the Go2 walking policy and record a native MuJoCo trajectory."""

import argparse
import hashlib
import json
import sys
from pathlib import Path

import mujoco
import numpy as np
import onnxruntime

sys.path.insert(0, str(Path(__file__).resolve().parents[3] / "simulator/go2"))
from go2_sim.simulation import Simulation

PHASES = (
    (1.5, "Stand", 0.0, 0.0),
    (8.5, "Walk", 0.32, 0.0),
    (11.5, "Turn", 0.28, 0.25),
    (15.5, "Walk", 0.3, 0.0),
    (18.0, "Settle", 0.0, 0.0),
)
DURATION = PHASES[-1][0]
SAMPLE_HZ = 25


def make_sim(scene):
    sim = None

    def clock():
        return float(sim.data.time) if sim is not None else 0.0

    model = mujoco.MjModel.from_xml_path(str(scene))
    sim = Simulation(asset_dir=scene.parent, model=model, monotonic=clock)
    return sim, sim.arm()


def step(sim, owner):
    phase = next(
        (entry for entry in PHASES if sim.data.time < entry[0] - 1e-8), PHASES[-1]
    )
    _, _, vx, wz = phase
    sim.command_velocity(vx, 0.0, wz, token=owner)
    sim.step()
    if sim.mode not in ("standing", "moving"):
        raise RuntimeError(f"Unexpected Go2 mode: {sim.mode}")


def sha256(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def capture(scene, out):
    sim, owner = make_sim(scene)
    timestep = sim.model.opt.timestep
    nsteps = round(DURATION / timestep)
    stride = round(1 / (SAMPLE_HZ * timestep))
    times, positions, velocities, contacts = [], [], [], []
    for i in range(nsteps + 1):
        if i % stride == 0:
            times.append(sim.data.time)
            positions.append(sim.data.qpos.copy())
            velocities.append(sim.data.qvel.copy())
            contacts.append(sim.data.ncon)
        if i < nsteps:
            step(sim, owner)

    qpos, qvel = np.asarray(positions), np.asarray(velocities)
    if not np.isfinite(qpos).all() or not np.isfinite(qvel).all():
        raise RuntimeError("Encountered non-finite trajectory states")
    height_min = float(np.min(qpos[:, 2]))
    if height_min <= 0.18 or qpos[-1, 0] <= 2 or max(contacts) == 0:
        raise RuntimeError("The Go2 failed to walk the capture route upright")
    out.mkdir(parents=True, exist_ok=True)
    trajectory = out / "trajectory.npz"
    np.savez_compressed(trajectory, times=times, qpos=qpos, qvel=qvel, contact=contacts)
    receipt = {
        "engine": f"MuJoCo {mujoco.__version__}",
        "policy_backend": f"ONNX Runtime {onnxruntime.__version__}",
        "controller": "Wendy go2_sim.Simulation and pinned walking policy",
        "timestep_s": timestep,
        "steps": nsteps,
        "duration_s": DURATION,
        "sample_hz": SAMPLE_HZ,
        "count": len(times),
        "base_height_min_m": height_min,
        "distance_m": float(np.linalg.norm(np.diff(qpos[:, :2], axis=0), axis=1).sum()),
        "max_contacts": max(contacts),
        "policy_updates": sim.policy.updates,
        "cameras": [
            {
                "name": sim.model.camera(i).name,
                "vertical_fov_degrees": float(sim.model.cam_fovy[i]),
                "resolution": sim.model.cam_resolution[i].tolist(),
            }
            for i in range(sim.model.ncam)
        ],
        "phases": [
            {"until_s": end, "label": label, "vx_mps": vx, "wz_radps": wz}
            for end, label, vx, wz in PHASES
        ],
        "scene_sha256": sha256(scene),
        "policy_sha256": sha256(scene.parent / "policy/policy.onnx"),
        "trajectory_sha256": sha256(trajectory),
    }
    (out / "receipt.json").write_text(json.dumps(receipt, indent=2) + "\n")
    return receipt


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--scene", type=Path, required=True, help="prepared scene.xml")
    parser.add_argument(
        "--out", type=Path, help="capture directory (default: beside scene.xml)"
    )
    args = parser.parse_args()
    scene = args.scene.expanduser().resolve()
    print(json.dumps(capture(scene, args.out or scene.parent), indent=2))


if __name__ == "__main__":
    main()
