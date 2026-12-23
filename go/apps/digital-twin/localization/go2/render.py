"""Generate synchronized virtual Go2 front RGB and LiDAR observations from a Bridge scan."""
import argparse
from collections import deque
import json
import math
from pathlib import Path
import sys
import xml.etree.ElementTree as ET

import mujoco as mj
import numpy as np

sys.path.insert(0, str(Path(__file__).resolve().parents[4] / "simulator" / "tasks"))
from site_project import build

# Wendy's virtual Go2 attachment. These offsets are relative to the body (metres).
MOUNT_HEIGHT = .34
CAMERA_OFFSET = (.40, 0, .04)
LIDAR_OFFSET = (.28, 0, .08)
ANGLES = np.arange(-180, 180, 3)
ELEVATIONS = (-15, 0, 15)
WIDTH, HEIGHT = 128, 72
COLORS = dict(Wall=".80 .81 .77", Floor=".67 .61 .50", Chair=".49 .36 .28", Sofa=".35 .48 .40",
              Storage=".61 .54 .44", Table=".54 .41 .30", Television=".11 .12 .14", Door=".65 .52 .39")


def scene_model(room):
    root = ET.Element("mujoco")
    ET.SubElement(root, "compiler", angle="radian")
    world = ET.SubElement(root, "worldbody")
    ET.SubElement(world, "light", pos="0 0 6", dir="0 0 -1", directional="true", ambient=".28 .28 .28")
    ET.SubElement(world, "geom", type="plane", size="30 30 .1", rgba=COLORS["Floor"]+" 1")
    for box in room["boxes"]:
        key = box["category"].split("(")[0]
        ET.SubElement(world, "geom", type="box", pos=f"{box['x']} {box['y']} {box['z']}",
                      euler=f"0 0 {box['a']}", size=" ".join(map(str, box["size"])),
                      rgba=COLORS.get(key, ".56 .63 .63")+" 1")
    body = ET.SubElement(world, "body", name="sensor_rig", mocap="true")
    ET.SubElement(body, "camera", name="front", pos=" ".join(map(str, CAMERA_OFFSET)), xyaxes="0 -1 0 0 0 1", fovy="60")
    model = mj.MjModel.from_xml_string(ET.tostring(root, encoding="unicode"))
    # Use exact ray intersections including elevated walls (Wendy Go2 sim lidar.py).
    model.body_bvhadr[:] = -1
    return model


def walk(cells):
    """Reserve one contiguous sequence of floor cells for independent replay."""
    start = min(cells, key=lambda p: p[0]**2+p[1]**2)
    parents, queue = {start:None}, deque([start])
    while queue:
        end = queue.popleft()
        for dx, dy in ((1,0),(0,1),(-1,0),(0,-1)):
            nxt = end[0]+dx, end[1]+dy
            if nxt in cells and nxt not in parents:
                parents[nxt] = end
                queue.append(nxt)
    path = []
    while end is not None:
        path.append(end)
        end = parents[end]
    return list(reversed(path[:14]))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("preview", type=Path)
    parser.add_argument("out", type=Path)
    parser.add_argument("--views", type=int, default=3600)
    args = parser.parse_args()
    site = json.loads(args.preview.read_text())
    _, room = build(site, profile="go2")
    cells = sorted(map(tuple, room["cells"]))
    origin, step = np.asarray(room["origin"]), room["step"]
    rng = np.random.default_rng(1408)
    path = walk(set(cells))
    samples = [(np.array(cells[rng.integers(len(cells))])*step + rng.uniform(-.035,.035,2), rng.uniform(-math.pi,math.pi))
               for _ in range(args.views)]
    route_start = len(samples)
    for a, b in zip(path, path[1:]):
        a, b = np.array(a), np.array(b)
        for t in (0., .5):
            samples.append(((a+(b-a)*t)*step, math.atan2(*(b-a)[::-1])))
    directions = np.radians(ANGLES)
    scan_axes = []
    for elev in np.radians(ELEVATIONS):
        scan_axes.extend(np.column_stack((np.cos(directions)*np.cos(elev), np.sin(directions)*np.cos(elev),
                                          np.full(len(ANGLES), np.sin(elev)))))
    axes = np.array(scan_axes)
    ranges = np.empty(len(axes))
    ids = np.empty(len(axes), dtype=np.int32)
    pixels, clouds, poses = [], [], []
    model = scene_model(room)
    data = mj.MjData(model)
    with mj.Renderer(model, height=HEIGHT, width=WIDTH) as renderer:
        for xy, yaw in samples:
            c, s = math.cos(yaw), math.sin(yaw)
            data.mocap_pos[0] = [*xy,MOUNT_HEIGHT]
            data.mocap_quat[0] = [math.cos(yaw/2),0,0,math.sin(yaw/2)]
            mj.mj_forward(model,data)
            renderer.update_scene(data,camera="front")
            rgb = renderer.render()
            gain = rng.uniform(.78,1.18,3)
            pixels.append(np.clip(rgb*gain+rng.normal(0,2,rgb.shape),0,255).astype(np.uint8))
            rotation = np.array([[c,-s,0],[s,c,0],[0,0,1]])
            sensor = data.mocap_pos[0]+rotation@LIDAR_OFFSET
            rays = np.ascontiguousarray(axes@rotation.T)
            mj.mj_multiRay(model,data,sensor,rays.ravel(),None,1,-1,ids,ranges,len(axes),12.)
            valid = (ranges>=.1)&(ranges<=12)&(rng.random(len(ranges))>.04)
            measured = np.where(valid,np.clip(ranges+rng.normal(0,.015,len(ranges)),.1,12),0)
            clouds.append(measured.astype('f').reshape(len(ELEVATIONS),len(ANGLES)))
            poses.append([*(xy+origin),yaw])
    meta = dict(frame=site["coordinate_frame"], room_sha256=site["model_sha256"], floor_z=room["floor_z"],
                source="Go2 simulation", camera_offset_m=CAMERA_OFFSET, lidar_offset_m=LIDAR_OFFSET,
                height_m=MOUNT_HEIGHT, vfov_deg=60, elevations_deg=ELEVATIONS, azimuth_deg=ANGLES.tolist(),
                range_m=[.1,12], missing_range_m=0, route_start=route_start, seed=1408)
    args.out.parent.mkdir(parents=True,exist_ok=True)
    np.savez_compressed(args.out,rgb=np.array(pixels),lidar=np.array(clouds),pose=np.array(poses,dtype='f'),meta=json.dumps(meta))
    print(f"{len(samples)} synchronized observations, {len(path)} replay cells, {len(cells)} reachable cells",flush=True)


if __name__ == "__main__":
    main()
