"""Pick a room-camera proposal for a named object without a model.

For the "find and go" button only. It matches the detector's own label (and,
for a colour region, an apple-sized footprint on the floor). Nothing here
looks at pixels or confirms what the object is; the caller must say so.
"""
import base64
import io
import json
import math
import os
import re
import time
from urllib.request import Request, ProxyHandler, build_opener

# Everyday names for detector (COCO) labels; kept in step with hermes/map-object-tools.mjs.
DETECTOR_NAMES = {
    'sofa': 'couch', 'settee': 'couch', 'television': 'tv', 'telly': 'tv', 'monitor': 'tv', 'screen': 'tv', 'display': 'tv',
    'ball': 'sports ball', 'football': 'sports ball', 'table': 'dining table', 'desk': 'dining table', 'plant': 'potted plant',
    'phone': 'cell phone', 'mobile': 'cell phone', 'bike': 'bicycle', 'motorbike': 'motorcycle', 'rucksack': 'backpack', 'bag': 'backpack',
    'mug': 'cup', 'glass': 'cup', 'computer': 'laptop', 'notebook': 'laptop', 'human': 'person', 'man': 'person', 'woman': 'person',
    'stool': 'chair', 'armchair': 'chair', 'seat': 'chair', 'fridge': 'refrigerator', 'can': 'bottle'}
LOOKALIKES = {'apple': ['sports ball', 'orange'], 'orange': ['sports ball', 'apple'], 'sports ball': ['apple', 'orange']}
SMALL_M = (.03, .24)      # a colour region must be about fruit-sized on the floor (allows slight shadow/reflection)


def label_key(label):
    return re.sub(r'^(?:the|an?)\s+', '', ' '.join(label.casefold().split()))


def relevance(label, detector):
    """0 unrelated, 1 shares a word, 2 look-alike or matching colour region, 3 same name."""
    wanted = label_key(label); words = wanted.split(' '); detector = str(detector or '').lower()
    names = {wanted, *words, *(word[:-1] for word in words if word.endswith('s'))}
    names |= {DETECTOR_NAMES[name] for name in list(names) if name in DETECTOR_NAMES}
    if detector in names:
        return 3
    if any(detector in LOOKALIKES.get(name, ()) for name in names):
        return 2
    colour = re.match(r'^(\w+) color region$', detector)
    if colour and colour.group(1) in words:
        return 2
    return 1 if any(word in names for word in detector.split(' ')) else 0


def pick(label, observations):
    """Best floor proposal across current observations, or None; and what the cameras see on the floor."""
    best, seen = None, []
    for observation in observations:
        for proposal in observation.get('objects', []):
            hint = proposal.get('if_on_floor')
            if not hint:
                continue
            seen.append({'label': proposal['label'], 'camera_id': observation['camera_id']})
            score = relevance(label, proposal['label'])
            size = max(hint['width_m'], hint['height_m'])
            if proposal['label'].endswith('color region') or score == 2:
                if not (SMALL_M[0] <= hint['width_m'] <= SMALL_M[1] and SMALL_M[0] <= hint['height_m'] <= SMALL_M[1]):
                    continue
            if score < 2:
                continue
            rank = (score, -abs(size - .08) if score == 2 else 0, proposal.get('confidence') or 0)
            if best is None or rank > best[0]:
                best = (rank, observation, proposal)
    return (None if best is None else {'camera_id': best[1]['camera_id'], 'frame_id': best[1]['frame_id'],
                                       'room_id': best[1]['room_id'], 'proposal_id': best[2]['id']}), seen


_CACHED_VLM_MODEL = None


def resolve_vlm_model(vlm_url, explicit_model=None):
    """Discover the loaded local vision model from Strata (/v1/models), caching it."""
    global _CACHED_VLM_MODEL
    if explicit_model:
        return explicit_model
    if _CACHED_VLM_MODEL:
        return _CACHED_VLM_MODEL
    opener = build_opener(ProxyHandler({}))
    try:
        with opener.open(Request(vlm_url.rstrip('/') + '/v1/models'), timeout=3) as resp:
            data = json.loads(resp.read(200_000))
        models = data.get('data') or []
        if models and models[0].get('id'):
            _CACHED_VLM_MODEL = str(models[0]['id'])
            return _CACHED_VLM_MODEL
    except Exception:
        pass
    return os.environ.get('ROOM_VLM_MODEL', 'qwen3.8-flash-next-iq2_xs')


def _box_iou(a, b):
    ix0, iy0 = max(a[0], b[0]), max(a[1], b[1])
    ix1, iy1 = min(a[2], b[2]), min(a[3], b[3])
    inter = max(0., ix1 - ix0) * max(0., iy1 - iy0)
    if inter <= 0.:
        return 0.
    area_a = max(0., a[2] - a[0]) * max(0., a[3] - a[1])
    area_b = max(0., b[2] - b[0]) * max(0., b[3] - b[1])
    return inter / max(area_a + area_b - inter, 1e-9)


def _snap_small_proposal(box, objects):
    """If Qwen located a tiny floor object that coincides with an existing small proposal, return its id."""
    bw, bh = box[2] - box[0], box[3] - box[1]
    if bw > .12 or bh > .12:
        return None
    best = None
    for obj in objects or ():
        ob = obj.get('box')
        if not ob or len(ob) != 4:
            continue
        ow, oh = ob[2] - ob[0], ob[3] - ob[1]
        if ow > .10 or oh > .10:
            continue
        cx, cy = (ob[0] + ob[2]) / 2, (ob[1] + ob[3]) / 2
        inside = (box[0] - .02 <= cx <= box[2] + .02) and (box[1] - .02 <= cy <= box[3] + .02)
        iou = _box_iou(box, ob)
        if inside or iou >= .25:
            score = iou + (.5 if obj.get('if_on_floor') else 0.)
            if best is None or score > best[0]:
                best = (score, obj['id'])
    return best[1] if best else None


