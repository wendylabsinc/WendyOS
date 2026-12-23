"""Frame-bound floor observations and persistent last-known map targets."""
from collections import deque
import json
import os
import re
from pathlib import Path
import tempfile
import time
import uuid


def label_key(value):
    return re.sub(r'^(?:the|an?)\s+', '', ' '.join(value.casefold().split()))


class MapObjects:
    def __init__(self, calibrations, path=None, ttl_s=5, clock=time.time):
        self.calibrations = calibrations
        self.ttl_s, self.clock = ttl_s, clock
        self.frames = deque(maxlen=256)
        self.path = Path(path) if path else None
        records = []
        if self.path and self.path.exists():
            stored = json.loads(self.path.read_text())
            if stored.get('version') != 1 or not isinstance(stored.get('objects'), list):
                raise ValueError('Invalid map object registry')
            records = stored['objects']
        self.targets = deque(records, maxlen=128)

    def clear(self):
        """Forget every pinned object, on disk too. Returns how many were dropped."""
        dropped = len(self.targets)
        self.save(deque(maxlen=128))
        return dropped

    def remember(self, observation):
        if observation['camera_id'] not in self.calibrations or observation['source_authenticated'] is not True:
            return
        self.frames.append({
            **{key: observation[key] for key in ('camera_id', 'room_id', 'frame_id', 'source_received_at')},
            'image_size': [observation['image']['width'], observation['image']['height']],
            'transport': observation.get('transport'), 'source_sha256': observation.get('source_sha256'),
            'proposals': {obj['id']: obj['box'] for obj in observation['objects']},
        })

    def fresh(self, timestamp):
        return 0 <= self.clock() - timestamp <= self.ttl_s

    def known_targets(self, epoch):
        return [target for target in reversed(self.targets)
                if target['map_position']['map_epoch'] == epoch and self.calibration_matches(target, epoch)]

    def live_site_pins(self, site_id, active_cameras):
        """Read current authenticated camera evidence in one installed scan."""
        poses = {cid: self.calibrations[cid] for cid in active_cameras
                 if getattr(self.calibrations.get(cid), 'site_id', None) == site_id}
        identities = {(pose.model_revision, pose.model_sha256) for pose in poses.values()}
        if len(identities) != 1:
            raise ValueError('A single calibrated version of this scan is required.')
        revision, digest = identities.pop()
        receipts = {(row['camera_id'], row['frame_id'], row['source_received_at']): row for row in self.frames
                    if row['transport'] in ('authenticated-lan', 'wendycom-relay')
                    and re.fullmatch(r'[0-9a-f]{64}', row['source_sha256'] or '')}
        now = self.clock()
        pins = []
        for target in reversed(self.targets):
            source = target['source']
            cid = source['camera_id']
            pose = poses.get(cid)
            seen = target['last_seen']
            receipt = receipts.get((cid, source['frame_id'], seen))
            if (not receipt or source.get('proposal_origin') not in ('detector', 'vision_model')
                    or not pose or not 0 <= now - seen < 30 or target['calibration_id'] != pose.identity
                    or target['map_position']['map_epoch'] != pose.map_epoch):
                continue
            pins.append({**target, 'expires_at': seen + 30,
                         'source': {**source, 'authenticated': True, 'transport': receipt['transport'],
                                    'sha256': receipt['source_sha256']}})
        return {'schema': 'wendy.room-camera-pins.v1', 'site_id': site_id, 'model_revision': revision,
                'model_sha256': digest, 'pins': pins}

    def calibration_matches(self, target, epoch):
        calibration = self.calibrations.get(target['source']['camera_id'])
        return bool(calibration and calibration.map_epoch == epoch and calibration.identity == target['calibration_id'])

    def last_known(self, label, room_id, epoch):
        if not isinstance(label, str) or not 1 <= len(label.strip()) <= 80:
            raise ValueError('invalid_mapped_object')
        return next((target for target in self.known_targets(epoch)
                     if target['room_id'] == room_id and label_key(target['label']) == label_key(label)), None)

    def save(self, records):
        if self.path:
            fd, temporary = tempfile.mkstemp(dir=self.path.parent, prefix='.map-objects-')
            try:
                with os.fdopen(fd, 'w') as stream:
                    json.dump({'version': 1, 'objects': list(records)}, stream, allow_nan=False)
                os.replace(temporary, self.path)
            finally:
                if os.path.exists(temporary):
                    os.unlink(temporary)
        self.targets = records

    def locate(self, data, epoch, save=True, *, inferred=False):
        """Pin an object seen in a remembered frame. save=False only measures where it would be pinned."""
        camera = data['camera_id']
        calibration = self.calibrations.get(camera)
        if not calibration or calibration.map_epoch != epoch:
            raise ValueError('floor_calibration_unavailable_for_map')
        frame = next((row for row in reversed(self.frames)
                      if row['camera_id'] == camera and row['frame_id'] == data['frame_id']), None)
        max_age = 25 if data.get('model_checked') is True else self.ttl_s
        if not frame or not (0 <= self.clock() - frame['source_received_at'] <= max_age):
            raise ValueError('object_source_frame_expired')
        label = data['label']
        if data['room_id'] != frame['room_id'] or not isinstance(label, str) or not 1 <= len(label.strip()) <= 80:
            raise ValueError('invalid_mapped_object')
        if data.get('proposal_id') == 'vlm' and isinstance(data.get('box'), list):
            raw_box = data['box']
            if (len(raw_box) != 4
                    or any(isinstance(v, bool) or not isinstance(v, (int, float)) or not (0. <= float(v) <= 1.) for v in raw_box)
                    or not (float(raw_box[0]) < float(raw_box[2]) and float(raw_box[1]) < float(raw_box[3]))):
                raise ValueError('invalid_vlm_box')
            box = [float(v) for v in raw_box]
        else:
            box = frame['proposals'].get(data['proposal_id'])
            if box is None:
                raise ValueError('proposal_missing_from_source_frame')
        xy, uncertainty = calibration.locate(box, frame['image_size'], epoch)
        resting = data.get('resting_on') if data.get('resting_on') in ('floor', 'furniture', 'wall', 'unknown') else None
        raised = data.get('max_height_m')
        if raised is not None and hasattr(calibration, 'raised'):
            # Not on the floor: the floor point under its box is too far from the camera. Say so in the uncertainty.
            if isinstance(raised, bool) or not isinstance(raised, (int, float)) or not 0 < raised <= 3:
                raise ValueError('invalid_object_height')
            xy, extra = calibration.raised(xy, raised)
            uncertainty += extra
        if not save:
            return {'map_position': {'x_m': xy[0], 'y_m': xy[1]}, 'uncertainty_m': uncertainty, 'last_seen': frame['source_received_at']}
        previous = self.last_known(label, frame['room_id'], epoch)
        if previous and previous['last_seen'] > frame['source_received_at']:
            return {**previous, 'location_status': 'last_known'}
        object_id = previous['object_id'] if previous else str(uuid.uuid4())
        source = {'camera_id': camera, 'frame_id': frame['frame_id'], 'proposal_id': data['proposal_id']}
        if inferred:
            source['proposal_origin'] = 'vision_model'
        elif data['proposal_id'] in frame['proposals'] and not any(
                key in data for key in ('box', 'model_checked', 'max_height_m', 'resting_on', 'contact_xy_m')):
            source['proposal_origin'] = 'detector'
        if data.get('model_checked') is True:
            source['model_checked'] = True
            if data.get('model'):
                source['model'] = str(data['model'])[:80]
            if resting:
                source['resting_on'] = resting
            if isinstance(data.get('contact_xy_m'), list) and len(data['contact_xy_m']) == 2:
                source['contact_xy_m'] = [float(data['contact_xy_m'][0]), float(data['contact_xy_m'][1])]
        target = {'object_id': object_id, 'label': previous['label'] if previous else label.strip(), 'room_id': frame['room_id'],
                  'map_position': {'x_m': xy[0], 'y_m': xy[1], 'map_epoch': epoch, **getattr(calibration, 'frame_fields', {})},
                  'uncertainty_m': uncertainty, 'last_seen': frame['source_received_at'],
                  'last_seen_basis': 'gateway_receive_time', 'calibration_id': calibration.identity,
                  'source': source}
        records = deque((row for row in self.targets if row['object_id'] != object_id), maxlen=self.targets.maxlen)
        records.append(target)
        self.save(records)
        return {**target, 'location_status': 'observed'}

    def resolve(self, object_id, epoch):
        target = next((row for row in reversed(self.targets) if row['object_id'] == object_id), None)
        if not target:
            raise ValueError('mapped_object_unknown')
        if target['map_position']['map_epoch'] != epoch:
            raise ValueError('map_epoch_changed')
        if not self.calibration_matches(target, epoch):
            raise ValueError('object_calibration_changed')
        return target
