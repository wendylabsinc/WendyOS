"""Measure the shortest 3D clearance from a Go2 collision shape to a scene object."""
import math

# The room generator attaches several pieces of furniture directly to the world body.
ROOM_GROUPS = {
    "shelving-unit": tuple(f"rack_post{i}" for i in range(4)) + tuple(f"rack_shelf{i}" for i in range(3)),
    "floor-boxes": ("case2", "case3"),
    "ip_camera": ("ip_camera_mount", "ip_camera_pole", "ip_camera_pole_foot"),
    "esp32": ("esp32_mount", "esp32_stand_post", "esp32_stand_base"),
}
ROOM_BOUNDARIES = {
    "room_floor", "floor", "ground", "north_wall", "north_wall_plinth",
    "east_wall", "east_plinth", "front_cutaway", "west_cutaway",
}


def _scene_objects(model):
    import mujoco

    base = mujoco.mj_name2id(model, mujoco.mjtObj.mjOBJ_BODY, "base")
    if base < 0:
        raise ValueError("scene needs a Go2 body named 'base'")

    robot = []
    geoms = {}
    bodies = {}
    paired = set(model.pair_geom1) | set(model.pair_geom2)
    for geom in range(model.ngeom):
        if not (model.geom_contype[geom] or model.geom_conaffinity[geom] or geom in paired):
            continue
        parents = []
        body = model.geom_bodyid[geom]
        while body:
            parents.append(body)
            body = model.body_parentid[body]
        if base in parents:
            robot.append(geom)
            continue

        name = model.geom(geom).name
        if (model.geom_type[geom] == mujoco.mjtGeom.mjGEOM_PLANE or name in ROOM_BOUNDARIES
                or name.startswith(("north_wall_rib_", "windowframe"))):
            continue
        if name:
            geoms[name] = [geom]
        for body in parents:
            body_name = model.body(body).name
            if body_name:
                bodies.setdefault(body_name, []).append(geom)

    # In MJCF a body and a geom can have the same name.
    targets = dict(geoms)
    for name, parts in bodies.items():
        if name in geoms and geoms[name] != parts:
            targets[f"geom/{name}"] = targets.pop(name)
            targets[f"body/{name}"] = parts
        else:
            targets[name] = parts
    for name, parts in ROOM_GROUPS.items():
        if name not in targets and all(part in targets for part in parts):
            targets[name] = [geom for part in parts for geom in targets[part]]
    if not robot:
        raise ValueError("Go2 base and its links have no collision shapes")
    return robot, targets


def available_targets(model):
    """Return the names accepted by ProximityTarget for this compiled scene."""
    _, targets = _scene_objects(model)
    return sorted(targets)


class ProximityTarget:
    def __init__(self, model, name):
        import mujoco

        self.model = model
        self.robot, targets = _scene_objects(model)
        if name not in targets:
            raise ValueError(f"unknown proximity target {name!r}. Available targets: {', '.join(sorted(targets))}")
        self.parts = targets[name]
        self.geom_names = [model.geom(i).name or f"geom #{i}" for i in self.parts]
        if model.opt.disableflags & mujoco.mjtDisableBit.mjDSBL_NATIVECCD:
            raise ValueError("proximity measurement requires MuJoCo native CCD")
        self.kin = mujoco.MjData(model)

    def distance_m(self, data):
        """Return surface clearance in metres at the supplied pose, zero on overlap."""
        import mujoco

        # mj_step advances qpos after computing geom_xpos. Evaluate that final pose
        # on scratch data so measuring it cannot change the controller's inputs.
        self.kin.qpos[:] = data.qpos
        self.kin.mocap_pos[:] = data.mocap_pos
        self.kin.mocap_quat[:] = data.mocap_quat
        mujoco.mj_kinematics(self.model, self.kin)
        nearest = math.inf
        for part in self.parts:
            for link in self.robot:
                gap = mujoco.mj_geomDistance(self.model, self.kin, link, part, math.inf, None)
                if not math.isfinite(gap):
                    raise ValueError("MuJoCo could not measure a finite proximity distance")
                if gap <= 0:
                    return 0.
                nearest = min(nearest, gap)
        return nearest
