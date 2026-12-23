"""Offline wall-camera experiments on the Go2/G1 imported room representation."""
import hashlib
import json
import math
from pathlib import Path
import time
import xml.etree.ElementTree as ET
from collections import deque
from concurrent.futures import Future, ProcessPoolExecutor
import multiprocessing

import cv2
import numpy as np
import camera_localization
import camera_multiview
import camera_refined

ALGORITHMS = dict(baseline=camera_localization, multiview=camera_multiview, refined=camera_refined)

from camera_localization import intrinsics, landmarks, localize


from camera_config import validate


def look_at(position, target):
    forward = np.asarray(target) - position
    forward /= np.linalg.norm(forward)
    right = np.cross(forward, [0., 0., 1.])
    right /= np.linalg.norm(right)
    down = np.cross(forward, right)
    T = np.eye(4)
    T[:3, :3] = np.column_stack((right, down, forward))
    T[:3, 3] = position
    return T


def placements(room, seed, count, mode):
    """Use actual oriented wall boxes; corners are near wall ends, not room AABB."""
    from site_project import contains, gap, rotate
    rng = np.random.default_rng(seed)
    walls = [b for b in room['boxes'] if b['category'] == 'Wall']
    if not walls:
        raise ValueError('No Wall surfaces in imported room')
    result = []
    for _ in range(count * 100):
        b = walls[int(rng.integers(len(walls)))]
        axis = int(b['size'][1] > b['size'][0])
        along = rng.uniform(-.85, .85) if mode == 'wall' else rng.choice([-.9, .9])
        uv = [0., 0.]
        uv[axis] = along * b['size'][axis]
        uv[1-axis] = rng.choice([-1, 1]) * (b['size'][1-axis] + .12)
        dx, dy = rotate(*uv, b['a'])
        x, y = b['x'] + dx, b['y'] + dy
        if not any(contains(t, x, y) for t in room['floors']):
            continue
        zlo, zhi = max(.8, b['z']-b['size'][2]+.2), min(2.6, b['z']+b['size'][2]-.15)
        if zhi <= zlo:
            continue
        z = rng.uniform(zlo, zhi)
        if any(gap(other, x, y) < .05 and abs(z-other['z']) < other['size'][2]+.05 for other in room['boxes']):
            continue
        cell = room['cells'][int(rng.integers(len(room['cells'])))]
        target = [cell[0]*room['step'], cell[1]*room['step'], rng.uniform(.5, 1.2)]
        if np.linalg.norm(np.array(target[:2])-[x, y]) < .5:
            continue
        result.append(look_at(np.array([x, y, z]), target))
        if len(result) == count:
            return result
    raise ValueError('Cannot sample enough valid wall mounts')


def rotate_mount(T, yaw_deg=0., pitch_deg=0., roll_deg=0.):
    """Yaw around world Z, then pitch around camera right, roll around optical Z.

    Offsets apply to the seeded room-facing orientation without changing its
    location. Positive pitch looks upward. No reroll for views facing a wall.
    """
    yaw = cv2.Rodrigues(np.array([0., 0., math.radians(yaw_deg)]))[0]
    pitch = cv2.Rodrigues(np.array([math.radians(pitch_deg), 0., 0.]))[0]
    roll = cv2.Rodrigues(np.array([0., 0., math.radians(roll_deg)]))[0]
    result = T.copy()
    result[:3, :3] = yaw @ T[:3, :3] @ pitch @ roll
    return result


