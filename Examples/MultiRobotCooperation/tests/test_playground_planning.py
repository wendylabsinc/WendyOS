"""A low peer invisible to planar LiDAR must still affect the walking route."""
from pathlib import Path
import sys

import numpy as np
import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from air_ground.planning import GroundPlanner


def test_route_goes_around_estimated_peer_below_lidar_plane():
    planner = GroundPlanner({'bounds': {'x': [-3, 3], 'y': [-2, 2]}, 'objects': []})
    scan = {'ranges_m': [12.]*360, 'angles_rad': np.linspace(-np.pi, np.pi, 360).tolist(),
            'max_range_m': 12., 'sensor_offset_body_m': [0., 0., .4]}
    ordinary = planner.route([-2., 0.], [2., 0.], scan, [-2., 0., 0.], standoff=.5)
    route = planner.route([-2., 0.], [2., 0.], scan, [-2., 0., 0.], standoff=.5,
                          dynamic_obstacles=[{'position_m': [0., 0.], 'radius_m': 1.1}])
    assert min(np.linalg.norm(p) for p in ordinary) < .3
    assert min(np.linalg.norm(p) for p in route) >= 1.1
    assert max(abs(p[1]) for p in route) > 1.


@pytest.mark.parametrize('obstacle', [
    {'position_m': [float('nan'), 0.], 'radius_m': 1.},
    {'position_m': [0., 0., 0.], 'radius_m': 1.},
    {'position_m': [0., 0.], 'radius_m': -1.},
])
def test_invalid_peer_obstacle_cannot_authorize_a_route(obstacle):
    planner = GroundPlanner({'bounds': {'x': [-3, 3], 'y': [-2, 2]}, 'objects': []})
    scan = {'ranges_m': [12.], 'angles_rad': [0.], 'max_range_m': 12., 'sensor_offset_body_m': [0., 0., .4]}
    with pytest.raises(ValueError, match='dynamic obstacle'):
        planner.route([-2., 0.], [2., 0.], scan, [-2., 0., 0.], dynamic_obstacles=[obstacle])
