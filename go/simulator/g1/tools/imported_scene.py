"""Static sensor captures from Wendy RoomPlan archives, with explicit import provenance.

Requires the bridge repository's validated site importer and usd-core==26.11.
RoomPlan solids are approximated as oriented boxes. Rendered colors are neutral
synthetic materials, not recovered photographic appearance.
"""
import hashlib
import json
import math
from pathlib import Path
import runpy
import tempfile
import xml.etree.ElementTree as ET

import mujoco
import numpy as np

try:
    from .scorer_scene import SceneWorld, WIDTH, HEIGHT, _box, _values
except ImportError:
    from scorer_scene import SceneWorld, WIDTH, HEIGHT, _box, _values
from g1_sim.data_capture import encode, geometry as export_geometry
from g1_sim.lidar import Lidar


def default_importer_path():
    return Path(__file__).resolve().parents[5] / 'bridge/demo/g1-task-sim/site_project.py'


def load_archive(path, importer_path=None):
    """Use the existing bounded archive reader and USD scene composition."""
    path = Path(path).expanduser().resolve()
    importer_path = Path(importer_path or default_importer_path()).expanduser().resolve()
    if not importer_path.is_file():
        raise FileNotFoundError(f'Bridge site_project.py importer required: {importer_path}')
    helpers = runpy.run_path(str(importer_path))
    preview_path = importer_path.parents[1] / 'scripts/import-wendy-site.py'
    preview_importer = runpy.run_path(str(preview_path))
    archive = helpers['read_site'](path, preview_importer['SiteArchive'])
    with tempfile.TemporaryDirectory() as work:
        model_path = Path(work) / 'model.usdz'
        model_path.write_bytes(archive.model)
        preview = preview_importer['build_preview'](archive, model_path)
    sources = [importer_path, preview_path, importer_path.parents[1] / 'ey-room-perception/site_archive.py']
    provenance = {
        'source_file': path.name, 'archive_sha256': archive.summary()['archive_sha256'],
        'model_sha256': hashlib.sha256(archive.model).hexdigest(),
        'site_id': archive.site['id'], 'model_revision': archive.site['modelRevision'],
        'site_name': archive.site['name'], 'metres_per_model_unit': archive.site['metresPerModelUnit'],
        'saved_camera_count': len(archive.site['cameras']),
        'reference_frame_count': getattr(archive, 'reference', {}).get('frameCount', 0),
        'real_rgb_frames_available': False, 'photographic_textures_used': False,
        'importer_source_sha256': {str(p): hashlib.sha256(p.read_bytes()).hexdigest() for p in sources},
        'source_to_world_basis': 'world x=site X, world y=-site Z, world z=site Y-floor_height; metres',
        'physical_room_identity_verified': False,
        'limitations': ['RoomPlan objects become solid oriented boxes; table leg clearance is not reconstructed',
                       'Neutral synthetic colors and lighting; no recovered photographic appearance',
                       'Floor rendering uses its bounding rectangle; valid poses use imported floor triangles',
                       'Saved camera configurations and sparse feature descriptors are not RGB frame recordings',
                       'Different site IDs or model hashes do not establish different physical rooms'],
    }
    # Hash composed metric geometry independently of site IDs, names and archive metadata.
    canonical = sorted(({'category': m['category'], 'vertices': m['vertices'], 'triangles': m['triangles']}
                        for m in preview['meshes']), key=lambda m: json.dumps(m, sort_keys=True))
    provenance['composed_geometry_sha256'] = hashlib.sha256(encode(canonical)).hexdigest()
    return preview, helpers, provenance


