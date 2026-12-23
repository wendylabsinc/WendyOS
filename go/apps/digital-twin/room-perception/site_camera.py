"""Fixed-camera pose in one imported site scan: pixel -> scan floor position.

Pins come out in the scan's own coordinates (site X / -Z metres), so they do
not depend on a Go2 map epoch. The pose is a solved pinhole (no distortion);
the reported uncertainty is how far the floor point moves when the contact
pixel moves by the pose's own reprojection error. It grows with range and
with a grazing view. Read-only: never a route, motion or Go2 registration.
"""
import argparse
import hashlib
import json
import math
from pathlib import Path
import uuid

import numpy as np

SCHEMA = 'wendy.site-camera-pose.v1'
NAMESPACE = uuid.UUID('6f1f6d0e-2f4b-5a61-9d5e-0d0f4f1f8a3c')


def site_epoch(site_id, model_revision, model_sha256):
    """Stable identity of one immutable scan, usable wherever a map epoch is."""
    return str(uuid.uuid5(NAMESPACE, f'{site_id}/{model_revision}/{model_sha256}'))


def number(data, key, low, high):
    value = data.get(key)
    if isinstance(value, bool) or not isinstance(value, (int, float)) or not math.isfinite(value) or not low <= value <= high:
        raise ValueError('Invalid site camera pose: '+key)
    return float(value)


def scan_walls(preview):
    """Plan segments (scan X / -Z) of the scan's walls; each wall is a thin box."""
    segments = []
    for mesh in preview.get('meshes', []):
        if not str(mesh.get('category', '')).startswith('Wall'):
            continue
        xy = np.unique(np.asarray(mesh['vertices'], dtype=float)[:, :2].round(3), axis=0)
        spread = np.linalg.norm(xy[:, None]-xy[None], axis=2)
        i, j = np.unravel_index(spread.argmax(), spread.shape)
        if spread[i, j] > .2:
            segments.append((tuple(xy[i]), tuple(xy[j])))
    return segments