def vlm_find(label, cameras, vlm_url=None, model=None, timeout_s=20, opener=None, confirm=None, retry=None, tiles=None):
    """Find the requested object across the cameras. A candidate the closer looks rule out is never reported;
    the search is repeated once with that candidate named, since the real object may be right beside it.
    With ROOM_VLM_TILES=1, an object not found on the whole frames is looked for once more on enlarged parts of them."""
    deadline = time.monotonic() + timeout_s
    result = _vlm_find_retried(label, cameras, vlm_url, model, timeout_s, opener, confirm, retry)
    if tiles is None:
        tiles = os.environ.get('ROOM_VLM_TILES', '0') == '1'
    remaining_s = deadline - time.monotonic()
    if tiles and not result['found'] and remaining_s >= 3.0:
        try:
            enlarged = _vlm_find_tiles(label, cameras, vlm_url, model, remaining_s, opener, confirm)
        except Exception:
            return result
        if enlarged.get('found'):
            return {**enlarged, 'latency_s': round(enlarged['latency_s'] + result['latency_s'], 2)}
        result = {**result, 'latency_s': round(enlarged['latency_s'] + result['latency_s'], 2), 'enlarged_parts_checked': enlarged['parts']}
    return result


TILE_FRACTION = .6       # a small frame: each enlarged part covers this much of its width and height
TILE_LONG_SIDE = 896     # a large frame: each part is at most this many pixels wide, so the model sees it at full detail
TILE_OVERLAP = .2
TILE_MAX_PARTS = 6        # per camera; the whole second look has to fit well inside the caller's 25 s


def _starts(length, part):
    """Left (or top) edges of evenly spaced parts covering `length`, overlapping by at least TILE_OVERLAP."""
    if part >= length:
        return [0]
    count = max(2, math.ceil((length - part) / (part * (1 - TILE_OVERLAP))) + 1)
    return [round(index * (length - part) / (count - 1)) for index in range(count)]


def _tiles(raw_data_url):
    """Overlapping parts of a frame for a second, closer look: [(data_url, (left, top, right, bottom) px)], frame size.
    A 640x480 frame gives four parts, each enlarged about twice. A 2048x1536 frame gives nine parts of 896x672 at full
    detail, because the model would otherwise see the whole frame shrunk to a fraction of its pixels."""
    from PIL import Image
    image = Image.open(io.BytesIO(base64.b64decode(raw_data_url.split(',', 1)[1]))).convert('RGB')
    width, height = image.size
    w = min(round(width * TILE_FRACTION), TILE_LONG_SIDE)
    h = round(w * height / width)
    lefts, tops = _starts(width, w), _starts(height, h)
    while len(lefts) * len(tops) > TILE_MAX_PARTS and len(tops) > 2:
        tops = tops[1:]              # keep the lower rows: what Go2 can walk to stands on the floor
    parts = []
    for top in tops:
        for left in lefts:
            crop = image.crop((left, top, left + w, top + h))
            scale = min(2., TILE_LONG_SIDE / max(crop.size))
            if scale > 1:
                crop = crop.resize((round(crop.width * scale), round(crop.height * scale)), Image.LANCZOS)
            out = io.BytesIO()
            crop.save(out, 'JPEG', quality=90)
            parts.append(('data:image/jpeg;base64,' + base64.b64encode(out.getvalue()).decode(), (left, top, left + w, top + h)))
    return parts, (width, height)


