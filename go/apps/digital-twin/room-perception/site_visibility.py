"""Site-frame coverage and camera doorway evidence. These layers never steer Go2."""
import base64
import io
import json
import math
import os
import time
from urllib.request import Request, ProxyHandler, build_opener

import numpy as np
from PIL import Image, ImageDraw

from site_camera import scan_walls
from site_find import resolve_vlm_model

DOOR_STATES = ('open', 'closed', 'unknown')
DOOR_TTL_S = 60
IDENTITY = ('site_id', 'model_revision', 'model_sha256')


class SiteVisibility:
    def __init__(self, site, doors=()):
        self.identity = {key: site[key] for key in IDENTITY}
        self.walls = scan_walls(site)
        self.doors = list(doors)
        if not self.doors:
            for mesh in site['meshes']:
                if not mesh['category'].startswith('Door'):
                    continue
                xy = np.asarray(mesh['vertices'])[:, :2]
                distances = np.linalg.norm(xy[:, None] - xy[None, :], axis=2)
                i, j = np.unravel_index(distances.argmax(), distances.shape)
                self.doors.append({'id': str(mesh['id']), 'name': mesh['name'],
                                  'a': xy[i].tolist(), 'b': xy[j].tolist()})
        lo, hi = np.asarray(site['bounds'], dtype=float)[:, :2]
        self.cell_m = max(.15, float(max(hi - lo)) / 320)
        shape = tuple(np.maximum(1, np.ceil((hi - lo) / self.cell_m).astype(int)))
        floor = Image.new('L', shape)
        draw = ImageDraw.Draw(floor)
        for mesh in site['meshes']:
            if mesh['category'] == 'Floor':
                points = (np.asarray(mesh['vertices'])[:, :2] - lo) / self.cell_m
                for triangle in mesh['triangles']:
                    draw.polygon([tuple(points[i]) for i in triangle], fill=1)
        y, x = np.where(np.asarray(floor))
        self.points = lo + (np.column_stack((x, y)) + .5) * self.cell_m
        self.last_key = None
        self.coverage = None
        self.views = []
        self.evidence = {}
        self.checked_at = None

    def covered(self, pose, points):
        origin = np.array([pose.centre[0], -pose.centre[2]])
        ray = points - origin
        length = np.linalg.norm(ray, axis=1)
        visible = np.ones(len(points), dtype=bool)
        for a, b in self.walls:
            edge = np.subtract(b, a)
            offset = np.subtract(a, origin)
            cross = ray[:, 0] * edge[1] - ray[:, 1] * edge[0]
            valid = np.abs(cross) > 1e-12
            safe = np.where(valid, cross, 1.)
            t = (offset[0] * edge[1] - offset[1] * edge[0]) / safe
            s = (offset[0] * ray[:, 1] - offset[1] * ray[:, 0]) / safe
            visible &= ~(valid & (s >= 0) & (s <= 1) & (t * length > pose.wall_blind_m) & (t < 1))
        return visible

    def update(self, poses):
        key = tuple((pose.camera_id, pose.identity) for pose in poses)
        if key == self.last_key:
            return
        union = np.zeros(len(self.points), dtype=bool)
        cameras, views = [], []
        for pose in poses:
            points = np.column_stack((self.points[:, 0], np.full(len(self.points), pose.floor_y), -self.points[:, 1]))
            right, down, depth = ((points - pose.centre) @ pose.axes.T).T
            u = pose.principal[0] + pose.focal * right / np.maximum(depth, .01)
            v = pose.principal[1] + pose.focal * down / np.maximum(depth, .01)
            distance = np.linalg.norm((points - pose.centre)[:, [0, 2]], axis=1)
            in_view = (depth > .15) & (u >= 0) & (u <= pose.size[0]) & (v >= 0) & (v <= pose.size[1])
            idx = np.flatnonzero(in_view & (distance <= pose.max_range) &
                                 (distance <= pose.height / math.tan(pose.min_depression)))
            idx = idx[self.covered(pose, self.points[idx])]
            union[idx] = True
            cameras.append({'camera_id': pose.camera_id, 'cells': self.points[idx].round(3).tolist(),
                            'area_m2': round(len(idx) * self.cell_m**2, 1)})
            for door in self.doors:
                a, b = np.asarray(door['a']), np.asarray(door['b'])
                mid = (a + b) / 2
                if not self.covered(pose, np.array([mid]))[0]:
                    continue
                pixels = [pose.project(point, height) for point in (a, mid, b) for height in (0., 1., 2.)]
                inside = [point for point in pixels if point is not None
                          and all(0 <= p <= extent for p, extent in zip(point, pose.size))]
                if len(inside) < 2:
                    continue
                box = np.asarray(inside) * 1000 / np.asarray(pose.size)
                bbox = np.clip(np.r_[box.min(0) - 35, box.max(0) + 35], 0, 1000).astype(int)
                if np.all(bbox[2:] - bbox[:2] >= 20):
                    views.append({'door_id': door['id'], 'camera_id': pose.camera_id,
                                  'bbox_1000': bbox.tolist(),
                                  'distance_m': float(np.linalg.norm(mid - pose.centre[[0, 2]] * [1, -1]))})
        self.last_key = key
        self.coverage = {'cell_m': self.cell_m, 'cameras': cameras,
                         'floor_m2': round(len(union) * self.cell_m**2, 1),
                         'covered_m2': round(int(union.sum()) * self.cell_m**2, 1),
                         'covered_pct': round(100 * float(union.mean()), 1) if len(union) else None}
        self.views = views
        self.evidence = {}
        self.checked_at = None

    def snapshot(self, lidar, now=None):
        now = time.time() if now is None else now
        doors = []
        for door in self.doors:
            did = door['id']
            cam = self.evidence.get(did)
            if cam and not 0 <= now - cam['source_received_at'] <= DOOR_TTL_S:
                cam = None
            camera_state = cam['state'] if cam else 'unknown'
            lidar_state = lidar.get(did, 'unknown')
            state = 'closed' if 'closed' in (camera_state, lidar_state) else (
                'open' if 'open' in (camera_state, lidar_state) else 'unknown')
            doors.append({**door, 'state': state, 'lidar_state': lidar_state, 'camera_state': camera_state,
                          'disagreement': {camera_state, lidar_state} == {'open', 'closed'},
                          'camera_evidence': cam, 'views': [view for view in self.views if view['door_id'] == did]})
        return {'schema': 'wendy.site-visibility.v1', **self.identity, 'coverage': self.coverage, 'doors': doors,
                'checked_at': self.checked_at}