class SiteCameraPose:
    frame = 'site'
    # Scan walls, when the service has the scan. A solved camera can sit slightly
    # behind its own wall, so crossings in the first metre of a view ray are ignored.
    walls = ()
    wall_blind_m = 1.

    def __init__(self, data):
        if data.get('schema') != SCHEMA:
            raise ValueError('Expected '+SCHEMA)
        for key in ('camera_id', 'site_id', 'model_revision'):
            if str(uuid.UUID(data[key])) != data[key]:
                raise ValueError('Expected canonical camera and site identity')
        digest = data.get('model_sha256')
        if not isinstance(digest, str) or len(digest) != 64 or any(c not in '0123456789abcdef' for c in digest):
            raise ValueError('Invalid site model digest')
        self.camera_id, self.site_id = data['camera_id'], data['site_id']
        self.model_revision, self.model_sha256 = data['model_revision'], digest
        self.map_epoch = site_epoch(self.site_id, self.model_revision, digest)
        self.size = tuple(data['image_size'])
        if len(self.size) != 2 or any(type(v) is not int or not 16 <= v <= 4096 for v in self.size):
            raise ValueError('Invalid site camera image size')
        # The error and contact tolerances were defined at the original 640 px
        # stream width. Keep the same angular tolerance for a larger image.
        self.pixel_scale = max(1., self.size[0]/640)
        position = data.get('position_usd_m')
        if not isinstance(position, list) or len(position) != 3 or not all(isinstance(v, (int, float)) and not isinstance(v, bool) and math.isfinite(v) and abs(v) < 100 for v in position):
            raise ValueError('Invalid site camera position')
        self.floor_y = number(data, 'floor_y_m', -100, 100)
        # Scan (USD) axes: X, Y up, Z. Map output is X / -Z.
        self.centre = np.array(position, dtype=float)
        self.height = self.centre[1]-self.floor_y
        if not .3 <= self.height <= 10:
            raise ValueError('Site camera must be .3-10 m above the scan floor')
        yaw, pitch, roll = (math.radians(number(data, key, -360, 360)) for key in ('yaw_deg', 'pitch_deg', 'roll_deg'))
        forward = np.array([math.cos(pitch)*math.cos(yaw), math.sin(pitch), math.cos(pitch)*math.sin(yaw)])
        right = np.cross(forward, [0, 1, 0])
        if np.linalg.norm(right) < 1e-6:
            raise ValueError('Site camera cannot look straight up or down')
        right /= np.linalg.norm(right)
        down = np.cross(forward, right)
        self.axes = np.array([right*math.cos(roll)+down*math.sin(roll), -right*math.sin(roll)+down*math.cos(roll), forward])
        self.focal = number(data, 'focal_px', 50, 20000)
        principal = data.get('principal_point_px', [self.size[0]/2, self.size[1]/2])
        if not isinstance(principal, list) or len(principal) != 2 or not all(isinstance(v, (int, float)) and not isinstance(v, bool) and 0 <= v <= s for v, s in zip(principal, self.size)):
            raise ValueError('Invalid site camera principal point')
        self.principal = tuple(float(v) for v in principal)
        self.pixel_sigma = number(data, 'reprojection_rms_px', .5, 20*self.pixel_scale)
        self.max_range = number(data, 'max_range_m', 1, 30) if 'max_range_m' in data else 9.
        self.min_depression = math.radians(number(data, 'min_depression_deg', 3, 60) if 'min_depression_deg' in data else 8.)
        self.error_m = None
        self.identity = hashlib.sha256(json.dumps(data, sort_keys=True).encode()).hexdigest()
        self.frame_fields = {'frame': 'site', 'site_id': self.site_id, 'model_revision': self.model_revision}

    def display_pose(self):
        """Camera projection in the same X / -Z / Y axes as the scan preview."""
        centre = self.centre[[0, 2, 1]] * [1, -1, 1]
        right, down, forward = self.axes[:, [0, 2, 1]] * [1, -1, 1]
        return {**self.frame_fields, 'model_sha256': self.model_sha256,
                'position_m': centre.tolist(), 'height_above_floor_m': float(self.height),
                'right': right.tolist(), 'down': down.tolist(), 'forward': forward.tolist(),
                'image_size': self.size, 'focal_px': self.focal, 'principal_point_px': self.principal}

    def project(self, map_xy, height_above_floor=0.):
        """Scan floor point (X / -Z metres) -> pixel, or None behind the camera."""
        point = np.array([map_xy[0], self.floor_y+height_above_floor, -map_xy[1]])
        x, y, z = self.axes @ (point-self.centre)
        if z < .05:
            return None
        return [self.principal[0]+self.focal*x/z, self.principal[1]+self.focal*y/z]

    def floor(self, pixel):
        """Pixel -> (map_xy, ground range, depression angle); None at or above the horizon."""
        ray = np.array([(pixel[0]-self.principal[0])/self.focal, (pixel[1]-self.principal[1])/self.focal, 1.]) @ self.axes
        if ray[1] >= -1e-6:
            return None
        hit = self.centre+ray*(-self.height/ray[1])
        ground = float(np.hypot(hit[0]-self.centre[0], hit[2]-self.centre[2]))
        return [float(hit[0]), float(-hit[2])], ground, math.atan2(self.height, ground)

    def behind_wall(self, map_xy):
        """True when a scan wall stands between the camera and this floor point."""
        ox, oy = self.centre[0], -self.centre[2]
        dx, dy = map_xy[0]-ox, map_xy[1]-oy
        length = math.hypot(dx, dy)
        for (ax, ay), (bx, by) in self.walls:
            ex, ey = bx-ax, by-ay
            cross = dx*ey-dy*ex
            if abs(cross) < 1e-12:
                continue
            t = ((ax-ox)*ey-(ay-oy)*ex)/cross
            s = ((ax-ox)*dy-(ay-oy)*dx)/cross
            if 0 <= s <= 1 and self.wall_blind_m/max(length, 1e-9) < t < 1:
                return True
        return False

    def floor_hint(self, box):
        """Physical size a proposal would have if it rests on the floor; a plausibility cue only."""
        left, top, right, bottom = box
        width, height = self.size
        hit = self.floor(((left+right)*width/2, bottom*height))
        if not hit or hit[1] > self.max_range or hit[2] < self.min_depression or bottom*height > height-2*self.pixel_scale or self.behind_wall(hit[0]):
            return None
        metres_per_pixel = math.hypot(hit[1], self.height)/self.focal
        return {'width_m': round((right-left)*width*metres_per_pixel, 2), 'height_m': round((bottom-top)*height*metres_per_pixel, 2),
                'distance_from_camera_m': round(hit[1], 1)}

    def locate(self, box, image_size, epoch):
        if tuple(image_size) != self.size or epoch != self.map_epoch:
            raise ValueError('Site camera pose does not match current image or scan')
        left, top, right, bottom = box
        width, height = self.size
        # Where the object meets the floor: bottom-centre of its box.
        u, v = (left+right)*width/2, bottom*height
        edge_margin = 2*self.pixel_scale
        if v > height-edge_margin:
            raise ValueError('Object is cut off by the bottom of the image, so where it meets the floor is not visible')
        # A box edge is good to a few pixels however large the object is.
        contact_u = min(6*self.pixel_scale, max(edge_margin, (right-left)*width/4))
        contact_v = min(6*self.pixel_scale, max(edge_margin, (bottom-top)*height/4))
        du, dv = math.hypot(self.pixel_sigma, contact_u), math.hypot(self.pixel_sigma, contact_v)
        centre = self.floor((u, v))
        if not centre:
            raise ValueError('Object is at or above the camera horizon')
        xy, ground, depression = centre
        if ground > self.max_range or depression < self.min_depression:
            raise ValueError('Object is too far or too grazing for this camera pose')
        spread = 0.
        for i in (-1, 1):
            for j in (-1, 1):
                sample = self.floor((u+i*du, v+j*dv))
                if not sample:
                    raise ValueError('Object is too close to the camera horizon')
                spread = max(spread, math.hypot(sample[0][0]-xy[0], sample[0][1]-xy[1]))
        if not all(math.isfinite(v) and abs(v) < 100 for v in xy) or not math.isfinite(spread):
            raise ValueError('Object projection lies outside the scan')
        if self.behind_wall(xy):
            raise ValueError('Object is not on the floor here: its floor point is behind a scan wall')
        # The box bottom is the near edge of a large object. Its middle lies further
        # along the view; depth is unknown, so assume it is about as deep as it is
        # wide and carry that half-depth as uncertainty. Small objects are unchanged.
        footprint = (right-left)*width*math.hypot(ground, self.height)/self.focal
        if footprint > .25:
            shift = min(footprint/2, .75)
            away = np.array([xy[0]-self.centre[0], xy[1]+self.centre[2]])/max(ground, 1e-9)
            xy = [float(xy[0]+shift*away[0]), float(xy[1]+shift*away[1])]
            spread += shift
            if left*width < edge_margin or right*width > width-edge_margin:
                # Cut off at the side: the visible part is not centred on the object.
                spread += shift
        return xy, spread

    def raised(self, xy, max_height_m):
        """Correct a floor point for an object that is not on the floor (on a table, a stand, a wall).

        The floor point under the box is where the view ray would reach the floor: beyond the object. An object
        up to max_height_m above the floor lies on that ray, between there and that far closer to the camera.
        Returns the middle of that span and half its length, to add to the uncertainty.
        """
        top = min(float(max_height_m), .8*self.height)
        if top <= 0:
            return [float(xy[0]), float(xy[1])], 0.
        foot = np.array([self.centre[0], -self.centre[2]])
        reach = np.array(xy, float)-foot
        middle = foot+reach*(1-top/(2*self.height))
        return [float(middle[0]), float(middle[1])], float(np.linalg.norm(reach)*top/(2*self.height))