def _vlm_find_tiles(label, cameras, vlm_url=None, model=None, timeout_s=20, opener=None, confirm=None):
    """A second search for something too small to make out on a whole frame (a mallet across the room is a couple of
    dozen pixels of a 640x480 image). Each camera frame is cut into four enlarged parts and the model is asked about each
    part on its own. Whatever it proposes goes through the same closer looks as a whole-frame candidate before it is
    reported, so this adds candidates and never lowers what counts as found."""
    from concurrent.futures import ThreadPoolExecutor
    query = str(label or '').strip()
    cams = [c for c in cameras if c.get('raw_data_url')][:3]
    checked = [{'camera_id': c['camera_id'], 'camera_name': c.get('camera_name') or c['camera_id'], 'room_id': c.get('room_id')} for c in cams]
    base_url = (vlm_url or os.environ.get('ROOM_VLM_URL', 'http://127.0.0.1:18091')).rstrip('/')
    chosen_model = resolve_vlm_model(base_url, model or os.environ.get('ROOM_VLM_MODEL') or None)
    if confirm is None:
        confirm = os.environ.get('ROOM_VLM_CONFIRM', '1') != '0'
    http = opener or build_opener(ProxyHandler({}))
    schema = {'type': 'object', 'additionalProperties': False, 'required': ['found', 'bbox_1000', 'resting_on'], 'properties': {
        'found': {'type': 'boolean'},
        'bbox_1000': {'anyOf': [{'type': 'array', 'items': {'type': 'integer', 'minimum': 0, 'maximum': 1000}, 'minItems': 4, 'maxItems': 4}, {'type': 'null'}]},
        'resting_on': {'type': 'string', 'enum': list(RESTING)}}}
    prompt = (
        'This is an enlarged part of one fixed room camera image. '
        f'Requested by the user: "{query}". '
        'If that physical object is clearly visible in this part, return found true and bbox_1000 as [xmin, ymin, xmax, ymax] in '
        '0..1000 coordinates of THIS picture, tightly around it (ymax where it rests), and resting_on: "floor" when it stands or lies '
        'directly on the floor, "furniture" when it is on a table, desk, shelf, sofa or another object, "wall" when mounted on a wall '
        'or ceiling, otherwise "unknown". A picture of it on a screen, poster or box does not count. If it is not there, or you are '
        'not sure, return found false and bbox_1000 null.')
    jobs = []
    for index, cam in enumerate(cams):          # all fresh room cameras (up to 3)
        parts, size = _tiles(cam['raw_data_url'])
        jobs += [(index, url, window, size) for url, window in parts]

    t0 = time.monotonic()
    deadline = t0 + timeout_s

    def ask(job):
        remaining = deadline - time.monotonic()
        if remaining <= 1.0:
            return None
        index, url, window, (width, height) = job
        payload = json.dumps({
            'model': chosen_model, 'reasoning_effort': 'none', 'temperature': 0, 'max_tokens': 120,
            'response_format': {'type': 'json_schema', 'json_schema': {'name': 'find_in_part', 'strict': True, 'schema': schema}},
            'messages': [{'role': 'user', 'content': [{'type': 'text', 'text': prompt}, {'type': 'image_url', 'image_url': {'url': url}}]}],
        }).encode()
        try:
            with http.open(Request(base_url + '/v1/chat/completions', data=payload, headers={'Content-Type': 'application/json'}),
                           timeout=remaining) as resp:
                parsed = json.loads((json.loads(resp.read(200_000)).get('choices') or [{}])[0].get('message', {}).get('content') or '')
        except Exception:
            return None
        box = parsed.get('bbox_1000')
        if parsed.get('found') is not True or not isinstance(box, list) or len(box) != 4 or box[2] <= box[0] or box[3] <= box[1]:
            return None
        left, top, right, bottom = window
        full = [round((left + box[0] / 1000 * (right - left)) / width * 1000), round((top + box[1] / 1000 * (bottom - top)) / height * 1000),
                round((left + box[2] / 1000 * (right - left)) / width * 1000), round((top + box[3] / 1000 * (bottom - top)) / height * 1000)]
        return index, full, parsed.get('resting_on')
    with ThreadPoolExecutor(max_workers=4) as pool:
        proposals = [p for p in pool.map(ask, jobs) if p]
    kept = []
    for proposal in proposals:      # the overlap shows the same thing in two parts
        if not any(proposal[0] == other[0] and _box_iou(proposal[1], other[1]) > .3 for other in kept):
            kept.append(proposal)
    rejected = None
    for index, box, resting in kept[:MAX_MATCHES]:
        remaining = deadline - time.monotonic()
        if remaining <= 1.0:
            break
        try:
            found = _check_candidate(query, cams[index], box, resting, 'seen on an enlarged part of the frame', 0., checked,
                                     base_url, chosen_model, remaining, http, confirm)
        except Exception:
            continue
        if found.get('found'):
            return {**found, 'enlarged_part': True, 'parts': len(jobs), 'latency_s': round(time.monotonic() - t0, 2)}
        rejected = rejected or found.get('rejected')
    return {'found': False, 'parts': len(jobs), 'proposals': len(kept), 'rejected': rejected, 'latency_s': round(time.monotonic() - t0, 2)}


def _vlm_find_retried(label, cameras, vlm_url, model, timeout_s, opener, confirm, retry):
    result = _vlm_find(label, cameras, vlm_url, model, timeout_s, opener, confirm)
    if retry is None:
        retry = os.environ.get('ROOM_VLM_RETRY', '1') != '0'
    if retry and not result['found'] and result.get('rejected'):
        try:
            second = _vlm_find(label, cameras, vlm_url, model, timeout_s, opener, confirm, avoid=result['rejected'])
        except Exception:
            return result
        if second['found']:
            return {**second, 'latency_s': round(second['latency_s'] + result['latency_s'], 2), 'retried': True}
        result = {**result, 'latency_s': round(second['latency_s'] + result['latency_s'], 2), 'retried': True}
    return result


