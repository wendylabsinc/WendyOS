"""Build the Wendy test room around the pinned Unitree Go2 MJCF."""

import math
import random
import xml.etree.ElementTree as ET


def arrange_boxes(world, seed):
    # Slot coordinates are (x, y, support height). Every box fits every slot
    # in its group, with clearance for the case bands and shelf posts.
    groups = [
        (("case0", "case1"), [(-.90, 1.82, .895), (1.17, 1.86, .895)], .28, .08),
        (("case2", "case3"), [(4.04, -1.74, 0), (4.69, -1.91, 0)], .06, .06),
        (("rack_box0", "rack_box1", "rack_box2"),
         [(3.44, 1.98, .244), (4.04, 1.98, .244), (3.80, 1.98, .794)], .08, .03),
    ]
    rng = random.Random(seed)
    for names, slots, dx, dy in groups:
        rng.shuffle(slots)
        for name, (x, y, support_z) in zip(names, slots, strict=True):
            geom = world.find(f"geom[@name='{name}']")
            height = float(geom.get("size").split()[2])
            x += rng.uniform(-dx, dx)
            y += rng.uniform(-dy, dy)
            geom.set("pos", f"{x:.8g} {y:.8g} {support_z + height:.8g}")
            if name.startswith("case"):
                band = world.find(f"geom[@name='caseband{name[4:]}']")
                band.set("pos", f"{x:.8g} {y:.8g} {support_z + 1.58 * height:.8g}")


