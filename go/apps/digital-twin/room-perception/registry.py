"""Camera-scoped object evidence. Room labels are operator bindings, never depth."""
import base64
from collections import deque
import copy
import hashlib
import io
import math
import re
import time
from PIL import Image, ImageDraw

UUID = re.compile(r'^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$')
FRUIT_ALIASES = {'apple': {'apple', 'sports ball', 'green color region'}, 'green apple': {'apple', 'sports ball', 'green color region'}}


def load_bindings(config):
    if config.get('schema_version') != 1 or not isinstance(config.get('rooms'), list):
        raise ValueError('Invalid room configuration')
    rooms, cameras = {}, {}
    for room in config['rooms']:
        rid = room.get('id', '')
        if not re.fullmatch(r'[a-z0-9][a-z0-9-]{0,63}', rid) or rid in rooms:
            raise ValueError('Invalid/duplicate room ID')
        if not isinstance(room.get('name'), str) or not 1 <= len(room['name']) <= 80:
            raise ValueError('Invalid room name')
        rooms[rid] = {'id': rid, 'name': room['name'], 'map_anchor': room.get('map_anchor')}
        for camera in room.get('cameras', []):
            cid = camera.get('id', '')
            if not UUID.fullmatch(cid) or cid in cameras or camera.get('source', 'native') not in ('native', 'lan', 'relay'):
                raise ValueError('Invalid or multiply-bound camera')
            if 'reference_site_id' in camera and (not isinstance(camera['reference_site_id'],str) or not UUID.fullmatch(camera['reference_site_id'])):
                raise ValueError('Invalid camera reference site')
            cameras[cid] = {**camera, 'room_id': rid, 'room_name': room['name']}
    if not cameras or len(cameras) > 16:
        raise ValueError('Expected 1–16 explicitly bound cameras')
    return rooms, cameras


def validate_frame(data, camera, tenant, now, max_receive_age_ms=1000, *, decode=True):
    cid = camera['id']
    if data.get('camera_id') != cid or data.get('source_captured_at') is not None:
        raise ValueError('Camera identity/capture contract mismatch')
    age = data.get('receive_age_ms')
    received = data.get('received_at')
    if (isinstance(age, bool) or not isinstance(age, (int, float)) or not 0 <= age <= max_receive_age_ms
            or not isinstance(received, (float, int)) or not math.isfinite(received)
            or not -.25 <= now-received <= max_receive_age_ms/1000+.25):
        raise ValueError('Stale or invalid camera receive time')
    if not str(data.get('frame_id', '')).startswith(cid+':'):
        raise ValueError('Frame identity mismatch')
    source = camera.get('source', 'native')
    if source == 'native':
        if (data.get('transport') != 'authenticated-lan' or data.get('source_authenticated') is not True
                or data.get('mesh_verified') is not False
                or data.get('source_principal') != f'spiffe://wendy.sh/tenant/{tenant}/device/{cid}'):
            raise ValueError('Authenticated LAN provenance mismatch')
    elif source == 'relay':
        if (data.get('transport') != 'wendycom-relay' or data.get('source_authenticated') is not True
                or data.get('source_principal') != f'spiffe://wendy.sh/tenant/{tenant}/device/{cid}'):
            raise ValueError('Authenticated relay provenance mismatch')
    else:
        if (data.get('transport') != 'lan-unenrolled' or data.get('source_authenticated') is not False
                or data.get('source_principal') is not None or data.get('hardware_id') != camera.get('hardware_id')):
            raise ValueError('Unenrolled camera provenance mismatch')
    image = data.get('image', {})
    raw = image.get('data_url', '')
    if image.get('mime') != 'image/jpeg' or not raw.startswith('data:image/jpeg;base64,'):
        raise ValueError('Invalid image contract')
    pixels = base64.b64decode(raw[23:], validate=True)
    if not 4 <= len(pixels) <= 1_500_000 or hashlib.sha256(pixels).hexdigest() != data.get('sha256'):
        raise ValueError('Image hash/size mismatch')
    with Image.open(io.BytesIO(pixels)) as opened:
        if opened.format != 'JPEG' or opened.size != (image.get('width'), image.get('height')) or opened.width*opened.height > 4_000_000:
            raise ValueError('JPEG dimensions mismatch')
        return opened.convert('RGB') if decode else pixels