def _vlm_find(label, cameras, vlm_url=None, model=None, timeout_s=20, opener=None, confirm=None, avoid=None):
    """Ask the local vision LLM (e.g. qwen3.8-flash-next-iq2_xs on Strata) to inspect all cameras
    and locate the requested object. Returns camera + 2D bounding box + reasoning."""
    query = str(label or '').strip()
    if not query or len(query) > 80:
        raise ValueError('Invalid object label')
    cams = [c for c in cameras if c.get('raw_data_url')][:3]
    checked = [{'camera_id': c['camera_id'], 'camera_name': c.get('camera_name') or c['camera_id'], 'room_id': c.get('room_id')} for c in cams]
    if not cams:
        return {'found': False, 'reason': 'No live room camera frames available', 'model': None, 'latency_s': 0., 'cameras_checked': checked}
    base_url = (vlm_url or os.environ.get('ROOM_VLM_URL', 'http://127.0.0.1:18091')).rstrip('/')
    chosen_model = resolve_vlm_model(base_url, model or os.environ.get('ROOM_VLM_MODEL') or None)
    schema = {
        'type': 'object',
        'additionalProperties': False,
        'required': ['found', 'camera_index', 'bbox_1000', 'resting_on', 'reason'],
        'properties': {
            'found': {'type': 'boolean'},
            'camera_index': {'anyOf': [{'type': 'integer', 'minimum': 0, 'maximum': len(cams) - 1}, {'type': 'null'}]},
            'bbox_1000': {
                'anyOf': [
                    {'type': 'array', 'items': {'type': 'integer', 'minimum': 0, 'maximum': 1000}, 'minItems': 4, 'maxItems': 4},
                    {'type': 'null'},
                ]
            },
            'resting_on': {'type': 'string', 'enum': list(RESTING)},
            'reason': {'type': 'string'},
        },
    }
    desc = '\n'.join(f"- camera_index {i}: {c.get('camera_name') or c['camera_id']} (room {c.get('room_id')})" for i, c in enumerate(cams))
    prompt = (
        f'You are inspecting {len(cams)} live fixed room cameras (in order: image 1 = camera_index 0, etc.):\n{desc}\n'
        f'Target object requested by the user: "{query}".\n'
        'Inspect EVERY camera image carefully. If the requested physical object is visible in one of the cameras, set found=true, '
        'pick the clearest camera_index, and return bbox_1000 as [xmin, ymin, xmax, ymax] in 0..1000 normalized image coordinates '
        'tightly around the object (with ymax touching where the object rests on the floor when it is on the floor). '
        'If multiple similar items exist and one is resting on the open floor (e.g. a green apple on the floor vs a green can on a table), '
        'prefer the one that genuinely matches the requested object on the floor. '
        'A small object can be only a few pixels wide; report a small candidate whose colour and shape fit, it will be checked up close. '
        'Set resting_on to "floor" when the object stands or lies directly on the floor, "furniture" when it is on a table, desk, '
        'shelf, sofa or another object, "wall" when it is mounted on a wall or ceiling, otherwise "unknown". '
        'If the requested object is not visible in any camera, set found=false, camera_index=null, bbox_1000=null and briefly explain why.'
    )
    if avoid:
        index = next((i for i, c in enumerate(cams) if c['camera_id'] == avoid['camera_id']), None)
        if index is not None:
            prompt += (f" The thing at bbox_1000 {avoid['bbox_1000']} in camera_index {index} has already been checked up close and is "
                       f"not the requested object (it looks like: {avoid.get('what_is_there') or 'something else'}). Do not report it. "
                       'Look again in every camera, including on tables and desks, for a different object that is the requested one.')
    content = [{'type': 'text', 'text': prompt}]
    for c in cams:
        content.append({'type': 'image_url', 'image_url': {'url': c['raw_data_url']}})
    payload = json.dumps({
        'model': chosen_model,
        'reasoning_effort': 'none',
        'temperature': 0,
        'max_tokens': 220,
        'response_format': {'type': 'json_schema', 'json_schema': {'name': 'find_object', 'strict': True, 'schema': schema}},
        'messages': [{'role': 'user', 'content': content}],
    }).encode()
    req = Request(base_url + '/v1/chat/completions', data=payload, headers={'Content-Type': 'application/json'})
    http = opener or build_opener(ProxyHandler({}))
    t0 = time.monotonic()
    with http.open(req, timeout=timeout_s) as resp:
        reply = json.loads(resp.read(500_000))
    dt = round(time.monotonic() - t0, 2)
    raw_text = (reply.get('choices') or [{}])[0].get('message', {}).get('content') or ''
    parsed = json.loads(raw_text)
    if not parsed.get('found') or parsed.get('camera_index') is None or not parsed.get('bbox_1000'):
        return {'found': False, 'model': chosen_model, 'latency_s': dt, 'cameras_checked': checked,
                'reason': str(parsed.get('reason') or f'Not visible in any of the {len(cams)} cameras')}
    idx = int(parsed['camera_index'])
    if not (0 <= idx < len(cams)):
        return {'found': False, 'model': chosen_model, 'latency_s': dt, 'cameras_checked': checked, 'reason': 'Model returned invalid camera index'}
    return _check_candidate(query, cams[idx], parsed['bbox_1000'], parsed.get('resting_on'), str(parsed.get('reason') or ''), dt,
                            checked, base_url, chosen_model, timeout_s, http, confirm)


def _check_candidate(query, cam, bbox_1000, first_resting, first_reason, dt, checked, base_url, chosen_model, timeout_s, http, confirm):
    """Closer looks at one whole-frame candidate. Returns it as found, or as not found with what it turned out to be."""
    parsed = {'resting_on': first_resting, 'reason': first_reason}
    x0, y0, x1, y1 = [int(v) for v in bbox_1000]
    if x1 <= x0 or y1 <= y0:
        return {'found': False, 'model': chosen_model, 'latency_s': dt, 'cameras_checked': checked, 'reason': 'Model returned an empty bounding box'}
    # Keep ymax slightly inside the bottom pixel border so floor contact projection succeeds for near foreground objects.
    box = [max(0., min(1., x0 / 1000.)), max(0., min(1., y0 / 1000.)),
           max(0., min(1., x1 / 1000.)), max(0., min(.992, y1 / 1000.))]
    if box[3] <= box[1]:
        box[1] = max(0., box[3] - .02)
    resting = parsed.get('resting_on') if parsed.get('resting_on') in RESTING else 'unknown'
    contact_visible = None
    if confirm is None:
        confirm = os.environ.get('ROOM_VLM_CONFIRM', '1') != '0'
    if confirm:
        # A second, enlarged look at only that part of the frame. One pass over three whole frames names
        # look-alikes (a red basket as "red backpack") and draws a small object's box on its neighbour.
        try:
            look = vlm_closer_look(query, cam['raw_data_url'], box, base_url, chosen_model, timeout_s=min(timeout_s, 10), opener=http)
        except Exception:
            look = None
        if look is None:
            return {'found': False, 'model': chosen_model, 'latency_s': dt, 'cameras_checked': checked, 'confirmed': False,
                    'reason': f'A possible {query} could not be checked on a closer look, so it is not reported'}
        dt = round(dt + look['latency_s'], 2)
        if not look['present']:
            return {'found': False, 'model': chosen_model, 'latency_s': dt, 'cameras_checked': checked, 'confirmed': False,
                    'rejected': {'camera_id': cam['camera_id'], 'camera_name': cam.get('camera_name') or cam['camera_id'],
                                 'bbox_1000': [x0, y0, x1, y1], 'what_is_there': look['what_is_there']},
                    'reason': f"No {query} confirmed. On a closer look the nearest candidate area shows: {look['what_is_there'] or 'something else'}"}
        # If either look says it is not on the floor, believe that: a wide honest pin beats a tight wrong one.
        if resting not in ('furniture', 'wall') or look['resting_on'] in ('furniture', 'wall'):
            resting = look['resting_on']
        contact_visible = look['floor_contact_visible'] and resting == 'floor'
        if look['box'] and max(box[2]-box[0], box[3]-box[1]) <= SMALL_BOX:
            # The whole-frame box of a small object is often a few pixels off; the enlarged one is tighter.
            box = look['box']
            x0, y0, x1, y1 = [round(v*1000) for v in box]
        if max(box[2]-box[0], box[3]-box[1]) <= SMALL_BOX:
            # The enlarged region can hold the requested object and a look-alike (a green can and a green apple
            # 30 cm apart) with the box drawn on the wrong one. Name the thing in the final box on its own.
            try:
                close = vlm_name_centre(query, cam['raw_data_url'], box, base_url, chosen_model, timeout_s=min(timeout_s, 10), opener=http)
            except Exception:
                close = None
            if close is None:
                return {'found': False, 'model': chosen_model, 'latency_s': dt, 'cameras_checked': checked, 'confirmed': False,
                        'reason': f'A possible {query} could not be checked on a closer look, so it is not reported'}
            dt = round(dt + close['latency_s'], 2)
            if not close['is_match']:
                return {'found': False, 'model': chosen_model, 'latency_s': dt, 'cameras_checked': checked, 'confirmed': False,
                        'rejected': {'camera_id': cam['camera_id'], 'camera_name': cam.get('camera_name') or cam['camera_id'],
                                     'bbox_1000': [x0, y0, x1, y1], 'what_is_there': close['centre_object']},
                        'reason': f"No {query} confirmed. Up close the nearest candidate looks like: {close['centre_object'] or 'something else'}"}
            if close['resting_on'] in ('furniture', 'wall') and resting == 'floor':
                # Any look that sees a table top under it wins: a wide honest pin beats a tight wrong one.
                resting, contact_visible = close['resting_on'], False
    snapped = _snap_small_proposal(box, cam.get('objects'))
    return {
        'found': True,
        'model': chosen_model,
        'latency_s': dt,
        'cameras_checked': checked,
        'camera_id': cam['camera_id'],
        'camera_name': cam.get('camera_name') or cam['camera_id'],
        'room_id': cam['room_id'],
        'frame_id': cam['frame_id'],
        'bbox_1000': [x0, y0, x1, y1],
        'box': box,
        'proposal_id': snapped or 'vlm',
        'snapped_proposal_id': snapped,
        'confirmed': bool(confirm),
        'resting_on': resting,
        'floor_contact_visible': contact_visible,
        # After a closer look the whole-frame sentence can be wrong about where the object rests; do not repeat it.
        'reason': (f"Confirmed on a closer look ({look['what_is_there']})" if confirm else str(parsed.get('reason') or '')),
    }


