"""Rebuild the Go2 survey occupancy grid and 3D surface cloud from sensor data."""

import argparse
import hashlib
import json
import subprocess
import tempfile
from pathlib import Path

import numpy as np

VOXEL_M = 0.04
HERE = Path(__file__).resolve().parent


def level_points(ranges, directions, tilt):
    hit = ranges > 0
    points = ranges[hit, None] * directions[hit]
    return np.einsum("ij,nj->ni", tilt, points)


def planar_sweep(points):
    # Project only returns near the horizontal plane through the lidar.
    # Nearest hit wins for a shared bearing. Missing rays carry no evidence.
    band = points[np.abs(points[:, 2]) <= 0.055]
    angle = np.arctan2(band[:, 1], band[:, 0])
    bins = np.rint((angle + np.pi) * (180 / np.pi)).astype(int) % 360
    ranges = np.full(360, np.inf)
    np.minimum.at(ranges, bins, np.hypot(band[:, 0], band[:, 1]))
    ranges[~np.isfinite(ranges)] = 0
    return ranges


def surface_cloud(frames, keyframes):
    indices = {int(t): i for i, t in enumerate(frames["time_ns"])}
    clouds = []
    first = indices[keyframes[0]["time_ns"]]
    for frame in keyframes:
        i = indices[frame["time_ns"]]
        points = level_points(
            frames["ranges_m"][i], frames["directions"], frames["tilt"][i]
        )
        x, y, yaw = frame["xy_yaw"]
        c, s = np.cos(yaw), np.sin(yaw)
        px, py = points[:, 0].copy(), points[:, 1].copy()
        points[:, 0] = x + c * px - s * py
        points[:, 1] = y + s * px + c * py
        points[:, 2] += frames["height_m"][i] - frames["height_m"][first]
        clouds.append(points)
    xyz = np.concatenate(clouds)
    cells = np.floor(xyz / VOXEL_M).astype(np.int32)
    _, index, count = np.unique(cells, axis=0, return_inverse=True, return_counts=True)
    return np.column_stack([np.bincount(index, weights=v) / count for v in xyz.T])


def reconstruct(source, output):
    if output.exists():
        raise FileExistsError(f"choose a new map directory: {output}")
    with np.load(source, allow_pickle=False) as archive:
        if (
            "schema" not in archive
            or archive["schema"].item() != "wendy.simlab.go2-ray-survey.v1"
        ):
            raise ValueError("expected a Go2 ray-sweep survey recording")
        frames = {
            key: archive[key]
            for key in ("time_ns", "ranges_m", "directions", "tilt", "height_m", "odom")
        }
    times = frames["time_ns"]
    if (
        times.ndim != 1
        or not len(times)
        or times.dtype.kind != "i"
        or times[0] < 0
        or np.any(np.diff(times) <= 0)
    ):
        raise ValueError(
            "survey needs strictly increasing nonnegative integer capture times"
        )
    ranges, directions = frames["ranges_m"], frames["directions"]
    if (
        directions.ndim != 2
        or directions.shape[1] != 3
        or ranges.shape != (len(times), len(directions))
        or frames["odom"].shape != (len(times), 3)
        or frames["tilt"].shape != (len(times), 3, 3)
        or frames["height_m"].shape != (len(times),)
        or any(not np.isfinite(a).all() for a in frames.values())
        or np.any((ranges != 0) & ((ranges < 0.1) | (ranges > 12)))
        or not np.allclose(np.linalg.norm(directions, axis=1), 1, atol=1e-5)
    ):
        raise ValueError("invalid Go2 survey geometry or sensor samples")
    tilt = frames["tilt"]
    if not np.allclose(
        np.einsum("nij,nkj->nik", tilt, tilt), np.eye(3), atol=1e-5
    ) or not np.allclose(np.linalg.det(tilt), 1, atol=1e-5):
        raise ValueError("invalid lidar levelling rotation")

    output.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=output.parent) as temp:
        work = Path(temp)
        with tempfile.TemporaryFile(mode="w+") as scans:
            for i, t in enumerate(times):
                points = level_points(ranges[i], directions, frames["tilt"][i])
                scan = {
                    "time_ns": int(t),
                    "odom_xy_yaw": frames["odom"][i].tolist(),
                    "ranges_m": planar_sweep(points).tolist(),
                }
                scans.write(json.dumps(scan, allow_nan=False) + "\n")
            scans.seek(0)
            proc = subprocess.run(
                ["go", "run", "./mapper"],
                cwd=HERE,
                stdin=scans,
                stdout=subprocess.PIPE,
                check=True,
            )
        result = json.loads(proc.stdout)
        with source.open("rb") as f:
            result["recording_sha256"] = hashlib.file_digest(f, "sha256").hexdigest()
        xyz = surface_cloud(frames, result["keyframes"])
        path = work / "map"
        path.mkdir()
        (path / "map.json").write_text(json.dumps(result, separators=(",", ":")) + "\n")
        with (path / "surfaces.ply").open("w") as f:
            f.write(
                "ply\nformat ascii 1.0\ncomment units metres, first levelled lidar frame\n"
                f"element vertex {len(xyz)}\nproperty float x\nproperty float y\nproperty float z\nend_header\n"
            )
            np.savetxt(f, xyz, fmt="%.5f")
        path.rename(output)
    return result


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("recording", type=Path, help="survey.npz from survey.py")
    parser.add_argument("--out", type=Path, required=True, help="new map directory")
    args = parser.parse_args()
    result = reconstruct(args.recording, args.out)
    print(
        f"{len(result['keyframes'])} keyframes, {len(result['occupied_xy'])} occupied cells; map in {args.out}"
    )