def from_explorer(camera, camera_id, site, floor_y_m=None, image_size=(640, 480)):
    """Convert one room3-explorer calibrated_cameras.json entry, values unchanged."""
    position = [float(v) for v in camera['pos']]
    return {'schema': SCHEMA, 'camera_id': camera_id, 'site_id': site['site_id'],
            'model_revision': site['model_revision'], 'model_sha256': site['model_sha256'],
            'image_size': list(image_size), 'position_usd_m': position,
            'floor_y_m': position[1]-float(camera['heightAboveFloor']) if floor_y_m is None else float(floor_y_m),
            'yaw_deg': float(camera['yawDeg']), 'pitch_deg': float(camera['pitchDeg']), 'roll_deg': float(camera['rollDeg']),
            'focal_px': float(camera['fx']), 'reprojection_rms_px': float(camera['rmsPx']),
            'source': {'method': 'room3-explorer solved pinhole pose; no lens distortion; not independently surveyed',
                       'name': camera['name']}}


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description='Write a site camera pose from room3-explorer calibrated_cameras.json')
    parser.add_argument('calibrated_cameras', type=Path)
    parser.add_argument('--name', required=True, help='camera name in the file, e.g. wendy-fb44')
    parser.add_argument('--camera-id', required=True)
    parser.add_argument('--site-preview', type=Path, required=True, help='imported preview.json of the same scan')
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    preview = json.loads(args.site_preview.read_text())
    floors = [m for m in preview['meshes'] if m['category'] == 'Floor']
    if len(floors) != 1:
        raise SystemExit('Expected exactly one scan floor')
    # The scan floor is a slab; objects rest on its top face (preview z is scan Y).
    floor_y = float(max(v[2] for v in floors[0]['vertices']))
    entry = next(c for c in json.loads(args.calibrated_cameras.read_text())['cameras'] if c['name'] == args.name)
    data = from_explorer(entry, args.camera_id, preview, floor_y)
    pose = SiteCameraPose(data)
    args.output.write_text(json.dumps(data, indent=1)+'\n')
    print(json.dumps({'camera_id': pose.camera_id, 'site_epoch': pose.map_epoch, 'pose_id': pose.identity,
                      'height_above_floor_m': round(pose.height, 3)}))