class RoomRenderer:
    """Also accepts an existing MuJoCo robot model/data for colocated cameras.

    Render only on the owning render thread while physics is held. This offline
    runner uses its own room-only model and never connects to robot control.
    """
    def __init__(self, room, width=640, height=480, model=None, data=None):
        import mujoco
        self.mj, self.width, self.height = mujoco, width, height
        if model is None:
            root = ET.Element('mujoco')
            visual = ET.SubElement(root, 'visual')
            ET.SubElement(visual, 'global', offwidth=str(width), offheight=str(height))
            world = ET.SubElement(root, 'worldbody')
            ET.SubElement(world, 'light', pos='0 0 5', dir='0 0 -1', directional='true')
            ET.SubElement(world, 'geom', type='plane', size='30 30 .1', rgba='.4 .4 .4 1')
            for b in room['boxes']:
                ET.SubElement(world, 'geom', type='box', size=' '.join(map(str, b['size'])),
                    pos=f"{b['x']} {b['y']} {b['z']}", euler=f"0 0 {math.degrees(b['a'])}", rgba='.7 .7 .7 1')
            model = mujoco.MjModel.from_xml_string(ET.tostring(root, encoding='unicode'))
        self.model = model
        self.data = data if data is not None else mujoco.MjData(model)
        mujoco.mj_forward(model, self.data)
        self.renderer = mujoco.Renderer(model, height=height, width=width)

    def render(self, T, K):
        camera = self.mj.MjvCamera()
        camera.type = self.mj.mjtCamera.mjCAMERA_FREE
        forward = T[:3, 2]
        camera.lookat[:] = T[:3, 3] + forward
        camera.distance = 1.
        camera.azimuth = math.degrees(math.atan2(forward[1], forward[0]))
        camera.elevation = math.degrees(math.asin(forward[2]))
        old = self.model.vis.global_.fovy
        self.model.vis.global_.fovy = math.degrees(2*math.atan(self.height/(2*K[1, 1])))
        try:
            self.renderer.update_scene(self.data, camera=camera)
            # MjvCamera free-view angles cannot express roll. Supply the complete
            # optical basis to both GL eyes after update_scene, before rendering.
            for eye in self.renderer.scene.camera:
                eye.pos[:] = T[:3, 3]
                eye.forward[:] = T[:3, 2]
                eye.up[:] = -T[:3, 1]
            image = self.renderer.render().copy()
            self.renderer.enable_depth_rendering()
            depth = self.renderer.render().copy()
        finally:
            self.renderer.disable_depth_rendering()
            self.model.vis.global_.fovy = old
        return dict(image=cv2.cvtColor(image, cv2.COLOR_RGB2GRAY), depth=depth, K=K, camera_to_world=T)

    def close(self):
        self.renderer.close()


def load_reference(path, revision):
    manifest = json.loads(path.read_text())
    if manifest.get('schema') != 'wendy.camera-reference.v1' or manifest.get('room_revision') != revision or manifest.get('depth_convention') != 'optical_z_m' or manifest.get('pose_convention') != 'opencv_camera_to_world':
        raise ValueError('Reference requires matching metric room revision and explicit depth/pose conventions')
    if manifest.get('renderer') != 'gaussian' or not manifest.get('source_sha256'):
        raise ValueError('Gaussian reference needs renderer and source_sha256 provenance')
    views = []
    for row in manifest['views']:
        image = cv2.imread(str(path.parent / row['image']), cv2.IMREAD_GRAYSCALE)
        if image is None:
            raise ValueError('Reference image missing')
        views.append(dict(image=image, depth=np.load(path.parent / row['depth'], allow_pickle=False),
            K=np.asarray(row['K'], dtype=float), camera_to_world=np.asarray(row['camera_to_world'], dtype=float)))
    return views


def _initialize_estimator(reference):
    global _worker_reference
    _worker_reference = reference
    cv2.setNumThreads(1)


def _estimate(reference_key, image, known_K, fov_range):
    """Worker boundary contains no query truth, seed or true unknown FoV."""
    started = time.monotonic()
    algorithm = ALGORITHMS[reference_key[2]]
    result = algorithm.localize(image, _worker_reference[reference_key], known_K, fov_range)
    result['estimation_wall_s'] = time.monotonic()-started
    result['query_pixels_sha256'] = hashlib.sha256(image.tobytes()).hexdigest()
    return result