def build_scene(robot_source, out, door_width=None, layout_seed=None):
    if door_width is not None and not .8 <= door_width <= 2:
        raise ValueError("door width must be between 0.8 and 2 metres")
    root = ET.parse(robot_source).getroot()
    root.set("model", "Wendy device test room")
    root.find("statistic").attrib.update(center="1.65 0 .6", extent="6.0")
    vis = ET.SubElement(root, "visual")
    ET.SubElement(
        vis, "global", azimuth="126", elevation="-22", offwidth="1280", offheight="720"
    )
    ET.SubElement(
        vis,
        "headlight",
        ambient=".28 .30 .34",
        diffuse=".66 .66 .66",
        specular=".18 .18 .18",
    )
    ET.SubElement(vis, "quality", shadowsize="2048")
    ET.SubElement(root, "option", timestep=".002")
    world = root.find("worldbody")
    robot = world.find("body[@name='base']")
    # Same forward-facing virtual mount as go2_sim.sensors.LIDAR_POSITION.
    ET.SubElement(robot, "site", name="lidar", pos=".28 0 .08", size=".003",
                  rgba="0 0 0 0", group="4")
    for g in robot.iter("geom"):
        if g.get("class") != "visual":
            g.set("group", "3")
            g.set("rgba", ".4 .4 .4 0")
    for name, rgba in [
        ("white", ".87 .89 .90 1"),
        ("metal", ".61 .63 .66 1"),
        ("black", ".09 .105 .12 1"),
        ("gray", ".49 .51 .54 1"),
    ]:
        root.find(f"asset/material[@name='{name}']").set("rgba", rgba)
    floormat = ".65 .68 .69"
    concrete = ".75 .79 .8"
    beam = ".21 .29 .32"
    trim = ".93 .68 .27"
    pine = ".65 .49 .33"
    steel = ".38 .46 .48"
    blue = ".18 .39 .55"
    teal = ".13 .47 .44"
    shell = ".84 .86 .85"
    lens = ".085 .14 .19"

    def fmt(values):
        return " ".join(f"{v:.8g}" for v in values)

    def geom(name, typ, pos, size, col, parent=world, collides=True):
        kw = {
            "name": name,
            "type": typ,
            "pos": fmt(pos),
            "size": fmt(size),
            "rgba": col + " 1",
        }
        if not collides:
            kw.update(contype="0", conaffinity="0", mass="0")
        return ET.SubElement(parent, "geom", **kw)

    def box(name, pos, size, col, parent=world, collides=True):
        return geom(name, "box", pos, size, col, parent, collides)

    def cyl(name, pos, size, col, parent=world, collides=True):
        return geom(name, "cylinder", pos, size, col, parent, collides)

    def spherical(name, pos, r, col, parent=world):
        return geom(name, "sphere", pos, [r], col, parent, False)

    def unit(vector):
        length = math.sqrt(sum(x * x for x in vector))
        return [x / length for x in vector]

    def cross(a, b):
        return [
            a[1] * b[2] - a[2] * b[1],
            a[2] * b[0] - a[0] * b[2],
            a[0] * b[1] - a[1] * b[0],
        ]

    def xyaxes(pos, look):
        z = unit([p - g for p, g in zip(pos, look)])
        x = unit(cross([0, 0, 1], z))
        return fmt(x + cross(z, x))

    ET.SubElement(
        world,
        "light",
        pos="0 -2 5",
        dir=".15 .2 -1",
        directional="true",
        diffuse=".66 .66 .60",
    )
    ET.SubElement(
        world,
        "light",
        pos="4 1.8 3",
        dir="-.4 -.1 -1",
        directional="true",
        castshadow="false",
        diffuse=".25 .30 .35",
    )
    # Room is open on the spectator-facing sides. All solid furniture collides.
    box("room_floor", (1.6, 0, -0.08), (3.6, 2.5, 0.08), floormat)
    box("north_wall", (1.6, 2.5, 0.9), (3.6, 0.065, 0.9), concrete)
    box("north_wall_plinth", (1.6, 2.415, 0.11), (3.6, 0.02, 0.11), beam)
    box("east_wall", (5.18, 0, 0.7), (0.07, 2.5, 0.7), concrete)
    box("east_plinth", (5.095, 0, 0.1), (0.02, 2.49, 0.1), beam)
    box("front_cutaway", (1.6, -2.48, 0.065), (3.6, 0.05, 0.065), beam)
    box("west_cutaway", (-1.98, 0, 0.065), (0.05, 2.49, 0.065), beam)
    if door_width is not None:
        # The survey passes this partition in both directions. Model the gap
        # with separate collision solids so the robot can walk through it.
        low, high = .2 - door_width / 2, .2 + door_width / 2
        for name, left, right in (("door_south", -2.45, low), ("door_north", high, 2.45)):
            box(name, (2.05, (left + right) / 2, .9), (.06, (right - left) / 2, .9), concrete)
        box("door_lintel", (2.05, .2, 1.70), (.06, door_width / 2, .10), concrete)
    for i in range(8):
        box(
            "floor_joint_x" + str(i),
            (-1.9 + i, 0, 0.0005),
            (0.004, 2.40, 0.0004),
            steel,
            collides=False,
        )
    for i in range(6):
        box(
            "floor_joint_y" + str(i),
            (1.6, -2.48 + i, 0.0005),
            (3.53, 0.004, 0.0004),
            steel,
            collides=False,
        )
    for i in range(10):
        for side in [-1, 1]:
            box(
                f"lane_{i}_{side}",
                (-0.65 + i * 0.50, side * 0.75, 0.001),
                (0.15, 0.018, 0.0007),
                trim,
                collides=False,
            )
    for x in [-1.7, 0.1, 1.9, 3.7, 5.0]:
        box("north_wall_rib_" + str(x), (x, 2.42, 0.95), (0.035, 0.035, 0.85), steel)
    for n, (x, z) in enumerate([(-0.8, 1.12), (0.66, 1.12)]):
        box("windowframe" + str(n), (x, 2.424, z), (0.63, 0.035, 0.38), beam)
        box(
            "glazing" + str(n),
            (x, 2.379, z),
            (0.59, 0.01, 0.34),
            ".53 .65 .70",
            collides=False,
        )
        box(
            "mullion" + str(n), (x, 2.36, z), (0.014, 0.012, 0.34), beam, collides=False
        )
    # Two workbenches, a store rack and crates establish visible depth and scale.
    for n, x in enumerate([-0.8, 1.05]):
        y = 1.84
        box("worktop" + str(n), (x, y, 0.85), (0.78, 0.36, 0.045), pine)
        for j, (dx, dy) in enumerate(
            [(-0.67, -0.27), (0.67, -0.27), (-0.67, 0.27), (0.67, 0.27)]
        ):
            box(f"benchleg{n}_{j}", (x + dx, y + dy, 0.41), (0.035, 0.035, 0.41), beam)
        box("benchshelf" + str(n), (x, y, 0.22), (0.72, 0.30, 0.025), steel)
    for i, (x, y, z, sz, c) in enumerate(
        [
            (1.23, 1.83, 1.015, (0.21, 0.16, 0.12), teal),
            (-0.72, 1.78, 0.975, (0.22, 0.17, 0.08), steel),
            (4.23, -1.75, 0.23, (0.28, 0.3, 0.23), pine),
            (4.67, -1.86, 0.34, (0.18, 0.22, 0.34), blue),
        ]
    ):
        box("case" + str(i), (x, y, z), sz, c)
        box(
            "caseband" + str(i),
            (x, y, z + sz[2] * 0.58),
            (sz[0] + 0.003, sz[1] + 0.003, 0.018),
            beam,
            collides=False,
        )
    for j, (dx, dy) in enumerate(
        [(-0.66, -0.24), (0.66, -0.24), (-0.66, 0.24), (0.66, 0.24)]
    ):
        box(
            "rack_post" + str(j),
            (3.74 + dx, 1.98 + dy, 0.77),
            (0.032, 0.032, 0.77),
            beam,
        )
    for i, z in enumerate([0.22, 0.77, 1.46]):
        box("rack_shelf" + str(i), (3.74, 1.98, z), (0.7, 0.28, 0.024), steel)
    for i, (x, z, c) in enumerate(
        [(3.37, 0.40, blue), (4.05, 0.42, teal), (3.50, 0.94, pine)]
    ):
        box(
            "rack_box" + str(i),
            (x, 1.98, z),
            (0.19, 0.21, z - (0.244 if z < 0.7 else 0.794)),
            c,
        )
    # IP security camera on a post at the end of the room.
    p = (4.77, -1.1, 1.7)
    look = (1.8, 0.15, 0.32)
    cyl("ip_camera_pole_foot", (4.84, -1.18, 0.035), (0.15, 0.035), beam)
    cyl("ip_camera_pole", (4.84, -1.18, 0.82), (0.032, 0.82), steel)
    cam = ET.SubElement(
        world, "body", name="ip_camera_mount", pos=fmt(p), xyaxes=xyaxes(p, look)
    )
    box("ip_camera_case", (0, 0, 0.115), (0.099, 0.079, 0.115), shell, cam)
    box("ip_camera_sunshade", (0, 0.077, 0.086), (0.11, 0.016, 0.15), shell, cam)
    cyl("ip_camera_lens", (0, 0, -0.012), (0.057, 0.021), lens, cam)
    cyl("ip_camera_glass", (0, 0, -0.034), (0.036, 0.002), blue, cam)
    spherical("ip_camera_power_led", (0.07, -0.047, -0.001), 0.007, teal, cam)
    ET.SubElement(
        cam,
        "camera",
        name="ip_camera",
        pos="0 0 -.038",
        fovy="61",
        resolution="1280 720",
    )
    # ESP32 camera board and edge connector on a compact evaluation stand.
    p = (-1.45, -1.74, 0.94)
    look = (1.6, 0, 0.32)
    cyl("esp32_stand_base", (-1.48, -1.79, 0.035), (0.13, 0.035), beam)
    cyl("esp32_stand_post", (-1.48, -1.79, 0.46), (0.024, 0.45), steel)
    cam = ET.SubElement(
        world, "body", name="esp32_mount", pos=fmt(p), xyaxes=xyaxes(p, look)
    )
    box("esp32_board_carrier", (0, 0, 0.046), (0.081, 0.093, 0.019), beam, cam)
    box("esp32_circuit_board", (0, 0, 0.018), (0.067, 0.080, 0.005), teal, cam)
    box("esp32_radio_shield", (0, -0.046, 0.008), (0.032, 0.021, 0.005), shell, cam)
    box("esp32_camera_module", (0, 0.027, 0.006), (0.027, 0.027, 0.009), lens, cam)
    cyl("esp32_camera_lens", (0, 0.027, -0.013), (0.016, 0.013), lens, cam)
    for i in range(7):
        for side in (-1, 1):
            box(
                f"esp32_header_{i}_{side}",
                (side * 0.058, -0.059 + i * 0.018, 0.008),
                (0.004, 0.004, 0.004),
                trim,
                cam,
                False,
            )
    ET.SubElement(
        cam,
        "camera",
        name="esp32_sensorlink",
        pos="0 .027 -.028",
        fovy="69",
        resolution="640 480",
    )
    pt = (0.34, 0, 0.07)
    ET.SubElement(
        robot,
        "camera",
        name="go2_front",
        pos=fmt(pt),
        xyaxes=xyaxes(pt, (2, 0, -0.12)),
        fovy="66",
        resolution="640 480",
    )
    root.find("asset").append(
        ET.Element(
            "texture",
            type="skybox",
            builtin="gradient",
            rgb1=".57 .69 .75",
            rgb2=".89 .91 .9",
            width="256",
            height="1536",
        )
    )
    if layout_seed is not None:
        arrange_boxes(world, layout_seed)
    ET.indent(root)
    ET.ElementTree(root).write(out, encoding="utf-8", xml_declaration=True)