RESTING = ('floor', 'furniture', 'wall', 'unknown')
MAX_MATCHES = 4


def vlm_find_all(label, cameras, vlm_url=None, model=None, timeout_s=20, opener=None, confirm=None, retry=None):
    """Every distinct instance of the requested object the cameras show, each checked up close.

    Returns {'matches': [found results, as vlm_find returns them], ...}. The same object seen by two cameras is two
    matches here; the caller, which knows where they are on the map, merges them. When this pass confirms nothing it
    falls back to the single-object search, so one object is found as reliably as before.
    """
    query = str(label or '').strip()
    if not query or len(query) > 80:
        raise ValueError('Invalid object label')
    cams = [c for c in cameras if c.get('raw_data_url')][:3]
    checked = [{'camera_id': c['camera_id'], 'camera_name': c.get('camera_name') or c['camera_id'], 'room_id': c.get('room_id')} for c in cams]
    if not cams:
        return {'matches': [], 'found': False, 'reason': 'No live room camera frames available', 'model': None, 'latency_s': 0., 'cameras_checked': checked}
    base_url = (vlm_url or os.environ.get('ROOM_VLM_URL', 'http://127.0.0.1:18091')).rstrip('/')
    chosen_model = resolve_vlm_model(base_url, model or os.environ.get('ROOM_VLM_MODEL') or None)
    if confirm is None:
        confirm = os.environ.get('ROOM_VLM_CONFIRM', '1') != '0'
    http = opener or build_opener(ProxyHandler({}))
    schema = {'type': 'object', 'additionalProperties': False, 'required': ['matches', 'reason'], 'properties': {
        'matches': {'type': 'array', 'maxItems': MAX_MATCHES, 'items': {
            'type': 'object', 'additionalProperties': False, 'required': ['camera_index', 'bbox_1000', 'resting_on'], 'properties': {
                'camera_index': {'type': 'integer', 'minimum': 0, 'maximum': len(cams) - 1},
                'bbox_1000': {'type': 'array', 'items': {'type': 'integer', 'minimum': 0, 'maximum': 1000}, 'minItems': 4, 'maxItems': 4},
                'resting_on': {'type': 'string', 'enum': list(RESTING)}}}},
        'reason': {'type': 'string'}}}
    desc = '\n'.join(f"- camera_index {i}: {c.get('camera_name') or c['camera_id']} (room {c.get('room_id')})" for i, c in enumerate(cams))
    prompt = (
        f'You are inspecting {len(cams)} live fixed room cameras (in order: image 1 = camera_index 0, etc.):\n{desc}\n'
        f'Requested by the user: "{query}".\n'
        f'Inspect EVERY camera image carefully and list every separate instance of the requested physical object that is clearly '
        f'visible, clearest first, at most {MAX_MATCHES}. One entry per object per camera: camera_index and bbox_1000 as '
        '[xmin, ymin, xmax, ymax] in 0..1000 normalized image coordinates tightly around that one object (ymax where it rests). '
        'Two different chairs are two entries; do not list the same object twice in one camera, and do not list parts of an object. '
        'A small object can be only a few pixels wide; list a small candidate whose colour and shape fit, it will be checked up close. '
        'resting_on is "floor" when the object stands or lies directly on the floor, "furniture" when it is on a table, desk, shelf, '
        'sofa or another object, "wall" when it is mounted on a wall or ceiling, otherwise "unknown". '
        'If the requested object is not visible in any camera, return an empty matches list and briefly say why in reason.'
    )
    payload = json.dumps({
        'model': chosen_model, 'reasoning_effort': 'none', 'temperature': 0, 'max_tokens': 400,
        'response_format': {'type': 'json_schema', 'json_schema': {'name': 'find_objects', 'strict': True, 'schema': schema}},
        'messages': [{'role': 'user', 'content': [{'type': 'text', 'text': prompt},
                                                  *({'type': 'image_url', 'image_url': {'url': c['raw_data_url']}} for c in cams)]}],
    }).encode()
    t0 = time.monotonic()
    listed = []
    try:
        with http.open(Request(base_url + '/v1/chat/completions', data=payload, headers={'Content-Type': 'application/json'}),
                       timeout=timeout_s) as resp:
            reply = json.loads(resp.read(500_000))
        parsed = json.loads((reply.get('choices') or [{}])[0].get('message', {}).get('content') or '')
        for match in (parsed.get('matches') or [])[:MAX_MATCHES]:
            box = match.get('bbox_1000') or []
            index = match.get('camera_index')
            if (isinstance(index, int) and 0 <= index < len(cams) and len(box) == 4 and box[2] > box[0] and box[3] > box[1]
                    and not any(index == other[0] and _box_iou(box, other[1]) > .5 for other in listed)):
                listed.append((index, box, match.get('resting_on')))
    except Exception:
        listed = []                      # the single-object search below still runs
    first_s = round(time.monotonic() - t0, 2)

    def check(entry):
        try:
            return _check_candidate(query, cams[entry[0]], entry[1], entry[2], '', 0., checked, base_url, chosen_model, timeout_s, http, confirm)
        except Exception:
            return {'found': False}
    if len(listed) > 1:
        from concurrent.futures import ThreadPoolExecutor
        with ThreadPoolExecutor(max_workers=2) as pool:
            results = list(pool.map(check, listed))
    else:
        results = [check(entry) for entry in listed]
    matches = []
    for found in (r for r in results if r.get('found')):
        # The same small thing listed twice in one camera (boxes a few pixels apart) is one match.
        if not any(found['camera_id'] == m['camera_id'] and (_box_iou(found['box'], m['box']) > .3 or
                   found['proposal_id'] != 'vlm' and found['proposal_id'] == m['proposal_id']) for m in matches):
            matches.append(found)
    took = round(time.monotonic() - t0, 2)
    if len(matches) < 2:
        # Nothing or one thing confirmed: the single-object search, with its retry, decides.
        try:
            single = vlm_find(label, cameras, vlm_url=vlm_url, model=model, timeout_s=timeout_s, opener=opener, confirm=confirm, retry=retry)
        except Exception:
            if not matches:
                raise
            single = {'found': False, 'latency_s': 0.}
        if single.get('found') and not any(m['camera_id'] == single['camera_id'] and (_box_iou(m['box'], single['box']) > .3 or
                single['proposal_id'] != 'vlm' and single['proposal_id'] == m['proposal_id']) for m in matches):
            matches.append(single)
        elif not matches:
            return {**single, 'matches': [], 'latency_s': round(single['latency_s'] + took, 2)}
        took = round(took + single['latency_s'], 2)
    return {'matches': matches, 'found': True, 'model': chosen_model, 'latency_s': took, 'cameras_checked': checked,
            'first_pass_s': first_s, 'rejected': next((r['rejected'] for r in results if r.get('rejected')), None)}