def run_cases(cases, room_path, output, gaussian_reference=None, workers=1):
    if type(workers) is not int or not 1 <= workers <= 16:
        raise ValueError('Camera workers must be between 1 and 16')
    room = json.loads(room_path.read_text())
    output.mkdir(parents=True, exist_ok=False)
    width, height = 640, 480
    renderer = RoomRenderer(room, width, height)
    old_threads = cv2.getNumThreads()
    cv2.setNumThreads(1)
    reference = {}
    reference_hashes = {}
    pool = None
    try:
        # Reference views are fixed independently of query seeds and FoV priors.
        reference_views = {}
        for kind, coverage in sorted({(c['options']['reference'], c['options']['reference_coverage']) for c in cases}):
            if kind == 'gaussian':
                if gaussian_reference is None:
                    raise ValueError('Gaussian cases require --camera-reference')
                views = load_reference(gaussian_reference, room['revision'])
            else:
                poses = placements(room, 18471, 48, 'wall')
                offsets = [(0, 0)] if coverage == 'baseline' else [(yaw, pitch) for yaw in (-60, 0, 60) for pitch in (-30, 0, 30)]
                views = [renderer.render(rotate_mount(T, yaw, pitch), intrinsics(width, height, 80.))
                         for T in poses for yaw, pitch in offsets]
            reference_views[kind, coverage] = views
            digest = hashlib.sha256()
            for view in views:
                for key in ('image', 'depth', 'K', 'camera_to_world'):
                    array = np.ascontiguousarray(view[key])
                    digest.update(str((array.shape, str(array.dtype))).encode())
                    digest.update(array.tobytes())
            reference_hashes[kind, coverage] = digest.hexdigest()
        for kind, coverage, estimator in sorted({(c['options']['reference'], c['options']['reference_coverage'], c['options']['estimator']) for c in cases}):
            algorithm = ALGORITHMS[estimator]
            reference[kind, coverage, estimator] = algorithm.landmarks(reference_views[kind, coverage])
        del reference_views
        if workers > 1:
            pool = ProcessPoolExecutor(max_workers=workers, mp_context=multiprocessing.get_context('spawn'),
                initializer=_initialize_estimator, initargs=(reference,))
        else:
            _initialize_estimator(reference)
        all_passed = True
        def finish(item):
            case, started, truth, future = item
            o = case['options']
            try:
                result = future.result()
                result.update(success=False, localization_passed=False)
                if result['confident']:
                    estimate = np.array(result['camera_to_world'])
                    position = float(np.linalg.norm(estimate[:3, 3]-truth[:3, 3]))
                    angle = math.degrees(math.acos(np.clip((np.trace(estimate[:3, :3].T @ truth[:3, :3])-1)/2, -1, 1)))
                    result.update(position_error_m=position, orientation_error_deg=angle,
                        fov_error_deg=abs(result['hfov_deg']-o['hfov_deg']),
                        success=position <= .2 and angle <= 5, localization_passed=position <= .2 and angle <= 5)
                result['ground_truth'] = dict(camera_to_world=truth.tolist(), hfov_deg=o['hfov_deg'])
            except ValueError as exc:
                result = dict(success=False, failure_kind='setup_failed', error=str(exc))
            result.update(total_wall_s=time.monotonic()-started, status='finished',
                camera_profile='xiao-esp32s3-sense-synthetic', calibration='assumed rectified, square pixels, centered principal point',
                query_renderer='mujoco-room-boxes', estimator_revision=hashlib.sha256(Path(__file__).with_name('camera_localization.py').read_bytes()).hexdigest())
            result.update(reference_sha256=reference_hashes[o['reference'], o['reference_coverage']],
                room_file_sha256=hashlib.sha256(room_path.read_bytes()).hexdigest(),
                benchmark_revision=hashlib.sha256(Path(__file__).read_bytes()).hexdigest(),
                versions=dict(opencv=cv2.__version__, numpy=np.__version__, mujoco=renderer.mj.__version__), workers=workers)
            if o['estimator'] in ('multiview', 'refined'):
                result['matcher_revision'] = hashlib.sha256(Path(__file__).with_name('camera_multiview.py').read_bytes()).hexdigest()
            if o['estimator'] == 'refined':
                result['refinement_revision'] = hashlib.sha256(Path(__file__).with_name('camera_refined.py').read_bytes()).hexdigest()
            row = dict(schema='wendy.reliability-result.v1', case=case, room_revision=room['revision'], result=result)
            with (output/'results.jsonl').open('a') as f:
                f.write(json.dumps(row)+'\n')
            print(json.dumps(row), flush=True)
            return result['success']
        pending = deque()
        for case in cases:
            started = time.monotonic()
            o = case['options']
            truth = None
            try:
                truth = rotate_mount(placements(room, case['seed'], 1, o['placement'])[0],
                    o['yaw_offset_deg'], o['pitch_offset_deg'], o['roll_deg'])
                K = intrinsics(width, height, o['hfov_deg'])
                query = renderer.render(truth, K)['image']
                if o['noise'] == 'mild':
                    rng = np.random.default_rng(case['seed'])
                    query = np.clip(cv2.GaussianBlur(query, (3, 3), .7).astype(float)*.85 + rng.normal(0, 3, query.shape), 0, 255).astype('uint8')
                    query = cv2.imdecode(cv2.imencode('.jpg', query, [cv2.IMWRITE_JPEG_QUALITY, 60])[1], cv2.IMREAD_GRAYSCALE)
                cv2.imwrite(str(output / (case['case_id']+'.jpg')), query)
                args = ((o['reference'], o['reference_coverage'], o['estimator']), query,
                        K.copy() if o['fov_knowledge'] == 'known' else None,
                        (o['fov_min_deg'], o['fov_max_deg']))
                if pool:
                    future = pool.submit(_estimate, *args)
                else:
                    future = Future()
                    future.set_result(_estimate(*args))
            except ValueError as exc:
                future = Future()
                future.set_exception(exc)
            pending.append((case, started, truth, future))
            # Bounded queue; rendering stays on the owning main thread.
            if len(pending) >= workers*2:
                all_passed &= finish(pending.popleft())
        while pending:
            all_passed &= finish(pending.popleft())
        return 0 if all_passed else 1
    finally:
        if pool:
            pool.shutdown(wait=True, cancel_futures=True)
        renderer.close()
        cv2.setNumThreads(old_threads)