def inspect_doors(views, frames):
    """Run bounded batches and describe exactly which frame supports each opinion."""
    selected = {}
    for view in sorted(views, key=lambda v: v['distance_m']):
        if view['camera_id'] in frames:
            selected.setdefault(view['door_id'], view)
    pending = sorted(selected.values(), key=lambda v: v['distance_m'])[:9]
    if not pending:
        return {}
    url = os.environ.get('ROOM_VLM_URL', 'http://127.0.0.1:18091').rstrip('/')
    model = resolve_vlm_model(url, os.environ.get('ROOM_VLM_MODEL') or None)
    opener = build_opener(ProxyHandler({}))
    evidence = {}
    for start in range(0, len(pending), 3):
        batch = pending[start:start+3]
        ids = [view['door_id'] for view in batch]
        mapping = ', '.join(f'{index + 1}: {did}' for index, did in enumerate(ids))
        content = [{'type': 'text', 'text': 'Each image shows a live room camera view with a bright cyan box drawn around one doorway. '
                    'Determine if that physical doorway is open (swung open / passage clear), closed (door leaf shut blocking passage), or unknown (occluded or unclear). '
                    f'Match each image to its door ID: {mapping}.'}]
        for view in batch:
            frame = frames[view['camera_id']]
            image = Image.open(io.BytesIO(base64.b64decode(frame['image']['data_url'].split(',', 1)[1]))).convert('RGB')
            x0, y0, x1, y1 = view['bbox_1000']
            w, h = image.size
            draw = ImageDraw.Draw(image)
            draw.rectangle((x0 * w / 1000, y0 * h / 1000, x1 * w / 1000, y1 * h / 1000), outline=(0, 255, 255), width=3)
            encoded = io.BytesIO()
            image.save(encoded, format='JPEG', quality=85)
            content.append({'type': 'image_url', 'image_url': {'url': 'data:image/jpeg;base64,'
                            + base64.b64encode(encoded.getvalue()).decode()}})
        schema = {'type': 'object', 'required': ['doors'], 'additionalProperties': False, 'properties': {'doors': {
            'type': 'array', 'items': {'type': 'object', 'additionalProperties': False,
            'required': ['door_id', 'state', 'reason'], 'properties': {'door_id': {'type': 'string', 'enum': ids},
            'state': {'type': 'string', 'enum': list(DOOR_STATES)}, 'reason': {'type': 'string'}}}}}}
        body = {'model': model, 'reasoning_effort': 'none', 'temperature': 0, 'max_tokens': 240,
                'messages': [{'role': 'user', 'content': content}], 'response_format': {
                'type': 'json_schema', 'json_schema': {'name': 'door_states', 'strict': True, 'schema': schema}}}
        request = Request(url + '/v1/chat/completions', json.dumps(body).encode(), {'Content-Type': 'application/json'})
        with opener.open(request, timeout=15) as response:
            parsed = json.loads(json.load(response)['choices'][0]['message']['content'])
        by_id = {view['door_id']: view for view in batch}
        for row in parsed['doors']:
            view = by_id.get(row['door_id'])
            if view and row.get('state') in DOOR_STATES:
                frame = frames[view['camera_id']]
                evidence[row['door_id']] = {**view, 'state': row['state'], 'reason': str(row['reason'])[:240],
                                            'model': model, 'frame_id': frame['frame_id'],
                                            'source_received_at': frame['source_received_at']}
    return evidence