SMALL_BOX = .15          # boxes up to this fraction of the frame are replaced by the enlarged look's box


def closer_images(raw_data_url, box):
    """The frame with the enlarged region outlined, the enlarged region, and that region as fractions of the frame."""
    from PIL import Image, ImageDraw
    image = Image.open(io.BytesIO(base64.b64decode(raw_data_url.split(',', 1)[1]))).convert('RGB')
    width, height = image.size
    left, top, right, bottom = box[0]*width, box[1]*height, box[2]*width, box[3]*height
    half = max((right-left)*.75, (bottom-top)*.75, 80)
    cx, cy = (left+right)/2, (top+bottom)/2
    window = (int(max(0, cx-half)), int(max(0, cy-half)), int(min(width, cx+half)), int(min(height, cy+half)))
    crop = image.crop(window)
    scale = min(6., 448/max(crop.size))
    if scale > 1:
        crop = crop.resize((round(crop.width*scale), round(crop.height*scale)), Image.LANCZOS)
    marked = image.copy()
    ImageDraw.Draw(marked).rectangle(window, outline=(255, 0, 255), width=2)

    def url(picture):
        out = io.BytesIO()
        picture.save(out, 'JPEG', quality=90)
        return 'data:image/jpeg;base64,' + base64.b64encode(out.getvalue()).decode()
    return url(marked), url(crop), [window[0]/width, window[1]/height, window[2]/width, window[3]/height]


