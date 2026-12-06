"""Declared virtual LiDAR pattern with measured returns down to the near floor."""

from robot_profile import ROBOT, module
Lidar = module("lidar").Lidar
SCAN_COUNT = module("sensors").SCAN_COUNT

ELEVATIONS_DEGREES = tuple(float(angle) for angle in range(-88, -19)) + (
    -15.0,
    0.0,
    15.0,
    30.0,
)
if ROBOT == "go2":
    ELEVATIONS_DEGREES = module("lidar").ELEVATIONS_DEGREES

HORIZONTAL_RING = ELEVATIONS_DEGREES.index(0.0)
PATTERN = {
    "model": "wendy.simulation-room-lidar.v1",
    "elevations_degrees": list(ELEVATIONS_DEGREES),
    "azimuth_samples": SCAN_COUNT,
    "rays_per_scan": len(ELEVATIONS_DEGREES) * SCAN_COUNT,
    "scan_hz_simulated": 10,
    "self_geometry": "Excluded, as in the stock virtual LiDAR",
    "returns": "MuJoCo intersections with the scene, including moving objects",
}


class RoomLidar(Lidar):
    def __init__(self, *, dropout=0.0, seed=0):
        if ROBOT == "go2":
            super().__init__(dropout=dropout, seed=seed)
        else:
            super().__init__(dropout=dropout, seed=seed, elevations=ELEVATIONS_DEGREES)
