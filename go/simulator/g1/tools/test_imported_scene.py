"""Imported static geometry keeps metric coordinates and timestamped capture API."""
import runpy

import numpy as np
import pytest

from tools import imported_scene


def preview_fixture():
    floor = {'name': 'floor', 'category': 'Floor',
             'vertices': [[10, 20, 2], [14, 20, 2], [14, 24, 2], [10, 24, 2]],
             'triangles': [[0, 1, 2], [0, 2, 3]]}
    wall = {'name': 'wall', 'category': 'Wall',
            'vertices': [[10, 20, 2], [10.1, 20, 2], [10.1, 24, 2], [10, 24, 2],
                         [10, 20, 4], [10.1, 20, 4], [10.1, 24, 4], [10, 24, 4]],
            'triangles': [[0, 1, 2], [0, 2, 3], [4, 5, 6], [4, 6, 7]]}
    return {'meshes': [floor, wall]}


@pytest.fixture
def world(monkeypatch):
    helpers = runpy.run_path(str(imported_scene.default_importer_path()))
    def load(*_):
        return preview_fixture(), helpers, {'site_id': 'example'}
    monkeypatch.setattr(imported_scene, 'load_archive', load)
    with imported_scene.ImportedScene('fixture') as scene:
        yield scene


def test_site_xy_and_floor_offset_preserved(world):
    assert world.bounds == ((10, 14), (20, 24))
    assert world.floor_height == 2
    assert world.provenance['floor_height_offset_m'] == 2
    assert world.boxes[0]['x'] == pytest.approx(10.05)
    assert world.boxes[0]['z'] == 1
    assert world.valid_pose([12, 22])
    assert not world.valid_pose([10.3, 22])  # wall clearance
    assert not world.valid_pose([13.9, 22])  # floor edge clearance
    assert not world.valid_pose([0, 0])
    assert not world.valid_pose([float('nan'), 22])
    with pytest.raises(ValueError, match='baseline only'):
        world.capture([12, 22, 0], 'desk_5cm')


def test_capture_uses_fixed_geometry_and_aligned_clocks(world):
    original = world.geometry()
    result = world.capture([12, 22, 0], simulation_ns=987654321)
    assert result['simulation_ns'] == result['camera_simulation_ns'] == result['lidar_simulation_ns'] == 987654321
    assert result['rgb'].shape == (90, 160, 3)
    assert result['ranges'].shape == (360,)
    assert result['map_sha256'] == result['world_sha256'] == world.map_sha256
    assert result['can_hit_count'] == 0
    assert world.geometry() == original
    np.testing.assert_array_equal(result['pose_xy_yaw'], [12, 22, 0])
    result['world_geometry']['geoms'].clear()
    assert world.geometry() == original