def vlm_name_centre(label, raw_data_url, box, base_url, model, timeout_s=10, opener=None):
    """Third look, small objects only: a tight enlargement of the final box. What is the thing in the middle?"""
    from PIL import Image
    image = Image.open(io.BytesIO(base64.b64decode(raw_data_url.split(',', 1)[1]))).convert('RGB')
    width, height = image.size
    left, top, right, bottom = box[0]*width, box[1]*height, box[2]*width, box[3]*height
    half = max((right-left)*1.5, (bottom-top)*1.5, 28)
    cx, cy = (left+right)/2, (top+bottom)/2
    crop = image.crop((int(max(0, cx-half)), int(max(0, cy-half)), int(min(width, cx+half)), int(min(height, cy+half))))
    scale = min(8., 448/max(crop.size))
    crop = crop.resize((round(crop.width*scale), round(crop.height*scale)), Image.LANCZOS)
    out = io.BytesIO()
    crop.save(out, 'JPEG', quality=90)
    schema = {'type': 'object', 'additionalProperties': False, 'required': ['centre_object', 'is_match', 'surface_under', 'resting_on'],
              'properties': {'centre_object': {'type': 'string'}, 'is_match': {'type': 'boolean'},
                             'surface_under': {'type': 'string'}, 'resting_on': {'type': 'string', 'enum': list(RESTING)}}}
    prompt = (
        'This is a strongly enlarged, blurry close-up from a fixed room camera. First write centre_object: the single thing '
        'in the middle of the picture, with its colour and shape (for example "round green ball-like object", "tall dark green '
        'cylinder with a pale cap", "pale box"), as if nobody had asked for anything. '
        f'Someone asked for: "{label}". Set is_match=true only if the thing in the middle has the shape and colour of the '
        'requested object: a can or bottle is an upright cylinder, taller than wide; an apple, orange or ball is round. '
        'At this size a round fruit and a ball of the same colour cannot be told apart, so either matches a request for the '
        'other. A different kind of object of the same colour is not a match, and neither is the right shape in a different '
        'colour from the one asked for. '
        'Then write surface_under: the colour and kind of the surface the thing stands on, right at its base (for example '
        '"brown wooden floor boards", "pale smooth table top", "grey sofa cushion"). resting_on is "floor" only if that surface '
        'is the room floor, "furniture" if it is a table top, desk, shelf, seat or another object, "wall" if it hangs on a wall, '
        'otherwise "unknown".'
    )
    payload = json.dumps({
        'model': model, 'reasoning_effort': 'none', 'temperature': 0, 'max_tokens': 140,
        'response_format': {'type': 'json_schema', 'json_schema': {'name': 'name_centre', 'strict': True, 'schema': schema}},
        'messages': [{'role': 'user', 'content': [{'type': 'text', 'text': prompt},
                                                  {'type': 'image_url', 'image_url': {'url': 'data:image/jpeg;base64,' + base64.b64encode(out.getvalue()).decode()}}]}],
    }).encode()
    http = opener or build_opener(ProxyHandler({}))
    t0 = time.monotonic()
    with http.open(Request(base_url + '/v1/chat/completions', data=payload, headers={'Content-Type': 'application/json'}),
                   timeout=timeout_s) as resp:
        reply = json.loads(resp.read(200_000))
    parsed = json.loads((reply.get('choices') or [{}])[0].get('message', {}).get('content') or '')
    if not isinstance(parsed.get('is_match'), bool):
        raise ValueError('Invalid close-up')
    return {'is_match': parsed['is_match'], 'centre_object': str(parsed.get('centre_object') or '')[:120],
            'surface_under': str(parsed.get('surface_under') or '')[:80],
            'resting_on': parsed.get('resting_on') if parsed.get('resting_on') in RESTING else 'unknown',
            'latency_s': round(time.monotonic() - t0, 2)}


def vlm_closer_look(label, raw_data_url, box, base_url, model, timeout_s=10, opener=None):
    """Second look at an enlarged part of the frame: is the requested object really there, where, and on what?"""
    marked, crop, window = closer_images(raw_data_url, box)
    schema = {'type': 'object', 'additionalProperties': False,
              'required': ['what_is_there', 'present', 'bbox_1000', 'directly_under', 'resting_on', 'floor_contact_visible'],
              'properties': {'what_is_there': {'type': 'string'}, 'present': {'type': 'boolean'},
                             'bbox_1000': {'anyOf': [{'type': 'array', 'items': {'type': 'integer', 'minimum': 0, 'maximum': 1000},
                                                      'minItems': 4, 'maxItems': 4}, {'type': 'null'}]},
                             'directly_under': {'type': 'string'},
                             'resting_on': {'type': 'string', 'enum': list(RESTING)},
                             'floor_contact_visible': {'type': 'boolean'}}}
    prompt = (
        'Image 1 is a fixed room camera view. The magenta rectangle marks the region that is enlarged in image 2. '
        f'Someone asked for: "{label}".\n'
        'First write what_is_there: the main things you can actually see in image 2, in a few words, as if nobody had asked '
        'for anything. Then set present=true only if the requested kind of object is in image 2, with the requested colour '
        'or description if one was given. A different object with a similar colour or shape does not count. A candidate '
        'that is only a few pixels cannot be named with certainty: for such a candidate present=true when its colour, shape '
        'and size are what the requested object would look like from this distance and nothing contradicts it (a small round '
        'green or red blob on the floor is consistent with "apple"; it is not consistent with "orange").\n'
        'If present, bbox_1000 is [xmin, ymin, xmax, ymax] in 0..1000 coordinates of image 2, tightly around that object, '
        'with ymax where it touches what it rests on; otherwise null.\n'
        'directly_under: name the surface immediately underneath the object in image 1, for example "wooden floor", '
        '"coffee table top", "desk", "shelf", "TV stand", "sofa seat". An object standing among other things on a table top '
        'is on that table even when floor is visible around the table.\n'
        'resting_on: "floor" only if directly_under is the floor itself; "furniture" if it is a table, desk, shelf, stand, sofa '
        'or another object; "wall" if it is mounted on a wall or ceiling; otherwise "unknown".\n'
        'floor_contact_visible: true only if the place where the object touches the floor can be seen in image 2.'
    )
    payload = json.dumps({
        'model': model, 'reasoning_effort': 'none', 'temperature': 0, 'max_tokens': 200,
        'response_format': {'type': 'json_schema', 'json_schema': {'name': 'closer_look', 'strict': True, 'schema': schema}},
        'messages': [{'role': 'user', 'content': [{'type': 'text', 'text': prompt},
                                                  {'type': 'image_url', 'image_url': {'url': marked}},
                                                  {'type': 'image_url', 'image_url': {'url': crop}}]}],
    }).encode()
    http = opener or build_opener(ProxyHandler({}))
    t0 = time.monotonic()
    with http.open(Request(base_url + '/v1/chat/completions', data=payload, headers={'Content-Type': 'application/json'}),
                   timeout=timeout_s) as resp:
        reply = json.loads(resp.read(200_000))
    parsed = json.loads((reply.get('choices') or [{}])[0].get('message', {}).get('content') or '')
    if not isinstance(parsed.get('present'), bool):
        raise ValueError('Invalid closer look')
    refined = None
    inner = parsed.get('bbox_1000')
    if parsed['present'] and isinstance(inner, list) and len(inner) == 4 and inner[2] > inner[0] and inner[3] > inner[1]:
        w, h = window[2]-window[0], window[3]-window[1]
        refined = [window[0]+w*inner[0]/1000, window[1]+h*inner[1]/1000, window[0]+w*inner[2]/1000,
                   min(.992, window[1]+h*inner[3]/1000)]
        if refined[3] <= refined[1]:
            refined = None
    return {'present': parsed['present'], 'what_is_there': str(parsed.get('what_is_there') or '')[:160], 'box': refined,
            'directly_under': str(parsed.get('directly_under') or '')[:80],
            'resting_on': parsed.get('resting_on') if parsed.get('resting_on') in RESTING else 'unknown',
            'floor_contact_visible': parsed.get('floor_contact_visible') is True,
            'latency_s': round(time.monotonic() - t0, 2)}


