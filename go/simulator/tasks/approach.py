"""Plan a walking approach to an actual object's tabletop position."""

import math

from site_project import gap, rotate, routes


def stance(room, xy, current):
    step = room["step"]
    parents = routes(
        set(map(tuple, room["cells"])), tuple(round(v / step) for v in current)
    )
    candidates = []
    for cell in parents:
        x, y = (i * step for i in cell)
        dx, dy = xy[0] - x, xy[1] - y
        distance = math.hypot(dx, dy)
        if abs(distance - math.hypot(0.43, 0.21)) > 0.075:
            continue
        yaw = math.atan2(dy, dx) - math.atan2(-0.21, 0.43)
        candidates.append((abs(distance - math.hypot(0.43, 0.21)), cell, yaw))
    if not candidates:
        raise ValueError(
            "No reachable grasp stance. Move this can to an aisle-facing tabletop edge."
        )
    _, goal, yaw = min(candidates)
    path = [goal]
    while parents[path[-1]] is not None:
        path.append(parents[path[-1]])
    path.reverse()
    return [(i * step, j * step) for i, j in path[1:]], yaw


class Approach:
    def __init__(self, room, start, points, yaw, token, now):
        self.cells = set(map(tuple, room["cells"]))
        self.step = room["step"]
        self.points = [start, *points]
        self.yaw = yaw
        self.token = token
        self.start = now
        self.index = 0
        self.settle = None
        self.done = False
        self.error = None

    def tick(self, sim):
        now = sim.data.time
        if self.done or self.error:
            return
        if self.token != sim.owner or sim.mode not in ("moving", "standing"):
            self.error = "G1 lost walking authority or upright pose"
            return
        x, y = sim.data.qpos[:2]
        if (
            round(x / self.step),
            round(y / self.step),
        ) not in self.cells or now - self.start > 100:
            sim.stop(self.token)
            self.error = (
                "G1 left the walkable floor"
                if now - self.start <= 100
                else "The approach timed out"
            )
            return
        if self.settle is not None:
            self.done = now - self.settle >= 0.7
            return
        gx, gy = self.points[self.index]
        dx, dy = gx - x, gy - y
        angle = sim.yaw()
        err = math.remainder(self.yaw - angle, math.tau)
        final = self.index == len(self.points) - 1
        if math.hypot(dx, dy) < (0.055 if final else 0.12) and (
            self.index not in (0, len(self.points) - 1)
            or abs(err) < (0.24 if final else 0.15)
        ):
            self.index += 1
            if final:
                sim.stop(self.token)
                self.settle = now
            return
        vx, vy = rotate(dx, dy, -angle)
        vx, vy = vx * 5, vy * 5
        if self.index == 0 and abs(err) > 0.15:
            vx += 0.28 * math.sin(5 * now)
        sim.command_velocity(
            max(-0.35, min(0.42, vx)),
            max(-0.3, min(0.3, vy)),
            max(-0.2, min(0.2, err * 1.6)),
            self.token,
        )


def edge_placement(room, box, current, other_positions):
    options = []
    step = room["step"]
    for i, j in routes(
        set(map(tuple, room["cells"])), tuple(round(v / step) for v in current)
    ):
        x, y = i * step, j * step
        for deg in range(0, 360, 3):
            yaw = math.radians(deg)
            dx, dy = rotate(0.43, -0.21, yaw)
            px, py = x + dx, y + dy
            u, v = rotate(px - box["x"], py - box["y"], -box["a"])
            w, d, h = box["size"]
            if abs(u) > w - 0.035 or abs(v) > d - 0.035:
                continue
            if any(
                ob is not box
                and ob["z"] + ob["size"][2] > box["z"] + h
                and gap(ob, px, py) < 0.12
                for ob in room["boxes"]
            ):
                continue
            if any(
                math.dist((px, py, box["z"] + h + 0.061), p) < 0.075
                for p in other_positions
            ):
                continue
            score = min(w - abs(u), d - abs(v)) + 0.08 * abs(math.cos(yaw - box["a"]))
            options.append(
                (
                    score,
                    [u / (w - 0.033), v / (d - 0.033)],
                    [px, py, box["z"] + h + 0.061],
                )
            )
    if not options:
        raise ValueError("This surface has no free edge within grasping distance")
    _, uv, xyz = min(options)
    return uv, xyz
