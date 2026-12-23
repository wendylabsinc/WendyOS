"""Procedural MuJoCo scene. No downloaded meshes or image assets are needed."""

ROOMS = {
    "living_room": {"label": "Living room", "bounds": [-5.8, -3.8, -.2, 3.8], "target": [-2.5, 0.]},
    "kitchen": {"label": "Kitchen", "bounds": [.2, -3.8, 5.8, -.2], "target": [3., -1.5]},
    "bedroom": {"label": "Bedroom", "bounds": [.2, .2, 5.8, 3.8], "target": [3., 1.5]},
}
# Centres and half extents, shared with the admitted navigation blueprint.
OBSTACLES = [
    ("west", -6., 0., .1, 4.), ("east", 6., 0., .1, 4.),
    ("south", 0., -4., 6., .1), ("north", 0., 4., 6., .1),
    ("partition_south", 0., -2.6, .1, 1.4),
    ("partition_north", 0., 2.6, .1, 1.4),
    ("bedroom_partition", 3.8, 0., 2.2, .1),
    ("sofa", -4.8, 1.7, .55, 1.3),
    ("coffee_table", -3.2, 1.7, .55, .65),
    ("kitchen_counter", 4.8, -3.1, 1., .45),
    ("bed", 4.5, 2.6, .8, 1.),
]
LANDMARKS = {
    "kitchen_pickup": [3.7, -2.3], "living_room_dropoff": [-2., 1.4],
    "helper_dock": [-4.7, -2.6], "vacuum_dock": [-4.7, -1.5],
    **{key: value["target"] for key, value in ROOMS.items()},
}
STARTS = {"helper": [-4.7, -2.6], "vacuum": [-4.7, -1.5]}


def xml():
    geoms = []
    for name, x, y, sx, sy in OBSTACLES:
        wall = name in {"west", "east", "south", "north", "partition_south", "partition_north", "bedroom_partition"}
        z = .8 if wall else .35
        color = ".72 .75 .72 1" if wall else ".41 .33 .25 1"
        geoms.append(f'<geom name="{name}" type="box" pos="{x} {y} {z}" size="{sx} {sy} {z}" rgba="{color}"/>')
    bodies, actuators = [], []
    for name, (x, y) in STARTS.items():
        radius = .28 if name == "helper" else .22
        color = ".12 .55 .46 1" if name == "helper" else ".86 .48 .18 1"
        bodies.append(f'''<body name="{name}" pos="0 0 .23">
          <joint name="{name}_x" type="slide" axis="1 0 0" damping="20"/>
          <joint name="{name}_y" type="slide" axis="0 1 0" damping="20"/>
          <geom name="{name}_base" type="cylinder" size="{radius} .18" mass="15" rgba="{color}"/>
          <geom type="box" pos="0 0 .22" size=".12 .12 .06" rgba=".15 .2 .23 1"/>
          </body>''')
        for axis in ("x", "y"):
            actuators.append(f'<position name="{name}_{axis}" joint="{name}_{axis}" kp="500" kv="80" forcerange="-100 100"/>')
    return f'''<mujoco model="Wendy house">
      <option timestep=".01" gravity="0 0 -9.81"/>
      <visual><global offwidth="960" offheight="640"/></visual>
      <worldbody><light pos="0 0 9" diffuse=".9 .9 .9"/>
        <geom name="floor" type="plane" size="6 4 .1" rgba=".9 .88 .82 1"/>
        <camera name="overview" pos="0 -10 12" xyaxes="1 0 0 0 .77 .64"/>
        {''.join(geoms)}{''.join(bodies)}
      </worldbody><actuator>{''.join(actuators)}</actuator>
    </mujoco>'''
