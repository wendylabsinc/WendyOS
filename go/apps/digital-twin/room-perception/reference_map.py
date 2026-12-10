"""Read-only Room 3 reference geometry plus registered live SLAM overlays.

Preview vertices use (site X, -site Z, site Y), in metres. Nothing here writes
the archive, preview, calibration or SLAM map. A measured registration is a
separate input; a camera pin or an assumed robot origin is never sufficient.
"""
import base64
import copy
import hashlib
import json
import math
from pathlib import Path
import time
import uuid

import numpy as np
from PIL import Image, ImageDraw, ImageFilter
from navigation import MapGrid, NavigationRefused, wrap


def digest(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True, separators=(',', ':'), allow_nan=False).encode()).hexdigest()


class ReferenceMap:
    def __init__(self, preview, registration_path, *, preview_path=None):
        if preview.get('schema') != 'wendy.site-preview.v1':
            raise ValueError('reference_map_schema_invalid')
        self.preview = copy.deepcopy(preview)
        self.registration_path = Path(registration_path)
        self.preview_path = Path(preview_path) if preview_path else None
        self.preview_digest = digest(preview)
        for name in ('site_id', 'model_revision'):
            uuid.UUID(preview[name])
        for name in ('model_sha256', 'archive_sha256'):
            if len(preview[name]) != 64 or any(c not in '0123456789abcdef' for c in preview[name]):
                raise ValueError('reference_map_hash_invalid')
        self.identity = {k: preview[k] for k in ('site_id', 'model_revision', 'model_sha256', 'archive_sha256')}
        self.floor, self.obstacles = self.rasterize(preview)

    @classmethod
    def from_config(cls, path):
        config = json.loads(Path(path).read_text())
        if config.get('schema') != 'wendy.reference-map-config.v1':
            raise ValueError('reference_map_config_invalid')
        preview_path = Path(config['preview_path'])
        preview = json.loads(preview_path.read_text())
        if digest(preview) != config.get('preview_sha256'):
            raise ValueError('reference_preview_digest_mismatch')
        for key in ('site_id', 'model_revision', 'model_sha256', 'archive_sha256'):
            if preview.get(key) != config.get(key):
                raise ValueError('reference_map_identity_mismatch')
        return cls(preview, config['registration_path'], preview_path=preview_path)

    @staticmethod
    def rasterize(preview):
        floors = [m for m in preview['meshes'] if m['category'] == 'Floor']
        if not floors:
            raise ValueError('reference_floor_missing')
        # Highest horizontal face is the walking surface, not slab underside.
        floor_z = max(v[2] for m in floors for v in m['vertices'])
        floor = Image.new('L', (320, 320)); obstacle = Image.new('L', (320, 320))
        df, do = ImageDraw.Draw(floor), ImageDraw.Draw(obstacle)
        for mesh in preview['meshes']:
            vertices = np.asarray(mesh['vertices'], dtype=float)
            if vertices.ndim != 2 or vertices.shape[1] != 3 or not np.isfinite(vertices).all() or np.any(abs(vertices) >= 16):
                raise ValueError('reference_geometry_outside_grid')
            for triangle in mesh['triangles']:
                if len(triangle) != 3 or any(type(i) is not int or i < 0 or i >= len(vertices) for i in triangle):
                    raise ValueError('reference_triangle_invalid')
                points = vertices[triangle]
                pixels = [tuple((p[:2] + 16) / .1) for p in points]
                if mesh['category'] == 'Floor':
                    if max(abs(points[:, 2] - floor_z)) < .03:
                        df.polygon(pixels, fill=255)
                # Closed doors, furniture, walls and unknown objects all block.
                # High-only geometry cannot intersect the robot envelope.
                elif points[:, 2].max() > floor_z + .05 and points[:, 2].min() < floor_z + 1.2:
                    do.polygon(pixels, fill=255)
                    do.line(pixels + pixels[:1], fill=255, width=3)
        return np.asarray(floor).T > 0, np.asarray(obstacle).T > 0

    def registration(self, source, now):
        try:
            data = json.loads(self.registration_path.read_text())
        except (FileNotFoundError, json.JSONDecodeError):
            raise NavigationRefused('site_registration_missing')
        if data.get('schema') != 'wendy.slam-site-registration.v1' or any(data.get(k) != v for k, v in self.identity.items()):
            raise NavigationRefused('site_registration_identity_mismatch')
        if data.get('slam_map_epoch') != source['map_epoch']:
            raise NavigationRefused('site_registration_epoch_changed')
        observed, expires = data.get('observed_at_unix'), data.get('expires_at_unix')
        if (type(observed) not in (int, float) or type(expires) not in (int, float)
                or not math.isfinite(observed) or not math.isfinite(expires)
                or not observed <= now <= expires or not 0 < expires-observed <= 86400):
            raise NavigationRefused('site_registration_expired')
        yaw = data.get('yaw_rad'); offset = np.asarray(data.get('translation_xy_m'), dtype=float)
        if type(yaw) not in (int, float) or not math.isfinite(yaw) or offset.shape != (2,) or not np.isfinite(offset).all() or np.any(abs(offset) > 32):
            raise NavigationRefused('site_registration_transform_invalid')
        rotation = np.array([[math.cos(yaw), -math.sin(yaw)], [math.sin(yaw), math.cos(yaw)]])
        fit, check = data.get('fit_points', []), data.get('check_points', [])
        if not 3 <= len(fit) <= 64 or not 2 <= len(check) <= 32:
            raise NavigationRefused('site_registration_checks_missing')
        try:
            a = np.asarray([p['slam_xy_m'] for p in fit + check], dtype=float)
            b = np.asarray([p['site_xy_m'] for p in fit + check], dtype=float)
        except (KeyError, TypeError, ValueError):
            raise NavigationRefused('site_registration_checks_invalid')
        if a.shape != (len(fit)+len(check), 2) or b.shape != a.shape or not np.isfinite(a).all() or not np.isfinite(b).all():
            raise NavigationRefused('site_registration_checks_invalid')
        if len(set(map(tuple, a))) != len(a) or len(set(map(tuple, b))) != len(b):
            raise NavigationRefused('site_registration_checks_reused')
        # Independent, spatially distributed measured landmarks are required.
        if np.linalg.svd(a[:len(fit)]-a[:len(fit)].mean(axis=0), compute_uv=False)[-1] < .25:
            raise NavigationRefused('site_registration_degenerate')
        error = float(np.linalg.norm(a @ rotation.T + offset - b, axis=1).max())
        uncertainty = data.get('measurement_uncertainty_m')
        if type(uncertainty) not in (int, float) or not math.isfinite(uncertainty) or not .001 <= uncertainty <= .15 or error + uncertainty > .15:
            raise NavigationRefused('site_registration_error_exceeded')
        return data, rotation, offset, error + uncertainty

    def compose(self, source, *, now=None):
        if self.preview_path and digest(json.loads(self.preview_path.read_text())) != self.preview_digest:
            raise NavigationRefused('reference_map_changed')
        # Reuse freshness, identity, geometry and competing-owner admission.
        # Clearance inflation happens once more on the composed routing grid.
        MapGrid(source, clearance=0)
        reg, rotation, offset, uncertainty = self.registration(source, time.time() if now is None else now)
        raw = base64.b64decode(source['grid']['data'], validate=True)
        live = np.frombuffer(raw, dtype=np.uint8).reshape(320, 320)
        indices = np.indices((320, 320)).reshape(2, -1).T
        site_points = -16 + (indices + .5) * .1
        slam_points = (site_points - offset) @ rotation
        cells = np.floor((slam_points + 16) / .1).astype(int)
        valid = ((cells >= 0) & (cells < 320)).all(axis=1)
        dynamic = np.zeros(len(indices), dtype=np.uint8)
        dynamic[valid] = live[cells[valid, 0], cells[valid, 1]]
        dynamic = dynamic.reshape(320, 320)
        # Inflate uncertainty/resampling before the planner's retained .55m
        # clearance. Neither historical free space nor the floor clears LiDAR.
        radius = math.ceil((uncertainty + math.sqrt(2)*.1) / .1)
        footprint = radius*2+1
        free = np.asarray(Image.fromarray(((dynamic == 1) & self.floor & ~self.obstacles).astype('uint8')*255).filter(ImageFilter.MinFilter(footprint))) > 0
        blocked = np.asarray(Image.fromarray(((dynamic == 2) | self.obstacles | ~self.floor).astype('uint8')*255).filter(ImageFilter.MaxFilter(footprint))) > 0
        combined = np.zeros((320, 320), dtype=np.uint8)
        combined[free] = 1; combined[blocked] = 2
        encoded = combined.tobytes()
        result = copy.deepcopy(source)
        result['map_epoch'] = str(uuid.uuid5(uuid.NAMESPACE_URL, self.preview_digest + '/' + digest(reg)))
        point = np.array([source['pose']['x'], source['pose']['y']]) @ rotation.T + offset
        result['pose'] = {**source['pose'], 'x': float(point[0]), 'y': float(point[1]), 'yaw_rad': wrap(source['pose']['yaw_rad'] + reg['yaw_rad'])}
        result['grid'] = {**source['grid'], 'data': base64.b64encode(encoded).decode(), 'sha256': hashlib.sha256(encoded).hexdigest()}
        result['reference_map'] = {**self.identity, 'geometry_read_only': True, 'registration_id': digest(reg),
            'registration_uncertainty_m': uncertainty, 'source_map_epoch': source['map_epoch'],
            'coordinate_axes': 'site X, -site Z; height site Y', 'source_pose': source['pose'],
            'layers': ['immutable_room_geometry', 'live_lidar_obstacles', 'semantic_objects'], 'registered': True}
        result['calibration_basis'] = {'source_map_epoch': source['map_epoch'], 'yaw_rad': reg['yaw_rad'],
                                       'translation_xy_m': offset.tolist(), 'uncertainty_m': uncertainty}
        return result
