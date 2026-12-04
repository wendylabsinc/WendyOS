"""Build a standalone browser replay from a prepared room and a captured trajectory."""
import argparse
import base64
import hashlib
import json
import sys
from pathlib import Path

import mujoco
import numpy as np

HERE = Path(__file__).resolve().parent
GO2 = HERE.parents[3] / "simulator/go2"
sys.path.insert(0, str(GO2))
from go2_sim.scene import export_scene, xyzw


def replay(scene, trajectory):
    model = mujoco.MjModel.from_xml_path(str(scene))
    data = mujoco.MjData(model)
    geometry = export_scene(model)
    frames = []
    with np.load(trajectory, allow_pickle=False) as recording:
        positions, times = recording["qpos"], recording["times"]
        if (times.ndim != 1 or len(times) < 2 or positions.shape != (len(times), model.nq)
                or not np.isfinite(positions).all() or not np.isfinite(times).all()
                or not np.all(np.diff(times) > 0)):
            raise ValueError("trajectory must contain finite, ordered states matching the scene")
        for t, qpos in zip(times, positions):
            data.qpos[:] = qpos
            mujoco.mj_kinematics(model, data)
            poses = np.column_stack((data.xpos, data.xquat[:, [1, 2, 3, 0]]))
            frames.append({"t": round(float(t), 5), "poses": poses.round(6).tolist()})

    geoms = geometry["geoms"]
    for geom in geoms:
        geom["pos"] = geom.pop("position")
        geom["quat"] = geom.pop("quaternion")
    return {
        "schema": "wendy.mujoco.3d-replay.v1",
        "sourceHash": hashlib.sha256(scene.read_bytes()).hexdigest(),
        "mujocoVersion": mujoco.__version__, "robotBody": geometry["robot_body"],
        "bodies": [body["name"] for body in geometry["bodies"]], "geoms": geoms,
        "meshes": {str(m["id"]): {"vertices": m["positions"], "indices": m["indices"]}
                   for m in geometry["meshes"]},
        "cameras": [{"name": model.camera(i).name, "body": int(model.cam_bodyid[i]),
                     "pos": model.cam_pos[i].tolist(), "quat": xyzw(model.cam_quat[i]),
                     "fovy": float(model.cam_fovy[i])} for i in range(model.ncam)],
        "frames": frames,
    }


def build(scene, trajectory, output):
    vendor = GO2 / "go2_sim/vendor"
    modules = {"three-core": vendor / "three.core.js", "three": vendor / "three.module.js",
               "orbit-controls": vendor / "OrbitControls.js", "replay-trial": HERE / "trial.js"}
    imports = {}
    for name, path in modules.items():
        source = path.read_text().replace("'./three.core.js'", "'three-core'").replace("'./three.module.js'", "'three'")
        imports[name] = "data:text/javascript;base64," + base64.b64encode(source.encode()).decode()
    content = json.dumps(replay(scene, trajectory), separators=(",", ":"), allow_nan=False)
    html = (HERE / "page.html").read_text().replace("__IMPORT_MAP__", json.dumps({"imports": imports}))
    app = "/*\n" + (GO2 / "licenses/three.LICENSE").read_text() + "\n*/\n" + (HERE / "app.js").read_text()
    output.write_text(html.replace("__VIEWER__", app).replace("__SCENE_DATA__", content.replace("<", r"\u003c")))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--scene", required=True, type=Path)
    parser.add_argument("--trajectory", type=Path, help="defaults to trajectory.npz beside the scene")
    parser.add_argument("--out", required=True, type=Path)
    args = parser.parse_args()
    build(args.scene, args.trajectory or args.scene.with_name("trajectory.npz"), args.out)
    print(args.out)


if __name__ == "__main__":
    main()
