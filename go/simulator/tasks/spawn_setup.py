"""Choose collision-clear simulation fixtures without consulting localization fits."""

import math
import random

from site_project import contains, gap, rotate


def rectangle_clear(room, x, y, yaw, half_length, half_width, body_top):
    corners = [
        (x + dx, y + dy)
        for u, v in (
            (-half_length, -half_width),
            (half_length, -half_width),
            (half_length, half_width),
            (-half_length, half_width),
        )
        for dx, dy in [rotate(u, v, yaw)]
    ]
    # This geometry check only filters fixtures. Measured LiDAR must separately
    # pass the standard runtime's complete swept-floor checks before starting.
    for i in range(math.ceil(2 * half_length / 0.05) + 1):
        u = min(half_length, -half_length + i * 0.05)
        for j in range(math.ceil(2 * half_width / 0.05) + 1):
            v = min(half_width, -half_width + j * 0.05)
            dx, dy = rotate(u, v, yaw)
            if not any(contains(t, x + dx, y + dy) for t in room["floors"]):
                return False
    for box in room["boxes"]:
        if box["z"] - box["size"][2] >= body_top or box["z"] + box["size"][2] <= 0.05:
            continue
        other = [
            (box["x"] + dx, box["y"] + dy)
            for u, v in ((-1, -1), (1, -1), (1, 1), (-1, 1))
            for dx, dy in [rotate(u * box["size"][0], v * box["size"][1], box["a"])]
        ]
        separated = False
        for angle in (yaw, yaw + math.pi / 2, box["a"], box["a"] + math.pi / 2):
            c, s = math.cos(angle), math.sin(angle)
            a = [px * c + py * s for px, py in corners]
            b = [px * c + py * s for px, py in other]
            if max(a) < min(b) or max(b) < min(a):
                separated = True
                break
        if not separated:
            return False
    return True


def candidates(room, strategy, seed, profile, limit=3):
    """Rank fixture clearance only. Seeds break geometric ties reproducibly."""
    rng = random.Random(seed)
    length, width, top = (profile[k] for k in ("half_length", "half_width", "body_top"))
    margin = 0.1 if strategy == "explore" else 0
    radius = math.hypot(length + margin, width + margin) + 0.05
    obstacles = [
        b
        for b in room["boxes"]
        if b["z"] - b["size"][2] < top and b["z"] + b["size"][2] > 0.05
    ]
    ranked = []
    for cell in room["cells"]:
        x, y = [i * room["step"] for i in cell]
        clearance = min((gap(b, x, y) for b in obstacles), default=10.0)
        if clearance < radius:
            continue
        # A square containing the complete turning circle is conservative.
        if not rectangle_clear(room, x, y, 0, radius, radius, top):
            continue
        headings = []
        for degrees in range(-180, 180, 5):
            yaw = math.radians(degrees)
            if strategy in ("explore", "viewpoints"):
                # The standard discovery controller reserves a .7975 m
                # stopping horizon even with the slower G1 command profile.
                horizon = 0.8
                cx, cy = (
                    x + 0.5 * horizon * math.cos(yaw),
                    y + 0.5 * horizon * math.sin(yaw),
                )
                if not rectangle_clear(
                    room,
                    cx,
                    cy,
                    yaw,
                    length + margin + 0.05 + horizon / 2,
                    width + margin + 0.05,
                    top,
                ):
                    continue
                path_clearance = (
                    min(
                        gap(b, x + d * math.cos(yaw), y + d * math.sin(yaw))
                        for d in (0.0, 0.2, 0.4, 0.6, 0.8)
                        for b in obstacles
                    )
                    if obstacles
                    else 10.0
                )
            else:
                path_clearance = clearance
            headings.append((round(path_clearance, 3), rng.random(), degrees))
        if not headings:
            continue
        heading = max(headings)
        ranked.append(
            (
                round(clearance, 3),
                heading[0],
                rng.random(),
                {
                    "cell": list(cell),
                    "heading_deg": heading[2],
                    "scene_clearance_m": clearance,
                    "turning_radius_m": radius,
                },
            )
        )
    ranked.sort(key=lambda row: row[:3], reverse=True)
    result = [row[3] for row in ranked[:limit]]
    if not result:
        raise ValueError(
            "This room has no automatic starting pose with enough floor and obstacle clearance for the selected mode"
        )
    return result