class ImportedScene(SceneWorld):
    """Baseline-only SceneWorld API preserving imported site XY and orientation."""
    def __init__(self, path, importer_path=None):
        preview, self._helpers, self.provenance = load_archive(path, importer_path)
        floors = [m for m in preview['meshes'] if m['category'] == 'Floor']
        if not floors:
            raise ValueError('Imported scene requires a RoomPlan floor')
        self.floor_height = max(p[2] for m in floors for p in m['vertices'])
        self.provenance['floor_height_offset_m'] = self.floor_height
        self.floor_triangles = [[m['vertices'][i][:2] for i in t] for m in floors for t in m['triangles']]
        points = np.asarray([p for t in self.floor_triangles for p in t])
        self.bounds = tuple((float(points[:, i].min()), float(points[:, i].max())) for i in range(2))
        if max(hi-lo for lo, hi in self.bounds) > 40:
            raise ValueError('Imported scene exceeds 40 m limit')
        self.boxes = [self._helpers['box'](m, self.floor_height) for m in preview['meshes']
                      if m['category'] != 'Floor' and 'Isopen: True' not in m['category']]
        self.room_id = 'site_' + self.provenance['site_id'].lower()
        self.renderer = None
        self.closed = False
        self.current_scenario = None
        self.can_geoms = []
        self.model = self._model()
        self.data = mujoco.MjData(self.model)
        self.rig_body = self.model.body('pelvis').id
        self.rig_mocap = self.model.body_mocapid[self.rig_body]
        self.lidar_id = self.model.site('lidar').id
        self.camera_id = self.model.camera('front').id
        self.lidar = Lidar()
        mujoco.mj_forward(self.model, self.data)
        self._geometry = export_geometry(self.model, self.data)
        self.map_sha256 = hashlib.sha256(encode(self._geometry)).hexdigest()

    def _model(self):
        root = ET.Element('mujoco', model=self.room_id)
        visual = ET.SubElement(root, 'visual')
        ET.SubElement(visual, 'global', offwidth=str(WIDTH), offheight=str(HEIGHT))
        ET.SubElement(visual, 'quality', offsamples='0')
        world = ET.SubElement(root, 'worldbody')
        center = [(lo+hi)/2 for lo, hi in self.bounds]
        extent = [(hi-lo)/2 for lo, hi in self.bounds]
        ET.SubElement(world, 'light', pos=_values([*center, 4]), diffuse='.8 .8 .8', ambient='.25 .25 .25')
        # Floor triangles govern valid capture poses; this rectangle only supplies
        # a flat rendering/raycast floor and does not expand valid free space.
        _box(world, 'floor', [*center, -.025], [*extent, .025], [.47, .48, .50, 1])
        for i, b in enumerate(self.boxes):
            name = ''.join(c if c.isalnum() else '_' for c in b['category'].lower()) + f'_{i}'
            geom = _box(world, name, [b['x'], b['y'], b['z']], b['size'], [.60, .63, .66, 1])
            geom.set('quat', _values([math.cos(b['a']/2), 0, 0, math.sin(b['a']/2)]))
        rig = ET.SubElement(world, 'body', name='pelvis', mocap='true', pos='0 0 1')
        ET.SubElement(rig, 'site', name='lidar', pos='.1 0 .1', group='4')
        ET.SubElement(rig, 'camera', name='front', pos='.15 0 .2', xyaxes='0 -1 0 0 0 1', fovy='60')
        return mujoco.MjModel.from_xml_string(ET.tostring(root, encoding='unicode'))

    def valid_pose(self, xy):
        xy = np.asarray(xy, dtype=float)
        if xy.shape != (2,) or not np.isfinite(xy).all():
            return False
        contains = self._helpers['contains']
        # Sample a circular footprint to exclude positions near floor boundaries.
        for angle in np.linspace(0, 2*math.pi, 16, endpoint=False):
            p = xy + .25*np.array([math.cos(angle), math.sin(angle)])
            if not any(contains(t, *p) for t in self.floor_triangles):
                return False
        if not any(contains(t, *xy) for t in self.floor_triangles):
            return False
        return all(self._helpers['gap'](b, *xy) >= .25 for b in self.boxes
                   if b['z'] + b['size'][2] > .05 and b['z'] - b['size'][2] < 1.4)

    def _configure(self, scenario):
        if scenario != 'baseline':
            raise ValueError('Imported scenes currently support baseline only')
        return {'scenario': scenario, 'desk_translation_m': [0., 0., 0.],
                'desk_translation_distance_m': 0., 'desk_yaw_change_rad': 0., 'can_count': 0, 'cans': []}