def observation(data, camera, image, detections, model_sha256, inference_ms):
    w, h = image.size
    output = image.copy()
    draw = ImageDraw.Draw(output)
    objects = []
    for i, row in enumerate(detections[:32]):
        box = row['xyxy']
        if len(box) != 4 or not all(math.isfinite(x) for x in box) or not 0 <= box[0] < box[2] <= w or not 0 <= box[1] < box[3] <= h:
            continue
        oid = f'o{i}'
        x1, y1, x2, y2 = box
        draw.rectangle(box, outline='#45e5c2', width=2)
        draw.text((x1, max(18, y1-12)), oid, fill='#ffffff', stroke_width=1, stroke_fill='#10151b')
        # A proposal only a few pixels wide needs its surroundings to be judged at all.
        pad = max(12, round(40-max(x2-x1, y2-y1)/2))
        crop = image.crop((max(0, int(x1)-pad), max(0, int(y1)-pad), min(w, math.ceil(x2)+pad), min(h, math.ceil(y2)+pad)))
        crop.thumbnail((224, 224))
        if max(crop.size) < 224:
            scale = 224/max(crop.size)
            crop = crop.resize((round(crop.width*scale), round(crop.height*scale)))
        buf = io.BytesIO(); crop.save(buf, 'JPEG', quality=90)
        objects.append({'id': oid, 'label': row['label'], 'confidence': row['confidence'],
                        'box': [x1/w, y1/h, x2/w, y2/h], 'semantic_status': 'unverified',
                        'distance_m': None, 'proposal_source':row.get('proposal_source','YOLO11n COCO80'),
                        'crop':{'mime':'image/jpeg','data_url':'data:image/jpeg;base64,'+base64.b64encode(buf.getvalue()).decode(),
                                'sha256':hashlib.sha256(buf.getvalue()).hexdigest(),'frame_id':data['frame_id'],'source_sha256':data['sha256']}})
    draw.rectangle((0, 0, w, 18), fill='#10151b')
    draw.text((4, 3), f"{camera['room_name']} | {camera.get('name', camera['id'][:8])} | image L < > R | no metric range", fill='#ffffff')
    buf = io.BytesIO(); output.save(buf, 'JPEG', quality=90)
    encoded = buf.getvalue()
    return {'schema': 'wendy.room-observation.v1', 'room_id': camera['room_id'], 'room_name': camera['room_name'],
            'camera_id': camera['id'], 'camera_name': camera.get('name', camera['id']),
            'frame_id': data['frame_id'], 'source_sha256': data['sha256'], 'source_received_at': data['received_at'],
            'source_captured_at': None, 'capture_freshness': 'unknown', 'transport': data['transport'],
            'source_authenticated': data['source_authenticated'], 'objects': objects,
            'model_sha256': model_sha256, 'inference_ms': round(inference_ms, 2), 'inference_backend': 'CPUExecutionProvider',
            'image': {'mime': 'image/jpeg', 'data_url': 'data:image/jpeg;base64,'+base64.b64encode(encoded).decode(),
                      'sha256': hashlib.sha256(encoded).hexdigest(), 'width': w, 'height': h},
            'action_authority': 'none; room evidence is not a navigation command'}


class Registry:
    def __init__(self, rooms, cameras, max_age_s=5, clock=time.time):
        self.rooms, self.cameras = rooms, cameras
        self.frames, self.errors = {}, {}
        self.history = deque(maxlen=256)
        self.max_age_s, self.clock = max_age_s, clock

    def put(self, data):
        cid = data['camera_id']
        if cid not in self.cameras: raise ValueError('Unbound camera')
        old = self.frames.get(cid)
        if old and old['frame_id'] == data['frame_id']:
            return False
        self.frames[cid] = data
        self.errors.pop(cid, None)
        self.history.append({k: data[k] for k in ('room_id', 'camera_id', 'frame_id', 'source_received_at')})
        return True

    def fail(self, cid, error):
        self.errors[cid] = str(error)[:250]

    def get(self, cid):
        data = self.frames.get(cid)
        if not data or cid in self.errors or not 0 <= self.clock()-data['source_received_at'] <= self.max_age_s:
            raise ValueError('No current camera evidence')
        return copy.deepcopy(data)

    def snapshot(self, label=None):
        frames, objects = [], []
        aliases = FRUIT_ALIASES.get((label or '').lower(), {(label or '').lower()})
        for cid in self.cameras:
            try: data = self.get(cid)
            except ValueError: continue
            frames.append({k: v for k, v in data.items() if k not in ('image', 'objects')})
            for obj in data['objects']:
                if label and obj['label'].lower() not in aliases: continue
                objects.append({**{k: data[k] for k in ('room_id','room_name','camera_id','frame_id','source_received_at','source_authenticated')},
                                **{k:v for k,v in obj.items() if k != 'crop'}, 'requires_visual_confirmation': True})
        return {'schema': 'wendy.room-registry.v1', 'rooms': [r for k,r in self.rooms.items() if not k.startswith('_')], 'frames': frames,
                'objects': objects, 'errors': dict(self.errors), 'read_only': True, 'metric_navigation_ready': False}