def vlm_recheck(label, camera, bbox_1000, resting_on=None, vlm_url=None, model=None, timeout_s=10, opener=None):
    """Look again, on a current frame, at the exact place a candidate was offered. Found, or not found; never another object."""
    base_url = (vlm_url or os.environ.get('ROOM_VLM_URL', 'http://127.0.0.1:18091')).rstrip('/')
    chosen_model = resolve_vlm_model(base_url, model or os.environ.get('ROOM_VLM_MODEL') or None)
    checked = [{'camera_id': camera['camera_id'], 'camera_name': camera.get('camera_name') or camera['camera_id'], 'room_id': camera.get('room_id')}]
    return _check_candidate(str(label).strip(), camera, bbox_1000, resting_on, '', 0., checked, base_url, chosen_model, timeout_s,
                            opener or build_opener(ProxyHandler({})), True)


def in_frame(box):
    """Plain words for where a box is in its camera picture, so a person can say "the left one"."""
    x, y = (box[0]+box[2])/2, (box[1]+box[3])/2
    return ('left' if x < .36 else 'right' if x > .64 else 'middle') + ' of the picture, ' + ('far side' if y < .45 else 'near side')


RESTING_WORDS = {'floor': 'on the floor', 'furniture': 'on furniture (a table, desk, shelf or seat), not on the floor',
                 'wall': 'mounted on a wall, not on the floor', 'unknown': 'on something the camera view does not make clear'}


def where_summary(label, result, now):
    """One plain sentence a chat answer can repeat as is. Built only from what was measured; nothing is guessed."""
    checked = ', '.join(c['camera_name'] for c in result.get('cameras_checked') or []) or 'no cameras'
    missing = result.get('cameras_unavailable') or []
    gap = (' Not checked (no current frame): ' + ', '.join(c['camera_name'] for c in missing) + '.') if missing else ''
    status = result['status']
    if status == 'ambiguous':
        lines = []
        for c in result['candidates']:
            also = (', also seen by ' + ' and '.join(c['also_seen_by'])) if c.get('also_seen_by') else ''
            lines.append(f"{c['n']}) {c.get('room_name') or c.get('room_id')}, camera {c['camera_name']}, {c['in_frame']}, "
                         f"{RESTING_WORDS.get(c.get('resting_on'), RESTING_WORDS['unknown']).split(' (')[0].split(',')[0]}{also}")
        return (f"{len(lines)} different things match \"{label}\"; none was chosen. Ask which one: " + '; '.join(lines) + f'.{gap}')
    if status == 'not_seen':
        rejected = result.get('rejected')
        near = f" The nearest candidate, in {rejected['camera_name']}, was looked at more closely and is not one." if rejected else ''
        return (f'Not seen: no {label} is visible right now in the cameras checked ({checked}).{near}{gap} '
                'This does not prove it is absent from places the cameras cannot see.')
    room = result.get('room_name') or result.get('room_id') or 'an unnamed room'
    resting = RESTING_WORDS.get(result.get('resting_on'), RESTING_WORDS['unknown'])
    seen = f"Seen by camera {result.get('camera_name')} in {room}, {resting}"
    if status == 'seen_not_placed':
        return f"{label}: {seen}, but it could not be placed on the map ({result.get('reason')}). No map position.{gap}"
    pin = result['object']
    age = max(0., now-pin.get('last_seen', now))
    when = f'{age:.0f} s ago' if age < 120 else f'{age/60:.0f} min ago'
    if pin.get('location_status') == 'last_known':
        seen = f"Last known position, from camera {result.get('camera_name')} in {room}, {resting}"
    position = pin.get('map_position') or {}
    loose = '' if result.get('resting_on') in ('floor', None) else ' The position is approximate because the object is not on the floor.'
    placed = (f" Map position x {position['x_m']:.2f} m, y {position['y_m']:.2f} m, within about {pin['uncertainty_m']:.1f} m.{loose}"
              if 'x_m' in position else '')
    return (f"{label}: {seen}, {when}.{placed}"
            + (f" The same object is also seen by camera {' and '.join(result['also_seen_by'])}." if result.get('also_seen_by') else '')
            + (f" {result['other_matches']} other thing(s) in view also match; this is the clearest." if result.get('other_matches') else '')
            + f" Identity checked twice by the vision model, not by a person.{gap}")
